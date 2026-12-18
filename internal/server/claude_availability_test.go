package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/wjsoj/cc-core/auth"
)

const uxStreamBody = `{"model":"claude-sonnet-5","stream":true,"max_tokens":32,"messages":[{"role":"user","content":"OK"}]}`

func TestClaudeZstdResponses(t *testing.T) {
	for _, mode := range []string{"json", "sse", "missing-header", "error", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			payload := `{"id":"msg_test","type":"message","role":"assistant","content":[{"type":"text","text":"OK"}],"usage":{"input_tokens":3,"output_tokens":1}}`
			if mode == "sse" {
				payload = safeguardRelayResponse(true, "")
			}
			if mode == "error" {
				payload = `{"error":{"code":"model_not_found","message":"private upstream diagnostics"}}`
			}
			encoder, err := zstd.NewWriter(nil)
			if err != nil {
				t.Fatal(err)
			}
			defer encoder.Close()
			compressed := encoder.EncodeAll([]byte(payload), nil)
			if mode == "invalid" {
				compressed = compressed[:8]
			}
			u := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if mode != "missing-header" {
					w.Header().Set("Content-Encoding", "zstd")
				}
				w.Header().Set("Content-Type", "application/json")
				if mode == "sse" {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(compressed)))
				if mode == "error" {
					w.WriteHeader(503)
				}
				_, _ = w.Write(compressed)
			}))
			defer u.Close()
			s, keys := monitorRelayServer(t, u.URL)
			s.pool = auth.NewPool(nil, keys[:1], time.Minute, false, "")
			body := strings.Replace(uxStreamBody, `"stream":true`, `"stream":false`, 1)
			if mode == "sse" {
				body = uxStreamBody
			}
			w := callSafeguardRelay(s, body, "")
			if mode == "error" || mode == "invalid" {
				if w.Code != 503 || strings.Contains(w.Body.String(), "private upstream") {
					t.Fatalf("bad failure: %d %s", w.Code, w.Body.String())
				}
				if mode == "error" && w.Header().Get("Retry-After") != "60" {
					t.Fatalf("missing retry hint: %v", w.Header())
				}
			} else if w.Code != 200 || w.Body.String() != payload || w.Header().Get("Content-Encoding") != "" || w.Header().Get("Content-Length") != "" {
				t.Fatalf("compressed response was corrupted: %d headers=%v body=%q", w.Code, w.Header(), w.Body.String())
			}
		})
	}
}

func TestClaudeSilentStreamFailsOver(t *testing.T) {
	for _, mode := range []string{"before-headers", "empty-body", "exhausted", "client-cancel", "client-cancel-body"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			u := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				received, _ := io.ReadAll(r.Body)
				if string(received) != uxStreamBody {
					t.Error("failover changed request body")
				}
				if r.Header.Get("X-Api-Key") == "synthetic-a" {
					if mode == "empty-body" || mode == "client-cancel-body" {
						w.Header().Set("Content-Type", "text/event-stream")
						w.(http.Flusher).Flush()
					}
					<-r.Context().Done()
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, safeguardRelayResponse(true, ""))
			}))
			defer u.Close()
			s, keys := monitorRelayServer(t, u.URL)
			if mode == "exhausted" {
				s.pool = auth.NewPool(nil, keys[:1], time.Minute, false, "")
			}
			s.apiKeyRecovery = map[*auth.Auth]bool{keys[0]: true}
			c, w := newMessagesContext(t, []byte(uxStreamBody))
			if strings.HasPrefix(mode, "client-cancel") {
				ctx, cancel := context.WithTimeout(c.Request.Context(), 100*time.Millisecond)
				defer cancel()
				c.Request = c.Request.WithContext(ctx)
			}
			started := time.Now()
			s.forwardWithFailover(c, auth.ProviderAnthropic, "/v1/messages", "claude-sonnet-5", "synthetic-client", "", "client", "session", []byte(uxStreamBody), true, started)
			if strings.HasPrefix(mode, "client-cancel") {
				if calls.Load() != 1 || keys[0].HealthState().ConsecutiveFailures != 0 {
					t.Fatalf("client cancellation retried/penalized: %d %+v", calls.Load(), keys[0].HealthState())
				}
				return
			}
			if elapsed := time.Since(started); elapsed > claudeStreamStartTimeout+5*time.Second {
				t.Fatalf("fallback took too long: %s", elapsed)
			}
			if mode == "exhausted" {
				if w.Code != 503 || w.Header().Get("Retry-After") == "" || calls.Load() != 1 {
					t.Fatalf("bad exhausted request: %d %v calls=%d", w.Code, w.Header(), calls.Load())
				}
			} else if w.Code != 200 || !strings.Contains(w.Body.String(), "message_stop") || calls.Load() != 2 {
				t.Fatalf("no transparent fallback: %d %s calls=%d", w.Code, w.Body.String(), calls.Load())
			}
		})
	}
}

