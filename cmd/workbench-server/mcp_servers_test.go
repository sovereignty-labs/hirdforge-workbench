package main

// --- Task 9.9 acceptance: MCP servers (operator-configured tool plumbing) ---
//
// The contract's acceptance lines: CRUD over the /api/v1/mcp-servers surface
// (http + stdio transports, the matching field validated per transport); the
// /tools probe runs discovery now and is loud (502) on an unreachable server;
// and the event log never carries a url/command (the audit log is not the
// settings mirror).

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// mcpHTTPStub is a stub MCP server over HTTP (JSON-RPC on one URL): it
// answers initialize, swallows notifications/initialized, and serves
// tools/list with the named tools.
func mcpHTTPStub(t *testing.T, tools ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			ID     interface{} `json:"id"`
			Method string      `json:"method"`
		}
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"protocolVersion": "2025-03-26",
					"capabilities":    map[string]any{},
					"serverInfo":      map[string]any{"name": "fixture", "version": "0.1"},
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusOK)
		case "tools/list":
			list := []map[string]any{}
			for _, tn := range tools {
				list = append(list, map[string]any{
					"name": tn, "description": "desc-" + tn, "inputSchema": map[string]any{"type": "object"},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"tools": list},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// stdioMCPFixture writes a minimal MCP stdio server (newline JSON-RPC) to a
// temp file and returns the command line that launches it.
func stdioMCPFixture(t *testing.T, tools ...string) string {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "mcp_fixture.py")
	parts := make([]string, 0, len(tools))
	for _, n := range tools {
		parts = append(parts, fmt.Sprintf("%q", n))
	}
	listLit := "[" + strings.Join(parts, ", ") + "]"
	src := `import sys, json
def read_line():
    line = sys.stdin.readline()
    if not line:
        return None
    return line.strip()
def send(obj):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.stdout.flush()
req = json.loads(read_line())
send({"jsonrpc":"2.0","id":req["id"],"result":{"protocolVersion":"2025-03-26","capabilities":{},"serverInfo":{"name":"fixture","version":"0.1"}}})
read_line()
req = json.loads(read_line())
tools = ` + listLit + `
send({"jsonrpc":"2.0","id":req["id"],"result":{"tools":[{"name":n,"description":"desc-"+n,"inputSchema":{"type":"object"}} for n in tools]}})
`
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatalf("write stdio fixture: %v", err)
	}
	return "python3 " + script
}

