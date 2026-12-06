package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/unstableneutron/cpa-plugins/internal/quotarotation"
)

const maxSnapshotBytes = 8 << 20

type credentialsHTTPStatus int

func (s credentialsHTTPStatus) Error() string {
	return "http_status_" + strconv.Itoa(int(s))
}

type credentialSnapshot struct {
	Accounts  []quotarotation.Account
	Unmatched int
	Routing   map[credentialKey]quotaEvidence
}

type credentialKey struct{ provider, id string }

func newCredentialsClient() *http.Client {
	return &http.Client{
		// No environment proxy, redirects or connections retained past a poll.
		Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Timeout: 5 * time.Second,
	}
}

func fetchCredentials(ctx context.Context, client *http.Client, endpoint *url.URL, key string) (credentialSnapshot, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return credentialSnapshot{}, errors.New("request_invalid")
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		// The transport can keep a canceled request's dial alive for reuse.
		// This client is dedicated to serial polls that never reuse connections.
		client.CloseIdleConnections()
		return credentialSnapshot{}, errors.New("request_failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return credentialSnapshot{}, credentialsHTTPStatus(resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSnapshotBytes+1))
	if err != nil || len(data) > maxSnapshotBytes {
		return credentialSnapshot{}, errors.New("response_unreadable_or_too_large")
	}
	return decodeCredentials(data)
}

func decodeCredentials(data []byte) (credentialSnapshot, error) {
	var payload struct {
		Files []struct {
			ID          string                     `json:"id"`
			Provider    string                     `json:"provider"`
			Priority    int                        `json:"priority"`
			Disabled    bool                       `json:"disabled"`
			Status      string                     `json:"status"`
			Quota       json.RawMessage            `json:"quota"`
			ModelQuotas map[string]json.RawMessage `json:"model_quotas"`
		} `json:"files"`
	}
	if err := json.Unmarshal(data, &payload); err != nil || payload.Files == nil {
		return credentialSnapshot{}, errors.New("snapshot_invalid")
	}
	snapshot := credentialSnapshot{Routing: make(map[credentialKey]quotaEvidence)}
	counts := make(map[string]int, len(payload.Files))
	for _, entry := range payload.Files {
		counts[entry.ID]++
	}
	for _, entry := range payload.Files {
		provider := strings.ToLower(strings.TrimSpace(entry.Provider))
		if !rotationProvider(provider) {
			continue
		}
		// The credentials API id is the scheduler Auth.ID. Never substitute an
		// auth_index, filename, provider account ID, or email, or normalize the ID.
		if strings.TrimSpace(entry.ID) == "" || counts[entry.ID] != 1 {
			if provider == "codex" {
				snapshot.Unmatched++
			}
			continue
		}
		disabled := entry.Disabled || entry.Status == "disabled"
		quota := parseQuotaSignals(entry.Quota)
		if provider == "codex" {
			snapshot.Accounts = append(snapshot.Accounts, quotarotation.Account{
				ID: entry.ID, Priority: entry.Priority, Disabled: disabled, Windows: quota.codexWindows("x-codex-"),
			})
		}
		evidence := quotaEvidence{Disabled: disabled}
		if !disabled {
			evidence.add(provider, "", quota)
			for model, raw := range entry.ModelQuotas {
				if knownQuotaModel(provider, model) {
					evidence.add(provider, model, parseQuotaSignals(raw))
				}
			}
		}
		snapshot.Routing[credentialKey{provider, entry.ID}] = evidence
	}
	sort.Slice(snapshot.Accounts, func(i, j int) bool { return snapshot.Accounts[i].ID < snapshot.Accounts[j].ID })
	return snapshot, nil
}

type quotaSignals struct {
	ObservedAt time.Time                  `json:"observed_at"`
	Signals    map[string]json.RawMessage `json:"signals"`
}

func parseQuotaSignals(raw json.RawMessage) quotaSignals {
	var quota quotaSignals
	if err := json.Unmarshal(raw, &quota); err != nil || quota.ObservedAt.IsZero() {
		return quotaSignals{}
	}
	normalized := make(map[string]json.RawMessage, len(quota.Signals))
	for name, value := range quota.Signals {
		name = strings.ToLower(name)
		if _, exists := normalized[name]; exists {
			value = nil // Ambiguous case-folded signal, not an absent signal.
		}
		normalized[name] = value
	}
	quota.Signals = normalized
	return quota
}

func decodeCodexWindows(raw json.RawMessage) []quotarotation.Window {
	return parseQuotaSignals(raw).codexWindows("x-codex-")
}

func (q quotaSignals) codexWindows(prefix string) []quotarotation.Window {
	fields := func(slot string) map[string]json.RawMessage {
		out := make(map[string]json.RawMessage, 4)
		for _, field := range []string{"used-percent", "window-minutes", "reset-at", "reset-after-seconds"} {
			if value, ok := q.Signals[prefix+slot+"-"+field]; ok {
				out[field] = value
			}
		}
		return out
	}
	primary, valid := decodeWindow(fields("primary"), q.ObservedAt)
	if !valid {
		return nil
	}
	secondaryFields := fields("secondary")
	if len(secondaryFields) == 0 || isZeroWindow(secondaryFields) {
		return []quotarotation.Window{primary}
	}
	secondary, valid := decodeWindow(secondaryFields, q.ObservedAt)
	if !valid || secondary.Name == primary.Name {
		return nil
	}
	return []quotarotation.Window{primary, secondary}
}

func signalValue(raw json.RawMessage) string {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return ""
	}
	return strings.TrimSpace(value)
}

