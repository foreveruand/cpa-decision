package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

// defaultStoreFile is relative to the CLIProxyAPI working directory, which is
// where the host resolves plugins/ paths for other plugins too.
const defaultStoreFile = "plugins/cpa-decision-state.json"

// providerConfig is one upstream a decision model can be served by.
type providerConfig struct {
	ID             string `json:"id" yaml:"id"`
	BaseURL        string `json:"base_url" yaml:"base_url"`
	APIKey         string `json:"api_key" yaml:"api_key"`
	TimeoutSeconds int    `json:"timeout_seconds" yaml:"timeout_seconds"`
	// Priority orders providers; higher wins. Ties keep declaration order.
	Priority int `json:"priority" yaml:"priority"`
}

// modelConfig maps a client-facing model id to a provider and upstream id.
type modelConfig struct {
	ID         string `json:"id" yaml:"id"`
	Provider   string `json:"provider" yaml:"provider"`
	UpstreamID string `json:"upstream_id" yaml:"upstream_id"`
}

// aliasConfig maps an alternate client model id to a model id.
type aliasConfig struct {
	ID    string `json:"id" yaml:"id"`
	Model string `json:"model" yaml:"model"`
}

// configDocument is the plugin-owned state persisted in the store file.
type configDocument struct {
	Enabled   bool             `json:"enabled" yaml:"enabled"`
	Providers []providerConfig `json:"providers" yaml:"providers"`
	Models    []modelConfig    `json:"models" yaml:"models"`
	Aliases   []aliasConfig    `json:"aliases" yaml:"aliases"`
}

func defaultDocument() configDocument {
	return configDocument{Enabled: true}
}

// decodeDocument parses the store file. An empty document is valid, and an omitted
// enabled flag means enabled: a hand-written store must not silently disable routing.
func decodeDocument(raw []byte) (configDocument, error) {
	doc := defaultDocument()
	if len(bytes.TrimSpace(raw)) == 0 {
		return doc, nil
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	if err := decoder.Decode(&doc); err != nil {
		return configDocument{}, fmt.Errorf("parse config: %w", err)
	}
	return doc, nil
}

// normalize drops blank entries, trims values and enforces referential integrity.
func (d configDocument) normalize() (configDocument, error) {
	out := configDocument{Enabled: d.Enabled}
	providerIDs := make(map[string]struct{}, len(d.Providers))
	for _, p := range d.Providers {
		p.ID = strings.TrimSpace(p.ID)
		p.BaseURL = strings.TrimSpace(p.BaseURL)
		p.APIKey = strings.TrimSpace(p.APIKey)
		if p.ID == "" {
			return configDocument{}, errors.New("provider id is required")
		}
		if p.BaseURL == "" {
			return configDocument{}, fmt.Errorf("provider %q: base_url is required", p.ID)
		}
		if _, dup := providerIDs[p.ID]; dup {
			return configDocument{}, fmt.Errorf("duplicate provider id %q", p.ID)
		}
		if p.TimeoutSeconds <= 0 {
			p.TimeoutSeconds = 30
		}
		providerIDs[p.ID] = struct{}{}
		out.Providers = append(out.Providers, p)
	}

	modelIDs := make(map[string]struct{}, len(d.Models))
	modelProvider := make(map[string]struct{}, len(d.Models))
	for _, m := range d.Models {
		m.ID = strings.TrimSpace(m.ID)
		m.Provider = strings.TrimSpace(m.Provider)
		m.UpstreamID = strings.TrimSpace(m.UpstreamID)
		if m.ID == "" {
			return configDocument{}, errors.New("model id is required")
		}
		if _, ok := providerIDs[m.Provider]; !ok {
			return configDocument{}, fmt.Errorf("model %q references unknown provider %q", m.ID, m.Provider)
		}
		// One model id may be declared on several providers (priority decides which
		// serves it), but the same id/provider pair twice is a mistake.
		pair := m.ID + "\x00" + m.Provider
		if _, dup := modelProvider[pair]; dup {
			return configDocument{}, fmt.Errorf("model %q is declared twice on provider %q", m.ID, m.Provider)
		}
		modelProvider[pair] = struct{}{}
		modelIDs[m.ID] = struct{}{}
		out.Models = append(out.Models, m)
	}

	seenAliases := make(map[string]struct{}, len(d.Aliases))
	for _, a := range d.Aliases {
		a.ID = strings.TrimSpace(a.ID)
		a.Model = strings.TrimSpace(a.Model)
		if a.ID == "" {
			return configDocument{}, errors.New("alias id is required")
		}
		if _, ok := modelIDs[a.Model]; !ok {
			return configDocument{}, fmt.Errorf("alias %q references unknown model %q", a.ID, a.Model)
		}
		if _, dup := modelIDs[a.ID]; dup {
			return configDocument{}, fmt.Errorf("alias %q collides with a model id", a.ID)
		}
		if _, dup := seenAliases[a.ID]; dup {
			return configDocument{}, fmt.Errorf("duplicate alias id %q", a.ID)
		}
		seenAliases[a.ID] = struct{}{}
		out.Aliases = append(out.Aliases, a)
	}
	return out, nil
}

// resolve returns the model a client id names, whether it was reached through an
// alias, and the model's provider. ok is false for ids this plugin does not serve.
func (d configDocument) resolve(clientID string) (modelConfig, bool) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return modelConfig{}, false
	}
	for _, m := range d.Models {
		if m.ID == clientID {
			return m, true
		}
	}
	for _, a := range d.Aliases {
		if a.ID != clientID {
			continue
		}
		for _, m := range d.Models {
			if m.ID == a.Model {
				return m, true
			}
		}
		return modelConfig{}, false
	}
	return modelConfig{}, false
}

