package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wjsoj/cc-core/auth"
	"github.com/wjsoj/cc-core/codexws"
)

const historyInput = `{"model":"gpt-6-sol","prompt_cache_key":"conversation-1","input":[{"role":"user","content":"task"}]}`
const historyNext = `{"model":"gpt-6-sol","prompt_cache_key":"conversation-1","input":[{"role":"user","content":"task"},{"type":"function_call_output","output":"real tool result"}]}`
const historyResponse = `{"id":"resp_original","status":"completed","output":[{"type":"reasoning","id":"rs_original","encrypted_content":"opaque"},{"type":"function_call","id":"fc_original","call_id":"call_original","name":"shell","arguments":"{\"n\":9007199254740993}"}],"usage":{"input_tokens":10,"output_tokens":2}}`

func seedToolHistory(h *codexToolHistory, response string) {
	ticket := h.begin("tenant", "slot", []byte(historyInput))
	h.remember("tenant", "slot", []byte(historyInput), []byte(response), ticket)
}
func TestCodexToolHistoryRestoresOriginalCallAndReasoning(t *testing.T) {
	h := &codexToolHistory{}
	seedToolHistory(h, historyResponse)
	out, reason := h.repair("tenant", "slot", []byte(historyNext))
	if reason != "restored_original_calls" || apiWSMissingCallID(out) {
		t.Fatalf("%s: %s", reason, out)
	}
	var r struct{ Input []map[string]json.RawMessage }
	json.Unmarshal(out, &r)
	if len(r.Input) != 4 || rawJSONString(r.Input[1]["encrypted_content"]) != "opaque" || rawJSONString(r.Input[2]["call_id"]) != "call_original" || rawJSONString(r.Input[3]["call_id"]) != "call_original" || rawJSONString(r.Input[3]["output"]) != "real tool result" {
		t.Fatalf("wrong original history: %s", out)
	}
	again, _ := h.repair("tenant", "slot", []byte(historyNext))
	if !bytes.Equal(again, out) {
		t.Fatal("retry changed association")
	}
}
func TestCodexToolHistoryBoundaries(t *testing.T) {
	cases := map[string]struct{ token, slot, body string }{
		"tenant": {"other", "slot", historyNext}, "slot": {"tenant", "other", historyNext},
		"session":        {"tenant", "slot", strings.Replace(historyNext, "conversation-1", "conversation-2", 1)},
		"prefix":         {"tenant", "slot", strings.Replace(historyNext, "task", "another task", 1)},
		"no_session":     {"tenant", "slot", strings.Replace(historyNext, `"prompt_cache_key":"conversation-1",`, "", 1)},
		"incremental":    {"tenant", "slot", strings.Replace(historyNext, `"model":`, `"previous_response_id":"resp_original","model":`, 1)},
		"no_prefix":      {"tenant", "slot", strings.Replace(historyNext, `{"role":"user","content":"task"},`, "", 1)},
		"duplicate_root": {"tenant", "slot", strings.Replace(historyNext, `"model":`, `"input":[],"model":`, 1)},
		"new_message":    {"tenant", "slot", strings.Replace(historyNext, `{"type":"function_call_output"`, `{"role":"user","content":"changed"},{"type":"function_call_output"`, 1)},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := &codexToolHistory{}
			seedToolHistory(h, historyResponse)
			out, r := h.repair(tc.token, tc.slot, []byte(tc.body))
			if !bytes.Equal(out, []byte(tc.body)) {
				t.Fatalf("unsafe repair %s", r)
			}
		})
	}
}
func TestCodexToolHistoryParallelNeedsOriginalAliases(t *testing.T) {
	response := `{"status":"completed","output":[{"type":"function_call","call_id":"a","name":"a","arguments":"{}"},{"type":"function_call","call_id":"b","name":"b","arguments":"{}"}]}`
	h := &codexToolHistory{}
	seedToolHistory(h, response)
	body := strings.Replace(historyNext, `{"type":"function_call_output","output":"real tool result"}`, `{"type":"function_call_output","output":"B"},{"type":"function_call_output","output":"A"}`, 1)
	out, r := h.repair("tenant", "slot", []byte(body))
	if string(out) != body || r != "cached_linkage_ambiguous" {
		t.Fatalf("guessed parallel association %s", r)
	}
	body = strings.Replace(body, `"output":"B"`, `"tool_call_id":"b","output":"B"`, 1)
	out, r = h.repair("tenant", "slot", []byte(body))
	if r != "restored_original_calls" || apiWSMissingCallID(out) {
		t.Fatalf("explicit linkage failed %s", r)
	}
}
func TestCodexToolHistoryRegenerationAndExpiry(t *testing.T) {
	h := &codexToolHistory{}
	seedToolHistory(h, historyResponse)
	ticket := h.begin("tenant", "slot", []byte(historyInput)) // even a failed regeneration invalidates it
	h.remember("tenant", "slot", []byte(historyInput), []byte(historyResponse), ticket)
	out, _ := h.repair("tenant", "slot", []byte(historyNext))
	if string(out) != historyNext {
		t.Fatal("used regenerated history")
	}
	h = &codexToolHistory{}
	oldTicket := h.begin("tenant", "slot", []byte(historyInput))
	for k, e := range h.entries {
		e.expires = time.Now().Add(-time.Second)
		h.entries[k] = e
	}
	newTicket := h.begin("tenant", "slot", []byte(historyInput))
	h.remember("tenant", "slot", []byte(historyInput), []byte(historyResponse), oldTicket)
	out, _ = h.repair("tenant", "slot", []byte(historyNext))
	if string(out) != historyNext {
		t.Fatal("late previous generation polluted cache")
	}
	h.remember("tenant", "slot", []byte(historyInput), []byte(historyResponse), newTicket)
	out, r := h.repair("tenant", "slot", []byte(historyNext))
	if r != "restored_original_calls" {
		t.Fatalf("current generation %s", r)
	}
	for k, e := range h.entries {
		e.expires = time.Now().Add(-time.Second)
		h.entries[k] = e
	}
	out, _ = h.repair("tenant", "slot", []byte(historyNext))
	if string(out) != historyNext {
		t.Fatal("expired entry reused")
	}
}
func TestCodexToolHistoryRejectsIncompleteAndOversized(t *testing.T) {
	for _, response := range []string{strings.Replace(historyResponse, "completed", "incomplete", 1), strings.Replace(historyResponse, "completed", "failed", 1), strings.Repeat(" ", toolHistoryMaxOutput) + historyResponse} {
		h := &codexToolHistory{}
		seedToolHistory(h, response)
		out, _ := h.repair("tenant", "slot", []byte(historyNext))
		if string(out) != historyNext {
			t.Fatal("cached invalid response")
		}
	}
}
func TestCodexToolHistoryBoundedConcurrentStore(t *testing.T) {
	h := &codexToolHistory{}
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := strings.Replace(historyInput, "conversation-1", fmt.Sprint(i), 1)
			ticket := h.begin("tenant", "slot", []byte(body))
			h.remember("tenant", "slot", []byte(body), []byte(historyResponse), ticket)
			h.repair("tenant", "slot", []byte(historyNext))
		}(i)
	}
	wg.Wait()
	if len(h.entries) > toolHistoryMaxEntries {
		t.Fatal("unbounded history")
	}
}
func TestCodexNativeHTTPDoesNotInjectCachedHistory(t *testing.T) {
	for _, stream := range []bool{true, false} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			hits := 0
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits++
				body, _ := io.ReadAll(r.Body)
				want := historyInput
				if hits == 2 {
					want = historyNext
				}
				if string(body) != want {
					t.Error("cached history changed native request")
				}
				response := historyResponse
				if hits == 2 {
					response = `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}],"usage":{"input_tokens":10,"output_tokens":2}}`
				}
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":%s}\n\n", response)
				} else {
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, response)
				}
			}))
			defer up.Close()
			a := codexAPIKeyCred("a")
			s := codexAPIKeyTestServer(up.URL, a)
			s.codexToolHistory = &codexToolHistory{}
			for _, body := range []string{historyInput, historyNext} {
				c, w := newCodexContext(t, "/v1/responses", []byte(body))
				s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-6-sol", "tenant", "", "test", "slot", []byte(body), stream, time.Now())
				if w.Code != 200 {
					t.Fatalf("status=%d %s", w.Code, w.Body.String())
				}
			}
			if hits != 2 {
				t.Fatalf("hits=%d", hits)
			}
		})
	}
}
func TestCodexNativeHistoryIgnoresCachedRepair(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":%s}\n\n", historyResponse)
	}))
	defer up.Close()
	a := codexAPIKeyCred("a")
	s := codexAPIKeyTestServer(up.URL, a)
	s.codexToolHistory = &codexToolHistory{}
	seedToolHistory(s.codexToolHistory, historyResponse)
	e := apiWSTestEgress(t, &apiWSAdmissionFailure{&egressConn{}})
	s.codexWSEgress = e
	e.cfg.APIKeyAuthIDs = []string{"a"}
	e.dialFn = func(context.Context, codexws.DialConfig) (codexws.Conn, *http.Response, error) {
		t.Error("repaired request attempted WS")
		return nil, nil, fmt.Errorf("must bypass")
	}
	c, w := newCodexContext(t, "/v1/responses", []byte(historyNext))
	s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-6-sol", "tenant", "", "test", "slot", []byte(historyNext), true, time.Now())
	if w.Code != 200 || c.GetBool("codex_tool_repaired_http") {
		t.Fatalf("not routed to HTTP: %d", w.Code)
	}
}
