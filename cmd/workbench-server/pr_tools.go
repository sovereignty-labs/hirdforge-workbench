// P12 (D42) PR linking and monitoring agent tools:
//
//   - link_pull_request({url})
//   - unlink_pull_request({url})          (also accepts pr_id / prId)
//   - list_thread_pull_requests({})
//   - watch_pull_request({url})           (also accepts pr_id / prId)
//   - unwatch_pull_request({url})         (also accepts pr_id / prId)
//
// All five are tierFree in every mode (read-only forge access + local thread
// metadata); woken turns inherit the thread's policy, approval queue, and
// Landlock sandbox.
package main

import (
	"context"
	"encoding/json"
	"strings"

	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

const (
	linkPullRequestToolName        = "link_pull_request"
	unlinkPullRequestToolName      = "unlink_pull_request"
	listThreadPullRequestsToolName = "list_thread_pull_requests"
	watchPullRequestToolName       = "watch_pull_request"
	unwatchPullRequestToolName     = "unwatch_pull_request"
)

func prRefArg(args map[string]interface{}) string {
	for _, k := range []string{"url", "pr_id", "prId"} {
		if s, ok := args[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func jsonToolOutput(v any) toolpkg.ToolResult {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return toolpkg.ToolResult{Error: "marshal result: " + err.Error()}
	}
	return toolpkg.ToolResult{Output: string(b)}
}

// --- link_pull_request -----------------------------------------------------

type linkPullRequestTool struct {
	server   *Server
	threadID string
}

func (t *linkPullRequestTool) Name() string { return linkPullRequestToolName }

func (t *linkPullRequestTool) Description() string {
	return "Register a pull request URL on this thread so its status is tracked alongside the thread. Idempotent: linking an already-linked PR refreshes metadata and returns already_linked=true."
}

func (t *linkPullRequestTool) Parameters() map[string]string {
	return map[string]string{
		"url": "Full HTTPS pull request URL (e.g. https://git.example.com/owner/repo/pulls/18)",
	}
}

func (t *linkPullRequestTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	rawURL, _ := args["url"].(string)
	if strings.TrimSpace(rawURL) == "" {
		return toolpkg.ToolResult{Error: "url is required"}
	}
	pr, already, err := t.server.linkPullRequest(context.Background(), t.threadID, rawURL)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(map[string]any{
		"pr_id":          pr.ID,
		"url":            pr.WebURL,
		"repo_url":       pr.RepoURL,
		"number":         pr.Number,
		"title":          pr.Title,
		"state":          pr.PRState,
		"ci_state":       pr.CIState,
		"watch_state":    pr.WatchState,
		"already_linked": already,
	})
}

// --- unlink_pull_request ---------------------------------------------------

type unlinkPullRequestTool struct {
	server   *Server
	threadID string
}

func (t *unlinkPullRequestTool) Name() string { return unlinkPullRequestToolName }

func (t *unlinkPullRequestTool) Description() string {
	return "Remove a pull request link from this thread and stop watching it if active. Returns the thread's updated attention_state (returns to inbox when no watches remain)."
}

func (t *unlinkPullRequestTool) Parameters() map[string]string {
	return map[string]string{
		"url": "Full pull request URL or linked pr_id returned by link_pull_request",
	}
}

func (t *unlinkPullRequestTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	ref := prRefArg(args)
	if ref == "" {
		return toolpkg.ToolResult{Error: "url or pr_id is required"}
	}
	pr, attn, count, err := t.server.unlinkPullRequest(t.threadID, ref)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(map[string]any{
		"pr_id":            pr.ID,
		"url":              pr.WebURL,
		"unlinked":         true,
		"attention_state":  attn,
		"watched_pr_count": count,
	})
}

// --- list_thread_pull_requests ---------------------------------------------

type listThreadPullRequestsTool struct {
	server   *Server
	threadID string
}

func (t *listThreadPullRequestsTool) Name() string { return listThreadPullRequestsToolName }

func (t *listThreadPullRequestsTool) Description() string {
	return "List all pull requests linked to this thread along with their watch_state, latest forge snapshot summary (PR state, CI status, mergeable, comment count, last poll error), and the thread's attention_state."
}

func (t *listThreadPullRequestsTool) Parameters() map[string]string {
	return map[string]string{}
}

func (t *listThreadPullRequestsTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	res, err := t.server.listThreadPullRequests(context.Background(), t.threadID)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(res)
}

// --- watch_pull_request ----------------------------------------------------

type watchPullRequestTool struct {
	server   *Server
	threadID string
}

func (t *watchPullRequestTool) Name() string { return watchPullRequestToolName }

func (t *watchPullRequestTool) Description() string {
	return "Start monitoring a pull request on this thread. Auto-links the URL if needed, snapshots the current forge state as a baseline (so existing checks/comments do not false-fire), and wakes this thread when CI checks finish, new comments/reviews land, merge conflicts appear, or the PR merges/closes. End your turn after calling this; do not poll in a loop."
}

func (t *watchPullRequestTool) Parameters() map[string]string {
	return map[string]string{
		"url": "Full HTTPS pull request URL or linked pr_id to watch",
	}
}

func (t *watchPullRequestTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	ref := prRefArg(args)
	if ref == "" {
		return toolpkg.ToolResult{Error: "url or pr_id is required"}
	}
	pr, attn, count, err := t.server.watchPullRequest(context.Background(), t.threadID, ref)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(map[string]any{
		"pr_id":            pr.ID,
		"url":              pr.WebURL,
		"watch_state":      pr.WatchState,
		"attention_state":  attn,
		"watched_pr_count": count,
		"baseline": map[string]any{
			"pr_state":        pr.PRState,
			"merged":          pr.Merged,
			"mergeable":       pr.Mergeable,
			"head_sha":        pr.HeadSHA,
			"ci_state":        pr.CIState,
			"last_comment_id": pr.LastCommentID,
			"last_review_id":  pr.LastReviewID,
		},
	})
}

// --- unwatch_pull_request --------------------------------------------------

type unwatchPullRequestTool struct {
	server   *Server
	threadID string
}

func (t *unwatchPullRequestTool) Name() string { return unwatchPullRequestToolName }

func (t *unwatchPullRequestTool) Description() string {
	return "Stop monitoring a pull request on this thread. When no other watched PRs remain on the thread, returns attention_state to inbox so the thread returns to the operator."
}

func (t *unwatchPullRequestTool) Parameters() map[string]string {
	return map[string]string{
		"url": "Full pull request URL or linked pr_id to stop watching",
	}
}

func (t *unwatchPullRequestTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	ref := prRefArg(args)
	if ref == "" {
		return toolpkg.ToolResult{Error: "url or pr_id is required"}
	}
	pr, attn, count, err := t.server.unwatchPullRequest(t.threadID, ref)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	return jsonToolOutput(map[string]any{
		"pr_id":            pr.ID,
		"url":              pr.WebURL,
		"watch_state":      pr.WatchState,
		"attention_state":  attn,
		"watched_pr_count": count,
	})
}
