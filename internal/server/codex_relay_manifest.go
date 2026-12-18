package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/wjsoj/cc-core/auth"
	"github.com/wjsoj/cc-core/mimicry"
)

// Structural facts from openai/codex models-manager/models.json, checked
// 2026-12-03. No prompts, credentials, or account entitlement data are embedded.
// Only models actually advertised/configured by an enabled relay are exposed.
//
//go:embed catalog/codex-capabilities.json
var codexCapabilityJSON []byte

var codexRelayCapabilities = func() map[string]map[string]any {
	var entries []map[string]any
	if err := json.Unmarshal(codexCapabilityJSON, &entries); err != nil {
		panic(err)
	}
	out := make(map[string]map[string]any, len(entries))
	for _, entry := range entries {
		out[entry["slug"].(string)] = entry
	}
	return out
}()

// Cache each credential independently, including its configuration identity.
// Disabling/switching a relay cannot reuse another relay's capability document.
func (s *Server) codexRelayManifest(ctx context.Context, version string) ([]byte, bool) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	entries := map[string]map[string]any{}
	found := false
	for _, st := range s.pool.Status() {
		if st.Auth.Disabled || st.Auth.Kind != auth.KindAPIKey || auth.NormalizeProvider(st.Auth.Provider) != auth.ProviderOpenAI {
			continue
		}
		a := s.pool.FindByID(st.Auth.ID)
		if a == nil {
			continue
		}
		found = true
		snap := a.Snapshot()
		base := strings.TrimRight(snap.BaseURL, "/")
		if base == "" {
			base = strings.TrimRight(s.cfg.OpenAIBaseURL, "/")
		}
		if base == "" {
			base = "https://api.openai.com"
		}
		token, _ := a.Credentials()
		identity, _ := json.Marshal([]any{a.ID, base, token, snap.ProxyURL, snap.AllowedModels, snap.ModelMap, version})
		cacheKey := fmt.Sprintf("relay:%x", sha256.Sum256(identity))
		body, _ := s.codexManifests.Get(cacheKey, func() ([]byte, error) {
			endpoint := mimicry.JoinCodexAPIKeyUpstreamURL(base, "/v1/models") + "?client_version=" + url.QueryEscape(version)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Accept", "application/json")
			// Same-host HTTP relays have no TLS ClientHello to impersonate.
			useUTLS := s.cfg.UseUTLS && strings.HasPrefix(strings.ToLower(base), "https://")
			resp, err := auth.ClientFor(snap.ProxyURL, useUTLS).Do(req)
			if err != nil {
				return nil, err
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return nil, fmt.Errorf("model catalog HTTP %d", resp.StatusCode)
			}
			raw, err := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
			if err != nil {
				return nil, err
			}
			if len(raw) > 4<<20 {
				return nil, fmt.Errorf("model catalog exceeds limit")
			}
			models, err := decodeRelayModels(raw)
			if err != nil {
				return nil, err
			}
			return json.Marshal(map[string]any{"models": models})
		})
		// Stale successful metadata remains useful on transient catalog failures.
		// No inference request is made by this path.
		var upstream []map[string]any
		if len(body) > 0 {
			upstream, _ = decodeRelayModels(body)
		}
		allowed := map[string]bool{}
		for _, slug := range snap.AllowedModels {
			allowed[slug] = true
		}
		for _, entry := range upstream {
			slug, _ := entry["slug"].(string)
			if len(allowed) > 0 && !allowed[slug] {
				continue
			}
			// Keep a full manifest over a plain-list fallback if multiple relays
			// advertise the same model; never union incompatible effort arrays.
			previous := entries[slug]
			if previous == nil || (previous["supported_reasoning_levels"] == nil && entry["supported_reasoning_levels"] != nil) {
				entries[slug] = entry
			}
		}
		for slug := range allowed {
			if entries[slug] == nil {
				entries[slug] = map[string]any{"slug": slug}
			}
		}
	}
	if !found {
		return nil, false
	}
	if len(entries) == 0 {
		return nil, true
	}
	slugs := make([]string, 0, len(entries))
	for slug := range entries {
		if listedCodexModel(slug) {
			slugs = append(slugs, slug)
		}
	}
	sort.Strings(slugs)
	models := make([]map[string]any, 0, len(slugs))
	for _, slug := range slugs {
		models = append(models, completeCodexModel(entries[slug]))
	}
	return encodeRelayManifest(models, version), true
}

func decodeRelayModels(body []byte) ([]map[string]any, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	raw, native := doc["models"]
	if !native {
		raw = doc["data"]
	}
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, fmt.Errorf("missing model catalog")
	}
	var models []map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&models); err != nil {
		return nil, err
	}
	for _, m := range models {
		if !native {
			m["slug"] = m["id"]
		}
		slug, ok := m["slug"].(string)
		if !ok || strings.TrimSpace(slug) == "" {
			return nil, fmt.Errorf("model catalog missing slug")
		}
		if levels, present := m["supported_reasoning_levels"]; present {
			list, ok := levels.([]any)
			if !ok {
				return nil, fmt.Errorf("invalid reasoning levels")
			}
			for _, value := range list {
				level, ok := value.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("invalid reasoning level")
				}
				if effort, ok := level["effort"].(string); !ok || effort == "" {
					return nil, fmt.Errorf("missing reasoning effort")
				}
			}
		}
	}
	return models, nil
}

