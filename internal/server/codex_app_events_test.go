package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wjsoj/cc-core/auth"
	"github.com/wjsoj/cc-core/codexws"
)

func desktopEventBody(history bool) []byte {
	items := []any{map[string]any{"role": "user", "content": "work on the task"}}
	if history {
		for i := 0; i < 7; i++ {
			id := fmt.Sprintf("real_%d", i)
			items = append(items, map[string]any{"type": "function_call", "call_id": id, "name": "shell", "arguments": "{}"}, map[string]any{"type": "function_call_output", "call_id": id, "output": "real result"})
		}
	}
	items = append(items, map[string]any{"type": "function_call_output", "id": "fco_event1", "namespace": "codex_app", "name": "create_thread", "output": "<codex_delegation>original delegated task 中文</codex_delegation>"}, map[string]any{"type": "function_call_output", "id": "fco_event2", "name": "send_message_to_thread", "call_id": nil, "output": "exact follow-up message\nwith a new line"})
	b, _ := json.Marshal(map[string]any{"model": "gpt-6.1-terra", "stream": true, "input": items})
	return b
}
func TestCodexAppEventsPreserveContentWithoutFabricatingCalls(t *testing.T) {
	for _, history := range []bool{false, true} {
		t.Run(fmt.Sprint(history), func(t *testing.T) {
			body := desktopEventBody(history)
			_, old := repairCodexToolResults(body)
			if old.Repaired != 0 {
				t.Fatal("fixture did not reproduce original failure")
			}
			out, n := normalizeCodexAppEvents(body)
			if n != 2 || apiWSMissingCallID(out) {
				t.Fatalf("normalization=%d", n)
			}
			var before, after struct{ Input []json.RawMessage }
			json.Unmarshal(body, &before)
			json.Unmarshal(out, &after)
			if len(before.Input) != len(after.Input) {
				t.Fatal("dropped input entries")
			}
			for i := range before.Input {
				if i < len(before.Input)-2 {
					if string(before.Input[i]) != string(after.Input[i]) {
						t.Fatal("real history changed")
					}
					continue
				}
				original, _ := uniqueRawObject(before.Input[i])
				var message struct {
					Role    string
					Type    string
					Content []struct{ Type, Text string }
				}
				json.Unmarshal(after.Input[i], &message)
				if message.Role != "user" || message.Type != "message" || len(message.Content) != 1 || message.Content[0].Type != "input_text" || !strings.HasSuffix(message.Content[0].Text, rawJSONString(original["output"])) {
					t.Fatal("task message lost or promoted")
				}
			}
			again, n := normalizeCodexAppEvents(out)
			if n != 0 || string(again) != string(out) {
				t.Fatal("not idempotent")
			}
		})
	}
}
func TestCodexAppEventsLeaveRealOrUnknownResultsUntouched(t *testing.T) {
	cases := []string{
		`{"input":[{"type":"function_call_output","output":"unknown result"}]}`,
		`{"input":[{"type":"function_call_output","name":"shell","output":"result"}]}`,
		`{"input":[{"type":"function_call_output","name":"create_thread","namespace":"other","output":"result"}]}`,
		`{"input":[{"type":"function_call_output","name":"create_thread","call_id":"real","output":"result"}]}`,
		`{"input":[{"type":"function_call_output","name":"create_thread","tool_call_id":"real","output":"result"}]}`,
		`{"input":[{"type":"function_call_output","name":"create_thread","call_id":9,"output":"result"}]}`,
		`{"input":[{"type":"function_call_output","name":"create_thread","output":null}]}`,
		`{"input":[{"type":"function_call_output","name":"create_thread","output":{"data":"opaque"}}]}`,
		`{"input":[{"type":"function_call","name":"create_thread","call_id":"real"},{"type":"function_call_output","name":"create_thread","output":"result"}]}`,
		`{"input":[{"type":"function_call","name":"create_thread"},{"type":"function_call_output","name":"create_thread","output":"result"}]}`,
		`{"input":[{"type":"function_call_output","name":"create_thread","name":"shell","output":"result"}]}`,
		`{"previous_response_id":"old","input":[{"type":"function_call_output","name":"create_thread","output":"result"}]}`,
		`{"conversation":"old","input":[{"type":"function_call_output","name":"create_thread","output":"result"}]}`,
		`{"input":[{"type":"item_reference","id":"hidden"},{"type":"function_call_output","name":"create_thread","output":"result"}]}`,
	}
	for _, body := range cases {
		out, n := normalizeCodexAppEvents([]byte(body))
		if n != 0 || string(out) != body {
			t.Fatalf("incorrect normalization %s", body)
		}
	}
}
func TestCodexAppEventsAutomationAndRealPendingCall(t *testing.T) {
	body := []byte(`{"input":[{"type":"function_call","call_id":"real","name":"shell"},{"type":"function_call_output","name":"automation_update","id":"fco_event","output":"automation metadata"},{"type":"function_call_output","output":"shell result"}]}`)
	out, n := normalizeCodexAppEvents(body)
	if n != 1 {
		t.Fatal("automation event not normalized")
	}
	out, report := repairCodexToolResults(out)
	if report.Repaired != 1 || apiWSMissingCallID(out) {
		t.Fatal("real pending result did not recover")
	}
	var r struct {
		Input []struct {
			Type    string
			CallID  string `json:"call_id"`
			Output  string
			Content []struct{ Text string }
		}
	}
	json.Unmarshal(out, &r)
	if r.Input[1].Type != "message" || r.Input[2].Output != "shell result" || r.Input[2].CallID != "real" {
		t.Fatal("app event consumed shell call")
	}
}
func TestCodexNativeAppEventsPassThroughWithoutRepair(t *testing.T) {
	for _, direct := range []bool{false, true} {
		t.Run(fmt.Sprint(direct), func(t *testing.T) {
			hits := 0
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits++
				body, _ := io.ReadAll(r.Body)
				if string(body) != string(desktopEventBody(true)) {
					t.Error("native input modified")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"done\"}]}],\"usage\":{\"input_tokens\":10,\"output_tokens\":2}}}\n\n")
			}))
			defer up.Close()
			a := codexAPIKeyCred("a")
			s := codexAPIKeyTestServer(up.URL, a)
			s.codexToolHistory = &codexToolHistory{}
			e := apiWSTestEgress(t, &apiWSAdmissionFailure{&egressConn{}})
			s.codexWSEgress = e
			e.cfg.APIKeyAuthIDs = []string{"a"}
			e.dialFn = func(context.Context, codexws.DialConfig) (codexws.Conn, *http.Response, error) {
				t.Error("application events forced WebSocket")
				return nil, nil, fmt.Errorf("unexpected WS")
			}
			body := desktopEventBody(true)
			c, w := newCodexContext(t, "/v1/responses", body)
			if direct {
				s.doForwardCodex(c, a, "/v1/responses", body, true, "gpt-6.1-terra", "tenant", "test", "slot", time.Now(), 1)
			} else {
				s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-6.1-terra", "tenant", "", "test", "slot", body, true, time.Now())
			}
			if w.Code != 200 || hits != 1 || !strings.Contains(w.Body.String(), "response.completed") {
				t.Fatalf("status=%d hits=%d", w.Code, hits)
			}
		})
	}
}
