package upstreambalance

import (
	"context"
	"github.com/wjsoj/cc-core/auth"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseDoesNotConfuseUnlimitedWithExhausted(t *testing.T) {
	cases := []struct {
		body, path, state string
		valid             bool
	}{
		{`{"code":true,"data":{"object":"token_usage","unlimited_quota":true,"total_available":-9000}}`, "/api/usage/token/", "account_balance_unknown", true},
		{`{"code":true,"data":{"object":"token_usage","unlimited_quota":false,"total_available":0}}`, "/api/usage/token/", "exhausted", true},
		{`{"code":true,"data":{"object":"token_usage","total_available":0}}`, "/api/usage/token/", "", false},
		{`{"code":false,"data":{"object":"token_usage","unlimited_quota":false,"total_available":0}}`, "/api/usage/token/", "", false},
		{`{"mode":"balance","unit":"USD","balance":0,"remaining":0}`, "/v1/usage", "exhausted", true},
		{`{"mode":"subscription","unit":"USD","balance":0,"remaining":0}`, "/v1/usage", "", false},
		{`{"mode":"balance","unit":"USD","balance":100,"remaining":10}`, "/v1/usage", "available", true},
		{`{"mode":"balance","unit":"USD"}`, "/v1/usage", "", false},
		{`<html>ok</html>`, "/v1/usage", "", false},
	}
	for _, c := range cases {
		s, ok := Parse([]byte(c.body), c.path)
		if ok != c.valid || s.State != c.state {
			t.Fatalf("%s: got %+v %v", c.body, s, ok)
		}
	}
}
func TestBillingEvidenceOnly(t *testing.T) {
	for _, b := range []string{`{"error":{"code":"insufficient_quota"}}`, `{"error":{"message":"预扣费额度失败, 用户剩余额度不足"}}`, `{"type":"response.failed","response":{"error":{"code":"insufficient_balance"}}}`} {
		if !Exhausted([]byte(b)) {
			t.Fatal(b)
		}
	}
	for _, b := range []string{`{"error":{"code":"get_channel_failed","message":"no available channel"}}`, `{"error":{"code":"rate_limit_exceeded"}}`, `{"input":"insufficient balance"}`, `{"message":"余额不足"}`, `{"error":{"message":"预扣费额度失败: database unavailable"}}`, `{}`} {
		if Exhausted([]byte(b)) {
			t.Fatal(b)
		}
	}
}
func fixture(t *testing.T, base string) (*auth.Auth, *auth.Pool, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "key.json")
	if err := os.WriteFile(path, []byte(`{"type":"openai_api_key","provider":"openai","api_key":"test"}`), 0600); err != nil {
		t.Fatal(err)
	}
	a := &auth.Auth{ID: "key.json", Kind: auth.KindAPIKey, Provider: auth.ProviderOpenAI, AccessToken: "test", BaseURL: base, FilePath: path}
	return a, auth.NewPool(nil, []*auth.Auth{a}, time.Minute, false, ""), filepath.Join(dir, "balances.json")
}
func TestConfirmedBalanceRecoversAutomaticLockAcrossRestart(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"mode":"balance","unit":"USD","remaining":42}`))
	}))
	defer srv.Close()
	a, p, path := fixture(t, srv.URL)
	m, _ := New(p, path)
	if err := m.Halt(a, "balance_probe_exhausted"); err != nil {
		t.Fatal(err)
	}
	m, err := New(p, path)
	if err != nil || !a.Snapshot().Disabled {
		t.Fatal("lock not durable", err)
	}
	m.Refresh(context.Background(), a.ID)
	if a.Snapshot().Disabled || m.List()[0].Locked {
		t.Fatal("funded automatic lock was not recovered")
	}
}

func TestManualAndLegacyStopsNeverRecover(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"mode":"balance","unit":"USD","remaining":42}`))
	}))
	defer srv.Close()
	for _, mode := range []string{"manual", "manual_after_lock", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			a, p, path := fixture(t, srv.URL)
			m, _ := New(p, path)
			switch mode {
			case "manual":
				a.SetDisabled(true)
			case "manual_after_lock":
				_ = m.Halt(a, "balance_probe_exhausted")
				if err := m.Disable(a); err != nil {
					t.Fatal(err)
				}
			case "legacy":
				a.SetDisabled(true)
				m.states[a.ID] = Status{ID: a.ID, Locked: true, LockReason: "upstream_balance_exhausted"}
				if err := m.saveLocked(); err != nil {
					t.Fatal(err)
				}
			}
			_ = a.Persist()
			m, err := New(p, path)
			if err != nil {
				t.Fatal(err)
			}
			m.Refresh(context.Background(), a.ID)
			if !a.Snapshot().Disabled {
				t.Fatal("operator or legacy disable was cleared")
			}
		})
	}
}

