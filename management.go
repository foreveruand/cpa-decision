package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	managementBase = "/v0/management/plugins/" + pluginIdentifier
	resourceBase   = "/v0/resource/plugins/" + pluginIdentifier
	resourceUI     = "/ui"
)

const (
	routeState     = "/state"
	routeProviders = "/providers"
	routeModels    = "/models"
	routeAliases   = "/aliases"
)

// managementRoute is one endpoint the plugin serves. The host fills in the handler;
// the plugin only declares method, path and description.
type managementRoute struct {
	method, path, description string
}

// managementRoutes deliberately avoid /config. The host registers the real gin
// routes GET/PUT/PATCH /v0/management/plugins/:id/config, and plugin management
// routes only run from engine.NoRoute, so a plugin route at that path would never
// be reached and the host would write our payload into plugins.configs.<id>.
var managementRoutes = []managementRoute{
	{http.MethodGet, routeState, "Read the decision provider, model and alias configuration"},
	{http.MethodPut, routeState, "Replace the decision provider, model and alias configuration"},
	{http.MethodGet, routeProviders, "List configured upstream providers"},
	{http.MethodGet, routeModels, "List decision models"},
	{http.MethodGet, routeAliases, "List decision model aliases"},
}

type rpcManagementRegistrationRequest struct {
	Plugin           pluginapi.Metadata `json:"Plugin"`
	BasePath         string             `json:"BasePath"`
	ResourceBasePath string             `json:"ResourceBasePath"`
}

func registerManagement(raw []byte) ([]byte, error) {
	var req rpcManagementRegistrationRequest
	if len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &req)
	}
	// BasePath is the host's management prefix (/v0/management); plugin routes are
	// namespaced under it as /plugins/<id>. The host strips the prefix and re-adds it.
	base := strings.TrimRight(strings.TrimSpace(req.BasePath), "/")
	if base == "" {
		base = "/v0/management"
	}
	base += "/plugins/" + pluginIdentifier
	resources := strings.TrimRight(strings.TrimSpace(req.ResourceBasePath), "/")
	if resources == "" {
		resources = resourceBase
	}

	resp := pluginapi.ManagementRegistrationResponse{
		Resources: []pluginapi.ResourceRoute{
			{Path: resources + resourceUI, Menu: "Decision models", Description: "Configure providers, models and aliases for System One decision models"},
		},
	}
	for _, route := range managementRoutes {
		resp.Routes = append(resp.Routes, pluginapi.ManagementRoute{
			Method:      route.method,
			Path:        base + route.path,
			Description: route.description,
		})
	}
	return okEnvelope(resp)
}

// managementRequest and managementResponse mirror pluginapi.ManagementRequest /
// ManagementResponse; they exist so responses carry the JSON tag names the host reads.
type managementRequest struct {
	Method  string              `json:"Method"`
	Path    string              `json:"Path"`
	Headers http.Header         `json:"Headers"`
	Query   map[string][]string `json:"Query"`
	Body    []byte              `json:"Body"`
}

type managementResponse struct {
	StatusCode int         `json:"StatusCode,omitempty"`
	Headers    http.Header `json:"Headers,omitempty"`
	Body       []byte      `json:"Body,omitempty"`
}

