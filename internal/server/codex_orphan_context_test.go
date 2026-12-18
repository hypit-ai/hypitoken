package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wjsoj/cc-core/auth"
	"github.com/wjsoj/cc-core/codexws"
)

const orphanItem = `{"type":"function_call_output","name":"desktop_notification","namespace":"desktop","output":"Original task 中文\nresult","extra":{"n":9007199254740993}}`
const orphanBody = `{"model":"gpt-6.1-sol","input":[{"role":"user","content":"original user task"},` + orphanItem + `]}`

func TestCodexOrphanContextPreservesOriginalItem(t *testing.T) {
	out, n := normalizeCodexOrphanContext([]byte(orphanBody))
	if n != 1 || apiWSMissingCallID(out) {
		t.Fatal("not normalized")
	}
	var req struct {
		Input []struct {
			Role    string
			Content json.RawMessage
		}
	}
	if json.Unmarshal(out, &req) != nil || len(req.Input) != 2 {
		t.Fatal("lost history")
	}
	var parts []struct{ Text string }
	json.Unmarshal(req.Input[1].Content, &parts)
	if req.Input[1].Role != "user" || len(parts) != 1 || !strings.HasSuffix(parts[0].Text, orphanItem) {
		t.Fatal("original item or provenance lost")
	}
	if _, n := normalizeCodexOrphanContext(out); n != 0 {
		t.Fatal("not idempotent")
	}
}

func TestCodexOrphanContextDoesNotGuessLinkage(t *testing.T) {
	for _, body := range []string{
		`{"previous_response_id":"old","input":[` + orphanItem + `]}`,
		`{"conversation":"old","input":[` + orphanItem + `]}`,
		`{"input":[{"type":"item_reference","id":"real"},` + orphanItem + `]}`,
		`{"input":[{"type":"function_call_output","name":"tool","call_id":"real","output":"x"},` + orphanItem + `]}`,
		`{"input":[{"type":"function_call_output","name":"tool","tool_call_id":"real","output":"x"}]}`,
		`{"input":[{"type":"function_call_output","name":"tool","call_id":1,"output":"x"}]}`,
		`{"input":[{"type":"function_call_output","name":"tool","output":null}]}`,
		`{"input":[{"type":"function_call_output","name":"tool","name":"other","output":"x"}]}`,
	} {
		if _, n := normalizeCodexOrphanContext([]byte(body)); n != 0 {
			t.Fatal("guessed incomplete linkage")
		}
	}
}

func TestCodexOrphanContextHTTPFailover(t *testing.T) {
	hits := 0
	var first []byte
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		first, _ = io.ReadAll(r.Body)
		w.WriteHeader(503)
	}))
	defer bad.Close()
	goodHits := 0
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		goodHits++
		body, _ := io.ReadAll(r.Body)
		if string(body) != string(first) {
			t.Error("changed context on failover")
		}
		if !strings.Contains(string(body), "original user task") || !strings.Contains(string(body), "9007199254740993") {
			t.Error("lost task data")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_orphan_ok\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":2}}}\n\n")
	}))
	defer good.Close()
	a, b := codexAPIKeyCred("a"), codexAPIKeyCred("b")
	a.BaseURL = bad.URL
	b.BaseURL = good.URL
	s := codexAPIKeyTestServer("")
	s.pool = auth.NewPool(nil, []*auth.Auth{a, b}, time.Minute, false, "")
	e := apiWSTestEgress(t, &apiWSAdmissionFailure{&egressConn{}})
	e.cfg.APIKeyAuthIDs = []string{"a"}
	s.codexWSEgress = e
	dials := 0
	e.dialFn = func(context.Context, codexws.DialConfig) (codexws.Conn, *http.Response, error) {
		dials++
		return nil, nil, io.EOF
	}
	// Include opaque desktop history and a completed tool pair, the shapes
	// previously rejected before a healthy HTTP-only route could be selected.
	body := []byte(`{"model":"gpt-6.1-sol","input":[{"type":"agent_message","content":[{"type":"input_text","text":"original user task"}]},{"type":"compaction","encrypted_content":"opaque"},{"type":"function_call","call_id":"done","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"done","output":"completed"},` + orphanItem + `]}`)
	c, w := newCodexContext(t, "/v1/responses", body)
	s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-6.1-sol", "tenant", "", "desktop", "slot", body, true, time.Now())
	if dials != 0 || hits != 1 || goodHits != 1 || w.Code != 200 || !strings.Contains(w.Body.String(), "resp_orphan_ok") {
		t.Fatalf("not recovered dials=%d hits=%d good=%d status=%d", dials, hits, goodHits, w.Code)
	}
}

