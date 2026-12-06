package quotarotation

import (
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"
)

func TestDecideRequestPreferredStickinessAndFallback(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	cfg := RequestConfig{MaxAge: time.Minute}
	req := Request{Now: now, Provider: "codex", Model: "model-a"}
	accounts := []RequestAccount{
		codexRequestAccount("current", -1, quotaRequestWindow(now, "weekly", "", 70, 48*time.Hour)),
		codexRequestAccount("high", 10, quotaRequestWindow(now, "weekly", "", 4.99, 25*time.Hour)),
	}
	check := func(wantID, wantReason string) {
		t.Helper()
		assertRequestChoice(t, DecideRequest(req, accounts, cfg), wantID, wantReason)
	}
	check("current", "selected") // Preferred class wins even against a higher-priority fallback.
	req.CurrentAccountID = "current"
	for _, pct := range []float64{5.01, 4.99, 5.01} {
		accounts[1].Windows[0].RemainingPct = pct
		check("current", "retained") // Newly preferred, higher priority does not cause churn.
	}
	req.CurrentAccountID = ""
	check("high", "selected") // Without stickiness, host priority wins within the preferred class.
	req.CurrentAccountID = "current"
	accounts[0].Windows[0].RemainingPct = 5
	check("high", "selected") // At the soft boundary, switch to a preferred account.
	req.CurrentAccountID = "high"
	accounts[1].Windows[0].RemainingPct = 4.99
	check("high", "retained") // Without a preferred alternative, low quota can still be used.
	accounts[0].Windows[0].RemainingPct = 70
	accounts[0].Disabled = true
	check("high", "retained") // Manual disable overrides fresh positive quota.
	accounts[1].Blocks = []RequestBlock{{Model: req.Model, Window: "weekly"}}
	check("", "no_eligible_account")
	accounts[0].Disabled = false
	check("current", "selected") // Once blocked, the current ID no longer carries weight.
	req.CurrentAccountID = "high"
	assertRequestChoice(t, DecideRequest(req, accounts[:1], cfg), "current", "selected")
}

func TestDecideRequestFallbackQualityDoesNotOverrideStickinessOrPriority(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	cfg := RequestConfig{MaxAge: time.Minute}
	req := Request{Now: now, Provider: "codex", Model: "model-a", CurrentAccountID: "a-unknown"}
	accounts := []RequestAccount{
		codexRequestAccount("a-unknown", 1),
		codexRequestAccount("b-known-low", 1, quotaRequestWindow(now, "weekly", "", 5, 48*time.Hour)),
	}
	assertRequestChoice(t, DecideRequest(req, accounts, cfg), "a-unknown", "retained")
	req.CurrentAccountID = ""
	assertRequestChoice(t, DecideRequest(req, accounts, cfg), "b-known-low", "selected")
	req.CurrentAccountID = "b-known-low"
	accounts[0].Priority++
	assertRequestChoice(t, DecideRequest(req, accounts, cfg), "a-unknown", "selected")
}

