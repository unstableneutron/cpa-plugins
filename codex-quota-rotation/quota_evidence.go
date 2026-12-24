package main

import (
	"strconv"
	"time"

	"github.com/unstableneutron/cpa-plugins/internal/quotarotation"
)

type quotaDenial struct {
	quotarotation.RequestBlock
	observedAt time.Time
}

type quotaEvidence struct {
	Disabled bool
	Windows  []quotarotation.RequestWindow
	Denials  []quotaDenial
}

func rotationProvider(provider string) bool {
	return provider == "codex" || provider == "claude"
}

const codexSparkModel = "gpt-5.3-codex-spark"

func knownQuotaModel(provider, model string) bool {
	switch provider {
	case "codex":
		return model == codexSparkModel
	case "claude":
		return model == "claude-fable-5" || model == "claude-fable-5-1" || model == "claude-fable-5-2"
	}
	return false
}

func (e *quotaEvidence) add(provider, model string, q quotaSignals) {
	if len(q.Signals) == 0 {
		return
	}
	switch provider {
	case "codex":
		prefix := "x-codex-"
		if model != "" {
			prefix = "x-codex-additional-" + codexSparkModel + "-"
			// Use the explicit websocket limit name, not an HTTP shorthand or
			// the active-limit header, neither of which is a model identity.
			if q.value(prefix+"limit-name") != "GPT-5.3-Codex-Spark" {
				return
			}
		}
		denied := q.value(prefix+"limit-reached") == "true" || q.value(prefix+"allowed") == "false"
		for _, window := range q.codexWindows(prefix) {
			window.Name = activeWindowName(window.Name)
			// These flags are bucket-aggregate; a full window identifies the
			// bucket. Never apply an ambiguous rejection to other windows.
			e.addWindow(model, window, denied && window.RemainingPct == 0)
		}
	case "claude":
		if model == "" {
			e.addClaudeWindow(q, "", "5h", "5h")
			e.addClaudeWindow(q, "", "7d", "weekly")
		} else {
			e.addClaudeWindow(q, model, "7d_oi", "weekly")
		}
	}
}

func (q quotaSignals) value(name string) string { return signalValue(q.Signals[name]) }

func activeWindowName(name string) string {
	if name == "300m" {
		return "5h"
	}
	return name
}

func (e *quotaEvidence) addClaudeWindow(q quotaSignals, model, slot, name string) {
	prefix := "anthropic-ratelimit-unified-" + slot + "-"
	var present bool
	for _, suffix := range []string{"status", "utilization", "reset"} {
		if _, ok := q.Signals[prefix+suffix]; ok {
			present = true
		}
	}
	if !present {
		return
	}
	window := quotarotation.Window{Name: name}
	reset := parseClaudeReset(q.value(prefix + "reset"))
	status := q.value(prefix + "status")
	if _, supplied := q.Signals[prefix+"status"]; supplied && status == "" {
		e.addWindow(model, window, false)
		return
	}
	if reset.After(q.ObservedAt) {
		switch status {
		case "rejected":
			window.ObservedAt, window.ResetAt = q.ObservedAt, reset
		case "", "allowed", "allowed_warning":
			u, err := strconv.ParseFloat(q.value(prefix+"utilization"), 64)
			if err == nil && u >= 0 && u <= 1 && (u < 1 || status == "") {
				window.RemainingPct, window.ObservedAt, window.ResetAt = 100*(1-u), q.ObservedAt, reset
			}
		}
	}
	e.addWindow(model, window, status == "rejected" && !window.ObservedAt.IsZero())
}

func parseClaudeReset(raw string) time.Time {
	if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil && seconds > 0 && seconds <= 253402300799 {
		return time.Unix(seconds, 0).UTC()
	}
	reset, _ := time.Parse(time.RFC3339, raw)
	return reset
}

func (e *quotaEvidence) addWindow(model string, window quotarotation.Window, denied bool) {
	e.Windows = append(e.Windows, quotarotation.RequestWindow{Window: window, Model: model})
	if denied && window.ResetAt.After(window.ObservedAt) {
		e.Denials = append(e.Denials, quotaDenial{quotarotation.RequestBlock{
			Model: model, Window: window.Name, ResetAt: window.ResetAt,
		}, window.ObservedAt})
	}
}

// CPA replaces passive snapshots, so a newer unrelated header must not erase
// a named provider denial. Recover only on a newer positive reading for that bucket.
func retainDenials(next, previous map[credentialKey]quotaEvidence, now time.Time, maxAge time.Duration) {
	for key, evidence := range next {
		for _, old := range previous[key].Denials {
			if old.observedAt.After(now) {
				continue
			}
			found := false
			for i, newer := range evidence.Denials {
				if newer.Model == old.Model && newer.Window == old.Window {
					if newer.observedAt.Before(old.observedAt) || newer.observedAt.After(now) {
						evidence.Denials[i] = old
					}
					found = true
					break
				}
			}
			if found {
				continue
			}
			for _, w := range evidence.Windows {
				if w.Model == old.Model && w.Name == old.Window && w.RemainingPct > 0 && w.ResetAt.After(now) &&
					w.ObservedAt.After(old.observedAt) && !w.ObservedAt.After(now) && now.Sub(w.ObservedAt) <= maxAge {
					found = true
					break
				}
			}
			if !found {
				evidence.Denials = append(evidence.Denials, old)
			}
		}
		next[key] = evidence
	}
}
