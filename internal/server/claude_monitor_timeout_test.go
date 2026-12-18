package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wjsoj/cc-core/auth"
	"github.com/wjsoj/cc-core/mimicry"
	"github.com/wjsoj/cc-core/requestlog"
)

// Use the real 20s policy in parallel subtests instead of adding a production
// configuration knob or a mutable test-only global to the timeout path.
func TestClaudeSonnetMonitorAttemptTimeoutFailsOver(t *testing.T) {
	for _, mode := range []string{"before-headers", "oversized-partial-json", "unexpected-sse-header", "all-timeout"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			body := monitorRelayFixture()
			var calls atomic.Int32
			firstCanceled := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				received, _ := io.ReadAll(r.Body)
				if string(received) != body {
					t.Error("attempt timeout changed model, classifier prompt or budget")
				}
				if r.Header.Get("X-Api-Key") == "synthetic-a" {
					if mode != "before-headers" && mode != "all-timeout" {
						contentType := "application/json"
						if mode == "unexpected-sse-header" {
							contentType = "text/event-stream"
						}
						w.Header().Set("Content-Type", contentType)
						_, _ = io.WriteString(w, `{"type":"message","content":[{"type":"text","text":"`+strings.Repeat("x", 70*1024))
						w.(http.Flusher).Flush()
					}
					<-r.Context().Done()
					close(firstCanceled)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, validMonitorResponse)
			}))
			defer upstream.Close()
			s, keys := monitorRelayServer(t, upstream.URL)
			if mode == "all-timeout" {
				keys = keys[:1]
				s.pool = auth.NewPool(nil, keys, time.Minute, false, "")
			}
			s.apiKeyRecovery = map[*auth.Auth]bool{keys[0]: true}
			dir := t.TempDir()
			logger, err := requestlog.Open(dir, 0)
			if err != nil {
				t.Fatal(err)
			}
			s.reqLog = logger
			start := time.Now()
			got := callSafeguardRelay(s, body, "")
			elapsed := time.Since(start)
			logger.Close()
			if mode == "all-timeout" {
				if got.Code != 503 || calls.Load() != 1 || got.Result().Header.Get("X-Should-Retry") != "false" {
					t.Fatalf("bad exhausted timeout: status %d calls %d headers %v", got.Code, calls.Load(), got.Result().Header)
				}
			} else if got.Code != 200 || got.Body.String() != validMonitorResponse || calls.Load() != 2 {
				t.Fatalf("attempt timeout did not recover: status%d calls%d", got.Code, calls.Load())
			}
			if elapsed < mimicry.ClaudeSecurityMonitorProbeAttemptTimeout-time.Second || elapsed > mimicry.ClaudeSecurityMonitorProbeAttemptTimeout+5*time.Second {
				t.Fatalf("wrong per-attempt deadline: %v", elapsed)
			}
			select {
			case <-firstCanceled:
			case <-time.After(time.Second):
				t.Fatal("timed out upstream connection remained open")
			}
			s.apiKeyHealthMu.Lock()
			leased := s.apiKeyProbes[keys[0]]
			s.apiKeyHealthMu.Unlock()
			if leased {
				t.Fatal("timed out attempt leaked recovery lease")
			}
			release, _ := s.beginAPIKeyAttempt(keys[0])
			if release == nil {
				t.Fatal("recovery probe cannot be reacquired")
			}
			release()
			for _, key := range keys {
				if key.IsQuarantined(time.Now()) || key.Snapshot().ConsecutiveFailures != 0 {
					t.Fatal("attempt timeout harmed whole channel")
				}
			}
			charged := s.usage.SnapshotClients()["synthetic-client"].Total.Tokens
			if mode == "all-timeout" {
				if charged.Requests != 0 {
					t.Fatalf("failed attempt billed: %+v", charged)
				}
			} else if charged.Requests != 1 || charged.OutputTokens != 4 {
				t.Fatalf("timed out attempt billed: %+v", charged)
			}
			files, _ := filepath.Glob(filepath.Join(dir, "requests-*.jsonl"))
			found := 0
			for _, file := range files {
				data, _ := os.ReadFile(file)
				for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
					var record requestlog.Record
					if json.Unmarshal([]byte(line), &record) != nil || !record.AttemptOnly {
						continue
					}
					found++
					if record.Error != mimicry.ClaudeSecurityMonitorAttemptTimeoutCode || record.BilledUSD != 0 || record.AuthID != "monitor-a" {
						t.Fatalf("bad timeout audit: %+v", record)
					}
					if strings.Contains(line, "synthetic-private-prompt") {
						t.Fatal("classifier prompt leaked")
					}
				}
			}
			if found != 1 {
				t.Fatalf("timeout attempts recorded=%d", found)
			}
		})
	}
}

