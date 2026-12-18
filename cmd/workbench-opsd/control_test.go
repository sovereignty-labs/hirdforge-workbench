package main

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/hostexec"
)

func req(cmd string) hostexec.CreateRequest {
	return hostexec.CreateRequest{Command: cmd, RunAs: "kit", Context: hostexec.RequestContext{ThreadID: "t_1"}}
}

func TestHealthAndCreate(t *testing.T) {
	e := newTestEnv(t)
	code, b := e.do(e.ctl, "GET", "/v1/health", nil, nil)
	if code != 200 || !strings.Contains(string(b), `"enrolled":1`) || !strings.Contains(string(b), `"approver_url":"https://ops.test"`) {
		t.Fatalf("health %d %s", code, b)
	}
	cr := e.mustCreate(t, req("docker inspect caddy"))
	if !strings.HasPrefix(cr.ID, "opr_") || len(cr.ID) != 4+26 {
		t.Fatalf("id %q", cr.ID)
	}
	if cr.State != "awaiting_confirmation" || cr.ConfirmURL != "https://ops.test/r/"+cr.ID || cr.ExecToken == "" ||
		len(cr.Short) != 9 || cr.Short != hostexec.Short(cr.Digest) {
		t.Fatalf("%+v", cr)
	}
	// default cwd is the identity home, never anything agent-supplied
	if !strings.Contains(e.auditText(t), `"cwd":"/home/user"`) {
		t.Fatal("default cwd not run_as home")
	}
}

func TestExecuteBeforeConfirmation409NoSpawn(t *testing.T) {
	e := newTestEnv(t)
	cr := e.mustCreate(t, req("true"))
	code, b := e.do(e.ctl, "POST", "/v1/requests/"+cr.ID+"/execute", tok(cr.ExecToken), hostexec.ExecuteRequest{})
	if code != 409 || errCode(b) != hostexec.CodeNotConfirmed {
		t.Fatalf("%d %s", code, b)
	}
	// absence of side effects: nothing spawned, nothing audited as started.
	if e.runner.Calls() != 0 || strings.Contains(e.auditText(t), "exec.started") {
		t.Fatal("process spawned before confirmation")
	}
}

func TestWrongTokenAndUnknown(t *testing.T) {
	e := newTestEnv(t)
	cr := e.mustCreate(t, req("true"))
	e.o.ApproveCLI(cr.ID)
	for _, c := range []struct{ m, p string }{{"GET", ""}, {"POST", "/execute"}, {"DELETE", ""}} {
		code, b := e.do(e.ctl, c.m, "/v1/requests/"+cr.ID+c.p, tok("nope"), hostexec.ExecuteRequest{})
		if code != 403 || errCode(b) != hostexec.CodeBadExecToken {
			t.Fatalf("%s%s: %d %s", c.m, c.p, code, b)
		}
	}
	if code, _ := e.do(e.ctl, "GET", "/v1/requests/opr_nope", tok("x"), nil); code != 404 {
		t.Fatal(code)
	}
	if e.runner.Calls() != 0 {
		t.Fatal("ran with wrong token")
	}
}

