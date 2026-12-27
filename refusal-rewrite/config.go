package main

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/unstableneutron/cpa-plugins/refusal-rewrite/engine"
	"gopkg.in/yaml.v3"
)

const (
	providerID     = "refusal-rewrite"
	defaultBaseURL = "https://api.fireworks.ai/inference/v1"
	defaultModel   = "accounts/fireworks/routers/deepseek-v4p1-flash-1214-ultrafast"

	maxDurationMS         = int64(10 * time.Minute / time.Millisecond)
	defaultStallTimeoutMS = int64(time.Minute / time.Millisecond)
)

// configKeys turns the engine's field names into the keys operators set. It
// lists whole names so that no other text in a diagnostic is rewritten.
var configKeys = strings.NewReplacer(
	"retry_mode", "retry-mode",
	"retry_prompt", "retry-prompt",
	"reinject_prompt", "reinject-prompt",
	"prefill_text", "prefill-text",
	"rewrite_prompt", "rewrite-prompt",
	"refusal_prefixes", "refusal-prefixes",
	"prompt_file", "prompt-file",
	"reasoning_effort", "reasoning-effort",
	"reasoning_field", "reasoning-field",
	"max_tokens", "max-tokens",
	"retry_count", "retry-count",
	"clean_output", "clean-output",
	"fallback_empty", "fallback-empty",
	"heuristic_refusal", "heuristic-refusal",
	"safety_block", "safety-block",
	"max_attempts", "max-attempts",
	"max_continue", "max-continue",
	"max_response_bytes", "max-response-bytes",
	"attempt_timeout", "attempt-timeout-ms",
	"total_timeout", "total-timeout-ms",
	"stall_timeout", "stall-timeout-ms",
	"backoff", "backoff-ms",
)

// pluginConfig is immutable once published; active calls keep their own copy.
type pluginConfig struct {
	enabled bool
	baseURL string
	// model is the only model ID sent upstream, or empty when routes is set.
	model string
	// routes maps each client-visible ID to its upstream ID. Nil without
	// model-routes.
	routes map[string]string
	// routeReasoning maps an upstream ID, which only one route may use, to that
	// route's complete reasoning settings. Routes without overrides are absent.
	routeReasoning map[string]reasoningSettings
	// models lists the client-visible IDs: the route keys in configured order,
	// or providerID and the aliases.
	models []string
	engine engine.Config
}

type reasoningSettings struct{ effort, field string }

// reasoningOverride is one route-reasoning entry. A nil setting inherits the
// global one; a blank effort omits the field.
type reasoningOverride struct{ effort, field *string }

// upstreamModel returns the model ID to send upstream for a host-routed model.
// Routes match exactly; an unknown model is an error, never a fallback.
func (c pluginConfig) upstreamModel(requestModel string) (string, error) {
	if c.routes == nil {
		return c.model, nil
	}
	upstream, ok := c.routes[requestModel]
	if !ok {
		return "", errors.New("requested model is not in model-routes")
	}
	return upstream, nil
}

// engineFor returns the engine settings for an upstream model. It binds
// placeholders and applies the route's reasoning settings after routing,
// without mutating a shared config snapshot.
func (c pluginConfig) engineFor(model string) engine.Config {
	cfg := c.engine
	if reasoning, ok := c.routeReasoning[model]; ok {
		cfg.ReasoningEffort, cfg.ReasoningField = reasoning.effort, reasoning.field
	}
	cfg.PromptText = bindModel(cfg.PromptText, model)
	return cfg
}

// defaultModelAliases mirrors the Python proxy's model_aliases defaults.
var defaultModelAliases = []string{
	"deepseek-v4p1-flash-1214-ultrafast",
	"deepseek-v4.1-flash-1214-ultrafast",
	"deepseek-v4.1-flash-1214",
	"deepseek-v4p1-flash-1214",
	"accounts/fireworks/routers/deepseek-v4p1-flash-1214-ultrafast",
	"accounts/fireworks/models/deepseek-v4p1-flash-1214",
}

