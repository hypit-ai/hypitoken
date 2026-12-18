package server

import (
	"crypto/sha256"
	"encoding/json"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

// Only hashes of items from a rejected request that subsequently completed are
// retained. Scope includes the authenticated caller, explicit session, model
// and upstream credential. No plaintext history or ciphertext is cached.
type encryptedLineageKey struct{ scope, item [32]byte }
type encryptedLineageEntry struct {
	drop    bool
	expires time.Time
}
type encryptedLineagePending struct {
	key  encryptedLineageKey
	drop bool
}
type codexEncryptedLineage struct {
	mu      sync.Mutex
	entries map[encryptedLineageKey]encryptedLineageEntry
}

const encryptedLineageLimit = 4096
const encryptedLineageScopeKey = "codex_encrypted_lineage_scope"
const encryptedLineagePendingKey = "codex_encrypted_lineage_pending"

func encryptedLineageScope(token, slot, model, credential string, body []byte) ([32]byte, bool) {
	var zero [32]byte
	if token == "" {
		return zero, false
	}
	anchor, source := codexConversationAnchor(body)
	if source != anchorCacheKey && source != anchorMetadata {
		anchor = ""
	}
	if slot == "" && anchor == "" {
		return zero, false
	}
	b, _ := json.Marshal([]string{token, slot, anchor, model, credential})
	return sha256.Sum256(b), true
}

func encryptedRecoveryStage(body []byte, drop bool) ([]byte, bool, int) {
	if drop {
		out, changed := dropRejectedCodexCiphertext(body)
		out, n := repairRejectedCodexToolCiphertext(out, true)
		return out, changed || n > 0, n
	}
	out, a := repairPlainAgentCipherParts(body, nil)
	out, n := repairRejectedCodexToolCiphertext(out, false)
	portable, changed := portableCodexHistory(out)
	if changed {
		out = portable
	}
	return out, a > 0 || n > 0 || changed, n
}

// A trailing sentinel prevents the whole-request empty-context fallback from
// becoming an invented historical message when an item is removed.
func encryptedRecoveryItem(item json.RawMessage, drop bool) ([]json.RawMessage, bool) {
	sentinel := json.RawMessage(`{"role":"user","content":"lineage sentinel"}`)
	body, _ := json.Marshal(map[string]any{"input": []json.RawMessage{item, sentinel}})
	out, changed, _ := encryptedRecoveryStage(body, drop)
	if !changed {
		return nil, false
	}
	_, items, ok := toolHistoryInput(out)
	if !ok || len(items) == 0 {
		return nil, false
	}
	return items[:len(items)-1], true
}

func noteEncryptedLineage(c *gin.Context, body []byte, drop bool) {
	v, ok := c.Get(encryptedLineageScopeKey)
	if !ok {
		return
	}
	scope, ok := v.([32]byte)
	if !ok {
		return
	}
	_, items, ok := toolHistoryInput(body)
	if !ok {
		return
	}
	var pending []encryptedLineagePending
	if v, ok := c.Get(encryptedLineagePendingKey); ok {
		pending, _ = v.([]encryptedLineagePending)
	}
	for _, item := range items {
		if _, changed := encryptedRecoveryItem(item, drop); changed && len(pending) < encryptedLineageLimit {
			pending = append(pending, encryptedLineagePending{encryptedLineageKey{scope, toolHistoryDigest([]json.RawMessage{item})}, drop})
		}
	}
	c.Set(encryptedLineagePendingKey, pending)
}

func (h *codexEncryptedLineage) prune(now time.Time) {
	if h.entries == nil {
		h.entries = make(map[encryptedLineageKey]encryptedLineageEntry)
	}
	for k, e := range h.entries {
		if !now.Before(e.expires) {
			delete(h.entries, k)
		}
	}
}
func (h *codexEncryptedLineage) remember(c *gin.Context) {
	v, ok := c.Get(encryptedLineageScopeKey)
	if !ok {
		return
	}
	scope, ok := v.([32]byte)
	if !ok {
		return
	}
	if n := c.GetInt("codex_encrypted_lineage_hits"); n > 0 {
		log.Infof("codex encrypted lineage: scope=%x reused_completed=%d", scope[:6], n)
	}
	v, ok = c.Get(encryptedLineagePendingKey)
	if !ok {
		return
	}
	pending, _ := v.([]encryptedLineagePending)
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	h.prune(now)
	n := 0
	for _, p := range pending {
		if p.key.scope != scope {
			continue
		}
		if _, exists := h.entries[p.key]; !exists && len(h.entries) >= encryptedLineageLimit {
			continue
		}
		h.entries[p.key] = encryptedLineageEntry{p.drop, now.Add(15 * time.Minute)}
		n++
	}
	if n > 0 {
		log.Infof("codex encrypted lineage: scope=%x learned=%d after completed response", scope[:6], n)
	}
}
func (h *codexEncryptedLineage) prepare(c *gin.Context, token, slot, model, credential string, body []byte) []byte {
	// Clear a previous credential's scope on every attempt.
	c.Set(encryptedLineageScopeKey, nil)
	scope, ok := encryptedLineageScope(token, slot, model, credential, body)
	if !ok {
		return body
	}
	root, items, ok := toolHistoryInput(body)
	if !ok {
		return body
	}
	c.Set(encryptedLineageScopeKey, scope)
	h.mu.Lock()
	h.prune(time.Now())
	known := make(map[[32]byte]bool)
	for k, e := range h.entries {
		if k.scope == scope {
			known[k.item] = e.drop
		}
	}
	h.mu.Unlock()
	if len(known) == 0 {
		return body
	}
	hits := 0
	// Preserve then drop can form a two-step chain on the same original item.
	for pass := 0; pass < 2; pass++ {
		output := make([]json.RawMessage, 0, len(items))
		for _, item := range items {
			if drop, found := known[toolHistoryDigest([]json.RawMessage{item})]; found {
				if repaired, changed := encryptedRecoveryItem(item, drop); changed {
					output = append(output, repaired...)
					hits++
					continue
				}
			}
			output = append(output, item)
		}
		items = output
	}
	if hits == 0 || len(items) == 0 {
		return body
	}
	root["input"], _ = json.Marshal(items)
	out, err := json.Marshal(root)
	if err != nil {
		return body
	}
	c.Set("codex_encrypted_lineage_hits", c.GetInt("codex_encrypted_lineage_hits")+hits)
	log.Infof("codex encrypted lineage: model=%s scope=%x reused=%d", model, scope[:6], hits)
	return out
}
