//go:build linux

package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/hostexec"
)

//go:embed web
var webFS embed.FS

const csp = "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

var pageTmpl = template.Must(template.ParseFS(webFS, "web/request.html", "web/enroll.html"))

// secure wraps every response of the ops origin with the D57 headers.
func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Frame-Options", "DENY")
		h.Set("Cache-Control", "no-store")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

// sameOriginJSON guards state-changing browser endpoints: exact Origin and a
// JSON content type (which forces a CORS preflight cross-origin).
func (o *Opsd) sameOriginJSON(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Origin") != o.cfg.Origin {
		writeAPIErr(w, apiErr(403, "bad_origin", "origin not allowed"))
		return false
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		writeAPIErr(w, apiErr(415, hostexec.CodeInvalid, "content type must be application/json"))
		return false
	}
	return true
}

func remoteAddr(r *http.Request) string {
	if x := r.Header.Get("X-Forwarded-For"); x != "" {
		if i := strings.IndexByte(x, ','); i >= 0 {
			x = x[:i]
		}
		return strings.TrimSpace(x)
	}
	return r.RemoteAddr
}

type pageData struct {
	ID, Short, Digest, Command, Cwd, RunAs, ExpiresAt, State, RejectReason string
	CwdDefault, Awaiting, RunAsRoot                                        bool
	UID                                                                    uint32
	Groups                                                                 string
	TimeoutS                                                               int64
	SecretKeys, Provenance                                                 []string
	Git                                                                    string
	Context                                                                hostexec.RequestContext
}

func (o *Opsd) WebHandler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(webFS, "web/static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(static))))

	mux.HandleFunc("GET /r/{id}", func(w http.ResponseWriter, r *http.Request) {
		o.mu.Lock()
		p, ok := o.get(r.PathValue("id"))
		var d pageData
		if ok {
			ident := o.ids[p.Req.RunAs]
			d = pageData{
				ID: p.ID, Short: p.Short, Digest: p.Digest, Command: p.Req.Command, Cwd: p.Req.Cwd, CwdDefault: p.CwdDefault,
				RunAs: p.Req.RunAs, RunAsRoot: p.Req.RunAs == hostexec.RunAsRoot, UID: ident.UID,
				Groups: strings.Join(ident.GroupNames, ", "), TimeoutS: p.Req.TimeoutMS / 1000,
				SecretKeys: p.Req.SecretEnvKeys, Provenance: p.Provenance, Git: p.Git, Context: p.Req.Context,
				ExpiresAt: p.ExpiresAt.Format(time.RFC3339), State: p.State, RejectReason: p.RejectReason,
				Awaiting: p.State == hostexec.StateAwaiting,
			}
		}
		o.mu.Unlock()
		if !ok {
			http.Error(w, "no such request (it may have expired or opsd restarted)", http.StatusNotFound)
			return
		}
		o.auditf("confirm.viewed", map[string]any{"id": d.ID, "remote": remoteAddr(r)})
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = pageTmpl.ExecuteTemplate(w, "request.html", d)
	})

	mux.HandleFunc("POST /r/{id}/challenge", func(w http.ResponseWriter, r *http.Request) {
		if !o.sameOriginJSON(w, r) {
			return
		}
		chal, e := o.issueChallenge(r.PathValue("id"))
		if e != nil {
			writeAPIErr(w, e)
			return
		}
		allow := []map[string]string{}
		for _, c := range o.creds.Active() {
			allow = append(allow, map[string]string{"type": "public-key", "id": c.ID})
		}
		writeJSON(w, 200, map[string]any{
			"challenge": b64u(chal), "allowCredentials": allow, "rpId": o.cfg.RPID,
			"timeout": 120000, "userVerification": "required",
		})
	})

	mux.HandleFunc("POST /r/{id}/approve", func(w http.ResponseWriter, r *http.Request) {
		if !o.sameOriginJSON(w, r) {
			return
		}
		var in struct {
			ID                string `json:"id"`
			RawID             string `json:"rawId"`
			ClientDataJSON    string `json:"clientDataJSON"`
			AuthenticatorData string `json:"authenticatorData"`
			Signature         string `json:"signature"`
			UserHandle        string `json:"userHandle"`
		}
		if e := decodeBody(w, r, &in); e != nil {
			writeAPIErr(w, e)
			return
		}
		raw, err1 := unb64u(in.RawID)
		cdj, err2 := unb64u(in.ClientDataJSON)
		ad, err3 := unb64u(in.AuthenticatorData)
		sig, err4 := unb64u(in.Signature)
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil || (in.ID != "" && in.ID != in.RawID) {
			writeAPIErr(w, apiErr(400, hostexec.CodeInvalid, "malformed assertion"))
			return
		}
		if e := o.ApproveWeb(r.PathValue("id"), b64u(raw), Assertion{ClientDataJSON: cdj, AuthData: ad, Signature: sig}, remoteAddr(r)); e != nil {
			writeAPIErr(w, e)
			return
		}
		writeJSON(w, 200, map[string]string{"state": hostexec.StateConfirmed})
	})

	mux.HandleFunc("POST /r/{id}/reject", func(w http.ResponseWriter, r *http.Request) {
		if !o.sameOriginJSON(w, r) {
			return
		}
		var in struct {
			Reason string `json:"reason"`
		}
		if e := decodeBody(w, r, &in); e != nil {
			writeAPIErr(w, e)
			return
		}
		if e := o.Reject(r.PathValue("id"), in.Reason, remoteAddr(r)); e != nil {
			writeAPIErr(w, e)
			return
		}
		writeJSON(w, 200, map[string]string{"state": hostexec.StateRejected})
	})

	mux.HandleFunc("GET /enroll", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = pageTmpl.ExecuteTemplate(w, "enroll.html", nil)
	})
	mux.HandleFunc("POST /enroll/options", o.enrollOptions)
	mux.HandleFunc("POST /enroll/finish", o.enrollFinish)
	return secure(mux)
}

