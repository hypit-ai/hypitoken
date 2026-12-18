package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/wjsoj/CPA-Claude/internal/config"
	"github.com/wjsoj/cc-core/auth"
	"github.com/wjsoj/cc-core/codexws"
)

func apiWSTestEgress(t *testing.T, conn codexws.Conn) *codexWSEgress {
	t.Helper()
	up := config.CodexWSUpstreamConfig{Mode: "auto", APIKeyAuthIDs: []string{"a", "b"}}
	up.Normalize()
	e := newCodexWSEgress(&config.Config{CodexWS: config.CodexWSConfig{Upstream: up}})
	e.dialFn = func(_ context.Context, c codexws.DialConfig) (codexws.Conn, *http.Response, error) {
		if c.URL != "wss://gateway.invalid/v1/responses" || c.Header.Get("Authorization") != "Bearer fixture" || c.Header.Get("OpenAI-Beta") != codexws.CodexOpenAIBetaWS || c.UseUTLS {
			t.Error("incorrect API-key handshake")
		}
		return conn, &http.Response{StatusCode: 101, Header: make(http.Header)}, nil
	}
	t.Cleanup(e.Close)
	return e
}
func apiWSRequest() *http.Request {
	r, _ := http.NewRequest("POST", "https://gateway.invalid/v1/responses", nil)
	r.Header.Set("Authorization", "Bearer fixture")
	return r
}
func finishAPIWS(t *testing.T, r *http.Response) {
	t.Helper()
	if _, err := io.ReadAll(r.Body); err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
}
func TestAPIWSContinuationIsolationAndWireShape(t *testing.T) {
	conn := &egressConn{frames: []string{`{"type":"response.completed","response":{"id":"r1"}}`}}
	e := apiWSTestEgress(t, conn)
	a := codexAPIKeyCred("a")
	req := apiWSRequest()
	r, _, err := e.forwardAPIKey(context.Background(), a, req, []byte(`{"model":"gpt-6-sol","stream":true,"background":false,"input":"hello"}`), "tenant")
	if err != nil {
		t.Fatal(err)
	}
	finishAPIWS(t, r)
	f := conn.sentFrame(t)
	if f["type"] != "response.create" || f["stream"] != nil || f["background"] != nil {
		t.Fatal("wrong WS envelope")
	}
	body := []byte(`{"model":"gpt-6-sol","previous_response_id":"r1","input":[{"type":"function_call_output","output":"done"}]}`)
	for _, tenant := range []string{"other", ""} {
		if _, fallback, err := e.forwardAPIKey(context.Background(), a, req, body, tenant); err == nil || fallback {
			t.Fatal("cross-tenant continuation admitted")
		}
	}
	if _, _, err := e.forwardAPIKey(context.Background(), codexAPIKeyCred("b"), req, body, "tenant"); err == nil {
		t.Fatal("cross-account continuation")
	}
	rotated := req.Clone(context.Background())
	rotated.Header.Set("Authorization", "Bearer rotated")
	if _, _, err := e.forwardAPIKey(context.Background(), a, rotated, body, "tenant"); err == nil {
		t.Fatal("rotated bearer reused")
	}
	conn.mu.Lock()
	conn.frames = append(conn.frames, `{"type":"response.completed","response":{"id":"r2"}}`)
	conn.mu.Unlock()
	r, _, err = e.forwardAPIKey(context.Background(), a, req, body, "tenant")
	if err != nil {
		t.Fatal(err)
	}
	// Busy pooled sockets must not open an ephemeral connection for continuation.
	if _, fallback, err := e.forwardAPIKey(context.Background(), a, req, body, "tenant"); err == nil || fallback {
		t.Fatal("busy continuation admitted")
	}
	finishAPIWS(t, r)
	if len(conn.writes) != 2 || e.reusedTurns.Load() != 1 {
		t.Fatal("continuation was not sent on original socket")
	}
	if !strings.Contains(string(conn.writes[1]), `"previous_response_id":"r1"`) {
		t.Fatal("lost continuation")
	}
	e.pool.Close()
	if _, fallback, err := e.forwardAPIKey(context.Background(), a, req, body, "tenant"); err == nil || fallback {
		t.Fatal("expired connection replayed")
	}
}
func TestAPIWSHandshakeFallbackAndCancellation(t *testing.T) {
	conn := &egressConn{}
	e := apiWSTestEgress(t, conn)
	a := codexAPIKeyCred("a")
	req := apiWSRequest()
	original := e.dialFn
	e.dialFn = func(context.Context, codexws.DialConfig) (codexws.Conn, *http.Response, error) {
		return nil, nil, errors.New("handshake refused")
	}
	for _, tc := range []struct {
		body     string
		fallback bool
	}{
		{`{"input":"hello"}`, true},
		{`{"input":[{"type":"function_call_output","output":"done"}]}`, true},
		{`{"previous_response_id":"unknown","input":[]}`, false},
	} {
		if _, fallback, err := e.forwardAPIKey(context.Background(), a, req, []byte(tc.body), "tenant"); err == nil || fallback != tc.fallback {
			t.Fatal("unsafe fallback decision")
		}
	}
	e.dialFn = original
	ctx, cancel := context.WithCancel(context.Background())
	r, _, err := e.forwardAPIKey(ctx, a, req, []byte(`{"input":"hello"}`), "tenant")
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	deadline := time.Now().Add(time.Second)
	for !conn.isClosed() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	r.Body.Close()
	if !conn.isClosed() {
		t.Fatal("cancel did not close socket")
	}
}
func TestAPIWSErrorEnvelopeTerminates(t *testing.T) {
	conn := &egressConn{frames: []string{`{"type":"error","error":{"code":"invalid_request_error","message":"invalid input"}}`}}
	e := apiWSTestEgress(t, conn)
	r, _, err := e.forwardAPIKey(context.Background(), codexAPIKeyCred("a"), apiWSRequest(), []byte(`{"input":"hello"}`), "tenant")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil || !strings.Contains(string(data), "response.failed") {
		t.Fatal("request error did not terminate")
	}
	if len(e.apiResponses) != 0 {
		t.Fatal("failed turn bound for continuation")
	}
}
func TestAPIWSHTTPIngressUsesGatewayWebSocket(t *testing.T) {
	conn := &egressConn{frames: []string{`{"type":"response.output_text.delta","delta":"hello"}`, `{"type":"response.completed","response":{"id":"real","usage":{"input_tokens":10,"output_tokens":2}}}`}}
	a := codexAPIKeyCred("a")
	s := codexAPIKeyTestServer("https://gateway.invalid", a)
	s.codexWSEgress = apiWSTestEgress(t, conn)
	s.codexWSEgress.dialFn = func(_ context.Context, c codexws.DialConfig) (codexws.Conn, *http.Response, error) {
		if c.URL != "wss://gateway.invalid/v1/responses" {
			t.Fatal("wrong endpoint")
		}
		return conn, &http.Response{StatusCode: 101}, nil
	}
	body := []byte(`{"model":"gpt-6-sol","stream":true,"input":"hello"}`)
	c, w := newCodexContext(t, "/v1/responses", body)
	retry, done := s.doForwardCodex(c, a, "/v1/responses", body, true, "gpt-6-sol", "tenant", "test", "slot", time.Now(), 1)
	if retry || !done || w.Code != 200 || !strings.Contains(w.Body.String(), "response.completed") {
		t.Fatalf("status=%d retry=%t done=%t", w.Code, retry, done)
	}
	if _, ok := s.codexWSEgress.apiBinding("tenant", "real"); !ok {
		t.Fatal("no response binding")
	}
}
func TestAPIWSHTTPFallbackOnlyBeforeWrite(t *testing.T) {
	hits := 0
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++; w.WriteHeader(500) }))
	defer up.Close()
	// Unknown continuation stops locally even when an HTTP upstream is available.
	s := codexAPIKeyTestServer(up.URL)
	a := codexAPIKeyCred("a")
	s.codexWSEgress = apiWSTestEgress(t, &egressConn{})
	body := []byte(`{"model":"gpt-6-sol","stream":true,"previous_response_id":"unknown","input":[]}`)
	c, w := newCodexContext(t, "/v1/responses", body)
	retry, done := s.doForwardCodex(c, a, "/v1/responses", body, true, "gpt-6-sol", "tenant", "test", "slot", time.Now(), 1)
	if retry || !done || w.Code != 409 || hits != 0 {
		t.Fatal("continuation fell back to HTTP")
	}
}
func TestAPIWSRoutingPinsOriginalCredential(t *testing.T) {
	a, b := codexAPIKeyCred("a"), codexAPIKeyCred("b")
	conn := &egressConn{frames: []string{`{"type":"response.completed","response":{"id":"parent"}}`}}
	e := apiWSTestEgress(t, conn)
	req := apiWSRequest()
	req.Header.Set("Authorization", "Bearer sk-relay-a")
	e.dialFn = func(context.Context, codexws.DialConfig) (codexws.Conn, *http.Response, error) {
		return conn, &http.Response{StatusCode: 101}, nil
	}
	r, _, err := e.forwardAPIKey(context.Background(), a, req, []byte(`{"input":"hello"}`), "tenant")
	if err != nil {
		t.Fatal(err)
	}
	finishAPIWS(t, r)
	s := codexAPIKeyTestServer("https://gateway.invalid")
	s.pool = auth.NewPool(nil, []*auth.Auth{b, a}, time.Minute, false, "")
	s.codexWSEgress = e
	conn.mu.Lock()
	conn.frames = append(conn.frames, `{"type":"response.output_text.delta","delta":"ok"}`, `{"type":"response.completed","response":{"id":"child","usage":{"input_tokens":10,"output_tokens":2}}}`)
	conn.mu.Unlock()
	body := []byte(`{"model":"gpt-6-sol","stream":true,"previous_response_id":"parent","input":[{"type":"function_call_output","output":"done"}]}`)
	c, w := newCodexContext(t, "/v1/responses", body)
	s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-6-sol", "tenant", "", "test", "slot", body, true, time.Now())
	if w.Code != 200 || !strings.Contains(w.Body.String(), "response.completed") || e.reusedTurns.Load() != 1 {
		t.Fatalf("continuation routing failed: %d %s", w.Code, w.Body.String())
	}
}

