package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wjsoj/cc-core/auth"
)

func plainAgentFixture(task string) []byte {
	b, _ := json.Marshal(map[string]any{"model": "gpt-6.1-sol", "stream": true, "store": false, "instructions": "You are /root/test. Execute the task in the agent message.", "max_output_tokens": 512, "input": []any{map[string]any{"type": "agent_message", "id": "amsg_e2e_fixture", "author": "/root", "recipient": "/root/test", "content": []any{map[string]string{"type": "input_text", "text": "Message Type: NEW_TASK\nTask name: /root/test\nSender: /root\nPayload:\n"}, map[string]string{"type": "encrypted_content", "encrypted_content": task}}}}})
	return b
}

func TestPlainAgentCipherRepairPreservesPayload(t *testing.T) {
	body := plainAgentFixture("Reply with exactly AGENT_REPAIR_OK.\n保留这条完整任务。")
	out, n := repairPlainAgentCipherParts(body, []byte(`{"error":{"message":"The encrypted content for item amsg_e2e_fixture could not be verified."}}`))
	if n != 1 || !strings.Contains(string(out), "AGENT_REPAIR_OK") || strings.Contains(string(out), `"type":"encrypted_content"`) {
		t.Fatal("did not preserve and relabel the task")
	}
	var before, after map[string]json.RawMessage
	json.Unmarshal(body, &before)
	json.Unmarshal(out, &after)
	for _, key := range []string{"instructions", "model", "max_output_tokens", "stream", "store"} {
		if string(before[key]) != string(after[key]) {
			t.Fatal("changed unrelated top-level field")
		}
	}
	if _, n := repairPlainAgentCipherParts(out, nil); n != 0 {
		t.Fatal("not idempotent")
	}
	if _, n := repairPlainAgentCipherParts(body, []byte(`{"error":{"message":"The encrypted content for item amsg_other could not be verified."}}`)); n != 1 {
		t.Fatal("relay-rewritten ID prevented payload repair")
	}
}

func TestPlainAgentCipherGuard(t *testing.T) {
	for _, value := range []string{"gAAAAABreal_ciphertext_with_possible_damage!!", "YWJj ZGVm\nZ2hp", "eyJhbGciOiJkaXIifQ.abc.def.ghi.tag", `{"ciphertext":"secret","iv":"secret"}`, "short", "", "-----BEGIN ENCRYPTED MESSAGE-----\nabc"} {
		if _, n := repairPlainAgentCipherParts(plainAgentFixture(value), nil); n != 0 {
			t.Fatalf("converted possibly opaque data category")
		}
	}
	body := []byte(`{"input":[{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"Reply with exactly a test token.","encrypted_content":"other"}]}]}`)
	if _, n := repairPlainAgentCipherParts(body, nil); n != 0 {
		t.Fatal("accepted duplicate keys")
	}
}

func TestPlainAgentCipherForwardRecovery(t *testing.T) {
	hits := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"type":"encrypted_content"`) {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":{"code":"invalid_encrypted_content","message":"The encrypted content for item amsg_e2e_fixture could not be verified."}}`)
			return
		}
		if !strings.Contains(string(body), "EXACT_TASK_TOKEN") {
			t.Error("dropped task")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"EXACT_TASK_TOKEN\"}]}],\"usage\":{\"input_tokens\":10,\"output_tokens\":2}}}\n\n")
	}))
	defer up.Close()
	s := codexAPIKeyTestServer(up.URL)
	a := codexAPIKeyCred("fixture")
	a.BaseURL = up.URL
	body := plainAgentFixture("Reply with exactly EXACT_TASK_TOKEN.")
	c, w := newCodexContext(t, "/v1/responses", body)
	retry, done := s.doForwardCodex(c, a, "/v1/responses", body, true, "gpt-6.1-sol", "test-client", "test", "slot", time.Now(), 1)
	if retry || !done || hits != 2 || w.Code != 200 || !strings.Contains(w.Body.String(), "EXACT_TASK_TOKEN") {
		t.Fatalf("not recovered: hits=%d status=%d", hits, w.Code)
	}
}

