package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	scmspkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/scms"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// Typed API errors (WORKBENCH_SERVER_API_v1.md, "Conventions"): the handler
// maps each to its status + code; every one reaches the operator as JSON,
// never a bare 500.
type (
	errInvalid     string // 400, code "invalid"
	errNotFound    string // 404, code "not_found"
	errConflict    string // 409, code "conflict"
	errInternal    string // 500, code "internal"
	errForbidden   string // 403, code "forbidden"
	errUnavailable string // 503, code "unavailable"
	errTooLarge    string // 413, code "too_large"
)

func (e errInvalid) Error() string     { return string(e) }
func (e errNotFound) Error() string    { return string(e) }
func (e errConflict) Error() string    { return string(e) }
func (e errInternal) Error() string    { return string(e) }
func (e errForbidden) Error() string   { return string(e) }
func (e errUnavailable) Error() string { return string(e) }
func (e errTooLarge) Error() string    { return string(e) }

// mapAPIError maps the typed service errors to the contract's error shape
// (status + code). The store's own error vocabulary (Phase 4) maps to the
// same codes: Conflict→409, NotFound→404, Fault→500. Anything untyped is an
// internal error, never a 200.
func mapAPIError(w http.ResponseWriter, err error) {
	var invalid errInvalid
	var notFound errNotFound
	var conflict errConflict
	var internal errInternal
	var forbidden errForbidden
	var unavailable errUnavailable
	var tooLarge errTooLarge
	var storeConflict storepkg.Conflict
	var storeNotFound storepkg.NotFound
	var storeFault storepkg.Fault
	switch {
	case errors.As(err, &invalid):
		writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error(), Code: "invalid"})
	case errors.As(err, &tooLarge):
		writeJSON(w, http.StatusRequestEntityTooLarge, apiError{Error: err.Error(), Code: "too_large"})
	case errors.As(err, &forbidden):
		writeJSON(w, http.StatusForbidden, apiError{Error: err.Error(), Code: "forbidden"})
	case errors.As(err, &notFound) || errors.As(err, &storeNotFound):
		writeJSON(w, http.StatusNotFound, apiError{Error: err.Error(), Code: "not_found"})
	case errors.As(err, &conflict) || errors.As(err, &storeConflict):
		writeJSON(w, http.StatusConflict, apiError{Error: err.Error(), Code: "conflict"})
	case errors.As(err, &unavailable):
		writeJSON(w, http.StatusServiceUnavailable, apiError{Error: err.Error(), Code: "unavailable"})
	case errors.As(err, &internal) || errors.As(err, &storeFault):
		writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error(), Code: "internal"})
	default:
		writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error(), Code: "internal"})
	}
}

type apiError struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

// --- project open (Task 2.2; D4 donor semantics) ---------------------------

type createProjectRequest struct {
	Name             string `json:"name"`
	Path             string `json:"path"`
	RepoURL          string `json:"repo_url"`
	GitInitConfirmed *bool  `json:"git_init_confirmed"`
	GitInitDeclined  *bool  `json:"git_init_declined"`
	DefaultModel     string `json:"default_model"`
}

type patchProjectRequest struct {
	Name         *string `json:"name"`
	RepoURL      *string `json:"repo_url"`
	DefaultModel *string `json:"default_model"`
}

