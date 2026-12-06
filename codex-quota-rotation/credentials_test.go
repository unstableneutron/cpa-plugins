package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unstableneutron/cpa-plugins/internal/quotarotation"
)

func fixtureCredentials(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/credentials.json")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestDecodeCredentialsUsesSchedulerAuthIDAndCredentialObservation(t *testing.T) {
	snapshot, err := decodeCredentials(fixtureCredentials(t))
	if err != nil {
		t.Fatal(err)
	}
	observedAt := time.Date(2026, 8, 14, 11, 58, 0, 0, time.UTC)
	want := []quotarotation.Account{
		{ID: "codex/disabled.json", Priority: 10, Disabled: true},
		{ID: "codex/missing-observation.json", Priority: 9},
		{ID: "codex/two-windows.json", Priority: 6, Windows: []quotarotation.Window{
			{Name: "300m", RemainingPct: 87.5, ResetAt: observedAt.Add(30 * time.Minute), ObservedAt: observedAt},
			{Name: "weekly", RemainingPct: 68, ResetAt: time.Unix(1786800000, 0).UTC(), ObservedAt: observedAt},
		}},
		{ID: "codex/weekly-only.json", Priority: 7, Windows: []quotarotation.Window{
			{Name: "weekly", RemainingPct: 5, ResetAt: time.Unix(1786712400, 0).UTC(), ObservedAt: observedAt},
		}},
	}
	if !reflect.DeepEqual(snapshot.Accounts, want) || snapshot.Unmatched != 1 {
		t.Fatalf("snapshot = %+v, want accounts %+v and one unmatched row", snapshot, want)
	}
	dupes, err := decodeCredentials([]byte(`{"files":[{"id":"same","provider":"codex"},{"id":"same","provider":"codex"},{"id":"Same","provider":"codex"}]}`))
	if err != nil || dupes.Unmatched != 2 || len(dupes.Accounts) != 1 || dupes.Accounts[0].ID != "Same" {
		t.Fatalf("duplicate identity handling: %+v, %v", dupes, err)
	}
}

func TestDecodeCodexWindowsDoesNotMistakeMalformedFieldsForAbsent(t *testing.T) {
	const weekly = `"X-Codex-Primary-Used-Percent":"95","X-Codex-Primary-Window-Minutes":"10080","X-Codex-Primary-Reset-At":"1786708800"`
	for _, tc := range []struct {
		name, signals string
		want          int
	}{
		{"absent secondary", weekly, 1},
		{"zero secondary", weekly + `,"X-Codex-Secondary-Window-Minutes":"0","X-Codex-Secondary-Reset-At":"0"`, 1},
		{"valid zero usage", weekly + `,"X-Codex-Secondary-Window-Minutes":"300","X-Codex-Secondary-Used-Percent":"0","X-Codex-Secondary-Reset-After-Seconds":"60"`, 2},
		{"secondary without duration", weekly + `,"X-Codex-Secondary-Used-Percent":"0"`, 0},
		{"contradictory zero placeholder", weekly + `,"X-Codex-Secondary-Window-Minutes":"0","X-Codex-Secondary-Used-Percent":"100"`, 0},
		{"secondary null", weekly + `,"X-Codex-Secondary-Window-Minutes":null`, 0},
		{"secondary non-finite", weekly + `,"X-Codex-Secondary-Window-Minutes":"300","X-Codex-Secondary-Used-Percent":"NaN","X-Codex-Secondary-Reset-After-Seconds":"60"`, 0},
		{"malformed absolute reset", strings.Replace(weekly, "1786708800", "not-a-time", 1), 0},
		{"millisecond rather than second reset", strings.Replace(weekly, "1786708800", "1786708800000", 1), 0},
		{"overflowing relative reset", strings.Replace(weekly, `Reset-At":"1786708800`, `Reset-After-Seconds":"9223372036854775807`, 1), 0},
		{"missing primary usage", `"X-Codex-Primary-Window-Minutes":"10080","X-Codex-Primary-Reset-At":"1786708800"`, 0},
		{"out of range usage", strings.Replace(weekly, `"95"`, `"101"`, 1), 0},
		{"ambiguous case-folded signals", weekly + `,"x-codex-primary-used-percent":"2"`, 0},
		{"additional or model-specific alone", `"x-codex-additional-spark-primary-used-percent":"95"`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := json.RawMessage(`{"observed_at":"2026-08-14T11:58:00Z","signals":{` + tc.signals + `}}`)
			if got := decodeCodexWindows(raw); len(got) != tc.want {
				t.Fatalf("decodeCodexWindows = %+v, want %d windows", got, tc.want)
			}
		})
	}
}

func TestFetchCredentialsUsesOnlyLocalGETAndDoesNotFollowRedirects(t *testing.T) {
	const testKey = "fixture-management-key"
	fixture := fixtureCredentials(t)
	var redirected atomic.Bool
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Store(true)
	}))
	t.Cleanup(redirect.Close)
	t.Setenv("HTTP_PROXY", redirect.URL)
	for _, tc := range []struct {
		name, wantError string
		response        func(http.ResponseWriter, *http.Request)
	}{
		{"success", "", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(fixture) }},
		{"redirect", "http_status_302", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, redirect.URL, http.StatusFound)
		}},
		{"rejected", "http_status_401", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, testKey, http.StatusUnauthorized)
		}},
		{"invalid snapshot", "snapshot_invalid", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"unexpected":"`+testKey+`"}`)
		}},
		{"oversize", "response_unreadable_or_too_large", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, strings.Repeat(" ", maxSnapshotBytes+1))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.RequestURI() != credentialsPath || r.Header.Get("Authorization") != "Bearer "+testKey || r.ContentLength != 0 {
					t.Error("collector did not issue the expected credential-list GET with management authorization")
				}
				tc.response(w, r)
			}))
			defer s.Close()
			endpoint, err := credentialsEndpoint(s.URL)
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := fetchCredentials(context.Background(), newCredentialsClient(), endpoint, testKey)
			if tc.wantError == "" {
				if err != nil || len(snapshot.Accounts) != 4 {
					t.Fatalf("unexpected snapshot: %+v, %v", snapshot, err)
				}
			} else if err == nil || err.Error() != tc.wantError {
				t.Fatalf("error = %v, want %s", err, tc.wantError)
			}
		})
	}
	if redirected.Load() {
		t.Error("management credential request reached a redirect target or proxy")
	}
}

func TestFetchCredentialsCancelsPendingDial(t *testing.T) {
	t.Parallel()
	endpoint, err := credentialsEndpoint("http://127.0.0.1:8317")
	if err != nil {
		t.Fatal(err)
	}
	client := newCredentialsClient()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dialStarted, dialCanceled := make(chan struct{}), make(chan struct{})
	client.Transport.(*http.Transport).DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		close(dialStarted)
		select {
		case <-ctx.Done():
			close(dialCanceled)
			return nil, ctx.Err()
		case <-t.Context().Done():
			return nil, t.Context().Err()
		}
	}
	result := make(chan error, 1)
	go func() {
		_, err := fetchCredentials(ctx, client, endpoint, "fixture-key")
		result <- err
	}()
	select {
	case <-dialStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("poll did not start a dial")
	}
	cancel()
	select {
	case err := <-result:
		if err == nil || err.Error() != "request_failed" {
			t.Fatalf("canceled poll error = %v, want request_failed", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("canceled poll did not return")
	}
	select {
	case <-dialCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("management dial outlived the canceled poll")
	}
}
