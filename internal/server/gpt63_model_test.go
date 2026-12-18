package server

import (
	"encoding/json"
	"github.com/gin-gonic/gin"
	"github.com/wjsoj/cc-core/auth"
	"github.com/wjsoj/cc-core/pricing"
	"github.com/wjsoj/cc-core/usage"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGPT63RelayCatalogAndReasoning(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Error("catalog must be read-only")
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"models":[{"slug":"gpt-6.3-astra","context_window":272000,"max_context_window":272000,"supported_reasoning_levels":[{"effort":"none","description":"placeholder"}],"default_reasoning_level":"none"}]}`))
	}))
	defer up.Close()
	key := &auth.Auth{ID: "test-gpt63", Kind: auth.KindAPIKey, Provider: auth.ProviderOpenAI, AccessToken: "test", BaseURL: up.URL + "/v1", AllowedModels: []string{"gpt-6.3-astra"}}
	s := codexGuardServer(key)
	s.cfg.UseUTLS = true // Production uses uTLS globally, including HTTP self relays.
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/v1/models?client_version=0.174.0", nil)
	s.serveCodexModelsManifest(c, "0.174.0")
	var d struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if w.Code != 200 || len(d.Models) != 1 {
		t.Fatalf("catalog status=%d count=%d", w.Code, len(d.Models))
	}
	m := d.Models[0]
	if m["slug"] != "gpt-6.3-astra" || m["default_reasoning_level"] != "high" || m["max_context_window"] != float64(272000) {
		t.Fatal("model defaults or upstream context lost")
	}
	levels := m["supported_reasoning_levels"].([]any)
	if len(levels) != 5 {
		t.Fatalf("levels=%v", levels)
	}
	for i, e := range []string{"low", "medium", "high", "xhigh", "max"} {
		if levels[i].(map[string]any)["effort"] != e {
			t.Fatal(levels)
		}
	}
	explicit := completeCodexModel(map[string]any{"slug": "gpt-6.3-astra", "supported_reasoning_levels": []any{map[string]any{"effort": "high"}}, "default_reasoning_level": "high"})
	if len(explicit["supported_reasoning_levels"].([]any)) != 1 {
		t.Fatal("explicit capabilities overwritten")
	}
}

func TestGPT63ConfiguredPricing(t *testing.T) {
	cat := pricing.NewCatalog(pricing.Config{Models: map[string]pricing.ModelPrice{"openai/gpt-6.3-astra": {InputPer1M: 8, OutputPer1M: 40, CacheReadPer1M: .4, CacheCreatePer1M: 10}}})
	// Fixed short-context platform policy, including cache accounting and Fast.
	for _, input := range []int64{200000, 400000} {
		counts := usage.Counts{InputTokens: input, CacheReadTokens: 60000, OutputTokens: 1000, Requests: 1}
		standard := cat.CostWithOptions("openai", "gpt-6.3-astra", counts, pricing.CostOptions{}).CostUSD
		want := float64(input)*8/1e6 + 60000*.4/1e6 + 1000*40/1e6
		if math.Abs(standard-want) > 1e-9 {
			t.Fatalf("standard=%g want=%g", standard, want)
		}
		fast := cat.CostWithOptions("openai", "gpt-6.3-astra", counts, pricing.CostOptions{ServiceTier: "priority"}).CostUSD
		if math.Abs(fast-2*want) > 1e-9 {
			t.Fatalf("fast=%g want=%g", fast, 2*want)
		}
	}
}