func TestDecideRequestReserveReleaseAndHardFloor(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	req := Request{Now: now, Provider: "codex", Model: "model-a", CurrentAccountID: "a"}
	for _, tt := range []struct {
		name, window string
		untilReset   time.Duration
		remaining    float64
		soft, floor  *float64
		status       RequestStatus
		reason       string
	}{
		{name: "weekly reserve outside release", window: "weekly", untilReset: 25 * time.Hour, remaining: 5, status: RequestFallback, reason: "soft_reserve"},
		{name: "weekly exact release start", window: "weekly", untilReset: 24 * time.Hour, remaining: 5, status: RequestFallback, reason: "soft_reserve"},
		{name: "weekly halfway exact reserve", window: "weekly", untilReset: 12 * time.Hour, remaining: 3, status: RequestFallback, reason: "soft_reserve"},
		{name: "weekly halfway just above reserve", window: "weekly", untilReset: 12 * time.Hour, remaining: 3.01, status: RequestPreferred, reason: "above_reserve"},
		{name: "five hour exact release start", window: "5h", untilReset: time.Hour, remaining: 5, status: RequestFallback, reason: "soft_reserve"},
		{name: "five hour halfway exact reserve", window: "5h", untilReset: 30 * time.Minute, remaining: 3, status: RequestFallback, reason: "soft_reserve"},
		{name: "five hour near reset just above reserve", window: "5h", untilReset: time.Second, remaining: 1.01, status: RequestPreferred, reason: "above_reserve"},
		{name: "five hour never preference at one percent", window: "5h", untilReset: time.Second, remaining: 1, status: RequestFallback, reason: "soft_reserve"},
		{name: "other bucket is not released", window: "monthly", untilReset: time.Second, remaining: 4, status: RequestFallback, reason: "soft_reserve"},
		{name: "override releases from its base", window: "5h", untilReset: 30 * time.Minute, remaining: 5.5, soft: new(10.0), status: RequestFallback, reason: "soft_reserve"},
		{name: "override below one is not raised", window: "5h", untilReset: time.Second, remaining: 0.75, soft: new(0.5), status: RequestPreferred, reason: "above_reserve"},
		{name: "hard floor stays put near reset", window: "5h", untilReset: time.Second, remaining: 2, floor: new(2.0), status: RequestBlocked, reason: "hard_floor"},
		{name: "slightly above floor stays available", window: "5h", untilReset: 30 * time.Minute, remaining: 2.01, floor: new(2.0), status: RequestFallback, reason: "soft_reserve"},
		{name: "fresh zero blocks without a hard floor", window: "weekly", untilReset: time.Hour, remaining: 0, status: RequestBlocked, reason: "exhausted"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			account := codexRequestAccount("a", 0, quotaRequestWindow(now, tt.window, "", tt.remaining, tt.untilReset))
			cfg := RequestConfig{MaxAge: time.Minute, SoftReservePct: tt.soft, HardFloorPct: tt.floor}
			got := DecideRequest(req, []RequestAccount{account}, cfg)
			assertRequestAssessment(t, got, "a", tt.status, tt.reason)
			if tt.status == RequestBlocked {
				assertRequestChoice(t, got, "", "no_eligible_account")
			} else {
				assertRequestChoice(t, got, "a", "retained")
			}
		})
	}
}

func TestDecideRequestQuotaScopes(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	scope := "model-a"
	for _, tt := range []struct {
		name, model, window, reason string
		remaining                   float64
		denial                      bool
		wantA, wantB                RequestStatus
	}{
		{name: "exact model exhaustion", model: scope, window: "weekly", reason: "exhausted", wantA: RequestBlocked, wantB: RequestPreferred},
		{name: "shared exhaustion", window: "5h", reason: "exhausted", wantA: RequestBlocked, wantB: RequestBlocked},
		{name: "unknown model casing does not apply", model: "Model-a", window: "weekly", reason: "above_reserve", wantA: RequestPreferred, wantB: RequestPreferred},
		{name: "exact model soft reserve affects class only", model: scope, window: "5h", remaining: 3, reason: "soft_reserve", wantA: RequestFallback, wantB: RequestPreferred},
		{name: "exact model denial wins over fresh percent", model: scope, window: "weekly", denial: true, reason: "provider_block", wantA: RequestBlocked, wantB: RequestPreferred},
		{name: "shared denial wins over fresh percent", window: "weekly", denial: true, reason: "provider_block", wantA: RequestBlocked, wantB: RequestBlocked},
	} {
		t.Run(tt.name, func(t *testing.T) {
			account := codexRequestAccount("a", 0, quotaRequestWindow(now, "weekly", "", 60, 48*time.Hour))
			if tt.denial {
				account.Blocks = []RequestBlock{{Model: tt.model, Window: tt.window}}
			} else {
				account.Windows = append(account.Windows, quotaRequestWindow(now, tt.window, tt.model, tt.remaining, 48*time.Hour))
			}
			otherProvider := RequestAccount{ID: "a", Provider: "different", Disabled: true}
			req := Request{Now: now, Provider: "codex", Model: scope}
			cfg := RequestConfig{MaxAge: time.Minute}
			gotA := DecideRequest(req, []RequestAccount{otherProvider, account}, cfg)
			if len(gotA.Assessments) != 1 {
				t.Fatalf("assessment contains other provider: %+v", gotA)
			}
			a := assertRequestAssessment(t, gotA, "a", tt.wantA, tt.reason)
			if a.Status != RequestPreferred && a.Window != tt.window {
				t.Errorf("deciding window = %q, want %q", a.Window, tt.window)
			}
			req.Model = "model-b"
			wantReasonB := tt.reason
			if tt.wantB == RequestPreferred {
				wantReasonB = "above_reserve"
			}
			assertRequestAssessment(t, DecideRequest(req, []RequestAccount{account}, cfg), "a", tt.wantB, wantReasonB)
		})
	}
}

