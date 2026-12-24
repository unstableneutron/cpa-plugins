package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func spotlightConfig(baseURL string) string {
	return fmt.Sprintf(`
spotlight:
  enabled: true
  providers:
    - name: stencil
      base_url: %s
      api_keys: [stencil-key]
      models: [{name: whiskers-latest, alias: spotlight}]
`, baseURL)
}

func TestSpotlightPostForwardsRanking(t *testing.T) {
	const reply = `{"answers":{"q":{"scores":[0.1,0.9]}},"model":"whiskers-1.0.0"}`
	upstream := newFixture(t, func(seenRequest) (int, string, string) { return http.StatusOK, "", reply })
	h := newTestHandler(t, spotlightConfig(upstream.server.URL))
	const body = `{ "model": "whiskers-latest", "state": {"task":"find the error"}, "source": "bash", "items": ["build ok","ERROR"], "questions": {"q":{"probe":"The failing line is:"}}, "thinking": "low" }`
	for _, request := range []string{body, strings.Replace(body, `"whiskers-latest"`, `"spotlight"`, 1)} {
		resp := h.post(routeSpotlight, request, nil)
		if resp.StatusCode != http.StatusOK || string(resp.Body) != reply {
			t.Fatalf("response = %d %s", resp.StatusCode, resp.Body)
		}
	}
	seen := upstream.requests()
	if len(seen) != 2 || seen[0].path != "/v1/spotlight" || seen[0].authorization != "Bearer stencil-key" || string(seen[0].raw) != body {
		t.Fatalf("unexpected upstream requests: %+v", seen)
	}
	var expected map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &expected); err != nil {
		t.Fatal(err)
	}
	if !maps.EqualFunc(seen[1].body, expected, func(a, b json.RawMessage) bool { return bytes.Equal(a, b) }) {
		t.Fatalf("alias changed ranking payload: %s", seen[1].raw)
	}
}

func TestSpotlightGetPassesThroughAccessReply(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		body   string
	}{
		{"granted", http.StatusNoContent, ""},
		{"denied", http.StatusForbidden, `{"code":"waitlisted","message":"Spotlight is waitlisted"}`},
		{"busy", http.StatusTooManyRequests, "try again later"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || len(body) != 0 || r.Method != http.MethodGet || r.URL.Path != routeSpotlight || r.Header.Get("Authorization") != "Bearer stencil-key" {
					t.Errorf("unexpected access probe: %s %s, body %q (%v)", r.Method, r.URL.Path, body, err)
				}
				w.Header().Set("Retry-After", "37")
				w.Header().Set("Stencil-Cost-Usd", "0.01")
				w.Header().Set("Stencil-Billed-To", "exempt")
				w.WriteHeader(tt.status)
				if tt.body != "" {
					_, _ = io.WriteString(w, tt.body)
				}
			}))
			defer upstream.Close()
			h := newTestHandler(t, spotlightConfig(upstream.URL))
			result, err := h.Call(methodIngressRegister, nil)
			if err != nil {
				t.Fatal(err)
			}
			routes := result.(ingressRegistrationResponse).Routes
			if len(routes) != 1 || routes[0].Path != routeSpotlight || !slices.Contains(routes[0].Methods, http.MethodGet) || !slices.Contains(routes[0].Methods, http.MethodPost) {
				t.Fatalf("unexpected routes: %+v", routes)
			}
			resp := h.request(http.MethodGet, routeSpotlight, "", nil)
			if resp.StatusCode != tt.status || string(resp.Body) != tt.body || headerValue(resp.Headers, "Retry-After") != "37" ||
				headerValue(resp.Headers, "Stencil-Cost-Usd") != "0.01" || headerValue(resp.Headers, "Stencil-Billed-To") != "exempt" {
				t.Fatalf("access reply = %+v, body %q", resp, resp.Body)
			}
		})
	}
}

func TestDisabledSpotlightLeavesBothMethodsUnrouted(t *testing.T) {
	h := newTestHandler(t, "spotlight: {enabled: false}")
	result, err := h.Call(methodIngressRegister, nil)
	if err != nil || len(result.(ingressRegistrationResponse).Routes) != 0 {
		t.Fatalf("disabled Spotlight registered routes: %v, %v", result, err)
	}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		result, err := h.Call(methodIngressHandle, mustJSON(ingressRequest{Method: method, Path: routeSpotlight}))
		if err != nil || result.(ingressResponse).Handled {
			t.Fatalf("disabled Spotlight handled %s: %v, %v", method, result, err)
		}
	}
}
