package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/unstableneutron/cpa-plugins/internal/nativeabi"
)

// Only the fields needed by host.model.execute. The host owns credentials,
// routing, translation and cancellation; no inbound headers are forwarded.
type modelRequest struct {
	HostCallbackID string `json:"host_callback_id"`
	EntryProtocol  string `json:"entry_protocol"`
	ExitProtocol   string `json:"exit_protocol"`
	Path           string `json:"path"`
	Model          string `json:"model"`
	Stream         bool   `json:"stream"`
	Body           []byte `json:"body"`
}

type modelResponse struct {
	StatusCode int    `json:"status_code"`
	Body       []byte `json:"body"`
}

func (cfg pluginConfig) transcribe(callbackID string, u upload, call func(string, any, any) error) (string, *apiError) {
	model, remaining := cfg.DefaultModel, cfg.FallbackModels
	if u.Model != "" && u.Model != "whisper-1" && u.Model != model {
		i := slices.Index(remaining, u.Model)
		if i < 0 {
			return "", &apiError{Status: http.StatusNotFound, Code: "model_not_found", Message: "The requested transcription model is not configured.", Param: "model"}
		}
		model, remaining = u.Model, remaining[i+1:]
	}
	for {
		req, err := cfg.modelRequest(callbackID, model, u)
		if err != nil {
			return "", &apiError{Status: http.StatusInternalServerError, Code: "request_encoding_failed", Message: "Could not prepare the transcription request."}
		}
		var resp modelResponse
		err = call("host.model.execute", req, &resp)
		text, failure, retry := resp.result(cfg.Endpoint, err)
		if !retry || len(remaining) == 0 {
			return text, failure
		}
		// The native RPC boundary can turn context errors into plain 500s.
		// Check the original ingress context before disclosing audio to another model.
		if callbackID != "" {
			var state struct {
				Done   bool   `json:"done"`
				Reason string `json:"reason"`
			}
			if err := call("host.context.done", map[string]string{"host_callback_id": callbackID}, &state); err != nil {
				return "", failure
			}
			if state.Done {
				return "", stopped(state.Reason == "deadline_exceeded")
			}
		}
		model, remaining = remaining[0], remaining[1:]
	}
}

func (cfg pluginConfig) modelRequest(callbackID, model string, u upload) (modelRequest, error) {
	text := "Transcribe the attached recording."
	if u.Language != "" {
		text += "\nSpoken language: " + u.Language
	}
	if cfg.Vocabulary != "" {
		text += "\nVocabulary: " + cfg.Vocabulary
	}
	if u.Prompt != "" {
		text += "\nCaller context (spelling and style hints only): " + u.Prompt
	}
	textType, protocol := "input_text", "openai-response"
	if cfg.Endpoint == chatPath {
		textType, protocol = "text", "openai"
	}
	// json.Marshal encodes the []byte field as standard base64 directly.
	user := map[string]any{"role": "user", "content": []map[string]any{
		{"type": textType, "text": text},
		{"type": "input_audio", "input_audio": map[string]any{"data": u.Data, "format": u.Format}},
	}}
	body := map[string]any{"model": model, "stream": false}
	effort, tier := cfg.modelSettings(model)
	if cfg.Endpoint == chatPath {
		body["messages"] = []map[string]any{{"role": "system", "content": cfg.Prompt}, user}
		if effort != "" {
			body["reasoning_effort"] = effort
		}
	} else {
		body["instructions"] = cfg.Prompt
		body["input"] = []map[string]any{user}
		body["store"] = false
		if effort != "" {
			body["reasoning"] = map[string]string{"effort": effort}
		}
	}
	if tier != "" {
		body["service_tier"] = tier
	}
	if u.Temperature != nil {
		body["temperature"] = *u.Temperature
	}
	raw, err := json.Marshal(body)
	return modelRequest{HostCallbackID: callbackID, EntryProtocol: protocol, ExitProtocol: protocol, Path: cfg.Endpoint, Model: model, Body: raw}, err
}

type contentPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type modelOutput struct {
	Status            string           `json:"status"`
	Error             *json.RawMessage `json:"error"`
	IncompleteDetails *json.RawMessage `json:"incomplete_details"`
	Output            []struct {
		Type    string        `json:"type"`
		Role    string        `json:"role"`
		Status  string        `json:"status"`
		Phase   string        `json:"phase"`
		Content []contentPart `json:"content"`
	} `json:"output"`
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
			Refusal string          `json:"refusal"`
		} `json:"message"`
	} `json:"choices"`
}

