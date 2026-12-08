package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const (
	pluginIdentifier = "decision"
	pluginVersion    = "0.3.0"
	// Schema 9 is the first version that accepts ModelRegistrationResponse.Registrations,
	// which is how this plugin publishes models under several providers.
	pluginSchemaVersion uint32 = 9
	defaultUpstreamURL         = "https://openrouter.ai/api/v1/systemone"
	maxResponseBytes           = 4 << 20
)

// pluginConfig is the plugins.configs.decision block of config.yaml.
type pluginConfig struct {
	Enabled bool `yaml:"enabled"`
	// Store points the plugin at its own state file (persisted by the management page).
	Store struct {
		Version string `yaml:"version"`
		File    string `yaml:"file"`
	} `yaml:"store"`
	// Priority is the host's plugin priority; the plugin ignores it.
	Priority int `yaml:"priority"`
	// ConfigRevision is a page-maintained counter. Saving the store bumps it so the
	// host rewrites config.yaml and reloads, which re-runs model.register. The value
	// itself is meaningless to the plugin.
	ConfigRevision int64 `yaml:"config_revision"`
}

// legacyConfig is the 0.2.x shape. It is still read so an existing config.yaml
// seeds the store on first start instead of losing its models.
type legacyConfig struct {
	UpstreamURL    string            `yaml:"upstream_url"`
	APIKey         string            `yaml:"api_key"`
	TimeoutSeconds int               `yaml:"timeout_seconds"`
	Models         map[string]string `yaml:"models"`
}

const legacyProviderID = "default"

// seedDocument turns the 0.2.x flat config into an equivalent store document.
func seedDocument(legacy legacyConfig) configDocument {
	doc := defaultDocument()
	if len(legacy.Models) == 0 {
		return doc
	}
	baseURL := strings.TrimSpace(legacy.UpstreamURL)
	if baseURL == "" {
		baseURL = defaultUpstreamURL
	}
	timeout := legacy.TimeoutSeconds
	if timeout <= 0 {
		timeout = 30
	}
	doc.Providers = []providerConfig{{
		ID:             legacyProviderID,
		BaseURL:        baseURL,
		APIKey:         strings.TrimSpace(legacy.APIKey),
		TimeoutSeconds: timeout,
	}}
	// Sort for deterministic output; map iteration order is random.
	ids := make([]string, 0, len(legacy.Models))
	for id := range legacy.Models {
		ids = append(ids, id)
	}
	sortStrings(ids)
	for _, id := range ids {
		if strings.TrimSpace(id) == "" {
			continue
		}
		doc.Models = append(doc.Models, modelConfig{
			ID:         id,
			Provider:   legacyProviderID,
			UpstreamID: strings.TrimSpace(legacy.Models[id]),
		})
	}
	return doc
}

func sortStrings(items []string) {
	for i := 1; i < len(items); i++ {
		for j := i; j > 0 && items[j] < items[j-1]; j-- {
			items[j], items[j-1] = items[j-1], items[j]
		}
	}
}

var (
	currentConfig atomic.Value // pluginConfig
	currentStore  atomic.Pointer[store]
)

func loadedConfig() pluginConfig {
	if cfg, ok := currentConfig.Load().(pluginConfig); ok {
		return cfg
	}
	return pluginConfig{Enabled: true}
}

func loadedStore() *store {
	if s := currentStore.Load(); s != nil {
		return s
	}
	return nil
}

// routingEnabled combines the operator switch in config.yaml with the runtime switch
// in the store. config.yaml can always stop the plugin; the page can pause it too.
func routingEnabled(cfg pluginConfig, doc configDocument) bool {
	return cfg.Enabled && doc.Enabled
}

// activeDocument is the live provider/model configuration.
func activeDocument() configDocument {
	if s := loadedStore(); s != nil {
		return s.snapshot()
	}
	return defaultDocument()
}

