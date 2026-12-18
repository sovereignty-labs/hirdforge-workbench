// P19 (D49): Thread fork & merge-back REST endpoints and agent tools:
//   - POST /api/v1/threads/{id}/fork
//   - POST /api/v1/threads/{id}/merge-back
//   - Agent tools: thread_fork (depth-0 only), thread_merge_back (depth-0 & child)
package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

const (
	threadForkToolName      = "thread_fork"
	threadMergeBackToolName = "thread_merge_back"
)

type forkThreadRequest struct {
	Title             string             `json:"title"`
	UpToMessageID     string             `json:"up_to_message_id"`
	WorkspaceStrategy *WorkspaceStrategy `json:"workspace_strategy,omitempty"`
	HarnessID         string             `json:"harness_id"`
	Model             string             `json:"model"`
	AccessMode        string             `json:"access_mode"`
	Message           string             `json:"message"`
}

type forkThreadResult struct {
	Thread             Thread  `json:"thread"`
	CopiedMessages     int     `json:"copied_messages"`
	ForkedFromThreadID string  `json:"forked_from_thread_id"`
	ForkedAtMessageID  *string `json:"forked_at_message_id,omitempty"`
	FirstTurnSessionID string  `json:"first_turn_session_id,omitempty"`
	// NativeSessionFork is true when the child's harness natively branched
	// the source session (ACP session/fork) instead of only carrying the
	// copied DB messages (Deliverable 2, Wave 2A).
	NativeSessionFork bool `json:"native_session_fork,omitempty"`
}

