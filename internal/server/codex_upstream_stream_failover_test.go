package server

import (
	"bytes"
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

func TestCodexUpstreamStreamFailureRoutesToStation(t *testing.T) {
	for _, code := range []string{"upstream_http2_stream_error", "upstream_error", "upstream_stream_read_error", "upstream_stream_break", "invalid_request_error"} {
		for _, nested := range []bool{false, true} {
			for _, started := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/nested=%t/started=%t", code, nested, started), func(t *testing.T) {
					var deepHits, stationHits atomic.Int32
					body := []byte(`{"model":"gpt-6-astra","input":"local fixture","stream":true}`)
					deep := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						deepHits.Add(1)
						w.Header().Set("Content-Type", "text/event-stream")
						io.WriteString(w, "data: {\"type\":\"response.created\"}\n\n")
						if started {
							io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial answer\"}\n\n")
						}
						io.WriteString(w, transientErrorEvent(code, nested))
					}))
					defer deep.Close()
					station := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						stationHits.Add(1)
						got, _ := io.ReadAll(r.Body)
						if !bytes.Equal(got, body) {
							t.Error("fallback changed native request bytes")
						}
						w.Header().Set("Content-Type", "text/event-stream")
						io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"station_ok\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":2}}}\n\n")
					}))
					defer station.Close()
					a, b := codexAPIKeyCred("deep"), codexAPIKeyCred("station")
					a.BaseURL, b.BaseURL = deep.URL, station.URL
					s := codexAPIKeyTestServer("")
					s.pool = auth.NewPool(nil, []*auth.Auth{a, b}, time.Minute, false, "")
					s.cfg.OpenAIModelChannelPriority = map[string][]string{"gpt-6-astra": {a.ID, b.ID}}
					c, w := newCodexContext(t, "/v1/responses", body)
					s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-6-astra", "tenant", "", "fixture", "", body, true, time.Now())
					retryable := code != "invalid_request_error"
					if deepHits.Load() != 1 {
						t.Fatalf("deep attempts=%d", deepHits.Load())
					}
					if !started && retryable {
						if stationHits.Load() != 1 || !strings.Contains(w.Body.String(), "station_ok") || strings.Contains(w.Body.String(), code) {
							t.Fatalf("pre-output fallback failed: %s", w.Body.String())
						}
					} else if stationHits.Load() != 0 || !strings.Contains(w.Body.String(), code) {
						t.Fatal("replayed output or hid validation failure")
					}
					if s.codexModelBlocked(a, "gpt-6-astra") != retryable {
						t.Fatal("model breaker did not distinguish upstream fault from validation")
					}
					if s.codexModelBlocked(a, "gpt-6-sol") || a.Snapshot().Disabled {
						t.Fatal("model fault affected other models or persisted disable")
					}
					if started && retryable {
						c2, w2 := newCodexContext(t, "/v1/responses", body)
						s.forwardWithFailover(c2, auth.ProviderOpenAI, "/v1/responses", "gpt-6-astra", "tenant", "", "fixture", "", body, true, time.Now())
						if deepHits.Load() != 1 || stationHits.Load() != 1 || !strings.Contains(w2.Body.String(), "station_ok") {
							t.Fatal("next request did not bypass failing deep model")
						}
					}
				})
			}
		}
	}
}
