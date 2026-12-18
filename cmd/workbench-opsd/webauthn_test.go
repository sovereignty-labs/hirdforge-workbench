package main

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/hostexec"
)

// approve drives challenge -> assertion -> approve over the web handler.
func (e *testEnv) approve(t *testing.T, id string, mut func(*assertOpts), chal string) (int, string) {
	t.Helper()
	if chal == "" {
		chal = e.challenge(t, id)
	}
	o := e.auth.defaults(chal)
	if mut != nil {
		mut(&o)
	}
	code, b := e.do(e.web, "POST", "/r/"+id+"/approve", webHdr, e.auth.body(o))
	return code, string(b)
}

func TestWebAuthnPositive(t *testing.T) {
	for _, alg := range []int{algES256, algEdDSA} {
		e := newTestEnv(t)
		e.auth = newAuthn(t, alg)
		e.o.creds.Add(e.auth.credential())
		cr := e.mustCreate(t, req("docker restart caddy"))
		code, b := e.approve(t, cr.ID, nil, "")
		if code != 200 {
			t.Fatalf("alg %d: %d %s", alg, code, b)
		}
		if s := e.state(t, cr); s != "confirmed" {
			t.Fatalf("alg %d: state %s", alg, s)
		}
		cred, _ := e.o.creds.Get(b64u(e.auth.rawID))
		if cred.SignCount != 1 {
			t.Fatalf("sign count not persisted: %d", cred.SignCount)
		}
		// the confirmed request now executes
		code2, b2 := e.do(e.ctl, "POST", "/v1/requests/"+cr.ID+"/execute", tok(cr.ExecToken), hostexec.ExecuteRequest{})
		if code2 != 200 {
			t.Fatalf("%d %s", code2, b2)
		}
		a := e.auditText(t)
		if !strings.Contains(a, `"event":"confirm.approved"`) || !strings.Contains(a, `"via":"web"`) || !strings.Contains(a, "authenticator_data") {
			t.Fatal("confirm.approved evidence missing")
		}
	}
}

