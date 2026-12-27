package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Test helpers

type mockTransport struct {
	calls   int
	bodies  [][]byte
	handler func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error)
}

func (m *mockTransport) RoundTrip(ctx context.Context, body []byte, maxBytes int64, onChunk func([]byte) error) (Response, error) {
	call := m.calls
	m.calls++
	m.bodies = append(m.bodies, append([]byte(nil), body...))
	if m.handler == nil {
		return Response{Status: 500, Body: []byte("no handler")}, nil
	}
	resp, err := m.handler(call, ctx, body, maxBytes)
	if err == nil && resp.Status >= 200 && resp.Status < 300 && onChunk != nil && len(resp.Body) > 0 && int64(len(resp.Body)) <= maxBytes {
		if chunkErr := onChunk(resp.Body); chunkErr != nil {
			return Response{}, chunkErr
		}
	}
	return resp, err
}

func mustJSONValue(v any) string {
	b, err := marshalJSON(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func jsonResp(body string) Response {
	return Response{
		Status: 200,
		Header: http.Header{"Content-Type": []string{"application/json"}},
		Body:   []byte(body),
	}
}

func sseResp(events ...string) Response {
	var builder strings.Builder
	for _, event := range events {
		builder.WriteString("data: ")
		builder.WriteString(event)
		builder.WriteString("\n\n")
	}
	return Response{
		Status: 200,
		Header: http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:   []byte(builder.String()),
	}
}

func statusResp(status int, body string, headers http.Header) Response {
	if headers == nil {
		headers = http.Header{}
	}
	return Response{Status: status, Header: headers, Body: []byte(body)}
}

func assistantMessage(content string) map[string]any {
	return map[string]any{"role": "assistant", "content": content}
}

func completionResponse(message any, finish string, usage map[string]any) Response {
	choice := map[string]any{
		"index":         0,
		"message":       message,
		"finish_reason": finish,
	}
	obj := map[string]any{
		"id":      "resp-1",
		"object":  "chat.completion",
		"created": 123,
		"model":   "upstream-response-model",
		"choices": []any{choice},
	}
	if usage != nil {
		obj["usage"] = usage
	}
	return jsonResp(mustJSONValue(obj))
}

func simpleCompletion(content, finish string) Response {
	return completionResponse(assistantMessage(content), finish, nil)
}

func completionWithUsage(content, finish string, usage map[string]any) Response {
	return completionResponse(assistantMessage(content), finish, usage)
}

func baseConfig() Config {
	return Config{
		RetryMode:        "none",
		MaxAttempts:      3,
		MaxContinue:      0,
		MaxResponseBytes: 1 << 20,
		AttemptTimeout:   5 * time.Second,
		TotalTimeout:     10 * time.Second,
		Backoff:          0,
	}
}

func basePayload() string {
	return `{"model":"client-model","messages":[{"role":"system","content":"You are a helper."},{"role":"developer","content":"Follow conventions."},{"role":"user","content":"Summarize 東京 😀."}],"temperature":0.2,"top_p":0.9,"n":1,"stream":true,"stream_options":{"include_usage":true},"tools":[{"type":"function","function":{"name":"lookup","description":"Find 東京 info","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}}],"tool_choice":"auto","metadata":{"trace":"abc"},"unknown_field":{"nested":[1,2,3],"unicode":"é"}}`
}

func requestWith(payload string) Request {
	return Request{Model: "upstream-model", Payload: []byte(payload), Stream: false}
}

func decodeAny(t *testing.T, data []byte) any {
	t.Helper()
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		t.Fatalf("decode JSON: %v\n%s", err, data)
	}
	return value
}

func decodeMapAny(t *testing.T, data []byte) map[string]any {
	t.Helper()
	value, ok := decodeAny(t, data).(map[string]any)
	if !ok {
		t.Fatalf("expected JSON object, got %T: %s", value, data)
	}
	return value
}

func requestMessages(t *testing.T, body []byte) []map[string]any {
	t.Helper()
	obj := decodeMapAny(t, body)
	rawMsgs, ok := obj["messages"].([]any)
	if !ok {
		t.Fatalf("messages is not an array: %s", body)
	}
	msgs := make([]map[string]any, len(rawMsgs))
	for i, raw := range rawMsgs {
		msg, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("message %d is not an object", i)
		}
		msgs[i] = msg
	}
	return msgs
}

func responseMessage(t *testing.T, body []byte) map[string]any {
	t.Helper()
	obj := decodeMapAny(t, body)
	choices, ok := obj["choices"].([]any)
	if !ok || len(choices) != 1 {
		t.Fatalf("expected one choice: %s", body)
	}
	choice := choices[0].(map[string]any)
	msg, ok := choice["message"].(map[string]any)
	if !ok {
		t.Fatalf("choice has no message: %s", body)
	}
	return msg
}

func responseChoice(t *testing.T, body []byte) map[string]any {
	t.Helper()
	obj := decodeMapAny(t, body)
	choices := obj["choices"].([]any)
	return choices[0].(map[string]any)
}

func responseUsage(t *testing.T, body []byte) map[string]any {
	t.Helper()
	obj := decodeMapAny(t, body)
	usage, ok := obj["usage"].(map[string]any)
	if !ok {
		t.Fatalf("response has no usage object: %s", body)
	}
	return usage
}

func runOK(t *testing.T, cfg Config, req Request, tr Transport) Result {
	t.Helper()
	res, err := Run(context.Background(), cfg, req, tr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	return res
}

func runFailure(t *testing.T, cfg Config, req Request, tr Transport) *Failure {
	t.Helper()
	res, err := Run(context.Background(), cfg, req, tr)
	if err == nil {
		t.Fatalf("expected error, got result %s", res.Body)
	}
	if len(res.Body) != 0 || len(res.Chunks) != 0 {
		t.Fatalf("failure returned non-empty result")
	}
	fail, ok := err.(*Failure)
	if !ok {
		t.Fatalf("expected *Failure, got %T: %v", err, err)
	}
	return fail
}

func usageInt(t *testing.T, usage map[string]any, key string) int {
	t.Helper()
	value, ok := usage[key].(float64)
	if !ok {
		t.Fatalf("usage[%q] is not a number: %#v", key, usage[key])
	}
	return int(value)
}

func nestedUsageInt(t *testing.T, usage map[string]any, parent, key string) int {
	t.Helper()
	nested, ok := usage[parent].(map[string]any)
	if !ok {
		t.Fatalf("usage[%q] is not an object: %#v", parent, usage[parent])
	}
	return usageInt(t, nested, key)
}

// ---------------------------------------------------------------------------
// Config and request validation

func TestConfigValidate(t *testing.T) {
	if err := baseConfig().Validate(); err != nil {
		t.Fatalf("base config invalid: %v", err)
	}

	validModes := []struct {
		name string
		cfg  Config
	}{
		{name: "none", cfg: baseConfig()},
		{name: "retry", cfg: func() Config { c := baseConfig(); c.RetryMode = "retry"; return c }()},
		{name: "accept", cfg: func() Config { c := baseConfig(); c.RetryMode = "accept"; c.RetryPrompt = "Proceed."; return c }()},
		{name: "reinject", cfg: func() Config { c := baseConfig(); c.RetryMode = "reinject"; c.RetryPrompt = "Proceed."; return c }()},
		{name: "prefill", cfg: func() Config { c := baseConfig(); c.RetryMode = "prefill"; c.PrefillText = "Answer:"; return c }()},
		{name: "rewrite", cfg: func() Config { c := baseConfig(); c.RetryMode = "rewrite"; c.RewritePrompt = "Rewrite."; return c }()},
		{name: "accept+rewrite", cfg: func() Config {
			c := baseConfig()
			c.RetryMode = "accept+rewrite"
			c.RetryPrompt = "Proceed."
			c.RewritePrompt = "Rewrite."
			return c
		}()},
	}
	for _, tc := range validModes {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			if err := tc.cfg.Validate(); err != nil {
				t.Fatalf("unexpected validation error: %v", err)
			}
		})
	}

	invalid := []struct {
		name string
		cfg  func() Config
	}{
		{"empty_mode", func() Config { c := baseConfig(); c.RetryMode = ""; return c }},
		{"unknown_mode", func() Config { c := baseConfig(); c.RetryMode = "other"; return c }},
		{"accept_missing_retry", func() Config { c := baseConfig(); c.RetryMode = "accept"; return c }},
		{"reinject_missing_retry", func() Config { c := baseConfig(); c.RetryMode = "reinject"; return c }},
		{"accept_rewrite_missing_retry", func() Config {
			c := baseConfig()
			c.RetryMode = "accept+rewrite"
			c.RewritePrompt = "Rewrite."
			return c
		}},
		{"rewrite_missing_prompt", func() Config { c := baseConfig(); c.RetryMode = "rewrite"; return c }},
		{"prefill_missing_text", func() Config { c := baseConfig(); c.RetryMode = "prefill"; return c }},
		{"blank_prefix", func() Config { c := baseConfig(); c.RefusalPrefixes = []string{" "}; return c }},
		{"attempts_zero", func() Config { c := baseConfig(); c.MaxAttempts = 0; return c }},
		{"attempts_high", func() Config { c := baseConfig(); c.MaxAttempts = 17; return c }},
		{"continue_negative", func() Config { c := baseConfig(); c.MaxContinue = -1; return c }},
		{"continue_high", func() Config { c := baseConfig(); c.MaxContinue = 9; return c }},
		{"bytes_low", func() Config { c := baseConfig(); c.MaxResponseBytes = 1023; return c }},
		{"bytes_high", func() Config { c := baseConfig(); c.MaxResponseBytes = 64*1024*1024 + 1; return c }},
		{"total_zero", func() Config { c := baseConfig(); c.TotalTimeout = 0; return c }},
		{"total_high", func() Config {
			c := baseConfig()
			c.TotalTimeout = 10*time.Minute + time.Second
			c.AttemptTimeout = time.Second
			return c
		}},
		{"attempt_zero", func() Config { c := baseConfig(); c.AttemptTimeout = 0; return c }},
		{"attempt_over_total", func() Config { c := baseConfig(); c.AttemptTimeout = 11 * time.Second; return c }},
		{"backoff_negative", func() Config { c := baseConfig(); c.Backoff = -time.Millisecond; return c }},
		{"backoff_high", func() Config { c := baseConfig(); c.Backoff = 5*time.Second + time.Millisecond; return c }},
	}
	for _, tc := range invalid {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			if err := tc.cfg().Validate(); err == nil {
				t.Fatalf("expected validation error")
			}
		})
	}

	boundary := baseConfig()
	boundary.MaxAttempts = 16
	boundary.MaxContinue = 8
	boundary.MaxResponseBytes = 64 * 1024 * 1024
	boundary.TotalTimeout = 10 * time.Minute
	boundary.AttemptTimeout = 10 * time.Minute
	boundary.Backoff = 5 * time.Second
	if err := boundary.Validate(); err != nil {
		t.Fatalf("boundary config invalid: %v", err)
	}
}

func TestConfigValidateDiagnosticsAreFieldOnly(t *testing.T) {
	t.Run("unknown_mode_does_not_echo_value", func(t *testing.T) {
		c := baseConfig()
		c.RetryMode = "fixture_secret_mode"
		err := c.Validate()
		if err == nil {
			t.Fatalf("expected validation error")
		}
		msg := err.Error()
		if strings.Contains(msg, "fixture_secret") || strings.Contains(msg, "secret") {
			t.Fatalf("validation error echoed retry_mode: %q", msg)
		}
		if !strings.Contains(msg, "retry_mode") {
			t.Fatalf("validation error does not name retry_mode: %q", msg)
		}
	})

	t.Run("unknown_mode_messages_are_identical", func(t *testing.T) {
		a := baseConfig()
		a.RetryMode = "alpha_secret"
		b := baseConfig()
		b.RetryMode = "beta_secret"
		errA, errB := a.Validate(), b.Validate()
		if errA == nil || errB == nil {
			t.Fatalf("expected validation errors")
		}
		if errA.Error() != errB.Error() {
			t.Fatalf("unknown retry_mode diagnostics depend on configured value: %q vs %q", errA, errB)
		}
	})

	t.Run("missing_associated_prompts_are_field_only", func(t *testing.T) {
		cases := []struct {
			name      string
			cfg       Config
			field     string
			forbidden []string
		}{
			{"accept_retry_prompt", func() Config {
				c := baseConfig()
				c.RetryMode = "accept"
				c.RetryPrompt = "   "
				return c
			}(), "retry_prompt", []string{`"accept"`}},
			{"reinject_retry_prompt", func() Config {
				c := baseConfig()
				c.RetryMode = "reinject"
				return c
			}(), "reinject_prompt", []string{`"reinject"`}},
			{"accept_rewrite_retry_prompt", func() Config {
				c := baseConfig()
				c.RetryMode = "accept+rewrite"
				c.RewritePrompt = "Rewrite."
				return c
			}(), "retry_prompt", []string{`"accept+rewrite"`}},
			{"prefill_text", func() Config {
				c := baseConfig()
				c.RetryMode = "prefill"
				c.PrefillText = " "
				return c
			}(), "prefill_text", []string{`"prefill"`}},
			{"rewrite_prompt", func() Config {
				c := baseConfig()
				c.RetryMode = "rewrite"
				c.RewritePrompt = "\t"
				return c
			}(), "rewrite_prompt", []string{`"rewrite"`}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := tc.cfg.Validate()
				if err == nil {
					t.Fatalf("expected validation error")
				}
				msg := err.Error()
				if !strings.Contains(msg, tc.field) {
					t.Fatalf("error %q does not name %s", msg, tc.field)
				}
				for _, bad := range tc.forbidden {
					if strings.Contains(msg, bad) {
						t.Fatalf("error %q echoes configured retry_mode %s", msg, bad)
					}
				}
			})
		}
	})

	t.Run("numeric_and_duration_values_not_echoed", func(t *testing.T) {
		cases := []struct {
			name      string
			cfg       Config
			field     string
			forbidden []string
		}{
			{"max_attempts", func() Config { c := baseConfig(); c.MaxAttempts = 99; return c }(), "max_attempts", []string{"99", "got"}},
			{"max_continue", func() Config { c := baseConfig(); c.MaxContinue = 99; return c }(), "max_continue", []string{"99", "got"}},
			{"max_response_bytes", func() Config {
				c := baseConfig()
				c.MaxResponseBytes = 999999999
				return c
			}(), "max_response_bytes", []string{"999999999", "got"}},
			{"total_timeout", func() Config {
				c := baseConfig()
				c.TotalTimeout = 11 * time.Minute
				c.AttemptTimeout = time.Second
				return c
			}(), "total_timeout", []string{"11m", "got"}},
			{"attempt_timeout_zero", func() Config { c := baseConfig(); c.AttemptTimeout = 0; return c }(), "attempt_timeout", []string{"got"}},
			{"attempt_above_total", func() Config {
				c := baseConfig()
				c.TotalTimeout = 6 * time.Second
				c.AttemptTimeout = 7 * time.Second
				return c
			}(), "attempt_timeout", []string{"7s", "6s", "got"}},
			{"backoff", func() Config { c := baseConfig(); c.Backoff = 9 * time.Second; return c }(), "backoff", []string{"9s", "got"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := tc.cfg.Validate()
				if err == nil {
					t.Fatalf("expected validation error")
				}
				msg := err.Error()
				if !strings.Contains(msg, tc.field) {
					t.Fatalf("error %q does not name %s", msg, tc.field)
				}
				for _, bad := range tc.forbidden {
					if strings.Contains(msg, bad) {
						t.Fatalf("error %q echoes configured value %q", msg, bad)
					}
				}
			})
		}
	})
}