type lifecycleRequest struct {
	ConfigYAML []byte `json:"config_yaml"`
}

type registration struct {
	SchemaVersion uint32                 `json:"schema_version"`
	Metadata      pluginapi.Metadata     `json:"metadata"`
	Capabilities  registrationCapability `json:"capabilities"`
}

type registrationCapability struct {
	ModelRegistrar        bool     `json:"model_registrar"`
	ManagementAPI         bool     `json:"management_api"`
	ModelRouter           bool     `json:"model_router"`
	Executor              bool     `json:"executor"`
	ExecutorModelScope    string   `json:"executor_model_scope"`
	ExecutorInputFormats  []string `json:"executor_input_formats"`
	ExecutorOutputFormats []string `json:"executor_output_formats"`
}

type rpcExecutorRequest struct {
	pluginapi.ExecutorRequest
	StreamID       string `json:"stream_id,omitempty"`
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

func handleMethod(method string, request []byte) ([]byte, error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		if err := configure(request); err != nil {
			return nil, err
		}
		return okEnvelope(pluginRegistration())
	case pluginabi.MethodModelRegister:
		return registerModels(request)
	case pluginabi.MethodModelRoute:
		return routeModel(request)
	case pluginabi.MethodExecutorIdentifier:
		return okEnvelope(map[string]string{"identifier": pluginIdentifier})
	case pluginabi.MethodExecutorExecute:
		return execute(request)
	case pluginabi.MethodExecutorExecuteStream:
		return errorEnvelope("stream_unsupported", "decision models do not stream; send the request without stream:true"), nil
	case pluginabi.MethodExecutorCountTokens:
		return okEnvelope(pluginapi.ExecutorResponse{Payload: []byte(`{"input_tokens":0}`)})
	case pluginabi.MethodManagementRegister:
		return registerManagement(request)
	case pluginabi.MethodManagementHandle:
		return handleManagement(request)
	default:
		return errorEnvelope("unknown_method", "unknown method: "+method), nil
	}
}

func configure(raw []byte) error {
	var req lifecycleRequest
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			return err
		}
	}
	cfg, legacy, err := decodeConfig(req.ConfigYAML)
	if err != nil {
		return err
	}
	currentConfig.Store(cfg)
	if loadedStore() == nil {
		currentStore.CompareAndSwap(nil, newStore())
	}
	if err := loadedStore().configure(cfg.Store.File, seedDocument(legacy)); err != nil {
		return err
	}
	return nil
}

// decodeConfig reads the host block plus the legacy 0.2.x keys. Known fields are
// enforced so a typo is reported instead of silently ignored.
func decodeConfig(raw []byte) (pluginConfig, legacyConfig, error) {
	combined := struct {
		pluginConfig `yaml:",inline"`
		legacyConfig `yaml:",inline"`
	}{pluginConfig: pluginConfig{Enabled: true}}
	if len(bytes.TrimSpace(raw)) > 0 {
		decoder := yaml.NewDecoder(bytes.NewReader(raw))
		decoder.KnownFields(true)
		if err := decoder.Decode(&combined); err != nil {
			return pluginConfig{}, legacyConfig{}, fmt.Errorf("parse plugin configuration: %w", err)
		}
	}
	return combined.pluginConfig, combined.legacyConfig, nil
}