func TestWebAuthnNegatives(t *testing.T) {
	f := false
	tr := true
	cases := []struct {
		name string
		mut  func(*assertOpts)
	}{
		{"wrong origin", func(o *assertOpts) { o.origin = "https://evil.test" }},
		{"cross origin", func(o *assertOpts) { o.crossOrigin = &tr }},
		{"wrong rpIdHash", func(o *assertOpts) { o.rpID = "evil.test" }},
		{"missing UP", func(o *assertOpts) { o.flags = flagUV }},
		{"missing UV", func(o *assertOpts) { o.flags = flagUP }},
		{"wrong challenge", func(o *assertOpts) { o.challenge = b64u(make([]byte, 32)) }},
		{"wrong type", func(o *assertOpts) { o.typ = "webauthn.create" }},
		{"unknown credential", func(o *assertOpts) { o.rawID = []byte("not-enrolled-id!") }},
	}
	for _, c := range cases {
		e := newTestEnv(t)
		cr := e.mustCreate(t, req("true"))
		code, b := e.approve(t, cr.ID, c.mut, "")
		if code != 403 {
			t.Errorf("%s: want 403 got %d %s", c.name, code, b)
		}
		if s := e.state(t, cr); s != "awaiting_confirmation" {
			t.Errorf("%s: state %s", c.name, s)
		}
		if e.runner.Calls() != 0 {
			t.Errorf("%s: ran", c.name)
		}
		if !strings.Contains(e.auditText(t), "confirm.failed") {
			t.Errorf("%s: not audited", c.name)
		}
	}
	_ = f

	t.Run("crossOrigin:false is accepted", func(t *testing.T) {
		e := newTestEnv(t)
		cr := e.mustCreate(t, req("true"))
		if code, b := e.approve(t, cr.ID, func(o *assertOpts) { o.crossOrigin = &f }, ""); code != 200 {
			t.Fatal(code, b)
		}
	})

	t.Run("bad signature", func(t *testing.T) {
		e := newTestEnv(t)
		cr := e.mustCreate(t, req("true"))
		chal := e.challenge(t, cr.ID)
		o := e.auth.defaults(chal)
		body := e.auth.body(o)
		sig, _ := unb64u(body["signature"].(string))
		sig[len(sig)-1] ^= 0xff
		body["signature"] = b64u(sig)
		if code, _ := e.do(e.web, "POST", "/r/"+cr.ID+"/approve", webHdr, body); code != 403 {
			t.Fatal(code)
		}
	})

	t.Run("assertion for a different request (digest binding)", func(t *testing.T) {
		e := newTestEnv(t)
		x := e.mustCreate(t, req("echo X"))
		y := e.mustCreate(t, req("echo Y"))
		chalX := e.challenge(t, x.ID)
		_ = e.challenge(t, y.ID)
		// sign X's challenge but submit it against Y
		code, _ := e.approve(t, y.ID, nil, chalX)
		if code != 403 || e.state(t, y) != "awaiting_confirmation" {
			t.Fatal("cross-request replay accepted", code)
		}
	})

	t.Run("replayed nonce", func(t *testing.T) {
		e := newTestEnv(t)
		cr := e.mustCreate(t, req("true"))
		chal := e.challenge(t, cr.ID)
		// first attempt is bad (wrong origin) and still burns the nonce
		if code, _ := e.approve(t, cr.ID, func(o *assertOpts) { o.origin = "https://evil.test" }, chal); code != 403 {
			t.Fatal(code)
		}
		code, _ := e.approve(t, cr.ID, nil, chal)
		if code != 403 || e.state(t, cr) != "awaiting_confirmation" {
			t.Fatal("nonce reused", code)
		}
		// a fresh challenge works
		if code, b := e.approve(t, cr.ID, nil, ""); code != 200 {
			t.Fatal(code, b)
		}
	})

	t.Run("replay of a good assertion", func(t *testing.T) {
		e := newTestEnv(t)
		cr := e.mustCreate(t, req("true"))
		chal := e.challenge(t, cr.ID)
		o := e.auth.defaults(chal)
		body := e.auth.body(o)
		if code, _ := e.do(e.web, "POST", "/r/"+cr.ID+"/approve", webHdr, body); code != 200 {
			t.Fatal(code)
		}
		if code, _ := e.do(e.web, "POST", "/r/"+cr.ID+"/approve", webHdr, body); code == 200 {
			t.Fatal("replayed")
		}
	})

	t.Run("expired nonce", func(t *testing.T) {
		e := newTestEnv(t)
		cr := e.mustCreate(t, req("true"))
		chal := e.challenge(t, cr.ID)
		e.clk.Advance(121 * time.Second)
		if code, _ := e.approve(t, cr.ID, nil, chal); code != 403 {
			t.Fatal("expired nonce accepted", code)
		}
		if e.state(t, cr) != "awaiting_confirmation" {
			t.Fatal("state changed")
		}
	})

	t.Run("sign count regression", func(t *testing.T) {
		e := newTestEnv(t)
		a := e.mustCreate(t, req("true"))
		if code, b := e.approve(t, a.ID, func(o *assertOpts) { o.signCount = 10 }, ""); code != 200 {
			t.Fatal(code, b)
		}
		b := e.mustCreate(t, req("true"))
		for _, n := range []uint32{10, 9, 0} {
			if code, _ := e.approve(t, b.ID, func(o *assertOpts) { o.signCount = n }, ""); code != 403 {
				t.Fatalf("sign count %d accepted after 10", n)
			}
		}
		if code, _ := e.approve(t, b.ID, func(o *assertOpts) { o.signCount = 11 }, ""); code != 200 {
			t.Fatal("monotonic count rejected")
		}
	})

	t.Run("both counters zero is allowed", func(t *testing.T) {
		e := newTestEnv(t)
		cr := e.mustCreate(t, req("true"))
		if code, b := e.approve(t, cr.ID, func(o *assertOpts) { o.signCount = 0 }, ""); code != 200 {
			t.Fatal(code, b)
		}
	})

	t.Run("revoked credential", func(t *testing.T) {
		e := newTestEnv(t)
		other := newAuthn(t, algEdDSA)
		e.o.creds.Add(other.credential()) // keep one active so create is allowed
		e.o.creds.Revoke(e.auth.credential().ID)
		cr := e.mustCreate(t, req("true"))
		if code, _ := e.approve(t, cr.ID, nil, ""); code != 403 {
			t.Fatal("revoked key accepted", code)
		}
	})

	t.Run("disallowed algorithm", func(t *testing.T) {
		e := newTestEnv(t)
		bad := newAuthn(t, -257)
		e.o.creds.Add(bad.credential())
		e.o.creds.Revoke(e.auth.credential().ID)
		cr := e.mustCreate(t, req("true"))
		chal := e.challenge(t, cr.ID)
		o := bad.defaults(chal)
		if code, _ := e.do(e.web, "POST", "/r/"+cr.ID+"/approve", webHdr, bad.body(o)); code != 403 {
			t.Fatal("alg -257 accepted", code)
		}
		if !strings.Contains(e.auditText(t), "alg_not_allowed") {
			t.Fatal("reason not audited")
		}
	})

	t.Run("approve without a challenge", func(t *testing.T) {
		e := newTestEnv(t)
		cr := e.mustCreate(t, req("true"))
		o := e.auth.defaults(b64u(make([]byte, 32)))
		if code, _ := e.do(e.web, "POST", "/r/"+cr.ID+"/approve", webHdr, e.auth.body(o)); code != 403 {
			t.Fatal(code)
		}
	})
}

