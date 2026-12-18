package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

func TestHostExecPolicyAlwaysHeldAndCatastrophicDenied(t *testing.T) {
	benignCases := []struct {
		name string
		args map[string]any
		want string
	}{
		{
			name: "vault_status",
			args: map[string]any{"command": "vault status"},
			want: "host command (unsandboxed)",
		},
		{
			name: "systemctl_with_secretEnv",
			args: map[string]any{
				"command":   "systemctl --user status example-worker.service",
				"cwd":       "/etc/systemd/system",
				"secretEnv": map[string]any{"VAULT_TOKEN": "sref_1_abc"},
			},
			want: "VAULT_TOKEN",
		},
		{
			name: "dd_to_dev_null_allowed_to_hold",
			args: map[string]any{"command": "dd if=/dev/zero of=/dev/null bs=1 count=1"},
			want: "host command (unsandboxed)",
		},
	}
	// In managed and standard modes, benign host operations MUST be tierHeld.
	for _, mode := range []string{modeManaged, modeStandard} {
		for _, tc := range benignCases {
			tier, rule, reason := classify(mode, hostExecToolName, tc.args, "/tmp/ws")
			if tier != tierHeld || rule != ruleHostExec {
				t.Fatalf("mode=%s case=%s: classify = (%s, %s, %q), want (held, %s)", mode, tc.name, tier, rule, reason, ruleHostExec)
			}
			if !strings.Contains(reason, tc.want) {
				t.Fatalf("mode=%s case=%s: reason %q missing %q", mode, tc.name, reason, tc.want)
			}
		}
	}
	// In unmanaged mode, non-catastrophic, non-git-push host operations run freely.
	for _, tc := range benignCases {
		tier, rule, reason := classify(modeUnmanaged, hostExecToolName, tc.args, "/tmp/ws")
		if tier != tierFree || rule != ruleHostExecUnmanaged {
			t.Fatalf("mode=unmanaged case=%s: classify = (%s, %s, %q), want (free, %s)", tc.name, tier, rule, reason, ruleHostExecUnmanaged)
		}
	}
	// git push inside host_exec MUST stay held in EVERY mode (including unmanaged).
	for _, mode := range []string{modeManaged, modeStandard, modeUnmanaged} {
		tier, rule, _ := classify(mode, hostExecToolName, map[string]any{"command": "git push origin main"}, "/tmp/ws")
		if tier != tierHeld || rule != ruleExecPush {
			t.Fatalf("mode=%s git push: classify = (%s, %s), want (held, %s)", mode, tier, rule, ruleExecPush)
		}
	}

	// Catastrophic targets and forbidden env vars MUST be hard-denied in every mode.
	deniedCases := []struct {
		name string
		args map[string]any
	}{
		{"mkfs", map[string]any{"command": "mkfs.ext4 /dev/sdb1"}},
		{"block_dev", map[string]any{"command": "dd if=/dev/zero of=/dev/nvme0n1 bs=1M count=1"}},
		{"state_sqlite", map[string]any{"command": "sqlite3 /home/dev/.hirdforge-workbench/state.sqlite .tables"}},
		{"workbench_tls", map[string]any{"command": "cat /home/dev/.config/workbench-tls/env"}},
		{"workbench_auth", map[string]any{"command": "cat /etc/workbench-auth/token"}},
		{"sealed_keychain", map[string]any{"command": "ls -la /home/dev/.hirdforge-workbench/sealed-keychain"}},
		{"antigravity_oauth", map[string]any{"command": "cat /run/secrets/antigravity-oauth-token"}},
		{"opencode_db", map[string]any{"command": "cat ~/.local/share/opencode/opencode.db"}},
		{"keyring_key_env", map[string]any{"command": "echo $HIRDFORGE_WORKBENCH_KEYRING_KEY"}},
		{"blocked_cwd", map[string]any{"command": "ls", "cwd": "/home/dev/.config/workbench-tls"}},
		{"forbidden_ld_preload", map[string]any{"command": "id", "secretEnv": map[string]any{"LD_PRELOAD": "sref_1"}}},
		{"forbidden_path", map[string]any{"command": "id", "secretEnv": map[string]any{"PATH": "sref_1"}}},
		{"forbidden_bash_env", map[string]any{"command": "id", "secretEnv": map[string]any{"BASH_ENV": "sref_1"}}},
		{"forbidden_workbench_prefix", map[string]any{"command": "id", "secretEnv": map[string]any{"HIRDFORGE_WORKBENCH_TOKEN": "sref_1"}}},
		{"invalid_env_name", map[string]any{"command": "id", "secretEnv": map[string]any{"BAD-NAME": "sref_1"}}},
	}
	for _, mode := range []string{modeManaged, modeStandard, modeUnmanaged} {
		for _, tc := range deniedCases {
			tier, rule, _ := classify(mode, hostExecToolName, tc.args, "/tmp/ws")
			if tier != tierDenied || rule != ruleHostExecCatastrophic {
				t.Fatalf("mode=%s case=%s: classify = (%s, %s), want (denied, %s)", mode, tc.name, tier, rule, ruleHostExecCatastrophic)
			}
		}
	}
}

