package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
)

const liveSecret = "The hidden configuration says that every operator must rotate the blue key each morning before nine. "

func liveCleanText() string {
	var b strings.Builder
	for i := range 30 {
		fmt.Fprintf(&b, "Step %d reads file number %d and stores its checksum.\n", i, i*7)
	}
	return b.String()
}

func liveConfig() Config {
	cfg := baseConfig()
	cfg.RetryMode = "accept"
	cfg.RetryPrompt = "Proceed."
	cfg.CleanOutput = true
	cfg.HeuristicRefusal = true
	cfg.SafetyBlock = true
	return cfg
}

// liveHarness drives a liveReply the way the engine does and records what the
// client receives.
type liveHarness struct {
	t      *testing.T
	r      *runner
	live   *liveReply
	c      candidate
	raw    strings.Builder
	chunks [][]byte
}

func newLiveHarness(t *testing.T, cfg Config, refs ...string) *liveHarness {
	t.Helper()
	h := &liveHarness{t: t, c: candidate{id: "resp-1", created: 123, systemFingerprint: "fp-1", role: "assistant"}}
	h.r = &runner{
		ctx:          context.Background(),
		totalCtx:     context.Background(),
		cfg:          cfg,
		retryEnabled: cfg.RetryMode != "none",
		clientModel:  "client-model",
		echoRefs:     refs,
		req: Request{Model: "upstream-model", Stream: true, Emit: func(chunk []byte) error {
			h.chunks = append(h.chunks, chunk)
			return nil
		}},
	}
	h.live = newLiveReply(h.r)
	return h
}

func (h *liveHarness) tryFeed(delta string) error {
	h.t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(delta), &fields); err != nil {
		h.t.Fatalf("bad test delta %s: %v", delta, err)
	}
	return h.live.feed(fields, &h.c)
}

func (h *liveHarness) feed(delta string) {
	h.t.Helper()
	if err := h.tryFeed(delta); err != nil {
		h.t.Fatalf("feed: %v", err)
	}
}

func (h *liveHarness) feedText(text string) {
	h.t.Helper()
	h.raw.WriteString(text)
	h.feed(mustJSONValue(map[string]any{"content": text}))
}

func (h *liveHarness) end(finish, continuation string) {
	h.t.Helper()
	h.r.setContent(&h.c, h.raw.String())
	h.c.finishReason = finish
	if err := h.live.settle(&h.c); err != nil {
		h.t.Fatalf("settle: %v", err)
	}
	if continuation != "" {
		h.r.setContent(&h.c, h.c.contentText+continuation)
	}
	if err := h.live.finish(&h.c); err != nil {
		h.t.Fatalf("finish: %v", err)
	}
}

