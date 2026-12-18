package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wjsoj/cc-core/auth"
)

const apiKeyPreOutputTimeout = 60 * time.Second
const codexDeferredResponseContextKey = "codex_deferred_response"

// Some relays wrap their own upstream failure in HTTP 400. Only explicit
// relay fault codes qualify; ordinary invalid request errors remain neutral.
func apiKeyRelayUpstreamFault(body []byte) bool {
	var payload struct {
		Error struct {
			Code    string `json:"code"`
			Type    string `json:"type"`
			Message string `json:"message"`
			Param   string `json:"param"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	if payload.Error.Code == "basispoints_upstream_error" {
		return true
	}
	if payload.Error.Param == "" && fixedMerchantUnavailable(payload.Error.Message) {
		return true
	}
	// This relay wraps a service outage as invalid_value/HTTP 400. Match
	// its complete fixed message and empty parameter, never a substring of
	// an ordinary validation error (which can echo arbitrary client input).
	code := payload.Error.Code
	if code == "" {
		code = payload.Error.Type
	}
	if (code != "invalid_value" && code != "bad_response_status_code") || payload.Error.Param != "" {
		return false
	}
	switch strings.TrimSpace(payload.Error.Message) {
	case "服务暂时不可用，请稍后重试。 / Service is temporarily unavailable. Please retry shortly.",
		"Service is temporarily unavailable. Please retry shortly.",
		"服务暂时不可用，请稍后重试。":
		return true
	}
	return false
}

// Some gateways mislabel temporary buffer pressure as model_not_found.
// Match only the known structured capacity diagnostic, never user content.
func apiKeyBufferCapacityExhausted(body []byte) bool {
	var payload struct {
		Error struct {
			Code    string `json:"code"`
			Type    string `json:"type"`
			Message string `json:"message"`
			Param   string `json:"param"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	return payload.Error.Code == "model_not_found" &&
		payload.Error.Type == "invalid_request_error" && payload.Error.Param == "" &&
		strings.TrimSpace(payload.Error.Message) == "Request body buffering capacity is exhausted; retry later"
}

// This fixed edge response describes the client's browser fingerprint, not
// the shared API key. One SDK request must not quarantine all CLI sessions.
func apiKeyBrowserPolicyRejected(status int, body []byte) bool {
	return status == http.StatusForbidden && strings.EqualFold(strings.TrimSpace(string(body)), "error code: 1010")
}

func apiKeyModelScope(model string) string { return "apikey-model:" + model }

// Explicit model availability failures apply to this model, not to the key's
// ability to serve other models. Do not infer this from an arbitrary 400/503.
func apiKeyModelUnavailable(body []byte) bool {
	if apiKeyBufferCapacityExhausted(body) {
		return false
	}
	var payload struct {
		Error struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	// Some relays (including deepspacecode) use error.type instead of
	// error.code. Both are structured signals; an arbitrary 404 or message
	// mentioning a model is not enough to retry a client request.
	for _, code := range []string{payload.Error.Code, payload.Error.Type} {
		switch code {
		case "model_not_found", "model_not_available", "model_not_supported":
			return true
		}
	}
	return false
}

// A relay's client restriction is not evidence that the key is revoked or out
// of funds. Keep it usable for genuine CLI requests while allowing fallback.
func apiKeyCLIRequired(body []byte) bool {
	var payload struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	return strings.Contains(strings.ToLower(payload.Error.Message), "only accepts requests from the official claude code cli")
}

// Upstream faults use cc-core's timed circuit breaker, never the operator's
// persistent Disabled switch. Failed recovery attempts retain their strikes
// and increase the pause; only a verified response resets the backoff.
func (s *Server) recordAPIKeyFailure(a *auth.Auth, status int, resetAt time.Time, reason string, started ...time.Time) {
	s.apiKeyHealthMu.Lock()
	defer s.apiKeyHealthMu.Unlock()
	// A failed request dispatched before a verified recovery belongs to the
	// old outage. Keep its request log, but do not reopen the recovered key.
	if len(started) > 0 && started[0].Before(s.apiKeyRecoveryEpoch[a]) {
		return
	}
	if a.Snapshot().Disabled {
		return
	}
	defer func() {
		if !a.HealthState().Serving {
			if s.apiKeyRecovery == nil {
				s.apiKeyRecovery = make(map[*auth.Auth]bool)
			}
			s.apiKeyRecovery[a] = true
		}
	}()
	if status == http.StatusTooManyRequests && s.pool != nil {
		s.pool.ReportUpstreamError(a, status, resetAt)
		return // 429 has its own counter and Retry-After; do not count it twice.
	}
	if classifyUpstreamStatus(status) == faultCredential {
		a.MarkHardFailure(reason)
	} else {
		a.MarkFailure(reason)
	}
}

func (s *Server) recordAPIKeySuccess(a *auth.Auth, started time.Time, probe ...bool) {
	s.apiKeyHealthMu.Lock()
	defer s.apiKeyHealthMu.Unlock()
	report := a.HealthState()
	// A request already in flight when the circuit opened is not a recovery
	// probe. Nor can any response override a manual disable.
	verifiedProbe := len(probe) > 0 && probe[0] && s.apiKeyProbes[a]
	if report.State == auth.HealthDisabled || (!verifiedProbe && (report.QuarantineStrikes > 0 || s.apiKeyRecovery[a]) && !started.After(report.LastFailure)) {
		return
	}
	if verifiedProbe {
		if s.apiKeyRecoveryEpoch == nil {
			s.apiKeyRecoveryEpoch = make(map[*auth.Auth]time.Time)
		}
		s.apiKeyRecoveryEpoch[a] = time.Now()
	}
	a.MarkSuccess()
	delete(s.apiKeyRecovery, a)
}

// The shared pool may return a paused key as a last resort. Enforce its pause
// here even when it is the only channel, and allow only one half-open request
// at a time. The caller releases the lease on every completion, including
// cancellation and client/model errors, which are neutral health signals.
func (s *Server) beginAPIKeyAttempt(a *auth.Auth) (release func(), retryAfter time.Duration) {
	release, retryAfter, _ = s.beginAPIKeyAttemptState(a)
	return
}

const apiKeyRecoveryProbeContextKey = "api_key_recovery_probe"
const apiKeyRecoveryWaitBudget = 5 * time.Second

func (s *Server) beginAPIKeyAttemptState(a *auth.Auth) (release func(), retryAfter time.Duration, probe bool) {
	s.apiKeyHealthMu.Lock()
	defer s.apiKeyHealthMu.Unlock()
	report := a.HealthState()
	if !report.Serving {
		return nil, report.RetryAfter, false
	}
	if s.apiKeyProbes[a] {
		return nil, time.Second, false
	}
	if report.State != auth.HealthHalfOpen && !s.apiKeyRecovery[a] {
		return func() {}, 0, false
	}
	if s.apiKeyProbes == nil {
		s.apiKeyProbes = make(map[*auth.Auth]bool)
	}
	s.apiKeyProbes[a] = true
	if s.apiKeyProbeDone == nil {
		s.apiKeyProbeDone = make(map[*auth.Auth]chan struct{})
	}
	done := make(chan struct{})
	s.apiKeyProbeDone[a] = done
	return sync.OnceFunc(func() {
		s.apiKeyHealthMu.Lock()
		delete(s.apiKeyProbes, a)
		delete(s.apiKeyProbeDone, a)
		close(done)
		s.apiKeyHealthMu.Unlock()
	}), 0, true
}

// Wait only for a probe already in progress, never start a second probe or
// sleep through a whole cooldown. The caller has not sent this turn upstream.
func (s *Server) waitForAPIKeyProbe(ctx context.Context, a *auth.Auth, budget time.Duration) bool {
	s.apiKeyHealthMu.Lock()
	done := s.apiKeyProbeDone[a]
	s.apiKeyHealthMu.Unlock()
	if done == nil {
		return false
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return false
	case <-done:
		r := a.HealthState()
		return r.Serving && r.State == auth.HealthHealthy
	}
}

// Healthy channels serve ordinary traffic first. Recovery uses real requests
// only; the forward loop waits for temporary per-model backoff when needed.
func (s *Server) acquireWithAPIKeyRecovery(ctx context.Context, provider, clientToken, group, model, session string, opts auth.AcquireOptions) *auth.Auth {
	opts.ExcludeIDs = s.excludeUnsupportedCodexOAuth(provider, model, opts.ExcludeIDs)
	if a := s.acquireUserPreferredChannel(ctx, provider, clientToken, group, model, session, opts); a != nil {
		return a
	}
	if opts.AllowAPIKeyFallback {
		opts.ExcludeIDs = append([]string(nil), opts.ExcludeIDs...)
		healthy := opts
		healthy.ExcludeIDs = append([]string(nil), opts.ExcludeIDs...)
		for id, info := range s.pool.LabelIndex() {
			// A pool acquisition refreshes expiring OAuth synchronously. Waiting
			// behind a broken refresh proxy can consume the entire turn before
			// a ready Messages relay is tried. Keep refresh as a last resort.
			if provider == auth.ProviderAnthropic && info.Kind == auth.KindOAuth && !opts.APIKeyOnly {
				a := s.pool.FindByID(id)
				if a != nil && auth.NormalizeProvider(a.Provider) == provider {
					snapshot := a.Snapshot()
					if (!snapshot.ExpiresAt.IsZero() && time.Until(snapshot.ExpiresAt) < a.MinRefreshLeeway()) ||
						(snapshot.ExpiresAt.IsZero() && strings.HasPrefix(snapshot.LastFailureReason, "refresh transport:")) {
						healthy.ExcludeIDs = append(healthy.ExcludeIDs, id)
					}
				}
				continue
			}
			if info.Kind != auth.KindAPIKey {
				continue
			}
			a := s.pool.FindByID(id)
			if a == nil {
				continue
			}
			if a.IsModelRateLimited(apiKeyModelScope(model), time.Now()) || s.codexModelBlocked(a, model) {
				// Claude's final fallback is inspected by the forward loop to
				// preserve its model-specific Retry-After when all routes cool.
				if provider == auth.ProviderOpenAI {
					opts.ExcludeIDs = append(opts.ExcludeIDs, id)
				}
				healthy.ExcludeIDs = append(healthy.ExcludeIDs, id)
			} else if a.HealthState().State != auth.HealthHealthy {
				healthy.ExcludeIDs = append(healthy.ExcludeIDs, id)
			}
		}
		if a := s.pool.AcquireWithOptions(ctx, provider, clientToken, group, model, session, healthy); a != nil {
			return s.preferReliableCodexChannel(ctx, provider, clientToken, group, model, session, healthy, a)
		}
	}
	s.apiKeyHealthMu.Lock()
	due := make(map[string]bool)
	for a := range s.apiKeyRecovery {
		r := a.HealthState()
		if r.State == auth.HealthDisabled || r.State == auth.HealthHealthy || s.pool.FindByID(a.ID) != a {
			delete(s.apiKeyRecovery, a)
			continue
		}
		if r.Serving && !s.apiKeyProbes[a] && auth.NormalizeProvider(a.Provider) == provider && a.AcceptsModel(model) {
			due[a.ID] = true
		}
	}
	s.apiKeyHealthMu.Unlock()
	if len(due) > 0 {
		probeOpts := opts
		probeOpts.APIKeyOnly = true
		probeOpts.ExcludeIDs = append([]string(nil), opts.ExcludeIDs...)
		for id := range s.pool.LabelIndex() {
			if !due[id] {
				probeOpts.ExcludeIDs = append(probeOpts.ExcludeIDs, id)
			}
		}
		if a := s.pool.AcquireWithOptions(ctx, provider, clientToken, group, model, session, probeOpts); a != nil {
			return a
		}
	}
	a := s.pool.AcquireWithOptions(ctx, provider, clientToken, group, model, session, opts)
	return s.preferReliableCodexChannel(ctx, provider, clientToken, group, model, session, opts, a)
}

// ObserveCodexAPIKeyProbe receives only complete, accounted synthetic probe
// verdicts. They restore eligibility, not real-traffic success-rate samples.
// A result dispatched before newer traffic must not override its health state.
func (s *Server) ObserveCodexAPIKeyProbe(a *auth.Auth, model string, ok bool, started time.Time) {
	if a == nil || a.Kind != auth.KindAPIKey || auth.NormalizeProvider(a.Provider) != auth.ProviderOpenAI || model == "" || s.pool == nil {
		return
	}
	s.apiKeyHealthMu.Lock()
	defer s.apiKeyHealthMu.Unlock()
	if s.pool.FindByID(a.ID) != a || a.Snapshot().Disabled {
		return
	}
	s.codexQuality.mu.Lock()
	e := s.codexQuality.entries[codexQualityKey{a.ID, strings.ToLower(strings.TrimSpace(model))}]
	newer := e != nil && e.lastSeen.After(started)
	s.codexQuality.mu.Unlock()
	if newer {
		return
	}
	if !ok {
		// Preserve an existing longer/model-specific cooldown, including a
		// manual one. A lone synthetic failure warrants only a short pause.
		if !a.IsModelRateLimited(apiKeyModelScope(model), time.Now()) {
			a.MarkModelRateLimited(apiKeyModelScope(model), time.Now().Add(2*time.Minute))
		}
		return
	}
	r := a.HealthState()
	if r.State == auth.HealthHealthy || r.State == auth.HealthHardFailed || r.State == auth.HealthQuota || !started.After(r.LastFailure) {
		return
	}
	if s.apiKeyRecoveryEpoch == nil {
		s.apiKeyRecoveryEpoch = make(map[*auth.Auth]time.Time)
	}
	s.apiKeyRecoveryEpoch[a] = time.Now()
	a.MarkSuccess()
	delete(s.apiKeyRecovery, a)
}

// Bound one silent attempt, not an answer that is already streaming. The
// atomic state arbitrates commit vs timeout, so a racing timer cannot cancel
// a stream whose first content has already been committed.
func apiKeyAttemptContext(parent context.Context, budget time.Duration) (context.Context, func(), func()) {
	ctx, cancel := context.WithCancelCause(parent)
	var state atomic.Int32
	timer := time.AfterFunc(budget, func() {
		if state.CompareAndSwap(0, 1) {
			cancel(fmt.Errorf("API-key upstream produced no output within %s", budget))
		}
	})
	commit := func() {
		if state.CompareAndSwap(0, 2) {
			timer.Stop()
		}
	}
	return ctx, commit, func() { timer.Stop(); cancel(context.Canceled) }
}
