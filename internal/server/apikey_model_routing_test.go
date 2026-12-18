package server

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/wjsoj/CPA-Claude/internal/config"
	"github.com/wjsoj/cc-core/auth"
	"github.com/wjsoj/cc-core/requestlog"
)

func TestConfiguredAPIKeyModelUsesLocalAllowlistsWithoutProbing(t *testing.T) {
	a := &auth.Auth{ID: "relay", Kind: auth.KindAPIKey, Provider: auth.ProviderOpenAI, AllowedModels: []string{"gpt-6-sol"}}
	oauth := &auth.Auth{ID: "oauth", Kind: auth.KindOAuth, Provider: auth.ProviderOpenAI}
	s := &Server{cfg: &config.Config{OpenAIAPIKeyOnlyModels: []string{"gpt-6-sol", "gpt-6-luna"}}, pool: auth.NewPool([]*auth.Auth{oauth}, []*auth.Auth{a}, time.Minute, false, "")}
	if route := s.guardCodexModel("gpt-6-sol"); !route.apiKeyOnly || route.reject != nil {
		t.Fatal("verified model did not route to API keys")
	}
	if route := s.guardCodexModel("gpt-6-luna"); route.reject == nil || route.reject.Status != 503 {
		t.Fatal("unsupported model did not fail immediately")
	}
	if !s.codexModels.lastAttempt.IsZero() {
		t.Fatal("configured model triggered a model-list probe")
	}
	a.SetAllowedModels([]string{"gpt-6-luna"})
	if route := s.guardCodexModel("gpt-6-luna"); !route.apiKeyOnly || route.reject != nil {
		t.Fatal("manual allowlist change did not take effect immediately")
	}
	a.SetDisabled(true)
	if route := s.guardCodexModel("gpt-6-luna"); route.reject == nil {
		t.Fatal("disabled channel was considered available")
	}
}

// Seed real attempt outcomes, including failures hidden by successful failover.
func seedCodexQuality(q *codexModelQuality, id, model string, good, bad int, at time.Time) {
	for i := 0; i < good+bad; i++ {
		r := requestlog.Record{Provider: auth.ProviderOpenAI, AuthKind: "apikey", AuthID: id, Model: model, Status: 200, Input: 10, Output: 1}
		if i >= good {
			r.Status, r.Error, r.AttemptOnly = 502, "upstream failure", true
		}
		q.observe(r, at)
	}
}

func TestCodexQualitySeparatesModelsAndExpires(t *testing.T) {
	now := time.Unix(1800000000, 0)
	q := &codexModelQuality{}
	seedCodexQuality(q, "first", "sol", 10, 10, now)
	seedCodexQuality(q, "second", "sol", 100, 0, now)
	seedCodexQuality(q, "first", "astra", 100, 0, now)
	seedCodexQuality(q, "second", "astra", 0, 20, now)
	ids := []string{"first", "second"}
	if got := q.choose("sol", "", "first", ids, now); got != "second" {
		t.Fatalf("sol chose %s", got)
	}
	if got := q.choose("astra", "", "first", ids, now); got != "first" {
		t.Fatalf("astra inherited another model's failures: %s", got)
	}
	if got := q.choose("sol", "", "first", ids, now.Add(16*time.Minute)); got != "first" {
		t.Fatalf("expired history still biased routing: %s", got)
	}
	seedCodexQuality(q, "second", "fresh", 1, 0, now)
	if got := q.choose("fresh", "", "first", ids, now); got != "first" {
		t.Fatalf("one sample displaced the configured order: %s", got)
	}
}

func TestCodexQualityIgnoresLocalFailuresAndCountsBroken200(t *testing.T) {
	q := &codexModelQuality{}
	now := time.Now()
	for _, r := range []requestlog.Record{
		{Status: 499, Error: "client canceled"},
		{Status: 200, Error: "client canceled"},
		{Status: 400, Error: "invalid request"},
		{Status: 403, Error: "upstream browser policy rejection"},
		{Status: 200, Error: "billing dropped"},
	} {
		r.Provider, r.AuthKind, r.AuthID, r.Model = auth.ProviderOpenAI, "apikey", "a", "sol"
		q.observe(r, now)
	}
	if len(q.entries) != 0 {
		t.Fatal("neutral outcomes changed channel quality")
	}
	for _, err := range []string{"missing usage", "stream truncated before terminal event", ""} {
		q.observe(requestlog.Record{Provider: auth.ProviderOpenAI, AuthKind: "apikey", AuthID: "a", Model: "sol", Status: 200, Error: err}, now)
	}
	_, n := q.entries[codexQualityKey{"a", "sol"}].score(now)
	if n != 3 {
		t.Fatalf("broken HTTP 200 outcomes not counted: %d", n)
	}
	q.observe(requestlog.Record{Provider: auth.ProviderOpenAI, AuthKind: "apikey", AuthID: "a", Model: "sol", Status: 502, Error: "context canceled", AttemptOnly: true}, now)
	_, n = q.entries[codexQualityKey{"a", "sol"}].score(now)
	if n != 4 {
		t.Fatal("gateway timeout was mistaken for client cancellation")
	}
	// Recording must work even when disk request logging is disabled.
	s := &Server{}
	s.emitCodexAttempt(requestlog.Record{Provider: auth.ProviderOpenAI, AuthKind: "apikey", AuthID: "a", Model: "sol", Status: 200, Input: 1, Output: 1})
	_, n = s.codexQuality.entries[codexQualityKey{"a", "sol"}].score(now)
	if n != 1 {
		t.Fatal("in-memory quality depends on request-log writer")
	}
}