func TestWebSurface(t *testing.T) {
	e := newTestEnv(t)
	r := req("echo '<b>hi</b>' && ls /home/user")
	r.SecretEnvKeys = []string{"VAULT_TOKEN"}
	r.Context = hostexec.RequestContext{ThreadID: "t_9", ThreadTitle: "<script>alert(1)</script>"}
	cr := e.mustCreate(t, r)

	code, body := e.do(e.web, "GET", "/r/"+cr.ID, nil, nil)
	page := string(body)
	if code != 200 {
		t.Fatal(code)
	}
	for _, want := range []string{cr.Short, "VAULT_TOKEN", "/home/user", "uid 1000", "kit, docker", "&lt;b&gt;hi&lt;/b&gt;", "claimed", "timeout", "120s", "Approve with security key", "Reject"} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(page, "<b>hi</b>") || strings.Contains(page, "<script>alert") {
		t.Fatal("unescaped caller content")
	}
	// no inline script anywhere; only external /static scripts
	for _, m := range regexp.MustCompile(`(?is)<script[^>]*>`).FindAllString(page, -1) {
		if !strings.Contains(m, `src="/static/`) {
			t.Fatalf("inline or foreign script: %s", m)
		}
	}
	if regexp.MustCompile(`(?i)\son[a-z]+=`).MatchString(page) || strings.Contains(page, "javascript:") {
		t.Fatal("inline handler")
	}

	// headers on every path
	for _, p := range []string{"/r/" + cr.ID, "/enroll", "/static/approve.js", "/static/ops.css", "/nope", "/r/opr_missing"} {
		w := e.rec(e.web, "GET", p)
		h := w.Header()
		if h.Get("Content-Security-Policy") != "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'" ||
			h.Get("X-Frame-Options") != "DENY" || h.Get("Cache-Control") != "no-store" || h.Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("%s: headers %v", p, h)
		}
		if len(h.Values("Set-Cookie")) != 0 {
			t.Errorf("%s sets a cookie", p)
		}
	}
	if code, b := e.do(e.web, "GET", "/static/approve.js", nil, nil); code != 200 || !strings.Contains(string(b), "navigator.credentials.get") {
		t.Fatal("approve.js not embedded")
	}
	if code, b := e.do(e.web, "GET", "/static/enroll.js", nil, nil); code != 200 || !strings.Contains(string(b), "navigator.credentials.create") {
		t.Fatal("enroll.js not embedded")
	}
	if !strings.Contains(e.auditText(t), "confirm.viewed") {
		t.Fatal("view not audited")
	}
}

