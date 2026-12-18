package agent

import (
	"encoding/json"
	"testing"

	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// TestSystemPromptPrefixDeterminism pins the KV-cache prefix stability (H1-B):
// the system prompt assembled from identical deps must be byte-identical
// across repeated builds — no timestamps, no random IDs, and no non-
// deterministic map iteration can leak into messages[0]. The peers block is
// included because it is the one map-derived input (buildPeerSystemBlock must
// sort its names).
func TestSystemPromptPrefixDeterminism(t *testing.T) {
	deps := Deps{
		Soul:          "You are a coding agent.",
		ModelTemplate: "A tool call is how you perceive the code.",
		Peers: map[string]string{
			"zebra": "overflow lane",
			"alpha": "integration lane",
			"mango": "docs lane",
		},
		PeerRoles: map[string]string{
			"zebra": "overflow lane",
			"alpha": "integration lane",
			"mango": "docs lane",
		},
		Procedure: "none",
	}
	var first string
	for i := 0; i < 20; i++ {
		got := buildSystemContentForTest(deps)
		if first == "" {
			first = got
			continue
		}
		if got != first {
			t.Fatalf("system prompt differs on iteration %d:\nfirst=%q\ngot=%q", i, first, got)
		}
	}
}

// buildSystemContentForTest mirrors the processor's systemContent assembly for
// the inputs a Workbench turn carries (soul + model template + peers block +
// procedure), so the determinism test exercises the same code path shape.
func buildSystemContentForTest(deps Deps) string {
	systemContent := deps.Soul
	if tmpl := trimRightNl(deps.ModelTemplate); tmpl != "" {
		systemContent = tmpl + "\n\n" + systemContent
	}
	if procedure := SelectProcedure(deps.Procedure, nil); procedure != "" {
		systemContent += "\n\n" + procedure
	}
	if peersBlock := buildPeerSystemBlock(deps.Peers, deps.PeerRoles); peersBlock != "" {
		systemContent += "\n\n" + peersBlock
	}
	return systemContent
}

func trimRightNl(s string) string {
	for len(s) > 0 && s[len(s)-1] == '\n' {
		s = s[:len(s)-1]
	}
	return s
}

// TestToolDefsDeterminism pins buildToolDefs' deterministic ordering (H1-B):
// repeated builds over the same registry must produce byte-identical JSON,
// and the defs must be sorted by tool name. The server's toolDefsFor (which
// toolDefsFor mirrors) is pinned by the same property in cmd/workbench-server.
func TestToolDefsDeterminism(t *testing.T) {
	reg := toolpkg.NewRegistry()
	reg.Register(stubTool{name: "zeta"})
	reg.Register(stubTool{name: "alpha"})
	reg.Register(stubTool{name: "mid"})
	var firstJSON string
	for i := 0; i < 20; i++ {
		defs := buildToolDefs(reg)
		for j := 1; j < len(defs); j++ {
			if defs[j-1].Function.Name > defs[j].Function.Name {
				t.Fatalf("tool defs not sorted by name at %d: %q > %q", j, defs[j-1].Function.Name, defs[j].Function.Name)
			}
		}
		b, err := json.Marshal(defs)
		if err != nil {
			t.Fatalf("marshal defs: %v", err)
		}
		if i == 0 {
			firstJSON = string(b)
			continue
		}
		if string(b) != firstJSON {
			t.Fatalf("tool defs JSON differs on iteration %d", i)
		}
	}
}

type stubTool struct{ name string }

func (t stubTool) Name() string        { return t.name }
func (t stubTool) Description() string { return "stub " + t.name }
func (t stubTool) Parameters() map[string]string {
	return map[string]string{"z": "z desc", "a": "a desc"}
}
func (t stubTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	return toolpkg.ToolResult{Output: "ok"}
}
