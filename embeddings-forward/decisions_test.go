package main

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestDecideRejectsIncompleteAnswers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "empty answers", body: `{"answers":{}}`},
		{name: "partial answers", body: `{"answers":{"a":{"value":true}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newTestHandler(t, `
decisions:
  enabled: true
  providers: [{name: upstream, base_url: 'https://upstream.invalid', api_keys: [k]}]
`)
			h.do = func(hostHTTPRequest) (hostHTTPResponse, error) {
				return hostHTTPResponse{StatusCode: http.StatusOK, Body: []byte(tc.body)}, nil
			}
			resp := h.post(routeDecisions, `{"model":"m","questions":{"a":{},"b":{}}}`, nil)
			if resp.StatusCode != http.StatusBadGateway || errorCode(t, resp) != "invalid_upstream_response" {
				t.Fatalf("response = %d %s, want 502 invalid_upstream_response", resp.StatusCode, resp.Body)
			}
			var payload struct {
				Error struct {
					Provider string `json:"provider"`
				} `json:"error"`
			}
			if err := json.Unmarshal(resp.Body, &payload); err != nil || payload.Error.Provider != "upstream" {
				t.Fatalf("response = %s (%v), want error attributed to upstream", resp.Body, err)
			}
		})
	}
}
