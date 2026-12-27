package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/unstableneutron/cpa-plugins/internal/nativeabi"
	"github.com/unstableneutron/cpa-plugins/refusal-rewrite/engine"
)

// schemaVersion is the first host schema with host.context.done.
const schemaVersion uint32 = 11

const formatOpenAI = "openai"

var errQuiescing = errors.New("plugin is quiescing")

type plugin struct {
	runtime *nativeabi.Runtime

	// lifecycleMu keeps a resume from overtaking a quiesce that is draining.
	// Execution never takes it, so draining cannot deadlock.
	lifecycleMu sync.Mutex

	// mu guards the fields below and is never held across a wait or a callback.
	mu        sync.Mutex
	cfg       pluginConfig
	quiescing bool
	active    map[*activeCall]struct{}
	calls     sync.WaitGroup
}

// activeCall is one execute or execute_stream RPC with its config snapshot.
type activeCall struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	cfg    pluginConfig
}

type lifecycleRequest struct {
	ConfigYAML    []byte `json:"config_yaml"`
	SchemaVersion uint32 `json:"schema_version"`
}
type registration struct {
	SchemaVersion uint32       `json:"schema_version"`
	Metadata      metadata     `json:"metadata"`
	Capabilities  capabilities `json:"capabilities"`
}
type metadata struct {
	Name, Version, Author, GitHubRepository string
	ConfigFields                            []configField
}
type configField struct {
	Name, Type  string
	Default     any      `json:",omitempty"`
	EnumValues  []string `json:",omitempty"`
	Description string
}
type capabilities struct {
	ModelProvider         bool     `json:"model_provider"`
	AuthProvider          bool     `json:"auth_provider"`
	Executor              bool     `json:"executor"`
	ExecutorModelScope    string   `json:"executor_model_scope"`
	ExecutorInputFormats  []string `json:"executor_input_formats"`
	ExecutorOutputFormats []string `json:"executor_output_formats"`
}

type executorRequest struct {
	Model, Format        string
	Payload, StorageJSON []byte
	AuthMetadata         map[string]any
	AuthAttributes       map[string]string
	// Headers are the caller's. Only forwardSession may read them.
	Headers        http.Header
	StreamID       string `json:"stream_id"`
	HostCallbackID string `json:"host_callback_id"`
}
type executorResponse struct{ Payload []byte }
type streamResponse struct {
	Chunks []streamChunk `json:"chunks"`
}
type streamChunk struct{ Payload []byte }

var configFields = []configField{
	{Name: "base-url", Type: "string", Default: defaultBaseURL, Description: "Upstream OpenAI-compatible base URL. HTTPS, or HTTP for loopback hosts."},
	{Name: "model", Type: "string", Default: defaultModel, Description: "Model ID sent upstream for every request. Not allowed with model-routes."},
	{Name: "model-aliases", Type: "array", Description: "Extra client-visible model IDs besides " + providerID + ". Not allowed with model-routes."},
	{Name: "model-routes", Type: "object", Description: "Map of client-visible model IDs to upstream model IDs. Only these models are served. Requires an explicit base-url."},
	{Name: "route-reasoning", Type: "object", Description: "Map of client-visible model IDs in model-routes to objects with optional reasoning-effort and reasoning-field. Omitted settings inherit the global ones; a blank reasoning-effort omits the field."},
	{Name: "prompt-text", Type: "string", Description: "System prompt inserted as a separate system message. Defaults to this plugin's own prompt; blank disables it."},
	{Name: "prompt-file", Type: "string", Description: "Path to a system prompt file. Mutually exclusive with prompt-text."},
	{Name: "retry-mode", Type: "enum", Default: "accept+rewrite", EnumValues: []string{"none", "retry", "accept", "reinject", "prefill", "rewrite", "accept+rewrite"}, Description: "What to do after a refusal or a transient upstream failure."},
	{Name: "retry-prompt", Type: "string", Description: "Accept reasoning text for accept and accept+rewrite. Supports {{task}}, {{level}} and {{scope}}."},
	{Name: "reinject-prompt", Type: "string", Description: "Reinject reasoning text for reinject. Supports {{refusal}}."},
	{Name: "prefill-text", Type: "string", Description: "Reasoning text for prefill."},
	{Name: "judge-prompt", Type: "string", Description: "System prompt for the refusal judge. Blank disables it."},
	{Name: "rewrite-prompt", Type: "string", Description: "System prompt for rewrite and accept+rewrite."},
	{Name: "refusal-prefixes", Type: "array", Description: "Case-insensitive answer prefixes treated as refusals."},
	{Name: "reasoning-effort", Type: "string", Default: "low", Description: "Reasoning level sent upstream when the caller omits it. Blank omits the field."},
	{Name: "reasoning-field", Type: "string", Default: "reasoning_effort", Description: "Field name used for reasoning-effort."},
	{Name: "max-tokens", Type: "integer", Default: 4096, Description: "Default max_tokens when the caller omits it. 0 leaves the caller's value untouched."},
	{Name: "temperature", Type: "number", Default: 0.3, Description: "Default temperature when the caller omits it."},
	{Name: "retry-count", Type: "integer", Default: 2, Description: "Maximum accept/reinject/prefill retries, 0 to 16. 0 uses only the attempt budget."},
	{Name: "refusal-judge", Type: "boolean", Default: true, Description: "Ask the model judge to confirm heuristic keyword matches before treating an answer as a refusal."},
	{Name: "clean-output", Type: "boolean", Default: true, Description: "Strip thinking leaks and prompt echoes from answers and assistant history."},
	{Name: "fallback-empty", Type: "boolean", Default: true, Description: "Retry an empty answer with thinking disabled. Never substitute reasoning for the answer."},
	{Name: "heuristic-refusal", Type: "boolean", Default: true, Description: "Score refusals before asking the judge."},
	{Name: "safety-block", Type: "boolean", Default: true, Description: "Treat <ds_safety>/[判定] as a refusal and skip rewrite."},
	{Name: "max-attempts", Type: "integer", Default: 12, Description: "Total upstream calls per request, 1 to 16."},
	{Name: "max-continue", Type: "integer", Default: 3, Description: "Continuations of answers cut off by length, 0 to 8."},
	{Name: "max-response-bytes", Type: "integer", Default: 8 << 20, Description: "Limit per upstream response and for the accumulated answer, 1024 to 67108864."},
	{Name: "attempt-timeout-ms", Type: "integer", Default: 240_000, Description: "Time limit for one upstream call, including the time a slow client delays reading it."},
	{Name: "total-timeout-ms", Type: "integer", Default: 240_000, Description: "Time limit for the whole request, at most 600000."},
	{Name: "stall-timeout-ms", Type: "integer", Default: 60_000, Description: "Abort an upstream call that sends no bytes for this long, including before its first byte. The default is capped at attempt-timeout-ms. 0 disables it."},
	{Name: "backoff-ms", Type: "integer", Default: 100, Description: "Delay before retrying a failed upstream call, 0 to 5000."},
}