type apiWSWriteFailure struct{ *egressConn }

func (c *apiWSWriteFailure) WriteMessage(_ int, _ []byte) error { return errors.New("partial write") }
func TestAPIWSDoesNotReplayPartialWrite(t *testing.T) {
	conn := &apiWSWriteFailure{&egressConn{}}
	e := apiWSTestEgress(t, conn)
	if _, fallback, err := e.forwardAPIKey(context.Background(), codexAPIKeyCred("a"), apiWSRequest(), []byte(`{"input":"hello"}`), "tenant"); err == nil || fallback || !conn.isClosed() {
		t.Fatal("partial write may replay")
	}
}
func TestAPIWSOptInAndExistingTransportBoundaries(t *testing.T) {
	e := apiWSTestEgress(t, &egressConn{})
	for _, tc := range []struct {
		a            *auth.Auth
		path         string
		stream, want bool
	}{
		{codexAPIKeyCred("a"), "/v1/responses", true, true},
		{codexAPIKeyCred("unknown"), "/v1/responses", true, false},
		{wsCred("a"), "/v1/responses", true, false},
		{codexAPIKeyCred("a"), "/v1/responses/compact", true, false},
		{codexAPIKeyCred("a"), "/v1/chat/completions", true, false},
		{codexAPIKeyCred("a"), "/v1/responses", false, false},
	} {
		if e.apiKeyEligible(tc.a, tc.path, tc.stream) != tc.want {
			t.Fatal("unexpected transport selection")
		}
	}
}

