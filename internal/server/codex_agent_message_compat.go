package server

import (
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"
)

// This is not a decryptor. Recover recognizable plaintext mislabeled by a
// compatible provider only after an explicit upstream decryption rejection.
// Genuine or possibly encoded ciphertext and ambiguous strings stay intact.
func clearlyPlainAgentTask(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	text := strings.TrimSpace(s)
	if text == "" || strings.HasPrefix(text, "gAAAA") || strings.HasPrefix(text, "-----BEGIN") || json.Valid([]byte(text)) {
		return false
	}
	encoded, letters, nonASCII := true, 0, 0
	for _, r := range text {
		if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
			return false
		}
		if unicode.IsLetter(r) {
			letters++
			if r > 127 {
				nonASCII++
			}
		}
		if unicode.IsSpace(r) {
			continue
		}
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || strings.ContainsRune("_+/-=", r)) {
			encoded = false
		}
	}
	// Reject whitespace-wrapped base64/JWE as well as ambiguous short text.
	if encoded || strings.Count(text, ".") >= 2 {
		return false
	}
	return nonASCII >= 4 || (letters >= 8 && len(strings.Fields(text)) >= 3 && strings.ContainsAny(text, ".:!?;\n\"'`(),"))
}

func repairPlainAgentCipherParts(body, _ []byte) ([]byte, int) {
	root, ok := uniqueRawObject(body)
	if !ok {
		return body, 0
	}
	var input []json.RawMessage
	if json.Unmarshal(root["input"], &input) != nil {
		return body, 0
	}
	// Relays may rewrite item IDs. Inspect the payload itself after rejection;
	// never use a returned ID to decide whether opaque bytes are plaintext.
	count := 0
	for i, raw := range input {
		item, ok := uniqueRawObject(raw)
		if !ok {
			return body, 0
		}
		if rawJSONString(item["type"]) != "agent_message" {
			continue
		}
		var content []json.RawMessage
		if json.Unmarshal(item["content"], &content) != nil {
			return body, 0
		}
		changed := false
		for j, part := range content {
			block, ok := uniqueRawObject(part)
			if !ok {
				return body, 0
			}
			if rawJSONString(block["type"]) != "encrypted_content" || len(block) != 2 {
				continue
			}
			text := rawJSONString(block["encrypted_content"])
			if !clearlyPlainAgentTask(text) {
				continue
			}
			content[j], _ = json.Marshal(map[string]string{"type": "input_text", "text": text})
			changed = true
			count++
		}
		if changed {
			item["content"], _ = json.Marshal(content)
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
