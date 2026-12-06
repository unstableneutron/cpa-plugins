package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"time"

	"github.com/unstableneutron/cpa-plugins/internal/quotarotation"
)

type reserveReport struct {
	Account string `json:"account"`
	Window  string `json:"window"`
}

type poolReport struct {
	Reason      string          `json:"reason"`
	Selected    string          `json:"selected_account,omitempty"`
	Accounts    int             `json:"codex_accounts"`
	Disabled    int             `json:"disabled_accounts"`
	Unknown     int             `json:"unknown_accounts"`
	Unmatched   int             `json:"unmatched_rows"`
	ReserveHits []reserveReport `json:"reserve_reached,omitempty"`
}

func forecastPool(now time.Time, snapshot credentialSnapshot, cfg quotarotation.Config, aliasKey [32]byte) poolReport {
	report := poolReport{Accounts: len(snapshot.Accounts), Unmatched: snapshot.Unmatched}
	decision := quotarotation.Decide(now, snapshot.Accounts, cfg)
	switch decision.Reason {
	case "selected":
		report.Reason = "selected"
		report.Selected = accountAlias(aliasKey, decision.AccountID)
	case "no_eligible_account", "invalid_config":
		report.Reason = decision.Reason
	default:
		report.Reason = "unexpected_policy_result"
	}
	for _, account := range snapshot.Accounts {
		if account.Disabled {
			report.Disabled++
			continue
		}
		unknown := len(account.Windows) == 0
		for _, window := range account.Windows {
			if window.ObservedAt.After(now) || now.Sub(window.ObservedAt) > cfg.MaxAge || !window.ResetAt.After(now) {
				unknown = true
				continue
			}
			if report.Reason != "invalid_config" && report.Reason != "unexpected_policy_result" &&
				window.RemainingPct <= effectiveReserve(cfg, account.ID, window.Name) {
				report.ReserveHits = append(report.ReserveHits, reserveReport{
					Account: accountAlias(aliasKey, account.ID),
					Window:  window.Name,
				})
			}
		}
		if unknown {
			report.Unknown++
		}
	}
	return report
}

func effectiveReserve(cfg quotarotation.Config, id, window string) float64 {
	if reserve, ok := cfg.WindowReservePct[id][window]; ok {
		return reserve
	}
	if reserve, ok := cfg.AccountReservePct[id]; ok {
		return reserve
	}
	if cfg.DefaultReservePct != nil {
		return *cfg.DefaultReservePct
	}
	return defaultReservePct
}

func accountAlias(key [32]byte, accountID string) string {
	mac := hmac.New(sha256.New, key[:])
	_, _ = mac.Write([]byte(accountID))
	return "acct_" + hex.EncodeToString(mac.Sum(nil)[:12])
}

func runObserver(ctx context.Context, cfg observerConfig, key string, aliasKey [32]byte, log func(string, string, map[string]any), scheduler *requestScheduler) {
	client := newCredentialsClient()
	ticker := time.NewTicker(cfg.PollInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		snapshot, err := fetchCredentials(ctx, client, cfg.Endpoint, key)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			status, isStatus := errors.AsType[credentialsHTTPStatus](err)
			denied := isStatus && (status == http.StatusUnauthorized || status == http.StatusForbidden)
			if denied && scheduler != nil {
				// A synchronous host log callback must not delay invalidation.
				scheduler.publish(nil, time.Now())
			}
			if log != nil {
				log("warn", "codex-quota-rotation: pool observation unavailable", map[string]any{"reason": err.Error()})
			}
			// CPA can ban the caller IP after repeated bad management auth.
			if denied {
				return
			}
		} else if scheduler != nil {
			scheduler.publish(&snapshot, time.Now())
			if log != nil {
				log("info", "codex-quota-rotation: active inventory refreshed", map[string]any{"credentials": len(snapshot.Routing)})
			}
		} else if log != nil {
			log("info", "codex-quota-rotation: pool-wide report-only forecast", map[string]any{
				"report": forecastPool(time.Now(), snapshot, cfg.Policy, aliasKey),
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
