package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
	"github.com/unstableneutron/cpa-plugins/internal/nativeabi"
)

const (
	completedTranscript = `{"status":"completed","error":null,"incomplete_details":null,"output":[{"type":"reasoning","content":[{"type":"output_text","text":"private"}]},{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"thinking"}]},{"type":"message","role":"assistant","phase":"final_answer","status":"completed","content":[{"type":"output_text","text":" Xin chào "},{"type":"output_text","text":"CPA!\n"}]}]}`
	chatTranscript      = `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":" Xin chào CPA!\n","reasoning_content":"private","refusal":null}}]}`
)

type modelReply struct {
	status int
	body   string
	err    error
}

type modelHost struct {
	t        *testing.T
	replies  []modelReply
	models   []string
	state    string
	stateErr error
	checks   int
}

func (h *modelHost) call(method string, input, result any) error {
	h.t.Helper()
	if method == "host.context.done" {
		h.checks++
		payload, err := json.Marshal(input)
		if err != nil || string(payload) != `{"host_callback_id":"ingress-id"}` {
			h.t.Fatalf("context check: %s, %v", payload, err)
		}
		if h.stateErr != nil {
			return h.stateErr
		}
		if h.state != "" {
			return json.Unmarshal([]byte(h.state), result)
		}
		return json.Unmarshal([]byte(`{"done":false}`), result)
	}
	if method != "host.model.execute" || len(h.replies) == 0 {
		h.t.Fatalf("unexpected call to %s after %v", method, h.models)
	}
	req := input.(modelRequest)
	if req.HostCallbackID != "ingress-id" || gjson.GetBytes(req.Body, "model").String() != req.Model {
		h.t.Fatalf("invalid request for %q", req.Model)
	}
	h.models = append(h.models, req.Model)
	reply := h.replies[0]
	h.replies = h.replies[1:]
	*result.(*modelResponse) = modelResponse{StatusCode: reply.status, Body: []byte(reply.body)}
	return reply.err
}

func TestTranscriptionWireProtocols(t *testing.T) {
	zero := 0.0
	for _, tc := range []struct {
		name, config, path, protocol, model, format, response string
		temperature                                           *float64
		fields                                                map[string]string
		omit                                                  []string
	}{
		{
			name: "default Responses", path: "/v1/responses", protocol: "openai-response", model: "gpt-6.3-astra", format: "wav", response: completedTranscript, temperature: &zero,
			fields: map[string]string{"instructions": defaultPrompt, "reasoning.effort": "low", "temperature": "0", "store": "false", "input.0.role": "user", "input.0.content.0.type": "input_text"},
			omit:   []string{"service_tier", "messages", "reasoning_effort"},
		},
		{
			name: "Chat priority", config: "endpoint: /v1/chat/completions\nservice_tier: fast\nreasoning_effort: medium\nprompt: Custom", path: "/v1/chat/completions", protocol: "openai", model: "gpt-6.3-astra", format: "mp3", response: chatTranscript,
			fields: map[string]string{"messages.0.role": "system", "messages.0.content": "Custom", "messages.1.role": "user", "messages.1.content.0.type": "text", "reasoning_effort": "medium", "service_tier": "priority"},
			omit:   []string{"input", "instructions", "reasoning", "temperature"},
		},
		{
			name: "Gemini", config: "default_model: gemini-4-neon\nservice_tier: priority", path: "/v1/responses", protocol: "openai-response", model: "gemini-4-neon", format: "wav", response: completedTranscript,
			fields: map[string]string{"reasoning.effort": "minimal"}, omit: []string{"service_tier", "temperature"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := transcriptionConfig(t, tc.config+"\nvocabulary: Ngọc, SQL")
			u := upload{Data: []byte{0, 1, 2, 255}, Format: tc.format, Language: "vi", Prompt: "Hà Nội", Temperature: tc.temperature}
			text, failure := cfg.transcribe("ingress-id", u, func(method string, input, result any) error {
				raw, err := json.Marshal(input)
				if err != nil || method != "host.model.execute" {
					t.Fatalf("method %s, encode error %v", method, err)
				}
				wire := gjson.ParseBytes(raw)
				if len(wire.Map()) != 7 || wire.Get("host_callback_id").String() != "ingress-id" || wire.Get("path").String() != tc.path || wire.Get("model").String() != tc.model || wire.Get("entry_protocol").String() != tc.protocol || wire.Get("exit_protocol").String() != tc.protocol || wire.Get("stream").Type != gjson.False {
					t.Fatalf("unexpected host request %s", raw)
				}
				var payload struct {
					Body []byte `json:"body"`
				}
				if err := json.Unmarshal(raw, &payload); err != nil {
					t.Fatal(err)
				}
				body := gjson.ParseBytes(payload.Body)
				if body.Get("model").String() != tc.model || body.Get("stream").Type != gjson.False {
					t.Fatalf("unexpected model payload %s", payload.Body)
				}
				for path, want := range tc.fields {
					if got := body.Get(path); !got.Exists() || got.String() != want {
						t.Errorf("%s = %v, want %q", path, got, want)
					}
				}
				for _, key := range tc.omit {
					if body.Get(key).Exists() {
						t.Errorf("unexpected %s", key)
					}
				}
				prefix := "input.0.content"
				if tc.protocol == "openai" {
					prefix = "messages.1.content"
				}
				parts := body.Get(prefix)
				if parts.Get("1.type").String() != "input_audio" || parts.Get("1.input_audio.format").String() != tc.format || parts.Get("1.input_audio.data").String() != "AAEC/w==" {
					t.Errorf("bad audio: %s", parts)
				}
				for _, hint := range []string{"vi", "Ngọc, SQL", "Hà Nội"} {
					if !strings.Contains(parts.Get("0.text").String(), hint) {
						t.Errorf("missing context %q", hint)
					}
				}
				reply, err := json.Marshal(map[string]any{"status_code": 200, "body": []byte(tc.response)})
				if err != nil {
					t.Fatal(err)
				}
				return json.Unmarshal(reply, result)
			})
			if failure != nil || text != "Xin chào CPA!" {
				t.Fatalf("got %q, %+v", text, failure)
			}
		})
	}
}

