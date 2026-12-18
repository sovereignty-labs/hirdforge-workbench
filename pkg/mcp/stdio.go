// Package mcp — the stdio transport (Phase 9, Task 9.9): an MCP server
// launched as a subprocess, spoken to over newline-delimited JSON-RPC 2.0 on
// its stdin/stdout (the MCP stdio transport). The command is
// whitespace-split (no shell, no interpretation); the child inherits the
// server process's environment and runs with cwd set to the session's
// worktree.
//
// The wire contract: one JSON object per line to stdin; responses matched by
// id on stdout. stdout lines that are not valid JSON-RPC responses (a server
// that logs to stdout, or a server-initiated notification) are skipped — a
// call that never answers fails on its timeout, loud. stderr is captured
// into a bounded tail for error reporting.
package mcp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// initTimeout bounds the initialize handshake; callTimeout bounds each tool
// call (mirrors the HTTP client's 30 s).
const (
	initTimeout = 10 * time.Second
	callTimeout = 30 * time.Second
)

// StdioClient speaks MCP JSON-RPC 2.0 to a subprocess over stdin/stdout.
// One client per server per turn: NewStdioClient launches the process,
// Initialize/ListTools/CallTool talk to it, Close kills it.
type StdioClient struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	requestID int64

	// initTO/callTO bound the handshake and each tool call (the contract's
	// 10 s / 30 s; tests shorten them).
	initTO time.Duration
	callTO time.Duration

	mu      sync.Mutex
	pending map[int64]chan *jsonRPCResponse
	closed  bool
	exitErr error
	// readErr is set, and readFailed closed, when stdout can no longer be
	// parsed (a line over the scanner's limit). Calls fail at once with it
	// instead of each waiting out its timeout.
	readErr    error
	readFailed chan struct{}

	done      chan struct{} // closed after stdout+stderr drain and cmd.Wait() completes
	stderrBuf *boundedBuf
}

// NewStdioClient launches command (whitespace-split via strings.Fields — no
// shell, no interpretation) with cwd dir and the inherited environment.
func NewStdioClient(command, dir string) (*StdioClient, error) {
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return nil, errors.New("stdio mcp: empty command")
	}
	c := &StdioClient{
		pending:    map[int64]chan *jsonRPCResponse{},
		done:       make(chan struct{}),
		readFailed: make(chan struct{}),
		stderrBuf:  newBoundedBuf(4096),
		initTO:     initTimeout,
		callTO:     callTimeout,
	}
	c.cmd = exec.Command(fields[0], fields[1:]...)
	c.cmd.Dir = dir
	ownProcessGroup(c.cmd)
	// Env nil = inherit the server process's environment.
	stdin, err := c.cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stdio mcp stdin: %w", err)
	}
	c.stdin = stdin
	stdout, err := c.cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("stdio mcp stdout: %w", err)
	}
	stderr, err := c.cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("stdio mcp stderr: %w", err)
	}
	if err := c.cmd.Start(); err != nil {
		return nil, fmt.Errorf("stdio mcp launch %q: %w", fields[0], err)
	}
	// Drain both stdout and stderr completely BEFORE calling cmd.Wait() (per
	// os/exec Pipe contract), and only close c.done after Wait() records
	// exitErr. That guarantees any <-c.done observer sees both the complete
	// stderr tail and the real exit error with no race.
	var ioWG sync.WaitGroup
	ioWG.Add(2)
	go func() {
		defer ioWG.Done()
		c.readLoop(stdout)
	}()
	go func() {
		defer ioWG.Done()
		_, _ = io.Copy(c.stderrBuf, stderr)
	}()
	go func() {
		ioWG.Wait()
		err := c.cmd.Wait()
		c.mu.Lock()
		c.exitErr = err
		c.mu.Unlock()
		close(c.done)
	}()
	return c, nil
}

