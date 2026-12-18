package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wjsoj/cc-core/auth"
)

func TestCodexDemandRetryRecoversSameRequest(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(503)
			_, _ = w.Write([]byte(`{"error":{"message":"temporary relay failure"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"Recovered\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":2}}}\n\n"))
	}))
	defer up.Close()
	s := codexAPIKeyTestServer(up.URL)
	a := codexAPIKeyCred("a")
	s.pool = auth.NewPool(nil, []*auth.Auth{a}, time.Minute, false, "")
	body := []byte(`{"model":"gpt-6.1-sol","input":"test","stream":true}`)
	c, w := newCodexContext(t, "/v1/responses", body)
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	c.Request = c.Request.WithContext(ctx)
	start := time.Now()
	s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-6.1-sol", "client", "", "client", "s", body, true, start)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "response.completed") || hits.Load() != 2 {
		t.Fatalf("same request did not recover: status=%d hits=%d body=%s", w.Code, hits.Load(), w.Body.String())
	}
	if time.Since(start) < time.Second {
		t.Fatal("retry ignored backoff")
	}
}

func TestCodexDemandRetryEligibilityAndCancellation(t *testing.T) {
	for _, tc := range []string{"temporary", "disabled", "private", "permission", "other model", "retry after"} {
		t.Run(tc, func(t *testing.T) {
			a := codexAPIKeyCred("a")
			s := codexAPIKeyTestServer("http://127.0.0.1:1")
			s.pool = auth.NewPool(nil, []*auth.Auth{a}, time.Minute, false, "")
			status := 503
			if tc == "permission" {
				status = 403
			}
			reset := time.Time{}
			if tc == "retry after" {
				reset = time.Now().Add(time.Hour)
			}
			s.reportCodexModelFault(a, "gpt-6.1-sol", status, reset, time.Now())
			if tc == "disabled" {
				a.SetDisabled(true)
			}
			if tc == "private" {
				a.Group = "private"
			}
			model := "gpt-6.1-sol"
			if tc == "other model" {
				model = "gpt-6-astra"
			}
			id, wait := s.codexDemandRetry(context.Background(), "client", "", model, "s")
			eligible := tc == "temporary" || tc == "retry after"
			if (id != "") != eligible {
				t.Fatalf("eligibility id=%q", id)
			}
			if tc == "retry after" && wait < 59*time.Minute {
				t.Fatal("ignored Retry-After")
			}
			if tc != "temporary" {
				return
			}
			body := []byte(`{"model":"gpt-6.1-sol","input":"test","stream":true}`)
			c, _ := newCodexContext(t, "/v1/responses", body)
			ctx, cancel := context.WithCancel(c.Request.Context())
			defer cancel()
			timer := time.AfterFunc(40*time.Millisecond, cancel)
			defer timer.Stop()
			c.Request = c.Request.WithContext(ctx)
			start := time.Now()
			s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", model, "client", "", "client", "s", body, true, start)
			if time.Since(start) > time.Second {
				t.Fatal("cancellation did not interrupt backoff")
			}
		})
	}
}

func TestCodexDemandRetryBackoffIsCapped(t *testing.T) {
	a := codexAPIKeyCred("a")
	s := codexAPIKeyTestServer("http://127.0.0.1:1", a)
	s.pool = auth.NewPool(nil, []*auth.Auth{a}, time.Minute, false, "")
	for i := 0; i < 20; i++ {
		started := time.Now()
		s.reportCodexModelFault(a, "gpt-6.1-sol", 503, time.Time{}, started)
		_, wait := s.codexDemandRetry(context.Background(), "client", "", "gpt-6.1-sol", "s")
		expected := time.Second * time.Duration(1<<min(i, 3))
		if wait > expected || wait < expected-100*time.Millisecond {
			t.Fatalf("failure %d backoff=%s expected=%s", i+1, wait, expected)
		}
	}
}
