package main

import (
	"encoding/json"
	"net/http"
	"sync/atomic"

	"github.com/unstableneutron/cpa-plugins/internal/nativeabi"
)

const (
	transcriptionPath = "/v1/audio/transcriptions"
	maxBodyBytes      = 26 << 20 // 25 MiB file plus multipart overhead
)

type handler struct {
	cfg  atomic.Pointer[pluginConfig]
	call func(string, any, any) error
}

func newHandler() *handler {
	return &handler{call: runtime.HostCall}
}

type configField struct {
	Name, Type, Description string
}

var configFields = []configField{
	{"default_model", "string", "CPA model for omitted model or whisper-1 (default gpt-6.3-astra)."},
	{"fallback_models", "array", "Additional CPA models, in retry order. Each may receive the recording."},
	{"reasoning_effort", "string", "Override reasoning effort for the default model."},
	{"service_tier", "string", "Optional priority (fast) request for non-Gemini models."},
	{"endpoint", "string", "CPA protocol: /v1/responses (default) or /v1/chat/completions."},
	{"prompt", "string", "Transcription instructions for the model."},
	{"vocabulary", "string", "Names, technical terms and preferred spellings."},
}

type ingressRequest struct {
	Method         string      `json:"method"`
	Path           string      `json:"path"`
	Headers        http.Header `json:"headers"`
	Body           []byte      `json:"body"`
	HostCallbackID string      `json:"host_callback_id"`
}

type ingressResponse struct {
	Handled  bool            `json:"handled"`
	Response *directResponse `json:"response,omitempty"`
}

type directResponse struct {
	StatusCode int         `json:"status_code"`
	Headers    http.Header `json:"headers"`
	Body       []byte      `json:"body"`
}

type upload struct {
	Data                                            []byte
	Format, Model, Language, Prompt, ResponseFormat string
	Temperature                                     *float64
}

type apiError struct {
	Status               int
	Code, Message, Param string
}

func (h *handler) Call(method string, request json.RawMessage) (any, *nativeabi.Error) {
	switch method {
	case nativeabi.MethodPluginRegister, nativeabi.MethodPluginReconfigure:
		var req struct {
			ConfigYAML []byte `json:"config_yaml"`
		}
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, &nativeabi.Error{Code: "invalid_request", Message: "decode lifecycle request", HTTPStatus: http.StatusBadRequest}
		}
		cfg, err := parseConfig(req.ConfigYAML)
		if err != nil {
			return nil, &nativeabi.Error{Code: "invalid_config", Message: err.Error()}
		}
		h.cfg.Store(&cfg)
		return map[string]any{
			"schema_version": nativeabi.SchemaVersionIngressHandler,
			"metadata": map[string]any{
				"Name": "Audio transcriptions", "Version": nativeabi.Version,
				"Author": "unstableneutron", "GitHubRepository": "https://github.com/unstableneutron/cpa-plugins",
				"ConfigFields": configFields,
			},
			"capabilities": map[string]bool{"ingress_proxy": true},
		}, nil
	case "ingress.register":
		return map[string]any{"routes": []map[string]any{{
			"methods": []string{http.MethodPost}, "path": transcriptionPath, "max_body_bytes": maxBodyBytes,
		}}}, nil
	case "ingress.handle":
		var req ingressRequest
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, &nativeabi.Error{Code: "invalid_request", Message: "decode ingress request", HTTPStatus: http.StatusBadRequest}
		}
		if req.Method != http.MethodPost || req.Path != transcriptionPath {
			return ingressResponse{}, nil
		}
		return ingressResponse{Handled: true, Response: h.handle(req)}, nil
	case nativeabi.MethodPluginQuiesce, nativeabi.MethodPluginShutdown:
		return struct{}{}, nil
	default:
		return nil, &nativeabi.Error{Code: "unsupported_method", Message: "unsupported plugin method"}
	}
}

func (h *handler) handle(req ingressRequest) *directResponse {
	u, problem := parseUpload(req.Headers, req.Body)
	if problem != nil {
		return problem.response()
	}
	text, problem := h.cfg.Load().transcribe(req.HostCallbackID, u, h.call)
	if problem != nil {
		return problem.response()
	}
	if u.ResponseFormat == "text" {
		return &directResponse{http.StatusOK, http.Header{"Content-Type": {"text/plain; charset=utf-8"}}, []byte(text)}
	}
	result := map[string]any{"text": text}
	if u.ResponseFormat == "verbose_json" {
		result["task"] = "transcribe"
		if u.Language != "" {
			result["language"] = u.Language
		}
		// Text-only models do not supply segment alignments or a detected language.
		result["segments"] = []any{}
	}
	return jsonResponse(http.StatusOK, result)
}

func (e *apiError) response() *directResponse {
	kind := "invalid_request_error"
	switch {
	case e.Status == http.StatusTooManyRequests:
		kind = "rate_limit_error"
	case e.Status == http.StatusUnauthorized:
		kind = "authentication_error"
	case e.Status >= 500:
		kind = "server_error"
	}
	var param any
	if e.Param != "" {
		param = e.Param
	}
	return jsonResponse(e.Status, map[string]any{"error": map[string]any{
		"type": kind, "code": e.Code, "message": e.Message, "param": param,
	}})
}

func jsonResponse(status int, value any) *directResponse {
	body, _ := json.Marshal(value)
	return &directResponse{status, http.Header{"Content-Type": {"application/json"}}, body}
}