func pluginRegistration() registration {
	return registration{
		SchemaVersion: pluginSchemaVersion,
		Metadata: pluginapi.Metadata{
			Name:             pluginIdentifier,
			Version:          pluginVersion,
			Author:           "abix5",
			GitHubRepository: "https://github.com/abix5/cpa-decision",
			ConfigFields: []pluginapi.ConfigField{
				{Name: "enabled", Type: pluginapi.ConfigFieldTypeBoolean, Description: "Serve System One decision models."},
				{Name: "store", Type: pluginapi.ConfigFieldTypeObject, Description: "Plugin-owned state: version pins the .so; file overrides the store path (default plugins/cpa-decision-state.json)."},
				{Name: "config_revision", Type: pluginapi.ConfigFieldTypeInteger, Description: "Bumped by the management page so a store save reloads the host and rebuilds the model catalog."},
				{Name: "upstream_url", Type: pluginapi.ConfigFieldTypeString, Description: "Legacy 0.2.x endpoint; seeds the default provider when no store exists yet."},
				{Name: "api_key", Type: pluginapi.ConfigFieldTypeString, Description: "Legacy 0.2.x upstream key; seeds the default provider."},
				{Name: "timeout_seconds", Type: pluginapi.ConfigFieldTypeInteger, Description: "Legacy 0.2.x timeout; seeds the default provider."},
				{Name: "models", Type: pluginapi.ConfigFieldTypeObject, Description: "Legacy 0.2.x decision models; seeds the store on first start."},
			},
		},
		Capabilities: registrationCapability{
			ModelRegistrar:        true,
			ManagementAPI:         true,
			ModelRouter:           true,
			Executor:              true,
			ExecutorModelScope:    string(pluginapi.ExecutorModelScopeStatic),
			ExecutorInputFormats:  []string{"openai"},
			ExecutorOutputFormats: []string{"openai"},
		},
	}
}

// registerModels publishes every configured model once, under the provider that would
// serve it. Aliases are deliberately not registered: they are routing names, not
// catalog entries. When a model is declared on several providers the highest-priority
// keyed provider owns the catalog entry, so the catalog matches execution.
func registerModels(raw []byte) ([]byte, error) {
	var req pluginapi.ModelRegistrationRequest
	if len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &req)
	}
	doc := activeDocument()
	if !routingEnabled(loadedConfig(), doc) {
		doc.Models = nil
	}

	// Group in provider-priority order so the output is stable.
	byProvider := make(map[string][]pluginapi.ModelInfo)
	order := make([]string, 0, len(doc.Providers))
	seenID := make(map[string]struct{}, len(doc.Models))
	for _, m := range doc.Models {
		if _, dup := seenID[m.ID]; dup {
			continue
		}
		owner, ok := catalogProvider(doc, m)
		if !ok {
			// No keyed provider can serve it: still advertise it under its declared
			// provider so the model stays visible in /v1/models.
			owner = m.Provider
		}
		seenID[m.ID] = struct{}{}
		if _, exists := byProvider[owner]; !exists {
			order = append(order, owner)
		}
		byProvider[owner] = append(byProvider[owner], modelInfo(m, doc))
	}

	response := pluginapi.ModelRegistrationResponse{Provider: pluginIdentifier}
	if !req.MultiProviderModels {
		for _, owner := range order {
			response.Models = append(response.Models, byProvider[owner]...)
		}
		return okEnvelope(response)
	}
	for _, owner := range order {
		response.Registrations = append(response.Registrations, pluginapi.ProviderModels{
			Provider: owner,
			Models:   byProvider[owner],
		})
	}
	return okEnvelope(response)
}

// catalogProvider returns the provider that will actually serve a model, which is the
// highest-priority keyed provider when the model is declared on several.
func catalogProvider(doc configDocument, model modelConfig) (string, bool) {
	if p, _, ok := pickProvider(doc, model); ok {
		return p.ID, true
	}
	return "", false
}

func modelInfo(m modelConfig, doc configDocument) pluginapi.ModelInfo {
	ownedBy := m.Provider
	if p, ok := doc.provider(m.Provider); ok && p.ID != "" {
		ownedBy = p.ID
	}
	return pluginapi.ModelInfo{
		ID:                         m.ID,
		Object:                     "model",
		OwnedBy:                    ownedBy,
		Type:                       "decision",
		Name:                       upstreamID(m),
		SupportedGenerationMethods: []string{"chat.completions"},
		SupportedInputModalities:   []string{"text"},
		SupportedOutputModalities:  []string{"text"},
	}
}

