package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
	"github.com/wjsoj/cc-core/auth"
)

const toolHistoryTTL = 15 * time.Minute
const toolHistoryMaxOutput = 256 << 10
const toolHistoryMaxEntries = 128 // At most 32 MiB of output; no request bodies retained.

type toolHistoryKey struct {
	scope, prefix [32]byte
	count         int
}
type toolHistoryEntry struct {
	output    []json.RawMessage
	digest    [32]byte
	expires   time.Time
	ambiguous bool
	ticket    uint64
}
type codexToolHistory struct {
	mu       sync.Mutex
	sequence uint64
	entries  map[toolHistoryKey]toolHistoryEntry
}

// Scope requires an explicit conversation identifier and the authenticated caller.
// A prompt/content hash or user id is NOT a conversation identifier. Slot and
// caller boundaries keep concurrent users/windows from borrowing tool results.
func toolHistoryScope(token, slot string, body []byte) ([32]byte, bool) {
	var zero [32]byte
	if token == "" {
		return zero, false
	}
	anchor, source := codexConversationAnchor(body)
	if anchor == "" || (source != anchorCacheKey && source != anchorMetadata) {
		return zero, false
	}
	key, _ := json.Marshal([]string{token, slot, anchor})
	return sha256.Sum256(key), true
}

func toolHistoryInput(body []byte) (map[string]json.RawMessage, []json.RawMessage, bool) {
	if len(body) > 4<<20 {
		return nil, nil, false
	}
	root, ok := uniqueRawObject(body)
	if !ok {
		return nil, nil, false
	}
	if rawJSONString(root["previous_response_id"]) != "" {
		return nil, nil, false
	}
	conv := bytes.TrimSpace(root["conversation"])
	if len(conv) > 0 && !bytes.Equal(conv, []byte("null")) && !bytes.Equal(conv, []byte(`""`)) {
		return nil, nil, false
	}
	var items []json.RawMessage
	if json.Unmarshal(root["input"], &items) != nil || len(items) == 0 || len(items) > 4096 {
		return nil, nil, false
	}
	for _, raw := range items {
		m, ok := uniqueRawObject(raw)
		if !ok || rawJSONString(m["type"]) == "item_reference" {
			return nil, nil, false
		}
	}
	return root, items, true
}

// Compact, never float-decode: whitespace is immaterial, key order changes
// conservatively miss rather than collapse distinct or duplicate-key inputs.
func toolHistoryDigest(items []json.RawMessage) [32]byte {
	raw, _ := json.Marshal(items)
	return sha256.Sum256(raw)
}

// A second generation from the same prefix invalidates automatic linkage even
// if it fails before completion. A client may have executed a tool emitted by
// that partial response, so the previous successful response is no longer proof.
func (h *codexToolHistory) begin(token, slot string, body []byte) uint64 {
	if h == nil {
		return 0
	}
	scope, ok := toolHistoryScope(token, slot, body)
	if !ok {
		return 0
	}
	_, input, ok := toolHistoryInput(body)
	if !ok || apiWSMissingCallID(body) {
		return 0
	}
	key := toolHistoryKey{scope: scope, prefix: toolHistoryDigest(input), count: len(input)}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pruneLocked()
	if old, ok := h.entries[key]; ok {
		old.ambiguous = true
		old.output = nil
		h.entries[key] = old
		return 0
	}
	if len(h.entries) >= toolHistoryMaxEntries {
		return 0
	}
	h.sequence++
	h.entries[key] = toolHistoryEntry{expires: time.Now().Add(toolHistoryTTL), ticket: h.sequence}
	return h.sequence
}

func (h *codexToolHistory) pruneLocked() {
	if h.entries == nil {
		h.entries = make(map[toolHistoryKey]toolHistoryEntry)
	}
	now := time.Now()
	for k, e := range h.entries {
		if !now.Before(e.expires) {
			delete(h.entries, k)
		}
	}

}

