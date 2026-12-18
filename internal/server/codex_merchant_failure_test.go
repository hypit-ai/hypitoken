package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wjsoj/cc-core/auth"
)

const merchantFailureMessage = "固定商家当前不可用。 原因：该商家上游返回了错误，平台未能进一步细分原因。 解决方案：请稍后重试；持续出现请切换固定商家，或带 request_id 联系客服。 request_id: 202611031127023210228388268d9d6pkM6GMhG"

func merchantFailureBody(message, param string) string {
	b, _ := json.Marshal(map[string]any{"error": map[string]any{"code": "invalid_request", "type": "invalid_request_error", "message": message, "param": param}})
	return string(b)
}

func TestFixedMerchantFailureFailover(t *testing.T) {
	for _, mode := range []string{"http", "sse", "nested-sse", "started", "parameter"} {
		t.Run(mode, func(t *testing.T) {
			var bad, good atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "Bearer sk-relay-bad" {
					bad.Add(1)
					body := merchantFailureBody(merchantFailureMessage, "")
					if mode == "parameter" {
						body = merchantFailureBody("The request is invalid or contains unsupported parameters. Check the model and request fields, then try again.", "")
					}
					if mode == "http" || mode == "parameter" {
						w.WriteHeader(400)
						_, _ = io.WriteString(w, body)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					if mode == "started" {
						_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n")
					}
					payload := `{"type":"error",` + body[1:]
					if mode == "nested-sse" {
						payload = `{"type":"response.failed","response":` + body + `}`
					}
					_, _ = io.WriteString(w, "data: "+payload+"\n\n")
					return
				}
				good.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"fallback_ok\",\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n")
			}))
			defer up.Close()
			s := codexAPIKeyTestServer(up.URL)
			s.pool = auth.NewPool(nil, []*auth.Auth{codexAPIKeyCred("bad"), codexAPIKeyCred("good")}, time.Minute, false, "")
			body := []byte(`{"model":"gpt-6.1-sol","input":"test","stream":true}`)
			c, w := newCodexContext(t, "/v1/responses", body)
			s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-6.1-sol", "client", "", "client", "s", body, true, time.Now())
			if bad.Load() != 1 {
				t.Fatalf("bad attempts=%d", bad.Load())
			}
			if mode == "parameter" || mode == "started" {
				if good.Load() != 0 {
					t.Fatal("replayed a client error or committed response")
				}
				if mode == "parameter" && w.Code != 400 {
					t.Fatalf("parameter status=%d", w.Code)
				}
				if mode == "started" && strings.Count(w.Body.String(), "partial") != 1 {
					t.Fatal("lost or duplicated partial output")
				}
				return
			}
			if good.Load() != 1 || !strings.Contains(w.Body.String(), "fallback_ok") || strings.Contains(w.Body.String(), "固定商家") {
				t.Fatalf("fallback failed: good=%d body=%s", good.Load(), w.Body.String())
			}
		})
	}
}

func TestFixedMerchantFailureClassificationBoundary(t *testing.T) {
	for _, tc := range []struct{ message, param string }{
		{"invalid input: " + merchantFailureMessage, ""},
		{merchantFailureMessage, "input"},
		{merchantFailureMessage + " quoted validation text", ""},
		{"The request is invalid or contains unsupported parameters. Check the model and request fields, then try again.", ""},
	} {
		if apiKeyRelayUpstreamFault([]byte(merchantFailureBody(tc.message, tc.param))) {
			t.Fatal("ordinary parameter error classified as upstream outage")
		}
	}
}
