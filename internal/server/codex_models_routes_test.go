package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/wjsoj/cc-core/clienttoken"
)

func TestCodexModelDiscoveryRoutes(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Error("unexpected inference request")
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"models":[{"slug":"gpt-5.2-high"},{"slug":"gpt-6.2-astra","supported_reasoning_levels":[{"effort":"high"},{"effort":"ultra"}],"multi_agent_version":"v2"}]}`)
	}))
	defer up.Close()
	a := codexAPIKeyCred("deep")
	a.BaseURL = up.URL
	a.AllowedModels = []string{"gpt-6.2-astra", "gpt-5.2-high", "gpt-5.5-medium"}
	s := codexAPIKeyTestServer(up.URL, a)
	if err := s.tokens.Add(clienttoken.Token{Token: "local-model-route-fixture", Name: "fixture"}); err != nil {
		t.Fatal(err)
	}
	router := s.buildCodexEngine(nil, false)
	router.NoRoute(func(c *gin.Context) { c.Data(200, "text/html", []byte("SPA fallback")) })
	for _, path := range []string{"/models", "/v1/models", "/models?client_version=0.174.0", "/v1/models?client_version=0.174.0", "/models?client_version=", "/backend-api/codex/models", "/backend-api/codex/models?client_version=0.174.0"} {
		for _, authenticated := range []bool{false, true} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			if authenticated {
				req.Header.Set("Authorization", "Bearer local-model-route-fixture")
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if !authenticated {
				if w.Code != 401 {
					t.Fatalf("%s unauthenticated=%d", path, w.Code)
				}
				continue
			}
			if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
				t.Fatalf("%s status=%d body=%s", path, w.Code, w.Body.String())
			}
			var doc map[string]json.RawMessage
			if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
				t.Fatal(err)
			}
			native := strings.Contains(path, "client_version") || strings.HasPrefix(path, "/backend-api/codex/")
			key := "data"
			if native {
				key = "models"
			}
			var models []map[string]any
			if err := json.Unmarshal(doc[key], &models); err != nil {
				t.Fatalf("%s missing %s: %s", path, key, w.Body.String())
			}
			found := false
			for _, m := range models {
				id := m["id"]
				if native {
					id = m["slug"]
				}
				if id == "gpt-5.2-high" || id == "gpt-5.5-medium" {
					t.Fatalf("%s exposed %v", path, id)
				}
				if id == "gpt-6.2-astra" {
					found = true
					if native && (!strings.Contains(string(doc[key]), `"effort":"ultra"`) || m["multi_agent_version"] != "v2") {
						t.Fatal("lost capability", path)
					}
				}
			}
			if !found {
				t.Fatal("missing 6.2 Astra", path)
			}
		}
	}
}

func TestCodexManifestRequiredInstructions(t *testing.T) {
	for _, slug := range []string{"gpt-6.2-astra", "gpt-6-astra", "gpt-6.1-sol", "gpt-5.5-high", "gpt-5.2-high", "gpt-5.3-codex", "gpt-5.4"} {
		for _, entry := range []map[string]any{{"slug": slug}, {"slug": slug, "base_instructions": nil}} {
			got := completeCodexModel(entry)
			prompt, ok := got["base_instructions"].(string)
			if !ok || len(prompt) < 1000 {
				t.Fatalf("%s missing real bundled prompt", slug)
			}
		}
	}
	for _, prompt := range []string{"upstream instructions", ""} {
		got := completeCodexModel(map[string]any{"slug": "gpt-6.2-astra", "base_instructions": prompt})
		if got["base_instructions"] != prompt {
			t.Fatal("changed upstream instructions")
		}
	}
	if codexFallbackBaseInstructions("gpt-5.5-high") != codexBaseInstructions["gpt-5.5"] {
		t.Fatal("alias prompt mismatch")
	}
	if codexFallbackBaseInstructions("gpt-6.1-sol") == codexFallbackBaseInstructions("gpt-6-astra") {
		t.Fatal("lost model-specific prompt")
	}
}

func TestCodexRetiredCatalog(t *testing.T) {
	for _, id := range []string{"gpt-5.2-high", "gpt-5.3-codex", "gpt-5.4-high", "gpt-5.4-low", "gpt-5.4-xhigh", "gpt-5.5", "gpt-5.5-high", "gpt-5.5-low", "gpt-5.5-medium", "gpt-5.6-luna", "gpt-6-luna", "gpt-7-new"} {
		if listedCodexModel(id) {
			t.Errorf("still listed %s", id)
		}
	}
	for _, id := range []string{"gpt-5.6-terra", "gpt-5.6-sol", "gpt-6-sol", "gpt-6.3-astra", "gpt-6.2-astra", "gpt-6.2-sol", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-astra"} {
		if !listedCodexModel(id) {
			t.Errorf("unexpected retirement %s", id)
		}
	}
	raw := filterOAuthCatalog([]byte(`{"extra":9007199254740993,"models":[{"slug":"gpt-5.5"},{"slug":"gpt-6-sol"}]}`))
	if string(raw) != `{"extra":9007199254740993,"models":[{"slug":"gpt-6-sol"}]}` {
		t.Fatal(string(raw))
	}
	if got := string(synthesizeRelayManifest([]string{"gpt-5.4-low"}, "")); got != `{"models":[]}` {
		t.Fatal(got)
	}
}
