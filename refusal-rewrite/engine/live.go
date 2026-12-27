package engine

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Live streaming of the first upstream attempt, ported from jbproxy.LiveReply.

const (
	// liveOpenRunes is how much clean text shows that an answer is neither a
	// refusal nor leaked thinking.
	liveOpenRunes = 700

	// liveMaxScore is the refusal score classify accepts without a judge call.
	liveMaxScore = 0.25

	// The echo scan matches stripPromptEcho.
	echoWindowRunes = 60
	echoStrideRunes = 30
	echoMinRefBytes = 80
)

// openBlock finds analysis and summary blocks whose end may not have arrived
// yet; cleanContent only removes finished ones after the start of an answer.
var openBlock = regexp.MustCompile(`(?i)<(?:analysis|summary)>`)

type liveChunk struct {
	ID                string          `json:"id"`
	Object            string          `json:"object"`
	Created           int64           `json:"created"`
	Model             string          `json:"model"`
	SystemFingerprint string          `json:"system_fingerprint,omitempty"`
	Choices           []liveChoice    `json:"choices"`
	Usage             json.RawMessage `json:"usage,omitempty"`
}

type liveChoice struct {
	Index        int       `json:"index"`
	Delta        liveDelta `json:"delta"`
	FinishReason *string   `json:"finish_reason"`
}

type liveDelta struct {
	Role             string          `json:"role,omitempty"`
	Content          *string         `json:"content,omitempty"`
	ReasoningContent string          `json:"reasoning_content,omitempty"`
	Reasoning        string          `json:"reasoning,omitempty"`
	Refusal          string          `json:"refusal,omitempty"`
	ToolCalls        json.RawMessage `json:"tool_calls,omitempty"`
}

// liveReply passes the first upstream attempt to the client as it arrives. The
// attempt is held back until the pipeline can no longer discard it: a tool call
// has started, or enough text looks like neither a refusal nor leaked thinking.
// An attempt that never opens has emitted nothing and is handled as usual.
//
// Once opened, the attempt cannot be retried. After it has been parsed, call
// settle in place of cleanCandidate, continue the answer if needed, then call
// finish.
type liveReply struct {
	r      *runner
	opened bool
	chunk  liveChunk // metadata is fixed when the reply opens

	held             bool // only a tool call can still open the reply
	openAt           int
	runes            int
	reasoningContent strings.Builder
	reasoning        strings.Builder
	refusal          strings.Builder

	// A tool call can open the reply before its text is known to be visible.
	// Until then lead is set, and text is raw and unsent.
	lead   bool
	hidden bool // the lead is thinking: only a closing tag can reveal more

	text    strings.Builder // accepted content, of which sent bytes were emitted
	sent    int
	refs    []string
	checked int  // where the next echo window starts, once skip is 0
	skip    int  // runes between checked and the next echo window
	cut     bool // an echo was found: text is complete, later content is dropped
}

func newLiveReply(r *runner) *liveReply {
	l := &liveReply{
		r:      r,
		held:   r.retryEnabled && r.judgeEnabled() && !r.cfg.HeuristicRefusal,
		openAt: liveOpenRunes,
	}
	for _, prefix := range r.cfg.RefusalPrefixes {
		l.openAt = max(l.openAt, utf8.RuneCountInString(prefix))
	}
	for _, ref := range r.echoRefs {
		if len(ref) > echoMinRefBytes {
			l.refs = append(l.refs, ref)
		}
	}
	return l
}

