// Right-Rail Widgets API: user- and agent-extensible shareable custom widgets
// rendered in sandboxed iframes in the right sidebar and fed live topic
// snapshots via postMessage.
//
//	GET    /api/v1/widgets               -> 200 { "widgets": [...] }
//	POST   /api/v1/widgets               -> 201 { ...widgetResponse }
//	GET    /api/v1/widgets/{id}          -> 200 { ...widgetResponse } | 404
//	PATCH  /api/v1/widgets/{id}          -> 200 { ...widgetResponse } | 404
//	DELETE /api/v1/widgets/{id}          -> 204 | 404 | 409
//	POST   /api/v1/widgets/import        -> 201 { ...widgetResponse }
//	GET    /api/v1/widgets/{id}/export   -> 200 .wb-widget.json attachment | 404
package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/auth"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

const (
	widgetSchemaVersion   = 1
	widgetNameMaxRunes    = 80
	widgetDescMaxRunes    = 240
	widgetAuthorMaxRunes  = 80
	widgetVersionMaxRunes = 32
	widgetIconMaxRunes    = 32
	widgetHeightMin       = 80
	widgetHeightMax       = 420
	widgetHeightDefault   = 180
	widgetHTMLMaxBytes    = 65536
	widgetSlugMaxLen      = 48
)

// allowedWidgetSubscriptions is the strict allowlist of live Workbench topics
// a rail widget may subscribe to.
var allowedWidgetSubscriptions = map[string]bool{
	"lanes":          true,
	"active_threads": true,
	"prs":            true,
	"voice":          true,
	"schedules":      true,
}

const allowedWidgetSubscriptionsList = "lanes, active_threads, prs, voice, schedules"

// widgetWriteRequest is the POST/PATCH body for /api/v1/widgets.
type widgetWriteRequest struct {
	Name          *string   `json:"name"`
	Description   *string   `json:"description"`
	Author        *string   `json:"author"`
	Version       *string   `json:"version"`
	Icon          *string   `json:"icon"`
	Kind          *string   `json:"kind"`
	Enabled       *bool     `json:"enabled"`
	Position      *int      `json:"position"`
	HeightPx      *int      `json:"height_px"`
	Subscriptions *[]string `json:"subscriptions"`
	HTML          *string   `json:"html"`
}

// widgetManifest is the portable .wb-widget.json format (schema_version: 1)
// used by import and export.
type widgetManifest struct {
	SchemaVersion int      `json:"schema_version"`
	Schema        string   `json:"schema,omitempty"`
	Name          string   `json:"name"`
	Description   string   `json:"description,omitempty"`
	Author        string   `json:"author,omitempty"`
	Version       string   `json:"version,omitempty"`
	Icon          string   `json:"icon,omitempty"`
	HeightPx      *int     `json:"height_px,omitempty"`
	Subscriptions []string `json:"subscriptions"`
	HTML          string   `json:"html"`
}

// widgetResponse is the canonical REST wire shape for one rail widget.
type widgetResponse struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Description   string   `json:"description"`
	Author        string   `json:"author"`
	Version       string   `json:"version"`
	Icon          string   `json:"icon"`
	Kind          string   `json:"kind"`
	Enabled       bool     `json:"enabled"`
	Position      int      `json:"position"`
	HeightPx      int      `json:"height_px"`
	Subscriptions []string `json:"subscriptions"`
	HTML          string   `json:"html"`
	CreatedAt     string   `json:"created_at"`
	UpdatedAt     string   `json:"updated_at"`
}

func widgetToResponse(w storepkg.RailWidget) widgetResponse {
	subs := w.Subscriptions
	if subs == nil {
		subs = []string{}
	}
	return widgetResponse{
		ID:            w.ID,
		Name:          w.Name,
		Description:   w.Description,
		Author:        w.Author,
		Version:       w.Version,
		Icon:          w.Icon,
		Kind:          w.Kind,
		Enabled:       w.Enabled,
		Position:      w.Position,
		HeightPx:      w.HeightPx,
		Subscriptions: subs,
		HTML:          w.HTML,
		CreatedAt:     w.CreatedAt,
		UpdatedAt:     w.UpdatedAt,
	}
}

