package quotarotation

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"
)

// Request identifies one provider/model scope. CurrentAccountID, when set, is
// the previous selection for this same scope, not a routing pin.
type Request struct {
	Now                               time.Time
	Provider, Model, CurrentAccountID string
	PreferWeeklyReset                 bool // Break unbound preferred-tier ties on the shared weekly reset first.
}

// RequestAccount describes one host-supplied candidate. Provider and ID are
// matched exactly; no other provider's candidates are considered.
type RequestAccount struct {
	ID, Provider string
	Priority     int
	Disabled     bool
	Windows      []RequestWindow
	Blocks       []RequestBlock
}

// RequestWindow is shared when Model is empty, and otherwise covers only that
// exact model. A known bucket with no usable data can be supplied with just its
// name and scope; the policy cannot infer buckets the caller doesn't supply.
type RequestWindow struct {
	Window
	Model string
}

// RequestBlock is an authoritative provider denial, shared when Model is empty
// and otherwise scoped to that exact model. Window is empty for an unspecified
// bucket. ResetAt is an authoritative end of the denial, not a quota reading.
// If none is known, leave it zero. The caller should remove the block on
// verified recovery, or retain it through reset until it has new quota data.
type RequestBlock struct {
	Model, Window string
	ResetAt       time.Time
}

// RequestConfig requires a positive MaxAge and optional percentages in [0, 100].
// SoftReservePct defaults to 5. Account and window overrides apply in increasing
// precedence and use exact auth IDs and bucket names (e.g. "5h", "weekly").
// A nil HardFloorPct disables the additional floor, not observed exhaustion or
// provider denials. Soft reserve overrides never affect the hard floor.
type RequestConfig struct {
	MaxAge                       time.Duration
	SoftReservePct, HardFloorPct *float64
	AccountReservePct            map[string]float64
	WindowReservePct             map[string]map[string]float64 // Auth ID, then bucket name.
}

// RequestStatus is quota eligibility for one request, not credential state.
type RequestStatus string

const (
	RequestPreferred RequestStatus = "preferred"
	RequestFallback  RequestStatus = "fallback"
	RequestBlocked   RequestStatus = "blocked"
)

// RequestAssessment describes a matching candidate's eligibility for the request.
// Window and ResetAt are populated when a deciding bucket/reset is known.
type RequestAssessment struct {
	AccountID      string
	Status         RequestStatus
	Reason, Window string
	ResetAt        time.Time
}

// RequestDecision has an AccountID only for reasons "retained" and "selected".
// Assessments contain one entry per nonblank ID for the provider, ordered by ID.
type RequestDecision struct {
	AccountID, Reason string
	Assessments       []RequestAssessment
}

type requestBucket struct {
	model, name string
}

type requestEvidence struct {
	bucket  requestBucket
	reason  string
	resetAt time.Time
}

// Choose one reproducible explanation when multiple buckets give the same status.
func (e *requestEvidence) record(bucket requestBucket, reason string, resetAt time.Time) {
	if e.reason == "" || bucket.model < e.bucket.model || (bucket.model == e.bucket.model &&
		(bucket.name < e.bucket.name || (bucket.name == e.bucket.name && resetAt.Before(e.resetAt)))) {
		*e = requestEvidence{bucket: bucket, reason: reason, resetAt: resetAt}
	}
}

type requestCandidate struct {
	RequestAssessment
	priority int
	resets   map[requestBucket]time.Time
}