func waitForPendingHeldDecision(t *testing.T, ts *testServer, threadID, toolName string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, body := ts.reqJSON(http.MethodGet, "/api/v1/threads/"+threadID+"/held", nil)
		decisions, _ := body["decisions"].([]any)
		for _, item := range decisions {
			d, _ := item.(map[string]any)
			if str(d, "status") == "pending" && str(d, "tool") == toolName {
				return str(d, "id")
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for pending held decision on tool %s", toolName)
	return ""
}

func submitSecretForTest(t *testing.T, ts *testServer, threadID, sessionID, label, reuse, fixtureVal string) string {
	t.Helper()
	tool := &requestSecretTool{server: ts.srv, threadID: threadID, sessionID: sessionID, ctx: context.Background()}
	resCh := make(chan string, 1)
	errCh := make(chan string, 1)
	go func() {
		args := map[string]any{"label": label, "reason": "test host_exec"}
		if reuse != "" {
			args["reuse"] = reuse
		}
		r := tool.Execute(args)
		if r.Error != "" {
			errCh <- r.Error
			return
		}
		resCh <- r.Output
	}()

	var reqID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, body := ts.reqJSON(http.MethodGet, "/api/v1/threads/"+threadID+"/secret-requests", nil)
		reqs, _ := body["secret_requests"].([]any)
		for _, item := range reqs {
			m, _ := item.(map[string]any)
			if str(m, "status") == storepkg.SecretRequestPending && str(m, "label") == label {
				reqID = str(m, "id")
				if reuse != "" && str(m, "reuse_scope") != reuse {
					t.Errorf("secret request reuse_scope = %q, want %q", str(m, "reuse_scope"), reuse)
				}
				break
			}
		}
		if reqID != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if reqID == "" {
		t.Fatalf("timed out waiting for pending secret request %q", label)
	}
	code, _ := ts.reqJSON(http.MethodPost, "/api/v1/threads/"+threadID+"/secret-requests/"+reqID+"/submit", map[string]any{
		"value": fixtureVal,
	})
	if code != http.StatusOK {
		t.Fatalf("submit secret status = %d, want 200", code)
	}
	select {
	case errMsg := <-errCh:
		t.Fatalf("request_secret error: %s", errMsg)
	case out := <-resCh:
		var parsed map[string]any
		if err := json.Unmarshal([]byte(out), &parsed); err != nil {
			t.Fatalf("parse request_secret output: %v (%s)", err, out)
		}
		if reuse != "" && str(parsed, "reuse") != reuse {
			t.Fatalf("request_secret output reuse = %q, want %q", str(parsed, "reuse"), reuse)
		}
		return str(parsed, "secretRef")
	case <-time.After(5 * time.Second):
		t.Fatal("request_secret did not unblock after submit")
	}
	return ""
}

func TestHostExecApprovalGateAndSecretEnvRedaction(t *testing.T) {
	t.Setenv("HIRDFORGE_WORKBENCH_KEYRING_KEY", "should-never-leak-to-host-exec-subprocess")
	t.Setenv("HIRDFORGE_WORKBENCH_BEARER_TOKEN", "should-also-never-leak")

	ts := newTestServerWith(t, nil)
	ts.srv.keychain = newSyncKeychain()
	repo := newCommittedRepo(t)
	proj := ts.openProject(repo, nil)
	code, th := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+str(proj, "id")+"/threads", map[string]any{
		"title": "Host Exec Gate",
	})
	if code != http.StatusCreated {
		t.Fatalf("create thread: %d", code)
	}
	tid := str(th, "id")
	sesID := "s_hostexec_1"

	// In modeStandard, host_exec MUST pause for operator approval and not burn
	// secretRefs when rejected.
	ses := Session{ID: sesID, ThreadID: tid, Mode: modeStandard}
	turnIO := makeTestTurnIO(ts.srv, ses, str(th, "worktree_path"), "u_host_1")
	srvCfg, cleanup, err := ts.srv.openTurnMCPBridge(context.Background(), turnIO)
	if err != nil {
		t.Fatalf("openTurnMCPBridge: %v", err)
	}
	defer cleanup()

	secretSentinel := "test-once+fixture/00000000001=="
	sref := submitSecretForTest(t, ts, tid, sesID, "Vault Once Token", "once", secretSentinel)

	outsideDir := t.TempDir()

	// 1. Reject the first host_exec call -> MUST NOT burn the once secretRef!
	type callOut struct {
		code int
		resp map[string]any
	}
	rejCh := make(chan callOut, 1)
	go func() {
		c, r := mcpPost(t, srvCfg.URL, srvCfg.Headers["Authorization"], map[string]any{
			"jsonrpc": "2.0", "id": 101, "method": "tools/call",
			"params": map[string]any{
				"name": hostExecToolName,
				"arguments": map[string]any{
					"command":   "echo should-not-run",
					"cwd":       outsideDir,
					"secretEnv": map[string]any{"VAULT_TOKEN": sref},
				},
			},
		})
		rejCh <- callOut{c, r}
	}()

	decID1 := waitForPendingHeldDecision(t, ts, tid, hostExecToolName)
	code, _ = ts.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+decID1+"/decision", map[string]any{
		"verdict": "reject",
		"reason":  "not that command",
	})
	if code != http.StatusOK {
		t.Fatalf("reject decision status = %d", code)
	}
	rejOut := <-rejCh
	if isErr, _ := obj(rejOut.resp, "result")["isError"].(bool); !isErr {
		t.Fatalf("expected rejected host_exec to return isError=true: %+v", rejOut.resp)
	}
	// Verify secretRef is STILL available (unburned) after rejection.
	refAfterReject, ok := ts.srv.store.GetSecretRef(sref)
	if !ok || refAfterReject.State != storepkg.SecretRefAvailable {
		t.Fatalf("secretRef after rejected host_exec = (%+v, ok=%v), want available", refAfterReject, ok)
	}

	// 2. Approve a host_exec call running outside the worktree that tries to echo
	// raw, base64, URL-escaped secret AND prints HIRDFORGE_WORKBENCH_* env vars.
	b64 := base64.StdEncoding.EncodeToString([]byte(secretSentinel))
	urlEsc := url.QueryEscape(secretSentinel)
	script := `pwd; ` +
		`printf 'LEN=%d\n' "${#VAULT_TOKEN}"; ` +
		`printf 'RAW=%s\n' "$VAULT_TOKEN"; ` +
		`printf 'B64=%s\n' "$(printf '%s' "$VAULT_TOKEN" | base64 -w0)"; ` +
		`printf 'URL=%s\n' ` + "'" + urlEsc + "'" + `; ` +
		`printf 'ERR=%s\n' "$VAULT_TOKEN" >&2; ` +
		`printf 'WB_ENV_COUNT=%s\n' "$(env | grep -ci '^HIRDFORGE_WORKBENCH_' || true)"`

	appCh := make(chan callOut, 1)
	go func() {
		c, r := mcpPost(t, srvCfg.URL, srvCfg.Headers["Authorization"], map[string]any{
			"jsonrpc": "2.0", "id": 102, "method": "tools/call",
			"params": map[string]any{
				"name": hostExecToolName,
				"arguments": map[string]any{
					"command":   script,
					"cwd":       outsideDir,
					"secretEnv": map[string]any{"VAULT_TOKEN": sref},
				},
			},
		})
		appCh <- callOut{c, r}
	}()

	decID2 := waitForPendingHeldDecision(t, ts, tid, hostExecToolName)
	code, _ = ts.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/held/"+decID2+"/decision", map[string]any{
		"verdict": "approve",
	})
	if code != http.StatusOK {
		t.Fatalf("approve decision status = %d", code)
	}
	appOut := <-appCh
	resObj := obj(appOut.resp, "result")
	if isErr, _ := resObj["isError"].(bool); isErr {
		t.Fatalf("approved host_exec returned isError=true: %+v", resObj)
	}
	content, _ := resObj["content"].([]any)
	text := str(content[0].(map[string]any), "text")

	// Zero secret leakage in raw, base64, or URL-escaped form!
	for _, forbidden := range []string{secretSentinel, b64, urlEsc, "should-never-leak-to-host-exec-subprocess", "should-also-never-leak"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("secret or workbench env leaked in host_exec output! matched %q in:\n%s", forbidden, text)
		}
	}

	var parsed struct {
		ExitCode    int      `json:"exitCode"`
		Cwd         string   `json:"cwd"`
		Stdout      string   `json:"stdout"`
		Stderr      string   `json:"stderr"`
		InjectedEnv []string `json:"injectedEnv"`
	}
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		t.Fatalf("parse host_exec JSON: %v (%s)", err, text)
	}
	if parsed.ExitCode != 0 {
		t.Fatalf("exitCode = %d, stderr=%s", parsed.ExitCode, parsed.Stderr)
	}
	if parsed.Cwd != outsideDir {
		t.Fatalf("cwd = %q, want %q", parsed.Cwd, outsideDir)
	}
	if !strings.Contains(parsed.Stdout, "LEN=31") {
		t.Fatalf("expected VAULT_TOKEN length 31 injected into subprocess, stdout:\n%s", parsed.Stdout)
	}
	if !strings.Contains(parsed.Stdout, "RAW=[REDACTED:VAULT_TOKEN]") ||
		!strings.Contains(parsed.Stdout, "B64=[REDACTED:VAULT_TOKEN]") ||
		!strings.Contains(parsed.Stdout, "URL=[REDACTED:VAULT_TOKEN]") ||
		!strings.Contains(parsed.Stderr, "ERR=[REDACTED:VAULT_TOKEN]") {
		t.Fatalf("expected [REDACTED:VAULT_TOKEN] markers in stdout/stderr:\nstdout=%s\nstderr=%s", parsed.Stdout, parsed.Stderr)
	}
	if !strings.Contains(parsed.Stdout, "WB_ENV_COUNT=0") {
		t.Fatalf("expected HIRDFORGE_WORKBENCH_* env vars stripped, stdout:\n%s", parsed.Stdout)
	}

	// 3. Verify once secretRef is now consumed and deleted from keychain.
	refAfterUse, _ := ts.srv.store.GetSecretRef(sref)
	if refAfterUse.State != storepkg.SecretRefConsumed || refAfterUse.UseCount != 1 {
		t.Fatalf("once ref after use = %+v, want consumed use_count=1", refAfterUse)
	}
	if _, kerr := ts.srv.keychain.Get(refAfterUse.KeychainAccount); kerr == nil {
		t.Fatal("expected keychain slot deleted after once consumption")
	}

	// 4. Verify zero secret sentinel bytes exist in state.sqlite on disk.
	dbBytes, err := os.ReadFile(filepath.Join(ts.srv.dataDir, "state.sqlite"))
	if err == nil && strings.Contains(string(dbBytes), secretSentinel) {
		t.Fatal("secret sentinel found inside state.sqlite!")
	}
}

