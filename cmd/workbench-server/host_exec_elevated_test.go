package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/hostexec"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// stubOpsd is a scripted workbench-opsd on a temporary Unix socket.
type stubOpsd struct {
	mu        sync.Mutex
	sock      string
	enrolled  int
	createErr int      // non-zero: POST /v1/requests answers this status
	states    []string // successive poll answers; last one repeats
	reason    string
	execResp  hostexec.ExecuteResponse
	calls     []string
	gotSecret map[string]string
	gotCreate hostexec.CreateRequest
	cancelled chan struct{}
}

func newStubOpsd(t *testing.T) *stubOpsd {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "opsd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	st := &stubOpsd{sock: filepath.Join(dir, "c.sock"), enrolled: 1, cancelled: make(chan struct{}, 4)}
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	rec := func(s string) { st.mu.Lock(); st.calls = append(st.calls, s); st.mu.Unlock() }
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, r *http.Request) {
		rec("health")
		reply(w, 200, hostexec.HealthResponse{OK: true, Protocol: 1, Enrolled: st.enrolled})
	})
	mux.HandleFunc("POST /v1/requests", func(w http.ResponseWriter, r *http.Request) {
		rec("create")
		if st.createErr != 0 {
			reply(w, st.createErr, hostexec.ErrorBody{Error: hostexec.ErrorDetail{Code: "refused", Message: "screen hit"}})
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&st.gotCreate)
		reply(w, 201, hostexec.CreateResponse{ID: "opr_TEST", Digest: "sha256:x", Short: "3f9a-c21e", State: "awaiting_confirmation",
			ConfirmURL: "https://ops.example/r/opr_TEST", ExpiresAt: "2026-12-01T00:00:00Z", ExecToken: "tok"})
	})
	mux.HandleFunc("GET /v1/requests/{id}", func(w http.ResponseWriter, r *http.Request) {
		rec("poll")
		st.mu.Lock()
		s := st.states[0]
		if len(st.states) > 1 {
			st.states = st.states[1:]
		}
		st.mu.Unlock()
		if s == "hang" {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return
		}
		reply(w, 200, hostexec.StatusResponse{ID: "opr_TEST", State: s, RejectReason: st.reason})
	})
	mux.HandleFunc("POST /v1/requests/{id}/execute", func(w http.ResponseWriter, r *http.Request) {
		rec("execute")
		var in hostexec.ExecuteRequest
		_ = json.NewDecoder(r.Body).Decode(&in)
		st.mu.Lock()
		st.gotSecret = in.SecretEnv
		st.mu.Unlock()
		reply(w, 200, st.execResp)
	})
	mux.HandleFunc("DELETE /v1/requests/{id}", func(w http.ResponseWriter, r *http.Request) {
		rec("delete")
		st.cancelled <- struct{}{}
		reply(w, 200, hostexec.CancelResponse{State: "cancelled"})
	})
	ln, err := net.Listen("unix", st.sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(mux)
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return st
}

func (st *stubOpsd) called(name string) int {
	st.mu.Lock()
	defer st.mu.Unlock()
	n := 0
	for _, c := range st.calls {
		if c == name {
			n++
		}
	}
	return n
}

func elevatedTool(t *testing.T, st *stubOpsd, depth int, ctx context.Context) (*hostExecTool, *testServer, string, string) {
	t.Helper()
	ts := newUnixTestServer(t)
	ts.srv.keychain = newSyncKeychain()
	if st != nil {
		ts.srv.cfg.OpsdSocket = st.sock
	}
	proj := ts.openProject(newCommittedRepo(t), nil)
	code, th := ts.reqJSON(http.MethodPost, "/api/v1/projects/"+str(proj, "id")+"/threads", map[string]any{"title": "elev"})
	if code != http.StatusCreated {
		t.Fatalf("create thread: %d", code)
	}
	tid := str(th, "id")
	if ctx == nil {
		ctx = context.Background()
	}
	return &hostExecTool{server: ts.srv, threadID: tid, sessionID: "s_elev", ctx: ctx, depth: depth}, ts, tid, "s_elev"
}