func TestSecretKeyMismatchThenExecuteOnceAndRedact(t *testing.T) {
	e := newTestEnv(t)
	e.runner.res = RunResult{Stdout: "got hunter2-value here\n", Stderr: "e", ExitCode: 3}
	r := req("echo $VAULT_TOKEN")
	r.SecretEnvKeys = []string{"VAULT_TOKEN"}
	cr := e.mustCreate(t, r)
	if e.o.ApproveCLI(cr.ID) != nil {
		t.Fatal()
	}
	for _, body := range []hostexec.ExecuteRequest{{}, {SecretEnv: map[string]string{"OTHER": "x"}}, {SecretEnv: map[string]string{"VAULT_TOKEN": "a", "X": "b"}}} {
		code, b := e.do(e.ctl, "POST", "/v1/requests/"+cr.ID+"/execute", tok(cr.ExecToken), body)
		if code != 400 || errCode(b) != hostexec.CodeSecretKeyMismatch {
			t.Fatalf("%d %s", code, b)
		}
	}
	if e.runner.Calls() != 0 || e.state(t, cr) != "confirmed" {
		t.Fatal("a bad body must not burn the confirmation")
	}
	code, b := e.do(e.ctl, "POST", "/v1/requests/"+cr.ID+"/execute", tok(cr.ExecToken), hostexec.ExecuteRequest{SecretEnv: map[string]string{"VAULT_TOKEN": "hunter2-value"}})
	if code != 200 || strings.Contains(string(b), "hunter2-value") || !strings.Contains(string(b), "[REDACTED:VAULT_TOKEN]") {
		t.Fatalf("%d %s", code, b)
	}
	if e.runner.last.Secrets["VAULT_TOKEN"] != "hunter2-value" || e.runner.last.Cwd != "/home/user" || e.runner.last.Identity.Name != "kit" {
		t.Fatalf("%+v", e.runner.last)
	}
	// replay
	code, b = e.do(e.ctl, "POST", "/v1/requests/"+cr.ID+"/execute", tok(cr.ExecToken), hostexec.ExecuteRequest{SecretEnv: map[string]string{"VAULT_TOKEN": "hunter2-value"}})
	if code != 409 || errCode(b) != hostexec.CodeAlreadyExecuted || e.runner.Calls() != 1 {
		t.Fatalf("replay %d %s calls=%d", code, b, e.runner.Calls())
	}
}

func TestConfirmationStale410AndProposalExpiry(t *testing.T) {
	e := newTestEnv(t)
	cr := e.mustCreate(t, req("true"))
	e.o.ApproveCLI(cr.ID)
	e.clk.Advance(121 * time.Second)
	code, b := e.do(e.ctl, "POST", "/v1/requests/"+cr.ID+"/execute", tok(cr.ExecToken), hostexec.ExecuteRequest{})
	if code != 410 || errCode(b) != hostexec.CodeConfirmationStale || e.runner.Calls() != 0 {
		t.Fatalf("%d %s", code, b)
	}
	// still 410 after the sweeper already moved it to expired
	e.o.Sweep()
	if code, _ := e.do(e.ctl, "POST", "/v1/requests/"+cr.ID+"/execute", tok(cr.ExecToken), hostexec.ExecuteRequest{}); code != 410 {
		t.Fatal(code)
	}

	cr2 := e.mustCreate(t, req("true"))
	e.clk.Advance(11 * time.Minute)
	if s := e.state(t, cr2); s != "expired" {
		t.Fatal(s)
	}
	code, b = e.do(e.ctl, "POST", "/v1/requests/"+cr2.ID+"/execute", tok(cr2.ExecToken), hostexec.ExecuteRequest{})
	if code != 409 {
		t.Fatalf("%d %s", code, b)
	}
	if !strings.Contains(e.auditText(t), "proposal.expired") {
		t.Fatal("expiry not audited")
	}
}

func TestCancel(t *testing.T) {
	e := newTestEnv(t)
	cr := e.mustCreate(t, req("true"))
	if code, _ := e.do(e.ctl, "DELETE", "/v1/requests/"+cr.ID, tok(cr.ExecToken), nil); code != 200 {
		t.Fatal(code)
	}
	if code, b := e.do(e.ctl, "DELETE", "/v1/requests/"+cr.ID, tok(cr.ExecToken), nil); code != 409 {
		t.Fatal(code, string(b))
	}
	if e.o.ApproveCLI(cr.ID) == nil {
		t.Fatal("approved a cancelled request")
	}
	code, _ := e.do(e.ctl, "POST", "/v1/requests/"+cr.ID+"/execute", tok(cr.ExecToken), hostexec.ExecuteRequest{})
	if code != 409 || e.runner.Calls() != 0 {
		t.Fatal(code)
	}
	if !strings.Contains(e.auditText(t), "proposal.cancelled") {
		t.Fatal("not audited")
	}
}