// openProject validates the create request against the operator's real
// filesystem and git, and applies the D4 non-git decision; or (Phase 4,
// Task 4.4) opens an SCM project from repo_url:
//   - path must be absolute and an existing directory (400),
//   - a git repo rejects either git flag (400);
//   - a non-git path needs exactly one of the two flags: confirmed runs a
//     real `git init` (the operator-confirmed write, event-logged),
//     declined opens read-only with no write at all; neither is 409 naming
//     the two choices, both is 400.
//   - repo_url (SCM projects) and path (local) are mutually exclusive:
//     both → 400, and the git-init flags with repo_url → 400 (nothing to
//     init). repo_url must be an https <host>/<owner>/<repo> (SSH → 400,
//     design doc §5: key material has no Phase 4 boundary) and must pass
//     the forge Reachable pre-flight BEFORE any row exists — a dead URL
//     creates nothing. The stored path is the server-owned clone dir
//     (<dataDir>/clones/<host>/<owner>/<repo>, derived before insert so
//     the live-path uniqueness index dedupes repeat opens of the same URL).
//     The clone itself lands on first thread, not at open.
//   - default_model, when given, must be in the server-config model list;
//     otherwise the config default is used.
//
// Ground truth for git-ness is git itself (rev-parse), never a .git
// directory sniff: a worktree, submodule, or bare checkout answers for
// itself.
func (s *Server) openProject(ctx context.Context, req createProjectRequest) (Project, error) {
	if req.RepoURL != "" {
		return s.openSCMProject(ctx, req)
	}
	if req.Path == "" {
		return Project{}, errInvalid("path is required")
	}
	if !filepath.IsAbs(req.Path) {
		return Project{}, errInvalid("path must be absolute, got " + req.Path)
	}
	info, err := os.Stat(req.Path)
	if err != nil {
		return Project{}, errNotFound("path " + req.Path + ": " + err.Error())
	}
	if !info.IsDir() {
		return Project{}, errInvalid("path " + req.Path + " is not a directory")
	}

	repo, err := isGitRepo(req.Path)
	if err != nil {
		return Project{}, errInternal("git detection at " + req.Path + ": " + err.Error())
	}

	confirmed := req.GitInitConfirmed != nil && *req.GitInitConfirmed
	declined := req.GitInitDeclined != nil && *req.GitInitDeclined

	if repo {
		if confirmed || declined {
			return Project{}, errInvalid("path " + req.Path + " is already a git repository: no git_init flag is needed")
		}
	} else {
		switch {
		case confirmed && declined:
			return Project{}, errInvalid("exactly one of git_init_confirmed / git_init_declined must be set")
		case !confirmed && !declined:
			return Project{}, errConflict("path " + req.Path + " is not a git repository: set git_init_confirmed to run git init, or git_init_declined to open it read-only")
		case confirmed:
			if err := runGit(ctx, req.Path, "init"); err != nil {
				return Project{}, errInternal("git init at " + req.Path + ": " + err.Error())
			}
			repo = true // the init just landed: the project is a repo now
			s.event("project.git_init", eventRefs{}, map[string]any{"path": req.Path})
		default: // declined: no write of any kind
			s.event("project.git_init_declined", eventRefs{}, map[string]any{"path": req.Path})
		}
	}

	model, err := s.resolveProjectDefault(req.DefaultModel)
	if err != nil {
		return Project{}, err
	}

	p := Project{Name: strings.TrimSpace(req.Name), Path: req.Path, IsGitRepo: repo, DefaultModel: model}
	// CreateProject generates the id/timestamps, enforces the live-path
	// uniqueness rule (409 on a duplicate open), and returns the stored
	// project.
	created, err := s.store.CreateProject(p)
	if err != nil {
		return Project{}, err
	}
	s.event("project.created", eventRefs{projectID: created.ID},
		map[string]any{"path": created.Path, "model": created.DefaultModel, "git": created.IsGitRepo})
	return created, nil
}

// resolveProjectDefault applies the project-create model precedence:
//  1. Explicit request override.
//  2. Server default (s.cfg.DefaultModel / HIRDFORGE_WORKBENCH_MODEL).
//  3. Best chat-capable model from a healthy inference endpoint
//     (s.preferredHealthyEndpoint() + pickBestChatModel, skipping non-chat
//     models such as embeddings/rerankers/audio).
//  4. Empty string when a ready, affirmatively authenticated external CLI
//     harness (s.smartDefaultHarness()) is available — external CLI harnesses
//     manage their own default model cleanly when Project.DefaultModel is "".
//  5. Loud 400 when none of the above exist.
//
// (Session start's fuller precedence lives in sessions.go resolveModel.)
func (s *Server) resolveProjectDefault(override string) (string, error) {
	model := strings.TrimSpace(override)
	if model == "" {
		model = s.cfg.DefaultModel
	}
	if model == "" {
		if ep := s.preferredHealthyEndpoint(); ep != nil && s.endpointHasChatModel(*ep) {
			if best := pickBestChatModel(s.pickerModels(ep.BaseURL)); best != "" && !isNonChatModelID(best) {
				model = best
			}
		}
	}
	if model == "" {
		if smart, ok := s.smartDefaultHarness(); ok && smart != "" && smart != harness.NativeID && !s.harnessUsesEndpoint(smart) {
			return "", nil
		}
		return "", errInvalid("no default model: set default_model or " + envDefaultModel)
	}
	// The project has no endpoint context: the env model list is the
	// filter when set. When it is empty, the probe-based list applies at
	// turn time (where the endpoint is known) — a name no probe returns
	// fails loudly there, never silently (Task 9.4).
	if len(s.cfg.Models) > 0 && !s.modelAllowed(model, nil) {
		return "", errInvalid(fmt.Sprintf("model %q is not in the configured model list: %s", model, strings.Join(s.cfg.Models, ", ")))
	}
	return model, nil
}

