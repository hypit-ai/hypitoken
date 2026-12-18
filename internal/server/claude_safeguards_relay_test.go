package server

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wjsoj/CPA-Claude/internal/config"
	"github.com/wjsoj/cc-core/auth"
	"github.com/wjsoj/cc-core/clienttoken"
	"github.com/wjsoj/cc-core/pricing"
	"github.com/wjsoj/cc-core/usage"
)

// Synthetic protocol fixtures, not real classifier evaluations. Request bytes
// deliberately include unusual whitespace, escapes and a future numeric field:
// decoding and re-encoding the body would lose this exact representation.
func safeguardRelayRequest(stream bool) string {
	return fmt.Sprintf(`{ "model":"claude-sonnet-5", "stream":%t,
 "metadata": { "user_id":"synthetic-user", "safety_context":{"tool_id":"toolu_original","unknown":"\u0061"} },
 "messages":[{"role":"assistant","content":[{"type":"tool_use","id":"toolu_original","name":"synthetic_tool","input":{"safe":true}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_original","content":"synthetic result"}]}],
 "safeguards":[ { "type":"dangerous_tool_use", "classifier_context":{"tool_id":"toolu_original","future":{"keep":true}} } ],
 "unknown_future":{"large":9007199254740993,"escaped":"\u0062","nested":[1, 2]} }`, stream)
}

