package main

import (
	"bytes"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/hostexec"
)

func TestAdminApproveRevokeEnroll(t *testing.T) {
	e := newTestEnv(t)
	cr := e.mustCreate(t, req("true"))
	if code, b := e.do(e.adm, "GET", "/admin/requests/"+cr.ID, nil, nil); code != 200 || !strings.Contains(string(b), `"command":"true"`) {
		t.Fatal(code, string(b))
	}
	if code, _ := e.do(e.adm, "POST", "/admin/requests/"+cr.ID+"/approve", nil, map[string]string{}); code != 200 {
		t.Fatal(code)
	}
	if e.state(t, cr) != "confirmed" || !strings.Contains(e.auditText(t), `"via":"cli"`) {
		t.Fatal("cli approval not recorded")
	}
	if code, _ := e.do(e.adm, "POST", "/admin/requests/"+cr.ID+"/approve", nil, map[string]string{}); code != 409 {
		t.Fatal("double approve", code)
	}
	if code, _ := e.do(e.adm, "POST", "/admin/enroll", nil, map[string]string{"label": "k"}); code != 200 {
		t.Fatal(code)
	}
	id := e.auth.credential().ID
	if code, _ := e.do(e.adm, "POST", "/admin/credentials/"+id+"/revoke", nil, map[string]string{}); code != 200 {
		t.Fatal(code)
	}
	if code, _ := e.do(e.adm, "POST", "/admin/credentials/nope/revoke", nil, map[string]string{}); code != 404 {
		t.Fatal(code)
	}
	if !strings.Contains(e.auditText(t), "credential.revoked") || !strings.Contains(e.auditText(t), "enroll.started") {
		t.Fatal("not audited")
	}
	// the control socket handler exposes no admin routes
	if code, _ := e.do(e.ctl, "POST", "/admin/requests/"+cr.ID+"/approve", nil, map[string]string{}); code != 404 {
		t.Fatal("admin route reachable on the agent-facing control socket:", code)
	}
	if code, _ := e.do(e.web, "POST", "/admin/requests/"+cr.ID+"/approve", webHdr, map[string]string{}); code == 200 {
		t.Fatal("admin route reachable on the web origin")
	}
}

func TestApproveCLIOverAdminSocket(t *testing.T) {
	e := newTestEnv(t)
	sock := filepath.Join(t.TempDir(), "admin.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Skip(err)
	}
	srv := &http.Server{Handler: e.adm}
	go srv.Serve(l)
	defer srv.Close()

	cfgJSON := strings.Replace(goodConfigJSON(), "/run/workbench-opsd/admin.sock", sock, 1)
	cfgPath := filepath.Join(t.TempDir(), "c.json")
	os.WriteFile(cfgPath, []byte(cfgJSON), 0o600)

	r := req("systemctl restart kws-topo-voice")
	r.RunAs = "root"
	cr := e.mustCreate(t, r)

	var out bytes.Buffer
	if err := cmdApprove([]string{"--config", cfgPath, cr.ID}, strings.NewReader("n\n"), &out); err != nil {
		t.Fatal(err)
	}
	if e.state(t, cr) != "awaiting_confirmation" || !strings.Contains(out.String(), "systemctl restart kws-topo-voice") {
		t.Fatalf("declined approval changed state / did not print the request:\n%s", out.String())
	}
	out.Reset()
	if err := cmdApprove([]string{"--config", cfgPath, cr.ID}, strings.NewReader("y\n"), &out); err != nil {
		t.Fatal(err)
	}
	if e.state(t, cr) != "confirmed" {
		t.Fatal(out.String())
	}
	code, _ := e.do(e.ctl, "POST", "/v1/requests/"+cr.ID+"/execute", tok(cr.ExecToken), hostexec.ExecuteRequest{})
	if code != 200 || e.runner.last.Identity.Name != "root" {
		t.Fatal(code)
	}
}

func TestAuditVerifyCLI(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.jsonl")
	a, _ := OpenAudit(p)
	a.Append("x", nil)
	a.Append("y", nil)
	a.Close()
	if err := cmdAudit([]string{"verify", p}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	os.WriteFile(p, bytes.Replace(b, []byte(`"x"`), []byte(`"z"`), 1), 0o640)
	if err := cmdAudit([]string{"verify", p}); err == nil {
		t.Fatal("tamper not detected by CLI")
	}
}
