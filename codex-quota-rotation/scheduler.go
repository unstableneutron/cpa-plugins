package main

import (
	"container/list"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/unstableneutron/cpa-plugins/internal/nativeabi"
	"github.com/unstableneutron/cpa-plugins/internal/quotarotation"
)

const (
	stickyCapacity = 2048
	codexSolModel  = "gpt-6.2-sol"
)

type schedulerPickRequest struct {
	Provider  string
	Providers []string
	Model     string
	Options   struct {
		Metadata map[string]json.RawMessage
	}
	Candidates []struct {
		ID, Provider, Status string
		Priority             int
	}
}

type schedulerPickResponse struct {
	Handled bool   `json:"handled"`
	AuthID  string `json:"auth_id,omitempty"`
}

type stickyEntry struct {
	key [32]byte
	id  string
}

type requestScheduler struct {
	solUltrafastIDs map[string]bool
	config          quotarotation.RequestConfig
	snapshot        atomic.Pointer[credentialSnapshot]
	mu              sync.Mutex
	sticky          map[[32]byte]*list.Element
	lru             list.List
}

func newRequestScheduler(cfg observerConfig) *requestScheduler {
	return &requestScheduler{
		solUltrafastIDs: cfg.SolUltrafastIDs,
		config: quotarotation.RequestConfig{
			MaxAge: cfg.Policy.MaxAge, SoftReservePct: cfg.Policy.DefaultReservePct, HardFloorPct: cfg.HardFloorPct,
			AccountReservePct: cfg.Policy.AccountReservePct, WindowReservePct: cfg.Policy.WindowReservePct,
		},
		sticky: make(map[[32]byte]*list.Element),
	}
}

func (s *requestScheduler) publish(snapshot *credentialSnapshot, now time.Time) {
	if previous := s.snapshot.Load(); previous != nil && snapshot != nil {
		retainDenials(snapshot.Routing, previous.Routing, now, s.config.MaxAge)
	}
	s.snapshot.Store(snapshot)
}

