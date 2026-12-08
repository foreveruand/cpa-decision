package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// testDocument is a two-provider config used by most tests.
func testDocument(primaryURL string) configDocument {
	return configDocument{
		Enabled: true,
		Providers: []providerConfig{
			{ID: "openrouter", BaseURL: primaryURL, APIKey: "test-key", TimeoutSeconds: 5, Priority: 10},
			{ID: "typesafe", BaseURL: primaryURL, APIKey: "typesafe-key", TimeoutSeconds: 5, Priority: 5},
		},
		Models: []modelConfig{
			{ID: "pplx-decider", Provider: "openrouter", UpstreamID: "perplexity/pplx-decider-v1.3:free"},
			{ID: "typesafe/jev-1.14", Provider: "typesafe"},
		},
		Aliases: []aliasConfig{{ID: "opus", Model: "pplx-decider"}},
	}
}

// installStore points the package store at doc and restores the previous one after
// the test. It returns the store file path so tests can inspect persistence.
func installStore(t *testing.T, doc configDocument) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.json")
	s := newStore()
	if err := s.configure(path, doc); err != nil {
		t.Fatalf("configure store: %v", err)
	}
	previous := currentStore.Swap(s)
	previousConfig := currentConfig.Swap(pluginConfig{Enabled: true})
	t.Cleanup(func() {
		currentStore.Store(previous)
		if previousConfig != nil {
			currentConfig.Store(previousConfig)
		}
	})
	return path
}

const systemOneBody = `{"model":"pplx-decider","state":{"prompt":"x"},"questions":{"tier":{"type":"choice","instructions":"?","criteria":{"a":"A","b":"B"}}}}`

func TestRegistrationDeclaresSchemaAndCapabilities(t *testing.T) {
	reg := pluginRegistration()
	if reg.SchemaVersion < 9 {
		t.Fatalf("schema version %d cannot publish per-provider registrations", reg.SchemaVersion)
	}
	if !reg.Capabilities.ModelRegistrar || !reg.Capabilities.ManagementAPI || !reg.Capabilities.ModelRouter || !reg.Capabilities.Executor {
		t.Fatalf("missing capability: %+v", reg.Capabilities)
	}
	m := reg.Metadata
	if m.Name == "" || m.Version != pluginVersion || m.Author == "" || m.GitHubRepository == "" {
		t.Fatalf("host rejects plugins without name/version/author/repository: %+v", m)
	}
}

