// Four-modes (v23): promote a chat thread (or any live thread) into a project.
//
//   - POST /api/v1/threads/{id}/promote
//   - agent tool promote_to_project (depth-0 only; QB wires registration)
//   - classifyPromoteToProject, the policy case QB wires into policy.go
//
// Promotion creates a NEW project thread in the target project (a normal
// worktree thread, kind="project", source_thread_id = the source), seeds it
// with a durable brief + lineage header as its first transcript message, and
// leaves the source thread untouched. The brief is the only context that
// crosses over; the source's tools, secrets and scratch directory do not.
//
// Doctrine (D36.5): a promotion that names a filesystem path (project_path /
// create_project) reaches outside Workbench's own state, so the tool's policy
// case is ALWAYS held — in every access mode — and the path itself is
// confined by validatePromoteProjectPath regardless of who asks.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

const promoteToProjectToolName = "promote_to_project"

// Policy rule ids for promote_to_project (audit trail, contract §1).
const (
	rulePromotePath      = "thread.promote.path"
	rulePromote          = "thread.promote"
	rulePromoteUnmanaged = "thread.promote.unmanaged"
)

// promoteRootsEnv is the optional colon-separated allowlist of directories a
// promotion may register or reuse a project under. Unset = no allowlist (the
// deny rules still apply); set = the resolved path must sit inside one entry.
const promoteRootsEnv = "HIRDFORGE_WORKBENCH_PROMOTE_ROOTS"

const (
	promoteBriefMax        = 16 << 10 // explicit brief cap
	promoteAutoBriefMax    = 4 << 10  // auto-summary cap
	promoteAutoBriefMsgs   = 6        // trailing messages summarized
	promoteAutoBriefPerMsg = 1 << 10  // per-message clip inside the summary
	promoteEventBriefMax   = 1 << 10  // brief excerpt carried on events
	promoteTruncatedMarker = "\n[…truncated]"
)

type promoteThreadRequest struct {
	ProjectID         string             `json:"project_id,omitempty"`
	ProjectPath       string             `json:"project_path,omitempty"`
	ProjectName       string             `json:"project_name,omitempty"`
	CreateProject     bool               `json:"create_project,omitempty"`
	Title             string             `json:"title,omitempty"`
	Brief             string             `json:"brief,omitempty"`
	Branch            string             `json:"branch,omitempty"`
	WorkspaceStrategy *WorkspaceStrategy `json:"workspace_strategy,omitempty"`
	StartTurn         bool               `json:"start_turn,omitempty"`
}

type promoteThreadResponse struct {
	SourceThreadID    string `json:"source_thread_id"`
	TargetThreadID    string `json:"target_thread_id"`
	TargetProjectID   string `json:"target_project_id"`
	TargetProjectName string `json:"target_project_name"`
	TargetTitle       string `json:"target_title"`
	Branch            string `json:"branch"`
	Brief             string `json:"brief"`
	URLHash           string `json:"url_hash"`
	Thread            Thread `json:"thread"`
}

// --- path confinement ---------------------------------------------------------

// Paths a promotion may never register or reuse as a project, matched against
// both the cleaned input and its symlink-resolved form.
var (
	promoteDeniedRoots = []string{"/etc", "/proc", "/sys", "/dev", "/boot", "/root", "/var/run", "/run", "/private/etc", "/private/var"}
	// Matched as whole path components (a project named "x.sshfoo" is fine).
	promoteDeniedComponents = []string{".ssh", ".gnupg", ".aws", ".kube", ".password-store", ".docker", ".netrc"}
	// Matched as consecutive path components (e.g. ".config","gh").
	promoteDeniedSequences = [][]string{{".config", "gh"}, {".config", "git"}, {".local", "share", "keyrings"}}
	// Workbench's own state file names, matched anywhere in the path.
	promoteDeniedSubstrings = []string{"sealed-keychain", "state.sqlite", "workbench-auth", "workbench-tls"}
)

// pathWithin reports whether path equals root or lies below it. Both must be
// clean absolute paths.
func pathWithin(path, root string) bool {
	if path == root {
		return true
	}
	if root == string(filepath.Separator) {
		return strings.HasPrefix(path, root)
	}
	return strings.HasPrefix(path, root+string(filepath.Separator))
}