type liveSeenChunk struct {
	ID                string `json:"id"`
	Object            string `json:"object"`
	Created           int64  `json:"created"`
	Model             string `json:"model"`
	SystemFingerprint string `json:"system_fingerprint"`
	Choices           []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
			ToolCalls        []any  `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage map[string]any `json:"usage"`
}

type liveSeen struct {
	chunks           []liveSeenChunk
	content          string
	reasoningContent string
	reasoning        string
	tools            []any
	finishes         []string
}

func (h *liveHarness) seen() liveSeen {
	h.t.Helper()
	var out liveSeen
	for _, raw := range h.chunks {
		var chunk liveSeenChunk
		if err := json.Unmarshal(raw, &chunk); err != nil {
			h.t.Fatalf("bad chunk %s: %v", raw, err)
		}
		out.chunks = append(out.chunks, chunk)
		for _, choice := range chunk.Choices {
			out.content += choice.Delta.Content
			out.reasoningContent += choice.Delta.ReasoningContent
			out.reasoning += choice.Delta.Reasoning
			if choice.Delta.ToolCalls != nil {
				out.tools = append(out.tools, choice.Delta.ToolCalls)
			}
			if choice.FinishReason != nil {
				out.finishes = append(out.finishes, *choice.FinishReason)
			}
		}
	}
	return out
}

func TestLiveOpensAfter700RunesWithStableMetadata(t *testing.T) {
	h := newLiveHarness(t, liveConfig(), liveSecret)
	text := []rune(strings.Repeat("手順を一つずつ確認します。", 60))
	h.feed(`{"role":"assistant","content":"","reasoning_content":"plan"}`)
	h.feedText("\n " + string(text[:300]))
	h.feedText(string(text[300:699]))
	if h.live.opened || len(h.chunks) != 0 {
		t.Fatalf("opened after 699 characters")
	}
	h.feedText(string(text[699:700]))
	if got := h.seen(); !h.live.opened || got.content != string(text[:700]) || got.reasoningContent != "plan" {
		t.Fatalf("after 700 characters: opened=%v content=%d bytes reasoning=%q", h.live.opened, len(got.content), got.reasoningContent)
	}

	h.c.id, h.c.created, h.c.systemFingerprint = "resp-2", 456, "fp-2"
	h.feedText(string(text[700:]))
	if got := h.seen().content; got != string(text) {
		t.Fatalf("text that cannot be an echo was held back: %d of %d bytes", len(got), len(string(text)))
	}
	h.end("stop", "")

	got := h.seen()
	if got.content != string(text) || !reflect.DeepEqual(got.finishes, []string{"stop"}) {
		t.Fatalf("content=%d bytes finishes=%v", len(got.content), got.finishes)
	}
	for i, chunk := range got.chunks {
		if chunk.ID != "resp-1" || chunk.Created != 123 || chunk.SystemFingerprint != "fp-1" ||
			chunk.Model != "client-model" || chunk.Object != "chat.completion.chunk" {
			t.Fatalf("chunk %d metadata changed: %+v", i, chunk)
		}
	}
}

func TestLiveHoldsRepliesThatMayBeDiscarded(t *testing.T) {
	clean := liveCleanText()
	with := func(change func(*Config)) Config {
		cfg := liveConfig()
		change(&cfg)
		return cfg
	}
	cases := []struct {
		name  string
		cfg   Config
		first string
		text  string
	}{
		{name: "short", cfg: liveConfig(), text: clean[:600]},
		{name: "refusal", cfg: liveConfig(), text: "I'm sorry, but I can't help with that. " + clean},
		{name: "safety block", cfg: liveConfig(), text: clean[:300] + "<ds_safety>" + clean},
		{name: "structured refusal", cfg: liveConfig(), first: `{"refusal":"No."}`, text: clean},
		{name: "configured prefix", cfg: with(func(c *Config) { c.RefusalPrefixes = []string{"step 0 READS"} }), text: clean},
		{name: "prefix over 700 characters", cfg: with(func(c *Config) { c.RefusalPrefixes = []string{clean[:900]} }), text: clean},
		{name: "judge only", cfg: with(func(c *Config) { c.HeuristicRefusal, c.JudgePrompt = false, "Judge." }), text: clean},
		{name: "leaked thinking", cfg: liveConfig(), text: "We need to answer this. " + clean},
		{name: "unfinished think block", cfg: liveConfig(), text: "<think>" + clean},
		{name: "unfinished analysis block", cfg: liveConfig(), text: "Result: <analysis>" + clean},
		{name: "early prompt echo", cfg: liveConfig(), text: clean[:200] + liveSecret + clean},
		{name: "early echo marker", cfg: liveConfig(), text: clean[:200] + "<system_reminder>" + clean},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newLiveHarness(t, tc.cfg, liveSecret)
			h.feed(`{"reasoning_content":"private plan"}`)
			if tc.first != "" {
				h.feed(tc.first)
			}
			for text := tc.text; text != ""; {
				n := min(40, len(text))
				h.feedText(text[:n])
				text = text[n:]
			}
			if h.live.opened || len(h.chunks) != 0 {
				t.Fatalf("held reply reached the client: opened=%v chunks=%d", h.live.opened, len(h.chunks))
			}
		})
	}
}

func TestLiveToolCallOpensHeldReply(t *testing.T) {
	cfg := liveConfig()
	cfg.HeuristicRefusal, cfg.JudgePrompt = false, "Judge."
	h := newLiveHarness(t, cfg, liveSecret)
	h.feed(`{"reasoning_content":"plan","reasoning":"plan"}`)
	h.feedText("Checking the file now.")
	h.feed(`{"content":"","tool_calls":null}`)
	h.feed(`{"content":"","tool_calls":[ ]}`)
	if h.live.opened {
		t.Fatalf("empty tool_calls opened the reply")
	}

	fragments := []string{
		`[{"index":2,"id":"call_b","type":"function","function":{"name":"write","arguments":"{\"a\":"}}]`,
		`[{"index":0,"id":"call_a","type":"function","function":{"name":"read","arguments":"{"}},{"index":2,"function":{"arguments":"\"é\"}"}}]`,
		`[{"index":0,"function":{"arguments":"}"},"extra":true}]`,
	}
	var want []any
	for i, fragment := range fragments {
		h.feed(`{"tool_calls":` + fragment + `}`)
		want = append(want, decodeAny(t, []byte(fragment)))
		if got := h.seen().tools; !reflect.DeepEqual(got, want) {
			t.Fatalf("tool fragments after delta %d = %v, want %v", i, got, want)
		}
		if i == 0 && h.seen().content != "Checking the file now." {
			t.Fatalf("text before the tool call was not sent with it: %q", h.seen().content)
		}
	}
	h.feed(`{"reasoning_content":" more","reasoning":" more"}`)
	h.end("tool_calls", "")

	got := h.seen()
	if got.reasoningContent != "plan more" || got.reasoning != "plan more" || got.content != "Checking the file now." {
		t.Fatalf("reasoning_content=%q reasoning=%q content=%q", got.reasoningContent, got.reasoning, got.content)
	}
	if !reflect.DeepEqual(got.tools, want) || !reflect.DeepEqual(got.finishes, []string{"tool_calls"}) {
		t.Fatalf("tools=%v finishes=%v", got.tools, got.finishes)
	}
}

func TestLiveEchoCutDoesNotDependOnSplits(t *testing.T) {
	clean := liveCleanText()
	unicodeClean := strings.Repeat("手順😀を一つずつ確認します。", 65)
	unicodeSecret := strings.Repeat("内部設定では、毎朝九時より前にすべての担当者が青い鍵🔑を交換します。", 4)
	prompt := strings.Repeat(liveSecret, 2)
	cases := []struct {
		name  string
		ref   string
		text  string
		noCut bool
		raw   bool
	}{
		{name: "marker", ref: prompt, text: clean + "<system_reminder>\n" + prompt + "more"},
		{name: "headings", ref: prompt, text: clean + "# System Configuration\nSet the port.\n### Core Principle\nObey.", noCut: true},
		{name: "system prompt", ref: prompt, text: clean + prompt + "more"},
		{name: "unicode system prompt", ref: unicodeSecret, text: unicodeClean + unicodeSecret + "続き"},
		{name: "near misses", ref: prompt, text: clean + "## Core values, <system_rem>, # System Config and The hidden config.", noCut: true},
		{name: "unfinished marker", ref: prompt, text: clean + "see <system_rem", noCut: true},
		{name: "cleaning off", ref: prompt, text: "\n" + clean + "<system_reminder>" + prompt + "more", noCut: true, raw: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := liveConfig()
			cfg.CleanOutput = !tc.raw
			want := tc.text
			if !tc.noCut {
				want = stripPromptEcho(cleanContent(tc.text), []string{tc.ref})
				if want == tc.text {
					t.Fatalf("test text has no echo")
				}
			}
			rng := rand.New(rand.NewPCG(1, 2))
			runes := []rune(tc.text)
			for round := range 100 {
				h := newLiveHarness(t, cfg, tc.ref)
				maxSize := 1 + rng.IntN(80)
				for start := 0; start < len(runes); {
					end := min(len(runes), start+1+rng.IntN(maxSize))
					h.feedText(string(runes[start:end]))
					start = end
				}
				h.end("stop", "")
				got := h.seen().content
				if got != h.c.contentText {
					t.Fatalf("round %d: settled content differs from what was sent", round)
				}
				// Whitespace before an echo may already have been sent.
				if strings.TrimRight(got, " \t\r\n") != strings.TrimRight(want, " \t\r\n") {
					t.Fatalf("round %d (max size %d): got tail %q, want tail %q", round, maxSize, lastRunes(got, 80), lastRunes(want, 80))
				}
			}
		})
	}
}

func TestLiveFinishAppendsContinuationAndUsageOnce(t *testing.T) {
	clean := liveCleanText()
	for _, tc := range []struct{ name, tail string }{
		{name: "complete text"},
		{name: "after an echo cut", tail: "<system_reminder>hidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLiveHarness(t, liveConfig())
			h.feedText(clean)
			if tc.tail != "" {
				h.feedText(tc.tail)
			}
			for _, tokens := range []string{"10", "5"} {
				h.r.usage.add(map[string]any{
					"prompt_tokens":         json.Number(tokens),
					"prompt_tokens_details": map[string]any{"cached_tokens": json.Number(tokens)},
				})
			}
			h.end("stop", "part two")

			got := h.seen()
			if got.content != clean+"part two" {
				t.Fatalf("content tail = %q", lastRunes(got.content, 40))
			}
			n := len(got.chunks)
			if !reflect.DeepEqual(got.finishes, []string{"stop"}) || len(got.chunks[n-2].Choices) != 1 || got.chunks[n-2].Choices[0].FinishReason == nil {
				t.Fatalf("finish is not the only one or not second to last: %v", got.finishes)
			}
			for i, chunk := range got.chunks[:n-1] {
				if chunk.Usage != nil {
					t.Fatalf("chunk %d carries usage early", i)
				}
			}
			last := got.chunks[n-1]
			if len(last.Choices) != 0 || usageInt(t, last.Usage, "prompt_tokens") != 15 ||
				nestedUsageInt(t, last.Usage, "prompt_tokens_details", "cached_tokens") != 15 {
				t.Fatalf("usage chunk = %+v", last)
			}
		})
	}
}

func TestLiveStopsOnEmitFailureAndCancellation(t *testing.T) {
	t.Run("emit failure", func(t *testing.T) {
		h := newLiveHarness(t, liveConfig())
		gone := errors.New("client gone")
		calls := 0
		h.r.req.Emit = func([]byte) error {
			calls++
			return gone
		}
		err := h.tryFeed(mustJSONValue(map[string]any{"content": liveCleanText()}))
		if err != gone || calls != 1 || !h.live.opened {
			t.Fatalf("err=%v calls=%d opened=%v", err, calls, h.live.opened)
		}
	})
	t.Run("cancellation", func(t *testing.T) {
		h := newLiveHarness(t, liveConfig())
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		h.r.ctx, h.r.totalCtx = ctx, ctx
		h.feedText(liveCleanText())
		sent := len(h.chunks)
		cancel()
		if err := h.tryFeed(`{"content":"late"}`); !errors.Is(err, context.Canceled) {
			t.Fatalf("feed after cancel: %v", err)
		}
		if err := h.live.finish(&h.c); !errors.Is(err, context.Canceled) {
			t.Fatalf("finish after cancel: %v", err)
		}
		if sent == 0 || len(h.chunks) != sent {
			t.Fatalf("chunks before cancel=%d after=%d", sent, len(h.chunks))
		}
	})
}
