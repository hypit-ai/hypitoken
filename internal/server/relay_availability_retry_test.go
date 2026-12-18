package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wjsoj/cc-core/auth"
)

const relayUnavailable = `{"error":{"message":"服务暂时不可用，请稍后重试。 / Service is temporarily unavailable. Please retry shortly.","type":"invalid_value","param":"","code":"invalid_value"}}`

func TestRelayAvailabilityFailureRoutesToFallback(t *testing.T) {
	for _, mode := range []string{"http", "sse", "nested-sse", "started", "invalid-request", "exhausted"} {
		t.Run(mode, func(t *testing.T) {
			var badHits, goodHits atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "Bearer sk-relay-bad" {
					badHits.Add(1)
					if mode == "invalid-request" {
						w.WriteHeader(400)
						_, _ = io.WriteString(w, `{"error":{"code":"invalid_value","message":"invalid temperature","param":"temperature"}}`)
						return
					}
					if mode == "http" || mode == "exhausted" {
						w.WriteHeader(400)
						_, _ = io.WriteString(w, relayUnavailable)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					if mode == "started" {
						_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n")
					}
					payload := `{"type":"error",` + relayUnavailable[1:]
					if mode == "nested-sse" {
						payload = `{"type":"response.failed","response":` + relayUnavailable + `}`
					}
					_, _ = io.WriteString(w, "data: "+payload+"\n\n")
					return
				}
				goodHits.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"fallback_ok\",\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n")
			}))
			defer up.Close()
			s := codexAPIKeyTestServer(up.URL)
			s.pool = auth.NewPool(nil, []*auth.Auth{codexAPIKeyCred("bad"), codexAPIKeyCred("good")}, time.Minute, false, "")
			if mode == "exhausted" {
				s.pool = auth.NewPool(nil, []*auth.Auth{codexAPIKeyCred("bad")}, time.Minute, false, "")
			}
			body := []byte(`{"model":"gpt-6.1-sol","input":"hi","stream":true}`)
			c, w := newCodexContext(t, "/v1/responses", body)
			if mode == "exhausted" {
				ctx, cancel := context.WithTimeout(c.Request.Context(), 2500*time.Millisecond)
				defer cancel()
				c.Request = c.Request.WithContext(ctx)
			}
			s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-6.1-sol", "client", "", "client", "s", body, true, time.Now())
			if mode == "invalid-request" || mode == "exhausted" {
				want := 400
				wantHits := int32(1)
				if mode == "exhausted" {
					want = 503
					wantHits = 2 // one delayed retry fits the client's budget
				}
				if badHits.Load() != wantHits || goodHits.Load() != 0 || w.Code != want {
					t.Fatalf("unbounded or incorrect failure: bad=%d good=%d status=%d", badHits.Load(), goodHits.Load(), w.Code)
				}
				return
			}
			if mode == "started" {
				if goodHits.Load() != 0 || strings.Count(w.Body.String(), "partial") != 1 {
					t.Fatal("replayed started answer")
				}
				return
			}
			if badHits.Load() != 1 || goodHits.Load() != 1 || !strings.Contains(w.Body.String(), "fallback_ok") || strings.Contains(w.Body.String(), "invalid_value") {
				t.Fatalf("bad=%d good=%d body=%s", badHits.Load(), goodHits.Load(), w.Body.String())
			}
		})
	}
}

func TestRelayAvailabilityDoesNotRetryParameterErrors(t *testing.T) {
	for _, body := range []string{
		`{"error":{"code":"invalid_value","message":"invalid temperature","param":"temperature"}}`,
		`{"error":{"code":"invalid_value","message":"Service is temporarily unavailable. Please retry shortly.","param":"input"}}`,
		`{"error":{"code":"invalid_request_error","message":"Service is temporarily unavailable. Please retry shortly."}}`,
		`{"error":{"code":"invalid_value","message":"input contains Service is temporarily unavailable. Please retry shortly."}}`,
	} {
		if apiKeyRelayUpstreamFault([]byte(body)) {
			t.Fatalf("client fault retried: %s", body)
		}
	}
}

func TestClaudeRecoveryPrefersHealthyChannel(t *testing.T) {
	good, bad := codexAPIKeyCred("good"), codexAPIKeyCred("bad")
	good.Provider = auth.ProviderAnthropic
	bad.Provider = auth.ProviderAnthropic
	s := &Server{pool: auth.NewPool(nil, []*auth.Auth{bad, good}, time.Minute, false, "")}
	for i := 0; i < 3; i++ {
		s.recordAPIKeyFailure(bad, 502, time.Time{}, "test")
	}
	until, _ := bad.QuarantineSnapshot()
	bad.IsQuarantined(until.Add(time.Second))
	opts := auth.AcquireOptions{AllowAPIKeyFallback: true, APIKeyOnly: true}
	if got := s.acquireWithAPIKeyRecovery(context.Background(), auth.ProviderAnthropic, "client", "", "claude-sonnet-5", "s", opts); got != good {
		t.Fatal("half-open channel preempted healthy Claude")
	}
	opts.ExcludeIDs = []string{good.ID}
	if got := s.acquireWithAPIKeyRecovery(context.Background(), auth.ProviderAnthropic, "client", "", "claude-sonnet-5", "s", opts); got != bad {
		t.Fatal("recovery unavailable as fallback")
	}
}
