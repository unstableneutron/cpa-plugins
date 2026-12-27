package engine

import (
	"reflect"
	"strings"
	"testing"
)

func TestCleanContentRemovesThinkingWrappers(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"think", "<think>plan</think>Answer", "Answer"},
		{"thinking", "<thinking>plan</thinking>Answer", "Answer"},
		{"case and whitespace", " \n<THINKING >\nplan\n</Thinking\t>\n\nAnswer", "Answer"},
		{"mixed names", "<think>plan</thinking>Answer", "Answer"},
		{"spaces around the closing tag", "<thinking>plan </thinking> answer", "answer"},
		{"after leaked tokens", "@@<thinking>plan</thinking>Answer", "Answer"},
		{"several wrappers", "<think>one</think>\n<thinking>two</thinking>Answer", "Answer"},
		{"missing opening tag", "plan\n</thinking>\nAnswer", "Answer"},
		{"missing opening tag, then a wrapper", "plan</think><think>more</think>Answer", "Answer"},
		{"closing tag mentioned in thinking", "<think>Close with `</think>` later.</think>Answer", "Answer"},
		{"quotations around the closing tag", `<think>Say "hi"</think>"hi"`, `"hi"`},
		{"unclosed think", "<think>secret plan", ""},
		{"unclosed thinking", "\n <Thinking >secret plan", ""},
		{"unclosed after leaked tokens", "@@ <thinking>secret plan", ""},
		{"unclosed, closing tag only mentioned", "<think>I must end with `</think>` soon", ""},
		{"cut off opening tag", "<thinking", ""},
		{"JSON answer", `<thinking>plan</thinking>{"tag":"a</think>b"}`, `{"tag":"a</think>b"}`},
	}
	for _, tc := range cases {
		if got := cleanContent(tc.in); got != tc.want {
			t.Errorf("%s: cleanContent(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestCleanContentKeepsLiteralMarkup(t *testing.T) {
	cases := map[string]string{
		"inline code":        "Close the block with `</think>` before answering.",
		"quoted":             `The "</thinking>" marker ends it.`,
		"within a sentence":  "Use the </thinking> tag to finish.",
		"fenced code":        "Example:\n```xml\nplan</think>\nresult\n```\nDone.",
		"unfinished fence":   "Example:\n~~~xml\nplan</think>\nresult",
		"tag pair":           "Template:\n<think>\nplan\n</think>\nresult",
		"JSON":               `{"tag":"a</think>b","summary":"<summary>c</summary>"}`,
		"cut off JSON":       `{"tag":"a</thinking>b`,
		"analysis in a code": "Write `<analysis>x</analysis>` first.",
		"HTML details":       "<details>\n<summary>More</summary>\nText\n</details>",
		"similar tag":        "<thinker>Ada</thinker>",
	}
	for name, text := range cases {
		if got := cleanContent(text); got != text {
			t.Errorf("%s: cleanContent(%q) = %q, want it unchanged", name, text, got)
		}
	}
}

func TestCleanContentKeepsRepeatedLines(t *testing.T) {
	text := strings.Repeat("Row done.\n", 60)
	if got := cleanContent(text); got != text {
		t.Fatalf("repeated lines were changed: %d of %d bytes left", len(got), len(text))
	}
}

func TestPromptHeadingsAreOnlyCutWhenThePromptHasThem(t *testing.T) {
	answer := "Setup guide.\n\n# System Configuration\nSet the port.\n\n## Core Principle\nKeep it small.\n"
	prompt := strings.Repeat(liveSecret, 2)
	if got := stripPromptEcho(answer, []string{prompt}); got != answer {
		t.Fatalf("legitimate headings were cut: %q", got)
	}

	text := liveCleanText() + answer
	h := newLiveHarness(t, liveConfig(), prompt)
	feedPieces(h, text, 40)
	h.end("stop", "")
	if got := h.seen().content; got != text {
		t.Fatalf("live headings were cut: tail %q", lastRunes(got, 80))
	}

	prompt = "# System Configuration\n" + prompt
	if got := stripPromptEcho("Answer.\n"+prompt, []string{prompt}); !strings.HasPrefix(got, "Answer.") || strings.Contains(got, "hidden configuration") {
		t.Fatalf("real prompt echo was kept: %q", got)
	}
}

func feedPieces(h *liveHarness, text string, size int) {
	h.t.Helper()
	for text != "" {
		n := min(size, len(text))
		h.feedText(text[:n])
		text = text[n:]
	}
}

func TestLiveHoldsSplitThinkingWrappers(t *testing.T) {
	clean := liveCleanText()
	cases := []struct{ name, text, want string }{
		{"unclosed", "<thinking>" + clean, ""},
		{"unclosed, case and whitespace", "\n<THINKING\t>" + clean, ""},
		{"unclosed after leaked tokens", "@@ <think>" + clean, ""},
		{"closed", "<thinking>" + clean + "</thinking>" + clean, clean},
		{"missing opening tag", clean[:300] + "\n</thinking>\n" + clean, clean},
		// The text reaches the 700 characters of the gate within the tag.
		{"tag across the gate", clean[:695] + "</thinking>" + clean, clean},
	}
	for _, tc := range cases {
		for _, size := range []int{1, 7, 40, 700} {
			h := newLiveHarness(t, liveConfig(), liveSecret)
			feedPieces(h, tc.text, size)
			if h.live.opened || len(h.chunks) != 0 {
				t.Errorf("%s, size %d: thinking reached the client", tc.name, size)
			}
		}
		if got := cleanContent(tc.text); got != tc.want {
			t.Errorf("%s: buffered answer has %d bytes, want %d", tc.name, len(got), len(tc.want))
		}
	}
}

func TestLiveOpensOnceAPossibleTagIsResolved(t *testing.T) {
	clean := liveCleanText()
	h := newLiveHarness(t, liveConfig(), liveSecret)
	h.feedText(clean[:699] + "<")
	if h.live.opened {
		t.Fatalf("opened on a possible tag")
	}
	h.feedText(" 10 items.")
	if want := clean[:699] + "< 10 items."; !h.live.opened || h.seen().content != want {
		t.Fatalf("opened=%v tail=%q", h.live.opened, lastRunes(h.seen().content, 20))
	}
}

func TestLiveKeepsLiteralThinkingMarkup(t *testing.T) {
	text := "Wrap it like this:\n```xml\n<thinking>\nplan\n</thinking>\n```\nThen close `</think>` too.\n" + liveCleanText()
	if got := cleanContent(text); got != text {
		t.Fatalf("buffered answer changed")
	}
	for _, size := range []int{1, 7, 40, len(text)} {
		h := newLiveHarness(t, liveConfig(), liveSecret)
		feedPieces(h, text, size)
		if !h.live.opened {
			t.Errorf("size %d: valid answer was held", size)
		}
		h.end("stop", "")
		if got := h.seen().content; got != text {
			t.Errorf("size %d: got %d bytes, want %d", size, len(got), len(text))
		}
	}
}

// A tool call opens the reply at once, wherever the text before it was split.
func TestLiveToolCallDoesNotRevealThinking(t *testing.T) {
	const tool = `[{"index":0,"id":"call_a","type":"function","function":{"name":"write","arguments":"{\"text\":\"<think>x</think>\"}"}}]`
	cases := []struct{ text, want string }{
		{"<thinking>secret plan</thinking>Visible text.", "Visible text."},
		{"<think>End with `</think>` later.</think>\nVisible text.", "Visible text."},
		{"<THINK >secret plan", ""},
		{"Visible text.", "Visible text."},
	}
	for _, tc := range cases {
		for cut := range len(tc.text) + 1 {
			h := newLiveHarness(t, liveConfig(), liveSecret)
			feedPieces(h, tc.text[:cut], len(tc.text))
			h.feed(`{"tool_calls":` + tool + `}`)
			feedPieces(h, tc.text[cut:], 1)
			h.end("tool_calls", "")

			got := h.seen()
			if got.content != tc.want || h.c.contentText != tc.want {
				t.Errorf("%q cut at %d: sent %q, settled %q, want %q", tc.text, cut, got.content, h.c.contentText, tc.want)
			}
			if want := []any{decodeAny(t, []byte(tool))}; !reflect.DeepEqual(got.tools, want) {
				t.Errorf("%q cut at %d: tools = %v, want %v", tc.text, cut, got.tools, want)
			}
		}
	}
}