// openSCMProject opens a Gitea-backed project (Phase 4, Task 4.4): the
// repo_url half of the mutually-exclusive pair. Order is load-bearing —
// validate shape, Reachable pre-flight, THEN insert (a dead URL creates
// no row); the clone itself lands on first thread (§ ensureRepoRoot), so
// open is cheap and offline-safe after the probe.
func (s *Server) openSCMProject(ctx context.Context, req createProjectRequest) (Project, error) {
	if req.Path != "" {
		return Project{}, errInvalid("path and repo_url are mutually exclusive: a project is local or a clone target, not both")
	}
	confirmed := req.GitInitConfirmed != nil && *req.GitInitConfirmed
	declined := req.GitInitDeclined != nil && *req.GitInitDeclined
	if confirmed || declined {
		return Project{}, errInvalid("git_init flags are a local-path concern: nothing to init for a repo_url project")
	}
	canon, err := scmspkg.CanonicalizeRepoURL(req.RepoURL)
	if err != nil {
		return Project{}, errInvalid(err.Error())
	}
	if s.forge == nil {
		return Project{}, errInternal("no SCM forge configured")
	}
	if err := s.forge.Reachable(ctx, canon.URL); err != nil {
		return Project{}, errInvalid("repo_url not reachable: " + err.Error())
	}
	model, err := s.resolveProjectDefault(req.DefaultModel)
	if err != nil {
		return Project{}, err
	}
	url := canon.URL
	p := Project{Name: strings.TrimSpace(req.Name), Path: scmspkg.CloneDir(s.dataDir, canon), RepoURL: &url, IsGitRepo: true, DefaultModel: model}
	created, err := s.store.CreateProject(p)
	if err != nil {
		return Project{}, err
	}
	s.event("project.created", eventRefs{projectID: created.ID},
		map[string]any{"path": created.Path, "repo_url": canon.URL, "forge": s.forge.Name(), "model": created.DefaultModel, "git": true})
	return created, nil
}

func (s *Server) archiveProject(id string) (Project, error) {
	if err := s.store.ArchiveProject(id); err != nil {
		return Project{}, err
	}
	p, _ := s.store.GetProject(id)
	s.event("project.archived", eventRefs{projectID: id}, nil)
	return p, nil
}

func (s *Server) handleUnarchiveProject(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == storepkg.ChatScratchProjectID {
		mapAPIError(w, errForbidden(chatProjectImmutableMsg))
		return
	}
	if err := s.store.UnarchiveProject(id); err != nil {
		mapAPIError(w, err)
		return
	}
	p, _ := s.store.GetProject(id)
	s.event("project.unarchived", eventRefs{projectID: id}, nil)
	writeJSON(w, http.StatusOK, s.annotateProject(p))
}

