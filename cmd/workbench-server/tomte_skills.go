// Tomte Skills (Tomte mode): a per-library of standing Markdown instructions
// injected into every applicable Tomte turn's standing prompt (tomtes.go,
// tomtePromptPrefix). A skill with an empty scope is shared across ALL Tomtes;
// a non-empty scope names the Tomte ids it applies to.
//
//	GET    /api/v1/tomte-skills           -> { "skills": [...] } (optional
//	                                         ?tomte_id=<id> scope filter)
//	POST   /api/v1/tomte-skills           -> 201 { ...TomteSkill }
//	PATCH  /api/v1/tomte-skills/{id}      -> 200 { ...TomteSkill } | 404
//	DELETE /api/v1/tomte-skills/{id}      -> 204 | 404
//
// The wire shape matches the shared Lane contract exactly (store.TomteSkill):
// id, name, description, body_md, tomte_ids, enabled, created_at, updated_at.
// Registered in registerTomteRoutes so the routes live with the other Tomte
// surface.
package main

import (
	"net/http"
	"strings"
	"unicode/utf8"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

const (
	tomteSkillNameMax          = 80
	tomteSkillDescMax          = 240
	tomteSkillBodyStoreMax     = 32 * 1024
	tomtePromptPrefixSkillsMax = 12 * 1024
)

// tomteSkillWriteRequest is the create/patch body. Pointers distinguish
// "absent" (leave alone) from "set to zero" for the partial update; on create
// an absent description/body_md/tomte_ids/enabled take the shared defaults.
type tomteSkillWriteRequest struct {
	Name        *string   `json:"name"`
	Description *string   `json:"description"`
	BodyMD      *string   `json:"body_md"`
	TomteIDs    *[]string `json:"tomte_ids"`
	Enabled     *bool     `json:"enabled"`
}

// tomteSkillResponse re-serialises a stored skill with the canonical JSON key
// set (store.TomteSkill already carries the wire tags; this type exists so the
// handler never leaks store-internal fields if the struct ever grows).
type tomteSkillResponse struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	BodyMD      string   `json:"body_md"`
	TomteIDs    []string `json:"tomte_ids"`
	Enabled     bool     `json:"enabled"`
	CreatedAt   string   `json:"created_at"`
	UpdatedAt   string   `json:"updated_at"`
}

func tomteSkillToResponse(s storepkg.TomteSkill) tomteSkillResponse {
	ids := s.TomteIDs
	if ids == nil {
		ids = []string{}
	}
	return tomteSkillResponse{
		ID: s.ID, Name: s.Name, Description: s.Description, BodyMD: s.BodyMD,
		TomteIDs: ids, Enabled: s.Enabled, CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt,
	}
}

// --- handlers ------------------------------------------------------------------

func (s *Server) handleListTomteSkills(w http.ResponseWriter, r *http.Request) {
	filter := strings.TrimSpace(r.URL.Query().Get("tomte_id"))
	all := s.store.ListTomteSkills()
	out := make([]tomteSkillResponse, 0, len(all))
	for _, sk := range all {
		if filter != "" && !storepkg.SkillMatchesTomte(sk, filter) {
			continue
		}
		out = append(out, tomteSkillToResponse(sk))
	}
	writeJSON(w, http.StatusOK, map[string]any{"skills": out})
}

func (s *Server) handleCreateTomteSkill(w http.ResponseWriter, r *http.Request) {
	var req tomteSkillWriteRequest
	if err := tomteDecode(w, r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	if req.Name == nil {
		mapAPIError(w, errInvalid("name is required"))
		return
	}
	sk, err := s.buildTomteSkill(*req.Name, req.Description, req.BodyMD, req.TomteIDs, req.Enabled, false)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	created, err := s.store.CreateTomteSkill(sk)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, tomteSkillToResponse(created))
}

func (s *Server) handleUpdateTomteSkill(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	cur, ok := s.store.GetTomteSkill(id)
	if !ok {
		mapAPIError(w, errNotFound("tomte skill "+id))
		return
	}
	var req tomteSkillWriteRequest
	if err := tomteDecode(w, r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	if req.Name == nil && req.Description == nil && req.BodyMD == nil && req.TomteIDs == nil && req.Enabled == nil {
		mapAPIError(w, errInvalid("nothing to update: pass at least one field besides the id"))
		return
	}
	next := cur
	if req.Name != nil {
		next.Name = *req.Name
	}
	if req.Description != nil {
		next.Description = *req.Description
	}
	if req.BodyMD != nil {
		next.BodyMD = *req.BodyMD
	}
	if req.TomteIDs != nil {
		next.TomteIDs = *req.TomteIDs
	}
	if req.Enabled != nil {
		next.Enabled = *req.Enabled
	}
	next.ID = id
	sk, err := s.validateTomteSkill(next)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	updated, err := s.store.UpdateTomteSkill(sk)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tomteSkillToResponse(updated))
}

func (s *Server) handleDeleteTomteSkill(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if err := s.store.DeleteTomteSkill(id); err != nil {
		mapAPIError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- validation ------------------------------------------------------------------

// buildTomteSkill assembles a store.TomteSkill from a create request and
// validates it (name required; everything else defaulted).
func (s *Server) buildTomteSkill(name string, description, bodyMD *string, tomteIDs *[]string, enabled *bool, isPatch bool) (storepkg.TomteSkill, error) {
	sk := storepkg.TomteSkill{
		Name:     name,
		Enabled:  true,
		TomteIDs: []string{},
	}
	if description != nil {
		sk.Description = *description
	}
	if bodyMD != nil {
		sk.BodyMD = *bodyMD
	}
	if tomteIDs != nil {
		sk.TomteIDs = *tomteIDs
	}
	if enabled != nil {
		sk.Enabled = *enabled
	}
	return s.validateTomteSkill(sk)
}

// validateTomteSkill applies the wire contract's bounds: single-line trimmed
// name 1..80, single-line trimmed description 0..240, body_md 0..32 KiB. It
// does not re-validate what the store already guarantees (timestamps, ids).
func (s *Server) validateTomteSkill(sk storepkg.TomteSkill) (storepkg.TomteSkill, error) {
	sk.Name = strings.TrimSpace(sk.Name)
	if sk.Name == "" {
		return sk, errInvalid("name is required")
	}
	if strings.ContainsAny(sk.Name, "\r\n") {
		return sk, errInvalid("name must be one line")
	}
	if utf8.RuneCountInString(sk.Name) > tomteSkillNameMax {
		return sk, errInvalid("name must be at most 80 characters")
	}
	sk.Description = strings.TrimSpace(sk.Description)
	if strings.ContainsAny(sk.Description, "\r\n") {
		return sk, errInvalid("description must be one line")
	}
	if utf8.RuneCountInString(sk.Description) > tomteSkillDescMax {
		return sk, errInvalid("description must be at most 240 characters")
	}
	if len(sk.BodyMD) > tomteSkillBodyStoreMax {
		return sk, errInvalid("body_md exceeds the 32 KiB cap")
	}
	// The store trims + de-dupes the scope list; keep the wire field canonical
	// so the response matches what was stored.
	if sk.TomteIDs == nil {
		sk.TomteIDs = []string{}
	}
	return sk, nil
}
