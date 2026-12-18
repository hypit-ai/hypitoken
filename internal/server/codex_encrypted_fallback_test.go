package server

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestEncryptedDropFallback(t *testing.T) {
	for _, mode := range []string{"http", "sse", "nested-sse", "committed", "unrelated"} {
		t.Run(mode, func(t *testing.T) {
			hits := 0
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits++
				b, _ := io.ReadAll(r.Body)
				if bytes.Contains(b, []byte("gAAAA_corrupt")) {
					failure := `{"type":"error","error":{"code":"invalid_encrypted_content","message":"encrypted context failed"}}`
					if mode == "unrelated" {
						failure = `{"error":{"code":"invalid_request"}}`
					}
					if mode == "http" || mode == "unrelated" {
						w.WriteHeader(400)
						io.WriteString(w, failure)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					if mode == "committed" {
						io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"started\"}\n\n")
					}
					if mode == "nested-sse" {
						failure = `{"type":"response.failed","response":{"error":{"code":"invalid_encrypted_content"}}}`
					}
					io.WriteString(w, "data: "+failure+"\n\n")
					return
				}
				for _, keep := range []string{"KEEP_TASK", "KEEP_HEADER", "call_1", "KEEP_RESULT"} {
					if !bytes.Contains(b, []byte(keep)) {
						t.Error("lost ordinary context: " + keep)
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"RESUMED\"}]}],\"usage\":{\"input_tokens\":10,\"output_tokens\":2}}}\n\n")
			}))
			defer up.Close()
			body := []byte(`{"model":"gpt-6.1-sol","stream":true,"input":[{"type":"agent_message","id":"amsg_old","content":[{"type":"input_text","text":"KEEP_HEADER"},{"type":"encrypted_content","encrypted_content":"gAAAA_corrupt"}]},{"type":"function_call","call_id":"call_1","name":"shell","arguments":"{}"},{"type":"function_call_output","call_id":"call_1","output":"KEEP_RESULT"},{"role":"user","content":"KEEP_TASK"}]}`)
			s := codexAPIKeyTestServer(up.URL)
			a := codexAPIKeyCred("fixture")
			a.BaseURL = up.URL
			c, w := newCodexContext(t, "/v1/responses", body)
			s.doForwardCodex(c, a, "/v1/responses", body, true, "gpt-6.1-sol", "tenant", "test", "slot", time.Now(), 1)
			if mode == "committed" || mode == "unrelated" {
				if hits != 1 {
					t.Fatal("replayed committed or unrelated error")
				}
				return
			}
			if hits != 2 || w.Code != 200 || !strings.Contains(w.Body.String(), "RESUMED") || strings.Contains(w.Body.String(), "encrypted context failed") {
				t.Fatalf("recovery failed hits=%d status=%d", hits, w.Code)
			}
		})
	}
}

func TestEncryptedDropOnlyKnownOpaqueParts(t *testing.T) {
	body := []byte(`{"input":[{"type":"compaction","encrypted_content":"gAAAA_bad"},{"type":"reasoning","encrypted_content":"gAAAA_bad","summary":[{"type":"summary_text","text":"keep summary"}]},{"role":"user","content":"keep task"},{"type":"function_call","name":"test","call_id":"x","arguments":"{\"encrypted_content\":\"keep literal\"}"}]}`)
	out, ok := dropRejectedCodexCiphertext(body)
	if !ok || bytes.Contains(out, []byte("gAAAA_bad")) {
		t.Fatal("not removed")
	}
	for _, v := range []string{"keep summary", "keep task", "keep literal"} {
		if !bytes.Contains(out, []byte(v)) {
			t.Fatal("lost ordinary data")
		}
	}
	if _, ok = dropRejectedCodexCiphertext(out); ok {
		t.Fatal("not bounded")
	}
}