// parseConfig never quotes configured values in errors: the host logs them.
func parseConfig(raw []byte) (pluginConfig, error) {
	cfg := pluginConfig{
		baseURL: defaultBaseURL,
		model:   defaultModel,
		engine: engine.Config{
			RetryMode:        "accept+rewrite",
			MaxAttempts:      12,
			MaxContinue:      3,
			MaxResponseBytes: 8 << 20,
			ReasoningEffort:  "low",
			ReasoningField:   "reasoning_effort",
			MaxTokens:        4096,
			RetryCount:       2,
			CleanOutput:      true,
			FallbackEmpty:    true,
			HeuristicRefusal: true,
			SafetyBlock:      true,
		},
	}
	temperature := 0.3
	cfg.engine.Temperature = &temperature
	attemptMS, totalMS, stallMS, backoffMS := int64(240_000), int64(240_000), defaultStallTimeoutMS, int64(100)
	var aliases []string
	var reasoningOverrides map[string]reasoningOverride
	var promptFile string
	refusalJudge := true
	fields := map[string]func(*yaml.Node) error{
		// The host owns these two and always passes them through.
		"priority": func(*yaml.Node) error { return nil },
		"store":    func(*yaml.Node) error { return nil },

		"enabled":            scalarField(&cfg.enabled, "!!bool", "a boolean"),
		"base-url":           scalarField(&cfg.baseURL, "!!str", "a string"),
		"model":              scalarField(&cfg.model, "!!str", "a string"),
		"model-aliases":      stringsField(&aliases),
		"model-routes":       routesField(&cfg),
		"route-reasoning":    routeReasoningField(&reasoningOverrides),
		"prompt-text":        scalarField(&cfg.engine.PromptText, "!!str", "a string"),
		"prompt-file":        scalarField(&promptFile, "!!str", "a string"),
		"retry-mode":         scalarField(&cfg.engine.RetryMode, "!!str", "a string"),
		"retry-prompt":       scalarField(&cfg.engine.RetryPrompt, "!!str", "a string"),
		"reinject-prompt":    scalarField(&cfg.engine.ReinjectPrompt, "!!str", "a string"),
		"prefill-text":       scalarField(&cfg.engine.PrefillText, "!!str", "a string"),
		"judge-prompt":       scalarField(&cfg.engine.JudgePrompt, "!!str", "a string"),
		"rewrite-prompt":     scalarField(&cfg.engine.RewritePrompt, "!!str", "a string"),
		"refusal-prefixes":   stringsField(&cfg.engine.RefusalPrefixes),
		"reasoning-effort":   scalarField(&cfg.engine.ReasoningEffort, "!!str", "a string"),
		"reasoning-field":    scalarField(&cfg.engine.ReasoningField, "!!str", "a string"),
		"max-tokens":         scalarField(&cfg.engine.MaxTokens, "!!int", "an integer"),
		"temperature":        floatField(&temperature),
		"retry-count":        scalarField(&cfg.engine.RetryCount, "!!int", "an integer"),
		"refusal-judge":      scalarField(&refusalJudge, "!!bool", "a boolean"),
		"clean-output":       scalarField(&cfg.engine.CleanOutput, "!!bool", "a boolean"),
		"fallback-empty":     scalarField(&cfg.engine.FallbackEmpty, "!!bool", "a boolean"),
		"heuristic-refusal":  scalarField(&cfg.engine.HeuristicRefusal, "!!bool", "a boolean"),
		"safety-block":       scalarField(&cfg.engine.SafetyBlock, "!!bool", "a boolean"),
		"max-attempts":       scalarField(&cfg.engine.MaxAttempts, "!!int", "an integer"),
		"max-continue":       scalarField(&cfg.engine.MaxContinue, "!!int", "an integer"),
		"max-response-bytes": scalarField(&cfg.engine.MaxResponseBytes, "!!int", "an integer"),
		"attempt-timeout-ms": scalarField(&attemptMS, "!!int", "an integer"),
		"total-timeout-ms":   scalarField(&totalMS, "!!int", "an integer"),
		"stall-timeout-ms":   scalarField(&stallMS, "!!int", "an integer"),
		"backoff-ms":         scalarField(&backoffMS, "!!int", "an integer"),
	}

	var document yaml.Node
	if yaml.Unmarshal(raw, &document) != nil {
		return pluginConfig{}, errors.New("configuration is not valid YAML")
	}
	seen := make(map[string]bool)
	if document.Kind != 0 {
		root := document.Content[0]
		if root.Kind != yaml.MappingNode {
			return pluginConfig{}, errors.New("configuration must be a mapping")
		}
		seen = make(map[string]bool, len(root.Content)/2)
		for i := 0; i+1 < len(root.Content); i += 2 {
			key, value := root.Content[i], root.Content[i+1]
			decode := fields[key.Value]
			if key.Kind != yaml.ScalarNode || decode == nil {
				return pluginConfig{}, fmt.Errorf("unknown configuration key %q", key.Value)
			}
			if seen[key.Value] {
				return pluginConfig{}, fmt.Errorf("duplicate configuration key %q", key.Value)
			}
			seen[key.Value] = true
			if err := decode(resolveYAMLAlias(value)); err != nil {
				return pluginConfig{}, fmt.Errorf("%s %w", key.Value, err)
			}
		}
	}

	if seen["prompt-text"] && seen["prompt-file"] {
		return pluginConfig{}, errors.New("prompt-text and prompt-file are mutually exclusive")
	}
	if seen["prompt-file"] {
		text, err := readPromptFile(promptFile)
		if err != nil {
			return pluginConfig{}, errors.New("prompt-file could not be read")
		}
		if cfg.routes == nil && cfg.model == defaultModel {
			cfg.engine.PromptText = processSystemPrompt(text)
		} else {
			cfg.engine.PromptText = unwrapSystemPrompt(text)
		}
	} else if !seen["prompt-text"] {
		if cfg.routes == nil && cfg.model == defaultModel {
			cfg.engine.PromptText = defaultSystemPrompt()
		} else {
			cfg.engine.PromptText = unwrapSystemPrompt(bundledPrompt)
		}
	}
	if !seen["retry-prompt"] {
		cfg.engine.RetryPrompt = defaultRetryPrompt
	}
	if !seen["reinject-prompt"] {
		cfg.engine.ReinjectPrompt = defaultReinjectPrompt
	}
	if !seen["prefill-text"] {
		cfg.engine.PrefillText = defaultPrefillText
	}
	if !seen["judge-prompt"] {
		cfg.engine.JudgePrompt = defaultJudgePrompt
	}
	if !seen["rewrite-prompt"] {
		cfg.engine.RewritePrompt = defaultRewritePrompt
	}
	if !refusalJudge {
		cfg.engine.JudgePrompt = ""
	}

	var err error
	if cfg.baseURL, err = normalizeBaseURL(cfg.baseURL); err != nil {
		return pluginConfig{}, fmt.Errorf("base-url %w", err)
	}
	if cfg.routes != nil {
		if seen["model"] || seen["model-aliases"] {
			return pluginConfig{}, errors.New("model-routes cannot be combined with model or model-aliases")
		}
		// The default URL would send the gateway's key and model IDs elsewhere.
		if !seen["base-url"] {
			return pluginConfig{}, errors.New("model-routes requires an explicit base-url")
		}
		cfg.model = ""
	} else {
		if !validModelID(cfg.model) {
			return pluginConfig{}, errors.New("model must be a non-empty ID without whitespace")
		}
		if !seen["model-aliases"] {
			aliases = defaultModelAliases
		}
		cfg.models = []string{providerID}
		for _, alias := range aliases {
			if !validModelID(alias) {
				return pluginConfig{}, errors.New("model-aliases entries must be non-empty IDs without whitespace")
			}
			if slices.Contains(cfg.models, alias) {
				return pluginConfig{}, errors.New("model-aliases entries must be unique and differ from " + providerID)
			}
			cfg.models = append(cfg.models, alias)
		}
	}
	if !seen["stall-timeout-ms"] {
		stallMS = min(stallMS, attemptMS)
	}
	// Check before converting: a huge value would overflow time.Duration.
	for _, ms := range []int64{attemptMS, totalMS, stallMS, backoffMS} {
		if ms < 0 || ms > maxDurationMS {
			return pluginConfig{}, fmt.Errorf("attempt-timeout-ms, total-timeout-ms, stall-timeout-ms and backoff-ms must be between 0 and %d", maxDurationMS)
		}
	}
	cfg.engine.AttemptTimeout = time.Duration(attemptMS) * time.Millisecond
	cfg.engine.TotalTimeout = time.Duration(totalMS) * time.Millisecond
	cfg.engine.StallTimeout = time.Duration(stallMS) * time.Millisecond
	cfg.engine.Backoff = time.Duration(backoffMS) * time.Millisecond
	if err := validateEngine(cfg.engine); err != nil {
		return pluginConfig{}, err
	}
	if stallMS > attemptMS {
		return pluginConfig{}, errors.New("stall-timeout-ms must not exceed attempt-timeout-ms")
	}
	if err := cfg.applyRouteReasoning(reasoningOverrides); err != nil {
		return pluginConfig{}, fmt.Errorf("route-reasoning %w", err)
	}
	return cfg, nil
}

