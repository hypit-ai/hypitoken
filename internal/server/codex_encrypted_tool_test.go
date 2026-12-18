package server

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/wjsoj/cc-core/requestlog"
	"github.com/wjsoj/cc-core/usage"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const encryptedToolFixture = `{"model":"gpt-6-astra","stream":true,"instructions":"KEEP_INSTRUCTIONS","input":[{"role":"user","content":"KEEP_TASK"},{"type":"function_call","name":"read","call_id":"call_original","arguments":"{\"n\":9007199254740993}"},{"type":"function_call_output","call_id":"call_original","output":[{"type":"input_text","text":"KEEP_RESULT"},{"type":"encrypted_content","encrypted_content":"gAAAA_opaque"},{"type":"input_image","image_url":"data:image/png;base64,AAAA","detail":"high"}]}]}`
const encryptedToolError = `{"type":"error","error":{"code":"invalid_encrypted_content","message":"Encrypted function output content could not be decrypted or decoded."}}`
const encryptedToolCompleted = `{"type":"response.completed","response":{"id":"resp_recovered","status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":2}}}`

func TestEncryptedToolRecoveryEndToEnd(t *testing.T) {
	for _, mode := range []string{"http", "sse", "nested", "keepalive", "committed", "unrelated", "healthy", "persistent"} {
		t.Run(mode, func(t *testing.T) {
			var hits atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hit := hits.Add(1)
				b, _ := io.ReadAll(r.Body)
				if hit == 1 && !bytes.Contains(b, []byte("gAAAA_opaque")) {
					t.Error("initial ciphertext changed")
				}
				if hit > 1 {
					for _, keep := range []string{"KEEP_INSTRUCTIONS", "KEEP_TASK", "KEEP_RESULT", "call_original", "9007199254740993", "data:image/png;base64,AAAA", "high", "Previous tool result unavailable"} {
						if !bytes.Contains(b, []byte(keep)) {
							t.Errorf("lost %s", keep)
						}
					}
					if bytes.Contains(b, []byte("gAAAA_opaque")) {
						t.Error("replayed rejected ciphertext")
					}
				}
				if (hit == 1 && mode != "healthy") || mode == "persistent" {
					failure := encryptedToolError
					if mode == "unrelated" {
						failure = `{"type":"error","error":{"code":"invalid_request","message":"other validation"}}`
					}
					if mode == "nested" {
						failure = `{"type":"response.failed","response":{"status":"failed","error":{"code":"invalid_encrypted_content","message":"Encrypted function output content could not be decrypted or decoded."}}}`
					}
					if mode == "http" {
						w.WriteHeader(400)
						io.WriteString(w, failure)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					if mode == "keepalive" {
						w.WriteHeader(200)
						w.(http.Flusher).Flush()
						time.Sleep(2300 * time.Millisecond)
					}
					if mode == "committed" {
						io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"STARTED\"}\n\n")
					}
					io.WriteString(w, "data: "+failure+"\n\n")
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data: "+encryptedToolCompleted+"\n\n")
			}))
			defer up.Close()
			s := codexAPIKeyTestServer(up.URL)
			a := codexAPIKeyCred("relay")
			a.BaseURL = up.URL
			body := []byte(encryptedToolFixture)
			c, w := newCodexContext(t, "/v1/responses", body)
			s.doForwardCodex(c, a, "/v1/responses", body, true, "gpt-6-astra", "tenant", "client", "slot", time.Now(), 1)
			want := int32(2)
			if mode == "committed" || mode == "unrelated" || mode == "healthy" {
				want = 1
			}
			if hits.Load() != want {
				t.Fatalf("hits=%d want=%d", hits.Load(), want)
			}
			failed := mode == "committed" || mode == "unrelated" || mode == "persistent"
			if strings.Contains(w.Body.String(), "resp_recovered") == failed {
				t.Fatalf("wrong completion state %s", w.Body.String())
			}
			if mode == "keepalive" && !strings.Contains(w.Body.String(), ":") {
				t.Fatal("keepalive not exercised")
			}
		})
	}
}
func TestEncryptedToolRepairPreservesAndGuards(t *testing.T) {
	b := []byte(encryptedToolFixture)
	if _, n := repairRejectedCodexToolCiphertext(b, false); n != 0 {
		t.Fatal("opaque treated as plaintext")
	}
	for _, typ := range []string{"function_call_output", "custom_tool_call_output"} {
		out, n := repairRejectedCodexToolCiphertext(bytes.ReplaceAll(b, []byte("function_call_output"), []byte(typ)), true)
		if n != 1 {
			t.Fatal("not repaired")
		}
		if _, n = repairRejectedCodexToolCiphertext(out, true); n != 0 {
			t.Fatal("not idempotent")
		}
	}
	for _, input := range []string{
		`{"previous_response_id":"r","input":[{"type":"function_call_output","output":[{"type":"encrypted_content","encrypted_content":"x"}]}]}`,
		`{"input":[{"type":"function_call_output","output":[{"type":"encrypted_content","encrypted_content":"x","future":"KEEP"}]}]}`,
		`{"input":[{"type":"function_call_output","output":[{"type":"encrypted_content","encrypted_content":"x","encrypted_content":"y"}]}]}`,
		`{"input":[{"type":"function_call_output","output":"{\"type\":\"encrypted_content\",\"encrypted_content\":\"KEEP\"}"}]}`,
	} {
		out, n := repairRejectedCodexToolCiphertext([]byte(input), true)
		if n != 0 || string(out) != input {
			t.Fatal("unsafe conversion")
		}
	}
	plain := bytes.ReplaceAll(b, []byte("gAAAA_opaque"), []byte("This is the original result: keep it."))
	out, n := repairRejectedCodexToolCiphertext(plain, false)
	if n != 1 || !bytes.Contains(out, []byte("This is the original result: keep it.")) || bytes.Contains(out, []byte("Previous tool result unavailable")) {
		t.Fatal("plaintext lost")
	}
	c, _ := newCodexContext(t, "/v1/responses", b)
	ctx, cancel := context.WithCancel(c.Request.Context())
	cancel()
	c.Request = c.Request.WithContext(ctx)
	if _, ok := nextCodexEncryptedRecoveryAtBoundary(c, b, true); ok {
		t.Fatal("canceled request retried")
	}
}
func TestNativeCodexSSEFailureIsRecorded(t *testing.T) {
	for _, frame := range []string{encryptedToolError, `{"type":"response.failed","response":{"error":{"code":"invalid_encrypted_content","message":"PRIVATE_TEXT"}}}`} {
		c, w := newCodexContext(t, "/v1/responses", nil)
		resp := &http.Response{Body: io.NopCloser(strings.NewReader("data: " + frame + "\n\n")), Header: make(http.Header)}
		var counts usage.Counts
		result := streamSSECodexBackendWithRecovery(c, resp, &counts, func() {}, func() {}, nil)
		if result.failure == nil || !strings.Contains(result.failure.Error(), "invalid_encrypted_content") || strings.Contains(result.failure.Error(), "PRIVATE_TEXT") {
			t.Fatalf("lost or unsafe failure %+v", result)
		}
		if !strings.Contains(w.Body.String(), "response.failed") {
			t.Fatal("lost client error")
		}
	}
	if codexStreamFailure([]byte(encryptedToolCompleted)) != nil {
		t.Fatal("success became failure")
	}
	e := codexStreamFailure([]byte(`{"type":"error","error":{"code":"secret value with spaces","message":"PRIVATE_TEXT"}}`))
	if e == nil || strings.Contains(e.Error(), "secret") || strings.Contains(e.Error(), "PRIVATE_TEXT") {
		t.Fatal("unsafe error metadata")
	}
}

