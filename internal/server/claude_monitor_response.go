package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wjsoj/cc-core/auth"
	"github.com/wjsoj/cc-core/mimicry"
	"github.com/wjsoj/cc-core/requestlog"
)

// This is a local error policy for the known native Sonnet probe, not an
// upstream-header passthrough. The SDK honors false before 5xx/Retry-After;
// its classifier may then perform its genuine model fallback immediately.
type claudeMonitorNoRetryWriter struct{ gin.ResponseWriter }

func (w *claudeMonitorNoRetryWriter) prepareFinalHeaders() {
	status := w.Status()
	if !w.Written() && (status >= http.StatusInternalServerError || status == http.StatusRequestTimeout || status == http.StatusConflict || status == http.StatusTooManyRequests) {
		w.Header().Set("X-Should-Retry", "false")
		w.Header().Del("Retry-After")
		w.Header().Del("Retry-After-Ms")
	}
}

func (w *claudeMonitorNoRetryWriter) WriteHeaderNow() {
	w.prepareFinalHeaders()
	w.ResponseWriter.WriteHeaderNow()
}

func (w *claudeMonitorNoRetryWriter) Write(body []byte) (int, error) {
	w.prepareFinalHeaders()
	return w.ResponseWriter.Write(body)
}

func (w *claudeMonitorNoRetryWriter) WriteString(body string) (int, error) {
	w.prepareFinalHeaders()
	return w.ResponseWriter.WriteString(body)
}

func (w *claudeMonitorNoRetryWriter) Flush() {
	w.prepareFinalHeaders()
	w.ResponseWriter.Flush()
}

// A local classifier budget expiry is not evidence that a credential is bad.
// Handle it before transport/partial-body failure paths can affect health.
func (s *Server) finishClaudeMonitorCancellation(c *gin.Context, a *auth.Auth, path string, body []byte, stream bool, model, clientToken, clientName string, start time.Time, attempts int) bool {
	if path != "/v1/messages" || stream || !mimicry.IsClaudeSecurityMonitorStageOne(body) || c.Request.Context().Err() == nil {
		return false
	}
	status := http.StatusGatewayTimeout
	if errors.Is(c.Request.Context().Err(), context.Canceled) {
		status = 499
	}
	c.AbortWithStatusJSON(status, gin.H{"type": "error", "error": gin.H{"type": "api_error", "message": "The classifier request was canceled or timed out."}})
	kind := "oauth"
	if a.Kind == auth.KindAPIKey {
		kind = "apikey"
	}
	s.emitLog(requestlog.Record{Client: clientName, ClientToken: maskClientToken(clientToken),
		Provider: auth.ProviderAnthropic, AuthID: a.ID, AuthLabel: a.Label, AuthKind: kind,
		Model: model, Stream: stream, Path: path, Status: status,
		DurationMs: time.Since(start).Milliseconds(), Attempts: attempts,
		Error: "classifier request canceled or timed out"})
	return true
}

// A Sonnet probe's attempt deadline belongs to this upstream call, not to the
// whole client request. Audit it without marking the credential unhealthy.
func (s *Server) retryClaudeMonitorAttemptTimeout(attemptContext context.Context, c *gin.Context, a *auth.Auth, path string, body []byte, stream bool, model, clientToken, clientName string, start time.Time, attempts int) (*deferredResponse, bool) {
	_, budget := mimicry.ClaudeSecurityMonitorBudgets(body)
	if path != "/v1/messages" || stream || budget == 0 || c.Request.Context().Err() != nil || !errors.Is(attemptContext.Err(), context.DeadlineExceeded) {
		return nil, false
	}
	s.emitLog(requestlog.Record{Client: clientName, ClientToken: maskClientToken(clientToken),
		Provider: auth.ProviderAnthropic, AuthID: a.ID, AuthLabel: a.Label, AuthKind: "apikey",
		Model: model, Stream: stream, Path: path, Status: http.StatusBadGateway,
		DurationMs: time.Since(start).Milliseconds(), Attempts: attempts,
		Error: mimicry.ClaudeSecurityMonitorAttemptTimeoutCode, AttemptOnly: true})
	return &deferredResponse{status: http.StatusBadGateway,
		header: http.Header{"Content-Type": {"application/json"}},
		body:   []byte(mimicry.ClaudeSecurityMonitorAttemptTimeoutBody), authID: a.ID, authLabel: a.Label, authKind: "apikey"}, true
}