// DecideRequest retains an eligible preferred current account regardless of
// priority. Otherwise preferred beats fallback, then higher priority wins. In
// the resulting fallback tier it retains the current account if present; on an
// unbound pick it prefers fresh-known fallback over unknown data. Remaining
// ties use the earliest reset for any bucket comparable across the entire tied
// group, then lexical ID. The policy never modifies inputs or host state.
func DecideRequest(req Request, accounts []RequestAccount, cfg RequestConfig) RequestDecision {
	soft := defaultReservePct
	if cfg.SoftReservePct != nil {
		soft = *cfg.SoftReservePct
	}
	if cfg.MaxAge <= 0 || !validPct(soft) || (cfg.HardFloorPct != nil && !validPct(*cfg.HardFloorPct)) || !validRequestReserveOverrides(cfg) {
		return RequestDecision{Reason: "invalid_config"}
	}
	if req.Now.IsZero() || strings.TrimSpace(req.Provider) == "" || strings.TrimSpace(req.Model) == "" {
		return RequestDecision{Reason: "invalid_request"}
	}
	req.Now = req.Now.Round(0)
	oldest := req.Now.Add(-cfg.MaxAge)
	counts := make(map[string]int, len(accounts))
	for _, account := range accounts {
		if account.Provider == req.Provider && strings.TrimSpace(account.ID) != "" {
			counts[account.ID]++
		}
	}

	decision := RequestDecision{Reason: "no_eligible_account"}
	var tier []requestCandidate
	for _, account := range accounts {
		count := counts[account.ID]
		if account.Provider != req.Provider || count == 0 {
			continue
		}
		if count > 1 {
			decision.Assessments = append(decision.Assessments, RequestAssessment{
				AccountID: account.ID, Status: RequestBlocked, Reason: "ambiguous_account",
			})
			delete(counts, account.ID)
			continue
		}
		accountSoft := soft
		if override, ok := cfg.AccountReservePct[account.ID]; ok {
			accountSoft = override
		}
		candidate := assessRequestAccount(req, oldest, account, accountSoft, cfg.WindowReservePct[account.ID], cfg.HardFloorPct)
		decision.Assessments = append(decision.Assessments, candidate.RequestAssessment)
		if candidate.Status == RequestBlocked {
			continue
		}
		if candidate.Status == RequestPreferred && candidate.AccountID == req.CurrentAccountID {
			decision.AccountID, decision.Reason = candidate.AccountID, "retained"
		}
		if len(tier) == 0 || (candidate.Status == RequestPreferred && tier[0].Status == RequestFallback) ||
			(candidate.Status == tier[0].Status && candidate.priority > tier[0].priority) {
			tier = tier[:0]
		}
		if len(tier) == 0 || (candidate.Status == tier[0].Status && candidate.priority == tier[0].priority) {
			tier = append(tier, candidate)
		}
	}
	slices.SortFunc(decision.Assessments, func(a, b RequestAssessment) int { return cmp.Compare(a.AccountID, b.AccountID) })
	if decision.AccountID != "" || len(tier) == 0 {
		return decision
	}
	for _, candidate := range tier {
		if candidate.AccountID == req.CurrentAccountID {
			decision.AccountID, decision.Reason = candidate.AccountID, "retained"
			return decision
		}
	}
	if tier[0].Status == RequestFallback && slices.ContainsFunc(tier, func(c requestCandidate) bool {
		return c.Reason == "soft_reserve"
	}) {
		tier = slices.DeleteFunc(tier, func(c requestCandidate) bool { return c.Reason == "unknown_quota" })
	}
	if req.PreferWeeklyReset && tier[0].Status == RequestPreferred {
		tier = earliestWeeklyTier(tier)
	}
	decision.AccountID, decision.Reason = earliestRequestReset(tier), "selected"
	return decision
}

func validRequestReserveOverrides(cfg RequestConfig) bool {
	for id, pct := range cfg.AccountReservePct {
		if strings.TrimSpace(id) == "" || !validPct(pct) {
			return false
		}
	}
	for id, overrides := range cfg.WindowReservePct {
		if strings.TrimSpace(id) == "" {
			return false
		}
		for name, pct := range overrides {
			if strings.TrimSpace(name) == "" || !validPct(pct) {
				return false
			}
		}
	}
	return true
}

