//go:build linux

package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/hostexec"
)

// The admin socket is root-only (0600, peer uid 0). CLI subcommands that
// write state go through the daemon so the audit hash chain has one writer.

type adminRequestView struct {
	ID            string                  `json:"id"`
	Digest        string                  `json:"digest"`
	Short         string                  `json:"short"`
	State         string                  `json:"state"`
	Command       string                  `json:"command"`
	Cwd           string                  `json:"cwd"`
	RunAs         string                  `json:"run_as"`
	TimeoutMS     int64                   `json:"timeout_ms"`
	SecretEnvKeys []string                `json:"secret_env_keys"`
	Context       hostexec.RequestContext `json:"claimed_context"`
	Provenance    []string                `json:"provenance"`
	ExpiresAt     string                  `json:"expires_at"`
}

type pendingEnroll struct {
	TokenSHA256 string `json:"token_sha256"`
	Label       string `json:"label"`
	ExpiresAt   string `json:"expires_at"`
}

func (o *Opsd) AdminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin/requests/{id}", func(w http.ResponseWriter, r *http.Request) {
		o.mu.Lock()
		p, ok := o.get(r.PathValue("id"))
		var v adminRequestView
		if ok {
			v = adminRequestView{p.ID, p.Digest, p.Short, p.State, p.Req.Command, p.Req.Cwd, p.Req.RunAs, p.Req.TimeoutMS,
				p.Req.SecretEnvKeys, p.Req.Context, p.Provenance, p.ExpiresAt.Format(time.RFC3339)}
		}
		o.mu.Unlock()
		if !ok {
			writeAPIErr(w, apiErr(404, hostexec.CodeNotFound, "no such request"))
			return
		}
		writeJSON(w, 200, v)
	})
	mux.HandleFunc("POST /admin/requests/{id}/approve", func(w http.ResponseWriter, r *http.Request) {
		if e := o.ApproveCLI(r.PathValue("id")); e != nil {
			writeAPIErr(w, e)
			return
		}
		writeJSON(w, 200, map[string]string{"state": hostexec.StateConfirmed})
	})
	mux.HandleFunc("POST /admin/enroll", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Label string `json:"label"`
		}
		if e := decodeBody(w, r, &body); e != nil {
			writeAPIErr(w, e)
			return
		}
		url, e := o.StartEnroll(body.Label)
		if e != nil {
			writeAPIErr(w, e)
			return
		}
		writeJSON(w, 200, map[string]string{"url": url})
	})
	mux.HandleFunc("POST /admin/credentials/{id}/revoke", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		ok, err := o.creds.Revoke(id)
		if err != nil {
			writeAPIErr(w, apiErr(500, "store_failed", err.Error()))
			return
		}
		if !ok {
			writeAPIErr(w, apiErr(404, hostexec.CodeNotFound, "no such credential"))
			return
		}
		o.auditf("credential.revoked", map[string]any{"credential_id": id})
		writeJSON(w, 200, map[string]string{"revoked": id})
	})
	return mux
}

// StartEnroll mints the enrollment token (§1.2.3 step 1) and returns the URL.
func (o *Opsd) StartEnroll(label string) (string, *apiError) {
	if l := len(label); l < 1 || l > 64 {
		return "", apiErr(400, hostexec.CodeInvalid, "label must be 1..64 characters")
	}
	for _, r := range label {
		if r < 0x20 || r == 0x7f {
			return "", apiErr(400, hostexec.CodeInvalid, "label contains control characters")
		}
	}
	tok := make([]byte, 32)
	_, _ = rand.Read(tok)
	token := b64u(tok)
	sum := sha256.Sum256([]byte(token))
	exp := o.now().Add(10 * time.Minute).UTC()
	pe := pendingEnroll{TokenSHA256: fmt.Sprintf("%x", sum), Label: label, ExpiresAt: exp.Format(time.RFC3339)}
	b, _ := json.Marshal(pe)
	if err := writeFileAtomic(o.cfg.enrollPendingPath(), b, 0o600); err != nil {
		return "", apiErr(500, "store_failed", err.Error())
	}
	o.auditf("enroll.started", map[string]any{"label": label, "expires_at": pe.ExpiresAt})
	return o.cfg.Origin + "/enroll#t=" + token, nil
}

var errNoPending = errors.New("no pending enrollment")
