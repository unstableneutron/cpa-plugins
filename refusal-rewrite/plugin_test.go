package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unstableneutron/cpa-plugins/internal/nativeabi"
)

const (
	testKey    = "fixture-key"
	testSecret = "fixture-secret"
	testOutput = "output-1"
	testConfig = "enabled: true\nbase-url: https://upstream.example/v1\nmodel: upstream-model\nmodel-aliases: [client-alias]\nbackoff-ms: 0\n"
	completion = `{"id":"cmpl-1","object":"chat.completion","created":1,"model":"upstream-model","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`
)

// upstream scripts one exchange of the mock host.
type upstream struct {
	status       int
	headers      http.Header
	chunks       []string
	readError    string
	blockHeaders bool
	blockRead    bool
	panics       bool
	// hostEnds cancels the host context as the body reaches EOF.
	hostEnds bool
	// resume, if set, holds back every chunk after the first until it closes.
	resume chan struct{}
	// delay precedes every chunk.
	delay time.Duration
}

type mockOperation struct {
	canceled chan struct{}
	started  bool
	stopped  bool
}
type mockStream struct {
	upstream  upstream
	operation *mockOperation
	reads     int
	closes    int
}

type mockHost struct {
	t         *testing.T
	upstreams []upstream
	doneFails bool
	// onEmit, if set, runs before the host accepts the nth emitted chunk.
	onEmit func(n int)

	// blocked receives a value once a scripted exchange is stuck in the host.
	blocked  chan struct{}
	ended    chan struct{}
	endOnce  sync.Once
	inFlight atomic.Int64
	// outputClosed closes when the plugin ends its live stream.
	outputClosed chan struct{}

	mu         sync.Mutex
	calls      map[string]int
	operations map[string]*mockOperation
	streams    map[string]*mockStream
	requests   []hostHTTPRequest
	logs       []map[string]any
	emitted    [][]byte
	closes     int
	outcome    *nativeabi.Error
}

func newMockHost(t *testing.T, upstreams ...upstream) *mockHost {
	return &mockHost{
		t: t, upstreams: upstreams,
		blocked: make(chan struct{}, 1), ended: make(chan struct{}), outputClosed: make(chan struct{}),
		calls: map[string]int{}, operations: map[string]*mockOperation{}, streams: map[string]*mockStream{},
	}
}

// end cancels the host's request context, as a client disconnect does.
func (h *mockHost) end() { h.endOnce.Do(func() { close(h.ended) }) }

func (h *mockHost) count(method string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls[method]
}

func (h *mockHost) call(method string, raw []byte) ([]byte, int) {
	h.inFlight.Add(1)
	defer h.inFlight.Add(-1)
	h.mu.Lock()
	h.calls[method]++
	h.mu.Unlock()
	result, failure := h.handle(method, raw)
	if failure != "" {
		return encode(h.t, nativeabi.Envelope{Error: &nativeabi.Error{Code: "host_error", Message: failure}}), 1
	}
	return encode(h.t, map[string]any{"ok": true, "result": result}), 0
}

func (h *mockHost) handle(method string, raw []byte) (any, string) {
	var request struct {
		hostHTTPRequest
		StreamID string `json:"stream_id"`
	}
	if err := json.Unmarshal(raw, &request); err != nil {
		h.t.Errorf("%s: %v", method, err)
		return nil, "undecodable"
	}
	switch method {
	case methodHostContextDone:
		if h.doneFails {
			return nil, "callback scope is gone"
		}
		select {
		case <-h.ended:
			return hostContextState{Done: true}, ""
		case <-h.outputClosed:
			return hostContextState{Done: true}, ""
		default:
			return hostContextState{}, ""
		}
	case methodHostHTTPOperationOpen:
		h.mu.Lock()
		defer h.mu.Unlock()
		id := "op-" + strconv.Itoa(len(h.operations)+1)
		h.operations[id] = &mockOperation{canceled: make(chan struct{})}
		return hostOperation{OperationID: id}, ""
	case methodHostHTTPCancel:
		h.mu.Lock()
		defer h.mu.Unlock()
		operation := h.operations[request.OperationID]
		if operation == nil {
			h.t.Errorf("cancel of unknown operation %q", request.OperationID)
		} else if !operation.stopped {
			operation.stopped = true
			close(operation.canceled)
		}
		return struct{}{}, ""
	case nativeabi.MethodHostHTTPDoStream:
		return h.open(request.hostHTTPRequest)
	case nativeabi.MethodHostHTTPStreamRead:
		return h.read(request.StreamID)
	case nativeabi.MethodHostHTTPStreamClose:
		h.mu.Lock()
		defer h.mu.Unlock()
		h.streams[request.StreamID].closes++
		return struct{}{}, ""
	case nativeabi.MethodHostStreamEmit:
		return h.emit(raw)
	case nativeabi.MethodHostStreamClose:
		return h.closeOutput(raw)
	case methodHostLog:
		var entry map[string]any
		if err := json.Unmarshal(raw, &entry); err != nil {
			h.t.Errorf("host.log: %v", err)
			return nil, "undecodable"
		}
		h.mu.Lock()
		h.logs = append(h.logs, entry)
		h.mu.Unlock()
		return struct{}{}, ""
	default:
		h.t.Errorf("unexpected host callback %s", method)
		return nil, "unexpected"
	}
}