// registerWidgetRoutes wires the /api/v1/widgets surface onto mux.
func (s *Server) registerWidgetRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/widgets", s.handleListWidgets)
	mux.HandleFunc("POST /api/v1/widgets", s.handleCreateWidget)
	mux.HandleFunc("POST /api/v1/widgets/import", s.handleImportWidget)
	mux.HandleFunc("GET /api/v1/widgets/{id}", s.handleGetWidget)
	mux.HandleFunc("PATCH /api/v1/widgets/{id}", s.handleUpdateWidget)
	mux.HandleFunc("DELETE /api/v1/widgets/{id}", s.handleDeleteWidget)
	mux.HandleFunc("GET /api/v1/widgets/{id}/export", s.handleExportWidget)
}

// requireWidgetWriteAuth enforces authentication, CSRF, and write-capable RBAC
// on all widget-mutating endpoints. In loopback dev mode (no token and no
// multi-user accounts), writes are permitted like the rest of the API.
func (s *Server) requireWidgetWriteAuth(w http.ResponseWriter, r *http.Request) bool {
	if s.multiUsersEnabled() {
		if _, err := r.Cookie(multiUserSessionCookieName); err == nil {
			_, u, ok := s.multiUserPrincipal(w, r)
			if !ok {
				return false
			}
			role, err := auth.ParseRole(u.Role)
			if err != nil || !role.CanWriteProject() {
				writeJSON(w, http.StatusForbidden, apiError{
					Error: fmt.Sprintf("forbidden: role %q cannot modify widgets", u.Role),
					Code:  "forbidden",
				})
				return false
			}
			return true
		}
		if s.tokenPresented(r) {
			return true
		}
		writeJSON(w, http.StatusUnauthorized, apiError{
			Error: "unauthorized: sign in required",
			Code:  "unauthorized",
		})
		return false
	}
	if s.cfg.Token != "" && !s.tokenPresented(r) {
		writeJSON(w, http.StatusUnauthorized, apiError{
			Error: "unauthorized: missing or invalid bearer token",
			Code:  "unauthorized",
		})
		return false
	}
	return true
}

// --- handlers -------------------------------------------------------------------

func (s *Server) handleListWidgets(w http.ResponseWriter, r *http.Request) {
	all := s.store.ListRailWidgets()
	out := make([]widgetResponse, 0, len(all))
	for _, rw := range all {
		out = append(out, widgetToResponse(rw))
	}
	writeJSON(w, http.StatusOK, map[string]any{"widgets": out})
}

func (s *Server) handleGetWidget(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	rw, ok := s.store.GetRailWidget(id)
	if !ok {
		mapAPIError(w, errNotFound("widget "+id))
		return
	}
	writeJSON(w, http.StatusOK, widgetToResponse(rw))
}

func (s *Server) handleCreateWidget(w http.ResponseWriter, r *http.Request) {
	if !s.requireWidgetWriteAuth(w, r) {
		return
	}
	var req widgetWriteRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	if req.Name == nil {
		mapAPIError(w, errInvalid("name is required"))
		return
	}
	rw := storepkg.RailWidget{
		Name:          *req.Name,
		Version:       "1.0.0",
		Kind:          "custom",
		Enabled:       true,
		Position:      s.nextWidgetPosition(),
		HeightPx:      widgetHeightDefault,
		Subscriptions: []string{},
	}
	if req.Description != nil {
		rw.Description = *req.Description
	}
	if req.Author != nil {
		rw.Author = *req.Author
	}
	if req.Version != nil && strings.TrimSpace(*req.Version) != "" {
		rw.Version = *req.Version
	}
	if req.Icon != nil {
		rw.Icon = *req.Icon
	}
	if req.Kind != nil && strings.TrimSpace(*req.Kind) != "" {
		rw.Kind = strings.TrimSpace(*req.Kind)
	}
	if req.Enabled != nil {
		rw.Enabled = *req.Enabled
	}
	if req.Position != nil {
		rw.Position = *req.Position
	}
	if req.HeightPx != nil {
		rw.HeightPx = clampWidgetHeight(*req.HeightPx)
	}
	if req.Subscriptions != nil {
		rw.Subscriptions = *req.Subscriptions
	}
	if req.HTML != nil {
		rw.HTML = *req.HTML
	}
	validated, err := validateRailWidget(rw, true)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	created, err := s.store.CreateRailWidget(validated)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	s.event("widget.created", eventRefs{}, map[string]any{"id": created.ID, "name": created.Name})
	writeJSON(w, http.StatusCreated, widgetToResponse(created))
}

