package health

import (
	"context"
	"database/sql"
	"github.com/wjsoj/CPA-Claude/internal/saas/db"
	"github.com/wjsoj/cc-core/auth"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestTrafficVerdict(t *testing.T) {
	for _, tc := range []struct {
		code            int
		err, path, want string
	}{
		{200, "", "", "ok"}, {200, "missing usage", "", "fail"}, {200, "stream truncated before terminal event", "", "fail"},
		{502, "context canceled", "", "fail"}, {503, "all upstream credentials exhausted", "", "fail"},
		{499, "context canceled", "", ""}, {200, "client canceled", "", ""},
		{402, "saas pre-check rejected: insufficient_balance", "", ""}, {402, "upstream quota exhausted", "", "fail"},
		{400, "invalid request", "", ""}, {200, "", "/messages#advisor:1", ""},
	} {
		if got := trafficVerdict(tc.code, tc.err, tc.path); got != tc.want {
			t.Errorf("%+v got=%s", tc, got)
		}
	}
}
func TestRealTrafficStatusAndNoUpstreamCalls(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(500) }))
	defer upstream.Close()
	dir := t.TempDir()
	d, err := sql.Open("sqlite", filepath.Join(dir, "requests.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	_, err = d.Exec(`CREATE TABLE req(id INTEGER PRIMARY KEY,ts INTEGER,provider TEXT,auth_id TEXT,model TEXT,status INTEGER,error TEXT,path TEXT,duration_ms INTEGER,attempt_only INTEGER);CREATE INDEX idx_req_ts ON req(ts DESC,id DESC) WHERE attempt_only=0`)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	add := func(code int, e string, attempt int) {
		t.Helper()
		_, err := d.Exec("INSERT INTO req(ts,provider,auth_id,model,status,error,path,duration_ms,attempt_only) VALUES(?,?,?,?,?,?,?,?,?)", now.UnixNano(), "anthropic", "channel", "claude-opus", code, e, "/v1/messages", 150, attempt)
		if err != nil {
			t.Fatal(err)
		}
	}
	add(200, "", 0)
	add(200, "stream truncated before terminal event", 0)
	add(499, "context canceled", 0)
	add(402, "insufficient balance", 0)
	add(503, "attempt failure", 1)
	store, err := db.Open(filepath.Join(t.TempDir(), "saas.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	a := &auth.Auth{ID: "channel", Kind: auth.KindAPIKey, Provider: auth.ProviderAnthropic, BaseURL: upstream.URL, AllowedModels: []string{"claude-opus", "claude-idle"}}
	oauth := &auth.Auth{ID: "oauth", Kind: auth.KindOAuth, Provider: auth.ProviderOpenAI, BaseURL: upstream.URL, AllowedModels: []string{"gpt-idle"}}
	c := New(store, auth.NewPool(nil, []*auth.Auth{a, oauth}, time.Minute, false, ""), time.Minute, dir)
	c.RunOnce(context.Background())
	c.RunOnce(context.Background())
	if calls.Load() != 0 {
		t.Fatalf("sent %d upstream probes", calls.Load())
	}
	checks, err := store.ListModelHealth(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range checks {
		want := "unknown"
		if r.Model == "claude-opus" {
			want = "fail"
		}
		if r.Status != want {
			t.Fatalf("%s status=%s", r.Model, r.Status)
		}
	}
	providers := Traffic(dir).Monitor(now)["providers"].([]Provider)
	p := providers[0]
	if p.Operational != "degraded" {
		t.Fatal(p)
	}
	total := 0
	ok := 0
	for _, b := range p.Recent {
		total += b.Total
		ok += b.OK
	}
	if total != 2 || ok != 1 {
		t.Fatalf("duplicate or neutral samples counted: %d/%d", ok, total)
	}
	add(200, "", 0)
	c.RunOnce(t.Context())
	checks, _ = store.ListModelHealth(t.Context())
	for _, r := range checks {
		if r.Model == "claude-opus" && r.Status != "ok" {
			t.Fatal("failed to recover")
		}
	}
	// No recent traffic and a stale collector never claim availability.
	if Traffic(dir).Monitor(now.Add(31 * time.Minute))["providers"].([]Provider)[0].Operational != "unknown" {
		t.Fatal("stale success")
	}
}
