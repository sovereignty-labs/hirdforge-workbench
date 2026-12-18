package main

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness/acpharness"
)

// The builtin harness manifests (D40). The operator's
// <dataDir>/harnesses/*.json add to them and override by id.
//
//go:embed harnesses/*.json
var builtinHarnessFS embed.FS

func builtinManifests() map[string][]byte {
	out := map[string][]byte{}
	entries, _ := fs.ReadDir(builtinHarnessFS, "harnesses")
	for _, e := range entries {
		if b, err := builtinHarnessFS.ReadFile("harnesses/" + e.Name()); err == nil {
			out[e.Name()] = b
		}
	}
	return out
}

// loadBuiltinHarnessManifests is the manifest source loadHarnesses uses.
// Tests pin it (var hook) to keep the registry host-independent — a dev box
// with real CLI harnesses installed would otherwise leak into chat tests via
// the Wave 3.5 smart first-run default.
var loadBuiltinHarnessManifests = builtinManifests

// loadHarnesses builds the registry: the native loop plus one ACP driver per
// manifest. Problems and overrides are events, never silent.
func (s *Server) loadHarnesses() {
	s.harnesses = map[string]harness.Harness{harness.NativeID: &nativeHarness{server: s}}
	// The OSS CLI adapters (Wave 1C): Codex CLI and Gemini CLI run as
	// subprocesses through their own event streams. A builtin manifest with
	// the same id (loaded below) overrides them, the same rule as every
	// other harness.
	s.harnesses[CodexHarnessID] = NewCodexHarness()
	s.harnesses[GeminiCLIHarnessID] = NewGeminiCLIHarness()
	res := harness.LoadManifests(loadBuiltinHarnessManifests(), filepath.Join(s.dataDir, "harnesses"))
	for _, err := range res.Problems {
		s.event("harness.manifest_problem", eventRefs{}, map[string]any{"error": err.Error()})
	}
	for _, id := range res.Overridden {
		s.event("harness.manifest_overridden", eventRefs{}, map[string]any{"harness": id})
	}
	for _, m := range res.Manifests {
		d := acpharness.New(m, filepath.Join(s.dataDir, "harness-state"), func(kind string, payload map[string]any) {
			s.event(kind, eventRefs{}, payload)
		})
		d.Confine = s.sandboxReady
		d.ExtraPorts = append([]uint16{}, s.cfg.SandboxExtraPorts...)
		s.harnesses[m.ID] = d
	}
}

// harnessFor is the harness a thread's turns run on. A thread whose
// harness is no longer installed (its manifest was removed) is a loud
// error, never a silent fall back to native.
func (s *Server) harnessFor(threadID string) (harness.Harness, error) {
	id := harness.NativeID
	if th, ok := s.store.GetThread(threadID); ok && th.HarnessID != "" {
		id = th.HarnessID
	}
	h, ok := s.harnesses[id]
	if !ok {
		return nil, errConflict("thread " + threadID + " runs on harness " + id + ", which is not installed")
	}
	return h, nil
}

// mcpForHarness lists the MCP servers a plugin harness may use: the ones
// the operator marked allow-unmanaged, which are the only MCP servers the
// native loop runs without a hold in unmanaged mode — the same consent.
func (s *Server) mcpForHarness() []harness.MCPServer {
	var out []harness.MCPServer
	for _, m := range s.store.ListMcpServers() {
		if !m.AllowUnmanaged {
			continue
		}
		hs := harness.MCPServer{Name: m.Name, Transport: m.Transport}
		if m.URL != nil {
			hs.URL = *m.URL
		}
		if m.Command != nil {
			hs.Command = *m.Command
		}
		out = append(out, hs)
	}
	return out
}

// GET /api/v1/harnesses: every harness with its probe. Probes run in
// parallel and are cached by each driver.
func (s *Server) handleListHarnesses(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	ids := make([]string, 0, len(s.harnesses))
	for id := range s.harnesses {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]harness.Info, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func(i int, h harness.Harness) {
			defer wg.Done()
			info, err := h.Probe(ctx)
			if err != nil {
				info = harness.Info{ID: h.ID(), Status: harness.StatusError, Error: err.Error()}
			}
			if h.ID() != harness.NativeID {
				s.stampSandbox(&info)
			}
			out[i] = info
		}(i, s.harnesses[id])
	}
	wg.Wait()
	// The guarantee is read from the store, so it is stamped after the probes
	// rather than inside them: one writer, and the store is never held while a
	// harness subprocess is starting.
	// P1-8 (Wave 3.6) + Wave 3.7: only harnesses that actually wire Workbench's
	// per-turn MCP bridge carry a real builtin tool count — native, ACP plugin
	// harnesses, and ossCLIHarness adapters that configure MCPArgs (codex-cli).
	// Direct ossCLIHarness adapters that do not wire the bridge yet (gemini-cli)
	// leave their count off instead of claiming tools they never receive.
	builtinToolCount := len(s.builtinWorkbenchToolNames(false))
	for i := range out {
		s.stampGuarantee(&out[i])
		out[i].UsesEndpoint = s.harnessUsesEndpoint(out[i].ID)
		if out[i].ID == harness.NativeID || s.harnessWiresMCPBridge(out[i].ID) {
			out[i].BuiltinMCPTools = builtinToolCount
		}
	}
	// Native first: it is the default.
	sort.SliceStable(out, func(a, b int) bool { return out[a].ID == harness.NativeID && out[b].ID != harness.NativeID })
	writeJSON(w, http.StatusOK, out)
}

