package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wjsoj/CPA-Claude/internal/config"
	"github.com/wjsoj/cc-core/auth"
	"github.com/wjsoj/cc-core/usage"
)

func userRoutingFixture() (*Server, *auth.Auth, *auth.Auth) {
	a, b := codexAPIKeyCred("station"), codexAPIKeyCred("deep")
	s := codexAPIKeyTestServer("")
	s.cfg.UserRoutingPolicies = []config.UserRoutingPolicy{{Name: "dedicated", UserIDs: []int64{93}, OpenAIChannelPriority: []string{"station"}}}
	s.cfg.OpenAIModelChannelPriority = map[string][]string{"gpt-6.1-sol": {"deep", "station"}}
	s.pool = auth.NewPool(nil, []*auth.Auth{a, b}, time.Minute, false, "")
	return s, a, b
}

func TestUserRoutingPriorityEligibilityAndRecovery(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alter func(*Server, *auth.Auth, *auth.AcquireOptions)
		want  string
	}{
		{"preferred", func(*Server, *auth.Auth, *auth.AcquireOptions) {}, "station"},
		{"random default", func(s *Server, _ *auth.Auth, _ *auth.AcquireOptions) { s.cfg.OpenAIRandomRouting = true }, "station"},
		{"disabled", func(_ *Server, a *auth.Auth, _ *auth.AcquireOptions) { a.SetDisabled(true) }, "deep"},
		{"model unsupported", func(_ *Server, a *auth.Auth, _ *auth.AcquireOptions) { a.SetAllowedModels([]string{"another-model"}) }, "deep"},
		{"cooldown", func(_ *Server, a *auth.Auth, _ *auth.AcquireOptions) {
			a.MarkModelRateLimited(apiKeyModelScope("gpt-6.1-sol"), time.Now().Add(time.Hour))
		}, "deep"},
		{"breaker", func(s *Server, a *auth.Auth, _ *auth.AcquireOptions) {
			s.reportCodexModelFault(a, "gpt-6.1-sol", 503, time.Now().Add(time.Hour), time.Now())
		}, "deep"},
		{"request excluded", func(_ *Server, _ *auth.Auth, o *auth.AcquireOptions) { o.ExcludeIDs = []string{"station"} }, "deep"},
		{"private credential", func(_ *Server, a *auth.Auth, _ *auth.AcquireOptions) { a.Group = "another-customer" }, "deep"},
		{"missing channel", func(s *Server, _ *auth.Auth, _ *auth.AcquireOptions) {
			s.cfg.UserRoutingPolicies[0].OpenAIChannelPriority = []string{"missing"}
		}, "deep"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, a, _ := userRoutingFixture()
			opts := auth.AcquireOptions{AllowAPIKeyFallback: true, APIKeyOnly: true}
			tc.alter(s, a, &opts)
			ctx := context.WithValue(context.Background(), routingUserIDKey{}, int64(93))
			s.codexClientAffinity.remember("client", "", "gpt-6.1-sol", "deep", time.Now())
			got := s.acquireWithAPIKeyRecovery(ctx, auth.ProviderOpenAI, "client", "", "gpt-6.1-sol", "session", opts)
			if got == nil || got.ID != tc.want {
				t.Fatalf("want %s got %v", tc.want, got)
			}
		})
	}
	s, a, _ := userRoutingFixture()
	ctx := context.WithValue(context.Background(), routingUserIDKey{}, int64(93))
	opts := auth.AcquireOptions{AllowAPIKeyFallback: true, APIKeyOnly: true}
	a.SetDisabled(true)
	if got := s.acquireWithAPIKeyRecovery(ctx, auth.ProviderOpenAI, "client", "", "gpt-6.1-sol", "session", opts); got == nil || got.ID != "deep" {
		t.Fatal("missing failover")
	}
	a.SetDisabled(false)
	if got := s.acquireWithAPIKeyRecovery(ctx, auth.ProviderOpenAI, "client", "", "gpt-6.1-sol", "session", opts); got == nil || got.ID != "station" {
		t.Fatal("did not return to recovered preference")
	}
	if got := s.acquireUserPreferredChannel(ctx, auth.ProviderAnthropic, "client", "", "claude-opus-4-6", "session", opts); got != nil {
		t.Fatal("changed Claude routing")
	}
	if got := s.acquireUserPreferredChannel(ctx, auth.ProviderOpenAI, "client", "", "gpt-6.1-sol", "session", auth.AcquireOptions{}); got != nil {
		t.Fatal("bypassed API-key gate")
	}
}

type userRoutingSaaS struct{ SaaSAdapter }

func (userRoutingSaaS) LookupCtx(_ context.Context, token string) (SaaSTokenInfo, bool, error) {
	id := int64(93)
	if token == "other" {
		id = 94
	}
	return SaaSTokenInfo{UserID: id, TokenID: 1, Name: "fixture"}, true, nil
}
func (userRoutingSaaS) Charge(_ context.Context, _ SaaSTokenInfo, _, _ string, _ usage.Counts, cost float64) (float64, error) {
	return cost, nil
}
func (userRoutingSaaS) MultiplierFor(SaaSTokenInfo, string) float64 { return 1 }

// Real auth middleware and forwarding loop, with local mock upstreams only.
func TestUserRoutingAuthenticatedTokensAndHTTPFailover(t *testing.T) {
	s, a, b := userRoutingFixture()
	s.saas = userRoutingSaaS{}
	var fail atomic.Bool
	var stationHits, deepHits atomic.Int32
	serve := func(hits *atomic.Int32, station bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if station && fail.Load() {
				w.WriteHeader(503)
				io.WriteString(w, `{"error":{"message":"temporarily unavailable"}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"resp_ok","status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":2}}`)
		}))
	}
	one, two := serve(&stationHits, true), serve(&deepHits, false)
	defer one.Close()
	defer two.Close()
	a.BaseURL, b.BaseURL = one.URL, two.URL
	body := []byte(`{"model":"gpt-6.1-sol","input":"fixture"}`)
	r := gin.New()
	r.POST("/v1/responses", s.clientAuth(), func(c *gin.Context) {
		s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-6.1-sol", c.GetString("client_token"), "", "fixture", "session", body, false, time.Now())
	})
	send := func(token string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-User-ID", "93")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("HTTP %d: %s", w.Code, w.Body.String())
		}
	}
	send("existing-token")
	send("new-token")
	if stationHits.Load() != 2 || deepHits.Load() != 0 {
		t.Fatal("account policy did not cover both tokens")
	}
	send("other")
	if stationHits.Load() != 2 || deepHits.Load() != 1 {
		t.Fatal("policy leaked to other account or trusted spoofed header")
	}
	fail.Store(true)
	send("existing-token")
	if stationHits.Load() != 3 || deepHits.Load() != 2 {
		t.Fatalf("failed preference did not fall back: station=%d deep=%d", stationHits.Load(), deepHits.Load())
	}
}
