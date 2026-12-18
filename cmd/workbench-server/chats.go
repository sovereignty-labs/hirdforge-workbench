// Four-modes (v23): chat scratch threads and the project-wide artifacts list.
//
//   - GET  /api/v1/chats                    live kind="chat" threads
//   - POST /api/v1/chats                    create a chat thread
//   - GET  /api/v1/projects/{id}/artifacts  artifacts across a project's threads
//
// A chat thread hangs off the hidden built-in project storepkg.ChatScratchProjectID
// ("__chat__", never listed by ListProjects) and owns an isolated per-thread
// scratch directory under <dataDir>/chat-scratch/<thread id>. The directory is
// the thread's worktree_path with the "root" workspace strategy, so the existing
// messages / artifacts / fork / search / attachments / harness paths work with
// no git repository at all. Routes, tool registration and policy dispatch are
// wired by server.go / workbench_tools.go / policy.go, not here.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// chatScratchDirName is the directory under the data dir that holds the
// scratch project root and, below it, one directory per chat thread.
const chatScratchDirName = "chat-scratch"

// chatEffortMax bounds the effort selector's length; the value itself is a
// provider-defined word (low, high, xhigh, ...), so only its shape is checked.
const chatEffortMax = 32

type createChatRequest struct {
	Title         string `json:"title,omitempty"`
	HarnessID     string `json:"harness_id,omitempty"`
	EndpointID    string `json:"endpoint_id,omitempty"`
	ModelOverride string `json:"model_override,omitempty"`
	Effort        string `json:"effort,omitempty"`
	AccessMode    string `json:"access_mode,omitempty"`
}

// chatScratchRoot is the directory that anchors the scratch project.
func (s *Server) chatScratchRoot() string {
	return filepath.Join(s.dataDir, chatScratchDirName)
}

// ensureChatScratchProject creates <dataDir>/chat-scratch and idempotently
// registers the hidden "__chat__" project over it.
func (s *Server) ensureChatScratchProject() (storepkg.Project, error) {
	root := s.chatScratchRoot()
	if err := os.MkdirAll(root, 0o700); err != nil {
		return storepkg.Project{}, errInternal("create chat scratch dir " + root + ": " + err.Error())
	}
	return s.store.EnsureChatScratchProject(root)
}

// validChatEffort accepts a short provider-defined effort word and refuses
// anything that could not be one (400, never normalized behind the caller).
func validChatEffort(raw string) (string, error) {
	e := strings.TrimSpace(raw)
	if e == "" {
		return "", errInvalid("effort must not be empty when given")
	}
	if len(e) > chatEffortMax {
		return "", errInvalid(fmt.Sprintf("effort must be at most %d characters", chatEffortMax))
	}
	for _, r := range e {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-' || r == '_' || r == '.':
		default:
			return "", errInvalid("effort must be letters, digits, '-', '_' or '.'")
		}
	}
	return e, nil
}