func TestRegisterModelsGroupsByProviderAndSkipsAliases(t *testing.T) {
	installStore(t, testDocument("http://unused"))
	raw, err := registerModels([]byte(`{"Plugin":{"Name":"decision"},"multi_provider_models":true}`))
	if err != nil {
		t.Fatalf("registerModels: %v", err)
	}
	var env struct {
		Result pluginapi.ModelRegistrationResponse `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("bad envelope: %v", err)
	}
	if len(env.Result.Registrations) != 2 {
		t.Fatalf("want 2 provider groups, got %+v", env.Result.Registrations)
	}
	ids := map[string]bool{}
	for _, group := range env.Result.Registrations {
		for _, model := range group.Models {
			ids[model.ID] = true
		}
	}
	if !ids["pplx-decider"] || !ids["typesafe/jev-1.14"] {
		t.Fatalf("models missing: %+v", ids)
	}
	if ids["opus"] {
		t.Fatal("alias must not be registered as a catalog model")
	}
}

func TestRegisterModelsFallsBackToSingleProvider(t *testing.T) {
	installStore(t, testDocument("http://unused"))
	raw, _ := registerModels([]byte(`{"multi_provider_models":false}`))
	var env struct {
		Result pluginapi.ModelRegistrationResponse `json:"result"`
	}
	_ = json.Unmarshal(raw, &env)
	if len(env.Result.Models) != 2 || len(env.Result.Registrations) != 0 {
		t.Fatalf("unexpected single-provider registration: %+v", env.Result)
	}
}

func TestRouteModelClaimsOnlyConfiguredSystemOneRequests(t *testing.T) {
	installStore(t, testDocument("http://unused"))
	cases := []struct {
		name, format, model, body string
		want                      bool
	}{
		{"system one", "openai", "pplx-decider", systemOneBody, true},
		{"identity model", "openai", "typesafe/jev-1.14", systemOneBody, true},
		{"alias", "openai", "opus", systemOneBody, true},
		{"chat body for same model", "openai", "pplx-decider", `{"model":"pplx-decider","messages":[{"role":"user","content":"hi"}]}`, false},
		{"unknown model", "openai", "gpt-6.2-sol", systemOneBody, false},
		{"claude source", "claude", "pplx-decider", systemOneBody, false},
	}
	for _, tc := range cases {
		raw, _ := json.Marshal(map[string]any{"SourceFormat": tc.format, "RequestedModel": tc.model, "Body": []byte(tc.body)})
		out, err := routeModel(raw)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := handledOf(t, out); got != tc.want {
			t.Errorf("%s: handled=%v want %v", tc.name, got, tc.want)
		}
	}
}

func TestRouteModelHonoursDisabledSwitch(t *testing.T) {
	installStore(t, testDocument("http://unused"))
	raw, _ := json.Marshal(map[string]any{"SourceFormat": "openai", "RequestedModel": "pplx-decider", "Body": []byte(systemOneBody)})

	// config.yaml is the operator switch: it alone can stop the plugin.
	currentConfig.Store(pluginConfig{Enabled: false})
	if out, err := routeModel(raw); err != nil || handledOf(t, out) {
		t.Fatalf("config disabled but request still claimed: %s %v", out, err)
	}

	// The page's runtime switch pauses routing just as well.
	currentConfig.Store(pluginConfig{Enabled: true})
	paused := testDocument("http://unused")
	paused.Enabled = false
	installStore(t, paused)
	if out, err := routeModel(raw); err != nil || handledOf(t, out) {
		t.Fatalf("store disabled but request still claimed: %s %v", out, err)
	}

	// Both on routes normally.
	installStore(t, testDocument("http://unused"))
	if out, err := routeModel(raw); err != nil || !handledOf(t, out) {
		t.Fatalf("enabled plugin did not claim: %s %v", out, err)
	}
}

func TestRegisterModelsHonoursStoreSwitch(t *testing.T) {
	paused := testDocument("http://unused")
	paused.Enabled = false
	installStore(t, paused)
	currentConfig.Store(pluginConfig{Enabled: true})
	raw, err := registerModels([]byte(`{"multi_provider_models":true}`))
	if err != nil {
		t.Fatalf("registerModels: %v", err)
	}
	var env struct {
		Result pluginapi.ModelRegistrationResponse `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("bad envelope: %v", err)
	}
	if len(env.Result.Registrations) != 0 {
		t.Fatalf("paused plugin still published models: %+v", env.Result.Registrations)
	}
}

func TestPutConfigOmittingEnabledKeepsCurrentState(t *testing.T) {
	installStore(t, testDocument("http://unused"))
	currentConfig.Store(pluginConfig{Enabled: true})

	// A payload without "enabled" must not switch routing off (JSON zero value).
	body := map[string]any{
		"providers": []any{map[string]any{"id": "openrouter", "base_url": "https://x.test", "api_key": "k"}},
		"models":    []any{map[string]any{"id": "m", "provider": "openrouter"}},
	}
	status, payload := managementCall(t, http.MethodPut, managementBase+routeState, body)
	if status != http.StatusOK {
		t.Fatalf("PUT status %d: %+v", status, payload)
	}
	if !activeDocument().Enabled {
		t.Fatal("omitting enabled switched the plugin off")
	}

	// An explicit false must be honoured.
	body["enabled"] = false
	if status, _ = managementCall(t, http.MethodPut, managementBase+routeState, body); status != http.StatusOK {
		t.Fatalf("PUT status %d", status)
	}
	if activeDocument().Enabled {
		t.Fatal("explicit enabled:false was ignored")
	}
}

func TestPutConfigReplacesDocumentInsteadOfMerging(t *testing.T) {
	installStore(t, testDocument("http://unused"))
	// Only one provider and one model must remain; the seeded second provider and
	// alias must not survive a PUT that omits them.
	body := map[string]any{
		"enabled":   true,
		"providers": []any{map[string]any{"id": "only", "base_url": "https://only.test", "api_key": "k"}},
		"models":    []any{map[string]any{"id": "only-model", "provider": "only"}},
	}
	if status, payload := managementCall(t, http.MethodPut, managementBase+routeState, body); status != http.StatusOK {
		t.Fatalf("PUT status %d: %+v", status, payload)
	}
	doc := activeDocument()
	if len(doc.Providers) != 1 || doc.Providers[0].ID != "only" {
		t.Fatalf("providers were merged, not replaced: %+v", doc.Providers)
	}
	if len(doc.Models) != 1 || doc.Models[0].ID != "only-model" {
		t.Fatalf("models were merged, not replaced: %+v", doc.Models)
	}
	if len(doc.Aliases) != 0 {
		t.Fatalf("aliases survived a replacing PUT: %+v", doc.Aliases)
	}
}

