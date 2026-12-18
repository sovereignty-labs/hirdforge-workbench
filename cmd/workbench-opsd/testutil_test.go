package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/hostexec"
)

const testOrigin = "https://ops.test"
const testRP = "ops.test"

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type fakeRunner struct {
	mu    sync.Mutex
	calls int
	last  RunSpec
	res   RunResult
	err   error
	block chan struct{} // if non-nil, Run waits for it
	in    chan struct{} // signalled when Run has started
}

func (f *fakeRunner) Run(ctx context.Context, s RunSpec) (RunResult, error) {
	f.mu.Lock()
	f.calls++
	f.last = s
	f.mu.Unlock()
	if s.OnStart != nil {
		s.OnStart(4242, "/fake/cgroup")
	}
	if f.in != nil {
		f.in <- struct{}{}
	}
	if f.block != nil {
		<-f.block
	}
	return f.res, f.err
}

func (f *fakeRunner) Calls() int { f.mu.Lock(); defer f.mu.Unlock(); return f.calls }

type testEnv struct {
	o      *Opsd
	clk    *fakeClock
	runner *fakeRunner
	dir    string
	auth   *authn
	ctl    http.Handler
	web    http.Handler
	adm    http.Handler
}

type testOpt func(*Config)

func newTestEnv(t *testing.T, opts ...testOpt) *testEnv {
	t.Helper()
	dir := t.TempDir()
	cfg := &Config{
		ControlSocket: "/x/c", AdminSocket: "/x/a", ControlPeerUID: 1001, WebListen: "unix:/x/w",
		RPID: testRP, Origin: testOrigin,
		RunAs: map[string]RunAsConfig{
			"kit":  {User: "kit", UID: 1000, GID: 1000, ExtraGroups: []string{"docker"}},
			"root": {User: "root"},
		},
		DenyCwdOwnerUIDs: []int{99999}, StateDir: dir, AuditLog: filepath.Join(dir, "audit.jsonl"),
	}
	for _, f := range opts {
		f(cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	a, err := OpenAudit(cfg.auditPath())
	if err != nil {
		t.Fatal(err)
	}
	clk := &fakeClock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	a.now = clk.Now
	creds, _ := LoadCredStore(cfg.credentialsPath())
	ids := map[string]*Identity{
		"kit":  {Name: "kit", UID: 1000, GID: 1000, Groups: []uint32{1000, 107}, GroupNames: []string{"kit", "docker"}, Home: "/home/user"},
		"root": {Name: "root", Groups: []uint32{0}, GroupNames: []string{"root"}, Home: "/root"},
	}
	r := &fakeRunner{res: RunResult{Stdout: "ok\n"}}
	o := NewOpsd(context.Background(), cfg, ids, a, creds, r, "test")
	o.now = clk.Now
	o.cwd.agentGroups = func() map[int]bool { return map[int]bool{} }
	e := &testEnv{o: o, clk: clk, runner: r, dir: dir, ctl: o.ControlHandler(), web: o.WebHandler(), adm: o.AdminHandler()}
	e.auth = newAuthn(t, algES256)
	if err := creds.Add(e.auth.credential()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	return e
}

func (e *testEnv) do(h http.Handler, method, path string, hdr map[string]string, body any) (int, []byte) {
	var rd *bytes.Reader
	if s, ok := body.(string); ok {
		rd = bytes.NewReader([]byte(s))
	} else if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w.Code, w.Body.Bytes()
}

func tok(t string) map[string]string { return map[string]string{hostexec.ExecTokenHeader: t} }

func errCode(b []byte) string {
	var eb hostexec.ErrorBody
	_ = json.Unmarshal(b, &eb)
	return eb.Error.Code
}

// create submits a proposal over the control handler.
func (e *testEnv) create(t *testing.T, req hostexec.CreateRequest) (hostexec.CreateResponse, int, []byte) {
	t.Helper()
	if req.Protocol == 0 {
		req.Protocol = 1
	}
	code, b := e.do(e.ctl, "POST", "/v1/requests", nil, req)
	var cr hostexec.CreateResponse
	if code == 201 {
		if err := json.Unmarshal(b, &cr); err != nil {
			t.Fatal(err)
		}
	}
	return cr, code, b
}

func (e *testEnv) mustCreate(t *testing.T, req hostexec.CreateRequest) hostexec.CreateResponse {
	t.Helper()
	cr, code, b := e.create(t, req)
	if code != 201 {
		t.Fatalf("create: %d %s", code, b)
	}
	return cr
}

func (e *testEnv) auditText(t *testing.T) string {
	t.Helper()
	b, err := readFile(e.o.cfg.auditPath())
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// ---- authenticator simulator ----

type authn struct {
	t         *testing.T
	alg       int
	priv      crypto.Signer
	spki      []byte
	rawID     []byte
	signCount uint32
}

func newAuthn(t *testing.T, alg int) *authn {
	t.Helper()
	a := &authn{t: t, alg: alg, rawID: make([]byte, 16)}
	_, _ = rand.Read(a.rawID)
	var pub crypto.PublicKey
	switch alg {
	case algES256:
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		a.priv, pub = k, &k.PublicKey
	case algEdDSA:
		p, k, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		a.priv, pub = k, p
	default:
		// an RSA-ish disallowed alg: reuse an ES256 key but label it -257
		k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		a.priv, pub = k, &k.PublicKey
	}
	spki, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	a.spki = spki
	return a
}

func (a *authn) credential() Credential {
	return Credential{ID: b64u(a.rawID), Label: "test", SPKI: base64.StdEncoding.EncodeToString(a.spki), Alg: a.alg, CreatedAt: "t"}
}

type assertOpts struct {
	typ         string
	challenge   string // base64url, as the browser echoes
	origin      string
	crossOrigin *bool
	rpID        string
	flags       byte
	signCount   uint32
	rawID       []byte
	alg         int // signing alg override (0 = authn's)
}

func (a *authn) defaults(chal string) assertOpts {
	a.signCount++
	return assertOpts{typ: "webauthn.get", challenge: chal, origin: testOrigin, rpID: testRP, flags: flagUP | flagUV, signCount: a.signCount, rawID: a.rawID}
}

func (a *authn) authData(o assertOpts) []byte {
	h := sha256.Sum256([]byte(o.rpID))
	ad := append(h[:], o.flags)
	var c [4]byte
	binary.BigEndian.PutUint32(c[:], o.signCount)
	return append(ad, c[:]...)
}

func (a *authn) clientData(o assertOpts) []byte {
	m := map[string]any{"type": o.typ, "challenge": o.challenge, "origin": o.origin}
	if o.crossOrigin != nil {
		m["crossOrigin"] = *o.crossOrigin
	}
	b, _ := json.Marshal(m)
	return b
}

func (a *authn) sign(ad, cdj []byte) []byte {
	h := sha256.Sum256(cdj)
	signed := append(append([]byte{}, ad...), h[:]...)
	if k, ok := a.priv.(*ecdsa.PrivateKey); ok {
		d := sha256.Sum256(signed)
		sig, err := ecdsa.SignASN1(rand.Reader, k, d[:])
		if err != nil {
			a.t.Fatal(err)
		}
		return sig
	}
	return ed25519.Sign(a.priv.(ed25519.PrivateKey), signed)
}

func (a *authn) body(o assertOpts) map[string]any {
	ad := a.authData(o)
	cdj := a.clientData(o)
	return map[string]any{
		"id": b64u(o.rawID), "rawId": b64u(o.rawID),
		"clientDataJSON": b64u(cdj), "authenticatorData": b64u(ad), "signature": b64u(a.sign(ad, cdj)),
	}
}

var webHdr = map[string]string{"Origin": testOrigin, "Content-Type": "application/json"}

// challenge fetches a challenge over the web handler.
func (e *testEnv) challenge(t *testing.T, id string) string {
	t.Helper()
	code, b := e.do(e.web, "POST", "/r/"+id+"/challenge", webHdr, map[string]any{})
	if code != 200 {
		t.Fatalf("challenge: %d %s", code, b)
	}
	var r struct{ Challenge string }
	_ = json.Unmarshal(b, &r)
	return r.Challenge
}

func (e *testEnv) state(t *testing.T, cr hostexec.CreateResponse) string {
	t.Helper()
	code, b := e.do(e.ctl, "GET", "/v1/requests/"+cr.ID, tok(cr.ExecToken), nil)
	if code != 200 {
		t.Fatalf("status: %d %s", code, b)
	}
	var s hostexec.StatusResponse
	_ = json.Unmarshal(b, &s)
	return s.State
}

func readFile(p string) ([]byte, error) { return os.ReadFile(p) }

func (e *testEnv) rec(h http.Handler, method, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w
}

func jsonUnmarshal(b []byte, v any) { _ = json.Unmarshal(b, v) }