func TestParseHostExecElevation(t *testing.T) {
	ok := []struct {
		args  map[string]any
		elev  bool
		runAs string
	}{
		{map[string]any{}, false, ""},
		{map[string]any{"elevated": false}, false, ""},
		{map[string]any{"elevated": true}, true, "kit"},
		{map[string]any{"elevated": true, "runAs": "root"}, true, "root"},
		{map[string]any{"elevated": true, "run_as": "root", "runAs": "root"}, true, "root"},
		{map[string]any{"elevated": nil}, false, ""},
	}
	for i, c := range ok {
		e, r, err := parseHostExecElevation(c.args)
		if err != nil || e != c.elev || r != c.runAs {
			t.Errorf("case %d: (%v,%q,%v)", i, e, r, err)
		}
	}
	bad := []map[string]any{
		{"elevated": "true"}, {"elevated": 1.0}, {"elevated": true, "runAs": "admin"},
		{"elevated": true, "runAs": 5.0}, {"runAs": "kit"}, {"elevated": false, "run_as": "root"},
		{"elevated": true, "runAs": "kit", "run_as": "root"},
	}
	for i, a := range bad {
		if _, _, err := parseHostExecElevation(a); err == nil {
			t.Errorf("bad case %d accepted: %v", i, a)
		}
	}
}

