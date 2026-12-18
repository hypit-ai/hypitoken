package server

import (
	"encoding/json"

	"github.com/gin-gonic/gin"
)

// The operator explicitly authorized losing rejected opaque history as a last
// resort. Never run on a healthy request or discard ordinary task/tool records.
func dropRejectedCodexCiphertext(body []byte) ([]byte, bool) {
	root, ok := uniqueRawObject(body)
	if !ok {
		return body, false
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
		if (typ == "reasoning" || typ == "compaction") && rawJSONString(item["encrypted_content"]) != "" {
			changed = true
			// Preserve public reasoning summaries without the rejected opaque state.
			if typ == "reasoning" {
				var summaries []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				}
				if json.Unmarshal(item["summary"], &summaries) == nil {
					for _, summary := range summaries {
						if summary.Type == "summary_text" && summary.Text != "" {
							msg, _ := json.Marshal(map[string]any{"role": "assistant", "content": summary.Text})
							output = append(output, msg)
						}
					}
				}
			}
			continue
		}
		if typ == "agent_message" {
			var parts []json.RawMessage
			if json.Unmarshal(item["content"], &parts) != nil {
				return body, false
			}
			kept := make([]json.RawMessage, 0, len(parts))
			removed := false
			for _, part := range parts {
				block, ok := uniqueRawObject(part)
				if !ok {
					return body, false
				}
				if rawJSONString(block["type"]) == "encrypted_content" {
					removed = true
					changed = true
					continue
				}
				kept = append(kept, part)
			}
			if removed {
				if len(kept) == 0 {
					continue
				}
				item["content"], _ = json.Marshal(kept)
				raw, _ = json.Marshal(item)
			}
		}
		output = append(output, raw)
	}
	if !changed {
		return body, false
	}
	// Even a task consisting solely of a damaged agent message must be able to
	// return an honest response; never invent its missing instructions.
	if len(output) == 0 {
		msg, _ := json.Marshal(map[string]string{"role": "user", "content": "The earlier encrypted context is unavailable. Respond using any remaining context; if no task remains, ask what to do next."})
		output = append(output, msg)
	}
	root["input"], _ = json.Marshal(output)
	out, err := json.Marshal(root)
	return out, err == nil
}

func nextCodexEncryptedRecovery(c *gin.Context, body []byte) ([]byte, bool) {
	return nextCodexEncryptedRecoveryAtBoundary(c, body, c.GetBool("codex_encrypted_preoutput_retry"))
}

// beforeOutput may only be true inside the SSE relay's !sentAny callback.
// A transport keepalive can commit HTTP headers without committing model output.
func nextCodexEncryptedRecoveryAtBoundary(c *gin.Context, body []byte, beforeOutput bool) ([]byte, bool) {
	if (!beforeOutput && c.Writer.Written()) || c.Request.Context().Err() != nil {
		return body, false
	}
	if !c.GetBool("codex_encrypted_preserve_tried") {
		c.Set("codex_encrypted_preserve_tried", true)
		out, changed, toolParts := encryptedRecoveryStage(body, false)
		if changed {
			noteEncryptedLineage(c, body, false)
			c.Set("codex_encrypted_tool_parts", toolParts)
			c.Set(codexPortableHistoryKey, out)
			return out, true
		}
	}
	if !c.GetBool("codex_encrypted_drop_tried") {
		c.Set("codex_encrypted_drop_tried", true)
		out, changed, toolParts := encryptedRecoveryStage(body, true)
		if changed {
			noteEncryptedLineage(c, body, true)
			c.Set("codex_encrypted_tool_parts", toolParts)
			c.Set(codexPortableHistoryKey, out)
			return out, true
		}
	}
	return body, false
}

// Normalize native error and response.failed envelopes without matching prose.
func codexEncryptedSSEError(payload []byte) []byte {
	var frame struct {
		Type     string          `json:"type"`
		Error    json.RawMessage `json:"error"`
		Response struct {
			Error json.RawMessage `json:"error"`
		} `json:"response"`
		Code string `json:"code"`
	}
	if json.Unmarshal(payload, &frame) != nil || (frame.Type != "error" && frame.Type != "response.failed") {
		return nil
	}
	e := frame.Error
	if len(e) == 0 {
		e = frame.Response.Error
	}
	if len(e) == 0 && frame.Code != "" {
		e = payload
	}
	if len(e) == 0 {
		return nil
	}
	out, _ := json.Marshal(map[string]json.RawMessage{"error": e})
	if codexEncryptedHistoryRejected(400, out) {
		return out
	}
	return nil
}
