package server

import (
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
	"github.com/wjsoj/cc-core/downstream"
	"github.com/wjsoj/cc-core/mimicry"
)

// Synthetic upstream failures exercise both real transport branches. No live
// inference or fabricated classifier success is involved.
func TestClaudeSafeguardsUnsupportedForwarding(t *testing.T) {
	for _, kind := range []auth.Kind{auth.KindAPIKey, auth.KindOAuth} {
		for _, stream := range []bool{false, true} {
			for _, message := range []string{"safeguards is not supported", "Unsupported beta header: dangerous-tool-use-2026-09-03"} {
				name := fmt.Sprint(kind) + "/" + message
				if stream {
					name += "/stream"
				}
				t.Run(name, func(t *testing.T) {
					var calls atomic.Int32
					response, _ := json.Marshal(map[string]any{"type": "error", "credential": "synthetic-private-key", "error": map[string]string{
						"type": "invalid_request_error", "message": message + "; diagnostic synthetic-private-key https://private.example", "details": "synthetic-private-account",
					}})
					upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						calls.Add(1)
						body, _ := io.ReadAll(r.Body)
						if !strings.Contains(string(body), `"safeguards"`) {
							t.Error("safeguards request was lost")
						}
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusBadRequest)
						_, _ = w.Write(response)
					}))
					defer upstream.Close()
					credential := &auth.Auth{ID: "synthetic-compat", Kind: kind, Provider: auth.ProviderAnthropic, AccessToken: "synthetic-key", AccountUUID: "11111111-1111-1111-1111-111111111111", ExpiresAt: time.Now().Add(time.Hour)}
					s := newDoForwardTestServer(t, upstream.URL, credential)
					body := []byte(`{"model":"claude-haiku-4-5-20251001","messages":[{"role":"user","content":"synthetic"}],"safeguards":[{"type":"dangerous_tool_use"}]}`)
					c, w := newMessagesContext(t, body)
					retry, done, deferred := s.doForwardPrepared(c, credential, "/v1/messages", body, stream,
						"claude-haiku-4-5-20251001", "synthetic-client", "slot-1", "client", time.Now(), 1, false, mimicry.BodyTransformResult{})
					if retry || !done || deferred != nil || calls.Load() != 1 {
						t.Fatalf("unexpected routing: retry=%v done=%v deferred=%v calls=%d", retry, done, deferred, calls.Load())
					}
					if w.Code != 400 {
						t.Fatalf("status %d: %s", w.Code, w.Body.String())
					}
					var got struct {
						Type  string `json:"type"`
						Error struct {
							Type    string `json:"type"`
							Message string `json:"message"`
						} `json:"error"`
					}
					if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
						t.Fatal(err)
					}
					if got.Type != "error" || got.Error.Type != downstream.ClaudeSafeguardsUnsupportedType || got.Error.Message != downstream.ClaudeSafeguardsUnsupportedMessage {
						t.Fatalf("fallback contract lost: %s", w.Body.String())
					}
					for _, secret := range []string{"private", "diagnostic", "credential", "details"} {
						if strings.Contains(w.Body.String(), secret) {
							t.Fatalf("leaked %s", secret)
						}
					}
				})
			}
		}
	}
}
