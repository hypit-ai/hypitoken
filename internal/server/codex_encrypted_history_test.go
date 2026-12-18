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

const encryptedHistoryFixture = `{"model":"gpt-6.1-sol","input":[{"role":"user","content":"keep the actual task"},{"type":"reasoning","id":"rs_old","encrypted_content":"opaque-other-channel","summary":[{"type":"summary_text","text":"keep public summary"}]},{"type":"function_call","call_id":"call_original","name":"shell","arguments":"{\"n\":9007199254740993}"},{"type":"function_call_output","call_id":"call_original","output":"keep tool result"}]}`

func TestCodexEncryptedHistoryRecovery(t *testing.T) {
	for _, code := range []string{"thinking_signature_invalid", "invalid_encrypted_content", "encrypted_context_invalid", "invalid_request"} {
		t.Run(code, func(t *testing.T) {
			hits := 0
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits++
				body, _ := io.ReadAll(r.Body)
				if hits == 1 {
					if !bytes.Contains(body, []byte("opaque-other-channel")) {
						t.Error("healthy first attempt altered")
					}
					w.WriteHeader(400)
					io.WriteString(w, `{"error":{"code":"`+code+`"}}`)
					return
				}
				if bytes.Contains(body, []byte("encrypted_content")) {
					t.Error("opaque history not removed")
				}
				for _, keep := range []string{"keep the actual task", "keep public summary", "call_original", "9007199254740993", "keep tool result", "gpt-6.1-sol"} {
					if !bytes.Contains(body, []byte(keep)) {
						t.Errorf("lost %s", keep)
					}
				}
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"id":"resp_done","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"recovered"}]}],"usage":{"input_tokens":10,"output_tokens":2}}`)
			}))
			defer up.Close()
			a := codexAPIKeyCred("relay")
			a.BaseURL = up.URL
			s := codexAPIKeyTestServer(up.URL)
			body := []byte(encryptedHistoryFixture)
			c, w := newCodexContext(t, "/v1/responses", body)
			retry, done := s.doForwardCodex(c, a, "/v1/responses", body, false, "gpt-6.1-sol", "tenant", "client", "slot", time.Now(), 1)
			if code == "invalid_request" {
				if hits != 1 || w.Code != 400 {
					t.Fatal("arbitrary invalid request retried")
				}
				return
			}
			if retry || !done || hits != 2 || w.Code != 200 || !strings.Contains(w.Body.String(), "recovered") {
				t.Fatalf("recovery failed hits=%d status=%d retry=%t done=%t", hits, w.Code, retry, done)
			}
		})
	}
}

func TestPortableCodexHistoryGuards(t *testing.T) {
	for _, body := range []string{
		`{"previous_response_id":"resp_old","input":[{"type":"reasoning","encrypted_content":"x"},{"role":"user","content":"hi"}]}`,
		`{"input":[{"type":"compaction","encrypted_content":"x"},{"role":"user","content":"hi"}]}`,
		`{"input":[{"type":"reasoning","encrypted_content":"x"},{"type":"item_reference","id":"x"}]}`,
		`{"input":[{"type":"reasoning","encrypted_content":"x","content":[{"text":"preserve"}]},{"role":"user","content":"hi"}]}`,
		`{"input":[{"type":"reasoning","encrypted_content":"x"}]}`,
	} {
		if _, ok := portableCodexHistory([]byte(body)); ok {
			t.Fatalf("unsafe context conversion %s", body)
		}
	}
	out, ok := portableCodexHistory([]byte(encryptedHistoryFixture))
	if !ok {
		t.Fatal("expected recovery")
	}
	if _, ok := portableCodexHistory(out); ok {
		t.Fatal("repeated conversion")
	}
}

func TestCodexEncryptedHistoryRecoveryBounded(t *testing.T) {
	hits := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(400)
		io.WriteString(w, `{"error":{"code":"thinking_signature_invalid"}}`)
	}))
	defer up.Close()
	s := codexAPIKeyTestServer(up.URL)
	a := codexAPIKeyCred("relay")
	a.BaseURL = up.URL
	body := []byte(encryptedHistoryFixture)
	c, w := newCodexContext(t, "/v1/responses", body)
	s.doForwardCodex(c, a, "/v1/responses", body, false, "gpt-6.1-sol", "tenant", "client", "slot", time.Now(), 1)
	if hits != 2 || w.Code != 400 {
		t.Fatalf("unbounded retry hits=%d status=%d", hits, w.Code)
	}
}

func TestCodexEncryptedHistoryStreamingFailover(t *testing.T) {
	hits := 0
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		body, _ := io.ReadAll(r.Body)
		if hits == 1 {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":{"code":"thinking_signature_invalid"}}`)
			return
		}
		if bytes.Contains(body, []byte("encrypted_content")) {
			t.Error("retry not normalized")
		}
		w.WriteHeader(503)
	}))
	defer bad.Close()
	goodHits := 0
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		goodHits++
		body, _ := io.ReadAll(r.Body)
		if bytes.Contains(body, []byte("encrypted_content")) {
			t.Error("cross-channel retry resurrected encrypted history")
		}
		for _, keep := range []string{"call_original", "keep tool result", "keep the actual task"} {
			if !bytes.Contains(body, []byte(keep)) {
				t.Error("lost conversation")
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_done\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":2}}}\n\n")
	}))
	defer good.Close()
	a, b := codexAPIKeyCred("a"), codexAPIKeyCred("b")
	a.BaseURL = bad.URL
	b.BaseURL = good.URL
	s := codexAPIKeyTestServer("")
	body := []byte(encryptedHistoryFixture)
	c, w := newCodexContext(t, "/v1/responses", body)
	retry, done := s.doForwardCodex(c, a, "/v1/responses", body, true, "gpt-6.1-sol", "tenant", "client", "slot", time.Now(), 1)
	if !retry || done || w.Flushed {
		t.Fatal("failed recovery committed response")
	}
	retry, done = s.doForwardCodex(c, b, "/v1/responses", body, true, "gpt-6.1-sol", "tenant", "client", "slot", time.Now(), 2)
	if retry || !done || hits != 2 || goodHits != 1 || w.Code != 200 || !strings.Contains(w.Body.String(), "resp_done") {
		t.Fatalf("failover failed hits=%d good=%d status=%d", hits, goodHits, w.Code)
	}
}