// readLoop dispatches stdout lines to the pending request they answer.
// Lines that are not a JSON-RPC response for a known id are skipped (the
// contract's line: a misbehaving server that logs to stdout does not wedge
// the turn — the unanswered call fails on its timeout, loud).
func (c *StdioClient) readLoop(stdout io.Reader) {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), stdioMaxLine)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var msg struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      interface{}     `json:"id"`
			Method  string          `json:"method,omitempty"`
			Result  json.RawMessage `json:"result,omitempty"`
			Error   *jsonRPCError   `json:"error,omitempty"`
		}
		if err := json.Unmarshal(line, &msg); err != nil || msg.ID == nil {
			continue
		}
		// A message with a method is a request from the server (sampling,
		// roots, ping), not a response — even when its id happens to equal
		// one of ours. Taking it as the answer would hand the caller an
		// empty result as a success.
		if msg.Method != "" {
			continue
		}
		id, ok := rpcIDToInt64(msg.ID)
		if !ok {
			continue
		}
		c.mu.Lock()
		ch, known := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if known {
			ch <- &jsonRPCResponse{JSONRPC: msg.JSONRPC, ID: msg.ID, Result: msg.Result, Error: msg.Error}
		}
	}
	if err := scanner.Err(); err != nil {
		// A line longer than the buffer ends the scan for good. Say so to
		// every caller now, and keep draining so the server does not block
		// on a full pipe while it is being shut down.
		c.mu.Lock()
		c.readErr = fmt.Errorf("stdio mcp: the server's output can no longer be read (%w; a single line is limited to %d MB)", err, stdioMaxLine/(1024*1024))
		c.mu.Unlock()
		close(c.readFailed)
		_, _ = io.Copy(io.Discard, stdout)
	}
}

// stdioMaxLine is the longest stdout line (one JSON-RPC message) accepted.
const stdioMaxLine = 4 * 1024 * 1024

func (c *StdioClient) readError() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.readErr
}

func (c *StdioClient) nextID() int64 { return atomic.AddInt64(&c.requestID, 1) }

// send writes one request (or notification, when req.ID is nil) and waits
// for its response, bounded by timeout. A dead process fails the call with
// the captured stderr tail.
func (c *StdioClient) send(req jsonRPCRequest, timeout time.Duration) (*jsonRPCResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	body = append(body, '\n')

	if req.ID == nil {
		// Notification: fire and forget (a failed write means the process
		// is gone — loud).
		if _, err := c.stdin.Write(body); err != nil {
			return nil, fmt.Errorf("stdio mcp write: %w", err)
		}
		return nil, nil
	}

	id, ok := rpcIDToInt64(req.ID)
	if !ok {
		return nil, errors.New("stdio mcp: request id must be numeric")
	}
	ch := make(chan *jsonRPCResponse, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errors.New("stdio mcp: client closed")
	}
	c.pending[id] = ch
	c.mu.Unlock()
	defer c.dropPending(id)

	if _, err := c.stdin.Write(body); err != nil {
		// If the child already exited (e.g. crashed immediately on startup),
		// prefer deadError() so the caller gets the exit status and stderr tail
		// rather than a bare broken pipe.
		select {
		case <-c.done:
			return nil, c.deadError()
		case <-time.After(250 * time.Millisecond):
			return nil, fmt.Errorf("stdio mcp write: %w", err)
		}
	}

	// Non-blocking first: a response already delivered must not be lost to
	// a race with the done channel.
	select {
	case resp := <-ch:
		return c.checkRPC(resp, req.Method)
	default:
	}
	select {
	case resp := <-ch:
		return c.checkRPC(resp, req.Method)
	case <-time.After(timeout):
		return nil, fmt.Errorf("stdio mcp: %s timed out after %s", req.Method, timeout)
	case <-c.readFailed:
		return nil, c.readError()
	case <-c.done:
		return nil, c.deadError()
	}
}

func (c *StdioClient) checkRPC(resp *jsonRPCResponse, method string) (*jsonRPCResponse, error) {
	if resp.Error != nil {
		return nil, fmt.Errorf("RPC error %d: %s", resp.Error.Code, resp.Error.Message)
	}
	return resp, nil
}