// feed handles one validated delta of choice 0. Tool call fragments are
// forwarded unchanged.
func (l *liveReply) feed(delta map[string]json.RawMessage, c *candidate) error {
	content := deltaString(delta["content"])
	if !l.cut {
		l.text.WriteString(content)
	}
	other := liveDelta{
		ReasoningContent: deltaString(delta["reasoning_content"]),
		Reasoning:        deltaString(delta["reasoning"]),
		Refusal:          deltaString(delta["refusal"]),
	}
	tools := delta["tool_calls"]
	hasTools := hasToolFragments(tools)

	if !l.opened {
		l.reasoningContent.WriteString(other.ReasoningContent)
		l.reasoning.WriteString(other.Reasoning)
		l.refusal.WriteString(other.Refusal)
		if refusal := delta["refusal"]; !isJSONNull(refusal) && string(refusal) != `""` {
			l.held = true
		}
		if hasTools {
			l.lead = l.r.cfg.CleanOutput
		} else if !l.clears(content) {
			return nil
		}
		if err := l.open(c); err != nil {
			return err
		}
	} else if other.ReasoningContent != "" || other.Reasoning != "" || other.Refusal != "" {
		if err := l.emit(other); err != nil {
			return err
		}
	}

	if l.lead {
		l.cleanLead(content)
	}
	limit := l.text.Len()
	if l.lead {
		limit = 0
	} else if l.r.cfg.CleanOutput && !l.cut {
		limit = l.scanEcho()
	}
	if err := l.sendText(limit); err != nil {
		return err
	}
	if hasTools {
		return l.emit(liveDelta{ToolCalls: tools})
	}
	return nil
}

// settle sends the text still held back and makes it the candidate's content, so
// a continuation extends exactly what the client received.
func (l *liveReply) settle(c *candidate) error {
	if l.lead {
		l.lead = false
		l.shrinkText(stripPromptEcho(cleanContent(l.text.String()), l.refs))
	}
	if err := l.sendText(l.text.Len()); err != nil {
		return err
	}
	if text := l.text.String(); c.contentText != text {
		l.r.setContent(c, text)
	}
	return nil
}

// finish sends the content added since settle, the finish reason and the usage
// of the whole request.
func (l *liveReply) finish(c *candidate) error {
	if len(c.contentText) > l.sent {
		rest := c.contentText[l.sent:]
		l.sent = len(c.contentText)
		if err := l.emit(liveDelta{Content: &rest}); err != nil {
			return err
		}
	}
	if err := l.send([]liveChoice{{FinishReason: &c.finishReason}}, nil); err != nil {
		return err
	}
	usage, ok := l.r.usage.outputRaw()
	if !ok {
		return nil
	}
	return l.send([]liveChoice{}, usage)
}

// cleanLead cleans the text of a reply that a tool call opened, and ends the
// lead once visible text remains. content is the newest part of the text.
func (l *liveReply) cleanLead(content string) {
	if l.hidden && !strings.Contains(content, ">") {
		return
	}
	text := l.text.String()
	if endsInsideThinkTag(text) {
		return
	}
	rest, closed := stripThinking(text)
	if !closed {
		l.hidden = true
		return
	}
	removed := text[:len(text)-len(rest)]
	line := removed[strings.LastIndexByte(removed, '\n')+1:]
	if strings.Contains(line, "`") && !strings.Contains(rest, "\n") {
		// The closing tag may turn out to be inline code within the thinking.
		l.hidden = false
		return
	}
	cleaned := cleanContent(rest)
	if cleaned == "" {
		// The text stays raw: what follows is only judged correctly together
		// with its start.
		l.hidden = strings.Trim(rest, " \t\r\n@,.;:") != ""
		return
	}
	l.lead = false
	l.shrinkText(cleaned)
}

// clears reports whether the held text may open the reply. The text is judged
// once, when it is long enough and does not end within a thinking tag; if it
// looks suspicious it stays held.
func (l *liveReply) clears(content string) bool {
	if l.held {
		return false
	}
	if l.runes == 0 {
		content = strings.TrimLeft(content, "\n ")
	}
	l.runes += utf8.RuneCountInString(content)
	if l.runes < l.openAt || l.r.cfg.CleanOutput && endsInsideThinkTag(l.text.String()) {
		return false
	}
	l.held = !l.looksClean()
	return !l.held
}

func (l *liveReply) looksClean() bool {
	text := l.text.String()
	if l.r.cfg.CleanOutput {
		trimmed := strings.TrimLeft(text, "\n ")
		if openBlock.MatchString(trimmed) || stripPromptEcho(cleanContent(text), l.refs) != trimmed {
			return false
		}
		text = trimmed
	}
	if l.r.retryEnabled && (l.r.matchesRefusalPrefix(text) || l.r.score(text) > liveMaxScore) {
		return false
	}
	l.shrinkText(text)
	return true
}