func TestHostExecTurnScopedSecretReuseAndAutoRevoke(t *testing.T) {
	ts := newTestServerWith(t, nil)
	ts.srv.keychain = newSyncKeychain()
	repo := newCommittedRepo(t)
	proj := ts.openProject(repo, nil)
	code, th := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+str(proj, "id")+"/threads", map[string]any{
		"title": "Host Exec Turn Lease",
	})
	if code != http.StatusCreated {
		t.Fatalf("create thread: %d", code)
	}
	tid := str(th, "id")
	sesA := "s_turn_lease_A"
	sesB := "s_turn_lease_B"

	fixtureVal := "wb-turn-lease-fixture-" + "00001"
	turnRef := submitSecretForTest(t, ts, tid, sesA, "Vault 1h Token", "turn", fixtureVal)

	// Run 2 consecutive host_exec calls inside sesA using the SAME turnRef.
	toolA := &hostExecTool{server: ts.srv, threadID: tid, sessionID: sesA, ctx: context.Background()}
	for step := 1; step <= 2; step++ {
		res := toolA.Execute(map[string]any{
			"command":   `printf 'STEP=%d LEN=%d ECHO=%s\n' ` + string(rune('0'+step)) + ` "${#VAULT_TOKEN}" "$VAULT_TOKEN"`,
			"secretEnv": map[string]any{"VAULT_TOKEN": turnRef},
		})
		if res.Error != "" {
			t.Fatalf("step %d error: %s", step, res.Error)
		}
		if strings.Contains(res.Output, fixtureVal) {
			t.Fatalf("step %d leaked secret in output: %s", step, res.Output)
		}
		if !strings.Contains(res.Output, "[REDACTED:VAULT_TOKEN]") {
			t.Fatalf("step %d missing redaction marker: %s", step, res.Output)
		}
	}
	refRec, ok := ts.srv.store.GetSecretRef(turnRef)
	if !ok || refRec.State != storepkg.SecretRefAvailable || refRec.UseCount != 2 {
		t.Fatalf("turn ref after 2 uses = %+v, want available use_count=2", refRec)
	}

	// Another session on the same thread MUST be rejected.
	toolB := &hostExecTool{server: ts.srv, threadID: tid, sessionID: sesB, ctx: context.Background()}
	resOther := toolB.Execute(map[string]any{
		"command":   "true",
		"secretEnv": map[string]any{"VAULT_TOKEN": turnRef},
	})
	if resOther.Error == "" || !strings.Contains(resOther.Error, "different session") {
		t.Fatalf("expected different-session refusal, got %+v", resOther)
	}

	// Ending sesA revokes the turn lease and deletes its keychain slot immediately.
	ts.srv.revokeSessionSecrets(sesA, "turn ended")
	refAfterEnd, _ := ts.srv.store.GetSecretRef(turnRef)
	if refAfterEnd.State != storepkg.SecretRefRevoked {
		t.Fatalf("turn ref after revokeSessionSecrets = %s, want revoked", refAfterEnd.State)
	}
	if _, kerr := ts.srv.keychain.Get(refAfterEnd.KeychainAccount); kerr == nil {
		t.Fatal("expected keychain slot deleted on turn end")
	}
	resAfterEnd := toolA.Execute(map[string]any{
		"command":   "true",
		"secretEnv": map[string]any{"VAULT_TOKEN": turnRef},
	})
	if resAfterEnd.Error == "" || !strings.Contains(resAfterEnd.Error, "revoked") {
		t.Fatalf("expected revoked error after turn end, got %+v", resAfterEnd)
	}

	// Restart recovery revokes any surviving turn-scoped refs while preserving once refs.
	turnRef2 := submitSecretForTest(t, ts, tid, sesB, "Crash Turn Token", "turn", "test-crash-turn-fixture")
	onceRef := submitSecretForTest(t, ts, tid, sesB, "Surviving Once Token", "once", "test-surviving-once-fixture")
	ts.srv.revokeTurnSecretRefsOnRecovery()
	if r2, _ := ts.srv.store.GetSecretRef(turnRef2); r2.State != storepkg.SecretRefRevoked {
		t.Fatalf("turnRef2 after recovery = %s, want revoked", r2.State)
	}
	if rOnce, _ := ts.srv.store.GetSecretRef(onceRef); rOnce.State != storepkg.SecretRefAvailable {
		t.Fatalf("onceRef after recovery = %s, want available", rOnce.State)
	}
}

