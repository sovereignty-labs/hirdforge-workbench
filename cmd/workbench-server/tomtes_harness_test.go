package main

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
)

// catalogHarness stands in for an external provider-backed harness (the way
// antigravity / claude-code do in production): it does NOT route through
// Workbench's LiteLLM endpoint (no ModelPrefix, so harnessUsesEndpoint is
// false) and answers its own model catalog.
type catalogHarness struct {
	id      string
	catalog []harness.ModelChoice
}

func (f *catalogHarness) ID() string { return f.id }

func (f *catalogHarness) Probe(context.Context) (harness.Info, error) {
	return harness.Info{ID: f.id, Driver: "acp"}, nil
}

func (f *catalogHarness) Models(context.Context) ([]harness.ModelChoice, error) {
	return f.catalog, nil
}

func (f *catalogHarness) RunTurn(ctx context.Context, spec harness.TurnSpec, io harness.TurnIO) (harness.TurnResult, error) {
	io.Text("plugin reply")
	return harness.TurnResult{Final: "plugin reply " + spec.Prompt}, nil
}

func newCatalogHarness(id string, models ...string) *catalogHarness {
	h := &catalogHarness{id: id}
	for _, m := range models {
		h.catalog = append(h.catalog, harness.ModelChoice{Value: m, Name: m})
	}
	return h
}

func newExternalTomteHarness(t *testing.T) *tomteHarness {
	t.Helper()
	stub := newStubModel(t, 0, scriptedReply{content: "ok"})
	h := newTomteHarness(t, func(c *Config) {
		c.InferenceURL = stub.base()
		c.InferenceAPIKey = "test-key"
	})
	h.srv.harnesses["antigravity"] = newCatalogHarness("antigravity", "gemini-4-neon", "cyber-frost")
	return h
}

// TestTomteExternalHarnessLifecycle: a Tomte on an external (non-native,
// endpoint-less) harness accepts the harness's own models — and an empty model
// (the harness default) — and runs cleanly. This is the Kit QA bug: "models
// listed are all still the local ones" must never turn into "unknown model" or
// "no model configured" on antigravity.
func TestTomteExternalHarnessLifecycle(t *testing.T) {
	h := newExternalTomteHarness(t)

	// Create with an antigravity model: accepted, stored, and the backing
	// thread carries it as the model override.
	tm := h.createTomte(map[string]any{
		"name": "Agi", "role": "Planner", "harness": "antigravity", "model": "gemini-4-neon",
	})
	id, tid := str(tm, "id"), str(tm, "thread_id")
	if got := str(h.view(id), "harness"); got != "antigravity" {
		t.Fatalf("harness = %q, want antigravity", got)
	}
	th, ok := h.srv.store.GetThread(tid)
	if !ok {
		t.Fatal("backing thread missing")
	}
	if th.ModelOverride == nil || *th.ModelOverride != "gemini-4-neon" {
		t.Fatalf("thread model override = %v, want gemini-4-neon", th.ModelOverride)
	}

	// Run with the harness model: the turn resolves without an endpoint and
	// the external harness answers.
	code, body := h.obj(http.MethodPost, "/api/v1/tomtes/"+id+"/run", map[string]any{"prompt": "plan the release"})
	if code != http.StatusAccepted {
		t.Fatalf("run with harness model = %d %v", code, body)
	}
	waitTerminal(t, h.testServer, str(body, "session_id"))
	turns := h.srv.store.ListTurns(tid)
	if len(turns) == 0 || turns[len(turns)-1].Model != "gemini-4-neon" {
		t.Fatalf("turn models = %v, want the last turn on gemini-4-neon", turns)
	}

	// Update the model to the harness's second choice: still accepted.
	code, body = h.obj(http.MethodPatch, "/api/v1/tomtes/"+id, map[string]any{"model": "cyber-frost"})
	if code != http.StatusOK {
		t.Fatalf("update model = %d %v", code, body)
	}
	if got := str(h.view(id), "model"); got != "cyber-frost" {
		t.Fatalf("model after update = %q, want cyber-frost", got)
	}

	// A model the harness does not offer is a loud 400, not a silent fallback.
	if code, body = h.obj(http.MethodPatch, "/api/v1/tomtes/"+id, map[string]any{"model": "swarm1"}); code != http.StatusBadRequest || !strings.Contains(str(body, "error"), "not offered by harness antigravity") {
		t.Fatalf("foreign model = %d %v, want 400 naming the harness catalog", code, body)
	}
	if code, body = h.obj(http.MethodPatch, "/api/v1/tomtes/"+id, map[string]any{"model": "cyber-frost"}); code != http.StatusOK {
		t.Fatalf("restore model = %d %v", code, body)
	}

	// Update to an empty model: the thread's override drops and the run falls
	// back to the harness's own default (no "no model configured" 400).
	code, body = h.obj(http.MethodPatch, "/api/v1/tomtes/"+id, map[string]any{"model": ""})
	if code != http.StatusOK {
		t.Fatalf("clear model = %d %v", code, body)
	}
	th, _ = h.srv.store.GetThread(tid)
	if th.ModelOverride != nil {
		t.Fatalf("cleared model left override = %q", *th.ModelOverride)
	}
	code, body = h.obj(http.MethodPost, "/api/v1/tomtes/"+id+"/run", nil)
	if code != http.StatusAccepted {
		t.Fatalf("run on harness default = %d %v", code, body)
	}

	// Create with no model at all: accepted; the harness picks its default.
	tm2 := h.createTomte(map[string]any{"name": "Agi2", "role": "Planner", "harness": "antigravity"})
	if str(tm2, "model") != "" {
		t.Fatalf("model = %q, want empty", str(tm2, "model"))
	}
	code, body = h.obj(http.MethodPost, "/api/v1/tomtes/"+str(tm2, "id")+"/run", nil)
	if code != http.StatusAccepted {
		t.Fatalf("run on default model = %d %v", code, body)
	}
}

