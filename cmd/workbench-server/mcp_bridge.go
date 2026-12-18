// P18 (D48) — Built-in loopback Streamable HTTP MCP bridge.
//
// Exposes every Workbench-native orchestration tool (P11–P17+) to external ACP
// plugin harnesses (OpenCode, Antigravity, Claude Code, Codex) over a per-turn
// token-scoped loopback HTTP endpoint. Every tools/call executes through the
// thread's tieredPolicy (so tierHeld tools pause in the Approval Queue and
// tierDenied tools are refused loudly) and emits normal tool_start / tool_end
// telemetry frames on the thread's event stream.
package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/agentpolicy"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

const (
	builtinMCPServerName      = "workbench"
	builtinMCPProtocolVersion = "2025-03-26"
	mcpMaxInlineImageBytes    = 5 << 20 // 5 MiB cap for inline MCP image blocks
)

type mcpTurnBinding struct {
	// pathID is the non-secret per-turn route identifier in /mcp/{id} (when
	// empty, register falls back to token for direct test callers). Keeping
	// pathID distinct from token guarantees that passing the endpoint URL on a
	// CLI argv (e.g. codex -c mcp_servers.workbench.url=...) never leaks the
	// Bearer secret into process listings.
	pathID       string
	token        string
	ctx          context.Context
	reg          *toolpkg.Registry
	io           *sessionTurnIO
	artifactsDir string
}

type mcpBridge struct {
	mu       sync.Mutex
	ln       net.Listener
	srv      *http.Server
	port     int
	closed   bool
	bindings map[string]*mcpTurnBinding
}

func newMCPBridge() *mcpBridge {
	return &mcpBridge{bindings: map[string]*mcpTurnBinding{}}
}

func (b *mcpBridge) ensureStarted() (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0, errors.New("workbench MCP bridge is closed")
	}
	if b.ln != nil {
		return b.port, nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("listen workbench MCP bridge: %w", err)
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		return 0, errors.New("workbench MCP bridge: unexpected listener address")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp/{token}", b.handleMCP)
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	b.ln = ln
	b.srv = srv
	b.port = addr.Port
	go func() {
		_ = srv.Serve(ln)
	}()
	return b.port, nil
}

func (b *mcpBridge) close() {
	b.mu.Lock()
	b.closed = true
	srv := b.srv
	b.srv = nil
	b.ln = nil
	b.bindings = map[string]*mcpTurnBinding{}
	b.mu.Unlock()
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}
}

func (b *mcpBridge) register(bind *mcpTurnBinding) (string, func(), error) {
	port, err := b.ensureStarted()
	if err != nil {
		return "", nil, err
	}
	routeKey := bind.pathID
	if routeKey == "" {
		routeKey = bind.token
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return "", nil, errors.New("workbench MCP bridge is closed")
	}
	b.bindings[routeKey] = bind
	b.mu.Unlock()

	cleanup := func() {
		b.mu.Lock()
		delete(b.bindings, routeKey)
		b.mu.Unlock()
	}
	return fmt.Sprintf("http://127.0.0.1:%d/mcp/%s", port, routeKey), cleanup, nil
}

func (b *mcpBridge) lookup(token string) *mcpTurnBinding {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.bindings[token]
}

// openTurnMCPBridge mints a per-turn loopback MCP endpoint exposing all
// Workbench tools (P11–P17+) for one external plugin-harness turn.
func (s *Server) openTurnMCPBridge(ctx context.Context, io *sessionTurnIO) (harness.MCPServer, func(), error) {
	if s.mcpBridge == nil {
		return harness.MCPServer{}, nil, errors.New("mcp bridge unavailable")
	}
	var rawID [16]byte
	if _, err := rand.Read(rawID[:]); err != nil {
		return harness.MCPServer{}, nil, fmt.Errorf("mint mcp bridge route id: %w", err)
	}
	pathID := hex.EncodeToString(rawID[:])

	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return harness.MCPServer{}, nil, fmt.Errorf("mint mcp bridge token: %w", err)
	}
	token := hex.EncodeToString(raw[:])

	reg := toolpkg.NewRegistry()
	s.registerWorkbenchTools(ctx, io.ses, io.host, io.turnID, reg)

	url, cleanup, err := s.mcpBridge.register(&mcpTurnBinding{
		pathID:       pathID,
		token:        token,
		ctx:          ctx,
		reg:          reg,
		io:           io,
		artifactsDir: s.artifactsDir(io.ses.ThreadID),
	})
	if err != nil {
		return harness.MCPServer{}, nil, err
	}
	return harness.MCPServer{
		Name:      builtinMCPServerName,
		Transport: "http",
		URL:       url,
		Headers: map[string]string{
			"Authorization": "Bearer " + token,
		},
		Builtin:      true,
		BuiltinTools: reg.List(),
	}, cleanup, nil
}