func TestAPIWSOrdinaryRequestCanFallbackBeforeSend(t *testing.T) {
	hits := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":2}}}\n\n")
	}))
	defer up.Close()
	a := codexAPIKeyCred("a")
	s := codexAPIKeyTestServer(up.URL, a)
	s.codexWSEgress = apiWSTestEgress(t, &egressConn{})
	body := []byte(`{"model":"gpt-6-sol","input":"hello","stream":true}`)
	c, w := newCodexContext(t, "/v1/responses", body)
	retry, done := s.doForwardCodex(c, a, "/v1/responses", body, true, "gpt-6-sol", "tenant", "test", "slot", time.Now(), 1)
	if retry || !done || w.Code != 200 || hits != 1 {
		t.Fatal("ordinary HTTP fallback failed")
	}
}

type apiWSAdmissionFailure struct{ *egressConn }

func (c *apiWSAdmissionFailure) ReadMessage() (int, []byte, error) {
	return 0, nil, &websocket.CloseError{Code: websocket.CloseTryAgainLater, Text: "busy"}
}
func TestAPIWSAdmissionRefusalFallsBackWithoutDisablingChannel(t *testing.T) {
	conn := &apiWSAdmissionFailure{&egressConn{}}
	e := apiWSTestEgress(t, conn)
	a := codexAPIKeyCred("a")
	req := apiWSRequest()
	body := []byte(`{"model":"gpt-6-sol","input":"hello"}`)
	if r, fallback, err := e.forwardAPIKey(context.Background(), a, req, body, "tenant"); r != nil || !fallback || err == nil {
		t.Fatal("1013 admission refusal did not fall back")
	}
	if !conn.isClosed() {
		t.Fatal("rejected connection leaked")
	}
	writes := len(conn.writes)
	if _, fallback, err := e.forwardAPIKey(context.Background(), a, req, body, "tenant"); !fallback || err == nil || len(conn.writes) != writes {
		t.Fatal("admission backoff did not avoid a new write")
	}
	if a.Snapshot().Disabled || a.IsModelRateLimited(apiKeyModelScope("gpt-6-sol"), time.Now()) {
		t.Fatal("transport fallback disabled route")
	}
}