// TestTomteExternalHarnessEndpointRefused: pinning a local endpoint on an
// external harness is not refused at write time (the harness simply ignores
// it), but the run still resolves through the harness's own API — proving the
// endpoint pin cannot hijack an antigravity Tomte's model.
func TestTomteExternalHarnessRunHasNoModelResolutionError(t *testing.T) {
	h := newExternalTomteHarness(t)
	// A Tomte whose harness is switched from native (with a local model) to
	// antigravity in one update: the model is checked against antigravity's
	// catalog, so a stale local model is refused — and the refusal names the
	// harness.
	tm := h.createTomte(map[string]any{"name": "Switch", "role": "r", "model": "qwen"})
	id := str(tm, "id")
	code, body := h.obj(http.MethodPatch, "/api/v1/tomtes/"+id, map[string]any{
		"harness": "antigravity", "model": "qwen",
	})
	if code != http.StatusBadRequest || !strings.Contains(str(body, "error"), "not offered by harness antigravity") {
		t.Fatalf("harness switch with stale local model = %d %v", code, body)
	}
	// Clearing the model alongside the switch works: the harness default takes
	// over and the run is clean.
	code, body = h.obj(http.MethodPatch, "/api/v1/tomtes/"+id, map[string]any{
		"harness": "antigravity", "model": "",
	})
	if code != http.StatusOK {
		t.Fatalf("harness switch with cleared model = %d %v", code, body)
	}
	if code, body = h.obj(http.MethodPost, "/api/v1/tomtes/"+id+"/run", nil); code != http.StatusAccepted {
		t.Fatalf("run after switch = %d %v", code, body)
	}
	waitTerminal(t, h.testServer, str(body, "session_id"))

	// Switching harness WITHOUT passing model in the PATCH also clears the
	// stale local model on both the Tomte row and its backing thread.
	tm2 := h.createTomte(map[string]any{"name": "SwitchImplicit", "role": "r", "model": "qwen"})
	id2, tid2 := str(tm2, "id"), str(tm2, "thread_id")
	code, body = h.obj(http.MethodPatch, "/api/v1/tomtes/"+id2, map[string]any{
		"harness": "antigravity",
	})
	if code != http.StatusOK {
		t.Fatalf("implicit harness switch = %d %v", code, body)
	}
	if got := str(body, "model"); got != "" {
		t.Fatalf("tomte model after implicit harness switch = %q, want empty", got)
	}
	if th2, ok := h.srv.store.GetThread(tid2); !ok || th2.ModelOverride != nil {
		t.Fatalf("backing thread model_override after implicit switch = %v, want nil", th2.ModelOverride)
	}
	if code, body = h.obj(http.MethodPost, "/api/v1/tomtes/"+id2+"/run", nil); code != http.StatusAccepted {
		t.Fatalf("run after implicit switch = %d %v", code, body)
	}
}
