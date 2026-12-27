package main

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestRoutesAdvertiseOnlyPublicModels(t *testing.T) {
	f := newFixture(t, routesConfig)
	host := hostConfig{
		OAuthModelAlias: map[string][]modelAlias{providerID: {{Name: "team/general", Alias: "general"}, {Name: providerID, Alias: "ghost"}}},
		ExcludedModels:  map[string][]string{providerID: {"JB/*-stencil"}},
	}
	for _, method := range []string{"model.static", "model.for_auth"} {
		var got modelResponse
		if failure := f.invoke(method, modelRequest{Host: host}, &got); failure != nil {
			t.Fatal(failure)
		}
		var ids []string
		for _, model := range got.Models {
			ids = append(ids, model.ID)
			if model.Object != "model" || model.DisplayName != model.ID || model.Name != "" || !model.UserDefined {
				t.Errorf("%s advertises %+v", method, model)
			}
		}
		if want := []string{"jb/deepseek-v4.1-flash-ultrafast", "team/general"}; got.Provider != providerID || !slices.Equal(ids, want) {
			t.Fatalf("%s = %q %v, want %v", method, got.Provider, ids, want)
		}
	}
}

// The host-routed model alone selects the route; the payload names another one.
func TestExecuteUsesRouteOfHostModel(t *testing.T) {
	for public, want := range map[string]string{
		"jb/deepseek-v4.1-flash-ultrafast": "fireworks/deepseek-v4.1-flash-ultrafast",
		"jb/deepseek-v4.1-flash-stencil":   "deepseek/deepseek-v4.1-flash-stencil",
		"team/general":                     "acme/general-1",
	} {
		for _, payloadModel := range []string{public, "team/general", "acme/other"} {
			f := newFixture(t, routesConfig, upstream{chunks: []string{completion}})
			if _, failure := f.execute(false, routedCall(public, payloadModel)); failure != nil {
				t.Fatalf("%s: %+v", public, failure)
			}
			request := f.host.requests[0]
			var sent struct{ Model string }
			if err := json.Unmarshal(request.Body, &sent); err != nil || sent.Model != want {
				t.Errorf("%s with payload model %s: upstream model = %q, %v, want %q", public, payloadModel, sent.Model, err, want)
			}
			if request.URL != "https://gateway.example/v1/chat/completions" || request.Headers.Get("Authorization") != "Bearer "+testKey {
				t.Errorf("%s: sent to %s", public, request.URL)
			}
		}
	}
}

func TestExecuteAppliesRouteReasoning(t *testing.T) {
	const config = routesConfig + `reasoning-effort: medium
route-reasoning:
  jb/deepseek-v4.1-flash-ultrafast: {reasoning-effort: high, reasoning-field: thinking_level}
  jb/deepseek-v4.1-flash-stencil: {reasoning-effort: ""}
`
	const overridden, omitted, global = "jb/deepseek-v4.1-flash-ultrafast", "jb/deepseek-v4.1-flash-stencil", "team/general"
	for name, tc := range map[string]struct {
		public, client string
		effort, level  any
	}{
		"override":                       {overridden, "", nil, "high"},
		"client effort in route field":   {overridden, `"thinking_level":"low",`, nil, "low"},
		"client effort in default field": {overridden, `"reasoning_effort":"low",`, nil, "low"},
		"omitted":                        {omitted, "", nil, nil},
		"client effort when omitted":     {omitted, `"reasoning_effort":"low",`, "low", nil},
		"global":                         {global, "", "medium", nil},
		"client effort over global":      {global, `"reasoning_effort":"low",`, "low", nil},
	} {
		t.Run(name, func(t *testing.T) {
			eachMethod(t, func(t *testing.T, stream bool) {
				f := newFixture(t, config, upstream{chunks: []string{completion}})
				call := routedCall(tc.public, tc.public)
				call["Payload"] = []byte(`{` + tc.client + `"model":"m","messages":[{"role":"user","content":"hi"}]}`)
				if _, failure := f.execute(stream, call); failure != nil {
					t.Fatalf("%+v", failure)
				}
				var sent map[string]any
				if err := json.Unmarshal(f.host.requests[0].Body, &sent); err != nil {
					t.Fatal(err)
				}
				if sent["reasoning_effort"] != tc.effort || sent["thinking_level"] != tc.level {
					t.Errorf("reasoning_effort, thinking_level = %v, %v, want %v, %v", sent["reasoning_effort"], sent["thinking_level"], tc.effort, tc.level)
				}
			})
		})
	}
}

func TestExecuteRejectsUnroutedModel(t *testing.T) {
	for _, model := range []string{"", providerID, "Team/General", "acme/general-1", defaultModel} {
		eachMethod(t, func(t *testing.T, stream bool) {
			f := newFixture(t, routesConfig)
			_, failure := f.execute(stream, routedCall(model, "team/general"))
			// A credential-scoped failure would make the host try other accounts.
			if failure == nil || failure.Scope != "request" || failure.Retryable || failure.HTTPStatus < 400 || failure.HTTPStatus >= 500 {
				t.Errorf("model %q: failure = %+v, want a request-scoped client error", model, failure)
			}
			if n := len(f.host.requests); n != 0 {
				t.Errorf("model %q reached upstream %d times", model, n)
			}
		})
	}
}

func routedCall(model, payloadModel string) map[string]any {
	request := executorCall()
	request["Model"] = model
	request["Payload"] = []byte(`{"model":"` + payloadModel + `","messages":[{"role":"user","content":"hi"}]}`)
	return request
}
