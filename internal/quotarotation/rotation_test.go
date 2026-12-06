package quotarotation

import (
	"math"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestDecideReservePrecedence(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, tt := range []struct {
		name           string
		defaultReserve *float64
		accountReserve *float64
		windowReserve  *float64
		weeklyPct      float64
		shortPct       float64
		wantSelected   bool
	}{
		{name: "default equality blocks", weeklyPct: 5, shortPct: 100},
		{name: "just above default selects", weeklyPct: 5.01, shortPct: 80, wantSelected: true},
		{name: "short window also blocks", weeklyPct: 80, shortPct: 4},
		{name: "explicit default equality blocks", defaultReserve: new(15.0), weeklyPct: 15, shortPct: 80},
		{name: "explicit zero default selects above zero", defaultReserve: new(0.0), weeklyPct: 1, shortPct: 80, wantSelected: true},
		{name: "empty quota still blocks at zero reserve", defaultReserve: new(0.0), weeklyPct: 0, shortPct: 80},
		{name: "account overrides default", defaultReserve: new(15.0), accountReserve: new(2.0), weeklyPct: 3, shortPct: 4, wantSelected: true},
		{name: "account equality blocks", accountReserve: new(20.0), weeklyPct: 20, shortPct: 80},
		{name: "window overrides account", defaultReserve: new(25.0), accountReserve: new(20.0), windowReserve: new(0.0), weeklyPct: 1, shortPct: 30, wantSelected: true},
		{name: "window equality blocks", accountReserve: new(1.0), windowReserve: new(25.0), weeklyPct: 25, shortPct: 80},
		{name: "window override does not lower other reserves", accountReserve: new(20.0), windowReserve: new(1.0), weeklyPct: 2, shortPct: 18},
		{name: "window override without account override", windowReserve: new(1.0), weeklyPct: 2, shortPct: 80, wantSelected: true},
		{name: "full quota cannot exceed reserve of 100", windowReserve: new(100.0), weeklyPct: 100, shortPct: 80},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{MaxAge: time.Minute, DefaultReservePct: tt.defaultReserve}
			if tt.accountReserve != nil {
				cfg.AccountReservePct = map[string]float64{"test": *tt.accountReserve}
			}
			if tt.windowReserve != nil {
				cfg.WindowReservePct = map[string]map[string]float64{"test": {"weekly": *tt.windowReserve}}
			}
			account := Account{ID: "test", Windows: []Window{
				{Name: "weekly", RemainingPct: tt.weeklyPct, ResetAt: now.Add(24 * time.Hour), ObservedAt: now},
				{Name: "short", RemainingPct: tt.shortPct, ResetAt: now.Add(time.Hour), ObservedAt: now},
			}}
			want := Decision{Reason: "no_eligible_account"}
			if tt.wantSelected {
				want = Decision{AccountID: "test", Reason: "selected"}
			}
			assertDecision(t, Decide(now, []Account{account}, cfg), want)
		})
	}
}

func TestDecideRejectsInvalidGlobalInput(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	accounts := []Account{{ID: "test", Windows: []Window{freshWindow(now, "weekly", time.Hour)}}}
	for _, cfg := range []Config{
		{},
		{MaxAge: -time.Nanosecond},
		{MaxAge: time.Minute, DefaultReservePct: new(-1.0)},
		{MaxAge: time.Minute, DefaultReservePct: new(101.0)},
		{MaxAge: time.Minute, DefaultReservePct: new(math.NaN())},
		{MaxAge: time.Minute, DefaultReservePct: new(math.Inf(1))},
	} {
		assertDecision(t, Decide(now, accounts, cfg), Decision{Reason: "invalid_config"})
	}
	cfg := Config{MaxAge: time.Minute}
	assertDecision(t, Decide(now, nil, cfg), Decision{Reason: "no_eligible_account"})

	var zero time.Time
	accounts[0].Windows[0] = freshWindow(zero.Add(-time.Second), "weekly", time.Hour)
	assertDecision(t, Decide(zero, accounts, cfg), Decision{Reason: "no_eligible_account"})
}