func TestDecideRequestSoftReserveOverridesRespectExactModelScope(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	cfg := RequestConfig{
		MaxAge: time.Minute, SoftReservePct: new(5.0),
		AccountReservePct: map[string]float64{"a": 1},
		WindowReservePct:  map[string]map[string]float64{"a": {"weekly": 10}},
	}
	a := codexRequestAccount("a", 10, quotaRequestWindow(now, "5h", "", 70, 3*time.Hour),
		quotaRequestWindow(now, "weekly", "model-a", 8, 48*time.Hour))
	b := codexRequestAccount("b", 0, quotaRequestWindow(now, "weekly", "", 60, 48*time.Hour))
	req := Request{Now: now, Provider: "codex", Model: "model-a"}
	got := DecideRequest(req, []RequestAccount{a, b}, cfg)
	assertRequestChoice(t, got, "b", "selected")
	assertRequestAssessment(t, got, "a", RequestFallback, "soft_reserve")

	req.Model = "model-b"
	got = DecideRequest(req, []RequestAccount{a, b}, cfg)
	assertRequestChoice(t, got, "a", "selected")
	assertRequestAssessment(t, got, "a", RequestPreferred, "above_reserve")

	a.Windows[1].Model = ""
	for _, model := range []string{"model-a", "model-b"} {
		req.Model = model
		got = DecideRequest(req, []RequestAccount{a, b}, cfg)
		assertRequestChoice(t, got, "b", "selected")
		assertRequestAssessment(t, got, "a", RequestFallback, "soft_reserve")
	}

	cfg.HardFloorPct = new(8.0)
	cfg.WindowReservePct["a"]["weekly"] = 0
	got = DecideRequest(req, []RequestAccount{a, b}, cfg)
	assertRequestAssessment(t, got, "a", RequestBlocked, "hard_floor")
}

