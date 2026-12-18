package acp

import (
	"encoding/json"
	"strings"
	"testing"
)

const antigravityInit = `{
  "protocolVersion": 1,
  "agentCapabilities": {
    "loadSession": true,
    "promptCapabilities": {"image": true},
    "mcpCapabilities": {"http": true},
    "sessionCapabilities": {"resume": {}, "fork": {}},
    "_meta": {"antigravity": {"tier": true, "autoReview": {"mode": "auto", "rules": ["exec"]}}}
  },
  "agentInfo": {"name": "antigravity", "version": "1.2.3"},
  "_meta": {"steering": {"supported": true}}
}`

func TestInitializeResultRoundTripKeepsCapabilityMeta(t *testing.T) {
	var res InitializeResult
	if err := json.Unmarshal([]byte(antigravityInit), &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	c := res.AgentCapabilities
	if !c.LoadSession || !c.CanResume() || !c.CanFork() {
		t.Fatalf("capabilities = %+v", c)
	}
	if _, ok := c.SessionCapabilities["fork"]; !ok {
		t.Fatalf("sessionCapabilities lost fork: %v", c.SessionCapabilities)
	}
	if c.Meta == nil {
		t.Fatal("agentCapabilities._meta was not preserved")
	}
	ag, ok := c.Meta["antigravity"].(map[string]any)
	if !ok {
		t.Fatalf("agentCapabilities._meta.antigravity = %#v", c.Meta["antigravity"])
	}
	if ag["tier"] != true {
		t.Fatalf("antigravity.tier = %#v", ag["tier"])
	}
	ar, ok := ag["autoReview"].(map[string]any)
	if !ok || ar["mode"] != "auto" {
		t.Fatalf("antigravity.autoReview = %#v", ag["autoReview"])
	}
	if !c.SupportsAutoReview() {
		t.Fatal("SupportsAutoReview = false on an advertised autoReview object")
	}
	if !res.SupportsSteering() {
		t.Fatal("top-level _meta.steering lost")
	}

	// Re-encode: _meta and the fork capability survive the round trip.
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	out := string(raw)
	for _, want := range []string{`"_meta"`, `"antigravity"`, `"autoReview"`, `"fork"`, `"resume"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("round trip lost %s: %s", want, out)
		}
	}
	var again InitializeResult
	if err := json.Unmarshal(raw, &again); err != nil {
		t.Fatalf("re-unmarshal: %v", err)
	}
	if !again.AgentCapabilities.CanFork() || !again.AgentCapabilities.SupportsAutoReview() {
		t.Fatalf("round-tripped capabilities = %+v", again.AgentCapabilities)
	}
}

func TestCanFork(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{"fork advertised", `{"sessionCapabilities":{"fork":{}}}`, true},
		{"fork with payload", `{"sessionCapabilities":{"fork":{"nested":true}}}`, true},
		{"resume only", `{"sessionCapabilities":{"resume":{}}}`, false},
		{"absent", `{}`, false},
	}
	for _, tc := range cases {
		var c AgentCapabilities
		if err := json.Unmarshal([]byte(tc.raw), &c); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := c.CanFork(); got != tc.want {
			t.Fatalf("%s: CanFork = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSupportsAutoReview(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{"object", `{"_meta":{"antigravity":{"autoReview":{"mode":"auto"}}}}`, true},
		{"bool true", `{"_meta":{"antigravity":{"autoReview":true}}}`, true},
		{"bool false", `{"_meta":{"antigravity":{"autoReview":false}}}`, false},
		{"empty object", `{"_meta":{"antigravity":{"autoReview":{}}}}`, false},
		{"string", `{"_meta":{"antigravity":{"autoReview":"on"}}}`, false},
		{"null", `{"_meta":{"antigravity":{"autoReview":null}}}`, false},
		{"no antigravity", `{"_meta":{"other":{"autoReview":{"mode":"auto"}}}}`, false},
		{"no meta", `{}`, false},
	}
	for _, tc := range cases {
		var c AgentCapabilities
		if err := json.Unmarshal([]byte(tc.raw), &c); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := c.SupportsAutoReview(); got != tc.want {
			t.Fatalf("%s: SupportsAutoReview = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestForkSessionParamsRoundTrip(t *testing.T) {
	p := ForkSessionParams{
		SessionID:  "ses_parent",
		Cwd:        "/work/tree",
		MCPServers: []MCPServer{{Type: "http", Name: "workbench", URL: "http://127.0.0.1:9/mcp", Headers: []HTTPHeader{{Name: "X", Value: "y"}}}},
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	out := string(raw)
	for _, want := range []string{`"sessionId":"ses_parent"`, `"cwd":"/work/tree"`, `"mcpServers":[{`, `"type":"http"`, `"url":"http://127.0.0.1:9/mcp"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("fork params json missing %s: %s", want, out)
		}
	}
	var back ForkSessionParams
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.SessionID != p.SessionID || back.Cwd != p.Cwd || len(back.MCPServers) != 1 || back.MCPServers[0].URL != p.MCPServers[0].URL {
		t.Fatalf("round trip = %+v", back)
	}
	// An agent that decodes the same body as resume sees the same fields.
	var asResume ResumeSessionParams
	if err := json.Unmarshal(raw, &asResume); err != nil {
		t.Fatalf("resume-shape unmarshal: %v", err)
	}
	if asResume.SessionID != "ses_parent" || asResume.Cwd != "/work/tree" {
		t.Fatalf("resume shape = %+v", asResume)
	}
}

func TestMethodSessionForkConstant(t *testing.T) {
	if MethodSessionFork != "session/fork" {
		t.Fatalf("MethodSessionFork = %q", MethodSessionFork)
	}
}

func TestRequestPermissionParamsMeta(t *testing.T) {
	body := `{"sessionId":"s","toolCall":{"toolCallId":"t1","kind":"execute","_meta":{"antigravity":{"autoReview":{"mode":"auto"}}}},"options":[{"optionId":"once","name":"Allow","kind":"allow_once"}],"_meta":{"antigravity":{"autoReview":{"tier":"review"}}}}`
	var p RequestPermissionParams
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if p.Meta == nil {
		t.Fatal("RequestPermissionParams._meta lost")
	}
	if got := ExtractAutoReview(p.Meta); got == nil || got["tier"] != "review" {
		t.Fatalf("top-level _meta autoReview = %#v", got)
	}
	if got := ExtractAutoReview(p.ToolCall.Meta); got == nil || got["mode"] != "auto" {
		t.Fatalf("toolCall._meta autoReview = %#v", got)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"_meta"`) {
		t.Fatalf("permission round trip lost _meta: %s", raw)
	}
	// Absent _meta omits the key rather than sending null.
	raw, _ = json.Marshal(RequestPermissionParams{SessionID: "s"})
	if strings.Contains(string(raw), "_meta") {
		t.Fatalf("empty _meta must be omitted: %s", raw)
	}
}

func TestExtractAutoReview(t *testing.T) {
	if got := ExtractAutoReview(nil); got != nil {
		t.Fatalf("nil meta = %#v", got)
	}
	if got := ExtractAutoReview(map[string]any{}); got != nil {
		t.Fatalf("empty meta = %#v", got)
	}
	if got := ExtractAutoReview(map[string]any{"antigravity": "nope"}); got != nil {
		t.Fatalf("non-map antigravity = %#v", got)
	}
	if got := ExtractAutoReview(map[string]any{"antigravity": map[string]any{}}); got != nil {
		t.Fatalf("missing autoReview = %#v", got)
	}
	for _, v := range []any{true, false, "auto", nil, 1.0, []any{1}} {
		if got := ExtractAutoReview(map[string]any{"antigravity": map[string]any{"autoReview": v}}); got != nil {
			t.Fatalf("non-map autoReview %#v = %#v", v, got)
		}
	}
	if got := ExtractAutoReview(map[string]any{"antigravity": map[string]any{"autoReview": map[string]any{}}}); got != nil {
		t.Fatalf("empty autoReview map = %#v", got)
	}

	inner := map[string]any{"mode": "auto", "nested": map[string]any{"k": "v"}}
	got := ExtractAutoReview(map[string]any{"antigravity": map[string]any{"autoReview": inner}})
	if got == nil || got["mode"] != "auto" {
		t.Fatalf("present autoReview = %#v", got)
	}
	// Shallow copy: the nested value travels, and mutating the copy cannot
	// reach the shared map.
	if _, ok := got["nested"]; !ok {
		t.Fatal("the copy must still carry the nested value (shallow copy)")
	}
	got["mode"] = "mutated"
	delete(got, "nested")
	if inner["mode"] != "auto" || inner["nested"] == nil {
		t.Fatalf("the source map was mutated: %#v", inner)
	}
	same := ExtractAutoReview(map[string]any{"antigravity": map[string]any{"autoReview": inner}})
	if same == nil || same["mode"] != "auto" {
		t.Fatalf("second extraction = %#v", same)
	}
	same["mode"] = "x"
	if inner["mode"] != "auto" {
		t.Fatal("second copy aliased the source map")
	}
}