func TestValidationRefusals(t *testing.T) {
	e := newTestEnv(t, func(c *Config) {
		c.DenyCwdPrefixes = []string{"/home/user", "/tmp", "/var/tmp", "/dev/shm", "/run/user/1001"}
	})
	long := strings.Repeat("a", 20000)
	cases := []struct {
		name string
		r    hostexec.CreateRequest
		code int
	}{
		{"bad run_as", hostexec.CreateRequest{Command: "true", RunAs: "agent"}, 400},
		{"empty command", hostexec.CreateRequest{Command: "", RunAs: "kit"}, 400},
		{"long command", hostexec.CreateRequest{Command: long, RunAs: "kit"}, 400},
		{"nul", hostexec.CreateRequest{Command: "a\x00b", RunAs: "kit"}, 400},
		{"timeout low", hostexec.CreateRequest{Command: "true", RunAs: "kit", TimeoutMS: 5}, 400},
		{"forbidden key", hostexec.CreateRequest{Command: "true", RunAs: "kit", SecretEnvKeys: []string{"PATH"}}, 400},
		{"USER key", hostexec.CreateRequest{Command: "true", RunAs: "kit", SecretEnvKeys: []string{"USER"}}, 400},
		{"dup keys", hostexec.CreateRequest{Command: "true", RunAs: "kit", SecretEnvKeys: []string{"A", "A"}}, 400},
		{"screen sqlite", hostexec.CreateRequest{Command: "cat state.sqlite", RunAs: "kit"}, 403},
		{"screen wipefs", hostexec.CreateRequest{Command: "wipefs -a /dev/sdb", RunAs: "root"}, 403},
		{"screen opsd path", hostexec.CreateRequest{Command: "cat /etc/workbench-opsd/config.json", RunAs: "root"}, 403},
		{"screen opsd stop", hostexec.CreateRequest{Command: "systemctl stop workbench-opsd", RunAs: "root"}, 403},
		{"screen dd", hostexec.CreateRequest{Command: "dd if=x of=/dev/sda", RunAs: "root"}, 403},
		{"relative cwd", hostexec.CreateRequest{Command: "true", RunAs: "kit", Cwd: "rel"}, 403},
		{"tmp cwd", hostexec.CreateRequest{Command: "true", RunAs: "kit", Cwd: "/tmp"}, 403},
		{"agent home cwd", hostexec.CreateRequest{Command: "true", RunAs: "kit", Cwd: "/home/user"}, 403},
	}
	for _, c := range cases {
		c.r.Protocol = 1
		if code, b := e.do(e.ctl, "POST", "/v1/requests", nil, c.r); code != c.code {
			t.Errorf("%s: %d %s", c.name, code, b)
		}
	}
	if code, _ := e.do(e.ctl, "POST", "/v1/requests", nil, `{"protocol":1,"command":"x","bogus":1}`); code != 400 {
		t.Error("unknown field accepted")
	}
	if code, _ := e.do(e.ctl, "POST", "/v1/requests", nil, hostexec.CreateRequest{Protocol: 2, Command: "x"}); code != 400 {
		t.Error("protocol 2 accepted")
	}
	if !strings.Contains(e.auditText(t), "proposal.refused") || strings.Contains(e.auditText(t), "proposal.created") {
		t.Fatal("refusals must be audited and create nothing")
	}
	if e.runner.Calls() != 0 {
		t.Fatal("spawned")
	}
}

func TestNoApproverEnrolled503(t *testing.T) {
	e := newTestEnv(t)
	e.o.creds.Revoke(e.auth.credential().ID)
	if _, code, _ := e.create(t, req("true")); code != 503 {
		t.Fatal(code)
	}
}

