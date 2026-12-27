package engine

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func BenchmarkRunBufferedSSE(b *testing.B) {
	events := make([]string, 0, 130)
	for i := range 128 {
		events = append(events, fmt.Sprintf(`{"choices":[{"index":0,"delta":{"content":"const result%d = %d;\n"}}]}`, i, i*37))
	}
	resp := sseResp(append(events, `{"choices":[{"delta":{},"finish_reason":"stop"}]}`, `[DONE]`)...)
	tr := &mockTransport{handler: func(int, context.Context, []byte, int64) (Response, error) { return resp, nil }}
	cfg := baseConfig()
	cfg.CleanOutput = true
	req := requestWith(basePayload())
	req.Stream = true
	b.ReportAllocs()
	b.SetBytes(int64(len(resp.Body)))
	for b.Loop() {
		tr.bodies = tr.bodies[:0]
		if _, err := Run(b.Context(), cfg, req, tr); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkStripPromptEcho(b *testing.B) {
	refs := []string{strings.Repeat("Follow the supplied instructions. ", 100)}
	text := strings.Repeat("const total = prices.reduce((a, b) => a + b, 0); // 合計\n", 64)
	b.ReportAllocs()
	b.SetBytes(int64(len(text)))
	for b.Loop() {
		if got := stripPromptEcho(text, refs); got != text {
			b.Fatal("answer truncated")
		}
	}
}
