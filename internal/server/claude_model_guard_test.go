package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wjsoj/CPA-Claude/internal/config"
	"github.com/wjsoj/cc-core/auth"
	"github.com/wjsoj/cc-core/clienttoken"
)

func TestClaudeUnknownModelForwardReturnsNative404(t *testing.T) {
	key := &auth.Auth{ID: "limited", Kind: auth.KindAPIKey, Provider: auth.ProviderAnthropic, AllowedModels: []string{"claude-sonnet-5"}}
	foreign := &auth.Auth{ID: "foreign", Kind: auth.KindAPIKey, Provider: auth.ProviderAnthropic, Group: "private"}
	s := &Server{cfg: &config.Config{}, tokens: clienttoken.OpenInMemory(), pool: auth.NewPool(nil, []*auth.Auth{key, foreign}, time.Minute, false, "")}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-5-5","messages":[],"stream":true}`))
	c.Set("client_token", "test-token")
	s.handleMessages(c)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var body struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Type != "error" || body.Error.Type != "not_found_error" {
		t.Fatalf("unexpected error: %s", w.Body.String())
	}
	if strings.Contains(body.Error.Message, "private") || strings.Contains(body.Error.Message, "limited") {
		t.Fatal("credential details exposed")
	}
	if w.Header().Get("Retry-After") != "" {
		t.Fatal("model absence must not suggest retrying")
	}
}

func TestClaudeCooldownForwardRemains503(t *testing.T) {
	oauth := &auth.Auth{ID: "paused", Kind: auth.KindOAuth, Provider: auth.ProviderAnthropic, ExpiresAt: time.Now().Add(time.Hour)}
	oauth.MarkQuotaExceeded(time.Now().Add(time.Hour))
	s := &Server{cfg: &config.Config{}, tokens: clienttoken.OpenInMemory(), pool: auth.NewPool([]*auth.Auth{oauth}, nil, time.Minute, false, "")}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-5","messages":[]}`))
	c.Set("client_token", "test-token")
	s.handleMessages(c)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("cooldown status = %d, body = %s", w.Code, w.Body.String())
	}
}

func TestClaudeModelGuardPreservesUnknownCapabilitiesAndOtherProviders(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     auth.Kind
		allowed  []string
		provider string
	}{
		{"wildcard", auth.KindAPIKey, nil, auth.ProviderAnthropic},
		{"oauth", auth.KindOAuth, nil, auth.ProviderAnthropic},
		{"codex-route", auth.KindAPIKey, []string{"claude-sonnet-5"}, auth.ProviderOpenAI},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &auth.Auth{ID: "credential", Kind: tc.kind, Provider: auth.ProviderAnthropic, AllowedModels: tc.allowed}
			s := &Server{pool: auth.NewPool(nil, []*auth.Auth{a}, time.Minute, false, "")}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			if s.rejectUnsupportedClaudeModel(c, tc.provider, "claude-sonnet-5-5", nil) {
				t.Fatal("unknown capability or non-Claude route rejected")
			}
			if c.Writer.Written() {
				t.Fatal("guard committed a response")
			}
		})
	}
}

func TestClaudeModelGuardUsesTokenSecondaryGroup(t *testing.T) {
	key := &auth.Auth{ID: "backup", Kind: auth.KindAPIKey, Provider: auth.ProviderAnthropic, Group: "backup", AllowedModels: []string{"claude-sonnet-5"}}
	tokens := clienttoken.OpenInMemory()
	if err := tokens.Add(clienttoken.Token{Token: "group-token", Groups: []string{"primary", "backup"}}); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: &config.Config{}, tokens: tokens, pool: auth.NewPool(nil, []*auth.Auth{key}, time.Minute, false, "")}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-5-5","messages":[]}`))
	c.Set("client_token", "group-token")
	s.handleMessages(c)
	if w.Code != http.StatusNotFound {
		t.Fatalf("secondary-group capability was ignored: status = %d, body = %s", w.Code, w.Body.String())
	}
}
