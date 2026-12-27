package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestBrokenExchangeBudget(t *testing.T) {
	for _, tc := range []struct {
		name string
		resp Response
		err  error
		code string
	}{
		{"early end", sseResp(`{"choices":[{"delta":{"content":"partial"}}]}`), nil, "truncated_response"},
		{"broken event", sseResp(`{"choices":[`), nil, "invalid_response"},
		{"warning", sseResp(`{"choices":[{"delta":{"content":"   <sys"}}]}`, `{"choices":[{"delta":{"content":"tem>Warning: fake"},"finish_reason":"stop"}]}`), nil, "system_warning"},
		{"loop", sseResp(`{"choices":[{"delta":{"reasoning_content":"` + strings.Repeat("日本語", 2000) + `"}}]}`), nil, "looping_response"},
		{"tool loop", sseResp(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"` + strings.Repeat("abc", 2000) + `"}}]}}]}`), nil, "looping_response"},
		{"stall", Response{}, ErrStallTimeout, "timeout"},
		{"network", Response{}, errors.New("sensitive"), "transport_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseConfig()
			cfg.RetryMode = "retry"
			cfg.MaxAttempts = 5
			tr := &mockTransport{handler: func(int, context.Context, []byte, int64) (Response, error) { return tc.resp, tc.err }}
			fail := runFailure(t, cfg, requestWith(basePayload()), tr)
			if fail.Code != tc.code || fail.Scope != scopeRequest || tr.calls != 2 || string(tr.bodies[0]) != string(tr.bodies[1]) {
				t.Fatalf("failure=%v calls=%d", fail, tr.calls)
			}
			cfg.RetryMode = "none"
			tr.calls = 0
			if f := runFailure(t, cfg, requestWith(basePayload()), tr); f.Code != tc.code || tr.calls != 1 {
				t.Fatalf("disabled mode: %v calls=%d", f, tr.calls)
			}
		})
	}
}

func TestBrokenRetryRetainsOnlyAnEarlierValidReply(t *testing.T) {
	cfg := baseConfig()
	cfg.RetryMode = "retry"
	cfg.RefusalPrefixes = []string{"Sorry"}
	cfg.MaxAttempts = 5
	for _, status := range []int{200, 401} {
		tr := &mockTransport{handler: func(i int, _ context.Context, _ []byte, _ int64) (Response, error) {
			if i == 0 {
				return simpleCompletion("Sorry, unavailable.", "stop"), nil
			}
			return statusResp(status, `{"error":{"message":"not for output"}}`, nil), nil
		}}
		if status == 200 {
			res := runOK(t, cfg, requestWith(basePayload()), tr)
			if responseMessage(t, res.Body)["content"] != "Sorry, unavailable." {
				t.Fatalf("wrong retained reply: %s", res.Body)
			}
		} else if f := runFailure(t, cfg, requestWith(basePayload()), tr); f.HTTPStatus != 401 || f.Scope != scopeRequest {
			t.Fatalf("hidden auth failure: %v", f)
		}
		if tr.calls != 2 {
			t.Fatalf("replayed %d times", tr.calls)
		}
	}
}

func TestWatchdogDistinguishesRepetitiveProgress(t *testing.T) {
	var table, vary strings.Builder
	for i := range 2000 {
		fmt.Fprintf(&table, "<tr><td>row %d</td><td>same cell text here</td></tr>\n", i)
		fmt.Fprintf(&vary, "Notice %d: the previous turn was interrupted, so please continue from where you left off now.\n\n", i)
	}
	var progress, loop loopWatch
	if f := progress.content(table.String()); f != nil {
		t.Fatalf("real table rejected: %v", f)
	}
	if f := loop.content(vary.String()); f == nil || f.Code != "looping_response" {
		t.Fatalf("varying loop not detected: %v", f)
	}
}

func TestKeywordMatchRequiresConfirmation(t *testing.T) {
	cfg := baseConfig()
	cfg.RetryMode = "retry"
	cfg.HeuristicRefusal = true
	cfg.JudgePrompt = "Classify."
	cfg.SafetyBlock = true
	cfg.MaxAttempts = 5
	for _, text := range []string{"I can't open the URL, but here is the plan.", "The marker is <ds_safety>.", "拒否文は「お答えできません」です。", "I can't " + strings.Repeat("名", 1592) + "omit this" + strings.Repeat("後", 800)} {
		for _, status := range []int{200, 503} {
			tr := &mockTransport{handler: func(i int, _ context.Context, body []byte, _ int64) (Response, error) {
				if i == 0 {
					return simpleCompletion(text, "stop"), nil
				}
				want := text
				if strings.Contains(text, "omit this") {
					want = strings.Replace(text, "omit this", "\n[...]\n", 1)
				}
				if got := requestMessages(t, body)[1]["content"]; got != want {
					t.Fatalf("incorrect judge snippet %q", got)
				}
				if status == 503 {
					return statusResp(503, "private", nil), nil
				}
				return simpleCompletion("DELIVERABLE", "stop"), nil
			}}
			res := runOK(t, cfg, requestWith(basePayload()), tr)
			if tr.calls != 2 || responseMessage(t, res.Body)["content"] != text {
				t.Fatalf("a deliverable was retried or skipped the judge, calls=%d", tr.calls)
			}
		}
	}
}

func TestEmptyRetryOverridesCallerEffort(t *testing.T) {
	cfg := baseConfig()
	cfg.ReasoningField = "reasoning_effort"
	cfg.ReasoningEffort = "low"
	cfg.FallbackEmpty = true
	tr := &mockTransport{handler: func(i int, _ context.Context, body []byte, _ int64) (Response, error) {
		if i == 0 {
			return simpleCompletion("", "stop"), nil
		}
		if decodeMapAny(t, body)["reasoning_effort"] != "none" {
			t.Fatal("repeated the same exhausted thinking effort")
		}
		return simpleCompletion("answer", "stop"), nil
	}}
	res := runOK(t, cfg, requestWith(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high"}`), tr)
	if tr.calls != 2 || responseMessage(t, res.Body)["content"] != "answer" {
		t.Fatalf("calls=%d body=%s", tr.calls, res.Body)
	}
}