func handleManagement(raw []byte) ([]byte, error) {
	var req managementRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, fmt.Errorf("parse management request: %w", err)
	}
	path := strings.TrimRight(req.Path, "/")
	if path == "" {
		path = req.Path
	}

	if req.Method == http.MethodGet && path == resourceBase+resourceUI {
		return okEnvelope(managementResponse{
			StatusCode: http.StatusOK,
			Headers: http.Header{
				"Content-Type":            []string{"text/html; charset=utf-8"},
				"Cache-Control":           []string{"no-store"},
				"Referrer-Policy":         []string{"no-referrer"},
				"X-Content-Type-Options":  []string{"nosniff"},
				"Content-Security-Policy": []string{"default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; img-src data:; base-uri 'none'; form-action 'none'; frame-ancestors 'self'"},
			},
			Body: []byte(uiHTML),
		})
	}

	suffix, ok := strings.CutPrefix(path, managementBase)
	if !ok {
		return okEnvelope(jsonError(http.StatusNotFound, "not_found", "unknown route: "+req.Method+" "+req.Path))
	}

	switch {
	case req.Method == http.MethodGet && suffix == routeState:
		payload := map[string]any{"config": publicDocument(activeDocument())}
		if message, recovery := storeIssues.snapshot(); message != "" {
			payload["store_error"] = map[string]string{"message": message, "recovered_to": recovery}
		}
		return okEnvelope(managementJSON(http.StatusOK, payload))
	case req.Method == http.MethodPut && suffix == routeState:
		return okEnvelope(putConfig(req))
	case req.Method == http.MethodGet && suffix == routeProviders:
		return okEnvelope(managementJSON(http.StatusOK, map[string]any{"providers": publicProviders(activeDocument())}))
	case req.Method == http.MethodGet && suffix == routeModels:
		return okEnvelope(managementJSON(http.StatusOK, map[string]any{"models": activeDocument().Models}))
	case req.Method == http.MethodGet && suffix == routeAliases:
		return okEnvelope(managementJSON(http.StatusOK, map[string]any{"aliases": activeDocument().Aliases}))
	default:
		return okEnvelope(jsonError(http.StatusNotFound, "not_found", "unknown route: "+req.Method+" "+req.Path))
	}
}

func putConfig(req managementRequest) managementResponse {
	body := bytes.TrimSpace(req.Body)
	if len(body) == 0 {
		return jsonError(http.StatusBadRequest, "invalid_config", "request body is required")
	}
	// Check which top-level keys were sent. PUT replaces the whole document, but a
	// payload that omits "enabled" must not silently switch routing off.
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(body, &keys); err != nil {
		return jsonError(http.StatusBadRequest, "invalid_config", "parse config: "+err.Error())
	}
	next := configDocument{Enabled: true}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&next); err != nil {
		return jsonError(http.StatusBadRequest, "invalid_config", "parse config: "+err.Error())
	}
	if _, sent := keys["enabled"]; !sent {
		next.Enabled = activeDocument().Enabled
	}
	s := loadedStore()
	if s == nil {
		return jsonError(http.StatusServiceUnavailable, "store_unavailable", "plugin store is not initialized")
	}
	saved, err := s.replace(next)
	if err != nil {
		return jsonError(http.StatusBadRequest, "invalid_config", err.Error())
	}
	return managementJSON(http.StatusOK, map[string]any{"config": publicDocument(saved)})
}

// publicDocument hides upstream API keys, which must never reach a browser.
func publicDocument(doc configDocument) map[string]any {
	providers := make([]map[string]any, 0, len(doc.Providers))
	for _, p := range doc.Providers {
		providers = append(providers, map[string]any{
			"id":              p.ID,
			"base_url":        p.BaseURL,
			"timeout_seconds": p.TimeoutSeconds,
			"priority":        p.Priority,
			"has_api_key":     p.APIKey != "",
		})
	}
	return map[string]any{
		"enabled":   doc.Enabled,
		"providers": providers,
		"models":    doc.Models,
		"aliases":   doc.Aliases,
	}
}

func publicProviders(doc configDocument) []map[string]any {
	providers := make([]map[string]any, 0, len(doc.Providers))
	for _, p := range doc.Providers {
		providers = append(providers, map[string]any{
			"id":              p.ID,
			"base_url":        p.BaseURL,
			"timeout_seconds": p.TimeoutSeconds,
			"priority":        p.Priority,
			"has_api_key":     p.APIKey != "",
		})
	}
	return providers
}

func jsonError(status int, code, message string) managementResponse {
	body, _ := json.Marshal(map[string]any{"error": map[string]string{"code": code, "message": message}})
	return managementResponse{
		StatusCode: status,
		Headers:    http.Header{"Content-Type": []string{"application/json"}},
		Body:       body,
	}
}

func managementJSON(status int, payload any) managementResponse {
	body, _ := json.Marshal(payload)
	return managementResponse{
		StatusCode: status,
		Headers:    http.Header{"Content-Type": []string{"application/json"}},
		Body:       body,
	}
}
