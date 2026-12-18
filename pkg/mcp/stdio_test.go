package mcp

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testStdioMCPServer is the acceptance fixture: a minimal MCP server that
// speaks newline-delimited JSON-RPC on stdin/stdout. Modes:
//
//	(default)  initialize / tools/list (echo, add) / tools/call
//	noisy      prints a non-JSON banner to stdout at start, then behaves
//	           (skip-path probe: a server that logs to stdout)
//	hang       accepts the connection, answers nothing (timeout probe)
//	stderr     writes to stderr and exits 1 (dead-process probe)
const testStdioMCPServer = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "hang" {
		time.Sleep(time.Hour) // a real hang (select{} would deadlock-exit)
	}
	if len(os.Args) > 1 && os.Args[1] == "stderr" {
		fmt.Fprintln(os.Stderr, "boom: the server exploded")
		os.Exit(1)
	}
	if len(os.Args) > 1 && os.Args[1] == "noisy" {
		fmt.Fprintln(os.Stdout, "log: test-stdio-mcp started (not JSON-RPC)")
	}
	mode := ""
	if len(os.Args) > 1 {
		mode = os.Args[1]
	}
	if mode == "orphan" {
		// A launcher: the real server is a child that inherits the pipes
		// and outlives a kill of this process alone.
		child := exec.Command("sleep", "300")
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		if err := child.Start(); err == nil {
			_ = os.WriteFile(os.Getenv("WB_PID_FILE"), []byte(fmt.Sprint(child.Process.Pid)), 0o644)
		}
		time.Sleep(time.Hour)
	}
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req struct {
			ID     interface{}     ` + "`" + `json:"id"` + "`" + `
			Method string          ` + "`" + `json:"method"` + "`" + `
			Params json.RawMessage ` + "`" + `json:"params"` + "`" + `
		}
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		if req.ID == nil {
			continue // notification
		}
		if mode == "collide" {
			// A server-initiated request whose id equals the client's.
			out, _ := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": req.ID, "method": "ping"})
			fmt.Fprintln(os.Stdout, string(out))
		}
		if mode == "hugeline" && req.Method == "tools/call" {
			fmt.Fprintln(os.Stdout, strings.Repeat("x", 5*1024*1024))
			continue
		}
		switch req.Method {
		case "initialize":
			write(os.Stdout, req.ID, map[string]interface{}{
				"protocolVersion": "2025-03-26",
				"serverInfo":      map[string]interface{}{"name": "test-stdio-mcp", "version": "0.1.0"},
			})
		case "tools/list":
			write(os.Stdout, req.ID, map[string]interface{}{
				"tools": []map[string]interface{}{
					{"name": "echo", "description": "echoes the input", "inputSchema": map[string]interface{}{"type": "object"}},
					{"name": "add", "description": "adds two numbers", "inputSchema": map[string]interface{}{"type": "object"}},
				},
			})
		case "tools/call":
			var p struct {
				Name      string                 ` + "`" + `json:"name"` + "`" + `
				Arguments map[string]interface{} ` + "`" + `json:"arguments"` + "`" + `
			}
			_ = json.Unmarshal(req.Params, &p)
			switch p.Name {
			case "echo":
				write(os.Stdout, req.ID, map[string]interface{}{
					"content": []map[string]interface{}{{"type": "text", "text": fmt.Sprint(p.Arguments["text"])}},
				})
			case "add":
				a, _ := p.Arguments["a"].(float64)
				b, _ := p.Arguments["b"].(float64)
				write(os.Stdout, req.ID, map[string]interface{}{
					"content": []map[string]interface{}{{"type": "text", "text": fmt.Sprint(a + b)}},
				})
			default:
				write(os.Stdout, req.ID, map[string]interface{}{
					"content": []map[string]interface{}{{"type": "text", "text": "unknown tool"}},
					"isError": true,
				})
			}
		default:
			write(os.Stdout, req.ID, map[string]interface{}{"ok": true})
		}
	}
}

