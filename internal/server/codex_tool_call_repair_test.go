package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wjsoj/cc-core/auth"
)

func TestCodexToolCallRepairUniqueInlineHistory(t *testing.T) {
	body := []byte(`{"model":"gpt-6-sol","stream":true,"metadata":{"integer":9007199254740993},"input":[{"type":"function_call","id":"fc_old","call_id":"call_old","arguments":"{\"x\":1}"},{"type":"function_call_output","call_id":"call_old","output":"old"},{"type":"function_call","id":"fc_new","call_id":"call_original","name":"shell","arguments":"{\"command\":\"test\"}"},{"type":"function_call_output","id":"fco_result","output":{"value":9007199254740993,"text":"<user result>"}}]}`)
	out, r := repairCodexToolResults(body)
	if r.Repaired != 1 || apiWSMissingCallID(out) {
		t.Fatalf("repair report=%+v", r)
	}
	var root map[string]json.RawMessage
	json.Unmarshal(out, &root)
	var items []map[string]json.RawMessage
	json.Unmarshal(root["input"], &items)
	if rawJSONString(items[3]["call_id"]) != "call_original" || rawJSONString(items[3]["id"]) != "fco_result" {
		t.Fatal("not the original tool association")
	}
	if rawJSONString(items[2]["arguments"]) != "{\"command\":\"test\"}" {
		t.Fatal("tool arguments changed")
	}
	if !strings.Contains(string(root["metadata"]), "9007199254740993") || !strings.Contains(string(items[3]["output"]), "9007199254740993") {
		t.Fatal("large integer corrupted")
	}
	if strings.Contains(string(body), `"id":"fco_result","call_id"`) {
		t.Fatal("original body mutated")
	}
	again, r := repairCodexToolResults(out)
	if r.Repaired != 0 || string(again) != string(out) {
		t.Fatal("repair not idempotent")
	}
}
func TestCodexToolCallRepairDoesNotGuess(t *testing.T) {
	cases := map[string]string{
		"conversation_state":   `{"conversation":"conv_existing","input":[{"type":"function_call","call_id":"a"},{"type":"function_call_output","output":"one"}]}`,
		"reference_hides_call": `{"input":[{"type":"function_call","call_id":"a"},{"type":"item_reference","id":"fc_unseen"},{"type":"function_call_output","output":"one"}]}`,

		"no_history":        `{"input":[{"type":"function_call_output","output":"done"}]}`,
		"parallel":          `{"input":[{"type":"function_call","call_id":"a"},{"type":"function_call","call_id":"b"},{"type":"function_call_output","output":"one"},{"type":"function_call_output","output":"two"}]}`,
		"unknown_call":      `{"input":[{"type":"function_call","id":"fc_lost"},{"type":"function_call","call_id":"a"},{"type":"function_call_output","output":"one"}]}`,
		"bad_alias":         `{"input":[{"type":"function_call","call_id":"a"},{"type":"function_call_output","tool_call_id":"wrong","output":"one"}]}`,
		"duplicate_call":    `{"input":[{"type":"function_call","call_id":"a"},{"type":"function_call","call_id":"a"},{"type":"function_call_output","output":"one"}]}`,
		"duplicate_key":     `{"input":[{"type":"function_call","call_id":"a","call_id":"b"},{"type":"function_call_output","output":"one"}]}`,
		"duplicate_input":   `{"input":[],"input":[{"type":"function_call","call_id":"a"},{"type":"function_call_output","output":"one"}]}`,
		"orphan_existing":   `{"input":[{"type":"function_call_output","call_id":"old","output":"old"},{"type":"function_call","call_id":"a"},{"type":"function_call_output","output":"one"}]}`,
		"transactional":     `{"input":[{"type":"function_call","call_id":"a"},{"type":"function_call_output","output":"one"},{"type":"function_call_output","output":"two"}]}`,
		"previous_response": `{"previous_response_id":"resp_old","input":[{"type":"function_call","call_id":"a"},{"type":"function_call_output","output":"one"}]}`,
		"future_call":       `{"input":[{"type":"function_call_output","output":"one"},{"type":"function_call","call_id":"a"}]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			out, r := repairCodexToolResults([]byte(body))
			if r.Repaired != 0 || string(out) != body {
				t.Fatalf("unsafe repair: %+v", r)
			}
		})
	}
}
func TestCodexToolCallRepairExplicitParallelAlias(t *testing.T) {
	body := []byte(`{"input":[{"type":"function_call","call_id":"a"},{"type":"function_call","call_id":"b"},{"type":"function_call_output","tool_call_id":"b","output":"B"},{"type":"function_call_output","output":"A"}]}`)
	out, r := repairCodexToolResults(body)
	if r.Repaired != 2 {
		t.Fatalf("%+v", r)
	}
	var root struct {
		Input []struct {
			CallID string `json:"call_id"`
			Alias  string `json:"tool_call_id"`
		}
	}
	json.Unmarshal(out, &root)
	if root.Input[2].CallID != "b" || root.Input[3].CallID != "a" || root.Input[2].Alias != "" {
		t.Fatal("parallel association corrupted")
	}
}
func TestCodexNativeToolResultPassesThroughWithoutRepair(t *testing.T) {
	for _, direct := range []bool{false, true} {
		t.Run(map[bool]string{true: "direct", false: "routing"}[direct], func(t *testing.T) {
			hits := 0
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits++
				body, _ := io.ReadAll(r.Body)
				if string(body) != `{"model":"gpt-6-sol","stream":true,"input":[{"type":"function_call","call_id":"original","arguments":"{}"},{"type":"function_call_output","output":"actual tool result"}]}` {
					t.Error("native tool result changed")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":2}}}\n\n")
			}))
			defer up.Close()
			a := codexAPIKeyCred("a")
			s := codexAPIKeyTestServer(up.URL)
			s.pool = auth.NewPool(nil, []*auth.Auth{a}, time.Minute, false, "")
			body := []byte(`{"model":"gpt-6-sol","stream":true,"input":[{"type":"function_call","call_id":"original","arguments":"{}"},{"type":"function_call_output","output":"actual tool result"}]}`)
			c, w := newCodexContext(t, "/v1/responses", body)
			if direct {
				s.doForwardCodex(c, a, "/v1/responses", body, true, "gpt-6-sol", "tenant", "test", "slot", time.Now(), 1)
			} else {
				s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-6-sol", "tenant", "", "test", "slot", body, true, time.Now())
			}
			if hits != 1 || w.Code != 200 || !strings.Contains(w.Body.String(), "response.completed") {
				t.Fatalf("HTTP hits=%d status=%d", hits, w.Code)
			}
		})
	}
}
