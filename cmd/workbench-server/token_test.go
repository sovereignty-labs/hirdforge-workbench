package main

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// Task 6.1 — bearer-token issuance tests (docs/specs/PHASE6_EXECUTION_SPEC_v1.md).

// fakeKeychain is an injectable in-memory keychain for deterministic tests
// (the sandbox has no OS Secret Service) — the v1 donor's test shape,
// re-derived for the v2 line.
type fakeKeychain struct {
	m      map[string]string
	setErr error
	getErr error
	sets   int
}

func (f *fakeKeychain) Set(account, secret string) error {
	if f.setErr != nil {
		return f.setErr
	}
	f.sets++
	if f.m == nil {
		f.m = map[string]string{}
	}
	f.m[account] = secret
	return nil
}

func (f *fakeKeychain) Get(account string) (string, error) {
	if f.getErr != nil {
		return "", f.getErr
	}
	v, ok := f.m[account]
	if !ok {
		return "", errKeychainNotFound
	}
	return v, nil
}

func (f *fakeKeychain) Delete(account string) error {
	delete(f.m, account)
	return nil
}

var tokenHex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

// TestResolveTokenEnvWinsOverKeychain: explicit beats stored — a set env
// token is used as-is, the keychain is neither read for the decision nor
// written.
func TestResolveTokenEnvWinsOverKeychain(t *testing.T) {
	fk := &fakeKeychain{m: map[string]string{"/data": "kc-tok"}}
	cfg := &Config{Addr: "127.0.0.1:7777", DataDir: "/data", Token: "env-tok"}
	if err := resolveToken(cfg, fk); err != nil {
		t.Fatalf("resolveToken: %v", err)
	}
	if cfg.Token != "env-tok" {
		t.Errorf("token = %q, want env-tok (env wins over stored)", cfg.Token)
	}
	if fk.sets != 0 {
		t.Error("env-wins must not mint or store")
	}
}

// TestResolveTokenRestartReadsKeychainNoRotation: a restart with no env
// token reads the stored one and does not rotate (no Set on boot).
func TestResolveTokenRestartReadsKeychainNoRotation(t *testing.T) {
	fk := &fakeKeychain{m: map[string]string{"/data": "kc-tok"}}
	cfg := &Config{Addr: "127.0.0.1:7777", DataDir: "/data"}
	if err := resolveToken(cfg, fk); err != nil {
		t.Fatalf("resolveToken: %v", err)
	}
	if cfg.Token != "kc-tok" {
		t.Errorf("token = %q, want kc-tok (restart reads the keychain)", cfg.Token)
	}
	if fk.sets != 0 {
		t.Error("restart must not rotate (no keychain write on boot)")
	}
}

// TestResolveTokenLoopbackWithoutTokenStaysTokenless: D11 unchanged — a
// loopback bind with no token anywhere starts tokenless (no auth, no mint).
func TestResolveTokenLoopbackWithoutTokenStaysTokenless(t *testing.T) {
	fk := &fakeKeychain{}
	cfg := &Config{Addr: "127.0.0.1:7777", DataDir: "/data"}
	if err := resolveToken(cfg, fk); err != nil {
		t.Fatalf("resolveToken: %v", err)
	}
	if cfg.Token != "" {
		t.Errorf("loopback without a token must stay tokenless (D11 unchanged), got %q", cfg.Token)
	}
	if fk.sets != 0 {
		t.Error("loopback must not mint")
	}
}

// TestResolveTokenNonLoopbackMintsIntoKeychain: first start on a non-loopback
// bind with no token anywhere mints a strong token, stores it in the
// keychain under the data-dir account, and carries it in the config.
func TestResolveTokenNonLoopbackMintsIntoKeychain(t *testing.T) {
	fk := &fakeKeychain{}
	cfg := &Config{Addr: "192.0.2.5:7777", DataDir: "/data"}
	if err := resolveToken(cfg, fk); err != nil {
		t.Fatalf("resolveToken: %v", err)
	}
	if !tokenHex64.MatchString(cfg.Token) {
		t.Errorf("minted token %q is not 64 hex chars", cfg.Token)
	}
	if fk.m["/data"] != cfg.Token {
		t.Error("the minted token must be stored in the keychain under the data-dir account")
	}
}

