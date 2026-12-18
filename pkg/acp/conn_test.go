package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"
)

// pipeAgent is the agent side of an in-memory connection: it reads the
// client's lines and writes lines back.
type pipeAgent struct {
	in  *bufio.Scanner // client → agent
	out io.WriteCloser // agent → client
}

func newPair(t *testing.T, onReq RequestHandler, onNotify NotificationHandler) (*Conn, *pipeAgent) {
	t.Helper()
	clientToAgentR, clientToAgentW := io.Pipe()
	agentToClientR, agentToClientW := io.Pipe()
	c := NewConn(agentToClientR, clientToAgentW, onReq, onNotify)
	a := &pipeAgent{in: bufio.NewScanner(clientToAgentR), out: agentToClientW}
	t.Cleanup(func() { _ = agentToClientW.Close(); _ = clientToAgentW.Close() })
	return c, a
}

func (a *pipeAgent) read(t *testing.T) map[string]any {
	t.Helper()
	if !a.in.Scan() {
		t.Fatal("agent: no line from client")
	}
	var m map[string]any
	if err := json.Unmarshal(a.in.Bytes(), &m); err != nil {
		t.Fatalf("agent: bad line %q: %v", a.in.Bytes(), err)
	}
	return m
}

func (a *pipeAgent) send(t *testing.T, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	if _, err := a.out.Write(append(b, '\n')); err != nil {
		t.Fatalf("agent write: %v", err)
	}
}

func TestCallRoundTrip(t *testing.T) {
	c, a := newPair(t, nil, nil)
	go func() { _ = c.Run(context.Background()) }()

	done := make(chan error, 1)
	var res InitializeResult
	go func() {
		done <- c.Call(context.Background(), MethodInitialize, InitializeParams{ProtocolVersion: 1}, &res)
	}()
	req := a.read(t)
	if req["method"] != MethodInitialize {
		t.Fatalf("method = %v", req["method"])
	}
	a.send(t, map[string]any{"jsonrpc": "2.0", "id": req["id"], "result": map[string]any{
		"protocolVersion":   1,
		"agentCapabilities": map[string]any{"loadSession": true, "sessionCapabilities": map[string]any{"resume": map[string]any{}}},
		"agentInfo":         map[string]any{"name": "Fake", "version": "0.1"},
	}})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if res.AgentInfo == nil || res.AgentInfo.Name != "Fake" || !res.AgentCapabilities.LoadSession || !res.AgentCapabilities.CanResume() {
		t.Fatalf("result = %+v", res)
	}
}

func TestCallError(t *testing.T) {
	c, a := newPair(t, nil, nil)
	go func() { _ = c.Run(context.Background()) }()
	done := make(chan error, 1)
	go func() { done <- c.Call(context.Background(), MethodSessionNew, NewSessionParams{Cwd: "/x"}, nil) }()
	req := a.read(t)
	a.send(t, map[string]any{"jsonrpc": "2.0", "id": req["id"], "error": map[string]any{"code": -32000, "message": "auth required"}})
	var rerr *RPCError
	if err := <-done; !errors.As(err, &rerr) || rerr.Message != "auth required" {
		t.Fatalf("err = %v", err)
	}
}

// A blocking agent→client request (a permission waiting on the operator)
// must not stall the notifications that follow it.
func TestBlockingRequestDoesNotStallNotifications(t *testing.T) {
	release := make(chan struct{})
	got := make(chan string, 4)
	onReq := func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
		if method != MethodRequestPermission {
			return nil, &RPCError{Code: CodeMethodNotFound, Message: method}
		}
		<-release
		return RequestPermissionResult{Outcome: PermissionOutcome{Outcome: "selected", OptionID: "allow"}}, nil
	}
	onNotify := func(method string, params json.RawMessage) {
		var n SessionNotification
		_ = json.Unmarshal(params, &n)
		got <- n.Update.TextOf()
	}
	c, a := newPair(t, onReq, onNotify)
	go func() { _ = c.Run(context.Background()) }()

	a.send(t, map[string]any{"jsonrpc": "2.0", "id": 7, "method": MethodRequestPermission, "params": map[string]any{"sessionId": "s", "toolCall": map[string]any{"toolCallId": "t1"}, "options": []any{}}})
	for _, txt := range []string{"one", "two"} {
		a.send(t, map[string]any{"jsonrpc": "2.0", "method": MethodSessionUpdate, "params": map[string]any{"sessionId": "s", "update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": txt}}}})
	}
	for _, want := range []string{"one", "two"} {
		select {
		case g := <-got:
			if g != want {
				t.Fatalf("notification = %q, want %q (order)", g, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("notification stalled behind a blocking request")
		}
	}
	close(release)
	reply := a.read(t)
	if reply["id"].(float64) != 7 {
		t.Fatalf("reply id = %v", reply["id"])
	}
	res := reply["result"].(map[string]any)["outcome"].(map[string]any)
	if res["outcome"] != "selected" || res["optionId"] != "allow" {
		t.Fatalf("reply = %v", reply)
	}
}

func TestUnknownMethodIsMethodNotFound(t *testing.T) {
	c, a := newPair(t, nil, nil)
	go func() { _ = c.Run(context.Background()) }()
	a.send(t, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "fs/delete_everything", "params": map[string]any{}})
	reply := a.read(t)
	if reply["error"].(map[string]any)["code"].(float64) != CodeMethodNotFound {
		t.Fatalf("reply = %v", reply)
	}
}

// The agent dying fails pending calls loudly instead of hanging them.
func TestEOFFailsPendingCalls(t *testing.T) {
	c, a := newPair(t, nil, nil)
	runDone := make(chan error, 1)
	go func() { runDone <- c.Run(context.Background()) }()
	done := make(chan error, 1)
	go func() { done <- c.Call(context.Background(), MethodSessionPrompt, PromptParams{SessionID: "s"}, nil) }()
	_ = a.read(t)
	_ = a.out.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("pending call succeeded after EOF")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending call hung after EOF")
	}
	if err := <-runDone; err != nil {
		t.Fatalf("clean EOF: Run = %v", err)
	}
	if err := c.Call(context.Background(), MethodSessionPrompt, nil, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("call after close = %v, want ErrClosed", err)
	}
}