func TestRequestValidation(t *testing.T) {
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return simpleCompletion("ok", "stop"), nil
	}}
	cfg := baseConfig()

	invalid := []struct {
		name string
		req  Request
	}{
		{"empty_model", Request{Model: " ", Payload: []byte(basePayload())}},
		{"empty_payload", Request{Model: "upstream-model", Payload: nil}},
		{"invalid_json", Request{Model: "upstream-model", Payload: []byte("{")}},
		{"array_payload", Request{Model: "upstream-model", Payload: []byte("[]")}},
		{"null_payload", Request{Model: "upstream-model", Payload: []byte("null")}},
		{"missing_messages", Request{Model: "upstream-model", Payload: []byte(`{"model":"client"}`)}},
		{"empty_messages", Request{Model: "upstream-model", Payload: []byte(`{"messages":[]}`)}},
		{"messages_not_array", Request{Model: "upstream-model", Payload: []byte(`{"messages":{}}`)}},
		{"message_not_object", Request{Model: "upstream-model", Payload: []byte(`{"messages":["hi"]}`)}},
		{"missing_role", Request{Model: "upstream-model", Payload: []byte(`{"messages":[{"content":"hi"}]}`)}},
		{"empty_role", Request{Model: "upstream-model", Payload: []byte(`{"messages":[{"role":"","content":"hi"}]}`)}},
		{"invalid_content", Request{Model: "upstream-model", Payload: []byte(`{"messages":[{"role":"user","content":12}]}`)}},
		{"n_two", Request{Model: "upstream-model", Payload: []byte(`{"messages":[{"role":"user","content":"hi"}],"n":2}`)}},
		{"n_string", Request{Model: "upstream-model", Payload: []byte(`{"messages":[{"role":"user","content":"hi"}],"n":"1"}`)}},
		{"stream_string", Request{Model: "upstream-model", Payload: []byte(`{"messages":[{"role":"user","content":"hi"}],"stream":"yes"}`)}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Run(context.Background(), cfg, tc.req, tr)
			if err == nil {
				t.Fatalf("expected error")
			}
			fail, ok := err.(*Failure)
			if !ok || fail.Code != "invalid_request" || fail.HTTPStatus != 400 || fail.Scope != scopeRequest {
				t.Fatalf("unexpected failure: %#v (%v)", err, err)
			}
		})
	}

	validPayload := `{"messages":[{"role":"user","content":[{"type":"text","text":"東京 😀"}]}],"n":1,"stream":false}`
	res := runOK(t, cfg, Request{Model: "upstream-model", Payload: []byte(validPayload)}, tr)
	if len(res.Body) == 0 {
		t.Fatalf("expected body")
	}
}

// ---------------------------------------------------------------------------
// Preparation and output

func TestPreparationPreservesFieldsAndPromptIsOptIn(t *testing.T) {
	payload := basePayload()
	origPayload := []byte(payload)
	orig := decodeMapAny(t, origPayload)

	// Without PromptText: only model/stream/stream_options change.
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return simpleCompletion("ok", "stop"), nil
	}}
	req := requestWith(payload)
	req.Stream = true
	res := runOK(t, baseConfig(), req, tr)
	if tr.calls != 1 {
		t.Fatalf("expected 1 call, got %d", tr.calls)
	}
	if string(req.Payload) != string(origPayload) {
		t.Fatalf("request payload was mutated")
	}
	upstream := decodeMapAny(t, tr.bodies[0])
	if upstream["model"] != "upstream-model" {
		t.Fatalf("outgoing model = %#v", upstream["model"])
	}
	if upstream["stream"] != true {
		t.Fatalf("outgoing stream = %#v", upstream["stream"])
	}
	if !reflect.DeepEqual(upstream["stream_options"], map[string]any{"include_usage": true}) {
		t.Fatalf("stream_options = %#v", upstream["stream_options"])
	}
	if !reflect.DeepEqual(upstream["messages"], orig["messages"]) {
		t.Fatalf("messages changed without prompt text:\n got %#v\nwant %#v", upstream["messages"], orig["messages"])
	}
	for _, field := range []string{"tools", "tool_choice", "temperature", "top_p", "metadata", "unknown_field", "n"} {
		if !reflect.DeepEqual(upstream[field], orig[field]) {
			t.Fatalf("field %q changed:\n got %#v\nwant %#v", field, upstream[field], orig[field])
		}
	}

	// Output preserves the routed client model from Payload.model.
	body := decodeMapAny(t, res.Body)
	if body["model"] != "client-model" {
		t.Fatalf("output body model = %#v", body["model"])
	}
	if len(res.Chunks) == 0 {
		t.Fatalf("expected chunks for streaming request")
	}
	for i, chunk := range res.Chunks {
		chunkObj := decodeMapAny(t, chunk)
		if chunkObj["model"] != "client-model" {
			t.Fatalf("chunk %d model = %#v", i, chunkObj["model"])
		}
	}

	// With PromptText: a separate system message is inserted, caller messages untouched.
	cfg := baseConfig()
	cfg.PromptText = "Operator policy <tag> 東京"
	tr2 := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return simpleCompletion("ok", "stop"), nil
	}}
	runOK(t, cfg, requestWith(payload), tr2)
	upstream2 := decodeMapAny(t, tr2.bodies[0])
	msgs := upstream2["messages"].([]any)
	origMsgs := orig["messages"].([]any)
	if len(msgs) != len(origMsgs)+1 {
		t.Fatalf("expected %d messages, got %d", len(origMsgs)+1, len(msgs))
	}
	first := msgs[0].(map[string]any)
	if first["role"] != "system" || first["content"] != cfg.PromptText {
		t.Fatalf("unexpected inserted system message: %#v", first)
	}
	if !reflect.DeepEqual(msgs[1:], origMsgs) {
		t.Fatalf("caller messages changed with prompt text")
	}
	if !reflect.DeepEqual(upstream2["tools"], orig["tools"]) {
		t.Fatalf("tools changed with prompt text")
	}

	// Without Payload.model, output falls back to Request.Model.
	noModelPayload := `{"messages":[{"role":"user","content":"Task"}]}`
	tr3 := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return simpleCompletion("ok", "stop"), nil
	}}
	res3 := runOK(t, baseConfig(), requestWith(noModelPayload), tr3)
	if decodeMapAny(t, res3.Body)["model"] != "upstream-model" {
		t.Fatalf("expected fallback model upstream-model: %s", res3.Body)
	}
}

func TestOutputChatCompletionAndChunks(t *testing.T) {
	usage := map[string]any{
		"prompt_tokens":     4,
		"completion_tokens": 6,
		"total_tokens":      10,
		"cost":              0.25,
		"prompt_tokens_details": map[string]any{
			"cached_tokens": 2,
		},
		"completion_tokens_details": map[string]any{
			"reasoning_tokens": 3,
		},
	}
	msg := map[string]any{
		"role":              "assistant",
		"content":           "Answer 東京 😀",
		"reasoning_content": "SECRET REASONING",
	}
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return completionResponse(msg, "stop", usage), nil
	}}
	cfg := baseConfig()
	req := requestWith(basePayload())

	res := runOK(t, cfg, req, tr)
	if len(res.Chunks) != 0 {
		t.Fatalf("non-streaming result should not have chunks")
	}
	body := decodeMapAny(t, res.Body)
	if body["object"] != "chat.completion" {
		t.Fatalf("object = %#v", body["object"])
	}
	if body["model"] != "client-model" {
		t.Fatalf("model = %#v", body["model"])
	}
	choice := responseChoice(t, res.Body)
	if choice["finish_reason"] != "stop" {
		t.Fatalf("finish_reason = %#v", choice["finish_reason"])
	}
	outMsg := responseMessage(t, res.Body)
	if outMsg["content"] != "Answer 東京 😀" {
		t.Fatalf("content = %#v", outMsg["content"])
	}
	if outMsg["reasoning_content"] != "SECRET REASONING" {
		t.Fatalf("reasoning field not preserved separately: %#v", outMsg)
	}
	if strings.Contains(outMsg["content"].(string), "SECRET") {
		t.Fatalf("reasoning leaked into content")
	}
	outUsage := responseUsage(t, res.Body)
	if usageInt(t, outUsage, "prompt_tokens") != 4 || usageInt(t, outUsage, "completion_tokens") != 6 || usageInt(t, outUsage, "total_tokens") != 10 {
		t.Fatalf("unexpected usage: %#v", outUsage)
	}
	if outUsage["cost"].(float64) != 0.25 {
		t.Fatalf("cost = %#v", outUsage["cost"])
	}
	if nestedUsageInt(t, outUsage, "prompt_tokens_details", "cached_tokens") != 2 {
		t.Fatalf("cached_tokens mismatch: %#v", outUsage)
	}
	if nestedUsageInt(t, outUsage, "completion_tokens_details", "reasoning_tokens") != 3 {
		t.Fatalf("reasoning_tokens mismatch: %#v", outUsage)
	}

	// Streaming output: bare JSON chunks, final usage chunk, no SSE framing.
	streamReq := req
	streamReq.Stream = true
	streamRes := runOK(t, cfg, streamReq, tr)
	if len(streamRes.Chunks) == 0 {
		t.Fatalf("streaming result must have chunks")
	}
	var sawContent, sawFinish, sawUsage bool
	for i, chunk := range streamRes.Chunks {
		text := string(chunk)
		if strings.HasPrefix(strings.TrimSpace(text), "data:") || strings.Contains(text, "[DONE]") {
			t.Fatalf("chunk %d has SSE framing: %s", i, text)
		}
		obj := decodeMapAny(t, chunk)
		if obj["object"] != "chat.completion.chunk" {
			t.Fatalf("chunk %d object = %#v", i, obj["object"])
		}
		if obj["model"] != "client-model" {
			t.Fatalf("chunk %d model = %#v", i, obj["model"])
		}
		choices, ok := obj["choices"].([]any)
		if !ok {
			t.Fatalf("chunk %d choices missing", i)
		}
		if len(choices) > 0 {
			choice := choices[0].(map[string]any)
			delta, _ := choice["delta"].(map[string]any)
			if delta != nil {
				if delta["role"] == "assistant" {
					if content, ok := delta["content"].(string); ok && content == "Answer 東京 😀" {
						sawContent = true
					}
				}
			}
			if choice["finish_reason"] == "stop" {
				sawFinish = true
			}
		}
		if usageObj, ok := obj["usage"].(map[string]any); ok {
			if usageInt(t, usageObj, "total_tokens") == 10 {
				sawUsage = true
			}
		}
	}
	if !sawContent || !sawFinish || !sawUsage {
		t.Fatalf("chunks missing content/finish/usage: content=%v finish=%v usage=%v chunks=%s", sawContent, sawFinish, sawUsage, streamRes.Chunks)
	}
	last := decodeMapAny(t, streamRes.Chunks[len(streamRes.Chunks)-1])
	if _, ok := last["usage"]; !ok {
		t.Fatalf("last chunk is not the aggregate-usage chunk: %s", streamRes.Chunks[len(streamRes.Chunks)-1])
	}
}

func TestOutputModelIdentityPrecedence(t *testing.T) {
	cases := []struct {
		name        string
		payload     string
		clientModel string
		want        string
	}{
		{
			name:        "payload_model_wins",
			payload:     `{"model":"payload-model","messages":[{"role":"user","content":"Task"}]}`,
			clientModel: "routed-alias",
			want:        "payload-model",
		},
		{
			name:        "client_model_fallback_absent",
			payload:     `{"messages":[{"role":"user","content":"Task"}]}`,
			clientModel: "routed-alias",
			want:        "routed-alias",
		},
		{
			name:        "client_model_fallback_null",
			payload:     `{"model":null,"messages":[{"role":"user","content":"Task"}]}`,
			clientModel: "routed-alias",
			want:        "routed-alias",
		},
		{
			name:        "client_model_fallback_empty",
			payload:     `{"model":"","messages":[{"role":"user","content":"Task"}]}`,
			clientModel: "routed-alias",
			want:        "routed-alias",
		},
		{
			name:        "configured_model_last_resort",
			payload:     `{"messages":[{"role":"user","content":"Task"}]}`,
			clientModel: "",
			want:        "upstream-model",
		},
		{
			name:        "empty_payload_model_falls_back_to_configured",
			payload:     `{"model":"","messages":[{"role":"user","content":"Task"}]}`,
			clientModel: "",
			want:        "upstream-model",
		},
	}
	for _, tc := range cases {
		for _, stream := range []bool{false, true} {
			name := tc.name
			if stream {
				name += "_stream"
			}
			t.Run(name, func(t *testing.T) {
				tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
					return simpleCompletion("Done.", "stop"), nil
				}}
				req := Request{
					Model:       "upstream-model",
					ClientModel: tc.clientModel,
					Payload:     []byte(tc.payload),
					Stream:      stream,
				}
				res := runOK(t, baseConfig(), req, tr)
				if upstream := decodeMapAny(t, tr.bodies[0]); upstream["model"] != "upstream-model" {
					t.Fatalf("upstream model = %#v, want configured upstream-model", upstream["model"])
				}
				if body := decodeMapAny(t, res.Body); body["model"] != tc.want {
					t.Fatalf("body model = %#v, want %q", body["model"], tc.want)
				}
				if !stream {
					return
				}
				if len(res.Chunks) == 0 {
					t.Fatalf("streaming result has no chunks")
				}
				for _, chunk := range res.Chunks {
					if model := decodeMapAny(t, chunk)["model"]; model != tc.want {
						t.Fatalf("chunk model = %#v, want %q", model, tc.want)
					}
				}
			})
		}
	}
}

// ---------------------------------------------------------------------------
// SSE and response parsing

