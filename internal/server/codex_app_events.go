package server

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
	"github.com/wjsoj/cc-core/auth"
)

// Desktop task/delegation/automation notifications are encoded as function outputs
// even though no model function call exists. They are application context, not a
// broken tool invocation. Preserve their text in a user message instead of
// inventing call IDs, dropping the task, or forcing a WS-only route.
func codexAppEventName(m map[string]json.RawMessage) string {
	name := rawJSONString(m["name"])
	namespace := rawJSONString(m["namespace"])
	if namespace != "" && namespace != "codex_app" {
		return ""
	}
	name = strings.TrimPrefix(name, "codex_app__")
	switch name {
	case "create_thread", "send_message_to_thread", "automation_update":
		return name
	}
	return ""
}

func normalizeCodexAppEvents(body []byte) ([]byte, int) {
	root, ok := uniqueRawObject(body)
	if !ok {
		return body, 0
	}
	// Do not turn connection-dependent requests into stateless HTTP requests.
	if rawJSONString(root["previous_response_id"]) != "" {
		return body, 0
	}
	conv := bytes.TrimSpace(root["conversation"])
	if len(conv) > 0 && !bytes.Equal(conv, []byte("null")) && !bytes.Equal(conv, []byte(`""`)) {
		return body, 0
	}
	var input []json.RawMessage
	if json.Unmarshal(root["input"], &input) != nil {
		return body, 0
	}
	parsed := make([]map[string]json.RawMessage, len(input))
	for i, raw := range input {
		m, ok := uniqueRawObject(raw)
		if !ok || rawJSONString(m["type"]) == "item_reference" {
			return body, 0
		}
		parsed[i] = m
	}
	// A real pending invocation of the same tool takes precedence. Never turn
	// its ambiguous result into an application event to bypass validation.
	pending := map[string]string{}
	unknownPending := map[string]bool{}
	converted := 0
	for i, m := range parsed {
		switch rawJSONString(m["type"]) {
		case "function_call":
			name := codexAppEventName(m)
			id := rawJSONString(m["call_id"])
			if id != "" {
				pending[id] = name
			} else if name != "" {
				unknownPending[name] = true
			}
		case "function_call_output":
			id := rawJSONString(m["call_id"])
			if id != "" {
				delete(pending, id)
				continue
			}
			// Wrong-typed IDs are malformed inputs, not missing desktop metadata.
			if raw, exists := m["call_id"]; exists && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) && !bytes.Equal(bytes.TrimSpace(raw), []byte(`""`)) {
				continue
			}
			if rawJSONString(m["tool_call_id"]) != "" {
				continue
			}
			name := codexAppEventName(m)
			if name == "" || unknownPending[name] {
				continue
			}
			realCall := false
			for _, n := range pending {
				if n == name {
					realCall = true
					break
				}
			}
			if realCall {
				continue
			}
			var output string
			if json.Unmarshal(m["output"], &output) != nil || bytes.Equal(bytes.TrimSpace(m["output"]), []byte("null")) {
				continue
			}
			// The original output is retained exactly as text. Desktop-only IDs and
			// metadata are not valid Responses message fields; never promote to system.
			msg := struct {
				Type    string `json:"type"`
				Role    string `json:"role"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			}{Type: "message", Role: "user"}
			msg.Content = append(msg.Content, struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}{Type: "input_text", Text: "[Codex desktop application context: " + name + "]\n" + output})
			input[i], _ = json.Marshal(msg)
			converted++
		}
	}
	if converted == 0 {
		return body, 0
	}
	root["input"], _ = json.Marshal(input)
	out, err := json.Marshal(root)
	if err != nil {
		return body, 0
	}
	return out, converted
}

func prepareCodexAppEvents(c *gin.Context, provider, path, model string, body []byte) []byte {
	if provider != auth.ProviderOpenAI || path != "/v1/responses" || !cachedAPIWSMissingCallID(c, body) {
		return body
	}
	out, n := normalizeCodexAppEvents(body)
	if n == 0 && !c.GetBool("codex_app_shape_logged") {
		c.Set("codex_app_shape_logged", true)
		var request struct {
			Input []map[string]json.RawMessage `json:"input"`
		}
		missing, named, known, appNS, stringOutputs := 0, 0, 0, 0, 0
		if json.Unmarshal(body, &request) == nil {
			for _, item := range request.Input {
				if rawJSONString(item["type"]) != "function_call_output" || rawJSONString(item["call_id"]) != "" {
					continue
				}
				missing++
				if rawJSONString(item["name"]) != "" {
					named++
				}
				if codexAppEventName(item) != "" {
					known++
				}
				if rawJSONString(item["namespace"]) == "codex_app" {
					appNS++
				}
				var text string
				if json.Unmarshal(item["output"], &text) == nil && !bytes.Equal(bytes.TrimSpace(item["output"]), []byte("null")) {
					stringOutputs++
				}
			}
		}
		log.Infof("codex app context shape: model=%s missing=%d named=%d known_app=%d app_namespace=%d string_outputs=%d", model, missing, named, known, appNS, stringOutputs)
	}

	if n > 0 {
		c.Set("codex_tool_repaired_http", true)
		c.Set("codex_app_events_normalized", c.GetInt("codex_app_events_normalized")+n)
		log.Infof("codex app context: model=%s normalized=%d missing_call_id_remaining=%t", model, n, apiWSMissingCallID(out))
	}
	return out
}
