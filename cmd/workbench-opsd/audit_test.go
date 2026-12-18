package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/hostexec"
)

func TestAuditChainVerifyAndTamper(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.jsonl")
	a, err := OpenAudit(p)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := a.Append("ev", map[string]any{"n": i, "seq": 999, "event": "spoof"}); err != nil {
			t.Fatal(err)
		}
	}
	a.Close()
	if n, err := VerifyAuditFiles(p); err != nil || n != 5 {
		t.Fatalf("%d %v", n, err)
	}
	orig, _ := os.ReadFile(p)
	if strings.Contains(string(orig), "spoof") {
		t.Fatal("reserved field overridden")
	}
	lines := strings.Split(strings.TrimRight(string(orig), "\n"), "\n")

	tamper := func(name string, mut func([]string) []string) {
		t.Helper()
		os.WriteFile(p, []byte(strings.Join(mut(append([]string(nil), lines...)), "\n")+"\n"), 0o640)
		if _, err := VerifyAuditFiles(p); err == nil {
			t.Errorf("%s: tamper not detected", name)
		}
	}
	tamper("edit middle", func(l []string) []string { l[2] = strings.Replace(l[2], `"n":2`, `"n":7`, 1); return l })
	tamper("delete middle", func(l []string) []string { return append(l[:2], l[3:]...) })
	tamper("reorder", func(l []string) []string { l[1], l[2] = l[2], l[1]; return l })
	tamper("garbage", func(l []string) []string { l[3] = "not json"; return l })

	// recovering from a restart continues the chain
	os.WriteFile(p, orig, 0o640)
	a2, err := OpenAudit(p)
	if err != nil {
		t.Fatal(err)
	}
	seq, _ := a2.Append("after.restart", nil)
	a2.Close()
	if seq != 6 {
		t.Fatalf("seq %d", seq)
	}
	if n, err := VerifyAuditFiles(p); err != nil || n != 6 {
		t.Fatalf("%d %v", n, err)
	}
}

func TestAuditRotationOnSIGHUP(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "audit.jsonl")
	a, _ := OpenAudit(p)
	a.Append("one", nil)
	a.Append("two", nil)
	os.Rename(p, p+".1") // logrotate (no copytruncate)
	if err := a.Reopen(); err != nil {
		t.Fatal(err)
	}
	a.Append("three", nil)
	a.Close()
	if n, err := VerifyAuditFiles(p+".1", p); err != nil || n != 4 {
		t.Fatalf("%d %v", n, err)
	}
	b, _ := os.ReadFile(p)
	if !strings.Contains(strings.SplitN(string(b), "\n", 2)[0], `"event":"log.rotated"`) {
		t.Fatalf("first line of new file is not log.rotated: %s", b)
	}
	// verifying the new file alone anchors on its first prev; swapping order fails
	if _, err := VerifyAuditFiles(p, p+".1"); err == nil {
		t.Fatal("out-of-order files verified")
	}
	// file is 0640
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v", st.Mode())
	}
}

func TestAuditRefusesBrokenTail(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.jsonl")
	os.WriteFile(p, []byte("garbage\n"), 0o640)
	if _, err := OpenAudit(p); err == nil {
		t.Fatal("extended a broken chain")
	}
}

// Absence test: the audit log never holds output text or secret values.
func TestAuditNeverContainsOutputOrSecrets(t *testing.T) {
	e := newTestEnv(t)
	const secret = "s3cr3t-Value-XYZZY"
	const outMarker = "OUTPUT-MARKER-QWERTY"
	e.runner.res = RunResult{Stdout: outMarker + " " + secret + "\n", Stderr: "stderr-" + outMarker}
	r := req("echo hi")
	r.SecretEnvKeys = []string{"TOK"}
	cr := e.mustCreate(t, r)
	if code, b := e.approve(t, cr.ID, nil, ""); code != 200 {
		t.Fatal(code, b)
	}
	code, b := e.do(e.ctl, "POST", "/v1/requests/"+cr.ID+"/execute", tok(cr.ExecToken), hostexec.ExecuteRequest{SecretEnv: map[string]string{"TOK": secret}})
	if code != 200 || !strings.Contains(string(b), outMarker) {
		t.Fatal(code, string(b))
	}
	// also an exec failure path with the secret in the error text
	e.runner.err = os.ErrPermission
	cr2 := e.mustCreate(t, r)
	e.o.ApproveCLI(cr2.ID)
	e.do(e.ctl, "POST", "/v1/requests/"+cr2.ID+"/execute", tok(cr2.ExecToken), hostexec.ExecuteRequest{SecretEnv: map[string]string{"TOK": secret}})

	a := e.auditText(t)
	for _, bad := range []string{secret, outMarker, b64u([]byte(secret)), cr.ExecToken} {
		if strings.Contains(a, bad) {
			t.Fatalf("audit log contains %q", bad)
		}
	}
	for _, want := range []string{`"event":"exec.started"`, `"event":"exec.finished"`, `"sha256"`, `"bytes"`} {
		if !strings.Contains(a, want) {
			t.Fatalf("missing %s", want)
		}
	}
	if _, err := VerifyAuditFiles(e.o.cfg.auditPath()); err != nil {
		t.Fatal(err)
	}
}