// resolveForCompare returns the symlink-resolved absolute form of p, or its
// cleaned absolute form when it cannot be resolved (a data dir not created
// yet). Used for the trusted side of a comparison, where failing closed on a
// missing directory would be wrong.
func resolveForCompare(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// promoteDenyReason names why p (clean, absolute) is never promotable, or "".
func promoteDenyReason(p string) string {
	for _, root := range promoteDeniedRoots {
		if pathWithin(p, root) {
			return "inside " + root
		}
	}
	comps := strings.Split(strings.ToLower(p), string(filepath.Separator))
	for _, comp := range comps {
		for _, bad := range promoteDeniedComponents {
			if comp == bad {
				return "contains " + bad
			}
		}
	}
	for _, seq := range promoteDeniedSequences {
		for i := 0; i+len(seq) <= len(comps); i++ {
			match := true
			for j, c := range seq {
				if comps[i+j] != c {
					match = false
					break
				}
			}
			if match {
				return "contains " + strings.Join(seq, "/")
			}
		}
	}
	lower := strings.ToLower(p)
	for _, bad := range promoteDeniedSubstrings {
		if strings.Contains(lower, bad) {
			return "contains " + bad
		}
	}
	return ""
}

// validatePromoteProjectPath confines a promotion's project_path and returns
// the symlink-resolved directory to use. It is deliberately strict: the path
// must be absolute, clean, NUL-free and an existing directory; its resolved
// form may not be (or sit inside, or contain) Workbench's own data dir, a
// system or secret location, the filesystem root, or the user's home itself
// (a project is a specific subdirectory); and when HIRDFORGE_WORKBENCH_PROMOTE_ROOTS
// is set it must sit inside one of those roots. Nothing is created or written.
func validatePromoteProjectPath(rawPath, dataDir string) (string, error) {
	if strings.TrimSpace(rawPath) == "" {
		return "", errInvalid("project_path is empty")
	}
	if strings.ContainsRune(rawPath, 0) {
		return "", errInvalid("project_path contains a NUL byte")
	}
	if !filepath.IsAbs(rawPath) {
		return "", errInvalid("project_path must be absolute, got " + rawPath)
	}
	if filepath.Clean(rawPath) != rawPath {
		return "", errInvalid("project_path must be a clean path (no '..', '.', doubled or trailing slashes): " + rawPath)
	}
	if reason := promoteDenyReason(rawPath); reason != "" {
		return "", errForbidden("project_path " + rawPath + " is not promotable (" + reason + ")")
	}
	resolved, err := filepath.EvalSymlinks(rawPath)
	if err != nil {
		return "", errNotFound("project_path " + rawPath + " does not resolve to an existing directory: " + err.Error())
	}
	resolved = filepath.Clean(resolved)
	info, err := os.Stat(resolved)
	if err != nil {
		return "", errNotFound("project_path " + rawPath + ": " + err.Error())
	}
	if !info.IsDir() {
		return "", errInvalid("project_path " + rawPath + " is not a directory")
	}
	if reason := promoteDenyReason(resolved); reason != "" {
		return "", errForbidden("project_path " + rawPath + " resolves to " + resolved + ", which is not promotable (" + reason + ")")
	}
	if resolved == string(filepath.Separator) {
		return "", errForbidden("project_path must be a specific project directory, not the filesystem root")
	}
	if dataDir != "" {
		data := resolveForCompare(dataDir)
		if pathWithin(resolved, data) {
			return "", errForbidden("project_path " + rawPath + " is inside Workbench's own data directory")
		}
		if pathWithin(data, resolved) {
			return "", errForbidden("project_path " + rawPath + " contains Workbench's own data directory")
		}
	}
	if home, herr := os.UserHomeDir(); herr == nil && home != "" {
		h := resolveForCompare(home)
		if pathWithin(h, resolved) { // equal to, or an ancestor of, $HOME
			return "", errForbidden("project_path must be a specific project directory, not the home directory or one of its parents")
		}
	}
	if roots := strings.TrimSpace(os.Getenv(promoteRootsEnv)); roots != "" {
		allowed := false
		for _, r := range strings.Split(roots, ":") {
			r = strings.TrimSpace(r)
			if r == "" || !filepath.IsAbs(r) {
				continue
			}
			if pathWithin(resolved, resolveForCompare(r)) {
				allowed = true
				break
			}
		}
		if !allowed {
			return "", errForbidden("project_path " + rawPath + " is outside the allowed promote roots (" + promoteRootsEnv + ")")
		}
	}
	return resolved, nil
}

// --- brief --------------------------------------------------------------------

// clipUTF8 cuts s to at most max bytes on a rune boundary; the bool reports
// whether anything was cut (callers mark the cut — never silent).
func clipUTF8(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

// promoteLineage is the header every promoted thread's seed message opens with.
// It uses the source chat's human title and never exposes raw internal thread IDs.
func promoteLineage(src Thread) string {
	title := strings.TrimSpace(src.Title)
	if title == "" || title == "thread "+src.ID {
		return "Promoted from standalone chat"
	}
	return fmt.Sprintf("Promoted from chat %q", title)
}

// promoteBrief builds the seed message text: the lineage header, then either
// the explicit brief (capped at 16 KiB) or a deterministic summary of the
// source's last few messages (capped at 4 KiB). The bool reports truncation.
func (s *Server) promoteBrief(src Thread, explicit string) (string, bool) {
	header := promoteLineage(src)
	body := strings.TrimSpace(explicit)
	truncated := false
	if body != "" {
		if clipped, cut := clipUTF8(body, promoteBriefMax); cut {
			body = strings.TrimRight(clipped, " \t\r\n") + promoteTruncatedMarker
			truncated = true
		}
	} else {
		msgs := s.store.ListMessages(src.ID)
		var parts []string
		for i := len(msgs) - 1; i >= 0 && len(parts) < promoteAutoBriefMsgs; i-- {
			text := strings.TrimSpace(msgs[i].Text)
			if text == "" {
				continue
			}
			role := "User"
			if msgs[i].Role == "assistant" {
				role = "Assistant"
			}
			clipped, cut := clipUTF8(text, promoteAutoBriefPerMsg)
			if cut {
				clipped = strings.TrimRight(clipped, " \t\r\n") + "…"
			}
			parts = append([]string{role + ": " + clipped}, parts...)
		}
		if len(parts) == 0 {
			body = "(The source thread had no messages yet.)"
		} else {
			body = "Recent conversation:\n\n" + strings.Join(parts, "\n\n")
			if clipped, cut := clipUTF8(body, promoteAutoBriefMax); cut {
				body = strings.TrimRight(clipped, " \t\r\n") + promoteTruncatedMarker
				truncated = true
			}
		}
	}
	if strings.HasPrefix(body, header) {
		return body, truncated
	}
	return header + "\n\n" + body, truncated
}

// promotedTitle names the target thread: the requested title, else the
// source's own unless it is still a placeholder.
func promotedTitle(src Thread, requested string) (string, error) {
	if strings.TrimSpace(requested) != "" {
		return validThreadTitle(requested)
	}
	t := strings.TrimSpace(src.Title)
	if t == "" || t == "New chat" || t == "thread "+src.ID {
		return "Promoted chat", nil
	}
	return t, nil
}

// --- target project -----------------------------------------------------------

// resolvePromoteProject finds (or, for create_project, registers) the project
// a promotion lands in. A path is confined first, whatever it is used for.
// A non-git directory is never initialized here: opening one needs the
// operator's explicit git-init / read-only choice on POST /api/v1/projects.
func (s *Server) resolvePromoteProject(ctx context.Context, req promoteThreadRequest) (Project, error) {
	if id := strings.TrimSpace(req.ProjectID); id != "" {
		if id == storepkg.ChatScratchProjectID {
			return Project{}, errInvalid("the chat scratch project cannot be a promotion target")
		}
		p, ok := s.store.GetProject(id)
		if !ok {
			return Project{}, errNotFound("project " + id)
		}
		if p.ArchivedAt != nil {
			return Project{}, errConflict("project " + id + " is archived: promote into a live project")
		}
		return p, nil
	}
	if req.ProjectPath == "" {
		return Project{}, errInvalid("project_id or project_path is required")
	}
	resolved, err := validatePromoteProjectPath(req.ProjectPath, s.dataDir)
	if err != nil {
		return Project{}, err
	}
	for _, p := range s.store.ListProjects() {
		if p.ArchivedAt != nil || p.RepoURL != nil {
			continue
		}
		if resolveForCompare(p.Path) == resolved {
			return p, nil
		}
	}
	if !req.CreateProject {
		return Project{}, errNotFound("no open project at " + resolved + ": set create_project to register it, or promote with a project_id")
	}
	isRepo, err := isGitRepo(resolved)
	if err != nil {
		return Project{}, errInternal("git detection at " + resolved + ": " + err.Error())
	}
	if !isRepo {
		return Project{}, errConflict("path " + resolved + " is not a git repository: open it first via POST /api/v1/projects (choose git init or read-only), then promote with its project_id")
	}
	return s.openProject(ctx, createProjectRequest{Name: strings.TrimSpace(req.ProjectName), Path: resolved})
}

// --- promote ------------------------------------------------------------------

// promoteThread creates the target project thread, links it to the source and
// seeds it. Order is load-bearing: every check that can refuse runs before
// the first write; after the thread exists, any failure removes it again
// (deleteThread, loud) so a failed promotion leaves no half-seeded thread.
func (s *Server) promoteThread(ctx context.Context, sourceThreadID string, req promoteThreadRequest) (promoteThreadResponse, error) {
	src, ok := s.store.GetThread(sourceThreadID)
	if !ok {
		return promoteThreadResponse{}, errNotFound("thread " + sourceThreadID)
	}
	if src.ArchivedAt != nil {
		return promoteThreadResponse{}, errConflict("thread " + sourceThreadID + " is archived: promote a live thread")
	}
	title, err := promotedTitle(src, req.Title)
	if err != nil {
		return promoteThreadResponse{}, err
	}

	// Workspace: an explicit strategy wins; a bare branch means a fresh
	// worktree on that branch. A branch that contradicts a non-worktree
	// strategy is refused rather than ignored.
	branch := strings.TrimSpace(req.Branch)
	if branch != "" && !validGitBranch(branch) {
		return promoteThreadResponse{}, errInvalid("branch must be a local branch name")
	}
	var ws *WorkspaceStrategy
	if req.WorkspaceStrategy != nil {
		cp := *req.WorkspaceStrategy
		ws = &cp
	}
	switch {
	case ws == nil && branch != "":
		ws = &WorkspaceStrategy{Type: storepkg.WorkspaceStrategyWorktree, Branch: branch}
	case ws != nil && branch != "":
		if t := strings.TrimSpace(ws.Type); t != "" && t != storepkg.WorkspaceStrategyWorktree {
			return promoteThreadResponse{}, errInvalid("branch applies only to the worktree workspace strategy, got " + t)
		}
		if strings.TrimSpace(ws.Branch) != "" && strings.TrimSpace(ws.Branch) != branch {
			return promoteThreadResponse{}, errInvalid("branch and workspace_strategy.branch disagree")
		}
		ws.Type = storepkg.WorkspaceStrategyWorktree
		ws.Branch = branch
	}

	// The promoted thread keeps the source's posture and may never be wider
	// (the tool path promotes the caller's own thread, so this also bounds an
	// agent's promotion by its own access mode).
	mode := src.AccessMode
	if mode == "" {
		mode = modeStandard
	}
	srcHarness := src.HarnessID
	if srcHarness == "" {
		srcHarness = harness.NativeID
	}
	if !s.pluginModeAllowed(srcHarness, mode) {
		return promoteThreadResponse{}, errNeedsSandbox(srcHarness, mode)
	}

	proj, err := s.resolvePromoteProject(ctx, req)
	if err != nil {
		return promoteThreadResponse{}, err
	}
	if proj.ArchivedAt != nil {
		return promoteThreadResponse{}, errConflict("project " + proj.ID + " is archived: promote into a live project")
	}
	if !proj.IsGitRepo {
		return promoteThreadResponse{}, errConflict("project " + proj.ID + " is not a git repository: a promoted thread needs a worktree")
	}

	brief, truncated := s.promoteBrief(src, req.Brief)

	created, err := s.createThread(ctx, proj.ID, createThreadRequest{
		Title:             title,
		HarnessID:         srcHarness,
		WorkspaceStrategy: ws,
	})
	if err != nil {
		return promoteThreadResponse{}, err
	}
	fail := func(stage string, cause error) (promoteThreadResponse, error) {
		s.event("thread.promote_failed", eventRefs{projectID: proj.ID, threadID: src.ID},
			map[string]any{"target_thread_id": created.ID, "stage": stage, "error": cause.Error()})
		if derr := s.deleteThread(ctx, created.ID); derr != nil {
			s.event("thread.promote_cleanup_failed", eventRefs{projectID: proj.ID, threadID: created.ID},
				map[string]any{"error": derr.Error(), "source_thread_id": src.ID})
		}
		return promoteThreadResponse{}, cause
	}

	target, ok := s.store.GetThread(created.ID)
	if !ok {
		return fail("reload", errInternal("promoted thread "+created.ID+" vanished after create"))
	}
	target.Kind = storepkg.ThreadKindProject
	sid := src.ID
	target.SourceThreadID = &sid
	target.AccessMode = mode
	target.EndpointID = src.EndpointID
	target.Effort = src.Effort
	target.ModelOverride = src.ModelOverride
	if err := s.store.UpdateThread(target); err != nil {
		return fail("link", err)
	}

	if req.StartTurn {
		if _, err := s.startTurn(ctx, target.ID, brief, "", "", nil); err != nil {
			return fail("start_turn", err)
		}
	} else if err := s.seedPromotedThread(target, brief); err != nil {
		return fail("seed", err)
	}

	finalThread, _ := s.store.GetThread(target.ID)
	urlHash := "#thread/" + finalThread.ID
	briefExcerpt, cut := clipUTF8(brief, promoteEventBriefMax)
	payload := map[string]any{
		"source_thread_id":    src.ID,
		"target_thread_id":    finalThread.ID,
		"target_project_id":   proj.ID,
		"target_project_name": proj.Name,
		"target_title":        finalThread.Title,
		"branch":              finalThread.Branch,
		"brief":               briefExcerpt,
		"url_hash":            urlHash,
	}
	if cut {
		payload["brief_excerpted"] = true
	}
	if truncated {
		payload["brief_truncated"] = true
	}
	if req.StartTurn {
		payload["turn_started"] = true
	}
	s.event("thread.promoted", eventRefs{projectID: src.ProjectID, threadID: src.ID}, payload)
	s.event("thread.promoted", eventRefs{projectID: proj.ID, threadID: finalThread.ID}, payload)
	s.emitThreadEvent(src.ID, nil, "thread.promoted", payload)
	s.emitThreadEvent(finalThread.ID, nil, "thread.promoted", payload)

	return promoteThreadResponse{
		SourceThreadID:    src.ID,
		TargetThreadID:    finalThread.ID,
		TargetProjectID:   proj.ID,
		TargetProjectName: proj.Name,
		TargetTitle:       finalThread.Title,
		Branch:            finalThread.Branch,
		Brief:             brief,
		URLHash:           urlHash,
		Thread:            s.annotateThread(finalThread),
	}, nil
}

// seedPromotedThread records the brief as the first transcript message: one
// finished seed turn (carrying the thread's selectors, like any turn) and one
// user message under it, so the transcript renders and the next real turn
// sees the brief as history. A failure removes the partial turn.
func (s *Server) seedPromotedThread(th Thread, brief string) error {
	harnessID := th.HarnessID
	if harnessID == "" {
		harnessID = harness.NativeID
	}
	epID := ""
	if th.EndpointID != nil {
		epID = *th.EndpointID
	}
	model := ""
	if th.ModelOverride != nil {
		model = *th.ModelOverride
	}
	turn, err := s.store.CreateTurn(storepkg.Turn{
		ThreadID:   th.ID,
		EndpointID: epID,
		Model:      model,
		Effort:     th.Effort,
		AccessMode: th.AccessMode,
		State:      "finished",
		HarnessID:  &harnessID,
	})
	if err != nil {
		return err
	}
	finished := nowRFC3339()
	turn.FinishedAt = &finished
	if err := s.store.UpdateTurn(turn); err != nil {
		s.rollbackTurn(th.ID, turn.ID)
		return err
	}
	if err := s.recordTurnUserMessage(th.ID, turn.ID, brief, nil); err != nil {
		s.rollbackTurn(th.ID, turn.ID)
		return err
	}
	return nil
}

// POST /api/v1/threads/{id}/promote
func (s *Server) handlePromoteThread(w http.ResponseWriter, r *http.Request) {
	var req promoteThreadRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	res, err := s.promoteThread(r.Context(), r.PathValue("id"), req)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

// --- policy -------------------------------------------------------------------

// classifyPromoteToProject is the tier rule for the promote_to_project tool.
// Naming a filesystem path (project_path) or asking to register a project
// (create_project) is held in EVERY mode — unmanaged included: it reaches
// outside the worktree boundary. Promoting into an already-open project by id
// is held in managed/standard and free in unmanaged. Argument keys are read
// exactly as the tool reads them (snake and camel case), so an alias cannot
// slip a path past the classifier.
func classifyPromoteToProject(mode string, args map[string]any) (tier, rule, reason string) {
	if parseOptionalString(args, "project_path", "projectPath") != "" ||
		parseOptionalBool(args, false, "create_project", "createProject") {
		return tierHeld, rulePromotePath, "promoting to a filesystem path requires operator approval"
	}
	if mode == modeUnmanaged {
		return tierFree, rulePromoteUnmanaged, "promote thread into an open project (unmanaged)"
	}
	reason = "promote thread into project"
	if id := parseOptionalString(args, "project_id", "projectId"); id != "" {
		reason += " " + id
	}
	reason += fmt.Sprintf(" (start_turn=%t)", parseOptionalBool(args, false, "start_turn", "startTurn"))
	return tierHeld, rulePromote, reason
}

// --- agent tool ---------------------------------------------------------------

// promoteToProjectTool promotes the CALLING thread only (there is no
// source-thread argument: an agent cannot promote another thread's content).
type promoteToProjectTool struct {
	server   *Server
	threadID string
	ctx      context.Context
}

func (t *promoteToProjectTool) Name() string { return promoteToProjectToolName }

func (t *promoteToProjectTool) Description() string {
	return "Promote this conversation into a project: creates a new project thread (its own git worktree) seeded with a brief and a link back to this thread, and returns a clickable handoff (url_hash). Name an open project with project_id, or a repository directory with project_path (+ create_project to register it). Naming a path always needs operator approval. Optional: project_name, title, brief (defaults to a summary of the recent conversation), branch, start_turn (immediately start the new thread's first turn with the brief)."
}

func (t *promoteToProjectTool) Parameters() map[string]string {
	return map[string]string{
		"project_id":     "Id of an open project to promote into (preferred).",
		"project_path":   "Absolute path of a git repository to promote into; held for operator approval.",
		"project_name":   "Display name when create_project registers a new project.",
		"create_project": "true to register project_path as a project when none is open there (git repositories only).",
		"title":          "Title of the new thread (defaults to this thread's title).",
		"brief":          "Context to seed the new thread with (defaults to a summary of the last few messages).",
		"branch":         "Branch name for the new thread's fresh worktree (defaults to wb/<project>/<thread>).",
		"start_turn":     "true to start the new thread's first turn with the brief right away.",
	}
}

func (t *promoteToProjectTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	ctx := t.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	req := promoteThreadRequest{
		ProjectID:     parseOptionalString(args, "project_id", "projectId"),
		ProjectPath:   parseOptionalString(args, "project_path", "projectPath"),
		ProjectName:   parseOptionalString(args, "project_name", "projectName"),
		CreateProject: parseOptionalBool(args, false, "create_project", "createProject"),
		Title:         parseOptionalString(args, "title"),
		Brief:         parseOptionalString(args, "brief"),
		Branch:        parseOptionalString(args, "branch"),
		StartTurn:     parseOptionalBool(args, false, "start_turn", "startTurn"),
	}
	res, err := t.server.promoteThread(ctx, t.threadID, req)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	b, err := json.Marshal(res)
	if err != nil {
		return toolpkg.ToolResult{Error: fmt.Sprintf("marshal result: %v", err)}
	}
	return toolpkg.ToolResult{Output: string(b)}
}
