package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/gorilla/websocket"
	"net/http"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/wjsoj/cc-core/auth"
	"github.com/wjsoj/cc-core/codexws"
	"github.com/wjsoj/cc-core/mimicry"
)

// Bind response IDs to the exact socket and tenant. A response ID alone is not
// authority to borrow another user's connection. Only completed turns bind.
type apiWSBinding struct {
	authID, poolKey, fingerprint string
	conn                         codexws.Conn
	expires                      time.Time
}

func apiWSHash(parts ...string) string {
	b, _ := json.Marshal(parts)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}
func (e *codexWSEgress) apiBinding(tenant, id string) (apiWSBinding, bool) {
	if e == nil || id == "" {
		return apiWSBinding{}, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	key := apiWSHash(tenant, id)
	b, ok := e.apiResponses[key]
	if ok && time.Now().After(b.expires) {
		delete(e.apiResponses, key)
		ok = false
	}
	return b, ok
}
func (e *codexWSEgress) bindAPIResponse(tenant, id string, b apiWSBinding) {
	if id == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.apiResponses == nil {
		e.apiResponses = make(map[string]apiWSBinding)
	}
	now := time.Now()
	for k, v := range e.apiResponses {
		if now.After(v.expires) {
			delete(e.apiResponses, k)
		}
	}
	if len(e.apiResponses) >= 4096 { // Bounded metadata; eviction never permits unsafe continuation.
		for k := range e.apiResponses {
			delete(e.apiResponses, k)
			break
		}
	}
	// Keep routing metadata after socket expiry so a late continuation cannot
	// silently move to another account. The pool separately enforces socket TTL.
	b.expires = now.Add(time.Hour)
	e.apiResponses[apiWSHash(tenant, id)] = b
}
func (e *codexWSEgress) apiKeyEligible(a *auth.Auth, path string, stream bool) bool {
	if a == nil {
		return false
	}
	return e.apiKeyRouteEligible(a.ID, a.Kind, path, stream)
}
func (e *codexWSEgress) apiKeyRouteEligible(authID string, kind auth.Kind, path string, stream bool) bool {
	if e == nil || e.pool == nil || !e.cfg.WSEgressEnabled() || kind != auth.KindAPIKey || path != "/v1/responses" || !stream {
		return false
	}
	for _, id := range e.cfg.APIKeyAuthIDs {
		if id == authID {
			return true
		}
	}
	return false
}

type apiWSObserver struct {
	codexws.Conn
	completed  string
	errorCode  string
	errorParam string
}

func (o *apiWSObserver) ReadMessage() (int, []byte, error) {
	typ, data, err := o.Conn.ReadMessage()
	if err == nil {
		var event struct {
			Type     string `json:"type"`
			Response struct {
				ID string `json:"id"`
			} `json:"response"`
		}
		if json.Unmarshal(data, &event) == nil {
			if event.Type == "response.completed" {
				o.completed = event.Response.ID
			}
			if event.Type == "error" {
				var envelope struct {
					Error json.RawMessage `json:"error"`
				}
				if json.Unmarshal(data, &envelope) == nil && len(envelope.Error) > 0 {
					var detail struct {
						Code  string `json:"code"`
						Param string `json:"param"`
					}
					if json.Unmarshal(envelope.Error, &detail) == nil {
						o.errorCode = detail.Code
						o.errorParam = detail.Param
					}
					data, _ = json.Marshal(map[string]any{"type": "response.failed", "response": map[string]any{"status": "failed", "error": envelope.Error}})
				}
			}
		}
	}
	return typ, data, err
}

type apiWSBody struct {
	*codexws.SSEStream
	prefix []byte
	once   sync.Once
	finish func(bool)
}

func (b *apiWSBody) Read(p []byte) (int, error) {
	if len(b.prefix) > 0 {
		n := copy(p, b.prefix)
		b.prefix = b.prefix[n:]
		return n, nil
	}
	return b.SSEStream.Read(p)
}

func (b *apiWSBody) Close() error {
	b.once.Do(func() { b.finish(b.Terminal() && b.Err() == nil) })
	return nil
}

// safeFallback is true only before any request frame could have been written,
// and never for a continuation. Handshake success alone is not inference success.
func (e *codexWSEgress) forwardAPIKey(ctx context.Context, a *auth.Auth, req *http.Request, body []byte, tenant string) (*http.Response, bool, error) {
	previous := codexPreviousResponseID(body)
	fingerprint := apiWSHash(a.ID, req.URL.String(), req.Header.Get("Authorization"), a.Snapshot().ProxyURL)
	binding := apiWSBinding{authID: a.ID, fingerprint: fingerprint}
	if previous != "" {
		var ok bool
		binding, ok = e.apiBinding(tenant, previous)
		if !ok || binding.authID != a.ID || binding.fingerprint != fingerprint {
			return nil, false, fmt.Errorf("original continuation connection unavailable")
		}
	} else {
		// Independent roots must not share state, even with concurrent client slots.
		binding.poolKey = fmt.Sprintf("apikey|%s|%d", fingerprint, e.apiSequence.Add(1))
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil || fields == nil {
		return nil, false, fmt.Errorf("invalid Responses request")
	}
	if bytes.Equal(bytes.TrimSpace(fields["background"]), []byte("true")) {
		return nil, previous == "", fmt.Errorf("background responses require HTTP")
	}
	var requestedModel string
	_ = json.Unmarshal(fields["model"], &requestedModel)
	transportKey := "apikey-ws|" + fingerprint + "|" + requestedModel
	canFallback := previous == ""
	if canFallback && e.inCooldown(transportKey) {
		return nil, true, fmt.Errorf("WebSocket admission backoff; using HTTP")
	}
	delete(fields, "stream")
	delete(fields, "background")
	wsBody, _ := json.Marshal(fields)
	frame, err := mimicry.NewCodexResponseCreateFrame(wsBody)
	if err != nil {
		return nil, false, fmt.Errorf("invalid response.create frame")
	}
	u := *req.URL
	if u.Scheme != "https" {
		return nil, previous == "", fmt.Errorf("API-key websocket requires HTTPS")
	}
	u.Scheme = "wss"
	header := req.Header.Clone()
	for _, k := range []string{"Connection", "Upgrade", "Sec-WebSocket-Key", "Sec-WebSocket-Version", "Sec-WebSocket-Extensions", "Content-Length"} {
		header.Del(k)
	}
	header.Set("OpenAI-Beta", codexws.CodexOpenAIBetaWS)
	lease, err := e.pool.Acquire(ctx, binding.poolKey, func(dctx context.Context) (codexws.Conn, *http.Response, error) {
		if previous != "" {
			return nil, nil, fmt.Errorf("original socket expired or busy")
		}
		conn, resp, derr := e.dialFn(dctx, codexws.DialConfig{URL: u.String(), Header: header, ProxyURL: a.Snapshot().ProxyURL, ReadLimit: e.readLimit})
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		return conn, resp, derr
	})
	if err != nil {
		// Do not log dial URLs, proxy credentials, or bearer headers.
		return nil, previous == "", fmt.Errorf("API-key websocket handshake unavailable")
	}
	if previous != "" && (!lease.Reused || lease.Conn != binding.conn) {
		lease.Release(false)
		return nil, false, fmt.Errorf("original socket replaced")
	}
	stopCancel := context.AfterFunc(ctx, func() { lease.Conn.Close() })
	if err = lease.Conn.SetWriteDeadline(time.Now().Add(codexWSWriteDeadline)); err == nil {
		err = lease.Conn.WriteMessage(codexws.TextMessage, frame)
	}
	if err != nil {
		stopCancel()
		lease.Release(false)
		return nil, false, fmt.Errorf("response.create write failed; not replayed")
	}
	binding.conn = lease.Conn
	observer := &apiWSObserver{Conn: lease.Conn}
	stream := codexws.NewSSEStream(observer, codexws.SSEStreamOptions{ReadTimeout: e.cfg.ReadTimeout(), StallTimeout: e.cfg.StallTimeout(), ContentFree: codexPreambleEvent})
	b := &apiWSBody{SSEStream: stream}
	b.finish = func(clean bool) {
		stopped := stopCancel()
		clean = clean && stopped && ctx.Err() == nil
		// Bind before release: a concurrent continuation sees a busy socket and
		// fails safely, never a new socket with the same pool key.
		if clean && observer.completed != "" {
			e.bindAPIResponse(tenant, observer.completed, binding)
			log.Infof("codex apikey ws: completed auth=%s reused=%t", a.ID, lease.Reused)
		}
		if observer.completed == "" {
			closeCode := 0
			var closeErr *websocket.CloseError
			if errors.As(stream.Err(), &closeErr) {
				closeCode = closeErr.Code
			}
			reasonClass := "other"
			if closeErr != nil {
				for _, word := range []string{"capacity", "overload", "no available", "unsupported", "quota", "balance", "rate"} {
					if strings.Contains(strings.ToLower(closeErr.Text), word) {
						reasonClass = word
						break
					}
				}
			}
			log.Warnf("codex apikey ws: close_reason_class=%s", reasonClass)
			log.Warnf("codex apikey ws: incomplete auth=%s frames=%d terminal=%t error_type=%T close_code=%d canceled=%t request_bytes=%d upstream_code=%q upstream_param=%q", a.ID, stream.Frames(), stream.Terminal(), stream.Err(), closeCode, ctx.Err() != nil, len(frame), observer.errorCode, observer.errorParam)
		}
		lease.Release(clean)
	}
	// A 101 upgrade is not admission. Peek one SSE byte before exposing the
	// synthetic HTTP response. Close 1013 before ANY event explicitly refuses
	// admission; full-context roots can use HTTP without replaying output.
	var first [1]byte
	n, readErr := stream.Read(first[:])
	if n > 0 {
		b.prefix = append(b.prefix, first[:n]...)
	}
	var admissionClose *websocket.CloseError
	if n == 0 && errors.As(readErr, &admissionClose) && admissionClose.Code == websocket.CloseTryAgainLater && stream.Frames() == 0 && canFallback {
		b.Close()
		e.mu.Lock()
		e.cooldown[transportKey] = time.Now().Add(30 * time.Second)
		e.mu.Unlock()
		log.Warnf("codex apikey ws: admission refused auth=%s close_code=1013; using HTTP for this model for 30s", a.ID)
		return nil, true, fmt.Errorf("WebSocket admission rejected (close 1013)")
	}
	if lease.Reused {
		e.reusedTurns.Add(1)
	} else {
		e.freshTurns.Add(1)
	}
	return &http.Response{StatusCode: 200, Header: handshakeResponseHeaders(lease.Handshake), Body: b}, false, nil
}

// A WS-style tool continuation must never be downgraded into a known-invalid
// HTTP request. We do not infer call IDs from order or tool names.
func apiWSMissingCallID(body []byte) bool {
	var request struct {
		Input []struct {
			Type   string `json:"type"`
			CallID string `json:"call_id"`
		} `json:"input"`
	}
	if json.Unmarshal(body, &request) != nil {
		return false
	}
	for _, item := range request.Input {
		if item.Type == "function_call_output" && item.CallID == "" {
			return true
		}
	}
	return false
}

// Missing tool associations require a compatible WS upstream. They cannot be
// made HTTP-compatible by switching credentials or guessing a call ID.
func apiWSRequiredError() APIError {
	return APIError{Status: http.StatusServiceUnavailable, Code: "responses_websocket_required", Message: "This tool-result request is missing call_id and requires a compatible Responses WebSocket upstream, which is currently unavailable. Resend the complete conversation with each tool result's original call_id, or retry after WebSocket service recovers."}
}
