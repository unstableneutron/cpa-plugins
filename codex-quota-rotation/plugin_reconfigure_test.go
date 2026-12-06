package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/unstableneutron/cpa-plugins/internal/nativeabi"
)

func TestHandlerActiveReconfigureKeepsSolUltrafastRestrictedWhileDraining(t *testing.T) {
	t.Setenv(managementKeyEnv, "fixture-key")
	for _, tc := range []struct{ name, nextID, rejectedID string }{
		{"max age only", "a", "b"},
		{"allowlist change", "b", "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"files":[]}`)
			}))
			t.Cleanup(s.Close)
			entered, release := make(chan struct{}), make(chan struct{})
			var firstLog sync.Once
			h := newHandler(func(string, string, map[string]any) {
				firstLog.Do(func() {
					close(entered)
					<-release
				})
			})
			t.Cleanup(func() { h.stop(true) })
			unblock := sync.OnceFunc(func() { close(release) })
			t.Cleanup(unblock)
			lifecycleRequest := func(id, maxAge string) json.RawMessage {
				t.Helper()
				cfg := fmt.Sprintf("enabled: true\nobserve: true\nactive: true\nscheduler_exclusive: true\nmanagement_url: %s\nmax_age: %s\nsol_ultrafast_ids: [%s]\n", s.URL, maxAge, id)
				raw, err := json.Marshal(map[string][]byte{"config_yaml": []byte(cfg)})
				if err != nil {
					t.Fatal(err)
				}
				return raw
			}
			wait := func(ch <-chan struct{}, desc string) {
				t.Helper()
				select {
				case <-ch:
				case <-time.After(3 * time.Second):
					t.Fatal(desc)
				}
			}
			if _, failure := h.Call(nativeabi.MethodPluginRegister, lifecycleRequest("a", "15m")); failure != nil {
				t.Fatal(failure)
			}
			wait(entered, "old observer did not reach the log callback")
			// Observe cancellation independently of the scheduler pointer and keep
			// the observer in the callback until after the scheduler picks.
			canceled := make(chan struct{})
			cancel := h.cancel
			h.cancel = func() {
				cancel()
				close(canceled)
			}
			oldDone := h.done
			next := lifecycleRequest(tc.nextID, "10m")
			reconfigured := make(chan *nativeabi.Error, 1)
			go func() {
				_, failure := h.Call(nativeabi.MethodPluginReconfigure, next)
				reconfigured <- failure
			}()
			wait(canceled, "reconfigure did not cancel the old observer")
			select {
			case failure := <-reconfigured:
				t.Fatalf("reconfigure did not wait for old observer: %v", failure)
			default:
			}

			const pick = `{"Model":"gpt-6.2-sol","Providers":["codex"],"Options":{"Metadata":{"service_tier":"ultrafast","pinned_auth_id":%q}},"Candidates":[{"ID":"a","Provider":"codex"},{"ID":"b","Provider":"codex"}]}`
			if result, failure := h.Call(methodSchedulerPick, json.RawMessage(fmt.Sprintf(pick, tc.rejectedID))); failure == nil || failure.Code != "sol_ultrafast_pin_ineligible" || failure.HTTPStatus != http.StatusConflict {
				t.Fatalf("ineligible pin passed through during reconfigure: result = %+v, error = %v", result, failure)
			}
			if result, failure := h.Call(methodSchedulerPick, json.RawMessage(fmt.Sprintf(pick, tc.nextID))); failure != nil || result != (schedulerPickResponse{Handled: true, AuthID: tc.nextID}) {
				t.Fatalf("new eligible pin did not route during reconfigure: result = %+v, error = %v", result, failure)
			}
			unblock()
			select {
			case failure := <-reconfigured:
				if failure != nil {
					t.Fatal(failure)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("reconfigure did not finish after releasing the old observer")
			}
			select {
			case <-oldDone:
			default:
				t.Fatal("old observer still running after reconfigure")
			}
			newDone := h.done
			if _, failure := h.Call(nativeabi.MethodPluginShutdown, nil); failure != nil {
				t.Fatal(failure)
			}
			select {
			case <-newDone:
			default:
				t.Fatal("replacement observer still running after shutdown")
			}
			if result, failure := h.Call(methodSchedulerPick, json.RawMessage(fmt.Sprintf(pick, tc.nextID))); failure != nil || result != (schedulerPickResponse{}) {
				t.Fatalf("scheduler was not detached at shutdown: result = %+v, error = %v", result, failure)
			}
		})
	}
}
