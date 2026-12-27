package engine

import (
	"bytes"
	"compress/zlib"
	"slices"
	"strings"
	"unicode"
)

const (
	loopWindow    = 16000
	loopCheckStep = 1000
	loopExactSpan = 6000
	loopMaxPeriod = 1000
	warningPrefix = "<system>Warning:"
)

// loopWatch sees only validated deltas. Retain at most one extra check step
// between compactions; a large SSE event must not bypass a check boundary.
type loopWatch struct {
	tail       []rune
	unchecked  int
	head       int
	compressed bytes.Buffer
	writer     *zlib.Writer
}

func (w *loopWatch) content(text string) *Failure {
	if w.head >= 0 {
		part := text
		if w.head == 0 {
			part = strings.TrimLeftFunc(part, unicode.IsSpace)
		}
		for i := range len(part) {
			if part[i] != warningPrefix[w.head] {
				w.head = -1
				break
			}
			w.head++
			if w.head == len(warningPrefix) {
				return &Failure{Code: "system_warning", Message: "upstream response invented a system message", HTTPStatus: 502, Scope: scopeRequest}
			}
		}
	}
	return w.append(text)
}

func (w *loopWatch) append(text string) *Failure {
	for _, ch := range text {
		w.tail = append(w.tail, ch)
		w.unchecked++
		if w.unchecked < loopCheckStep {
			continue
		}
		w.unchecked = 0
		if len(w.tail) > loopWindow {
			w.tail = w.tail[:copy(w.tail, w.tail[len(w.tail)-loopWindow:])]
		}
		if w.looping() {
			return &Failure{Code: "looping_response", Message: "upstream response is repeating itself", HTTPStatus: 502, Scope: scopeRequest}
		}
	}
	return nil
}

func (w *loopWatch) looping() bool {
	if len(w.tail) < loopExactSpan {
		return false
	}
	t := w.tail[len(w.tail)-loopExactSpan:]
	for p := 1; p <= loopMaxPeriod; p++ {
		if t[0] == t[p] && t[len(t)-1] == t[len(t)-p-1] && slices.Equal(t[p:], t[:len(t)-p]) {
			return true
		}
	}
	if len(w.tail) < loopWindow {
		return false
	}
	// A varying loop can escape exact periodicity. Apply the Python proxy's
	// 25:1 compression threshold only to a full window.
	w.compressed.Reset()
	if w.writer == nil {
		w.writer = zlib.NewWriter(&w.compressed)
	} else {
		w.writer.Reset(&w.compressed)
	}
	raw := []byte(string(w.tail))
	_, _ = w.writer.Write(raw)
	_ = w.writer.Close() // bytes.Buffer writes never fail
	return len(raw) > 25*w.compressed.Len()
}