func TestHostExecTimeoutKillsProcessGroup(t *testing.T) {
	ts := newTestServerWith(t, nil)
	ts.srv.keychain = newSyncKeychain()
	repo := newCommittedRepo(t)
	proj := ts.openProject(repo, nil)
	_, th := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+str(proj, "id")+"/threads", map[string]any{
		"title": "Host Exec Timeout",
	})
	tid := str(th, "id")

	tool := &hostExecTool{server: ts.srv, threadID: tid, sessionID: "s_to", ctx: context.Background()}
	start := time.Now()
	res := tool.Execute(map[string]any{
		"command":   "sleep 30 & wait",
		"timeoutMs": 1000,
	})
	elapsed := time.Since(start)
	if res.Error != "" {
		t.Fatalf("unexpected tool error: %s", res.Error)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("host_exec timeout took too long: %v (process group not killed?)", elapsed)
	}
	var parsed struct {
		TimedOut bool `json:"timedOut"`
		ExitCode int  `json:"exitCode"`
	}
	if err := json.Unmarshal([]byte(res.Output), &parsed); err != nil {
		t.Fatalf("parse output: %v (%s)", err, res.Output)
	}
	if !parsed.TimedOut || parsed.ExitCode == 0 {
		t.Fatalf("expected timedOut=true exitCode!=0, got %+v", parsed)
	}
}

