package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness/acpharness"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

func TestHarnessAuthOAuthLoopbackForwardingAndSSRFGuard(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	h := newTestServerWith(t, nil)
	t.Cleanup(func() { _ = h.srv.Close() })

	// Fake CLI script (python3) that binds a real loopback HTTP server, prints
	// an https OAuth URL, waits for GET /callback?code=good-secret-code&state=s1,
	// writes $HOME/.claude/.credentials.json, and exits 0.
	scriptPath := filepath.Join(t.TempDir(), "fake-claude-login.py")
	portFile := filepath.Join(t.TempDir(), "port.txt")
	script := fmt.Sprintf(`#!/usr/bin/env python3
import http.server, os, pathlib, sys, urllib.parse

class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        u = urllib.parse.urlparse(self.path)
        qs = urllib.parse.parse_qs(u.query)
        if qs.get("state") != ["s1"] or qs.get("code") != ["good-secret-code"]:
            self.send_response(400)
            self.end_headers()
            self.wfile.write(b"Invalid state parameter")
            return
        cred_path = pathlib.Path(os.environ["HOME"]) / ".claude" / ".credentials.json"
        cred_path.parent.mkdir(parents=True, exist_ok=True)
        cred_path.write_text('{"claudeAiOauth":{"accessToken":"tok-fresh"}}')
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b"Signed in")
        self.server.done = True
    def log_message(self, *args):
        pass

srv = http.server.HTTPServer(("127.0.0.1", 0), Handler)
srv.done = False
port = srv.server_address[1]
pathlib.Path(%q).write_text(str(port))
print("Opening browser to sign in...", flush=True)
print("https://claude.ai/oauth/authorize?z-fake-token", flush=True)
print("Paste code here if prompted > ", end="", flush=True)
while not srv.done:
    srv.handle_request()
`, portFile)
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	h.srv.harnessAuth.oauthCmdFor = func(harnessID, stateDir string) (string, []string, []string, string, error) {
		if harnessID != "claude-code" {
			return "", nil, nil, "", fmt.Errorf("unexpected harness %s", harnessID)
		}
		return "python3", []string{scriptPath}, []string{"HOME=" + stateDir}, "test hint", nil
	}

	// 1. Start login session.
	code, startBody := h.reqJSON(http.MethodPost, "/api/v1/harnesses/claude-code/auth/start", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("auth/start status = %d, body = %v", code, startBody)
	}
	if startBody["status"] != "awaiting_callback" {
		t.Fatalf("status = %v, want awaiting_callback (body=%v)", startBody["status"], startBody)
	}
	if startBody["auth_url"] != "https://claude.ai/oauth/authorize?z-fake-token" {
		t.Fatalf("auth_url = %v", startBody["auth_url"])
	}
	sessionID, _ := startBody["session_id"].(string)
	if sessionID == "" {
		t.Fatal("missing session_id")
	}

	portBytes, err := os.ReadFile(portFile)
	if err != nil {
		t.Fatalf("read port file: %v", err)
	}
	portStr := strings.TrimSpace(string(portBytes))

	// 2. SSRF guard: pointing at an unowned loopback port MUST be refused.
	code, badPortBody := h.reqJSON(http.MethodPost, "/api/v1/harnesses/claude-code/auth/complete", map[string]any{
		"session_id": sessionID,
		"input":      "http://localhost:1/callback?code=x&state=y",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("wrong port status = %d, want 400 (body=%v)", code, badPortBody)
	}

	// 3. Valid loopback callback URL on the child's owned port succeeds.
	code, doneBody := h.reqJSON(http.MethodPost, "/api/v1/harnesses/claude-code/auth/complete", map[string]any{
		"session_id": sessionID,
		"input":      fmt.Sprintf("http://localhost:%s/callback?code=good-secret-code&state=s1", portStr),
	})
	if code != http.StatusOK {
		t.Fatalf("auth/complete status = %d, body = %v", code, doneBody)
	}
	if doneBody["status"] != "completed" {
		t.Fatalf("complete status = %v, want completed (body=%v)", doneBody["status"], doneBody)
	}

	// 4. Verify credential file persisted on PVC state dir with 0600 permissions.
	acpH := h.srv.harnesses["claude-code"].(*acpharness.Harness)
	credPath := acpH.StateAuthPath()
	st, err := os.Stat(credPath)
	if err != nil {
		t.Fatalf("credential file missing at %s: %v", credPath, err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("credential mode = %o, want 0600", st.Mode().Perm())
	}
	if !acpH.AuthPresent() {
		t.Fatal("AuthPresent() = false after OAuth completion")
	}

	// 5. Verify durable audit event exists and does NOT contain any secret/code.
	events := h.srv.store.ListEvents()
	foundAudit := false
	for _, ev := range events {
		if strings.Contains(string(ev.Payload), "good-secret-code") || strings.Contains(string(ev.Payload), "tok-fresh") {
			t.Fatalf("secret leaked into event %s: %s", ev.Kind, string(ev.Payload))
		}
		if ev.Kind == "harness.auth_updated" && strings.Contains(string(ev.Payload), `"claude-code"`) {
			foundAudit = true
		}
	}
	if !foundAudit {
		t.Fatal("expected harness.auth_updated audit event")
	}
}

func TestHarnessAuthOAuthStdinPasteForAntigravity(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	h := newTestServerWith(t, nil)
	t.Cleanup(func() { _ = h.srv.Close() })

	scriptPath := filepath.Join(t.TempDir(), "fake-agy-login.py")
	script := `#!/usr/bin/env python3
import os, pathlib, sys
print("Open this link in a browser to log in with Google:", flush=True)
print("  https://accounts.google.com/o/oauth2/auth?client_id=test&state=abc", flush=True)
print("Then paste the authorization code, or the full URL:", flush=True)
line = sys.stdin.readline().strip()
if "g-auth-code-999" not in line:
    print("couldn't log in: bad code", file=sys.stderr, flush=True)
    sys.exit(1)
tok = pathlib.Path(os.environ["HOME"]) / ".gemini" / "antigravity-cli" / "antigravity-oauth-token"
tok.parent.mkdir(parents=True, exist_ok=True)
tok.write_text('{"refresh_token":"rt-agy-fresh"}')
print("Login successful.", flush=True)
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	h.srv.harnessAuth.oauthCmdFor = func(harnessID, stateDir string) (string, []string, []string, string, error) {
		return "python3", []string{scriptPath}, []string{"HOME=" + stateDir}, "agy hint", nil
	}

	code, startBody := h.reqJSON(http.MethodPost, "/api/v1/harnesses/antigravity/auth/start", map[string]any{})
	if code != http.StatusOK || startBody["status"] != "awaiting_callback" {
		t.Fatalf("start = %d %v", code, startBody)
	}
	if startBody["auth_url"] != "https://accounts.google.com/o/oauth2/auth?client_id=test&state=abc" {
		t.Fatalf("auth_url = %v", startBody["auth_url"])
	}

	code, doneBody := h.reqJSON(http.MethodPost, "/api/v1/harnesses/antigravity/auth/complete", map[string]any{
		"session_id": startBody["session_id"],
		"input":      "https://antigravity.google/oauth-callback?code=g-auth-code-999&state=abc",
	})
	if code != http.StatusOK || doneBody["status"] != "completed" {
		t.Fatalf("complete = %d %v", code, doneBody)
	}

	acpH := h.srv.harnesses["antigravity"].(*acpharness.Harness)
	if !acpH.AuthPresent() {
		t.Fatal("antigravity AuthPresent() = false after completion")
	}
}

func TestHarnessAuthCancelTerminatesProcess(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	h := newTestServerWith(t, nil)
	t.Cleanup(func() { _ = h.srv.Close() })

	scriptPath := filepath.Join(t.TempDir(), "sleep-login.py")
	script := `#!/usr/bin/env python3
import time
print("https://accounts.google.com/o/oauth2/auth?state=wait", flush=True)
time.sleep(60)
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	h.srv.harnessAuth.oauthCmdFor = func(harnessID, stateDir string) (string, []string, []string, string, error) {
		return "python3", []string{scriptPath}, []string{"HOME=" + stateDir}, "hint", nil
	}

	code, startBody := h.reqJSON(http.MethodPost, "/api/v1/harnesses/antigravity/auth/start", map[string]any{})
	if code != http.StatusOK || startBody["status"] != "awaiting_callback" {
		t.Fatalf("start = %d %v", code, startBody)
	}
	code, cancelBody := h.reqJSON(http.MethodPost, "/api/v1/harnesses/antigravity/auth/cancel", map[string]any{})
	if code != http.StatusOK || cancelBody["ok"] != true {
		t.Fatalf("cancel = %d %v", code, cancelBody)
	}
	code, statusBody := h.reqJSON(http.MethodGet, "/api/v1/harnesses/antigravity/auth/status", nil)
	if code != http.StatusOK || statusBody["status"] != "idle" {
		t.Fatalf("status after cancel = %d %v", code, statusBody)
	}
}

func TestHarnessAuthOpenCodeImportAPIKeyAndExportJSON(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	h := newTestServerWith(t, nil)
	t.Cleanup(func() { _ = h.srv.Close() })

	capturedPath := filepath.Join(t.TempDir(), "imported.json")
	scriptPath := filepath.Join(t.TempDir(), "fake-opencode-import.py")
	script := fmt.Sprintf(`#!/usr/bin/env python3
import json, pathlib, sys
raw = sys.stdin.read()
arr = json.loads(raw)
if not isinstance(arr, list) or not arr:
    print("Expected non-empty array", file=sys.stderr)
    sys.exit(1)
pathlib.Path(%q).write_text(raw)
print(f"Imported {len(arr)} credential")
`, capturedPath)
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	h.srv.harnessAuth.openCodeImportCmd = func(stateDir string) (string, []string, []string, error) {
		return "python3", []string{scriptPath}, []string{"HOME=" + stateDir}, nil
	}

	// 1. Plain API key is wrapped into v2 JSON array and piped via stdin.
	code, resp := h.reqJSON(http.MethodPost, "/api/v1/harnesses/opencode/auth/import", map[string]any{
		"credential":     "sk-opencode-super-secret",
		"integration_id": "opencode",
	})
	if code != http.StatusOK || resp["ok"] != true {
		t.Fatalf("import raw key = %d %v", code, resp)
	}
	rawCaptured, err := os.ReadFile(capturedPath)
	if err != nil {
		t.Fatal(err)
	}
	var entries []map[string]any
	if err := json.Unmarshal(rawCaptured, &entries); err != nil || len(entries) != 1 {
		t.Fatalf("captured payload = %s (%v)", string(rawCaptured), err)
	}
	val, _ := entries[0]["value"].(map[string]any)
	if entries[0]["integrationID"] != "opencode" || val["type"] != "key" || val["key"] != "sk-opencode-super-secret" {
		t.Fatalf("unexpected wrapped entry: %+v", entries[0])
	}

	// Marker file is written on PVC state dir.
	acpH := h.srv.harnesses["opencode"].(*acpharness.Harness)
	if !acpH.AuthPresent() {
		t.Fatal("opencode AuthPresent() = false after import")
	}

	// 2. Full `opencode auth export` JSON array passes through verbatim.
	exportJSON := `[{"id":"opencode-go","integrationID":"opencode-go","label":"Go","active":true,"value":{"type":"key","key":"sk-go-999"}}]`
	code, resp = h.reqJSON(http.MethodPost, "/api/v1/harnesses/opencode/auth/import", map[string]any{
		"credential": exportJSON,
	})
	if code != http.StatusOK || resp["ok"] != true {
		t.Fatalf("import export JSON = %d %v", code, resp)
	}

	// 3. v1 auth.json object is normalized into v2 array.
	v1JSON := `{"opencode":{"type":"api","key":"sk-v1-key"}}`
	code, resp = h.reqJSON(http.MethodPost, "/api/v1/harnesses/opencode/auth/import", map[string]any{
		"credential": v1JSON,
	})
	if code != http.StatusOK || resp["ok"] != true {
		t.Fatalf("import v1 JSON = %d %v", code, resp)
	}

	// 4. Reject empty credential and unsupported harness.
	code, _ = h.reqJSON(http.MethodPost, "/api/v1/harnesses/opencode/auth/import", map[string]any{"credential": "   "})
	if code != http.StatusBadRequest {
		t.Fatalf("empty credential status = %d, want 400", code)
	}
	code, _ = h.reqJSON(http.MethodPost, "/api/v1/harnesses/claude-code/auth/import", map[string]any{"credential": "sk-x"})
	if code != http.StatusBadRequest {
		t.Fatalf("wrong harness import status = %d, want 400", code)
	}

	// 5. Verify no secrets leaked into durable events.
	for _, ev := range h.srv.store.ListEvents() {
		p := string(ev.Payload)
		if strings.Contains(p, "sk-opencode-super-secret") || strings.Contains(p, "sk-go-999") || strings.Contains(p, "sk-v1-key") {
			t.Fatalf("secret leaked into event %s: %s", ev.Kind, p)
		}
	}
}

func TestIsHarnessAuthErrorAndMessagesView(t *testing.T) {
	cases := []struct {
		harnessID string
		errText   string
		want      bool
	}{
		{"claude-code", "Claude Code prompt: API Error: 401 authentication_error: OAuth token has expired", true},
		{"claude-code", "Not logged in · Please run /login", true},
		{"antigravity", "Antigravity authenticate (oauth-personal): invalid_grant: Token has been expired or revoked", true},
		{"opencode", "OpenCode prompt: HTTP 401 Unauthorized: invalid api key", true},
		{"claude-code", "git push failed: non-fast-forward", false},
		{"native", "HTTP 401 Unauthorized", false},
	}
	for _, tc := range cases {
		if got := isHarnessAuthError(tc.harnessID, tc.errText); got != tc.want {
			t.Errorf("isHarnessAuthError(%q, %q) = %v, want %v", tc.harnessID, tc.errText, got, tc.want)
		}
	}

	// End-to-end check on messagesView: failed claude-code turn with expired OAuth
	// error exposes error and auth_expired=true.
	h := newTestServerWith(t, nil)
	t.Cleanup(func() { _ = h.srv.Close() })
	proj, err := h.srv.store.CreateProject(storepkg.Project{
		Path:         t.TempDir(),
		DefaultModel: "qwen",
	})
	if err != nil {
		t.Fatal(err)
	}
	th, err := h.srv.store.CreateThread(storepkg.Thread{
		ProjectID: proj.ID,
		Title:     "auth-thread",
		HarnessID: "claude-code",
	})
	if err != nil {
		t.Fatal(err)
	}
	errStr := "Claude Code prompt: API Error: 401 OAuth token has expired"
	ses, err := h.srv.store.CreateSession(storepkg.Session{
		ThreadID: th.ID,
		Model:    "opus",
		Mode:     "unmanaged",
		Task:     "hello",
		Status:   "error",
		Error:    &errStr,
	})
	if err != nil {
		t.Fatal(err)
	}
	hid := "claude-code"
	_, err = h.srv.store.CreateTurn(storepkg.Turn{
		ThreadID:   th.ID,
		SessionID:  &ses.ID,
		EndpointID: "ep-1",
		Model:      "opus",
		AccessMode: "unmanaged",
		State:      "error",
		HarnessID:  &hid,
	})
	if err != nil {
		t.Fatal(err)
	}
	mv := h.srv.messagesView(th)
	if len(mv.Turns) != 1 {
		t.Fatalf("turns = %d, want 1", len(mv.Turns))
	}
	if mv.Turns[0].Error == nil || *mv.Turns[0].Error != errStr {
		t.Fatalf("turn.Error = %v, want %q", mv.Turns[0].Error, errStr)
	}
	if !mv.Turns[0].AuthExpired {
		t.Fatal("turn.AuthExpired = false, want true")
	}

	// Recording a successful re-auth for claude-code clears the stale
	// auth_expired flag while keeping the historical turn error intact.
	h.srv.recordHarnessReauth("claude-code", "oauth")
	mv = h.srv.messagesView(th)
	if mv.Turns[0].Error == nil || *mv.Turns[0].Error != errStr {
		t.Fatalf("post-reauth turn.Error = %v, want %q", mv.Turns[0].Error, errStr)
	}
	if mv.Turns[0].AuthExpired {
		t.Fatal("post-reauth turn.AuthExpired = true, want false")
	}

	// A new failed turn whose session emitted events AFTER re-auth still
	// surfaces auth_expired=true.
	ses2, err := h.srv.store.CreateSession(storepkg.Session{
		ThreadID: th.ID,
		Model:    "opus",
		Mode:     "unmanaged",
		Task:     "hello again",
		Status:   "error",
		Error:    &errStr,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.srv.event("session_error", eventRefs{threadID: th.ID, sessionID: ses2.ID}, map[string]any{"error": errStr})
	_, err = h.srv.store.CreateTurn(storepkg.Turn{
		ThreadID:   th.ID,
		SessionID:  &ses2.ID,
		EndpointID: "ep-1",
		Model:      "opus",
		AccessMode: "unmanaged",
		State:      "error",
		HarnessID:  &hid,
	})
	if err != nil {
		t.Fatal(err)
	}
	mv = h.srv.messagesView(th)
	if len(mv.Turns) != 2 {
		t.Fatalf("turns = %d, want 2", len(mv.Turns))
	}
	if mv.Turns[0].AuthExpired {
		t.Fatal("old turn.AuthExpired = true, want false")
	}
	if !mv.Turns[1].AuthExpired {
		t.Fatal("new turn after reauth AuthExpired = false, want true")
	}

	// A subsequent finished turn for the same harness also supersedes the
	// earlier auth_expired banner on the thread.
	ses3, err := h.srv.store.CreateSession(storepkg.Session{
		ThreadID: th.ID,
		Model:    "opus",
		Mode:     "unmanaged",
		Task:     "ok now",
		Status:   "finished",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.srv.store.CreateTurn(storepkg.Turn{
		ThreadID:   th.ID,
		SessionID:  &ses3.ID,
		EndpointID: "ep-1",
		Model:      "opus",
		AccessMode: "unmanaged",
		State:      "finished",
		HarnessID:  &hid,
	})
	if err != nil {
		t.Fatal(err)
	}
	mv = h.srv.messagesView(th)
	if mv.Turns[1].AuthExpired {
		t.Fatal("turn superseded by finished turn still has AuthExpired = true, want false")
	}
}

func TestEntrypointSeedPVCAuthHandlesLegacySymlinks(t *testing.T) {
	entrypointPath := filepath.Join("..", "..", "deploy", "entrypoint.sh")
	raw, err := os.ReadFile(entrypointPath)
	if err != nil {
		t.Fatalf("read entrypoint.sh: %v", err)
	}
	script := string(raw)
	start := strings.Index(script, "seed_pvc_auth() {")
	if start < 0 {
		t.Fatal("seed_pvc_auth not found in deploy/entrypoint.sh")
	}
	end := strings.Index(script[start:], "\n}\n")
	if end < 0 {
		t.Fatal("seed_pvc_auth closing brace not found")
	}
	fnBody := script[start : start+end+3]

	runSeed := func(t *testing.T, src, pvcDest, homeLink string) {
		t.Helper()
		cmd := exec.Command("/bin/sh", "-eu", "-c", fnBody+"\nseed_pvc_auth \"$1\" \"$2\" \"$3\"", "sh", src, pvcDest, homeLink)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("seed_pvc_auth failed: %v\n%s", err, out)
		}
	}

	// Case 1: Legacy dangling symlink on PVC (pointing into wiped ephemeral $HOME)
	// with a Kubernetes-style symlinked Secret source.
	t.Run("dangling_legacy_symlink", func(t *testing.T) {
		base := t.TempDir()
		secretDir := filepath.Join(base, "etc-auth", "antigravity")
		secretData := filepath.Join(secretDir, "..data")
		if err := os.MkdirAll(secretData, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(secretData, "antigravity-oauth-token"), []byte("seeded-token\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(secretDir, "antigravity-oauth-token")
		if err := os.Symlink(filepath.Join("..data", "antigravity-oauth-token"), src); err != nil {
			t.Fatal(err)
		}

		homeLink := filepath.Join(base, "home", ".gemini", "antigravity-cli", "antigravity-oauth-token")
		pvcDest := filepath.Join(base, "data", "harness-state", "antigravity", ".gemini", "antigravity-cli", "antigravity-oauth-token")
		if err := os.MkdirAll(filepath.Dir(pvcDest), 0o700); err != nil {
			t.Fatal(err)
		}
		// Dangling symlink left behind by pre-PR-#38 linkHarnessAuth.
		if err := os.Symlink(homeLink, pvcDest); err != nil {
			t.Fatal(err)
		}

		runSeed(t, src, pvcDest, homeLink)

		lst, err := os.Lstat(pvcDest)
		if err != nil || !lst.Mode().IsRegular() {
			t.Fatalf("pvcDest must be a regular file after seeding, got mode=%v err=%v", lst, err)
		}
		got, err := os.ReadFile(pvcDest)
		if err != nil || string(got) != "seeded-token\n" {
			t.Fatalf("pvcDest content = %q (%v), want seeded-token", got, err)
		}
		gotHome, err := os.ReadFile(homeLink)
		if err != nil || string(gotHome) != "seeded-token\n" {
			t.Fatalf("homeLink content = %q (%v), want seeded-token", gotHome, err)
		}
	})

	// Case 2: Valid legacy symlink on PVC pointing to an existing file in $HOME
	// must materialize into a real PVC file (never forming a symlink loop).
	t.Run("valid_legacy_symlink_no_loop", func(t *testing.T) {
		base := t.TempDir()
		homeLink := filepath.Join(base, "home", ".claude", ".credentials.json")
		pvcDest := filepath.Join(base, "data", "harness-state", "claude-code", ".claude", ".credentials.json")
		if err := os.MkdirAll(filepath.Dir(homeLink), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(homeLink, []byte("live-refreshed-token"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(pvcDest), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(homeLink, pvcDest); err != nil {
			t.Fatal(err)
		}

		runSeed(t, filepath.Join(base, "missing-secret"), pvcDest, homeLink)

		lst, err := os.Lstat(pvcDest)
		if err != nil || !lst.Mode().IsRegular() {
			t.Fatalf("pvcDest must be materialized as regular file, got err=%v", err)
		}
		got, err := os.ReadFile(homeLink)
		if err != nil || string(got) != "live-refreshed-token" {
			t.Fatalf("homeLink read after migration = %q (%v)", got, err)
		}
	})

	// Case 3: Existing PVC file is preserved across restarts (not clobbered by Secret).
	t.Run("preserves_existing_pvc_cred", func(t *testing.T) {
		base := t.TempDir()
		src := filepath.Join(base, "secret")
		if err := os.WriteFile(src, []byte("stale-secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		homeLink := filepath.Join(base, "home", ".gemini", "antigravity-cli", "antigravity-oauth-token")
		pvcDest := filepath.Join(base, "data", "harness-state", "antigravity", ".gemini", "antigravity-cli", "antigravity-oauth-token")
		if err := os.MkdirAll(filepath.Dir(pvcDest), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pvcDest, []byte("ui-reauthed-token"), 0o600); err != nil {
			t.Fatal(err)
		}

		runSeed(t, src, pvcDest, homeLink)

		got, err := os.ReadFile(pvcDest)
		if err != nil || string(got) != "ui-reauthed-token" {
			t.Fatalf("pvcDest overwritten: got %q (%v)", got, err)
		}
		gotHome, err := os.ReadFile(homeLink)
		if err != nil || string(gotHome) != "ui-reauthed-token" {
			t.Fatalf("homeLink read = %q (%v)", gotHome, err)
		}
	})
}

// Antigravity's token is only ever written by the Antigravity CLI's own
// sign-in. The container entrypoint must not copy one in from a mounted
// secret: Google's terms bar handling its credentials outside its runtime,
// and a hand-moved token is the nearest thing to that.
func TestEntrypointDoesNotSeedAntigravityTokenFromASecret(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "entrypoint.sh"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(raw)
	if strings.Contains(script, "/etc/workbench-auth/antigravity") {
		t.Fatal("deploy/entrypoint.sh reads an Antigravity credential from the mounted secret directory")
	}
	// The call that remains passes an empty source.
	const call = "seed_pvc_auth \\\n  \"\" \\\n  \"$state_root/antigravity/"
	if !strings.Contains(script, call) {
		t.Fatal("the Antigravity seed_pvc_auth call no longer passes an empty source")
	}

	// With an empty source the helper seeds nothing, and does not fail.
	start := strings.Index(script, "seed_pvc_auth() {")
	end := strings.Index(script[start:], "\n}\n")
	fnBody := script[start : start+end+3]
	base := t.TempDir()
	pvcDest := filepath.Join(base, "data", "antigravity-oauth-token")
	homeLink := filepath.Join(base, "home", "antigravity-oauth-token")
	cmd := exec.Command("/bin/sh", "-eu", "-c", fnBody+"\nseed_pvc_auth \"$1\" \"$2\" \"$3\"", "sh", "", pvcDest, homeLink)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("seed_pvc_auth with an empty source failed: %v\n%s", err, out)
	}
	for _, p := range []string{pvcDest, homeLink} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s exists after seeding from an empty source (err=%v)", p, err)
		}
	}
}
