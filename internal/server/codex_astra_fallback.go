package server

import (
	"time"

	"github.com/wjsoj/cc-core/auth"
)

const (
	codexTemporaryFaultKey  = "codex_temporary_fault"
	codexReserveFallbackKey = "codex_reserve_fallback"
)

// This is only a timing hint. Selection still runs through the pool with
// the original request's group, model, capacity and transport exclusions.
func (s *Server) astraBackupReady(primary *auth.Auth, model string) bool {
	if s.cfg == nil || s.cfg.OpenAIRandomRouting || (model != "gpt-6.2-astra" && model != "gpt-6.3-astra") {
		return false
	}
	ids := s.cfg.OpenAIModelChannelPriority[model]
	if len(ids) < 2 || ids[0] != primary.ID {
		return false
	}
	for _, id := range ids[1:] {
		b := s.pool.FindByID(id)
		if b != nil && b != primary && b.Provider == auth.ProviderOpenAI && b.Kind == auth.KindAPIKey &&
			b.GroupName() == primary.GroupName() && !b.Snapshot().Disabled && b.HealthState().Serving &&
			b.AcceptsModel(model) && !b.IsModelRateLimited(apiKeyModelScope(model), time.Now()) && !s.codexModelBlocked(b, model) {
			return true
		}
	}
	return false
}