// TestResolveTokenNonLoopbackKeychainUnavailableRefuses: a non-loopback bind
// that cannot obtain a token (keychain faulting on read or write) refuses to
// start — memory-only is not a server mode (the donor's 3c, D11's posture).
func TestResolveTokenNonLoopbackKeychainUnavailableRefuses(t *testing.T) {
	cases := map[string]*fakeKeychain{
		"get-fault": {getErr: errors.New("no secret service")},
		"set-fault": {setErr: errors.New("no secret service")},
	}
	for name, fk := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := &Config{Addr: "192.0.2.5:7777", DataDir: "/data"}
			err := resolveToken(cfg, fk)
			if err == nil {
				t.Fatal("non-loopback without a usable keychain must refuse to start")
			}
			if cfg.Token != "" {
				t.Error("a refused start must not carry a token")
			}
		})
	}
}

// TestResolveTokenLoopbackKeychainFaultProceedsTokenless: on loopback the
// keychain is simply unused — a faulting backend does not block a start that
// needs no credential.
func TestResolveTokenLoopbackKeychainFaultProceedsTokenless(t *testing.T) {
	fk := &fakeKeychain{getErr: errors.New("no secret service")}
	cfg := &Config{Addr: "127.0.0.1:7777", DataDir: "/data"}
	if err := resolveToken(cfg, fk); err != nil {
		t.Fatalf("loopback with a faulting keychain must still start (the keychain is unused): %v", err)
	}
	if cfg.Token != "" {
		t.Errorf("token = %q, want empty", cfg.Token)
	}
}

// TestMintTokenUnique: mints are 64 hex chars and never repeat.
func TestMintTokenUnique(t *testing.T) {
	a, err := mintToken()
	if err != nil {
		t.Fatalf("mintToken: %v", err)
	}
	b, err := mintToken()
	if err != nil {
		t.Fatalf("mintToken: %v", err)
	}
	if a == b {
		t.Error("two mints must differ")
	}
	if !tokenHex64.MatchString(a) || !tokenHex64.MatchString(b) {
		t.Errorf("mint shape: %q / %q", a, b)
	}
}

// TestRotateTokenReplacesStored: the explicit rotation action replaces the
// stored token under the same account.
func TestRotateTokenReplacesStored(t *testing.T) {
	fk := &fakeKeychain{m: map[string]string{"/data": "old-tok"}}
	cfg := &Config{DataDir: "/data"}
	tok, err := rotateToken(cfg, fk)
	if err != nil {
		t.Fatalf("rotateToken: %v", err)
	}
	if tok == "old-tok" {
		t.Error("rotation must produce a new token")
	}
	if fk.m["/data"] != tok {
		t.Error("rotation must store the new token under the same account")
	}
}

// TestRotateTokenKeychainUnavailableLeavesStoredUnchanged: a failed rotation
// is loud and leaves the stored token untouched (no delete-then-mint window
// in which the operator is left with neither).
func TestRotateTokenKeychainUnavailableLeavesStoredUnchanged(t *testing.T) {
	fk := &fakeKeychain{m: map[string]string{"/data": "old-tok"}, setErr: errors.New("no secret service")}
	cfg := &Config{DataDir: "/data"}
	if _, err := rotateToken(cfg, fk); err == nil {
		t.Fatal("rotation with an unavailable keychain must fail loudly")
	}
	if fk.m["/data"] != "old-tok" {
		t.Error("a failed rotation must leave the stored token unchanged")
	}
}