func (s *Server) handleUpdateWidget(w http.ResponseWriter, r *http.Request) {
	if !s.requireWidgetWriteAuth(w, r) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	cur, ok := s.store.GetRailWidget(id)
	if !ok {
		mapAPIError(w, errNotFound("widget "+id))
		return
	}
	var req widgetWriteRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	if req.Name == nil && req.Description == nil && req.Author == nil && req.Version == nil &&
		req.Icon == nil && req.Enabled == nil && req.Position == nil && req.HeightPx == nil &&
		req.Subscriptions == nil && req.HTML == nil {
		mapAPIError(w, errInvalid("nothing to update: pass at least one mutable field"))
		return
	}
	next := cur
	if req.Name != nil {
		next.Name = *req.Name
	}
	if req.Description != nil {
		next.Description = *req.Description
	}
	if req.Author != nil {
		next.Author = *req.Author
	}
	if req.Version != nil {
		next.Version = *req.Version
	}
	if req.Icon != nil {
		next.Icon = *req.Icon
	}
	if req.Enabled != nil {
		next.Enabled = *req.Enabled
	}
	if req.Position != nil {
		next.Position = *req.Position
	}
	if req.HeightPx != nil {
		next.HeightPx = clampWidgetHeight(*req.HeightPx)
	}
	if req.Subscriptions != nil {
		next.Subscriptions = *req.Subscriptions
	}
	if req.HTML != nil {
		next.HTML = *req.HTML
	}
	next.ID = id
	validated, err := validateRailWidget(next, false)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	updated, err := s.store.UpdateRailWidget(validated)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	s.event("widget.updated", eventRefs{}, map[string]any{"id": updated.ID, "name": updated.Name})
	writeJSON(w, http.StatusOK, widgetToResponse(updated))
}