func isZeroWindow(fields map[string]json.RawMessage) bool {
	minutes, err := strconv.ParseInt(signalValue(fields["window-minutes"]), 10, 64)
	if err != nil || minutes != 0 {
		return false
	}
	for _, raw := range fields {
		value, err := strconv.ParseFloat(signalValue(raw), 64)
		if err != nil || value != 0 {
			return false
		}
	}
	return true
}

func decodeWindow(fields map[string]json.RawMessage, observedAt time.Time) (quotarotation.Window, bool) {
	used, errUsed := strconv.ParseFloat(signalValue(fields["used-percent"]), 64)
	minutes, errMinutes := strconv.ParseInt(signalValue(fields["window-minutes"]), 10, 64)
	if errUsed != nil || !validPercent(used) || errMinutes != nil || minutes <= 0 {
		return quotarotation.Window{}, false
	}
	var resetAt time.Time
	if raw, present := fields["reset-after-seconds"]; present {
		seconds, err := strconv.ParseInt(signalValue(raw), 10, 64)
		if err != nil || seconds < 0 || seconds > int64(math.MaxInt64)/int64(time.Second) {
			return quotarotation.Window{}, false
		}
		resetAt = observedAt.Add(time.Duration(seconds) * time.Second)
	}
	if raw, present := fields["reset-at"]; present {
		seconds, err := strconv.ParseInt(signalValue(raw), 10, 64)
		if err != nil || seconds <= 0 || seconds > 253402300799 { // End of year 9999, not epoch milliseconds.
			return quotarotation.Window{}, false
		}
		resetAt = time.Unix(seconds, 0).UTC()
	}
	if resetAt.IsZero() {
		return quotarotation.Window{}, false
	}
	return quotarotation.Window{Name: windowName(minutes), RemainingPct: 100 - used, ResetAt: resetAt, ObservedAt: observedAt}, true
}

func windowName(minutes int64) string {
	if minutes == 10080 {
		return "weekly"
	}
	return strconv.FormatInt(minutes, 10) + "m"
}

func validWindowName(name string) bool {
	if name == "weekly" {
		return true
	}
	minutes, err := strconv.ParseInt(strings.TrimSuffix(name, "m"), 10, 64)
	return err == nil && minutes > 0 && name == windowName(minutes)
}
