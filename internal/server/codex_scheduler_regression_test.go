package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wjsoj/cc-core/auth"
	"github.com/wjsoj/cc-core/usage"
)

func TestCodexTransportPreambleKeepsFailoverOpen(t *testing.T) {
	for _, ending := range []string{"", "data: [DONE]\n\n", "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n"} {
		t.Run(ending, func(t *testing.T) {
			var badHits, goodHits atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if r.Header.Get("Authorization") == "Bearer sk-relay-bad" {
					badHits.Add(1)
					_, _ = io.WriteString(w, ": upstream heartbeat\n\nid: 123\nretry: 1000\n\ndata: {\"type\":\"response.created\"}\n\n"+ending)
					return
				}
				goodHits.Add(1)
				_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n")
			}))
			defer upstream.Close()
			bad, good := codexAPIKeyCred("bad"), codexAPIKeyCred("good")
			s := codexAPIKeyTestServer(upstream.URL)
			s.pool = auth.NewPool(nil, []*auth.Auth{bad, good}, time.Minute, false, "")
			body := []byte(`{"model":"gpt-6.1-sol","input":"OK","stream":true}`)
			c, w := newCodexContext(t, "/v1/responses", body)
			s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-6.1-sol", "client", "", "client", "s", body, true, time.Now())
			if badHits.Load() != 1 || goodHits.Load() != 1 || !strings.Contains(w.Body.String(), "OK") {
				t.Fatalf("bad=%d good=%d body=%q", badHits.Load(), goodHits.Load(), w.Body.String())
			}
			if strings.Contains(w.Body.String(), "upstream heartbeat") || strings.Contains(w.Body.String(), "[DONE]") {
				t.Fatal("failed upstream preamble leaked")
			}
		})
	}
}

func TestCodexRecoveryDoesNotPreemptHealthyTraffic(t *testing.T) {
	good, bad := codexAPIKeyCred("good"), codexAPIKeyCred("recovering")
	s := &Server{pool: auth.NewPool(nil, []*auth.Auth{bad, good}, time.Minute, false, "")}
	for i := 0; i < 3; i++ {
		s.reportCodexAPIKeyFault(bad, 502, time.Time{})
	}
	until, _ := bad.QuarantineSnapshot()
	bad.IsQuarantined(until.Add(time.Second))
	opts := auth.AcquireOptions{AllowAPIKeyFallback: true, APIKeyOnly: true}
	for i := 0; i < 30; i++ {
		if got := s.acquireWithAPIKeyRecovery(context.Background(), auth.ProviderOpenAI, "client", "", "gpt-6-sol", "s", opts); got != good {
			t.Fatal("half-open channel stole healthy traffic")
		}
	}
	opts.ExcludeIDs = []string{good.ID}
	if got := s.acquireWithAPIKeyRecovery(context.Background(), auth.ProviderOpenAI, "client", "", "gpt-6-sol", "s", opts); got != bad {
		t.Fatal("recovery unavailable when healthy choices exhausted")
	}
	good.MarkModelRateLimited(apiKeyModelScope("gpt-6-sol"), time.Now().Add(time.Minute))
	opts.ExcludeIDs = nil
	if got := s.acquireWithAPIKeyRecovery(context.Background(), auth.ProviderOpenAI, "client", "", "gpt-6-sol", "s", opts); got != bad {
		t.Fatal("cooled model was selected ahead of available recovery")
	}
}

func TestCodexUpstreamCommentsDoNotDisarmAttemptTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, contentStarted, finish := apiKeyAttemptContext(context.Background(), apiKeyPreOutputTimeout)
		defer finish()
		reader, writer := io.Pipe()
		defer reader.Close()
		go func() {
			_, _ = io.WriteString(writer, ": upstream heartbeat\n\n")
			<-ctx.Done()
			_ = writer.CloseWithError(context.Cause(ctx))
		}()
		c, w := newCodexContext(t, "/v1/responses", nil)
		var counts usage.Counts
		start := time.Now()
		res := streamSSECodexBackendWithContentStart(c, &http.Response{Body: reader}, &counts, nil, contentStarted)
		if time.Since(start) != apiKeyPreOutputTimeout || res.wroteAny || res.sawTerminal || strings.Contains(w.Body.String(), "upstream heartbeat") {
			t.Fatalf("comment committed stream: result=%+v elapsed=%s", res, time.Since(start))
		}
	})
}

func TestCodexBackgroundProbeRestoresWithoutUserCanary(t *testing.T) {
	a, b := codexAPIKeyCred("a"), codexAPIKeyCred("b")
	s := &Server{pool: auth.NewPool(nil, []*auth.Auth{a, b}, time.Minute, false, "")}
	for i := 0; i < 3; i++ {
		s.reportCodexAPIKeyFault(a, 502, time.Time{})
	}
	started := time.Now()
	s.ObserveCodexAPIKeyProbe(a, "gpt-6-sol", true, started)
	if a.HealthState().State != auth.HealthHealthy || s.apiKeyRecovery[a] {
		t.Fatal("validated background probe did not restore channel")
	}
	if len(s.codexQuality.entries) != 0 {
		t.Fatal("synthetic probe inflated real-traffic score")
	}
	// A failed probe pauses only its model, including on an otherwise good key.
	s.ObserveCodexAPIKeyProbe(a, "gpt-6.1-sol", false, time.Now())
	if !a.IsModelRateLimited(apiKeyModelScope("gpt-6.1-sol"), time.Now()) || a.IsModelRateLimited(apiKeyModelScope("gpt-6-sol"), time.Now()) {
		t.Fatal("probe cooldown scope incorrect")
	}
	// A positive result cannot clear manual disable or a later live failure.
	a.SetDisabled(true)
	s.ObserveCodexAPIKeyProbe(a, "gpt-6-sol", true, time.Now())
	if !a.Snapshot().Disabled {
		t.Fatal("probe overrode manual disable")
	}
	a.SetDisabled(false)
	started = time.Now()
	s.reportCodexAPIKeyFault(a, 502, time.Time{})
	s.ObserveCodexAPIKeyProbe(a, "gpt-6-sol", true, started)
	if a.HealthState().State == auth.HealthHealthy {
		t.Fatal("stale probe erased newer failure")
	}
	started = time.Now()
	seedCodexQuality(&s.codexQuality, b.ID, "gpt-6-sol", 1, 0, time.Now())
	s.ObserveCodexAPIKeyProbe(b, "gpt-6-sol", false, started)
	if b.IsModelRateLimited(apiKeyModelScope("gpt-6-sol"), time.Now()) {
		t.Fatal("stale failure overrode newer real success")
	}
	// Model unavailability and operator pauses must not be shortened by probes.
	until := time.Now().Add(time.Hour)
	b.MarkModelRateLimited(apiKeyModelScope("gpt-6-astra"), until)
	s.ObserveCodexAPIKeyProbe(b, "gpt-6-astra", false, time.Now())
	if !b.IsModelRateLimited(apiKeyModelScope("gpt-6-astra"), time.Now().Add(10*time.Minute)) {
		t.Fatal("longer existing cooldown shortened")
	}
}