func TestWebOriginAndContentTypeGuards(t *testing.T) {
	e := newTestEnv(t)
	cr := e.mustCreate(t, req("true"))
	for name, hdr := range map[string]map[string]string{
		"no origin":    {"Content-Type": "application/json"},
		"wrong origin": {"Origin": "https://workbench.example.test", "Content-Type": "application/json"},
		"form post":    {"Origin": testOrigin, "Content-Type": "application/x-www-form-urlencoded"},
	} {
		for _, p := range []string{"/challenge", "/reject", "/approve"} {
			if code, _ := e.do(e.web, "POST", "/r/"+cr.ID+p, hdr, "{}"); code != 403 && code != 415 {
				t.Errorf("%s %s: %d", name, p, code)
			}
		}
	}
	if e.state(t, cr) != "awaiting_confirmation" {
		t.Fatal("state changed by a guarded request")
	}
}

func TestRejectNeedsNoAssertionAndIsAudited(t *testing.T) {
	e := newTestEnv(t)
	cr := e.mustCreate(t, req("true"))
	if code, b := e.do(e.web, "POST", "/r/"+cr.ID+"/reject", webHdr, map[string]string{"reason": "nope"}); code != 200 {
		t.Fatal(code, string(b))
	}
	_, b := e.do(e.ctl, "GET", "/v1/requests/"+cr.ID, tok(cr.ExecToken), nil)
	if !strings.Contains(string(b), `"rejected"`) || !strings.Contains(string(b), "nope") {
		t.Fatal(string(b))
	}
	if code, _ := e.do(e.ctl, "POST", "/v1/requests/"+cr.ID+"/execute", tok(cr.ExecToken), hostexec.ExecuteRequest{}); code != 409 || e.runner.Calls() != 0 {
		t.Fatal(code)
	}
	if !strings.Contains(e.auditText(t), "confirm.rejected") {
		t.Fatal("reject not audited")
	}
	if code, _ := e.do(e.web, "POST", "/r/"+cr.ID+"/reject", webHdr, map[string]string{}); code != 409 {
		t.Fatal(code)
	}
}

// ---- enrollment ----

