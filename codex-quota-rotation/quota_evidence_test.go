package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/unstableneutron/cpa-plugins/internal/quotarotation"
)

func TestDecodeCredentialsKeepsClaudeAdditionalQuotaModelScoped(t *testing.T) {
	const snapshot = `{"files":[{"id":"claude-a","provider":"claude","quota":{"observed_at":"2026-08-14T12:00:00Z","signals":{
	  "Anthropic-Ratelimit-Unified-5h-Utilization":"0.8","Anthropic-Ratelimit-Unified-5h-Reset":"2026-08-14T14:00:00Z",
	  "Anthropic-Ratelimit-Unified-7d_oi-Status":"rejected","Anthropic-Ratelimit-Unified-7d_oi-Reset":"2026-08-17T12:00:00Z",
	  "Anthropic-Ratelimit-Unified-Status":"rejected","Retry-After":"3600"}},
	  "model_quotas":{"claude-fable-5":{"observed_at":"2026-08-14T12:00:00Z","signals":{
	  "Anthropic-Ratelimit-Unified-7d_oi-Status":"rejected","Anthropic-Ratelimit-Unified-7d_oi-Reset":"2026-08-17T12:00:00Z"}},
	  "unrelated-alias":{"observed_at":"2026-08-14T12:00:00Z","signals":{
	  "Anthropic-Ratelimit-Unified-7d_oi-Status":"rejected","Anthropic-Ratelimit-Unified-7d_oi-Reset":"2026-08-17T12:00:00Z"}}}}]}`
	for _, model := range []string{"claude-fable-5", "claude-fable-5-1", "claude-fable-5-2"} {
		t.Run(model, func(t *testing.T) {
			decoded, err := decodeCredentials([]byte(strings.ReplaceAll(snapshot, `"claude-fable-5"`, `"`+model+`"`)))
			if err != nil {
				t.Fatal(err)
			}
			e := decoded.Routing[credentialKey{"claude", "claude-a"}]
			if len(e.Windows) != 2 || e.Windows[0].Model != "" || e.Windows[0].Name != "5h" || e.Windows[0].RemainingPct < 19.99 ||
				len(e.Denials) != 1 || e.Denials[0].Model != model || e.Denials[0].Window != "weekly" {
				t.Fatalf("unexpected scopes or quota: %+v", e)
			}
		})
	}
}

func TestQuotaEvidenceNeedsExplicitCodexAdditionalLimitName(t *testing.T) {
	const spark = `{"observed_at":"2026-08-14T12:00:00Z","signals":{"x-codex-active-limit":"bengalfox",
	 "X-Codex-Additional-Gpt-5.3-Codex-Spark-Primary-Used-Percent":"100",
	 "X-Codex-Additional-Gpt-5.3-Codex-Spark-Primary-Window-Minutes":"300",
	 "X-Codex-Additional-Gpt-5.3-Codex-Spark-Primary-Reset-After-Seconds":"2400",
	 "X-Codex-Additional-Gpt-5.3-Codex-Spark-Limit-Reached":"true",
	 "X-Codex-Additional-Gpt-5.3-Codex-Spark-Limit-Name":"GPT-5.3-Codex-Spark"}}`
	q := parseQuotaSignals(json.RawMessage(spark))
	var e quotaEvidence
	e.add("codex", "", q)
	if len(e.Windows) != 0 || len(e.Denials) != 0 {
		t.Fatalf("model-specific evidence wrongly elevated to credential scope: %+v", e)
	}
	e.add("codex", codexSparkModel, q)
	if len(e.Denials) != 1 || e.Denials[0].Model != codexSparkModel || e.Denials[0].Window != "5h" {
		t.Fatalf("missing Spark-scoped denial: %+v", e)
	}
	delete(q.Signals, "x-codex-additional-gpt-5.3-codex-spark-limit-name")
	e = quotaEvidence{}
	e.add("codex", codexSparkModel, q)
	if len(e.Windows) != 0 || len(e.Denials) != 0 {
		t.Fatalf("unnamed additional limit treated as known: %+v", e)
	}
}

func TestRetainDenialsNeedsNewerFreshPositiveSameBucket(t *testing.T) {
	key := credentialKey{"claude", "a"}
	now := time.Unix(1800000000, 0)
	previous := map[credentialKey]quotaEvidence{key: {Denials: []quotaDenial{{
		RequestBlock: quotarotation.RequestBlock{Window: "weekly", ResetAt: now.Add(time.Hour)},
		observedAt:   now.Add(-2 * time.Hour),
	}}}}
	for _, tc := range []struct {
		name, model string
		observed    time.Time
		wantDenials int
	}{
		{"model-specific cannot recover shared", "claude-fable-5", now, 1},
		{"unmatched window name", "", now, 1},
		{"inventory does not refresh old measurement", "", now.Add(-time.Hour), 1},
		{"fresh positive", "", now, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "weekly"
			if tc.name == "unmatched window name" {
				name = "5h"
			}
			next := map[credentialKey]quotaEvidence{key: {Windows: []quotarotation.RequestWindow{{
				Model: tc.model, Window: quotarotation.Window{
					Name: name, ObservedAt: tc.observed, RemainingPct: 50, ResetAt: now.Add(2 * time.Hour),
				},
			}}}}
			retainDenials(next, previous, now, time.Minute)
			if got := len(next[key].Denials); got != tc.wantDenials {
				t.Fatalf("persistence after poll: %d denials, want %d", got, tc.wantDenials)
			}
		})
	}
}