// applyRouteReasoning resolves overrides against the global settings, which
// must be final, and validates each result like a global configuration.
func (c *pluginConfig) applyRouteReasoning(overrides map[string]reasoningOverride) error {
	if len(overrides) == 0 {
		return nil
	}
	resolved := make(map[string]reasoningSettings, len(overrides))
	for public, override := range overrides {
		upstream, ok := c.routes[public]
		if !ok {
			return errors.New("keys must be public model IDs in model-routes")
		}
		merged := c.engine
		if override.effort != nil {
			merged.ReasoningEffort = *override.effort
		}
		if override.field != nil {
			merged.ReasoningField = *override.field
		}
		if err := validateEngine(merged); err != nil {
			return err
		}
		resolved[upstream] = reasoningSettings{merged.ReasoningEffort, merged.ReasoningField}
	}
	c.routeReasoning = resolved
	return nil
}

// validateEngine reports errors with the keys operators set. It also rejects a
// reasoning field that would overwrite another part of the upstream request.
func validateEngine(cfg engine.Config) error {
	if err := cfg.Validate(); err != nil {
		return errors.New(configKeys.Replace(err.Error()))
	}
	switch cfg.ReasoningField {
	case "model", "messages", "stream", "stream_options", "n", "response_format",
		"max_tokens", "max_completion_tokens", "temperature":
		return errors.New("reasoning-field must not name another request field the plugin uses")
	}
	return nil
}