func TestDecideRequestUnknownQuotaAndRecovery(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	req := Request{Now: now, Provider: "codex", Model: "model-a"}
	cfg := RequestConfig{MaxAge: time.Minute, HardFloorPct: new(1.0)}
	for _, tt := range []struct {
		name   string
		change func(*RequestAccount)
	}{
		{"missing snapshot", func(a *RequestAccount) { a.Windows = nil }},
		{"only unrelated windows", func(a *RequestAccount) { a.Windows[0].Model = "model-b" }},
		{"expected window placeholder", func(a *RequestAccount) { a.Windows[0] = RequestWindow{Window: Window{Name: "weekly"}} }},
		{"stale zero", func(a *RequestAccount) { a.Windows[0].ObservedAt = now.Add(-cfg.MaxAge - time.Nanosecond) }},
		{"future zero", func(a *RequestAccount) { a.Windows[0].ObservedAt = now.Add(time.Nanosecond) }},
		{"malformed percentage", func(a *RequestAccount) { a.Windows[0].RemainingPct = math.NaN() }},
		{"conflicting duplicate bucket", func(a *RequestAccount) {
			a.Windows = append(a.Windows, quotaRequestWindow(now, "weekly", "", 50, time.Hour))
		}},
		{"missing reset", func(a *RequestAccount) { a.Windows[0].ResetAt = time.Time{} }},
		{"reset reached", func(a *RequestAccount) { a.Windows[0].ResetAt = now }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			account := codexRequestAccount("a", 0, quotaRequestWindow(now, "weekly", "", 0, time.Hour))
			tt.change(&account)
			got := DecideRequest(req, []RequestAccount{account}, cfg)
			assertRequestChoice(t, got, "a", "selected")
			if a := assertRequestAssessment(t, got, "a", RequestFallback, "unknown_quota"); !a.ResetAt.IsZero() {
				t.Errorf("inferred a reset for unknown data: %+v", a)
			}
		})
	}
	// A stale applicable bucket does not obscure fresh exhaustion in another bucket.
	account := codexRequestAccount("a", 0, quotaRequestWindow(now, "weekly", "", 0, time.Hour),
		RequestWindow{Window: Window{Name: "5h"}})
	assertRequestAssessment(t, DecideRequest(req, []RequestAccount{account}, cfg), "a", RequestBlocked, "exhausted")
	account.Windows[0].ObservedAt = now.Add(-cfg.MaxAge)
	assertRequestAssessment(t, DecideRequest(req, []RequestAccount{account}, cfg), "a", RequestBlocked, "exhausted")
	account.Windows[0].RemainingPct = 4
	assertRequestAssessment(t, DecideRequest(req, []RequestAccount{account}, cfg), "a", RequestFallback, "unknown_quota")
}

func TestDecideRequestProviderDenialExpiresWithoutInferringRefresh(t *testing.T) {
	reset := time.Unix(1_800_000_000, 0)
	req := Request{Now: reset.Add(-time.Second), Provider: "codex", Model: "model-a"}
	cfg := RequestConfig{MaxAge: time.Minute}
	account := codexRequestAccount("a", 0, quotaRequestWindow(req.Now, "weekly", "", 80, 48*time.Hour))
	account.Blocks = []RequestBlock{{Window: "weekly", ResetAt: reset}}
	check := func(status RequestStatus, reason string) RequestAssessment {
		t.Helper()
		return assertRequestAssessment(t, DecideRequest(req, []RequestAccount{account}, cfg), "a", status, reason)
	}
	if a := check(RequestBlocked, "provider_block"); !a.ResetAt.Equal(reset) {
		t.Errorf("reset = %s, want %s", a.ResetAt, reset)
	}
	req.Now = reset
	check(RequestFallback, "unknown_quota") // Pre-denial-reset sample is not evidence of recovery.
	account.Windows[0].RemainingPct = 0
	check(RequestFallback, "unknown_quota") // Pre-reset zero also cannot continue to block.
	account.Windows[0] = quotaRequestWindow(req.Now, "weekly", req.Model, 80, 48*time.Hour)
	check(RequestFallback, "unknown_quota") // An exact model reading does not refresh a shared bucket.
	account.Windows[0].Model = ""
	check(RequestPreferred, "above_reserve")
	account.Blocks[0].ResetAt = time.Time{}
	check(RequestBlocked, "provider_block") // No authoritative deadline; adapter must clear.
	account.Blocks = nil
	check(RequestPreferred, "above_reserve")
}

