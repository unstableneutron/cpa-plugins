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
	s := newRequestScheduler(cfg)
	const pair = `[{"Provider":"codex","ID":"business","Priority":100},{"Provider":"codex","ID":"pro"}]`
	for _, tt := range []struct {
		tier, pin, candidates, want string
		status                      int
	}{
		{"ultrafast", "", pair, "pro", 0},
		{"ultrafast", "pro", pair, "pro", 0},
		{"ultrafast", "business", pair, "", 409},
		{"ultrafast", "", `[{"Provider":"codex","ID":"business"}]`, "", 429},
		{"priority", "business", pair, "", 0},
		{"auto", "", pair, "", 0},
	} {
		raw := fmt.Sprintf(`{"Model":"gpt-6.2-sol","Providers":["codex"],"Options":{"Metadata":{"service_tier":%q,"pinned_auth_id":%q}},"Candidates":%s}`, tt.tier, tt.pin, tt.candidates)
		got, failure := s.pick(json.RawMessage(raw), now)
		if got.AuthID != tt.want || got.Handled != (tt.want != "") || (failure != nil) != (tt.status != 0) || (failure != nil && (failure.HTTPStatus != tt.status || failure.Scope != "request")) {
			t.Fatalf("%s: %+v %v", raw, got, failure)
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

func TestStickyPreferenceEvictsLeastRecentlyUsed(t *testing.T) {
	scheduler := newRequestScheduler(observerConfig{})
	for i := range stickyCapacity {
		key := stickyKey("codex", fmt.Sprint(i), nil)
		scheduler.remember(key, "fixture", nil)
	}
	first, second := stickyKey("codex", "0", nil), stickyKey("codex", "1", nil)
	scheduler.remember(first, "fixture", scheduler.sticky[first])
	scheduler.remember(stickyKey("claude", "0", nil), "fixture", nil)
	if len(scheduler.sticky) != stickyCapacity || scheduler.lru.Len() != stickyCapacity ||
		scheduler.sticky[first] == nil || scheduler.sticky[second] != nil {
		t.Fatal("sticky preference cache failed to evict the least recently used entry")
	}
}
