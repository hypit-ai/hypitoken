package server

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/wjsoj/cc-core/apicompat"
)

const unavailableEncryptedToolOutput = "[Previous tool result unavailable: the upstream rejected its encrypted content. This is not a successful or empty tool result. Do not infer its contents or repeat actions with side effects. Use remaining context, retrieve the result safely, or ask the user for the missing information.]"

// Called only after a structured decryption rejection. Preserve the result item,
// call ID, ordinary content and media. Opaque data is explicitly unavailable,
// never presented as decrypted text or silently replaced by an empty result.
func repairRejectedCodexToolCiphertext(body []byte, dropOpaque bool) ([]byte, int) {
	root, ok := uniqueRawObject(body)
	if !ok {
		return body, 0
	}
	for _, key := range []string{"previous_response_id", "conversation"} {
		v := bytes.TrimSpace(root[key])
		if len(v) > 0 && !bytes.Equal(v, []byte("null")) && !bytes.Equal(v, []byte(`""`)) {
			return body, 0
		}
	}
	var input []json.RawMessage
	if json.Unmarshal(root["input"], &input) != nil {
		return body, 0
	}
	count := 0
	for i, raw := range input {
		item, ok := uniqueRawObject(raw)
		if !ok {
			return body, 0
		}
		typ := rawJSONString(item["type"])
		if typ == "item_reference" {
			return body, 0
		}
		if typ != "function_call_output" && typ != "custom_tool_call_output" {
			continue
		}
		// Strings (including JSON-looking strings) are real tool output.
		v := bytes.TrimSpace(item["output"])
		if len(v) == 0 || v[0] != '[' {
			continue
		}
		var parts []json.RawMessage
		if json.Unmarshal(v, &parts) != nil {
			return body, 0
		}
		changed := false
		for j, rawPart := range parts {
			part, ok := uniqueRawObject(rawPart)
			if !ok {
				return body, 0
			}
			if rawJSONString(part["type"]) != "encrypted_content" {
				continue
			}
			// Do not discard unknown future fields or guess an encoded format.
			if len(part) != 2 {
				return body, 0
			}
			var text string
			if json.Unmarshal(part["encrypted_content"], &text) != nil || text == "" {
				return body, 0
			}
			if !clearlyPlainAgentTask(text) {
				if !dropOpaque {
					continue
				}
				text = unavailableEncryptedToolOutput
			}
			parts[j], _ = json.Marshal(map[string]string{"type": "input_text", "text": text})
			changed = true
			count++
		}
		if changed {
			item["output"], _ = json.Marshal(parts)
			input[i], _ = json.Marshal(item)
		}
	}
	if count == 0 {
		return body, 0
	}
	root["input"], _ = json.Marshal(input)
	out, err := json.Marshal(root)
	if err != nil {
		return body, 0
	}
	return out, count
}

// Errors may contain user text. Persist only a bounded machine code, never the
// upstream message, parameter, request body, or encrypted content.
func codexStreamFailure(payload []byte) error {
	failure := apicompat.ResponseFailure(payload)
	if failure == nil {
		return nil
	}
	code := failure.Code
	if code == "" || len(code) > 80 {
		code = "unspecified"
	}
	for _, r := range code {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.') {
			code = "unspecified"
			break
		}
	}
	return fmt.Errorf("upstream Responses failure: %s", code)
}
