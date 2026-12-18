package server

import (
	"bytes"
	"encoding/json"
)

const codexPortableHistoryKey = "codex_portable_history"

func codexEncryptedHistoryRejected(status int, body []byte) bool {
	if status != 400 && status != 422 {
		return false
	}
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) != nil {
		return false
	}
	switch e.Error.Code {
	case "thinking_signature_invalid", "invalid_encrypted_content", "encrypted_context_invalid":
		return true
	}
	return false
}

// Recover only after an explicit rejection of opaque reasoning state. Ordinary
// messages and tool calls/results remain byte-semantically unchanged. Compaction
// and server-side references may contain the only copy of task context, so they
// cannot be discarded. Public reasoning summaries remain assistant context.
func portableCodexHistory(body []byte) ([]byte, bool) {
	root, ok := uniqueRawObject(body)
	if !ok {
		return body, false
	}
	for _, key := range []string{"previous_response_id", "conversation"} {
		v := bytes.TrimSpace(root[key])
		if len(v) > 0 && !bytes.Equal(v, []byte("null")) && !bytes.Equal(v, []byte(`""`)) {
			return body, false
		}
	}
	var input []json.RawMessage
	if json.Unmarshal(root["input"], &input) != nil {
		return body, false
	}
	output := make([]json.RawMessage, 0, len(input))
	changed := false
	for _, raw := range input {
		item, ok := uniqueRawObject(raw)
		if !ok {
			return body, false
		}
		typ := rawJSONString(item["type"])
		if typ == "compaction" || typ == "item_reference" {
			return body, false
		}
		enc := rawJSONString(item["encrypted_content"])
		if enc == "" {
			output = append(output, raw)
			continue
		}
		if typ != "reasoning" {
			return body, false
		}
		// Refuse unknown payload fields rather than silently losing future context.
		for key := range item {
			switch key {
			case "type", "id", "status", "encrypted_content", "summary":
			default:
				return body, false
			}
		}
		var summary []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if v := bytes.TrimSpace(item["summary"]); len(v) > 0 && !bytes.Equal(v, []byte("null")) {
			if json.Unmarshal(v, &summary) != nil {
				return body, false
			}
		}
		for _, s := range summary {
			if s.Type != "summary_text" {
				return body, false
			}
			if s.Text == "" {
				continue
			}
			msg, _ := json.Marshal(map[string]any{"type": "message", "role": "assistant", "content": []map[string]string{{"type": "output_text", "text": s.Text}}})
			output = append(output, msg)
		}
		changed = true
	}
	if !changed || len(output) == 0 {
		return body, false
	}
	root["input"], _ = json.Marshal(output)
	out, err := json.Marshal(root)
	return out, err == nil
}
