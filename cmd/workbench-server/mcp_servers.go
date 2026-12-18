package main

// Task 9.9 — MCP servers (operator-configured tool plumbing).
//
// An MCP server is a name + a transport: http (a JSON-RPC endpoint URL) or
// stdio (a command line to launch). The config is plain (no auth-header
// field in v1 — a server that needs auth bakes it into the URL or command,
// the operator's choice). The allow_unmanaged flag is the policy allowlist:
// when set, this server's tools are free in unmanaged mode only; otherwise
// held in every mode.
//
// The /tools probe runs discovery now (initialize + tools/list) and returns
// the tool list, or a loud 502 naming the failure — the operator sees what
// a server exposes before a turn uses it.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	mcppkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/mcp"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// mcpDiscovery is the result of discovering one live MCP server: its tool
// definitions plus the live client the turn's tool wrappers call through.
// Exactly one of HTTP/Stdio is non-nil (matching the server's transport).
type mcpDiscovery struct {
	Tools []mcppkg.MCPToolDef
	HTTP  *mcppkg.Client
	Stdio *mcppkg.StdioClient
}

// discoverMcpTools runs initialize + tools/list against one live server:
// http via the in-tree client, stdio via the subprocess transport (launched
// with cwd dir — the session's worktree at turn time, "" for the settings
// probe). The returned stdio client (stdio transport only) must be Closed by
// the caller; http clients are stateless per call.
func discoverMcpTools(ctx context.Context, srv storepkg.McpServer, dir string) (*mcpDiscovery, error) {
	_ = ctx
	switch srv.Transport {
	case "http":
		if srv.URL == nil || strings.TrimSpace(*srv.URL) == "" {
			return nil, fmt.Errorf("http server %q has no url", srv.Name)
		}
		c := mcppkg.NewClient(*srv.URL)
		if err := c.Initialize(); err != nil {
			return nil, fmt.Errorf("initialize: %w", err)
		}
		tools, err := c.ListTools()
		if err != nil {
			return nil, fmt.Errorf("list tools: %w", err)
		}
		return &mcpDiscovery{Tools: tools, HTTP: c}, nil
	case "stdio":
		if srv.Command == nil || strings.TrimSpace(*srv.Command) == "" {
			return nil, fmt.Errorf("stdio server %q has no command", srv.Name)
		}
		c, err := mcppkg.NewStdioClient(*srv.Command, dir)
		if err != nil {
			return nil, err
		}
		if err := c.Initialize(); err != nil {
			_ = c.Close()
			return nil, err
		}
		tools, err := c.ListTools()
		if err != nil {
			_ = c.Close()
			return nil, err
		}
		return &mcpDiscovery{Tools: tools, Stdio: c}, nil
	default:
		return nil, fmt.Errorf("unknown transport %q for server %q", srv.Transport, srv.Name)
	}
}

// registerMCPTools discovers the live MCP servers (tools contract §2) and
// registers their tools on reg, in stored order. A name collision with any
// already-registered tool (native, or an earlier server's tool) skips that
// tool, loud (mcp.tool_collision); an unreachable/broken server skips that
// server, loud (mcp.discovery_failed) — the turn proceeds with the remaining
// tools. It returns the tool→server and server→allow_unmanaged maps (for the
// policy) and the stdio clients to close at session end.
func (s *Server) registerMCPTools(ctx context.Context, ses storepkg.Session, workDir string, reg *toolpkg.Registry) (map[string]string, map[string]bool, []*mcppkg.StdioClient) {
	mcpTools := map[string]string{}
	mcpAllowed := map[string]bool{}
	var stdioClients []*mcppkg.StdioClient
	refs := eventRefs{threadID: ses.ThreadID, sessionID: ses.ID}
	for _, srv := range s.store.ListMcpServers() {
		if srv.ArchivedAt != nil {
			continue
		}
		// Names are not unique. Two live servers sharing one must both be
		// allowlisted for the name to be: the flag is per name downstream,
		// and the later row must not widen the earlier one's.
		if prev, seen := mcpAllowed[srv.Name]; seen {
			mcpAllowed[srv.Name] = prev && srv.AllowUnmanaged
		} else {
			mcpAllowed[srv.Name] = srv.AllowUnmanaged
		}
		disc, err := discoverMcpTools(ctx, srv, workDir)
		if err != nil {
			s.event("mcp.discovery_failed", refs, map[string]any{"server": srv.Name, "error": err.Error()})
			s.logf("mcp discovery failed for %s: %v", srv.Name, err)
			continue
		}
		if disc.Stdio != nil {
			stdioClients = append(stdioClients, disc.Stdio)
		}
		for _, def := range disc.Tools {
			var tool toolpkg.Tool
			if disc.HTTP != nil {
				tool = mcppkg.NewMCPTool(disc.HTTP, def)
			} else {
				tool = mcppkg.NewStdioMCPTool(disc.Stdio, def)
			}
			name := tool.Name()
			if _, exists := reg.Get(name); exists {
				s.event("mcp.tool_collision", refs, map[string]any{"tool": name, "server": srv.Name})
				s.logf("mcp tool collision: %s (server %s) skipped", name, srv.Name)
				continue
			}
			reg.Register(tool)
			mcpTools[name] = srv.Name
		}
	}
	return mcpTools, mcpAllowed, stdioClients
}