func TestHostExecElevatedPolicyTable(t *testing.T) {
	base := map[string]any{"command": "docker restart caddy", "elevated": true}
	with := func(kv ...any) map[string]any {
		m := map[string]any{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	for _, mode := range []string{modeManaged, modeStandard, modeUnmanaged} {
		for name, args := range map[string]map[string]any{
			"kit":      base,
			"root":     with("runAs", "root"),
			"git push": with("command", "git push origin main"),
			"secret":   with("secretEnv", map[string]any{"VAULT_TOKEN": "sref_1"}),
		} {
			p := newTieredPolicy(nil, "t", "s", mode, "/ws", nil, nil, nil)
			p.setOpsdConfigured(true)
			tier, rule, reason := p.classifyEffectForTest(hostExecToolName, args)
			if tier != tierHeld || rule != ruleHostExecElevated {
				t.Errorf("%s/%s: (%s,%s,%q) want held/%s", mode, name, tier, rule, reason, ruleHostExecElevated)
			}
			if name == "secret" && (!strings.Contains(reason, "VAULT_TOKEN") || strings.Contains(reason, "sref_1")) {
				t.Errorf("reason %q must name key, never ref/value", reason)
			}
			if name == "root" && !strings.Contains(reason, "as root") {
				t.Errorf("reason %q", reason)
			}
			// unconfigured → denied loudly, in every mode.
			p.setOpsdConfigured(false)
			tier, rule, _ = p.classifyEffectForTest(hostExecToolName, args)
			if tier != tierDenied || rule != ruleHostExecElevatedUnavailable {
				t.Errorf("%s/%s unconfigured: (%s,%s)", mode, name, tier, rule)
			}
		}
		p := newTieredPolicy(nil, "t", "s", mode, "/ws", nil, nil, nil)
		p.setOpsdConfigured(true)
		for name, args := range map[string]map[string]any{
			"bad runAs":       with("runAs", "admin"),
			"runAs w/o elev":  {"command": "ls", "runAs": "root"},
			"elevated string": {"command": "ls", "elevated": "true"},
			"forbidden env":   with("secretEnv", map[string]any{"USER": "sref_1"}),
			"too many":        with("secretEnv", map[string]any{"A": "s", "B": "s", "C": "s", "D": "s", "E": "s", "F": "s", "G": "s", "H": "s", "I": "s"}),
		} {
			tier, rule, _ := p.classifyEffectForTest(hostExecToolName, args)
			if tier != tierDenied {
				t.Errorf("%s/%s: tier %s want denied (%s)", mode, name, tier, rule)
			}
		}
		// opsd's own paths: denied even though elevated would otherwise be held.
		tier, rule, _ := p.classifyEffectForTest(hostExecToolName, with("command", "systemctl stop workbench-opsd"))
		if tier != tierDenied || rule != ruleHostExecCatastrophic {
			t.Errorf("%s opsd tamper: (%s,%s)", mode, tier, rule)
		}
		// Plain (non-elevated) behaviour unchanged by D57.
		tier, rule, _ = p.classifyEffectForTest(hostExecToolName, map[string]any{"command": "ls"})
		wantT, wantR := tierHeld, ruleHostExec
		if mode == modeUnmanaged {
			wantT, wantR = tierFree, ruleHostExecUnmanaged
		}
		if tier != wantT || rule != wantR {
			t.Errorf("%s plain: (%s,%s)", mode, tier, rule)
		}
	}
}

func (p *tieredPolicy) classifyEffectForTest(tool string, args map[string]any) (string, string, string) {
	return classifyFull(p.mode, tool, args, p.workspace, p.artifactsDir, p.companions, p.opsdConfigured)
}

func TestHostExecElevatedUnreachableSpawnsNothingAndBurnsNothing(t *testing.T) {
	tool, ts, tid, sid := elevatedTool(t, nil, 0, nil)
	ts.srv.cfg.OpsdSocket = filepath.Join(t.TempDir(), "nope.sock")
	sref := submitSecretForTest(t, ts, tid, sid, "tok", "once", "s3cret-value-1")
	res := tool.Execute(map[string]any{"command": "true", "elevated": true, "secretEnv": map[string]any{"K": sref}})
	if !strings.Contains(res.Error, "elevated unavailable: workbench-opsd not reachable at") {
		t.Fatalf("error = %q", res.Error)
	}
	ref, _ := ts.srv.store.GetSecretRef(sref)
	if ref.State != storepkg.SecretRefAvailable {
		t.Fatalf("secret ref burned on unreachable opsd: %+v", ref)
	}
}

func TestHostExecElevatedUnconfiguredAndNoApprover(t *testing.T) {
	tool, _, _, _ := elevatedTool(t, nil, 0, nil)
	if res := tool.Execute(map[string]any{"command": "true", "elevated": true}); !strings.Contains(res.Error, "not configured") {
		t.Fatalf("unconfigured: %q", res.Error)
	}
	st := newStubOpsd(t)
	st.enrolled = 0
	tool, _, _, _ = elevatedTool(t, st, 0, nil)
	if res := tool.Execute(map[string]any{"command": "true", "elevated": true}); !strings.Contains(res.Error, "no approver enrolled") {
		t.Fatalf("no approver: %q", res.Error)
	}
	if st.called("create") != 0 {
		t.Fatal("proposal created without an enrolled approver")
	}
}

func TestHostExecElevatedRejectedAndExpiredNeverBurnSecret(t *testing.T) {
	for _, tc := range []struct{ state, want string }{
		{"rejected", "rejected on ops console: nope"},
		{"expired", "confirmation expired"},
	} {
		st := newStubOpsd(t)
		st.states = []string{"awaiting_confirmation", tc.state}
		st.reason = "nope"
		tool, ts, tid, sid := elevatedTool(t, st, 0, nil)
		sref := submitSecretForTest(t, ts, tid, sid, "tok", "once", "s3cret-value-2")
		res := tool.Execute(map[string]any{"command": "true", "elevated": true, "secretEnv": map[string]any{"K": sref}})
		if !strings.Contains(res.Error, tc.want) {
			t.Fatalf("%s: error %q", tc.state, res.Error)
		}
		ref, _ := ts.srv.store.GetSecretRef(sref)
		if ref.State != storepkg.SecretRefAvailable || ref.UseCount != 0 {
			t.Fatalf("%s burned the secret ref: %+v", tc.state, ref)
		}
		if st.called("execute") != 0 {
			t.Fatalf("%s: execute was called", tc.state)
		}
		// opsd was only ever told names, never values.
		if len(st.gotCreate.SecretEnvKeys) != 1 || st.gotCreate.SecretEnvKeys[0] != "K" {
			t.Fatalf("create keys = %v", st.gotCreate.SecretEnvKeys)
		}
	}
}

func TestHostExecElevatedConfirmedBurnsOnceAndRedacts(t *testing.T) {
	st := newStubOpsd(t)
	st.states = []string{"awaiting_confirmation", "confirmed"}
	const secret = "s3cret-value-3-xyz"
	st.execResp = hostexec.ExecuteResponse{ID: "opr_TEST", Stdout: "leak " + secret + " end", Stderr: "e " + secret,
		Cwd: "/root", AuditSeq: 42, RunAs: "root"}
	tool, ts, tid, sid := elevatedTool(t, st, 0, nil)
	sref := submitSecretForTest(t, ts, tid, sid, "tok", "once", secret)
	res := tool.Execute(map[string]any{"command": "true", "elevated": true, "runAs": "root", "secretEnv": map[string]any{"K": sref}})
	if res.Error != "" {
		t.Fatalf("error: %s", res.Error)
	}
	if strings.Contains(res.Output, secret) {
		t.Fatalf("secret leaked: %s", res.Output)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(res.Output), &out); err != nil {
		t.Fatal(err)
	}
	if out["elevated"] != true || out["runAs"] != "root" || out["opsdRequestId"] != "opr_TEST" || out["auditSeq"].(float64) != 42 {
		t.Fatalf("out = %v", out)
	}
	if !strings.Contains(out["stdout"].(string), "[REDACTED:K]") {
		t.Fatalf("stdout not redacted: %v", out["stdout"])
	}
	if st.gotSecret["K"] != secret {
		t.Fatal("secret not delivered to execute")
	}
	ref, _ := ts.srv.store.GetSecretRef(sref)
	if ref.State != storepkg.SecretRefConsumed || ref.UseCount != 1 {
		t.Fatalf("ref after confirm = %+v", ref)
	}
	if st.called("execute") != 1 || st.gotCreate.RunAs != "root" || st.gotCreate.Cwd != "" {
		t.Fatalf("calls=%v create=%+v (cwd must stay empty, never the worktree)", st.calls, st.gotCreate)
	}
}

func TestHostExecElevatedCancelSendsDelete(t *testing.T) {
	st := newStubOpsd(t)
	st.states = []string{"hang"}
	ctx, cancel := context.WithCancel(context.Background())
	tool, ts, tid, sid := elevatedTool(t, st, 0, ctx)
	sref := submitSecretForTest(t, ts, tid, sid, "tok", "once", "s3cret-value-4")
	done := make(chan toolpkg.ToolResult, 1)
	go func() {
		done <- tool.Execute(map[string]any{"command": "true", "elevated": true, "secretEnv": map[string]any{"K": sref}})
	}()
	deadline := time.After(5 * time.Second)
	for st.called("poll") == 0 {
		select {
		case <-deadline:
			t.Fatal("never polled")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	select {
	case res := <-done:
		if !strings.Contains(res.Error, "cancelled") {
			t.Fatalf("error %q", res.Error)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Execute did not return after cancel")
	}
	select {
	case <-st.cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("DELETE not sent on cancel")
	}
	if ref, _ := ts.srv.store.GetSecretRef(sref); ref.State != storepkg.SecretRefAvailable {
		t.Fatalf("cancel burned the ref: %+v", ref)
	}
}

func TestHostExecElevatedRefusedByOpsdIsLoud(t *testing.T) {
	st := newStubOpsd(t)
	st.createErr = 403
	tool, _, _, _ := elevatedTool(t, st, 0, nil)
	res := tool.Execute(map[string]any{"command": "true", "elevated": true})
	if !strings.Contains(res.Error, "refused the request") || st.called("execute") != 0 {
		t.Fatalf("error %q calls %v", res.Error, st.calls)
	}
}

func TestHostExecElevatedDepthOneRefused(t *testing.T) {
	st := newStubOpsd(t)
	tool, _, _, _ := elevatedTool(t, st, 1, nil)
	res := tool.Execute(map[string]any{"command": "true", "elevated": true})
	if !strings.Contains(res.Error, "not available to child sessions") {
		t.Fatalf("error %q", res.Error)
	}
	if len(st.calls) != 0 {
		t.Fatalf("opsd contacted from depth 1: %v", st.calls)
	}
}

func TestHostExecDepthOneNotRegistered(t *testing.T) {
	ts := newUnixTestServer(t)
	for _, n := range ts.srv.builtinWorkbenchToolNames(true) {
		if n == hostExecToolName {
			t.Fatal("host_exec registered for child sessions")
		}
	}
	found := false
	for _, n := range ts.srv.builtinWorkbenchToolNames(false) {
		found = found || n == hostExecToolName
	}
	if !found {
		t.Fatal("host_exec missing at depth 0")
	}
}

func TestHostExecOptionalParametersKeepRequiredOnlyCommand(t *testing.T) {
	tool := &hostExecTool{}
	if p := tool.Parameters(); len(p) != 1 || p["command"] == "" {
		t.Fatalf("Parameters() must stay required-only: %v", p)
	}
	for _, k := range []string{"cwd", "timeoutMs", "secretEnv", "elevated", "runAs"} {
		if tool.OptionalParameters()[k] == "" {
			t.Errorf("missing optional parameter %s", k)
		}
	}
}

func TestOpsdStatusEndpoint(t *testing.T) {
	st := newStubOpsd(t)
	ts := newUnixTestServer(t)
	code, body := ts.reqJSON(http.MethodGet, "/api/v1/opsd/status", nil)
	if code != 200 || body["configured"] != false {
		t.Fatalf("unconfigured: %d %v", code, body)
	}
	ts.srv.cfg.OpsdSocket = st.sock
	code, body = ts.reqJSON(http.MethodGet, "/api/v1/opsd/status", nil)
	if code != 200 || body["reachable"] != true {
		t.Fatalf("configured: %d %v", code, body)
	}
	ts.srv.cfg.OpsdSocket = filepath.Join(t.TempDir(), "x.sock")
	_, body = ts.reqJSON(http.MethodGet, "/api/v1/opsd/status", nil)
	if body["reachable"] != false || body["error"] == nil {
		t.Fatalf("unreachable not loud: %v", body)
	}
}

// F4: the idle-gated promoter must stay server-only; a root daemon must never
// auto-install a release asset the agent's token can publish.
//
// The promoter scripts are internal fleet scripts excluded from the public
// export, so the check skips when none are present -- but a partially missing
// set still fails loudly in the internal repo.
func TestPromoterNeverReferencesOpsd(t *testing.T) {
	var missing []string
	found := 0
	for _, f := range []string{"workbench-promote.sh", "promote-daily.sh", "test-workbench-promote.sh"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "scripts", f))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				missing = append(missing, f)
				continue
			}
			t.Fatal(err)
		}
		found++
		if strings.Contains(strings.ToLower(string(b)), "opsd") {
			t.Errorf("scripts/%s references opsd (D57 F4)", f)
		}
	}
	if found == 0 {
		t.Skip("internal promoter scripts not present in public export")
	}
	if len(missing) > 0 {
		t.Fatalf("missing internal promoter scripts: %v", missing)
	}
}

// newUnixTestServer is newTestServerWith served over a Unix socket instead of
// loopback TCP, so the elevated tests also run where TCP connect is blocked.
func newUnixTestServer(t *testing.T) *testServer {
	t.Helper()
	cfg := Config{Addr: "127.0.0.1:0", DataDir: t.TempDir(), Models: []string{"qwen"}, DefaultModel: "qwen"}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	stopServerBackground(t, srv)
	dir, err := os.MkdirTemp("/tmp", "wbts")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewUnstartedServer(srv.Handler())
	hs.Listener = ln
	hs.Start()
	t.Cleanup(hs.Close)
	hs.URL = "http://unix"
	hs.Client().Transport = &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sock)
	}}
	return &testServer{t: t, ts: hs, srv: srv, dataDir: cfg.DataDir}
}