// harnessWiresMCPBridge reports whether the named harness's turns actually wire
// Workbench's per-turn MCP bridge (ACP plugin harnesses via session/new
// mcpServers, and ossCLIHarness adapters whose driver sets MCPArgs such as
// codex-cli). Adapters without MCPArgs (gemini-cli) return false so their
// BuiltinMCPTools stays off (P1-8).
func (s *Server) harnessWiresMCPBridge(id string) bool {
	h, ok := s.harnesses[id]
	if !ok {
		return false
	}
	if _, isACP := h.(*acpharness.Harness); isACP {
		return true
	}
	if oss, isOSS := h.(*ossCLIHarness); isOSS {
		return oss.d.MCPArgs != nil
	}
	return false
}

// guaranteeWindow is how many of a harness's recent finished turns its
// guarantee is measured over (H4). A window, not all history: a harness that
// regressed starts showing that, and one that was fixed can earn its badge back.
const guaranteeWindow = 20

// stampGuarantee measures the promise Workbench can make about a harness's side
// effects from the turns it actually recorded, never from what a manifest
// claims. Weakest wins across the window: one effect that bypassed the gate
// outranks a hundred clean ones, so the badge is the worst thing this harness
// was recently caught doing.
//
// Evidence, per finished turn in the window:
//
//   - a durable harness.unrouted_effect event on the turn's session → reported,
//     and the scan stops there because nothing is weaker;
//   - otherwise the turn's recorded route (turns.harness_route): asked when the
//     harness asked and Workbench answered, routed when Workbench performed the
//     effect itself through TurnIO.Decide and its own client call;
//   - otherwise nothing: a turn with no gate evidence is skipped, not counted
//     as clean. A window of only such turns leaves the field off rather than
//     inventing a guarantee.
//
// The native loop is routed by construction — every effect it makes is a
// Workbench tool call behind Workbench's own policy — so it carries the badge
// before it has any turns.
func (s *Server) stampGuarantee(info *harness.Info) {
	if info.ID == harness.NativeID {
		info.Guarantee = harness.GuaranteeRouted
		return
	}
	for _, t := range s.store.ListRecentFinishedTurnsByHarness(info.ID, guaranteeWindow) {
		g := ""
		if t.SessionID != nil && s.store.HasEventKind(*t.SessionID, "harness.unrouted_effect") {
			g = harness.GuaranteeReported
		} else if t.HarnessRoute != nil {
			g = *t.HarnessRoute
		}
		if _, known := harness.GuaranteeRank[g]; !known {
			continue // no evidence, or a value this build does not know
		}
		if info.Guarantee == "" || harness.WeakerGuarantee(g, info.Guarantee) {
			info.Guarantee = g
		}
		if info.Guarantee == harness.GuaranteeReported {
			break // nothing weaker to find
		}
	}
}

// stampSandbox records whether plugin harnesses are confined. The probe
// does not know: availability is a property of this process's kernel.
func (s *Server) stampSandbox(info *harness.Info) {
	if s.sandboxReady {
		info.Sandbox = harness.SandboxActive
		return
	}
	info.Sandbox = harness.SandboxUnavailable
	if s.sandboxABI > 0 {
		info.SandboxNote = fmt.Sprintf("Landlock ABI %d cannot restrict network connects. Unmanaged only.", s.sandboxABI)
	}
}

// modelCatalog is the optional "this harness has its own model list" seam.
// The native loop does not implement it; its models are the endpoint's lanes.
type modelCatalog interface {
	Models(context.Context) ([]harness.ModelChoice, error)
}