func TestCodexQualityRecoveryProbeBudget(t *testing.T) {
	q := &codexModelQuality{}
	now := time.Unix(1800000000, 0)
	seedCodexQuality(q, "bad", "sol", 0, 20, now)
	seedCodexQuality(q, "good", "sol", 100, 0, now)
	ids := []string{"bad", "good"}
	trials := 0
	for i := 0; i < 100; i++ {
		if q.choose("sol", "", "bad", ids, now) == "bad" {
			trials++
		}
	}
	if trials != 1 {
		t.Fatalf("want one recovery trial in a minute, got %d", trials)
	}
	// Enough new verified responses restore the channel without a manual reset.
	seedCodexQuality(q, "bad", "sol", 600, 0, now)
	if got := q.choose("sol", "", "bad", ids, now); got != "bad" {
		t.Fatal("recovered channel remains displaced")
	}
}

func TestCodexQualitySelectionPreservesRoutingBoundaries(t *testing.T) {
	makeKey := func(id, group string) *auth.Auth {
		return &auth.Auth{ID: id, Kind: auth.KindAPIKey, Provider: auth.ProviderOpenAI, Group: group, AllowedModels: []string{"gpt-6-sol", "gpt-6-astra"}}
	}
	first, second, private := makeKey("first", ""), makeKey("second", ""), makeKey("private", "tenant")
	s := &Server{pool: auth.NewPool(nil, []*auth.Auth{first, second, private}, time.Minute, false, "")}
	now := time.Now()
	seedCodexQuality(&s.codexQuality, "first", "gpt-6-sol", 10, 10, now)
	seedCodexQuality(&s.codexQuality, "second", "gpt-6-sol", 100, 0, now)
	seedCodexQuality(&s.codexQuality, "private", "gpt-6-sol", 1000, 0, now)
	opts := auth.AcquireOptions{AllowAPIKeyFallback: true, APIKeyOnly: true}
	pick := func(group, model string, o auth.AcquireOptions) *auth.Auth {
		return s.acquireWithAPIKeyRecovery(context.Background(), auth.ProviderOpenAI, "client", group, model, "session", o)
	}
	if got := pick("", "gpt-6-sol", opts); got != second {
		t.Fatalf("did not prefer reliable public channel: %v", got)
	}
	if got := pick("tenant", "gpt-6-sol", opts); got != private {
		t.Fatal("quality routing crossed the dedicated group boundary")
	}
	if got := pick("", "gpt-6-astra", opts); got != first {
		t.Fatal("sol quality affected astra")
	}
	excluded := opts
	excluded.ExcludeIDs = []string{"second"}
	if got := pick("", "gpt-6-sol", excluded); got != first {
		t.Fatal("retried an excluded channel")
	}
	second.SetDisabled(true)
	if got := pick("", "gpt-6-sol", opts); got != first {
		t.Fatal("selected disabled channel")
	}
	second.SetDisabled(false)
	second.MarkModelRateLimited(apiKeyModelScope("gpt-6-sol"), now.Add(time.Minute))
	if got := pick("", "gpt-6-sol", opts); got != first {
		t.Fatal("selected model-cooled channel")
	}
	second.ClearQuota()
	second.SetAllowedModels([]string{"gpt-6-astra"})
	if got := pick("", "gpt-6-sol", opts); got != first {
		t.Fatal("bypassed model allowlist")
	}
	if got := pick("", "gpt-6-sol", auth.AcquireOptions{}); got != nil {
		t.Fatal("bypassed API-key opt-in")
	}
}