// --- JSON-RPC 2.0 Streamable HTTP handler -----------------------------------

type mcpRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

func (b *mcpBridge) handleMCP(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	bind := b.lookup(token)
	if bind == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	want := "Bearer " + bind.token
	if subtle.ConstantTimeCompare([]byte(auth), []byte(want)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	switch r.Method {
	case http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodGet:
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	case http.MethodPost:
		// handled below
	default:
		w.Header().Set("Allow", "POST, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req mcpRPCRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
	if err := dec.Decode(&req); err != nil {
		writeMCPJSON(w, http.StatusBadRequest, mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &mcpRPCError{Code: -32700, Message: "parse error: " + err.Error()},
		})
		return
	}

	// JSON-RPC notification (no id): acknowledge with 202 Accepted.
	if len(req.ID) == 0 || string(req.ID) == "null" {
		if strings.HasPrefix(req.Method, "notifications/") {
			w.WriteHeader(http.StatusAccepted)
			return
		}
	}

	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		proto := builtinMCPProtocolVersion
		if p.ProtocolVersion == "2024-11-05" || p.ProtocolVersion == "2025-03-26" || p.ProtocolVersion == "2025-06-18" {
			proto = p.ProtocolVersion
		}
		w.Header().Set("Mcp-Session-Id", bind.io.ses.ID)
		writeMCPJSON(w, http.StatusOK, mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": proto,
				"capabilities": map[string]any{
					"tools": map[string]any{"listChanged": false},
				},
				"serverInfo": map[string]any{
					"name":    builtinMCPServerName,
					"version": "1.5.0",
				},
			},
		})
	case "ping":
		writeMCPJSON(w, http.StatusOK, mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		})
	case "tools/list":
		writeMCPJSON(w, http.StatusOK, mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": mcpToolSchemas(bind.reg)},
		})
	case "tools/call":
		b.handleToolCall(w, r, bind, req)
	default:
		writeMCPJSON(w, http.StatusOK, mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &mcpRPCError{Code: -32601, Message: "method not found: " + req.Method},
		})
	}
}

func mcpToolSchemas(reg *toolpkg.Registry) []map[string]any {
	names := reg.List()
	out := make([]map[string]any, 0, len(names))
	for _, name := range names {
		t, ok := reg.Get(name)
		if !ok {
			continue
		}
		params := t.Parameters()
		props := make(map[string]any, len(params))
		req := make([]string, 0, len(params))
		for k, desc := range params {
			// Leave property type unconstrained so callers may pass strings,
			// objects, arrays, or booleans (e.g. ask_user questions, workspaceStrategy).
			props[k] = map[string]any{"description": desc}
			req = append(req, k)
		}
		if opt, ok := t.(interface{ OptionalParameters() map[string]string }); ok {
			for k, desc := range opt.OptionalParameters() {
				if _, exists := props[k]; !exists {
					props[k] = map[string]any{"description": desc}
				}
			}
		}
		sort.Strings(req)
		schema := map[string]any{
			"type":                 "object",
			"properties":           props,
			"additionalProperties": true,
		}
		if len(req) > 0 {
			schema["required"] = req
		}
		out = append(out, map[string]any{
			"name":        t.Name(),
			"description": t.Description(),
			"inputSchema": schema,
		})
	}
	return out
}

