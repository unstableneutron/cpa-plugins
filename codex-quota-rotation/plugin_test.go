package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unstableneutron/cpa-plugins/internal/nativeabi"
)

func TestReportOnlyNativeManifestAndSchedulerPick(t *testing.T) {
	var runtime nativeabi.Runtime
	if err := runtime.Initialize(newHandler(nil), nil); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		method string
		input  string
		want   string
	}{
		{methodSchedulerPick, `{"Provider":"codex","Candidates":[{"ID":"fixture@example.invalid","Priority":10}]}`, `{"handled":false}`},
		{methodSchedulerPick, `{"Provider":"mixed"}`, `{"handled":false}`},
		{methodSchedulerPick, `not-json`, `{"handled":false}`},
		{methodManagementRegister, `{}`, `{}`},
	} {
		got, status := runtime.Call(test.method, []byte(test.input))
		if status != 0 || string(got) != `{"ok":true,"result":`+test.want+`}` {
			t.Fatalf("%s = %s (status %d)", test.method, got, status)
		}
	}
	manifest, status := runtime.Call(nativeabi.MethodPluginRegister, []byte(`{}`))
	var reply struct {
		OK     bool `json:"ok"`
		Result struct {
			Capabilities map[string]bool `json:"capabilities"`
		} `json:"result"`
	}
	if err := json.Unmarshal(manifest, &reply); err != nil || status != 0 || !reply.OK {
		t.Fatalf("plugin registration = %s (status %d)", manifest, status)
	}
	if !reply.Result.Capabilities["management_api"] || len(reply.Result.Capabilities) != 1 {
		t.Fatalf("only the empty management registrar may be advertised: %v", reply.Result.Capabilities)
	}
}

func TestConfigRequiresExplicitLoopbackAndRedactsErrors(t *testing.T) {
	for _, origin := range []string{
		"", "http://localhost:8317", "http://127.0.0.1", "http://0.0.0.0:8317", "http://192.0.2.10:8317",
		"https://127.0.0.1:8317", "http://fixture-password@127.0.0.1:8317", "http://127.0.0.1:8317/?fixture-password",
		"http://127.0.0.1:8317/v8/management/credentials", "http://127.0.0.1:8317/#fixture-password", "http://127.0.0.1:8317#", "http://127.0.0.1:",
	} {
		if endpoint, err := credentialsEndpoint(origin); err == nil || endpoint != nil || strings.Contains(err.Error(), "fixture-password") {
			t.Fatalf("unsafe or unredacted endpoint validation: %v, %v", endpoint, err)
		}
	}
	for _, origin := range []string{"http://127.0.0.1:8317", "http://[::1]:8317/"} {
		if endpoint, err := credentialsEndpoint(origin); err != nil || endpoint.Path != credentialsPath {
			t.Fatalf("valid loopback origin rejected: %v, %v", endpoint, err)
		}
	}
	if cfg, err := parseConfig([]byte("enabled: true\nmanagement_url: http://127.0.0.1:8317\n")); err != nil || cfg.Endpoint != nil {
		t.Fatalf("observer started without explicit opt-in: %+v, %v", cfg, err)
	}
	const base = "enabled: true\nobserve: true\nmanagement_url: http://127.0.0.1:8317\n"
	cfg, err := parseConfig([]byte(base))
	if err != nil || cfg.PollInterval != time.Minute || cfg.Policy.MaxAge != 15*time.Minute || *cfg.Policy.DefaultReservePct != 5 {
		t.Fatalf("unexpected config defaults: %+v, %v", cfg, err)
	}
	for _, suffix := range []string{
		"default_reserve_pct: .nan\n", "max_age: 0s\n", "poll_interval: 0s\n", "max_age: fixture-password\n",
		"account_reserve_pct: {fixture-password: -1}\n", "window_reserve_pct: {fixture-password: {primary: 1}}\n",
	} {
		if _, err := parseConfig([]byte(base + suffix)); err == nil || strings.Contains(err.Error(), "fixture-password") {
			t.Fatalf("invalid observer config accepted or leaked its raw value: %v", err)
		}
	}
}

