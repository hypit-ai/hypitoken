package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wjsoj/cc-core/auth"
)

func TestOrphanStructuredOutputPreservesMedia(t *testing.T) {
	// A page rendered by a document tool must remain a vision input, not a
	// base64 string inside input_text. No live inference is needed to verify it.
	parts := []json.RawMessage{
		json.RawMessage(`{"type":"input_text","text":"page 1"}`),
		json.RawMessage(`{"type":"input_image","image_url":"data:image/png;base64,cGFnZQ==","detail":"original"}`),
		json.RawMessage(`{"type":"input_text","text":"page 2"}`),
		json.RawMessage(`{"type":"input_image","file_id":"file_fixture","detail":"high"}`),
		json.RawMessage(`{"type":"input_audio","audio_url":"data:audio/wav;base64,YXVkaW8="}`),
		json.RawMessage(`{"type":"input_file","filename":"report.txt","file_data":"data:text/plain;base64,cmVwb3J0"}`),
	}
	output, _ := json.Marshal(parts)
	body := []byte(`{"input":[{"type":"function_call_output","name":"read_document","extra":{"n":9007199254740993},"output":` + string(output) + `}]}`)
	out, n, reason := normalizeCodexOrphanContextReport(body)
	if n != 1 {
		t.Fatalf("conversion failed: %s", reason)
	}
	var got struct {
		Input []struct {
			Role    string
			Content []json.RawMessage
		}
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Input) != 1 || got.Input[0].Role != "user" || len(got.Input[0].Content) != len(parts)+1 {
		t.Fatalf("structured tool output lost its modalities: %s", out)
	}
	for i, part := range parts {
		if !bytes.Equal(got.Input[0].Content[i+1], part) {
			t.Fatalf("content %d changed", i)
		}
	}
	meta := string(got.Input[0].Content[0])
	if !bytes.Contains([]byte(meta), []byte("9007199254740993")) || bytes.Contains([]byte(meta), []byte("base64")) {
		t.Fatal("metadata lost or media duplicated into text")
	}
	again, n, _ := normalizeCodexOrphanContextReport(out)
	if n != 0 || !bytes.Equal(again, out) {
		t.Fatal("not idempotent")
	}
}

func TestOrphanMediaReachesHTTPUpstreamAcrossTurns(t *testing.T) {
	for _, direct := range []bool{false, true} {
		t.Run(map[bool]string{true: "direct", false: "failover"}[direct], func(t *testing.T) {
			hits := 0
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits++
				body, _ := io.ReadAll(r.Body)
				var req struct {
					Input []struct {
						Output  json.RawMessage
						Type    string
						CallID  string `json:"call_id"`
						Content []struct {
							Type     string
							ImageURL string `json:"image_url"`
						}
					}
				}
				if err := json.Unmarshal(body, &req); err != nil {
					t.Error(err)
				}
				images := 0
				for _, item := range req.Input {
					if strings.Contains(string(item.Output), "data:image/png;base64,cGFnZQ==") {
						images++
					}
					for _, part := range item.Content {
						if part.Type == "input_image" && part.ImageURL == "data:image/png;base64,cGFnZQ==" {
							images++
						}
					}
				}
				if images != 1 || len(req.Input) < 4 || req.Input[1].CallID != "completed" || req.Input[2].CallID != "completed" {
					t.Error("media or original linked tool history lost")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":2}}}\n\n")
			}))
			defer up.Close()
			a := codexAPIKeyCred("media")
			s := codexAPIKeyTestServer(up.URL)
			s.pool = auth.NewPool(nil, []*auth.Auth{a}, time.Minute, false, "")
			for turn := 0; turn < 2; turn++ {
				followup := ""
				if turn > 0 {
					followup = `,{"role":"user","content":[{"type":"input_text","text":"refer to the same page"}]}`
				}
				body := []byte(`{"model":"gpt-6.2-astra","stream":true,"input":[{"role":"user","content":[{"type":"input_text","text":"read report"}]},{"type":"function_call","call_id":"completed","name":"read","arguments":"{}"},{"type":"function_call_output","call_id":"completed","output":"linked text"},{"type":"function_call_output","output":[{"type":"input_text","text":"page"},{"type":"input_image","image_url":"data:image/png;base64,cGFnZQ=="}]}` + followup + `]}`)
				c, w := newCodexContext(t, "/v1/responses", body)
				if direct {
					s.doForwardCodex(c, a, "/v1/responses", body, true, "gpt-6.2-astra", "tenant", "test", "slot", time.Now(), 1)
				} else {
					s.forwardWithFailover(c, auth.ProviderOpenAI, "/v1/responses", "gpt-6.2-astra", "tenant", "", "test", "slot", body, true, time.Now())
				}
				if w.Code != 200 || !strings.Contains(w.Body.String(), "response.completed") {
					t.Fatalf("status=%d", w.Code)
				}
			}
			if hits != 2 {
				t.Fatalf("hits=%d", hits)
			}
		})
	}
}

func TestOrphanUnsupportedStructuredOutputIsNotSilentlyFlattened(t *testing.T) {
	for _, output := range []string{
		`[{"type":"encrypted_content","encrypted_content":"opaque"}]`,
		`[{"type":"future_media","data":"opaque"}]`,
		`[{"type":"input_text","text":123}]`,
		`[{"type":"input_image"}]`,
		`[{"type":"input_text","type":"input_image","text":"duplicate"}]`,
		`[null]`,
	} {
		body := []byte(`{"input":[` + orphanItem + `,{"type":"function_call_output","output":` + output + `}]}`)
		out, n, _ := normalizeCodexOrphanContextReport(body)
		if n != 0 || !bytes.Equal(out, body) {
			t.Fatalf("lossy or partial conversion: %s", output)
		}
	}
}
