//go:build linux

package main

import (
	"context"
	"net"
	"net/http"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/hostexec"
)

type ctxKey int

const peerKey ctxKey = 1

func connContext(ctx context.Context, c net.Conn) context.Context {
	if pc, ok := c.(*peerConn); ok {
		return context.WithValue(ctx, peerKey, pc.Cred)
	}
	return ctx
}

func peerFrom(ctx context.Context) PeerCred {
	pc, _ := ctx.Value(peerKey).(PeerCred)
	return pc
}

// ControlHandler serves the workbench-server <-> opsd protocol (§4.3).
func (o *Opsd) ControlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, r *http.Request) {
		ri := map[string]hostexec.RunAsInfo{}
		for name, id := range o.ids {
			ri[name] = hostexec.RunAsInfo{UID: int(id.UID), Groups: id.GroupNames}
		}
		writeJSON(w, 200, hostexec.HealthResponse{
			OK: true, Protocol: hostexec.Protocol, Version: o.version, ApproverURL: o.cfg.Origin,
			Enrolled: len(o.creds.Active()), RunAs: ri,
		})
	})
	mux.HandleFunc("POST /v1/requests", func(w http.ResponseWriter, r *http.Request) {
		var req hostexec.CreateRequest
		if e := decodeBody(w, r, &req); e != nil {
			writeAPIErr(w, e)
			return
		}
		p, token, e := o.Propose(req, peerFrom(r.Context()))
		if e != nil {
			writeAPIErr(w, e)
			return
		}
		writeJSON(w, 201, hostexec.CreateResponse{
			ID: p.ID, Digest: p.Digest, Short: p.Short, State: hostexec.StateAwaiting,
			ConfirmURL: o.cfg.Origin + "/r/" + p.ID, ExpiresAt: p.ExpiresAt.Format(time.RFC3339Nano), ExecToken: token,
		})
	})
	mux.HandleFunc("GET /v1/requests/{id}", func(w http.ResponseWriter, r *http.Request) {
		var wait time.Duration
		if s := r.URL.Query().Get("wait"); s != "" {
			d, err := time.ParseDuration(s)
			if err != nil || d < 0 {
				writeAPIErr(w, apiErr(400, hostexec.CodeInvalid, "bad wait"))
				return
			}
			wait = min(d, 30*time.Second)
		}
		st, e := o.Status(r.Context(), r.PathValue("id"), r.Header.Get(hostexec.ExecTokenHeader), wait)
		if e != nil {
			writeAPIErr(w, e)
			return
		}
		writeJSON(w, 200, st)
	})
	mux.HandleFunc("POST /v1/requests/{id}/execute", func(w http.ResponseWriter, r *http.Request) {
		var body hostexec.ExecuteRequest
		// Existence/token/state are checked first so a probing caller learns
		// 409/403 without needing a body.
		o.mu.Lock()
		p, ok := o.get(r.PathValue("id"))
		o.mu.Unlock()
		if !ok {
			writeAPIErr(w, apiErr(404, hostexec.CodeNotFound, "no such request"))
			return
		}
		tok := r.Header.Get(hostexec.ExecTokenHeader)
		if !p.tokenOK(tok) {
			writeAPIErr(w, apiErr(403, hostexec.CodeBadExecToken, "bad exec token"))
			return
		}
		o.mu.Lock()
		e := execStateErr(p)
		o.mu.Unlock()
		if e != nil {
			writeAPIErr(w, e)
			return
		}
		if e := decodeBody(w, r, &body); e != nil {
			writeAPIErr(w, e)
			return
		}
		res, e := o.Execute(r.Context(), p.ID, tok, body)
		if e != nil {
			writeAPIErr(w, e)
			return
		}
		writeJSON(w, 200, res)
	})
	mux.HandleFunc("DELETE /v1/requests/{id}", func(w http.ResponseWriter, r *http.Request) {
		if e := o.Cancel(r.PathValue("id"), r.Header.Get(hostexec.ExecTokenHeader)); e != nil {
			writeAPIErr(w, e)
			return
		}
		writeJSON(w, 200, hostexec.CancelResponse{State: hostexec.StateCancelled})
	})
	return mux
}
