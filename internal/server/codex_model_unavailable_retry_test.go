package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wjsoj/cc-core/auth"
	"github.com/wjsoj/cc-core/requestlog"
)

func TestAPIKeyModelUnavailableStructuredFields(t *testing.T) {
	for _, tc := range []struct {
		body string
		want bool
	}{
		{`{"error":{"type":"model_not_found"}}`, true},
		{`{"error":{"code":null,"type":"model_not_found"}}`, true},
		{`{"error":{"code":"model_not_available"}}`, true},
		{`{"error":{"type":"model_not_supported","code":"invalid_request_error"}}`, true},
		{`{"error":{"code":"model_not_found","type":"invalid_request_error"}}`, true},
		{`{"error":{"type":"invalid_request_error","message":"model_not_found"}}`, false},
		{`{"error":{"type":"not_found"}}`, false},
		{`not json`, false},
	} {
		if got := apiKeyModelUnavailable([]byte(tc.body)); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.body, got, tc.want)
		}
	}
}

// Exercise the entire retry loop, not just the error parser: the same request
// must finish on another channel, and later requests must skip the cooled pair.
func TestCodexTypedModelErrorRetriesAndCoolsOnlyModel(t *testing.T) {
	for _, model := range []string{"gpt-6.1-sol", "gpt-6-astra", "gpt-5.6-sol"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", model, stream), func(t *testing.T) {
				var badHits, goodHits atomic.Int32
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var body struct {
						Model string `json:"model"`
					}
					_ = json.NewDecoder(r.Body).Decode(&body)
					if body.Model != model {
						t.Errorf("model silently changed to %s", body.Model)
					}
					if r.Header.Get("Authorization") == "Bearer sk-relay-limited" {
						badHits.Add(1)
						w.WriteHeader(404)
						_, _ = w.Write([]byte(`{"error":{"type":"model_not_found","message":"Model unavailable"}}`))
						return
					}
					goodHits.Add(1)
					if stream {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = w.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n"))
					} else {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(`{"status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":1}}`))
					}
				}))
				defer upstream.Close()
				limited, good := codexAPIKeyCred("limited"), codexAPIKeyCred("good")
				s := codexAPIKeyTestServer(upstream.URL)
				s.pool = auth.NewPool(nil, []*auth.Auth{limited, good}, time.Minute, false, "")
				body := []byte(fmt.Sprintf(`{"model":%q,"input":"OK","stream":%v}`, model, stream))
				for i := 0; i < 2; i++ {
					c, w := newCodexContext(t, "/v1/responses", body)
					s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", model, "client", "", "client", "s", body, stream, time.Now())
					if w.Code != 200 || !strings.Contains(w.Body.String(), "completed") || strings.Contains(w.Body.String(), "model_not_found") {
						t.Fatalf("response %d: %s", w.Code, w.Body.String())
					}
				}
				if badHits.Load() != 1 || goodHits.Load() != 2 {
					t.Fatalf("attempts bad=%d good=%d", badHits.Load(), goodHits.Load())
				}
				if !limited.IsHealthy() || limited.Snapshot().Disabled {
					t.Fatal("model error disabled entire channel")
				}
				if !limited.IsModelRateLimited(apiKeyModelScope(model), time.Now()) || limited.IsModelRateLimited(apiKeyModelScope("unrelated-model"), time.Now()) {
					t.Fatal("wrong model cooldown scope")
				}
				score, n := s.codexQuality.entries[codexQualityKey{limited.ID, model}].score(time.Now())
				if n != 1 || score >= .95 {
					t.Fatalf("404 did not lower model quality: score=%f n=%d", score, n)
				}
			})
		}
	}
}

func TestCodexTypedModelErrorExhaustionIsBounded(t *testing.T) {
	var hits atomic.Int32
	u := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(404)
		_, _ = w.Write([]byte(`{"error":{"type":"model_not_found"}}`))
	}))
	defer u.Close()
	a, b := codexAPIKeyCred("a"), codexAPIKeyCred("b")
	s := codexAPIKeyTestServer(u.URL)
	s.pool = auth.NewPool(nil, []*auth.Auth{a, b}, time.Minute, false, "")
	body := []byte(`{"model":"gpt-6.1-sol","input":"OK"}`)
	c, w := newCodexContext(t, "/v1/responses", body)
	s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-6.1-sol", "client", "", "client", "s", body, false, time.Now())
	if hits.Load() != 2 || w.Code < 400 {
		t.Fatalf("exhaustion hits=%d status=%d", hits.Load(), w.Code)
	}
}

func TestCodexQualityModelUnavailableIsFailureButPlain404IsNeutral(t *testing.T) {
	q := &codexModelQuality{}
	now := time.Now()
	for _, status := range []int{400, 404} {
		r := requestlog.Record{Provider: auth.ProviderOpenAI, AuthKind: "apikey", AuthID: "a", Model: "gpt-6.1-sol", Status: status, Error: "upstream model unavailable", AttemptOnly: true}
		q.observe(r, now)
		r.Error = "invalid request"
		q.observe(r, now)
	}
	_, n := q.entries[codexQualityKey{"a", "gpt-6.1-sol"}].score(now)
	if n != 2 {
		t.Fatalf("model errors not counted or ordinary 4xx penalized: %d", n)
	}
}
