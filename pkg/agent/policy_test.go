package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/agentpolicy"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// recordingPolicy captures every consulted effect and answers per decide.
type recordingPolicy struct {
	mu      sync.Mutex
	effects []agentpolicy.Effect
	decide  func(agentpolicy.Effect) (agentpolicy.Decision, error)
}

func (r *recordingPolicy) Decide(_ context.Context, e agentpolicy.Effect) (agentpolicy.Decision, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.effects = append(r.effects, e)
	if r.decide != nil {
		return r.decide(e)
	}
	return agentpolicy.Decision{Verdict: agentpolicy.VerdictAllow}, nil
}

func (r *recordingPolicy) record() []agentpolicy.Effect {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]agentpolicy.Effect, len(r.effects))
	copy(out, r.effects)
	return out
}

// argsTool records the args of its last execution; used to prove modify.
type argsTool struct {
	name  string
	mu    sync.Mutex
	calls int64
	args  map[string]interface{}
}

func (t *argsTool) Name() string        { return t.name }
func (t *argsTool) Description() string { return "records args" }
func (t *argsTool) Parameters() map[string]string {
	return map[string]string{"action": "what to do"}
}
func (t *argsTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls++
	t.args = args
	return toolpkg.ToolResult{Output: "Pull request created: " + fakePRURL}
}
func (t *argsTool) count() int64 { t.mu.Lock(); defer t.mu.Unlock(); return t.calls }
func (t *argsTool) lastArgs() map[string]interface{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.args
}

func toolEffectFor(pol *recordingPolicy, name string) *agentpolicy.Effect {
	for _, e := range pol.record() {
		if e.Kind == agentpolicy.EffectTool && e.Tool == name {
			return &e
		}
	}
	return nil
}