func (o *Opsd) loadPending(token string) (*pendingEnroll, bool) {
	b, err := os.ReadFile(o.cfg.enrollPendingPath())
	if err != nil {
		return nil, false
	}
	var pe pendingEnroll
	if json.Unmarshal(b, &pe) != nil {
		return nil, false
	}
	sum := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare([]byte(fmt.Sprintf("%x", sum)), []byte(pe.TokenSHA256)) != 1 {
		return nil, false
	}
	exp, err := time.Parse(time.RFC3339, pe.ExpiresAt)
	if err != nil || !o.now().Before(exp) {
		return nil, false
	}
	return &pe, true
}

func (o *Opsd) enrollOptions(w http.ResponseWriter, r *http.Request) {
	if !o.sameOriginJSON(w, r) {
		return
	}
	var in struct {
		Token string `json:"token"`
	}
	if e := decodeBody(w, r, &in); e != nil {
		writeAPIErr(w, e)
		return
	}
	pe, ok := o.loadPending(in.Token)
	if !ok {
		writeAPIErr(w, apiErr(403, "bad_enroll_token", "enrollment token invalid or expired"))
		return
	}
	chal := make([]byte, 32)
	uid := make([]byte, 16)
	_, _ = rand.Read(chal)
	_, _ = rand.Read(uid)
	o.mu.Lock()
	o.enrollChal = &enrollChallenge{tokenHash: sha256.Sum256([]byte(in.Token)), challenge: chal, userID: uid, exp: o.now().Add(120 * time.Second)}
	o.mu.Unlock()
	excl := []map[string]string{}
	for _, c := range o.creds.All() {
		excl = append(excl, map[string]string{"type": "public-key", "id": c.ID})
	}
	writeJSON(w, 200, map[string]any{"publicKey": map[string]any{
		"rp":                     map[string]string{"id": o.cfg.RPID, "name": "workbench-opsd"},
		"user":                   map[string]string{"id": b64u(uid), "name": pe.Label, "displayName": pe.Label},
		"challenge":              b64u(chal),
		"pubKeyCredParams":       []map[string]any{{"type": "public-key", "alg": algES256}, {"type": "public-key", "alg": algEdDSA}},
		"timeout":                120000,
		"attestation":            "none",
		"authenticatorSelection": map[string]string{"userVerification": "required", "residentKey": "discouraged"},
		"excludeCredentials":     excl,
	}})
}

func (o *Opsd) enrollFinish(w http.ResponseWriter, r *http.Request) {
	if !o.sameOriginJSON(w, r) {
		return
	}
	var in struct {
		Token             string `json:"token"`
		RawID             string `json:"rawId"`
		ClientDataJSON    string `json:"clientDataJSON"`
		AuthenticatorData string `json:"authenticatorData"`
		PublicKey         string `json:"publicKey"`
		PublicKeyAlg      int    `json:"publicKeyAlgorithm"`
	}
	if e := decodeBody(w, r, &in); e != nil {
		writeAPIErr(w, e)
		return
	}
	pe, ok := o.loadPending(in.Token)
	if !ok {
		writeAPIErr(w, apiErr(403, "bad_enroll_token", "enrollment token invalid or expired"))
		return
	}
	o.mu.Lock()
	ec := o.enrollChal
	o.enrollChal = nil // single use
	o.mu.Unlock()
	th := sha256.Sum256([]byte(in.Token))
	if ec == nil || ec.tokenHash != th || !o.now().Before(ec.exp) {
		writeAPIErr(w, apiErr(403, "bad_challenge", "no live enrollment challenge"))
		return
	}
	raw, e1 := unb64u(in.RawID)
	cdj, e2 := unb64u(in.ClientDataJSON)
	ad, e3 := unb64u(in.AuthenticatorData)
	spki, e4 := unb64u(in.PublicKey)
	if e1 != nil || e2 != nil || e3 != nil || e4 != nil {
		writeAPIErr(w, apiErr(400, hostexec.CodeInvalid, "malformed registration"))
		return
	}
	cred, err := o.wa.VerifyRegistration(Registration{RawID: raw, ClientDataJSON: cdj, AuthData: ad, SPKI: spki, Alg: in.PublicKeyAlg},
		ec.challenge, pe.Label, o.now().UTC().Format(time.RFC3339))
	if err != nil {
		o.auditf("enroll.failed", map[string]any{"label": pe.Label, "reason": describe(err)})
		writeAPIErr(w, apiErr(403, "registration_invalid", "registration rejected"))
		return
	}
	if err := o.creds.Add(cred); err != nil {
		writeAPIErr(w, apiErr(409, "exists", err.Error()))
		return
	}
	_ = os.Remove(o.cfg.enrollPendingPath())
	o.auditf("enroll.completed", map[string]any{"credential_id": cred.ID, "label": cred.Label, "alg": cred.Alg})
	writeJSON(w, 200, map[string]string{"credential_id": cred.ID})
}
