// Community Packs (Phase 4): the HTTP API over pkg/packs.
//
//   - GET    /api/v1/packs                       list packs (?project_id=)
//   - GET    /api/v1/packs/{id}                  one pack (?project_id=)
//   - DELETE /api/v1/packs/{id}                  remove a user pack
//   - POST   /api/v1/packs/validate              parse + validate a manifest (no write)
//   - POST   /api/v1/packs/import                persist an inline-only manifest (?overwrite=true)
//   - POST   /api/v1/packs/{id}/install-automation  instantiate an automation preset as a rule
//   - GET    /api/v1/projects/{id}/packs         packs visible to one project
//
// Doctrine: a pack is inert data. Import only ever writes one file under the
// user packs directory (never outside it); delete only removes entries inside
// it and never follows a symlink out of it; installing an automation preset
// goes through the same validation + store path as POST /api/v1/automations,
// and the rule is created DISABLED unless the operator asks otherwise.
// Discovery problems are returned as warnings, never swallowed.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/automations"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/packs"
)

// packsDirEnv overrides the user packs directory (default <dataDir>/packs).
const packsDirEnv = "HIRDFORGE_WORKBENCH_PACKS_DIR"

// userPackFileSuffix names a single-file user pack (matches the loader's
// discovery rule).
const userPackFileSuffix = ".workbench-pack.json"

