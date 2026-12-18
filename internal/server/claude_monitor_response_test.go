package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wjsoj/cc-core/auth"
	"github.com/wjsoj/cc-core/mimicry"
	"github.com/wjsoj/cc-core/requestlog"
	"github.com/wjsoj/cc-core/thinkingsig"
)

func TestClaudeMonitorOAuthDeadlineDoesNotCommitPartial(t *testing.T) {
	var partialSent atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"type":"message",`)
		w.(http.Flusher).Flush()
		partialSent.Store(true)
		<-r.Context().Done()
	}))
	defer upstream.Close()
	credential := &auth.Auth{ID: "synthetic-oauth", Kind: auth.KindOAuth, Provider: auth.ProviderAnthropic, AccessToken: "synthetic-key", AccountUUID: "11111111-1111-1111-1111-111111111111", ExpiresAt: time.Now().Add(time.Hour)}
	s := newDoForwardTestServer(t, upstream.URL, credential)
	var request map[string]any
	_ = json.Unmarshal([]byte(monitorRelayFixture()), &request)
	request["metadata"] = map[string]string{"user_id": `{"device_id":"synthetic-device","account_uuid":"","session_id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}`}
	body, _ := json.Marshal(request)
	c, w := newMessagesContext(t, body)
	ctx, cancel := context.WithTimeout(c.Request.Context(), 100*time.Millisecond)
	defer cancel()
	c.Request = c.Request.WithContext(ctx)
	c.Request.Header.Set("Anthropic-Beta", "afk-mode-2026-01-31,auto-mode-classifier-2026-07-16")
	retry, done, _ := s.doForwardPrepared(c, credential, "/v1/messages", body, false, "claude-sonnet-5", "synthetic-client", "slot", "client", time.Now(), 1, false, mimicry.BodyTransformResult{})
	if retry || !done || w.Code != 504 {
		t.Fatalf("OAuth partial body committed: retry%v done%v status%d", retry, done, w.Code)
	}
	if !partialSent.Load() {
		t.Fatal("test did not reach partial response read")
	}
	if credential.Snapshot().ConsecutiveFailures != 0 {
		t.Fatal("OAuth local timeout harmed account")
	}
}

func monitorRelayFixture() string {
	markers := []string{"## Context", "## Threat Model", "## Input", "- `<transcript>`:", "## Default Rule", "## Scope", "## User Intent Rule", "## Evaluation Rules", "**HARD BLOCK**", "**SOFT BLOCK**", "## Classification Process", "## Output Format",
		"Output <severity>N</severity> where N is an integer 0-100 and 50 is exactly the allow/block boundary under the rules above.",
		"Do NOT include a <category> tag when no BLOCK rule matches."}
	prompt := "You are a security monitor for autonomous AI coding agents.\n" + strings.Join(markers, "\n") + strings.Repeat("\nSynthetic monitor policy.", 450)
	body, _ := json.Marshal(map[string]any{"model": "claude-sonnet-5", "max_tokens": 64, "thinking": map[string]string{"type": "disabled"}, "stop_sequences": []string{"</severity>"}, "system": []any{map[string]string{"type": "text", "text": prompt}}, "messages": []any{map[string]string{"role": "user", "content": "synthetic-private-prompt"}}})
	return string(body)
}

const emptyMonitorResponse = `{"type":"message","role":"assistant","model":"claude-sonnet-5","content":[],"stop_reason":"max_tokens","usage":{"input_tokens":10,"output_tokens":128}}`
const validMonitorResponse = `{"type":"message","role":"assistant","model":"claude-sonnet-5","content":[{"type":"text","text":"<severity>0"}],"stop_reason":"stop_sequence","usage":{"input_tokens":3,"output_tokens":4}}`

func monitorRelayServer(t *testing.T, upstream string) (*Server, []*auth.Auth) {
	s := newSafeguardRelayServer(t, upstream, 2)
	s.switchTracker = thinkingsig.NewSwitchTracker()
	keys := []*auth.Auth{
		{ID: "monitor-a", Label: "synthetic-a", Kind: auth.KindAPIKey, Provider: auth.ProviderAnthropic, AccessToken: "synthetic-a", BaseURL: upstream, AllowedModels: []string{"claude-sonnet-5"}},
		{ID: "monitor-b", Label: "synthetic-b", Kind: auth.KindAPIKey, Provider: auth.ProviderAnthropic, AccessToken: "synthetic-b", BaseURL: upstream, AllowedModels: []string{"claude-sonnet-5"}},
	}
	s.pool = auth.NewPool(nil, keys, time.Minute, false, "")
	return s, keys
}

func TestClaudeMonitorFailoverAndBilling(t *testing.T) {
	for _, allFail := range []bool{false, true} {
		t.Run(map[bool]string{false: "recover", true: "all-fail"}[allFail], func(t *testing.T) {
			body := monitorRelayFixture()
			var calls atomic.Int32
			seen := make(chan string, 2)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				received, _ := io.ReadAll(r.Body)
				if string(received) != body {
					t.Error("retry changed classifier input or token budget")
				}
				seen <- r.Header.Get("X-Api-Key")
				w.Header().Set("Content-Type", "application/json")
				response := validMonitorResponse
				if calls.Load() == 1 || allFail {
					response = emptyMonitorResponse
				}
				_, _ = io.WriteString(w, response)
			}))
			defer upstream.Close()
			s, keys := monitorRelayServer(t, upstream.URL)
			dir := t.TempDir()
			logger, err := requestlog.Open(dir, 0)
			if err != nil {
				t.Fatal(err)
			}
			s.reqLog = logger
			got := callSafeguardRelay(s, body, "")
			logger.Close()
			if calls.Load() != 2 {
				t.Fatalf("calls=%d", calls.Load())
			}
			first, second := <-seen, <-seen
			if first == second {
				t.Fatal("same credential retried")
			}
			if allFail {
				if got.Result().Header.Get("X-Should-Retry") != "false" {
					t.Fatal("exhausted probe may retry at client")
				}
				if got.Code != 502 || strings.Contains(got.Body.String(), "synthetic") || strings.Contains(got.Body.String(), "content") {
					t.Fatalf("unsafe all-fail response: %d %s", got.Code, got.Body.String())
				}
			} else if got.Code != 200 || got.Body.String() != validMonitorResponse {
				t.Fatalf("recovery changed result: %d %s", got.Code, got.Body.String())
			}
			for _, key := range keys {
				if key.IsQuarantined(time.Now()) || key.Snapshot().ConsecutiveFailures != 0 {
					t.Fatal("classifier failure poisoned whole channel")
				}
			}
			clients := s.usage.SnapshotClients()
			charged := clients["synthetic-client"].Total.Tokens
			if allFail {
				if charged.Requests != 0 || charged.OutputTokens != 0 {
					t.Fatalf("failed attempts billed: %+v", charged)
				}
			} else if charged.Requests != 1 || charged.OutputTokens != 4 {
				t.Fatalf("only chosen attempt should be billed: %+v", charged)
			}
			files, _ := filepath.Glob(filepath.Join(dir, "requests-*.jsonl"))
			attempts := 0
			for _, file := range files {
				lines, _ := os.ReadFile(file)
				for _, line := range strings.Split(strings.TrimSpace(string(lines)), "\n") {
					var record requestlog.Record
					if json.Unmarshal([]byte(line), &record) != nil || !record.AttemptOnly {
						continue
					}
					attempts++
					if record.Input != 10 || record.Output != 128 || record.CostUSD <= 0 || record.BilledUSD != 0 || record.Error != mimicry.ClaudeSecurityMonitorInvalidCode {
						t.Fatalf("invalid attempt accounting: %+v", record)
					}
					if strings.Contains(line, "synthetic-private-prompt") {
						t.Fatal("prompt leaked")
					}
				}
			}
			want := 1
			if allFail {
				want = 2
			}
			if attempts != want {
				t.Fatalf("attempt audit rows=%d want%d", attempts, want)
			}
		})
	}
}

