package server

import "encoding/json"

// Discovery only. Never publish additional upstream or configured aliases.
func listedCodexModel(id string) bool {
	switch id {
	case "gpt-6.3-astra", "gpt-6.2-astra", "gpt-6.2-sol",
		"gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-astra", "gpt-6-sol",
		"gpt-5.6-sol", "gpt-5.6-terra":
		return true
	}
	return false
}

// Keep OAuth metadata and model order intact, including unknown fields.
func filterOAuthCatalog(body []byte) []byte {
	var doc map[string]json.RawMessage
	var models []json.RawMessage
	if json.Unmarshal(body, &doc) != nil || json.Unmarshal(doc["models"], &models) != nil {
		return body
	}
	kept := models[:0]
	for _, raw := range models {
		var entry struct {
			Slug string `json:"slug"`
		}
		if json.Unmarshal(raw, &entry) == nil && listedCodexModel(entry.Slug) {
			kept = append(kept, raw)
		}
	}
	if len(kept) == len(models) {
		return body
	}
	doc["models"], _ = json.Marshal(kept)
	filtered, _ := json.Marshal(doc)
	return filtered
}
