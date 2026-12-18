package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"

	"github.com/zalando/go-keyring"
)

// Task 6.1 — bearer-token issuance (docs/specs/PHASE6_EXECUTION_SPEC_v1.md).
// The token stops being env-only: env wins when set, then the OS keychain is
// the home (a restart reads it — no rotation on boot), and a first start on a
// non-loopback bind mints. The v1 donor (internal/workbench/keychain.go,
// Task 4.4) is re-derived, not imported: the v2 line does not couple to the
// frozen v1 package (D36). The donor's invariants carry over: the token's
// only two destinations are RAM and the OS keychain — there is no
// plaintext-on-disk path in the design at all, so a keychain that is absent
// or faulting can only degrade to a refusal, never to a file.

const keychainService = "hirdforge-workbench"

// errKeychainNotFound is the sentinel for "no stored token for this account".
var errKeychainNotFound = errors.New("no stored token for this account")

// keychain is the injectable OS-secret-store seam (real in production,
// faked in tests — the sandbox has no Secret Service).
type keychain interface {
	Set(account, secret string) error
	Get(account string) (string, error) // errKeychainNotFound when absent
	Delete(account string) error        // idempotent: absent is not an error
}

// osKeychain wraps go-keyring uniformly across platforms (D30: verified on
// Linux; a backend that isn't there or doesn't work returns an error and the
// caller refuses — never a silent plaintext fallback).
type osKeychain struct{}

func (osKeychain) Set(account, secret string) error {
	return keyring.Set(keychainService, account, secret)
}

func (osKeychain) Get(account string) (string, error) {
	v, err := keyring.Get(keychainService, account)
	if errors.Is(err, keyring.ErrNotFound) {
		return "", errKeychainNotFound
	}
	return v, err
}

func (osKeychain) Delete(account string) error {
	err := keyring.Delete(keychainService, account)
	if errors.Is(err, keyring.ErrNotFound) {
		return nil // idempotent
	}
	return err
}

// bearerAccount is the keychain account for a server instance's bearer
// token: the data dir (the token is per dataDir — the same home server_id
// takes in Task 6.4). Distinct from the Gitea token's account (the forge
// host, Task 6.4) and the v1 provider-key accounts (provider base URLs).
func bearerAccount(dataDir string) string { return dataDir }

// mintToken mints a strong bearer token: 32 random bytes, hex.
func mintToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// multiUserAuthConfigured reports whether multi-user / OIDC authentication is
// configured for this server: OIDC (issuer + client ID), a SecretKey for
// multi-user TOTP/vault sealing, or at least one existing user row in SQLite.
func (c Config) multiUserAuthConfigured(existingUsers bool) bool {
	return existingUsers || c.SecretKey != "" || (c.OIDCIssuer != "" && c.OIDCClientID != "")
}

// hasExistingUsers reports whether <dataDir>/state.sqlite already exists on
// disk and contains at least one row in the users table. It opens the DB
// read-only without creating the directory or file, and fails closed (false)
// on any missing file, missing table, or read error.
func hasExistingUsers(dataDir string) bool {
	if dataDir == "" {
		return false
	}
	dbPath := filepath.Join(dataDir, "state.sqlite")
	if _, err := os.Stat(dbPath); err != nil {
		return false
	}
	u := &url.URL{
		Scheme:   "file",
		Path:     dbPath,
		RawQuery: "mode=ro&_pragma=busy_timeout(2000)",
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return false
	}
	defer db.Close()
	var one int
	if err := db.QueryRow(`SELECT 1 FROM users LIMIT 1`).Scan(&one); err != nil {
		return false
	}
	return one == 1
}

// resolveToken fills cfg.Token when it is empty, in the spec's order: env
// (already in cfg) wins; then, when multi-user / OIDC auth is configured
// (OIDC issuer+clientID, SecretKey, or existing SQLite users), no legacy bearer
// token is required or minted (cfg.Token stays empty cleanly so headless
// Linux/Docker OIDC servers do not require an OS keychain); otherwise the
// keychain (a restart reads it — no rotation on boot), and for a non-loopback
// bind without multi-user auth, a mint stored in the keychain and printed once
// to stderr (bootstrap). A loopback bind with no token anywhere stays
// tokenless: D11's loopback behavior is unchanged.
func resolveToken(cfg *Config, kc keychain) error {
	return resolveTokenWithMode(cfg, kc, cfg.multiUserAuthConfigured(hasExistingUsers(cfg.DataDir)))
}

// resolveTokenWithMode is the explicit-mode entry point behind resolveToken
// (used by main.go after checking existing SQLite users once, and by tests).
func resolveTokenWithMode(cfg *Config, kc keychain, multiUserMode bool) error {
	if cfg.Token != "" {
		return nil // env wins over stored
	}
	if multiUserMode {
		// Multi-user / OIDC mode: authMiddleware arms the gate fail-closed
		// (even pre-setup with 0 users), so no legacy bearer token or OS
		// keychain is needed.
		return nil
	}
	stored, err := kc.Get(bearerAccount(cfg.DataDir))
	if err == nil {
		cfg.Token = stored
		return nil
	}
	if !errors.Is(err, errKeychainNotFound) {
		// A keychain fault (not "absent"): on loopback the keychain is
		// simply unused (no token is needed); on non-loopback it is a
		// refusal — the credential store must work before a credential
		// crosses a network.
		host, _, _ := net.SplitHostPort(cfg.Addr)
		if isLoopbackHost(host) {
			fmt.Fprintf(os.Stderr, "workbench-server: keychain unavailable (%v); starting without a token (loopback bind)\n", err)
			return nil
		}
		return fmt.Errorf("refusing to start: non-loopback bind %q requires a bearer token; %s is not set and the OS keychain is unavailable (%v); set %s or restore the keychain", cfg.Addr, envToken, err, envToken)
	}
	// No stored token.
	host, _, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		return err
	}
	if isLoopbackHost(host) {
		return nil // loopback: tokenless, D11 unchanged
	}
	tok, err := mintToken()
	if err != nil {
		return fmt.Errorf("minting bearer token: %w", err)
	}
	if err := kc.Set(bearerAccount(cfg.DataDir), tok); err != nil {
		return fmt.Errorf("refusing to start: non-loopback bind %q requires a bearer token; minting was refused because the OS keychain is unavailable (%v); set %s instead", cfg.Addr, err, envToken)
	}
	cfg.Token = tok
	fmt.Fprintf(os.Stderr, "workbench-server: minted bearer token (stored in OS keychain, account %q); shown once, not printed again: %s\n", bearerAccount(cfg.DataDir), tok)
	return nil
}

// rotateToken is the explicit operator rotation action (spec 6.1: rotation
// is never on boot). It replaces the stored token for the data dir (Set
// overwrites the account) and returns the new one for the once-to-stderr
// print. A keychain fault leaves the stored token untouched.
func rotateToken(cfg *Config, kc keychain) (string, error) {
	tok, err := mintToken()
	if err != nil {
		return "", fmt.Errorf("minting bearer token: %w", err)
	}
	if err := kc.Set(bearerAccount(cfg.DataDir), tok); err != nil {
		return "", fmt.Errorf("rotating bearer token: the OS keychain is unavailable (%v); the stored token is unchanged", err)
	}
	return tok, nil
}