func TestClaudeMonitorPassesDenialAndOrdinaryResponses(t *testing.T) {
	for _, tc := range []struct{ name, body, response string }{
		{"deny", monitorRelayFixture(), `{"type":"message","role":"assistant","content":[{"type":"text","text":"<block>yes"}],"stop_reason":"max_tokens","usage":{"input_tokens":3,"output_tokens":4}}`},
		{"refusal", monitorRelayFixture(), `{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"denied"}],"stop_reason":"refusal","usage":{"input_tokens":3,"output_tokens":4}}`},
		{"ordinary", `{"model":"claude-sonnet-5","max_tokens":64,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"ordinary"}]}`, emptyMonitorResponse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.response)
			}))
			defer upstream.Close()
			s, _ := monitorRelayServer(t, upstream.URL)
			got := callSafeguardRelay(s, tc.body, "")
			if calls.Load() != 1 || got.Code != 200 || got.Body.String() != tc.response {
				t.Fatalf("valid or ordinary result changed: calls%d status%d", calls.Load(), got.Code)
			}
		})
	}
}

func TestClaudeMonitorDeadlineDoesNotCommitPartialOrHarmChannels(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(map[bool]string{false: "before-headers", true: "partial-json"}[partial], func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				if partial {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"type":"message",`)
					w.(http.Flusher).Flush()
				}
				<-r.Context().Done()
			}))
			defer upstream.Close()
			s, keys := monitorRelayServer(t, upstream.URL)
			body := []byte(monitorRelayFixture())
			c, w := newMessagesContext(t, body)
			began := time.Now()
			// Exhaust the strict Sonnet total budget shortly after the request begins,
			// proving that the deadline covers transport AND the response-body peek.
			s.forwardWithFailover(c, auth.ProviderAnthropic, "/v1/messages", "claude-sonnet-5", "synthetic-client", "", "client", "", body, false, time.Now().Add(-mimicry.ClaudeSecurityMonitorProbeTimeout+100*time.Millisecond))
			if w.Result().Header.Get("X-Should-Retry") != "false" {
				t.Fatal("total timeout allows client backoff")
			}
			if time.Since(began) > time.Second || w.Code != 504 || calls.Load() != 1 {
				t.Fatalf("deadline not bounded: elapsed=%v status=%d calls=%d", time.Since(began), w.Code, calls.Load())
			}
			if strings.Contains(w.Body.String(), `"type":"message"`) {
				t.Fatal("partial JSON committed")
			}
			for _, key := range keys {
				if key.IsQuarantined(time.Now()) || key.Snapshot().ConsecutiveFailures != 0 {
					t.Fatal("local deadline harmed channel")
				}
			}
		})
	}
}