func upstreamID(m modelConfig) string {
	if strings.TrimSpace(m.UpstreamID) == "" {
		return m.ID
	}
	return strings.TrimSpace(m.UpstreamID)
}

// isSystemOneBody reports whether body is a System One request rather than a chat request.
func isSystemOneBody(body []byte) bool {
	var probe struct {
		Questions json.RawMessage `json:"questions"`
		Messages  json.RawMessage `json:"messages"`
	}
	if json.Unmarshal(body, &probe) != nil {
		return false
	}
	return len(probe.Questions) > 0 && len(probe.Messages) == 0
}

// routeKeys holds the only model.route fields needed to decide whether to look further.
type routeKeys struct {
	sourceFormat, requestedModel string
	haveFormat, haveModel        bool
}

// scanRouteKeys streams the top-level object and stops as soon as SourceFormat and
// RequestedModel are known. The host marshals pluginapi.ModelRouteRequest in field
// order (both precede Body), so the request body is normally never even scanned.
func scanRouteKeys(raw []byte) (routeKeys, error) {
	var keys routeKeys
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return keys, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return keys, fmt.Errorf("model.route request is not a JSON object")
	}
	for dec.More() {
		tok, err = dec.Token()
		if err != nil {
			return keys, err
		}
		name, _ := tok.(string)
		switch {
		case strings.EqualFold(name, "SourceFormat"):
			if err = dec.Decode(&keys.sourceFormat); err != nil {
				return keys, err
			}
			keys.haveFormat = true
		case strings.EqualFold(name, "RequestedModel"):
			if err = dec.Decode(&keys.requestedModel); err != nil {
				return keys, err
			}
			keys.haveModel = true
		default:
			var skip json.RawMessage
			if err = dec.Decode(&skip); err != nil {
				return keys, err
			}
		}
		if keys.haveFormat && keys.haveModel {
			return keys, nil
		}
	}
	return keys, nil
}

