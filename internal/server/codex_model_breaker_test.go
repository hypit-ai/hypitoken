package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wjsoj/CPA-Claude/internal/config"
	"github.com/wjsoj/CPA-Claude/internal/upstreambalance"
	"github.com/wjsoj/cc-core/auth"
)

func TestCodexModelCircuitFailoverDoesNotPoisonOtherModels(t *testing.T) {
	for _, status := range []int{401, 403, 429, 502, 503} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var failedHits atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Model string `json:"model"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				if r.Header.Get("Authorization") == "Bearer sk-relay-a" && req.Model == "gpt-5.5" {
					failedHits.Add(1)
					w.WriteHeader(status)
					_, _ = w.Write([]byte(`{"error":{"message":"relay failure"}}`))
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":2}}}\n\n"))
			}))
			defer up.Close()
			a, b := codexAPIKeyCred("a"), codexAPIKeyCred("b")
			s := codexAPIKeyTestServer(up.URL)
			s.pool = auth.NewPool(nil, []*auth.Auth{a, b}, time.Minute, false, "")
			for i := 0; i < 2; i++ {
				body := []byte(`{"model":"gpt-5.5","input":"OK","stream":true}`)
				c, w := newCodexContext(t, "/v1/responses", body)
				s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-5.5", "client", "", "client", "s", body, true, time.Now())
				if w.Code != 200 || !strings.Contains(w.Body.String(), "response.completed") {
					t.Fatalf("failover: %d %s", w.Code, w.Body.String())
				}
			}
			if failedHits.Load() != 1 || !a.IsHealthy() || !s.codexModelBlocked(a, "gpt-5.5") {
				t.Fatal("failed pair was not isolated")
			}
			s.cfg.OpenAIRandomRouting = true
			for _, model := range []string{"gpt-6-astra", "gpt-6.1-sol"} {
				counts := map[string]int{}
				for i := 0; i < 600; i++ {
					x := s.acquireWithAPIKeyRecovery(context.Background(), auth.ProviderOpenAI, "client", "", model, "s", auth.AcquireOptions{AllowAPIKeyFallback: true, APIKeyOnly: true})
					if x == nil {
						t.Fatal("healthy model has no route")
					}
					counts[x.ID]++
				}
				if counts[a.ID] < 180 || counts[b.ID] < 180 {
					t.Fatalf("other model not balanced: %s %v", model, counts)
				}
			}
		})
	}
}

func TestCodexModelCircuitRecoveryLeaseAndStaleOutcomes(t *testing.T) {
	a := codexAPIKeyCred("a")
	s := &Server{cfg: &config.Config{OpenAIRandomRouting: true}, pool: auth.NewPool(nil, []*auth.Auth{a}, time.Minute, false, "")}
	old := time.Now().Add(-time.Minute)
	s.reportCodexModelFault(a, "gpt-6-astra", 503, time.Time{}, old)
	s.reportCodexModelFault(a, "gpt-6.1-sol", 503, time.Time{}, old)
	// Advance the pair's cooldown without sleeping or generating any probes.
	s.apiKeyHealthMu.Lock()
	s.codexBreakers[modelBreakerKey(a, "gpt-6-astra")].until = time.Now().Add(-time.Second)
	s.apiKeyHealthMu.Unlock()
	var admitted atomic.Int32
	var releases []func()
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, _, probe := s.beginAPIKeyModelAttemptState(a, "gpt-6-astra")
			if release != nil {
				if !probe {
					t.Error("missing recovery lease")
				}
				admitted.Add(1)
				mu.Lock()
				releases = append(releases, release)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if admitted.Load() != 1 {
		t.Fatalf("concurrent recovery requests: %d", admitted.Load())
	}
	if release, _, _ := s.beginAPIKeyModelAttemptState(a, "gpt-6-sol"); release == nil {
		t.Fatal("another model blocked by recovery")
	} else {
		release()
	}
	s.recordCodexModelSuccess(a, "gpt-6-astra", time.Now(), true)
	for _, release := range releases {
		release()
		release()
	}
	s.reportCodexModelFault(a, "gpt-6-astra", 503, time.Time{}, old)
	if s.codexModelBlocked(a, "gpt-6-astra") || !s.codexModelBlocked(a, "gpt-6.1-sol") {
		t.Fatal("recovery crossed model boundaries or stale failure reopened it")
	}
	// Operator/balance disables outrank every successful model response.
	a.SetDisabled(true)
	s.recordCodexModelSuccess(a, "gpt-6.1-sol", time.Now(), true)
	if release, _, _ := s.beginAPIKeyModelAttemptState(a, "gpt-6-astra"); release != nil {
		release()
		t.Fatal("disabled channel admitted")
	}
	if !a.Snapshot().Disabled {
		t.Fatal("disable cleared")
	}
}

func TestCodexModelCircuitLateSuccessCannotClearNewFailure(t *testing.T) {
	a := codexAPIKeyCred("a")
	s := &Server{}
	old := time.Now().Add(-time.Minute)
	s.reportCodexModelFault(a, "gpt-6-astra", 429, time.Now().Add(time.Hour), old)
	s.recordCodexModelSuccess(a, "gpt-6-astra", old, false)
	if !s.codexModelBlocked(a, "gpt-6-astra") {
		t.Fatal("late success cleared cooldown")
	}
	if s.codexBreakers[modelBreakerKey(a, "gpt-6-astra")].until.Before(time.Now().Add(59 * time.Minute)) {
		t.Fatal("Retry-After shortened")
	}
}

func TestCodexModelCircuitBalanceExhaustionStillDisablesAllModels(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/usage" {
			_, _ = w.Write([]byte(`{"mode":"balance","unit":"USD","remaining":0}`))
			return
		}
		w.WriteHeader(403)
		_, _ = w.Write([]byte(`{"error":{"code":"insufficient_balance","message":"insufficient account balance"}}`))
	}))
	defer up.Close()
	a := codexAPIKeyCred("a")
	a.BaseURL = up.URL
	s := codexAPIKeyTestServer(up.URL, a)
	m, err := upstreambalance.New(s.pool, filepath.Join(t.TempDir(), "balances.json"))
	if err != nil {
		t.Fatal(err)
	}
	s.balances = m
	body := []byte(`{"model":"gpt-6-astra","input":"OK","stream":true}`)
	c, _ := newCodexContext(t, "/v1/responses", body)
	s.doForwardCodex(c, a, "/v1/responses", body, true, "gpt-6-astra", "client", "client", "s", time.Now(), 1)
	deadline := time.Now().Add(3 * time.Second)
	for !a.Snapshot().Disabled && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !a.Snapshot().Disabled {
		t.Fatal("verified balance exhaustion did not stop routing")
	}
	s.recordCodexModelSuccess(a, "gpt-6.1-sol", time.Now(), true)
	if !a.Snapshot().Disabled {
		t.Fatal("success cleared balance disable")
	}
	states := m.List()
	if len(states) != 1 || !states[0].Locked {
		t.Fatal("balance lock was not persisted")
	}
	if got := s.acquireWithAPIKeyRecovery(context.Background(), auth.ProviderOpenAI, "client", "", "gpt-6.1-sol", "s", auth.AcquireOptions{AllowAPIKeyFallback: true, APIKeyOnly: true}); got != nil {
		t.Fatal("balance-locked channel selected for another model")
	}
}
