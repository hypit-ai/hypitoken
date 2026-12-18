package server

import (
	"context"
	"github.com/wjsoj/CPA-Claude/internal/config"
	"github.com/wjsoj/cc-core/auth"
	"testing"
	"time"
)

func TestCodexRandomRoutingSharesEligibleChannels(t *testing.T) {
	key := func(id, group string, order int) *auth.Auth {
		return &auth.Auth{ID: id, Kind: auth.KindAPIKey, Provider: auth.ProviderOpenAI, Group: group, Order: order, AllowedModels: []string{"gpt-6-astra"}}
	}
	a, b, c := key("a", "", -10), key("b", "", 0), key("c", "", 10)
	private, disabled, unsupported, limited, excluded := key("private", "tenant", -20), key("disabled", "", 0), key("unsupported", "", 0), key("limited", "", 0), key("excluded", "", 0)
	disabled.SetDisabled(true)
	unsupported.SetAllowedModels([]string{"gpt-6.1-sol"})
	limited.MarkModelRateLimited(apiKeyModelScope("gpt-6-astra"), time.Now().Add(time.Hour))
	s := &Server{cfg: &config.Config{OpenAIRandomRouting: true, OpenAIModelChannelPriority: map[string][]string{"gpt-6-astra": {"a"}}}, pool: auth.NewPool(nil, []*auth.Auth{a, b, c, private, disabled, unsupported, limited, excluded}, time.Minute, false, "")}
	counts := map[string]int{}
	for i := 0; i < 600; i++ {
		got := s.acquireWithAPIKeyRecovery(context.Background(), auth.ProviderOpenAI, "client", "", "gpt-6-astra", "session", auth.AcquireOptions{AllowAPIKeyFallback: true, APIKeyOnly: true, ExcludeIDs: []string{"excluded"}})
		if got == nil {
			t.Fatal("no route")
		}
		counts[got.ID]++
	}
	for _, id := range []string{"a", "b", "c"} {
		if counts[id] < 100 || counts[id] > 300 {
			t.Fatalf("biased distribution: %v", counts)
		}
	}
	if len(counts) != 3 {
		t.Fatalf("ineligible channel selected: %v", counts)
	}
}