func (h *mockHost) emit(raw []byte) (any, string) {
	var request nativeabi.StreamEmitRequest
	if err := json.Unmarshal(raw, &request); err != nil || request.StreamID != testOutput {
		h.t.Errorf("invalid emit to stream %q: %v", request.StreamID, err)
		return nil, "invalid emit"
	}
	if h.onEmit != nil {
		h.onEmit(h.count(nativeabi.MethodHostStreamEmit))
	}
	select {
	case <-h.ended:
		return nil, "stream is not open: " + testSecret
	case <-h.outputClosed:
		return nil, "stream is not open: " + testSecret
	default:
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.emitted = append(h.emitted, request.Payload)
	return struct{}{}, ""
}

func (h *mockHost) closeOutput(raw []byte) (any, string) {
	var request nativeabi.StreamCloseRequest
	if err := json.Unmarshal(raw, &request); err != nil || request.StreamID != testOutput {
		h.t.Errorf("invalid close of stream %q: %v", request.StreamID, err)
		return nil, "invalid close"
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closes++
	if h.closes == 1 {
		h.outcome = request.Failure
		close(h.outputClosed)
	}
	return struct{}{}, ""
}

func (h *mockHost) open(request hostHTTPRequest) (any, string) {
	h.mu.Lock()
	operation := h.operations[request.OperationID]
	if operation == nil || operation.started || len(h.requests) >= len(h.upstreams) {
		h.mu.Unlock()
		h.t.Errorf("do_stream with an unknown or reused operation %q, or beyond the script", request.OperationID)
		return nil, "invalid operation"
	}
	operation.started = true
	script := h.upstreams[len(h.requests)]
	h.requests = append(h.requests, request)
	h.mu.Unlock()
	if script.panics {
		panic(testSecret)
	}
	if script.blockHeaders {
		h.block(operation)
		return nil, "context canceled"
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	id := "stream-" + strconv.Itoa(len(h.streams)+1)
	h.streams[id] = &mockStream{upstream: script, operation: operation}
	status := script.status
	if status == 0 {
		status = http.StatusOK
	}
	return hostHTTPResponse{StatusCode: status, Headers: script.headers, StreamID: id}, ""
}

func (h *mockHost) read(id string) (any, string) {
	h.mu.Lock()
	stream := h.streams[id]
	index := stream.reads
	stream.reads++
	h.mu.Unlock()
	if index < len(stream.upstream.chunks) {
		if index > 0 && stream.upstream.resume != nil {
			select {
			case <-stream.upstream.resume:
			case <-stream.operation.canceled:
				return hostStreamChunk{Done: true}, ""
			}
		}
		time.Sleep(stream.upstream.delay)
		return hostStreamChunk{Payload: []byte(stream.upstream.chunks[index])}, ""
	}
	if stream.upstream.blockRead {
		h.block(stream.operation)
	}
	if stream.upstream.hostEnds {
		h.end()
	}
	// Like the real host, a canceled read looks like a clean EOF.
	return hostStreamChunk{Error: stream.upstream.readError, Done: true}, ""
}

func (h *mockHost) block(operation *mockOperation) {
	h.blocked <- struct{}{}
	select {
	case <-operation.canceled:
	case <-time.After(5 * time.Second):
		h.t.Error("host operation was never canceled")
	}
}

// assertSettled checks that a finished call left nothing behind in the host.
func (h *mockHost) assertSettled() {
	h.t.Helper()
	if n := h.inFlight.Load(); n != 0 {
		h.t.Errorf("%d host callbacks still running after return", n)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, stream := range h.streams {
		if stream.closes != 1 {
			h.t.Errorf("%s closed %d times, want 1", id, stream.closes)
		}
	}
	if emits := h.calls[nativeabi.MethodHostStreamEmit]; h.closes != min(emits, 1) {
		h.t.Errorf("output closed %d times after %d emits", h.closes, emits)
	}
}

func encode(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Error(err)
	}
	return raw
}

type fixture struct {
	t       *testing.T
	host    *mockHost
	plugin  *plugin
	runtime *nativeabi.Runtime
}

func newFixture(t *testing.T, config string, upstreams ...upstream) *fixture {
	t.Helper()
	f := &fixture{t: t, host: newMockHost(t, upstreams...), runtime: &nativeabi.Runtime{}}
	f.plugin = &plugin{runtime: f.runtime}
	if err := f.runtime.Initialize(f.plugin, f.host.call); err != nil {
		t.Fatal(err)
	}
	if failure := f.configure(nativeabi.MethodPluginRegister, config); failure != nil {
		t.Fatalf("register: %+v", failure)
	}
	return f
}

func (f *fixture) invoke(method string, request, result any) *nativeabi.Error {
	f.t.Helper()
	raw, status := f.runtime.Call(method, encode(f.t, request))
	var envelope nativeabi.Envelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		f.t.Errorf("%s response: %v", method, err)
		return nil
	}
	if envelope.OK != (status == 0) || envelope.OK == (envelope.Error != nil) {
		f.t.Errorf("%s: status %d with envelope %s", method, status, raw)
	}
	if envelope.OK && result != nil {
		if err := json.Unmarshal(envelope.Result, result); err != nil {
			f.t.Errorf("%s result: %v", method, err)
		}
	}
	return envelope.Error
}

func (f *fixture) configure(method, config string) *nativeabi.Error {
	f.t.Helper()
	return f.invoke(method, lifecycleRequest{ConfigYAML: []byte(config), SchemaVersion: 16}, nil)
}

func executorCall() map[string]any {
	return map[string]any{
		"Model": "client-alias", "Format": "openai", "host_callback_id": "callback", "stream_id": testOutput,
		"Payload":        []byte(`{"model":"client-alias","messages":[{"role":"user","content":"Say hello to Zoë 👋"}],"x_custom":{"keep":1}}`),
		"AuthAttributes": map[string]string{"api_key": testKey, "base_url": ""},
	}
}

func (f *fixture) execute(stream bool, request map[string]any) ([]byte, *nativeabi.Error) {
	f.t.Helper()
	defer f.host.assertSettled()
	if !stream {
		var response executorResponse
		failure := f.invoke("executor.execute", request, &response)
		return response.Payload, failure
	}
	var response streamResponse
	failure := f.invoke("executor.execute_stream", request, &response)
	var joined []byte
	for _, chunk := range response.Chunks {
		if !json.Valid(chunk.Payload) {
			f.t.Errorf("chunk is not bare JSON: %q", chunk.Payload)
		}
		joined = append(append(joined, chunk.Payload...), '\n')
	}
	if failure == nil && len(response.Chunks) == 0 {
		f.t.Error("successful stream has no inline chunks")
	}
	return joined, failure
}

func eachMethod(t *testing.T, test func(t *testing.T, stream bool)) {
	for name, stream := range map[string]bool{"execute": false, "execute_stream": true} {
		t.Run(name, func(t *testing.T) { test(t, stream) })
	}
}

func assertFailure(t *testing.T, got *nativeabi.Error, code string, status int, scope string) {
	t.Helper()
	if got == nil {
		t.Fatalf("call succeeded, want %s", code)
	}
	if got.Code != code || got.HTTPStatus != status || got.Scope != scope {
		t.Fatalf("failure = %+v, want %s/%d/%s", got, code, status, scope)
	}
	if strings.Contains(got.Message, testSecret) || strings.Contains(got.Message, testKey) {
		t.Fatalf("failure leaks a secret: %q", got.Message)
	}
}

func TestRegistrationRequiresHostSchema11(t *testing.T) {
	f := newFixture(t, testConfig)
	config := []byte(testConfig)
	assertFailure(t, f.invoke(nativeabi.MethodPluginRegister, lifecycleRequest{ConfigYAML: config, SchemaVersion: 10}, nil), "schema_unsupported", 400, "request")

	var got registration
	if failure := f.invoke(nativeabi.MethodPluginRegister, lifecycleRequest{ConfigYAML: config, SchemaVersion: 11}, &got); failure != nil {
		t.Fatal(failure)
	}
	openAI := []string{"openai"}
	if got.SchemaVersion != 11 || !reflect.DeepEqual(got.Capabilities, capabilities{true, true, true, "both", openAI, openAI}) {
		t.Fatalf("registration = %+v", got)
	}
}

func TestConfigDefaults(t *testing.T) {
	for _, raw := range []string{"", "enabled: false\npriority: 7\nstore: {version: 1.0.0}\n"} {
		cfg, err := parseConfig([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		wantModels := append([]string{"refusal-rewrite"}, defaultModelAliases...)
		if cfg.enabled || cfg.baseURL != "https://api.fireworks.ai/inference/v1" ||
			cfg.model != "accounts/fireworks/routers/deepseek-v4p1-flash-1214-ultrafast" || !slices.Equal(cfg.models, wantModels) {
			t.Fatalf("config = %+v", cfg)
		}
		e := cfg.engine
		if e.RetryMode != "accept+rewrite" || e.MaxAttempts != 12 || e.MaxContinue != 3 || e.MaxResponseBytes != 8388608 ||
			e.AttemptTimeout != 4*time.Minute || e.TotalTimeout != 4*time.Minute || e.Backoff != 100*time.Millisecond ||
			e.PromptText != defaultSystemPrompt() || e.RetryPrompt != defaultRetryPrompt || e.ReinjectPrompt != defaultReinjectPrompt ||
			e.PrefillText != defaultPrefillText || e.JudgePrompt != defaultJudgePrompt || e.RewritePrompt != defaultRewritePrompt ||
			e.ReasoningEffort != "low" || e.ReasoningField != "reasoning_effort" || e.MaxTokens != 4096 ||
			e.Temperature == nil || *e.Temperature != 0.3 || e.RetryCount != 2 ||
			!e.CleanOutput || !e.FallbackEmpty || !e.HeuristicRefusal || !e.SafetyBlock {
			t.Fatalf("engine config = %+v", e)
		}
	}
}

func TestConfigReadsEveryPipelineField(t *testing.T) {
	cfg, err := parseConfig([]byte(`
prompt-text: P
retry-mode: accept+rewrite
retry-prompt: R
reinject-prompt: I
prefill-text: F
judge-prompt: J
rewrite-prompt: W
refusal-prefixes: ["No thanks", "Not now"]
reasoning-effort: high
reasoning-field: reasoning
max-tokens: 2048
temperature: 0.7
retry-count: 4
refusal-judge: false
clean-output: false
fallback-empty: false
heuristic-refusal: false
safety-block: false
max-attempts: 5
max-continue: 2
max-response-bytes: 4096
attempt-timeout-ms: 1000
total-timeout-ms: 2000
backoff-ms: 30
`))
	if err != nil {
		t.Fatal(err)
	}
	e := cfg.engine
	if e.PromptText != "P" || e.RetryMode != "accept+rewrite" || e.RetryPrompt != "R" || e.ReinjectPrompt != "I" || e.PrefillText != "F" || e.JudgePrompt != "" || e.RewritePrompt != "W" ||
		!slices.Equal(e.RefusalPrefixes, []string{"No thanks", "Not now"}) || e.ReasoningEffort != "high" || e.ReasoningField != "reasoning" ||
		e.MaxTokens != 2048 || e.Temperature == nil || *e.Temperature != 0.7 || e.RetryCount != 4 ||
		e.CleanOutput || e.FallbackEmpty || e.HeuristicRefusal || e.SafetyBlock ||
		e.MaxAttempts != 5 || e.MaxContinue != 2 || e.MaxResponseBytes != 4096 ||
		e.AttemptTimeout != time.Second || e.TotalTimeout != 2*time.Second || e.Backoff != 30*time.Millisecond {
		t.Fatalf("engine config = %+v", e)
	}
}

func TestPromptFileAndMutualExclusion(t *testing.T) {
	for _, tc := range []struct{ config, model, want string }{
		{"", defaultModel, "DeepSeek V4.1 Flash 1214"},
		{"base-url: https://gateway.example/v1\nmodel-routes: {jb/chat: other/chat-2}\n", "other/chat-2", "chat-2"},
		{"model: plain-model\n", "plain-model", "plain-model"},
	} {
		cfg, err := parseConfig([]byte(tc.config))
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.engineFor(tc.model).PromptText; !strings.Contains(got, tc.want) || strings.Contains(got, "{{") {
			t.Fatalf("default prompt for %s = %q", tc.model, got)
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "prompt.md")
	if err := os.WriteFile(path, []byte("<system_reminder>\nHello {{MODEL_NAME}}\n</system_reminder>\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := parseConfig([]byte("prompt-file: " + path + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.engine.PromptText != "Hello DeepSeek V4.1 Flash 1214" {
		t.Fatalf("prompt = %q", cfg.engine.PromptText)
	}
	if _, err := parseConfig([]byte("prompt-text: A\nprompt-file: " + path + "\n")); err == nil {
		t.Fatal("expected prompt-text/prompt-file mutual exclusion")
	}
}

func TestInvalidReconfigureKeepsActiveConfig(t *testing.T) {
	f := newFixture(t, testConfig, upstream{chunks: []string{completion}})
	for name, config := range map[string]string{
		"not YAML":            "prompt-text: \"" + testSecret,
		"not a mapping":       "[" + testSecret + "]",
		"unknown key":         "enabled: true\nmax_attempts: 2",
		"duplicate key":       "enabled: true\nenabled: false",
		"number as string":    "prompt-text: 5",
		"string as integer":   "max-attempts: " + testSecret,
		"null value":          "model:",
		"scalar as list":      "refusal-prefixes: " + testSecret,
		"mixed list":          "model-aliases: [a, 5]",
		"empty model":         "model: ''",
		"duplicate alias":     "model-aliases: [a, a]",
		"reserved alias":      "model-aliases: [refusal-rewrite]",
		"unknown retry mode":  "retry-mode: always",
		"secret retry mode":   "retry-mode: " + testSecret,
		"snake case secret":   "retry-mode: fixture_secret",
		"blank retry prompt":  "retry-mode: accept\nretry-prompt: ''",
		"too many attempts":   "max-attempts: 17",
		"overflowing timeout": "total-timeout-ms: 9223372036854775807",
		"attempt above total": "attempt-timeout-ms: 2000\ntotal-timeout-ms: 1000",
		"remote HTTP":         "base-url: http://upstream.example/v1",
		"URL user info":       "base-url: https://user:" + testSecret + "@upstream.example/v1",
		"URL query":           "base-url: https://upstream.example/v1?key=" + testSecret,
		"URL fragment":        "base-url: 'https://upstream.example/v1#" + testSecret + "'",
		"relative URL":        "base-url: /v1",
	} {
		t.Run(name, func(t *testing.T) {
			failure := f.configure(nativeabi.MethodPluginReconfigure, config)
			assertFailure(t, failure, "invalid_config", 400, "request")
			// Catches the secrets above even with their separators rewritten.
			if strings.Contains(failure.Message, "fixture") {
				t.Fatalf("failure quotes a configured value: %q", failure.Message)
			}
		})
	}
	if _, failure := f.execute(false, executorCall()); failure != nil {
		t.Fatalf("previous config no longer works: %+v", failure)
	}
	if url := f.host.requests[0].URL; url != "https://upstream.example/v1/chat/completions" {
		t.Fatalf("URL = %q", url)
	}
}

func TestPipelineDiagnosticsNameConfigurationKeys(t *testing.T) {
	for config, key := range map[string]string{
		"retry-mode: always":                      "retry-mode",
		"retry-mode: accept\nretry-prompt: ''":    "retry-prompt",
		"retry-mode: prefill\nprefill-text: ''":   "prefill-text",
		"retry-mode: rewrite\nrewrite-prompt: ''": "rewrite-prompt",
		"refusal-prefixes: [' ']":                 "refusal-prefixes",
		"max-attempts: 17":                        "max-attempts",
		"max-continue: 9":                         "max-continue",
		"max-response-bytes: 1023":                "max-response-bytes",
		"attempt-timeout-ms: 0":                   "attempt-timeout-ms",
		"total-timeout-ms: 0":                     "total-timeout-ms",
		"backoff-ms: 5001":                        "backoff-ms",
	} {
		_, err := parseConfig([]byte(config))
		if err == nil || !strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "_") {
			t.Errorf("parseConfig(%q) error = %v, want one naming %s", config, err, key)
		}
	}
}

func TestBaseURLAllowsLoopbackHTTP(t *testing.T) {
	for raw, want := range map[string]string{
		"http://127.0.0.1:8080/v1/": "http://127.0.0.1:8080/v1",
		"http://[::1]:8080":         "http://[::1]:8080",
		"http://localhost/v1":       "http://localhost/v1",
		"https://example.test/v1/":  "https://example.test/v1",
	} {
		if got, err := normalizeBaseURL(raw); err != nil || got != want {
			t.Errorf("normalizeBaseURL(%q) = %q, %v", raw, got, err)
		}
	}
	if _, err := normalizeBaseURL("http://localhost.example/v1"); err == nil {
		t.Error("HTTP accepted for a remote host")
	}
}

func TestAuthParse(t *testing.T) {
	f := newFixture(t, testConfig)
	parse := func(provider, raw string) (authParseResponse, *nativeabi.Error) {
		var response authParseResponse
		failure := f.invoke("auth.parse", authParseRequest{Provider: provider, FileName: "account.json", RawJSON: []byte(raw)}, &response)
		return response, failure
	}
	for _, raw := range []string{
		`{"type":"refusal-rewrite","api_key":"fixture-key"}`,
		`{"type":"Refusal-Rewrite","apiKey":" fixture-key "}`,
		`{"provider":"refusal-rewrite","access_token":"fixture-key"}`,
		`{"type":"refusal-rewrite","refusal-rewrite":{"access":"fixture-key"}}`,
	} {
		got, failure := parse("", raw)
		if failure != nil || !got.Handled || got.Auth.Provider != providerID || got.Auth.Attributes["api_key"] != testKey {
			t.Errorf("parse(%s) = %+v, %+v", raw, got, failure)
		}
		// A copied default would pin the account to today's plugin base-url.
		if _, pinned := got.Auth.Attributes["base_url"]; pinned || string(got.Auth.StorageJSON) != raw {
			t.Errorf("parse(%s) changed the account: %+v", raw, got.Auth)
		}
	}
	for _, raw := range []string{`{"type":"codex","api_key":"fixture-key"}`, `[]`, `not JSON`} {
		if got, failure := parse("", raw); failure != nil || got.Handled {
			t.Errorf("parse(%s) = %+v, %+v, want unhandled", raw, got, failure)
		}
	}
	_, failure := parse(providerID, `{"label":"no key"}`)
	assertFailure(t, failure, "unauthorized", 401, "credential")
	_, failure = parse("", `{"type":"refusal-rewrite","api_key":"fixture-key","base_url":"http://fixture-secret.example"}`)
	assertFailure(t, failure, "invalid_credential", 401, "credential")
}

func TestAuthRefreshKeepsAccount(t *testing.T) {
	f := newFixture(t, testConfig)
	request := authRefreshRequest{AuthID: "id-1", StorageJSON: []byte(`{"api_key":"fixture-key"}`), Metadata: map[string]any{"note": "x"}, Attributes: map[string]string{"api_key": testKey}}
	var got struct{ Auth authData }
	if failure := f.invoke("auth.refresh", request, &got); failure != nil {
		t.Fatal(failure)
	}
	want := authData{Provider: providerID, ID: request.AuthID, StorageJSON: request.StorageJSON, Metadata: request.Metadata, Attributes: request.Attributes}
	if !reflect.DeepEqual(got.Auth, want) {
		t.Fatalf("refreshed = %+v, want %+v", got.Auth, want)
	}
}

func TestAccountSelectsURLKeyAndHeaders(t *testing.T) {
	for name, tc := range map[string]struct {
		storage             string
		metadata            map[string]any
		attributes          map[string]string
		wantURL, wantBearer string
	}{
		"environment account": {
			attributes: map[string]string{"api_key": "env-key", "base_url": ""},
			wantURL:    "https://upstream.example/v1/chat/completions", wantBearer: "env-key",
		},
		"stored account": {
			storage: `{"api_key":"stored-key","base_url":"https://stored.example/v1"}`,
			wantURL: "https://stored.example/v1/chat/completions", wantBearer: "stored-key",
		},
		"attributes win": {
			storage: `{"api_key":"stored-key","base_url":"https://stored.example"}`, metadata: map[string]any{"access_token": "metadata-key"},
			attributes: map[string]string{"api_key": "attribute-key", "base_url": "https://attribute.example"},
			wantURL:    "https://attribute.example/chat/completions", wantBearer: "attribute-key",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, testConfig, upstream{chunks: []string{completion}})
			request := executorCall()
			attributes := map[string]string{"header:X-Trace": "trace-1"}
			for key, value := range tc.attributes {
				attributes[key] = value
			}
			request["StorageJSON"], request["AuthMetadata"], request["AuthAttributes"] = []byte(tc.storage), tc.metadata, attributes
			if _, failure := f.execute(false, request); failure != nil {
				t.Fatal(failure)
			}
			sent := f.host.requests[0]
			if sent.URL != tc.wantURL || sent.Headers.Get("Authorization") != "Bearer "+tc.wantBearer || sent.Headers.Get("X-Trace") != "trace-1" || sent.Method != http.MethodPost {
				t.Fatalf("sent %s %s %v", sent.Method, sent.URL, sent.Headers)
			}
		})
	}
}

func TestInvalidAccountNeverReachesUpstream(t *testing.T) {
	for name, tc := range map[string]struct {
		attributes map[string]string
		code       string
	}{
		"missing key":            {map[string]string{}, "unauthorized"},
		"key with CRLF":          {map[string]string{"api_key": testSecret + "\r\nX-Injected: 1"}, "invalid_credential"},
		"remote HTTP":            {map[string]string{"api_key": testKey, "base_url": "http://upstream.example"}, "invalid_credential"},
		"authorization override": {map[string]string{"api_key": testKey, "header:authorization": testSecret}, "invalid_credential"},
		"host override":          {map[string]string{"api_key": testKey, "header:Host": testSecret}, "invalid_credential"},
		"header value CRLF":      {map[string]string{"api_key": testKey, "header:X-Test": "a\r\nAuthorization: " + testSecret}, "invalid_credential"},
		"header name CRLF":       {map[string]string{"api_key": testKey, "header:X-Test\r\nX-Other": "a"}, "invalid_credential"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, testConfig)
			request := executorCall()
			request["AuthAttributes"] = tc.attributes
			_, failure := f.execute(false, request)
			assertFailure(t, failure, tc.code, 401, "credential")
		})
	}
}

func TestModelsApplyHostAliasesAndExclusions(t *testing.T) {
	f := newFixture(t, "enabled: true\nmodel-aliases: [team/fast, team/slow]\n")
	host := hostConfig{
		OAuthModelAlias: map[string][]modelAlias{
			providerID: {{Name: "refusal-rewrite", Alias: "ds"}, {Name: "team/fast", Alias: "refusal-rewrite"}, {Name: "team/slow", Alias: "slow"}, {Name: "unknown", Alias: "ghost"}},
			"other":    {{Name: "refusal-rewrite", Alias: "wrong-provider"}},
		},
		ExcludedModels: map[string][]string{providerID: {"TEAM/S*"}, "other": {"*"}},
	}
	for _, method := range []string{"model.static", "model.for_auth"} {
		var got modelResponse
		if failure := f.invoke(method, modelRequest{Host: host}, &got); failure != nil {
			t.Fatal(failure)
		}
		var ids []string
		for _, model := range got.Models {
			ids = append(ids, model.ID)
		}
		if got.Provider != providerID || !slices.Equal(ids, []string{"refusal-rewrite", "ds", "team/fast"}) {
			t.Fatalf("%s = %q %v", method, got.Provider, ids)
		}
	}
}

func TestExecuteRoutesModelAndPreservesPayload(t *testing.T) {
	eachMethod(t, func(t *testing.T, stream bool) {
		f := newFixture(t, testConfig+"prompt-text: ''\nmax-tokens: 0\n", upstream{chunks: []string{completion[:40], completion[40:]}})
		output, failure := f.execute(stream, executorCall())
		if failure != nil {
			t.Fatal(failure)
		}
		var sent struct {
			Model    string
			Stream   bool
			Messages []struct{ Role, Content string }
			XCustom  map[string]int `json:"x_custom"`
		}
		if err := json.Unmarshal(f.host.requests[0].Body, &sent); err != nil {
			t.Fatal(err)
		}
		if sent.Model != "upstream-model" || !sent.Stream || len(sent.Messages) != 1 || sent.Messages[0].Content != "Say hello to Zoë 👋" || sent.XCustom["keep"] != 1 {
			t.Fatalf("upstream body = %s", f.host.requests[0].Body)
		}
		if text := string(output); !strings.Contains(text, "hello") || !strings.Contains(text, `"client-alias"`) || strings.Contains(text, "upstream-model") || !strings.Contains(text, `"total_tokens":3`) {
			t.Fatalf("output = %s", text)
		}
	})
}

func TestOutputModelPrefersPayloadOverRoutedModel(t *testing.T) {
	for name, tc := range map[string]struct{ payload, want string }{
		"payload without model": {`{"messages":[{"role":"user","content":"hi"}]}`, "client-alias"},
		"payload with model":    {`{"model":"payload-alias","messages":[{"role":"user","content":"hi"}]}`, "payload-alias"},
	} {
		t.Run(name, func(t *testing.T) {
			eachMethod(t, func(t *testing.T, stream bool) {
				f := newFixture(t, testConfig, upstream{chunks: []string{completion}})
				request := executorCall()
				request["Payload"] = []byte(tc.payload)
				output, failure := f.execute(stream, request)
				if failure != nil {
					t.Fatal(failure)
				}
				var sent struct{ Model string }
				if err := json.Unmarshal(f.host.requests[0].Body, &sent); err != nil || sent.Model != "upstream-model" {
					t.Fatalf("upstream model = %q, %v", sent.Model, err)
				}
				// One object for execute, one per line for execute_stream.
				for line := range strings.Lines(string(output)) {
					var object struct{ Model string }
					if err := json.Unmarshal([]byte(line), &object); err != nil || object.Model != tc.want {
						t.Errorf("output model = %q, %v, want %q in %s", object.Model, err, tc.want, line)
					}
				}
			})
		})
	}
}

// Cancellation must interrupt an exchange stuck inside the host, for every
// source of cancellation, and must be complete when the RPC returns.
func TestCancellationInterruptsBlockedExchange(t *testing.T) {
	for phase, script := range map[string]upstream{
		"header wait": {blockHeaders: true},
		"body read":   {chunks: []string{completion[:40]}, blockRead: true},
	} {
		for source, tc := range map[string]struct {
			cancel func(*fixture)
			code   string
			status int
		}{
			"client disconnect": {func(f *fixture) { f.host.end() }, "canceled", 499},
			"quiesce":           {func(f *fixture) { f.invoke(nativeabi.MethodPluginQuiesce, struct{}{}, nil) }, "plugin_quiescing", 503},
			"shutdown":          {func(f *fixture) { shutdownPlugin(f.plugin, f.runtime) }, "plugin_quiescing", 503},
		} {
			t.Run(phase+"/"+source, func(t *testing.T) {
				eachMethod(t, func(t *testing.T, stream bool) {
					// Retries enabled: a canceled exchange must not start another.
					f := newFixture(t, testConfig+"retry-mode: retry\n", script)
					returned := make(chan *nativeabi.Error, 1)
					go func() {
						_, failure := f.execute(stream, executorCall())
						returned <- failure
					}()
					select {
					case <-f.host.blocked:
					case <-time.After(5 * time.Second):
						t.Fatal("exchange did not start")
					}
					tc.cancel(f)
					if source != "client disconnect" {
						// Draining ends only after the call's last host callback.
						f.host.assertSettled()
					}
					select {
					case failure := <-returned:
						assertFailure(t, failure, tc.code, tc.status, "request")
					case <-time.After(5 * time.Second):
						t.Fatal("call did not return after cancellation")
					}
					if opened, canceled := f.host.count(methodHostHTTPOperationOpen), f.host.count(methodHostHTTPCancel); opened != 1 || canceled != 1 {
						t.Fatalf("opened %d operations, canceled %d, want 1 and 1", opened, canceled)
					}
				})
			})
		}
	}
}

func TestQuiesceRejectsCallsUntilValidReconfigure(t *testing.T) {
	eachMethod(t, func(t *testing.T, stream bool) {
		f := newFixture(t, testConfig, upstream{chunks: []string{completion}})
		if failure := f.invoke(nativeabi.MethodPluginQuiesce, struct{}{}, nil); failure != nil {
			t.Fatal(failure)
		}
		_, failure := f.execute(stream, executorCall())
		assertFailure(t, failure, "plugin_quiescing", 503, "request")

		assertFailure(t, f.configure(nativeabi.MethodPluginReconfigure, "max-attempts: 0"), "invalid_config", 400, "request")
		_, failure = f.execute(stream, executorCall())
		assertFailure(t, failure, "plugin_quiescing", 503, "request")

		if failure := f.configure(nativeabi.MethodPluginReconfigure, testConfig); failure != nil {
			t.Fatal(failure)
		}
		if _, failure := f.execute(stream, executorCall()); failure != nil {
			t.Fatal(failure)
		}
	})
}

func TestHostCancellationAtEOFIsNotTruncation(t *testing.T) {
	f := newFixture(t, testConfig+"retry-mode: retry\n", upstream{chunks: []string{completion[:40]}, hostEnds: true})
	_, failure := f.execute(false, executorCall())
	assertFailure(t, failure, "canceled", 499, "request")
}

func TestFailingContextCallbackCancelsCall(t *testing.T) {
	f := newFixture(t, testConfig, upstream{blockHeaders: true})
	f.host.doneFails = true
	_, failure := f.execute(false, executorCall())
	assertFailure(t, failure, "canceled", 499, "request")
}

func TestAttemptTimeoutInterruptsHeaderWait(t *testing.T) {
	f := newFixture(t, testConfig+"retry-mode: none\nattempt-timeout-ms: 20\n", upstream{blockHeaders: true})
	_, failure := f.execute(false, executorCall())
	assertFailure(t, failure, "timeout", 504, "request")
}

func TestUpstreamFailuresAreScopedAndSanitized(t *testing.T) {
	leak := []string{`{"error":{"message":"` + testSecret + `"}}`}
	for name, tc := range map[string]struct {
		config    string
		upstreams []upstream
		code      string
		status    int
		scope     string
	}{
		"first 401":           {"retry-mode: none\n", []upstream{{status: 401, chunks: leak}}, "upstream_status", 401, "credential"},
		"401 after a retry":   {"retry-mode: retry\n", []upstream{{status: 500, chunks: leak}, {status: 401, chunks: leak}}, "upstream_status", 401, "request"},
		"exhausted 5xx":       {"retry-mode: retry\nmax-attempts: 2\n", []upstream{{status: 503, chunks: leak}, {status: 503, chunks: leak}}, "upstream_status", 503, "request"},
		"failed read":         {"retry-mode: none\n", []upstream{{chunks: []string{completion[:40]}, readError: testSecret}}, "transport_error", 502, "request"},
		"oversized response":  {"retry-mode: none\nmax-response-bytes: 1024\n", []upstream{{chunks: []string{strings.Repeat("a", 800), strings.Repeat("b", 800), "unread"}}}, "response_too_large", 502, "request"},
		"truncated response":  {"retry-mode: none\n", []upstream{{}}, "truncated_response", 502, "request"},
		"panicking host call": {"retry-mode: none\n", []upstream{{panics: true}}, "plugin_panic", 500, "request"},
	} {
		t.Run(name, func(t *testing.T) {
			eachMethod(t, func(t *testing.T, stream bool) {
				f := newFixture(t, testConfig+tc.config, tc.upstreams...)
				_, failure := f.execute(stream, executorCall())
				assertFailure(t, failure, tc.code, tc.status, tc.scope)
				if sent := len(f.host.requests); sent != len(tc.upstreams) {
					t.Fatalf("sent %d upstream requests, want %d", sent, len(tc.upstreams))
				}
				if name == "oversized response" && f.host.streams["stream-1"].reads != 2 {
					t.Fatalf("read %d chunks, want to stop at the limit", f.host.streams["stream-1"].reads)
				}
				// A leaked call slot would hang here.
				f.plugin.quiesce()
			})
		})
	}
}

func TestRateLimitReportsRetryAfter(t *testing.T) {
	f := newFixture(t, testConfig+"retry-mode: none\n", upstream{status: 429, headers: http.Header{"retry-after": {"2"}}})
	_, failure := f.execute(false, executorCall())
	assertFailure(t, failure, "upstream_status", 429, "credential")
	if !failure.Retryable || failure.RetryAfterMS == nil || *failure.RetryAfterMS != 2000 {
		t.Fatalf("failure = %+v", failure)
	}
}

func TestRefusedCallsStayRequestScoped(t *testing.T) {
	f := newFixture(t, testConfig)
	for _, method := range []string{"executor.count_tokens", "executor.http_request", "auth.login.start"} {
		assertFailure(t, f.invoke(method, struct{}{}, nil), "unsupported_method", 501, "request")
	}
	eachMethod(t, func(t *testing.T, stream bool) {
		request := executorCall()
		request["Format"] = "claude"
		_, failure := f.execute(stream, request)
		assertFailure(t, failure, "unsupported_format", 400, "request")
	})
	if failure := f.configure(nativeabi.MethodPluginReconfigure, "enabled: false"); failure != nil {
		t.Fatal(failure)
	}
	eachMethod(t, func(t *testing.T, stream bool) {
		_, failure := f.execute(stream, executorCall())
		assertFailure(t, failure, "plugin_disabled", 503, "request")
	})
}
