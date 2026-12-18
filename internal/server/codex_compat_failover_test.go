package server

import (
	"bytes"
	"encoding/json"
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

const relayBadResponse = `{"error":{"message":"服务暂时不可用，请稍后重试。 / Service is temporarily unavailable. Please retry shortly.","type":"bad_response_status_code","param":"","code":"bad_response_status_code"}}`

// Two independent mock upstreams model Zhiyuan and deepspacecode. Verify the
// normalized desktop transcript is reused intact across the credential switch.
func TestCodexDesktopCompatibilityCrossChannelRetry(t *testing.T) {
	for _, mode := range []string{"http503", "wrapped400", "type-only400", "sse-error", "nested-sse", "empty-stream", "started", "parameter-error"} {
		t.Run(mode, func(t *testing.T) {
			var badHits, goodHits atomic.Int32
			var firstBody, secondBody []byte
			bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				badHits.Add(1)
				firstBody, _ = io.ReadAll(r.Body)
				payload := relayBadResponse
				switch mode {
				case "http503":
					w.WriteHeader(503)
					io.WriteString(w, payload)
				case "wrapped400":
					w.WriteHeader(400)
					io.WriteString(w, payload)
				case "type-only400":
					w.WriteHeader(400)
					io.WriteString(w, strings.Replace(payload, `,"code":"bad_response_status_code"`, "", 1))
				case "parameter-error":
					w.WriteHeader(400)
					io.WriteString(w, `{"error":{"code":"bad_response_status_code","message":"invalid input","param":"input"}}`)
				default:
					w.Header().Set("Content-Type", "text/event-stream")
					if mode == "started" {
						io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial answer\"}\n\n")
					}
					if mode == "empty-stream" {
						return
					}
					if mode == "nested-sse" {
						fmt.Fprintf(w, "data: {\"type\":\"response.failed\",\"response\":%s}\n\n", payload)
					} else {
						fmt.Fprintf(w, "data: {\"type\":\"error\",%s\n\n", payload[1:])
					}
				}
			}))
			defer bad.Close()
			good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				goodHits.Add(1)
				secondBody, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"other_channel_completed\",\"status\":\"completed\",\"usage\":{\"input_tokens\":10,\"output_tokens\":2},\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"done\"}]}]}}\n\n")
			}))
			defer good.Close()
			a, b := codexAPIKeyCred("zhiyuan"), codexAPIKeyCred("deepspacecode")
			a.BaseURL = bad.URL
			b.BaseURL = good.URL
			a.SetAllowedModels([]string{"gpt-6.1-terra"})
			b.SetAllowedModels([]string{"gpt-6.1-terra"})
			s := codexAPIKeyTestServer("")
			s.pool = auth.NewPool(nil, []*auth.Auth{a, b}, time.Minute, false, "")
			body := desktopEventBody(true)
			c, w := newCodexContext(t, "/v1/responses", body)
			s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-6.1-terra", "tenant", "", "desktop", "slot", body, true, time.Now())
			if badHits.Load() != 1 {
				t.Fatalf("first attempts=%d", badHits.Load())
			}
			if mode == "started" || mode == "parameter-error" {
				if goodHits.Load() != 0 {
					t.Fatal("replayed committed response or invalid client parameters")
				}
				if mode == "parameter-error" && w.Code != 400 {
					t.Fatal("parameter status changed")
				}
				if mode == "started" && strings.Count(w.Body.String(), "partial answer") != 1 {
					t.Fatal("duplicated committed output")
				}
				return
			}
			if goodHits.Load() != 1 || w.Code != 200 || !strings.Contains(w.Body.String(), "other_channel_completed") {
				t.Fatalf("fallback failed: hits=%d status=%d response=%s", goodHits.Load(), w.Code, w.Body.String())
			}
			if !bytes.Equal(firstBody, secondBody) || !bytes.Equal(secondBody, body) {
				t.Fatal("native request bytes changed during failover")
			}
			var request struct {
				Model string
				Input []json.RawMessage
			}
			json.Unmarshal(secondBody, &request)
			if request.Model != "gpt-6.1-terra" || len(request.Input) != 17 || !strings.Contains(string(secondBody), "original delegated task") || !strings.Contains(string(secondBody), "exact follow-up message") {
				t.Fatal("model or task contents changed")
			}
			if a.Snapshot().Disabled || b.Snapshot().Disabled {
				t.Fatal("transient fault persisted channel disable")
			}
		})
	}
}

func TestRelayBadResponseClassifierIsNarrow(t *testing.T) {
	for _, body := range []string{
		`{"error":{"code":"invalid_request_error","message":"Service is temporarily unavailable. Please retry shortly."}}`,
		`{"error":{"code":"bad_response_status_code","message":"Service is temporarily unavailable. Please retry shortly.","param":"input"}}`,
		`{"error":{"code":"bad_response_status_code","message":"input contains Service is temporarily unavailable. Please retry shortly."}}`,
		`{"error":{"code":"bad_response_status_code","message":"invalid temperature"}}`,
	} {
		if apiKeyRelayUpstreamFault([]byte(body)) {
			t.Fatal("ordinary validation error retried")
		}
	}
	if !apiKeyRelayUpstreamFault([]byte(relayBadResponse)) {
		t.Fatal("known gateway failure not retried")
	}
}
