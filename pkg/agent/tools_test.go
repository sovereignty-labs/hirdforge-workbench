package agent

import (
	"sort"
	"strings"
	"testing"

	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// TestConfigureToolRegistryBuilderProfile pins the exact tool set a builder
// receives. Regressions in registration gates (silent additions like plan, or
// the gitea suite leaking through create-pr) are caught here.
func TestConfigureToolRegistryBuilderProfile(t *testing.T) {
	reg := toolpkg.NewRegistry()
	enabled := map[string]bool{
		"read":       true,
		"write":      true,
		"edit":       true,
		"exec":       true,
		"git-clone":  true,
		"git-commit": true,
		"git-diff":   true,
		"create-pr":  true,
	}
	ConfigureToolRegistry(reg, ToolSetupDeps{
		Workspace:     t.TempDir(),
		GiteaURL:      "http://gitea.test",
		AgentName:     "warrior",
		Peers:         map[string]string{"chieftain": "http://chieftain.test"},
		ReviewTracker: NewReviewContextTracker("warrior", "", 0),
		Enabled:       enabled,
	})

	got := reg.List()
	sort.Strings(got)
	want := []string{
		"create-pr",
		"edit",
		"exec",
		"git-clone",
		"git-commit",
		"git-diff",
		"read",
		"write",
	}
	if len(got) != len(want) {
		t.Fatalf("registry size = %d (%v), want %d (%v)", len(got), got, len(want), want)
	}
	for i, name := range want {
		if got[i] != name {
			t.Errorf("registry[%d] = %q, want %q", i, got[i], name)
		}
	}
	for _, leak := range []string{"delegate", "task_status", "broadcast", "plan", "plan-step-complete", "gitea", "create-issue", "merge-pr", "close-issue"} {
		if _, ok := reg.Get(leak); ok {
			t.Errorf("unwanted tool registered: %q", leak)
		}
	}
}

// TestConfigureToolRegistryCreatePROnly verifies that --tools=create-pr does
// NOT pull in the rest of the gitea suite.
func TestConfigureToolRegistryCreatePROnly(t *testing.T) {
	reg := toolpkg.NewRegistry()
	ConfigureToolRegistry(reg, ToolSetupDeps{
		Workspace:     t.TempDir(),
		GiteaURL:      "http://gitea.test",
		AgentName:     "test",
		ReviewTracker: NewReviewContextTracker("test", "", 0),
		Enabled:       map[string]bool{"create-pr": true},
	})
	if _, ok := reg.Get("create-pr"); !ok {
		t.Fatal("create-pr not registered")
	}
	for _, leak := range []string{"create-issue", "list-issues", "close-issue", "comment", "create-review", "merge-pr", "list-pr-files", "update-labels", "get-issue", "list-branches"} {
		if _, ok := reg.Get(leak); ok {
			t.Errorf("gitea suite leaked through create-pr: %q registered", leak)
		}
	}
}

// TestConfigureToolRegistryReviewerProfile pins P2.7's safety property: the
// reviewer tool set gives the verdict tool (create-review) + read-only helpers
// and NOTHING mutating — no create-pr, no merge, no edit/write/exec. A reviewer
// that physically lacks the mutating tools cannot be prompt-injected into
// changing code.
func TestConfigureToolRegistryReviewerProfile(t *testing.T) {
	reg := toolpkg.NewRegistry()
	ConfigureToolRegistry(reg, ToolSetupDeps{
		Workspace:     t.TempDir(),
		GiteaURL:      "http://gitea.test",
		AgentName:     "test",
		ReviewTracker: NewReviewContextTracker("test", "", 0),
		Enabled:       map[string]bool{"read": true, "git-diff": true, "create-review": true, "list-pr-files": true},
	})
	for _, want := range []string{"read", "git-diff", "create-review", "list-pr-files"} {
		if _, ok := reg.Get(want); !ok {
			t.Errorf("reviewer profile missing tool: %q", want)
		}
	}
	// The mutating / builder tools must be absent — this is the security property.
	for _, forbidden := range []string{"create-pr", "merge-pr", "edit", "write", "exec", "git-commit", "git-clone", "create-issue", "close-issue"} {
		if _, ok := reg.Get(forbidden); ok {
			t.Errorf("reviewer profile leaked mutating tool: %q", forbidden)
		}
	}
	// The reviewer procedure renders for a reg holding the verdict tool.
	if p := ReviewerProcedure(reg); !strings.Contains(p, "Review procedure") || !strings.Contains(p, "create-review") {
		t.Fatalf("reviewer procedure did not render: %q", p)
	}
}

// TestConfigureToolRegistryStewardProfile pins the interlocutor's read-only
// capability set: it can read the repo and the issue record, and holds NOTHING
// that mutates code or the lifecycle. The absence is the security property
// (O-PROFILE §4, D-INTERLOCUTOR) — the interlocutor proposes; it never does.
func TestConfigureToolRegistryStewardProfile(t *testing.T) {
	reg := toolpkg.NewRegistry()
	ConfigureToolRegistry(reg, ToolSetupDeps{
		Workspace:     t.TempDir(),
		GiteaURL:      "http://gitea.test",
		AgentName:     "steward",
		ReviewTracker: NewReviewContextTracker("steward", "", 0),
		Enabled:       map[string]bool{"read": true, "git-diff": true, "list-issues": true, "get-issue": true},
	})
	for _, want := range []string{"read", "git-diff", "list-issues", "get-issue"} {
		if _, ok := reg.Get(want); !ok {
			t.Errorf("steward profile missing read-only tool: %q", want)
		}
	}
	// Nothing that writes code, a PR, an issue, or the lifecycle may be present —
	// including read-only-adjacent gitea verbs the interlocutor must not hold.
	for _, forbidden := range []string{
		"create-pr", "merge-pr", "edit", "write", "exec", "git-commit", "git-clone",
		"create-issue", "close-issue", "comment", "update-labels", "create-review",
	} {
		if _, ok := reg.Get(forbidden); ok {
			t.Errorf("steward profile leaked mutating tool: %q", forbidden)
		}
	}
	// The steward procedure renders plan mode: read-only, grounds first, emits the
	// {reply, plan?} contract, and files nothing.
	p := SelectProcedure("steward", reg)
	for _, want := range []string{"interlocutor", "READ-ONLY", "GROUND", "PROSE", "custom-validator", "needs_operator"} {
		if !strings.Contains(p, want) {
			t.Fatalf("steward procedure missing %q; got:\n%s", want, p)
		}
	}
	// It must not instruct mutation — no builder delivery language.
	for _, forbidden := range []string{"create-pr", "git-commit", "IMPLEMENT — make file changes"} {
		if strings.Contains(p, forbidden) {
			t.Fatalf("steward procedure leaked builder instruction %q", forbidden)
		}
	}
}

// TestConfigureToolRegistryGiteaStillRegistersFullSuite ensures gitea opt-in
// still pulls every gitea tool — only the auto-register-from-peers path
// changed, not the explicit gitea path.
func TestConfigureToolRegistryGiteaStillRegistersFullSuite(t *testing.T) {
	reg := toolpkg.NewRegistry()
	ConfigureToolRegistry(reg, ToolSetupDeps{
		Workspace:     t.TempDir(),
		GiteaURL:      "http://gitea.test",
		AgentName:     "test",
		ReviewTracker: NewReviewContextTracker("test", "", 0),
		Enabled:       map[string]bool{"gitea": true},
	})
	for _, name := range []string{"create-issue", "create-pr", "list-issues", "close-issue", "comment", "create-review", "merge-pr", "list-pr-files", "update-labels", "get-issue", "list-branches"} {
		if _, ok := reg.Get(name); !ok {
			t.Errorf("gitea suite missing tool: %q", name)
		}
	}
}

// TestBuildToolDefsIncludesOptionalAndTypedSchemas pins PR #265 Finding 1 & 8:
// buildToolDefs must emit OptionalParameters() in Properties (outside
// Required), apply ParameterSchemas() across all declared parameters, and
// keep read paging (offset/limit) and remember tags in Properties without
// marking them required.
func TestBuildToolDefsIncludesOptionalAndTypedSchemas(t *testing.T) {
	reg := toolpkg.NewRegistry()
	reg.Register(toolpkg.NewEditTool(t.TempDir()))
	reg.Register(toolpkg.NewExecTool())
	reg.Register(toolpkg.NewReadTool(t.TempDir()))
	reg.Register(NewRememberTool("http://memory.test", "warrior", ""))

	defs := buildToolDefs(reg)
	byName := make(map[string]ToolDef, len(defs))
	for _, d := range defs {
		byName[d.Function.Name] = d
	}

	// edit: path required; old_str, new_str, typed edits array optional.
	editDef, ok := byName["edit"]
	if !ok {
		t.Fatal("buildToolDefs missing edit")
	}
	editParams := editDef.Function.Parameters
	if len(editParams.Required) != 1 || editParams.Required[0] != "path" {
		t.Errorf("edit.Required = %v, want [path]", editParams.Required)
	}
	for _, k := range []string{"path", "old_str", "new_str", "edits"} {
		if _, exists := editParams.Properties[k]; !exists {
			t.Errorf("edit.Properties missing %q", k)
		}
	}
	editsProp := editParams.Properties["edits"]
	if editsProp.Type != "array" || editsProp.Items == nil || editsProp.Items.Type != "object" {
		t.Fatalf("edit.Properties[edits] = %+v, want array with object items", editsProp)
	}
	if editsProp.Items.Properties["old_str"].Type != "string" ||
		editsProp.Items.Properties["new_str"].Type != "string" ||
		editsProp.Items.Properties["replace_all"].Type != "boolean" {
		t.Errorf("edit.edits.items.properties = %+v", editsProp.Items.Properties)
	}

	// exec: command required; timeout_sec optional integer.
	execDef, ok := byName["exec"]
	if !ok {
		t.Fatal("buildToolDefs missing exec")
	}
	execParams := execDef.Function.Parameters
	if len(execParams.Required) != 1 || execParams.Required[0] != "command" {
		t.Errorf("exec.Required = %v, want [command]", execParams.Required)
	}
	if execParams.Properties["timeout_sec"].Type != "integer" {
		t.Errorf("exec.Properties[timeout_sec].Type = %q, want integer", execParams.Properties["timeout_sec"].Type)
	}
	if execParams.Properties["command"].Type != "string" {
		t.Errorf("exec.Properties[command].Type = %q, want string", execParams.Properties["command"].Type)
	}

	// read: path required; offset/limit kept in Properties, excluded from Required.
	readDef, ok := byName["read"]
	if !ok {
		t.Fatal("buildToolDefs missing read")
	}
	readParams := readDef.Function.Parameters
	if len(readParams.Required) != 1 || readParams.Required[0] != "path" {
		t.Errorf("read.Required = %v, want [path]", readParams.Required)
	}
	for _, k := range []string{"path", "offset", "limit"} {
		if _, exists := readParams.Properties[k]; !exists {
			t.Errorf("read.Properties missing %q", k)
		}
	}

	// remember: content required; tags kept in Properties, excluded from Required.
	remDef, ok := byName["remember"]
	if !ok {
		t.Fatal("buildToolDefs missing remember")
	}
	remParams := remDef.Function.Parameters
	if len(remParams.Required) != 1 || remParams.Required[0] != "content" {
		t.Errorf("remember.Required = %v, want [content]", remParams.Required)
	}
	for _, k := range []string{"content", "tags"} {
		if _, exists := remParams.Properties[k]; !exists {
			t.Errorf("remember.Properties missing %q", k)
		}
	}
}
