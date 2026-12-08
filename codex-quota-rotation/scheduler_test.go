package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/unstableneutron/cpa-plugins/internal/quotarotation"
)

func TestSolUltrafastGate(t *testing.T) {
	const base = "enabled: true\nobserve: true\nactive: true\nscheduler_exclusive: true\nmanagement_url: http://127.0.0.1:8317\n"
	cfg, err := parseConfig([]byte(base + "sol_ultrafast_ids: [pro]\n"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1800000000, 0)
	const pair = `[{"Provider":"codex","ID":"business","Priority":100},{"Provider":"codex","ID":"pro"}]`
	for _, tt := range []struct {
		name, model, tier, pin, candidates, want string
		status                                   int
	}{
		{"allowlisted", "gpt-6.2-sol", "ultrafast", "", pair, "pro", 0},
		{"thinking suffix", "gpt-6.2-sol(high)", "ultrafast", "", pair, "pro", 0},
		{"model casing and spaces", " GPT-6.2-SOL (xhigh) ", "ultrafast", "", pair, "pro", 0},
		{"tier casing and spaces", "gpt-6.2-sol", " UltraFast\t", "", pair, "pro", 0},
		{"eligible pin", "gpt-6.2-sol", "ultrafast", "pro", pair, "pro", 0},
		{"ineligible pin", "gpt-6.2-sol", "ultrafast", "business", pair, "", http.StatusConflict},
		{"empty eligible pool", "gpt-6.2-sol", "ultrafast", "", `[{"Provider":"codex","ID":"business"}]`, "", http.StatusTooManyRequests},
		{"priority", "gpt-6.2-sol", "priority", "business", pair, "", 0},
		{"auto", "gpt-6.2-sol", "auto", "", pair, "", 0},
		{"different tier", "gpt-6.2-sol(high)", "ultra", "", pair, "", 0},
		{"different model", "gpt-6.2-astra(high)", "ultrafast", "", pair, "", 0},
		{"similar model", "gpt-6.2-sol-preview(high)", "ultrafast", "", pair, "", 0},
		{"incomplete suffix", "gpt-6.2-sol(high", "ultrafast", "", pair, "", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newRequestScheduler(cfg)
			raw := fmt.Sprintf(`{"Model":%q,"Providers":["codex"],"Options":{"Metadata":{"service_tier":%q,"pinned_auth_id":%q}},"Candidates":%s}`, tt.model, tt.tier, tt.pin, tt.candidates)
			got, failure := s.pick(json.RawMessage(raw), now)
			if got.AuthID != tt.want || got.Handled != (tt.want != "") || (failure != nil) != (tt.status != 0) || (failure != nil && (failure.HTTPStatus != tt.status || failure.Scope != "request")) {
				t.Fatalf("pick = %+v, %v; want auth %q, status %d", got, failure, tt.want, tt.status)
			}
		})
	}
}

func TestSolUltrafastUsesCanonicalQuotaScope(t *testing.T) {
	now := time.Unix(1800000000, 0)
	s := newRequestScheduler(observerConfig{
		SolUltrafastIDs: map[string]bool{"pro": true},
		Policy:          quotarotation.Config{MaxAge: time.Minute},
	})
	s.publish(&credentialSnapshot{Routing: map[credentialKey]quotaEvidence{
		{"codex", "pro"}: {Windows: []quotarotation.RequestWindow{{
			Model:  "gpt-6.2-sol",
			Window: quotarotation.Window{Name: "weekly", ObservedAt: now, ResetAt: now.Add(time.Hour)},
		}}},
	}}, now)
	raw := json.RawMessage(`{"Model":"gpt-6.2-sol(high)","Providers":["codex"],"Options":{"Metadata":{"service_tier":"ultrafast"}},"Candidates":[{"Provider":"codex","ID":"pro"}]}`)
	if got, failure := s.pick(raw, now); got.Handled || got.AuthID != "" || failure == nil || failure.HTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("pick with exhausted Sol quota = %+v, %v; want 429", got, failure)
	}
}

func TestSolUltrafastStickyPreferenceIsIsolated(t *testing.T) {
	now := time.Unix(1800000000, 0)
	s := newRequestScheduler(observerConfig{
		SolUltrafastIDs: map[string]bool{"a": true, "b": true},
		Policy:          quotarotation.Config{MaxAge: time.Minute},
	})
	quota := quotaEvidence{Windows: []quotarotation.RequestWindow{{Window: quotarotation.Window{
		Name: "weekly", ObservedAt: now, ResetAt: now.Add(time.Hour), RemainingPct: 60,
	}}}}
	s.publish(&credentialSnapshot{Routing: map[credentialKey]quotaEvidence{
		{"codex", "a"}: quota, {"codex", "b"}: quota,
	}}, now)
	const preferA = `[{"Provider":"codex","ID":"a","Priority":10},{"Provider":"codex","ID":"b"}]`
	const preferB = `[{"Provider":"codex","ID":"a"},{"Provider":"codex","ID":"b","Priority":10}]`
	for _, turn := range []struct{ model, tier, candidates, want string }{
		{"gpt-6.2-sol", "auto", preferB, "b"},
		{"gpt-6.2-sol", "ultrafast", preferA, "a"},
		{"gpt-6.2-sol", "priority", preferA, "b"},
		{"gpt-6.2-sol(high)", " UltraFast ", preferB, "a"},
	} {
		raw := fmt.Sprintf(`{"Model":%q,"Providers":["codex"],"Options":{"Metadata":{"service_tier":%q,"canonical_session_id":"session"}},"Candidates":%s}`, turn.model, turn.tier, turn.candidates)
		if got, failure := s.pick(json.RawMessage(raw), now); failure != nil || !got.Handled || got.AuthID != turn.want {
			t.Fatalf("pick %q at tier %q = %+v, %v; want auth %q", turn.model, turn.tier, got, failure, turn.want)
		}
	}
}