// TestMcpServerCRUD pins the create/list/get/update/archive surface: the
// transport/url/command pairing is stored, archived rows leave the list but
// stay readable, and an archived row rejects further mutation.
func TestMcpServerCRUD(t *testing.T) {
	h := newTestServerWith(t, nil)

	// Create (http).
	code, srv := h.reqJSON(http.MethodPost, "/api/v1/mcp-servers", map[string]any{
		"name": "forge", "transport": "http", "url": "http://forge.example/mcp",
	})
	if code != http.StatusCreated {
		t.Fatalf("create: status = %d, body = %v", code, srv)
	}
	id := str(srv, "id")
	if str(srv, "url") != "http://forge.example/mcp" || str(srv, "transport") != "http" {
		t.Fatalf("created row = %v, want the http url + transport", srv)
	}

	// Create (stdio).
	code, srv2 := h.reqJSON(http.MethodPost, "/api/v1/mcp-servers", map[string]any{
		"name": "local", "transport": "stdio", "command": "npx -y some-mcp",
	})
	if code != http.StatusCreated {
		t.Fatalf("create stdio: status = %d, body = %v", code, srv2)
	}
	if str(srv2, "command") != "npx -y some-mcp" {
		t.Fatalf("stdio row = %v, want the command stored", srv2)
	}

	// List shows both, stored order.
	code, list := h.reqJSONArray(http.MethodGet, "/api/v1/mcp-servers")
	if code != http.StatusOK || len(list) != 2 {
		t.Fatalf("list: status = %d, list = %v", code, list)
	}
	if str(list[0], "name") != "forge" || str(list[1], "name") != "local" {
		t.Fatalf("list order = %v, want forge then local", list)
	}

	// Get by id.
	code, got := h.reqJSON(http.MethodGet, "/api/v1/mcp-servers/"+id, nil)
	if code != http.StatusOK || str(got, "name") != "forge" {
		t.Fatalf("get: status = %d, body = %v", code, got)
	}

	// Update (allow_unmanaged + rename).
	code, up := h.reqJSON(http.MethodPatch, "/api/v1/mcp-servers/"+id, map[string]any{
		"name": "forge-renamed", "allow_unmanaged": true,
	})
	if code != http.StatusOK || str(up, "name") != "forge-renamed" {
		t.Fatalf("update: status = %d, body = %v", code, up)
	}
	if b, _ := up["allow_unmanaged"].(bool); !b {
		t.Fatalf("update allow_unmanaged = %v, want true", up["allow_unmanaged"])
	}

	// Archive: leaves the list, stays readable, rejects further mutation.
	code, _ = h.reqJSON(http.MethodDelete, "/api/v1/mcp-servers/"+id, nil)
	if code != http.StatusOK {
		t.Fatalf("archive: status = %d", code)
	}
	_, list = h.reqJSONArray(http.MethodGet, "/api/v1/mcp-servers")
	if len(list) != 1 || str(list[0], "name") != "local" {
		t.Fatalf("list after archive = %v, want only local", list)
	}
	code, got = h.reqJSON(http.MethodGet, "/api/v1/mcp-servers/"+id, nil)
	if code != http.StatusOK {
		t.Fatalf("get archived: status = %d", code)
	}
	code, _ = h.reqJSON(http.MethodPatch, "/api/v1/mcp-servers/"+id, map[string]any{"name": "nope"})
	if code != http.StatusConflict {
		t.Fatalf("update archived: status = %d, want 409", code)
	}
	code, _ = h.reqJSON(http.MethodDelete, "/api/v1/mcp-servers/"+id, nil)
	if code != http.StatusConflict {
		t.Fatalf("re-archive: status = %d, want 409", code)
	}
}

// TestMcpServerCreateValidation pins the 400s: a missing name, an unknown
// transport, a transport missing its field, and a non-http(s) url all refuse
// with no row created.
func TestMcpServerCreateValidation(t *testing.T) {
	h := newTestServerWith(t, nil)
	cases := []map[string]any{
		{"transport": "http", "url": "http://x/mcp"},                        // no name
		{"name": "a", "transport": "carrier-pigeon", "url": "http://x/mcp"}, // bad transport
		{"name": "a", "transport": "http"},                                  // http, no url
		{"name": "a", "transport": "stdio"},                                 // stdio, no command
		{"name": "a", "transport": "http", "url": "ftp://x/mcp"},            // bad scheme
		{"name": "a", "transport": "http", "url": "http://"},                // no host
	}
	for i, body := range cases {
		code, resp := h.reqJSON(http.MethodPost, "/api/v1/mcp-servers", body)
		if code != http.StatusBadRequest {
			t.Fatalf("case %d: status = %d, want 400 (body %v)", i, code, resp)
		}
	}
	_, list := h.reqJSONArray(http.MethodGet, "/api/v1/mcp-servers")
	if len(list) != 0 {
		t.Fatalf("list after invalid creates = %v, want empty", list)
	}
}

