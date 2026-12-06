// Package quotarotation selects accounts from scoped quota snapshots.
// It does not change account state or route requests.
package quotarotation

import (
	"slices"
	"strings"
	"time"
)

const defaultReservePct float64 = 5

// Window is one observed quota bucket. Names are matched exactly; use "weekly"
// for the Codex weekly quota.
type Window struct {
	Name         string
	RemainingPct float64
	ResetAt      time.Time
	ObservedAt   time.Time
}

// Account is an account snapshot. IDs are matched exactly.
type Account struct {
	ID       string
	Priority int
	Disabled bool
	Windows  []Window
}

// Config supplies a positive MaxAge and optional reserve percentages in [0, 100].
// Window overrides take precedence over account overrides, then the default (5
// when nil). Malformed overrides for a supplied account exclude that account.
// Overrides for accounts not in the snapshot are ignored.
type Config struct {
	DefaultReservePct *float64
	AccountReservePct map[string]float64
	WindowReservePct  map[string]map[string]float64 // Account ID, then window name.
	MaxAge            time.Duration
}

// Decision is a prediction only. AccountID is empty unless Reason is "selected";
// the other reasons are "no_eligible_account" and "invalid_config".
type Decision struct {
	AccountID string
	Reason    string
}

type candidate struct {
	id     string
	resets map[string]time.Time
}

// Decide considers only enabled, unambiguous accounts with at least one window
// and with every window fresh, not yet reset, and strictly above its reserve.
// An observation is fresh if it is no later than now and at most MaxAge old.
// Within the highest eligible priority, compare earlier resets lexicographically
// by window: "weekly" first, then other names in lexical order. Only names shared
// by the entire tier participate; remaining ties go to the lowest lexical ID.
// Decide is safe to call concurrently on snapshots that are not being modified.
func Decide(now time.Time, accounts []Account, cfg Config) Decision {
	reserve := defaultReservePct
	if cfg.DefaultReservePct != nil {
		reserve = *cfg.DefaultReservePct
	}
	if cfg.MaxAge <= 0 || !validPct(reserve) {
		return Decision{Reason: "invalid_config"}
	}
	noEligible := Decision{Reason: "no_eligible_account"}
	if now.IsZero() {
		return noEligible
	}
	now = now.Round(0) // Compare snapshot timestamps as wall times.
	oldest := now.Add(-cfg.MaxAge)

	counts := make(map[string]int, len(accounts))
	for _, account := range accounts {
		counts[account.ID]++
	}
	var tier []candidate
	var priority int
	for _, account := range accounts {
		if account.Disabled || strings.TrimSpace(account.ID) == "" || counts[account.ID] != 1 ||
			(len(tier) != 0 && account.Priority < priority) {
			continue
		}
		resets := eligibleResets(now, oldest, account, cfg, reserve)
		if len(resets) == 0 {
			continue
		}
		if len(tier) == 0 || account.Priority > priority {
			priority = account.Priority
			tier = tier[:0]
		}
		tier = append(tier, candidate{id: account.ID, resets: resets})
	}
	if len(tier) == 0 {
		return noEligible
	}
	best := tier[0]
	if len(tier) > 1 {
		names := sharedWindowNames(tier)
		for _, other := range tier[1:] {
			if precedes(other, best, names) {
				best = other
			}
		}
	}
	return Decision{AccountID: best.id, Reason: "selected"}
}

func eligibleResets(now, oldest time.Time, account Account, cfg Config, reserve float64) map[string]time.Time {
	if len(account.Windows) == 0 {
		return nil
	}
	if override, ok := cfg.AccountReservePct[account.ID]; ok {
		if !validPct(override) {
			return nil
		}
		reserve = override
	}
	overrides := cfg.WindowReservePct[account.ID]
	for name, pct := range overrides {
		if strings.TrimSpace(name) == "" || !validPct(pct) {
			return nil
		}
	}
	resets := make(map[string]time.Time, len(account.Windows))
	for _, window := range account.Windows {
		if strings.TrimSpace(window.Name) == "" || !validPct(window.RemainingPct) ||
			window.ResetAt.IsZero() || !window.ResetAt.After(now) ||
			window.ObservedAt.IsZero() || window.ObservedAt.After(now) || window.ObservedAt.Before(oldest) {
			return nil
		}
		if _, duplicate := resets[window.Name]; duplicate {
			return nil
		}
		windowReserve := reserve
		if override, ok := overrides[window.Name]; ok {
			windowReserve = override
		}
		if window.RemainingPct <= windowReserve {
			return nil
		}
		resets[window.Name] = window.ResetAt.Round(0)
	}
	return resets
}

func validPct(pct float64) bool {
	return pct >= 0 && pct <= 100
}

func sharedWindowNames(tier []candidate) []string {
	names := make([]string, 0, len(tier[0].resets))
	var weekly bool
nextName:
	for name := range tier[0].resets {
		for _, other := range tier[1:] {
			if _, ok := other.resets[name]; !ok {
				continue nextName
			}
		}
		if name == "weekly" {
			weekly = true
		} else {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	if weekly {
		names = slices.Insert(names, 0, "weekly")
	}
	return names
}

func precedes(a, b candidate, names []string) bool {
	for _, name := range names {
		if order := a.resets[name].Compare(b.resets[name]); order != 0 {
			return order < 0
		}
	}
	return a.id < b.id
}
