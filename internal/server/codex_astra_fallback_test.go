package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wjsoj/cc-core/auth"
)

func TestAstraReconsiderRecoveredStation(t *testing.T) {
	for _, model := range []string{"gpt-6.2-astra", "gpt-6.3-astra"} {
		t.Run(model, func(t *testing.T) {
			a, b := codexAPIKeyCred("deep"), codexAPIKeyCred("station")
			s := codexAPIKeyTestServer("")
			s.cfg.OpenAIModelChannelPriority = map[string][]string{model: {a.ID, b.ID}}
			var deepHits, stationHits atomic.Int32
			deep := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if deepHits.Add(1) == 2 {
					// A parallel recovery turn on station succeeds while deep is in flight.
					s.recordCodexModelSuccess(b, model, time.Now(), true)
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer deep.Close()
			station := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if stationHits.Add(1) == 1 {
					// Allow the primary's next recovery attempt without a real time delay.
					s.apiKeyHealthMu.Lock()
					if br := s.codexBreakers[modelBreakerKey(a, model)]; br != nil {
						br.until = time.Now().Add(-time.Second)
					} else {
						t.Error("primary must be tried first")
					}
					s.apiKeyHealthMu.Unlock()
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"station_recovered\",\"usage\":{\"input_tokens\":4,\"output_tokens\":1}}}\n\n")
			}))
			defer station.Close()
			a.BaseURL, b.BaseURL = deep.URL, station.URL
			s.pool = auth.NewPool(nil, []*auth.Auth{a, b}, time.Minute, false, "")
			body := []byte(fmt.Sprintf(`{"model":%q,"input":"local","stream":true}`, model))
			c, w := newCodexContext(t, "/v1/responses", body)
			ctx, cancel := context.WithTimeout(c.Request.Context(), 2500*time.Millisecond)
			defer cancel()
			c.Request = c.Request.WithContext(ctx)
			s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", model, "client", "", "fixture", "s", body, true, time.Now())
			if deepHits.Load() != 2 || stationHits.Load() != 2 || !strings.Contains(w.Body.String(), "station_recovered") {
				t.Fatalf("deep=%d station=%d status=%d", deepHits.Load(), stationHits.Load(), w.Code)
			}
		})
	}
}

func TestAstraFallbackBudgetEligibility(t *testing.T) {
	a, b := codexAPIKeyCred("deep"), codexAPIKeyCred("station")
	s := codexAPIKeyTestServer("")
	s.pool = auth.NewPool(nil, []*auth.Auth{a, b}, time.Minute, false, "")
	const model = "gpt-6.3-astra"
	s.cfg.OpenAIModelChannelPriority = map[string][]string{model: {a.ID, b.ID}, "gpt-6.2-sol": {a.ID, b.ID}}
	if !s.astraBackupReady(a, model) || s.astraBackupReady(b, model) || s.astraBackupReady(a, "gpt-6.2-sol") {
		t.Fatal("incorrect primary budget scope")
	}
	b.SetDisabled(true)
	if s.astraBackupReady(a, model) {
		t.Fatal("disabled backup")
	}
	b.SetDisabled(false)
	b.SetGroup("private")
	if s.astraBackupReady(a, model) {
		t.Fatal("private backup")
	}
	b.SetGroup("")
	s.reportCodexModelFault(b, model, 429, time.Now().Add(time.Hour), time.Now())
	if s.astraBackupReady(a, model) {
		t.Fatal("ignored Retry-After")
	}
}