func TestCodexOrphanContextExtendedHistory(t *testing.T) {
	agent := `{"type":"agent_message","author":"/root","content":[{"type":"encrypted_content","encrypted_content":"opaque-kept"},{"type":"input_text","text":"original task"}]}`
	compact := `{"type":"compaction","encrypted_content":"opaque-compaction"}`
	pair := `{"type":"function_call","call_id":"real","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"real","output":"linked value"}`
	for _, prefix := range []string{agent, compact, pair, agent + "," + compact + "," + pair} {
		for _, orphan := range []string{orphanItem, `{"type":"function_call_output","output":"unnamed original result"}`} {
			body := []byte(`{"model":"gpt-6.1-sol","instructions":"unchanged instructions","input":[` + prefix + `,` + orphan + `]}`)
			out, n, reason := normalizeCodexOrphanContextReport(body)
			if n != 1 || apiWSMissingCallID(out) {
				t.Fatalf("not converted: %s", reason)
			}
			var before, after map[string]json.RawMessage
			json.Unmarshal(body, &before)
			json.Unmarshal(out, &after)
			if string(before["instructions"]) != string(after["instructions"]) {
				t.Fatal("instructions changed")
			}
			var a, b []json.RawMessage
			json.Unmarshal(before["input"], &a)
			json.Unmarshal(after["input"], &b)
			if len(a) != len(b) {
				t.Fatal("history lost")
			}
			for i := 0; i < len(a)-1; i++ {
				if string(a[i]) != string(b[i]) {
					t.Fatal("unrelated item changed")
				}
			}
			if _, n := normalizeCodexOrphanContext(out); n != 0 {
				t.Fatal("not idempotent")
			}
		}
	}
}

func TestCodexOrphanContextPendingAndDuplicateCallsStayIntact(t *testing.T) {
	for _, history := range []string{
		`{"type":"function_call","call_id":"a"},{"type":"function_call","call_id":"a"},{"type":"function_call_output","call_id":"a","output":"x"}`,
		`{"type":"function_call","call_id":"a"},{"type":"function_call_output","call_id":"a","output":"x"},{"type":"function_call_output","call_id":"a","output":"x"}`,
		`{"type":"function_call_output","call_id":"a","output":"x"},{"type":"function_call","call_id":"a"}`,
	} {
		body := []byte(`{"input":[` + history + `,` + orphanItem + `]}`)
		out, n, reason := normalizeCodexOrphanContextReport(body)
		if n != 0 || string(out) != string(body) || reason == "converted" {
			t.Fatal("ambiguous history changed")
		}
	}
}

func TestMixedNativeToolTranscriptRetainsBytesAcrossRoutes(t *testing.T) {
	var items []json.RawMessage
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		items = append(items, json.RawMessage(`{"type":"function_call","name":"read","arguments":"{}","call_id":"`+id+`"}`))
		if id < "g" {
			items = append(items, json.RawMessage(`{"type":"function_call_output","call_id":"`+id+`","output":"linked"}`))
		}
	}
	items = append(items, json.RawMessage(`{"type":"desktop_event","value":"keep-history"}`), json.RawMessage(orphanItem))
	body, _ := json.Marshal(map[string]any{"model": "gpt-6.1-sol", "input": items, "stream": true})
	hits := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		raw, _ := io.ReadAll(r.Body)
		var req struct{ Input []json.RawMessage }
		if json.Unmarshal(raw, &req) != nil || len(req.Input) != len(items) {
			t.Error("lost input")
			w.WriteHeader(400)
			return
		}
		for i, item := range req.Input {
			if string(item) != string(items[i]) {
				t.Error("changed original transcript item")
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":2}}}\n\n")
	}))
	defer up.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer other.Close()
	a, b := codexAPIKeyCred("other"), codexAPIKeyCred("apikey-deepspacecode.json")
	a.BaseURL, b.BaseURL = other.URL, up.URL
	s := codexAPIKeyTestServer("")
	s.pool = auth.NewPool(nil, []*auth.Auth{a, b}, time.Minute, false, "")
	c, w := newCodexContext(t, "/v1/responses", body)
	s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-6.1-sol", "tenant", "", "desktop", "slot", body, true, time.Now())
	if hits != 1 || w.Code != 200 || !strings.Contains(w.Body.String(), "response.completed") {
		t.Fatalf("HTTP hits=%d status=%d", hits, w.Code)
	}
}
