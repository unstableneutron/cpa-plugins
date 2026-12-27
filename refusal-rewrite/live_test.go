package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/unstableneutron/cpa-plugins/internal/nativeabi"
)

// liveText is long and harmless enough for the engine to stream it unfinished.
var liveText = func() string {
	var text strings.Builder
	for i := 1; text.Len() < 1000; i++ {
		fmt.Fprintf(&text, "Step %d folds the dough again and lets it rest. ", i)
	}
	return strings.TrimSpace(text.String())
}()

const (
	finishEvent = `{"id":"cmpl-1","object":"chat.completion.chunk","created":1,"model":"upstream-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
	usageEvent  = `{"id":"cmpl-1","object":"chat.completion.chunk","created":1,"model":"upstream-model","choices":[],"usage":{"prompt_tokens":2,"completion_tokens":300,"total_tokens":302}}`
)

func textEvent(text string) string {
	return `{"id":"cmpl-1","object":"chat.completion.chunk","created":1,"model":"upstream-model","choices":[{"index":0,"delta":{"content":` + strconv.Quote(text) + `},"finish_reason":null}]}`
}

func sse(events ...string) string {
	var body strings.Builder
	for _, event := range events {
		body.WriteString("data: ")
		body.WriteString(event)
		body.WriteString("\n\n")
	}
	return body.String()
}

// liveUpstream streams liveText in its first chunk, then the given chunks.
func liveUpstream(chunks ...string) upstream {
	return upstream{
		headers: http.Header{"content-type": {"text/event-stream; charset=utf-8"}},
		chunks:  append([]string{sse(textEvent(liveText))}, chunks...),
	}
}

// goLive runs execute_stream, which must return before its answer is complete.
func (f *fixture) goLive() {
	f.t.Helper()
	var response streamResponse
	if failure := f.invoke("executor.execute_stream", executorCall(), &response); failure != nil {
		f.t.Fatalf("stream did not go live: %+v", failure)
	}
	if len(response.Chunks) != 0 {
		f.t.Fatalf("stream returned %d inline chunks, want a live answer", len(response.Chunks))
	}
}

type liveAnswer struct {
	content  string
	finishes []string
	tokens   []int
}

// liveOutcome waits for the live answer to end and for its worker to exit.
func (f *fixture) liveOutcome() (liveAnswer, *nativeabi.Error) {
	f.t.Helper()
	select {
	case <-f.host.outputClosed:
	case <-time.After(5 * time.Second):
		f.t.Fatal("live stream was never closed")
	}
	f.plugin.quiesce()
	f.host.assertSettled()
	if sent := len(f.host.requests); sent != 1 {
		f.t.Errorf("sent %d upstream requests, want 1: a live answer cannot be retried", sent)
	}
	var answer liveAnswer
	for _, payload := range f.host.emitted {
		var chunk struct {
			Object, Model string
			Choices       []struct {
				Delta        struct{ Content string }
				FinishReason string `json:"finish_reason"`
			}
			Usage *struct {
				TotalTokens int `json:"total_tokens"`
			}
		}
		if err := json.Unmarshal(payload, &chunk); err != nil || chunk.Object != "chat.completion.chunk" || chunk.Model != "client-alias" {
			f.t.Errorf("emitted %q, %v, want a bare chunk of client-alias", payload, err)
		}
		for _, choice := range chunk.Choices {
			answer.content += choice.Delta.Content
			if choice.FinishReason != "" {
				answer.finishes = append(answer.finishes, choice.FinishReason)
			}
		}
		if chunk.Usage != nil {
			answer.tokens = append(answer.tokens, chunk.Usage.TotalTokens)
		}
	}
	return answer, f.host.outcome
}

func TestLiveStreamStartsBeforeUpstreamEnds(t *testing.T) {
	script := liveUpstream(sse(textEvent(" Then it bakes.")), sse(finishEvent, usageEvent, "[DONE]"))
	script.resume = make(chan struct{})
	f := newFixture(t, testConfig, script)
	f.goLive()
	close(script.resume)
	answer, failure := f.liveOutcome()
	if failure != nil {
		t.Fatalf("live stream failed: %+v", failure)
	}
	if want := liveText + " Then it bakes."; answer.content != want {
		t.Errorf("content = %q, want %q", answer.content, want)
	}
	if !slices.Equal(answer.finishes, []string{"stop"}) || !slices.Equal(answer.tokens, []int{302}) {
		t.Errorf("finish reasons = %q, total tokens = %v, want one stop and one 302", answer.finishes, answer.tokens)
	}
}

func TestStreamWithoutHostOutputStaysInline(t *testing.T) {
	f := newFixture(t, testConfig, liveUpstream(sse(finishEvent, usageEvent, "[DONE]")))
	request := executorCall()
	delete(request, "stream_id")
	output, failure := f.execute(true, request)
	if failure != nil {
		t.Fatal(failure)
	}
	if text := string(output); !strings.Contains(text, "Step 1 folds") || !strings.Contains(text, `"total_tokens":302`) {
		t.Fatalf("output = %s", text)
	}
}

func TestLiveFailureEndsStreamWithError(t *testing.T) {
	more := sse(textEvent(" Then it bakes."))
	failedRead, silent := liveUpstream(more), liveUpstream(more)
	failedRead.readError = testSecret
	silent.blockRead = true
	for name, tc := range map[string]struct {
		script upstream
		onEmit func(n int)
		code   string
		status int
	}{
		"failed read":        {script: failedRead, code: "transport_error", status: 502},
		"truncated response": {script: liveUpstream(more), code: "truncated_response", status: 502},
		"stall":              {script: silent, code: "timeout", status: 504},
		"panic": {script: liveUpstream(more), code: "plugin_panic", status: 500, onEmit: func(n int) {
			if n == 2 {
				panic(testSecret)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, testConfig+"retry-mode: retry\nmax-attempts: 3\nstall-timeout-ms: 100\n", tc.script)
			f.host.onEmit = tc.onEmit
			f.goLive()
			answer, failure := f.liveOutcome()
			assertFailure(t, failure, tc.code, tc.status, "request")
			if len(answer.finishes) != 0 {
				t.Errorf("failed stream reports finish reasons %q", answer.finishes)
			}
		})
	}
}

// A live call must end promptly wherever it is stuck, even in an emit that the
// client never makes room for.
func TestLiveStreamCanAlwaysBeEnded(t *testing.T) {
	for _, slowClient := range []bool{false, true} {
		for name, tc := range map[string]struct {
			config string
			end    func(*fixture)
			code   string
			status int
		}{
			"client disconnect": {"", func(f *fixture) { f.host.end() }, "canceled", 499},
			"quiesce":           {"", func(f *fixture) { f.plugin.quiesce() }, "plugin_quiescing", 503},
			"total timeout":     {"attempt-timeout-ms: 300\ntotal-timeout-ms: 300\nstall-timeout-ms: 0\n", func(*fixture) {}, "timeout", 504},
		} {
			t.Run(fmt.Sprintf("%s/slow client %t", name, slowClient), func(t *testing.T) {
				script := liveUpstream()
				script.blockRead = !slowClient
				f := newFixture(t, testConfig+"retry-mode: retry\n"+tc.config, script)
				if slowClient {
					f.host.onEmit = func(n int) {
						if n != 2 {
							return
						}
						f.host.blocked <- struct{}{}
						select {
						case <-f.host.ended:
						case <-f.host.outputClosed:
						case <-time.After(5 * time.Second):
							t.Error("blocked emit was never released")
						}
					}
				}
				f.goLive()
				select {
				case <-f.host.blocked:
				case <-time.After(5 * time.Second):
					t.Fatal("live call did not get stuck")
				}
				tc.end(f)
				_, failure := f.liveOutcome()
				assertFailure(t, failure, tc.code, tc.status, "request")
				if canceled := f.host.count(methodHostHTTPCancel); !slowClient && canceled != 1 {
					t.Errorf("canceled the upstream call %d times, want 1", canceled)
				}
			})
		}
	}
}

func TestSlowClientIsNotAnUpstreamStall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, testConfig+"stall-timeout-ms: 50\n", liveUpstream(sse(finishEvent, usageEvent, "[DONE]")))
		f.host.onEmit = func(n int) {
			if n == 2 {
				time.Sleep(200 * time.Millisecond)
			}
		}
		f.goLive()
		if answer, failure := f.liveOutcome(); failure != nil || answer.content != liveText {
			t.Fatalf("live stream = %q, %+v", answer.content, failure)
		}
	})
}

func TestStallTimeoutCoversHeadersAndFirstByte(t *testing.T) {
	for name, script := range map[string]upstream{
		"headers":    {blockHeaders: true},
		"first byte": {blockRead: true},
	} {
		t.Run(name, func(t *testing.T) {
			eachMethod(t, func(t *testing.T, stream bool) {
				f := newFixture(t, testConfig+"retry-mode: none\nstall-timeout-ms: 20\n", script)
				_, failure := f.execute(stream, executorCall())
				assertFailure(t, failure, "timeout", 504, "request")
				if canceled := f.host.count(methodHostHTTPCancel); canceled != 1 {
					t.Fatalf("canceled the upstream call %d times, want 1", canceled)
				}
			})
		})
	}
}

func TestStallTimeoutRestartsWithEveryChunk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		script := upstream{delay: 40 * time.Millisecond}
		for part := range slices.Chunk([]byte(completion), len(completion)/8) {
			script.chunks = append(script.chunks, string(part))
		}
		// The chunks take longer than the timeout together, but not one by one.
		f := newFixture(t, testConfig+"retry-mode: none\nstall-timeout-ms: 250\n", script)
		if _, failure := f.execute(false, executorCall()); failure != nil {
			t.Fatalf("steady stream failed: %+v", failure)
		}
	})
}

func TestTimingLogHoldsOnlyDurations(t *testing.T) {
	f := newFixture(t, testConfig, upstream{chunks: []string{completion}, delay: 20 * time.Millisecond})
	if _, failure := f.execute(false, executorCall()); failure != nil {
		t.Fatal(failure)
	}
	entries := 0
	for _, entry := range f.host.logs {
		message, _ := entry["message"].(string)
		rendered, ok := strings.CutPrefix(message, "upstream call timing ")
		if !ok {
			continue
		}
		entries++
		// The host prints only the message, so the numbers must be in it.
		var fields map[string]any
		if err := json.Unmarshal([]byte(rendered), &fields); err != nil {
			t.Fatalf("message = %q: %v", message, err)
		}
		if keys := slices.Sorted(maps.Keys(fields)); !slices.Equal(keys, []string{"attempt", "first_byte_ms", "headers_ms", "roundtrip_ms"}) {
			t.Fatalf("timing fields = %q", keys)
		}
		number := func(key string) float64 {
			value, ok := fields[key].(float64)
			if !ok {
				t.Errorf("%s = %v, want a number", key, fields[key])
			}
			return value
		}
		headers, first, total := number("headers_ms"), number("first_byte_ms"), number("roundtrip_ms")
		if number("attempt") != 1 || headers > first || first < 20 || first > total {
			t.Errorf("timing = %v, want headers <= first byte <= round trip and a first byte after 20 ms", fields)
		}
		if entry["host_callback_id"] != "callback" {
			t.Errorf("timing log is not tied to the request: %v", entry)
		}
	}
	if entries != 1 {
		t.Errorf("logged %d timings for one upstream call", entries)
	}
	logs := string(encode(t, f.host.logs))
	for _, private := range []string{testKey, "Zoë", "hello", "upstream.example"} {
		if strings.Contains(logs, private) {
			t.Errorf("logs contain %q: %s", private, logs)
		}
	}
}

func TestOnlySessionIDReachesGateway(t *testing.T) {
	const id = "ses_01JH-a.b:c"
	for name, tc := range map[string]struct {
		direct     bool
		caller     http.Header
		configured string
		want       string
	}{
		"session ID":               {caller: http.Header{"X-Session-Id": {id}}, want: id},
		"OpenCode session":         {caller: http.Header{"X-Opencode-Session": {id}}, want: id},
		"session ID first":         {caller: http.Header{"X-Session-Id": {id}, "X-Opencode-Session": {"other"}}, want: id},
		"unusable session ID":      {caller: http.Header{"X-Session-Id": {"two words"}, "X-Opencode-Session": {id}}, want: id},
		"address":                  {caller: http.Header{"X-Session-Id": {"zoe@example.com"}}},
		"line break":               {caller: http.Header{"X-Session-Id": {"a\r\nX-Admin: 1"}}},
		"too long":                 {caller: http.Header{"X-Session-Id": {strings.Repeat("a", 129)}}},
		"configured header":        {caller: http.Header{"X-Session-Id": {id}}, configured: "fixed", want: "fixed"},
		"no session":               {},
		"provider without gateway": {direct: true, caller: http.Header{"X-Session-Id": {id}}},
	} {
		t.Run(name, func(t *testing.T) {
			config, request := routesConfig, routedCall("team/general", "team/general")
			if tc.direct {
				config, request = testConfig, executorCall()
			}
			headers := http.Header{"Authorization": {testSecret}, "Cookie": {testSecret}, "X-Forwarded-For": {"192.0.2.1"}}
			maps.Copy(headers, tc.caller)
			request["Headers"] = headers
			attributes := map[string]string{"api_key": testKey}
			if tc.configured != "" {
				attributes["header:X-Session-Id"] = tc.configured
			}
			request["AuthAttributes"] = attributes
			f := newFixture(t, config, upstream{chunks: []string{completion}})
			if _, failure := f.execute(false, request); failure != nil {
				t.Fatal(failure)
			}
			sent := f.host.requests[0].Headers
			if got := sent.Get("X-Session-Id"); got != tc.want {
				t.Errorf("X-Session-Id = %q, want %q", got, tc.want)
			}
			if sent.Get("Authorization") != "Bearer "+testKey || sent.Get("Cookie") != "" || sent.Get("X-Forwarded-For") != "" || sent.Get("X-Opencode-Session") != "" {
				t.Errorf("caller headers reached upstream: %v", slices.Sorted(maps.Keys(sent)))
			}
		})
	}
}