func (s *Server) forkThread(ctx context.Context, callerThreadID, sourceThreadID string, req forkThreadRequest) (forkThreadResult, error) {
	src, ok := s.store.GetThread(sourceThreadID)
	if !ok {
		return forkThreadResult{}, errNotFound("thread " + sourceThreadID)
	}
	if src.Kind == storepkg.ThreadKindTomte {
		return forkThreadResult{}, errConflict("tomte threads cannot be forked")
	}
	proj, ok := s.store.GetProject(src.ProjectID)
	if !ok || proj.ArchivedAt != nil {
		return forkThreadResult{}, errConflict("project " + src.ProjectID + " is archived or missing")
	}

	accessMode := strings.TrimSpace(req.AccessMode)
	if accessMode == "" {
		accessMode = src.AccessMode
	}
	if accessMode == "" {
		accessMode = modeStandard
	}
	if accessMode != modeUnmanaged && accessMode != modeStandard && accessMode != modeManaged {
		return forkThreadResult{}, errInvalid("access_mode must be unmanaged, standard, or managed")
	}
	if callerThreadID != "" {
		if callerTh, ok := s.store.GetThread(callerThreadID); ok {
			if accessModeRank(accessMode) > accessModeRank(callerTh.AccessMode) {
				return forkThreadResult{}, errForbidden(fmt.Sprintf(
					"cannot fork thread with access_mode %q broader than caller %q",
					accessMode, callerTh.AccessMode,
				))
			}
		}
	}

	harnessID := strings.TrimSpace(req.HarnessID)
	if harnessID == "" {
		harnessID = src.HarnessID
	}
	if harnessID == "" {
		harnessID = "native"
	}
	if _, ok := s.harnesses[harnessID]; !ok {
		return forkThreadResult{}, errInvalid("unknown harness_id " + harnessID)
	}

	// Validate up_to_message_id before creating worktrees so errors are clean.
	upTo := strings.TrimSpace(req.UpToMessageID)
	srcMsgs := s.store.ListMessages(src.ID)
	if upTo != "" {
		found := false
		for _, m := range srcMsgs {
			if m.ID == upTo {
				found = true
				break
			}
		}
		if !found {
			return forkThreadResult{}, errNotFound("message " + upTo + " in thread " + src.ID)
		}
	}
	// A native session fork is only honest at the head of the source: the
	// harness's own session carries the whole conversation, so a fork cut
	// earlier would replay more than the child's DB copy shows.
	atHead := upTo == "" || (len(srcMsgs) > 0 && upTo == srcMsgs[len(srcMsgs)-1].ID)

	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "Fork: " + src.Title
	}
	var modelOverride *string
	if m := strings.TrimSpace(req.Model); m != "" {
		modelOverride = &m
	} else if src.ModelOverride != nil {
		m := *src.ModelOverride
		modelOverride = &m
	}

	// Default workspace strategy for a fork on a git repo: cut a fresh owned
	// worktree branched off the source thread's branch (when valid).
	isChat := src.Kind == storepkg.ThreadKindChat
	ws := req.WorkspaceStrategy
	if isChat {
		// A chat fork gets its own scratch directory; a git workspace
		// strategy has no meaning for a plain scratch folder.
		if ws != nil && ws.Type != "" && ws.Type != storepkg.WorkspaceStrategyRoot {
			return forkThreadResult{}, errInvalid("chat forks use their own scratch directory; workspace_strategy is not supported")
		}
		ws = nil
	} else if ws == nil && proj.IsGitRepo {
		baseRef := strings.TrimSpace(src.Branch)
		if baseRef != "" {
			// Only use src.Branch if it actually resolves to a commit.
			if _, verr := runGitCapture(ctx, proj.Path, "rev-parse", "--verify", baseRef+"^{commit}"); verr != nil {
				baseRef = ""
			}
		}
		ws = &WorkspaceStrategy{
			Type:    storepkg.WorkspaceStrategyWorktree,
			BaseRef: baseRef,
		}
	}

	srcID := src.ID
	newThread := Thread{
		ProjectID:          proj.ID,
		Title:              title,
		ModelOverride:      modelOverride,
		EndpointID:         src.EndpointID,
		Effort:             src.Effort,
		AccessMode:         accessMode,
		HarnessID:          harnessID,
		ForkedFromThreadID: &srcID,
	}
	if isChat {
		newThread.ProjectID = storepkg.ChatScratchProjectID
		newThread.Kind = storepkg.ThreadKindChat
		newThread.SourceThreadID = &srcID
		newThread.WorkspaceStrategy = storepkg.WorkspaceStrategyRoot
		newThread.WorkspaceOwnership = storepkg.WorkspaceOwnershipOwned
	}
	created, err := s.store.CreateThread(newThread)
	if err != nil {
		return forkThreadResult{}, err
	}

	var bound Thread
	if isChat {
		dir := filepath.Join(s.chatScratchRoot(), created.ID)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			s.rollbackThread(created.ID)
			s.event("chat.create_failed", eventRefs{projectID: storepkg.ChatScratchProjectID, threadID: created.ID},
				map[string]any{"error": "create scratch dir " + dir + ": " + err.Error()})
			return forkThreadResult{}, errInternal("create chat scratch dir " + dir + ": " + err.Error())
		}
		created.WorktreePath = dir
		if err := s.store.UpdateThread(created); err != nil {
			s.rollbackThread(created.ID)
			_ = os.RemoveAll(dir)
			return forkThreadResult{}, err
		}
		bound = created
	} else {
		bound, err = s.applyThreadWorkspace(ctx, proj, proj.Path, created, ws, false)
		if err != nil {
			return forkThreadResult{}, err
		}
	}

	copied, cutoffID, err := s.store.CopyThreadConversation(src.ID, bound.ID, upTo)
	if err != nil {
		s.rollbackThread(bound.ID)
		if isChat {
			_ = os.RemoveAll(bound.WorktreePath)
		}
		return forkThreadResult{}, err
	}
	if cutoffID != "" {
		bound.ForkedAtMessageID = &cutoffID
		if err := s.store.UpdateThread(bound); err != nil {
			s.rollbackThread(bound.ID)
			if isChat {
				_ = os.RemoveAll(bound.WorktreePath)
			}
			return forkThreadResult{}, err
		}
	}

	// Native session fork (Deliverable 2): when the child stays on the
	// source's harness and the source carries a resume ref, the harness
	// may branch its own session (ACP session/fork) instead of only the
	// copied DB messages driving the transcript. Any fallback is loud but
	// never fails the fork — the copied messages stay clean either way.
	nativeSessionFork := false
	if atHead {
		srcHarnessID := src.HarnessID
		if srcHarnessID == "" {
			srcHarnessID = harness.NativeID
		}
		srcRef := ""
		if src.HarnessSessionRef != nil {
			srcRef = strings.TrimSpace(*src.HarnessSessionRef)
		}
		if harnessID == srcHarnessID && srcRef != "" {
			if forker, ok := s.harnesses[harnessID].(harness.SessionForker); ok {
				forkSpec := harness.ForkSpec{
					ThreadID:        bound.ID,
					Workdir:         bound.WorktreePath,
					ArtifactsDir:    s.artifactsDir(bound.ID),
					SourceResumeRef: srcRef,
					MCPServers:      s.mcpForHarness(),
				}
				if forkSpec.Workdir == "" {
					forkSpec.Workdir = proj.Path
				}
				if bound.ModelOverride != nil {
					forkSpec.Model = *bound.ModelOverride
				}
				if bound.Effort != nil {
					forkSpec.Effort = *bound.Effort
				}
				// Endpoint best-effort: unconfigured (or non-endpoint)
				// harnesses run with the zero Endpoint, never a hard error.
				if s.harnessUsesEndpoint(harnessID) {
					if ep, eerr := s.resolveEndpointForThread(bound); eerr == nil {
						forkSpec.Endpoint = harness.Endpoint{ID: ep.ID, BaseURL: ep.BaseURL, Key: ep.Key}
					}
				}
				newRef, ferr := forker.ForkSession(ctx, forkSpec)
				if ferr == nil && strings.TrimSpace(newRef) != "" {
					newRef = strings.TrimSpace(newRef)
					bound.HarnessSessionRef = &newRef
					if err := s.store.UpdateThread(bound); err != nil {
						s.rollbackThread(bound.ID)
						return forkThreadResult{}, err
					}
					nativeSessionFork = true
				} else {
					if ferr != nil {
						s.event("harness.fork_fallback", eventRefs{projectID: proj.ID, threadID: bound.ID}, map[string]any{
							"harness":          harnessID,
							"source_thread_id": src.ID,
							"source_ref":       srcRef,
							"unsupported":      errors.Is(ferr, harness.ErrForkUnsupported),
							"reason":           ferr.Error(),
						})
					}
					// Leave HarnessSessionRef nil: the fork stands on the
					// copied DB messages alone.
					bound.HarnessSessionRef = nil
				}
			}
		}
	}

	s.event("thread.forked", eventRefs{projectID: proj.ID, threadID: bound.ID}, map[string]any{
		"forked_from_thread_id": src.ID,
		"forked_at_message_id":  cutoffID,
		"copied_messages":       copied,
		"native_session_fork":   nativeSessionFork,
	})
	s.emitThreadEvent(src.ID, nil, "thread.forked", map[string]any{
		"fork_thread_id":  bound.ID,
		"fork_title":      bound.Title,
		"copied_messages": copied,
	})

	res := forkThreadResult{
		Thread:             s.annotateThread(bound),
		CopiedMessages:     copied,
		ForkedFromThreadID: src.ID,
		ForkedAtMessageID:  bound.ForkedAtMessageID,
		NativeSessionFork:  nativeSessionFork,
	}
	if firstMsg := strings.TrimSpace(req.Message); firstMsg != "" {
		ses, err := s.startTurn(ctx, bound.ID, firstMsg, "", "", nil)
		if err != nil {
			return res, err
		}
		res.FirstTurnSessionID = ses.ID
		if refreshed, ok := s.store.GetThread(bound.ID); ok {
			res.Thread = s.annotateThread(refreshed)
		}
	}
	return res, nil
}

