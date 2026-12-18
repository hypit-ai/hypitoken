// Package health derives availability exclusively from completed customer requests.
package health

import (
	"context"
	log "github.com/sirupsen/logrus"
	"github.com/wjsoj/CPA-Claude/internal/saas/db"
	"github.com/wjsoj/cc-core/auth"
	"sync"
	"time"
)

type Checker struct {
	DB       *db.DB
	Pool     *auth.Pool
	Interval time.Duration
	LogDir   string
	mu       sync.Mutex
	running  bool
}

func New(store *db.DB, pool *auth.Pool, interval time.Duration, logDir string) *Checker {
	if interval <= 0 || interval > 15*time.Second {
		interval = 15 * time.Second
	}
	return &Checker{DB: store, Pool: pool, Interval: interval, LogDir: logDir}
}
func (c *Checker) Run(ctx context.Context) {
	c.RunOnce(ctx)
	t := time.NewTicker(c.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.RunOnce(ctx)
		}
	}
}
func (c *Checker) Refresh() { go c.RunOnce(context.Background()) }
func (c *Checker) RunOnce(ctx context.Context) {
	c.mu.Lock()
	if c.running {
		c.mu.Unlock()
		return
	}
	c.running = true
	c.mu.Unlock()
	defer func() { c.mu.Lock(); c.running = false; c.mu.Unlock() }()
	view := Traffic(c.LogDir)
	if err := view.Refresh(ctx); err != nil {
		log.Warnf("health traffic refresh: %v", err)
		return
	}
	latest := view.Latest()
	live := []string{}
	now := time.Now()
	for _, st := range c.Pool.Status() {
		a := c.Pool.FindByID(st.Auth.ID)
		if a == nil {
			continue
		}
		live = append(live, a.ID)
		snap := a.Snapshot()
		if snap.Disabled {
			_, _ = c.DB.ExecContext(ctx, "DELETE FROM model_health WHERE auth_id=?", a.ID)
			continue
		}
		models := map[string]bool{}
		for _, m := range snap.AllowedModels {
			models[m] = true
		}
		for k := range latest {
			if k.auth == a.ID {
				models[k.model] = true
			}
		}
		for model := range models {
			rec := db.ModelHealth{AuthID: a.ID, Provider: auth.NormalizeProvider(a.Provider), Model: model, Status: "unknown", Error: "no recent completed request for this model"}
			if r, ok := latest[trafficKey{a.ID, model}]; ok && now.Sub(r.at) < 30*time.Minute {
				rec.Status = r.status
				rec.Error = r.err
				rec.LatencyMs = r.latency
			}
			if err := c.DB.UpsertModelHealth(ctx, rec); err != nil {
				log.Warnf("health traffic write: %v", err)
			}
		}
	}
	if err := c.DB.PruneModelHealthExcept(ctx, live); err != nil {
		log.Warnf("health traffic prune: %v", err)
	}
	log.Info("health: updated status from real traffic; no upstream probes")
}
