package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wjsoj/cc-core/auth"
)

func readRelayManifest(t *testing.T, s *Server, version string) (map[string]map[string]any, []byte) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/v1/models?client_version="+version, nil)
	s.handleCodexModels(c)
	var doc struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]any{}
	for _, m := range doc.Models {
		out[m["slug"].(string)] = m
	}
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	return out, w.Body.Bytes()
}

func TestRelayManifestDeepSpaceOnly(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/models" || r.URL.Query().Get("client_version") == "" {
			t.Errorf("unexpected catalog request %s %s", r.Method, r.URL)
		}
		if r.Header.Get("Authorization") != "Bearer sk-relay-deep" {
			t.Error("missing upstream auth")
		}
		_, _ = w.Write([]byte(`{"models":[{"slug":"gpt-6.2-astra","supported_reasoning_levels":[{"effort":"high","description":"upstream high"},{"effort":"ultra","description":"upstream ultra"}],"multi_agent_version":"v2","multi_agent_reasoning_effort":"high","future_capability":{"limit":9007199254740993}},{"slug":"not-allowed"}]}`))
	}))
	defer upstream.Close()
	key := codexAPIKeyCred("deep")
	key.BaseURL = upstream.URL + "/v1"
	key.AllowedModels = []string{"gpt-6.2-astra"}
	s := codexGuardServer(key)
	models, body := readRelayManifest(t, s, "0.173.0")
	m := models["gpt-6.2-astra"]
	if len(models) != 1 || m == nil {
		t.Fatalf("wrong catalog: %s", body)
	}
	levels := m["supported_reasoning_levels"].([]any)
	if len(levels) != 2 || levels[1].(map[string]any)["effort"] != "ultra" || levels[1].(map[string]any)["description"] != "upstream ultra" {
		t.Fatal(levels)
	}
	if m["multi_agent_reasoning_effort"] != "high" || !strings.Contains(string(body), "9007199254740993") {
		t.Fatalf("metadata changed: %s", body)
	}
	if p := os.Getenv("CODEX_MANIFEST_FIXTURE"); p != "" {
		if err := os.WriteFile(p, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRelayManifestPlainListAndUnknownModel(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-6.2-sol"},{"id":"custom-model"}]}`))
	}))
	defer up.Close()
	key := codexAPIKeyCred("station")
	key.BaseURL = up.URL
	s := codexGuardServer(key)
	models, body := readRelayManifest(t, s, "0.173.0")
	if len(models) != 1 || models["gpt-6.2-sol"] == nil {
		t.Fatalf("unserved static models leaked: %s", body)
	}
	for slug, m := range models {
		for _, field := range []string{"support_verbosity", "experimental_supported_tools", "shell_type", "truncation_policy"} {
			if _, ok := m[field]; !ok {
				t.Fatalf("missing %s", field)
			}
		}
		ultra := false
		for _, v := range m["supported_reasoning_levels"].([]any) {
			level := v.(map[string]any)
			if _, ok := level["description"].(string); !ok {
				t.Fatal("missing description")
			}
			ultra = ultra || level["effort"] == "ultra"
		}
		if ultra != (slug == "gpt-6.2-sol") {
			t.Fatalf("wrong capabilities for %s", slug)
		}
	}
	old, _ := readRelayManifest(t, s, "0.140.0")
	for _, v := range old["gpt-6.2-sol"]["supported_reasoning_levels"].([]any) {
		if v.(map[string]any)["effort"] == "ultra" {
			t.Fatal("old-client compatibility lost")
		}
	}
}

func TestRelayManifestSwitchAndStaleCache(t *testing.T) {
	var fail atomic.Bool
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(503)
			return
		}
		_, _ = w.Write([]byte(`{"models":[{"slug":"gpt-6.2-sol","supported_reasoning_levels":[{"effort":"ultra"}]}]}`))
	}))
	defer up.Close()
	first, second := codexAPIKeyCred("first"), codexAPIKeyCred("second")
	first.BaseURL = up.URL
	second.BaseURL = up.URL
	second.AllowedModels = []string{"gpt-6.3-astra"}
	second.SetDisabled(true)
	s := codexGuardServer(first, second)
	s.codexManifests = &auth.CodexManifestCache{TTL: time.Nanosecond}
	readRelayManifest(t, s, "0.173.0")
	fail.Store(true)
	models, _ := readRelayManifest(t, s, "0.173.0")
	if models["gpt-6.2-sol"] == nil {
		t.Fatal("transient failure lost cached catalog")
	}
	first.SetDisabled(true)
	second.SetDisabled(false)
	models, body := readRelayManifest(t, s, "0.173.0")
	if len(models) != 1 || models["gpt-6.3-astra"] == nil {
		t.Fatalf("disabled credential cache leaked: %s", body)
	}
}

func TestRelayManifestRejectMalformed(t *testing.T) {
	for _, body := range []string{`{}`, `{"models":null}`, `{"models":[{}]}`, `{"models":[{"slug":"x","supported_reasoning_levels":["ultra"]}]}`} {
		if _, err := decodeRelayModels([]byte(body)); err == nil {
			t.Fatalf("accepted %s", body)
		}
	}
}

func TestRelayManifestColdFailureDoesNotPublishEmptyCatalog(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer up.Close()
	key := codexAPIKeyCred("unavailable")
	key.BaseURL = up.URL
	s := codexGuardServer(key)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/v1/models?client_version=0.173.0", nil)
	s.handleCodexModels(c)
	if w.Code != 503 || w.Header().Get("Retry-After") != "60" {
		t.Fatalf("published a misleading catalog: %d %s", w.Code, w.Body.String())
	}
}

// Optional read-only captured catalog integration. The fixture contains only
// upstream model metadata, never inference payloads or credentials.
func TestRelayManifestCapturedDeepSpace(t *testing.T) {
	path := os.Getenv("CODEX_CAPTURED_MANIFEST")
	if path == "" {
		t.Skip("no captured model metadata")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(raw) }))
	defer up.Close()
	key := codexAPIKeyCred("deep-only")
	key.BaseURL = up.URL
	s := codexGuardServer(key)
	models, body := readRelayManifest(t, s, "0.173.0")
	m := models["gpt-6.2-astra"]
	if m == nil {
		t.Fatal("missing Astra")
	}
	ultra := false
	for _, v := range m["supported_reasoning_levels"].([]any) {
		level := v.(map[string]any)
		ultra = ultra || level["effort"] == "ultra"
		if _, ok := level["description"].(string); !ok {
			t.Fatal("missing description")
		}
	}
	if !ultra {
		t.Fatal("lost upstream ultra")
	}
	if out := os.Getenv("CODEX_CAPTURED_OUTPUT"); out != "" {
		if err := os.WriteFile(out, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
}