func TestClaudeMonitorNoRetryFinalCommit(t *testing.T) {
	for _, status := range []int{200, 400, 408, 409, 429, 500, 502, 503, 504} {
		for _, method := range []string{"data", "json", "abort", "now", "string", "flush", "pending-error-then-ok"} {
			t.Run(fmt.Sprintf("%d/%s", status, method), func(t *testing.T) {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Writer = &claudeMonitorNoRetryWriter{ResponseWriter: c.Writer}
				c.Header("Retry-After", "600")
				c.Header("Retry-After-Ms", "600000")
				expected := status
				switch method {
				case "data":
					c.Data(status, "application/json", []byte(`{}`))
				case "json":
					c.JSON(status, gin.H{"ok": false})
				case "abort":
					c.AbortWithStatus(status)
				case "now":
					c.Status(status)
					c.Writer.WriteHeaderNow()
				case "string":
					c.Status(status)
					_, _ = c.Writer.WriteString("x")
				case "flush":
					c.Status(status)
					c.Writer.Flush()
				case "pending-error-then-ok":
					c.Status(status)
					c.Status(200)
					c.Writer.WriteHeaderNow()
					expected = 200
				}
				h := rec.Result().Header
				retryable := expected >= 500 || expected == 408 || expected == 409 || expected == 429
				if rec.Code != expected {
					t.Fatalf("status %d want %d", rec.Code, expected)
				}
				if retryable {
					if h.Get("X-Should-Retry") != "false" || h.Get("Retry-After") != "" || h.Get("Retry-After-Ms") != "" {
						t.Fatalf("unsafe retry headers: %v", h)
					}
				} else if h.Get("X-Should-Retry") != "" || h.Get("Retry-After") != "600" {
					t.Fatalf("unrelated status changed: %v", h)
				}
			})
		}
	}
}

func TestClaudeMonitorUpstreamRetryHeaders(t *testing.T) {
	for _, status := range []int{429, 502} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "600")
				w.Header().Set("Retry-After-Ms", "600000")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"type":"error","error":{"type":"api_error","message":"synthetic failure"}}`)
			}))
			defer upstream.Close()
			s, _ := monitorRelayServer(t, upstream.URL)
			got := callSafeguardRelay(s, monitorRelayFixture(), "")
			h := got.Result().Header
			expected := status
			if status == 502 {
				expected = 503
			} // Preserve the gateway public error taxonomy.
			if got.Code != expected || h.Get("X-Should-Retry") != "false" || h.Get("Retry-After") != "" || h.Get("Retry-After-Ms") != "" {
				t.Fatalf("status %d headers %v", got.Code, h)
			}
		})
	}
}

func TestClaudeMonitorEmptyPoolHeaderScope(t *testing.T) {
	for _, kind := range []string{"probe", "opus", "ordinary"} {
		t.Run(kind, func(t *testing.T) {
			body := monitorRelayFixture()
			switch kind {
			case "opus":
				body = strings.ReplaceAll(body, "claude-sonnet-5", "claude-opus-5-5")
			case "ordinary":
				body = `{"model":"claude-sonnet-5","max_tokens":64,"messages":[{"role":"user","content":"synthetic"}]}`
			}
			s := newSafeguardRelayServer(t, "http://127.0.0.1:1", 0)
			got := callSafeguardRelay(s, body, "")
			expected := ""
			if kind == "probe" {
				expected = "false"
			}
			if got.Code != 503 || got.Result().Header.Get("X-Should-Retry") != expected {
				t.Fatalf("status %d headers %v", got.Code, got.Result().Header)
			}
		})
	}
}
