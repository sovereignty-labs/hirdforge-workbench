package main

import (
	"fmt"
	"net"
)

// The D11 bind gate (v1 donor: internal/workbench/bind.go, Task 4.5),
// re-derived for the v2 line so the successor does not couple to the frozen
// v1 package that Phase 7 retires. Behavior is identical to the donor — a
// non-loopback bind without a configured token refuses to start — and both
// copies are pinned by the same test cases (bind_test.go here,
// internal/workbench/bind_test.go in v1).

// isLoopbackHost reports whether host refers only to the local machine. An
// empty host (wildcard bind, e.g. from ":8080") is treated as non-loopback
// since it binds every interface.
func isLoopbackHost(host string) bool {
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validateBindAddr refuses a non-loopback bind address unless a token is
// configured: the process must not silently listen on an exposed interface
// with no auth enforced. Phase 6 (Task 6.2) generalizes the refusal: a
// non-loopback bind also requires TLS — credentials over plaintext HTTP are a
// credential broadcast, so "auth configured, no TLS" is as much a refusal as
// "no auth". Loopback keeps working plaintext (dev, tests, the desktop's local
// mode — the walkthrough suite must not need certs).
func validateBindAddr(addr, token string, tlsConfigured bool) error {
	return validateBindAddrAuth(addr, token, tlsConfigured, false)
}

// validateBindAddrAuth extends validateBindAddr to permit non-loopback binds
// when multi-user / OIDC auth is configured without a legacy bearer token.
// TLS remains strictly mandatory on every non-loopback bind, and a
// non-loopback bind with neither a bearer token nor multi-user auth is still
// refused.
func validateBindAddrAuth(addr, token string, tlsConfigured, multiUserAuthConfigured bool) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	if isLoopbackHost(host) {
		return nil
	}
	if token == "" && !multiUserAuthConfigured {
		return fmt.Errorf("refusing to bind non-loopback address %q: set %s (or configure OIDC / %s / multi-user accounts) to enable auth before binding beyond loopback", addr, envToken, envSecretKey)
	}
	if !tlsConfigured {
		return fmt.Errorf("refusing to bind non-loopback address %q without TLS: a bearer token or session cookie over plaintext is a credential broadcast; set %s and %s to operator-supplied cert/key files (no self-signed default, no autocert in v1)", addr, envTLSCert, envTLSKey)
	}
	return nil
}