func TestResolveTokenNonLoopbackHeadlessMultiUserAndOIDC(t *testing.T) {
	noKeychain := &fakeKeychain{
		getErr: errors.New("no secret service"),
		setErr: errors.New("no secret service"),
	}

	t.Run("non-loopback + TLS + OIDC without token or keychain boots cleanly", func(t *testing.T) {
		nonexistentDir := filepath.Join(t.TempDir(), "fresh-data")
		cfg := &Config{
			Addr:         "192.0.2.10:7799",
			DataDir:      nonexistentDir,
			TLSCert:      "/cert.pem",
			TLSKey:       "/key.pem",
			OIDCIssuer:   "https://idp.example.test/realms/demo",
			OIDCClientID: "workbench-client",
		}
		multiUserAuth := cfg.multiUserAuthConfigured(hasExistingUsers(cfg.DataDir))
		if !multiUserAuth {
			t.Fatal("expected multiUserAuthConfigured=true for OIDC config")
		}
		if err := resolveTokenWithMode(cfg, noKeychain, multiUserAuth); err != nil {
			t.Fatalf("resolveTokenWithMode: %v", err)
		}
		if cfg.Token != "" {
			t.Fatalf("expected cfg.Token to stay empty in OIDC mode, got %q", cfg.Token)
		}
		if noKeychain.sets != 0 {
			t.Fatalf("expected no keychain minting in OIDC mode, sets=%d", noKeychain.sets)
		}
		if err := validateBindAddrAuth(cfg.Addr, cfg.Token, cfg.TLSCert != "" && cfg.TLSKey != "", multiUserAuth); err != nil {
			t.Fatalf("validateBindAddrAuth(TLS + OIDC): %v", err)
		}
		if err := validateBindAddrAuth(cfg.Addr, cfg.Token, false, multiUserAuth); err == nil {
			t.Fatal("non-loopback + NO TLS + OIDC must still be refused")
		}
		// hasExistingUsers must not create dataDir before NewServer.
		if _, err := os.Stat(nonexistentDir); !os.IsNotExist(err) {
			t.Fatalf("startup check must not create dataDir before NewServer, stat err=%v", err)
		}
	})

	t.Run("non-loopback + SecretKey without token or keychain boots cleanly", func(t *testing.T) {
		cfg := &Config{
			Addr:      "0.0.0.0:7777",
			DataDir:   filepath.Join(t.TempDir(), "fresh-secret"),
			SecretKey: "unit-test-secret-key-not-real",
		}
		if err := resolveToken(cfg, noKeychain); err != nil {
			t.Fatalf("resolveToken(SecretKey): %v", err)
		}
		if cfg.Token != "" {
			t.Fatalf("expected empty token in SecretKey mode, got %q", cfg.Token)
		}
	})

	t.Run("non-loopback + existing SQLite user without token or keychain boots cleanly", func(t *testing.T) {
		dir := t.TempDir()
		db, err := storepkg.New(filepath.Join(dir, "state.sqlite"))
		if err != nil {
			t.Fatalf("store.New: %v", err)
		}
		if _, err := db.CreateUser(storepkg.User{
			Username:     "owner",
			Role:         "owner",
			PasswordHash: "stub-hash",
		}); err != nil {
			t.Fatalf("CreateUser: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("db.Close: %v", err)
		}
		if !hasExistingUsers(dir) {
			t.Fatal("hasExistingUsers = false, want true when state.sqlite has a user")
		}
		cfg := &Config{
			Addr:    "192.0.2.10:7799",
			DataDir: dir,
		}
		if err := resolveToken(cfg, noKeychain); err != nil {
			t.Fatalf("resolveToken(existing SQLite users): %v", err)
		}
		if cfg.Token != "" {
			t.Fatalf("expected empty token when SQLite users exist, got %q", cfg.Token)
		}
	})

	t.Run("non-loopback + partial OIDC (missing client ID) still refuses without keychain", func(t *testing.T) {
		cfg := &Config{
			Addr:       "192.0.2.10:7799",
			DataDir:    filepath.Join(t.TempDir(), "partial-oidc"),
			OIDCIssuer: "https://idp.example.test/realms/demo",
		}
		if err := resolveToken(cfg, noKeychain); err == nil {
			t.Fatal("partial OIDC without client ID must still require bearer token on non-loopback")
		}
	})
}