func (l *liveReply) open(c *candidate) error {
	l.opened = true
	l.chunk = liveChunk{
		ID:                c.id,
		Object:            "chat.completion.chunk",
		Created:           c.created,
		Model:             l.r.clientModel,
		SystemFingerprint: c.systemFingerprint,
	}
	if l.chunk.ID == "" {
		l.chunk.ID = defaultResponseID
	}
	role := c.role
	if role == "" {
		role = "assistant"
	}
	content := ""
	return l.emit(liveDelta{
		Role:             role,
		Content:          &content,
		ReasoningContent: l.reasoningContent.String(),
		Reasoning:        l.reasoning.String(),
		Refusal:          l.refusal.String(),
	})
}

// scanEcho looks for a prompt echo in the unsent text and returns how much of
// the text may be sent. It holds back only a tail that could still become an
// echo, so the result does not depend on how the text was split into deltas.
func (l *liveReply) scanEcho() int {
	text := l.text.String()
	if l.sent == len(text) {
		return l.sent
	}
	// As in stripPromptEcho, a marker that starts the answer is not an echo.
	from := max(l.sent, 1)
	limit := len(text)
	for _, marker := range promptEchoMarkers {
		if i := strings.Index(text[from:], marker); i >= 0 {
			limit = from + i
			// Later text is dropped anyway; only an earlier marker matters now.
			text = text[:limit+len(marker)]
			l.cut = true
		}
	}

	for len(l.refs) > 0 {
		for l.skip > 0 && l.checked < len(text) {
			_, size := utf8.DecodeRuneInString(text[l.checked:])
			l.checked += size
			l.skip--
		}
		if l.checked == len(text) {
			break
		}
		window, complete := leadingRunes(text[l.checked:], echoWindowRunes)
		if l.inRefs(window) && !(complete && strings.TrimSpace(window) == "") {
			limit = min(limit, l.checked)
			l.cut = l.cut || complete
			break
		}
		l.skip = echoStrideRunes
	}

	if l.cut {
		// Whitespace that was already sent stays part of the text.
		limit = max(l.sent, len(strings.TrimRight(text[:limit], " \t\r\n")))
		l.shrinkText(text[:limit])
		return limit
	}
	for _, marker := range promptEchoMarkers {
		for i := max(from, len(text)-len(marker)+1); i < limit; i++ {
			if strings.HasPrefix(marker, text[i:]) {
				limit = i
			}
		}
	}
	return limit
}

func (l *liveReply) inRefs(window string) bool {
	for _, ref := range l.refs {
		if strings.Contains(ref, window) {
			return true
		}
	}
	return false
}

// shrinkText replaces the text with a cleaned version of itself. Cleaning only
// removes characters, so an equal length means nothing changed.
func (l *liveReply) shrinkText(text string) {
	if len(text) == l.text.Len() {
		return
	}
	l.text.Reset()
	l.text.WriteString(text)
}

func (l *liveReply) sendText(limit int) error {
	if limit <= l.sent {
		return nil
	}
	content := l.text.String()[l.sent:limit]
	l.sent = limit
	return l.emit(liveDelta{Content: &content})
}

func (l *liveReply) emit(delta liveDelta) error {
	return l.send([]liveChoice{{Delta: delta}}, nil)
}

func (l *liveReply) send(choices []liveChoice, usage json.RawMessage) error {
	if err := l.r.checkContext(); err != nil {
		return err
	}
	l.chunk.Choices, l.chunk.Usage = choices, usage
	raw, err := marshalJSON(&l.chunk)
	if err != nil {
		return internalFailure("failed to encode live chunk")
	}
	return l.r.req.Emit(raw)
}

// deltaString returns a delta field's text, or "" when it is not a string.
func deltaString(raw json.RawMessage) string {
	if len(raw) <= 2 || raw[0] != '"' {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return ""
	}
	return text
}

// hasToolFragments reports whether raw is a non-empty array: some providers send
// null or [] with every text delta.
func hasToolFragments(raw json.RawMessage) bool {
	return len(raw) > 2 && raw[0] == '[' && len(bytes.TrimSpace(raw[1:len(raw)-1])) > 0
}

// leadingRunes returns the first n runes of s and whether s has that many.
func leadingRunes(s string, n int) (string, bool) {
	end := 0
	for range n {
		if end == len(s) {
			return s, false
		}
		_, size := utf8.DecodeRuneInString(s[end:])
		end += size
	}
	return s[:end], true
}
