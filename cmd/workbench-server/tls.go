package main

import (
	"crypto/tls"
	"fmt"
)

// Task 6.2 — TLS (docs/specs/PHASE6_EXECUTION_SPEC_v1.md). The operator
// brings a cert (LAN or Tailscale-style); there is no self-signed-by-default
// (a server that mints its own cert trains the operator to click through
// warnings, which is worse than refusing to start) and no autocert/Let's
// Encrypt client in v1 (outbound ACME + renewal timers are their own
// product). With certs configured the server listens HTTPS and WSS rides
// along (same http.Server, ListenAndServeTLS); without them it is plaintext
// exactly as before.

// loadTLSCert validates the TLS config at startup and returns the
// *tls.Config for run() (nil when TLS is not configured). Both-or-neither:
// a half-configured pair is a startup error. The files must exist and parse
// at startup — a broken cert is a refuse-to-start, never a plaintext
// fallback (the D11 posture extended: no silent downgrade, anywhere, ever).
func loadTLSCert(cfg Config) (*tls.Config, error) {
	if (cfg.TLSCert == "") != (cfg.TLSKey == "") {
		return nil, fmt.Errorf("tls: %s and %s must be set together (both or neither)", envTLSCert, envTLSKey)
	}
	if cfg.TLSCert == "" {
		return nil, nil
	}
	cert, err := tls.LoadX509KeyPair(cfg.TLSCert, cfg.TLSKey)
	if err != nil {
		return nil, fmt.Errorf("tls: %w — refusing to start; a broken cert is never a plaintext fallback", err)
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}}, nil
}
