package server

import (
	"bytes"
	"encoding/json"
	"io"

	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
	"github.com/wjsoj/cc-core/auth"
)

// Only structural counts are logged. Never log call IDs, tool names, arguments,
// outputs or the conversation. Repair uses this request alone, not other users'
// state or a guessed/generated identifier.
type codexToolRepairReport struct {
	Calls          int
	CallsWithoutID int
	MissingOutputs int
	Repaired       int
	Reason         string
}

// uniqueRawObject retains nested JSON as RawMessage (including large integers)
// and refuses duplicate keys in the objects that repair would rewrite.
func uniqueRawObject(raw []byte) (map[string]json.RawMessage, bool) {
	d := json.NewDecoder(bytes.NewReader(raw))
	tok, err := d.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, false
	}
	fields := map[string]json.RawMessage{}
	for d.More() {
		tok, err = d.Token()
		if err != nil {
			return nil, false
		}
		key, ok := tok.(string)
		if !ok {
			return nil, false
		}
		if _, exists := fields[key]; exists {
			return nil, false
		}
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return nil, false
		}
		fields[key] = value
	}
	if tok, err = d.Token(); err != nil || tok != json.Delim('}') {
		return nil, false
	}
	if _, err = d.Token(); err != io.EOF {
		return nil, false
	}
	return fields, true
}
func rawJSONString(raw json.RawMessage) string { var s string; _ = json.Unmarshal(raw, &s); return s }

func repairCodexToolResults(body []byte) ([]byte, codexToolRepairReport) {
	report := codexToolRepairReport{}
	root, ok := uniqueRawObject(body)
	if !ok {
		report.Reason = "invalid_or_duplicate_keys"
		return body, report
	}
	// An incremental continuation is not full HTTP context. Adding call_id alone
	// cannot make it stateless; preserve the existing connection requirement.
	conversation := bytes.TrimSpace(root["conversation"])
	if rawJSONString(root["previous_response_id"]) != "" || (len(conversation) > 0 && !bytes.Equal(conversation, []byte("null")) && !bytes.Equal(conversation, []byte(`""`))) {
		report.Reason = "connection_state_required"
		return body, report
	}
	var items []json.RawMessage
	if json.Unmarshal(root["input"], &items) != nil {
		report.Reason = "no_inline_history"
		return body, report
	}
	parsed := make([]map[string]json.RawMessage, len(items))
	for i, item := range items {
		m, ok := uniqueRawObject(item)
		if !ok {
			report.Reason = "invalid_or_duplicate_item_keys"
			return body, report
		}
		parsed[i] = m
		// A reference may hide another pending function call. Counting only the
		// visible calls would falsely turn an ambiguous history into a unique one.
		if rawJSONString(m["type"]) == "item_reference" {
			report.Reason = "referenced_history_required"
			return body, report
		}
		switch rawJSONString(m["type"]) {
		case "function_call":
			report.Calls++
			if rawJSONString(m["call_id"]) == "" {
				report.CallsWithoutID++
			}
		case "function_call_output":
			if rawJSONString(m["call_id"]) == "" {
				report.MissingOutputs++
			}
		}
	}
	if report.MissingOutputs == 0 {
		return body, report
	}
	pending := map[string]bool{}
	seen := map[string]bool{}
	unknownPending := 0
	repairs := map[int]string{}
	aliases := map[int]bool{}
	for i, m := range parsed {
		switch rawJSONString(m["type"]) {
		case "function_call":
			id := rawJSONString(m["call_id"])
			if id == "" {
				unknownPending++
				continue
			}
			if seen[id] {
				report.Reason = "duplicate_call_id"
				return body, report
			}
			seen[id] = true
			pending[id] = true
		case "function_call_output":
			id := rawJSONString(m["call_id"])
			if id != "" {
				if !pending[id] {
					report.Reason = "unmatched_existing_output"
					return body, report
				}
				delete(pending, id)
				continue
			}
			// A supplied alias is an explicit association, but it must name an actual
			// preceding unresolved function call. Never overwrite a conflicting alias.
			alias := rawJSONString(m["tool_call_id"])
			if alias != "" {
				if !pending[alias] {
					report.Reason = "unmatched_output_reference"
					return body, report
				}
				id = alias
				aliases[i] = true
			} else if unknownPending == 0 && len(pending) == 1 {
				// Exactly one unresolved call at this point in the inline transcript.
				// This is unique linkage, not positional pairing of parallel calls.
				for candidate := range pending {
					id = candidate
				}
			} else {
				report.Reason = "ambiguous_or_missing_call_history"
				return body, report
			}
			repairs[i] = id
			delete(pending, id)
		}
	}
	// Transactional: if ANY missing output was ambiguous, nothing above mutated
	// the request. Never submit a partially repaired history to another transport.
	if len(repairs) != report.MissingOutputs {
		report.Reason = "incomplete_repair"
		return body, report
	}
	for i, id := range repairs {
		encoded, _ := json.Marshal(id)
		parsed[i]["call_id"] = encoded
		if aliases[i] {
			delete(parsed[i], "tool_call_id")
		}
		raw, err := json.Marshal(parsed[i])
		if err != nil {
			return body, report
		}
		items[i] = raw
	}
	input, err := json.Marshal(items)
	if err != nil {
		return body, report
	}
	root["input"] = input
	out, err := json.Marshal(root)
	if err != nil {
		return body, report
	}
	report.Repaired = len(repairs)
	report.Reason = "unique_inline_linkage"
	return out, report
}

func prepareCodexToolResults(c *gin.Context, provider, path, model string, body []byte) []byte {
	if provider != auth.ProviderOpenAI || path != "/v1/responses" || !cachedAPIWSMissingCallID(c, body) {
		return body
	}
	out, report := repairCodexToolResults(body)
	if report.Repaired > 0 {
		c.Set("codex_tool_repaired_http", true)
	}
	const loggedKey = "codex_tool_call_repair_logged"
	if !c.GetBool(loggedKey) {
		c.Set(loggedKey, true)
		log.Infof("codex tool linkage: model=%s calls=%d calls_without_id=%d missing_outputs=%d repaired=%d reason=%s", model, report.Calls, report.CallsWithoutID, report.MissingOutputs, report.Repaired, report.Reason)
	}
	return out
}