func TestForecastPoolReportsThresholdWithoutRawIdentity(t *testing.T) {
	snapshot, err := decodeCredentials(fixtureCredentials(t))
	if err != nil {
		t.Fatal(err)
	}
	const base = "enabled: true\nobserve: true\nmanagement_url: http://127.0.0.1:8317\n"
	cfg, err := parseConfig([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 14, 12, 0, 0, 0, time.UTC)
	key := [32]byte{1}
	weeklyAlias := accountAlias(key, "codex/weekly-only.json")
	otherAlias := accountAlias(key, "codex/two-windows.json")
	report := forecastPool(now, snapshot, cfg.Policy, key)
	if report.Reason != "selected" || report.Selected != otherAlias || report.Unknown != 1 || report.Disabled != 1 || report.Unmatched != 1 ||
		len(report.ReserveHits) != 1 || report.ReserveHits[0] != (reserveReport{Account: weeklyAlias, Window: "weekly"}) {
		t.Fatalf("5%% pool forecast = %+v", report)
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"codex/weekly-only.json", "codex/two-windows.json", "fixture@example.invalid", "not-the-scheduler-id", "Authorization", "fixture-must-not-log"} {
		if strings.Contains(string(encoded), private) {
			t.Fatal("private input reached report")
		}
	}
	if otherAlias == accountAlias([32]byte{2}, "codex/two-windows.json") {
		t.Fatal("changing the instance key should unlink aliases")
	}
	const overrides = `account_reserve_pct: {codex/weekly-only.json: 10}
window_reserve_pct: {codex/weekly-only.json: {weekly: 0}}
`
	cfg, err = parseConfig([]byte(base + overrides))
	if err != nil {
		t.Fatal(err)
	}
	if report := forecastPool(now, snapshot, cfg.Policy, key); report.Selected != weeklyAlias || len(report.ReserveHits) != 0 {
		t.Fatalf("weekly override forecast = %+v", report)
	}
	for i := range snapshot.Accounts {
		if snapshot.Accounts[i].ID == "codex/two-windows.json" {
			snapshot.Accounts[i].Priority = 7
		}
	}
	if report := forecastPool(now, snapshot, cfg.Policy, key); report.Selected != weeklyAlias {
		t.Fatalf("forecast compared unlike windows instead of the shared weekly windows: %+v", report)
	}
	if report := forecastPool(now.Add(time.Hour), snapshot, cfg.Policy, key); report.Reason != "no_eligible_account" || report.Selected != "" || report.Unknown != 3 || len(report.ReserveHits) != 0 {
		t.Fatalf("stale forecast = %+v", report)
	}
}

func TestObserverReconfigureCancelsAndDrainsOldPoll(t *testing.T) {
	t.Setenv(managementKeyEnv, "fixture-key")
	entered, canceled := make(chan struct{}), make(chan struct{})
	stall := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
		close(canceled)
	}))
	t.Cleanup(stall.Close)
	ready := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"files":[]}`)
	}))
	t.Cleanup(ready.Close)
	logs := make(chan poolReport, 1)
	h := newHandler(func(level, message string, fields map[string]any) {
		if report, ok := fields["report"].(poolReport); ok {
			logs <- report
		}
	})
	t.Cleanup(func() { h.stop(true) })
	lifecycle := func(method, endpoint string) *nativeabi.Error {
		raw, err := json.Marshal(map[string][]byte{"config_yaml": []byte("enabled: true\nobserve: true\nmanagement_url: " + endpoint + "\n")})
		if err != nil {
			t.Fatal(err)
		}
		_, failure := h.Call(method, raw)
		return failure
	}
	if failure := lifecycle(nativeabi.MethodPluginRegister, stall.URL); failure != nil {
		t.Fatal(failure)
	}
	wait := func(ch <-chan struct{}, message string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatal(message)
		}
	}
	wait(entered, "initial poll did not start")
	if failure := lifecycle(nativeabi.MethodPluginReconfigure, ready.URL); failure != nil {
		t.Fatal(failure)
	}
	wait(canceled, "old poll was not canceled")
	select {
	case report := <-logs:
		if report.Reason != "no_eligible_account" || report.Accounts != 0 {
			t.Fatalf("unexpected replacement observation: %+v", report)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("replacement did not report")
	}
	done := h.done
	if _, failure := h.Call(nativeabi.MethodPluginQuiesce, nil); failure != nil {
		t.Fatal(failure)
	}
	select {
	case <-done:
	default:
		t.Fatal("quiesce returned before the poller stopped")
	}
	h.stop(true)
	if failure := lifecycle(nativeabi.MethodPluginRegister, ready.URL); failure == nil || failure.Code != "plugin_unavailable" {
		t.Fatalf("native shutdown allowed the observer to restart: %v", failure)
	}
}

func TestObserverReconfigureStopsPollingOnOptOutOrInvalidConfig(t *testing.T) {
	t.Setenv(managementKeyEnv, "fixture-key")
	for _, tc := range []struct {
		name, yaml    string
		wantConfigErr bool
	}{
		{"opt out", "enabled: true\nobserve: false\n", false},
		{"invalid endpoint", "enabled: true\nobserve: true\nmanagement_url: http://localhost:8317\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seen, canceled := make(chan struct{}), make(chan struct{})
			var requests atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 {
					close(seen)
					<-r.Context().Done()
					close(canceled)
				}
			}))
			t.Cleanup(s.Close)
			h := newHandler(func(level, message string, fields map[string]any) {
				t.Error("observer logged a canceled poll")
			})
			t.Cleanup(func() { h.stop(true) })
			call := func(method, config string) *nativeabi.Error {
				raw, err := json.Marshal(map[string][]byte{"config_yaml": []byte(config)})
				if err != nil {
					t.Fatal(err)
				}
				_, failure := h.Call(method, raw)
				return failure
			}
			if failure := call(nativeabi.MethodPluginRegister, "enabled: true\nobserve: true\nmanagement_url: "+s.URL+"\n"); failure != nil {
				t.Fatal(failure)
			}
			select {
			case <-seen:
			case <-time.After(3 * time.Second):
				t.Fatal("initial poll did not start")
			}
			done := h.done
			failure := call(nativeabi.MethodPluginReconfigure, tc.yaml)
			if (!tc.wantConfigErr && failure != nil) || (tc.wantConfigErr && (failure == nil || failure.Code != "invalid_config")) {
				t.Fatalf("reconfigure error = %v, want config error: %v", failure, tc.wantConfigErr)
			}
			select {
			case <-done:
			default:
				t.Fatal("reconfigure returned before the worker exited")
			}
			select {
			case <-canceled:
			case <-time.After(3 * time.Second):
				t.Fatal("in-flight request was not canceled")
			}
			_, _ = h.Call(methodSchedulerPick, nil)
			if h.done != nil || requests.Load() != 1 {
				t.Fatal("another poll was started after stopping the observer")
			}
		})
	}
}

func TestRunObserverStopsAfterFirstManagementDenial(t *testing.T) {
	for _, tc := range []struct {
		status int
		reason string
	}{
		{http.StatusUnauthorized, "http_status_401"},
		{http.StatusForbidden, "http_status_403"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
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
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			logs := 0
			// Rapid ticks exercise the terminal status instead of waiting for
			// the production interval; the worker returns without consuming any.
			config := observerConfig{Endpoint: endpoint, PollInterval: time.Nanosecond}
			scheduler := newRequestScheduler(config)
			scheduler.publish(&credentialSnapshot{}, time.Now())
			runObserver(ctx, config, private, [32]byte{}, func(level, message string, fields map[string]any) {
				logs++
				if level != "warn" || message != "codex-quota-rotation: pool observation unavailable" || len(fields) != 1 || fields["reason"] != tc.reason {
					t.Error("management denial produced anything other than a sanitized status warning")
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

func TestObserverEquivalentReconfigureDoesNotRepeatDeniedPoll(t *testing.T) {
	t.Setenv(managementKeyEnv, "fixture-management-key")
	var requests atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(s.Close)
	h := newHandler(func(level, message string, fields map[string]any) {})
	t.Cleanup(func() { h.stop(true) })
	const enabled = "enabled: true\nobserve: true\nmanagement_url: "
	call := func(method, config string) {
		t.Helper()
		raw, err := json.Marshal(map[string][]byte{"config_yaml": []byte(config)})
		if err != nil {
			t.Fatal(err)
		}
		if _, failure := h.Call(method, raw); failure != nil {
			t.Fatal(failure)
		}
	}
	wait := func() {
		t.Helper()
		select {
		case <-h.done:
		case <-time.After(3 * time.Second):
			t.Fatal("denied worker did not stop")
		}
	}
	call(nativeabi.MethodPluginRegister, enabled+s.URL)
	wait()
	first := h.done
	call(nativeabi.MethodPluginReconfigure, enabled+s.URL+"/\npriority: 20\n")
	if h.done != first || requests.Load() != 1 {
		t.Fatal("equivalent configuration retried a rejected key")
	}
	call(nativeabi.MethodPluginReconfigure, "enabled: true\nobserve: false\n")
	call(nativeabi.MethodPluginReconfigure, enabled+s.URL)
	wait()
	if requests.Load() != 2 {
		t.Fatal("explicit opt-in did not restart the observer")
	}
}
