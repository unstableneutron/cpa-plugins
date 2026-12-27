package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/unstableneutron/cpa-plugins/internal/nativeabi"
	"github.com/unstableneutron/cpa-plugins/refusal-rewrite/engine"
)

const (
	methodHostHTTPOperationOpen = "host.http.operation_open"
	methodHostHTTPCancel        = "host.http.cancel"
	methodHostContextDone       = "host.context.done"
	methodHostLog               = "host.log"

	// hostPollInterval bounds how long a disconnect goes unnoticed between
	// upstream calls. During one, the host itself ends the blocked callback.
	hostPollInterval = 100 * time.Millisecond
)

type hostCallbackRequest struct {
	HostCallbackID string `json:"host_callback_id"`
	OperationID    string `json:"operation_id,omitempty"`
}
type hostOperation struct {
	OperationID string `json:"operation_id"`
}
type hostContextState struct {
	Done bool `json:"done"`
}
type hostHTTPRequest struct {
	HostCallbackID string      `json:"host_callback_id"`
	OperationID    string      `json:"operation_id"`
	Method         string      `json:"method"`
	URL            string      `json:"url"`
	Headers        http.Header `json:"headers"`
	Body           []byte      `json:"body"`
}
type hostHTTPResponse struct {
	StatusCode int         `json:"status_code"`
	Headers    http.Header `json:"headers"`
	StreamID   string      `json:"stream_id"`
}
type hostStreamRequest struct {
	StreamID string `json:"stream_id"`
}
type hostStreamChunk struct {
	Payload []byte `json:"payload"`
	Error   string `json:"error"`
	Done    bool   `json:"done"`
}
type hostLogRequest struct {
	HostCallbackID string         `json:"host_callback_id"`
	Level          string         `json:"level"`
	Message        string         `json:"message"`
	Fields         map[string]any `json:"fields"`
}

// hostTransport performs engine exchanges through the host's HTTP operations,
// one at a time.
type hostTransport struct {
	runtime    *nativeabi.Runtime
	callbackID string
	url        string
	headers    http.Header
	// cancel ends the whole plugin call, not just one exchange.
	cancel       context.CancelCauseFunc
	stallTimeout time.Duration
	logf         func(level, message string, fields map[string]any)
	attempts     int
}

func (t *hostTransport) RoundTrip(ctx context.Context, body []byte, maxBytes int64, onChunk func([]byte) error) (engine.Response, error) {
	t.attempts++
	// Only counts and durations: the fields must never carry request data.
	timing := map[string]any{"attempt": t.attempts}
	start := time.Now()
	response, err := t.exchange(ctx, body, maxBytes, onChunk, start, timing)
	timing["roundtrip_ms"] = time.Since(start).Milliseconds()
	t.logf("info", "upstream call timing", timing)
	// The host can report a canceled read as a clean EOF, so ask before the
	// engine mistakes it for a truncated response or retries.
	if ctx.Err() == nil && hostEnded(t.runtime, t.callbackID) {
		t.cancel(context.Canceled)
	}
	if errCtx := ctx.Err(); errCtx != nil {
		return engine.Response{}, errCtx
	}
	return response, err
}