// validateMcpServerFields is the create/update gate: a non-empty name, a
// known transport, and the matching field (http→url, stdio→command).
func validateMcpServerFields(name, transport, urlStr, cmd string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("name is required")
	}
	switch transport {
	case "http":
		if strings.TrimSpace(urlStr) == "" {
			return fmt.Errorf("http transport requires a url")
		}
		u, err := url.Parse(urlStr)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("url must be an http(s) URL with a host, got %q", urlStr)
		}
	case "stdio":
		if strings.TrimSpace(cmd) == "" {
			return fmt.Errorf("stdio transport requires a command")
		}
	default:
		return fmt.Errorf("transport must be http or stdio, got %q", transport)
	}
	return nil
}

// --- the REST surface ---------------------------------------------------------

// handleListMcpServers serves GET /api/v1/mcp-servers: the live servers
// (archived excluded), stored order.
func (s *Server) handleListMcpServers(w http.ResponseWriter, r *http.Request) {
	out := []storepkg.McpServer{}
	for _, srv := range s.store.ListMcpServers() {
		if srv.ArchivedAt != nil {
			continue
		}
		out = append(out, srv)
	}
	writeJSON(w, http.StatusOK, out)
}

type createMcpServerRequest struct {
	Name           string `json:"name"`
	Transport      string `json:"transport"`
	URL            string `json:"url"`
	Command        string `json:"command"`
	AllowUnmanaged bool   `json:"allow_unmanaged"`
}

// handleCreateMcpServer serves POST /api/v1/mcp-servers. The transport/url/
// command pairing is validated (400 naming the fault); no row on a fault.
func (s *Server) handleCreateMcpServer(w http.ResponseWriter, r *http.Request) {
	var req createMcpServerRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
		return
	}
	name := strings.TrimSpace(req.Name)
	transport := strings.TrimSpace(req.Transport)
	urlStr := strings.TrimSpace(req.URL)
	cmd := strings.TrimSpace(req.Command)
	if err := validateMcpServerFields(name, transport, urlStr, cmd); err != nil {
		mapAPIError(w, errInvalid(err.Error()))
		return
	}
	srv := storepkg.McpServer{
		Name: name, Transport: transport, AllowUnmanaged: req.AllowUnmanaged,
	}
	if transport == "http" {
		srv.URL = &urlStr
	} else {
		srv.Command = &cmd
	}
	created, err := s.store.CreateMcpServer(srv)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	// Events carry id/name/transport only — never url/command (the audit
	// log is not the settings mirror).
	s.event("mcp_server.created", eventRefs{}, map[string]any{"server": created.ID, "name": created.Name, "transport": created.Transport})
	writeJSON(w, http.StatusCreated, created)
}

// handleGetMcpServer serves GET /api/v1/mcp-servers/{id}.
func (s *Server) handleGetMcpServer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	srv, ok := s.store.GetMcpServer(id)
	if !ok {
		mapAPIError(w, errNotFound("mcp server "+id))
		return
	}
	writeJSON(w, http.StatusOK, srv)
}