func (s *Server) handleDeleteWidget(w http.ResponseWriter, r *http.Request) {
	if !s.requireWidgetWriteAuth(w, r) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	cur, ok := s.store.GetRailWidget(id)
	if !ok {
		mapAPIError(w, errNotFound("widget "+id))
		return
	}
	if cur.Kind != "" && cur.Kind != "custom" {
		mapAPIError(w, errConflict("built-in widget cannot be deleted"))
		return
	}
	if err := s.store.DeleteRailWidget(id); err != nil {
		mapAPIError(w, err)
		return
	}
	s.event("widget.deleted", eventRefs{}, map[string]any{"id": id, "name": cur.Name})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleImportWidget(w http.ResponseWriter, r *http.Request) {
	if !s.requireWidgetWriteAuth(w, r) {
		return
	}
	var m widgetManifest
	if err := jsonDecodeBody(r, &m); err != nil {
		mapAPIError(w, err)
		return
	}
	if m.SchemaVersion == 0 && strings.EqualFold(strings.TrimSpace(m.Schema), "wb-widget/v1") {
		m.SchemaVersion = widgetSchemaVersion
	}
	if m.SchemaVersion != widgetSchemaVersion {
		mapAPIError(w, errInvalid(fmt.Sprintf("unsupported schema_version %d (expected %d)", m.SchemaVersion, widgetSchemaVersion)))
		return
	}
	height := widgetHeightDefault
	if m.HeightPx != nil {
		height = clampWidgetHeight(*m.HeightPx)
	}
	version := strings.TrimSpace(m.Version)
	if version == "" {
		version = "1.0.0"
	}
	rw := storepkg.RailWidget{
		Name:          m.Name,
		Description:   m.Description,
		Author:        m.Author,
		Version:       version,
		Icon:          m.Icon,
		Kind:          "custom",
		Enabled:       true,
		Position:      s.nextWidgetPosition(),
		HeightPx:      height,
		Subscriptions: m.Subscriptions,
		HTML:          m.HTML,
	}
	validated, err := validateRailWidget(rw, true)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	created, err := s.store.CreateRailWidget(validated)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	s.event("widget.imported", eventRefs{}, map[string]any{"id": created.ID, "name": created.Name})
	writeJSON(w, http.StatusCreated, widgetToResponse(created))
}

func (s *Server) handleExportWidget(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	rw, ok := s.store.GetRailWidget(id)
	if !ok {
		mapAPIError(w, errNotFound("widget "+id))
		return
	}
	h := clampWidgetHeight(rw.HeightPx)
	subs := rw.Subscriptions
	if subs == nil {
		subs = []string{}
	}
	manifest := widgetManifest{
		SchemaVersion: widgetSchemaVersion,
		Name:          rw.Name,
		Description:   rw.Description,
		Author:        rw.Author,
		Version:       rw.Version,
		Icon:          rw.Icon,
		HeightPx:      &h,
		Subscriptions: subs,
		HTML:          rw.HTML,
	}
	filename := safeWidgetSlug(rw.Name) + ".wb-widget.json"
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(manifest)
}

// --- validation & helpers -------------------------------------------------------

func (s *Server) nextWidgetPosition() int {
	all := s.store.ListRailWidgets()
	if len(all) == 0 {
		return 0
	}
	maxPos := all[0].Position
	for _, rw := range all[1:] {
		if rw.Position > maxPos {
			maxPos = rw.Position
		}
	}
	return maxPos + 1
}

func clampWidgetHeight(h int) int {
	if h < widgetHeightMin {
		return widgetHeightMin
	}
	if h > widgetHeightMax {
		return widgetHeightMax
	}
	return h
}

func validateRailWidget(rw storepkg.RailWidget, requireCustomKind bool) (storepkg.RailWidget, error) {
	rw.Name = strings.TrimSpace(rw.Name)
	if rw.Name == "" {
		return rw, errInvalid("name is required")
	}
	if strings.ContainsAny(rw.Name, "\r\n") {
		return rw, errInvalid("name must be one line")
	}
	if utf8.RuneCountInString(rw.Name) > widgetNameMaxRunes {
		return rw, errInvalid(fmt.Sprintf("name must be at most %d characters", widgetNameMaxRunes))
	}

	rw.Description = strings.TrimSpace(rw.Description)
	if strings.ContainsAny(rw.Description, "\r\n") {
		return rw, errInvalid("description must be one line")
	}
	if utf8.RuneCountInString(rw.Description) > widgetDescMaxRunes {
		return rw, errInvalid(fmt.Sprintf("description must be at most %d characters", widgetDescMaxRunes))
	}

	rw.Author = strings.TrimSpace(rw.Author)
	if strings.ContainsAny(rw.Author, "\r\n") {
		return rw, errInvalid("author must be one line")
	}
	if utf8.RuneCountInString(rw.Author) > widgetAuthorMaxRunes {
		return rw, errInvalid(fmt.Sprintf("author must be at most %d characters", widgetAuthorMaxRunes))
	}

	rw.Version = strings.TrimSpace(rw.Version)
	if rw.Version == "" {
		rw.Version = "1.0.0"
	}
	if strings.ContainsAny(rw.Version, "\r\n") {
		return rw, errInvalid("version must be one line")
	}
	if utf8.RuneCountInString(rw.Version) > widgetVersionMaxRunes {
		return rw, errInvalid(fmt.Sprintf("version must be at most %d characters", widgetVersionMaxRunes))
	}

	rw.Icon = strings.TrimSpace(rw.Icon)
	if strings.ContainsAny(rw.Icon, "\r\n") {
		return rw, errInvalid("icon must be one line")
	}
	if utf8.RuneCountInString(rw.Icon) > widgetIconMaxRunes {
		return rw, errInvalid(fmt.Sprintf("icon must be at most %d characters", widgetIconMaxRunes))
	}

	rw.Kind = strings.TrimSpace(rw.Kind)
	if rw.Kind == "" {
		rw.Kind = "custom"
	}
	if requireCustomKind && rw.Kind != "custom" {
		return rw, errInvalid(`kind must be "custom"`)
	}

	rw.HeightPx = clampWidgetHeight(rw.HeightPx)

	if len(rw.HTML) > widgetHTMLMaxBytes {
		return rw, errInvalid(fmt.Sprintf("html exceeds the %d-byte cap", widgetHTMLMaxBytes))
	}

	subs, err := validateWidgetSubscriptions(rw.Subscriptions)
	if err != nil {
		return rw, err
	}
	rw.Subscriptions = subs
	return rw, nil
}

func validateWidgetSubscriptions(raw []string) ([]string, error) {
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		s := strings.ToLower(strings.TrimSpace(entry))
		if s == "" {
			return nil, errInvalid("subscriptions must not contain empty values")
		}
		if !allowedWidgetSubscriptions[s] {
			return nil, errInvalid(fmt.Sprintf("unknown subscription %q (allowed: %s)", entry, allowedWidgetSubscriptionsList))
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out, nil
}

// safeWidgetSlug builds an ASCII-only filename slug for Content-Disposition.
func safeWidgetSlug(name string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= widgetSlugMaxLen {
			break
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "widget"
	}
	return slug
}