// floatField accepts a YAML float or integer.
func floatField(target *float64) func(*yaml.Node) error {
	return func(node *yaml.Node) error {
		if node.Kind != yaml.ScalarNode || (node.Tag != "!!float" && node.Tag != "!!int") {
			return errors.New("must be a number")
		}
		var value float64
		if err := node.Decode(&value); err != nil {
			return errors.New("must be a number")
		}
		*target = value
		return nil
	}
}

// readPromptFile reads an operator-supplied prompt file. A leading ~/ is
// expanded to the user's home directory; relative paths resolve against the
// host process working directory.
func readPromptFile(path string) (string, error) {
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, path[2:])
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func resolveYAMLAlias(node *yaml.Node) *yaml.Node {
	if node.Kind == yaml.AliasNode {
		return node.Alias
	}
	return node
}

// scalarField accepts only the exact YAML type; yaml.v3 alone would turn
// numbers and booleans into strings.
func scalarField(target any, tag, want string) func(*yaml.Node) error {
	return func(node *yaml.Node) error {
		if node.Kind != yaml.ScalarNode || node.ShortTag() != tag || node.Decode(target) != nil {
			return errors.New("must be " + want)
		}
		return nil
	}
}

func stringsField(target *[]string) func(*yaml.Node) error {
	return func(node *yaml.Node) error {
		if node.Kind != yaml.SequenceNode {
			return errors.New("must be a list of strings")
		}
		values := make([]string, len(node.Content))
		for i, item := range node.Content {
			if scalarField(&values[i], "!!str", "")(resolveYAMLAlias(item)) != nil {
				return errors.New("must be a list of strings")
			}
		}
		*target = values
		return nil
	}
}