type updateMcpServerRequest struct {
	Name           *string `json:"name"`
	Transport      *string `json:"transport"`
	URL            *string `json:"url"`
	Command        *string `json:"command"`
	AllowUnmanaged *bool   `json:"allow_unmanaged"`
}

// handleUpdateMcpServer serves PATCH /api/v1/mcp-servers/{id}: pointer
// semantics (omitted = unchanged). A transport change must carry the
// matching field; the merged row is re-validated before the write.
func (s *Server) handleUpdateMcpServer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	srv, ok := s.store.GetMcpServer(id)
	if !ok {
		mapAPIError(w, errNotFound("mcp server "+id))
		return
	}
	if srv.ArchivedAt != nil {
		mapAPIError(w, errConflict("mcp server "+id+" is archived"))
		return
	}
	var req updateMcpServerRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
		return
	}
	if req.Name == nil && req.Transport == nil && req.URL == nil && req.Command == nil && req.AllowUnmanaged == nil {
		mapAPIError(w, errInvalid("nothing to update: pass name, transport, url, command, or allow_unmanaged"))
		return
	}
	if req.Name != nil {
		srv.Name = strings.TrimSpace(*req.Name)
	}
	if req.Transport != nil {
		srv.Transport = strings.TrimSpace(*req.Transport)
	}
	if req.URL != nil {
		v := strings.TrimSpace(*req.URL)
		srv.URL = &v
	}
	if req.Command != nil {
		v := strings.TrimSpace(*req.Command)
		srv.Command = &v
	}
	if req.AllowUnmanaged != nil {
		srv.AllowUnmanaged = *req.AllowUnmanaged
	}
	urlStr, cmd := "", ""
	if srv.URL != nil {
		urlStr = *srv.URL
	}
	if srv.Command != nil {
		cmd = *srv.Command
	}
	if err := validateMcpServerFields(srv.Name, srv.Transport, urlStr, cmd); err != nil {
		mapAPIError(w, errInvalid(err.Error()))
		return
	}
	if err := s.store.UpdateMcpServer(srv); err != nil {
		mapAPIError(w, err)
		return
	}
	s.event("mcp_server.updated", eventRefs{}, map[string]any{"server": srv.ID, "name": srv.Name, "transport": srv.Transport})
	writeJSON(w, http.StatusOK, srv)
}

// handleArchiveMcpServer serves DELETE /api/v1/mcp-servers/{id}: a soft
// delete (409 if already archived). Turns stop discovering it on their next
// start — no running turn is disturbed.
func (s *Server) handleArchiveMcpServer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	srv, ok := s.store.GetMcpServer(id)
	if !ok {
		mapAPIError(w, errNotFound("mcp server "+id))
		return
	}
	if err := s.store.ArchiveMcpServer(id); err != nil {
		mapAPIError(w, err)
		return
	}
	s.event("mcp_server.archived", eventRefs{}, map[string]any{"server": srv.ID, "name": srv.Name})
	archived, _ := s.store.GetMcpServer(id)
	writeJSON(w, http.StatusOK, archived)
}

// handleProbeMcpServer serves GET /api/v1/mcp-servers/{id}/tools: the
// settings "test" action. It runs discovery now and returns the tool list,
// or a loud 502 naming the failure (an unreachable/broken server is visible
// before a turn uses it).
func (s *Server) handleProbeMcpServer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	srv, ok := s.store.GetMcpServer(id)
	if !ok {
		mapAPIError(w, errNotFound("mcp server "+id))
		return
	}
	if srv.ArchivedAt != nil {
		mapAPIError(w, errConflict("mcp server "+id+" is archived"))
		return
	}
	disc, err := discoverMcpTools(r.Context(), srv, "")
	if disc != nil && disc.Stdio != nil {
		defer disc.Stdio.Close()
	}
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"server_id": id, "error": err.Error()})
		return
	}
	out := []map[string]string{}
	for _, t := range disc.Tools {
		out = append(out, map[string]string{"name": t.Name, "description": t.Description})
	}
	writeJSON(w, http.StatusOK, map[string]any{"server_id": id, "tools": out})
}