func TestPutConfigEmptyBodyRejected(t *testing.T) {
	installStore(t, testDocument("http://unused"))
	status, _ := managementCall(t, http.MethodPut, managementBase+routeState, nil)
	if status != http.StatusBadRequest {
		t.Fatalf("empty body accepted: status %d", status)
	}
}

func TestStoreMissingEnabledDefaultsToEnabled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(`{"providers":[{"id":"p","base_url":"https://p.test","api_key":"k"}],"models":[{"id":"m","provider":"p"}]}`), 0o600); err != nil {
		t.Fatalf("write store: %v", err)
	}
	s := newStore()
	if err := s.configure(path, defaultDocument()); err != nil {
		t.Fatalf("configure: %v", err)
	}
	if !s.snapshot().Enabled {
		t.Fatal("hand-written store without enabled was treated as disabled")
	}
}

func TestForwardRewritesModelAndPassesResponseThrough(t *testing.T) {
	var gotModel, gotAuth string
	var gotStream bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		gotModel, _ = m["model"].(string)
		_, gotStream = m["stream"]
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"answers":{"tier":{"type":"choice","choice":"a"}},"usage":{"input_tokens":7,"output_tokens":1}}`))
	}))
	defer srv.Close()

	doc := testDocument(srv.URL)
	body := strings.Replace(systemOneBody, `"model"`, `"stream":true,"model"`, 1)
	out, status, err := forward(context.Background(), doc, "", []byte(body))
	if err != nil || status != 200 {
		t.Fatalf("forward: status=%d err=%v", status, err)
	}
	if gotModel != "perplexity/pplx-decider-v1.3:free" || gotAuth != "Bearer test-key" || gotStream {
		t.Fatalf("upstream got model=%q auth=%q stream=%v", gotModel, gotAuth, gotStream)
	}
	if !strings.Contains(string(out), `"input_tokens":7`) {
		t.Fatalf("response not passed through: %s", out)
	}
}

func TestForwardPicksModelProvider(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"answers":{}}`))
	}))
	defer srv.Close()

	doc := testDocument(srv.URL)
	body := strings.Replace(systemOneBody, "pplx-decider", "typesafe/jev-1.14", 1)
	if _, status, err := forward(context.Background(), doc, "", []byte(body)); err != nil || status != 200 {
		t.Fatalf("typesafe model: status=%d err=%v", status, err)
	}
	if gotAuth != "Bearer typesafe-key" {
		t.Fatalf("model used wrong provider: auth=%q", gotAuth)
	}
}

func TestForwardResolvesAlias(t *testing.T) {
	var gotModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &m)
		gotModel, _ = m["model"].(string)
		_, _ = w.Write([]byte(`{"answers":{}}`))
	}))
	defer srv.Close()

	doc := testDocument(srv.URL)
	body := strings.Replace(systemOneBody, `"pplx-decider"`, `"opus"`, 1)
	if _, status, err := forward(context.Background(), doc, "", []byte(body)); err != nil || status != 200 {
		t.Fatalf("alias: status=%d err=%v", status, err)
	}
	if gotModel != "perplexity/pplx-decider-v1.3:free" {
		t.Fatalf("alias not resolved: upstream model=%q", gotModel)
	}
}

