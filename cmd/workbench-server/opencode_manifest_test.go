package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
)

func TestBuiltinOpenCodeManifestKeepsAskAndLoadsInstructions(t *testing.T) {
	raw := builtinManifests()["opencode.json"]
	if len(raw) == 0 {
		t.Fatal("builtin opencode.json is missing")
	}
	m, err := harness.ParseManifest(raw, "opencode.json")
	if err != nil {
		t.Fatal(err)
	}
	env, _, err := m.Render(harness.Vars{
		"state_dir":         "/data/harness-state/opencode",
		"model":             "worker",
		"endpoint.base_url": "http://127.0.0.1:4000/v1",
		"endpoint.api_key":  "sekret",
	})
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if k != "OPENCODE_CONFIG_CONTENT" {
			continue
		}
		if err := json.Unmarshal([]byte(v), &cfg); err != nil {
			t.Fatal(err)
		}
	}
	if cfg == nil {
		t.Fatal("OPENCODE_CONFIG_CONTENT was not rendered")
	}
	list, _ := cfg["instructions"].([]any)
	if len(list) != 1 || list[0] != "/data/harness-state/opencode/workbench.md" {
		t.Fatalf("instructions = %v", cfg["instructions"])
	}
	perm, _ := cfg["permission"].(map[string]any)
	for _, key := range []string{"edit", "bash", "webfetch", "external_directory"} {
		if perm[key] != "ask" {
			t.Fatalf("permission.%s = %v, want ask", key, perm[key])
		}
	}
	if strings.Join(m.Sandbox.ExtraRead, ",") != "~/.local/share/opencode,~/.config/opencode,/proc" {
		t.Fatalf("extra_read = %v", m.Sandbox.ExtraRead)
	}
	if len(m.Sandbox.ExtraWrite) != 1 || m.Sandbox.ExtraWrite[0] != "~/.local/share/opencode" {
		t.Fatalf("extra_write = %v", m.Sandbox.ExtraWrite)
	}
	if !m.Sandbox.AllowEphemeralTCP {
		t.Fatal("allow_ephemeral_tcp = false, want true")
	}
}