// TestMcpServerProbeHTTP pins the settings "test" action over http: discovery
// runs now and returns the tool list.
func TestMcpServerProbeHTTP(t *testing.T) {
	stub := mcpHTTPStub(t, "search", "fetch")
	h := newTestServerWith(t, nil)
	code, srv := h.reqJSON(http.MethodPost, "/api/v1/mcp-servers", map[string]any{
		"name": "stub", "transport": "http", "url": stub.URL,
	})
	if code != http.StatusCreated {
		t.Fatalf("create: status = %d, body = %v", code, srv)
	}
	id := str(srv, "id")

	code, body := h.reqJSON(http.MethodGet, "/api/v1/mcp-servers/"+id+"/tools", nil)
	if code != http.StatusOK {
		t.Fatalf("probe: status = %d, body = %v", code, body)
	}
	tools, _ := body["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf("probe tools = %v, want 2", body["tools"])
	}
	first, _ := tools[0].(map[string]any)
	if str(first, "name") != "search" {
		t.Fatalf("first tool = %v, want search", first)
	}
}

// TestMcpServerProbeStdio pins the probe over the stdio transport: the
// subprocess is launched, discovered, and the tool list returned.
func TestMcpServerProbeStdio(t *testing.T) {
	cmd := stdioMCPFixture(t, "echo", "ls")
	h := newTestServerWith(t, nil)
	code, srv := h.reqJSON(http.MethodPost, "/api/v1/mcp-servers", map[string]any{
		"name": "stdio", "transport": "stdio", "command": cmd,
	})
	if code != http.StatusCreated {
		t.Fatalf("create: status = %d, body = %v", code, srv)
	}
	id := str(srv, "id")

	code, body := h.reqJSON(http.MethodGet, "/api/v1/mcp-servers/"+id+"/tools", nil)
	if code != http.StatusOK {
		t.Fatalf("probe: status = %d, body = %v", code, body)
	}
	tools, _ := body["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf("probe tools = %v, want 2", body["tools"])
	}
	first, _ := tools[0].(map[string]any)
	if str(first, "name") != "echo" {
		t.Fatalf("first tool = %v, want echo", first)
	}
}

// TestMcpServerProbeUnreachable pins the loud failure: a dead url is a 502
// naming the fault, never a 200 with an empty list.
func TestMcpServerProbeUnreachable(t *testing.T) {
	dead := mcpHTTPStub(t, "never")
	deadURL := dead.URL
	dead.Close()

	h := newTestServerWith(t, nil)
	code, srv := h.reqJSON(http.MethodPost, "/api/v1/mcp-servers", map[string]any{
		"name": "dead", "transport": "http", "url": deadURL,
	})
	if code != http.StatusCreated {
		t.Fatalf("create: status = %d, body = %v", code, srv)
	}
	id := str(srv, "id")

	code, body := h.reqJSON(http.MethodGet, "/api/v1/mcp-servers/"+id+"/tools", nil)
	if code != http.StatusBadGateway {
		t.Fatalf("probe dead: status = %d, want 502 (body %v)", code, body)
	}
	if str(body, "error") == "" {
		t.Fatalf("probe dead: no error named in %v", body)
	}
}

// TestMcpServerEventsNoSecrets pins the boundary: the event log carries
// id/name/transport only — never the url (which may embed a credential) or
// the command line.
func TestMcpServerEventsNoSecrets(t *testing.T) {
	h := newTestServerWith(t, nil)
	secretURL := "http://user:sekrit-token-xyz@forge.example/mcp"
	code, srv := h.reqJSON(http.MethodPost, "/api/v1/mcp-servers", map[string]any{
		"name": "secret", "transport": "http", "url": secretURL,
	})
	if code != http.StatusCreated {
		t.Fatalf("create: status = %d", code)
	}
	id := str(srv, "id")
	h.reqJSON(http.MethodDelete, "/api/v1/mcp-servers/"+id, nil)

	for _, e := range h.srv.store.ListEvents() {
		if !strings.HasPrefix(e.Kind, "mcp_server.") {
			continue
		}
		payload := string(e.Payload)
		if strings.Contains(payload, "sekrit-token-xyz") || strings.Contains(payload, "forge.example") {
			t.Fatalf("event %s leaks the url: %s", e.Kind, payload)
		}
	}
}