func (s *Server) handleForkThread(w http.ResponseWriter, r *http.Request) {
	srcID := r.PathValue("id")
	var req forkThreadRequest
	if r.Body != nil {
		// Allow empty body (defaults to Fork: <title> from latest message).
		_ = jsonDecodeBody(r, &req)
	}
	res, err := s.forkThread(r.Context(), "", srcID, req)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

type mergeBackRequest struct {
	TargetThreadID        string `json:"target_thread_id"`
	Summary               string `json:"summary"`
	IncludeGitDiffSummary *bool  `json:"include_git_diff_summary,omitempty"`
	ArchiveSource         bool   `json:"archive_source"`
	Mode                  string `json:"mode"`
}

type mergeBackResult struct {
	SourceThreadID string `json:"source_thread_id"`
	TargetThreadID string `json:"target_thread_id"`
	Summary        string `json:"summary"`
	Delivery       string `json:"delivery"`
	ArchivedSource bool   `json:"archived_source"`
	MergedAt       string `json:"merged_at"`
}

func (s *Server) mergeBackThread(ctx context.Context, callerThreadID, sourceThreadID string, req mergeBackRequest) (mergeBackResult, error) {
	src, ok := s.store.GetThread(sourceThreadID)
	if !ok {
		return mergeBackResult{}, errNotFound("thread " + sourceThreadID)
	}
	targetID := strings.TrimSpace(req.TargetThreadID)
	if targetID == "" && src.ForkedFromThreadID != nil {
		targetID = strings.TrimSpace(*src.ForkedFromThreadID)
	}
	if targetID == "" {
		return mergeBackResult{}, errInvalid("target_thread_id is required when thread has no forked_from_thread_id")
	}
	if targetID == src.ID {
		return mergeBackResult{}, errInvalid("cannot merge a thread back into itself")
	}
	target, ok := s.store.GetThread(targetID)
	if !ok {
		return mergeBackResult{}, errNotFound("target thread " + targetID)
	}
	if target.ArchivedAt != nil {
		return mergeBackResult{}, errConflict("target thread " + targetID + " is archived")
	}
	if callerThreadID != "" {
		if callerTh, ok := s.store.GetThread(callerThreadID); ok {
			if src.ID != callerTh.ID {
				if err := checkInteropPrivilege(callerTh, src); err != nil {
					return mergeBackResult{}, err
				}
			}
			if err := checkInteropPrivilege(callerTh, target); err != nil {
				return mergeBackResult{}, err
			}
		}
	}

	summary := strings.TrimSpace(req.Summary)
	if summary == "" {
		// Fall back to the latest assistant message on the source fork.
		msgs := s.store.ListMessages(src.ID)
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role == "assistant" && strings.TrimSpace(msgs[i].Text) != "" {
				summary = strings.TrimSpace(msgs[i].Text)
				break
			}
		}
	}
	if summary == "" {
		return mergeBackResult{}, errInvalid("summary is required when the fork has no assistant reply to merge back")
	}

	includeDiff := true
	if req.IncludeGitDiffSummary != nil {
		includeDiff = *req.IncludeGitDiffSummary
	}
	var diffNote string
	if includeDiff && src.WorktreePath != "" && src.Branch != "" && src.BaseBranch != "" {
		if stat, err := runGitCapture(ctx, src.WorktreePath, "diff", "--stat", src.BaseBranch+"...HEAD"); err == nil && strings.TrimSpace(stat) != "" {
			diffNote = "\n\nGit diff (" + src.BaseBranch + "..." + src.Branch + "):\n```\n" + strings.TrimSpace(stat) + "\n```"
		}
	}

	isDirectFork := src.ForkedFromThreadID != nil && *src.ForkedFromThreadID == target.ID
	var header string
	if isDirectFork {
		header = fmt.Sprintf("[Merged back from fork %q (%s)", src.Title, src.ID)
	} else {
		header = fmt.Sprintf("[Merged summary from thread %q (%s)", src.Title, src.ID)
	}
	if src.Branch != "" {
		header += " · branch " + src.Branch
	}
	header += "]\n\n"
	deliveredText := header + summary + diffNote

	mode := strings.TrimSpace(req.Mode)
	if mode == "" {
		mode = "auto"
	}
	sendRes, err := s.sendToThread(ctx, src.ID, target.ID, deliveredText, mode, "")
	if err != nil {
		return mergeBackResult{}, err
	}

	now := nowRFC3339()
	targetCopy := target.ID
	src.MergedIntoThreadID = &targetCopy
	src.MergedAt = &now
	archivedNow := false
	if req.ArchiveSource && src.ArchivedAt == nil {
		if _, live := s.runningSession(src.ID); !live {
			src.ArchivedAt = &now
			archivedNow = true
		}
	}
	if archivedNow {
		// Hold policyMu.Lock() across policyGen++, lease revocation, AND durable
		// UpdateThread commit so no grant or match can observe a split archive state.
		if err := s.withThreadPolicyMutation(src.ID, "thread_archived", func() error {
			return s.store.UpdateThread(src)
		}); err != nil {
			return mergeBackResult{}, err
		}
	} else {
		if err := s.store.UpdateThread(src); err != nil {
			return mergeBackResult{}, err
		}
	}
	if archivedNow {
		_ = s.store.StopAllThreadWatches(src.ID, now)
		s.revokeThreadSecrets(src.ID, "thread archived on merge-back")
		s.cancelThreadQuestions(src.ID, "thread archived on merge-back")
		if n, err := s.cancelPendingQueued(src.ID); err == nil && n > 0 {
			s.emitQueueUpdated(src.ID, "cancelled", nil)
		}
		if s.preview != nil {
			s.preview.CloseThread(src.ID)
		}
	}

	s.event("thread.merged_back", eventRefs{projectID: src.ProjectID, threadID: src.ID}, map[string]any{
		"target_thread_id": target.ID,
		"delivery":         sendRes.Record.Delivery,
		"archived_source":  src.ArchivedAt != nil,
	})
	s.emitThreadEvent(src.ID, nil, "thread.merged_back", map[string]any{
		"source_thread_id": src.ID,
		"target_thread_id": target.ID,
		"merged_at":        now,
		"archived_source":  src.ArchivedAt != nil,
	})
	s.emitThreadEvent(target.ID, nil, "thread.merged_back", map[string]any{
		"source_thread_id": src.ID,
		"source_title":     src.Title,
		"target_thread_id": target.ID,
		"merged_at":        now,
	})

	return mergeBackResult{
		SourceThreadID: src.ID,
		TargetThreadID: target.ID,
		Summary:        summary,
		Delivery:       sendRes.Record.Delivery,
		ArchivedSource: src.ArchivedAt != nil,
		MergedAt:       now,
	}, nil
}