func TestActiveManifestRequiresSchedulerExclusive(t *testing.T) {
	base := "enabled: true\nobserve: true\nactive: true\nmanagement_url: http://127.0.0.1:8317\n"
	if _, err := parseConfig([]byte(base)); err == nil {
		t.Fatal("active mode accepted without the exclusive-scheduler attestation")
	}
	base += "scheduler_exclusive: true\n"
	for _, config := range []string{
		"hard_floor_pct: -1\n", "hard_floor_pct: .inf\n", "account_reserve_pct: {one: -5}\n",
		"window_reserve_pct: {one: {300m: 4, 5h: 8}}\n",
	} {
		if _, err := parseConfig([]byte(base + config)); err == nil {
			t.Fatalf("accepted invalid active configuration: %q", config)
		}
	}
	cfg, err := parseConfig([]byte(base + "hard_floor_pct: 1\n"))
	if err != nil || !cfg.Active || cfg.HardFloorPct == nil || *cfg.HardFloorPct != 1 {
		t.Fatalf("active config = %+v, %v", cfg, err)
	}
	capabilities := registration(cfg.Active).(map[string]any)["capabilities"].(map[string]bool)
	if !capabilities["scheduler"] || !capabilities["scheduler_across_priorities"] || len(capabilities) != 3 {
		t.Fatalf("active capabilities = %+v", capabilities)
	}
}

func TestRequestSchedulerAppliesActiveReserveOverridesAndFiveHourAlias(t *testing.T) {
	const base = `enabled: true
observe: true
active: true
scheduler_exclusive: true
management_url: http://127.0.0.1:8317
`
	now := time.Unix(1800000000, 0)
	window := func(remaining float64) quotaEvidence {
		return quotaEvidence{Windows: []quotarotation.RequestWindow{{Window: quotarotation.Window{
			Name: "5h", ObservedAt: now, ResetAt: now.Add(30 * time.Minute), RemainingPct: remaining,
		}}}}
	}
	for _, tt := range []struct{ yaml, want string }{
		{"", "a"},                               // Default 5% has released to 3%.
		{"account_reserve_pct: {a: 12}\n", "b"}, // Account 12% has released to 6.5%.
		{"account_reserve_pct: {a: 12}\nwindow_reserve_pct: {a: {300m: 8}}\n", "a"}, // Window 8% has released to 4.5%.
		{"account_reserve_pct: {a: 12}\nwindow_reserve_pct: {a: {5h: 8}}\n", "a"},
		{"account_reserve_pct: {a: 0}\nhard_floor_pct: 5.5\n", "b"},
	} {
		cfg, err := parseConfig([]byte(base + tt.yaml))
		if err != nil {
			t.Fatal(err)
		}
		scheduler := newRequestScheduler(cfg)
		scheduler.publish(&credentialSnapshot{Routing: map[credentialKey]quotaEvidence{
			{"codex", "a"}: window(5.4), {"codex", "b"}: window(60),
		}}, now)
		got, failure := scheduler.pick(json.RawMessage(`{"Providers":["codex"],"Model":"test","Candidates":[
			{"Provider":"codex","ID":"a","Priority":10},{"Provider":"codex","ID":"b"}]}`), now)
		if failure != nil || !got.Handled || got.AuthID != tt.want {
			t.Fatalf("config %q chose %+v, %v; want %s", tt.yaml, got, failure, tt.want)
		}
	}
}