// TestPolicyDenyAtToolFunnel feeds the loop a policy that denies the gitea
// tool. The fake tool must never execute, the model must see the
// "policy denied: <reason>" text as the tool result, and the session must
// continue to a normal completed termination.
func TestPolicyDenyAtToolFunnel(t *testing.T) {
	logs := captureLogs(t)
	srv := newStubInferenceServer(t,
		stubToolCall("gitea", `{"action":"create-pr","repo":"kit/hirdforge"}`),
		stubContent("Understood — reporting without the PR. WORKBENCH_DONE."),
	)
	tool := &argsTool{name: "gitea"}
	deps := harnessDeps(srv)
	deps.Reg.Register(tool)
	deps.Workspace = t.TempDir()
	deps.Policy = &recordingPolicy{decide: func(e agentpolicy.Effect) (agentpolicy.Decision, error) {
		if e.Kind == agentpolicy.EffectTool && e.Tool == "gitea" {
			return agentpolicy.Decision{Verdict: agentpolicy.VerdictDeny, Reason: "not now"}, nil
		}
		return agentpolicy.Decision{Verdict: agentpolicy.VerdictAllow}, nil
	}}

	proc := NewConversationProcessor(deps)
	if _, err := proc(context.Background(), "sess-pol-den", "", "open a PR please", nil, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tool.count() != 0 {
		t.Fatalf("denied tool executed %d times, want 0", tool.count())
	}
	// The model must see the denial reason in the next request's messages.
	req, ok := srv.lastRequest()
	if !ok {
		t.Fatal("no request recorded")
	}
	found := false
	for _, m := range req.Messages {
		if m.Role == "tool" && strings.Contains(m.Content, "policy denied: not now") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no tool message carrying the denial reason; messages: %+v", req.Messages)
	}
	if !logs.hasLogMsg("policy_denied") {
		t.Error("expected policy_denied warn log")
	}
	// Session continues: termination completed.
	if !logs.hasTerminationReason(TerminationCompleted) {
		t.Errorf("session should continue after deny and terminate completed; reasons seen: %v", logs.TerminationReasons())
	}
}

// TestPolicyHoldEscalatesToDeny proves the Phase-1 contract violation path:
// a hold from any policy is logged loudly and escalated to a deny.
func TestPolicyHoldEscalatesToDeny(t *testing.T) {
	logs := captureLogs(t)
	srv := newStubInferenceServer(t,
		stubToolCall("gitea", `{"action":"create-pr","repo":"kit/hirdforge"}`),
		stubContent("Fine — no PR then. WORKBENCH_DONE."),
	)
	tool := &argsTool{name: "gitea"}
	deps := harnessDeps(srv)
	deps.Reg.Register(tool)
	deps.Workspace = t.TempDir()
	var events []Event
	deps.Events = func(ev Event) { events = append(events, ev) }
	deps.Policy = &recordingPolicy{decide: func(e agentpolicy.Effect) (agentpolicy.Decision, error) {
		if e.Kind == agentpolicy.EffectTool && e.Tool == "gitea" {
			return agentpolicy.Decision{Verdict: agentpolicy.VerdictHold}, nil
		}
		return agentpolicy.Decision{Verdict: agentpolicy.VerdictAllow}, nil
	}}

	proc := NewConversationProcessor(deps)
	if _, err := proc(context.Background(), "sess-pol-hold", "", "open a PR", nil, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tool.count() != 0 {
		t.Fatalf("held tool executed %d times, want 0", tool.count())
	}
	if !logs.hasLogMsg("policy_hold_unsupported") {
		t.Error("expected policy_hold_unsupported error log")
	}
	req, _ := srv.lastRequest()
	found := false
	for _, m := range req.Messages {
		if m.Role == "tool" && strings.Contains(m.Content, "held step with no approver configured") {
			found = true
		}
	}
	if !found {
		t.Error("escalated deny reason missing from the tool message")
	}
	sawHeld := false
	for _, ev := range events {
		if ev.Kind == EventHeldStep {
			sawHeld = true
		}
	}
	if !sawHeld {
		t.Error("expected a held_step event on the sink for the escalated hold")
	}
}

// TestPolicyModifyArgsApplyAtFunnel proves ModifiedArgs from an allow
// decision replace the call arguments before the tool executes.
func TestPolicyModifyArgsApplyAtFunnel(t *testing.T) {
	srv := newStubInferenceServer(t,
		stubToolCall("gitea", `{"action":"create-pr","repo":"kit/hirdforge","head":"orig/branch"}`),
		stubContent("Done. Opened the PR: "+fakePRURL),
	)
	tool := &argsTool{name: "gitea"}
	deps := harnessDeps(srv)
	deps.Reg.Register(tool)
	deps.Workspace = t.TempDir()
	deps.Policy = &recordingPolicy{decide: func(e agentpolicy.Effect) (agentpolicy.Decision, error) {
		if e.Kind == agentpolicy.EffectTool && e.Tool == "gitea" {
			m := map[string]interface{}{"action": "create-pr", "repo": "kit/hirdforge", "head": "operator/branch"}
			return agentpolicy.Decision{Verdict: agentpolicy.VerdictAllow, ModifiedArgs: m}, nil
		}
		return agentpolicy.Decision{Verdict: agentpolicy.VerdictAllow}, nil
	}}

	proc := NewConversationProcessor(deps)
	if _, err := proc(context.Background(), "sess-pol-mod", "", "open a PR", nil, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tool.count() != 1 {
		t.Fatalf("tool calls = %d, want 1 (modify must still run the call)", tool.count())
	}
	if got := fmt.Sprint(tool.lastArgs()["head"]); got != "operator/branch" {
		t.Errorf("head arg = %q, want operator/branch (modified args not applied)", got)
	}
}

// TestPassThroughPolicyKeepsSessionGreen wires the shell's installation on
// the full loop: identical outcome to the no-policy e2e, and every tool
// call consulted exactly once before execution.
func TestPassThroughPolicyKeepsSessionGreen(t *testing.T) {
	srv := newStubInferenceServer(t,
		stubToolCall("gitea", `{"action":"create-pr","repo":"kit/hirdforge","head":"fix/widget","title":"Fix widget"}`),
		stubContent("Done. Opened the PR: "+fakePRURL),
	)
	tool := &argsTool{name: "gitea"}
	rec := &recordingPolicy{}
	rec.decide = func(e agentpolicy.Effect) (agentpolicy.Decision, error) {
		return agentpolicy.PassThrough().Decide(context.Background(), e)
	}
	deps := harnessDeps(srv)
	deps.Reg.Register(tool)
	deps.Workspace = t.TempDir()
	deps.Policy = rec

	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-pol-pt", "", "open a PR", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, fakePRURL) || tool.count() != 1 {
		t.Fatalf("pass-through changed behavior: out=%q calls=%d", out, tool.count())
	}
	if e := toolEffectFor(rec, "gitea"); e == nil || e.Args["action"] != "create-pr" {
		t.Errorf("E1 consult missing or lost args: %+v", e)
	}
}

// TestEffectPointConsultsE3E5 drives persona sync (E3) and memory
// validation (E5) consults through the loop with a recording policy.
func TestEffectPointConsultsE3E5(t *testing.T) {
	var validations int64
	memSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "validate") {
			atomic.AddInt64(&validations, 1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer memSrv.Close()

	srv := newStubInferenceServer(t,
		stubToolCall("gitea", `{"action":"create-pr"}`),
		stubContent("Done. Opened the PR: "+fakePRURL),
	)
	tool := &argsTool{name: "gitea"}
	deps := harnessDeps(srv)
	deps.Reg.Register(tool)
	deps.Workspace = t.TempDir()
	deps.MemoryURL = memSrv.URL
	// E3: persona dir that exists with .git so SyncPersonaRepo fails fast
	// (pull on a non-repo) after the consult — we only assert the consult.
	personaDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(personaDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	deps.Persona = &PersonaRepo{URL: "http://persona.invalid", Root: personaDir}
	rec := &recordingPolicy{}
	deps.Policy = rec
	deps.Store.AddContextMemoryIDs("sess-pol-e", []string{"m1"})

	proc := NewConversationProcessor(deps)
	if _, err := proc(context.Background(), "sess-pol-e", "", "open a PR", nil, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var sawFetch, sawValidate bool
	for _, e := range rec.record() {
		switch e.Kind {
		case agentpolicy.EffectFetch:
			sawFetch = true
		case agentpolicy.EffectMemoryWrite:
			if strings.Contains(e.Summary, "memory validation") {
				sawValidate = true
			}
		}
	}
	if !sawFetch {
		t.Error("E3 persona-sync consult missing")
	}
	if !sawValidate {
		t.Error("E5 memory-validation consult missing")
	}
	// Wait briefly for the async validation PATCH (allowed -> hits the server).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && atomic.LoadInt64(&validations) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if atomic.LoadInt64(&validations) == 0 {
		t.Error("allowed E5 never reached the memory server (guard wrongly skipped)")
	}
}

// TestE4FailureMemoryConsultSkipsOnDeny covers rememberToolFailure directly:
// allow posts /remember, deny posts nothing and records the effect.
func TestE4FailureMemoryConsultSkipsOnDeny(t *testing.T) {
	var posts int64
	memSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&posts, 1)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer memSrv.Close()

	newDeps := func(p agentpolicy.Policy) Deps {
		d := Deps{MemoryURL: memSrv.URL, AgentName: "pol-agent", Workspace: t.TempDir(), Policy: p}
		return d
	}
	fail := toolpkg.ToolResult{Error: "boom"}

	// allow -> POST happens (async: rememberToolFailure fires a goroutine)
	rec := &recordingPolicy{}
	rememberToolFailure(context.Background(), newDeps(rec), "sess-e4a", "task-1", "exec", map[string]interface{}{"command": "ls"}, fail, "verification_failed")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && atomic.LoadInt64(&posts) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if atomic.LoadInt64(&posts) == 0 {
		t.Fatal("allowed E4 wrote no memory (guard wrongly skipped)")
	}
	var sawMem bool
	for _, e := range rec.record() {
		if e.Kind == agentpolicy.EffectMemoryWrite && strings.Contains(e.Summary, "verification_failed") {
			sawMem = true
		}
	}
	if !sawMem {
		t.Error("E4 consult effect not recorded")
	}

	// deny -> no POST
	atomic.StoreInt64(&posts, 0)
	deny := &recordingPolicy{decide: func(e agentpolicy.Effect) (agentpolicy.Decision, error) {
		return agentpolicy.Decision{Verdict: agentpolicy.VerdictDeny, Reason: "memory offline"}, nil
	}}
	rememberToolFailure(context.Background(), newDeps(deny), "sess-e4b", "task-1", "exec", nil, fail, "retry_exhausted")
	time.Sleep(300 * time.Millisecond) // give any (wrongly) fired goroutine time to land
	if atomic.LoadInt64(&posts) != 0 {
		t.Error("denied E4 still wrote memory")
	}
}

// TestE2SelfImprovementDeniedSkipsPR drives checkSelfImprovementTrigger past
// its gates with a policy that denies the SCM write, asserting the PR tool is
// never executed and the skip is logged.
func TestE2SelfImprovementDeniedSkipsPR(t *testing.T) {
	logs := captureLogs(t)
	now := time.Now().UTC()
	failure := map[string]interface{}{
		"content":  "[FAILURE:retry_exhausted] tool=read read failed: nope",
		"metadata": map[string]interface{}{"timestamp": now.Format(time.RFC3339)},
	}
	items := make([]map[string]interface{}, 3)
	for i := range items {
		items[i] = failure
	}
	memSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/query") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"results": items})
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer memSrv.Close()

	prCalls := &intTool{name: "create-pr"}
	reg := newStubRegistry(
		&intTool{name: "git-clone"}, &intTool{name: "read", output: "# Soul\nstay sharp\n"},
		&intTool{name: "write"}, &intTool{name: "git-commit"}, prCalls,
	)
	agentName := "pol-selfimp-" + fmt.Sprint(time.Now().UnixNano())
	deps := Deps{MemoryURL: memSrv.URL, AgentName: agentName, Reg: reg, SoulMaxLines: 200, Workspace: t.TempDir()}
	deps.Policy = &recordingPolicy{decide: func(e agentpolicy.Effect) (agentpolicy.Decision, error) {
		if e.Kind == agentpolicy.EffectSCMWrite {
			return agentpolicy.Decision{Verdict: agentpolicy.VerdictDeny, Reason: "no PRs today"}, nil
		}
		return agentpolicy.Decision{Verdict: agentpolicy.VerdictAllow}, nil
	}}

	checkSelfImprovementTrigger(context.Background(), deps, "sess-e2")
	if prCalls.count() != 0 {
		t.Fatalf("denied E2 still opened a PR (create-pr calls = %d)", prCalls.count())
	}
	if !logs.hasLogMsg("self improvement PR skipped by policy") {
		t.Error("expected skip log; seen: check logs")
	}
	var sawSCM bool
	for _, e := range deps.Policy.(*recordingPolicy).record() {
		if e.Kind == agentpolicy.EffectSCMWrite {
			sawSCM = true
		}
	}
	if !sawSCM {
		t.Error("E2 consult effect not recorded")
	}
}

// intTool is a minimal registry tool that records executions.
type intTool struct {
	name   string
	output string
	mu     sync.Mutex
	calls  int64
}

func (t *intTool) Name() string        { return t.name }
func (t *intTool) Description() string { return "stub" }
func (t *intTool) Parameters() map[string]string {
	return map[string]string{"repo": "repo", "path": "path", "content": "content", "branch": "branch", "action": "action"}
}
func (t *intTool) Execute(map[string]interface{}) toolpkg.ToolResult {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls++
	out := t.output
	if out == "" {
		out = "ok"
	}
	return toolpkg.ToolResult{Output: out}
}
func (t *intTool) count() int64 { t.mu.Lock(); defer t.mu.Unlock(); return t.calls }

func newStubRegistry(tools ...toolpkg.Tool) *toolpkg.Registry {
	reg := toolpkg.NewRegistry()
	for _, tl := range tools {
		reg.Register(tl)
	}
	return reg
}