func TestConfiguredTranscriptionChain(t *testing.T) {
	cfg := transcriptionConfig(t, "fallback_models: [gemini-4-neon, gemini-3.5-flash-lite]")
	for _, tc := range []struct {
		model string
		want  []string
	}{
		{"", []string{defaultModel, "gemini-4-neon", "gemini-3.5-flash-lite"}},
		{"whisper-1", []string{defaultModel, "gemini-4-neon", "gemini-3.5-flash-lite"}},
		{defaultModel, []string{defaultModel, "gemini-4-neon", "gemini-3.5-flash-lite"}},
		{"gemini-4-neon", []string{"gemini-4-neon", "gemini-3.5-flash-lite"}},
		{"gemini-3.5-flash-lite", []string{"gemini-3.5-flash-lite"}},
	} {
		h := modelHost{t: t}
		for range len(tc.want) - 1 {
			h.replies = append(h.replies, modelReply{status: 503})
		}
		h.replies = append(h.replies, modelReply{status: 200, body: completedTranscript})
		text, failure := cfg.transcribe("ingress-id", upload{Model: tc.model}, h.call)
		if failure != nil || text != "Xin chào CPA!" || !slices.Equal(h.models, tc.want) || h.checks != len(tc.want)-1 {
			t.Errorf("model %q: got %q, %+v; models %v, checks %d", tc.model, text, failure, h.models, h.checks)
		}
	}
	h := modelHost{t: t}
	if text, failure := cfg.transcribe("ingress-id", upload{Model: "secret-other-model"}, h.call); text != "" || failure == nil || failure.Status != 404 || failure.Param != "model" || strings.Contains(failure.Message, "secret") {
		t.Fatalf("unknown model: %q, %+v", text, failure)
	}
}

