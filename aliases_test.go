package main

import (
	"testing"
	"time"
)

var sampleModels = []registeredModel{
	{"claude", "claude-opus-4-8"},
	{"claude", "claude-opus-5-5"},
	{"claude", "claude-opus-5-5-thinking"},
	{"claude", "claude-sonnet-5"},
	{"claude", "claude-sonnet-5-5"},
	{"antigravity", "claude-sonnet-5-5"},
	{"codex", "gpt-6-sol"},
	{"codex", "gpt-6.1-sol"},
	{"codex", "gpt-6.2-sol"},
	{"codex", "gpt-6.2-sol-mini"},
	{"codex", "gpt-6-luna"},
}

func aliasFor(t *testing.T, cfg pluginConfig, name string) compiledAlias {
	t.Helper()
	aliases, err := compileAliases(cfg)
	if err != nil {
		t.Fatal(err)
	}
	a, ok := aliases[name]
	if !ok {
		t.Fatalf("alias %q missing", name)
	}
	return a
}

func TestResolveAliasPicksNewestBaseModel(t *testing.T) {
	cfg := defaultConfig()
	cases := map[string]string{
		"opus":     "claude-opus-5-5", // not 4-8, not the -thinking variant
		"sonnet":   "claude-sonnet-5-5",
		"gpt-sol":  "gpt-6.2-sol", // not -mini
		"gpt-luna": "gpt-6-luna",  // a missing minor version counts as 0
	}
	for alias, want := range cases {
		got, ok := resolveAlias(aliasFor(t, cfg, alias), sampleModels, cfg.ProviderPreference)
		if !ok || got.id != want {
			t.Errorf("%s -> %v/%q, want %q", alias, ok, got.id, want)
		}
	}
	if _, ok := resolveAlias(aliasFor(t, cfg, "fable"), sampleModels, nil); ok {
		t.Error("fable resolved although no fable model is registered")
	}
}

func TestResolveAliasPrefersConfiguredProviderOnTie(t *testing.T) {
	got, _ := resolveAlias(aliasFor(t, defaultConfig(), "sonnet"), sampleModels, []string{"claude"})
	if got.provider != "claude" {
		t.Fatalf("tie went to %q, want claude", got.provider)
	}
	got, _ = resolveAlias(aliasFor(t, defaultConfig(), "sonnet"), sampleModels, []string{"antigravity", "claude"})
	if got.provider != "antigravity" {
		t.Fatalf("tie went to %q, want antigravity", got.provider)
	}
}

func TestAliasConfigOverridesAndDisables(t *testing.T) {
	cfg := defaultConfig()
	cfg.Aliases = map[string]string{"opus": "", "sol-old": `^gpt-6\.(1)-sol$`}
	aliases, err := compileAliases(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := aliases["opus"]; ok {
		t.Error("empty pattern did not disable the default opus alias")
	}
	got, ok := resolveAlias(aliases["sol-old"], sampleModels, nil)
	if !ok || got.id != "gpt-6.1-sol" {
		t.Errorf("custom alias -> %q", got.id)
	}
	cfg.Aliases = map[string]string{"bad": "("}
	if _, err := decodeConfig([]byte("aliases:\n  bad: \"(\"\n")); err == nil {
		t.Error("invalid alias regexp accepted")
	}
}

func TestRouteAliasTargetsProviderAndModel(t *testing.T) {
	saved := catalog
	defer func() { catalog = saved }()
	catalog = &modelCatalog{fetch: func() ([]registeredModel, error) { return sampleModels, nil }, ttl: time.Minute}

	resp, ok := routeAlias(defaultConfig(), "Opus")
	if !ok || resp.Target != "claude" || resp.TargetModel != "claude-opus-5-5" {
		t.Fatalf("route = %+v ok=%v", resp, ok)
	}
	if _, ok := routeAlias(defaultConfig(), "claude-opus-5-5"); ok {
		t.Fatal("a concrete model id must not be treated as an alias")
	}
}