func (c *StdioClient) dropPending(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *StdioClient) deadError() error {
	c.mu.Lock()
	err := c.exitErr
	c.mu.Unlock()
	tail := c.stderrBuf.String()
	if tail != "" {
		return fmt.Errorf("stdio mcp: process exited (%v); stderr: %s", err, tail)
	}
	return fmt.Errorf("stdio mcp: process exited (%v)", err)
}

// Initialize performs the MCP handshake (initialize + notifications/
// initialized), bounded by initTimeout.
func (c *StdioClient) Initialize() error {
	resp, err := c.send(jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      c.nextID(),
		Method:  "initialize",
		Params: map[string]interface{}{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]interface{}{},
			"clientInfo": map[string]interface{}{
				"name":    "workbench",
				"version": "0.1.0",
			},
		},
	}, c.initTO)
	if err != nil {
		return fmt.Errorf("stdio mcp initialize: %w", err)
	}
	_ = resp
	_, _ = c.send(jsonRPCRequest{JSONRPC: "2.0", Method: "notifications/initialized"}, 0)
	return nil
}

// ListTools returns the server's tool definitions.
func (c *StdioClient) ListTools() ([]MCPToolDef, error) {
	resp, err := c.send(jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      c.nextID(),
		Method:  "tools/list",
		Params:  map[string]interface{}{},
	}, c.callTO)
	if err != nil {
		return nil, fmt.Errorf("list tools: %w", err)
	}
	var result struct {
		Tools []MCPToolDef `json:"tools"`
	}
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		return nil, fmt.Errorf("parse tools: %w", err)
	}
	return result.Tools, nil
}

// CallTool invokes one tool by name, bounded by callTimeout.
func (c *StdioClient) CallTool(name string, arguments map[string]interface{}) (string, error) {
	resp, err := c.send(jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      c.nextID(),
		Method:  "tools/call",
		Params: map[string]interface{}{
			"name":      name,
			"arguments": arguments,
		},
	}, c.callTO)
	if err != nil {
		return "", fmt.Errorf("call tool %s: %w", name, err)
	}
	var result MCPToolResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		return "", fmt.Errorf("parse tool result: %w", err)
	}
	if result.IsError {
		var errText bytes.Buffer
		for _, ct := range result.Content {
			if ct.Type == "text" {
				errText.WriteString(ct.Text)
				errText.WriteString("\n")
			}
		}
		return "", fmt.Errorf("%s", stringsTrim(errText.String()))
	}
	var output bytes.Buffer
	for _, ct := range result.Content {
		if ct.Type == "text" {
			output.WriteString(ct.Text)
			output.WriteString("\n")
		}
	}
	return stringsTrim(output.String()), nil
}

// Close shuts the client down: stdin is closed (the server sees EOF and
// exits), the process is given a grace period, then killed. Idempotent.
func (c *StdioClient) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.mu.Unlock()

	_ = c.stdin.Close()
	select {
	case <-c.done:
	case <-time.After(2 * time.Second):
		// The whole group: a launcher (npx, uvx) runs the real server as a
		// child, and that child holds the pipes this is waiting on.
		killProcessGroup(c.cmd)
		select {
		case <-c.done:
		case <-time.After(3 * time.Second):
			// Something outside the group still holds a pipe. Do not hang
			// the turn's teardown on it.
			return errors.New("stdio mcp: the server's pipes did not close after it was killed")
		}
	}
	return nil
}

// rpcIDToInt64 narrows a JSON-RPC id (number or numeric string) to int64.
func rpcIDToInt64(v interface{}) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case int64:
		return n, true
	case string:
		var i int64
		if _, err := fmt.Sscanf(n, "%d", &i); err == nil {
			return i, true
		}
	}
	return 0, false
}

// boundedBuf is a capped ring that keeps the tail (the stderr capture: the
// last 4 KB is what an error report needs).
type boundedBuf struct {
	mu    sync.Mutex
	data  []byte
	limit int
}

func newBoundedBuf(limit int) *boundedBuf { return &boundedBuf{limit: limit} }

func (b *boundedBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = append(b.data, p...)
	if len(b.data) > b.limit {
		b.data = b.data[len(b.data)-b.limit:]
	}
	return len(p), nil
}

func (b *boundedBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(string(b.data))
}