func (s *Server) patchProject(id string, req patchProjectRequest) (Project, error) {
	p, ok := s.store.GetProject(id)
	if !ok {
		return Project{}, errNotFound("project " + id)
	}
	name := p.Name
	if req.Name != nil {
		name = strings.TrimSpace(*req.Name)
	}
	repoURL := p.RepoURL
	if req.RepoURL != nil {
		raw := strings.TrimSpace(*req.RepoURL)
		if raw == "" {
			repoURL = nil
		} else {
			canon, err := scmspkg.CanonicalizeRepoURL(raw)
			if err != nil {
				return Project{}, errInvalid(err.Error())
			}
			u := canon.URL
			repoURL = &u
		}
	}
	defaultModel := p.DefaultModel
	if req.DefaultModel != nil {
		m, err := s.resolveProjectDefault(strings.TrimSpace(*req.DefaultModel))
		if err != nil {
			return Project{}, err
		}
		defaultModel = m
	}
	updated, err := s.store.UpdateProject(id, name, repoURL, defaultModel)
	if err != nil {
		return Project{}, err
	}
	evPayload := map[string]any{
		"name":          updated.Name,
		"default_model": updated.DefaultModel,
	}
	if updated.RepoURL != nil {
		evPayload["repo_url"] = *updated.RepoURL
	}
	s.event("project.updated", eventRefs{projectID: updated.ID}, evPayload)
	return s.annotateProject(updated), nil
}

// gitOriginRemoteURL reads `git -C dir remote get-url origin` with a short
// timeout and strips any embedded credentials. Returns "" if dir is missing,
// not a git repo, or has no origin remote.
func gitOriginRemoteURL(ctx context.Context, dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return ""
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, "git", pinnedGitArgs(dir, "remote", "get-url", "origin")...)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return stripURLCredentials(string(out))
}

// stripURLCredentials removes embedded user:pass@ credentials (and http/https
// userinfo tokens) from git remote URLs before returning them over the API.
func stripURLCredentials(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err == nil {
			if u.User != nil {
				_, hasPass := u.User.Password()
				if hasPass || strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https") {
					u.User = nil
				}
			}
			return u.String()
		}
		if schemeIdx := strings.Index(raw, "://"); schemeIdx >= 0 {
			rest := raw[schemeIdx+3:]
			slashIdx := strings.IndexByte(rest, '/')
			atIdx := strings.IndexByte(rest, '@')
			if atIdx >= 0 && (slashIdx < 0 || atIdx < slashIdx) {
				return raw[:schemeIdx+3] + rest[atIdx+1:]
			}
		}
		return raw
	}
	// SCP-style remote: strip user:pass@ while keeping standard git@host:path.
	if atIdx := strings.IndexByte(raw, '@'); atIdx > 0 {
		colonIdx := strings.IndexByte(raw[:atIdx], ':')
		slashIdx := strings.IndexByte(raw, '/')
		if colonIdx >= 0 && (slashIdx < 0 || atIdx < slashIdx) {
			return raw[atIdx+1:]
		}
	}
	return raw
}

// --- git helpers ------------------------------------------------------------

// isGitRepo asks git itself. A "not a git repository" answer from git is the
// legitimate not-a-repo case; a missing git binary or any other failure is a
// detection error (returned, surfaced as 500 internal) — never guessed as
// "not a repo", which would silently mis-classify the project.
func isGitRepo(path string) (bool, error) {
	cmd := exec.Command("git", pinnedGitArgs(path, "rev-parse", "--is-inside-work-tree")...)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return strings.TrimSpace(string(out)) == "true", nil
	}
	msg := strings.ToLower(string(out))
	if strings.Contains(msg, "not a git repository") {
		return false, nil
	}
	return false, fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
}

// pinnedGitArgs is `git -C dir <handoffGitConfig> args...`. Every repo the
// server runs git over is agent-writable (its .git/config included), so no
// server-side git call may honor a config key that executes a program:
// hooks, fsmonitor, external diff, signature programs and the ext::
// transport are pinned off for all of them, not only the apply path.
func pinnedGitArgs(dir string, args ...string) []string {
	argv := append([]string{"-C", dir}, handoffGitConfig...)
	return append(argv, args...)
}