// Opt-in live integration test: operator-owned root-only fixtures, no customer
// transcript, no production server/state/billing, no credential modifications.
func TestLivePlainAgentCipherRecovery(t *testing.T) { liveAgentRecovery(t, false) }

func TestLiveOpaqueAgentCipherRecovery(t *testing.T) { liveAgentRecovery(t, true) }

func liveAgentRecovery(t *testing.T, opaque bool) {
	if os.Getenv("HYPITOKEN_COMPAT_LIVE_TEST") != "1" {
		t.Skip("explicit live-test opt-in required")
	}
	fixtures := filepath.SplitList(os.Getenv("HYPITOKEN_COMPAT_FIXTURES"))
	if len(fixtures) == 0 {
		t.Skip("provide local fixture paths in HYPITOKEN_COMPAT_FIXTURES")
	}
	for _, fixture := range fixtures {
		name := filepath.Base(fixture)
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(fixture)
			if err != nil {
				t.Fatal("credential fixture unavailable")
			}
			var cfg struct {
				Key      string `json:"api_key"`
				Base     string `json:"base_url"`
				Disabled bool   `json:"disabled"`
			}
			if json.Unmarshal(data, &cfg) != nil || cfg.Disabled || cfg.Key == "" {
				t.Fatal("credential not eligible")
			}
			a := codexAPIKeyCred(name)
			a.BaseURL = cfg.Base
			a.AccessToken = cfg.Key
			s := codexAPIKeyTestServer(cfg.Base)
			canary := "GATEWAY_E2E_" + time.Now().UTC().Format("150405000000000")
			body := plainAgentFixture("Reply with exactly " + canary + ".")
			if opaque {
				body = plainAgentFixture("gAAAA_corrupted_historical_task")
				var root map[string]any
				json.Unmarshal(body, &root)
				root["instructions"] = "Respond to the latest user message using the available context."
				root["input"] = append(root["input"].([]any), map[string]string{"role": "user", "content": "Reply with exactly " + canary + "."})
				body, _ = json.Marshal(root)
			}
			c, w := newCodexContext(t, "/v1/responses", body)
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			c.Request = c.Request.WithContext(ctx)
			s.pool = auth.NewPool(nil, []*auth.Auth{a}, time.Minute, false, "")
			s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-6.1-sol", "e2e-canary-client", "", "e2e", "e2e", body, true, time.Now())
			preserved := false
			for _, line := range strings.Split(w.Body.String(), "\n") {
				if !strings.HasPrefix(line, "data:") {
					continue
				}
				var event struct {
					Type     string `json:"type"`
					Response struct {
						Status string `json:"status"`
						Output []struct {
							Content []struct {
								Type string `json:"type"`
								Text string `json:"text"`
							} `json:"content"`
						} `json:"output"`
					} `json:"response"`
				}
				if json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &event) != nil || event.Type != "response.completed" || event.Response.Status != "completed" {
					continue
				}
				for _, item := range event.Response.Output {
					for _, part := range item.Content {
						if part.Type == "output_text" && strings.TrimSpace(part.Text) == canary {
							preserved = true
						}
					}
				}
			}
			if w.Code != 200 || !preserved {
				t.Fatalf("live task-preservation gate failed: status=%d complete=%t", w.Code, strings.Contains(w.Body.String(), "response.completed"))
			}
			if _, repaired := c.Get(codexPortableHistoryKey); !repaired {
				t.Fatal("did not exercise gateway recovery")
			}
			if opaque && !c.GetBool("codex_encrypted_drop_tried") {
				t.Fatal("did not exercise opaque deletion fallback")
			}
			t.Log("PASS: real upstream rejection recovered by candidate gateway; terminal completion and exact task canary verified")
		})
	}
}