func TestDecideIsolatesMalformedAccounts(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, tt := range []struct {
		name   string
		change func(*Account, *Config)
	}{
		{"empty ID", func(a *Account, _ *Config) { a.ID = "" }},
		{"blank ID", func(a *Account, _ *Config) { a.ID = " \t" }},
		{"empty windows", func(a *Account, _ *Config) { a.Windows = nil }},
		{"empty window name", func(a *Account, _ *Config) { a.Windows[0].Name = "" }},
		{"blank window name", func(a *Account, _ *Config) { a.Windows[0].Name = "\n " }},
		{"duplicate window name", func(a *Account, _ *Config) { a.Windows = append(a.Windows, a.Windows[0]) }},
		{"NaN remaining", func(a *Account, _ *Config) { a.Windows[0].RemainingPct = math.NaN() }},
		{"infinite remaining", func(a *Account, _ *Config) { a.Windows[0].RemainingPct = math.Inf(1) }},
		{"negative remaining", func(a *Account, _ *Config) { a.Windows[0].RemainingPct = -1 }},
		{"remaining above 100", func(a *Account, _ *Config) { a.Windows[0].RemainingPct = 101 }},
		{"missing observation time", func(a *Account, _ *Config) { a.Windows[0].ObservedAt = time.Time{} }},
		{"future observation", func(a *Account, _ *Config) { a.Windows[0].ObservedAt = now.Add(time.Nanosecond) }},
		{"stale observation", func(a *Account, c *Config) { a.Windows[0].ObservedAt = now.Add(-c.MaxAge - time.Nanosecond) }},
		{"missing reset time", func(a *Account, _ *Config) { a.Windows[0].ResetAt = time.Time{} }},
		{"reset now", func(a *Account, _ *Config) { a.Windows[0].ResetAt = now }},
		{"past reset", func(a *Account, _ *Config) { a.Windows[0].ResetAt = now.Add(-time.Nanosecond) }},
		{"invalid account override", func(a *Account, c *Config) {
			c.AccountReservePct = map[string]float64{a.ID: math.Inf(-1)}
			c.WindowReservePct = map[string]map[string]float64{a.ID: {"weekly": 0, "short": 0}}
		}},
		{"invalid window override", func(a *Account, c *Config) {
			c.WindowReservePct = map[string]map[string]float64{a.ID: {"weekly": -1}}
		}},
		{"invalid override for absent window", func(a *Account, c *Config) {
			c.WindowReservePct = map[string]map[string]float64{a.ID: {"other": math.NaN()}}
		}},
		{"blank override key", func(a *Account, c *Config) {
			c.WindowReservePct = map[string]map[string]float64{a.ID: {" ": 5}}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{MaxAge: time.Minute}
			accounts := []Account{
				{ID: "test", Priority: 1, Windows: []Window{freshWindow(now, "weekly", time.Hour), freshWindow(now, "short", time.Minute)}},
				{ID: "fallback", Windows: []Window{freshWindow(now, "weekly", 2*time.Hour)}},
			}
			tt.change(&accounts[0], &cfg)
			assertDecision(t, Decide(now, accounts, cfg), Decision{AccountID: "fallback", Reason: "selected"})
		})
	}
}

func TestDecideRejectsAllDuplicateAccountIDs(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	accounts := []Account{
		{ID: "test", Priority: 2, Windows: []Window{freshWindow(now, "weekly", time.Hour)}},
		{ID: "test", Priority: 1, Disabled: true},
		{ID: "fallback", Windows: []Window{freshWindow(now, "weekly", 2*time.Hour)}},
	}
	assertDecision(t, Decide(now, accounts, Config{MaxAge: time.Minute}), Decision{AccountID: "fallback", Reason: "selected"})
}

func TestDecideUsesExactNamesAndIgnoresOverridesForAbsentAccounts(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	accounts := []Account{{ID: "test", Windows: []Window{freshWindow(now, "weekly", time.Hour)}}}
	cfg := Config{
		MaxAge:            time.Minute,
		AccountReservePct: map[string]float64{" test ": math.NaN()},
		WindowReservePct:  map[string]map[string]float64{"test": {" weekly ": 100, "Weekly": 100}, "absent": {"weekly": math.NaN()}},
	}
	assertDecision(t, Decide(now, accounts, cfg), Decision{AccountID: "test", Reason: "selected"})
}

func TestDecideRequiresFreshRecoveryAndPreservesManualDisable(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	cfg := Config{MaxAge: time.Minute}
	accounts := []Account{{ID: "test", Windows: []Window{freshWindow(now, "weekly", time.Hour)}}}
	selected := Decision{AccountID: "test", Reason: "selected"}
	blocked := Decision{Reason: "no_eligible_account"}
	assertDecision(t, Decide(now.Add(cfg.MaxAge), accounts, cfg), selected)
	assertDecision(t, Decide(now.Add(cfg.MaxAge+time.Nanosecond), accounts, cfg), blocked)

	accounts[0].Windows[0].RemainingPct = 5
	assertDecision(t, Decide(now, accounts, cfg), blocked)
	reset := accounts[0].Windows[0].ResetAt
	assertDecision(t, Decide(reset.Add(time.Second), accounts, cfg), blocked)

	now = reset.Add(time.Second)
	accounts[0].Windows[0] = freshWindow(now, "weekly", time.Hour)
	assertDecision(t, Decide(now, accounts, cfg), selected)
	accounts[0].Disabled = true
	accounts[0].Windows[0] = freshWindow(now.Add(time.Second), "weekly", time.Hour)
	assertDecision(t, Decide(now.Add(time.Second), accounts, cfg), blocked)
}

