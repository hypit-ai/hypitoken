package server

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wjsoj/cc-core/auth"
	"github.com/wjsoj/cc-core/requestlog"
)

const claudeStreamStartTimeout = 30 * time.Second
const claudeModelUnavailableCooldown = time.Minute

// A retry interval is a backoff hint, not a promise of recovery. Preserve an
// upstream Retry-After when available; otherwise prefer the earliest observed
// channel cooldown, or a short default when no recovery time is known.
func claudeAvailabilityError(c *gin.Context, provider string, e APIError, wait time.Duration) APIError {
	if auth.NormalizeProvider(provider) != auth.ProviderAnthropic || e.Status != http.StatusServiceUnavailable {
		return e
	}
	seconds, _ := strconv.Atoi(c.Writer.Header().Get("Retry-After"))
	if seconds <= 0 {
		if t, err := http.ParseTime(c.Writer.Header().Get("Retry-After")); err == nil {
			seconds = int(time.Until(t).Seconds()) + 1
		}
	}
	if seconds <= 0 {
		seconds = 10
		if wait > 0 {
			seconds = int((wait + time.Second - 1) / time.Second)
		}
	}
	c.Header("Retry-After", strconv.Itoa(seconds))
	e.Message = fmt.Sprintf("The requested model is temporarily unavailable. Retry in %d seconds, or choose another model.", seconds)
	e.Details = map[string]any{"retry_after_seconds": seconds}
	return e
}

// This timer belongs to one silent upstream attempt. Parent cancellation must
// remain a client cancellation, and a valid stream disarms the timer before
// any output is committed, so an answer in progress is never replayed.
func (s *Server) retryClaudeStreamStartTimeout(attemptCtx context.Context, c *gin.Context, a *auth.Auth, path, model, clientToken, clientName string, start time.Time, attempts int) (*deferredResponse, bool) {
	if c.Request.Context().Err() != nil || attemptCtx.Err() == nil || c.Writer.Written() {
		return nil, false
	}
	s.recordAPIKeyFailure(a, http.StatusGatewayTimeout, time.Time{}, "upstream stream start timeout")
	s.emitLog(requestlog.Record{Client: clientName, ClientToken: maskClientToken(clientToken),
		Provider: auth.ProviderAnthropic, AuthID: a.ID, AuthLabel: a.Label, AuthKind: "apikey",
		Model: model, Stream: true, Path: path, Status: http.StatusGatewayTimeout,
		DurationMs: time.Since(start).Milliseconds(), Attempts: attempts,
		Error: "upstream stream start timeout", AttemptOnly: true})
	return &deferredResponse{status: http.StatusServiceUnavailable,
		authID: a.ID, authLabel: a.Label, authKind: "apikey"}, true
}