func write(w *os.File, id interface{}, result interface{}) {
	out, _ := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": id, "result": result})
	fmt.Fprintln(w, string(out))
}
`

// goToolchain resolves the go binary: PATH first, then the versioned
// toolchains in ~/go/bin (this host's layout: go1.26.0). Skips loudly when
// none is found — the stdio acceptance line needs a real subprocess.
func goToolchain(t *testing.T) string {
	t.Helper()
	if p, err := exec.LookPath("go"); err == nil {
		return p
	}
	if home, err := os.UserHomeDir(); err == nil {
		bin := filepath.Join(home, "go", "bin")
		if entries, err := os.ReadDir(bin); err == nil {
			for _, e := range entries {
				if e.IsDir() || !strings.HasPrefix(e.Name(), "go") {
					continue
				}
				if p, err := exec.LookPath(filepath.Join(bin, e.Name())); err == nil {
					return p
				}
			}
		}
	}
	t.Skip("go toolchain not available (no go on PATH, none in ~/go/bin)")
	return ""
}

// buildStdioMCPServer compiles the fixture into t.TempDir() (the contract's
// "Go source built into t.TempDir() at test time").
func buildStdioMCPServer(t *testing.T) string {
	t.Helper()
	goBin := goToolchain(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module stdiomcp\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(testStdioMCPServer), 0o644); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "stdio-mcp-test")
	cmd := exec.Command(goBin, "build", "-o", exe, ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build stdio mcp server: %v\n%s", err, out)
	}
	return exe
}

// TestStdioClientRoundTrip pins the stdio transport: launch, initialize,
// list tools, call a tool, close. The fixture is a real subprocess speaking
// newline JSON-RPC.
func TestStdioClientRoundTrip(t *testing.T) {
	exe := buildStdioMCPServer(t)
	c, err := NewStdioClient(exe, t.TempDir())
	if err != nil {
		t.Fatalf("NewStdioClient: %v", err)
	}
	defer c.Close()

	if err := c.Initialize(); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	tools, err := c.ListTools()
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(tools) != 2 || tools[0].Name != "echo" || tools[1].Name != "add" {
		t.Fatalf("tools = %+v, want [echo add]", tools)
	}
	out, err := c.CallTool("echo", map[string]interface{}{"text": "hello stdio"})
	if err != nil {
		t.Fatalf("CallTool echo: %v", err)
	}
	if out != "hello stdio" {
		t.Errorf("echo = %q, want %q", out, "hello stdio")
	}
	out, err = c.CallTool("add", map[string]interface{}{"a": 2, "b": 40})
	if err != nil {
		t.Fatalf("CallTool add: %v", err)
	}
	if out != "42" {
		t.Errorf("add = %q, want 42", out)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Close is idempotent.
	if err := c.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// TestStdioClientToolError pins the isError path: a tool that reports an
// error surfaces it as a Go error with the server's text.
func TestStdioClientToolError(t *testing.T) {
	exe := buildStdioMCPServer(t)
	c, err := NewStdioClient(exe, t.TempDir())
	if err != nil {
		t.Fatalf("NewStdioClient: %v", err)
	}
	defer c.Close()
	if err := c.Initialize(); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if _, err := c.CallTool("nope", nil); err == nil {
		t.Fatal("unknown tool must error")
	} else if !strings.Contains(err.Error(), "unknown tool") {
		t.Errorf("error = %v, want the server's text", err)
	}
}

// TestStdioClientDeadProcess pins the loud failure: a server that dies
// before the handshake answers fails Initialize with the captured stderr
// tail.
func TestStdioClientDeadProcess(t *testing.T) {
	exe := buildStdioMCPServer(t)
	c, err := NewStdioClient(exe+" stderr", t.TempDir())
	if err != nil {
		t.Fatalf("NewStdioClient: %v", err)
	}
	defer c.Close()
	if err := c.Initialize(); err == nil {
		t.Fatal("Initialize against a dead process must fail")
	} else if !strings.Contains(err.Error(), "boom: the server exploded") {
		t.Errorf("error = %v, want the stderr tail", err)
	}
}

// TestStdioClientTimeout pins the timeout: a server that answers nothing
// fails the handshake on its bound (shortened for the test), loud.
func TestStdioClientTimeout(t *testing.T) {
	exe := buildStdioMCPServer(t)
	c, err := NewStdioClient(exe+" hang", t.TempDir())
	if err != nil {
		t.Fatalf("NewStdioClient: %v", err)
	}
	defer c.Close()
	c.initTO = 500 * time.Millisecond
	start := time.Now()
	if err := c.Initialize(); err == nil {
		t.Fatal("Initialize against a hung process must time out")
	} else if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("error = %v, want a timeout", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("timeout took %s, want ~500ms", time.Since(start))
	}
}

// TestStdioClientRejectsEmptyCommand pins the no-shell contract: an empty
// command is refused at construction, not at launch.
func TestStdioClientRejectsEmptyCommand(t *testing.T) {
	if _, err := NewStdioClient("   ", t.TempDir()); err == nil {
		t.Fatal("an empty command must be refused")
	}
}

// TestStdioClientSkipsNonResponseLines pins the contract's line: stdout
// lines that are not JSON-RPC responses (a server that logs to stdout) are
// skipped, not fatal — the handshake and the calls still answer.
func TestStdioClientSkipsNonResponseLines(t *testing.T) {
	exe := buildStdioMCPServer(t)
	c, err := NewStdioClient(exe+" noisy", t.TempDir())
	if err != nil {
		t.Fatalf("NewStdioClient: %v", err)
	}
	defer c.Close()
	if err := c.Initialize(); err != nil {
		t.Fatalf("Initialize past the banner: %v", err)
	}
	out, err := c.CallTool("echo", map[string]interface{}{"text": "past the noise"})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if out != "past the noise" {
		t.Errorf("echo = %q, want the banner skipped, not fatal", out)
	}
}

// A request the server sends with an id equal to one of ours is not the
// answer to our call.
func TestStdioClientIgnoresServerRequestsWithAClashingID(t *testing.T) {
	exe := buildStdioMCPServer(t)
	c, err := NewStdioClient(exe+" collide", t.TempDir())
	if err != nil {
		t.Fatalf("NewStdioClient: %v", err)
	}
	defer c.Close()
	if err := c.Initialize(); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	out, err := c.CallTool("echo", map[string]interface{}{"text": "the real answer"})
	if err != nil || out != "the real answer" {
		t.Fatalf("CallTool = %q, %v; want the real response, not the server's own request", out, err)
	}
}

// A line over the limit ends the read loop. The call fails at once with
// that reason — not with a 30-second "timed out".
func TestStdioClientFailsFastOnAnOversizeLine(t *testing.T) {
	exe := buildStdioMCPServer(t)
	c, err := NewStdioClient(exe+" hugeline", t.TempDir())
	if err != nil {
		t.Fatalf("NewStdioClient: %v", err)
	}
	defer c.Close()
	if err := c.Initialize(); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	start := time.Now()
	_, err = c.CallTool("echo", map[string]interface{}{"text": "x"})
	if err == nil || !strings.Contains(err.Error(), "can no longer be read") {
		t.Fatalf("CallTool error = %v, want the oversize-line reason", err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("the call took %s to fail; it should not wait out its timeout", took)
	}
	// Later calls fail the same way, at once.
	start = time.Now()
	if _, err := c.CallTool("echo", map[string]interface{}{"text": "y"}); err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("a later call: err = %v after %s, want an immediate failure", err, time.Since(start))
	}
}