func TestForwardKeepsUpstreamStatusAndNeverSwitchesModel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"slow down"}`))
	}))
	defer srv.Close()
	doc := testDocument(srv.URL)
	_, status, err := forward(context.Background(), doc, "", []byte(systemOneBody))
	if err == nil || status != http.StatusTooManyRequests {
		t.Fatalf("want 429 error, got status=%d err=%v", status, err)
	}
	if _, status, err = forward(context.Background(), doc, "", []byte(strings.Replace(systemOneBody, "pplx-decider", "nope", 1))); err == nil || status != http.StatusNotFound {
		t.Fatalf("unconfigured model: status=%d err=%v", status, err)
	}
}

func handledOf(t *testing.T, out []byte) bool {
	t.Helper()
	var env struct {
		OK     bool                   `json:"ok"`
		Result struct{ Handled bool } `json:"result"`
	}
	if err := json.Unmarshal(out, &env); err != nil || !env.OK {
		t.Fatalf("bad envelope %s: %v", out, err)
	}
	return env.Result.Handled
}

// bigUnparseableRoute builds a model.route request whose remainder after the routing
// fields is 1 MiB of invalid JSON: answering it proves the body is never parsed.
func bigUnparseableRoute(model string) []byte {
	head := `{"Plugin":{"Name":"decision"},"PluginID":"decision","SourceFormat":"openai","RequestedModel":"` + model + `","Stream":false,"Body":`
	return append([]byte(head), bytes.Repeat([]byte("{not json"), (1<<20)/9)...)
}

func TestRouteModelNonDecisionDoesNotParseBody(t *testing.T) {
	installStore(t, testDocument("http://unused"))
	out, err := routeModel(bigUnparseableRoute("claude-opus-4-9"))
	if err != nil {
		t.Fatalf("non-decision request must not touch the body: %v", err)
	}
	if handledOf(t, out) {
		t.Fatal("non-decision request claimed")
	}
}

func TestRouteModelDecisionRequestFromHostShape(t *testing.T) {
	installStore(t, testDocument("http://unused"))
	req := pluginapi.ModelRouteRequest{SourceFormat: "openai", RequestedModel: "pplx-decider", Body: []byte(systemOneBody), Headers: http.Header{"X": {"y"}}, Metadata: map[string]any{"k": "v"}}
	raw, _ := json.Marshal(struct {
		pluginapi.ModelRouteRequest
		HostCallbackID string `json:"host_callback_id,omitempty"`
	}{req, "cb-1"})
	out, err := routeModel(raw)
	if err != nil || !handledOf(t, out) {
		t.Fatalf("decision request not claimed: %s %v", out, err)
	}
	req.Body = []byte(`{"model":"pplx-decider","messages":[{"role":"user","content":"hi"}]}`)
	raw, _ = json.Marshal(req)
	if out, err = routeModel(raw); err != nil || handledOf(t, out) {
		t.Fatalf("chat with decision model name claimed: %s %v", out, err)
	}
}

func TestLegacyConfigSeedsStore(t *testing.T) {
	legacy := legacyConfig{
		UpstreamURL:    "https://example.test/systemone",
		APIKey:         "k",
		TimeoutSeconds: 12,
		Models:         map[string]string{"pplx-decider": "perplexity/pplx-decider-v1.3:free", "typesafe/jev-1.14": ""},
	}
	doc, err := seedDocument(legacy).normalize()
	if err != nil {
		t.Fatalf("seeded document invalid: %v", err)
	}
	if len(doc.Providers) != 1 || doc.Providers[0].ID != legacyProviderID || doc.Providers[0].APIKey != "k" || doc.Providers[0].TimeoutSeconds != 12 {
		t.Fatalf("provider not seeded: %+v", doc.Providers)
	}
	if len(doc.Models) != 2 {
		t.Fatalf("models not seeded: %+v", doc.Models)
	}
	if model, ok := doc.resolve("typesafe/jev-1.14"); !ok || upstreamID(model) != "typesafe/jev-1.14" {
		t.Fatalf("empty upstream id must forward unchanged: %+v", model)
	}
}

func TestExistingStoreWinsOverLegacySeed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := writeDocument(path, configDocument{
		Enabled:   true,
		Providers: []providerConfig{{ID: "kept", BaseURL: "https://kept.test", TimeoutSeconds: 9}},
		Models:    []modelConfig{{ID: "kept-model", Provider: "kept"}},
	}); err != nil {
		t.Fatalf("seed store file: %v", err)
	}
	s := newStore()
	if err := s.configure(path, seedDocument(legacyConfig{Models: map[string]string{"legacy": ""}})); err != nil {
		t.Fatalf("configure: %v", err)
	}
	doc := s.snapshot()
	if _, ok := doc.resolve("legacy"); ok {
		t.Fatal("legacy seed overwrote an existing store")
	}
	if _, ok := doc.resolve("kept-model"); !ok {
		t.Fatal("existing store not loaded")
	}
}

func TestStoreReplaceValidatesAndPersists(t *testing.T) {
	path := installStore(t, testDocument("http://unused"))
	s := loadedStore()

	bad := testDocument("http://unused")
	bad.Models = append(bad.Models, modelConfig{ID: "orphan", Provider: "missing"})
	if _, err := s.replace(bad); err == nil {
		t.Fatal("model with an unknown provider accepted")
	}

	next := testDocument("http://unused")
	next.Models = append(next.Models, modelConfig{ID: "lingdt", Provider: "openrouter", UpstreamID: "antdigital/lingdt-1.0:free"})
	saved, err := s.replace(next)
	if err != nil {
		t.Fatalf("replace: %v", err)
	}
	if _, ok := saved.resolve("lingdt"); !ok {
		t.Fatal("saved document does not contain the new model")
	}
	reloaded, err := loadDocument(path)
	if err != nil || reloaded == nil {
		t.Fatalf("reload persisted store: %v", err)
	}
	if _, ok := reloaded.resolve("lingdt"); !ok {
		t.Fatal("new model was not persisted")
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("store file permissions: %v %v", info, err)
	}
}

func TestDuplicateIDsRejected(t *testing.T) {
	cases := map[string]configDocument{
		"provider": {Providers: []providerConfig{{ID: "a", BaseURL: "x"}, {ID: "a", BaseURL: "y"}}},
		"model": {Providers: []providerConfig{{ID: "a", BaseURL: "x"}},
			Models: []modelConfig{{ID: "m", Provider: "a"}, {ID: "m", Provider: "a"}}},
		"alias collides with model": {Providers: []providerConfig{{ID: "a", BaseURL: "x"}},
			Models:  []modelConfig{{ID: "m", Provider: "a"}},
			Aliases: []aliasConfig{{ID: "m", Model: "m"}}},
		"alias target": {Providers: []providerConfig{{ID: "a", BaseURL: "x"}},
			Aliases: []aliasConfig{{ID: "x", Model: "nope"}}},
	}
	for name, doc := range cases {
		if _, err := doc.normalize(); err == nil {
			t.Errorf("%s: duplicate/invalid config accepted", name)
		}
	}
}

func TestManagementRegistrationAdvertisesUIAndRoutes(t *testing.T) {
	raw, err := registerManagement([]byte(`{"BasePath":"/v0/management","ResourceBasePath":"/v0/resource/plugins/decision"}`))
	if err != nil {
		t.Fatalf("registerManagement: %v", err)
	}
	var env struct {
		OK     bool                                     `json:"ok"`
		Result pluginapi.ManagementRegistrationResponse `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || !env.OK {
		t.Fatalf("bad envelope: %s %v", raw, err)
	}
	if len(env.Result.Resources) != 1 || !strings.HasSuffix(env.Result.Resources[0].Path, "/ui") {
		t.Fatalf("ui resource missing: %+v", env.Result.Resources)
	}
	got := map[string]bool{}
	for _, route := range env.Result.Routes {
		got[route.Method+" "+route.Path] = true
	}
	for _, want := range []string{"GET /v0/management/plugins/decision/state", "PUT /v0/management/plugins/decision/state"} {
		if !got[want] {
			t.Errorf("route %q not advertised: %+v", want, got)
		}
	}
}

