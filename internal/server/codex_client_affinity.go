package server

import (
	"crypto/sha256"
	"encoding/json"
	"strings"
	"sync"
	"time"
)

type codexClientAffinityEntry struct {
	authID string
	seen   time.Time
}
type codexClientAffinity struct {
	mu      sync.Mutex
	entries map[[32]byte]codexClientAffinityEntry
}

// Scope by authenticated client key, access group and requested model. Different
// windows sharing a key keep the same relay; an unsupported model cannot drag
// the client's other models back and forth. Never store or log raw client keys.
func codexClientAffinityKey(token, group, model string) [32]byte {
	b, _ := json.Marshal([]string{token, strings.ToLower(strings.TrimSpace(group)), strings.ToLower(strings.TrimSpace(model))})
	return sha256.Sum256(b)
}
func (a *codexClientAffinity) preferred(token, group, model string, now time.Time) string {
	if token == "" {
		return ""
	}
	key := codexClientAffinityKey(token, group, model)
	a.mu.Lock()
	defer a.mu.Unlock()
	entry, ok := a.entries[key]
	if !ok {
		return ""
	}
	if now.Sub(entry.seen) > 24*time.Hour {
		delete(a.entries, key)
		return ""
	}
	return entry.authID
}
func (a *codexClientAffinity) remember(token, group, model, id string, now time.Time) {
	if token == "" || id == "" {
		return
	}
	key := codexClientAffinityKey(token, group, model)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.entries == nil {
		a.entries = make(map[[32]byte]codexClientAffinityEntry)
	}
	if _, exists := a.entries[key]; !exists && len(a.entries) >= 8192 {
		var oldest [32]byte
		var seen time.Time
		for k, e := range a.entries {
			if seen.IsZero() || e.seen.Before(seen) {
				oldest, seen = k, e.seen
			}
		}
		delete(a.entries, oldest)
	}
	a.entries[key] = codexClientAffinityEntry{id, now}
}
