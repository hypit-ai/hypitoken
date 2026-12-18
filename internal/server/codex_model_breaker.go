package server

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/wjsoj/cc-core/auth"
)

// Runtime failures belong to the requested model, not to every capability
// behind a relay key. Operator disables and balance locks still live on Auth.
type codexBreakerKey struct {
	auth  *auth.Auth
	model string
}

type codexBreaker struct {
	failures                        int
	until, lastFailure, recoveredAt time.Time
	probing                         bool
	retryable                       bool
}

func modelBreakerKey(a *auth.Auth, model string) codexBreakerKey {
	return codexBreakerKey{a, strings.ToLower(strings.TrimSpace(model))}
}

func (s *Server) codexModelBlocked(a *auth.Auth, model string) bool {
	if a.Provider != auth.ProviderOpenAI {
		return false
	}
	s.apiKeyHealthMu.Lock()
	defer s.apiKeyHealthMu.Unlock()
	b := s.codexBreakers[modelBreakerKey(a, model)]
	return b != nil && (b.probing || time.Now().Before(b.until))
}

func (s *Server) reportCodexModelFault(a *auth.Auth, model string, status int, resetAt time.Time, started time.Time) {
	if a.Snapshot().Disabled {
		return
	}
	s.apiKeyHealthMu.Lock()
	defer s.apiKeyHealthMu.Unlock()
	if s.codexBreakers == nil {
		s.codexBreakers = make(map[codexBreakerKey]*codexBreaker)
	}
	k := modelBreakerKey(a, model)
	b := s.codexBreakers[k]
	if b == nil {
		b = &codexBreaker{}
		s.codexBreakers[k] = b
	}
	// A late failure from before recovery must not reopen the circuit.
	if started.Before(b.recoveredAt) {
		return
	}
	now := time.Now()
	b.failures++
	b.lastFailure = now
	// Temporary upstream failures are retried by waiting client requests.
	// Authentication/permission failures retain their longer isolation.
	b.retryable = status == 429 || status >= 500
	pause := 30 * time.Second * time.Duration(1<<min(b.failures-1, 5))
	if pause > 15*time.Minute {
		pause = 15 * time.Minute
	}
	if b.retryable {
		pause = time.Second * time.Duration(1<<min(b.failures-1, 3))
	}
	until := now.Add(pause)
	if resetAt.After(until) {
		until = resetAt
	}
	if until.After(b.until) {
		b.until = until
	}
	log.Warnf("codex model circuit: channel=%s model=%s status=%d failures=%d cooldown_until=%s", a.ID, k.model, status, b.failures, b.until.Format(time.RFC3339))
}

// Find a temporary failure that this client may retry. Re-enter the pool with
// a targeted selection so group schedules, model permissions and operator /
// balance disables remain authoritative. Never send a background request.
func (s *Server) codexDemandRetry(ctx context.Context, token, group, model, session string) (string, time.Duration) {
	type candidate struct {
		a    *auth.Auth
		wait time.Duration
	}
	var candidates []candidate
	s.apiKeyHealthMu.Lock()
	for key, b := range s.codexBreakers {
		if key.model != modelBreakerKey(nil, model).model || !b.retryable || b.failures == 0 {
			continue
		}
		wait := max(time.Duration(0), time.Until(b.until))
		if b.probing {
			wait = max(wait, 100*time.Millisecond)
		}
		candidates = append(candidates, candidate{key.auth, wait})
	}
	s.apiKeyHealthMu.Unlock()
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].wait < candidates[j].wait })
	index := s.pool.LabelIndex()
	for _, candidate := range candidates {
		a := candidate.a
		if s.pool.FindByID(a.ID) != a || a.Snapshot().Disabled || !a.HealthState().Serving || !a.AcceptsModel(model) || a.IsModelRateLimited(apiKeyModelScope(model), time.Now()) {
			continue
		}
		opts := auth.AcquireOptions{AllowAPIKeyFallback: true, APIKeyOnly: true}
		for id := range index {
			if id != a.ID {
				opts.ExcludeIDs = append(opts.ExcludeIDs, id)
			}
		}
		if selected := s.pool.AcquireWithOptions(ctx, auth.ProviderOpenAI, token, group, model, session, opts); selected == a {
			return a.ID, candidate.wait
		}
	}
	return "", 0
}

func (s *Server) recordCodexModelSuccess(a *auth.Auth, model string, started time.Time, probe bool) {
	if a.Snapshot().Disabled {
		return
	}
	s.apiKeyHealthMu.Lock()
	b := s.codexBreakers[modelBreakerKey(a, model)]
	if b != nil && (started.After(b.lastFailure) || (probe && b.probing)) {
		b.failures = 0
		b.until = time.Time{}
		b.recoveredAt = time.Now()
		log.Infof("codex model circuit recovered: channel=%s model=%s", a.ID, model)
	}
	s.apiKeyHealthMu.Unlock()
	// Preserve recovery of legacy channel-level states; new model failures
	// never modify these, and the legacy helper respects manual disables.
	s.recordAPIKeySuccess(a, started, probe)
}

// Admit one real request after a model cooldown. This never generates probes.
// A concurrent request for a different model has its own lease.
func (s *Server) beginAPIKeyModelAttemptState(a *auth.Auth, model string) (func(), time.Duration, bool) {
	if a.Provider != auth.ProviderOpenAI {
		return s.beginAPIKeyAttemptState(a)
	}
	globalRelease, wait, globalProbe := s.beginAPIKeyAttemptState(a)
	if globalRelease == nil {
		return nil, wait, globalProbe
	}
	s.apiKeyHealthMu.Lock()
	b := s.codexBreakers[modelBreakerKey(a, model)]
	if b == nil || b.failures == 0 {
		s.apiKeyHealthMu.Unlock()
		return globalRelease, 0, globalProbe
	}
	if b.probing || time.Now().Before(b.until) {
		wait = max(time.Second, time.Until(b.until))
		s.apiKeyHealthMu.Unlock()
		globalRelease()
		return nil, wait, false
	}
	b.probing = true
	s.apiKeyHealthMu.Unlock()
	return sync.OnceFunc(func() {
		s.apiKeyHealthMu.Lock()
		b.probing = false
		s.apiKeyHealthMu.Unlock()
		globalRelease()
	}), 0, true
}
