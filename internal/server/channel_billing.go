package server

import "github.com/wjsoj/cc-core/auth"

func (s *Server) claudeChannelMultiplier(a *auth.Auth) float64 {
	if a == nil || auth.NormalizeProvider(a.Provider) != auth.ProviderAnthropic {
		return 1
	}
	return s.cfg.ClaudeChannelMultiplier(a.ID)
}

// claudeBillingInfo adjusts a local copy only after a credential has served
// the request. Retries and advisor calls start from the original identity in
// the request context, so a channel discount cannot leak to a fallback or be
// compounded twice. Charge and the request log consume the same final rate.
func (s *Server) claudeBillingInfo(info SaaSTokenInfo, a *auth.Auth) SaaSTokenInfo {
	if factor := s.claudeChannelMultiplier(a); factor != 1 && s.saas != nil {
		info.ClaudeMultiplier = s.saas.MultiplierFor(info, auth.ProviderAnthropic) * factor
	}
	return info
}
