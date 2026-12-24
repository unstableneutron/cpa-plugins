package main

import (
	"slices"
	"strings"
	"testing"
)

func transcriptionConfig(t *testing.T, yaml string) pluginConfig {
	t.Helper()
	cfg, err := parseConfig([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestTranscriptionConfigDefaults(t *testing.T) {
	for _, raw := range []string{"", "# no overrides\n", "{}", "enabled: true\npriority: 2"} {
		cfg := transcriptionConfig(t, raw)
		if cfg.DefaultModel != "gpt-6.3-astra" || cfg.Endpoint != "/v1/responses" || len(cfg.FallbackModels) != 0 || cfg.ServiceTier != "" {
			t.Fatalf("unexpected default routing: %+v", cfg)
		}
		for _, word := range []string{"verbatim", "Vietnamese", "English", "technical"} {
			if !strings.Contains(cfg.Prompt, word) {
				t.Errorf("prompt missing %q: %s", word, cfg.Prompt)
			}
		}
	}
}

func TestTranscriptionConfigOverrides(t *testing.T) {
	cfg := transcriptionConfig(t, `
enabled: true
priority: -1
default_model: " my/gemini-4-neon "
fallback_models: [" gemini-3.5-flash-lite ", codex/gpt-6.3-astra, custom]
reasoning_effort: HIGH
service_tier: " Fast "
endpoint: /v1/chat/completions
prompt: |
  Custom prompt
  Second line
vocabulary: "  Việt Nam, API  "`)
	if cfg.DefaultModel != "my/gemini-4-neon" || !slices.Equal(cfg.FallbackModels, []string{"gemini-3.5-flash-lite", "codex/gpt-6.3-astra", "custom"}) || cfg.Endpoint != "/v1/chat/completions" || cfg.Prompt != "Custom prompt\nSecond line" || cfg.Vocabulary != "Việt Nam, API" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	for _, tc := range []struct{ model, effort, tier string }{
		{"my/gemini-4-neon", "high", ""},
		{"gemini-3.5-flash-lite", "minimal", ""},
		{"codex/gpt-6.3-astra", "low", "priority"},
		{"custom", "", "priority"},
	} {
		if effort, tier := cfg.modelSettings(tc.model); effort != tc.effort || tier != tc.tier {
			t.Errorf("%s: got effort %q tier %q, want %q %q", tc.model, effort, tier, tc.effort, tc.tier)
		}
	}
}

func TestInvalidTranscriptionConfig(t *testing.T) {
	for _, raw := range []string{
		"not a mapping", "default_model: [", "enabled: [secret-value]", "api_key: secret-value", "{}\n---\n{}",
		"endpoint: https://example.org/secret-value", "endpoint: /v1/audio/transcriptions", "endpoint: /v1/responses?secret-value",
		"default_model: whisper-1", "default_model: 'bad model'", "fallback_models: gemini", "fallback_models: [' ']",
		"fallback_models: [gpt-6.3-astra]", "fallback_models: [whisper-1]", "fallback_models: [other, ' other ']",
		"reasoning_effort: minimal", "reasoning_effort: secret-value", "service_tier: ultrafast", "vocabulary: [secret-value]",
	} {
		if _, err := parseConfig([]byte(raw)); err == nil || strings.Contains(err.Error(), "secret-value") {
			t.Errorf("config %q produced error %v, want a sanitized rejection", raw, err)
		}
	}
}