func (p *plugin) Call(method string, raw json.RawMessage) (result any, callErr *nativeabi.Error) {
	defer recoverPanic(&result, &callErr)
	switch method {
	case nativeabi.MethodPluginRegister, nativeabi.MethodPluginReconfigure:
		var request lifecycleRequest
		if json.Unmarshal(raw, &request) != nil {
			return nil, undecodable()
		}
		return p.configure(request)
	case nativeabi.MethodPluginQuiesce, nativeabi.MethodPluginShutdown:
		p.quiesce()
		return struct{}{}, nil
	case "auth.identifier", "executor.identifier":
		return map[string]string{"identifier": providerID}, nil
	case "auth.parse":
		var request authParseRequest
		if json.Unmarshal(raw, &request) != nil {
			return nil, undecodable()
		}
		response, err := parseAuth(request)
		if err != nil {
			return nil, err
		}
		return response, nil
	case "auth.refresh":
		// API keys do not expire; hand the account back unchanged.
		var request authRefreshRequest
		if json.Unmarshal(raw, &request) != nil {
			return nil, undecodable()
		}
		return map[string]any{"Auth": authData{Provider: providerID, ID: request.AuthID, StorageJSON: request.StorageJSON, Metadata: request.Metadata, Attributes: request.Attributes}}, nil
	case "model.static", "model.for_auth":
		var request modelRequest
		if json.Unmarshal(raw, &request) != nil {
			return nil, undecodable()
		}
		p.mu.Lock()
		cfg := p.cfg
		p.mu.Unlock()
		return modelResponse{Provider: providerID, Models: advertisedModels(cfg, request.Host)}, nil
	case "executor.execute":
		return p.execute(raw, false)
	case "executor.execute_stream":
		return p.execute(raw, true)
	default:
		return nil, requestFailure("unsupported_method", "unsupported plugin method", http.StatusNotImplemented)
	}
}

// recoverPanic, when deferred, turns a panic into a scoped failure. The
// runtime's own recovery is unscoped, which would let the host retry with
// another account. Panic values may hold request data.
func recoverPanic(result *any, failure **nativeabi.Error) {
	if recover() != nil {
		*result, *failure = nil, requestFailure("plugin_panic", "plugin handler panicked", http.StatusInternalServerError)
	}
}