func TestCwdOwnerAndPermissionChecks(t *testing.T) {
	uid := os.Getuid()
	e := newTestEnv(t, func(c *Config) { c.DenyCwdOwnerUIDs = []int{uid} })
	d := t.TempDir()
	r := req("true")
	r.Cwd = d
	if _, code, b := e.create(t, r); code != 403 || !strings.Contains(string(b), "owned by uid") {
		t.Fatalf("owned-by-agent cwd allowed: %d %s", code, b)
	}
	// a symlink must not launder a denied directory
	link := filepath.Join(t.TempDir(), "l")
	os.Symlink(d, link)
	r.Cwd = link
	if _, code, _ := e.create(t, r); code != 403 {
		t.Fatal("symlink laundering", code)
	}

	e2 := newTestEnv(t) // deny uid 99999: nothing owned by us is denied
	d2 := t.TempDir()
	r.Cwd = d2
	cr, code, b := e2.create(t, r)
	if code != 201 {
		t.Fatalf("clean cwd refused: %d %s", code, b)
	}
	_ = cr

	// world-writable without sticky
	d3 := filepath.Join(t.TempDir(), "ww")
	os.Mkdir(d3, 0o755)
	os.Chmod(d3, 0o777)
	r.Cwd = d3
	if _, code, b := e2.create(t, r); code != 403 || !strings.Contains(string(b), "world-writable") {
		t.Fatalf("%d %s", code, b)
	}
	// group-writable with a gid the agent belongs to
	d4 := filepath.Join(t.TempDir(), "gw")
	os.Mkdir(d4, 0o755)
	os.Chmod(d4, 0o770)
	st, _ := os.Stat(d4)
	gid := int(st.Sys().(*syscallStat).Gid)
	e2.o.cwd.agentGroups = func() map[int]bool { return map[int]bool{gid: true} }
	r.Cwd = d4
	if _, code, b := e2.create(t, r); code != 403 || !strings.Contains(string(b), "group-writable") {
		t.Fatalf("%d %s", code, b)
	}
	// nonexistent / file
	r.Cwd = filepath.Join(d2, "missing")
	if _, code, _ := e2.create(t, r); code != 403 {
		t.Fatal(code)
	}
}

func TestPendingAndRateLimits(t *testing.T) {
	e := newTestEnv(t, func(c *Config) { c.MaxPending = 2 })
	e.mustCreate(t, req("true"))
	e.mustCreate(t, req("true"))
	_, code, b := e.create(t, req("true"))
	if code != 429 || errCode(b) != hostexec.CodeTooManyPending {
		t.Fatalf("%d %s", code, b)
	}
	e.clk.Advance(11 * time.Minute) // both expire -> room again
	e.mustCreate(t, req("true"))

	e2 := newTestEnv(t, func(c *Config) { c.MaxPending = 100; c.MaxProposalsPerHour = 3 })
	for i := 0; i < 3; i++ {
		e2.mustCreate(t, req("true"))
	}
	_, code, b = e2.create(t, req("true"))
	if code != 429 || errCode(b) != hostexec.CodeRateLimited {
		t.Fatalf("%d %s", code, b)
	}
	e2.clk.Advance(61 * time.Minute)
	e2.mustCreate(t, req("true"))
}

func TestLongPollWakesOnConfirm(t *testing.T) {
	e := newTestEnv(t)
	cr := e.mustCreate(t, req("true"))
	go func() { time.Sleep(100 * time.Millisecond); e.o.ApproveCLI(cr.ID) }()
	start := time.Now()
	code, b := e.do(e.ctl, "GET", "/v1/requests/"+cr.ID+"?wait=5s", tok(cr.ExecToken), nil)
	if code != 200 || !strings.Contains(string(b), `"confirmed"`) || time.Since(start) > 3*time.Second {
		t.Fatalf("%d %s %v", code, b, time.Since(start))
	}
}

