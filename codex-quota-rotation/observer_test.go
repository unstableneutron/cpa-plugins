package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unstableneutron/cpa-plugins/internal/quotarotation"
)

func TestRunObserverStopsAfterFirstManagementDenial(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status int
		reason string
	}{
		{http.StatusUnauthorized, "http_status_401"},
		{http.StatusForbidden, "http_status_403"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			t.Parallel()
			const private = "fixture-management-key"
			var requests atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				http.Error(w, private+" fixture@example.invalid", tc.status)
			}))
			t.Cleanup(s.Close)
			endpoint, err := credentialsEndpoint(s.URL)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			logs := 0
			// Rapid ticks exercise the terminal status without waiting out the poll interval.
			config := observerConfig{Endpoint: endpoint, PollInterval: time.Nanosecond, Policy: quotarotation.Config{MaxAge: time.Minute}}
			scheduler := newRequestScheduler(config)
			now := time.Now()
			scheduler.publish(&credentialSnapshot{Routing: map[credentialKey]quotaEvidence{
				{"codex", "a"}: {Windows: []quotarotation.RequestWindow{{Window: quotarotation.Window{
					Name: "weekly", ObservedAt: now, ResetAt: now.Add(time.Hour),
				}}}},
			}}, now)
			pick := json.RawMessage(`{"Model":"gpt-6.2-sol","Providers":["codex"],"Candidates":[{"ID":"a","Provider":"codex"}]}`)
			if _, failure := scheduler.pick(pick, now); failure == nil || failure.HTTPStatus != http.StatusTooManyRequests {
				t.Fatalf("pick before the management denial = %v, want 429 from fresh exhausted quota", failure)
			}
			runObserver(ctx, config, private, [32]byte{}, func(level, message string, fields map[string]any) {
				logs++
				if level != "warn" || message != "codex-quota-rotation: pool observation unavailable" || len(fields) != 1 || fields["reason"] != tc.reason {
					t.Error("management denial produced anything other than a sanitized status warning")
				}
				if got, failure := scheduler.pick(pick, now); failure != nil || got != (schedulerPickResponse{}) {
					t.Errorf("pick during the management denial log = %+v, %v, want host fallback", got, failure)
				}
			}, scheduler)
			if scheduler.snapshot.Load() != nil {
				t.Fatal("active inventory survived terminal management denial")
			}
			if requests.Load() != 1 || logs != 1 || ctx.Err() != nil {
				t.Fatalf("management denial did not stop the worker: requests=%d logs=%d err=%v", requests.Load(), logs, ctx.Err())
			}
		})
	}
}
