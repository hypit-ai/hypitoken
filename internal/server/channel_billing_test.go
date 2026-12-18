package server

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/wjsoj/cc-core/auth"
	"github.com/wjsoj/cc-core/pricing"
	"github.com/wjsoj/cc-core/requestlog"
	"github.com/wjsoj/cc-core/usage"
)

type channelChargeSpy struct {
	SaaSAdapter
	calls int
	total float64
}

func (*channelChargeSpy) MultiplierFor(info SaaSTokenInfo, provider string) float64 {
	if provider == auth.ProviderOpenAI {
		return .05
	}
	if info.ClaudeMultiplier > 0 {
		return info.ClaudeMultiplier
	}
	return .3
}

func (s *channelChargeSpy) Charge(_ context.Context, info SaaSTokenInfo, provider, _ string, _ usage.Counts, official float64) (float64, error) {
	billed := official * s.MultiplierFor(info, provider)
	s.calls++
	s.total += billed
	return billed, nil
}

// Exercise streaming and JSON settlement, advisor sub-calls, the request
// ledger, and multiple user rates through the actual API-key forwarding path.
func TestClaudeChannelBillingStacksOnUserRate(t *testing.T) {
	const model = "claude-haiku-4-5-20251001"
	const observed = `{"input_tokens":1000,"output_tokens":100,"iterations":[{"type":"advisor_message","model":"claude-opus-5-5","input_tokens":2000,"output_tokens":200}]}`
	for _, stream := range []bool{false, true} {
		for _, rate := range []float64{0, .4} {
			for _, discounted := range []bool{false, true} {
				t.Run(fmt.Sprintf("stream=%t/user=%g/channel=%t", stream, rate, discounted), func(t *testing.T) {
					up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						if stream {
							w.Header().Set("Content-Type", "text/event-stream")
							fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_test\",\"type\":\"message\",\"role\":\"assistant\",\"model\":%q,\"usage\":%s}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"OK\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", model, observed)
						} else {
							w.Header().Set("Content-Type", "application/json")
							fmt.Fprintf(w, `{"id":"msg_test","type":"message","role":"assistant","model":%q,"content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","usage":%s}`, model, observed)
						}
					}))
					defer up.Close()
					a := apiKeyTestCred("ordinary")
					if discounted {
						a.ID = "claude-2"
					}
					s := newDoForwardTestServer(t, up.URL, a)
					s.cfg.ClaudeChannelMultipliers = map[string]float64{"claude-2": .2}
					s.pricing = pricing.NewCatalog(pricing.Config{})
					s.usage = usage.OpenInMemory()
					spy := &channelChargeSpy{}
					s.saas = spy
					dir := t.TempDir()
					var err error
					s.reqLog, err = requestlog.Open(dir, 0)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(s.reqLog.Close)
					c, w := newMessagesContext(t, haikuBody)
					info := SaaSTokenInfo{TokenID: 1, UserID: 1, ClaudeMultiplier: rate}
					c.Set("saas_info", info)
					retry, done, _ := s.doForwardAnthropicAPIKey(c, a, "/v1/messages", haikuBody, stream, model, "billing-test", "test", time.Now(), 1)
					if retry || !done || w.Code != 200 || spy.calls != 2 {
						t.Fatalf("settlement failed: retry=%t done=%t http=%d charges=%d", retry, done, w.Code, spy.calls)
					}
					original, _ := saasInfoFrom(c)
					if original.ClaudeMultiplier != rate {
						t.Fatal("channel rate mutated the original user identity")
					}
					wantRate := spy.MultiplierFor(info, auth.ProviderAnthropic)
					if discounted {
						wantRate *= .2
					}
					s.reqLog.Close()
					rows, err := requestlog.Query(requestlog.Filter{Dir: dir})
					if err != nil || len(rows.Entries) != 2 {
						t.Fatalf("request rows: %v %+v", err, rows)
					}
					var logged float64
					for _, row := range rows.Entries {
						if row.CostUSD <= 0 || math.Abs(row.Multiplier-wantRate) > 1e-12 || math.Abs(row.BilledUSD-row.CostUSD*wantRate) > 1e-12 {
							t.Fatalf("wrong main/advisor rate: %+v want multiplier=%g", row, wantRate)
						}
						logged += row.BilledUSD
					}
					if math.Abs(logged-spy.total) > 1e-12 || math.Abs(s.usage.WeeklyCostUSD("billing-test")-spy.total) > 1e-12 {
						t.Fatal("request logs, client ledger, and wallet disagree")
					}
					// A fallback gets the untouched user rate, and the Claude
					// channel setting cannot alter Codex billing.
					fallback := s.claudeBillingInfo(original, apiKeyTestCred("fallback"))
					codex := &auth.Auth{ID: "claude-2", Provider: auth.ProviderOpenAI}
					if fallback.ClaudeMultiplier != rate || s.claudeChannelMultiplier(codex) != 1 {
						t.Fatal("discount leaked to a different serving channel/provider")
					}
				})
			}
		}
	}
}
