package health

import (
	"context"
	"database/sql"
	_ "modernc.org/sqlite"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type trafficKey struct{ auth, model string }
type trafficResult struct {
	at          time.Time
	status, err string
	latency     int
}
type bucketKey struct {
	provider string
	minute   int64
}
type trafficCount struct{ OK, Total int }
type TrafficView struct {
	mu          sync.RWMutex
	refreshMu   sync.Mutex
	dir         string
	initialized bool
	cursor      int64
	updated     time.Time
	latest      map[trafficKey]trafficResult
	buckets     map[bucketKey]trafficCount
}

var views sync.Map

func Traffic(dir string) *TrafficView {
	v, _ := views.LoadOrStore(dir, &TrafficView{dir: dir, latest: map[trafficKey]trafficResult{}, buckets: map[bucketKey]trafficCount{}})
	return v.(*TrafficView)
}

// Local rejections and caller cancellations say nothing about upstream health.
// A 200 carrying an error (including truncated streams) is a failure.
func trafficVerdict(status int, errText, path string) string {
	e := strings.ToLower(errText)
	if status == 499 || (status < 400 && strings.Contains(e, "cancel")) ||
		strings.Contains(e, "pre-check") || strings.Contains(e, "insufficient balance") ||
		strings.Contains(e, "insufficient_balance") || (strings.Contains(e, "billing dropped") && !strings.Contains(e, "truncat") && !strings.Contains(e, "missing usage")) ||
		strings.Contains(e, "browser policy") || strings.Contains(path, "#advisor:") {
		return ""
	}
	if status >= 200 && status < 300 && e == "" {
		return "ok"
	}
	if status == 401 || status == 402 || status == 403 || status == 429 || status >= 500 || (status >= 200 && status < 300 && e != "") {
		return "fail"
	}
	return ""
}

// Bootstrap once from the retained request log, then consume only newly logged
// rows by ID. Never read prompts, keys or user identity; never contact upstreams.
func (v *TrafficView) Refresh(parent context.Context) error {
	v.refreshMu.Lock()
	defer v.refreshMu.Unlock()
	if v.dir == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, 90*time.Second)
	defer cancel()
	u := url.URL{Scheme: "file", Path: filepath.Join(v.dir, "requests.db"), RawQuery: "mode=ro"}
	d, err := sql.Open("sqlite", u.String())
	if err != nil {
		return err
	}
	defer d.Close()
	d.SetMaxOpenConns(1)
	if _, err = d.ExecContext(ctx, "PRAGMA query_only=ON"); err != nil {
		return err
	}
	now := time.Now()
	cutoff := now.Add(-31 * 24 * time.Hour).UnixNano()
	query := `SELECT id,ts,provider,auth_id,model,status,COALESCE(error,''),COALESCE(path,''),duration_ms,attempt_only FROM req INDEXED BY idx_req_ts WHERE attempt_only=0 AND ts>=? ORDER BY id`
	args := []any{cutoff}
	if v.initialized {
		// Read attempts too so the cursor advances across an attempt-only tail.
		query = `SELECT id,ts,provider,auth_id,model,status,COALESCE(error,''),COALESCE(path,''),duration_ms,attempt_only FROM req WHERE id>? ORDER BY id LIMIT 20000`
		args = []any{v.cursor}
	}
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	type item struct {
		id, ts                              int64
		provider, auth, model, reason, path string
		code, latency, attempt              int
	}
	pendingBuckets := map[bucketKey]trafficCount{}
	pendingLatest := map[trafficKey]trafficResult{}
	cursor := v.cursor
	for rows.Next() {
		var r item
		if err = rows.Scan(&r.id, &r.ts, &r.provider, &r.auth, &r.model, &r.code, &r.reason, &r.path, &r.latency, &r.attempt); err != nil {
			return err
		}
		if r.id > cursor {
			cursor = r.id
		}
		if r.attempt != 0 || r.ts < cutoff || (r.provider != "openai" && r.provider != "anthropic") {
			continue
		}
		verdict := trafficVerdict(r.code, r.reason, r.path)
		if verdict == "" {
			continue
		}
		at := time.Unix(0, r.ts)
		k := bucketKey{r.provider, at.Unix() / 60}
		b := pendingBuckets[k]
		b.Total++
		if verdict == "ok" {
			b.OK++
		}
		pendingBuckets[k] = b
		if r.auth != "" && r.model != "" {
			pendingLatest[trafficKey{r.auth, r.model}] = trafficResult{at, verdict, r.reason, r.latency}
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	for k, b := range pendingBuckets {
		old := v.buckets[k]
		old.OK += b.OK
		old.Total += b.Total
		v.buckets[k] = old
	}
	for k, r := range pendingLatest {
		v.latest[k] = r
	}
	for k := range v.buckets {
		if k.minute < now.Add(-31*24*time.Hour).Unix()/60 {
			delete(v.buckets, k)
		}
	}
	for k, r := range v.latest {
		if now.Sub(r.at) > 31*24*time.Hour {
			delete(v.latest, k)
		}
	}
	v.cursor = cursor
	v.initialized = true
	v.updated = time.Now()
	return nil
}
func (v *TrafficView) Latest() map[trafficKey]trafficResult {
	v.mu.RLock()
	defer v.mu.RUnlock()
	out := map[trafficKey]trafficResult{}
	for k, r := range v.latest {
		out[k] = r
	}
	return out
}

type Slot struct {
	From  int64 `json:"from"`
	Date  int64 `json:"date"`
	OK    int   `json:"ok"`
	Total int   `json:"total"`
}
type Provider struct {
	Key         string `json:"key"`
	Name        string `json:"name"`
	Operational string `json:"operational"`
	CheckedAt   int64  `json:"checked_at"`
	Recent      []Slot `json:"recent"`
	Daily       []Slot `json:"daily"`
}

func (v *TrafficView) Monitor(now time.Time) map[string]any {
	v.mu.RLock()
	defer v.mu.RUnlock()
	out := []Provider{}
	start := now.Unix()/600*600 - 143*600
	today := now.Unix() / 86400 * 86400
	for _, p := range []struct{ key, name string }{{"anthropic", "Claude"}, {"openai", "Codex"}} {
		x := Provider{Key: p.key, Name: p.name, Operational: "unknown", Recent: make([]Slot, 144), Daily: make([]Slot, 30)}
		for i := range x.Recent {
			x.Recent[i].From = start + int64(i)*600
		}
		for i := range x.Daily {
			x.Daily[i].Date = today - int64(29-i)*86400
		}
		current := trafficCount{}
		for k, b := range v.buckets {
			if k.provider != p.key {
				continue
			}
			ts := k.minute * 60
			if ts >= start && ts <= now.Unix() {
				i := (ts - start) / 600
				x.Recent[i].OK += b.OK
				x.Recent[i].Total += b.Total
			}
			di := (ts/86400*86400 - (today - 29*86400)) / 86400
			if ts >= today-29*86400 && di < 30 {
				x.Daily[di].OK += b.OK
				x.Daily[di].Total += b.Total
			}
			if ts >= now.Unix()-30*60 && ts <= now.Unix() {
				current.OK += b.OK
				current.Total += b.Total
				if ts > x.CheckedAt {
					x.CheckedAt = ts
				}
			}
		}
		if !v.updated.IsZero() && now.Sub(v.updated) < time.Minute && current.Total > 0 {
			x.Operational = "operational"
			if current.OK == 0 {
				x.Operational = "down"
			} else if current.OK < current.Total {
				x.Operational = "degraded"
			}
		}
		out = append(out, x)
	}
	return map[string]any{"providers": out, "as_of": now.Unix(), "source": "real_requests"}
}