// createChat builds a chat thread: validate every selector first (a bad
// request creates nothing), then the thread row, then its scratch directory.
// A failure after the row exists rolls the row back — a failed create leaves
// no record, same as createThread.
func (s *Server) createChat(ctx context.Context, req createChatRequest) (Thread, error) {
	title := "New chat"
	if strings.TrimSpace(req.Title) != "" {
		t, err := validThreadTitle(req.Title)
		if err != nil {
			return Thread{}, err
		}
		title = t
	}

	th := Thread{
		ProjectID:          storepkg.ChatScratchProjectID,
		Title:              title,
		Kind:               storepkg.ThreadKindChat,
		AccessMode:         modeStandard,
		WorkspaceStrategy:  storepkg.WorkspaceStrategyRoot,
		WorkspaceOwnership: storepkg.WorkspaceOwnershipOwned,
	}
	// A plugin harness starts at unmanaged (D40.4); an explicit access_mode
	// below may only narrow that when the sandbox can hold it.
	harnessID := strings.TrimSpace(req.HarnessID)
	if harnessID == "" && strings.TrimSpace(req.ModelOverride) == "" && strings.TrimSpace(req.EndpointID) == "" {
		// Smart first-run default (Wave 3.5): a bare chat with no harness,
		// model, or endpoint on a server with zero configured inference
		// endpoints and no default inference URL prefers the first ready CLI
		// harness. Any explicit model or endpoint keeps native so the request
		// is never silently re-homed to a harness that does not offer it
		// (ci / e2e saw 'model "qwen" is not offered by harness claude-code').
		if smart, ok := s.smartDefaultHarness(); ok {
			harnessID = smart
		}
	}
	if err := s.applyHarnessChoice(&th, harnessID); err != nil {
		return Thread{}, err
	}
	if m := strings.TrimSpace(req.AccessMode); m != "" {
		if m != modeUnmanaged && m != modeStandard && m != modeManaged {
			return Thread{}, errInvalid("access_mode must be one of unmanaged, standard, managed")
		}
		if !s.pluginModeAllowed(th.HarnessID, m) {
			return Thread{}, errNeedsSandbox(th.HarnessID, m)
		}
		th.AccessMode = m
	}
	if id := strings.TrimSpace(req.EndpointID); id != "" {
		if _, ok := s.store.GetEndpoint(id); !ok {
			return Thread{}, errInvalid("unknown endpoint " + id + ": " + s.knownEndpoints())
		}
		th.EndpointID = &id
	}
	if m := strings.TrimSpace(req.ModelOverride); m != "" {
		// Checked against the endpoint AFTER it is applied; the resolution is
		// only needed when the env model list is empty (the probe is the list
		// then) — the same rule as patchThread — and never for a
		// provider-backed harness, which routes no endpoint at all.
		var ep *resolvedEndpoint
		if len(s.cfg.Models) == 0 && s.harnessUsesEndpoint(th.HarnessID) {
			res, err := s.resolveEndpointForThread(th)
			if err != nil {
				return Thread{}, err
			}
			ep = &res
		}
		if err := s.acceptModel(ctx, m, th, ep); err != nil {
			return Thread{}, err
		}
		th.ModelOverride = &m
	}
	if strings.TrimSpace(req.Effort) != "" {
		e, err := validChatEffort(req.Effort)
		if err != nil {
			return Thread{}, err
		}
		th.Effort = &e
	}

	if _, err := s.ensureChatScratchProject(); err != nil {
		return Thread{}, err
	}
	created, err := s.store.CreateThread(th)
	if err != nil {
		return Thread{}, err
	}
	dir := filepath.Join(s.chatScratchRoot(), created.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		s.rollbackThread(created.ID)
		s.event("chat.create_failed", eventRefs{projectID: storepkg.ChatScratchProjectID, threadID: created.ID},
			map[string]any{"error": "create scratch dir " + dir + ": " + err.Error()})
		return Thread{}, errInternal("create chat scratch dir " + dir + ": " + err.Error())
	}
	created.WorktreePath = dir
	created.WorkspaceStrategy = storepkg.WorkspaceStrategyRoot
	created.WorkspaceOwnership = storepkg.WorkspaceOwnershipOwned
	if err := s.store.UpdateThread(created); err != nil {
		s.rollbackThread(created.ID)
		_ = os.RemoveAll(dir)
		return Thread{}, err
	}

	payload := map[string]any{
		"title":     created.Title,
		"scratch":   dir,
		"harness":   created.HarnessID,
		"access":    created.AccessMode,
		"workspace": created.WorkspaceStrategy,
	}
	if created.EndpointID != nil {
		payload["endpoint_id"] = *created.EndpointID
	}
	if created.ModelOverride != nil {
		payload["model"] = *created.ModelOverride
	}
	s.event("chat.created", eventRefs{projectID: storepkg.ChatScratchProjectID, threadID: created.ID}, payload)
	return created, nil
}

// GET /api/v1/chats — live chat threads, pinned first then newest first (the
// store's order), with the same derived fields as the project thread list.
// NBR Phase 2 (Track N6): the uncompressed body drops the empty optional
// thread keys (see threads.go's nbrDropEmptyThreadKeys — every dropped key is
// verified undefined-safe in web/src: truthiness checks, `===` comparisons or
// `|| "native"` / `?? "project"` defaults). The gzip leg keeps the byte-identical
// full shape; this endpoint's whole point is the uncompressed wire diet.
func (s *Server) handleListChats(w http.ResponseWriter, r *http.Request) {
	annotated := s.annotateThreads(s.store.ListThreadsByKind(storepkg.ThreadKindChat))
	if acceptsGzip(r) {
		writeJSONCompressed(w, r, http.StatusOK, annotated)
		return
	}
	s.writeSlimThreadArray(w, annotated)
}

// decodeOptionalJSONBody decodes an optional JSON request body into v with
// the same maxJSONBodyBytes cap as jsonDecodeBody: an empty body is a clean
// EOF (v stays zero), an oversized body is a typed 413, and anything else
// malformed is a typed 400.
func decodeOptionalJSONBody(r *http.Request, v any) error {
	if r.Body == nil {
		return nil
	}
	r.Body = http.MaxBytesReader(nil, r.Body, maxJSONBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errTooLarge(fmt.Sprintf("request body exceeds %d bytes", maxJSONBodyBytes))
		}
		return errInvalid("invalid JSON body: " + err.Error())
	}
	return nil
}

// POST /api/v1/chats — the body is optional; an empty body creates a default
// chat.
func (s *Server) handleCreateChat(w http.ResponseWriter, r *http.Request) {
	var req createChatRequest
	if err := decodeOptionalJSONBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	th, err := s.createChat(r.Context(), req)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, s.annotateThread(th))
}

// GET /api/v1/projects/{id}/artifacts — visual artifacts of every live thread
// in the project, newest first. Always a JSON array.
func (s *Server) handleListProjectArtifacts(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	if _, ok := s.store.GetProject(projectID); !ok {
		mapAPIError(w, errNotFound("project "+projectID))
		return
	}
	rows := s.store.ListVisualArtifactsByProject(projectID)
	out := make([]visualArtifactView, 0, len(rows))
	for _, a := range rows {
		out = append(out, toVisualArtifactView(a))
	}
	writeJSON(w, http.StatusOK, out)
}