func TestDecideRanksByPriorityThenLikeWindowResets(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	weekly := func(hours time.Duration) Window { return freshWindow(now, "weekly", hours*time.Hour) }
	short := func(hours time.Duration) Window { return freshWindow(now, "short", hours*time.Hour) }
	long := func(hours time.Duration) Window { return freshWindow(now, "long", hours*time.Hour) }
	for _, tt := range []struct {
		name     string
		accounts []Account
		wantID   string
	}{
		{
			name: "highest eligible priority even when negative",
			accounts: []Account{
				{ID: "a", Priority: -2, Windows: []Window{weekly(1)}},
				{ID: "b", Priority: -1, Windows: []Window{weekly(2)}},
				{ID: "excluded", Priority: 2, Disabled: true, Windows: []Window{weekly(1)}},
			},
			wantID: "b",
		},
		{
			name: "weekly before a conflicting short reset",
			accounts: []Account{
				{ID: "a", Windows: []Window{weekly(48), short(1)}},
				{ID: "b", Windows: []Window{short(2), weekly(24)}},
				{ID: "lower", Priority: -1, Windows: []Window{long(1)}},
			},
			wantID: "b",
		},
		{
			name: "other shared windows in lexical order after tied weekly",
			accounts: []Account{
				{ID: "a", Windows: []Window{weekly(24), short(1), long(4)}},
				{ID: "b", Windows: []Window{short(2), long(3), weekly(24)}},
			},
			wantID: "b",
		},
		{
			name: "unshared weekly does not prevent a shared short comparison",
			accounts: []Account{
				{ID: "a", Windows: []Window{weekly(24), short(2)}},
				{ID: "b", Windows: []Window{short(1)}},
			},
			wantID: "b",
		},
		{
			name: "no comparison across unlike windows",
			accounts: []Account{
				{ID: "b", Windows: []Window{short(1)}},
				{ID: "a", Windows: []Window{weekly(24)}},
			},
			wantID: "a",
		},
		{
			name: "exact shared resets break ties by ID",
			accounts: []Account{
				{ID: "b", Windows: []Window{long(2), weekly(24)}},
				{ID: "a", Windows: []Window{weekly(24), long(2)}},
			},
			wantID: "a",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assertDecision(t, Decide(now, tt.accounts, Config{MaxAge: time.Minute}), Decision{AccountID: tt.wantID, Reason: "selected"})
		})
	}
}

func TestDecideIsInvariantToAccountAndWindowPermutation(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	// Pairwise comparison would lead to a cycle: a beats b on weekly, b
	// beats c on short, and c beats a on long. The tier has no shared name.
	accounts := []Account{
		{ID: "a", Windows: []Window{freshWindow(now, "weekly", 24*time.Hour), freshWindow(now, "long", 4*time.Hour)}},
		{ID: "b", Windows: []Window{freshWindow(now, "weekly", 48*time.Hour), freshWindow(now, "short", time.Hour)}},
		{ID: "c", Windows: []Window{freshWindow(now, "long", 3*time.Hour), freshWindow(now, "short", 2*time.Hour)}},
	}
	cfg := Config{MaxAge: time.Minute}
	want := Decision{AccountID: "a", Reason: "selected"}
	for i := range accounts {
		for j := range accounts {
			if i == j {
				continue
			}
			order := []int{i, j, 3 - i - j}
			for mask := range 1 << len(accounts) {
				var permuted []Account
				for index, at := range order {
					a := accounts[at]
					a.Windows = slices.Clone(a.Windows)
					if mask&(1<<index) != 0 {
						slices.Reverse(a.Windows)
					}
					permuted = append(permuted, a)
				}
				if got := Decide(now, permuted, cfg); got != want {
					t.Fatalf("Decide for order %v, window reverse mask %03b = %+v, want %+v", order, mask, got, want)
				}
			}
		}
	}
}

func TestDecideConcurrentReadOnlySnapshots(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	fixture := func() ([]Account, Config) {
		return []Account{
			{ID: "z", Windows: []Window{freshWindow(now, "weekly", 24*time.Hour), freshWindow(now, "short", 2*time.Hour)}},
			{ID: "a", Windows: []Window{freshWindow(now, "short", time.Hour), freshWindow(now, "weekly", 48*time.Hour)}},
		}, Config{
			MaxAge:            time.Minute,
			DefaultReservePct: new(6.0),
			AccountReservePct: map[string]float64{"z": 2},
			WindowReservePct:  map[string]map[string]float64{"a": {"short": 8}},
		}
	}
	accounts, cfg := fixture()
	want := Decision{AccountID: "z", Reason: "selected"}
	var workers sync.WaitGroup
	for range 16 {
		workers.Go(func() {
			for range 32 {
				if got := Decide(now, accounts, cfg); got != want {
					t.Errorf("Decide = %+v, want %+v", got, want)
					return
				}
			}
		})
	}
	workers.Wait()
	wantAccounts, wantConfig := fixture()
	if !reflect.DeepEqual(accounts, wantAccounts) || !reflect.DeepEqual(cfg, wantConfig) {
		t.Fatal("Decide modified its inputs")
	}
}

func freshWindow(now time.Time, name string, resetIn time.Duration) Window {
	return Window{Name: name, RemainingPct: 80, ResetAt: now.Add(resetIn), ObservedAt: now}
}

func assertDecision(t *testing.T, got, want Decision) {
	t.Helper()
	if got != want {
		t.Fatalf("Decide = %+v, want %+v", got, want)
	}
}