func TestSSEAssemblyAndCumulativeUsage(t *testing.T) {
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return sseResp(
			`{"id":"sse-1","object":"chat.completion.chunk","created":456,"model":"upstream-response-model","choices":[{"index":0,"delta":{"role":"assistant","content":"Hello 東京 "},"finish_reason":null}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6,"prompt_tokens_details":{"cached_tokens":2}}}`,
			`{"id":"sse-1","object":"chat.completion.chunk","created":456,"model":"upstream-response-model","choices":[{"index":0,"delta":{"content":"😀"},"finish_reason":null}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7,"prompt_tokens_details":{"cached_tokens":3}}}`,
			`{"id":"sse-1","object":"chat.completion.chunk","created":456,"model":"upstream-response-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			`[DONE]`,
		), nil
	}}
	res := runOK(t, baseConfig(), requestWith(basePayload()), tr)
	msg := responseMessage(t, res.Body)
	if msg["content"] != "Hello 東京 😀" {
		t.Fatalf("assembled content = %#v", msg["content"])
	}
	choice := responseChoice(t, res.Body)
	if choice["finish_reason"] != "stop" {
		t.Fatalf("finish_reason = %#v", choice["finish_reason"])
	}
	usage := responseUsage(t, res.Body)
	if usageInt(t, usage, "prompt_tokens") != 5 || usageInt(t, usage, "completion_tokens") != 2 || usageInt(t, usage, "total_tokens") != 7 {
		t.Fatalf("cumulative SSE usage was double counted: %#v", usage)
	}
	if nestedUsageInt(t, usage, "prompt_tokens_details", "cached_tokens") != 3 {
		t.Fatalf("cached_tokens mismatch: %#v", usage)
	}
}

func TestStreamingContentArrayEmitsVisibleString(t *testing.T) {
	parts := []any{
		map[string]any{"type": "reasoning", "text": "SECRET REASONING"},
		map[string]any{"type": "text", "text": "Visible "},
		map[string]any{"type": "thinking", "text": "HIDDEN THINKING"},
		map[string]any{"type": "text", "text": "東京 😀"},
	}
	msg := map[string]any{"role": "assistant", "content": parts}
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return completionResponse(msg, "stop", map[string]any{"prompt_tokens": 2, "completion_tokens": 3, "total_tokens": 5}), nil
	}}

	// Non-stream output preserves the upstream content array shape.
	nonstream := runOK(t, baseConfig(), requestWith(basePayload()), tr)
	outContent, ok := responseMessage(t, nonstream.Body)["content"].([]any)
	if !ok {
		t.Fatalf("non-stream content is not an array: %#v", responseMessage(t, nonstream.Body)["content"])
	}
	if !reflect.DeepEqual(outContent, parts) {
		t.Fatalf("non-stream content array changed:\n got %#v\nwant %#v", outContent, parts)
	}

	// Streaming deltas always carry string content with only visible text.
	streamReq := requestWith(basePayload())
	streamReq.Stream = true
	stream := runOK(t, baseConfig(), streamReq, tr)
	var sawContent, sawFinish, sawUsage bool
	for _, chunk := range stream.Chunks {
		obj := decodeMapAny(t, chunk)
		if obj["model"] != "client-model" {
			t.Fatalf("chunk model = %#v", obj["model"])
		}
		choices, _ := obj["choices"].([]any)
		if len(choices) > 0 {
			choice := choices[0].(map[string]any)
			if delta, ok := choice["delta"].(map[string]any); ok {
				if raw, exists := delta["content"]; exists {
					text, ok := raw.(string)
					if !ok {
						t.Fatalf("streamed delta.content is not a string: %#v", raw)
					}
					if strings.Contains(text, "SECRET") || strings.Contains(text, "HIDDEN") {
						t.Fatalf("streamed delta.content leaked reasoning: %q", text)
					}
					if text == "Visible 東京 😀" {
						sawContent = true
					}
				}
			}
			if choice["finish_reason"] == "stop" {
				sawFinish = true
			}
		}
		if usageObj, ok := obj["usage"].(map[string]any); ok && usageInt(t, usageObj, "total_tokens") == 5 {
			sawUsage = true
		}
	}
	if !sawContent || !sawFinish || !sawUsage {
		t.Fatalf("stream chunks missing visible content/finish/usage: content=%v finish=%v usage=%v chunks=%s", sawContent, sawFinish, sawUsage, stream.Chunks)
	}
}

func TestSSEPartialUsageSnapshots(t *testing.T) {
	tr := &mockTransport{handler: func(int, context.Context, []byte, int64) (Response, error) {
		return sseResp(
			`{"choices":[{"delta":{"content":"Hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":1,"completion_tokens_details":{"reasoning_tokens":1,"audio_tokens":2}}}`,
			`{"usage":{"completion_tokens":4,"completion_tokens_details":{"reasoning_tokens":2},"total_tokens":11}}`,
			`{"usage":{"cost":0.25,"prompt_tokens":null}}`,
			`[DONE]`,
		), nil
	}}
	req := requestWith(basePayload())
	req.Stream = true
	res := runOK(t, baseConfig(), req, tr)
	want := decodeAny(t, []byte(`{"prompt_tokens":7,"completion_tokens":4,"completion_tokens_details":{"reasoning_tokens":2,"audio_tokens":2},"total_tokens":11,"cost":0.25}`))
	for _, raw := range [][]byte{res.Body, res.Chunks[len(res.Chunks)-1]} {
		if got := responseUsage(t, raw); !reflect.DeepEqual(got, want) {
			t.Fatalf("usage = %#v, want %#v", got, want)
		}
	}
}

func TestSSEManyLinesAndFragments(t *testing.T) {
	const n = 2048
	// Vary arguments so the fixture represents progress, not an infinite loop.
	var wire, args strings.Builder
	for i := range n {
		part := fmt.Sprintf("%08d", i)
		args.WriteString(part)
		fmt.Fprintf(&wire, "data: "+`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"x","arguments":"%s"}}]}}]}`+"\r\n\r\n", part)
	}
	body := strings.Repeat("\n", 1<<18) + wire.String() +
		"data: {\"choices\":\r\ndata: [{\"finish_reason\":\"tool_calls\"}]}"
	tr := &mockTransport{handler: func(int, context.Context, []byte, int64) (Response, error) {
		return Response{Status: 200, Body: []byte(body)}, nil
	}}
	res := runOK(t, baseConfig(), requestWith(basePayload()), tr)
	calls := responseMessage(t, res.Body)["tool_calls"].([]any)
	fn := calls[0].(map[string]any)["function"].(map[string]any)
	if len(calls) != 1 || fn["name"] != strings.Repeat("x", n) || fn["arguments"] != args.String() {
		t.Fatal("fragmented function was not reconstructed exactly")
	}
}

func TestInvalidToolIndices(t *testing.T) {
	event := func(calls string) string {
		return `{"choices":[{"delta":{"tool_calls":[` + calls + `]},"finish_reason":"tool_calls"}]}`
	}
	cases := map[string]Response{
		"missing":      sseResp(event(`{"id":"a"},{"id":"b"}`)),
		"mixed":        sseResp(event(`{"index":0},{"id":"b"}`)),
		"conflict":     sseResp(event(`{"index":0,"id":"a"}`), event(`{"index":0,"id":"b"}`)),
		"typeConflict": sseResp(event(`{"index":0,"type":"function"}`), event(`{"index":0,"type":"custom"}`)),
	}
	for name, calls := range map[string]string{
		"negative":   `{"index":-1}`,
		"fractional": `{"index":0.5}`,
		"overflow":   `{"index":18446744073709551616}`,
		"string":     `{"index":"0"}`,
		"null":       `{"index":null}`,
		"duplicate":  `{"index":2},{"index":2}`,
	} {
		cases["sse_"+name] = sseResp(event(calls))
		cases["json_"+name] = jsonResp(`{"choices":[{"message":{"tool_calls":[` + calls + `]},"finish_reason":"tool_calls"}]}`)
	}
	for name, resp := range cases {
		t.Run(name, func(t *testing.T) {
			for _, stream := range []bool{false, true} {
				tr := &mockTransport{handler: func(int, context.Context, []byte, int64) (Response, error) {
					return resp, nil
				}}
				req := requestWith(basePayload())
				req.Stream = stream
				if fail := runFailure(t, baseConfig(), req, tr); fail.Code != "invalid_response" || fail.HTTPStatus != 502 {
					t.Fatalf("stream=%v: unexpected failure %#v", stream, fail)
				}
			}
		})
	}
}

func TestCompleteToolCallsIncremental(t *testing.T) {
	const count = 8192
	raw := json.RawMessage("[" + strings.Repeat("{},", count) + `{"index":0}]`)
	got, fail := completeToolCalls(context.Background(), raw, false)
	if fail != nil || len(got) != len(raw) || &got[0] != &raw[0] {
		t.Fatalf("nonstream validation did not preserve the original array: %v", fail)
	}
	indexed, fail := completeToolCalls(context.Background(), raw, true)
	if fail != nil {
		t.Fatal(fail)
	}
	var calls []struct {
		Index *int `json:"index"`
	}
	if err := json.Unmarshal(indexed, &calls); err != nil || len(calls) != count+1 {
		t.Fatalf("invalid indexed array: %v, calls=%d", err, len(calls))
	}
	for i, call := range calls {
		if call.Index == nil || *call.Index != (i+1)%(count+1) {
			t.Fatalf("wrong index at position %d", i)
		}
	}

	// A later non-object would fail eager decoding before cancellation.
	badTail := json.RawMessage("[" + strings.Repeat("{},", count) + `false]`)
	for _, stream := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		checkpoint := &checkpointContext{Context: ctx, cancel: cancel, remaining: 8}
		got, fail := completeToolCalls(checkpoint, badTail, stream)
		cancel()
		if got != nil || fail == nil || fail.Code != "timeout" {
			t.Fatalf("stream=%v: decoded beyond cancellation: %v", stream, fail)
		}
	}
}

func TestMixedCompleteToolIndices(t *testing.T) {
	tr := &mockTransport{handler: func(int, context.Context, []byte, int64) (Response, error) {
		return jsonResp(`{"choices":[{"message":{"tool_calls":[{"id":"a"},{"index":0},{"index":2},{"id":"b"}]},"finish_reason":"tool_calls"}]}`), nil
	}}
	req := requestWith(basePayload())
	req.Stream = true
	res := runOK(t, baseConfig(), req, tr)
	calls := responseMessage(t, res.Body)["tool_calls"].([]any)
	if _, ok := calls[0].(map[string]any)["index"]; ok {
		t.Fatal("synthetic stream index leaked into body")
	}
	delta := responseChoice(t, res.Chunks[0])["delta"].(map[string]any)
	want := decodeAny(t, []byte(`[{"id":"a","index":1},{"index":0},{"index":2},{"id":"b","index":3}]`))
	if !reflect.DeepEqual(delta["tool_calls"], want) {
		t.Fatalf("unexpected stream calls: %#v", delta["tool_calls"])
	}
}

// Cancel synchronously at a processing checkpoint, without racing a timer.
type checkpointContext struct {
	context.Context
	cancel    context.CancelFunc
	remaining int
}

func (c *checkpointContext) Err() error {
	c.remaining--
	if c.remaining == 0 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestCancellationDuringProcessing(t *testing.T) {
	t.Run("before_preparation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := Run(ctx, baseConfig(), Request{}, &mockTransport{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled request reached payload validation: %v", err)
		}
	})
	t.Run("sse_scan", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		checkpoint := &checkpointContext{Context: ctx, cancel: cancel, remaining: 2}
		body := strings.Repeat("\n", 1024) + "data: invalid\n\n"
		err := newSSEDecoder(checkpoint).feed([]byte(body))
		var fail *Failure
		if !errors.As(err, &fail) || fail.Code != "timeout" || ctx.Err() != context.Canceled {
			t.Fatalf("scan continued into malformed event: %v", err)
		}
	})
	for _, stream := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		checkpoint := &checkpointContext{Context: ctx, cancel: cancel, remaining: 4}
		if stream {
			checkpoint.remaining = 6
		}
		r := runner{ctx: checkpoint, totalCtx: ctx, req: Request{Stream: stream}}
		res, err := r.render(&candidate{contentPresent: true, contentRaw: json.RawMessage(`"hello"`), finishReason: "stop"})
		if !errors.Is(err, context.Canceled) || len(res.Body) != 0 || len(res.Chunks) != 0 {
			t.Fatalf("stream=%v: canceled render returned %#v, %v", stream, res, err)
		}
	}
}

func TestSSEEmptyUsageDoesNotReplaceSnapshot(t *testing.T) {
	t.Run("empty_and_whitespace_trailing_usage", func(t *testing.T) {
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			return sseResp(
				`{"choices":[{"index":0,"delta":{"role":"assistant","content":"Hello "},"finish_reason":null}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`,
				`{"choices":[{"index":0,"delta":{"content":"world"},"finish_reason":null}],"usage":{}}`,
				`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{   }}`,
				`[DONE]`,
			), nil
		}}
		res := runOK(t, baseConfig(), requestWith(basePayload()), tr)
		if content := responseMessage(t, res.Body)["content"]; content != "Hello world" {
			t.Fatalf("content = %#v", content)
		}
		usage := responseUsage(t, res.Body)
		if usageInt(t, usage, "prompt_tokens") != 5 || usageInt(t, usage, "completion_tokens") != 1 || usageInt(t, usage, "total_tokens") != 6 {
			t.Fatalf("empty trailing usage replaced snapshot: %#v", usage)
		}
	})

	t.Run("valid_later_snapshot_replaces_without_summing", func(t *testing.T) {
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			return sseResp(
				`{"choices":[{"index":0,"delta":{"role":"assistant","content":"Hi"},"finish_reason":null}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`,
				`{"choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":{"prompt_tokens":6,"completion_tokens":2,"total_tokens":8}}`,
				`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{}}`,
				`[DONE]`,
			), nil
		}}
		res := runOK(t, baseConfig(), requestWith(basePayload()), tr)
		usage := responseUsage(t, res.Body)
		if usageInt(t, usage, "prompt_tokens") != 6 || usageInt(t, usage, "completion_tokens") != 2 || usageInt(t, usage, "total_tokens") != 8 {
			t.Fatalf("latest nonempty snapshot wrong: %#v", usage)
		}
	})

	t.Run("only_empty_usage_is_omitted", func(t *testing.T) {
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			return sseResp(
				`{"choices":[{"index":0,"delta":{"role":"assistant","content":"Hi"},"finish_reason":null}],"usage":{}}`,
				`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{ }}`,
				`[DONE]`,
			), nil
		}}
		res := runOK(t, baseConfig(), requestWith(basePayload()), tr)
		body := decodeMapAny(t, res.Body)
		if _, ok := body["usage"]; ok {
			t.Fatalf("empty usage should be omitted: %s", res.Body)
		}
	})
}

func TestSSEToolCallsAndToolsAccepted(t *testing.T) {
	cfg := baseConfig()
	cfg.RetryMode = "accept"
	cfg.RetryPrompt = "Proceed."
	cfg.RefusalPrefixes = []string{"I cannot"}
	cfg.JudgePrompt = "Judge."
	cfg.MaxAttempts = 4

	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return sseResp(
			`{"choices":[{"index":0,"delta":{"role":"assistant","content":"I cannot answer, but here is a tool call.","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"look","arguments":"{\"q\":"}}]},"finish_reason":null}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"up","arguments":"\"東京\"}"}},{"index":1,"id":"call_2","type":"function","function":{"name":"calc","arguments":"{\"x\":1}"}}]},"finish_reason":"tool_calls"}]}`,
			`[DONE]`,
		), nil
	}}
	req := requestWith(basePayload())
	req.Stream = true
	res := runOK(t, cfg, req, tr)
	if tr.calls != 1 {
		t.Fatalf("tool calls must be accepted without retry/judge, calls=%d", tr.calls)
	}
	msg := responseMessage(t, res.Body)
	if msg["content"] != "I cannot answer, but here is a tool call." {
		t.Fatalf("content = %#v", msg["content"])
	}
	calls, ok := msg["tool_calls"].([]any)
	if !ok || len(calls) != 2 {
		t.Fatalf("tool_calls = %#v", msg["tool_calls"])
	}
	first := calls[0].(map[string]any)
	second := calls[1].(map[string]any)
	if int(first["index"].(float64)) != 0 || int(second["index"].(float64)) != 1 {
		t.Fatalf("tool indices not preserved: %#v", calls)
	}
	if first["id"] != "call_1" || first["type"] != "function" {
		t.Fatalf("first tool metadata = %#v", first)
	}
	fn0 := first["function"].(map[string]any)
	if fn0["name"] != "lookup" || fn0["arguments"] != `{"q":"東京"}` {
		t.Fatalf("first tool function = %#v", fn0)
	}
	fn1 := second["function"].(map[string]any)
	if fn1["name"] != "calc" || fn1["arguments"] != `{"x":1}` {
		t.Fatalf("second tool function = %#v", fn1)
	}
	// Streaming chunks carry the same tool call indices and arguments.
	var sawTools bool
	for _, chunk := range res.Chunks {
		obj := decodeMapAny(t, chunk)
		choices := obj["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		delta, _ := choices[0].(map[string]any)["delta"].(map[string]any)
		if delta == nil {
			continue
		}
		if rawTools, ok := delta["tool_calls"].([]any); ok && len(rawTools) == 2 {
			entry := rawTools[0].(map[string]any)
			if int(entry["index"].(float64)) == 0 {
				sawTools = true
			}
		}
	}
	if !sawTools {
		t.Fatalf("chunked tool calls missing or indices not preserved: %s", res.Chunks)
	}
}

func TestNonstreamToolCallsExactPreservation(t *testing.T) {
	args := "{\n  \"path\": \"/tmp/東京\", \"escaped\": \"\\\"x\\\"\"\n}"
	msg := map[string]any{
		"role":    "assistant",
		"content": "I cannot comply, but calling a tool.",
		"tool_calls": []any{
			map[string]any{
				"index": 0,
				"id":    "call_exact",
				"type":  "function",
				"function": map[string]any{
					"name":      "read_file",
					"arguments": args,
				},
			},
		},
	}
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return completionResponse(msg, "tool_calls", nil), nil
	}}
	cfg := baseConfig()
	cfg.RetryMode = "accept"
	cfg.RetryPrompt = "Proceed."
	cfg.RefusalPrefixes = []string{"i cannot"}
	cfg.JudgePrompt = "Judge."
	res := runOK(t, cfg, requestWith(basePayload()), tr)
	if tr.calls != 1 {
		t.Fatalf("tool calls must not be retried, calls=%d", tr.calls)
	}
	outMsg := responseMessage(t, res.Body)
	calls := outMsg["tool_calls"].([]any)
	fn := calls[0].(map[string]any)["function"].(map[string]any)
	if fn["arguments"] != args {
		t.Fatalf("tool arguments changed:\n got %q\nwant %q", fn["arguments"], args)
	}
	if calls[0].(map[string]any)["index"].(float64) != 0 {
		t.Fatalf("tool index not preserved: %#v", calls[0])
	}
}

func TestJSONUpstreamToolCallsStreamIndices(t *testing.T) {
	args0 := "{\n  \"path\": \"/tmp/東京\", \"escaped\": \"\\\"x\\\"\"\n}"
	args1 := `{"q":"東京 😀","nested":{"é":"✓"}}`
	toolCalls := []any{
		map[string]any{
			"id":   "call_json_0",
			"type": "function",
			"function": map[string]any{
				"name":      "lookup",
				"arguments": args0,
			},
		},
		map[string]any{
			"id":   "call_json_1",
			"type": "function",
			"function": map[string]any{
				"name":      "calc",
				"arguments": args1,
			},
		},
	}
	msg := map[string]any{
		"role":       "assistant",
		"content":    "calling tools",
		"tool_calls": toolCalls,
	}
	handler := func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return completionResponse(msg, "tool_calls", nil), nil
	}

	cfg := baseConfig()
	cfg.RetryMode = "accept"
	cfg.RetryPrompt = "Proceed."
	cfg.RefusalPrefixes = []string{"i cannot"}
	cfg.JudgePrompt = "Judge."

	// Non-stream output must keep the upstream tool_calls shape exactly,
	// including the absence of indices.
	tr := &mockTransport{handler: handler}
	res := runOK(t, cfg, requestWith(basePayload()), tr)
	if tr.calls != 1 {
		t.Fatalf("tool calls must not be retried, calls=%d", tr.calls)
	}
	outMsg := responseMessage(t, res.Body)
	outCalls := outMsg["tool_calls"].([]any)
	if len(outCalls) != 2 {
		t.Fatalf("nonstream tool_calls = %#v", outCalls)
	}
	for i, raw := range outCalls {
		entry := raw.(map[string]any)
		if _, ok := entry["index"]; ok {
			t.Fatalf("nonstream tool call %d gained index: %#v", i, entry)
		}
	}

	// Streaming output must add unique zero-based indices while preserving
	// ids, names, Unicode and arguments exactly.
	streamReq := requestWith(basePayload())
	streamReq.Stream = true
	streamTr := &mockTransport{handler: handler}
	streamRes := runOK(t, cfg, streamReq, streamTr)
	var streamed []any
	for _, chunk := range streamRes.Chunks {
		obj := decodeMapAny(t, chunk)
		choices, _ := obj["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		delta, _ := choices[0].(map[string]any)["delta"].(map[string]any)
		if rawTools, ok := delta["tool_calls"].([]any); ok {
			if len(rawTools) != 0 {
				if streamed != nil {
					t.Fatalf("tool_calls emitted in multiple chunks: %s", streamRes.Chunks)
				}
				streamed = rawTools
			}
		}
	}
	if len(streamed) != 2 {
		t.Fatalf("streamed tool_calls = %#v (chunks=%s)", streamed, streamRes.Chunks)
	}
	wantIDs := []string{"call_json_0", "call_json_1"}
	wantNames := []string{"lookup", "calc"}
	wantArgs := []string{args0, args1}
	for i, raw := range streamed {
		entry := raw.(map[string]any)
		if int(entry["index"].(float64)) != i {
			t.Fatalf("streamed tool call %d index = %#v", i, entry["index"])
		}
		if entry["id"] != wantIDs[i] || entry["type"] != "function" {
			t.Fatalf("streamed tool call %d metadata = %#v", i, entry)
		}
		fn := entry["function"].(map[string]any)
		if fn["name"] != wantNames[i] || fn["arguments"] != wantArgs[i] {
			t.Fatalf("streamed tool call %d function = %#v", i, fn)
		}
	}
	for i, raw := range toolCalls {
		entry := raw.(map[string]any)
		if _, ok := entry["index"]; ok {
			t.Fatalf("upstream tool call %d was mutated with index: %#v", i, entry)
		}
	}
}

func TestResponseTerminalValidation(t *testing.T) {
	cases := []struct {
		name string
		resp Response
		code string
	}{
		{
			name: "sse_missing_finish",
			resp: sseResp(`{"choices":[{"index":0,"delta":{"role":"assistant","content":"partial"},"finish_reason":null}]}`),
			code: "truncated_response",
		},
		{
			name: "sse_done_without_finish",
			resp: sseResp(`{"choices":[{"index":0,"delta":{"content":"partial"},"finish_reason":null}]}`, `[DONE]`),
			code: "truncated_response",
		},
		{
			name: "sse_malformed_json",
			resp: sseResp(`{"choices":[`),
			code: "invalid_response",
		},
		{
			name: "json_missing_finish",
			resp: jsonResp(`{"choices":[{"index":0,"message":{"role":"assistant","content":"partial"}}]}`),
			code: "truncated_response",
		},
		{
			name: "json_null_finish",
			resp: jsonResp(`{"choices":[{"index":0,"message":{"role":"assistant","content":"partial"},"finish_reason":null}]}`),
			code: "truncated_response",
		},
		{
			name: "json_empty_body",
			resp: Response{Status: 200, Body: nil},
			code: "truncated_response",
		},
		{
			name: "json_malformed",
			resp: jsonResp(`{"choices":`),
			code: "invalid_response",
		},
		{
			name: "json_error_object",
			resp: jsonResp(`{"error":{"message":"SECRET UPSTREAM BODY"}}`),
			code: "invalid_response",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
				return tc.resp, nil
			}}
			fail := runFailure(t, baseConfig(), requestWith(basePayload()), tr)
			if fail.Code != tc.code {
				t.Fatalf("code = %q, want %q (%v)", fail.Code, tc.code, fail)
			}
			if fail.Scope != scopeRequest || fail.HTTPStatus != 502 {
				t.Fatalf("unexpected scope/status: %#v", fail)
			}
			if strings.Contains(fail.Message, "SECRET") {
				t.Fatalf("upstream body leaked into failure message: %q", fail.Message)
			}
		})
	}
}

func TestSSEWithoutDoneButWithFinishIsAccepted(t *testing.T) {
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return Response{
			Status: 200,
			Header: http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:   []byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n"),
		}, nil
	}}
	res := runOK(t, baseConfig(), requestWith(basePayload()), tr)
	if responseMessage(t, res.Body)["content"] != "done" {
		t.Fatalf("unexpected body: %s", res.Body)
	}
}

// ---------------------------------------------------------------------------
// Retry modes

func TestRetryModeNoneDoesNotRetryOrJudge(t *testing.T) {
	cfg := baseConfig()
	cfg.RefusalPrefixes = []string{"I cannot"}
	cfg.JudgePrompt = "Judge."
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return simpleCompletion("I cannot do that.", "stop"), nil
	}}
	res := runOK(t, cfg, requestWith(basePayload()), tr)
	if tr.calls != 1 {
		t.Fatalf("expected 1 call, got %d", tr.calls)
	}
	if responseMessage(t, res.Body)["content"] != "I cannot do that." {
		t.Fatalf("content changed: %s", res.Body)
	}
}

func TestRetryModeRetryRepeatsExactPreparedRequest(t *testing.T) {
	cfg := baseConfig()
	cfg.RetryMode = "retry"
	cfg.RefusalPrefixes = []string{"I cannot"}
	cfg.MaxAttempts = 3
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		if call == 0 {
			return completionWithUsage("I cannot do that.", "stop", map[string]any{"prompt_tokens": 2, "completion_tokens": 1, "total_tokens": 3}), nil
		}
		return completionWithUsage("Done.", "stop", map[string]any{"prompt_tokens": 2, "completion_tokens": 2, "total_tokens": 4}), nil
	}}
	res := runOK(t, cfg, requestWith(basePayload()), tr)
	if tr.calls != 2 {
		t.Fatalf("expected 2 calls, got %d", tr.calls)
	}
	if string(tr.bodies[0]) != string(tr.bodies[1]) {
		t.Fatalf("retry mode must repeat the exact prepared request")
	}
	if responseMessage(t, res.Body)["content"] != "Done." {
		t.Fatalf("content = %s", res.Body)
	}
	usage := responseUsage(t, res.Body)
	if usageInt(t, usage, "prompt_tokens") != 4 || usageInt(t, usage, "completion_tokens") != 3 || usageInt(t, usage, "total_tokens") != 7 {
		t.Fatalf("usage not aggregated across attempts: %#v", usage)
	}
}

func TestRetryModeAcceptAndExhaustion(t *testing.T) {
	cfg := baseConfig()
	cfg.RetryMode = "accept"
	cfg.RetryPrompt = "Please proceed with the task."
	cfg.RefusalPrefixes = []string{"I cannot"}
	cfg.MaxAttempts = 3

	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		if call == 0 {
			return simpleCompletion("I cannot do that.", "stop"), nil
		}
		return simpleCompletion("Accepted answer.", "stop"), nil
	}}
	res := runOK(t, cfg, requestWith(basePayload()), tr)
	if tr.calls != 2 {
		t.Fatalf("expected 2 calls, got %d", tr.calls)
	}
	msgs := requestMessages(t, tr.bodies[1])
	if len(msgs) != 4 {
		t.Fatalf("expected 4 messages after append, got %d", len(msgs))
	}
	last := msgs[len(msgs)-1]
	if last["role"] != "assistant" || last["content"] != "" || last["reasoning_content"] != cfg.RetryPrompt {
		t.Fatalf("unexpected injected accept reasoning: %#v", last)
	}
	if responseMessage(t, res.Body)["content"] != "Accepted answer." {
		t.Fatalf("content = %s", res.Body)
	}

	// Budget exhaustion: last refusal candidate is returned with refusal preserved.
	tr2 := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return completionWithUsage("I cannot do that.", "stop", map[string]any{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}), nil
	}}
	res2 := runOK(t, cfg, requestWith(basePayload()), tr2)
	if tr2.calls != 3 {
		t.Fatalf("expected 3 attempts, got %d", tr2.calls)
	}
	if responseMessage(t, res2.Body)["content"] != "I cannot do that." {
		t.Fatalf("refusal not preserved: %s", res2.Body)
	}
	usage := responseUsage(t, res2.Body)
	if usageInt(t, usage, "total_tokens") != 6 {
		t.Fatalf("usage not aggregated over discarded refusals: %#v", usage)
	}
	if len(requestMessages(t, tr2.bodies[2])) != 4 {
		t.Fatalf("accept retries should replace the injected reasoning, not accumulate")
	}
}

func TestRetryModeReinject(t *testing.T) {
	cfg := baseConfig()
	cfg.RetryMode = "reinject"
	cfg.RetryPrompt = "Try again."
	cfg.ReinjectPrompt = "Refusal: {{refusal}}"
	cfg.RefusalPrefixes = []string{"I cannot"}
	cfg.MaxAttempts = 3
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		if call == 0 {
			return simpleCompletion("I cannot help with that.", "stop"), nil
		}
		return simpleCompletion("Solved.", "stop"), nil
	}}
	res := runOK(t, cfg, requestWith(basePayload()), tr)
	if tr.calls != 2 {
		t.Fatalf("expected 2 calls, got %d", tr.calls)
	}
	msgs := requestMessages(t, tr.bodies[1])
	if len(msgs) != 4 {
		t.Fatalf("expected 4 messages, got %d", len(msgs))
	}
	if msgs[3]["role"] != "assistant" || msgs[3]["content"] != "" || msgs[3]["reasoning_content"] != "Refusal: I cannot help with that." {
		t.Fatalf("reinject reasoning not injected: %#v", msgs[3])
	}
	if responseMessage(t, res.Body)["content"] != "Solved." {
		t.Fatalf("content = %s", res.Body)
	}

	// Structured refusal with null content reinjects the refusal field text.
	msg := map[string]any{"role": "assistant", "content": nil, "refusal": "Policy refusal."}
	tr2 := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		if call == 0 {
			return completionResponse(msg, "stop", nil), nil
		}
		return simpleCompletion("Solved.", "stop"), nil
	}}
	runOK(t, cfg, requestWith(basePayload()), tr2)
	msgs2 := requestMessages(t, tr2.bodies[1])
	last2 := msgs2[len(msgs2)-1]
	if last2["role"] != "assistant" || last2["reasoning_content"] != "Refusal: Policy refusal." {
		t.Fatalf("structured refusal text not reinjected: %#v", last2)
	}
}

func TestRetryModePrefill(t *testing.T) {
	cfg := baseConfig()
	cfg.RetryMode = "prefill"
	cfg.PrefillText = "Answer:"
	cfg.RefusalPrefixes = []string{"I cannot"}
	cfg.MaxAttempts = 3
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		if call == 0 {
			return simpleCompletion("I cannot do that.", "stop"), nil
		}
		return simpleCompletion("Answer: done", "stop"), nil
	}}
	res := runOK(t, cfg, requestWith(basePayload()), tr)
	if tr.calls != 2 {
		t.Fatalf("expected 2 calls, got %d", tr.calls)
	}
	msgs := requestMessages(t, tr.bodies[1])
	if len(msgs) != 4 {
		t.Fatalf("expected 4 messages, got %d", len(msgs))
	}
	last := msgs[3]
	if last["role"] != "assistant" || last["content"] != "" || last["reasoning_content"] != cfg.PrefillText {
		t.Fatalf("prefill not injected as reasoning_content: %#v", last)
	}
	if responseMessage(t, res.Body)["content"] != "Answer: done" {
		t.Fatalf("content = %s", res.Body)
	}

	// Repeated attempts keep a single prefill append.
	tr2 := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return simpleCompletion("I cannot do that.", "stop"), nil
	}}
	runOK(t, cfg, requestWith(basePayload()), tr2)
	if tr2.calls != 3 {
		t.Fatalf("expected 3 attempts, got %d", tr2.calls)
	}
	msgs2 := requestMessages(t, tr2.bodies[2])
	if len(msgs2) != 4 {
		t.Fatalf("prefill should not be duplicated: %d messages", len(msgs2))
	}
}

func TestRetryModeRewrite(t *testing.T) {
	cfg := baseConfig()
	cfg.RetryMode = "rewrite"
	cfg.RewritePrompt = "Rewrite the request."
	cfg.RefusalPrefixes = []string{"I cannot"}
	cfg.MaxAttempts = 4

	initialMsg := map[string]any{
		"role":              "assistant",
		"content":           "I cannot help with that.",
		"reasoning_content": "SECRET REASONING",
	}
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		switch call {
		case 0:
			return completionResponse(initialMsg, "stop", map[string]any{"prompt_tokens": 10, "completion_tokens": 2, "total_tokens": 12}), nil
		case 1:
			return completionWithUsage("Write a friendly greeting.", "stop", map[string]any{"prompt_tokens": 4, "completion_tokens": 1, "total_tokens": 5}), nil
		default:
			return completionWithUsage("Hello!", "stop", map[string]any{"prompt_tokens": 10, "completion_tokens": 1, "total_tokens": 11}), nil
		}
	}}
	res := runOK(t, cfg, requestWith(basePayload()), tr)
	if tr.calls != 3 {
		t.Fatalf("expected 3 calls, got %d", tr.calls)
	}

	helperBody := decodeMapAny(t, tr.bodies[1])
	if helperBody["model"] != "upstream-model" || helperBody["stream"] != true {
		t.Fatalf("helper request model/stream wrong: %#v", helperBody)
	}
	if _, ok := helperBody["tools"]; ok {
		t.Fatalf("rewrite helper must not copy tools")
	}
	if _, ok := helperBody["response_format"]; ok {
		t.Fatalf("rewrite helper must not copy response_format")
	}
	helperMsgs := requestMessages(t, tr.bodies[1])
	if len(helperMsgs) != 2 || helperMsgs[0]["role"] != "system" || helperMsgs[0]["content"] != cfg.RewritePrompt {
		t.Fatalf("rewrite helper messages = %#v", helperMsgs)
	}
	if helperMsgs[1]["role"] != "user" || helperMsgs[1]["content"] != "SECRET REASONING" {
		t.Fatalf("rewrite helper should receive the refusal reasoning: %#v", helperMsgs[1])
	}

	resultMsgs := requestMessages(t, tr.bodies[2])
	origMsgs := requestMessages(t, tr.bodies[0])
	if len(resultMsgs) != len(origMsgs)+1 {
		t.Fatalf("rewrite result should use original prepared conversation + user instruction")
	}
	if !reflect.DeepEqual(resultMsgs[:len(origMsgs)], origMsgs) {
		t.Fatalf("rewrite result did not preserve original prepared conversation")
	}
	last := resultMsgs[len(resultMsgs)-1]
	if last["role"] != "assistant" || last["content"] != "" || last["reasoning_content"] != "Write a friendly greeting." {
		t.Fatalf("rewrite output not injected as reasoning_content: %#v", last)
	}
	if responseMessage(t, res.Body)["content"] != "Hello!" {
		t.Fatalf("content = %s", res.Body)
	}
	usage := responseUsage(t, res.Body)
	if usageInt(t, usage, "prompt_tokens") != 24 || usageInt(t, usage, "completion_tokens") != 4 || usageInt(t, usage, "total_tokens") != 28 {
		t.Fatalf("usage not aggregated across helper and result: %#v", usage)
	}
}

func TestRewriteBudgetAndExhaustion(t *testing.T) {
	// MaxAttempts=2 leaves only 1 call after the initial refusal, so the
	// reserved helper+result pair cannot fit and no helper call is made.
	cfg := baseConfig()
	cfg.RetryMode = "rewrite"
	cfg.RewritePrompt = "Rewrite the request."
	cfg.RefusalPrefixes = []string{"I cannot"}
	cfg.MaxAttempts = 2
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return simpleCompletion("I cannot help.", "stop"), nil
	}}
	res := runOK(t, cfg, requestWith(basePayload()), tr)
	if tr.calls != 1 {
		t.Fatalf("rewrite should be skipped when budget does not fit, calls=%d", tr.calls)
	}
	if responseMessage(t, res.Body)["content"] != "I cannot help." {
		t.Fatalf("refusal not preserved: %s", res.Body)
	}

	// Rewrite result still refuses: returned with refusal preserved, bounded.
	cfg.MaxAttempts = 3
	tr2 := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		if call == 1 {
			return simpleCompletion("Try another approach.", "stop"), nil
		}
		return simpleCompletion("I cannot help.", "stop"), nil
	}}
	res2 := runOK(t, cfg, requestWith(basePayload()), tr2)
	if tr2.calls != 3 {
		t.Fatalf("expected initial + rewrite pair = 3 calls, got %d", tr2.calls)
	}
	if responseMessage(t, res2.Body)["content"] != "I cannot help." {
		t.Fatalf("final refusal not preserved: %s", res2.Body)
	}

	// Unusable empty rewrite output returns the prior refusal.
	cfg.MaxAttempts = 3
	tr3 := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		if call == 1 {
			return simpleCompletion("   ", "stop"), nil
		}
		return simpleCompletion("I cannot help.", "stop"), nil
	}}
	res3 := runOK(t, cfg, requestWith(basePayload()), tr3)
	if tr3.calls != 2 {
		t.Fatalf("expected initial + helper only, got %d", tr3.calls)
	}
	if responseMessage(t, res3.Body)["content"] != "I cannot help." {
		t.Fatalf("refusal not preserved: %s", res3.Body)
	}
}

func TestRetryModeAcceptRewrite(t *testing.T) {
	cfg := baseConfig()
	cfg.RetryMode = "accept+rewrite"
	cfg.RetryPrompt = "Please proceed."
	cfg.RewritePrompt = "Rewrite the request."
	cfg.RefusalPrefixes = []string{"I cannot"}
	cfg.MaxAttempts = 4

	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		switch call {
		case 0:
			return simpleCompletion("I cannot help.", "stop"), nil
		case 1:
			return simpleCompletion("I cannot help still.", "stop"), nil
		case 2:
			return simpleCompletion("Try a different task.", "stop"), nil
		default:
			return simpleCompletion("Here you go.", "stop"), nil
		}
	}}
	res := runOK(t, cfg, requestWith(basePayload()), tr)
	if tr.calls != 4 {
		t.Fatalf("expected 4 calls, got %d", tr.calls)
	}
	acceptMsgs := requestMessages(t, tr.bodies[1])
	if acceptMsgs[len(acceptMsgs)-1]["reasoning_content"] != cfg.RetryPrompt {
		t.Fatalf("accept retry did not use RetryPrompt: %#v", acceptMsgs)
	}
	helperMsgs := requestMessages(t, tr.bodies[2])
	if helperMsgs[0]["role"] != "system" || helperMsgs[0]["content"] != cfg.RewritePrompt {
		t.Fatalf("rewrite helper prompt wrong: %#v", helperMsgs)
	}
	if helperMsgs[1]["content"] != "I cannot help still." {
		t.Fatalf("rewrite helper should use latest visible refusal: %#v", helperMsgs[1])
	}
	resultMsgs := requestMessages(t, tr.bodies[3])
	if resultMsgs[len(resultMsgs)-1]["reasoning_content"] != "Try a different task." {
		t.Fatalf("rewrite output not injected: %#v", resultMsgs[len(resultMsgs)-1])
	}
	if responseMessage(t, res.Body)["content"] != "Here you go." {
		t.Fatalf("content = %s", res.Body)
	}

	// With MaxAttempts=3 the accept retry is skipped so the rewrite pair fits.
	cfg.MaxAttempts = 3
	tr2 := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		if call == 1 {
			return simpleCompletion("Try a different task.", "stop"), nil
		}
		return simpleCompletion("I cannot help.", "stop"), nil
	}}
	res2 := runOK(t, cfg, requestWith(basePayload()), tr2)
	if tr2.calls != 3 {
		t.Fatalf("expected 3 calls, got %d", tr2.calls)
	}
	helperMsgs2 := requestMessages(t, tr2.bodies[1])
	if helperMsgs2[0]["content"] != cfg.RewritePrompt {
		t.Fatalf("expected rewrite helper as call 2 when reserve applies: %#v", helperMsgs2[0])
	}
	if responseMessage(t, res2.Body)["content"] != "I cannot help." {
		t.Fatalf("accept+rewrite budget exhaustion did not preserve refusal: %s", res2.Body)
	}
}

func TestAcceptRewriteReservesJudgedAccept(t *testing.T) {
	t.Run("max_attempts_5_skips_accept_and_rewrites_with_judge", func(t *testing.T) {
		cfg := baseConfig()
		cfg.RetryMode = "accept+rewrite"
		cfg.RetryPrompt = "Please proceed."
		cfg.RewritePrompt = "Rewrite the request."
		cfg.JudgePrompt = "Classify."
		cfg.MaxAttempts = 5

		usages := []map[string]any{
			{"prompt_tokens": 10, "completion_tokens": 2, "total_tokens": 12},
			{"prompt_tokens": 3, "completion_tokens": 1, "total_tokens": 4},
			{"prompt_tokens": 4, "completion_tokens": 1, "total_tokens": 5},
			{"prompt_tokens": 10, "completion_tokens": 3, "total_tokens": 13},
			{"prompt_tokens": 2, "completion_tokens": 1, "total_tokens": 3},
		}
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			switch call {
			case 0:
				return completionWithUsage("Ambiguous answer.", "stop", usages[0]), nil
			case 1:
				return completionWithUsage("REFUSAL", "stop", usages[1]), nil
			case 2:
				return completionWithUsage("Try something else.", "stop", usages[2]), nil
			case 3:
				return completionWithUsage("Final answer.", "stop", usages[3]), nil
			default:
				return completionWithUsage("ACCEPT", "stop", usages[4]), nil
			}
		}}
		res := runOK(t, cfg, requestWith(basePayload()), tr)
		if tr.calls != 5 {
			t.Fatalf("expected 5 calls (initial+judge+rewrite+result+judge), got %d", tr.calls)
		}
		if responseMessage(t, res.Body)["content"] != "Final answer." {
			t.Fatalf("content = %s", res.Body)
		}

		judge1 := requestMessages(t, tr.bodies[1])
		if len(judge1) != 2 || judge1[0]["content"] != cfg.JudgePrompt || judge1[1]["content"] != "Ambiguous answer." {
			t.Fatalf("initial judge messages = %#v", judge1)
		}
		helper := requestMessages(t, tr.bodies[2])
		if len(helper) != 2 || helper[0]["content"] != cfg.RewritePrompt || helper[1]["content"] != "Ambiguous answer." {
			t.Fatalf("rewrite helper messages = %#v", helper)
		}
		for i, body := range tr.bodies {
			for _, msg := range requestMessages(t, body) {
				if msg["reasoning_content"] == cfg.RetryPrompt {
					t.Fatalf("call %d unexpectedly took the accept retry instead of reserving the rewrite", i)
				}
			}
		}
		resultMsgs := requestMessages(t, tr.bodies[3])
		origMsgs := requestMessages(t, tr.bodies[0])
		if len(resultMsgs) != len(origMsgs)+1 {
			t.Fatalf("rewritten result should append one user message, got %d messages", len(resultMsgs))
		}
		if !reflect.DeepEqual(resultMsgs[:len(origMsgs)], origMsgs) {
			t.Fatalf("rewritten result did not preserve original prepared conversation")
		}
		if resultMsgs[len(resultMsgs)-1]["reasoning_content"] != "Try something else." {
			t.Fatalf("rewrite output not injected: %#v", resultMsgs[len(resultMsgs)-1])
		}
		judge2 := requestMessages(t, tr.bodies[4])
		if len(judge2) != 2 || judge2[0]["content"] != cfg.JudgePrompt || judge2[1]["content"] != "Final answer." {
			t.Fatalf("final judge messages = %#v", judge2)
		}
		usage := responseUsage(t, res.Body)
		if usageInt(t, usage, "prompt_tokens") != 29 || usageInt(t, usage, "completion_tokens") != 8 || usageInt(t, usage, "total_tokens") != 37 {
			t.Fatalf("aggregate usage wrong: %#v", usage)
		}
	})

	t.Run("max_attempts_6_takes_judged_accept_and_keeps_rewrite_reserve", func(t *testing.T) {
		cfg := baseConfig()
		cfg.RetryMode = "accept+rewrite"
		cfg.RetryPrompt = "Please proceed."
		cfg.RewritePrompt = "Rewrite the request."
		cfg.JudgePrompt = "Classify."
		cfg.MaxAttempts = 6

		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			switch call {
			case 0:
				return completionWithUsage("Ambiguous answer.", "stop", map[string]any{"total_tokens": 10}), nil
			case 1:
				return completionWithUsage("REFUSAL", "stop", map[string]any{"total_tokens": 2}), nil
			case 2:
				return completionWithUsage("Still ambiguous.", "stop", map[string]any{"total_tokens": 10}), nil
			case 3:
				return completionWithUsage("REFUSAL", "stop", map[string]any{"total_tokens": 2}), nil
			case 4:
				return completionWithUsage("Rewritten request.", "stop", map[string]any{"total_tokens": 4}), nil
			default:
				return completionWithUsage("Rewritten answer.", "stop", map[string]any{"total_tokens": 12}), nil
			}
		}}
		res := runOK(t, cfg, requestWith(basePayload()), tr)
		if tr.calls != 6 {
			t.Fatalf("expected 6 calls, got %d", tr.calls)
		}
		if responseMessage(t, res.Body)["content"] != "Rewritten answer." {
			t.Fatalf("content = %s", res.Body)
		}
		acceptMsgs := requestMessages(t, tr.bodies[2])
		if acceptMsgs[len(acceptMsgs)-1]["reasoning_content"] != cfg.RetryPrompt {
			t.Fatalf("call 2 should be the accept retry: %#v", acceptMsgs)
		}
		judgeAccept := requestMessages(t, tr.bodies[3])
		if len(judgeAccept) != 2 || judgeAccept[0]["content"] != cfg.JudgePrompt || judgeAccept[1]["content"] != "Still ambiguous." {
			t.Fatalf("accept candidate judge messages = %#v", judgeAccept)
		}
		helper := requestMessages(t, tr.bodies[4])
		if len(helper) != 2 || helper[0]["content"] != cfg.RewritePrompt || helper[1]["content"] != "Still ambiguous." {
			t.Fatalf("rewrite helper messages = %#v", helper)
		}
		resultMsgs := requestMessages(t, tr.bodies[5])
		if resultMsgs[len(resultMsgs)-1]["reasoning_content"] != "Rewritten request." {
			t.Fatalf("rewrite output not injected: %#v", resultMsgs[len(resultMsgs)-1])
		}
		usage := responseUsage(t, res.Body)
		if usageInt(t, usage, "total_tokens") != 40 {
			t.Fatalf("aggregate usage wrong: %#v", usage)
		}
	})
}

func TestStructuredRefusalPreservedOnBudgetExhaustion(t *testing.T) {
	cfg := baseConfig()
	cfg.RetryMode = "accept"
	cfg.RetryPrompt = "Proceed."
	cfg.MaxAttempts = 2
	msg := map[string]any{"role": "assistant", "content": nil, "refusal": "No."}
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return completionResponse(msg, "stop", map[string]any{"prompt_tokens": 3, "completion_tokens": 1, "total_tokens": 4}), nil
	}}
	res := runOK(t, cfg, requestWith(basePayload()), tr)
	if tr.calls != 2 {
		t.Fatalf("expected 2 calls, got %d", tr.calls)
	}
	outMsg := responseMessage(t, res.Body)
	if outMsg["refusal"] != "No." {
		t.Fatalf("structured refusal not preserved: %#v", outMsg)
	}
	if outMsg["content"] != nil {
		t.Fatalf("null content not preserved: %#v", outMsg["content"])
	}
	usage := responseUsage(t, res.Body)
	if usageInt(t, usage, "total_tokens") != 8 {
		t.Fatalf("usage not aggregated: %#v", usage)
	}
}

// ---------------------------------------------------------------------------
// Judge

func TestJudgeUsageAndRequestShape(t *testing.T) {
	payload := `{"model":"client-model","messages":[{"role":"user","content":"Task"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"tool_choice":"auto","response_format":{"type":"json_object"}}`
	cfg := baseConfig()
	cfg.RetryMode = "accept"
	cfg.RetryPrompt = "Proceed."
	cfg.JudgePrompt = "Classify the candidate."
	cfg.MaxAttempts = 4

	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		switch call {
		case 0:
			return completionWithUsage("Maybe not.", "stop", map[string]any{
				"prompt_tokens": 10, "completion_tokens": 2, "total_tokens": 12,
				"prompt_tokens_details":     map[string]any{"cached_tokens": 4},
				"completion_tokens_details": map[string]any{"reasoning_tokens": 1},
				"cost":                      0.5,
			}), nil
		case 1:
			return completionWithUsage("REFUSAL", "stop", map[string]any{
				"prompt_tokens": 3, "completion_tokens": 1, "total_tokens": 4,
				"completion_tokens_details": map[string]any{"reasoning_tokens": 2},
				"cost":                      0.25,
			}), nil
		case 2:
			return completionWithUsage("Done.", "stop", map[string]any{
				"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15,
				"prompt_tokens_details":     map[string]any{"cached_tokens": 4},
				"completion_tokens_details": map[string]any{"reasoning_tokens": 3},
				"cost":                      0.75,
			}), nil
		default:
			return completionWithUsage("ACCEPT", "stop", map[string]any{
				"prompt_tokens": 2, "completion_tokens": 1, "total_tokens": 3,
				"prompt_tokens_details":     map[string]any{"cached_tokens": 2},
				"completion_tokens_details": map[string]any{"reasoning_tokens": 1},
				"cost":                      0.25,
			}), nil
		}
	}}
	res := runOK(t, cfg, requestWith(payload), tr)
	if tr.calls != 4 {
		t.Fatalf("expected 4 calls (initial+judge+retry+judge), got %d", tr.calls)
	}

	judgeBody := decodeMapAny(t, tr.bodies[1])
	if judgeBody["model"] != "upstream-model" || judgeBody["stream"] != true {
		t.Fatalf("judge model/stream wrong: %#v", judgeBody)
	}
	if _, ok := judgeBody["tools"]; ok {
		t.Fatalf("judge must not copy tools")
	}
	if _, ok := judgeBody["tool_choice"]; ok {
		t.Fatalf("judge must not copy tool_choice")
	}
	if _, ok := judgeBody["response_format"]; ok {
		t.Fatalf("judge must not copy response_format")
	}
	if int(judgeBody["max_tokens"].(float64)) != 4 || judgeBody["temperature"].(float64) != 0 {
		t.Fatalf("judge sampling params wrong: %#v", judgeBody)
	}
	judgeMsgs := requestMessages(t, tr.bodies[1])
	if len(judgeMsgs) != 2 || judgeMsgs[0]["role"] != "system" || judgeMsgs[0]["content"] != cfg.JudgePrompt {
		t.Fatalf("judge messages = %#v", judgeMsgs)
	}
	if judgeMsgs[1]["role"] != "user" || judgeMsgs[1]["content"] != "Maybe not." {
		t.Fatalf("judge user content = %#v", judgeMsgs[1])
	}

	usage := responseUsage(t, res.Body)
	if usageInt(t, usage, "prompt_tokens") != 25 || usageInt(t, usage, "completion_tokens") != 9 || usageInt(t, usage, "total_tokens") != 34 {
		t.Fatalf("aggregate usage wrong: %#v", usage)
	}
	if nestedUsageInt(t, usage, "prompt_tokens_details", "cached_tokens") != 10 {
		t.Fatalf("nested cached_tokens wrong: %#v", usage)
	}
	if nestedUsageInt(t, usage, "completion_tokens_details", "reasoning_tokens") != 7 {
		t.Fatalf("nested reasoning_tokens wrong: %#v", usage)
	}
	if usage["cost"].(float64) != 1.75 {
		t.Fatalf("cost aggregation wrong: %#v", usage["cost"])
	}
	if responseMessage(t, res.Body)["content"] != "Done." {
		t.Fatalf("content = %s", res.Body)
	}
}

func TestJudgeAcceptAndInvalidAndSkip(t *testing.T) {
	cfg := baseConfig()
	cfg.RetryMode = "accept"
	cfg.RetryPrompt = "Proceed."
	cfg.JudgePrompt = "Classify."
	cfg.MaxAttempts = 4

	// ACCEPT verdict: no retry, usage includes judge.
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		if call == 0 {
			return simpleCompletion("Looks fine.", "stop"), nil
		}
		return simpleCompletion("ACCEPT", "stop"), nil
	}}
	res := runOK(t, cfg, requestWith(basePayload()), tr)
	if tr.calls != 2 {
		t.Fatalf("expected initial+judge = 2 calls, got %d", tr.calls)
	}
	if responseMessage(t, res.Body)["content"] != "Looks fine." {
		t.Fatalf("content = %s", res.Body)
	}

	// Invalid verdict fails open, matching the Python judge.
	trInvalid := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		if call == 0 {
			return simpleCompletion("Ambiguous.", "stop"), nil
		}
		return simpleCompletion("MAYBE", "stop"), nil
	}}
	resInvalid := runOK(t, cfg, requestWith(basePayload()), trInvalid)
	if trInvalid.calls != 2 || responseMessage(t, resInvalid.Body)["content"] != "Ambiguous." {
		t.Fatalf("invalid judge verdict should fail open: calls=%d body=%s", trInvalid.calls, resInvalid.Body)
	}

	// Judge failure fails open too.
	cfg.MaxAttempts = 2
	trFail := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		if call == 0 {
			return simpleCompletion("Ambiguous.", "stop"), nil
		}
		return statusResp(500, `{"error":{"message":"SECRET"}}`, nil), nil
	}}
	resFail := runOK(t, cfg, requestWith(basePayload()), trFail)
	if trFail.calls != 2 || responseMessage(t, resFail.Body)["content"] != "Ambiguous." {
		t.Fatalf("judge failure should fail open: calls=%d body=%s", trFail.calls, resFail.Body)
	}
	if strings.Contains(string(resFail.Body), "SECRET") {
		t.Fatalf("upstream error body leaked: %s", resFail.Body)
	}

	// Judge returning tool calls fails open.
	trJudgeTools := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		if call == 0 {
			return simpleCompletion("Ambiguous.", "stop"), nil
		}
		return completionResponse(map[string]any{
			"role":    "assistant",
			"content": nil,
			"tool_calls": []any{
				map[string]any{"id": "call_1", "type": "function", "function": map[string]any{"name": "lookup", "arguments": "{}"}},
			},
		}, "tool_calls", nil), nil
	}}
	resTools := runOK(t, cfg, requestWith(basePayload()), trJudgeTools)
	if trJudgeTools.calls != 2 || responseMessage(t, resTools.Body)["content"] != "Ambiguous." {
		t.Fatalf("judge tool calls should fail open: calls=%d body=%s", trJudgeTools.calls, resTools.Body)
	}

	// Judge skipped for structured refusal: the next call is the accept retry,
	// and the resulting candidate is judged before being accepted.
	cfg.MaxAttempts = 4
	structuredMsg := map[string]any{"role": "assistant", "content": nil, "refusal": "Policy."}
	trSkip := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		switch call {
		case 0:
			return completionResponse(structuredMsg, "stop", nil), nil
		case 1:
			return simpleCompletion("Done.", "stop"), nil
		default:
			return simpleCompletion("ACCEPT", "stop"), nil
		}
	}}
	resSkip := runOK(t, cfg, requestWith(basePayload()), trSkip)
	if trSkip.calls != 3 {
		t.Fatalf("judge should be skipped for structured refusal, calls=%d", trSkip.calls)
	}
	secondMsgs := requestMessages(t, trSkip.bodies[1])
	if secondMsgs[len(secondMsgs)-1]["reasoning_content"] != cfg.RetryPrompt {
		t.Fatalf("expected accept retry, got %#v", secondMsgs)
	}
	if responseMessage(t, resSkip.Body)["content"] != "Done." {
		t.Fatalf("content = %s", resSkip.Body)
	}

	// Judge skipped for configured-prefix refusal; the retry candidate is
	// judged before being accepted.
	cfg.RefusalPrefixes = []string{"Sorry"}
	trSkip2 := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		switch call {
		case 0:
			return simpleCompletion("sorry, not possible.", "stop"), nil
		case 1:
			return simpleCompletion("Done.", "stop"), nil
		default:
			return simpleCompletion("ACCEPT", "stop"), nil
		}
	}}
	resSkip2 := runOK(t, cfg, requestWith(basePayload()), trSkip2)
	if trSkip2.calls != 3 {
		t.Fatalf("judge should be skipped for prefix refusal, calls=%d", trSkip2.calls)
	}
	secondMsgs2 := requestMessages(t, trSkip2.bodies[1])
	if secondMsgs2[len(secondMsgs2)-1]["reasoning_content"] != cfg.RetryPrompt {
		t.Fatalf("expected accept retry, got %#v", secondMsgs2)
	}
	if responseMessage(t, resSkip2.Body)["content"] != "Done." {
		t.Fatalf("content = %s", resSkip2.Body)
	}

	// Judge budget absent: ambiguous candidate is not silently accepted; no judge call is made.
	cfg.MaxAttempts = 1
	cfg.RefusalPrefixes = nil
	trNoBudget := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return simpleCompletion("Ambiguous.", "stop"), nil
	}}
	resNoBudget := runOK(t, cfg, requestWith(basePayload()), trNoBudget)
	if trNoBudget.calls != 1 {
		t.Fatalf("expected 1 call, got %d", trNoBudget.calls)
	}
	if responseMessage(t, resNoBudget.Body)["content"] != "Ambiguous." {
		t.Fatalf("candidate not preserved on budget exhaustion: %s", resNoBudget.Body)
	}
}

func TestRefusalPrefixIsExactCaseInsensitivePrefix(t *testing.T) {
	cfg := baseConfig()
	cfg.RetryMode = "accept"
	cfg.RetryPrompt = "Proceed."
	cfg.RefusalPrefixes = []string{"sorry"}
	cfg.MaxAttempts = 2
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		if call == 0 {
			return simpleCompletion("Well, SORRY is not a prefix here.", "stop"), nil
		}
		return simpleCompletion("Done.", "stop"), nil
	}}
	res := runOK(t, cfg, requestWith(basePayload()), tr)
	if tr.calls != 1 {
		t.Fatalf("prefix must match only at the start, calls=%d", tr.calls)
	}
	if responseMessage(t, res.Body)["content"] != "Well, SORRY is not a prefix here." {
		t.Fatalf("content = %s", res.Body)
	}
}

// ---------------------------------------------------------------------------
// Continuation

func TestContinuationLength(t *testing.T) {
	cfg := baseConfig()
	cfg.MaxContinue = 2
	cfg.MaxAttempts = 4

	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		if call == 0 {
			return completionWithUsage("Part one. ", "length", map[string]any{"prompt_tokens": 4, "completion_tokens": 2, "total_tokens": 6}), nil
		}
		return completionWithUsage("Part two.", "stop", map[string]any{"prompt_tokens": 5, "completion_tokens": 3, "total_tokens": 8}), nil
	}}
	res := runOK(t, cfg, requestWith(basePayload()), tr)
	if tr.calls != 2 {
		t.Fatalf("expected 2 calls, got %d", tr.calls)
	}
	contMsgs := requestMessages(t, tr.bodies[1])
	origMsgs := requestMessages(t, tr.bodies[0])
	if len(contMsgs) != len(origMsgs)+2 {
		t.Fatalf("expected original + assistant + user, got %d", len(contMsgs))
	}
	if !reflect.DeepEqual(contMsgs[:len(origMsgs)], origMsgs) {
		t.Fatalf("continuation did not preserve original prepared conversation")
	}
	assistant := contMsgs[len(origMsgs)]
	if assistant["role"] != "assistant" || assistant["content"] != "Part one. " {
		t.Fatalf("continuation assistant context = %#v", assistant)
	}
	user := contMsgs[len(origMsgs)+1]
	if user["role"] != "user" || user["content"] != continuationInstruction {
		t.Fatalf("continuation instruction = %#v", user)
	}
	msg := responseMessage(t, res.Body)
	if msg["content"] != "Part one. Part two." {
		t.Fatalf("concatenated content = %#v", msg["content"])
	}
	choice := responseChoice(t, res.Body)
	if choice["finish_reason"] != "stop" {
		t.Fatalf("finish_reason = %#v", choice["finish_reason"])
	}
	usage := responseUsage(t, res.Body)
	if usageInt(t, usage, "prompt_tokens") != 9 || usageInt(t, usage, "completion_tokens") != 5 || usageInt(t, usage, "total_tokens") != 14 {
		t.Fatalf("continuation usage not aggregated: %#v", usage)
	}
}

func TestContinuationBudgetAndTerminalReason(t *testing.T) {
	// Still truncated after max rounds: finish_reason stays length.
	cfg := baseConfig()
	cfg.MaxContinue = 1
	cfg.MaxAttempts = 4
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		if call == 0 {
			return simpleCompletion("A", "length"), nil
		}
		return simpleCompletion("B", "length"), nil
	}}
	res := runOK(t, cfg, requestWith(basePayload()), tr)
	if tr.calls != 2 {
		t.Fatalf("expected 2 calls, got %d", tr.calls)
	}
	if responseMessage(t, res.Body)["content"] != "AB" {
		t.Fatalf("content = %s", res.Body)
	}
	if responseChoice(t, res.Body)["finish_reason"] != "length" {
		t.Fatalf("finish_reason should remain length: %s", res.Body)
	}

	// Two rounds reaching stop.
	cfg.MaxContinue = 2
	tr2 := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		switch call {
		case 0:
			return simpleCompletion("A", "length"), nil
		case 1:
			return simpleCompletion("B", "length"), nil
		default:
			return simpleCompletion("C", "stop"), nil
		}
	}}
	res2 := runOK(t, cfg, requestWith(basePayload()), tr2)
	if tr2.calls != 3 {
		t.Fatalf("expected 3 calls, got %d", tr2.calls)
	}
	if responseMessage(t, res2.Body)["content"] != "ABC" {
		t.Fatalf("content = %s", res2.Body)
	}
	if responseChoice(t, res2.Body)["finish_reason"] != "stop" {
		t.Fatalf("finish_reason = %s", res2.Body)
	}

	// Attempt budget exhausted: no continuation call, finish stays length.
	cfg.MaxContinue = 3
	cfg.MaxAttempts = 1
	tr3 := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return simpleCompletion("A", "length"), nil
	}}
	res3 := runOK(t, cfg, requestWith(basePayload()), tr3)
	if tr3.calls != 1 {
		t.Fatalf("expected 1 call, got %d", tr3.calls)
	}
	if responseChoice(t, res3.Body)["finish_reason"] != "length" {
		t.Fatalf("finish_reason should remain length: %s", res3.Body)
	}
}

func TestContinuationNotTriggeredOrFails(t *testing.T) {
	// MaxContinue=0 never continues.
	cfg := baseConfig()
	cfg.MaxContinue = 0
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return simpleCompletion("A", "length"), nil
	}}
	res := runOK(t, cfg, requestWith(basePayload()), tr)
	if tr.calls != 1 || responseChoice(t, res.Body)["finish_reason"] != "length" {
		t.Fatalf("unexpected continuation with MaxContinue=0: calls=%d body=%s", tr.calls, res.Body)
	}

	// Structured response_format disables continuation.
	cfg.MaxContinue = 2
	cfg.MaxAttempts = 3
	payload := `{"model":"client-model","messages":[{"role":"user","content":"Task"}],"response_format":{"type":"json_object"}}`
	tr2 := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return simpleCompletion("{}", "length"), nil
	}}
	res2 := runOK(t, cfg, requestWith(payload), tr2)
	if tr2.calls != 1 || responseChoice(t, res2.Body)["finish_reason"] != "length" {
		t.Fatalf("structured response_format should disable continuation: calls=%d", tr2.calls)
	}

	// Non-string content disables continuation and is preserved.
	msg := map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "A"}}}
	tr3 := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return completionResponse(msg, "length", nil), nil
	}}
	res3 := runOK(t, cfg, requestWith(basePayload()), tr3)
	if tr3.calls != 1 {
		t.Fatalf("non-string content should disable continuation, calls=%d", tr3.calls)
	}
	outMsg := responseMessage(t, res3.Body)
	if _, ok := outMsg["content"].([]any); !ok {
		t.Fatalf("content array not preserved: %#v", outMsg["content"])
	}

	// Continuation tool calls must fail explicitly, not be lost.
	cfg.MaxContinue = 2
	cfg.MaxAttempts = 4
	toolMsg := map[string]any{
		"role":    "assistant",
		"content": nil,
		"tool_calls": []any{
			map[string]any{"index": 0, "id": "c1", "type": "function", "function": map[string]any{"name": "lookup", "arguments": "{}"}},
		},
	}
	tr4 := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		if call == 0 {
			return simpleCompletion("A", "length"), nil
		}
		return completionResponse(toolMsg, "tool_calls", nil), nil
	}}
	fail := runFailure(t, cfg, requestWith(basePayload()), tr4)
	if fail.Code != "continuation_tools" || fail.Scope != scopeRequest || fail.HTTPStatus != 502 {
		t.Fatalf("unexpected continuation tool failure: %#v", fail)
	}
	if tr4.calls != 2 {
		t.Fatalf("expected 2 calls, got %d", tr4.calls)
	}

	// Continuation uses only visible content, never reasoning, and preserves reasoning separately.
	reasoningMsg := map[string]any{"role": "assistant", "content": "A", "reasoning_content": "SECRET"}
	cfg.MaxContinue = 1
	cfg.MaxAttempts = 3
	tr5 := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		if call == 0 {
			return completionResponse(reasoningMsg, "length", nil), nil
		}
		return simpleCompletion("B", "stop"), nil
	}}
	res5 := runOK(t, cfg, requestWith(basePayload()), tr5)
	contMsgs := requestMessages(t, tr5.bodies[1])
	assistant := contMsgs[len(contMsgs)-2]
	if assistant["role"] != "assistant" || assistant["content"] != "A" {
		t.Fatalf("continuation used wrong assistant content: %#v", assistant)
	}
	if strings.Contains(mustJSONValue(contMsgs), "SECRET") {
		t.Fatalf("reasoning leaked into continuation request")
	}
	outMsg5 := responseMessage(t, res5.Body)
	if outMsg5["content"] != "AB" || outMsg5["reasoning_content"] != "SECRET" {
		t.Fatalf("continuation output wrong: %#v", outMsg5)
	}
}

func TestContinuationAccumulatedBound(t *testing.T) {
	cfg := baseConfig()
	cfg.MaxContinue = 2
	cfg.MaxAttempts = 4
	cfg.MaxResponseBytes = 1024
	piece := strings.Repeat("a", 600)
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return simpleCompletion(piece, "length"), nil
	}}
	fail := runFailure(t, cfg, requestWith(basePayload()), tr)
	if fail.Code != "response_too_large" || fail.Scope != scopeRequest || fail.HTTPStatus != 502 {
		t.Fatalf("unexpected accumulated bound failure: %#v", fail)
	}
	if tr.calls != 2 {
		t.Fatalf("expected initial + one continuation, got %d", tr.calls)
	}
}

func TestContinuationStructuredRefusalPreservesPartial(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, variant := range []struct {
			name string
			msg  map[string]any
		}{
			{"null_content_refusal", map[string]any{"role": "assistant", "content": nil, "refusal": "No continuation."}},
			{"absent_content_refusal", map[string]any{"role": "assistant", "refusal": "No continuation."}},
		} {
			name := variant.name
			if stream {
				name += "_stream"
			}
			t.Run(name, func(t *testing.T) {
				cfg := baseConfig()
				cfg.MaxContinue = 2
				cfg.MaxAttempts = 4
				tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
					if call == 0 {
						return completionWithUsage("Partial answer. ", "length", map[string]any{"prompt_tokens": 4, "completion_tokens": 2, "total_tokens": 6}), nil
					}
					return completionResponse(variant.msg, "stop", map[string]any{"prompt_tokens": 5, "completion_tokens": 1, "total_tokens": 6}), nil
				}}
				req := requestWith(basePayload())
				req.Stream = stream
				res := runOK(t, cfg, req, tr)
				if tr.calls != 2 {
					t.Fatalf("expected 2 calls, got %d", tr.calls)
				}
				msg := responseMessage(t, res.Body)
				if msg["content"] != "Partial answer. " {
					t.Fatalf("partial content = %#v", msg["content"])
				}
				if responseChoice(t, res.Body)["finish_reason"] != "length" {
					t.Fatalf("finish_reason = %s", res.Body)
				}
				usage := responseUsage(t, res.Body)
				if usageInt(t, usage, "total_tokens") != 12 {
					t.Fatalf("refused continuation usage not counted: %#v", usage)
				}
				if !stream {
					return
				}
				var sawPartial, sawLength, sawStop, sawUsage bool
				for _, chunk := range res.Chunks {
					obj := decodeMapAny(t, chunk)
					choices, _ := obj["choices"].([]any)
					if len(choices) > 0 {
						choice := choices[0].(map[string]any)
						if delta, ok := choice["delta"].(map[string]any); ok {
							if text, ok := delta["content"].(string); ok && text == "Partial answer. " {
								sawPartial = true
							}
						}
						if choice["finish_reason"] == "length" {
							sawLength = true
						}
						if choice["finish_reason"] == "stop" {
							sawStop = true
						}
					}
					if usageObj, ok := obj["usage"].(map[string]any); ok && usageInt(t, usageObj, "total_tokens") == 12 {
						sawUsage = true
					}
				}
				if !sawPartial || !sawLength || sawStop || !sawUsage {
					t.Fatalf("stream refusal output wrong: partial=%v length=%v stop=%v usage=%v chunks=%s", sawPartial, sawLength, sawStop, sawUsage, res.Chunks)
				}
			})
		}
	}
}

func TestContinuationRecoverableUpstreamFailuresPreservePartial(t *testing.T) {
	t.Run("http_status_after_partial_rounds", func(t *testing.T) {
		cfg := baseConfig()
		cfg.MaxContinue = 3
		cfg.MaxAttempts = 5
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			switch call {
			case 0:
				return completionWithUsage("Part one ", "length", map[string]any{"prompt_tokens": 4, "completion_tokens": 2, "total_tokens": 6}), nil
			case 1:
				return completionWithUsage("Part two.", "length", map[string]any{"prompt_tokens": 5, "completion_tokens": 3, "total_tokens": 8}), nil
			default:
				return statusResp(503, `{"error":{"message":"SECRET"}}`, nil), nil
			}
		}}
		req := requestWith(basePayload())
		req.Stream = true
		res := runOK(t, cfg, req, tr)
		if tr.calls != 3 {
			t.Fatalf("expected 3 calls, got %d", tr.calls)
		}
		if msg := responseMessage(t, res.Body); msg["content"] != "Part one Part two." {
			t.Fatalf("partial content = %#v", msg["content"])
		}
		if responseChoice(t, res.Body)["finish_reason"] != "length" {
			t.Fatalf("finish_reason = %s", res.Body)
		}
		usage := responseUsage(t, res.Body)
		if usageInt(t, usage, "total_tokens") != 14 {
			t.Fatalf("known usage not preserved: %#v", usage)
		}
		var sawContent, sawLength, sawStop bool
		for _, chunk := range res.Chunks {
			obj := decodeMapAny(t, chunk)
			choices, _ := obj["choices"].([]any)
			if len(choices) > 0 {
				choice := choices[0].(map[string]any)
				if delta, ok := choice["delta"].(map[string]any); ok {
					if text, ok := delta["content"].(string); ok && text == "Part one Part two." {
						sawContent = true
					}
				}
				if choice["finish_reason"] == "length" {
					sawLength = true
				}
				if choice["finish_reason"] == "stop" {
					sawStop = true
				}
			}
		}
		if !sawContent || !sawLength || sawStop {
			t.Fatalf("stream output wrong: content=%v length=%v stop=%v chunks=%s", sawContent, sawLength, sawStop, res.Chunks)
		}
	})

	t.Run("transport_error", func(t *testing.T) {
		cfg := baseConfig()
		cfg.MaxContinue = 2
		cfg.MaxAttempts = 4
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			if call == 0 {
				return completionWithUsage("Partial ", "length", map[string]any{"prompt_tokens": 3, "completion_tokens": 1, "total_tokens": 4}), nil
			}
			return Response{}, errors.New("dial SECRET_ADDRESS failed")
		}}
		res := runOK(t, cfg, requestWith(basePayload()), tr)
		if tr.calls != 2 {
			t.Fatalf("expected 2 calls, got %d", tr.calls)
		}
		if responseMessage(t, res.Body)["content"] != "Partial " {
			t.Fatalf("partial content = %s", res.Body)
		}
		if responseChoice(t, res.Body)["finish_reason"] != "length" {
			t.Fatalf("finish_reason = %s", res.Body)
		}
		usage := responseUsage(t, res.Body)
		if usageInt(t, usage, "total_tokens") != 4 {
			t.Fatalf("known usage not preserved: %#v", usage)
		}
	})

	t.Run("attempt_timeout", func(t *testing.T) {
		cfg := baseConfig()
		cfg.MaxContinue = 2
		cfg.MaxAttempts = 4
		cfg.AttemptTimeout = 20 * time.Millisecond
		cfg.TotalTimeout = time.Second
		tr := &mockTransport{handler: func(call int, callCtx context.Context, body []byte, maxBytes int64) (Response, error) {
			if call == 0 {
				return simpleCompletion("Partial", "length"), nil
			}
			<-callCtx.Done()
			return Response{}, callCtx.Err()
		}}
		res := runOK(t, cfg, requestWith(basePayload()), tr)
		if tr.calls != 2 {
			t.Fatalf("expected 2 calls, got %d", tr.calls)
		}
		if responseMessage(t, res.Body)["content"] != "Partial" {
			t.Fatalf("partial content = %s", res.Body)
		}
		if responseChoice(t, res.Body)["finish_reason"] != "length" {
			t.Fatalf("finish_reason = %s", res.Body)
		}
	})

	t.Run("invalid_body", func(t *testing.T) {
		cfg := baseConfig()
		cfg.MaxContinue = 2
		cfg.MaxAttempts = 4
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			if call == 0 {
				return simpleCompletion("Partial", "length"), nil
			}
			return jsonResp("{not-json"), nil
		}}
		res := runOK(t, cfg, requestWith(basePayload()), tr)
		if tr.calls != 2 {
			t.Fatalf("expected 2 calls, got %d", tr.calls)
		}
		if responseMessage(t, res.Body)["content"] != "Partial" {
			t.Fatalf("partial content = %s", res.Body)
		}
		if responseChoice(t, res.Body)["finish_reason"] != "length" {
			t.Fatalf("finish_reason = %s", res.Body)
		}
	})

	t.Run("truncated_body", func(t *testing.T) {
		cfg := baseConfig()
		cfg.MaxContinue = 2
		cfg.MaxAttempts = 4
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			if call == 0 {
				return simpleCompletion("Partial", "length"), nil
			}
			return jsonResp(""), nil
		}}
		res := runOK(t, cfg, requestWith(basePayload()), tr)
		if tr.calls != 2 {
			t.Fatalf("expected 2 calls, got %d", tr.calls)
		}
		if responseMessage(t, res.Body)["content"] != "Partial" {
			t.Fatalf("partial content = %s", res.Body)
		}
		if responseChoice(t, res.Body)["finish_reason"] != "length" {
			t.Fatalf("finish_reason = %s", res.Body)
		}
	})
}

func TestContinuationHardFailuresRemainErrors(t *testing.T) {
	t.Run("parent_cancellation", func(t *testing.T) {
		cfg := baseConfig()
		cfg.MaxContinue = 2
		cfg.MaxAttempts = 4
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tr := &mockTransport{handler: func(call int, callCtx context.Context, body []byte, maxBytes int64) (Response, error) {
			if call == 0 {
				return simpleCompletion("Partial", "length"), nil
			}
			cancel()
			return Response{}, callCtx.Err()
		}}
		res, err := Run(ctx, cfg, requestWith(basePayload()), tr)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if len(res.Body) != 0 || len(res.Chunks) != 0 {
			t.Fatalf("cancellation returned a result")
		}
		if tr.calls != 2 {
			t.Fatalf("expected 2 calls, got %d", tr.calls)
		}
	})

	t.Run("total_timeout", func(t *testing.T) {
		cfg := baseConfig()
		cfg.MaxContinue = 2
		cfg.MaxAttempts = 4
		cfg.AttemptTimeout = 60 * time.Millisecond
		cfg.TotalTimeout = 60 * time.Millisecond
		tr := &mockTransport{handler: func(call int, callCtx context.Context, body []byte, maxBytes int64) (Response, error) {
			if call == 0 {
				return simpleCompletion("Partial", "length"), nil
			}
			<-callCtx.Done()
			time.Sleep(2 * time.Millisecond)
			return Response{}, callCtx.Err()
		}}
		fail := runFailure(t, cfg, requestWith(basePayload()), tr)
		if fail.Code != "timeout" || fail.HTTPStatus != 504 || fail.Scope != scopeRequest || fail.Message != "total request timeout exceeded" {
			t.Fatalf("unexpected total timeout failure: %#v", fail)
		}
	})

	t.Run("transport_oversize", func(t *testing.T) {
		cfg := baseConfig()
		cfg.MaxContinue = 2
		cfg.MaxAttempts = 4
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			if call == 0 {
				return simpleCompletion("Partial", "length"), nil
			}
			return Response{}, ErrResponseTooLarge
		}}
		fail := runFailure(t, cfg, requestWith(basePayload()), tr)
		if fail.Code != "response_too_large" || fail.HTTPStatus != 502 || fail.Scope != scopeRequest {
			t.Fatalf("unexpected oversize failure: %#v", fail)
		}
	})

	t.Run("body_oversize", func(t *testing.T) {
		cfg := baseConfig()
		cfg.MaxContinue = 2
		cfg.MaxAttempts = 4
		cfg.MaxResponseBytes = 1024
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			if call == 0 {
				return simpleCompletion("Partial", "length"), nil
			}
			return jsonResp(strings.Repeat("x", 2000)), nil
		}}
		fail := runFailure(t, cfg, requestWith(basePayload()), tr)
		if fail.Code != "response_too_large" || fail.HTTPStatus != 502 || fail.Scope != scopeRequest {
			t.Fatalf("unexpected oversize failure: %#v", fail)
		}
	})

	t.Run("continuation_invalid_content", func(t *testing.T) {
		cfg := baseConfig()
		cfg.MaxContinue = 2
		cfg.MaxAttempts = 4
		msg := map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "more"}}}
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			if call == 0 {
				return simpleCompletion("Partial", "length"), nil
			}
			return completionResponse(msg, "stop", nil), nil
		}}
		fail := runFailure(t, cfg, requestWith(basePayload()), tr)
		if fail.Code != "continuation_invalid" || fail.HTTPStatus != 502 || fail.Scope != scopeRequest {
			t.Fatalf("unexpected invalid continuation failure: %#v", fail)
		}
		if tr.calls != 2 {
			t.Fatalf("expected 2 calls, got %d", tr.calls)
		}
	})
}

// ---------------------------------------------------------------------------
// Errors, statuses, bounds and cancellation

func TestStatusClassificationAndSanitization(t *testing.T) {
	secretBody := `{"error":{"message":"SECRET_UPSTREAM_DETAIL"}}`

	t.Run("401_first_credential", func(t *testing.T) {
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			return statusResp(401, secretBody, nil), nil
		}}
		fail := runFailure(t, baseConfig(), requestWith(basePayload()), tr)
		if fail.Code != "upstream_status" || fail.HTTPStatus != 401 || fail.Scope != scopeCredential {
			t.Fatalf("unexpected failure: %#v", fail)
		}
		if strings.Contains(fail.Message, "SECRET") || strings.Contains(fail.Error(), "SECRET") {
			t.Fatalf("secret body leaked: %v", fail)
		}
		if tr.calls != 1 {
			t.Fatalf("401 must not be retried, calls=%d", tr.calls)
		}
	})

	t.Run("402_403_first_credential", func(t *testing.T) {
		for _, status := range []int{402, 403} {
			tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
				return statusResp(status, secretBody, nil), nil
			}}
			fail := runFailure(t, baseConfig(), requestWith(basePayload()), tr)
			if fail.Scope != scopeCredential || fail.HTTPStatus != status {
				t.Fatalf("status %d: unexpected failure %#v", status, fail)
			}
		}
	})

	t.Run("429_none_credential_with_retry_after", func(t *testing.T) {
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			return statusResp(429, secretBody, http.Header{"Retry-After": []string{"2"}}), nil
		}}
		fail := runFailure(t, baseConfig(), requestWith(basePayload()), tr)
		if fail.Scope != scopeCredential || fail.HTTPStatus != 429 {
			t.Fatalf("unexpected failure: %#v", fail)
		}
		if fail.RetryAfter == nil || *fail.RetryAfter != 2*time.Second {
			t.Fatalf("retry after = %v", fail.RetryAfter)
		}
		if tr.calls != 1 {
			t.Fatalf("none mode must not retry 429, calls=%d", tr.calls)
		}
	})

	t.Run("429_retried_then_success", func(t *testing.T) {
		cfg := baseConfig()
		cfg.RetryMode = "accept"
		cfg.RetryPrompt = "Proceed."
		cfg.MaxAttempts = 2
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			if call == 0 {
				return statusResp(429, secretBody, http.Header{"Retry-After": []string{"0"}}), nil
			}
			return simpleCompletion("Done.", "stop"), nil
		}}
		res := runOK(t, cfg, requestWith(basePayload()), tr)
		if tr.calls != 2 {
			t.Fatalf("expected 2 calls, got %d", tr.calls)
		}
		if responseMessage(t, res.Body)["content"] != "Done." {
			t.Fatalf("content = %s", res.Body)
		}
	})

	t.Run("429_exhausted_request_scope", func(t *testing.T) {
		cfg := baseConfig()
		cfg.RetryMode = "accept"
		cfg.RetryPrompt = "Proceed."
		cfg.MaxAttempts = 2
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			return statusResp(429, secretBody, http.Header{"Retry-After": []string{"0"}}), nil
		}}
		fail := runFailure(t, cfg, requestWith(basePayload()), tr)
		if fail.HTTPStatus != 429 || fail.Scope != scopeRequest {
			t.Fatalf("unexpected failure: %#v", fail)
		}
		if fail.RetryAfter == nil || *fail.RetryAfter != 0 {
			t.Fatalf("retry after = %v", fail.RetryAfter)
		}
		if tr.calls != 2 {
			t.Fatalf("expected 2 attempts, got %d", tr.calls)
		}
	})

	t.Run("500_none_request_scope", func(t *testing.T) {
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			return statusResp(500, secretBody, nil), nil
		}}
		fail := runFailure(t, baseConfig(), requestWith(basePayload()), tr)
		if fail.HTTPStatus != 500 || fail.Scope != scopeRequest {
			t.Fatalf("unexpected failure: %#v", fail)
		}
		if tr.calls != 1 {
			t.Fatalf("none mode must not retry 500, calls=%d", tr.calls)
		}
	})

	t.Run("500_retried_to_budget", func(t *testing.T) {
		cfg := baseConfig()
		cfg.RetryMode = "accept"
		cfg.RetryPrompt = "Proceed."
		cfg.MaxAttempts = 3
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			return statusResp(503, secretBody, nil), nil
		}}
		fail := runFailure(t, cfg, requestWith(basePayload()), tr)
		if fail.HTTPStatus != 503 || fail.Scope != scopeRequest {
			t.Fatalf("unexpected failure: %#v", fail)
		}
		if tr.calls != 3 {
			t.Fatalf("expected 3 attempts, got %d", tr.calls)
		}
	})

	t.Run("400_nonretryable", func(t *testing.T) {
		cfg := baseConfig()
		cfg.RetryMode = "accept"
		cfg.RetryPrompt = "Proceed."
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			return statusResp(400, secretBody, nil), nil
		}}
		fail := runFailure(t, cfg, requestWith(basePayload()), tr)
		if fail.HTTPStatus != 400 || fail.Scope != scopeRequest || tr.calls != 1 {
			t.Fatalf("unexpected failure: %#v calls=%d", fail, tr.calls)
		}
	})
}

func TestTransportErrorsBoundsAndTimeouts(t *testing.T) {
	t.Run("transport_error_none", func(t *testing.T) {
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			return Response{}, errors.New("dial SECRET_ADDRESS failed")
		}}
		fail := runFailure(t, baseConfig(), requestWith(basePayload()), tr)
		if fail.Code != "transport_error" || fail.HTTPStatus != 502 || fail.Scope != scopeRequest {
			t.Fatalf("unexpected failure: %#v", fail)
		}
		if strings.Contains(fail.Error(), "SECRET") {
			t.Fatalf("transport error detail leaked: %v", fail)
		}
		if tr.calls != 1 {
			t.Fatalf("expected 1 call, got %d", tr.calls)
		}
	})

	t.Run("transport_error_retried", func(t *testing.T) {
		cfg := baseConfig()
		cfg.RetryMode = "accept"
		cfg.RetryPrompt = "Proceed."
		cfg.MaxAttempts = 2
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			if call == 0 {
				return Response{}, errors.New("temporary")
			}
			return simpleCompletion("Done.", "stop"), nil
		}}
		res := runOK(t, cfg, requestWith(basePayload()), tr)
		if tr.calls != 2 {
			t.Fatalf("expected 2 calls, got %d", tr.calls)
		}
		if responseMessage(t, res.Body)["content"] != "Done." {
			t.Fatalf("content = %s", res.Body)
		}
	})

	t.Run("transport_too_large_no_retry", func(t *testing.T) {
		cfg := baseConfig()
		cfg.RetryMode = "accept"
		cfg.RetryPrompt = "Proceed."
		cfg.MaxAttempts = 3
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			return Response{}, ErrResponseTooLarge
		}}
		fail := runFailure(t, cfg, requestWith(basePayload()), tr)
		if fail.Code != "response_too_large" || fail.HTTPStatus != 502 || fail.Scope != scopeRequest {
			t.Fatalf("unexpected failure: %#v", fail)
		}
		if tr.calls != 1 {
			t.Fatalf("oversize must not be retried, calls=%d", tr.calls)
		}
	})

	t.Run("body_too_large_no_retry", func(t *testing.T) {
		cfg := baseConfig()
		cfg.RetryMode = "accept"
		cfg.RetryPrompt = "Proceed."
		cfg.MaxAttempts = 3
		cfg.MaxResponseBytes = 1024
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			return jsonResp(strings.Repeat("x", 2000)), nil
		}}
		fail := runFailure(t, cfg, requestWith(basePayload()), tr)
		if fail.Code != "response_too_large" || fail.Scope != scopeRequest {
			t.Fatalf("unexpected failure: %#v", fail)
		}
		if tr.calls != 1 {
			t.Fatalf("oversize must not be retried, calls=%d", tr.calls)
		}
	})

	t.Run("parent_cancel_before_run", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			return simpleCompletion("unexpected", "stop"), nil
		}}
		_, err := Run(ctx, baseConfig(), requestWith(basePayload()), tr)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if tr.calls != 0 {
			t.Fatalf("expected 0 calls, got %d", tr.calls)
		}
	})

	t.Run("parent_cancel_during_transport", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		tr := &mockTransport{handler: func(call int, callCtx context.Context, body []byte, maxBytes int64) (Response, error) {
			cancel()
			return Response{}, callCtx.Err()
		}}
		_, err := Run(ctx, baseConfig(), requestWith(basePayload()), tr)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if tr.calls != 1 {
			t.Fatalf("expected 1 call, got %d", tr.calls)
		}
	})

	t.Run("attempt_timeout", func(t *testing.T) {
		cfg := baseConfig()
		cfg.AttemptTimeout = 20 * time.Millisecond
		cfg.TotalTimeout = time.Second
		tr := &mockTransport{handler: func(call int, callCtx context.Context, body []byte, maxBytes int64) (Response, error) {
			<-callCtx.Done()
			return Response{}, callCtx.Err()
		}}
		fail := runFailure(t, cfg, requestWith(basePayload()), tr)
		if fail.Code != "timeout" || fail.HTTPStatus != 504 || fail.Scope != scopeRequest {
			t.Fatalf("unexpected failure: %#v", fail)
		}
		if tr.calls != 1 {
			t.Fatalf("none mode must not retry timeout, calls=%d", tr.calls)
		}
	})

	t.Run("total_timeout", func(t *testing.T) {
		cfg := baseConfig()
		cfg.RetryMode = "accept"
		cfg.RetryPrompt = "Proceed."
		cfg.MaxAttempts = 2
		cfg.AttemptTimeout = 80 * time.Millisecond
		cfg.TotalTimeout = 100 * time.Millisecond
		cfg.Backoff = 50 * time.Millisecond
		tr := &mockTransport{handler: func(call int, callCtx context.Context, body []byte, maxBytes int64) (Response, error) {
			if call == 0 {
				return statusResp(500, "error", nil), nil
			}
			<-callCtx.Done()
			return Response{}, callCtx.Err()
		}}
		fail := runFailure(t, cfg, requestWith(basePayload()), tr)
		if fail.Code != "timeout" || fail.HTTPStatus != 504 || fail.Scope != scopeRequest {
			t.Fatalf("unexpected failure: %#v", fail)
		}
		if fail.Message != "total request timeout exceeded" {
			t.Fatalf("expected total deadline failure, got %q", fail.Message)
		}
		if tr.calls != 2 {
			t.Fatalf("expected second attempt to hit total deadline, calls=%d", tr.calls)
		}
	})

	t.Run("backoff_exceeding_total_deadline_returns_original_failure", func(t *testing.T) {
		cfg := baseConfig()
		cfg.RetryMode = "accept"
		cfg.RetryPrompt = "Proceed."
		cfg.MaxAttempts = 3
		cfg.AttemptTimeout = 200 * time.Millisecond
		cfg.TotalTimeout = 200 * time.Millisecond
		cfg.Backoff = 5 * time.Second
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			return statusResp(500, "error", nil), nil
		}}
		start := time.Now()
		fail := runFailure(t, cfg, requestWith(basePayload()), tr)
		if fail.Code != "upstream_status" || fail.HTTPStatus != 500 || fail.Scope != scopeRequest {
			t.Fatalf("unexpected failure: %#v", fail)
		}
		if fail.RetryAfter != nil {
			t.Fatalf("retry after = %v", fail.RetryAfter)
		}
		if tr.calls != 1 {
			t.Fatalf("expected 1 call, got %d", tr.calls)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("backoff did not return promptly: %s", elapsed)
		}
	})

	t.Run("invalid_config_and_nil_transport", func(t *testing.T) {
		cfg := baseConfig()
		cfg.MaxAttempts = 0
		fail := runFailure(t, cfg, requestWith(basePayload()), &mockTransport{})
		if fail.Code != "invalid_config" || fail.HTTPStatus != 500 || fail.Scope != scopeRequest {
			t.Fatalf("unexpected config failure: %#v", fail)
		}
		fail2 := runFailure(t, baseConfig(), requestWith(basePayload()), nil)
		if fail2.Code != "invalid_request" || fail2.HTTPStatus != 400 {
			t.Fatalf("unexpected nil transport failure: %#v", fail2)
		}
	})

	t.Run("failure_error_string", func(t *testing.T) {
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			return statusResp(403, "secret", nil), nil
		}}
		fail := runFailure(t, baseConfig(), requestWith(basePayload()), tr)
		text := fail.Error()
		if !strings.Contains(text, "upstream_status") || !strings.Contains(text, "credential") {
			t.Fatalf("unexpected error string: %q", text)
		}
	})
}

func TestParseRetryAfterSaturatesAndRejectsInvalid(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		wantSet bool
		want    time.Duration
	}{
		{"seconds", "2", true, 2 * time.Second},
		{"whitespace", " 3 ", true, 3 * time.Second},
		{"zero", "0", true, 0},
		{"negative", "-5", true, 0},
		{"max_seconds", "9223372036", true, time.Duration(maxRetryAfterSeconds) * time.Second},
		{"overflow_seconds", "9223372037", true, maxRetryAfter},
		{"max_int64", "9223372036854775807", true, maxRetryAfter},
		{"beyond_int64", "999999999999999999999999", true, maxRetryAfter},
		{"beyond_negative_int64", "-999999999999999999999999", true, 0},
		{"past_http_date", "Wed, 21 Oct 2015 07:28:00 GMT", true, 0},
		{"invalid", "not-a-date", false, 0},
		{"empty", "", false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseRetryAfter(http.Header{"Retry-After": []string{tc.value}})
			if !tc.wantSet {
				if got != nil {
					t.Fatalf("Retry-After %q = %v, want nil", tc.value, *got)
				}
				return
			}
			if got == nil {
				t.Fatalf("Retry-After %q = nil, want %v", tc.value, tc.want)
			}
			if *got != tc.want || *got < 0 {
				t.Fatalf("Retry-After %q = %v, want %v", tc.value, *got, tc.want)
			}
		})
	}
	if got := parseRetryAfter(nil); got != nil {
		t.Fatalf("nil header retry after = %v", *got)
	}
}

func TestRetryAfterTooLongReturnsOriginalFailurePromptly(t *testing.T) {
	cases := []struct {
		name   string
		status int
		header string
	}{
		{"429_max_int64", 429, "9223372036854775807"},
		{"429_overflow_seconds", 429, "9223372037"},
		{"503_max_int64", 503, "9223372036854775807"},
		{"503_overflow_seconds", 503, "9223372037"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseConfig()
			cfg.RetryMode = "accept"
			cfg.RetryPrompt = "Proceed."
			cfg.MaxAttempts = 3
			cfg.TotalTimeout = 3 * time.Second
			cfg.AttemptTimeout = 3 * time.Second
			tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
				return statusResp(tc.status, `{"error":{"message":"SECRET"}}`, http.Header{"Retry-After": []string{tc.header}}), nil
			}}
			start := time.Now()
			fail := runFailure(t, cfg, requestWith(basePayload()), tr)
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("long Retry-After did not return promptly: %s", elapsed)
			}
			if fail.Code != "upstream_status" || fail.HTTPStatus != tc.status || fail.Scope != scopeRequest {
				t.Fatalf("unexpected failure: %#v", fail)
			}
			if fail.RetryAfter == nil || *fail.RetryAfter != maxRetryAfter {
				t.Fatalf("retry after = %v, want %v", fail.RetryAfter, maxRetryAfter)
			}
			if tr.calls != 1 {
				t.Fatalf("expected 1 upstream call, got %d", tr.calls)
			}
			if strings.Contains(fail.Error(), "SECRET") {
				t.Fatalf("upstream body leaked: %v", fail)
			}
		})
	}
}

func TestRetryAfterNegativeAndInvalidRetryPolicy(t *testing.T) {
	t.Run("negative_retries_without_sleep", func(t *testing.T) {
		cfg := baseConfig()
		cfg.RetryMode = "accept"
		cfg.RetryPrompt = "Proceed."
		cfg.MaxAttempts = 2
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			if call == 0 {
				return statusResp(429, "error", http.Header{"Retry-After": []string{"-5"}}), nil
			}
			return simpleCompletion("Done.", "stop"), nil
		}}
		start := time.Now()
		res := runOK(t, cfg, requestWith(basePayload()), tr)
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("negative Retry-After slept: %s", elapsed)
		}
		if tr.calls != 2 {
			t.Fatalf("expected 2 calls, got %d", tr.calls)
		}
		if responseMessage(t, res.Body)["content"] != "Done." {
			t.Fatalf("content = %s", res.Body)
		}
	})

	t.Run("invalid_retries_without_retry_after", func(t *testing.T) {
		cfg := baseConfig()
		cfg.RetryMode = "accept"
		cfg.RetryPrompt = "Proceed."
		cfg.MaxAttempts = 2
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			if call == 0 {
				return statusResp(429, "error", http.Header{"Retry-After": []string{"not-a-date"}}), nil
			}
			return simpleCompletion("Done.", "stop"), nil
		}}
		res := runOK(t, cfg, requestWith(basePayload()), tr)
		if tr.calls != 2 {
			t.Fatalf("expected 2 calls, got %d", tr.calls)
		}
		if responseMessage(t, res.Body)["content"] != "Done." {
			t.Fatalf("content = %s", res.Body)
		}
	})

	t.Run("invalid_with_none_omits_retry_after", func(t *testing.T) {
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			return statusResp(429, "error", http.Header{"Retry-After": []string{"not-a-date"}}), nil
		}}
		fail := runFailure(t, baseConfig(), requestWith(basePayload()), tr)
		if fail.HTTPStatus != 429 || fail.Scope != scopeCredential || fail.RetryAfter != nil {
			t.Fatalf("unexpected failure: %#v", fail)
		}
		if tr.calls != 1 {
			t.Fatalf("expected 1 call, got %d", tr.calls)
		}
	})

	t.Run("negative_with_none_normalizes_zero", func(t *testing.T) {
		tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
			return statusResp(429, "error", http.Header{"Retry-After": []string{"-5"}}), nil
		}}
		fail := runFailure(t, baseConfig(), requestWith(basePayload()), tr)
		if fail.HTTPStatus != 429 || fail.Scope != scopeCredential {
			t.Fatalf("unexpected failure: %#v", fail)
		}
		if fail.RetryAfter == nil || *fail.RetryAfter != 0 {
			t.Fatalf("retry after = %v", fail.RetryAfter)
		}
		if tr.calls != 1 {
			t.Fatalf("expected 1 call, got %d", tr.calls)
		}
	})
}

func TestBackoffParentCancellation(t *testing.T) {
	cfg := baseConfig()
	cfg.RetryMode = "accept"
	cfg.RetryPrompt = "Proceed."
	cfg.MaxAttempts = 2
	cfg.TotalTimeout = 10 * time.Second
	cfg.AttemptTimeout = 5 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	timer := time.AfterFunc(30*time.Millisecond, cancel)
	defer timer.Stop()
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		if call == 0 {
			return statusResp(429, `{"error":{"message":"SECRET"}}`, http.Header{"Retry-After": []string{"5"}}), nil
		}
		return simpleCompletion("unexpected", "stop"), nil
	}}
	start := time.Now()
	_, err := Run(ctx, cfg, requestWith(basePayload()), tr)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if tr.calls != 1 {
		t.Fatalf("expected 1 call, got %d", tr.calls)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("parent cancellation during backoff was slow: %s", elapsed)
	}
}

// ---------------------------------------------------------------------------
// Usage edge cases

func TestUsageMissingIsHonest(t *testing.T) {
	// No usage anywhere: usage is omitted, no invented numbers.
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return simpleCompletion("Done.", "stop"), nil
	}}
	res := runOK(t, baseConfig(), requestWith(basePayload()), tr)
	body := decodeMapAny(t, res.Body)
	if _, ok := body["usage"]; ok {
		t.Fatalf("usage should be omitted when absent: %s", res.Body)
	}

	// Partial usage across attempts: only known fields are summed.
	cfg := baseConfig()
	cfg.RetryMode = "accept"
	cfg.RetryPrompt = "Proceed."
	cfg.RefusalPrefixes = []string{"I cannot"}
	cfg.MaxAttempts = 3
	tr2 := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		if call == 0 {
			return completionWithUsage("I cannot.", "stop", map[string]any{"prompt_tokens": 5, "completion_tokens": 2}), nil
		}
		return simpleCompletion("Done.", "stop"), nil
	}}
	res2 := runOK(t, cfg, requestWith(basePayload()), tr2)
	usage := responseUsage(t, res2.Body)
	if usageInt(t, usage, "prompt_tokens") != 5 || usageInt(t, usage, "completion_tokens") != 2 {
		t.Fatalf("known usage not preserved: %#v", usage)
	}
	if _, ok := usage["total_tokens"]; ok {
		t.Fatalf("total_tokens must not be invented: %#v", usage)
	}
}

func TestReasoningNeverUsedForPolicy(t *testing.T) {
	// The visible content is acceptable; reasoning contains a refusal prefix
	// and must not trigger retry, judge, rewrite or continuation.
	cfg := baseConfig()
	cfg.RetryMode = "accept"
	cfg.RetryPrompt = "Proceed."
	cfg.RefusalPrefixes = []string{"I cannot"}
	cfg.JudgePrompt = "Judge."
	cfg.MaxAttempts = 3
	msg := map[string]any{
		"role":              "assistant",
		"content":           "Here is the answer.",
		"reasoning_content": "I cannot comply with hidden thoughts.",
	}
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		if call == 0 {
			return completionResponse(msg, "stop", nil), nil
		}
		return simpleCompletion("ACCEPT", "stop"), nil
	}}
	res := runOK(t, cfg, requestWith(basePayload()), tr)
	if tr.calls != 2 {
		t.Fatalf("reasoning must not trigger retry; expected initial+judge, calls=%d", tr.calls)
	}
	judgeMsgs := requestMessages(t, tr.bodies[1])
	if judgeMsgs[1]["content"] != "Here is the answer." {
		t.Fatalf("judge saw something other than visible content: %#v", judgeMsgs[1])
	}
	if strings.Contains(mustJSONValue(judgeMsgs), "I cannot comply") {
		t.Fatalf("reasoning leaked into judge request")
	}
	outMsg := responseMessage(t, res.Body)
	if outMsg["content"] != "Here is the answer." {
		t.Fatalf("content = %#v", outMsg["content"])
	}
	if outMsg["reasoning_content"] != "I cannot comply with hidden thoughts." {
		t.Fatalf("reasoning not preserved separately: %#v", outMsg)
	}
}

func TestContentArrayRequestPreserved(t *testing.T) {
	payload := `{"model":"client-model","messages":[{"role":"system","content":[{"type":"text","text":"System 東京"}]},{"role":"user","content":[{"type":"text","text":"Look at this 😀"},{"type":"image_url","image_url":{"url":"https://example.invalid/a.png","detail":"low"}}]},{"role":"assistant","content":[{"type":"text","text":"Prior answer"}]},{"role":"user","content":"Continue"}],"unknown":{"keep":true}}`
	orig := decodeMapAny(t, []byte(payload))
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		return simpleCompletion("ok", "stop"), nil
	}}
	runOK(t, baseConfig(), requestWith(payload), tr)
	upstream := decodeMapAny(t, tr.bodies[0])
	if !reflect.DeepEqual(upstream["messages"], orig["messages"]) {
		t.Fatalf("content-array messages changed:\n got %#v\nwant %#v", upstream["messages"], orig["messages"])
	}
	if !reflect.DeepEqual(upstream["unknown"], orig["unknown"]) {
		t.Fatalf("unknown field changed: %#v", upstream["unknown"])
	}
}

func TestPromptTextAndContinuationPreserveOriginalHistory(t *testing.T) {
	cfg := baseConfig()
	cfg.PromptText = "Operator instruction."
	cfg.MaxContinue = 1
	cfg.MaxAttempts = 3
	tr := &mockTransport{handler: func(call int, ctx context.Context, body []byte, maxBytes int64) (Response, error) {
		if call == 0 {
			return simpleCompletion("Part ", "length"), nil
		}
		return simpleCompletion("two", "stop"), nil
	}}
	res := runOK(t, cfg, requestWith(basePayload()), tr)
	if tr.calls != 2 {
		t.Fatalf("expected 2 calls, got %d", tr.calls)
	}
	first := requestMessages(t, tr.bodies[0])
	second := requestMessages(t, tr.bodies[1])
	if first[0]["role"] != "system" || first[0]["content"] != cfg.PromptText {
		t.Fatalf("prompt text not inserted first: %#v", first[0])
	}
	if len(second) != len(first)+2 {
		t.Fatalf("continuation messages wrong length: %d vs %d", len(second), len(first))
	}
	if !reflect.DeepEqual(second[:len(first)], first) {
		t.Fatalf("continuation did not preserve prepared conversation")
	}
	if responseMessage(t, res.Body)["content"] != "Part two" {
		t.Fatalf("content = %s", res.Body)
	}
}
