package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// defaultAliases maps a family alias to a pattern over registered model ids.
// Every capture group is a version component; the highest version wins.
// Patterns are anchored so dated or suffixed variants never shadow the base id.
var defaultAliases = map[string]string{
	"opus":      `^claude-opus-(\d+)(?:-(\d+))?$`,
	"sonnet":    `^claude-sonnet-(\d+)(?:-(\d+))?$`,
	"haiku":     `^claude-haiku-(\d+)(?:-(\d+))?$`,
	"fable":     `^claude-fable-(\d+)(?:-(\d+))?$`,
	"gpt-astra": `^gpt-(\d+)(?:\.(\d+))?-astra$`,
	"gpt-sol":   `^gpt-(\d+)(?:\.(\d+))?-sol$`,
	"gpt-terra": `^gpt-(\d+)(?:\.(\d+))?-terra$`,
	"gpt-luna":  `^gpt-(\d+)(?:\.(\d+))?-luna$`,
}

type compiledAlias struct {
	name    string
	pattern *regexp.Regexp
}

func compileAliases(cfg pluginConfig) (map[string]compiledAlias, error) {
	merged := map[string]string{}
	if !cfg.DisableDefaultAliases {
		for k, v := range defaultAliases {
			merged[k] = v
		}
	}
	for k, v := range cfg.Aliases {
		k = strings.ToLower(strings.TrimSpace(k))
		if k == "" {
			continue
		}
		if strings.TrimSpace(v) == "" {
			delete(merged, k) // an empty pattern switches a default alias off
			continue
		}
		merged[k] = v
	}
	out := make(map[string]compiledAlias, len(merged))
	for name, expr := range merged {
		re, err := regexp.Compile(expr)
		if err != nil {
			return nil, fmt.Errorf("alias %q: %w", name, err)
		}
		out[name] = compiledAlias{name: name, pattern: re}
	}
	return out, nil
}

// registeredModel is one model id offered by one credential provider.
type registeredModel struct {
	provider string
	id       string
}

// resolveAlias picks the highest-version model matching the alias.
// On equal versions the provider earlier in preference wins.
func resolveAlias(alias compiledAlias, models []registeredModel, preference []string) (registeredModel, bool) {
	rank := func(provider string) int {
		for i, p := range preference {
			if strings.EqualFold(p, provider) {
				return i
			}
		}
		return len(preference)
	}
	var best registeredModel
	var bestVersion []int
	found := false
	for _, m := range models {
		groups := alias.pattern.FindStringSubmatch(m.id)
		if groups == nil {
			continue
		}
		version := make([]int, 0, len(groups)-1)
		for _, g := range groups[1:] {
			n, _ := strconv.Atoi(g) // a missing optional component counts as 0
			version = append(version, n)
		}
		cmp := compareVersions(version, bestVersion)
		if !found || cmp > 0 || (cmp == 0 && rank(m.provider) < rank(best.provider)) {
			best, bestVersion, found = m, version, true
		}
	}
	return best, found
}

func compareVersions(a, b []int) int {
	for i := 0; i < len(a) || i < len(b); i++ {
		var x, y int
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x != y {
			if x > y {
				return 1
			}
			return -1
		}
	}
	return 0
}

// modelCatalog caches host.auth.models so routing never waits on the host more than once a minute.
type modelCatalog struct {
	mu      sync.Mutex
	models  []registeredModel
	fetched time.Time
	fetch   func() ([]registeredModel, error)
	ttl     time.Duration
}

func (c *modelCatalog) get() ([]registeredModel, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.models != nil && time.Since(c.fetched) < c.ttl {
		return c.models, nil
	}
	models, err := c.fetch()
	if err != nil {
		if c.models != nil {
			return c.models, nil // keep serving the last good catalog
		}
		return nil, err
	}
	c.models, c.fetched = models, time.Now()
	return models, nil
}

var catalog = &modelCatalog{fetch: fetchHostModels, ttl: time.Minute}

func fetchHostModels() ([]registeredModel, error) {
	raw, err := callHost(pluginabi.MethodHostAuthModels, pluginapi.HostAuthModelsRequest{})
	if err != nil {
		return nil, err
	}
	var resp pluginapi.HostAuthModelsResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode host.auth.models: %w", err)
	}
	seen := map[registeredModel]bool{}
	var out []registeredModel
	for _, cred := range resp.Credentials {
		provider := strings.ToLower(strings.TrimSpace(cred.Provider))
		for _, id := range cred.Models {
			id = strings.TrimSpace(id)
			// Registry ids may carry a "provider/" prefix; the route needs the bare model name.
			if p, rest, ok := strings.Cut(id, "/"); ok && strings.EqualFold(p, provider) {
				id = rest
			}
			m := registeredModel{provider: provider, id: id}
			if id != "" && provider != "" && !seen[m] {
				seen[m] = true
				out = append(out, m)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out, nil
}

// routeAlias answers a model route for family aliases such as "opus" or "gpt-sol".
func routeAlias(cfg pluginConfig, requested string) (pluginapi.ModelRouteResponse, bool) {
	name := strings.ToLower(strings.TrimSpace(requested))
	aliases, err := compileAliases(cfg)
	if err != nil {
		return pluginapi.ModelRouteResponse{}, false
	}
	alias, ok := aliases[name]
	if !ok {
		return pluginapi.ModelRouteResponse{}, false
	}
	models, err := catalog.get()
	if err != nil {
		return pluginapi.ModelRouteResponse{}, false
	}
	target, ok := resolveAlias(alias, models, cfg.ProviderPreference)
	if !ok {
		return pluginapi.ModelRouteResponse{}, false
	}
	return pluginapi.ModelRouteResponse{
		Handled:     true,
		TargetKind:  pluginapi.ModelRouteTargetProvider,
		Target:      target.provider,
		TargetModel: target.id,
		Reason:      "alias " + name + " -> " + target.id,
	}, true
}