// routeBody extracts the client body. pluginapi.ModelRouteRequest.Body is []byte, which
// encoding/json carries as a base64 string; a raw JSON object is accepted as well.
func routeBody(raw []byte) ([]byte, error) {
	var req struct {
		Body json.RawMessage `json:"Body"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	body := bytes.TrimSpace(req.Body)
	if len(body) == 0 || body[0] != '"' {
		return body, nil
	}
	var decoded []byte
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, err
	}
	return decoded, nil
}

func notHandled() ([]byte, error) {
	return okEnvelope(pluginapi.ModelRouteResponse{Handled: false})
}

// routeModel runs on every request the host serves, so the common "not ours" answer
// must not decode the body: only the requested model and source format are read.
func routeModel(raw []byte) ([]byte, error) {
	cfg := loadedConfig()
	doc := activeDocument()
	if !routingEnabled(cfg, doc) {
		return notHandled()
	}
	keys, err := scanRouteKeys(raw)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(strings.TrimSpace(keys.sourceFormat), "openai") {
		return notHandled()
	}
	if _, ok := activeDocument().resolve(keys.requestedModel); !ok {
		return notHandled()
	}
	body, err := routeBody(raw)
	if err != nil {
		return nil, err
	}
	if !isSystemOneBody(body) {
		return notHandled()
	}
	return okEnvelope(pluginapi.ModelRouteResponse{
		Handled:    true,
		TargetKind: pluginapi.ModelRouteTargetSelf,
		Reason:     "system_one_decision",
	})
}

// safeHandle calls fn and converts a Go panic into an error so it never crosses the C boundary.
func safeHandle(fn func(string, []byte) ([]byte, error), method string, request []byte) (raw []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			raw, err = nil, fmt.Errorf("plugin panic in %s: %v", method, r)
		}
	}()
	return fn(method, request)
}

var httpClient = &http.Client{}

func execute(raw []byte) ([]byte, error) {
	var req rpcExecutorRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	cfg := loadedConfig()
	doc := activeDocument()
	if !routingEnabled(cfg, doc) {
		return errorEnvelopeStatus("disabled", "decision plugin is disabled", http.StatusServiceUnavailable), nil
	}
	body := req.OriginalRequest
	if len(body) == 0 {
		body = req.Payload
	}
	payload, status, err := forward(context.Background(), doc, req.Model, body)
	if err != nil {
		return errorEnvelopeStatus("upstream_error", err.Error(), status), nil
	}
	return okEnvelope(pluginapi.ExecutorResponse{
		Payload: payload,
		Headers: http.Header{"Content-Type": []string{"application/json"}},
	})
}

// forward sends the System One body upstream with the model id rewritten.
// It never falls back to another model: decisions must stay attributable.
func forward(ctx context.Context, doc configDocument, requestedModel string, body []byte) ([]byte, int, error) {
	var request map[string]json.RawMessage
	if err := json.Unmarshal(body, &request); err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("invalid System One request: %w", err)
	}
	clientModel := requestedModel
	if rawModel, ok := request["model"]; ok {
		var m string
		if json.Unmarshal(rawModel, &m) == nil && strings.TrimSpace(m) != "" {
			clientModel = m
		}
	}
	model, ok := doc.resolve(clientModel)
	if !ok {
		return nil, http.StatusNotFound, fmt.Errorf("decision model %q is not configured", clientModel)
	}
	provider, model, ok := pickProvider(doc, model)
	if !ok {
		return nil, http.StatusServiceUnavailable, fmt.Errorf("decision model %q has no usable provider", clientModel)
	}
	modelJSON, _ := json.Marshal(upstreamID(model))
	request["model"] = modelJSON
	delete(request, "stream")
	outBody, err := json.Marshal(request)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}

	timeout := time.Duration(provider.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, provider.BaseURL, bytes.NewReader(outBody))
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+provider.APIKey)
	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return nil, http.StatusBadGateway, fmt.Errorf("decision upstream request failed: %w", err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, http.StatusBadGateway, fmt.Errorf("decision upstream read failed: %w", err)
	}
	if len(respBody) > maxResponseBytes {
		return nil, http.StatusBadGateway, fmt.Errorf("decision upstream response exceeds %d bytes", maxResponseBytes)
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(respBody))
		if len(msg) > 2000 {
			msg = msg[:2000]
		}
		return nil, resp.StatusCode, fmt.Errorf("decision upstream returned %d: %s", resp.StatusCode, msg)
	}
	return respBody, http.StatusOK, nil
}

// pickProvider returns the provider that serves a model together with the model
// declaration for that provider (declarations may differ in upstream_id). A model id
// may be declared on several providers: the highest-priority provider that has an API
// key wins, so a provider can be pre-configured and an unkeyed one is skipped.
// This is not model failover: every candidate serves the same model id.
func pickProvider(doc configDocument, model modelConfig) (providerConfig, modelConfig, bool) {
	for _, candidate := range doc.candidates(model.ID) {
		p, ok := doc.provider(candidate.Provider)
		if !ok || p.APIKey == "" {
			continue
		}
		return p, candidate, true
	}
	return providerConfig{}, modelConfig{}, false
}

// providerFor returns the provider a model declares, when one is stored, even if it
// has no API key yet. The catalog uses it so a saved model is still advertised.
func providerFor(doc configDocument, model modelConfig) (providerConfig, bool) {
	return doc.provider(model.Provider)
}

type statusEnvelopeError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	HTTPStatus int    `json:"http_status,omitempty"`
}

func errorEnvelopeStatus(code, message string, status int) []byte {
	raw, _ := json.Marshal(struct {
		OK    bool                 `json:"ok"`
		Error *statusEnvelopeError `json:"error"`
	}{OK: false, Error: &statusEnvelopeError{Code: code, Message: message, HTTPStatus: status}})
	return raw
}