func TestRequestSchedulerLeavesPinnedMixedAndUnknownUnchanged(t *testing.T) {
	now := time.Unix(1800000000, 0)
	scheduler := newRequestScheduler(observerConfig{Policy: quotarotation.Config{MaxAge: time.Minute}})
	const candidate = `"Candidates":[{"ID":"a","Provider":"codex"}]`
	blocked := quotaEvidence{Windows: []quotarotation.RequestWindow{{Window: quotarotation.Window{
		Name: "weekly", ObservedAt: now, ResetAt: now.Add(time.Hour),
	}}}}
	scheduler.publish(&credentialSnapshot{Routing: map[credentialKey]quotaEvidence{{"codex", "a"}: blocked}}, now)
	for _, raw := range []string{
		`{"Providers":["codex","claude"],"Model":"test",` + candidate + `}`,
		`{"Providers":["codex","commandcode"],"Model":"test",` + candidate + `}`,
		`{"Providers":["codex"],"Model":"test","Options":{"Metadata":{"pinned_auth_id":"a"}},` + candidate + `}`,
		`{"Providers":["codex"],"Model":"test","Candidates":[{"Provider":"codex","ID":"unmatched"}]}`,
		`{"Providers":["commandcode"],"Model":"test","Candidates":[{"Provider":"commandcode","ID":"a"}]}`,
		`{"Providers":["unknown"],"Model":"test","Candidates":[{"Provider":"unknown","ID":"a"}]}`,
		`{"Provider":"claude","Providers":["codex"],"Model":"test",` + candidate + `}`,
		`{"Providers":["codex"],"Model":"test","Candidates":[{"Provider":"claude","ID":"a"}]}`,
	} {
		if got, err := scheduler.pick(json.RawMessage(raw), now); err != nil || got.Handled || got.AuthID != "" {
			t.Fatalf("unhandled request %s selected/rejected: %+v, %v", raw, got, err)
		}
	}
	raw := json.RawMessage(`{"Providers":["codex"],"Model":"test",` + candidate + `}`)
	if _, err := scheduler.pick(raw, now); err == nil || err.HTTPStatus != http.StatusTooManyRequests || err.Scope != "request" {
		t.Fatalf("all exhausted = %v, want request-specific 429", err)
	}
	if got, err := scheduler.pick(raw, now.Add(2*time.Minute)); err != nil || got.Handled {
		t.Fatalf("stale percentage is not proof of exhaustion: %+v, %v", got, err)
	}
	withUnknown := json.RawMessage(`{"Providers":["codex"],"Model":"test","Candidates":[{"Provider":"codex","ID":"a","Priority":10},{"Provider":"codex","ID":"unknown"}]}`)
	if got, err := scheduler.pick(withUnknown, now); err != nil || !got.Handled || got.AuthID != "unknown" {
		t.Fatalf("quota-blocked A was not excluded in favor of unknown fallback: %+v, %v", got, err)
	}
}

func TestWeeklyResetForNewSessions(t *testing.T) {
	now := time.Unix(1800000000, 0)
	for _, route := range []struct{ provider, model, tier string }{
		{"codex", codexSolModel, "ultrafast"}, {"codex", codexSolModel, "priority"},
		{"codex", "gpt-6.2-astra", "priority"}, {"codex", codexSolModel, "auto"}, {"claude", "test-model", ""},
	} {
		t.Run(route.provider+"/"+route.model+"/"+route.tier, func(t *testing.T) {
			s := newRequestScheduler(observerConfig{SolUltrafastIDs: map[string]bool{"a": true, "b": true}, Policy: quotarotation.Config{MaxAge: time.Hour}})
			quota := func(weekly, short int) quotaEvidence {
				var q quotaEvidence
				for name, hours := range map[string]int{"weekly": weekly, "5h": short} {
					q.Windows = append(q.Windows, quotarotation.RequestWindow{Window: quotarotation.Window{Name: name, ObservedAt: now, ResetAt: now.Add(time.Duration(hours) * time.Hour), RemainingPct: 50}})
				}
				return q
			}
			publish := func(a, b int) {
				s.publish(&credentialSnapshot{Routing: map[credentialKey]quotaEvidence{{route.provider, "a"}: quota(a, 1), {route.provider, "b"}: quota(b, 3)}}, now)
			}
			pick := func(session, want string) {
				t.Helper()
				raw := fmt.Sprintf(`{"Model":%[1]q,"Providers":[%[2]q],"Options":{"Metadata":{"service_tier":%[3]q,"caller_scope":"same","canonical_session_id":%[4]q}},"Candidates":[{"Provider":%[2]q,"ID":"a"},{"Provider":%[2]q,"ID":"b"}]}`, route.model, route.provider, route.tier, session)
				if got, err := s.pick(json.RawMessage(raw), now); err != nil || got.AuthID != want {
					t.Fatalf("session %q: got %+v, %v; want %s", session, got, err, want)
				}
			}
			publish(24, 96)
			pick("old", "a")
			pick("", "a")
			publish(96, 24)
			pick("old", "a")
			pick("new", "b")
			pick("", "b")
		})
	}
}

func TestStickyPreferenceEvictsLeastRecentlyUsed(t *testing.T) {
	scheduler := newRequestScheduler(observerConfig{})
	keyFor := func(provider, model string) [32]byte {
		key, _ := affinityKey(provider, model, nil, false)
		return key
	}
	for i := range stickyCapacity {
		key := keyFor("codex", fmt.Sprint(i))
		scheduler.remember(key, "fixture", nil)
	}
	first, second := keyFor("codex", "0"), keyFor("codex", "1")
	scheduler.remember(first, "fixture", scheduler.sticky[first])
	scheduler.remember(keyFor("claude", "0"), "fixture", nil)
	if len(scheduler.sticky) != stickyCapacity || scheduler.lru.Len() != stickyCapacity ||
		scheduler.sticky[first] == nil || scheduler.sticky[second] != nil {
		t.Fatal("sticky preference cache failed to evict the least recently used entry")
	}
}
