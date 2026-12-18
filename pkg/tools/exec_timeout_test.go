package tools

import (
	"strings"
	"testing"
	"time"
)

// The 30s default timeout must stay the default when no timeout_sec override
// is passed: NewExecTool pins it, and Execute bounds the call by it.
func TestExecDefaultTimeoutIsUnchanged(t *testing.T) {
	tool := NewExecTool()
	if tool.Timeout != 30*time.Second {
		t.Fatalf("NewExecTool().Timeout = %s, want 30s", tool.Timeout)
	}
	if !strings.Contains(tool.Description(), "timeout_sec") {
		t.Errorf("description must expose timeout_sec: %q", tool.Description())
	}
	// description_test.go phrases must survive the addition.
	for _, phrase := range []string{"head+tail elided", "prefer the dedicated tools"} {
		if !strings.Contains(tool.Description(), phrase) {
			t.Errorf("description missing %q: %q", phrase, tool.Description())
		}
	}
	if _, ok := tool.Parameters()["timeout_sec"]; ok {
		t.Errorf("Parameters() must not mark timeout_sec required: %+v", tool.Parameters())
	}
	if tool.OptionalParameters()["timeout_sec"] == "" {
		t.Errorf("OptionalParameters() must advertise timeout_sec: %+v", tool.OptionalParameters())
	}
	if s := tool.ParameterSchemas()["timeout_sec"]; s.Type != "integer" {
		t.Errorf("ParameterSchemas()[timeout_sec] = %+v, want integer", s)
	}
	if _, ok := tool.Parameters()["command"]; !ok {
		t.Errorf("Parameters() must keep command: %+v", tool.Parameters())
	}
}

// A valid timeout_sec override bounds the call: a 1s override kills a 3s
// sleep long before the tool's long default would.
func TestExecTimeoutOverrideBoundsTheCall(t *testing.T) {
	tool := &ExecTool{Timeout: 60 * time.Second, WorkDir: t.TempDir()}
	start := time.Now()
	res := tool.Execute(map[string]interface{}{
		"command":     "sleep 3; echo done",
		"timeout_sec": 1,
	})
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("a 1s override took %s to return", took)
	}
	if res.Error == "" || !strings.Contains(res.Error, "timed out after 1s") {
		t.Fatalf("error = %q, want a 1s timeout", res.Error)
	}
	if !strings.Contains(res.Error, "pass timeout_sec up to 600") {
		t.Errorf("timeout error missing the coaching hint: %q", res.Error)
	}
	if !strings.Contains(res.Output, "[exit:124") {
		t.Errorf("timed-out output should report exit 124: %q", res.Output)
	}
}

// Every accepted spelling of the override resolves identically.
func TestExecTimeoutOverrideAliases(t *testing.T) {
	for _, key := range []string{"timeout_sec", "timeoutSec", "timeout_s"} {
		tool := &ExecTool{Timeout: 60 * time.Second, WorkDir: t.TempDir()}
		res := tool.Execute(map[string]interface{}{
			"command": "sleep 3",
			key:       1,
		})
		if res.Error == "" || !strings.Contains(res.Error, "timed out") {
			t.Errorf("%s: error = %q, want a timeout", key, res.Error)
		}
	}
	// A string-valued number (what some model wire formats send) works too.
	tool := &ExecTool{Timeout: 60 * time.Second, WorkDir: t.TempDir()}
	res := tool.Execute(map[string]interface{}{
		"command":     "sleep 3",
		"timeout_sec": "1",
	})
	if res.Error == "" || !strings.Contains(res.Error, "timed out") {
		t.Errorf("string override: error = %q, want a timeout", res.Error)
	}
}

// Out-of-range and malformed overrides are validation errors, not clamps, and
// the command is never run.
func TestExecTimeoutOverrideValidation(t *testing.T) {
	for _, bad := range []interface{}{0, -1, 601, 0.5, "abc", "", true} {
		tool := &ExecTool{Timeout: 30 * time.Second, WorkDir: t.TempDir()}
		res := tool.Execute(map[string]interface{}{
			"command":     "echo SHOULD-NOT-RUN",
			"timeout_sec": bad,
		})
		if res.Error == "" {
			t.Fatalf("timeout_sec=%v: expected a validation error, got output %q", bad, res.Output)
		}
		if strings.Contains(res.Output, "SHOULD-NOT-RUN") {
			t.Fatalf("timeout_sec=%v: command ran despite invalid override", bad)
		}
	}
	// Boundary values are accepted.
	for _, good := range []interface{}{1, 600} {
		tool := &ExecTool{Timeout: 5 * time.Second, WorkDir: t.TempDir()}
		res := tool.Execute(map[string]interface{}{
			"command":     "echo ok",
			"timeout_sec": good,
		})
		if res.Error != "" {
			t.Errorf("timeout_sec=%v: unexpected error %q", good, res.Error)
		}
	}
}

// With no override, the tool's own Timeout bounds the call and the error
// still carries the coaching hint (wording change is additive: existing tests
// only match the "timed out" substring).
func TestExecTimeoutDefaultErrorCarriesHint(t *testing.T) {
	tool := &ExecTool{Timeout: 1 * time.Second, WorkDir: t.TempDir()}
	res := tool.Execute(map[string]interface{}{"command": "sleep 5"})
	if !strings.Contains(res.Error, "timed out") {
		t.Fatalf("error = %q, want a timeout", res.Error)
	}
	if !strings.Contains(res.Error, "pass timeout_sec up to 600") {
		t.Errorf("timeout error missing the coaching hint: %q", res.Error)
	}
}

// The pure parser: absent means the default; present must be 1..600.
func TestExecTimeoutOverrideParse(t *testing.T) {
	d, ok, err := execTimeoutOverride(map[string]interface{}{"command": "x"})
	if ok || err != nil || d != 0 {
		t.Fatalf("absent override: (%v, %v, %v), want (0, false, nil)", d, ok, err)
	}
	// JSON null is treated as absent, not as an error.
	if _, ok, err := execTimeoutOverride(map[string]interface{}{"timeout_sec": nil}); ok || err != nil {
		t.Fatalf("null override: (%v, %v), want (false, nil)", ok, err)
	}
	for _, in := range []float64{1, 30.5, 600} {
		d, ok, err := execTimeoutOverride(map[string]interface{}{"timeout_sec": in})
		if !ok || err != nil || d != time.Duration(in*float64(time.Second)) {
			t.Errorf("override %v: (%v, %v, %v)", in, d, ok, err)
		}
	}
	for _, in := range []float64{0, -1, 601} {
		if _, ok, err := execTimeoutOverride(map[string]interface{}{"timeout_sec": in}); ok || err == nil {
			t.Errorf("override %v: expected validation error, got (%v, %v)", in, ok, err)
		}
	}
}