func TestObserverPreservesBytesAndVerifiesBeforeLocking(t *testing.T) {
	for _, balance := range []string{"42", "0"} {
		t.Run(balance, func(t *testing.T) {
			checked := make(chan struct{}, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"mode":"balance","unit":"USD","remaining":` + balance + `}`))
				checked <- struct{}{}
			}))
			defer srv.Close()
			a, p, path := fixture(t, srv.URL)
			m, _ := New(p, path)
			body := "data: {\"error\":{\"code\":\"insufficient_quota\"}}\n\ndata: [DONE]\n"
			got, err := io.ReadAll(m.Observe(a, io.NopCloser(strings.NewReader(body))))
			if err != nil || string(got) != body {
				t.Fatal("observer changed response")
			}
			select {
			case <-checked:
			case <-time.After(3 * time.Second):
				t.Fatal("verification not scheduled")
			}
			deadline := time.Now().Add(3 * time.Second)
			for {
				m.mu.Lock()
				pending := m.verifying[a.ID]
				m.mu.Unlock()
				if !pending {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("verification not completed")
				}
				time.Sleep(time.Millisecond)
			}
			if a.Snapshot().Disabled != (balance == "0") {
				t.Fatal("disabled without confirmed exhaustion", m.List())
			}
		})
	}
}

func TestUnknownAndUnlimitedCannotRecoverWalletLock(t *testing.T) {
	for _, body := range []string{`{}`, `{"code":true,"data":{"object":"token_usage","unlimited_quota":true,"total_available":-10}}`, `{"code":true,"data":{"object":"token_usage","unlimited_quota":false,"total_available":100}}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
		a, p, path := fixture(t, srv.URL)
		m, _ := New(p, path)
		_ = m.Halt(a, "balance_probe_exhausted")
		m.Refresh(context.Background(), a.ID)
		srv.Close()
		if !a.Snapshot().Disabled || !m.List()[0].Locked {
			t.Fatal("unknown account balance cleared lock")
		}
	}
}

func TestQueryFailureAndRedirectNeverDisableOrLeakKey(t *testing.T) {
	leaked := false
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked = true }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL, http.StatusFound) }))
	defer srv.Close()
	a, p, path := fixture(t, srv.URL)
	m, _ := New(p, path)
	m.Refresh(context.Background(), a.ID)
	if leaked || a.Snapshot().Disabled || m.List()[0].State != "unavailable" {
		t.Fatal("query failure changed routing or leaked credentials")
	}
}

func TestZeroBalanceProbePersistsAndMissingFieldsStayUnknown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"mode":"unrestricted","unit":"USD","remaining":0}`))
	}))
	defer srv.Close()
	a, p, path := fixture(t, srv.URL)
	m, _ := New(p, path)
	m.Refresh(context.Background(), a.ID)
	if !a.Snapshot().Disabled || !m.List()[0].Locked || m.List()[0].State != "exhausted" {
		t.Fatal(m.List())
	}
	m2, err := New(p, path)
	if err != nil || !m2.List()[0].Locked {
		t.Fatal("probe lock not durable", err)
	}
}
