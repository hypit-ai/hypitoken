// Package upstreambalance monitors provider-reported balances without treating
// missing data or an unlimited API-key allowance as an account wallet balance.
package upstreambalance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wjsoj/cc-core/auth"
)

type Config struct {
	Enabled         bool `yaml:"enabled"`
	IntervalSeconds int  `yaml:"interval_seconds,omitempty"`
}

type Status struct {
	ID          string    `json:"id"`
	Label       string    `json:"label"`
	Provider    string    `json:"provider"`
	Source      string    `json:"source,omitempty"`
	State       string    `json:"state"`
	Balance     *float64  `json:"balance,omitempty"`
	Unit        string    `json:"unit,omitempty"`
	Scope       string    `json:"scope,omitempty"`
	Unlimited   bool      `json:"unlimited"`
	CheckedAt   time.Time `json:"checked_at"`
	Error       string    `json:"error,omitempty"`
	Locked      bool      `json:"locked"`
	LockReason  string    `json:"lock_reason,omitempty"`
	LockedAt    time.Time `json:"locked_at,omitempty"`
	Disabled    bool      `json:"disabled"`
	AutoRecover bool      `json:"auto_recover,omitempty"`
}

type Monitor struct {
	pool      *auth.Pool
	path      string
	mu        sync.Mutex
	pollMu    sync.Mutex
	states    map[string]Status
	verifying map[string]bool
}

func New(pool *auth.Pool, path string) (*Monitor, error) {
	m := &Monitor{pool: pool, path: path, states: map[string]Status{}, verifying: map[string]bool{}}
	b, err := os.ReadFile(path)
	if err == nil {
		if err = json.Unmarshal(b, &m.states); err != nil {
			return nil, fmt.Errorf("invalid balance state: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if m.states == nil {
		m.states = map[string]Status{}
	}
	for id, s := range m.states {
		if s.Locked {
			if a := pool.FindByID(id); a != nil {
				a.SetDisabled(true)
				if err := a.Persist(); err != nil {
					return nil, err
				}
			}
		}
	}
	return m, nil
}

func (m *Monitor) saveLocked() error {
	if m.path == "" {
		return nil
	}
	b, err := json.MarshalIndent(m.states, "", "  ")
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(m.path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(m.path), ".upstream-balance-")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(name, m.path)
}

// Halt records confirmed depletion. Only monitor-owned disables may recover.
func (m *Monitor) Halt(a *auth.Auth, reason string) error {
	if m == nil || a == nil || a.Kind != auth.KindAPIKey {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.states[a.ID]
	if a.Snapshot().Disabled {
		return nil // Preserve operator disables and legacy locks.
	}
	s.AutoRecover = true
	s.ID = a.ID
	s.Label = a.Snapshot().Label
	s.Provider = a.Provider
	s.Locked = true
	s.LockReason = reason
	s.LockedAt = time.Now()
	s.Disabled = true
	a.SetDisabled(true)
	m.states[a.ID] = s
	stateErr := m.saveLocked()
	authErr := a.Persist()
	return errors.Join(stateErr, authErr)
}

// Resume explicitly clears a lock. Polling uses resumeLocked only for new automatic locks.
func (m *Monitor) Resume(a *auth.Auth) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.resumeLocked(a)
}

func (m *Monitor) resumeLocked(a *auth.Auth) error {
	old := m.states[a.ID]
	s := old
	s.Locked = false
	s.AutoRecover = false
	s.LockReason = ""
	s.LockedAt = time.Time{}
	s.Disabled = false
	a.ClearFailure()
	a.ClearQuota()
	a.SetDisabled(false)
	if err := a.Persist(); err != nil {
		a.SetDisabled(true)
		return err
	}
	m.states[a.ID] = s
	if err := m.saveLocked(); err != nil {
		m.states[a.ID] = old
		a.SetDisabled(true)
		_ = a.Persist()
		return err
	}
	return nil
}

// Disable makes an operator stop authoritative even if an automatic lock exists.
func (m *Monitor) Disable(a *auth.Auth) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.states[a.ID]
	s.AutoRecover = false
	s.Disabled = true
	m.states[a.ID] = s
	a.SetDisabled(true)
	return errors.Join(m.saveLocked(), a.Persist())
}

// VerifyBillingFailure coalesces real-request billing errors into read-only
// balance checks. An error envelope alone never permanently disables a route.
func (m *Monitor) VerifyBillingFailure(a *auth.Auth) {
	m.mu.Lock()
	if m.verifying[a.ID] {
		m.mu.Unlock()
		return
	}
	m.verifying[a.ID] = true
	m.mu.Unlock()
	go func() {
		defer func() { m.mu.Lock(); delete(m.verifying, a.ID); m.mu.Unlock() }()
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		m.Refresh(ctx, a.ID)
	}()
}

func (m *Monitor) List() []Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Status{}
	for id, info := range m.pool.LabelIndex() {
		if info.Kind != auth.KindAPIKey {
			continue
		}
		a := m.pool.FindByID(id)
		if a == nil {
			continue
		}
		s, ok := m.states[id]
		if !ok {
			s = Status{ID: id, State: "not_checked"}
		}
		snap := a.Snapshot()
		s.ID = id
		s.Label = snap.Label
		s.Provider = a.Provider
		s.Disabled = snap.Disabled
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (m *Monitor) Run(ctx context.Context, interval time.Duration) {
	if interval < 30*time.Second {
		interval = 5 * time.Minute
	}
	m.Refresh(ctx, "")
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			m.Refresh(ctx, "")
		}
	}
}

