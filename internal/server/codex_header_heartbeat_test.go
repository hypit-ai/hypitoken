package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wjsoj/cc-core/auth"
)

func TestCodexHeaderHeartbeatStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	w := httptest.NewRecorder()
	stop := codexHeaderHeartbeat(ctx, w, 5*time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	cancel()
	if !stop() {
		t.Fatal("no heartbeat")
	}
	before := w.Body.String()
	time.Sleep(10 * time.Millisecond)
	if !stop() || w.Body.String() != before {
		t.Fatal("heartbeat continued after stop")
	}
	if strings.Trim(before, ":\n") != "" {
		t.Fatal("heartbeat is model output")
	}
}

func TestCodexDelayedHeadersStayAliveAndRecover(t *testing.T) {
	for _, mode := range []string{"sse", "json", "encrypted", "failover"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			var hits atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				n := hits.Add(1)
				if n == 1 {
					time.Sleep(2400 * time.Millisecond)
				}
				if n == 1 && mode == "encrypted" {
					w.WriteHeader(400)
					io.WriteString(w, encryptedToolError)
					return
				}
				if n == 1 && mode == "failover" {
					w.WriteHeader(503)
					io.WriteString(w, `{"error":{"code":"server_error"}}`)
					return
				}
				if n > 1 && mode == "encrypted" && bytes.Contains(b, []byte("gAAAA_opaque")) {
					t.Error("recovery blocked by keepalive")
				}
				if mode == "json" {
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, `{"id":"resp_json","status":"completed","output":[{"type":"function_call","call_id":"call_real","name":"read","arguments":"{\"n\":9007199254740993}"}],"usage":{"input_tokens":10,"output_tokens":2}}`)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data: "+encryptedToolCompleted+"\n\n")
			}))
			defer up.Close()
			s := codexAPIKeyTestServer(up.URL)
			a := codexAPIKeyCred("relay")
			a.BaseURL = up.URL
			router := gin.New()
			router.POST("/v1/responses", func(c *gin.Context) {
				body, _ := io.ReadAll(c.Request.Body)
				retry, _ := s.doForwardCodex(c, a, "/v1/responses", body, true, "gpt-6-astra", "tenant", "client", "session", time.Now(), 1)
				if retry && mode == "failover" {
					s.doForwardCodex(c, a, "/v1/responses", body, true, "gpt-6-astra", "tenant", "client", "session", time.Now(), 2)
				}
			})
			gateway := httptest.NewServer(router)
			defer gateway.Close()
			client := gateway.Client()
			client.Timeout = 8 * time.Second
			began := time.Now()
			resp, err := client.Post(gateway.URL+"/v1/responses", "application/json", strings.NewReader(encryptedToolFixture))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if elapsed := time.Since(began); elapsed >= 2350*time.Millisecond {
				t.Errorf("waited for upstream headers: %s", elapsed)
			}
			result, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(string(result), ":\n\n") || !strings.Contains(string(result), "response.completed") {
				t.Fatalf("bad SSE: %s", result)
			}
			if mode == "json" && (!strings.Contains(string(result), "response.output_item.done") || !strings.Contains(string(result), "9007199254740993")) {
				t.Fatal("JSON tool result lost", string(result))
			}
			want := int32(1)
			if mode == "encrypted" || mode == "failover" {
				want = 2
			}
			if hits.Load() != want {
				t.Fatal("wrong attempts", hits.Load())
			}
		})
	}
}

func TestCodexDemandRetryAfterHeaderHeartbeat(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if hits.Add(1) == 1 {
			time.Sleep(2300 * time.Millisecond)
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(503)
			io.WriteString(w, `{"error":{"code":"server_error"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: "+encryptedToolCompleted+"\n\n")
	}))
	defer up.Close()
	a := codexAPIKeyCred("a")
	a.BaseURL = up.URL
	s := codexAPIKeyTestServer(up.URL)
	s.pool = auth.NewPool(nil, []*auth.Auth{a}, time.Minute, false, "")
	body := []byte(`{"model":"gpt-6-astra","input":"task","stream":true}`)
	c, w := newCodexContext(t, "/v1/responses", body)
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()
	c.Request = c.Request.WithContext(ctx)
	s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-6-astra", "client", "", "client", "s", body, true, time.Now())
	if hits.Load() != 2 || !strings.HasPrefix(w.Body.String(), ":\n\n") || !strings.Contains(w.Body.String(), "response.completed") {
		t.Fatalf("hits=%d body=%s", hits.Load(), w.Body.String())
	}
	markCommitted(c)
	if !codexOutputCommitted(c) {
		t.Fatal("real output permits replay")
	}
}
