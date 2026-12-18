package server

import (
	"context"
	"slices"
	"time"

	"github.com/wjsoj/cc-core/auth"
)

// Set only after SaaS authentication; never trust request headers for identity.
type routingUserIDKey struct{}

// Reuse the pool's group, model, disable, capacity and exclusion gates. This
// changes preference only: a failed/unavailable preferred channel returns nil
// and the caller continues its existing routing and real-request retry flow.
func (s *Server) acquireUserPreferredChannel(ctx context.Context, provider, token, group, model, session string, opts auth.AcquireOptions) *auth.Auth {
	if provider != auth.ProviderOpenAI || !opts.AllowAPIKeyFallback || ctx.Err() != nil {
		return nil
	}
	userID, _ := ctx.Value(routingUserIDKey{}).(int64)
	policy := s.cfg.UserRoutingPolicy(userID)
	if policy == nil {
		return nil
	}
	for _, id := range policy.OpenAIChannelPriority {
		if slices.Contains(opts.ExcludeIDs, id) {
			continue
		}
		a := s.pool.FindByID(id)
		if a == nil || a.Kind != auth.KindAPIKey || auth.NormalizeProvider(a.Provider) != provider || !a.AcceptsModel(model) || a.HealthState().State != auth.HealthHealthy || a.IsModelRateLimited(apiKeyModelScope(model), time.Now()) || s.codexModelBlocked(a, model) {
			continue
		}
		preferred := opts
		preferred.APIKeyOnly = true
		preferred.ExcludeIDs = append([]string(nil), opts.ExcludeIDs...)
		for other := range s.pool.LabelIndex() {
			if other != id {
				preferred.ExcludeIDs = append(preferred.ExcludeIDs, other)
			}
		}
		if chosen := s.pool.AcquireWithOptions(ctx, provider, token, group, model, session, preferred); chosen != nil && chosen.HealthState().State == auth.HealthHealthy {
			return chosen
		}
	}
	return nil
}