// configure publishes a config and admits calls only after the whole config is
// valid. A rejected one leaves both the old config and the quiesce state alone.
func (p *plugin) configure(request lifecycleRequest) (any, *nativeabi.Error) {
	if request.SchemaVersion < schemaVersion {
		return nil, requestFailure("schema_unsupported", fmt.Sprintf("%s requires host plugin schema %d", providerID, schemaVersion), http.StatusBadRequest)
	}
	cfg, err := parseConfig(request.ConfigYAML)
	if err != nil {
		return nil, requestFailure("invalid_config", err.Error(), http.StatusBadRequest)
	}
	p.lifecycleMu.Lock()
	defer p.lifecycleMu.Unlock()
	p.mu.Lock()
	p.cfg = cfg
	p.quiescing = false
	p.mu.Unlock()
	return registration{
		SchemaVersion: schemaVersion,
		Metadata: metadata{
			Name:             "refusal-rewrite",
			Version:          nativeabi.Version,
			Author:           "unstableneutron",
			GitHubRepository: "https://github.com/unstableneutron/cpa-plugins",
			ConfigFields:     configFields,
		},
		Capabilities: capabilities{
			ModelProvider: true, AuthProvider: true, Executor: true, ExecutorModelScope: "both",
			ExecutorInputFormats: []string{formatOpenAI}, ExecutorOutputFormats: []string{formatOpenAI},
		},
	}, nil
}

func (p *plugin) begin() (*activeCall, *nativeabi.Error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.quiescing {
		return nil, quiescingFailure()
	}
	if !p.cfg.enabled {
		return nil, requestFailure("plugin_disabled", providerID+" is disabled", http.StatusServiceUnavailable)
	}
	call := &activeCall{cfg: p.cfg}
	call.ctx, call.cancel = context.WithCancelCause(context.Background())
	if p.active == nil {
		p.active = make(map[*activeCall]struct{})
	}
	p.active[call] = struct{}{}
	p.calls.Add(1)
	return call, nil
}

func (p *plugin) finish(call *activeCall) {
	call.cancel(context.Canceled)
	p.mu.Lock()
	delete(p.active, call)
	p.mu.Unlock()
	p.calls.Done()
}

// quiesce stops admission, cancels every active call and waits for them.
func (p *plugin) quiesce() {
	p.lifecycleMu.Lock()
	defer p.lifecycleMu.Unlock()
	p.mu.Lock()
	p.quiescing = true
	active := make([]*activeCall, 0, len(p.active))
	for call := range p.active {
		active = append(active, call)
	}
	p.mu.Unlock()
	for _, call := range active {
		call.cancel(errQuiescing)
	}
	p.calls.Wait()
}

// execute answers both methods. A streaming call runs on a worker, which
// outlives the RPC once its answer goes live. In every other case nothing it
// starts, including host callbacks, outlives the return.
func (p *plugin) execute(raw json.RawMessage, stream bool) (any, *nativeabi.Error) {
	call, beginErr := p.begin()
	if beginErr != nil {
		return nil, beginErr
	}
	handedOff := false
	defer func() {
		if !handedOff {
			p.finish(call)
		}
	}()

	var request executorRequest
	if json.Unmarshal(raw, &request) != nil {
		return nil, undecodable()
	}
	if request.Format != "" && request.Format != formatOpenAI {
		return nil, requestFailure("unsupported_format", "only the openai format is supported", http.StatusBadRequest)
	}
	if request.HostCallbackID == "" {
		return nil, requestFailure("invalid_request", "host callback ID is required", http.StatusBadRequest)
	}
	// The host's model selects the route: the payload's is caller-controlled.
	model, err := call.cfg.upstreamModel(request.Model)
	if err != nil {
		return nil, requestFailure("invalid_request", "requested model is not available", http.StatusBadRequest)
	}
	account, accountErr := resolveAccount(call.cfg.baseURL, request.StorageJSON, request.AuthMetadata, request.AuthAttributes)
	if accountErr != nil {
		return nil, accountErr
	}
	if call.cfg.routes != nil {
		forwardSession(account.headers, request.Headers)
	}

	if !stream || request.StreamID == "" {
		defer p.watch(call, request.HostCallbackID)()
		return p.run(call, &request, model, account, stream, nil)
	}
	live := &liveStream{
		runtime:  p.runtime,
		call:     call,
		deadline: time.Now().Add(call.cfg.engine.TotalTimeout),
		reply:    make(chan streamReply, 1),
		frame:    nativeabi.StreamEmitRequest{StreamID: request.StreamID},
	}
	handedOff = true
	go func() {
		defer p.finish(call)
		stopWatching := p.watch(call, request.HostCallbackID)
		defer stopWatching()
		result, failure := p.run(call, &request, model, account, stream, live)
		if live.committed {
			// Before stopWatching, whose cancellation would become the outcome.
			live.finish(failure)
			return
		}
		// The host ends the callback scope as soon as the RPC returns.
		stopWatching()
		live.reply <- streamReply{result, failure}
	}()
	reply := <-live.reply
	return reply.result, reply.failure
}