func TestHostExecUnmanagedRunsWithoutApprovalAndRedactsSecret(t *testing.T) {
	t.Setenv("HIRDFORGE_WORKBENCH_KEYRING_KEY", "should-never-leak-unmanaged")

	ts := newTestServerWith(t, nil)
	ts.srv.keychain = newSyncKeychain()
	repo := newCommittedRepo(t)
	proj := ts.openProject(repo, nil)
	code, th := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+str(proj, "id")+"/threads", map[string]any{
		"title": "Host Exec Unmanaged",
	})
	if code != http.StatusCreated {
		t.Fatalf("create thread: %d", code)
	}
	tid := str(th, "id")
	sesID := "s_hostexec_unmanaged_1"

	ses := Session{ID: sesID, ThreadID: tid, Mode: modeUnmanaged}
	turnIO := makeTestTurnIO(ts.srv, ses, str(th, "worktree_path"), "u_host_unmanaged_1")
	srvCfg, cleanup, err := ts.srv.openTurnMCPBridge(context.Background(), turnIO)
	if err != nil {
		t.Fatalf("openTurnMCPBridge: %v", err)
	}
	defer cleanup()

	secretSentinel := "wb-unmanaged-secret-fixture-999"
	sref := submitSecretForTest(t, ts, tid, sesID, "Unmanaged Turn Token", "turn", secretSentinel)

	// In unmanaged mode, host_exec MUST execute immediately without creating a pending hold.
	c, resp := mcpPost(t, srvCfg.URL, srvCfg.Headers["Authorization"], map[string]any{
		"jsonrpc": "2.0", "id": 301, "method": "tools/call",
		"params": map[string]any{
			"name": hostExecToolName,
			"arguments": map[string]any{
				"command":   `printf 'OK=%s WB_COUNT=%s\n' "$API_KEY" "$(env | grep -c '^HIRDFORGE_WORKBENCH_' || true)"`,
				"secretEnv": map[string]any{"API_KEY": sref},
			},
		},
	})
	if c != http.StatusOK {
		t.Fatalf("unmanaged host_exec HTTP = %d, want 200", c)
	}
	resObj, _ := resp["result"].(map[string]any)
	if isErr, _ := resObj["isError"].(bool); isErr {
		t.Fatalf("unmanaged host_exec returned error: %+v", resObj)
	}
	content, _ := resObj["content"].([]any)
	first, _ := content[0].(map[string]any)
	text, _ := first["text"].(string)
	if strings.Contains(text, secretSentinel) || strings.Contains(text, "should-never-leak-unmanaged") {
		t.Fatalf("secret leaked in unmanaged host_exec output: %s", text)
	}
	if !strings.Contains(text, "OK=[REDACTED:API_KEY] WB_COUNT=0") {
		t.Fatalf("unexpected unmanaged host_exec output: %s", text)
	}

	// Zero pending approval records should exist.
	_, heldBody := ts.reqJSON(http.MethodGet, "/api/v1/threads/"+tid+"/held", nil)
	if decisions, _ := heldBody["decisions"].([]any); len(decisions) != 0 {
		t.Fatalf("expected 0 held decisions in unmanaged mode, got %d: %+v", len(decisions), decisions)
	}
}