func (m *Monitor) Refresh(ctx context.Context, id string) {
	m.pollMu.Lock()
	defer m.pollMu.Unlock()
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for key, info := range m.pool.LabelIndex() {
		if info.Kind != auth.KindAPIKey || (id != "" && key != id) {
			continue
		}
		a := m.pool.FindByID(key)
		if a == nil {
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			started := time.Now()
			s := fetch(ctx, a)
			m.mu.Lock()
			old := m.states[a.ID]
			s.Locked = old.Locked
			s.LockReason = old.LockReason
			s.LockedAt = old.LockedAt
			s.AutoRecover = old.AutoRecover
			m.states[a.ID] = s
			_ = m.saveLocked()
			// A stale check cannot clear a newer lock. Token quota alone does
			// not prove that an exhausted account wallet has been funded.
			if old.Locked && old.AutoRecover && !old.LockedAt.After(started) &&
				s.State == "available" && s.Scope == "account_or_spendable_quota" &&
				s.Balance != nil && *s.Balance > 0 {
				if err := m.resumeLocked(a); err != nil {
					failed := m.states[a.ID]
					failed.Error = "persistence_failed"
					m.states[a.ID] = failed
				}
			}
			m.mu.Unlock()
			if s.State == "exhausted" {
				if err := m.Halt(a, "balance_probe_exhausted"); err != nil {
					m.mu.Lock()
					s = m.states[a.ID]
					s.Error = "persistence_failed"
					m.states[a.ID] = s
					m.mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
}

func fetch(ctx context.Context, a *auth.Auth) Status {
	snap := a.Snapshot()
	s := Status{ID: a.ID, Label: snap.Label, Provider: a.Provider, State: "unavailable", CheckedAt: time.Now()}
	u, err := url.Parse(snap.BaseURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil {
		s.Error = "invalid_base_url"
		return s
	}
	u.Path = ""
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	token, _ := a.Credentials()
	baseClient := auth.ClientFor(snap.ProxyURL, false)
	client := *baseClient
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }
	var failures []string
	for _, path := range []string{"/v1/usage", "/api/usage/token/", "/api/usage/token"} {
		reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String()+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Accept-Encoding", "identity")
		req.Header.Set("User-Agent", "hypitoken-balance-monitor/1.0")
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			failures = append(failures, "transport_error")
			continue
		}
		b, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		cancel()
		if readErr != nil {
			failures = append(failures, "read_error")
			continue
		}
		if resp.StatusCode != 200 {
			failures = append(failures, fmt.Sprintf("http_%d", resp.StatusCode))
			continue
		}
		parsed, ok := Parse(b, path)
		if !ok {
			failures = append(failures, "unsupported_response")
			continue
		}
		parsed.ID = s.ID
		parsed.Label = s.Label
		parsed.Provider = s.Provider
		parsed.CheckedAt = s.CheckedAt
		return parsed
	}
	s.Error = strings.Join(failures, ",")
	return s
}

func number(m map[string]json.RawMessage, k string) (float64, bool) {
	b, ok := m[k]
	if !ok || string(b) == "null" {
		return 0, false
	}
	var n float64
	if json.Unmarshal(b, &n) != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, false
	}
	return n, true
}

func Parse(b []byte, source string) (Status, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(b, &obj) != nil {
		return Status{}, false
	}
	s := Status{Source: source, State: "available"}
	if source == "/v1/usage" {
		// Subscription allowance is not a wallet: a zero wallet may still have an active plan.
		var mode, unit string
		_ = json.Unmarshal(obj["mode"], &mode)
		_ = json.Unmarshal(obj["unit"], &unit)
		if mode != "balance" && mode != "unrestricted" && mode != "quota_limited" {
			return Status{}, false
		}
		if !strings.EqualFold(unit, "USD") {
			return Status{}, false
		}
		n, ok := number(obj, "remaining")
		if !ok {
			n, ok = number(obj, "balance")
		}
		if !ok {
			return Status{}, false
		}
		s.Balance = &n
		s.Unit = "USD"
		s.Scope = "account_or_spendable_quota"
		if n <= 0 {
			s.State = "exhausted"
		}
		return s, true
	}
	var success bool
	if json.Unmarshal(obj["code"], &success) != nil || !success {
		return Status{}, false
	}
	var data map[string]json.RawMessage
	if json.Unmarshal(obj["data"], &data) != nil {
		return Status{}, false
	}
	var object string
	_ = json.Unmarshal(data["object"], &object)
	if object != "token_usage" {
		return Status{}, false
	}
	// Unlimited tokens commonly report negative remaining = 0 minus used.
	// That is not evidence that the platform account is out of money.
	var unlimited bool
	if json.Unmarshal(data["unlimited_quota"], &unlimited) != nil {
		return Status{}, false
	}
	s.Scope = "token_quota"
	s.Unit = "quota_units"
	s.Unlimited = unlimited
	if unlimited {
		s.State = "account_balance_unknown"
		return s, true
	}
	n, ok := number(data, "total_available")
	if !ok {
		return Status{}, false
	}
	s.Balance = &n
	if n <= 0 {
		s.State = "exhausted"
	}
	return s, true
}
