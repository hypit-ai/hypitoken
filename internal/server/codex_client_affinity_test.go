package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/wjsoj/cc-core/auth"
)

func TestCodexClientAffinitySuccessAndFailover(t *testing.T) {
	hits := map[string]int{}
	serve := func(id string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits[id]++
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"resp_ok","status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":2}}`)
		}))
	}
	one, two := serve("a"), serve("b")
	defer one.Close()
	defer two.Close()
	a, b := codexAPIKeyCred("a"), codexAPIKeyCred("b")
	a.BaseURL = one.URL
	b.BaseURL = two.URL
	s := codexAPIKeyTestServer("")
	s.cfg.OpenAIRandomRouting = true
	s.pool = auth.NewPool(nil, []*auth.Auth{a, b}, time.Minute, false, "")
	body := []byte(`{"model":"gpt-6.1-sol","input":"hello"}`)
	send := func(session string) {
		c, w := newCodexContext(t, "/v1/responses", body)
		s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-6.1-sol", "same-client", "", "client", session, body, false, time.Now())
		if w.Code != 200 {
			t.Fatalf("status %d", w.Code)
		}
	}
	send("first")
	preferred := s.codexClientAffinity.preferred("same-client", "", "gpt-6.1-sol", time.Now())
	if preferred == "" {
		t.Fatal("successful response did not bind client")
	}
	for i := 0; i < 20; i++ {
		send(fmt.Sprint(i))
	}
	if hits[preferred] != 21 {
		t.Fatalf("client rotated despite healthy channel: %v", hits)
	}
	old := a
	other := "b"
	if preferred == "b" {
		old = b
		other = "a"
	}
	old.SetDisabled(true)
	send("after-disable")
	if s.codexClientAffinity.preferred("same-client", "", "gpt-6.1-sol", time.Now()) != other {
		t.Fatal("successful failover did not replace binding")
	}
	old.SetDisabled(false)
	for i := 0; i < 10; i++ {
		send("recovered")
	}
	if hits[preferred] != 21 || hits[other] != 11 {
		t.Fatalf("failed over then bounced back: %v", hits)
	}
}

func TestCodexClientAffinityEligibility(t *testing.T) {
	a, b := codexAPIKeyCred("a"), codexAPIKeyCred("b")
	s := codexAPIKeyTestServer("")
	s.cfg.OpenAIRandomRouting = true
	s.pool = auth.NewPool(nil, []*auth.Auth{a, b}, time.Minute, false, "")
	s.codexClientAffinity.remember("client", "", "gpt-6.1-sol", "a", time.Now())
	opts := auth.AcquireOptions{AllowAPIKeyFallback: true, APIKeyOnly: true, ExcludeIDs: []string{"a"}}
	if got := s.acquireWithAPIKeyRecovery(context.Background(), auth.ProviderOpenAI, "client", "", "gpt-6.1-sol", "session", opts); got == nil || got.ID != "b" {
		t.Fatal("affinity bypassed request exclusion")
	}
	opts.ExcludeIDs = nil
	a.MarkModelRateLimited(apiKeyModelScope("gpt-6.1-sol"), time.Now().Add(time.Hour))
	if got := s.acquireWithAPIKeyRecovery(context.Background(), auth.ProviderOpenAI, "client", "", "gpt-6.1-sol", "session", opts); got == nil || got.ID != "b" {
		t.Fatal("affinity bypassed cooldown")
	}
}

func TestCodexClientAffinityScopeExpiryAndConcurrency(t *testing.T) {
	var a codexClientAffinity
	now := time.Now()
	a.remember("token", "group", "model", "a", now)
	for _, key := range [][3]string{{"other", "group", "model"}, {"token", "other", "model"}, {"token", "group", "other"}, {"", "group", "model"}} {
		if a.preferred(key[0], key[1], key[2], now) != "" {
			t.Fatal("crossed client/group/model boundary")
		}
	}
	if a.preferred("token", "group", "model", now.Add(25*time.Hour)) != "" {
		t.Fatal("expired entry kept")
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				a.remember("token", "group", "model", "a", now)
				a.preferred("token", "group", "model", now)
			}
		}()
	}
	wg.Wait()
}

func TestCodexExplicitPriorityOverridesFallbackAffinity(t *testing.T) {
	a, b := codexAPIKeyCred("primary"), codexAPIKeyCred("backup")
	s := codexAPIKeyTestServer("")
	s.cfg.OpenAIModelChannelPriority = map[string][]string{"gpt-6.1-sol": {"primary", "backup"}}
	s.pool = auth.NewPool(nil, []*auth.Auth{a, b}, time.Minute, false, "")
	s.codexClientAffinity.remember("client", "", "gpt-6.1-sol", "backup", time.Now())
	opts := auth.AcquireOptions{AllowAPIKeyFallback: true, APIKeyOnly: true}
	check := func(want string) {
		t.Helper()
		got := s.acquireWithAPIKeyRecovery(context.Background(), auth.ProviderOpenAI, "client", "", "gpt-6.1-sol", "session", opts)
		if got == nil || got.ID != want {
			t.Fatalf("want %s, got %v", want, got)
		}
	}
	check("primary")
	opts.ExcludeIDs = []string{"primary"}
	check("backup")
	opts.ExcludeIDs = nil
	a.SetDisabled(true)
	check("backup")
	a.SetDisabled(false)
	a.MarkModelRateLimited(apiKeyModelScope("gpt-6.1-sol"), time.Now().Add(time.Hour))
	check("backup")
	a.MarkModelRateLimited(apiKeyModelScope("gpt-6.1-sol"), time.Now().Add(-time.Second))
	check("primary")
}
