package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

// decodeJSON decodes an HTTP body into v (test-local helper).
func decodeJSON(t *testing.T, r io.Reader, v any) error {
	t.Helper()
	return json.NewDecoder(r).Decode(v)
}

// mustBody re-serializes a decoded response body for string scanning.
func mustBody(t *testing.T, body map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	return string(raw)
}

// errString extracts the apiError message field (test-local helper).
func errString(body map[string]any) string {
	if s, _ := body["error"].(string); s != "" {
		return s
	}
	return fmt.Sprint(body)
}

// Wave A2 (Track A2) — provider & MCP catalog API tests. The endpoints are
// pure catalog surfaces: no server state, no secrets. Tests use obviously
// low-entropy placeholder env values only (gitleaks stays clean).

// TestCatalogProvidersServed verifies GET /api/v1/catalog/providers serves
// the pkg/catalog provider list over HTTP (read-only, no auth gate).
func TestCatalogProvidersServed(t *testing.T) {
	h := newTestServerWith(t, nil)
	resp, err := h.ts.Client().Get(h.ts.URL + "/api/v1/catalog/providers")
	if err != nil {
		t.Fatalf("GET providers: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET providers: status = %d, want 200", resp.StatusCode)
	}
	var body struct {
		Providers []map[string]any `json:"providers"`
	}
	if err := decodeJSON(t, resp.Body, &body); err != nil {
		t.Fatalf("decode providers: %v", err)
	}
	if len(body.Providers) == 0 {
		t.Fatal("providers: empty catalog")
	}
	// Spot-check the well-known local endpoint and cloud onboarding metadata.
	var foundOllama, foundGemini bool
	for _, p := range body.Providers {
		if p["id"] == "ollama" {
			foundOllama = true
			if p["category"] != "local" {
				t.Errorf("ollama category = %v, want local", p["category"])
			}
			if _, hasKeyURL := p["key_url"]; hasKeyURL {
				t.Errorf("ollama should omit key_url, got %v", p["key_url"])
			}
		}
		if p["id"] == "gemini" {
			foundGemini = true
			if p["key_url"] != "https://aistudio.google.com/apikey" {
				t.Errorf("gemini key_url = %v, want https://aistudio.google.com/apikey", p["key_url"])
			}
			if p["default_base_url"] != "https://generativelanguage.googleapis.com/v1beta/openai" {
				t.Errorf("gemini default_base_url = %v, want OpenAI-compatible URL", p["default_base_url"])
			}
		}
	}
	if !foundOllama {
		t.Error("providers: ollama preset missing from catalog")
	}
	if !foundGemini {
		t.Error("providers: gemini preset missing from catalog")
	}
}

// TestCatalogMCPPresetsServed verifies GET /api/v1/catalog/mcp-presets serves
// the 1-click preset list (declarations only — never env values).
func TestCatalogMCPPresetsServed(t *testing.T) {
	h := newTestServerWith(t, nil)
	resp, err := h.ts.Client().Get(h.ts.URL + "/api/v1/catalog/mcp-presets")
	if err != nil {
		t.Fatalf("GET mcp-presets: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET mcp-presets: status = %d, want 200", resp.StatusCode)
	}
	var body struct {
		Presets []map[string]any `json:"presets"`
	}
	if err := decodeJSON(t, resp.Body, &body); err != nil {
		t.Fatalf("decode presets: %v", err)
	}
	if len(body.Presets) == 0 {
		t.Fatal("presets: empty catalog")
	}
	var foundGithub bool
	for _, p := range body.Presets {
		if p["id"] == "github" {
			foundGithub = true
			if p["category"] != "vcs" {
				t.Errorf("github category = %v, want vcs", p["category"])
			}
		}
		// The declaration lists required env var NAMES only; no preset may
		// carry a value field.
		if _, ok := p["env_values"]; ok {
			t.Errorf("preset %v leaked an env_values field", p["id"])
		}
	}
	if !foundGithub {
		t.Error("presets: github preset missing from catalog")
	}
}

// TestCatalogMCPValidateHappy verifies POST
// /api/v1/catalog/mcp-presets/{id}/validate builds the launch-ready config
// for a complete env map and echoes only the env keys — never the values.
func TestCatalogMCPValidateHappy(t *testing.T) {
	h := newTestServerWith(t, nil)
	const secretValue = "ghp-placeholder-do-not-log"
	code, body := h.reqJSON(http.MethodPost, "/api/v1/catalog/mcp-presets/github/validate", map[string]any{
		"env": map[string]string{"GITHUB_PERSONAL_ACCESS_TOKEN": secretValue},
	})
	if code != http.StatusOK {
		t.Fatalf("validate github: status = %d, body = %v", code, body)
	}
	if body["preset_id"] != "github" {
		t.Errorf("preset_id = %v, want github", body["preset_id"])
	}
	if body["command"] != "docker" {
		t.Errorf("command = %v, want docker", body["command"])
	}
	keys, ok := body["env_keys"].([]any)
	if !ok || len(keys) != 1 || keys[0] != "GITHUB_PERSONAL_ACCESS_TOKEN" {
		t.Fatalf("env_keys = %v, want [GITHUB_PERSONAL_ACCESS_TOKEN]", body["env_keys"])
	}
	// The secret value must never appear anywhere in the response body.
	if strings.Contains(mustBody(t, body), secretValue) {
		t.Errorf("validate echoed the secret value in the response: %v", body)
	}
}

// TestCatalogMCPValidateRejections verifies the failure shapes: unknown preset
// (404), missing required var (400, message names the variable but never a
// value), and stray unknown keys (400).
func TestCatalogMCPValidateRejections(t *testing.T) {
	h := newTestServerWith(t, nil)

	// Unknown preset id -> 404.
	code, body := h.reqJSON(http.MethodPost, "/api/v1/catalog/mcp-presets/nope/validate", map[string]any{
		"env": map[string]string{},
	})
	if code != http.StatusNotFound {
		t.Fatalf("unknown preset: status = %d, want 404", code)
	}
	_ = body

	// Missing required variable -> 400; the error names the variable.
	code, body = h.reqJSON(http.MethodPost, "/api/v1/catalog/mcp-presets/github/validate", map[string]any{
		"env": map[string]string{},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("missing env: status = %d, want 400", code)
	}
	if !strings.Contains(errString(body), "GITHUB_PERSONAL_ACCESS_TOKEN") {
		t.Errorf("missing-env error does not name the variable: %v", body)
	}

	// Stray unknown key -> 400 (BuildConfig rejects undeclared keys).
	code, body = h.reqJSON(http.MethodPost, "/api/v1/catalog/mcp-presets/github/validate", map[string]any{
		"env": map[string]string{
			"GITHUB_PERSONAL_ACCESS_TOKEN": "ghp-placeholder-do-not-log",
			"UNDECLARED_EXTRA":             "x",
		},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("unknown key: status = %d, want 400", code)
	}
	_ = body
}
