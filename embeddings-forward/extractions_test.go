package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"testing"

	"github.com/unstableneutron/cpa-plugins/internal/nativeabi"
)

const landmarkTestConfig = `
extractions:
  enabled: true
  providers: [{name: landbase, base_url: %s/inference, api_keys: [lb], models: [{name: landmark-1, alias: lm}]}]
`

func TestExtractionsForwardNativeAndDecisionRequests(t *testing.T) {
	const fields = `{"company":{"type":"text","instructions":"Extract the company name"}}`
	const upstreamBody = `{"answers":{"company":{"type":"text","value":"Acme","status":"bound","binding":{"candidates":[{"evidence":{"text":"Acme"}}]}}},"usage":{"input_tokens":18,"output_tokens":0}}`
	const input = `{"model":"lm","state":"Acme opened.\nBeta closed.",`
	const header = "Typesafe-Danger-Zone-Long-Context"
	decisionBody := input + `"questions":` + fields + `,"provider":{"order":["elsewhere"]},"user":"ignored","session_id":"ignored","trace":{"span_name":"ignored"}}`
	decisionHeaders := map[string][]string{header: {"true"}}
	wantBody := `{"model":"landmark-1","state":"Acme opened.\nBeta closed.","fields":` + fields + `}`
	for _, tc := range []struct {
		path, body string
		headers    map[string][]string
	}{
		{"/inference/extractions", input + `"fields":` + fields + `}`, nil},
		{routeSystemOne, decisionBody, decisionHeaders},
		{routeDecisions, decisionBody, decisionHeaders},
	} {
		t.Run(tc.path, func(t *testing.T) {
			landbase := newFixture(t, func(seenRequest) (int, string, string) { return http.StatusOK, "", upstreamBody })
			h := newTestHandler(t, fmt.Sprintf(landmarkTestConfig, landbase.server.URL))
			resp := h.post(tc.path, tc.body, tc.headers)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("response = %d %s", resp.StatusCode, resp.Body)
			}
			seen := landbase.requests()
			if len(seen) != 1 {
				t.Fatalf("Landbase requests = %d, want 1", len(seen))
			}
			req := seen[0]
			if req.path != "/inference/extractions" {
				t.Errorf("upstream path = %q, want /inference/extractions", req.path)
			}
			assertExtractionJSON(t, req.raw, wantBody)
			if tc.headers != nil && req.headers.Get(header) != "" {
				t.Errorf("forwarded %s to Landbase", header)
			}
			assertExtractionJSON(t, resp.Body, upstreamBody)
		})
	}
}

func TestExtractionsRejectInvalidDecisionRequestsAndIsolateModels(t *testing.T) {
	reject := func(seenRequest) (int, string, string) { return http.StatusTeapot, "", `{}` }
	landbase, decisions := newFixture(t, reject), newFixture(t, reject)
	h := newTestHandler(t, fmt.Sprintf(landmarkTestConfig+`
decisions:
  enabled: true
  providers: [{name: decisions, base_url: %s, api_keys: [d], models: [{name: decision-model, alias: dm}]}]
`, landbase.server.URL, decisions.server.URL))
	const question = `"company":{"type":"text","instructions":"Extract the company name"}`
	for _, path := range []string{routeSystemOne, routeDecisions} {
		for _, tc := range []struct {
			name, body string
			status     int
		}{
			{"conflicting fields", `{"model":"lm","state":"Acme","questions":{` + question + `},"fields":{` + question + `}}`, http.StatusBadRequest},
			{"empty questions", `{"model":"lm","state":"Acme","questions":{  }}`, http.StatusBadRequest},
			{"array questions", `{"model":"lm","state":"Acme","questions":[]}`, http.StatusBadRequest},
			{"object state", `{"model":"lm","state":{"company":"Acme"},"questions":{` + question + `}}`, http.StatusBadRequest},
			{"null state", `{"model":"lm","state":null,"questions":{` + question + `}}`, http.StatusBadRequest},
			{"assets", `{"model":"lm","state":"Acme","questions":{` + question + `},"assets":{"image":"https://example.invalid/image.png"}}`, http.StatusBadRequest},
			{"unknown model", `{"model":"unknown-model","state":"Acme","questions":{` + question + `}}`, http.StatusNotFound},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				resp := h.post(path, tc.body, nil)
				if resp.StatusCode != tc.status {
					t.Fatalf("response = %d %s, want %d", resp.StatusCode, resp.Body, tc.status)
				}
			})
		}
	}
	resp := h.post("/inference/extractions", `{"model":"dm","state":"Acme","fields":{`+question+`}}`, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("native request for decision model = %d %s, want 404", resp.StatusCode, resp.Body)
	}
	if got := len(landbase.requests()); got != 0 {
		t.Errorf("Landbase received %d rejected requests", got)
	}
	if got := len(decisions.requests()); got != 0 {
		t.Errorf("decisions upstream received %d rejected requests", got)
	}
}

func TestExtractionsRegisterWithoutDecisionsAndRequireModels(t *testing.T) {
	h := newTestHandler(t, fmt.Sprintf(landmarkTestConfig, "https://landbase.invalid"))
	result, callErr := h.Call(methodIngressRegister, nil)
	if callErr != nil {
		t.Fatal(callErr)
	}
	got := make(map[string][]string)
	for _, route := range result.(ingressRegistrationResponse).Routes {
		got[route.Path] = append(got[route.Path], route.Methods...)
	}
	want := map[string][]string{
		"/inference/extractions": {http.MethodPost},
		routeSystemOne:           {http.MethodPost},
		routeDecisions:           {http.MethodPost},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("registered routes = %v, want %v", got, want)
	}

	for _, models := range []string{"", ", models: []"} {
		config := `extractions: {enabled: true, providers: [{name: landbase, base_url: https://landbase.invalid/inference, api_keys: [lb]` + models + `}]}`
		if _, callErr := h.Call(nativeabi.MethodPluginReconfigure, mustJSON(lifecycleRequest{ConfigYAML: []byte(config)})); callErr == nil || callErr.Code != "invalid_config" {
			t.Errorf("config with model suffix %q: expected invalid_config, got %v", models, callErr)
		}
	}
}

func assertExtractionJSON(t *testing.T, got []byte, want string) {
	t.Helper()
	var actual, expected any
	if err := json.Unmarshal(got, &actual); err != nil {
		t.Fatalf("invalid JSON %s: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatalf("invalid expected JSON %s: %v", want, err)
	}
	if !reflect.DeepEqual(actual, expected) {
		t.Errorf("JSON = %s, want %s", got, want)
	}
}
