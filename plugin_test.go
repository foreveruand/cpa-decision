package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func testConfig(url string) pluginConfig {
	cfg := defaultConfig()
	cfg.UpstreamURL = url
	cfg.APIKey = "test-key"
	cfg.Models = map[string]string{
		"pplx-decider":      "perplexity/pplx-decider-v1.3:free",
		"typesafe/jev-1.14": "",
	}
	return cfg
}

const systemOneBody = `{"model":"pplx-decider","state":{"prompt":"x"},"questions":{"tier":{"type":"choice","instructions":"?","criteria":{"a":"A","b":"B"}}}}`

func TestRegistrationHasMetadataTheHostRequires(t *testing.T) {
	m := pluginRegistration().Metadata
	if m.Name == "" || m.Version == "" || m.Author == "" || m.GitHubRepository == "" {
		t.Fatalf("host rejects plugins without name/version/author/repository: %+v", m)
	}
}

func TestRouteModelClaimsOnlyConfiguredSystemOneRequests(t *testing.T) {
	currentConfig.Store(testConfig("http://unused"))
	cases := []struct {
		name, format, model, body string
		want                      bool
	}{
		{"system one", "openai", "pplx-decider", systemOneBody, true},
		{"identity model", "openai", "typesafe/jev-1.14", systemOneBody, true},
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
		var env struct {
			Result struct{ Handled bool } `json:"result"`
		}
		_ = json.Unmarshal(out, &env)
		if env.Result.Handled != tc.want {
			t.Errorf("%s: handled=%v want %v", tc.name, env.Result.Handled, tc.want)
		}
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

	body := strings.Replace(systemOneBody, `"model"`, `"stream":true,"model"`, 1)
	out, status, err := forward(context.Background(), testConfig(srv.URL), "", []byte(body))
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

func TestForwardKeepsUpstreamStatusAndNeverSwitchesModel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"slow down"}`))
	}))
	defer srv.Close()
	_, status, err := forward(context.Background(), testConfig(srv.URL), "", []byte(systemOneBody))
	if err == nil || status != http.StatusTooManyRequests {
		t.Fatalf("want 429 error, got status=%d err=%v", status, err)
	}
	if _, status, err = forward(context.Background(), testConfig(srv.URL), "", []byte(strings.Replace(systemOneBody, "pplx-decider", "nope", 1))); err == nil || status != http.StatusNotFound {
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
	currentConfig.Store(testConfig("http://unused"))
	out, err := routeModel(bigUnparseableRoute("claude-opus-4-9"))
	if err != nil {
		t.Fatalf("non-decision request must not touch the body: %v", err)
	}
	if handledOf(t, out) {
		t.Fatal("non-decision request claimed")
	}
}

func TestRouteModelDecisionRequestFromHostShape(t *testing.T) {
	currentConfig.Store(testConfig("http://unused"))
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

func TestLegacyAliasConfigKeysAccepted(t *testing.T) {
	cfg, err := decodeConfig([]byte("enabled: true\napi_key: k\nprovider_preference: [claude, codex]\ndisable_default_aliases: true\naliases:\n  opus: '^claude-opus-(\\d+)$'\nmodels:\n  pplx-decider: ''\n"))
	if err != nil {
		t.Fatalf("legacy keys rejected: %v", err)
	}
	if _, ok := cfg.upstreamModel("pplx-decider"); !ok || cfg.APIKey != "k" {
		t.Fatalf("config not loaded: %+v", cfg)
	}
}

func TestSafeHandleRecoversPanic(t *testing.T) {
	raw, err := safeHandle(func(string, []byte) ([]byte, error) { panic("boom") }, "model.route", nil)
	if err == nil || raw != nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("panic not converted: raw=%s err=%v", raw, err)
	}
}

func BenchmarkRouteModelNonDecision1MiB(b *testing.B) {
	currentConfig.Store(testConfig("http://unused"))
	raw := bigUnparseableRoute("claude-opus-4-9")
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := routeModel(raw); err != nil {
			b.Fatal(err)
		}
	}
}
