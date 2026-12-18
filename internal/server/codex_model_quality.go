package server

import (
	"context"
	"database/sql"
	"math/rand/v2"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/wjsoj/cc-core/auth"
	"github.com/wjsoj/cc-core/requestlog"
)

const (
	codexQualityMinutes    = 15
	codexQualityMinSamples = 10
	codexQualityMargin     = 0.03
	codexQualityMaxEntries = 4096
)

type codexQualityKey struct{ authID, model string }
type codexQualityBucket struct {
	minute    int64
	good, bad int
}
type codexQualityEntry struct {
	buckets    [codexQualityMinutes]codexQualityBucket
	lastSeen   time.Time
	lastProbe  time.Time
	selections int
}
type codexModelQuality struct {
	mu      sync.Mutex
	entries map[codexQualityKey]*codexQualityEntry
}

// Restore recent observations before accepting traffic, so a restart does not
// send a fresh batch of customers through a channel already known to fail.
// Read only bounded metadata, never migrate or create the request database.
func (s *Server) loadCodexModelQuality() {
	if s.cfg.LogDir == "" || s.pool == nil {
		return
	}
	u := url.URL{Scheme: "file", Path: filepath.Join(s.cfg.LogDir, "requests.db"), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, "PRAGMA query_only=ON"); err != nil {
		return
	}
	now := time.Now()
	rows, err := db.QueryContext(ctx, `SELECT ts, auth_id, model, status, error, input, output, cache_read, cache_create
		FROM req WHERE id > (SELECT COALESCE(MAX(id), 0)-20000 FROM req)
		AND provider='openai' AND auth_kind='apikey' AND ts>=? AND ts<?
		AND (attempt_only=1 OR status BETWEEN 200 AND 299)
		ORDER BY id DESC LIMIT 20000`, now.Add(-codexQualityMinutes*time.Minute).UnixNano(), now.UnixNano())
	if err != nil {
		log.Warn("codex routing: recent quality history unavailable; starting with configured channel order")
		return
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		r := requestlog.Record{Provider: auth.ProviderOpenAI, AuthKind: "apikey"}
		var ts int64
		if err := rows.Scan(&ts, &r.AuthID, &r.Model, &r.Status, &r.Error, &r.Input, &r.Output, &r.CacheRead, &r.CacheCreate); err != nil {
			break
		}
		if a := s.pool.FindByID(r.AuthID); a == nil || a.Kind != auth.KindAPIKey {
			continue
		}
		s.codexQuality.observe(r, time.Unix(0, ts))
		n++
	}
	log.Infof("codex routing: restored %d recent model/channel observations", n)
}

// Called only where an actual API-key attempt is logged, not from emitLog:
// a deferred failure later surfaced to the client must not count a second time.
func (s *Server) emitCodexAttempt(r requestlog.Record) {
	s.codexQuality.observe(r, time.Now())
	s.emitLog(r)
}