func TestDecideRequestUsesEarliestComparableResetAmongTies(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	req := Request{Now: now, Provider: "codex", Model: "model-a"}
	cfg := RequestConfig{MaxAge: time.Minute}
	window := func(name, model string, hours time.Duration) RequestWindow {
		return quotaRequestWindow(now, name, model, 60, hours*time.Hour)
	}
	for _, tt := range []struct {
		name string
		a, b []RequestWindow
		want string
	}{
		{"earliest comparable reset wins even if not weekly", []RequestWindow{window("weekly", "", 24), window("5h", "", 3)},
			[]RequestWindow{window("weekly", "", 48), window("5h", "", 2)}, "b"},
		{"ignore sooner incomparable names", []RequestWindow{window("weekly", "", 48), window("5h", "", 1)},
			[]RequestWindow{window("weekly", "", 24)}, "b"},
		{"same name different scope is incomparable", []RequestWindow{window("weekly", "", 48)},
			[]RequestWindow{window("weekly", req.Model, 24)}, "a"},
		{"same exact model is comparable", []RequestWindow{window("weekly", req.Model, 48)},
			[]RequestWindow{window("weekly", req.Model, 24)}, "b"},
		{"equal earliest resets tie by ID", []RequestWindow{window("weekly", "", 48), window("5h", "", 2)},
			[]RequestWindow{window("weekly", "", 24), window("5h", "", 2)}, "a"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			accounts := []RequestAccount{codexRequestAccount("b", -1, tt.b...), codexRequestAccount("a", -1, tt.a...)}
			assertRequestChoice(t, DecideRequest(req, accounts, cfg), tt.want, "selected")
		})
	}
	// Pairwise comparison would cycle; no reset is comparable across the tier.
	accounts := []RequestAccount{
		codexRequestAccount("a", 0, window("weekly", "", 24), window("long", "", 4)),
		codexRequestAccount("b", 0, window("weekly", "", 48), window("5h", "", 1)),
		codexRequestAccount("c", 0, window("long", "", 3), window("5h", "", 2)),
	}
	assertRequestChoice(t, DecideRequest(req, accounts, cfg), "a", "selected")
}

func TestDecideRequestRejectsInvalidInputs(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	req := Request{Now: now, Provider: "codex", Model: "model-a", CurrentAccountID: "same"}
	cfg := RequestConfig{MaxAge: time.Minute}
	accounts := []RequestAccount{
		codexRequestAccount("same", 10),
		{ID: "same", Provider: "codex", Disabled: true},
		codexRequestAccount(" ", 100),
		codexRequestAccount("valid", -10),
	}
	got := DecideRequest(req, accounts, cfg)
	assertRequestChoice(t, got, "valid", "selected")
	assertRequestAssessment(t, got, "same", RequestBlocked, "ambiguous_account")
	if len(got.Assessments) != 2 {
		t.Errorf("want one assessment per nonblank provider account ID, got %+v", got.Assessments)
	}
	for _, invalid := range []Request{
		{Now: now, Model: req.Model}, {Now: now, Provider: " ", Model: req.Model},
		{Now: now, Provider: req.Provider}, {Provider: req.Provider, Model: req.Model},
	} {
		assertRequestChoice(t, DecideRequest(invalid, accounts, cfg), "", "invalid_request")
	}
	for _, invalid := range []RequestConfig{
		{}, {MaxAge: time.Minute, SoftReservePct: new(-1.0)},
		{MaxAge: time.Minute, HardFloorPct: new(101.0)}, {MaxAge: time.Minute, HardFloorPct: new(math.NaN())},
	} {
		assertRequestChoice(t, DecideRequest(req, accounts, invalid), "", "invalid_config")
	}
}

