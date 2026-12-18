package main

import (
	"testing"

	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// TestToolDefsForTypedSchemas: toolDefsFor emits the tools' declared JSON
// Schema types instead of the string-only default — edits as a real array with
// items/properties/required, and integer/boolean/object knobs on the exec,
// host-exec, and scheduler tools.
func TestToolDefsForTypedSchemas(t *testing.T) {
	reg := toolpkg.NewRegistry()
	reg.Register(&toolpkg.EditTool{WorkDir: t.TempDir()})
	reg.Register(toolpkg.NewExecTool())

	defs := toolDefsFor(reg)
	seen := map[string]bool{}
	for _, d := range defs {
		seen[d.Function.Name] = true
	}
	if !seen["edit"] || !seen["exec"] {
		t.Fatalf("registry missing edit/exec: %v", seen)
	}
	for _, d := range defs {
		switch d.Function.Name {
		case "edit":
			if d.Function.Parameters.Properties["edits"].Type != "array" {
				t.Errorf("edit.edits.Type = %q, want array", d.Function.Parameters.Properties["edits"].Type)
			}
			items := d.Function.Parameters.Properties["edits"].Items
			if items == nil {
				t.Fatal("edit.edits.Items nil — llama.cpp requires items on arrays")
			}
			if items.Type != "object" {
				t.Errorf("edit.edits.items.Type = %q, want object", items.Type)
			}
			if _, ok := items.Properties["old_str"]; !ok {
				t.Errorf("edit.edits.items.properties missing old_str: %+v", items.Properties)
			}
			if items.Properties["replace_all"].Type != "boolean" {
				t.Errorf("edit.edits.items.properties.replace_all.Type = %q, want boolean", items.Properties["replace_all"].Type)
			}
			if len(items.Required) != 2 {
				t.Errorf("edit.edits.items.required = %v, want old_str+new_str", items.Required)
			}
			// The tool's description survives when the schema leaves it empty.
			if d.Function.Parameters.Properties["edits"].Description == "" {
				t.Errorf("edit.edits lost its description")
			}
		case "exec":
			if d.Function.Parameters.Properties["timeout_sec"].Type != "integer" {
				t.Errorf("exec.timeout_sec.Type = %q, want integer", d.Function.Parameters.Properties["timeout_sec"].Type)
			}
			if d.Function.Parameters.Properties["command"].Type != "string" {
				t.Errorf("exec.command.Type = %q, want string (undeclared default)", d.Function.Parameters.Properties["command"].Type)
			}
			if len(d.Function.Parameters.Required) != 1 || d.Function.Parameters.Required[0] != "command" {
				t.Errorf("exec.Required = %v, want [command]", d.Function.Parameters.Required)
			}
		}
	}
}

// TestToolDefsForExecSandboxBackend verifies the docker sandbox exec backend
// emits the identical optional integer timeout_sec schema as ExecTool.
func TestToolDefsForExecSandboxBackend(t *testing.T) {
	reg := toolpkg.NewRegistry()
	reg.Register(&execSandboxTool{Runner: &fakeSandboxRunner{}, WorkDir: t.TempDir()})
	defs := toolDefsFor(reg)
	if len(defs) != 1 || defs[0].Function.Name != "exec" {
		t.Fatalf("defs = %+v, want single exec tool", defs)
	}
	p := defs[0].Function.Parameters
	if p.Properties["timeout_sec"].Type != "integer" {
		t.Errorf("sandbox exec.timeout_sec.Type = %q, want integer", p.Properties["timeout_sec"].Type)
	}
	if p.Properties["timeout_sec"].Description == "" {
		t.Errorf("sandbox exec.timeout_sec missing description")
	}
	if p.Properties["command"].Type != "string" {
		t.Errorf("sandbox exec.command.Type = %q, want string", p.Properties["command"].Type)
	}
	if len(p.Required) != 1 || p.Required[0] != "command" {
		t.Errorf("sandbox exec.Required = %v, want [command]", p.Required)
	}
}

// TestToolDefsForHostExecAndSchedulerTypes: host_exec's timeoutMs/elevated/
// secretEnv and schedule_task's boolean knobs carry typed schemas; string
// parameters keep the string default.
func TestToolDefsForHostExecAndSchedulerTypes(t *testing.T) {
	reg := toolpkg.NewRegistry()
	reg.Register(&hostExecTool{})
	reg.Register(&scheduleTaskTool{})

	defs := toolDefsFor(reg)
	for _, d := range defs {
		switch d.Function.Name {
		case "host_exec":
			props := d.Function.Parameters.Properties
			if props["timeoutMs"].Type != "integer" {
				t.Errorf("host_exec.timeoutMs.Type = %q, want integer", props["timeoutMs"].Type)
			}
			if props["elevated"].Type != "boolean" {
				t.Errorf("host_exec.elevated.Type = %q, want boolean", props["elevated"].Type)
			}
			if props["secretEnv"].Type != "object" {
				t.Errorf("host_exec.secretEnv.Type = %q, want object", props["secretEnv"].Type)
			}
			if props["command"].Type != "string" {
				t.Errorf("host_exec.command.Type = %q, want string default", props["command"].Type)
			}
		case "schedule_task":
			props := d.Function.Parameters.Properties
			for _, k := range []string{"bindToCurrentThread", "createScheduledThread", "enabled"} {
				if props[k].Type != "boolean" {
					t.Errorf("schedule_task.%s.Type = %q, want boolean", k, props[k].Type)
				}
			}
			if props["prompt"].Type != "string" {
				t.Errorf("schedule_task.prompt.Type = %q, want string default", props["prompt"].Type)
			}
		default:
			t.Fatalf("unexpected def %q", d.Function.Name)
		}
	}
}