func (s *requestScheduler) pick(raw json.RawMessage, now time.Time) (schedulerPickResponse, *nativeabi.Error) {
	pass := schedulerPickResponse{}
	if s == nil {
		return pass, nil
	}
	snapshot := s.snapshot.Load()
	var req schedulerPickRequest
	if err := json.Unmarshal(raw, &req); err != nil || strings.TrimSpace(req.Model) == "" || len(req.Candidates) == 0 {
		return pass, nil
	}
	// Normal inference enters CPA's mixed entry point even with one provider.
	// Require the full route list, not just the providers left among candidates.
	if len(req.Providers) != 1 || !rotationProvider(req.Providers[0]) ||
		(req.Provider != "" && req.Provider != req.Providers[0]) {
		return pass, nil
	}
	provider := req.Providers[0]
	restricted := s.solUltrafastIDs != nil && provider == "codex" &&
		strings.ToLower(metadataString(req.Options.Metadata, "service_tier")) == "ultrafast" && isCodexSolModel(req.Model)
	model := req.Model
	if restricted {
		model = codexSolModel
	}
	pin := metadataString(req.Options.Metadata, "pinned_auth_id")
	if restricted && pin != "" && !s.solUltrafastIDs[pin] {
		return pass, &nativeabi.Error{Code: "sol_ultrafast_pin_ineligible", Message: "Sol Ultrafast requires another credential; reconnect with full context", HTTPStatus: http.StatusConflict, Scope: "request"}
	}
	if !restricted && (pin != "" || snapshot == nil) {
		return pass, nil
	}
	candidates := make([]quotarotation.RequestAccount, 0, len(req.Candidates))
	seen := make(map[string]bool, len(req.Candidates))
	for _, c := range req.Candidates {
		if restricted && (c.Provider != provider || !s.solUltrafastIDs[c.ID] || (pin != "" && pin != c.ID)) {
			continue
		}
		if c.Provider != provider || c.ID == "" || strings.TrimSpace(c.ID) != c.ID || seen[c.ID] {
			if restricted {
				continue
			}
			return pass, nil
		}
		seen[c.ID] = true
		var e quotaEvidence
		if snapshot != nil {
			e = snapshot.Routing[credentialKey{provider, c.ID}]
		}
		account := quotarotation.RequestAccount{
			ID: c.ID, Provider: provider, Priority: c.Priority, Disabled: c.Status == "disabled" || e.Disabled, Windows: e.Windows,
		}
		for _, denial := range e.Denials {
			if !denial.observedAt.After(now) {
				account.Blocks = append(account.Blocks, denial.RequestBlock)
			}
		}
		candidates = append(candidates, account)
	}

	key, sessionBound := affinityKey(provider, model, req.Options.Metadata, restricted)
	useSticky := !restricted || sessionBound
	s.mu.Lock()
	defer s.mu.Unlock()
	current, elem := "", s.sticky[key]
	if useSticky && elem != nil {
		current = elem.Value.(stickyEntry).id
	}
	decision := quotarotation.DecideRequest(quotarotation.Request{
		Now: now, Provider: provider, Model: model, CurrentAccountID: current, PreferWeeklyReset: restricted,
	}, candidates, s.config)
	// No actionable quota evidence: preserve the configured host selector. If
	// some candidates are known quota-blocked, do not delegate to an unfiltered
	// selector even when the remaining candidates have unknown quota.
	actionable := false
	for _, assessment := range decision.Assessments {
		switch assessment.Reason {
		case "above_reserve", "soft_reserve", "hard_floor", "exhausted", "provider_block":
			actionable = true
		}
	}
	if !actionable && !restricted {
		return pass, nil
	}
	if decision.Reason == "no_eligible_account" || (restricted && !seen[decision.AccountID]) {
		// The host's SchedulerPickResponse.Reject does not carry an HTTP status.
		// A native request-scoped error keeps this 429 distinct from auth state.
		return pass, &nativeabi.Error{
			Code: "quota_rotation_unavailable", Message: "no available credential has usable quota for this model",
			HTTPStatus: http.StatusTooManyRequests, Scope: "request",
		}
	}
	if !seen[decision.AccountID] {
		return pass, nil
	}
	if useSticky {
		s.remember(key, decision.AccountID, elem)
	}
	return schedulerPickResponse{Handled: true, AuthID: decision.AccountID}, nil
}

func isCodexSolModel(model string) bool {
	// CPA 62f7593 auth routing strips the final parenthesized suffix without
	// validating its contents; thinking validation belongs to the host.
	model = strings.TrimSpace(model)
	if open := strings.LastIndexByte(model, '('); open >= 0 && strings.HasSuffix(model, ")") {
		model = strings.TrimSpace(model[:open])
	}
	return strings.ToLower(model) == codexSolModel
}

func metadataString(metadata map[string]json.RawMessage, key string) string {
	return signalValue(metadata[key])
}

func affinityKey(provider, model string, metadata map[string]json.RawMessage, solUltrafast bool) ([32]byte, bool) {
	identity := []string{provider, model, metadataString(metadata, "caller_scope"), "", ""}
	for _, key := range []string{"canonical_session_id", "execution_session_id", "lcp_affinity_session_id", "derived_session_id"} {
		if value := metadataString(metadata, key); value != "" {
			identity[3], identity[4] = key, value
			break
		}
	}
	if solUltrafast {
		identity = append(identity, "ultrafast")
	}
	// Structured encoding keeps the tuple unambiguous even for arbitrary IDs;
	// the bounded map does not store the raw request's identity strings.
	encoded, _ := json.Marshal(identity)
	return sha256.Sum256(encoded), identity[4] != ""
}

func (s *requestScheduler) remember(key [32]byte, id string, elem *list.Element) {
	if elem != nil {
		elem.Value = stickyEntry{key, id}
		s.lru.MoveToFront(elem)
		return
	}
	if len(s.sticky) == stickyCapacity {
		old := s.lru.Back()
		delete(s.sticky, old.Value.(stickyEntry).key)
		s.lru.Remove(old)
	}
	s.sticky[key] = s.lru.PushFront(stickyEntry{key, id})
}
