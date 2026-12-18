package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wjsoj/cc-core/auth"
	"github.com/wjsoj/cc-core/codexws"
)

// Native relays validate their own input. Missing call IDs must not cause
// local repair, local rejection, or forced WS routing.
func TestNativeToolShapeIsValidatedByUpstream(t *testing.T) {
	for _, wsEnabled := range []bool{true, false} {
		t.Run(map[bool]string{true: "ws_refused", false: "http_only"}[wsEnabled], func(t *testing.T) {
			httpHits := 0
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { httpHits++; w.WriteHeader(400) }))
			defer up.Close()
			a, b := codexAPIKeyCred("a"), codexAPIKeyCred("b")
			s := codexAPIKeyTestServer(up.URL)
			s.pool = auth.NewPool(nil, []*auth.Auth{a, b}, time.Minute, false, "")
			conn := &apiWSAdmissionFailure{&egressConn{}}
			e := apiWSTestEgress(t, conn)
			s.codexWSEgress = e
			e.cfg.APIKeyAuthIDs = nil
			if wsEnabled {
				e.cfg.APIKeyAuthIDs = []string{"a"}
				a.BaseURL = "https://gateway.invalid"
			}
			dials := 0
			e.dialFn = func(context.Context, codexws.DialConfig) (codexws.Conn, *http.Response, error) {
				dials++
				return conn, &http.Response{StatusCode: 101}, nil
			}
			body := []byte(`{"model":"gpt-6-sol","stream":true,"input":[{"type":"item_reference","id":"hosted"},{"type":"function_call","call_id":"a","name":"read","arguments":"{}"},{"type":"function_call","call_id":"b","name":"read","arguments":"{}"},{"type":"function_call_output","output":"done"}]}`)
			c, w := newCodexContext(t, "/v1/responses", body)
			s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-6-sol", "tenant", "", "test", "slot", body, true, time.Now())
			if httpHits != 1 || w.Code != 400 || strings.Contains(w.Body.String(), "responses_websocket_required") {
				t.Fatalf("status=%d HTTP hits=%d body=%s", w.Code, httpHits, w.Body.String())
			}
			if wsEnabled && dials != 1 {
				t.Fatalf("WS dials=%d", dials)
			}
			if !wsEnabled && dials != 0 {
				t.Fatal("unconfigured WS dialed")
			}
			if a.Snapshot().Disabled || a.IsModelRateLimited(apiKeyModelScope("gpt-6-sol"), time.Now()) {
				t.Fatal("WS-only failure disabled a working HTTP route")
			}
		})
	}
}

func TestNativeDirectHTTPDoesNotRejectToolShape(t *testing.T) {
	hits := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++; w.WriteHeader(400) }))
	defer up.Close()
	a := codexAPIKeyCred("a")
	s := codexAPIKeyTestServer(up.URL, a)
	body := []byte(`{"model":"gpt-6-sol","stream":true,"input":[{"type":"item_reference","id":"hosted"},{"type":"function_call","call_id":"a","name":"read","arguments":"{}"},{"type":"function_call","call_id":"b","name":"read","arguments":"{}"},{"type":"function_call_output","output":"done"}]}`)
	c, w := newCodexContext(t, "/v1/responses", body)
	retry, done := s.doForwardCodex(c, a, "/v1/responses", body, true, "gpt-6-sol", "tenant", "test", "slot", time.Now(), 1)
	if hits != 1 || retry || !done || w.Code != 400 {
		t.Fatal("native input was not delegated to upstream")
	}
}