// exchange leaves no host stream open and no cancellation callback running. It
// adds the milestones it reaches to timing.
func (t *hostTransport) exchange(ctx context.Context, body []byte, maxBytes int64, onChunk func([]byte) error, start time.Time, timing map[string]any) (engine.Response, error) {
	if err := ctx.Err(); err != nil {
		return engine.Response{}, err
	}
	var operation hostOperation
	if err := t.runtime.HostCall(methodHostHTTPOperationOpen, hostCallbackRequest{HostCallbackID: t.callbackID}, &operation); err != nil {
		return engine.Response{}, err
	}
	if operation.OperationID == "" {
		return engine.Response{}, errors.New("host returned no HTTP operation")
	}
	cancelOperation := func() {
		// Runs on its own goroutine, where a panic would end the host process.
		defer func() { _ = recover() }()
		_ = t.runtime.HostCall(methodHostHTTPCancel, hostCallbackRequest{HostCallbackID: t.callbackID, OperationID: operation.OperationID}, nil)
	}
	// Register before do_stream: it blocks until upstream headers arrive.
	canceled := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(canceled)
		cancelOperation()
	})
	defer func() {
		if !stop() {
			<-canceled
		}
	}()
	stall := stallTimer{timeout: t.stallTimeout, cancel: cancelOperation, fired: make(chan struct{})}
	defer stall.disarm()

	var head hostHTTPResponse
	stall.arm()
	err := t.runtime.HostCall(nativeabi.MethodHostHTTPDoStream, hostHTTPRequest{
		HostCallbackID: t.callbackID,
		OperationID:    operation.OperationID,
		Method:         http.MethodPost,
		URL:            t.url,
		Headers:        t.headers,
		Body:           body,
	}, &head)
	stalled := stall.disarm()
	// Pointers, so that reads neither box a request nor allocate a chunk.
	stream, chunk := &hostStreamRequest{StreamID: head.StreamID}, &hostStreamChunk{}
	if head.StreamID != "" {
		// Closing also aborts an upstream response that was not read to its end.
		defer func() { _ = t.runtime.HostCall(nativeabi.MethodHostHTTPStreamClose, stream, nil) }()
	}
	switch {
	case stalled:
		return engine.Response{}, engine.ErrStallTimeout
	case err != nil:
		return engine.Response{}, err
	case head.StreamID == "":
		return engine.Response{}, errors.New("host returned no HTTP stream")
	}
	timing["headers_ms"] = time.Since(start).Milliseconds()

	response := engine.Response{Status: head.StatusCode, Header: responseHeaders(head.Headers)}
	if head.StatusCode < 200 || head.StatusCode >= 300 {
		// Error bodies may echo prompts or credentials; nothing uses them.
		return response, nil
	}
	// onChunk already consumes event streams. Other bodies are parsed whole.
	keepBody := onChunk == nil || !strings.Contains(strings.ToLower(response.Header.Get("Content-Type")), "text/event-stream")
	var received int64
	for {
		*chunk = hostStreamChunk{} // the host omits empty fields
		stall.arm()
		err := t.runtime.HostCall(nativeabi.MethodHostHTTPStreamRead, stream, chunk)
		stalled := stall.disarm()
		// A canceled read can look like a clean EOF, so rule that out first.
		if errCtx := ctx.Err(); errCtx != nil {
			return engine.Response{}, errCtx
		}
		if stalled {
			return engine.Response{}, engine.ErrStallTimeout
		}
		if err != nil {
			return engine.Response{}, err
		}
		if len(chunk.Payload) > 0 {
			if received == 0 {
				timing["first_byte_ms"] = time.Since(start).Milliseconds()
			}
			received += int64(len(chunk.Payload))
			if received > maxBytes {
				return engine.Response{}, engine.ErrResponseTooLarge
			}
			if keepBody {
				response.Body = append(response.Body, chunk.Payload...)
			}
			if onChunk != nil {
				if err := onChunk(chunk.Payload); err != nil {
					return engine.Response{}, err
				}
			}
		}
		if chunk.Error != "" {
			return engine.Response{}, errors.New("upstream response read failed")
		}
		if chunk.Done {
			return response, nil
		}
	}
}

// stallTimer cancels an exchange when a single host call waits too long for
// upstream bytes. One timer serves the whole exchange, and it runs only from
// arm to disarm, so a slow consumer never counts as a silent upstream.
type stallTimer struct {
	timeout time.Duration // 0 disables the timer
	cancel  func()
	fired   chan struct{} // closed once cancel has returned
	timer   *time.Timer
	armed   bool
}

func (s *stallTimer) arm() {
	if s.timeout <= 0 {
		return
	}
	s.armed = true
	if s.timer != nil {
		s.timer.Reset(s.timeout)
		return
	}
	s.timer = time.AfterFunc(s.timeout, func() {
		defer close(s.fired)
		s.cancel()
	})
}

