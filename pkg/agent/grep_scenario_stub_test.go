package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// TestGrepToolLoopScenario is a P6.1 stub-bed proof that the grep tool works
// end to end through the real agent loop: the model calls `grep`, the workspace
// fixture is searched for real, and the matched line comes back on the wire as a
// tool result that feeds the next inference request — the exact search-the-repo
// step BUILDER_HARNESS's audit flagged the agent as structurally blind to
// (AUDIT_DELTA_V2.md, "no content-search tool").
func TestGrepToolLoopScenario(t *testing.T) {
	logs := captureLogs(t)
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "internal", "widget"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "internal", "widget", "widget.go"), []byte(
		"package widget\n\n// TODO: fix the race condition here\nfunc Spin() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv := newStubInferenceServer(t,
		stubToolCall("grep", `{"pattern":"TODO"}`),
		stubContent("Found it: internal/widget/widget.go has the TODO."),
	)

	deps := harnessDeps(srv)
	deps.Workspace = ws
	deps.Reg.Register(toolpkg.NewGrepTool(ws))

	proc := NewConversationProcessor(deps)
	out, err := proc(context.Background(), "sess-grep-scenario", "", "Find the TODO in this repo.", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "widget.go") {
		t.Errorf("final content should reference the found file: %q", out)
	}

	// The tool result — the real grep match, not a scripted stand-in — must have
	// been fed back into the next inference request's context.
	if !srv.anyRequestContains("widget.go:3") {
		t.Error("expected a later inference request to carry the real grep match (path:line) in context")
	}
	if !srv.anyRequestContains("TODO: fix the race condition") {
		t.Error("expected the matched line's real content to reach the model")
	}
	if logs.hasLogMsg("tool_error") {
		t.Error("grep call against a real match should not log a tool error")
	}
}
