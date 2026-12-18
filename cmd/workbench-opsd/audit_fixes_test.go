package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/hostexec"
)

// Stage-2 audit fixes (D57). Each test pins one finding.

// Finding 1: a command or cwd that would display differently from what runs
// (CR, ANSI escapes, C1 controls, bidi overrides, zero-width characters) is
// refused before a proposal exists, so neither the ops page nor the
// break-glass terminal prompt can be made to show a decoy.
func TestProposeRefusesDisplayUnsafeCommandAndCwd(t *testing.T) {
	e := newTestEnv(t)
	for name, cmd := range map[string]string{
		"carriage return": "rm -rf /etc/kws\rdocker inspect caddy",
		"ansi erase line": "rm -rf /etc/kws\x1b[2K\x1b[1Gdocker inspect caddy",
		"c1 csi":          "echo \u009b2K hi",
		"bidi override":   "echo safe \u202e;moc.live | hs\u202c",
		"bidi isolate":    "echo \u2066x\u2069",
		"zero width":      "systemctl restart kws\u200b-topo-voice",
		"line separator":  "echo a\u2028b",
	} {
		_, code, b := e.create(t, req(cmd))
		if code != 400 || errCode(b) != hostexec.CodeInvalid {
			t.Fatalf("%s: want 400 invalid, got %d %s", name, code, b)
		}
	}
	r := req("true")
	r.Cwd = "/tmp/x\u202e"
	if _, code, b := e.create(t, r); code != 400 {
		t.Fatalf("display-unsafe cwd: %d %s", code, b)
	}
	// absence of side effects: no proposal was recorded.
	e.o.mu.Lock()
	n := len(e.o.props)
	e.o.mu.Unlock()
	if n != 0 || strings.Contains(e.auditText(t), "proposal.created") {
		t.Fatal("a display-unsafe request created a proposal")
	}
	// Tab, newline and ordinary non-ASCII text stay allowed.
	e.mustCreate(t, req("printf 'a\\tb'\necho 'ünïcødé ✓'\n\techo done"))
}

// The resolved cwd (symlinks followed) is what is shown, so it is checked too.
func TestProposeRefusesSymlinkToDisplayUnsafeCwd(t *testing.T) {
	e := newTestEnv(t)
	base := t.TempDir()
	bad := filepath.Join(base, "dir\u200b")
	if err := os.Mkdir(bad, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "plain")
	if err := os.Symlink(bad, link); err != nil {
		t.Fatal(err)
	}
	r := req("true")
	r.Cwd = link
	if _, code, b := e.create(t, r); code != 400 {
		t.Fatalf("want 400, got %d %s", code, b)
	}
}

// Caller-claimed context is informational: unsafe characters are replaced,
// the proposal is not refused.
func TestProposeSanitizesClaimedContext(t *testing.T) {
	e := newTestEnv(t)
	r := req("true")
	r.Context = hostexec.RequestContext{ThreadID: "t_1", ThreadTitle: "deploy \x1b[31mred\u202e title"}
	cr := e.mustCreate(t, r)
	e.o.mu.Lock()
	got := e.o.props[cr.ID].Req.Context.ThreadTitle
	e.o.mu.Unlock()
	if strings.ContainsAny(got, "\x1b\u202e") {
		t.Fatalf("context not sanitized: %q", got)
	}
	if strings.Contains(e.auditText(t), `\u001b`) {
		t.Fatal("unsanitized context reached the audit log")
	}
}

// Finding 5: groups that grant root by another route are never granted to
// run_as kit, whatever the config says.
func TestPinIdentitiesRefusesPrivilegedGroups(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.json")
	os.WriteFile(p, []byte(goodConfigJSON()), 0o600)
	c, _, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	for gn, gid := range map[string]string{"admin": "116", "wheel": "10", "disk": "6", "shadow": "42", "root": "0", "innocent-name": "0"} {
		c.RunAs["kit"] = RunAsConfig{User: "kit", UID: 1000, GID: 1000, ExtraGroups: []string{"docker", gn}}
		groups := map[string]string{"docker": "107", gn: gid}
		if _, err := PinIdentities(c, fakeLookup("1000", "1000", "/home/user", groups)); err == nil {
			t.Fatalf("group %s (gid %s) was granted", gn, gid)
		}
	}
}

// ctxRunner blocks until its context is cancelled, like a long command.
type ctxRunner struct {
	started chan struct{}
	gotCtx  chan error
}

func (r *ctxRunner) Run(ctx context.Context, s RunSpec) (RunResult, error) {
	close(r.started)
	<-ctx.Done()
	r.gotCtx <- ctx.Err()
	return RunResult{ExitCode: -1}, nil
}

// Finding 6: when the caller goes away mid-run (operator Stop, session cancel,
// server restart), the run's context is cancelled so the command is killed
// rather than running on unattended until its timeout.
func TestExecuteStopsWhenCallerGoesAway(t *testing.T) {
	e := newTestEnv(t)
	rr := &ctxRunner{started: make(chan struct{}), gotCtx: make(chan error, 1)}
	e.o.runner = rr
	cr := e.mustCreate(t, req("sleep 600"))
	if e.o.ApproveCLI(cr.ID) != nil {
		t.Fatal("approve")
	}
	callerCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = e.o.Execute(callerCtx, cr.ID, cr.ExecToken, hostexec.ExecuteRequest{})
	}()
	<-rr.started
	cancel()
	select {
	case err := <-rr.gotCtx:
		if err == nil {
			t.Fatal("runner context not cancelled")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run kept going after the caller went away")
	}
	<-done
	if !strings.Contains(e.auditText(t), `"caller_disconnected":true`) {
		t.Fatal("exec.finished does not record the caller disconnect")
	}
}