func managementCall(t *testing.T, method, path string, body any) (int, map[string]any) {
	t.Helper()
	raw := map[string]any{"Method": method, "Path": path}
	if body != nil {
		encoded, _ := json.Marshal(body)
		raw["Body"] = encoded
	}
	request, _ := json.Marshal(raw)
	out, err := handleManagement(request)
	if err != nil {
		t.Fatalf("handleManagement: %v", err)
	}
	var env struct {
		OK     bool `json:"ok"`
		Result struct {
			StatusCode int    `json:"StatusCode"`
			Body       []byte `json:"Body"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &env); err != nil || !env.OK {
		t.Fatalf("bad envelope: %s %v", out, err)
	}
	var payload map[string]any
	if len(env.Result.Body) > 0 {
		_ = json.Unmarshal(env.Result.Body, &payload)
	}
	return env.Result.StatusCode, payload
}

func TestManagementConfigRoundTripHidesAPIKeys(t *testing.T) {
	installStore(t, testDocument("http://unused"))

	status, payload := managementCall(t, http.MethodGet, managementBase+routeState, nil)
	if status != http.StatusOK {
		t.Fatalf("GET config status %d", status)
	}
	cfg := payload["config"].(map[string]any)
	providers := cfg["providers"].([]any)
	first := providers[0].(map[string]any)
	if _, leaked := first["api_key"]; leaked {
		t.Fatal("GET config leaked an upstream API key")
	}
	if first["has_api_key"] != true {
		t.Fatalf("has_api_key not reported: %+v", first)
	}

	update := map[string]any{
		"enabled": true,
		"providers": []any{
			map[string]any{"id": "openrouter", "base_url": "https://new.test/systemone", "timeout_seconds": 17, "priority": 3},
		},
		"models":  []any{map[string]any{"id": "pplx-decider", "provider": "openrouter"}},
		"aliases": []any{},
	}
	status, _ = managementCall(t, http.MethodPut, managementBase+routeState, update)
	if status != http.StatusOK {
		t.Fatalf("PUT config status %d", status)
	}
	doc := activeDocument()
	provider, _ := doc.provider("openrouter")
	if provider.BaseURL != "https://new.test/systemone" || provider.TimeoutSeconds != 17 || provider.Priority != 3 {
		t.Fatalf("update not applied: %+v", provider)
	}
	if provider.APIKey != "test-key" {
		t.Fatalf("omitted api_key must keep the stored value, got %q", provider.APIKey)
	}
}

func TestManagementUIServesHTMLAndUnknownRoute404(t *testing.T) {
	installStore(t, testDocument("http://unused"))
	raw, _ := json.Marshal(map[string]any{"Method": http.MethodGet, "Path": resourceBase + resourceUI})
	out, err := handleManagement(raw)
	if err != nil {
		t.Fatalf("handleManagement: %v", err)
	}
	var env struct {
		Result struct {
			Body    []byte              `json:"Body"`
			Headers map[string][]string `json:"Headers"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatalf("bad envelope: %v", err)
	}
	if !strings.Contains(string(env.Result.Body), "<html") || !strings.Contains(strings.Join(env.Result.Headers["Content-Security-Policy"], ""), "default-src 'none'") {
		t.Fatalf("ui not served with a strict CSP")
	}

	status, _ := managementCall(t, http.MethodGet, managementBase+"/missing", nil)
	if status != http.StatusNotFound {
		t.Fatalf("unknown route status %d", status)
	}
}

func TestPutConfigRejectsUnknownFields(t *testing.T) {
	installStore(t, testDocument("http://unused"))
	raw := map[string]any{"Method": http.MethodPut, "Path": managementBase + routeState, "Body": []byte(`{"enabled":true,"bogus":1}`)}
	request, _ := json.Marshal(raw)
	out, err := handleManagement(request)
	if err != nil {
		t.Fatalf("handleManagement: %v", err)
	}
	var env struct {
		Result struct {
			StatusCode int `json:"StatusCode"`
		} `json:"result"`
	}
	_ = json.Unmarshal(out, &env)
	if env.Result.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown field accepted: status %d", env.Result.StatusCode)
	}
}

