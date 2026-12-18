// Wave 3.5 Fix PR A: smart first-run harness default for chat and project
// threads. The default is applied at the bare creation entrypoints
// (createChat / createThread), never inside applyHarnessChoice — its pure
// contract is "empty id means native".
package main

import (
	"context"
	"testing"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// probeHarness probes with a settable status so the smart default's readiness
// check can be exercised without a real CLI install. reauthMode and
// authConfigured model the sign-in gate (ci / e2e: installed-but-
// unauthenticated CLI harnesses must never become the auto default).
type probeHarness struct {
	id             string
	status         string
	reauthMode     string
	authConfigured bool
}

func (h *probeHarness) ID() string { return h.id }

func (h *probeHarness) Probe(context.Context) (harness.Info, error) {
	return harness.Info{
		ID:             h.id,
		Status:         h.status,
		ReauthMode:     h.reauthMode,
		AuthConfigured: h.authConfigured,
	}, nil
}

func (h *probeHarness) RunTurn(context.Context, harness.TurnSpec, harness.TurnIO) (harness.TurnResult, error) {
	return harness.TurnResult{}, nil
}

// --- pure contract: applyHarnessChoice itself -------------------------------

func TestApplyHarnessChoiceEmptyAlwaysNative(t *testing.T) {
	// The pure contract: even with a ready CLI harness and zero endpoints,
	// an empty id means native. The smart default lives in createChat /
	// createThread, which can see the request's model and endpoint pins.
	h := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-1")
	if len(h.srv.store.ListEndpoints()) != 0 {
		t.Fatal("test server must start without endpoints")
	}
	h.srv.harnesses["codex-cli"] = &probeHarness{id: "codex-cli", status: "ready", authConfigured: true}

	th := Thread{}
	if err := h.srv.applyHarnessChoice(&th, ""); err != nil {
		t.Fatal(err)
	}
	if th.HarnessID != "native" {
		t.Fatalf("empty id must mean native in applyHarnessChoice, got %q", th.HarnessID)
	}

	th2 := Thread{}
	if err := h.srv.applyHarnessChoice(&th2, "native"); err != nil {
		t.Fatal(err)
	}
	if th2.HarnessID != "native" {
		t.Fatalf("explicit native must stay native, got %q", th2.HarnessID)
	}
}

func TestApplyHarnessChoiceUnknownHarnessRefused(t *testing.T) {
	h := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-2")
	th := Thread{}
	if err := h.srv.applyHarnessChoice(&th, "no-such-harness"); err == nil {
		t.Fatal("an unknown harness must be refused")
	}
}

// --- createChat entrypoint ----------------------------------------------------

func TestChatCreateEmptyHarnessPrefersReadyCLIHarnessWithoutEndpoints(t *testing.T) {
	h := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-3")
	if len(h.srv.store.ListEndpoints()) != 0 {
		t.Fatal("test server must start without endpoints")
	}
	h.srv.harnesses["codex-cli"] = &probeHarness{id: "codex-cli", status: "ready", authConfigured: true}

	th, err := h.srv.createChat(context.Background(), createChatRequest{Title: "bare"})
	if err != nil {
		t.Fatal(err)
	}
	if th.HarnessID != "codex-cli" {
		t.Fatalf("a bare chat must default to the ready CLI harness, got %q", th.HarnessID)
	}
	if th.AccessMode != modeUnmanaged {
		t.Fatalf("a CLI harness default must start unmanaged, got %q", th.AccessMode)
	}
}

func TestChatCreateModelOverrideKeepsNative(t *testing.T) {
	// ci / e2e edge case: a chat that names a model (or pins an endpoint)
	// but omits harness_id must keep native even when a CLI harness is ready
	// and no endpoints exist — claude-code does not offer "qwen", so an
	// auto-switch would fail the turn later.
	h := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-4")
	h.srv.harnesses["claude-code"] = &probeHarness{id: "claude-code", status: "ready", authConfigured: true}

	th, err := h.srv.createChat(context.Background(), createChatRequest{Title: "modelled", ModelOverride: "qwen"})
	if err != nil {
		t.Fatal(err)
	}
	if th.HarnessID != "native" {
		t.Fatalf("a model override must keep native, got %q", th.HarnessID)
	}

	// A not-ready CLI harness never becomes the default either.
	h2 := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-4B")
	h2.srv.harnesses["codex-cli"] = &probeHarness{id: "codex-cli", status: "not_installed"}
	th2, err := h2.srv.createChat(context.Background(), createChatRequest{Title: "bare"})
	if err != nil {
		t.Fatal(err)
	}
	if th2.HarnessID != "native" {
		t.Fatalf("a not-ready CLI harness must not become the default, got %q", th2.HarnessID)
	}
}

func TestChatCreateExplicitNativeKeepsNative(t *testing.T) {
	h := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-5")
	h.srv.harnesses["codex-cli"] = &probeHarness{id: "codex-cli", status: "ready", authConfigured: true}

	th, err := h.srv.createChat(context.Background(), createChatRequest{Title: "explicit", HarnessID: "native"})
	if err != nil {
		t.Fatal(err)
	}
	if th.HarnessID != "native" {
		t.Fatalf("an explicit native must stay native, got %q", th.HarnessID)
	}
}

func TestChatCreateConfiguredEndpointKeepsNative(t *testing.T) {
	// An endpoint pin is validated by createChat itself; the smart default
	// must not preempt it.
	h := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-6")
	ep, err := h.srv.store.CreateEndpoint(storepkg.InferenceEndpoint{Name: "ep", BaseURL: "http://127.0.0.1:9"})
	if err != nil {
		t.Fatal(err)
	}
	h.srv.harnesses["codex-cli"] = &probeHarness{id: "codex-cli", status: "ready", authConfigured: true}

	th, err := h.srv.createChat(context.Background(), createChatRequest{Title: "pinned", EndpointID: ep.ID})
	if err != nil {
		t.Fatal(err)
	}
	if th.HarnessID != "native" {
		t.Fatalf("an endpoint pin must keep native, got %q", th.HarnessID)
	}
	if th.EndpointID == nil || *th.EndpointID != ep.ID {
		t.Fatalf("endpoint pin must survive, got %v", th.EndpointID)
	}
}

func TestChatCreateEndpointConfiguredKeepsNative(t *testing.T) {
	// A usable (non-archived, cleanly probed with >= 1 model) endpoint row
	// keeps native default even without an explicit endpoint pin on the request.
	h := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-7")
	ep, err := h.srv.store.CreateEndpoint(storepkg.InferenceEndpoint{Name: "ep", BaseURL: "http://127.0.0.1:9"})
	if err != nil {
		t.Fatal(err)
	}
	h.srv.probeMu.Lock()
	h.srv.probes[agentInferenceBase(ep.BaseURL)] = probeResult{Models: []string{"qwen"}}
	h.srv.probeMu.Unlock()
	h.srv.harnesses["codex-cli"] = &probeHarness{id: "codex-cli", status: "ready", authConfigured: true}

	th, err := h.srv.createChat(context.Background(), createChatRequest{Title: "bare"})
	if err != nil {
		t.Fatal(err)
	}
	if th.HarnessID != "native" {
		t.Fatalf("a usable configured endpoint must keep native default, got %q", th.HarnessID)
	}
}

func TestChatCreateEnvInferenceURLKeepsNative(t *testing.T) {
	h := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-8")
	h.srv.cfg.InferenceURL = "http://litellm.example:4000"
	h.srv.harnesses["codex-cli"] = &probeHarness{id: "codex-cli", status: "ready", authConfigured: true}

	th, err := h.srv.createChat(context.Background(), createChatRequest{Title: "bare"})
	if err != nil {
		t.Fatal(err)
	}
	if th.HarnessID != "native" {
		t.Fatalf("a configured inference URL must keep native default, got %q", th.HarnessID)
	}
}

// --- createThread entrypoint --------------------------------------------------

func TestThreadCreateEmptyHarnessPrefersReadyCLIHarness(t *testing.T) {
	h := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-9")
	repo := newCommittedRepo(t)
	proj, err := h.srv.openProject(context.Background(), createProjectRequest{Path: repo, Name: "target"})
	if err != nil {
		t.Fatal(err)
	}
	h.srv.harnesses["codex-cli"] = &probeHarness{id: "codex-cli", status: "ready", authConfigured: true}

	th, err := h.srv.createThread(context.Background(), proj.ID, createThreadRequest{Title: "bare"})
	if err != nil {
		t.Fatal(err)
	}
	if th.HarnessID != "codex-cli" {
		t.Fatalf("a bare project thread must default to the ready CLI harness, got %q", th.HarnessID)
	}
}

func TestThreadCreateModelOverrideKeepsNative(t *testing.T) {
	h := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-10")
	repo := newCommittedRepo(t)
	proj, err := h.srv.openProject(context.Background(), createProjectRequest{Path: repo, Name: "target"})
	if err != nil {
		t.Fatal(err)
	}
	h.srv.harnesses["claude-code"] = &probeHarness{id: "claude-code", status: "ready", authConfigured: true}

	th, err := h.srv.createThread(context.Background(), proj.ID, createThreadRequest{Title: "modelled", ModelOverride: "qwen"})
	if err != nil {
		t.Fatal(err)
	}
	if th.HarnessID != "native" {
		t.Fatalf("a model override must keep native, got %q", th.HarnessID)
	}
}

func TestChatCreateSignedOutCLIHarnessNeverDefault(t *testing.T) {
	// ci / e2e regression (444d9dd, PRs #223/#224): on a host where a CLI
	// harness is installed and probes ready but NOT signed in
	// (reauth_mode set, auth_configured false — e.g. agy with no browser for
	// its oauth flow), the smart default must stay native. Defaulting to it
	// landed bare threads on a harness whose model catalog 400s
	// ("Antigravity authenticate (oauth-personal)"), which the e2e specs saw
	// as console errors.
	h := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-12")
	h.srv.harnesses["claude-code"] = &probeHarness{id: "claude-code", status: "ready", reauthMode: "oauth"}
	h.srv.harnesses["antigravity"] = &probeHarness{id: "antigravity", status: "ready", reauthMode: "oauth"}
	h.srv.harnesses["opencode"] = &probeHarness{id: "opencode", status: "ready", reauthMode: "api_key"}

	th, err := h.srv.createChat(context.Background(), createChatRequest{Title: "bare"})
	if err != nil {
		t.Fatal(err)
	}
	if th.HarnessID != harness.NativeID {
		t.Fatalf("signed-out CLI harnesses must never be auto-selected, got %q", th.HarnessID)
	}

	repo := newCommittedRepo(t)
	proj, err := h.srv.openProject(context.Background(), createProjectRequest{Path: repo, Name: "signedout"})
	if err != nil {
		t.Fatal(err)
	}
	th2, err := h.srv.createThread(context.Background(), proj.ID, createThreadRequest{Title: "bare"})
	if err != nil {
		t.Fatal(err)
	}
	if th2.HarnessID != harness.NativeID {
		t.Fatalf("signed-out CLI harnesses must never be auto-selected on threads, got %q", th2.HarnessID)
	}
}

func TestChatCreateSignedInCLIHarnessStillDefault(t *testing.T) {
	// Affirmative auth contract (mirrors frontend pickDefaultHarness): a CLI
	// harness with status == "ready" and auth_configured == true is eligible as
	// the smart default, while a harness with auth_configured == false (even
	// when reauth_mode is empty) is never auto-selected.
	h := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-13")
	h.srv.harnesses["claude-code"] = &probeHarness{id: "claude-code", status: "ready", reauthMode: "oauth", authConfigured: true}

	th, err := h.srv.createChat(context.Background(), createChatRequest{Title: "bare"})
	if err != nil {
		t.Fatal(err)
	}
	if th.HarnessID != "claude-code" {
		t.Fatalf("a signed-in CLI harness must stay the smart default, got %q", th.HarnessID)
	}

	h2 := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-13B")
	h2.srv.harnesses["codex-cli"] = &probeHarness{id: "codex-cli", status: "ready", authConfigured: false}
	th2, err := h2.srv.createChat(context.Background(), createChatRequest{Title: "bare"})
	if err != nil {
		t.Fatal(err)
	}
	if th2.HarnessID != harness.NativeID {
		t.Fatalf("an unauthenticated CLI harness (auth_configured=false, empty reauth_mode) must not auto-select, got %q", th2.HarnessID)
	}
}

func TestSmartDefaultHarnessUnprobedGeminiDoesNotBeatAuthenticatedClaudeOrNative(t *testing.T) {
	// Unprobed gemini-cli (AuthConfigured: false, ReauthMode: "") sits earlier
	// in smartDefaultHarnessOrder than claude-code, yet must NOT beat an
	// affirmatively authenticated claude-code.
	h := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-15")
	h.srv.harnesses[GeminiCLIHarnessID] = &probeHarness{
		id:             GeminiCLIHarnessID,
		status:         harness.StatusReady,
		reauthMode:     "",
		authConfigured: false,
	}
	h.srv.harnesses["claude-code"] = &probeHarness{
		id:             "claude-code",
		status:         harness.StatusReady,
		reauthMode:     "oauth",
		authConfigured: true,
	}

	th, err := h.srv.createChat(context.Background(), createChatRequest{Title: "bare"})
	if err != nil {
		t.Fatal(err)
	}
	if th.HarnessID != "claude-code" {
		t.Fatalf("unprobed gemini-cli must not beat authenticated claude-code, got %q", th.HarnessID)
	}

	// Alone, unprobed gemini-cli must NOT auto-select over native.
	h2 := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-16")
	h2.srv.harnesses[GeminiCLIHarnessID] = &probeHarness{
		id:             GeminiCLIHarnessID,
		status:         harness.StatusReady,
		reauthMode:     "",
		authConfigured: false,
	}
	th2, err := h2.srv.createChat(context.Background(), createChatRequest{Title: "bare"})
	if err != nil {
		t.Fatal(err)
	}
	if th2.HarnessID != harness.NativeID {
		t.Fatalf("unprobed gemini-cli must not auto-select over native, got %q", th2.HarnessID)
	}
}

func TestSmartDefaultHarnessBrokenOrEmptyEndpointDoesNotBlockAuthenticatedCLI(t *testing.T) {
	// A broken (probe_error != "") endpoint must NOT block auto-selecting an
	// authenticated CLI harness.
	h := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-17")
	epBroken, err := h.srv.store.CreateEndpoint(storepkg.InferenceEndpoint{Name: "broken", BaseURL: "http://127.0.0.1:9"})
	if err != nil {
		t.Fatal(err)
	}
	h.srv.probeMu.Lock()
	h.srv.probes[agentInferenceBase(epBroken.BaseURL)] = probeResult{Err: "connection refused"}
	h.srv.probeMu.Unlock()
	h.srv.harnesses["claude-code"] = &probeHarness{id: "claude-code", status: harness.StatusReady, authConfigured: true}

	if id, ok := h.srv.smartDefaultHarness(); !ok || id != "claude-code" {
		t.Fatalf("smartDefaultHarness() with broken endpoint = (%q, %v), want (claude-code, true)", id, ok)
	}

	// A 0-model endpoint also must NOT block auto-selecting an authenticated CLI.
	h2 := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-18")
	epEmpty, err := h2.srv.store.CreateEndpoint(storepkg.InferenceEndpoint{Name: "empty", BaseURL: "http://127.0.0.1:10"})
	if err != nil {
		t.Fatal(err)
	}
	h2.srv.probeMu.Lock()
	h2.srv.probes[agentInferenceBase(epEmpty.BaseURL)] = probeResult{Models: []string{}}
	h2.srv.probeMu.Unlock()
	h2.srv.harnesses["claude-code"] = &probeHarness{id: "claude-code", status: harness.StatusReady, authConfigured: true}

	if id, ok := h2.srv.smartDefaultHarness(); !ok || id != "claude-code" {
		t.Fatalf("smartDefaultHarness() with 0-model endpoint = (%q, %v), want (claude-code, true)", id, ok)
	}
}

func TestSmartDefaultHarnessBrokenEmptyOrArchivedEnvInferenceURLDoesNotBlockCLI(t *testing.T) {
	// 1. Probed env InferenceURL with probe error must NOT block authenticated claude-code.
	h1 := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-19")
	h1.srv.cfg.InferenceURL = "http://127.0.0.1:1"
	h1.srv.probeMu.Lock()
	h1.srv.probes[agentInferenceBase(h1.srv.cfg.InferenceURL)] = probeResult{Err: "connection refused"}
	h1.srv.probeMu.Unlock()
	h1.srv.harnesses["claude-code"] = &probeHarness{id: "claude-code", status: harness.StatusReady, authConfigured: true}
	if id, ok := h1.srv.smartDefaultHarness(); !ok || id != "claude-code" {
		t.Fatalf("smartDefaultHarness() with broken env InferenceURL = (%q, %v), want (claude-code, true)", id, ok)
	}

	// 2. Probed env InferenceURL with 0 usable models must NOT block authenticated claude-code.
	h2 := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-20")
	h2.srv.cfg.InferenceURL = "http://127.0.0.1:2"
	h2.srv.probeMu.Lock()
	h2.srv.probes[agentInferenceBase(h2.srv.cfg.InferenceURL)] = probeResult{Models: []string{}}
	h2.srv.probeMu.Unlock()
	h2.srv.harnesses["claude-code"] = &probeHarness{id: "claude-code", status: harness.StatusReady, authConfigured: true}
	if id, ok := h2.srv.smartDefaultHarness(); !ok || id != "claude-code" {
		t.Fatalf("smartDefaultHarness() with 0-model env InferenceURL = (%q, %v), want (claude-code, true)", id, ok)
	}

	// 3. Env InferenceURL whose migrated endpoint row was archived must NOT block authenticated claude-code.
	h3 := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-21")
	h3.srv.cfg.InferenceURL = "http://127.0.0.1:3"
	ep, err := h3.srv.store.CreateEndpoint(storepkg.InferenceEndpoint{Name: defaultEndpointName, BaseURL: h3.srv.cfg.InferenceURL})
	if err != nil {
		t.Fatal(err)
	}
	if err := h3.srv.store.ArchiveEndpoint(ep.ID); err != nil {
		t.Fatal(err)
	}
	h3.srv.harnesses["claude-code"] = &probeHarness{id: "claude-code", status: harness.StatusReady, authConfigured: true}
	if id, ok := h3.srv.smartDefaultHarness(); !ok || id != "claude-code" {
		t.Fatalf("smartDefaultHarness() with archived env InferenceURL = (%q, %v), want (claude-code, true)", id, ok)
	}

	// 4. Cleanly probed env InferenceURL with usable models keeps native.
	h4 := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-22")
	h4.srv.cfg.Models = nil
	h4.srv.cfg.InferenceURL = "http://127.0.0.1:4"
	h4.srv.probeMu.Lock()
	h4.srv.probes[agentInferenceBase(h4.srv.cfg.InferenceURL)] = probeResult{Models: []string{"gpt-4o-mini"}}
	h4.srv.probeMu.Unlock()
	h4.srv.harnesses["claude-code"] = &probeHarness{id: "claude-code", status: harness.StatusReady, authConfigured: true}
	if id, ok := h4.srv.smartDefaultHarness(); ok {
		t.Fatalf("smartDefaultHarness() with healthy env InferenceURL = (%q, true), want (\"\", false)", id)
	}
}

// --- createTomte stays native -------------------------------------------------

func TestTomteCreateWithModelKeepsNative(t *testing.T) {
	// ci / e2e edge case: POST /api/v1/tomtes with model "qwen" and no
	// harness must keep native — a ready CLI harness on PATH must not be
	// auto-selected and then reject the model.
	h := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-11")
	h.srv.harnesses["claude-code"] = &probeHarness{id: "claude-code", status: "ready", authConfigured: true}

	tm, err := h.srv.createTomte(context.Background(), tomteWriteRequest{
		Name:  ptrStr("Forky"),
		Role:  ptrStr("r"),
		Model: ptrStr("qwen"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if tm.Harness != harness.NativeID {
		t.Fatalf("a Tomte with a model but no harness must stay native, got %q", tm.Harness)
	}

	th, ok := h.srv.store.GetThread(tm.ThreadID)
	if !ok {
		t.Fatal("backing thread missing")
	}
	if th.HarnessID != harness.NativeID {
		t.Fatalf("backing thread harness = %q, want native", th.HarnessID)
	}
}

// P1-6 (Astra 6.3): end-to-end smart-default check with the real Codex CLI
// harness adapter (not probeHarness). When `codex` is installed on PATH but
// signed out, bare chats and project threads must stay on native; once
// credentials are configured, bare chats select codex-cli.
func TestChatCreateRealCodexHarnessAuthProbeSmartDefault(t *testing.T) {
	dir := t.TempDir()
	writeStubCLI(t, dir, "codex", "", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("STUB_LOGIN_STATUS", "Not logged in")
	t.Setenv("STUB_LOGIN_EXIT", "1")

	h := newTestServerWithToken(t, "HARNESS-DEFAULT-TOKEN-14")
	h.srv.harnesses[CodexHarnessID] = codexHarnessFor(t, dir)
	h.srv.harnesses[GeminiCLIHarnessID] = &probeHarness{id: GeminiCLIHarnessID, status: harness.StatusNotInstalled}

	th, err := h.srv.createChat(context.Background(), createChatRequest{Title: "bare signed-out codex"})
	if err != nil {
		t.Fatal(err)
	}
	if th.HarnessID != harness.NativeID {
		t.Fatalf("signed-out codex-cli must not be auto-selected on chat, got %q", th.HarnessID)
	}

	repo := newCommittedRepo(t)
	proj, err := h.srv.openProject(context.Background(), createProjectRequest{Path: repo, Name: "codex-signedout"})
	if err != nil {
		t.Fatal(err)
	}
	th2, err := h.srv.createThread(context.Background(), proj.ID, createThreadRequest{Title: "bare signed-out codex thread"})
	if err != nil {
		t.Fatal(err)
	}
	if th2.HarnessID != harness.NativeID {
		t.Fatalf("signed-out codex-cli must not be auto-selected on thread, got %q", th2.HarnessID)
	}

	// Now sign codex in via OPENAI_API_KEY on a fresh harness instance: bare chat selects codex-cli.
	t.Setenv("OPENAI_API_KEY", "sk-test-signed-in")
	h.srv.harnesses[CodexHarnessID] = codexHarnessFor(t, dir)
	th3, err := h.srv.createChat(context.Background(), createChatRequest{Title: "bare signed-in codex"})
	if err != nil {
		t.Fatal(err)
	}
	if th3.HarnessID != CodexHarnessID {
		t.Fatalf("signed-in codex-cli must be auto-selected on chat, got %q", th3.HarnessID)
	}
}
