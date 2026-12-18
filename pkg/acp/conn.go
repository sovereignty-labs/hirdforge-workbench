// Package acp is a minimal Agent Client Protocol client (v1): JSON-RPC 2.0
// over a harness subprocess's stdio, newline-delimited
// (https://agentclientprotocol.com/protocol/transports). Workbench is the
// client; the harness is the agent. Stdlib only.
package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// ProtocolVersion is the ACP major version this client speaks.
const ProtocolVersion = 1

// RPCError is a JSON-RPC error object.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("acp error %d: %s", e.Code, e.Message) }

// Standard JSON-RPC codes used by the client's replies.
const (
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternal       = -32603
)

// RequestHandler answers an agent→client request (fs/*, terminal/*,
// session/request_permission). It runs on its own goroutine, so it may
// block (a permission request waits for the operator). Return a result or
// an *RPCError.
type RequestHandler func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError)

// NotificationHandler receives agent→client notifications (session/update).
// It runs on the read loop: keep it fast and non-blocking, and in order.
type NotificationHandler func(method string, params json.RawMessage)

type message struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id,omitempty"`
	Method  string           `json:"method,omitempty"`
	Params  json.RawMessage  `json:"params,omitempty"`
	Result  json.RawMessage  `json:"result,omitempty"`
	Error   *RPCError        `json:"error,omitempty"`
}

type response struct {
	result json.RawMessage
	err    *RPCError
}

// Conn is one client connection to one agent process.
type Conn struct {
	r        io.Reader
	w        io.Writer
	onReq    RequestHandler
	onNotify NotificationHandler

	wmu sync.Mutex // one writer at a time; each message is one line

	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan response
	closed  error

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	// Trace, if set, sees every line in each direction ("out" / "in").
	Trace func(dir string, line []byte)
}

// NewConn wraps an agent's stdout (r) and stdin (w).
func NewConn(r io.Reader, w io.Writer, onReq RequestHandler, onNotify NotificationHandler) *Conn {
	ctx, cancel := context.WithCancel(context.Background())
	return &Conn{r: r, w: w, onReq: onReq, onNotify: onNotify, pending: map[int64]chan response{}, ctx: ctx, cancel: cancel}
}

// ErrClosed is returned by calls made after the agent's stdout ended.
var ErrClosed = errors.New("acp: connection closed")

// maxScannerTokenSize bounds a single JSON-RPC line read from an ACP agent.
// 16 MiB comfortably accommodates large tool payloads while cutting worst-case
// per-harness RSS by 4x compared to the previous 64 MiB limit.
const maxScannerTokenSize = 16 * 1024 * 1024

// Run reads until the agent's stdout ends or ctx is done. It returns nil on
// a clean EOF. Pending calls fail with ErrClosed. Request handlers still
// running are cancelled and waited for.
func (c *Conn) Run(ctx context.Context) error {
	sc := bufio.NewScanner(c.r)
	sc.Buffer(make([]byte, 0, 64*1024), maxScannerTokenSize)
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			c.cancel()
		case <-done:
		}
	}()
	var runErr error
	for sc.Scan() {
		line := sc.Bytes()
		if c.Trace != nil {
			c.Trace("in", append([]byte(nil), line...))
		}
		var m message
		if err := json.Unmarshal(line, &m); err != nil {
			runErr = fmt.Errorf("acp: unparseable line from agent: %w", err)
			break
		}
		c.dispatch(m)
	}
	if runErr == nil {
		runErr = sc.Err()
	}
	close(done)
	c.cancel()
	c.mu.Lock()
	if runErr != nil {
		c.closed = runErr
	} else {
		c.closed = ErrClosed
	}
	for id, ch := range c.pending {
		ch <- response{err: &RPCError{Code: CodeInternal, Message: c.closed.Error()}}
		delete(c.pending, id)
	}
	c.mu.Unlock()
	c.wg.Wait()
	return runErr
}

func (c *Conn) dispatch(m message) {
	switch {
	case m.Method != "" && m.ID != nil:
		// An agent→client request: answer on its own goroutine.
		id := *m.ID
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			var result any
			var rerr *RPCError
			if c.onReq == nil {
				rerr = &RPCError{Code: CodeMethodNotFound, Message: "method not found: " + m.Method}
			} else {
				result, rerr = c.onReq(c.ctx, m.Method, m.Params)
			}
			out := map[string]any{"jsonrpc": "2.0", "id": id}
			if rerr != nil {
				out["error"] = rerr
			} else {
				if result == nil {
					result = struct{}{}
				}
				out["result"] = result
			}
			_ = c.write(out)
		}()
	case m.Method != "":
		if c.onNotify != nil {
			c.onNotify(m.Method, m.Params)
		}
	case m.ID != nil:
		var id int64
		if err := json.Unmarshal(*m.ID, &id); err != nil {
			return
		}
		c.mu.Lock()
		ch, ok := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if ok {
			ch <- response{result: m.Result, err: m.Error}
		}
	}
}

func (c *Conn) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.Trace != nil {
		c.Trace("out", b)
	}
	if _, err := c.w.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("acp: write to agent: %w", err)
	}
	return nil
}

// Call sends a request and decodes the result into out (which may be nil).
func (c *Conn) Call(ctx context.Context, method string, params, out any) error {
	c.mu.Lock()
	if c.closed != nil {
		err := c.closed
		c.mu.Unlock()
		return err
	}
	c.nextID++
	id := c.nextID
	ch := make(chan response, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	if err := c.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return err
	}
	select {
	case r := <-ch:
		if r.err != nil {
			return r.err
		}
		if out != nil && len(r.result) > 0 {
			if err := json.Unmarshal(r.result, out); err != nil {
				return fmt.Errorf("acp: decode %s result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return ctx.Err()
	}
}

// Notify sends a notification (no reply).
func (c *Conn) Notify(method string, params any) error {
	return c.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}