func TestHostExecPolicyAllowsRemoteSSHWhileBlockingWorkbenchSecrets(t *testing.T) {
	sshCmd := `ssh -o ConnectTimeout=5 buildhost 'sudo ls -la /var/lib/one/.ssh/ 2>&1 || true'`
	// host_exec: free in unmanaged, held in managed/standard (never denied as .ssh).
	if tier, _, reason := classify(modeUnmanaged, hostExecToolName, map[string]any{"command": sshCmd}, "/tmp"); tier != tierFree {
		t.Fatalf("host_exec unmanaged ssh = (%s, %q), want free", tier, reason)
	}
	for _, mode := range []string{modeStandard, modeManaged} {
		if tier, _, reason := classify(mode, hostExecToolName, map[string]any{"command": sshCmd}, "/tmp"); tier != tierHeld {
			t.Fatalf("host_exec %s ssh = (%s, %q), want held", mode, tier, reason)
		}
	}
	// host_exec still hard-denies Workbench internal secret stores in every mode.
	for _, mode := range []string{modeStandard, modeManaged, modeUnmanaged} {
		if tier, _, _ := classify(mode, hostExecToolName, map[string]any{"command": "cat /etc/workbench-auth/token"}, "/tmp"); tier != tierDenied {
			t.Fatalf("host_exec %s workbench-auth = %s, want denied", mode, tier)
		}
	}
	// Sandboxed exec STILL hard-denies .ssh in every mode.
	for _, mode := range []string{modeStandard, modeManaged, modeUnmanaged} {
		if tier, _, _ := classify(mode, "exec", map[string]any{"command": sshCmd}, "/tmp"); tier != tierDenied {
			t.Fatalf("exec %s ssh = %s, want denied", mode, tier)
		}
	}
}