// disarm reports whether the timer fired, in which case cancel has returned
// and the timer must not be armed again.
func (s *stallTimer) disarm() bool {
	if !s.armed {
		return false
	}
	s.armed = false
	if s.timer.Stop() {
		return false
	}
	<-s.fired
	return true
}

// responseHeaders keeps only the headers the engine interprets.
func responseHeaders(headers http.Header) http.Header {
	kept := make(http.Header, 2)
	for name, values := range headers {
		if name = http.CanonicalHeaderKey(name); name == "Content-Type" || name == "Retry-After" {
			kept[name] = values
		}
	}
	return kept
}

// hostEnded reports whether the host request is over or its callbacks fail.
func hostEnded(runtime *nativeabi.Runtime, callbackID string) bool {
	var state hostContextState
	return runtime.HostCall(methodHostContextDone, hostCallbackRequest{HostCallbackID: callbackID}, &state) != nil || state.Done
}

// watchHost cancels the call when the client disconnects or callbacks fail. It
// polls because host.context.wait cannot be interrupted: joining one would
// delay every finished call. It returns at once when ctx ends.
func watchHost(ctx context.Context, cancel context.CancelCauseFunc, runtime *nativeabi.Runtime, callbackID string) {
	defer func() {
		if recover() != nil {
			cancel(context.Canceled)
		}
	}()
	ticker := time.NewTicker(hostPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if hostEnded(runtime, callbackID) {
				cancel(context.Canceled)
				return
			}
		}
	}
}

// streamReply is the answer to an execute_stream RPC.
type streamReply struct {
	result  any
	failure *nativeabi.Error
}

// liveStream lets a worker answer one execute_stream RPC. The first emit
// answers it with an empty stream, which makes the host read the output stream
// instead. From then on only close can report the outcome.
type liveStream struct {
	runtime *nativeabi.Runtime
	call    *activeCall
	// deadline frees an emit blocked on a slow client, which the engine's own
	// total timeout cannot interrupt.
	deadline time.Time
	// reply has one slot, so the worker's single answer never blocks.
	reply chan streamReply

	frame     nativeabi.StreamEmitRequest
	committed bool
	release   func()
	closeOnce sync.Once
}

// emit passes one chunk to the client. It blocks while the host's output
// queue is full, which in turn pauses reading from upstream.
func (s *liveStream) emit(chunk []byte) error {
	if !s.committed {
		s.commit()
	}
	s.frame.Payload = chunk
	if s.runtime.HostCall(nativeabi.MethodHostStreamEmit, &s.frame, nil) != nil {
		// The client left or the stream was closed. Ending the call keeps the
		// engine from treating this as an upstream failure.
		s.call.cancel(context.Canceled)
		return context.Canceled
	}
	return nil
}

// commit answers the RPC before anything is emitted: the host drains the
// output stream only after the RPC returns.
func (s *liveStream) commit() {
	s.committed = true
	ctx := s.call.ctx
	stopCancel := context.AfterFunc(ctx, func() { s.close(executionFailure(ctx, ctx.Err())) })
	expiry := time.AfterFunc(time.Until(s.deadline), func() {
		s.close(requestFailure("timeout", "total request timeout exceeded", http.StatusGatewayTimeout))
	})
	s.release = func() {
		stopCancel()
		expiry.Stop()
	}
	s.reply <- streamReply{result: streamResponse{}}
}

// finish reports the outcome of a committed stream. No callback of the stream
// runs or starts after it returns.
func (s *liveStream) finish(failure *nativeabi.Error) {
	s.release()
	s.close(failure)
}

// close ends the output stream once, successfully if failure is nil. The first
// outcome wins, and later callers wait until it is delivered.
func (s *liveStream) close(failure *nativeabi.Error) {
	s.closeOnce.Do(func() {
		// May run on a timer goroutine, where a panic would end the host process.
		defer func() { _ = recover() }()
		request := nativeabi.StreamCloseRequest{StreamID: s.frame.StreamID, Failure: failure}
		if failure != nil {
			request.Error = failure.Message
		}
		_ = s.runtime.HostCall(nativeabi.MethodHostStreamClose, request, nil)
	})
}
