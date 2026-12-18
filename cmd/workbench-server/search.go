// P19 (D49): Cross-thread full-text search REST endpoint & agent tool:
//   - GET /api/v1/threads/search?q=...&project_id=...&include_archived=...&include_subagents=...&limit=...
//   - Agent tool: thread_search (native + MCP harnesses)
package main

import (
	"net/http"
	"strconv"
	"strings"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

const threadSearchToolName = "thread_search"

func (s *Server) handleSearchThreads(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		mapAPIError(w, errInvalid("q query parameter is required"))
		return
	}
	projectID := strings.TrimSpace(r.URL.Query().Get("project_id"))
	includeArchived := strings.EqualFold(r.URL.Query().Get("include_archived"), "true") || r.URL.Query().Get("include_archived") == "1"
	includeSubagents := strings.EqualFold(r.URL.Query().Get("include_subagents"), "true") || r.URL.Query().Get("include_subagents") == "1"
	limit := 25
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	hits := s.store.SearchThreads(storepkg.ThreadSearchOptions{
		Query:            q,
		ProjectID:        projectID,
		IncludeArchived:  includeArchived,
		IncludeSubagents: includeSubagents,
		Limit:            limit,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"query":   q,
		"results": hits,
	})
}

type threadSearchTool struct {
	server   *Server
	threadID string
}

func (t *threadSearchTool) Name() string { return threadSearchToolName }
func (t *threadSearchTool) Description() string {
	return "Full-text search across thread titles, branch names, and durable message transcripts. Optional arguments: projectId (omit to search caller's project, or pass '*' for all projects), includeArchived (boolean, default false), includeSubagents (boolean, default false), limit (1..100, default 25)."
}
func (t *threadSearchTool) Parameters() map[string]string {
	return map[string]string{
		"query": "Search query (case-insensitive multi-term substring match across titles, branches, and messages)",
	}
}

func (t *threadSearchTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	q := parseOptionalString(args, "query", "q")
	if q == "" {
		return toolpkg.ToolResult{Error: "query is required"}
	}
	projectID := parseOptionalString(args, "projectId", "project_id")
	if projectID == "" {
		if caller, ok := t.server.store.GetThread(t.threadID); ok {
			projectID = caller.ProjectID
		}
	} else if projectID == "*" || strings.EqualFold(projectID, "all") {
		projectID = ""
	}
	includeArchived := parseOptionalBool(args, false, "includeArchived", "include_archived")
	includeSubagents := parseOptionalBool(args, false, "includeSubagents", "include_subagents")
	limit := 25
	if n, err := parseOptionalInt64(args, "limit"); err == nil && n > 0 {
		limit = int(n)
	}
	hits := t.server.store.SearchThreads(storepkg.ThreadSearchOptions{
		Query:            q,
		ProjectID:        projectID,
		IncludeArchived:  includeArchived,
		IncludeSubagents: includeSubagents,
		Limit:            limit,
	})
	return jsonToolOutput(map[string]any{
		"query":   q,
		"results": hits,
	})
}