func TestEncryptedToolMixedRecoveryAndFinalAudit(t *testing.T) {
	for _, failAll := range []bool{false, true} {
		t.Run(map[bool]string{false: "mixed_recovered", true: "persistent_failure"}[failAll], func(t *testing.T) {
			var hits atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				hit := hits.Add(1)
				if hit == 1 {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(200)
					w.(http.Flusher).Flush()
					time.Sleep(2300 * time.Millisecond)
					io.WriteString(w, "data: "+encryptedToolError+"\n\n")
					return
				}
				if hit == 2 || failAll {
					w.WriteHeader(400)
					io.WriteString(w, encryptedToolError)
					return
				}
				if bytes.Contains(b, []byte("gAAAA")) {
					t.Error("ciphertext survived both stages")
				}
				if !bytes.Contains(b, []byte("KEEP_RESULT")) {
					t.Error("plaintext result lost")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data: "+encryptedToolCompleted+"\n\n")
			}))
			defer up.Close()
			s := codexAPIKeyTestServer(up.URL)
			a := codexAPIKeyCred("relay")
			a.BaseURL = up.URL
			dir := t.TempDir()
			writer, err := requestlog.Open(dir, 0)
			if err != nil {
				t.Fatal(err)
			}
			s.reqLog = writer
			defer writer.Close()
			body := bytes.Replace([]byte(encryptedToolFixture), []byte(`"input":[`), []byte(`"input":[{"type":"reasoning","encrypted_content":"gAAAA_reasoning","summary":[]},`), 1)
			c, w := newCodexContext(t, "/v1/responses", body)
			s.doForwardCodex(c, a, "/v1/responses", body, true, "gpt-6-astra", "tenant", "client", "slot", time.Now(), 1)
			writer.Close()
			if hits.Load() != 3 {
				t.Fatalf("want bounded three attempts got %d", hits.Load())
			}
			if strings.Contains(w.Body.String(), "resp_recovered") == failAll {
				t.Fatal("incorrect completion state")
			}
		})
	}
	// A terminal error INSIDE HTTP 200 must be persisted with the real code.
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: "+encryptedToolError+"\n\n")
	}))
	defer up.Close()
	s := codexAPIKeyTestServer(up.URL)
	a := codexAPIKeyCred("relay")
	a.BaseURL = up.URL
	dir := t.TempDir()
	writer, err := requestlog.Open(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	s.reqLog = writer
	body := []byte(`{"model":"gpt-6-astra","stream":true,"input":[{"role":"user","content":"plain task"}]}`)
	c, _ := newCodexContext(t, "/v1/responses", body)
	s.doForwardCodex(c, a, "/v1/responses", body, true, "gpt-6-astra", "tenant", "client", "slot", time.Now(), 1)
	writer.Close()
	files, _ := filepath.Glob(filepath.Join(dir, "requests-*.jsonl"))
	found := false
	for _, f := range files {
		b, _ := os.ReadFile(f)
		for _, line := range bytes.Split(b, []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			var record requestlog.Record
			if err := json.Unmarshal(line, &record); err != nil {
				t.Fatal(err)
			}
			if record.Status == 200 && strings.Contains(record.Error, "invalid_encrypted_content") {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("terminal failure hidden behind missing usage")
	}
}
