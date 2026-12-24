package main

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

const openAIDecisionsConfig = `
decisions:
  enabled: true
  providers:
    - {name: openai, base_url: 'https://openai.invalid/v1', api: openai, api_keys: [oa], models: [{name: gpt-6-luna, alias: gpt-6-luna-decisions}]}
    - {name: backup, base_url: 'https://backup.invalid/api', api_keys: [bk], models: [{name: openai/luna, alias: gpt-6-luna-decisions}]}
`

func assertJSON(t *testing.T, got []byte, want string) {
	t.Helper()
	var a, b any
	if err := json.Unmarshal(got, &a); err != nil {
		t.Fatalf("invalid JSON %s: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &b); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestOpenAIDecisionsTranslatesBothWays(t *testing.T) {
	t.Parallel()
	for _, route := range []string{routeDecisions, routeSystemOne} {
		h := newTestHandler(t, openAIDecisionsConfig)
		var sent []hostHTTPRequest
		h.do = func(req hostHTTPRequest) (hostHTTPResponse, error) {
			sent = append(sent, req)
			return hostHTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{"model":"gpt-6-luna","answers":[
				{"type":"predicate","name":"bug","probability":0.96},
				{"type":"choice","name":"team","choice":"pay","confidence":0.75,"probabilities":[{"value":"pay","probability":0.84},{"value":"web","probability":0.16}]},
				{"type":"score","name":"urgency","score":0.99,"confidence":0.9,"probabilities":[{"value":0,"label":"0","probability":0.01},{"value":1,"label":"1","probability":0.99}]},
				{"type":"refusal","name":"no"}],"usage":{"input_tokens":42,"output_tokens":0}}`)}, nil
		}
		resp := h.post(route, `{"model":"gpt-6-luna-decisions","session_id":"s","state":{"ticket":"a < b"},"questions":{
			"bug":{"type":"noul","instructions":"Is it a bug?","criteria":{"true":"broken","false":{"kind":"question"}}},
			"team":{"type":"choice","instructions":["pick","one"],"criteria":{"pay":"Billing","web":null}},
			"urgency":{"type":"score","criteria":["later","now"]},
			"no":{"type":"noul","instructions":"refuse"}}}`, nil)
		if resp.StatusCode != http.StatusOK || len(sent) != 1 || sent[0].URL != "https://openai.invalid/v1/decisions" {
			t.Fatalf("response = %d %s, requests = %d", resp.StatusCode, resp.Body, len(sent))
		}
		assertJSON(t, sent[0].Body, `{"model":"gpt-6-luna","input":"{\"ticket\":\"a < b\"}","questions":[
			{"type":"predicate","name":"bug","instructions":"Is it a bug?\nTrue: broken\nFalse: {\"kind\":\"question\"}"},
			{"type":"choice","name":"team","instructions":"[\"pick\",\"one\"]","choices":[{"value":"pay","description":"Billing"},{"value":"web"}]},
			{"type":"score","name":"urgency","instructions":"","levels":[{"label":"0","description":"later"},{"label":"1","description":"now"}]},
			{"type":"predicate","name":"no","instructions":"refuse"}]}`)
		assertJSON(t, resp.Body, `{"model":"gpt-6-luna","usage":{"input_tokens":42,"output_tokens":0},"answers":{
			"bug":{"type":"noul","noul":0.96},
			"team":{"type":"choice","choice":"pay","confidence":0.75,"probabilities":{"pay":0.84,"web":0.16}},
			"urgency":{"type":"score","score":0.99,"confidence":0.9,"legend":{"0":"later","1":"now"},"probabilities":{"0":0.01,"1":0.99}},
			"no":{"type":"refusal"}}}`)
	}
}

func TestOpenAIDecisionsPlacesImagesWhereReferenced(t *testing.T) {
	t.Parallel()
	h := newTestHandler(t, openAIDecisionsConfig)
	var sent []byte
	h.do = func(req hostHTTPRequest) (hostHTTPResponse, error) {
		sent = req.Body
		return hostHTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{"answers":[{"type":"predicate","name":"q","probability":1},{"type":"predicate","name":"r","probability":0}]}`)}, nil
	}
	resp := h.post(routeDecisions, `{"model":"gpt-6-luna","state":"photo_a","assets":{
		"photo_a":{"format":"jpg","data_base64":"QQ=="},"photo_b":{"format":"png","data_base64":"Qg=="}},
		"questions":{"q":{"type":"noul","instructions":"like photo_b?"},"r":{"type":"noul","instructions":"dark?"}}}`, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("response = %d %s", resp.StatusCode, resp.Body)
	}
	assertJSON(t, sent, `{"model":"gpt-6-luna","input":[{"role":"user","content":[
		{"type":"input_text","text":"photo_a"},{"type":"input_text","text":"Image photo_a:"},
		{"type":"input_image","image_url":"data:image/jpeg;base64,QQ=="}]}],"questions":[
		{"type":"predicate","name":"q","instructions":[{"type":"input_text","text":"like photo_b?"},
			{"type":"input_text","text":"Image photo_b:"},{"type":"input_image","image_url":"data:image/png;base64,Qg=="}]},
		{"type":"predicate","name":"r","instructions":"dark?"}]}`)
}

func TestOpenAIDecisionsFailsOver(t *testing.T) {
	t.Parallel()
	const backupAnswer = `"answers":{"q":{"type":"noul","noul":0.5}}`
	for _, tc := range []struct {
		name, question, openAIBody string
		openAIStatus, openAICalls  int
	}{
		{"unsupported question", `{"type":"box","instructions":"x"}`, "", 0, 0},
		{"region block", `{"type":"noul"}`, `{"error":{"message":"region"}}`, 403, 1},
		{"revoked key", `{"type":"noul"}`, `{"error":{"message":"key"}}`, 401, 1},
		{"unreadable success", `{"type":"noul"}`, `{"answers":"?"}`, 200, 1},
		{"unanswered question", `{"type":"noul"}`, `{"answers":[]}`, 200, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newTestHandler(t, openAIDecisionsConfig)
			calls := 0
			h.do = func(req hostHTTPRequest) (hostHTTPResponse, error) {
				if strings.HasPrefix(req.URL, "https://openai.invalid/") {
					calls++
					return hostHTTPResponse{StatusCode: tc.openAIStatus, Body: []byte(tc.openAIBody)}, nil
				}
				return hostHTTPResponse{StatusCode: http.StatusOK, Body: []byte("{" + backupAnswer + "}")}, nil
			}
			resp := h.post(routeDecisions, `{"model":"gpt-6-luna-decisions","state":"s","questions":{"q":`+tc.question+`}}`, nil)
			if resp.StatusCode != http.StatusOK || !strings.Contains(string(resp.Body), backupAnswer) || calls != tc.openAICalls {
				t.Fatalf("response = %d %s, OpenAI calls = %d", resp.StatusCode, resp.Body, calls)
			}
		})
	}
}

func TestOpenAIDecisionsReportsUnsupportedQuestionWithoutBackup(t *testing.T) {
	t.Parallel()
	h := newTestHandler(t, openAIDecisionsConfig)
	h.do = func(hostHTTPRequest) (hostHTTPResponse, error) {
		t.Error("unsupported request was sent upstream")
		return hostHTTPResponse{}, nil
	}
	resp := h.post(routeDecisions, `{"model":"gpt-6-luna","state":"s","questions":{"q":{"type":"box"}}}`, nil)
	if resp.StatusCode != http.StatusBadRequest || errorCode(t, resp) != "unsupported_request" || !strings.Contains(string(resp.Body), "box") {
		t.Fatalf("response = %d %s", resp.StatusCode, resp.Body)
	}
}