func (h *codexToolHistory) remember(token, slot string, body, response []byte, ticket uint64) {
	if h == nil || ticket == 0 || len(response) > toolHistoryMaxOutput {
		return
	}
	scope, ok := toolHistoryScope(token, slot, body)
	if !ok {
		return
	}
	_, input, ok := toolHistoryInput(body)
	if !ok || apiWSMissingCallID(body) {
		return
	}
	root, ok := uniqueRawObject(response)
	if !ok || rawJSONString(root["status"]) != "completed" {
		return
	}
	var output []json.RawMessage
	if json.Unmarshal(root["output"], &output) != nil || len(output) == 0 {
		return
	}
	calls := 0
	for _, raw := range output {
		m, ok := uniqueRawObject(raw)
		if !ok {
			return
		}
		kind := rawJSONString(m["type"])
		if kind != "function_call" && kind != "message" && kind != "reasoning" {
			return
		}
		if kind == "function_call" {
			if rawJSONString(m["call_id"]) == "" {
				return
			}
			calls++
		}
	}
	if calls == 0 {
		// Completed responses without tool calls cannot supply a missing result.
		// Release their pending slots; keep ambiguous generations protected.
		key := toolHistoryKey{scope: scope, prefix: toolHistoryDigest(input), count: len(input)}
		h.mu.Lock()
		if old, ok := h.entries[key]; ok && old.ticket == ticket && !old.ambiguous {
			delete(h.entries, key)
		}
		h.mu.Unlock()
		return
	}
	key := toolHistoryKey{scope: scope, prefix: toolHistoryDigest(input), count: len(input)}
	digest := toolHistoryDigest(output)
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	old, exists := h.entries[key]
	if !exists || old.ticket != ticket || old.ambiguous || !now.Before(old.expires) {
		return
	}
	if old.digest != ([32]byte{}) && old.digest != digest {
		old.ambiguous = true
		old.output = nil
		h.entries[key] = old
		return
	}
	old.output = output
	old.digest = digest
	h.entries[key] = old
}

func (h *codexToolHistory) repair(token, slot string, body []byte) ([]byte, string) {
	if h == nil {
		return body, "cache_unavailable"
	}
	scope, ok := toolHistoryScope(token, slot, body)
	if !ok {
		return body, "no_explicit_session"
	}
	root, input, ok := toolHistoryInput(body)
	if !ok {
		return body, "state_or_history_unavailable"
	}
	// The incoming prefix must match exactly the input that generated a cached
	// response. Only a suffix of tool results is eligible; never insert into a
	// modified, compacted, branched, or partial transcript by positional guess.
	first := -1
	for i, raw := range input {
		m, _ := uniqueRawObject(raw)
		if rawJSONString(m["type"]) == "function_call_output" && rawJSONString(m["call_id"]) == "" {
			first = i
			break
		}
	}
	if first < 1 {
		return body, "no_matching_prefix"
	}
	h.mu.Lock()
	var candidate *toolHistoryEntry
	var count int
	for key, e := range h.entries {
		if key.scope != scope || key.count > first || !time.Now().Before(e.expires) {
			continue
		}
		if toolHistoryDigest(input[:key.count]) != key.prefix {
			continue
		}
		suffixOK := true
		for _, raw := range input[key.count:] {
			m, _ := uniqueRawObject(raw)
			if rawJSONString(m["type"]) != "function_call_output" {
				suffixOK = false
				break
			}
		}
		if !suffixOK {
			continue
		}
		if e.ambiguous || len(e.output) == 0 || candidate != nil {
			h.mu.Unlock()
			return body, "ambiguous_cached_history"
		}
		copyEntry := e
		candidate = &copyEntry
		count = key.count
	}
	h.mu.Unlock()
	if candidate == nil {
		return body, "cache_miss"
	}
	hydrated := make([]json.RawMessage, 0, len(input)+len(candidate.output))
	hydrated = append(hydrated, input[:count]...)
	hydrated = append(hydrated, candidate.output...)
	hydrated = append(hydrated, input[count:]...)
	root["input"], _ = json.Marshal(hydrated)
	raw, _ := json.Marshal(root)
	repaired, report := repairCodexToolResults(raw)
	if report.Repaired == 0 || apiWSMissingCallID(repaired) {
		return body, "cached_linkage_ambiguous"
	}
	return repaired, "restored_original_calls"
}

func (s *Server) prepareCodexToolHistory(c *gin.Context, provider, path, model, token, slot string, body []byte) []byte {
	if provider != auth.ProviderOpenAI || path != "/v1/responses" || !cachedAPIWSMissingCallID(c, body) {
		return body
	}
	// Prefer request-local linkage; the cache is only a fallback.
	if _, report := repairCodexToolResults(body); report.Repaired > 0 {
		return body
	}
	out, reason := s.codexToolHistory.repair(token, slot, body)
	if !c.GetBool("codex_tool_history_logged") {
		c.Set("codex_tool_history_logged", true)
		log.Infof("codex tool history: model=%s recovered=%t reason=%s", model, !bytes.Equal(body, out), reason)
	}
	if !bytes.Equal(body, out) {
		c.Set("codex_tool_repaired_http", true)
	}
	return out
}
