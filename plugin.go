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
	pluginVersion    = "0.1.0"
	// Schema 6 is the newest contract this plugin relies on; it keeps raw JSON
	// bodies and does not opt into per-chunk stream interception at all.
	pluginSchemaVersion uint32 = 6
	defaultUpstreamURL         = "https://openrouter.ai/api/v1/systemone"
	maxResponseBytes           = 4 << 20
)

// pluginConfig is the plugins.configs.decision block of config.yaml.
type pluginConfig struct {
	Enabled        bool   `yaml:"enabled"`
	UpstreamURL    string `yaml:"upstream_url"`
	APIKey         string `yaml:"api_key"`
	TimeoutSeconds int    `yaml:"timeout_seconds"`
	// Models maps the model id clients send to the upstream model id.
	// An empty value forwards the client id unchanged.
	Models map[string]string `yaml:"models"`
	// Aliases adds or overrides family aliases (alias -> regexp over model ids;
	// capture groups are version components). An empty pattern disables a default alias.
	Aliases map[string]string `yaml:"aliases"`
	// DisableDefaultAliases turns off the built-in opus/sonnet/haiku/fable/gpt-* aliases.
	DisableDefaultAliases bool `yaml:"disable_default_aliases"`
	// ProviderPreference breaks ties when several providers serve the same newest model.
	ProviderPreference []string `yaml:"provider_preference"`
}

var currentConfig atomic.Value

func loadedConfig() pluginConfig {
	if cfg, ok := currentConfig.Load().(pluginConfig); ok {
		return cfg
	}
	return defaultConfig()
}

func defaultConfig() pluginConfig {
	return pluginConfig{
		Enabled:            true,
		UpstreamURL:        defaultUpstreamURL,
		TimeoutSeconds:     30,
		ProviderPreference: []string{"claude", "codex"},
	}
}

func decodeConfig(raw []byte) (pluginConfig, error) {
	cfg := defaultConfig()
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			return pluginConfig{}, err
		}
	}
	cfg.UpstreamURL = strings.TrimSpace(cfg.UpstreamURL)
	if cfg.UpstreamURL == "" {
		cfg.UpstreamURL = defaultUpstreamURL
	}
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	if cfg.TimeoutSeconds <= 0 {
		cfg.TimeoutSeconds = 30
	}
	if _, err := compileAliases(cfg); err != nil {
		return pluginConfig{}, err
	}
	return cfg, nil
}

// upstreamModel resolves a client model id; ok is false for models this plugin does not serve.
func (c pluginConfig) upstreamModel(model string) (string, bool) {
	model = strings.TrimSpace(model)
	if model == "" || c.Models == nil {
		return "", false
	}
	target, ok := c.Models[model]
	if !ok {
		return "", false
	}
	if strings.TrimSpace(target) == "" {
		target = model
	}
	return strings.TrimSpace(target), true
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

type rpcModelRouteRequest struct {
	pluginapi.ModelRouteRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

func handleMethod(method string, request []byte) ([]byte, error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		if err := configure(request); err != nil {
			return nil, err
		}
		return okEnvelope(pluginRegistration())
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
	cfg, err := decodeConfig(req.ConfigYAML)
	if err != nil {
		return err
	}
	currentConfig.Store(cfg)
	return nil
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
				{Name: "upstream_url", Type: pluginapi.ConfigFieldTypeString, Description: "System One endpoint (default OpenRouter /api/v1/systemone)."},
				{Name: "api_key", Type: pluginapi.ConfigFieldTypeString, Description: "Upstream API key."},
				{Name: "timeout_seconds", Type: pluginapi.ConfigFieldTypeInteger, Description: "Upstream request timeout."},
				{Name: "models", Type: pluginapi.ConfigFieldTypeObject, Description: "Decision models: client id -> upstream id (empty = same)."},
				{Name: "aliases", Type: pluginapi.ConfigFieldTypeObject, Description: "Family aliases: alias -> regexp; the newest registered model wins."},
				{Name: "disable_default_aliases", Type: pluginapi.ConfigFieldTypeBoolean, Description: "Turn off the built-in opus/sonnet/haiku/fable/gpt-* aliases."},
				{Name: "provider_preference", Type: pluginapi.ConfigFieldTypeArray, Description: "Provider order for ties (default claude, codex)."},
			},
		},
		Capabilities: registrationCapability{
			ModelRouter:           true,
			Executor:              true,
			ExecutorModelScope:    string(pluginapi.ExecutorModelScopeStatic),
			ExecutorInputFormats:  []string{"openai"},
			ExecutorOutputFormats: []string{"openai"},
		},
	}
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

func routeModel(raw []byte) ([]byte, error) {
	var req rpcModelRouteRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	cfg := loadedConfig()
	if !cfg.Enabled {
		return okEnvelope(pluginapi.ModelRouteResponse{Handled: false})
	}
	if resp, ok := routeAlias(cfg, req.RequestedModel); ok {
		return okEnvelope(resp)
	}
	if !strings.EqualFold(strings.TrimSpace(req.SourceFormat), "openai") {
		return okEnvelope(pluginapi.ModelRouteResponse{Handled: false})
	}
	if _, ok := cfg.upstreamModel(req.RequestedModel); !ok || !isSystemOneBody(req.Body) {
		return okEnvelope(pluginapi.ModelRouteResponse{Handled: false})
	}
	return okEnvelope(pluginapi.ModelRouteResponse{
		Handled:    true,
		TargetKind: pluginapi.ModelRouteTargetSelf,
		Reason:     "system_one_decision",
	})
}

var httpClient = &http.Client{}

func execute(raw []byte) ([]byte, error) {
	var req rpcExecutorRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	cfg := loadedConfig()
	body := req.OriginalRequest
	if len(body) == 0 {
		body = req.Payload
	}
	payload, status, err := forward(context.Background(), cfg, req.Model, body)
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
func forward(ctx context.Context, cfg pluginConfig, requestedModel string, body []byte) ([]byte, int, error) {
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
	upstream, ok := cfg.upstreamModel(clientModel)
	if !ok {
		return nil, http.StatusNotFound, fmt.Errorf("decision model %q is not configured", clientModel)
	}
	if cfg.APIKey == "" {
		return nil, http.StatusServiceUnavailable, fmt.Errorf("decision plugin has no api_key configured")
	}
	modelJSON, _ := json.Marshal(upstream)
	request["model"] = modelJSON
	delete(request, "stream")
	outBody, err := json.Marshal(request)
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}

	ctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.TimeoutSeconds)*time.Second)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.UpstreamURL, bytes.NewReader(outBody))
	if err != nil {
		return nil, http.StatusInternalServerError, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+cfg.APIKey)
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
