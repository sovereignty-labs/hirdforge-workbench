package main

import (
	"encoding/json"
	"net/http"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/catalog"
)

// Wave A2 (Track A2): the provider & MCP catalog API. The catalog itself
// (pkg/catalog) holds no secrets — presets declare which env vars they need
// and whether each is a credential; the endpoints serve the declarations and
// validate operator-supplied env maps without ever echoing a secret value.

// handleCatalogProviders serves the inference provider catalog (id, name,
// category, default base URL, auth convention). Read-only; no auth gate:
// the catalog is the same information the docs carry.
func (s *Server) handleCatalogProviders(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"providers": catalog.Providers()})
}

// handleCatalogMCPPresets serves the 1-click MCP server presets (command,
// args, and the env each requires — never any value).
func (s *Server) handleCatalogMCPPresets(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"presets": catalog.MCPServerPresets()})
}

type mcpValidateRequest struct {
	Env map[string]string `json:"env"`
}

// handleCatalogMCPValidate validates an operator-supplied env map for one
// preset via BuildConfig (required vars present, no shell metacharacters,
// no stray keys) and returns the launch-ready command. On success the
// response includes the validated config (env values included — the caller
// supplied them); on failure only the missing/invalid variable NAMES are
// echoed, never a secret value.
func (s *Server) handleCatalogMCPValidate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	preset, ok := catalog.LookupMCPServerPreset(id)
	if !ok {
		mapAPIError(w, errNotFound("no MCP preset with id "+id))
		return
	}
	var req mcpValidateRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	cfg, err := preset.BuildConfig(req.Env)
	if err != nil {
		// BuildConfig never embeds values in its message; mapAPIError keeps
		// the 400 shape. Unknown keys are rejected inside BuildConfig too.
		mapAPIError(w, errInvalid(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"preset_id": preset.ID,
		"command":   cfg.Command,
		"args":      cfg.Args,
		"env_keys":  envKeyList(cfg.Env),
	})
}

// envKeyList returns the validated env map's keys (never its values).
func envKeyList(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k := range env {
		out = append(out, k)
	}
	return out
}

// keep json import used if future handlers need raw decoding.
var _ = json.Marshal