// Official bundled prompts from Codex CLI 0.174.0; legacy GPT-5.1/5.2 and
// Codex prompts from sub2api 874e1b337's openai/codex snapshots. Missing this
// required string makes the CLI reject the whole remote catalog, not just a
// single model. Keep upstream instructions verbatim whenever supplied.
//
//go:embed catalog/codex-base-instructions.json
var codexBaseInstructionJSON []byte

var codexBaseInstructions = func() map[string]string {
	out := make(map[string]string)
	if err := json.Unmarshal(codexBaseInstructionJSON, &out); err != nil {
		panic(err)
	}
	return out
}()

func codexFallbackBaseInstructions(slug string) string {
	if prompt := codexBaseInstructions[slug]; prompt != "" {
		return prompt
	}
	for _, suffix := range []string{"-ultra", "-xhigh", "-medium", "-high", "-low", "-max"} {
		slug = strings.TrimSuffix(slug, suffix)
	}
	if prompt := codexBaseInstructions[slug]; prompt != "" {
		return prompt
	}
	if strings.Contains(slug, "codex") {
		return codexBaseInstructions["codex"]
	}
	for _, family := range []string{"gpt-5.1", "gpt-5.2"} {
		if strings.HasPrefix(slug, family) {
			return codexBaseInstructions[family]
		}
	}
	// Match sub2api's general Codex fallback for unrecognized legacy aliases.
	return codexBaseInstructions["gpt-5.5"]
}

func completeCodexModel(entry map[string]any) map[string]any {
	slug := entry["slug"].(string)
	var base struct {
		Models []map[string]any `json:"models"`
	}
	_ = json.Unmarshal(auth.SynthesizeCodexModelsManifest([]string{slug}, ""), &base)
	out := base.Models[0]
	// This fallback describes client behavior, not subscription entitlement or
	// support for ChatGPT's internal Lite protocol on an API-key endpoint.
	out["use_responses_lite"] = false
	out["support_verbosity"] = false
	out["experimental_supported_tools"] = []any{}
	if spec := codexRelayCapabilities[slug]; spec != nil {
		for key, value := range spec {
			out[key] = value
		}
	}
	for key, value := range entry {
		out[key] = value
	}
	// DeepSpace lists the newly launched Astra with its generic no-reasoning
	// placeholder. Supply documented efforts only for this exact placeholder;
	// keep explicit upstream capabilities and context limits authoritative.
	if slug == "gpt-6.3-astra" {
		levels, _ := entry["supported_reasoning_levels"].([]any)
		if len(levels) == 1 {
			level, _ := levels[0].(map[string]any)
			if level["effort"] == "none" {
				spec := codexRelayCapabilities[slug]
				out["supported_reasoning_levels"] = spec["supported_reasoning_levels"]
				out["default_reasoning_level"] = spec["default_reasoning_level"]
			}
		}
	}
	if _, ok := out["base_instructions"].(string); !ok {
		out["base_instructions"] = codexFallbackBaseInstructions(slug)
	}
	// Old cc-core and some relays omit description. Codex's Serde schema
	// requires it even when the effort itself is recognized.
	if levels, ok := out["supported_reasoning_levels"].([]any); ok {
		normalized := make([]any, 0, len(levels))
		for _, value := range levels {
			level := value.(map[string]any)
			copy := make(map[string]any, len(level)+1)
			for key, v := range level {
				copy[key] = v
			}
			if _, ok := copy["description"].(string); !ok {
				copy["description"] = fmt.Sprint(copy["effort"]) + " reasoning effort"
			}
			normalized = append(normalized, copy)
		}
		out["supported_reasoning_levels"] = normalized
	}
	return out
}

func synthesizeRelayManifest(slugs []string, version string) []byte {
	models := make([]map[string]any, 0, len(slugs))
	for _, slug := range slugs {
		if listedCodexModel(slug) {
			models = append(models, completeCodexModel(map[string]any{"slug": slug}))
		}
	}
	return encodeRelayManifest(models, version)
}

// Filter only the compatibility fields through cc-core: its general decoder
// uses float64 and would otherwise round unknown upstream integer metadata.
func encodeRelayManifest(models []map[string]any, version string) []byte {
	for _, m := range models {
		fields := map[string]any{"supported_reasoning_levels": m["supported_reasoning_levels"], "default_reasoning_level": m["default_reasoning_level"]}
		raw, _ := json.Marshal(map[string]any{"models": []any{fields}})
		var filtered struct {
			Models []map[string]any `json:"models"`
		}
		_ = json.Unmarshal(auth.FilterCodexManifest(raw, version), &filtered)
		for k, v := range filtered.Models[0] {
			m[k] = v
		}
	}
	body, _ := json.Marshal(map[string]any{"models": models})
	return body
}