func TestEnrollmentFlow(t *testing.T) {
	for _, alg := range []int{algES256, algEdDSA} {
		e := newTestEnv(t)
		url, ae := e.o.StartEnroll("yubikey")
		if ae != nil || !strings.HasPrefix(url, "https://ops.test/enroll#t=") {
			t.Fatal(url, ae)
		}
		token := strings.TrimPrefix(url, "https://ops.test/enroll#t=")
		if strings.Contains(e.auditText(t), token) {
			t.Fatal("enrollment token written to audit log")
		}
		raw, _ := readFile(e.o.cfg.enrollPendingPath())
		if strings.Contains(string(raw), token) {
			t.Fatal("token stored in clear")
		}
		code, b := e.do(e.web, "POST", "/enroll/options", webHdr, map[string]string{"token": "wrong"})
		if code != 403 {
			t.Fatal(code, string(b))
		}
		code, b = e.do(e.web, "POST", "/enroll/options", webHdr, map[string]string{"token": token})
		if code != 200 || !strings.Contains(string(b), `"attestation":"none"`) || !strings.Contains(string(b), `"userVerification":"required"`) {
			t.Fatal(code, string(b))
		}
		var opts struct {
			PublicKey struct{ Challenge string } `json:"publicKey"`
		}
		jsonUnmarshal(b, &opts)

		na := newAuthn(t, alg)
		ad := na.authData(assertOpts{rpID: testRP, flags: flagUP | flagUV})
		cdj := na.clientData(assertOpts{typ: "webauthn.create", challenge: opts.PublicKey.Challenge, origin: testOrigin})
		fin := map[string]any{"token": token, "rawId": b64u(na.rawID), "clientDataJSON": b64u(cdj), "authenticatorData": b64u(ad),
			"publicKey": b64u(na.spki), "publicKeyAlgorithm": alg}

		// wrong origin in clientData is refused and burns the challenge
		bad := map[string]any{}
		for k, v := range fin {
			bad[k] = v
		}
		bad["clientDataJSON"] = b64u(na.clientData(assertOpts{typ: "webauthn.create", challenge: opts.PublicKey.Challenge, origin: "https://evil.test"}))
		if code, _ := e.do(e.web, "POST", "/enroll/finish", webHdr, bad); code != 403 {
			t.Fatal(code)
		}
		if code, _ := e.do(e.web, "POST", "/enroll/finish", webHdr, fin); code != 403 {
			t.Fatal("challenge reused after a failed attempt:", code)
		}
		// fresh options then success
		code, b = e.do(e.web, "POST", "/enroll/options", webHdr, map[string]string{"token": token})
		jsonUnmarshal(b, &opts)
		fin["clientDataJSON"] = b64u(na.clientData(assertOpts{typ: "webauthn.create", challenge: opts.PublicKey.Challenge, origin: testOrigin}))
		if code, b := e.do(e.web, "POST", "/enroll/finish", webHdr, fin); code != 200 {
			t.Fatal(code, string(b))
		}
		if _, ok := e.o.creds.Get(b64u(na.rawID)); !ok {
			t.Fatal("credential not stored")
		}
		if fileExists(e.o.cfg.enrollPendingPath()) {
			t.Fatal("pending token not deleted")
		}
		if code, _ := e.do(e.web, "POST", "/enroll/options", webHdr, map[string]string{"token": token}); code != 403 {
			t.Fatal("token reusable")
		}
		if !strings.Contains(e.auditText(t), "enroll.completed") {
			t.Fatal("not audited")
		}
	}
}

func TestEnrollmentTokenExpiresAndRejectsBadAlg(t *testing.T) {
	e := newTestEnv(t)
	url, _ := e.o.StartEnroll("k")
	token := strings.TrimPrefix(url, "https://ops.test/enroll#t=")
	e.clk.Advance(11 * time.Minute)
	if code, _ := e.do(e.web, "POST", "/enroll/options", webHdr, map[string]string{"token": token}); code != 403 {
		t.Fatal("expired token accepted")
	}
	if _, ae := e.o.StartEnroll(""); ae == nil {
		t.Fatal("empty label")
	}
	w := &WebAuthn{RPID: testRP, Origin: testOrigin, Creds: e.o.creds}
	na := newAuthn(t, -257)
	ch := make([]byte, 32)
	_, err := w.VerifyRegistration(Registration{RawID: na.rawID, SPKI: na.spki, Alg: -257,
		ClientDataJSON: na.clientData(assertOpts{typ: "webauthn.create", challenge: b64u(ch), origin: testOrigin}),
		AuthData:       na.authData(assertOpts{rpID: testRP, flags: flagUP | flagUV})}, ch, "x", "t")
	if err == nil {
		t.Fatal("alg -257 enrolled")
	}
	// SPKI/alg mismatch: ed25519 key claimed as ES256
	ed := newAuthn(t, algEdDSA)
	if _, err := ParseSPKI(ed.spki, algES256); err == nil {
		t.Fatal("ed25519 key accepted as ES256")
	}
}
