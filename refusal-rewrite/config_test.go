package main

import (
	"slices"
	"strings"
	"testing"
	"time"
)

const routesConfig = `enabled: true
base-url: https://gateway.example/v1
backoff-ms: 0
model-routes:
  jb/deepseek-v4.1-flash-ultrafast: fireworks/deepseek-v4.1-flash-ultrafast
  jb/deepseek-v4.1-flash-stencil: deepseek/deepseek-v4.1-flash-stencil
  team/general: acme/general-1
`

func TestRoutePromptIdentity(t *testing.T) {
	cfg, err := parseConfig([]byte(`base-url: https://gateway.example/v1
model-routes:
  jb/code: company/coder
  jb/chat: other/chat-2
prompt-text: "{{MODEL_TEAM}}:{{MODEL_NAME}}"
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ alias, want string }{{"jb/code", "company:coder"}, {"jb/chat", "other:chat-2"}, {"jb/code", "company:coder"}} {
		model, err := cfg.upstreamModel(tc.alias)
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.engineFor(model).PromptText; got != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.alias, got, tc.want)
		}
	}
}

func TestModelRoutesResolveOnlyExactPublicModels(t *testing.T) {
	cfg, err := parseConfig([]byte(routesConfig))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"jb/deepseek-v4.1-flash-ultrafast", "jb/deepseek-v4.1-flash-stencil", "team/general"}; !slices.Equal(cfg.models, want) {
		t.Fatalf("models = %v, want %v", cfg.models, want)
	}
	for public, want := range map[string]string{
		"jb/deepseek-v4.1-flash-ultrafast": "fireworks/deepseek-v4.1-flash-ultrafast",
		"jb/deepseek-v4.1-flash-stencil":   "deepseek/deepseek-v4.1-flash-stencil",
		"team/general":                     "acme/general-1",
	} {
		if got, err := cfg.upstreamModel(public); err != nil || got != want {
			t.Errorf("upstreamModel(%q) = %q, %v, want %q", public, got, err, want)
		}
	}
	for _, model := range []string{
		"", " team/general", "Team/General", "team/general(high)", "general", "team/other",
		"acme/general-1", "fireworks/deepseek-v4.1-flash-ultrafast", providerID, defaultModel, defaultModelAliases[0],
	} {
		if got, err := cfg.upstreamModel(model); err == nil || got != "" {
			t.Errorf("upstreamModel(%q) = %q, %v, want an error", model, got, err)
		}
	}
}

func TestInvalidModelRoutes(t *testing.T) {
	const base = "base-url: https://gateway.example/v1\n"
	for name, tc := range map[string]struct{ config, want string }{
		"no base-url":             {"model-routes: {a: x}", "base-url"},
		"with model":              {base + "model: m\nmodel-routes: {a: x}", "combined"},
		"with default model":      {base + "model: " + defaultModel + "\nmodel-routes: {a: x}", "combined"},
		"with aliases":            {base + "model-routes: {a: x}\nmodel-aliases: [b]", "combined"},
		"with empty aliases":      {base + "model-routes: {a: x}\nmodel-aliases: []", "combined"},
		"null":                    {base + "model-routes:", "mapping"},
		"empty":                   {base + "model-routes: {}", "mapping"},
		"list":                    {base + "model-routes: [a, x]", "mapping"},
		"string":                  {base + "model-routes: " + testSecret, "mapping"},
		"numeric key":             {base + "model-routes: {5: x}", "string"},
		"numeric value":           {base + "model-routes: {a: 5}", "string"},
		"null value":              {base + "model-routes: {a: }", "string"},
		"nested value":            {base + "model-routes: {a: {b: " + testSecret + "}}", "string"},
		"merge key":               {base + "model-routes: {<<: {a: x}}", "string"},
		"empty key":               {base + "model-routes: {'': x}", "non-empty"},
		"empty value":             {base + "model-routes: {a: ''}", "non-empty"},
		"key with space":          {base + "model-routes: {'a ': x}", "whitespace"},
		"value with space":        {base + "model-routes: {a: '" + testSecret + " x'}", "whitespace"},
		"duplicate key":           {base + "model-routes: {a: x, a: y}", "public model IDs must be unique"},
		"duplicate key case":      {base + "model-routes: {team/a: x, Team/A: y}", "public model IDs must be unique"},
		"duplicate value":         {base + "model-routes: {a: x, b: x}", "upstream model IDs must be unique"},
		"duplicate value case":    {base + "model-routes: {a: org/x, b: Org/X}", "upstream model IDs must be unique"},
		"self route":              {base + "model-routes: {a: a}", "must not be public"},
		"self route case":         {base + "model-routes: {team/a: TEAM/A}", "must not be public"},
		"self route with suffix":  {base + "model-routes: {a: a(high)}", "must not be public"},
		"chain":                   {base + "model-routes: {a: b, b: x}", "must not be public"},
		"chain to an earlier key": {base + "model-routes: {b: x, a: B}", "must not be public"},
		"cycle":                   {base + "model-routes: {a: b, b: a}", "must not be public"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseConfig([]byte(tc.config))
			if err == nil || !strings.Contains(err.Error(), "model-routes") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want one about model-routes with %q", err, tc.want)
			}
			if strings.Contains(err.Error(), testSecret) {
				t.Fatalf("error quotes a configured value: %v", err)
			}
		})
	}
}

func TestRouteReasoningOverridesOnlyItsRoute(t *testing.T) {
	// route-reasoning comes first: key order must not matter.
	cfg, err := parseConfig([]byte(`route-reasoning:
  both: {reasoning-effort: high, reasoning-field: thinking_level}
  effort: {reasoning-effort: none}
  field: {reasoning-field: thinking_level}
  omit: {reasoning-effort: ""}
  empty: {}
base-url: https://gateway.example/v1
model-routes: {both: org/a, effort: org/b, field: org/c, omit: org/d, empty: org/e, plain: org/f}
reasoning-effort: medium
reasoning-field: effort_level
`))
	if err != nil {
		t.Fatal(err)
	}
	// The second pass catches an override leaking into the shared snapshot.
	for range 2 {
		for _, tc := range []struct{ public, effort, field string }{
			{"both", "high", "thinking_level"},
			{"effort", "none", "effort_level"},
			{"field", "medium", "thinking_level"},
			{"omit", "", "effort_level"},
			{"empty", "medium", "effort_level"},
			{"plain", "medium", "effort_level"},
		} {
			model, err := cfg.upstreamModel(tc.public)
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.engineFor(model); got.ReasoningEffort != tc.effort || got.ReasoningField != tc.field {
				t.Errorf("%s: effort, field = %q, %q, want %q, %q", tc.public, got.ReasoningEffort, got.ReasoningField, tc.effort, tc.field)
			}
		}
	}
}

func TestInvalidRouteReasoning(t *testing.T) {
	const routes = "base-url: https://gateway.example/v1\nmodel-routes: {team/a: org/x}\n"
	for name, tc := range map[string]struct{ config, want string }{
		"without routes":       {"route-reasoning: {team/a: {reasoning-effort: high}}", "model-routes"},
		"unknown route":        {routes + "route-reasoning: {" + testSecret + ": {reasoning-effort: high}}", "model-routes"},
		"route case":           {routes + "route-reasoning: {Team/A: {reasoning-effort: high}}", "model-routes"},
		"upstream ID":          {routes + "route-reasoning: {org/x: {reasoning-effort: high}}", "model-routes"},
		"duplicate route":      {routes + "route-reasoning: {team/a: {}, team/a: {}}", "unique"},
		"null":                 {routes + "route-reasoning:", "mapping"},
		"list":                 {routes + "route-reasoning: [team/a]", "mapping"},
		"null entry":           {routes + "route-reasoning: {team/a: }", "mapping"},
		"scalar entry":         {routes + "route-reasoning: {team/a: " + testSecret + "}", "mapping"},
		"credential":           {routes + "route-reasoning: {team/a: {api-key: " + testSecret + "}}", "only reasoning-effort"},
		"secret as setting":    {routes + "route-reasoning: {team/a: {" + testSecret + ": x}}", "only reasoning-effort"},
		"duplicate setting":    {routes + "route-reasoning: {team/a: {reasoning-effort: low, reasoning-effort: high}}", "duplicate"},
		"unsupported effort":   {routes + "route-reasoning: {team/a: {reasoning-effort: " + testSecret + "}}", "reasoning-effort"},
		"null effort":          {routes + "route-reasoning: {team/a: {reasoning-effort: }}", "reasoning-effort"},
		"numeric field":        {routes + "route-reasoning: {team/a: {reasoning-field: 5}}", "reasoning-field"},
		"blank field":          {routes + "route-reasoning: {team/a: {reasoning-field: ' '}}", "reasoning-field"},
		"effort without field": {routes + "reasoning-effort: ''\nreasoning-field: ''\nroute-reasoning: {team/a: {reasoning-effort: high}}", "reasoning-field"},
		"field is messages":    {routes + "route-reasoning: {team/a: {reasoning-field: messages}}", "reasoning-field"},
		"field is max_tokens":  {routes + "route-reasoning: {team/a: {reasoning-effort: '', reasoning-field: max_tokens}}", "reasoning-field"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseConfig([]byte(tc.config))
			if err == nil || !strings.HasPrefix(err.Error(), "route-reasoning ") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want one about route-reasoning with %q", err, tc.want)
			}
			if strings.Contains(err.Error(), testSecret) {
				t.Fatalf("error quotes a configured value: %v", err)
			}
		})
	}
}

func TestReasoningFieldMustNotCollide(t *testing.T) {
	if _, err := parseConfig([]byte("reasoning-field: model")); err == nil || !strings.Contains(err.Error(), "reasoning-field") {
		t.Fatalf("error = %v, want one naming reasoning-field", err)
	}
}

func TestWithoutRoutesEveryModelUsesConfiguredModel(t *testing.T) {
	for config, want := range map[string]string{
		"":                                    defaultModel,
		"model: acme/one\nmodel-aliases: [a]": "acme/one",
	} {
		cfg, err := parseConfig([]byte(config))
		if err != nil {
			t.Fatal(err)
		}
		for _, model := range []string{providerID, "a", "host-alias", ""} {
			if got, err := cfg.upstreamModel(model); err != nil || got != want {
				t.Errorf("config %q: upstreamModel(%q) = %q, %v, want %q", config, model, got, err, want)
			}
		}
	}
}

func TestTimeoutConfig(t *testing.T) {
	for name, tc := range map[string]struct {
		config                string
		attempt, total, stall time.Duration
	}{
		"defaults":               {"", 4 * time.Minute, 4 * time.Minute, time.Minute},
		"short attempt":          {"attempt-timeout-ms: 5000", 5 * time.Second, 4 * time.Minute, 5 * time.Second},
		"short attempt, total":   {"attempt-timeout-ms: 1000\ntotal-timeout-ms: 2000", time.Second, 2 * time.Second, time.Second},
		"disabled":               {"stall-timeout-ms: 0", 4 * time.Minute, 4 * time.Minute, 0},
		"disabled, short":        {"stall-timeout-ms: 0\nattempt-timeout-ms: 1000", time.Second, 4 * time.Minute, 0},
		"explicit":               {"stall-timeout-ms: 90000", 4 * time.Minute, 4 * time.Minute, 90 * time.Second},
		"explicit, same attempt": {"stall-timeout-ms: 1000\nattempt-timeout-ms: 1000", time.Second, 4 * time.Minute, time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := parseConfig([]byte(tc.config))
			if err != nil {
				t.Fatal(err)
			}
			if e := cfg.engine; e.AttemptTimeout != tc.attempt || e.TotalTimeout != tc.total || e.StallTimeout != tc.stall {
				t.Fatalf("attempt, total, stall = %v, %v, %v, want %v, %v, %v", e.AttemptTimeout, e.TotalTimeout, e.StallTimeout, tc.attempt, tc.total, tc.stall)
			}
		})
	}
	for _, config := range []string{
		"stall-timeout-ms: -1",
		"stall-timeout-ms: 9223372036854775807",
		"stall-timeout-ms: 1.5",
		"stall-timeout-ms: 60s",
		"stall-timeout-ms:",
		"stall-timeout-ms: 2000\nattempt-timeout-ms: 1000",
		"stall-timeout-ms: 3000\nattempt-timeout-ms: 1000\ntotal-timeout-ms: 2000",
	} {
		if _, err := parseConfig([]byte(config)); err == nil || !strings.Contains(err.Error(), "stall-timeout-ms") {
			t.Errorf("parseConfig(%q) error = %v, want one naming stall-timeout-ms", config, err)
		}
	}
}