func TestModelFailureFallback(t *testing.T) {
	cfg := transcriptionConfig(t, "fallback_models: [gemini-4-neon]")
	for _, tc := range []struct {
		name  string
		first modelReply
		// Zero means the fallback is expected to succeed.
		status int
	}{
		{"route missing", modelReply{status: 404}, 0},
		{"host model unavailable", modelReply{err: &nativeabi.Error{HTTPStatus: 400, Code: "host_call_failed", Message: `{"error":{"code":"model_not_found","type":"invalid_request_error","message":"unknown provider for model secret"}}`}}, 0},
		{"unsupported audio", modelReply{status: 400, body: `{"error":{"message":"This model does not support input_audio"}}`}, 0},
		{"audio unsupported code", modelReply{status: 422, body: `{"error":{"code":"unsupported_audio"}}`}, 0},
		{"rate limited", modelReply{err: &nativeabi.Error{HTTPStatus: 429, Message: "secret"}}, 0},
		{"transport", modelReply{err: errors.New("dial secret failed")}, 0},
		{"malformed output", modelReply{status: 200, body: "secret"}, 0},
		{"empty output", modelReply{status: 200, body: `{"status":"completed","output":[]}`}, 0},
		{"auth", modelReply{err: &nativeabi.Error{HTTPStatus: 401, Message: "secret model_not_found"}}, 502},
		{"permission", modelReply{status: 403, body: "secret"}, 502},
		{"bad request", modelReply{err: &nativeabi.Error{HTTPStatus: 400, Message: "secret invalid audio"}}, 400},
		{"bad format", modelReply{status: 400, body: `{"error":{"code":"unsupported_audio_format","message":"secret"}}`}, 400},
		{"missing client resource", modelReply{status: 404, body: `{"error":{"type":"invalid_request_error","message":"secret"}}`}, 404},
		{"permission from transport", modelReply{err: errors.New("secret: unauthorized")}, 502},
		{"rpc closed", modelReply{err: &nativeabi.Error{Code: "canceled", Message: "secret"}}, 499},
		{"oversized", modelReply{status: 413, body: "secret"}, 413},
		{"invalid parameter", modelReply{status: 422, body: "secret"}, 422},
		{"canceled", modelReply{err: fmt.Errorf("secret: %w", context.Canceled)}, 499},
		{"deadline", modelReply{err: context.DeadlineExceeded}, 504},
		{"rpc canceled", modelReply{err: &nativeabi.Error{HTTPStatus: 500, Message: "secret: context canceled"}}, 499},
		{"provider error in 200", modelReply{status: 200, body: `{"status":"completed","error":{"type":"authentication_error","message":"secret"},"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"secret"}]}]}`}, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := modelHost{t: t, replies: []modelReply{tc.first, {status: 200, body: completedTranscript}}}
			text, failure := cfg.transcribe("ingress-id", upload{}, h.call)
			if tc.status == 0 {
				if failure != nil || text != "Xin chào CPA!" || !slices.Equal(h.models, []string{defaultModel, "gemini-4-neon"}) {
					t.Fatalf("expected fallback, got %v %q %+v", h.models, text, failure)
				}
			} else if text != "" || failure == nil || failure.Status != tc.status || strings.Contains(fmt.Sprint(failure), "secret") || len(h.models) != 1 || h.checks != 0 {
				t.Fatalf("unexpected failure or retry: %v %q %+v", h.models, text, failure)
			}
		})
	}
}

func TestNoFallbackAfterContextClosed(t *testing.T) {
	cfg := transcriptionConfig(t, "fallback_models: [gemini-4-neon]")
	for _, tc := range []struct {
		state  string
		err    error
		status int
	}{
		{`{"done":true,"reason":"closed"}`, nil, 499},
		{`{"done":true,"reason":"canceled"}`, nil, 499},
		{`{"done":true,"reason":"deadline_exceeded"}`, nil, 504},
		{"", errors.New("secret"), 502},
	} {
		h := modelHost{t: t, state: tc.state, stateErr: tc.err, replies: []modelReply{{status: 500, body: "secret"}}}
		text, failure := cfg.transcribe("ingress-id", upload{}, h.call)
		if text != "" || failure == nil || failure.Status != tc.status || strings.Contains(fmt.Sprint(failure), "secret") || h.checks != 1 {
			t.Errorf("state %s: %q %+v, checks %d", tc.state, text, failure, h.checks)
		}
	}
}

func TestRejectNonTranscriptOutput(t *testing.T) {
	for _, tc := range []struct{ endpoint, body string }{
		{responsesPath, `{"status":"incomplete","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"partial"}]}]}`},
		{responsesPath, `{"status":"failed","output_text":"failure"}`},
		{responsesPath, `{"status":"completed","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"partial"}]}]}`},
		{responsesPath, `{"status":"completed","output":[{"type":"message","role":"assistant","status":"incomplete","content":[{"type":"output_text","text":"partial"}]}]}`},
		{responsesPath, `{"status":"completed","output":[{"type":"reasoning","content":[{"type":"output_text","text":"private"}]}]}`},
		{responsesPath, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"partial"},{"type":"refusal","refusal":"declined"}]}]}`},
		{responsesPath, `{"status":"completed","output":[{"type":"message","role":"user","content":[{"type":"output_text","text":"echo"}]}]}`},
		{chatPath, `{"choices":[{"finish_reason":"length","message":{"role":"assistant","content":"partial"}}]}`},
		{chatPath, `{"choices":[{"finish_reason":"content_filter","message":{"role":"assistant","content":"partial"}}]}`},
		{chatPath, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"partial","refusal":"declined"}}]}`},
		{chatPath, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","reasoning_content":"private"}}]}`},
		{chatPath, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":[{"type":"text","text":"partial"},{"type":"refusal","refusal":"no"}]}}]}`},
		{chatPath, `{"choices":[{"message":{"role":"assistant","content":"partial"}}]}`},
	} {
		cfg := transcriptionConfig(t, "endpoint: "+tc.endpoint)
		h := modelHost{t: t, replies: []modelReply{{status: 200, body: tc.body}}}
		if text, failure := cfg.transcribe("ingress-id", upload{}, h.call); text != "" || failure == nil || failure.Status != 502 {
			t.Errorf("accepted %s: %q %+v", tc.body, text, failure)
		}
	}
}
