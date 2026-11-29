package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
		{"identity alias", "openai", "typesafe/jev-1.14", systemOneBody, true},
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
