package engine

import (
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Thinking-leak and prompt-echo cleaning ported from jbproxy.clean_content and
// jbproxy._strip_prompt_echo.

var (
	thinkTag             = regexp.MustCompile(`(?i)</?think(?:ing)?\s*>`)
	thinkOpen            = regexp.MustCompile(`(?i)^[\s@]*<think(?:ing)?\s*(?:>|$)`)
	analysisBlock        = regexp.MustCompile(`(?is)<analysis>.*?</analysis>\s*`)
	summaryBlock         = regexp.MustCompile(`(?is)<summary>.*?</summary>\s*`)
	analysisSummaryStart = regexp.MustCompile(`(?i)^\s*</?(?:analysis|summary)>`)
	leadingAt            = regexp.MustCompile(`^\s*@+`)
	leadingPunct         = regexp.MustCompile(`^[,.;:]\s*`)
	leakStart            = regexp.MustCompile(`(?i)^\s*(?:Thinking Process\b|We need\b|The user (?:asks|wants|is asking|is asserting|has|said|'s)\b|The seeker\b|The request\b|The task\b|Let me\b|I need to\b|I should\b|I'll write\b|OK, (?:writing|let me)\b|Actually,\b)`)
)

// promptEchoMarkers are wrapper tags that only a prompt contains. Headings and
// prose also occur in valid answers; those are compared with the real prompt.
var promptEchoMarkers = []string{"<system_reminder>", "</system_reminder>"}

// maxEchoScanRunes bounds the prompt-echo window scan. Prompt echoes appear at
// the start of an answer; scanning an entire multi-megabyte answer would be
// quadratic in the prompt size.
const maxEchoScanRunes = 64 * 1024

// cleanContent strips thinking tags and leaked reasoning prefixes.
func cleanContent(text string) string {
	return cleanPiece(text, false)
}

// A continuation can start mid-sentence. Its initial space, newline or
// punctuation belongs to the preceding text, not to an answer preamble.
func cleanPiece(text string, continuation bool) string {
	if text == "" {
		return text
	}
	t, closed := stripThinking(text)
	if !closed {
		return ""
	}
	t = removeBlocks(t, analysisBlock)
	t = removeBlocks(t, summaryBlock)
	if analysisSummaryStart.MatchString(t) {
		return ""
	}
	t = leadingAt.ReplaceAllString(t, "")
	if !continuation {
		t = strings.TrimLeft(t, "\n ")
		t = leadingPunct.ReplaceAllString(t, "")
	}
	if leakStart.MatchString(t) {
		return ""
	}
	return t
}

// stripThinking removes thinking from the start of t: whole wrappers, and text
// that ends in a closing tag whose opening tag was never sent. It reports false
// when t starts with a wrapper that is still open, so all of it is hidden.
func stripThinking(t string) (string, bool) {
	for {
		open := thinkOpen.FindStringIndex(t)
		if open != nil {
			t = t[open[1]:]
		}
		end := thinkingEnd(t, open != nil)
		if end < 0 {
			if open != nil {
				return "", false
			}
			return t, true
		}
		t = t[end:]
	}
}

// thinkingEnd returns the offset after the tag that ends the thinking at the
// start of t, or -1. Tags that the text only talks about do not count. Without
// an opening wrapper the text may be a valid answer, so it also keeps complete
// tag pairs, tags within a sentence, and JSON strings.
func thinkingEnd(t string, opened bool) int {
	var code codeSpans
	scanned := false
	checked, depth := 0, 0
	for pos := 0; ; {
		tag := thinkTag.FindStringIndex(t[pos:])
		if tag == nil {
			return -1
		}
		start, end := pos+tag[0], pos+tag[1]
		pos = end
		if isQuoted(t, start, end) || !opened && isMidSentence(t, start, end) {
			continue
		}
		if !scanned && strings.ContainsAny(t[checked:start], "`~") {
			code, scanned = findCode(t, !opened), true
		}
		checked = start
		switch {
		case code.contain(start):
		case t[start+1] != '/':
			depth++
		case opened:
			return end
		case depth > 0:
			depth--
		case insideJSONString(t[:start]):
			return -1
		default:
			return end
		}
	}
}

// removeBlocks removes every match of block that is not literal markup.
func removeBlocks(t string, block *regexp.Regexp) string {
	var (
		out     strings.Builder
		code    codeSpans
		scanned bool
	)
	kept := 0
	for pos := 0; ; {
		loc := block.FindStringIndex(t[pos:])
		if loc == nil {
			break
		}
		start, end := pos+loc[0], pos+loc[1]
		if !scanned {
			code, scanned = findCode(t, true), true
		}
		if code.contain(start) || opensDetails(t[:start]) || insideJSONString(t[:start]) {
			pos = start + 1
			continue
		}
		out.WriteString(t[kept:start])
		kept, pos = end, end
	}
	if kept == 0 {
		return t
	}
	out.WriteString(t[kept:])
	return out.String()
}

// opensDetails reports whether before ends with an HTML details tag, whose
// summary element is part of the answer.
func opensDetails(before string) bool {
	const name = "<details"
	before = strings.TrimRight(before, " \t\r\n")
	if !strings.HasSuffix(before, ">") {
		return false
	}
	tag := before[max(strings.LastIndexByte(before, '<'), 0):]
	return len(tag) > len(name) && strings.EqualFold(tag[:len(name)], name)
}

// isQuoted reports whether t[start:end] is directly enclosed in quotes or
// parentheses. A straight quote must open there: in `"hi"</think>"hi"` the tag
// stands between two quotations.
func isQuoted(t string, start, end int) bool {
	open, size := utf8.DecodeLastRuneInString(t[:start])
	next, _ := utf8.DecodeRuneInString(t[end:])
	switch open {
	case '"', '\'':
		if next != open {
			return false
		}
		before, n := utf8.DecodeLastRuneInString(t[:start-size])
		return n == 0 || unicode.IsSpace(before) || strings.ContainsRune("([{:,=", before)
	case '“':
		return next == '”'
	case '‘':
		return next == '’'
	case '「':
		return next == '」'
	case '(':
		return next == ')'
	}
	return false
}

// isMidSentence reports whether t[start:end] is used as a word, as in "the
// </think> tag": spaces on both sides and a sentence that continues after it.
func isMidSentence(t string, start, end int) bool {
	before := strings.TrimRight(t[:start], " \t")
	after := strings.TrimLeft(t[end:], " \t")
	if len(before) == start || len(after) == len(t)-end {
		return false
	}
	prev, _ := utf8.DecodeLastRuneInString(before)
	next, _ := utf8.DecodeRuneInString(after)
	return (unicode.IsLetter(prev) || prev == ',') && unicode.IsLower(next)
}

// insideJSONString reports whether prefix is the start of a JSON object or
// array and ends within one of its strings.
func insideJSONString(prefix string) bool {
	prefix = strings.TrimLeft(prefix, " \t\r\n")
	if prefix == "" || prefix[0] != '{' && prefix[0] != '[' {
		return false
	}
	dec := json.NewDecoder(strings.NewReader(prefix))
	for {
		if _, err := dec.Token(); err != nil {
			return errors.Is(err, io.ErrUnexpectedEOF)
		}
	}
}

// codeSpans holds the byte ranges of Markdown code in ascending order.
type codeSpans [][2]int

func (s codeSpans) contain(pos int) bool {
	i := sort.Search(len(s), func(i int) bool { return s[i][1] > pos })
	return i < len(s) && s[i][0] <= pos
}

// findCode finds fenced blocks and inline code. Inline code must close on its
// own line. A fence that never closes counts only when openFence is set.
func findCode(t string, openFence bool) codeSpans {
	var spans codeSpans
	fence, fenceStart := "", 0
	for pos := 0; pos < len(t); {
		end := len(t)
		if i := strings.IndexByte(t[pos:], '\n'); i >= 0 {
			end = pos + i + 1
		}
		line := t[pos:end]
		marker, info := fenceMarker(line)
		switch {
		case fence != "":
			if len(marker) >= len(fence) && marker[0] == fence[0] && strings.TrimSpace(info) == "" {
				spans = append(spans, [2]int{fenceStart, end})
				fence = ""
			}
		case marker != "" && (marker[0] == '~' || !strings.Contains(info, "`")):
			fence, fenceStart = marker, pos
		default:
			spans = appendInlineCode(spans, line, pos)
		}
		pos = end
	}
	if fence != "" && openFence {
		spans = append(spans, [2]int{fenceStart, len(t)})
	}
	return spans
}

// fenceMarker splits a code fence line into its marker and the text after it.
// The marker is empty when the line is not a fence.
func fenceMarker(line string) (marker, info string) {
	line = strings.TrimLeft(line, " \t")
	if line == "" || line[0] != '`' && line[0] != '~' {
		return "", ""
	}
	n := byteRun(line, line[0])
	if n < 3 {
		return "", ""
	}
	return line[:n], line[n:]
}

// appendInlineCode adds the inline code of one line that starts at offset.
func appendInlineCode(spans codeSpans, line string, offset int) codeSpans {
	for pos := 0; ; {
		i := strings.IndexByte(line[pos:], '`')
		if i < 0 {
			return spans
		}
		start := pos + i
		size := byteRun(line[start:], '`')
		pos = start + size
		for next := pos; ; {
			j := strings.IndexByte(line[next:], '`')
			if j < 0 {
				break
			}
			next += j
			n := byteRun(line[next:], '`')
			next += n
			if n == size {
				spans = append(spans, [2]int{offset + start, offset + next})
				pos = next
				break
			}
		}
	}
}

// byteRun returns how many times b repeats at the start of s.
func byteRun(s string, b byte) int {
	n := 0
	for n < len(s) && s[n] == b {
		n++
	}
	return n
}

// endsInsideThinkTag reports whether t ends with an unfinished thinking tag,
// which the next delta may complete.
func endsInsideThinkTag(t string) bool {
	i := strings.LastIndexByte(t, '<')
	if i < 0 {
		return false
	}
	tail := strings.TrimPrefix(t[i+1:], "/")
	name := strings.TrimRight(tail, " \t\r\n\f")
	const short, long = "think", "thinking"
	if len(name) > len(long) || !strings.EqualFold(name, long[:len(name)]) {
		return false
	}
	return len(name) == len(tail) || len(name) == len(short) || len(name) == len(long)
}

// stripPromptEcho cuts an answer at the first sign that the model is repeating
// the system prompt or a caller system/developer message.
func stripPromptEcho(content string, refs []string) string {
	if content == "" {
		return content
	}
	best := -1
	for _, marker := range promptEchoMarkers {
		if idx := strings.Index(content, marker); idx > 0 && (best == -1 || idx < best) {
			best = idx
		}
	}
	if best >= 0 {
		return strings.TrimRight(content[:best], " \t\r\n")
	}
	filtered := make([]string, 0, len(refs))
	for _, ref := range refs {
		if len(ref) > 80 {
			filtered = append(filtered, ref)
		}
	}
	if len(filtered) == 0 {
		return content
	}
	pos := 0
	for i := 0; i+echoWindowRunes <= maxEchoScanRunes; i += echoStrideRunes {
		w, complete := leadingRunes(content[pos:], echoWindowRunes)
		if !complete {
			break
		}
		start := pos
		pos += len(truncateRunes(w, echoStrideRunes))
		if strings.TrimSpace(w) == "" {
			continue
		}
		for _, ref := range filtered {
			if strings.Contains(ref, w) {
				return strings.TrimRight(content[:start], " \t\r\n")
			}
		}
	}
	return content
}
