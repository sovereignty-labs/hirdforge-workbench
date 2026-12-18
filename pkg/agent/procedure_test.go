package agent

import (
	"strings"
	"testing"

	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// builderReg builds a registry holding the delivery tools a builder has.
func builderReg(t *testing.T, withTodo bool) *toolpkg.Registry {
	t.Helper()
	reg := toolpkg.NewRegistry()
	reg.Register(&flowFakeGitCommitTool{branch: "b"})
	reg.Register(&flowFakeCreatePRTool{url: "u"})
	if withTodo {
		reg.Register(&TodoTool{})
	}
	return reg
}

func TestBuilderProcedureOnlyForBuilders(t *testing.T) {
	if got := BuilderProcedure(nil); got != "" {
		t.Error("nil registry must yield no procedure")
	}
	// A reviewer-shaped agent (no git-commit / create-pr) gets nothing.
	reviewer := toolpkg.NewRegistry()
	reviewer.Register(&fakeNoopTool{})
	if got := BuilderProcedure(reviewer); got != "" {
		t.Errorf("non-builder must get no procedure, got: %q", got)
	}
	// Only half the delivery path is not a builder either.
	half := toolpkg.NewRegistry()
	half.Register(&flowFakeGitCommitTool{branch: "b"})
	if got := BuilderProcedure(half); got != "" {
		t.Errorf("agent without create-pr must get no procedure, got: %q", got)
	}
}

func TestBuilderProcedurePinsTheDeliveryMechanics(t *testing.T) {
	p := BuilderProcedure(builderReg(t, true))
	if p == "" {
		t.Fatal("builder must get a procedure")
	}
	// Matador §4.3 (O-MATADOR): the procedure is the binding sequence. The
	// pins below are the contract the baselines failed on — what stays here.
	// The coaching (ORIENT/SURVEY/IMPLEMENT/VERIFY as steps, gofmt, repo-path
	// guidance) moved to the persona and is no longer asserted on the
	// procedure.
	for _, want := range []string{
		"binding sequence",
		"PLAN",
		"DELIVER",
		"git-commit",
		"do NOT create or name a new branch",
		"Pushed to <branch>",
		"create-pr",
		"base: main",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("procedure missing %q", want)
		}
	}
	// Shell git for writes must be explicitly ruled out.
	if !strings.Contains(p, "Do NOT use shell") {
		t.Errorf("procedure must rule out shell git writes: %q", p)
	}
}

func TestBuilderProcedureStatesFullTerminalOutcomeSpace(t *testing.T) {
	p := BuilderProcedure(builderReg(t, true))
	// Anti-dilution: all four outcomes present, and no fabricated PRs.
	for _, want := range []string{"PR URL", "FAILED:", "NOOP:", "QUESTION:"} {
		if !strings.Contains(p, want) {
			t.Errorf("procedure must offer terminal outcome %q", want)
		}
	}
	if !strings.Contains(p, "Never report a PR you did not actually create") {
		t.Error("procedure must forbid fabricating a PR")
	}
	// Fail open: deduce from the repo before asking.
	if !strings.Contains(p, "Inspect the repo first") {
		t.Error("procedure must require environment-deduction before asking")
	}
}

func TestBuilderProcedureMentionsTodoOnlyWhenAvailable(t *testing.T) {
	withTodo := BuilderProcedure(builderReg(t, true))
	if !strings.Contains(withTodo, "`todo`") {
		t.Error("expected the todo step when the tool is registered")
	}
	withoutTodo := BuilderProcedure(builderReg(t, false))
	if strings.Contains(withoutTodo, "`todo`") {
		t.Error("must not instruct use of a tool the agent does not have")
	}
	if !strings.Contains(withoutTodo, "PLAN") {
		t.Error("planning step should still exist without the todo tool")
	}
}

// Matador §4.3 (O-MATADOR): the disposition the procedure no longer carries
// (read-before-change, fix-what-is-red, format-with-the-project's-formatter,
// orient-to-the-repo, correct-course) now lives in the self-model persona, which
// every builder receives regardless of model. Assert each embedded template
// carries the load-bearing items so the split cannot silently lose them — the
// gofmt/repo-path loss the first-slice bench surfaced is exactly what this
// guards against.
func TestSelfModelTemplatesCarryTheDeliveryDisposition(t *testing.T) {
	for _, name := range []string{"qwen", "gpt", "gemini", "claude", "default"} {
		data, err := embeddedModelTemplates.ReadFile("templates/" + name + ".txt")
		if err != nil {
			t.Fatalf("template %q: %v", name, err)
		}
		c := string(data)
		for _, want := range []string{
			"never guess a path",
			"read a file before you change it",
			"fix what is red",
			"gofmt",
			"correct course",
		} {
			if !strings.Contains(c, want) {
				t.Errorf("template %q missing disposition item %q", name, want)
			}
		}
	}
}

// The interlocutor must NOT split a code change from its tests into separate
// plan steps — each half fails the gate alone (dogfood lesson: #449's helper and
// its test were dispatched separately and both gate-failed).
func TestStewardProcedureKeepsCodeAndTestsInOneStep(t *testing.T) {
	p := stewardProcedure(toolpkg.NewRegistry())
	if !strings.Contains(p, "self-contained PR") {
		t.Error("a code step must be described as one self-contained PR")
	}
	if !strings.Contains(p, "its tests together") || !strings.Contains(p, "NEVER split") {
		t.Error("procedure must forbid splitting a change from its tests")
	}
	if !strings.Contains(p, "FEWEST steps") {
		t.Error("procedure should steer toward the fewest independently-shippable steps")
	}
}