func (s *Server) handleMergeBackThread(w http.ResponseWriter, r *http.Request) {
	srcID := r.PathValue("id")
	var req mergeBackRequest
	if r.Body != nil {
		if err := jsonDecodeBody(r, &req); err != nil {
			mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
			return
		}
	}
	res, err := s.mergeBackThread(r.Context(), "", srcID, req)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- Agent tools: thread_fork & thread_merge_back ---------------------------

type threadForkTool struct {
	server   *Server
	threadID string
	ctx      context.Context
}

func (t *threadForkTool) Name() string { return threadForkToolName }
func (t *threadForkTool) Description() string {
	return "Fork a thread (defaults to the calling thread) into a new top-level thread carrying its conversation transcript up to upToMessageId (optional) and a fresh worktree branched off the source branch. Optional arguments: threadId, title, upToMessageId, workspaceStrategy, harnessId, model, accessMode (cannot exceed caller), message (optional first prompt)."
}
func (t *threadForkTool) Parameters() map[string]string { return map[string]string{} }
func (t *threadForkTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	srcID := parseOptionalString(args, "threadId", "thread_id", "sourceThreadId", "source_thread_id")
	if srcID == "" {
		srcID = t.threadID
	}
	var ws *WorkspaceStrategy
	rawWS, hasWS := args["workspaceStrategy"]
	if !hasWS {
		rawWS, hasWS = args["workspace_strategy"]
	}
	if hasWS && rawWS != nil {
		parsed, err := parseWorkspaceStrategyArg(rawWS)
		if err != nil {
			return toolpkg.ToolResult{Error: err.Error()}
		}
		ws = parsed
	}
	ctx := t.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := t.server.forkThread(ctx, t.threadID, srcID, forkThreadRequest{
		Title:             parseOptionalString(args, "title"),
		UpToMessageID:     parseOptionalString(args, "upToMessageId", "up_to_message_id"),
		WorkspaceStrategy: ws,
		HarnessID:         parseOptionalString(args, "harnessId", "harness_id"),
		Model:             parseOptionalString(args, "model", "modelOverride", "model_override"),
		AccessMode:        parseOptionalString(args, "accessMode", "access_mode"),
		Message:           parseOptionalString(args, "message", "prompt"),
	})
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(res)
}

type threadMergeBackTool struct {
	server   *Server
	threadID string
	ctx      context.Context
}

func (t *threadMergeBackTool) Name() string { return threadMergeBackToolName }
func (t *threadMergeBackTool) Description() string {
	return "Merge a forked thread's findings/summary back into its parent thread (or targetThreadId) via provenance-tagged delivery. Refuses targeting a thread with broader access_mode. Optional arguments: sourceThreadId (defaults to calling thread), targetThreadId (defaults to source's forked_from_thread_id), summary (defaults to latest assistant reply), includeGitDiffSummary (boolean, default true), archiveSource (boolean, default false), mode ('auto'|'queue'|'steer')."
}
func (t *threadMergeBackTool) Parameters() map[string]string { return map[string]string{} }
func (t *threadMergeBackTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	srcID := parseOptionalString(args, "sourceThreadId", "source_thread_id", "threadId", "thread_id")
	if srcID == "" {
		srcID = t.threadID
	}
	incDiff := parseOptionalBool(args, true, "includeGitDiffSummary", "include_git_diff_summary")
	ctx := t.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := t.server.mergeBackThread(ctx, t.threadID, srcID, mergeBackRequest{
		TargetThreadID:        parseOptionalString(args, "targetThreadId", "target_thread_id"),
		Summary:               parseOptionalString(args, "summary", "message"),
		IncludeGitDiffSummary: &incDiff,
		ArchiveSource:         parseOptionalBool(args, false, "archiveSource", "archive_source"),
		Mode:                  parseOptionalString(args, "mode"),
	})
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(res)
}