func TestCodexModelChannelPriorityPreservesFallbackAndIsolation(t *testing.T) {
	key := func(id, group string, order int) *auth.Auth {
		return &auth.Auth{ID: id, Kind: auth.KindAPIKey, Provider: auth.ProviderOpenAI, Group: group, Order: order, AllowedModels: []string{"gpt-6-astra", "gpt-6.1-sol"}}
	}
	deep, primary, backup, private := key("deep", "", -3), key("primary", "", 0), key("backup", "", 1), key("private", "tenant", -4)
	s := &Server{cfg: &config.Config{OpenAIModelChannelPriority: map[string][]string{"gpt-6-astra": {"private", "primary", "backup"}}}, pool: auth.NewPool(nil, []*auth.Auth{deep, primary, backup, private}, time.Minute, false, "")}
	seedCodexQuality(&s.codexQuality, "deep", "gpt-6-astra", 100, 0, time.Now())
	seedCodexQuality(&s.codexQuality, "primary", "gpt-6-astra", 0, 20, time.Now())
	pick := func(model string, excluded ...string) *auth.Auth {
		return s.acquireWithAPIKeyRecovery(context.Background(), auth.ProviderOpenAI, "client", "", model, "session", auth.AcquireOptions{AllowAPIKeyFallback: true, APIKeyOnly: true, ExcludeIDs: excluded})
	}
	if got := pick("gpt-6-astra"); got != primary {
		t.Fatal("explicit model priority did not override quality, or crossed group boundary")
	}
	if got := pick("gpt-6.1-sol"); got != deep {
		t.Fatal("Astra preference changed another model")
	}
	if got := pick("gpt-6-astra", "primary"); got != backup {
		t.Fatal("retry did not use the next preferred channel")
	}
	primary.SetDisabled(true)
	if got := pick("gpt-6-astra"); got != backup {
		t.Fatal("disabled preferred channel was used")
	}
	backup.MarkModelRateLimited(apiKeyModelScope("gpt-6-astra"), time.Now().Add(time.Minute))
	if got := pick("gpt-6-astra"); got != deep {
		t.Fatal("normal fallback was lost when preferred channels were unavailable")
	}
	primary.SetDisabled(false)
	primary.SetAllowedModels([]string{"gpt-6.1-sol"})
	if got := pick("gpt-6-astra"); got != deep {
		t.Fatal("priority bypassed the model allowlist")
	}
}

func TestCodexQualityConcurrentObservationsAndSelection(t *testing.T) {
	q := &codexModelQuality{}
	now := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			seedCodexQuality(q, "a", "sol", 10, 1, now)
			q.choose("sol", "", "a", []string{"a", "b"}, now)
		}()
	}
	wg.Wait()
	_, n := q.entries[codexQualityKey{"a", "sol"}].score(now)
	if n != 88 {
		t.Fatalf("lost concurrent observations: %d", n)
	}
}

func TestCodexQualityLearnsFromForwardedResponses(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n"))
		if r.Header.Get("Authorization") == "Bearer sk-relay-broken" {
			return
		}
		_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n"))
	}))
	defer upstream.Close()
	broken, good := codexAPIKeyCred("broken"), codexAPIKeyCred("good")
	s := codexAPIKeyTestServer(upstream.URL)
	s.pool = auth.NewPool(nil, []*auth.Auth{broken, good}, time.Minute, false, "")
	body := []byte(`{"model":"gpt-6-sol","input":"hello","stream":true}`)
	for _, a := range []*auth.Auth{broken, good} {
		for i := 0; i < 10; i++ {
			c, _ := newCodexContext(t, "/v1/responses", body)
			s.doForwardCodex(c, a, "/v1/responses", body, true, "gpt-6-sol", "test", "test", "", time.Now(), 1)
		}
	}
	// Remove global health from this assertion: per-model evidence alone
	// must still direct the next turn away from the incomplete response.
	broken.ClearFailure()
	got := s.acquireWithAPIKeyRecovery(context.Background(), auth.ProviderOpenAI, "client", "", "gpt-6-sol", "session", auth.AcquireOptions{AllowAPIKeyFallback: true, APIKeyOnly: true})
	if got != good {
		t.Fatal("real response outcomes did not affect the next selection")
	}
}

func TestCodexQualityRestoresRecentHistoryWithoutDuplicateFailures(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "requests.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE req(id INTEGER PRIMARY KEY, ts INTEGER, auth_id TEXT, model TEXT, status INTEGER, error TEXT, input INTEGER, output INTEGER, cache_read INTEGER, cache_create INTEGER, provider TEXT, auth_kind TEXT, attempt_only INTEGER)`)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, row := range []struct {
		id              string
		status, attempt int
		at              time.Time
	}{
		{"good", 200, 0, now.Add(-time.Minute)},
		{"bad", 502, 1, now.Add(-time.Minute)},
		{"bad", 502, 0, now.Add(-time.Minute)}, // surfaced copy, not a second attempt
		{"good", 502, 1, now.Add(-time.Hour)},  // expired
	} {
		for i := 0; i < 20; i++ {
			_, err = db.Exec(`INSERT INTO req VALUES(NULL,?,?,?,?,'',10,1,0,0,'openai','apikey',?)`, row.at.UnixNano(), row.id, "gpt-6-sol", row.status, row.attempt)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	bad, good := codexAPIKeyCred("bad"), codexAPIKeyCred("good")
	s := &Server{cfg: &config.Config{LogDir: dir}, pool: auth.NewPool(nil, []*auth.Auth{bad, good}, time.Minute, false, "")}
	s.loadCodexModelQuality()
	_, n := s.codexQuality.entries[codexQualityKey{"bad", "gpt-6-sol"}].score(now)
	if n != 20 {
		t.Fatalf("duplicated failed attempts during restore: %d", n)
	}
	got := s.acquireWithAPIKeyRecovery(context.Background(), auth.ProviderOpenAI, "client", "", "gpt-6-sol", "session", auth.AcquireOptions{AllowAPIKeyFallback: true, APIKeyOnly: true})
	if got != good {
		t.Fatal("restart forgot recent channel quality")
	}
}