// The upstream id must come from the declaration of the provider that serves the
// model, not from whichever declaration happens to be listed first.
func TestForwardUsesServingProviderUpstreamID(t *testing.T) {
	var gotModel, gotHost string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		var m map[string]any
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &m)
		gotModel, _ = m["model"].(string)
		_, _ = w.Write([]byte(`{"answers":{}}`))
	}))
	defer srv.Close()

	doc := configDocument{
		Enabled: true,
		Providers: []providerConfig{
			{ID: "low", BaseURL: srv.URL, APIKey: "low-key", Priority: 1},
			{ID: "high", BaseURL: srv.URL, APIKey: "high-key", Priority: 9},
		},
		Models: []modelConfig{
			// Declared low first on purpose: the high provider must still win.
			{ID: "shared", Provider: "low", UpstreamID: "upstream-low"},
			{ID: "shared", Provider: "high", UpstreamID: "upstream-high"},
		},
	}
	body := strings.Replace(systemOneBody, `"model":"pplx-decider"`, `"model":"shared"`, 1)
	if _, status, err := forward(context.Background(), doc, "", []byte(body)); err != nil || status != 200 {
		t.Fatalf("forward: status=%d err=%v", status, err)
	}
	if gotModel != "upstream-high" {
		t.Fatalf("upstream id came from the wrong declaration: %q", gotModel)
	}
	_ = gotHost
}