func TestConcurrentExecuteRunsOnce(t *testing.T) {
	e := newTestEnv(t)
	e.runner.block = make(chan struct{})
	e.runner.in = make(chan struct{}, 4)
	cr := e.mustCreate(t, req("true"))
	e.o.ApproveCLI(cr.ID)
	var wg sync.WaitGroup
	codes := make(chan int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, _ := e.do(e.ctl, "POST", "/v1/requests/"+cr.ID+"/execute", tok(cr.ExecToken), hostexec.ExecuteRequest{})
			codes <- c
		}()
	}
	<-e.runner.in
	time.Sleep(50 * time.Millisecond)
	close(e.runner.block)
	wg.Wait()
	a, b := <-codes, <-codes
	if !(a == 200 && b == 409 || a == 409 && b == 200) || e.runner.Calls() != 1 {
		t.Fatalf("codes %d %d calls %d", a, b, e.runner.Calls())
	}
}

func TestCapacity503(t *testing.T) {
	e := newTestEnv(t, func(c *Config) { c.MaxRunning = 1 })
	e.runner.block = make(chan struct{})
	e.runner.in = make(chan struct{}, 4)
	c1 := e.mustCreate(t, req("true"))
	c2 := e.mustCreate(t, req("true"))
	e.o.ApproveCLI(c1.ID)
	e.o.ApproveCLI(c2.ID)
	done := make(chan int, 1)
	go func() {
		c, _ := e.do(e.ctl, "POST", "/v1/requests/"+c1.ID+"/execute", tok(c1.ExecToken), hostexec.ExecuteRequest{})
		done <- c
	}()
	<-e.runner.in
	code, b := e.do(e.ctl, "POST", "/v1/requests/"+c2.ID+"/execute", tok(c2.ExecToken), hostexec.ExecuteRequest{})
	if code != 503 || errCode(b) != hostexec.CodeCapacity {
		t.Fatalf("%d %s", code, b)
	}
	close(e.runner.block)
	<-done
}

func TestPeerListenerFiltersAndAudits(t *testing.T) {
	e := newTestEnv(t)
	sock := filepath.Join(t.TempDir(), "c.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var uidToReport atomic.Int64
	uidToReport.Store(4242)
	pl := &peerListener{Listener: l, allowUID: 1001, listener: "control",
		peerFn: func(net.Conn) (PeerCred, error) { return PeerCred{UID: int(uidToReport.Load()), PID: os.Getpid()}, nil },
		audit:  func(ev string, f map[string]any) { e.o.auditf(ev, f) }}
	srv := &http.Server{Handler: e.ctl, ConnContext: connContext}
	go srv.Serve(pl)
	defer srv.Close()
	dial := func() (*http.Response, error) {
		c := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, Dial: func(_, _ string) (net.Conn, error) { return net.Dial("unix", sock) }}}
		return c.Get("http://opsd/v1/health")
	}
	if _, err := dial(); err == nil {
		t.Fatal("peer uid 4242 was served")
	}
	uidToReport.Store(1001)
	resp, err := dial()
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("allowed peer refused: %v", err)
	}
	a := e.auditText(t)
	if !strings.Contains(a, `"event":"peer.refused"`) || !strings.Contains(a, `"event":"peer.connected"`) {
		t.Fatalf("peer events missing:\n%s", a)
	}
}

func TestRealPeerCredOnUnixSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "s.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Skip("unix sockets unavailable:", err)
	}
	defer l.Close()
	go func() {
		c, _ := net.Dial("unix", sock)
		if c != nil {
			time.Sleep(200 * time.Millisecond)
			c.Close()
		}
	}()
	c, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	cred, err := getPeerCred(c)
	if err != nil || cred.UID != os.Getuid() || cred.PID != os.Getpid() {
		t.Fatalf("%+v %v", cred, err)
	}
}