func runGit(ctx context.Context, dir string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", pinnedGitArgs(dir, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// runGitOutput is runGit for commands whose stdout is the answer (diff,
// rev-parse, ...). Errors carry git's combined output, same as runGit.
func runGitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", pinnedGitArgs(dir, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// --- project HTTP handlers --------------------------------------------------

// maxJSONBodyBytes caps a JSON request body (4 MiB): past it the request
// is a loud 413, never an unbounded decode that can OOM the server. JSON
// control surfaces have no business with megabyte-scale bodies.
const maxJSONBodyBytes = 4 << 20

// jsonDecodeBody decodes a JSON request body into v; a malformed body is a
// typed invalid error (400), not a bare decode failure. An oversized body
// (over maxJSONBodyBytes) is a typed too-large error (413).
func jsonDecodeBody(r *http.Request, v any) error {
	if r.Body != nil {
		r.Body = http.MaxBytesReader(nil, r.Body, maxJSONBodyBytes)
	}
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errTooLarge(fmt.Sprintf("request body exceeds %d bytes", maxJSONBodyBytes))
		}
		return errInvalid("invalid JSON body: " + err.Error())
	}
	return nil
}

func (s *Server) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	var req createProjectRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	p, err := s.openProject(r.Context(), req)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, s.annotateProject(p))
}

func (s *Server) handleListProjects(w http.ResponseWriter, r *http.Request) {
	all := s.store.ListProjects()
	raw := strings.TrimSpace(r.URL.Query().Get("include_archived"))
	if raw == "0" || strings.EqualFold(raw, "false") {
		filtered := make([]Project, 0, len(all))
		for _, p := range all {
			if p.ArchivedAt == nil {
				filtered = append(filtered, p)
			}
		}
		all = filtered
	}
	writeJSON(w, http.StatusOK, s.annotateProjects(all))
}

func (s *Server) handleGetProject(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, ok := s.store.GetProject(id)
	if !ok {
		mapAPIError(w, errNotFound("project "+id))
		return
	}
	writeJSON(w, http.StatusOK, s.annotateProject(p))
}

// chatProjectImmutableMsg is the 403 text for lifecycle changes aimed at the
// hidden chat scratch project.
const chatProjectImmutableMsg = "internal chat scratch project cannot be modified"

func (s *Server) handlePatchProject(w http.ResponseWriter, r *http.Request) {
	if r.PathValue("id") == storepkg.ChatScratchProjectID {
		mapAPIError(w, errForbidden(chatProjectImmutableMsg))
		return
	}
	var req patchProjectRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	p, err := s.patchProject(r.PathValue("id"), req)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleArchiveProject(w http.ResponseWriter, r *http.Request) {
	if r.PathValue("id") == storepkg.ChatScratchProjectID {
		mapAPIError(w, errForbidden(chatProjectImmutableMsg))
		return
	}
	p, err := s.archiveProject(r.PathValue("id"))
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.annotateProject(p))
}

// --- project reorder (Phase 9, Task 9.6) ------------------------------------

type reorderProjectsRequest struct {
	Order []string `json:"order"`
}

// reorderProjects applies the rail's drag-reorder: the request names every
// project exactly once, archived included, in the new order, and the server
// renumbers sort_key = index. The list endpoint then reads that order
// (sort_key, created_at, id). Archived rows stay in the rail, so leaving
// them out would keep an old sort_key (often 0) and pin them at the top.
// A partial or duplicated order is a 400 — the rail's order is one atomic
// fact, never a half-applied permutation.
func (s *Server) reorderProjects(order []string) ([]Project, error) {
	all := map[string]bool{}
	for _, p := range s.store.ListProjects() {
		all[p.ID] = true
	}
	if len(order) != len(all) {
		return nil, errInvalid(fmt.Sprintf("order must name every project exactly once (got %d, want %d)", len(order), len(all)))
	}
	seen := map[string]bool{}
	for _, id := range order {
		if seen[id] {
			return nil, errInvalid("order names project " + id + " more than once")
		}
		seen[id] = true
		if !all[id] {
			return nil, errNotFound("project " + id)
		}
	}
	for i, id := range order {
		if err := s.store.UpdateProjectSortKey(id, i); err != nil {
			return nil, err
		}
	}
	s.event("project.reordered", eventRefs{}, map[string]any{"order": strings.Join(order, ",")})
	return s.store.ListProjects(), nil
}

func (s *Server) handleReorderProjects(w http.ResponseWriter, r *http.Request) {
	var req reorderProjectsRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	ps, err := s.reorderProjects(req.Order)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.annotateProjects(ps))
}