func TestDecideRequestIsInvariantToPermutations(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	cfg := RequestConfig{MaxAge: time.Minute, HardFloorPct: new(1.0)}
	rng := rand.New(rand.NewPCG(45, 19))
	models := []string{"", "model-a", "model-b"}
	buckets := []string{"weekly", "5h", "monthly"}
	for trial := range 250 {
		accounts := make([]RequestAccount, 1+rng.IntN(10))
		for i := range accounts {
			a := codexRequestAccount(fmt.Sprint(rng.IntN(12)), rng.IntN(5)-2)
			a.Disabled = rng.IntN(10) == 0
			if rng.IntN(5) == 0 {
				a.Provider = "other"
			}
			for range rng.IntN(7) {
				w := quotaRequestWindow(now, buckets[rng.IntN(len(buckets))], models[rng.IntN(len(models))],
					float64(rng.IntN(8)), time.Duration(rng.IntN(50))*time.Hour)
				w.ObservedAt = now.Add(-time.Duration(rng.IntN(3)) * time.Minute)
				a.Windows = append(a.Windows, w)
			}
			for range rng.IntN(3) {
				block := RequestBlock{Model: models[rng.IntN(len(models))], Window: buckets[rng.IntN(len(buckets))]}
				if rng.IntN(2) == 0 {
					block.ResetAt = now.Add(time.Duration(rng.IntN(3)-1) * time.Minute)
				}
				a.Blocks = append(a.Blocks, block)
			}
			accounts[i] = a
		}
		req := Request{Now: now, Provider: "codex", Model: "model-a", CurrentAccountID: fmt.Sprint(rng.IntN(15))}
		before := slices.Clone(accounts)
		for i, account := range accounts {
			before[i].Windows, before[i].Blocks = slices.Clone(account.Windows), slices.Clone(account.Blocks)
		}
		want := DecideRequest(req, accounts, cfg)
		if !reflect.DeepEqual(accounts, before) {
			t.Fatalf("trial %d: DecideRequest mutated the input", trial)
		}
		for range 10 {
			rng.Shuffle(len(accounts), func(i, j int) { accounts[i], accounts[j] = accounts[j], accounts[i] })
			for _, a := range accounts {
				rng.Shuffle(len(a.Windows), func(i, j int) { a.Windows[i], a.Windows[j] = a.Windows[j], a.Windows[i] })
				rng.Shuffle(len(a.Blocks), func(i, j int) { a.Blocks[i], a.Blocks[j] = a.Blocks[j], a.Blocks[i] })
			}
			if got := DecideRequest(req, accounts, cfg); !reflect.DeepEqual(got, want) {
				t.Fatalf("trial %d: DecideRequest() = %+v after permutation; want %+v", trial, got, want)
			}
		}
	}
}

func TestDecideRequestConcurrentReads(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	accounts := []RequestAccount{
		codexRequestAccount("a", 1, quotaRequestWindow(now, "weekly", "", 80, 48*time.Hour),
			quotaRequestWindow(now, "weekly", "model-a", 0, 48*time.Hour)),
		codexRequestAccount("b", 0, quotaRequestWindow(now, "5h", "", 80, time.Hour)),
	}
	cfg := RequestConfig{MaxAge: time.Minute}
	for _, tt := range []struct{ model, want string }{{"model-a", "b"}, {"model-b", "a"}} {
		t.Run(tt.model, func(t *testing.T) {
			t.Parallel()
			req := Request{Now: now, Provider: "codex", Model: tt.model}
			for range 100 {
				assertRequestChoice(t, DecideRequest(req, accounts, cfg), tt.want, "selected")
			}
		})
	}
}

func codexRequestAccount(id string, priority int, windows ...RequestWindow) RequestAccount {
	return RequestAccount{ID: id, Provider: "codex", Priority: priority, Windows: windows}
}

func quotaRequestWindow(now time.Time, name, model string, pct float64, untilReset time.Duration) RequestWindow {
	return RequestWindow{Window: Window{Name: name, RemainingPct: pct, ResetAt: now.Add(untilReset), ObservedAt: now}, Model: model}
}

func assertRequestChoice(t *testing.T, got RequestDecision, wantID, wantReason string) {
	t.Helper()
	if got.AccountID != wantID || got.Reason != wantReason {
		t.Fatalf("DecideRequest = %+v; want AccountID %q, Reason %q", got, wantID, wantReason)
	}
}

func assertRequestAssessment(t *testing.T, got RequestDecision, id string, status RequestStatus, reason string) RequestAssessment {
	t.Helper()
	for _, a := range got.Assessments {
		if a.AccountID == id {
			if a.Status != status || a.Reason != reason {
				t.Fatalf("assessment = %+v; want Status %q, Reason %q", a, status, reason)
			}
			return a
		}
	}
	t.Fatalf("DecideRequest = %+v; missing assessment for %q", got, id)
	return RequestAssessment{}
}