// GET /api/v1/harnesses/{id}/models: the harness's own selector. Native
// answers an empty list (the composer keeps the endpoint lanes). A probe
// failure is a 400 that names the harness; the list is never invented.
func (s *Server) handleHarnessModels(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	h, ok := s.harnesses[id]
	if !ok {
		mapAPIError(w, errNotFound("harness "+id))
		return
	}
	cat, ok := h.(modelCatalog)
	if !ok {
		writeJSON(w, http.StatusOK, []harness.ModelChoice{})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	list, err := cat.Models(ctx)
	if err != nil {
		mapAPIError(w, errInvalid(fmt.Sprintf("harness %s model list: %s", id, err.Error())))
		return
	}
	if list == nil {
		list = []harness.ModelChoice{}
	}
	writeJSON(w, http.StatusOK, list)
}

// harnessUsesEndpoint reports whether the named harness routes through
// Workbench's LiteLLM endpoint (native, or an ACP harness whose manifest
// declares a model_prefix like OpenCode's "workbench/"). Harnesses that talk
// exclusively to their own provider API (Antigravity, Claude Code) return false.
func (s *Server) harnessUsesEndpoint(id string) bool {
	if id == "" || id == harness.NativeID {
		return true
	}
	h, ok := s.harnesses[id]
	if !ok {
		return false
	}
	if acpH, ok := h.(*acpharness.Harness); ok {
		return strings.TrimSpace(acpH.M.ModelPrefix) != ""
	}
	return false
}

// acceptModel is modelAllowed, plus a plugin harness's own ids. A bare lane
// and workbench/<lane> are accepted for harnesses that use the Workbench
// endpoint; any plugin harness's own model ids (with or without a "/" prefix,
// e.g. opencode/big-pickle, gemini-4-neon, opus) are checked against the
// harness's live model catalog.
func (s *Server) acceptModel(ctx context.Context, model string, th Thread, ep *resolvedEndpoint) error {
	if s.harnessUsesEndpoint(th.HarnessID) {
		if s.modelAllowed(model, ep) {
			return nil
		}
		if lane, ok := strings.CutPrefix(model, "workbench/"); ok && lane != "" && !strings.Contains(lane, "/") && s.modelAllowed(lane, ep) {
			return nil
		}
	}
	if th.HarnessID == "" || th.HarnessID == harness.NativeID {
		return errInvalid(s.modelNotAllowedMsg(model, ep))
	}
	h, ok := s.harnesses[th.HarnessID]
	if !ok {
		return errInvalid(s.modelNotAllowedMsg(model, ep))
	}
	cat, ok := h.(modelCatalog)
	if !ok {
		// Non-native CLI harnesses without a static/live model catalog (such as
		// codex-cli and gemini-cli) accept any non-empty model string and pass
		// it to the CLI verbatim rather than validating against
		// HIRDFORGE_WORKBENCH_MODELS or endpoint lanes.
		if strings.TrimSpace(model) != "" {
			return nil
		}
		return errInvalid("model must not be empty")
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	list, err := cat.Models(ctx)
	if err != nil {
		return errInvalid(fmt.Sprintf("model %q: harness %s model list failed: %s", model, th.HarnessID, err.Error()))
	}
	for _, m := range list {
		if m.Value == model {
			return nil
		}
	}
	return errInvalid(fmt.Sprintf("model %q is not offered by harness %s", model, th.HarnessID))
}

// recordHarnessTurn persists what a plugin harness reported: the resume
// reference on the thread (for the next turn), and the version, stop reason and
// effect route on the turn (the route is what H4's guarantee is measured from).
// A native turn carries only a stop reason, and only when its tool loop ended
// abnormally (the round cap, a repeated call): the turn then finished without
// an error, and the reason is what tells it from an ordinary finish. A store
// failure is an event; the turn's outcome is not changed by it.
func (s *Server) recordHarnessTurn(threadID, turnID, harnessID string, res harness.TurnResult) {
	if harnessID == harness.NativeID {
		if res.StopReason == "" || turnID == "" {
			return
		}
		if t, ok := s.store.GetTurn(turnID); ok {
			r := res.StopReason
			t.StopReason = &r
			if err := s.store.UpdateTurn(t); err != nil {
				s.event("harness.record_failed", eventRefs{threadID: threadID}, map[string]any{"error": err.Error(), "what": "turn"})
			}
		}
		return
	}
	if res.ResumeRef != "" {
		if th, ok := s.store.GetThread(threadID); ok && (th.HarnessSessionRef == nil || *th.HarnessSessionRef != res.ResumeRef) {
			ref := res.ResumeRef
			th.HarnessSessionRef = &ref
			if err := s.store.UpdateThread(th); err != nil {
				s.event("harness.record_failed", eventRefs{threadID: threadID}, map[string]any{"error": err.Error(), "what": "resume ref"})
			}
		}
	}
	if turnID == "" {
		return
	}
	if t, ok := s.store.GetTurn(turnID); ok {
		if res.Version != "" {
			v := res.Version
			t.HarnessVersion = &v
		}
		if res.StopReason != "" {
			r := res.StopReason
			t.StopReason = &r
		}
		if r := turnRoute(res.Effects); r != "" && t.HarnessRoute == nil {
			route := r
			t.HarnessRoute = &route
		}
		if err := s.store.UpdateTurn(t); err != nil {
			s.event("harness.record_failed", eventRefs{threadID: threadID}, map[string]any{"error": err.Error(), "what": "turn"})
		}
	}
}

// turnRoute is what one turn's recorded effects say about how they reached the
// client, in the same words the guarantee uses: asked when the harness asked and
// Workbench answered, routed when Workbench performed the effects through
// TurnIO.Decide and its own client calls. "" when the turn recorded neither — it
// made no effect, or its driver cannot tell — which is no evidence, not a clean
// turn. Unrouted effects are not a route: they are durable already, as a
// harness.unrouted_effect event and on the tool line, and they outrank both.
func turnRoute(e harness.TurnEffects) string {
	switch {
	case e.Asked > 0:
		return harness.GuaranteeAsked
	case e.Routed > 0:
		return harness.GuaranteeRouted
	default:
		return ""
	}
}