func TestPickProviderPrefersDeclaredProvider(t *testing.T) {
	doc := testDocument("http://unused")
	model, _ := doc.resolve("typesafe/jev-1.14")
	provider, _, ok := pickProvider(doc, model)
	if !ok || provider.ID != "typesafe" {
		t.Fatalf("model did not use its declared provider: %+v", provider)
	}
}

// A model declared on two providers is served by the higher-priority keyed one.
func TestPickProviderChoosesHighestPriorityKeyedProvider(t *testing.T) {
	doc := configDocument{
		Enabled: true,
		Providers: []providerConfig{
			{ID: "low", BaseURL: "https://low.test", APIKey: "low-key", Priority: 1},
			{ID: "high", BaseURL: "https://high.test", APIKey: "high-key", Priority: 9},
		},
		Models: []modelConfig{
			{ID: "shared", Provider: "low", UpstreamID: "shared-upstream"},
			{ID: "shared", Provider: "high", UpstreamID: "shared-upstream"},
		},
	}
	model, ok := doc.resolve("shared")
	if !ok {
		t.Fatal("shared model not resolved")
	}
	provider, _, ok := pickProvider(doc, model)
	if !ok || provider.ID != "high" {
		t.Fatalf("priority did not select the high provider: %+v", provider)
	}

	// An unkeyed higher-priority provider must be skipped, not attempted.
	doc.Providers[1].APIKey = ""
	if provider, _, ok = pickProvider(doc, model); !ok || provider.ID != "low" {
		t.Fatalf("unkeyed provider was not skipped: %+v", provider)
	}
}

func TestRegisterModelsPublishesSharedModelOnceUnderServingProvider(t *testing.T) {
	doc := configDocument{
		Enabled: true,
		Providers: []providerConfig{
			{ID: "low", BaseURL: "https://low.test", APIKey: "low-key", Priority: 1},
			{ID: "high", BaseURL: "https://high.test", APIKey: "high-key", Priority: 9},
		},
		Models: []modelConfig{
			{ID: "shared", Provider: "low"},
			{ID: "shared", Provider: "high"},
		},
	}
	installStore(t, doc)
	raw, err := registerModels([]byte(`{"multi_provider_models":true}`))
	if err != nil {
		t.Fatalf("registerModels: %v", err)
	}
	var env struct {
		Result pluginapi.ModelRegistrationResponse `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("bad envelope: %v", err)
	}
	if len(env.Result.Registrations) != 1 || env.Result.Registrations[0].Provider != "high" {
		t.Fatalf("shared model not published once under the serving provider: %+v", env.Result.Registrations)
	}
	if len(env.Result.Registrations[0].Models) != 1 {
		t.Fatalf("shared model published more than once: %+v", env.Result.Registrations[0].Models)
	}
}

func TestDecodeConfigRejectsUnknownKey(t *testing.T) {
	if _, _, err := decodeConfig([]byte("enabled: true\ntimeout_secondz: 5\n")); err == nil {
		t.Fatal("typo key accepted")
	}
	if _, legacy, err := decodeConfig([]byte("enabled: true\nupstream_url: https://x\nmodels:\n  m: ''\n")); err != nil || legacy.Models["m"] != "" {
		t.Fatalf("legacy config rejected: %v %+v", err, legacy)
	}
}

func TestOrderedProvidersByPriority(t *testing.T) {
	doc := testDocument("http://unused")
	order := doc.orderedProviders()
	if len(order) != 2 || order[0].ID != "openrouter" || order[1].ID != "typesafe" {
		t.Fatalf("priority order wrong: %+v", order)
	}
}

func TestSafeHandleRecoversPanic(t *testing.T) {
	raw, err := safeHandle(func(string, []byte) ([]byte, error) { panic("boom") }, "model.route", nil)
	if err == nil || raw != nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("panic not converted: raw=%s err=%v", raw, err)
	}
}

func BenchmarkRouteModelNonDecision1MiB(b *testing.B) {
	path := filepath.Join(b.TempDir(), "state.json")
	s := newStore()
	if err := s.configure(path, testDocument("http://unused")); err != nil {
		b.Fatal(err)
	}
	currentStore.Store(s)
	currentConfig.Store(pluginConfig{Enabled: true})
	raw := bigUnparseableRoute("claude-opus-4-9")
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := routeModel(raw); err != nil {
			b.Fatal(err)
		}
	}
}