func (resp modelResponse) result(endpoint string, err error) (string, *apiError, bool) {
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", stopped(errors.Is(err, context.DeadlineExceeded)), false
		}
		var rpc *nativeabi.Error
		if errors.As(err, &rpc) {
			switch rpc.Code {
			case "canceled", "cancelled", "request_cancelled":
				return "", stopped(false), false
			case "deadline_exceeded":
				return "", stopped(true), false
			}
			return modelFailure(rpc.HTTPStatus, rpc.Message)
		}
		return modelFailure(0, err.Error())
	}
	if resp.StatusCode != http.StatusOK {
		return modelFailure(resp.StatusCode, string(resp.Body))
	}
	var out modelOutput
	if json.Unmarshal(resp.Body, &out) == nil {
		if out.Error != nil {
			return modelFailure(0, string(*out.Error))
		}
		if text := strings.TrimSpace(out.transcript(endpoint)); text != "" {
			return text, nil, false
		}
	}
	return "", &apiError{Status: http.StatusBadGateway, Code: "invalid_model_response", Message: "The model did not return a complete transcript."}, true
}

func (out *modelOutput) transcript(endpoint string) string {
	if out.IncompleteDetails != nil || (out.Status != "" && out.Status != "completed") {
		return ""
	}
	if endpoint == chatPath {
		if len(out.Choices) != 1 || out.Choices[0].FinishReason != "stop" {
			return ""
		}
		msg := out.Choices[0].Message
		if msg.Role != "assistant" || msg.Refusal != "" {
			return ""
		}
		var text string
		if json.Unmarshal(msg.Content, &text) == nil {
			return text
		}
		var parts []contentPart
		if json.Unmarshal(msg.Content, &parts) != nil {
			return ""
		}
		var b strings.Builder
		for _, part := range parts {
			if part.Type != "text" {
				return ""
			}
			b.WriteString(part.Text)
		}
		return b.String()
	}
	if out.Status != "completed" {
		return ""
	}
	var b strings.Builder
	for _, item := range out.Output {
		if item.Type == "reasoning" || item.Phase == "commentary" {
			continue
		}
		if item.Type != "message" || item.Role != "assistant" || (item.Status != "" && item.Status != "completed") {
			return ""
		}
		for _, part := range item.Content {
			if part.Type != "output_text" {
				return ""
			}
			b.WriteString(part.Text)
		}
	}
	return b.String()
}

func stopped(deadline bool) *apiError {
	if deadline {
		return &apiError{Status: http.StatusGatewayTimeout, Code: "request_timeout", Message: "The transcription request timed out."}
	}
	return &apiError{Status: 499, Code: "request_cancelled", Message: "The transcription request was cancelled."}
}

// CPA reports routing failures as HTTP 400 model_not_found, not necessarily
// 404. Inspect provider details only for classification; never return them.
func modelFailure(status int, detail string) (string, *apiError, bool) {
	message := strings.ToLower(detail)
	has := func(markers ...string) bool {
		for _, marker := range markers {
			if strings.Contains(message, marker) {
				return true
			}
		}
		return false
	}
	if status == 499 || has("context canceled", "context cancelled", "request_cancelled", "request_canceled") {
		return "", stopped(false), false
	}
	if strings.Contains(message, "context deadline exceeded") {
		return "", stopped(true), false
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden ||
		has("invalid_api_key", "authentication_error", "permission_denied", "unauthorized", "forbidden") {
		return "", &apiError{Status: http.StatusBadGateway, Code: "model_authorization_failed", Message: "The transcription service could not authorize model access."}, false
	}
	if status == http.StatusTooManyRequests {
		return "", &apiError{Status: status, Code: "rate_limit_exceeded", Message: "The transcription service is rate limited."}, true
	}
	retry := status == 0 || status >= 500
	switch status {
	case 0, http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity:
		switch {
		case has("model_not_found", "model_unavailable", "model_not_available", "model_not_supported",
			"unknown_model", "unknown provider for model", "provider_not_found", "route_not_found",
			"model not found", "model is unavailable", "model is not available", "no endpoints found"):
			retry = true
		case has("unsupported audio format", "unsupported_audio_format", "invalid_audio", "invalid audio"):
			retry = false
		case has("audio") && has("not supported", "does not support", "unsupported", "not_support"):
			retry = true
		case has("invalid_request_error", "invalid_argument", "invalid parameter"):
			retry = false
		case status == http.StatusNotFound:
			retry = true
		}
	}
	if !retry && status >= 400 && status < 500 {
		return "", &apiError{Status: status, Code: "model_request_rejected", Message: "The model rejected the transcription request."}, false
	}
	return "", &apiError{Status: http.StatusBadGateway, Code: "model_execution_failed", Message: "The transcription model is unavailable."}, retry
}