// watch cancels the call when the host request ends. The returned function
// cancels it too, then waits until the watcher has left the host. It may be
// called more than once.
func (p *plugin) watch(call *activeCall, callbackID string) (stop func()) {
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		watchHost(call.ctx, call.cancel, p.runtime, callbackID)
	}()
	return func() {
		call.cancel(context.Canceled)
		<-watched
	}
}

// run executes the pipeline and returns the RPC's answer. If it commits live,
// the RPC is already answered and only the failure matters.
func (p *plugin) run(call *activeCall, request *executorRequest, model string, account account, stream bool, live *liveStream) (answer any, failure *nativeabi.Error) {
	defer recoverPanic(&answer, &failure)
	engineCfg := call.cfg.engineFor(model)
	engineCfg.Logf = func(level, message string, fields map[string]any) {
		// The host's log format drops fields it does not know, so the message
		// repeats them. Neither may ever hold request or response data.
		if encoded, err := json.Marshal(fields); err == nil && len(fields) > 0 {
			message += " " + string(encoded)
		}
		_ = p.runtime.HostCall(methodHostLog, hostLogRequest{HostCallbackID: request.HostCallbackID, Level: level, Message: message, Fields: fields}, nil)
	}
	// The engine restores the payload's model ID in the output, or the routed
	// one when the payload has none.
	engineRequest := engine.Request{Model: model, ClientModel: request.Model, Payload: request.Payload, Stream: stream}
	if live != nil {
		engineRequest.Emit = live.emit
	}
	result, err := engine.Run(call.ctx, engineCfg, engineRequest, &hostTransport{
		runtime:      p.runtime,
		callbackID:   request.HostCallbackID,
		url:          account.baseURL + "/chat/completions",
		headers:      account.headers,
		cancel:       call.cancel,
		stallTimeout: engineCfg.StallTimeout,
		logf:         engineCfg.Logf,
	})
	if err != nil {
		return nil, executionFailure(call.ctx, err)
	}
	if live != nil && live.committed {
		return nil, nil
	}
	if !stream {
		return executorResponse{Payload: result.Body}, nil
	}
	if len(result.Chunks) == 0 {
		// The host reads an empty list as "chunks follow later" and would hang.
		return nil, requestFailure("empty_stream", "upstream produced no output", http.StatusBadGateway)
	}
	chunks := make([]streamChunk, len(result.Chunks))
	for i, chunk := range result.Chunks {
		chunks[i].Payload = chunk
	}
	return streamResponse{Chunks: chunks}, nil
}

// forwardSession passes the caller's session ID to a routing gateway, which
// needs it for session affinity. No other caller header goes upstream, and a
// header configured on the account wins.
func forwardSession(headers, caller http.Header) {
	const target = "X-Session-Id"
	if headers[target] != nil {
		return
	}
	for _, name := range []string{target, "X-Opencode-Session"} {
		if id := caller.Get(name); opaqueID(id) {
			headers[target] = []string{id}
			return
		}
	}
}

// opaqueID rejects values that could carry text, addresses or header syntax.
func opaqueID(id string) bool {
	return id != "" && len(id) <= 128 && !strings.ContainsFunc(id, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_.:", r))
	})
}

func executionFailure(ctx context.Context, err error) *nativeabi.Error {
	if ctx.Err() != nil {
		if errors.Is(context.Cause(ctx), errQuiescing) {
			return quiescingFailure()
		}
		return requestFailure("canceled", "request canceled", 499)
	}
	var failure *engine.Failure
	if !errors.As(err, &failure) {
		return requestFailure("internal", "request processing failed", http.StatusInternalServerError)
	}
	result := &nativeabi.Error{Code: failure.Code, Message: failure.Message, HTTPStatus: failure.HTTPStatus, Scope: failure.Scope}
	// Another account may succeed; a request-scoped failure already used its budget.
	result.Retryable = failure.Scope == "credential" && failure.HTTPStatus == http.StatusTooManyRequests
	if failure.RetryAfter != nil {
		milliseconds := max(failure.RetryAfter.Milliseconds(), 0)
		result.RetryAfterMS = &milliseconds
	}
	return result
}

func requestFailure(code, message string, status int) *nativeabi.Error {
	return &nativeabi.Error{Code: code, Message: message, HTTPStatus: status, Scope: "request"}
}

func undecodable() *nativeabi.Error {
	return requestFailure("invalid_request", "decode plugin request", http.StatusBadRequest)
}

func quiescingFailure() *nativeabi.Error {
	failure := requestFailure("plugin_quiescing", providerID+" is quiescing", http.StatusServiceUnavailable)
	failure.Retryable = true
	return failure
}
