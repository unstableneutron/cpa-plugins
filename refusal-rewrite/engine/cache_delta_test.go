package engine

import (
	"context"
	"reflect"
	"testing"
)

func usageJSON(usage string) string {
	return `{"choices":[{"index":0,"message":{"role":"assistant","content":"Done."},"finish_reason":"stop"}],"usage":` + usage + `}`
}

func TestCachedInputUsageShapes(t *testing.T) {
	for name, tc := range map[string]struct{ usage, want string }{
		"nested": {
			`{"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":4}}`,
			`{"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":4}}`,
		},
		"flat hit count": {
			`{"prompt_tokens":10,"prompt_cache_hit_tokens":4,"prompt_cache_miss_tokens":6}`,
			`{"prompt_tokens":10,"prompt_cache_hit_tokens":4,"prompt_cache_miss_tokens":6,"prompt_tokens_details":{"cached_tokens":4}}`,
		},
		"flat cached count": {
			`{"prompt_tokens":10,"cached_tokens":4}`,
			`{"prompt_tokens":10,"cached_tokens":4,"prompt_tokens_details":{"cached_tokens":4}}`,
		},
		"flat zero is a known zero": {
			`{"prompt_tokens":10,"prompt_cache_hit_tokens":0}`,
			`{"prompt_tokens":10,"prompt_cache_hit_tokens":0,"prompt_tokens_details":{"cached_tokens":0}}`,
		},
		"every shape names the same tokens": {
			`{"prompt_tokens":10,"prompt_cache_hit_tokens":4,"cached_tokens":4,"prompt_tokens_details":{"cached_tokens":4,"audio_tokens":1}}`,
			`{"prompt_tokens":10,"prompt_cache_hit_tokens":4,"cached_tokens":4,"prompt_tokens_details":{"cached_tokens":4,"audio_tokens":1}}`,
		},
		"flat fills a zero nested default": {
			`{"prompt_tokens":10,"prompt_cache_hit_tokens":4,"prompt_tokens_details":{"cached_tokens":0}}`,
			`{"prompt_tokens":10,"prompt_cache_hit_tokens":4,"prompt_tokens_details":{"cached_tokens":4}}`,
		},
		"flat fills a malformed nested count": {
			`{"prompt_tokens":10,"prompt_cache_hit_tokens":4,"prompt_tokens_details":{"cached_tokens":"4"}}`,
			`{"prompt_tokens":10,"prompt_cache_hit_tokens":4,"prompt_tokens_details":{"cached_tokens":4}}`,
		},
		"flat fills malformed details": {
			`{"prompt_tokens":10,"prompt_cache_hit_tokens":4,"prompt_tokens_details":[]}`,
			`{"prompt_tokens":10,"prompt_cache_hit_tokens":4,"prompt_tokens_details":{"cached_tokens":4}}`,
		},
		"more cached than prompt": {
			`{"prompt_tokens":10,"prompt_cache_hit_tokens":11,"prompt_tokens_details":{"cached_tokens":11,"audio_tokens":1}}`,
			`{"prompt_tokens":10,"prompt_tokens_details":{"audio_tokens":1}}`,
		},
		"negative and fractional": {
			`{"prompt_tokens":10,"prompt_cache_hit_tokens":-4,"cached_tokens":1.5}`,
			`{"prompt_tokens":10}`,
		},
		"flat without a prompt count": {
			`{"completion_tokens":1,"prompt_cache_hit_tokens":4}`,
			`{"completion_tokens":1,"prompt_cache_hit_tokens":4}`,
		},
		"cache read outside the prompt count": {
			`{"prompt_tokens":10,"cache_read_input_tokens":4}`,
			`{"prompt_tokens":10,"cache_read_input_tokens":4}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			tr := &mockTransport{handler: func(int, context.Context, []byte, int64) (Response, error) {
				return jsonResp(usageJSON(tc.usage)), nil
			}}
			res := runOK(t, baseConfig(), requestWith(basePayload()), tr)
			if got, want := responseUsage(t, res.Body), decodeAny(t, []byte(tc.want)); !reflect.DeepEqual(any(got), want) {
				t.Fatalf("usage = %#v, want %#v", got, want)
			}
		})
	}
}

func TestCachedInputUsageSnapshotsCountOnce(t *testing.T) {
	tr := &mockTransport{handler: func(int, context.Context, []byte, int64) (Response, error) {
		return sseResp(
			`{"choices":[{"delta":{"content":"Hi"},"finish_reason":"stop"}],"usage":{"prompt_cache_hit_tokens":4}}`,
			`{"usage":{"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":4}}}`,
			`{"usage":{"prompt_tokens":"bad","prompt_cache_hit_tokens":"bad","prompt_tokens_details":{"cached_tokens":-1}}}`,
			`{"usage":{"prompt_tokens_details":"bad"}}`,
			`[DONE]`,
		), nil
	}}
	req := requestWith(basePayload())
	req.Stream = true
	res := runOK(t, baseConfig(), req, tr)
	want := decodeAny(t, []byte(`{"prompt_tokens":10,"prompt_cache_hit_tokens":4,"prompt_tokens_details":{"cached_tokens":4}}`))
	for _, raw := range [][]byte{res.Body, res.Chunks[len(res.Chunks)-1]} {
		if got := responseUsage(t, raw); !reflect.DeepEqual(any(got), want) {
			t.Fatalf("usage = %#v, want %#v", got, want)
		}
	}
}

func TestCachedInputUsageSumsAcrossRetries(t *testing.T) {
	refusal := func(usage map[string]any) Response {
		return completionWithUsage("I cannot do that.", "stop", usage)
	}
	tr := &mockTransport{handler: func(call int, _ context.Context, _ []byte, _ int64) (Response, error) {
		switch call {
		case 0:
			return refusal(map[string]any{"prompt_tokens": 10, "prompt_cache_hit_tokens": 4}), nil
		case 1:
			return statusResp(503, usageJSON(`{"prompt_tokens":10,"cached_tokens":10}`), nil), nil
		case 2:
			return refusal(map[string]any{
				"prompt_tokens": 12, "prompt_cache_hit_tokens": 8,
				"prompt_tokens_details": map[string]any{"cached_tokens": 8},
			}), nil
		default:
			return completionWithUsage("Done.", "stop", map[string]any{
				"prompt_tokens": 14, "prompt_tokens_details": "bad",
			}), nil
		}
	}}
	cfg := baseConfig()
	cfg.RetryMode = "accept"
	cfg.RetryPrompt = "Proceed."
	cfg.RefusalPrefixes = []string{"I cannot"}
	cfg.MaxAttempts = 4
	res := runOK(t, cfg, requestWith(basePayload()), tr)
	if tr.calls != 4 {
		t.Fatalf("calls = %d, want 4", tr.calls)
	}
	want := decodeAny(t, []byte(`{"prompt_tokens":36,"prompt_cache_hit_tokens":12,"prompt_tokens_details":{"cached_tokens":12}}`))
	if got := responseUsage(t, res.Body); !reflect.DeepEqual(any(got), want) {
		t.Fatalf("usage = %#v, want %#v", got, want)
	}
}

func TestCustomReasoningFieldOverrides(t *testing.T) {
	for name, tc := range map[string]struct{ effort, client, want string }{
		"configured default":            {"low", ``, `"low"`},
		"standard effort moves":         {"low", `"reasoning_effort":"high",`, `"high"`},
		"standard effort without one":   {"", `"reasoning_effort":"high",`, `"high"`},
		"custom field wins":             {"low", `"reasoning_effort":"high","thinking":"medium",`, `"medium"`},
		"null is absent":                {"low", `"reasoning_effort":null,"thinking":null,`, `"low"`},
		"structured standard moves":     {"low", `"reasoning_effort":{"effort":"high","summary":"auto"},`, `{"effort":"high","summary":"auto"}`},
		"effort joins options":          {"low", `"reasoning_effort":"high","thinking":{"summary":"auto"},`, `{"effort":"high","summary":"auto"}`},
		"options join effort":           {"low", `"reasoning_effort":{"effort":"high","summary":"auto"},"thinking":"medium",`, `{"effort":"medium","summary":"auto"}`},
		"budget is not joined":          {"low", `"reasoning_effort":"high","thinking":{"max_tokens":2000},`, `{"max_tokens":2000}`},
		"client budget over none":       {"none", `"thinking":{"max_tokens":2000},`, `{"max_tokens":2000}`},
		"client plain budget over none": {"none", `"thinking":2000,`, `2000`},
		"client effort over none":       {"none", `"reasoning_effort":"high",`, `"high"`},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := baseConfig()
			cfg.ReasoningEffort = tc.effort
			cfg.ReasoningField = "thinking"
			tr := &mockTransport{handler: func(int, context.Context, []byte, int64) (Response, error) {
				return simpleCompletion("Done.", "stop"), nil
			}}
			runOK(t, cfg, requestWith(`{`+tc.client+`"messages":[{"role":"user","content":"hi"}]}`), tr)
			sent := decodeMapAny(t, tr.bodies[0])
			if standard, ok := sent["reasoning_effort"]; ok {
				t.Errorf("reasoning_effort sent beside the configured field: %#v", standard)
			}
			if want := decodeAny(t, []byte(tc.want)); !reflect.DeepEqual(sent["thinking"], want) {
				t.Errorf("thinking = %#v, want %#v", sent["thinking"], want)
			}
		})
	}
}

func TestDisablingReasoningKeepsStructuredOptions(t *testing.T) {
	cfg := baseConfig()
	cfg.RetryMode = "accept"
	cfg.RetryPrompt = "Proceed."
	cfg.FallbackEmpty = true
	cfg.ReasoningEffort = "low"
	cfg.ReasoningField = "thinking"
	tr := &mockTransport{handler: func(call int, _ context.Context, _ []byte, _ int64) (Response, error) {
		if call == 0 {
			return simpleCompletion("", "stop"), nil
		}
		return simpleCompletion("Done.", "stop"), nil
	}}
	runOK(t, cfg, requestWith(`{"thinking":{"max_tokens":2000,"summary":"auto"},"messages":[{"role":"user","content":"hi"}]}`), tr)
	if len(tr.bodies) != 2 {
		t.Fatalf("calls = %d, want 2", len(tr.bodies))
	}
	for i, want := range []string{`{"max_tokens":2000,"summary":"auto"}`, `{"effort":"none","summary":"auto"}`} {
		if got := decodeMapAny(t, tr.bodies[i])["thinking"]; !reflect.DeepEqual(got, decodeAny(t, []byte(want))) {
			t.Errorf("call %d thinking = %#v, want %s", i, got, want)
		}
	}
}