func TestClaudeStartedStreamSurvivesStartTimeout(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	u := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":3}}}\n\n:"+strings.Repeat(" ", 1)+"\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			t.Error("active stream was cut off")
			return
		case <-time.After(claudeStreamStartTimeout + time.Second):
		}
		_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":1}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer u.Close()
	s, _ := monitorRelayServer(t, u.URL)
	w := callSafeguardRelay(s, uxStreamBody, "")
	if w.Code != 200 || calls.Load() != 1 || !strings.Contains(w.Body.String(), "message_stop") {
		t.Fatalf("active stream retried/lost: %d calls=%d", w.Code, calls.Load())
	}
}

func TestClaudeModelCooldownAndRetryHints(t *testing.T) {
	var calls atomic.Int32
	u := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(503)
		_, _ = io.WriteString(w, `{"error":{"code":"model_not_found"}}`)
	}))
	defer u.Close()
	s, keys := monitorRelayServer(t, u.URL)
	s.pool = auth.NewPool(nil, keys[:1], time.Minute, false, "")
	for i := 0; i < 2; i++ {
		w := callSafeguardRelay(s, uxStreamBody, "")
		if w.Code != 503 || w.Header().Get("Retry-After") != "60" || !strings.Contains(w.Body.String(), `"retry_after_seconds":60`) {
			t.Fatalf("missing model backoff: %d %v %s", w.Code, w.Header(), w.Body.String())
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("repeated unsupported model: %d", calls.Load())
	}
	if keys[0].IsModelRateLimited(apiKeyModelScope("claude-sonnet-5"), time.Now().Add(61*time.Second)) || !keys[0].IsHealthy() {
		t.Fatal("model cooldown should expire without disabling channel")
	}
	c, _ := newMessagesContext(t, nil)
	c.Header("Retry-After", "17")
	e := claudeAvailabilityError(c, auth.ProviderAnthropic, APIError{Status: 503}, time.Minute)
	if !strings.Contains(e.Message, "17 seconds") {
		t.Fatal("upstream retry hint lost")
	}
}

type uxTrackedBody struct {
	*bytes.Reader
	closed bool
}

func (r *uxTrackedBody) Close() error { r.closed = true; return nil }
func TestClaudeZstdClosesOriginalBody(t *testing.T) {
	enc, _ := zstd.NewWriter(nil)
	defer enc.Close()
	original := &uxTrackedBody{Reader: bytes.NewReader(enc.EncodeAll([]byte(`{"ok":true}`), nil))}
	resp := &http.Response{Header: http.Header{"Content-Encoding": {"zstd"}}, Body: original}
	decompressClaudeResponse(resp)
	_, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if !original.closed {
		t.Fatal("source body leaked")
	}
}

func TestClaudeReadyRelayBypassesRefreshAndSlowUpload(t *testing.T) {
	var refreshCalls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls.Add(1)
		w.WriteHeader(502)
	}))
	defer proxy.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, safeguardRelayResponse(true, ""))
	}))
	defer up.Close()
	s, keys := monitorRelayServer(t, up.URL)
	oauth := &auth.Auth{ID: "expired", Kind: auth.KindOAuth, Provider: auth.ProviderAnthropic, AccessToken: "test", RefreshToken: "test", ExpiresAt: time.Now().Add(-time.Hour), ProxyURL: proxy.URL}
	s.pool = auth.NewPool([]*auth.Auth{oauth}, keys[:1], time.Minute, false, "")
	c, w := newMessagesContext(t, []byte(uxStreamBody))
	s.forwardWithFailover(c, auth.ProviderAnthropic, "/v1/messages", "claude-sonnet-5", "client", "", "client", "slot", []byte(uxStreamBody), true, time.Now().Add(-3*time.Minute))
	if refreshCalls.Load() != 0 || w.Code != 200 || !strings.Contains(w.Body.String(), "message_stop") {
		t.Fatalf("refresh calls=%d status=%d", refreshCalls.Load(), w.Code)
	}
}
