package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/unstableneutron/cpa-plugins/internal/nativeabi"
)

func wireJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func fixtureRequest(t *testing.T, fields ...parserFixturePart) []byte {
	t.Helper()
	headers, body := parserFixtureForm(t, append(fields, parserFixtureFile("voice.wav", "audio/wav", parserFixtureWAV()))...)
	headers.Set("Authorization", "Bearer frontend-secret")
	return wireJSON(t, ingressRequest{http.MethodPost, transcriptionPath, headers, body, "request-scope"})
}

func TestTranscriptionThroughNativeRuntime(t *testing.T) {
	const transcript = "Hôm nay deploy CPA."
	var rt nativeabi.Runtime
	h := newHandler()
	h.call = rt.HostCall
	calls := 0
	err := rt.Initialize(h, func(method string, payload []byte) ([]byte, int) {
		calls++
		var req struct {
			ID   string `json:"host_callback_id"`
			Body []byte `json:"body"`
		}
		if err := json.Unmarshal(payload, &req); err != nil || method != "host.model.execute" || req.ID != "request-scope" || bytes.Contains(payload, []byte("frontend-secret")) || bytes.Contains(req.Body, []byte("frontend-secret")) {
			t.Fatalf("unexpected host call: %s, scope %s, err %v", method, req.ID, err)
		}
		if calls == 4 {
			return []byte(`{"ok":false,"error":{"http_status":429,"message":"sensitive-provider-detail"}}`), 1
		}
		body := []byte(`{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"` + transcript + `"}]}]}`)
		return wireJSON(t, map[string]any{"ok": true, "result": map[string]any{"status_code": 200, "body": body}}), 0
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Shutdown()
	call := func(method string, payload []byte) json.RawMessage {
		t.Helper()
		result, status := rt.Call(method, payload)
		var env nativeabi.Envelope
		if err := json.Unmarshal(result, &env); err != nil || status != 0 || !env.OK {
			t.Fatalf("%s failed: %s", method, result)
		}
		return env.Result
	}
	call("plugin.register", []byte(`{}`))
	for _, tc := range []struct{ format, lang, mime, want string }{
		{"json", "", "application/json", `{"text":"` + transcript + `"}`},
		{"text", "vi", "text/plain; charset=utf-8", transcript},
		{"verbose_json", "vi", "application/json", `{"language":"vi","segments":[],"task":"transcribe","text":"` + transcript + `"}`},
	} {
		var resp ingressResponse
		raw := call("ingress.handle", fixtureRequest(t, parserFixtureField("response_format", tc.format), parserFixtureField("language", tc.lang)))
		if err := json.Unmarshal(raw, &resp); err != nil || !resp.Handled || resp.Response == nil {
			t.Fatalf("no response: %s", raw)
		}
		r := resp.Response
		if r.StatusCode != 200 || r.Headers.Get("Content-Type") != tc.mime || string(r.Body) != tc.want {
			t.Errorf("%s: %d %v %s", tc.format, r.StatusCode, r.Headers, r.Body)
		}
	}
	for _, tc := range []struct {
		part   parserFixturePart
		status int
		kind   string
	}{
		{parserFixtureField("response_format", "vtt"), 400, "invalid_request_error"},
		{parserFixtureField("model", "whisper-1"), 429, "rate_limit_error"},
	} {
		var resp ingressResponse
		raw := call("ingress.handle", fixtureRequest(t, tc.part))
		if err := json.Unmarshal(raw, &resp); err != nil || !resp.Handled || resp.Response == nil {
			t.Fatalf("no error response: %s", raw)
		}
		r := resp.Response
		var parsed struct {
			Error struct{ Type, Message, Code string }
		}
		if err := json.Unmarshal(r.Body, &parsed); err != nil || r.StatusCode != tc.status || parsed.Error.Type != tc.kind || parsed.Error.Message == "" || parsed.Error.Code == "" || bytes.Contains(r.Body, []byte("sensitive-provider-detail")) {
			t.Errorf("unexpected error: %d %s", r.StatusCode, r.Body)
		}
	}
	if calls != 4 {
		t.Fatalf("invalid client request reached upstream: %d calls", calls)
	}
}

func TestRouteAndReconfiguration(t *testing.T) {
	h := newHandler()
	configure := func(method, cfg string) *nativeabi.Error {
		_, err := h.Call(method, wireJSON(t, map[string][]byte{"config_yaml": []byte(cfg)}))
		return err
	}
	if err := configure("plugin.register", "default_model: model-a"); err != nil {
		t.Fatal(err)
	}
	for _, req := range []ingressRequest{{Method: "GET", Path: transcriptionPath}, {Method: "POST", Path: "/v1/responses"}} {
		result, err := h.Call("ingress.handle", wireJSON(t, req))
		if err != nil || result.(ingressResponse).Handled {
			t.Fatalf("hijacked %s %s", req.Method, req.Path)
		}
	}
	if err := configure("plugin.reconfigure", "endpoint: http://invalid.example"); err == nil || err.Code != "invalid_config" {
		t.Fatal("accepted untrusted endpoint")
	}
	h.call = func(_ string, req, result any) error {
		var model struct{ Model string }
		if err := json.Unmarshal(wireJSON(t, req), &model); err != nil {
			return err
		}
		body := fmt.Sprintf(`{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":%q}]}]}`, model.Model)
		return json.Unmarshal(wireJSON(t, map[string]any{"status_code": 200, "body": []byte(body)}), result)
	}
	request := fixtureRequest(t, parserFixtureField("response_format", "text"))
	check := func(want string) {
		result, err := h.Call("ingress.handle", request)
		if err != nil {
			t.Error(err)
			return
		}
		r := result.(ingressResponse).Response
		if got := string(r.Body); got != want && !(want == "either" && (got == "model-a" || got == "model-b")) {
			t.Errorf("transcribed with %q, want %q", got, want)
		}
	}
	check("model-a")
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 20 {
			check("either")
		}
	})
	for range 10 {
		for _, model := range []string{"model-a", "model-b"} {
			if err := configure("plugin.reconfigure", "default_model: "+model); err != nil {
				t.Error(err)
			}
		}
	}
	wg.Wait()
	check("model-b")
}