func safeguardRelayResponse(stream bool, status string) string {
	results := ""
	if status != "" {
		results = `,"safeguard_results":[{"type":"dangerous_tool_use","status":` + status + `}]`
	}
	if !stream {
		return `{"id":"msg_synthetic","type":"message","role":"assistant","model":"claude-sonnet-5","content":[{"type":"tool_use","id":"toolu_original","name":"synthetic_tool","input":{"keep":true}}],"stop_reason":"tool_use","usage":{"input_tokens":3,"output_tokens":4},"unknown_future":{"escaped":"\u0061","large":9007199254740993}` + results + `}`
	}
	return "event: message_start\ndata: " + `{"type":"message_start","message":{"id":"msg_synthetic","type":"message","role":"assistant","model":"claude-sonnet-5","content":[],"usage":{"input_tokens":3,"output_tokens":1}}}` + "\n\n" +
		"event: content_block_start\ndata: " + `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_original","name":"synthetic_tool","input":{}}}` + "\n\n" +
		"event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"keep\":true}"}}` + "\n\n" +
		"event: content_block_stop\ndata: " + `{"type":"content_block_stop","index":0}` + "\n\n" +
		"event: message_delta\ndata: " + `{"type":"message_delta","delta":{"stop_reason":"tool_use","unknown_future":{"escaped":"\u0061","large":9007199254740993}` + results + `},"usage":{"output_tokens":4}}` + "\n\n" +
		"event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n"
}

type safeguardRelayCapture struct {
	body string
	beta string
	err  error
}

func newSafeguardRelayServer(t *testing.T, upstream string, credentialCount int) *Server {
	t.Helper()
	keys := make([]*auth.Auth, credentialCount)
	for i := range keys {
		keys[i] = &auth.Auth{ID: fmt.Sprintf("safety-key-%d", i), Kind: auth.KindAPIKey, Provider: auth.ProviderAnthropic, AccessToken: "synthetic-key", BaseURL: upstream, AllowedModels: []string{"claude-sonnet-5"}}
	}
	store := usage.OpenInMemory()
	t.Cleanup(store.Close)
	return &Server{
		cfg:    &config.Config{AnthropicBaseURL: upstream},
		pool:   auth.NewPool(nil, keys, time.Minute, false, ""),
		tokens: clienttoken.OpenInMemory(), usage: store, pricing: pricing.NewCatalog(pricing.Config{}),
	}
}

func callSafeguardRelay(s *Server, body, beta string) *httptest.ResponseRecorder {
	router := gin.New()
	router.POST("/v1/messages", func(c *gin.Context) {
		c.Set("client_token", "synthetic-client")
		s.handleMessages(c)
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if beta != "" {
		req.Header.Set("Anthropic-Beta", beta)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func assertSafeguardRelayCapture(t *testing.T, got safeguardRelayCapture, body, existingBeta string) {
	t.Helper()
	if got.err != nil {
		t.Fatal(got.err)
	}
	if got.body != body {
		t.Fatal("request safeguards, metadata, tool ID or unknown-field bytes changed")
	}
	const safetyBeta = "dangerous-tool-use-2026-09-03"
	if strings.Count(got.beta, safetyBeta) != 1 {
		t.Fatalf("expected exactly one safeguards beta, got %q", got.beta)
	}
	if existingBeta != "" && !strings.Contains(got.beta, existingBeta) {
		t.Fatalf("incoming beta lost: %q", got.beta)
	}
}

func TestClaudeSafeguardsAPIKeyForwardPreservesProtocol(t *testing.T) {
	statuses := []struct{ name, wire string }{
		{"flagged", `{"type":"available","tool_uses":{"toolu_original":{"type":"evaluated","outcome":"flagged","explanation":"synthetic denial"}}}`},
		{"not-flagged", `{"type":"available","tool_uses":{"toolu_original":{"type":"evaluated","outcome":"not_flagged"}}}`},
		{"skipped", `{"type":"available","tool_uses":{"toolu_original":{"type":"skipped"}}}`},
		{"unsupported", `{"type":"unsupported"}`},
		{"unavailable", `{"type":"unavailable","reason":"timeout"}`},
		{"future", `{"type":"future_status","unknown":{"keep":true}}`},
		{"missing", ""},
	}
	for _, stream := range []bool{false, true} {
		for _, status := range statuses {
			for _, beta := range []string{"", "future-beta-2026-10-01"} {
				t.Run(fmt.Sprintf("stream=%v/%s/beta=%s", stream, status.name, beta), func(t *testing.T) {
					body := safeguardRelayRequest(stream)
					response := safeguardRelayResponse(stream, status.wire)
					captures := make(chan safeguardRelayCapture, 1)
					upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						received, err := io.ReadAll(r.Body)
						captures <- safeguardRelayCapture{string(received), r.Header.Get("Anthropic-Beta"), err}
						if stream {
							w.Header().Set("Content-Type", "text/event-stream")
						} else {
							w.Header().Set("Content-Type", "application/json")
						}
						_, _ = io.WriteString(w, response)
					}))
					defer upstream.Close()
					s := newSafeguardRelayServer(t, upstream.URL, 1)
					got := callSafeguardRelay(s, body, beta)
					if got.Code != http.StatusOK {
						t.Fatalf("status=%d, body=%s", got.Code, got.Body.String())
					}
					select {
					case capture := <-captures:
						assertSafeguardRelayCapture(t, capture, body, beta)
					default:
						t.Fatal("request never reached API-key upstream")
					}
					// A terminal SSE line can be emitted before its final framing blank line;
					// every payload byte and all intervening framing must remain identical.
					actual, expected := got.Body.String(), response
					if stream {
						actual, expected = strings.TrimRight(actual, "\r\n"), strings.TrimRight(expected, "\r\n")
					}
					if actual != expected {
						t.Fatalf("response verdict/tool ID/unknown fields changed\ngot: %s\nwant: %s", actual, expected)
					}
				})
			}
		}
	}
}

func TestClaudeSafeguardsAPIKeyFailoverPreservesNegotiation(t *testing.T) {
	body := safeguardRelayRequest(false)
	response := safeguardRelayResponse(false, `{"type":"unavailable","reason":"timeout"}`)
	captures := make(chan safeguardRelayCapture, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received, err := io.ReadAll(r.Body)
		captures <- safeguardRelayCapture{string(received), r.Header.Get("Anthropic-Beta"), err}
		w.Header().Set("Content-Type", "application/json")
		if len(captures) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"overloaded_error","message":"synthetic temporary failure"}}`)
			return
		}
		_, _ = io.WriteString(w, response)
	}))
	defer upstream.Close()
	got := callSafeguardRelay(newSafeguardRelayServer(t, upstream.URL, 2), body, "")
	if got.Code != http.StatusOK || got.Body.String() != response {
		t.Fatalf("failover changed verdict: status=%d body=%s", got.Code, got.Body.String())
	}
	if len(captures) != 2 {
		t.Fatalf("upstream attempts=%d, want 2", len(captures))
	}
	for len(captures) > 0 {
		assertSafeguardRelayCapture(t, <-captures, body, "")
	}
}
