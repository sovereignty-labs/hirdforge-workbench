package main

import (
	"strings"
	"testing"
)

// TestValidateBindAddr pins the D11 gate as generalized by Phase 6 Task 6.2
// (spec approved 2026-09-07): a non-loopback bind without a token refuses to
// start, and — the new line — a non-loopback bind without TLS refuses too
// (a bearer token over plaintext is a credential broadcast, so "token
// configured, no TLS" is as much a refusal as "no token"). Loopback needs
// neither (dev, tests, the desktop's local mode). The pre-Phase-6 cases are
// the same set v1's internal/workbench/bind_test.go pins; the two old
// "with token" cases now expect refusal because they are plaintext-remote —
// the behavior the approved spec removes, with the TLS-configured
// counterparts added below.
func TestValidateBindAddr(t *testing.T) {
	cases := []struct {
		name    string
		addr    string
		token   string
		tls     bool
		wantErr bool
	}{
		{"loopback v4 no token", "127.0.0.1:7777", "", false, false},
		{"loopback v6 no token", "[::1]:7777", "", false, false},
		{"localhost no token", "localhost:7777", "", false, false},
		{"loopback plaintext with token", "127.0.0.1:7777", "secret-token", false, false},
		{"non-loopback no token", "0.0.0.0:7777", "", false, true},
		{"wildcard empty host no token", ":7777", "", false, true},
		{"lan address no token", "192.0.2.5:7777", "", false, true},
		{"non-loopback token no TLS (plaintext remote refused)", "0.0.0.0:7777", "secret-token", false, true},
		{"lan address token no TLS (plaintext remote refused)", "192.0.2.5:7777", "secret-token", false, true},
		{"non-loopback token with TLS", "0.0.0.0:7777", "secret-token", true, false},
		{"lan address token with TLS", "192.0.2.5:7777", "secret-token", true, false},
		{"unparseable address", "not-an-addr", "", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateBindAddr(tc.addr, tc.token, tc.tls)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateBindAddr(%q, %q, tls=%v) error = %v, wantErr %v", tc.addr, tc.token, tc.tls, err, tc.wantErr)
			}
		})
	}
}

// TestValidateBindAddrPlaintextRemoteRefusalText: the spec's acceptance line
// — the refusal names both missing pieces (the cert env vars) and the
// reason (the broadcast).
func TestValidateBindAddrPlaintextRemoteRefusalText(t *testing.T) {
	err := validateBindAddr("192.0.2.5:7777", "secret-token", false)
	if err == nil {
		t.Fatal("plaintext remote must refuse")
	}
	for _, want := range []string{"TLS", envTLSCert, envTLSKey, "broadcast"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal text %q must name %q", err.Error(), want)
		}
	}
}

func TestIsLoopbackHost(t *testing.T) {
	if !isLoopbackHost("127.0.0.1") {
		t.Error("127.0.0.1 must be loopback")
	}
	if !isLoopbackHost("::1") {
		t.Error("::1 must be loopback (SplitHostPort strips brackets before this is called)")
	}
	if !isLoopbackHost("localhost") {
		t.Error("localhost must be loopback")
	}
	if isLoopbackHost("") {
		t.Error("empty host (wildcard bind) must not be loopback")
	}
	if isLoopbackHost("0.0.0.0") {
		t.Error("0.0.0.0 must not be loopback")
	}
	if isLoopbackHost("example.com") {
		t.Error("a hostname that is not a literal loopback IP must not be loopback")
	}
}

func TestValidateBindAddrAuthMultiUserAndOIDC(t *testing.T) {
	cases := []struct {
		name          string
		addr          string
		token         string
		tls           bool
		multiUserAuth bool
		wantErr       bool
	}{
		{"non-loopback + TLS + multiUser/OIDC (no token) allowed", "192.0.2.10:7799", "", true, true, false},
		{"wildcard + TLS + multiUser/OIDC (no token) allowed", "0.0.0.0:7777", "", true, true, false},
		{"non-loopback + NO TLS + multiUser/OIDC STILL refused", "192.0.2.10:7799", "", false, true, true},
		{"wildcard + NO TLS + multiUser/OIDC STILL refused", "0.0.0.0:7777", "", false, true, true},
		{"non-loopback + TLS + NO token + NO multiUser STILL refused", "192.0.2.10:7799", "", true, false, true},
		{"non-loopback + NO TLS + NO token + NO multiUser STILL refused", "0.0.0.0:7777", "", false, false, true},
		{"loopback + NO TLS + multiUser/OIDC allowed", "127.0.0.1:7777", "", false, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateBindAddrAuth(tc.addr, tc.token, tc.tls, tc.multiUserAuth)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateBindAddrAuth(%q, %q, tls=%v, multiUser=%v) err = %v, wantErr %v",
					tc.addr, tc.token, tc.tls, tc.multiUserAuth, err, tc.wantErr)
			}
		})
	}
}