// candidates returns every stored declaration of a model id, ordered by provider
// priority (highest first). Priority therefore decides which provider serves a
// model that is declared on more than one.
func (d configDocument) candidates(modelID string) []modelConfig {
	var out []modelConfig
	for _, p := range d.orderedProviders() {
		for _, m := range d.Models {
			if m.ID == modelID && m.Provider == p.ID {
				out = append(out, m)
			}
		}
	}
	return out
}

// provider returns the provider a model is served by.
func (d configDocument) provider(id string) (providerConfig, bool) {
	for _, p := range d.Providers {
		if p.ID == id {
			return p, true
		}
	}
	return providerConfig{}, false
}

// preferredProviders returns providers ordered by priority (highest first), with
// ties kept in declaration order. The executor uses the first one that serves a model.
func (d configDocument) orderedProviders() []providerConfig {
	out := append([]providerConfig(nil), d.Providers...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Priority > out[j].Priority })
	return out
}

// store holds the active config document and persists changes atomically.
type store struct {
	mu   sync.RWMutex
	path string
	doc  configDocument
}

func newStore() *store {
	return &store{doc: defaultDocument()}
}

func (s *store) snapshot() configDocument {
	if s == nil {
		return defaultDocument()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.doc
}

// storeProblem records why the store file could not be used, so the page and logs can
// explain it instead of the plugin silently running on defaults.
type storeProblem struct {
	mu       sync.RWMutex
	message  string
	recovery string
}

func (p *storeProblem) set(message, recovery string) {
	p.mu.Lock()
	p.message = message
	p.recovery = recovery
	p.mu.Unlock()
}

func (p *storeProblem) clear() {
	p.set("", "")
}

func (p *storeProblem) snapshot() (string, string) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.message, p.recovery
}

var storeIssues storeProblem

// configure sets the store file and loads whatever it contains. An existing store
// file is authoritative; otherwise the document seeded from config.yaml is written
// once so the 0.2.x settings survive later config edits.
//
// A corrupt store must never stop the plugin from registering: the file is moved
// aside, the seed is written in its place, and the problem is reported on the page.
func (s *store) configure(path string, seed configDocument) error {
	path = strings.TrimSpace(path)
	if path == "" {
		path = defaultStoreFile
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolve store path %q: %w", path, err)
	}

	doc, loadErr := loadDocument(abs)
	if loadErr != nil {
		recovered := abs + ".corrupt"
		if errMove := os.Rename(abs, recovered); errMove != nil {
			recovered = ""
		}
		storeIssues.set(loadErr.Error(), recovered)
		doc = nil
	} else {
		storeIssues.clear()
	}

	if doc == nil {
		normalized, errNorm := seed.normalize()
		if errNorm != nil {
			return errNorm
		}
		if errWrite := writeDocument(abs, normalized); errWrite != nil {
			return errWrite
		}
		doc = &normalized
	}

	s.mu.Lock()
	s.path = abs
	s.doc = *doc
	s.mu.Unlock()
	return nil
}

// loadDocument returns nil when the file does not exist.
func loadDocument(path string) (*configDocument, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read store %q: %w", path, err)
	}
	doc, err := decodeDocument(raw)
	if err != nil {
		return nil, fmt.Errorf("store %q: %w", path, err)
	}
	normalized, err := doc.normalize()
	if err != nil {
		return nil, fmt.Errorf("store %q: %w", path, err)
	}
	return &normalized, nil
}

// replace validates and persists a new document, then makes it active.
// A provider submitted without an api_key keeps the key already stored for the same
// provider id: the browser never receives stored keys, so it cannot send them back.
func (s *store) replace(next configDocument) (configDocument, error) {
	normalized, err := next.normalize()
	if err != nil {
		return configDocument{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.path == "" {
		return configDocument{}, errors.New("store is not configured")
	}
	for i := range normalized.Providers {
		if normalized.Providers[i].APIKey != "" {
			continue
		}
		if existing, ok := s.doc.provider(normalized.Providers[i].ID); ok {
			normalized.Providers[i].APIKey = existing.APIKey
		}
	}
	if err := writeDocument(s.path, normalized); err != nil {
		return configDocument{}, err
	}
	s.doc = normalized
	return normalized, nil
}

func writeDocument(path string, doc configDocument) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create store directory: %w", err)
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("encode store: %w", err)
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".decision-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary store: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err = tmp.Write(raw); err != nil {
		tmp.Close()
		return fmt.Errorf("write store: %w", err)
	}
	if err = tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("protect store: %w", err)
	}
	if err = tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync store: %w", err)
	}
	if err = tmp.Close(); err != nil {
		return fmt.Errorf("close store: %w", err)
	}
	if err = os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace store: %w", err)
	}
	return nil
}