// D57 stage-2 audit (finding 1): an elevated command or cwd that would show
// the approver something other than what runs is denied before any held card
// exists, in every mode — and a plain (non-elevated) D56 call is unaffected.
func TestHostExecElevatedDisplayUnsafeDenied(t *testing.T) {
	for _, mode := range []string{modeManaged, modeStandard, modeUnmanaged} {
		p := newTieredPolicy(nil, "t", "s", mode, "/ws", nil, nil, nil)
		p.setOpsdConfigured(true)
		for name, args := range map[string]map[string]any{
			"cr":   {"command": "rm -rf /etc/kws\rdocker inspect caddy", "elevated": true},
			"ansi": {"command": "x\x1b[2Kdocker ps", "elevated": true},
			"bidi": {"command": "echo \u202eabc", "elevated": true},
			"cwd":  {"command": "ls", "cwd": "/srv/a\nb", "elevated": true},
		} {
			tier, rule, _ := p.classifyEffectForTest(hostExecToolName, args)
			if tier != tierDenied || rule != ruleHostExecElevatedInvalid {
				t.Errorf("%s/%s: (%s,%s) want denied/%s", mode, name, tier, rule, ruleHostExecElevatedInvalid)
			}
		}
		tier, _, _ := p.classifyEffectForTest(hostExecToolName, map[string]any{"command": "printf 'a\\rb'\r"})
		if tier == tierDenied {
			t.Errorf("%s: plain host_exec must not get the elevated display rule", mode)
		}
	}
}