// routesField reads model-routes. IDs that differ only in case count as equal,
// because hosts may match model names case-insensitively.
func routesField(cfg *pluginConfig) func(*yaml.Node) error {
	return func(node *yaml.Node) error {
		if node.Kind != yaml.MappingNode || len(node.Content) == 0 {
			return errors.New("must be a non-empty mapping of public model IDs to upstream model IDs")
		}
		size := len(node.Content) / 2
		routes, models := make(map[string]string, size), make([]string, 0, size)
		publicIDs, upstreamIDs := make(map[string]bool, size), make(map[string]bool, size)
		for i := 0; i+1 < len(node.Content); i += 2 {
			var public, upstream string
			if scalarField(&public, "!!str", "")(resolveYAMLAlias(node.Content[i])) != nil ||
				scalarField(&upstream, "!!str", "")(resolveYAMLAlias(node.Content[i+1])) != nil ||
				!validModelID(public) || !validModelID(upstream) {
				return errors.New("keys and values must be non-empty string IDs without whitespace")
			}
			publicKey, upstreamKey := strings.ToLower(public), strings.ToLower(upstream)
			if publicIDs[publicKey] {
				return errors.New("public model IDs must be unique, ignoring case")
			}
			if upstreamIDs[upstreamKey] {
				return errors.New("upstream model IDs must be unique, ignoring case")
			}
			publicIDs[publicKey], upstreamIDs[upstreamKey] = true, true
			routes[public] = upstream
			models = append(models, public)
		}
		// The gateway may be this same host, where such a target would loop.
		for upstream := range upstreamIDs {
			if publicIDs[upstream] || publicIDs[trimModelSuffix(upstream)] {
				return errors.New("upstream model IDs must not be public model IDs, ignoring case")
			}
		}
		cfg.routes, cfg.models = routes, models
		return nil
	}
}

// routeReasoningField reads route-reasoning. Route names are checked later,
// because model-routes may follow it.
func routeReasoningField(target *map[string]reasoningOverride) func(*yaml.Node) error {
	return func(node *yaml.Node) error {
		if node.Kind != yaml.MappingNode {
			return errors.New("must be a mapping of public model IDs to reasoning settings")
		}
		overrides := make(map[string]reasoningOverride, len(node.Content)/2)
		for i := 0; i+1 < len(node.Content); i += 2 {
			var public string
			if scalarField(&public, "!!str", "")(resolveYAMLAlias(node.Content[i])) != nil {
				return errors.New("keys must be public model IDs in model-routes")
			}
			if _, exists := overrides[public]; exists {
				return errors.New("keys must be unique")
			}
			override, err := decodeReasoningOverride(resolveYAMLAlias(node.Content[i+1]))
			if err != nil {
				return err
			}
			overrides[public] = override
		}
		*target = overrides
		return nil
	}
}

func decodeReasoningOverride(node *yaml.Node) (reasoningOverride, error) {
	var override reasoningOverride
	if node.Kind != yaml.MappingNode {
		return override, errors.New("values must be mappings with reasoning-effort or reasoning-field")
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := resolveYAMLAlias(node.Content[i])
		var target **string
		switch key.Value {
		case "reasoning-effort":
			target = &override.effort
		case "reasoning-field":
			target = &override.field
		default:
			// The key is not quoted: it may be a misplaced credential.
			return override, errors.New("values may contain only reasoning-effort and reasoning-field")
		}
		if *target != nil {
			return override, fmt.Errorf("has a duplicate %s", key.Value)
		}
		*target = new(string)
		if err := scalarField(*target, "!!str", "a string")(resolveYAMLAlias(node.Content[i+1])); err != nil {
			return override, fmt.Errorf("%s %w", key.Value, err)
		}
	}
	return override, nil
}

// trimModelSuffix drops the "(level)" thinking suffix, which the host ignores
// when it looks up a model.
func trimModelSuffix(id string) string {
	if i := strings.LastIndexByte(id, '('); i > 0 && strings.HasSuffix(id, ")") {
		return id[:i]
	}
	return id
}

func validModelID(id string) bool {
	return id != "" && !strings.ContainsFunc(id, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
}

// normalizeBaseURL applies one rule set to plugin and credential base URLs.
// Errors omit the URL because it may embed credentials.
func normalizeBaseURL(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Hostname() == "" || parsed.Opaque != "" {
		return "", errors.New("must be an absolute HTTPS URL")
	}
	if parsed.Scheme != "https" && (parsed.Scheme != "http" || !loopbackHost(parsed.Hostname())) {
		return "", errors.New("must use HTTPS, or HTTP with a loopback host")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || strings.Contains(raw, "#") {
		return "", errors.New("must not contain user info, a query or a fragment")
	}
	return strings.TrimRight(parsed.String(), "/"), nil
}

func loopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