func (q *codexModelQuality) observe(r requestlog.Record, now time.Time) {
	if r.Provider != auth.ProviderOpenAI || r.AuthKind != "apikey" || r.AuthID == "" || r.Model == "" {
		return
	}
	errText := strings.ToLower(r.Error)
	if r.Status == 499 || (r.Status < 400 && strings.Contains(errText, "cancel")) || strings.Contains(errText, "browser policy") {
		return
	}
	good := r.Status >= 200 && r.Status < 300 && r.Error == "" &&
		(r.Input > 0 || r.Output > 0 || r.CacheRead > 0 || r.CacheCreate > 0)
	bad := r.Status >= 500 || r.Status == http.StatusTooManyRequests ||
		r.Status == 401 || r.Status == 402 || r.Status == 403 ||
		r.Error == "upstream model unavailable" ||
		(r.Status >= 200 && r.Status < 300 && !good)
	// Local wallet failures say nothing about this model's upstream quality.
	if strings.Contains(errText, "billing dropped") && !strings.Contains(errText, "truncat") && !strings.Contains(errText, "missing usage") {
		return
	}
	if !good && !bad { // Invalid client requests are neutral.
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	key := codexQualityKey{r.AuthID, strings.ToLower(strings.TrimSpace(r.Model))}
	e := q.entry(key, now)
	minute := now.Unix() / 60
	b := &e.buckets[minute%codexQualityMinutes]
	if b.minute != minute {
		*b = codexQualityBucket{minute: minute}
	}
	if good {
		b.good++
	} else {
		b.bad++
	}
}

// Caller holds mu. A bounded map also covers wildcard API keys receiving a
// stream of different client model names; stale models cannot grow it forever.
func (q *codexModelQuality) entry(key codexQualityKey, now time.Time) *codexQualityEntry {
	if q.entries == nil {
		q.entries = make(map[codexQualityKey]*codexQualityEntry)
	}
	if e := q.entries[key]; e != nil {
		e.lastSeen = now
		return e
	}
	if len(q.entries) >= codexQualityMaxEntries {
		var oldest codexQualityKey
		var at time.Time
		for k, e := range q.entries {
			if at.IsZero() || e.lastSeen.Before(at) {
				oldest, at = k, e.lastSeen
			}
		}
		delete(q.entries, oldest)
	}
	e := &codexQualityEntry{lastSeen: now}
	q.entries[key] = e
	return e
}

func (e *codexQualityEntry) score(now time.Time) (float64, int) {
	good, total := 0, 0
	if e != nil {
		minute := now.Unix() / 60
		for _, b := range e.buckets {
			if b.minute > minute-codexQualityMinutes && b.minute <= minute {
				good += b.good
				total += b.good + b.bad
			}
		}
	}
	// A 95% prior with 20 observations prevents one lucky response winning
	// over an established channel. At least ten real attempts are required
	// before a channel may displace the pool's normal choice.
	return float64(good+19) / float64(total+20), total
}

// choose changes preferences only, never health/disable flags. Underperforming
// candidates get at most one trial per model/group per minute, and at most one
// per 20 ordinary selections. The budget is shared across clients in a group.
func (q *codexModelQuality) choose(model, scope, baseline string, ids []string, now time.Time) string {
	q.mu.Lock()
	defer q.mu.Unlock()
	model = strings.ToLower(strings.TrimSpace(model))
	baseKey := codexQualityKey{baseline, model}
	baseScore, _ := q.entries[baseKey].score(now)
	best, bestScore := baseline, baseScore
	for _, id := range ids {
		score, n := q.entries[codexQualityKey{id, model}].score(now)
		if n >= codexQualityMinSamples && score > bestScore {
			best, bestScore = id, score
		}
	}
	if bestScore-baseScore < codexQualityMargin {
		best = baseline
	}
	// A probe budget follows the model and group tier, not individual clients.
	winnerScore, n := q.entries[codexQualityKey{best, model}].score(now)
	budget := q.entry(codexQualityKey{"\x00" + scope, model}, now)
	if n < codexQualityMinSamples || now.Sub(budget.lastProbe) < time.Minute {
		return best
	}
	// Use the number of ordinary selections since the last trial as a second
	// bound; the field is separate from outcomes so selection cannot inflate
	// the success rate.
	budget.selections++
	if budget.selections < 20 {
		return best
	}
	probe := ""
	var oldest time.Time
	for _, id := range ids {
		if id == best {
			continue
		}
		e := q.entries[codexQualityKey{id, model}]
		score, _ := e.score(now)
		if winnerScore-score < codexQualityMargin {
			continue
		}
		var at time.Time
		if e != nil {
			at = e.lastProbe
		}
		if probe == "" || at.Before(oldest) {
			probe, oldest = id, at
		}
	}
	if probe != "" {
		budget.lastProbe, budget.selections = now, 0
		q.entry(codexQualityKey{probe, model}, now).lastProbe = now
		return probe
	}
	return best
}

func (s *Server) preferReliableCodexChannel(ctx context.Context, provider, token, group, model, session string, opts auth.AcquireOptions, baseline *auth.Auth) *auth.Auth {
	if provider != auth.ProviderOpenAI || baseline == nil || baseline.Kind != auth.KindAPIKey || !opts.AllowAPIKeyFallback || baseline.HealthState().State != auth.HealthHealthy {
		return baseline
	}
	baseGroup := auth.NormalizeGroup(baseline.Snapshot().Group)
	excluded := make(map[string]bool, len(opts.ExcludeIDs))
	for _, id := range opts.ExcludeIDs {
		excluded[id] = true
	}
	now := time.Now()
	ids := []string{baseline.ID}
	index := s.pool.LabelIndex()
	for id, info := range index {
		if id == baseline.ID || excluded[id] || info.Kind != auth.KindAPIKey {
			continue
		}
		a := s.pool.FindByID(id)
		if a == nil || auth.NormalizeProvider(a.Provider) != provider || !a.AcceptsModel(model) || a.HealthState().State != auth.HealthHealthy || a.IsModelRateLimited(apiKeyModelScope(model), now) || s.codexModelBlocked(a, model) {
			continue
		}
		g := auth.NormalizeGroup(a.Snapshot().Group)
		if g != baseGroup && ((g != "" && g != "new") || (baseGroup != "" && baseGroup != "new")) {
			continue
		}
		ids = append(ids, id)
	}
	if len(ids) < 2 {
		return baseline
	}
	sort.Strings(ids)
	scope := baseGroup
	if scope == "new" {
		scope = ""
	}
	chosen := ""
	// Explicit operator priority takes precedence over a previous fallback binding.
	if s.cfg != nil && !s.cfg.OpenAIRandomRouting {
		for _, preferredID := range s.cfg.OpenAIModelChannelPriority[strings.ToLower(strings.TrimSpace(model))] {
			for _, eligibleID := range ids {
				if preferredID == eligibleID {
					chosen = preferredID
					break
				}
			}
			if chosen != "" {
				break
			}
		}
	}
	if preferredID := s.codexClientAffinity.preferred(token, group, model, now); chosen == "" && preferredID != "" {
		for _, id := range ids {
			if id == preferredID {
				chosen = id
				break
			}
		}
	}
	if chosen == "" && s.cfg != nil && s.cfg.OpenAIRandomRouting {
		chosen = ids[rand.IntN(len(ids))]
	}
	if chosen == "" {
		chosen = s.codexQuality.choose(model, scope, baseline.ID, ids, now)
	}
	if chosen == baseline.ID {
		return baseline
	}
	// Re-enter the pool for the actual allocation: group idle schedules,
	// operator changes and concurrent cooldowns are still authoritative.
	preferred := opts
	preferred.APIKeyOnly = true
	preferred.ExcludeIDs = append([]string(nil), opts.ExcludeIDs...)
	for id := range index {
		if id != chosen {
			preferred.ExcludeIDs = append(preferred.ExcludeIDs, id)
		}
	}
	if a := s.pool.AcquireWithOptions(ctx, provider, token, group, model, session, preferred); a != nil && a.HealthState().State == auth.HealthHealthy {
		return a
	}
	return s.pool.AcquireWithOptions(ctx, provider, token, group, model, session, opts)
}