func (b *mcpBridge) handleToolCall(w http.ResponseWriter, r *http.Request, bind *mcpTurnBinding, req mcpRPCRequest) {
	var p struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil || strings.TrimSpace(p.Name) == "" {
		writeMCPJSON(w, http.StatusOK, mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &mcpRPCError{Code: -32602, Message: "invalid tools/call params"},
		})
		return
	}
	tool, ok := bind.reg.Get(p.Name)
	if !ok || tool == nil {
		writeMCPJSON(w, http.StatusOK, mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &mcpRPCError{Code: -32602, Message: "unknown tool: " + p.Name},
		})
		return
	}
	args := p.Arguments
	if args == nil {
		args = map[string]any{}
	}

	// Derive call context from both the turn context and HTTP request context so
	// an operator stop or client disconnect aborts cleanly.
	callCtx, cancel := context.WithCancel(bind.ctx)
	defer cancel()
	go func() {
		select {
		case <-r.Context().Done():
			cancel()
		case <-callCtx.Done():
		}
	}()

	// Enforce the exact same Workbench tieredPolicy as the native harness.
	dec, derr := bind.io.Decide(callCtx, agentpolicy.Effect{
		Kind: agentpolicy.EffectTool,
		Tool: p.Name,
		Args: args,
	})
	if derr != nil {
		writeMCPJSON(w, http.StatusOK, mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  mcpCallResult("policy error: "+derr.Error(), true),
		})
		return
	}
	if dec.Verdict != agentpolicy.VerdictAllow {
		reason := dec.Reason
		if reason == "" {
			reason = "denied by Workbench policy"
		}
		writeMCPJSON(w, http.StatusOK, mcpRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  mcpCallResult("policy denied ("+p.Name+"): "+reason, true),
		})
		return
	}
	if dec.ModifiedArgs != nil {
		args = dec.ModifiedArgs
	}
	decisionID := bind.io.policy.takeDecisionLink()

	argsJSON, _ := json.Marshal(args)
	callID := bind.io.mapper.claimCallID("")
	started := time.Now()
	bind.io.mapper.emit(bind.io.ses.ID, "tool_start", payloadToolStart{
		CallID:      callID,
		Tool:        p.Name,
		ArgsExcerpt: truncate(string(argsJSON)),
		StartedAt:   started.UTC().Format(time.RFC3339),
		DecisionID:  decisionID,
	})

	res := tool.Execute(args)
	durMS := time.Since(started).Milliseconds()
	callOK := res.Error == ""
	resultOut := res.Output
	if resultOut == "" {
		resultOut = res.Error
	}
	mcpText := res.Output
	if !callOK {
		mcpText = res.Error
	}
	bind.io.policy.recordToolOutcome(decisionID, callOK, truncate(resultOut))
	bind.io.ToolEnd(harness.ToolEnd{
		CallID:        callID,
		Tool:          p.Name,
		OK:            callOK,
		ResultExcerpt: resultOut,
		Error:         res.Error,
		DurationMS:    durMS,
		Summary:       resultOut,
	})

	var images []map[string]any
	if callOK {
		images = mcpInlineScreenshotBlocks(p.Name, mcpText, bind.artifactsDir)
	}

	writeMCPJSON(w, http.StatusOK, mcpRPCResponse{
		JSONRPC: "2.0",
		ID:      req.ID,
		Result:  mcpCallResultWithContent(mcpText, !callOK, images),
	})
}

func mcpCallResult(text string, isError bool) map[string]any {
	return mcpCallResultWithContent(text, isError, nil)
}

func mcpCallResultWithContent(text string, isError bool, extra []map[string]any) map[string]any {
	content := make([]map[string]any, 0, 1+len(extra))
	content = append(content, map[string]any{"type": "text", "text": text})
	content = append(content, extra...)
	return map[string]any{
		"content": content,
		"isError": isError,
	}
}

// mcpInlineScreenshotBlocks returns an MCP image content block for a rendered
// PNG screenshot produced by html_preview or preview_snapshot so multimodal
// harnesses can inspect the screenshot directly from the tool response without
// needing a follow-up filesystem read. Only regular .png files strictly inside
// the thread's own artifactsDir (after symlink resolution) and bounded by
// mcpMaxInlineImageBytes are attached.
func mcpInlineScreenshotBlocks(toolName, output, artifactsDir string) []map[string]any {
	if toolName != htmlPreviewToolName && toolName != previewSnapshotToolName {
		return nil
	}
	artRoot := strings.TrimSpace(artifactsDir)
	if artRoot == "" {
		return nil
	}
	var payload struct {
		ScreenshotPath      string `json:"screenshotPath"`
		ScreenshotPathSnake string `json:"screenshot_path"`
	}
	if err := json.Unmarshal([]byte(output), &payload); err != nil {
		return nil
	}
	shotPath := strings.TrimSpace(payload.ScreenshotPath)
	if shotPath == "" {
		shotPath = strings.TrimSpace(payload.ScreenshotPathSnake)
	}
	if shotPath == "" || !strings.HasSuffix(strings.ToLower(shotPath), ".png") {
		return nil
	}
	resolvedArt, err := filepath.EvalSymlinks(artRoot)
	if err != nil {
		return nil
	}
	resolvedShot, err := filepath.EvalSymlinks(shotPath)
	if err != nil {
		return nil
	}
	if !strings.HasPrefix(resolvedShot, resolvedArt+string(os.PathSeparator)) {
		return nil
	}
	info, err := os.Stat(resolvedShot)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > mcpMaxInlineImageBytes {
		return nil
	}
	data, err := os.ReadFile(resolvedShot)
	if err != nil || len(data) == 0 || len(data) > mcpMaxInlineImageBytes {
		return nil
	}
	return []map[string]any{{
		"type":     "image",
		"data":     base64.StdEncoding.EncodeToString(data),
		"mimeType": "image/png",
	}}
}

func writeMCPJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