// packIDRE mirrors the manifest slug rule; handlers re-check it before any ID
// is used to build a filesystem path.
var packIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,63}$`)

func (s *Server) registerPacksRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/packs", s.handleListPacks)
	mux.HandleFunc("GET /api/v1/packs/{id}", s.handleGetPack)
	mux.HandleFunc("DELETE /api/v1/packs/{id}", s.handleDeletePack)
	mux.HandleFunc("POST /api/v1/packs/validate", s.handleValidatePack)
	mux.HandleFunc("POST /api/v1/packs/import", s.handleImportPack)
	mux.HandleFunc("POST /api/v1/packs/{id}/install-automation", s.handleInstallPackAutomation)
	mux.HandleFunc("GET /api/v1/projects/{id}/packs", s.handleListProjectPacks)
}

// userPacksDir is where user-scope packs live.
func (s *Server) userPacksDir() string {
	if env := strings.TrimSpace(os.Getenv(packsDirEnv)); env != "" {
		return env
	}
	return filepath.Join(s.dataDir, "packs")
}

// discoverPacks runs discovery over builtin + user (+ project) roots. It
// returns the packs, the warnings, the user dir, the project dir ("" when no
// project), an HTTP status for the error case, and the error. Slices are
// never nil so they encode as [].
func (s *Server) discoverPacks(projectID string) ([]packs.LoadedPack, []packs.LoadWarning, string, string, int, error) {
	userDir := s.userPacksDir()
	roots := []packs.PackRoot{
		{Source: packs.SourceBuiltin},
		{Source: packs.SourceUser, Path: userDir},
	}
	projectDir := ""
	if projectID != "" {
		proj, ok := s.store.GetProject(projectID)
		if !ok {
			return nil, nil, userDir, "", http.StatusNotFound, fmt.Errorf("project %s not found", projectID)
		}
		projectDir = filepath.Join(proj.Path, ".workbench", "packs")
		roots = append(roots, packs.PackRoot{Source: packs.SourceProject, Path: projectDir})
	}
	found, warns := packs.DiscoverPacks(roots)
	if found == nil {
		found = make([]packs.LoadedPack, 0)
	}
	if warns == nil {
		warns = make([]packs.LoadWarning, 0)
	}
	return found, warns, userDir, projectDir, http.StatusOK, nil
}

func writePacksListing(w http.ResponseWriter, found []packs.LoadedPack, warns []packs.LoadWarning, userDir, projectDir string) {
	writeJSON(w, http.StatusOK, map[string]any{
		"packs":    found,
		"warnings": warns,
		"roots":    map[string]string{"user_dir": userDir, "project_dir": projectDir},
	})
}

func (s *Server) handleListPacks(w http.ResponseWriter, r *http.Request) {
	s.listPacks(w, strings.TrimSpace(r.URL.Query().Get("project_id")))
}

func (s *Server) handleListProjectPacks(w http.ResponseWriter, r *http.Request) {
	s.listPacks(w, strings.TrimSpace(r.PathValue("id")))
}

func (s *Server) listPacks(w http.ResponseWriter, projectID string) {
	found, warns, userDir, projectDir, status, err := s.discoverPacks(projectID)
	if err != nil {
		writeJSON(w, status, apiError{Error: err.Error(), Code: codeForStatus(status)})
		return
	}
	writePacksListing(w, found, warns, userDir, projectDir)
}

func codeForStatus(status int) string {
	switch status {
	case http.StatusNotFound:
		return "not_found"
	case http.StatusBadRequest:
		return "invalid"
	}
	return "internal"
}

func findPack(found []packs.LoadedPack, id string) (packs.LoadedPack, bool) {
	for _, p := range found {
		if p.Manifest.ID == id {
			return p, true
		}
	}
	return packs.LoadedPack{}, false
}

func (s *Server) handleGetPack(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	found, warns, _, _, status, err := s.discoverPacks(strings.TrimSpace(r.URL.Query().Get("project_id")))
	if err != nil {
		writeJSON(w, status, apiError{Error: err.Error(), Code: codeForStatus(status)})
		return
	}
	p, ok := findPack(found, id)
	if !ok {
		mapAPIError(w, errNotFound("pack "+id))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pack": p, "warnings": warns})
}

// readManifestBody reads a bounded request body; over the manifest limit it
// writes 413 and returns ok=false.
func readManifestBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	data, err := io.ReadAll(io.LimitReader(r.Body, packs.MaxManifestBytes+1))
	if err != nil {
		mapAPIError(w, errInvalid("read body: "+err.Error()))
		return nil, false
	}
	if len(data) > packs.MaxManifestBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, apiError{
			Error: fmt.Sprintf("manifest exceeds the %d byte limit", packs.MaxManifestBytes), Code: "too_large"})
		return nil, false
	}
	return data, true
}

func (s *Server) handleValidatePack(w http.ResponseWriter, r *http.Request) {
	data, ok := readManifestBody(w, r)
	if !ok {
		return
	}
	m, err := packs.ParseManifest(data)
	if err == nil {
		err = packs.ValidateManifest(m)
	}
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"valid": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"valid": true, "manifest": m})
}

func (s *Server) handleImportPack(w http.ResponseWriter, r *http.Request) {
	data, ok := readManifestBody(w, r)
	if !ok {
		return
	}
	m, err := packs.ParseManifest(data)
	if err == nil {
		err = packs.ValidateManifest(m)
	}
	if err != nil {
		mapAPIError(w, errInvalid(err.Error()))
		return
	}
	// A bare JSON import has no pack directory, so file references cannot be
	// honoured; reject them loudly rather than storing a pack that would fail
	// to load.
	for _, t := range m.Themes {
		if t.File != "" {
			mapAPIError(w, errInvalid(fmt.Sprintf("theme %q: file references are not allowed in a JSON import; use an inline theme", t.ID)))
			return
		}
	}
	for _, sk := range m.Skills {
		if sk.File != "" {
			mapAPIError(w, errInvalid(fmt.Sprintf("skill %q: file references are not allowed in a JSON import; use inline content", sk.Name)))
			return
		}
	}
	overwrite := r.URL.Query().Get("overwrite") == "true"

	// One writer at a time: the conflict check, the publish and any replaced
	// duplicate removal below must not interleave with another import/delete.
	s.packsMu.Lock()
	defer s.packsMu.Unlock()

	userDir := s.userPacksDir()
	if err := os.MkdirAll(userDir, 0o700); err != nil {
		mapAPIError(w, errInternal("create packs dir: "+err.Error()))
		return
	}
	target := filepath.Join(userDir, m.ID+userPackFileSuffix)

	// A user pack is identified by its manifest ID, not its filename: look for
	// every discovered entry that declares this ID, wherever it lives.
	existing := s.userEntriesForID(userDir, m.ID)
	for _, p := range existing {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			// A pack directory is never replaced by an import (that would be a
			// recursive delete); the operator removes it explicitly first.
			mapAPIError(w, errConflict(fmt.Sprintf("user pack %q is a directory (%s); delete it first", m.ID, filepath.Base(p))))
			return
		}
	}
	if len(existing) > 0 && !overwrite {
		mapAPIError(w, errConflict(fmt.Sprintf("pack %q already exists; pass ?overwrite=true to replace it", m.ID)))
		return
	}
	if _, err := os.Lstat(filepath.Join(userDir, m.ID)); err == nil {
		mapAPIError(w, errConflict(fmt.Sprintf("user pack directory %q already exists; delete it first", m.ID)))
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		mapAPIError(w, errInternal("stat pack dir: "+err.Error()))
		return
	}
	if _, err := os.Lstat(target); err == nil {
		// The canonical file name is occupied. It may only be replaced when it
		// IS the pack with this ID; a broken or different pack's file is never
		// clobbered.
		if !containsPath(existing, target) {
			mapAPIError(w, errConflict(fmt.Sprintf("%s already exists but is not a valid %q pack; delete it first", filepath.Base(target), m.ID)))
			return
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		mapAPIError(w, errInternal("stat pack file: "+err.Error()))
		return
	}

	// Persist the exact bytes that passed validation (trimmed). Re-encoding
	// would indent and HTML-escape the manifest, which can push a compact
	// manifest that /validate accepted past MaxManifestBytes.
	payload := bytes.TrimSpace(data)
	if len(payload) < packs.MaxManifestBytes {
		payload = append(append([]byte(nil), payload...), '\n')
	}

	// Dot-prefixed so discovery ignores an in-flight temp file; the .json
	// extension lets the loader verify it before it is published.
	tmp, err := os.CreateTemp(userDir, ".import-*"+userPackFileSuffix)
	if err != nil {
		mapAPIError(w, errInternal("create temp file: "+err.Error()))
		return
	}
	tmpPath := tmp.Name()
	// After a successful rename this is a harmless ENOENT.
	defer func() { _ = os.Remove(tmpPath) }()
	if err := tmp.Chmod(0o600); err == nil {
		_, err = tmp.Write(payload)
		if err == nil {
			err = tmp.Sync()
		}
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
	} else {
		_ = tmp.Close()
	}
	if err != nil {
		mapAPIError(w, errInternal("write pack: "+err.Error()))
		return
	}
	// Verify the bytes that will be published load cleanly before publishing;
	// the verified result is what the response reports.
	loaded, err := packs.LoadPackDir(tmpPath, packs.SourceUser)
	if err != nil {
		mapAPIError(w, errInvalid("pack failed to load: "+err.Error()))
		return
	}
	loaded.Dir = target

	if overwrite {
		err = os.Rename(tmpPath, target)
	} else {
		err = publishExclusive(tmpPath, target, payload)
	}
	if errors.Is(err, os.ErrExist) {
		mapAPIError(w, errConflict(fmt.Sprintf("pack %q already exists; pass ?overwrite=true to replace it", m.ID)))
		return
	}
	if err != nil {
		mapAPIError(w, errInternal("publish pack: "+err.Error()))
		return
	}
	// Replace, don't duplicate: a same-ID user pack stored under another file
	// name would otherwise linger as a shadowed twin of the new file.
	var replaced []string
	for _, p := range existing {
		if filepath.Clean(p) == filepath.Clean(target) {
			continue
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			mapAPIError(w, errInternal(fmt.Sprintf("pack imported, but removing the superseded %s failed: %v", filepath.Base(p), err)))
			return
		}
		replaced = append(replaced, filepath.Base(p))
	}
	s.event("pack.imported", eventRefs{}, map[string]any{"pack_id": m.ID, "version": m.Version, "overwrite": overwrite, "replaced": replaced})
	writeJSON(w, http.StatusCreated, map[string]any{"pack": loaded})
}

// publishExclusive makes src's bytes appear at target only if target does not
// exist. A hard link is atomic (readers never see a partial file); when the
// filesystem refuses links it falls back to O_CREATE|O_EXCL. os.ErrExist is
// returned (wrapped) when target is already taken.
func publishExclusive(src, target string, payload []byte) error {
	err := os.Link(src, target)
	if err == nil || errors.Is(err, os.ErrExist) {
		return err
	}
	f, oerr := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if oerr != nil {
		return oerr
	}
	_, werr := f.Write(payload)
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(target) // we created it, so a partial file must not stay visible
		return werr
	}
	return nil
}

func containsPath(list []string, p string) bool {
	for _, q := range list {
		if filepath.Clean(q) == filepath.Clean(p) {
			return true
		}
	}
	return false
}

// userEntriesForID returns the path of every user-scope pack entry (a winner
// or a shadowed duplicate) whose manifest ID is id.
func (s *Server) userEntriesForID(userDir, id string) []string {
	found, warns := packs.DiscoverPacks([]packs.PackRoot{{Source: packs.SourceUser, Path: userDir}})
	var out []string
	for _, p := range found {
		if p.Manifest.ID == id {
			out = append(out, p.Dir)
		}
	}
	for _, wn := range warns {
		if wn.Kind == packs.WarnShadowed && wn.Source == packs.SourceUser && wn.PackID == id {
			out = append(out, wn.Path)
		}
	}
	return out
}

// insideDir reports whether resolved lies within the (resolved) dir.
func insideDir(dir, resolved string) bool {
	rel, err := filepath.Rel(dir, resolved)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func (s *Server) handleDeletePack(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !packIDRE.MatchString(id) || strings.Contains(id, "..") {
		mapAPIError(w, errInvalid(fmt.Sprintf("pack id %q must match %s", id, packIDRE)))
		return
	}
	s.packsMu.Lock()
	defer s.packsMu.Unlock()

	userDir := s.userPacksDir()
	realUserDir, err := filepath.EvalSymlinks(userDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		mapAPIError(w, errInternal("resolve packs dir: "+err.Error()))
		return
	}

	var removed []string
	if err == nil {
		// A user pack is identified by its manifest ID, never by its file name.
		paths := s.userEntriesForID(userDir, id)
		if len(paths) == 0 {
			// Broken packs have no readable ID; they may be removed by the name
			// they would have had, but ONLY if discovery reported that exact
			// entry as invalid -- a valid pack that happens to be called <id>
			// (and declares another ID) is never touched.
			_, warns := packs.DiscoverPacks([]packs.PackRoot{{Source: packs.SourceUser, Path: userDir}})
			for _, name := range []string{id + userPackFileSuffix, id} {
				p := filepath.Join(userDir, name)
				for _, wn := range warns {
					if wn.Kind == packs.WarnInvalid && filepath.Clean(wn.Path) == p && (wn.PackID == "" || wn.PackID == id) {
						paths = append(paths, p)
						break
					}
				}
			}
		}
		for _, p := range paths {
			if filepath.Clean(filepath.Dir(p)) != filepath.Clean(userDir) {
				mapAPIError(w, errInternal(fmt.Sprintf("refusing to delete %q: it is not directly inside the user packs directory", p)))
				return
			}
			if err := removeUserEntry(realUserDir, filepath.Base(p)); err != nil {
				mapAPIError(w, errInternal(err.Error()))
				return
			}
			removed = append(removed, filepath.Base(p))
		}
	}
	if len(removed) > 0 {
		s.event("pack.deleted", eventRefs{}, map[string]any{"pack_id": id, "removed": removed})
		writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
		return
	}
	for _, bp := range packs.BuiltInStarterPacks() {
		if bp.Manifest.ID == id {
			mapAPIError(w, errForbidden("built-in packs cannot be deleted"))
			return
		}
	}
	mapAPIError(w, errNotFound("pack "+id))
}

// removeUserEntry removes one entry directly inside realUserDir. A symlink is
// removed as a link and never followed; anything else must resolve inside
// realUserDir.
func removeUserEntry(realUserDir, name string) error {
	p := filepath.Join(realUserDir, name)
	fi, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %s: %w", name, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove(p); err != nil {
			return fmt.Errorf("remove %s: %w", name, err)
		}
		return nil
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil || !insideDir(realUserDir, resolved) {
		return fmt.Errorf("refusing to delete %q: it does not resolve inside the user packs directory", name)
	}
	if fi.IsDir() {
		err = os.RemoveAll(resolved)
	} else {
		err = os.Remove(resolved)
	}
	if err != nil {
		return fmt.Errorf("remove %s: %w", name, err)
	}
	return nil
}

type installPackAutomationRequest struct {
	AutomationID string `json:"automation_id"`
	ProjectID    string `json:"project_id"`
	Enabled      bool   `json:"enabled"`
}

func (s *Server) handleInstallPackAutomation(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req installPackAutomationRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeJSON(w, http.StatusRequestEntityTooLarge, apiError{Error: "request body exceeds 65536 bytes", Code: "too_large"})
			return
		}
		mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
		return
	}
	req.AutomationID = strings.TrimSpace(req.AutomationID)
	req.ProjectID = strings.TrimSpace(req.ProjectID)
	if req.AutomationID == "" {
		mapAPIError(w, errInvalid("automation_id is required"))
		return
	}

	found, _, _, _, status, err := s.discoverPacks(req.ProjectID)
	if err != nil {
		writeJSON(w, status, apiError{Error: err.Error(), Code: codeForStatus(status)})
		return
	}
	pack, ok := findPack(found, id)
	if !ok {
		mapAPIError(w, errNotFound("pack "+id))
		return
	}
	var preset *packs.AutomationPreset
	for i := range pack.Manifest.Automations {
		if pack.Manifest.Automations[i].ID == req.AutomationID {
			preset = &pack.Manifest.Automations[i]
			break
		}
	}
	if preset == nil {
		mapAPIError(w, errNotFound(fmt.Sprintf("automation %q in pack %s", req.AutomationID, id)))
		return
	}

	name := preset.Name
	if strings.TrimSpace(name) == "" {
		name = pack.Manifest.Name + ": " + preset.ID
	}
	rule := automations.Rule{
		Name:            name,
		ProjectID:       req.ProjectID,
		Enabled:         req.Enabled,
		TriggerEvent:    preset.TriggerEvent,
		ActionKind:      preset.ActionKind,
		ActionConfig:    append(json.RawMessage(nil), preset.ActionConfig...),
		CooldownSeconds: preset.CooldownSeconds,
		MaxFiresPerHour: preset.MaxFiresPerHour,
	}
	if f := bytes.TrimSpace(preset.Filter); len(f) > 0 && string(f) != "null" {
		fdec := json.NewDecoder(bytes.NewReader(f))
		fdec.DisallowUnknownFields()
		if err := fdec.Decode(&rule.Filter); err != nil {
			mapAPIError(w, errInvalid("preset filter: "+err.Error()))
			return
		}
	}
	// Same validation as POST /api/v1/automations: engine rules, start_loop
	// spec, project existence. A preset that fails it is a 400, not a rule.
	if err := s.validateAutomationRule(&rule); err != nil {
		mapAPIError(w, err)
		return
	}
	sr, err := automationRuleToStore(rule)
	if err != nil {
		mapAPIError(w, errInternal(err.Error()))
		return
	}
	created, err := s.store.CreateAutomationRule(sr)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	out, err := automationRuleFromStore(created)
	if err != nil {
		mapAPIError(w, errInternal(err.Error()))
		return
	}
	s.event("automation.rule_created", eventRefs{projectID: out.ProjectID}, map[string]any{
		"rule_id": out.ID, "trigger_event": out.TriggerEvent, "action_kind": out.ActionKind,
		"pack_id": id, "pack_automation_id": req.AutomationID,
		"pack_source": pack.Source, "pack_dir": pack.Dir})
	writeJSON(w, http.StatusCreated, map[string]any{"rule": out, "pack_source": pack.Source})
}