func assessRequestAccount(req Request, oldest time.Time, account RequestAccount, soft float64, overrides map[string]float64, floor *float64) requestCandidate {
	candidate := requestCandidate{RequestAssessment: RequestAssessment{AccountID: account.ID}, priority: account.Priority}
	if account.Disabled {
		candidate.Status, candidate.Reason = RequestBlocked, "disabled"
		return candidate
	}
	active, expired := scopedRequestBlocks(req, account.Blocks)
	if active.reason != "" {
		return candidate.withEvidence(RequestBlocked, active)
	}

	counts := make(map[requestBucket]int, len(account.Windows))
	for _, window := range account.Windows {
		if window.Model == "" || window.Model == req.Model {
			counts[requestBucket{window.Model, window.Name}]++
		}
	}
	var unknown, hard, low requestEvidence
	pending := maps.Clone(expired)
	for _, window := range account.Windows {
		bucket := requestBucket{window.Model, window.Name}
		scope := requestBucket{model: window.Model}
		count := counts[bucket]
		if count == 0 {
			continue
		}
		namedReset, hadNamedBlock := expired[bucket]
		scopeReset, hadScopeBlock := expired[scope]
		if count > 1 || strings.TrimSpace(window.Name) == "" || !validPct(window.RemainingPct) ||
			window.ObservedAt.IsZero() || window.ObservedAt.Before(oldest) || window.ObservedAt.After(req.Now) ||
			(hadNamedBlock && window.ObservedAt.Before(namedReset)) || (hadScopeBlock && window.ObservedAt.Before(scopeReset)) ||
			window.ResetAt.IsZero() || !window.ResetAt.After(req.Now) {
			unknown.record(bucket, "unknown_quota", time.Time{})
			continue
		}
		delete(pending, bucket)
		delete(pending, scope)
		reset := window.ResetAt.UTC()
		reserve := soft
		if override, ok := overrides[bucket.name]; ok {
			reserve = override
		}
		if window.RemainingPct == 0 {
			hard.record(bucket, "exhausted", reset)
		} else if floor != nil && window.RemainingPct <= *floor {
			hard.record(bucket, "hard_floor", reset)
		} else if window.RemainingPct <= releasedReserve(reserve, bucket.name, reset.Sub(req.Now)) {
			low.record(bucket, "soft_reserve", reset)
		}
		if candidate.resets == nil {
			candidate.resets = make(map[requestBucket]time.Time, len(counts))
		}
		candidate.resets[bucket] = reset
	}
	for bucket := range pending {
		unknown.record(bucket, "unknown_quota", time.Time{})
	}
	switch {
	case hard.reason != "":
		return candidate.withEvidence(RequestBlocked, hard)
	case unknown.reason != "":
		return candidate.withEvidence(RequestFallback, unknown)
	case low.reason != "":
		return candidate.withEvidence(RequestFallback, low)
	case len(candidate.resets) == 0:
		candidate.Status, candidate.Reason = RequestFallback, "unknown_quota"
	default:
		candidate.Status, candidate.Reason = RequestPreferred, "above_reserve"
	}
	return candidate
}

func (c requestCandidate) withEvidence(status RequestStatus, evidence requestEvidence) requestCandidate {
	c.Status, c.Reason, c.Window, c.ResetAt = status, evidence.reason, evidence.bucket.name, evidence.resetAt
	return c
}

func scopedRequestBlocks(req Request, blocks []RequestBlock) (active requestEvidence, expired map[requestBucket]time.Time) {
	for _, block := range blocks {
		if block.Model != "" && block.Model != req.Model {
			continue
		}
		bucket := requestBucket{block.Model, block.Window}
		reset := block.ResetAt.UTC()
		if reset.IsZero() || reset.After(req.Now) {
			active.record(bucket, "provider_block", reset)
			continue
		}
		if expired == nil {
			expired = make(map[requestBucket]time.Time)
		}
		if prior, ok := expired[bucket]; !ok || reset.After(prior) {
			expired[bucket] = reset
		}
	}
	return active, expired
}

func releasedReserve(soft float64, name string, untilReset time.Duration) float64 {
	var release time.Duration
	switch name {
	case "weekly":
		release = 24 * time.Hour
	case "5h":
		release = time.Hour
	default:
		return soft
	}
	if soft <= 1 || untilReset >= release {
		return soft
	}
	return 1 + (soft-1)*float64(untilReset)/float64(release)
}

// Narrow only when every tied candidate has comparable fresh weekly data.
func earliestWeeklyTier(tier []requestCandidate) []requestCandidate {
	weekly := requestBucket{name: "weekly"}
	var earliest time.Time
	for _, candidate := range tier {
		reset := candidate.resets[weekly]
		if reset.IsZero() {
			return tier
		}
		if earliest.IsZero() || reset.Before(earliest) {
			earliest = reset
		}
	}
	return slices.DeleteFunc(tier, func(c requestCandidate) bool { return !c.resets[weekly].Equal(earliest) })
}

func earliestRequestReset(tier []requestCandidate) string {
	if len(tier) == 1 {
		return tier[0].AccountID
	}
	// Use one intersection for the whole tie, not pairwise comparisons that can
	// disagree on which bucket is comparable and give order-dependent results.
	comparable := make([]requestBucket, 0, len(tier[0].resets))
nextBucket:
	for bucket := range tier[0].resets {
		for _, candidate := range tier[1:] {
			if _, ok := candidate.resets[bucket]; !ok {
				continue nextBucket
			}
		}
		comparable = append(comparable, bucket)
	}
	var bestID string
	var bestReset time.Time
	for _, candidate := range tier {
		var earliest time.Time
		for _, bucket := range comparable {
			reset := candidate.resets[bucket]
			if earliest.IsZero() || reset.Before(earliest) {
				earliest = reset
			}
		}
		if bestID == "" || earliest.Before(bestReset) || (earliest.Equal(bestReset) && candidate.AccountID < bestID) {
			bestID, bestReset = candidate.AccountID, earliest
		}
	}
	return bestID
}
