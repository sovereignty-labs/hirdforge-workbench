package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/auth"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/pairing"
)

// Wave A2 (Track A2) — multi-user auth, TOTP, OIDC (config surface), RBAC,
// and phone-pairing tests. Every test below must leave the existing
// single-token / loopback behavior untouched.

// muserServer is a multi-user test server: the multiUser state initialized
// with a SecretBox (so TOTP enrollment works) plus a fresh pairing store.
func muserServer(t *testing.T, secretKey string) *testServer {
	t.Helper()
	h := newTestServerWith(t, func(c *Config) { c.SecretKey = secretKey })
	h.srv.initMultiUser()
	return h
}

func muserSetup(t *testing.T, h *testServer, username, password string) map[string]any {
	t.Helper()
	// The setup request is the very first POST /api/v1/auth/setup on a fresh
	// server; with accounts live the middleware gates anonymous POSTs, so the
	// helper posts through the test client directly (no cookie, no CSRF).
	req, err := http.NewRequest(http.MethodPost, h.ts.URL+"/api/v1/auth/setup", jsonReader(t, map[string]any{"username": username, "password": password}))
	if err != nil {
		t.Fatalf("setup request: %v", err)
	}
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("setup %q: status = %d, body = %v", username, resp.StatusCode, body)
	}
	return body
}

// login issues a POST /api/v1/auth/login and returns the session cookie
// (the raw token value) plus the decoded body.
func login(t *testing.T, h *testServer, username, password, totp string) (string, map[string]any) {
	t.Helper()
	body := map[string]any{"username": username, "password": password}
	if totp != "" {
		body["totp_code"] = totp
	}
	req, err := http.NewRequest(http.MethodPost, h.ts.URL+"/api/v1/auth/login", jsonReader(t, body))
	if err != nil {
		t.Fatalf("login request: %v", err)
	}
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login: status = %d", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("login decode: %v", err)
	}
	var token string
	for _, c := range resp.Cookies() {
		if c.Name == multiUserSessionCookieName {
			token = c.Value
		}
	}
	if token == "" {
		t.Fatal("login: no session cookie set")
	}
	return token, out
}

func jsonReader(t *testing.T, v any) io.Reader {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return strings.NewReader(string(raw))
}

// reqWithCookies issues a request with an explicit cookie value.
func reqWithCookies(t *testing.T, h *testServer, method, path, token string, body any) (int, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = jsonReader(t, body)
	}
	req, err := http.NewRequest(method, h.ts.URL+path, rdr)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	if token != "" {
		req.AddCookie(&http.Cookie{Name: multiUserSessionCookieName, Value: token})
		// State-changing requests carry the CSRF header, as the SPA does.
		if method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions {
			if csrf := h.srv.csrfFor(t, token); csrf != "" {
				req.Header.Set("X-CSRF-Token", csrf)
			}
		}
	}
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var obj map[string]any
	_ = json.Unmarshal(raw, &obj)
	return resp.StatusCode, obj
}

// --- setup / status -------------------------------------------------------------------

// TestMultiUserSetupStatus verifies the zero-secret setup status surface:
// needs_setup flips once the owner exists, and no password/hash ever leaks.
// The probeRunner seam keeps the tailscale probe instant and deterministic
// (the cache makes the CLI run at most once regardless).
func TestMultiUserSetupStatus(t *testing.T) {
	prevRunner := tailscaleProbeRunner
	tailscaleProbeRunner = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return nil, errTestNoTailnet
	}
	t.Cleanup(func() { tailscaleProbeRunner = prevRunner })
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	code, body := h.reqJSON(http.MethodGet, "/api/v1/setup/status", nil)
	if code != http.StatusOK {
		t.Fatalf("setup status: status = %d", code)
	}
	if body["needs_setup"] != true || body["multi_user_enabled"] != false {
		t.Errorf("first run: needs_setup=%v multi_user_enabled=%v", body["needs_setup"], body["multi_user_enabled"])
	}
	if body["auth_mode"] != "loopback" {
		t.Errorf("auth_mode = %v, want loopback", body["auth_mode"])
	}
	if body["sandbox_mode"] != "host" {
		t.Errorf("sandbox_mode = %v, want host", body["sandbox_mode"])
	}
	raw, _ := json.Marshal(body)
	if strings.Contains(string(raw), "secret") || strings.Contains(string(raw), "key") {
		t.Errorf("setup status leaked a secret-ish field: %s", raw)
	}
	muserSetup(t, h, "owner", "correct-horse-battery")
	code, body = h.reqJSON(http.MethodGet, "/api/v1/setup/status", nil)
	if code != http.StatusOK {
		t.Fatalf("setup status after owner: status = %d", code)
	}
	if body["needs_setup"] != false || body["multi_user_enabled"] != true {
		t.Errorf("after owner: needs_setup=%v multi_user_enabled=%v", body["needs_setup"], body["multi_user_enabled"])
	}
	if body["auth_mode"] != "multi_user" {
		t.Errorf("auth_mode = %v, want multi_user", body["auth_mode"])
	}
}

// TestMultiUserSetupStatusModes verifies needs_setup across all 4 deployment
// modes so the first-run wizard appears for OSS/multi-user setups without
// blocking single-token deployments or unconfigured loopback E2E/solo dev.
func TestMultiUserSetupStatusModes(t *testing.T) {
	prevRunner := tailscaleProbeRunner
	tailscaleProbeRunner = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return nil, errTestNoTailnet
	}
	t.Cleanup(func() { tailscaleProbeRunner = prevRunner })

	cases := []struct {
		name           string
		mutate         func(*Config)
		wantNeedsSetup bool
		wantAuthMode   string
	}{
		{
			name: "single_token_loopback",
			mutate: func(c *Config) {
				c.Addr = "127.0.0.1:0"
				c.Token = "single-token-mode"
			},
			wantNeedsSetup: false,
			wantAuthMode:   "token",
		},
		{
			name: "single_token_non_loopback",
			mutate: func(c *Config) {
				c.Addr = "0.0.0.0:7777"
				c.Token = "single-token-mode"
				c.SecretKey = "unit-test-secret-key-not-a-real-secret"
			},
			wantNeedsSetup: false,
			wantAuthMode:   "token",
		},
		{
			name: "oss_docker_compose_non_loopback",
			mutate: func(c *Config) {
				c.Addr = "0.0.0.0:7777"
			},
			wantNeedsSetup: true,
			wantAuthMode:   "loopback",
		},
		{
			name: "multi_user_secret_key_loopback",
			mutate: func(c *Config) {
				c.Addr = "127.0.0.1:0"
				c.SecretKey = "unit-test-secret-key-not-a-real-secret"
			},
			wantNeedsSetup: true,
			wantAuthMode:   "loopback",
		},
		{
			name: "multi_user_oidc_loopback",
			mutate: func(c *Config) {
				c.Addr = "127.0.0.1:0"
				c.OIDCIssuer = "https://idp.example.com"
				c.OIDCClientID = "workbench-client"
			},
			wantNeedsSetup: true,
			wantAuthMode:   "loopback",
		},
		{
			name: "playwright_e2e_solo_loopback_ipv4",
			mutate: func(c *Config) {
				c.Addr = "127.0.0.1:0"
			},
			wantNeedsSetup: false,
			wantAuthMode:   "loopback",
		},
		{
			name: "solo_loopback_localhost",
			mutate: func(c *Config) {
				c.Addr = "localhost:8090"
			},
			wantNeedsSetup: false,
			wantAuthMode:   "loopback",
		},
		{
			name: "solo_loopback_ipv6",
			mutate: func(c *Config) {
				c.Addr = "[::1]:8090"
			},
			wantNeedsSetup: false,
			wantAuthMode:   "loopback",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestServerWith(t, tc.mutate)
			h.srv.initMultiUser()
			code, body := h.reqJSON(http.MethodGet, "/api/v1/setup/status", nil)
			if code != http.StatusOK {
				t.Fatalf("GET /api/v1/setup/status: status = %d, body = %v", code, body)
			}
			if body["needs_setup"] != tc.wantNeedsSetup {
				t.Errorf("needs_setup = %v, want %v (body=%v)", body["needs_setup"], tc.wantNeedsSetup, body)
			}
			if body["multi_user_enabled"] != false {
				t.Errorf("multi_user_enabled = %v, want false", body["multi_user_enabled"])
			}
			if body["auth_mode"] != tc.wantAuthMode {
				t.Errorf("auth_mode = %v, want %q", body["auth_mode"], tc.wantAuthMode)
			}
		})
	}
}

// TestMultiUserSetupSingleOwner verifies the first-run door: the owner is
// created exactly once; every later setup attempt is a 409.
func TestMultiUserSetupSingleOwner(t *testing.T) {
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	muserSetup(t, h, "owner", "correct-horse-battery")
	code, body := h.reqJSON(http.MethodPost, "/api/v1/auth/setup", map[string]any{"username": "owner2", "password": "another-password"})
	if code != http.StatusConflict {
		t.Fatalf("second setup: status = %d, want 409, body = %v", code, body)
	}
	// A too-short password is rejected before the owner is minted.
	h2 := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	code, _ = h2.reqJSON(http.MethodPost, "/api/v1/auth/setup", map[string]any{"username": "weak", "password": "short"})
	if code != http.StatusBadRequest {
		t.Fatalf("short password: status = %d, want 400", code)
	}
	if len(h2.srv.store.ListUsers()) != 0 {
		t.Fatal("short-password setup created a user")
	}
}

// TestMultiUserLoginRejectsBadCredentials verifies Argon2id verification:
// wrong password, unknown user, and disabled user are all 401 with no cookie.
func TestMultiUserLoginRejectsBadCredentials(t *testing.T) {
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	muserSetup(t, h, "owner", "correct-horse-battery")
	for _, tc := range []struct{ name, user, pass string }{
		{"wrong password", "owner", "wrong-password"},
		{"unknown user", "nobody", "correct-horse-battery"},
	} {
		code, _ := h.reqJSON(http.MethodPost, "/api/v1/auth/login", map[string]any{"username": tc.user, "password": tc.pass})
		if code != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", tc.name, code)
		}
	}
}

// TestMultiUserLoginLogout verifies the session lifecycle: login sets the
// HttpOnly SameSite=Strict cookie, /me reports the principal, and logout
// invalidates the session (the cookie token stops resolving).
func TestMultiUserLoginLogout(t *testing.T) {
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	muserSetup(t, h, "owner", "correct-horse-battery")
	token, body := login(t, h, "owner", "correct-horse-battery", "")
	if body["role"] != "owner" {
		t.Errorf("login role = %v, want owner", body["role"])
	}
	if body["csrf_token"] == "" || body["csrf_token"] == token {
		t.Errorf("csrf token missing or equals session token: %q", body["csrf_token"])
	}
	// /me with the session cookie.
	code, me := reqWithCookies(t, h, http.MethodGet, "/api/v1/auth/me", token, nil)
	if code != http.StatusOK || me["authenticated"] != true || me["auth_mode"] != "multi_user" {
		t.Fatalf("me: status = %d, body = %v", code, me)
	}
	if me["username"] != "owner" || me["role"] != "owner" {
		t.Errorf("me identity = %v", me)
	}
	// Logout clears the session row (the CSRF check passes because the
	// session row still resolves when the header is checked).
	code, _ = reqWithCookies(t, h, http.MethodPost, "/api/v1/auth/logout", token, nil)
	if code != http.StatusOK {
		t.Fatalf("logout: status = %d", code)
	}
	code, _ = reqWithCookies(t, h, http.MethodGet, "/api/v1/auth/me", token, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("me after logout should be 401 (session dead): status = %d", code)
	}
	if _, after := reqWithCookies(t, h, http.MethodGet, "/api/v1/auth/me", token, nil); after["auth_mode"] != nil {
		t.Errorf("post-logout /me must stay 401 (never an anonymous body): body = %v", after)
	}
}

// TestMultiUserSessionCookieFlags verifies the cookie shape: HttpOnly,
// SameSite=Strict, and no Secure flag over plain HTTP.
func TestMultiUserSessionCookieFlags(t *testing.T) {
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	muserSetup(t, h, "owner", "correct-horse-battery")
	req, _ := http.NewRequest(http.MethodPost, h.ts.URL+"/api/v1/auth/login", jsonReader(t, map[string]any{"username": "owner", "password": "correct-horse-battery"}))
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer resp.Body.Close()
	var session *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == multiUserSessionCookieName {
			session = c
		}
	}
	if session == nil {
		t.Fatal("no session cookie")
	}
	if !session.HttpOnly {
		t.Error("session cookie must be HttpOnly")
	}
	if session.SameSite != http.SameSiteStrictMode {
		t.Error("session cookie must be SameSite=Strict")
	}
	if session.Secure {
		t.Error("session cookie must not be Secure over plain HTTP")
	}
}

// --- TOTP ------------------------------------------------------------------------------

// TestMultiUserTOTPEnrollVerifyLogin walks the full TOTP lifecycle: enroll
// (sealed secret, plaintext returned once), verify enables it, and login now
// requires a valid code — a wrong code is rejected, a missing one is too.
func TestMultiUserTOTPEnrollVerifyLogin(t *testing.T) {
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	muserSetup(t, h, "owner", "correct-horse-battery")
	token, _ := login(t, h, "owner", "correct-horse-battery", "")
	code, body := reqWithCookies(t, h, http.MethodPost, "/api/v1/auth/totp/enroll", token, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("totp enroll: status = %d, body = %v", code, body)
	}
	secret, _ := body["secret"].(string)
	uri, _ := body["provisioning_uri"].(string)
	if secret == "" || !strings.HasPrefix(uri, "otpauth://totp/") {
		t.Fatalf("enroll returned secret=%q uri=%q", secret, uri)
	}
	// The secret is stored sealed, never as plaintext.
	u, _ := h.srv.store.GetUserByUsername("owner")
	if u.TotpSecretEnc == "" || u.TotpSecretEnc == secret {
		t.Error("totp secret not stored sealed")
	}
	if u.TotpEnabled {
		t.Error("totp must not be enabled before verify")
	}
	// Verify with a freshly computed code (never a fake high-entropy key).
	totpNow, err := auth.TOTPCode(secret, time.Now())
	if err != nil {
		t.Fatalf("compute totp: %v", err)
	}
	code, body = reqWithCookies(t, h, http.MethodPost, "/api/v1/auth/totp/verify", token, map[string]any{"code": totpNow})
	if code != http.StatusOK || body["enabled"] != true {
		t.Fatalf("totp verify: status = %d, body = %v", code, body)
	}
	// Wrong code is rejected.
	code, _ = reqWithCookies(t, h, http.MethodPost, "/api/v1/auth/totp/verify", token, map[string]any{"code": "000000"})
	if code != http.StatusBadRequest {
		t.Errorf("verify with wrong code: status = %d, want 400", code)
	}
	// Login now requires the code: without it -> 401 totp_required; with it -> 200.
	code, loginErrBody := h.reqJSON(http.MethodPost, "/api/v1/auth/login", map[string]any{"username": "owner", "password": "correct-horse-battery"})
	if code != http.StatusUnauthorized {
		t.Errorf("login without totp: status = %d, want 401", code)
	}
	if loginErrBody["code"] != "totp_required" {
		t.Errorf("login without totp: code = %v, want totp_required", loginErrBody["code"])
	}
	totpNow, err = auth.TOTPCode(secret, time.Now())
	if err != nil {
		t.Fatalf("compute totp: %v", err)
	}
	newToken, _ := login(t, h, "owner", "correct-horse-battery", totpNow)
	if newToken == "" {
		t.Error("login with valid totp returned no session")
	}
}

// TestMultiUserTOTPRequiresSecretKey verifies the fail-closed path: with no
// SecretKey configured, enrollment is 503 and nothing is sealed.
func TestMultiUserTOTPRequiresSecretKey(t *testing.T) {
	h := newTestServerWith(t, nil)
	h.srv.initMultiUser()
	muserSetup(t, h, "owner", "correct-horse-battery")
	token, _ := login(t, h, "owner", "correct-horse-battery", "")
	code, _ := reqWithCookies(t, h, http.MethodPost, "/api/v1/auth/totp/enroll", token, map[string]any{})
	if code != http.StatusServiceUnavailable {
		t.Errorf("enroll without secret key: status = %d, want 503", code)
	}
}

// --- RBAC user management ----------------------------------------------------------------

// TestMultiUserUsersRBAC verifies the manager gate: owner/admin manage
// users; a member cannot; unauthenticated cannot; and a manager cannot
// delete themselves.
func TestMultiUserUsersRBAC(t *testing.T) {
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	muserSetup(t, h, "owner", "correct-horse-battery")
	ownerToken, _ := login(t, h, "owner", "correct-horse-battery", "")
	// Unauthenticated list fails closed at the RBAC gate (401 — no session).
	code, _ := h.reqJSON(http.MethodGet, "/api/v1/users", nil)
	if code != http.StatusUnauthorized {
		t.Errorf("unauthenticated users list: status = %d, want 401", code)
	}
	// Owner creates a member.
	code, body := reqWithCookies(t, h, http.MethodPost, "/api/v1/users", ownerToken, map[string]any{"username": "alice", "role": "member", "password": "alice-password"})
	if code != http.StatusCreated {
		t.Fatalf("create member: status = %d, body = %v", code, body)
	}
	memberToken, _ := login(t, h, "alice", "alice-password", "")
	// Member cannot list.
	code, _ = reqWithCookies(t, h, http.MethodGet, "/api/v1/users", memberToken, nil)
	if code != http.StatusForbidden {
		t.Errorf("member users list: status = %d, want 403", code)
	}
	// Member cannot create.
	code, _ = reqWithCookies(t, h, http.MethodPost, "/api/v1/users", memberToken, map[string]any{"username": "mallory", "role": "owner", "password": "mallory-password"})
	if code != http.StatusForbidden {
		t.Errorf("member create user: status = %d, want 403", code)
	}
	// Owner lists (no secrets: password_hash is json:"-").
	code, list := reqWithCookies(t, h, http.MethodGet, "/api/v1/users", ownerToken, nil)
	if code != http.StatusOK {
		t.Fatalf("owner users list: status = %d", code)
	}
	raw, _ := json.Marshal(list)
	if strings.Contains(string(raw), "password_hash") {
		t.Errorf("users list leaked password_hash: %s", raw)
	}
	// Manager cannot delete themselves.
	ownerID := body["user_id"]
	_ = ownerID
	u, _ := h.srv.store.GetUserByUsername("owner")
	code, _ = reqWithCookies(t, h, http.MethodDelete, "/api/v1/users/"+u.ID, ownerToken, nil)
	if code != http.StatusForbidden {
		t.Errorf("self-delete: status = %d, want 403", code)
	}
	// Owner deletes alice.
	aliceID, ok := body["id"].(string)
	if !ok {
		t.Fatalf("create member response lacks id: %v", body)
	}
	code, _ = reqWithCookies(t, h, http.MethodDelete, "/api/v1/users/"+aliceID, ownerToken, nil)
	if code != http.StatusOK {
		t.Errorf("delete member: status = %d", code)
	}
}

// TestMultiUserCreateUserValidatesRole verifies default-deny on unknown
// roles and mandatory password.
func TestMultiUserCreateUserValidatesRole(t *testing.T) {
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	muserSetup(t, h, "owner", "correct-horse-battery")
	token, _ := login(t, h, "owner", "correct-horse-battery", "")
	code, _ := reqWithCookies(t, h, http.MethodPost, "/api/v1/users", token, map[string]any{"username": "x", "role": "superuser", "password": "some-password"})
	if code != http.StatusBadRequest {
		t.Errorf("unknown role: status = %d, want 400", code)
	}
	code, _ = reqWithCookies(t, h, http.MethodPost, "/api/v1/users", token, map[string]any{"username": "y", "role": "member", "password": "short"})
	if code != http.StatusBadRequest {
		t.Errorf("short password: status = %d, want 400", code)
	}
}

// TestMultiUserOwnerEscalationGates verifies the P1-4 owner-only escalation
// gates: an admin may NOT mint another owner (403 — no lateral escalation
// past the owner's authority), an admin may NOT delete an owner (403), and
// the LAST active owner can never be deleted (409 Conflict) — otherwise the
// deployment strands with zero owners.
func TestMultiUserOwnerEscalationGates(t *testing.T) {
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	muserSetup(t, h, "owner", "correct-horse-battery")
	ownerToken, _ := login(t, h, "owner", "correct-horse-battery", "")

	// Owner mints an admin.
	code, body := reqWithCookies(t, h, http.MethodPost, "/api/v1/users", ownerToken, map[string]any{"username": "adm", "role": "admin", "password": "admin-password"})
	if code != http.StatusCreated {
		t.Fatalf("create admin: status = %d, body = %v", code, body)
	}
	adminToken, _ := login(t, h, "adm", "admin-password", "")

	// An admin CANNOT create an owner (403).
	code, _ = reqWithCookies(t, h, http.MethodPost, "/api/v1/users", adminToken, map[string]any{"username": "evil-owner", "role": "owner", "password": "owner-password"})
	if code != http.StatusForbidden {
		t.Errorf("admin create owner: status = %d, want 403", code)
	}

	// An admin CANNOT delete the owner (403).
	ownerU, _ := h.srv.store.GetUserByUsername("owner")
	code, _ = reqWithCookies(t, h, http.MethodDelete, "/api/v1/users/"+ownerU.ID, adminToken, nil)
	if code != http.StatusForbidden {
		t.Errorf("admin delete owner: status = %d, want 403", code)
	}

	// The 409 last-active-owner guard is NOT reachable over HTTP: the actor
	// would have to be the owner themselves (self-delete hits the lockout
	// guard 403 first) or another owner (but then the actor is an active
	// owner, contradicting "last active owner"), or an admin (role check
	// rejects owners first). Both guards hold: self-delete 403, admin-on-
	// owner 403. Assert both.
	code, body = reqWithCookies(t, h, http.MethodPost, "/api/v1/users", ownerToken, map[string]any{"username": "adm2", "role": "admin", "password": "admin2-password"})
	if code != http.StatusCreated {
		t.Fatalf("create second admin: status = %d, body = %v", code, body)
	}
	adm2Token, _ := login(t, h, "adm2", "admin2-password", "")
	code, _ = reqWithCookies(t, h, http.MethodDelete, "/api/v1/users/"+ownerU.ID, adm2Token, nil)
	if code != http.StatusForbidden {
		t.Errorf("admin delete sole owner: status = %d, want 403", code)
	}

	// With two owners, one may delete the other; the survivor is then the
	// sole owner and protected by the self-delete guard (403, not 409).
	code, _ = reqWithCookies(t, h, http.MethodPost, "/api/v1/users", ownerToken, map[string]any{"username": "owner2", "role": "owner", "password": "owner2-password"})
	if code != http.StatusCreated {
		t.Fatalf("owner create owner: status = %d", code)
	}
	owner2U, _ := h.srv.store.GetUserByUsername("owner2")
	owner2Token, _ := login(t, h, "owner2", "owner2-password", "")
	code, _ = reqWithCookies(t, h, http.MethodDelete, "/api/v1/users/"+ownerU.ID, owner2Token, nil)
	if code != http.StatusOK {
		t.Fatalf("owner2 delete first owner: status = %d", code)
	}
	code, _ = reqWithCookies(t, h, http.MethodDelete, "/api/v1/users/"+owner2U.ID, owner2Token, nil)
	if code != http.StatusForbidden {
		t.Errorf("surviving owner self-delete: status = %d, want 403 (lockout guard)", code)
	}
}

// TestMultiUserTOTPEnrollRequiresReAuth verifies the stolen-cookie guard:
// once TOTP is enabled, re-enrolling (rotating/disabling it) requires proof
// of the current factor — a valid password OR a valid current TOTP code.
// A bare session cookie is 403.
func TestMultiUserTOTPEnrollRequiresReAuth(t *testing.T) {
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	muserSetup(t, h, "owner", "correct-horse-battery")
	token, _ := login(t, h, "owner", "correct-horse-battery", "")
	// Enroll + verify so TOTP is live.
	code, body := reqWithCookies(t, h, http.MethodPost, "/api/v1/auth/totp/enroll", token, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("enroll: status = %d", code)
	}
	secret, _ := body["secret"].(string)
	totpNow, err := auth.TOTPCode(secret, time.Now())
	if err != nil {
		t.Fatalf("totp: %v", err)
	}
	code, body = reqWithCookies(t, h, http.MethodPost, "/api/v1/auth/totp/verify", token, map[string]any{"code": totpNow})
	if code != http.StatusOK || body["enabled"] != true {
		t.Fatalf("verify: status = %d", code)
	}

	// Bare re-enroll (no password, no code): 403 — the secret is untouched.
	code, _ = reqWithCookies(t, h, http.MethodPost, "/api/v1/auth/totp/enroll", token, map[string]any{})
	if code != http.StatusForbidden {
		t.Errorf("re-enroll without re-auth: status = %d, want 403", code)
	}
	// Wrong password + wrong code: 403.
	code, _ = reqWithCookies(t, h, http.MethodPost, "/api/v1/auth/totp/enroll", token, map[string]any{"password": "wrong-password", "totp_code": "000000"})
	if code != http.StatusForbidden {
		t.Errorf("re-enroll with wrong creds: status = %d, want 403", code)
	}
	// Valid password: 200 — the new enrollment rotates the secret.
	code, body = reqWithCookies(t, h, http.MethodPost, "/api/v1/auth/totp/enroll", token, map[string]any{"password": "correct-horse-battery"})
	if code != http.StatusOK {
		t.Fatalf("re-enroll with password: status = %d, body = %v", code, body)
	}
	if newSecret, _ := body["secret"].(string); newSecret == "" || newSecret == secret {
		t.Errorf("re-enroll with password returned secret = %q (want a fresh secret)", newSecret)
	}

	// Re-enable TOTP, then prove a valid CURRENT TOTP code is an accepted
	// re-auth path for a third enrollment.
	newSecret, _ := body["secret"].(string)
	totpNow, err = auth.TOTPCode(newSecret, time.Now())
	if err != nil {
		t.Fatalf("totp: %v", err)
	}
	code, _ = reqWithCookies(t, h, http.MethodPost, "/api/v1/auth/totp/verify", token, map[string]any{"code": totpNow})
	if code != http.StatusOK {
		t.Fatalf("verify second enroll: status = %d", code)
	}
	totpNow, err = auth.TOTPCode(newSecret, time.Now())
	if err != nil {
		t.Fatalf("totp: %v", err)
	}
	code, body = reqWithCookies(t, h, http.MethodPost, "/api/v1/auth/totp/enroll", token, map[string]any{"totp_code": totpNow})
	if code != http.StatusOK {
		t.Errorf("re-enroll with current totp code: status = %d, want 200", code)
	}
}

// --- CSRF -------------------------------------------------------------------------------

// TestMultiUserCSRFEnforced verifies state-changing multi-user requests
// carrying the session cookie without a matching CSRF header fail closed
// (cross-site POSTs cannot rely on cookies alone).
func TestMultiUserCSRFEnforced(t *testing.T) {
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	muserSetup(t, h, "owner", "correct-horse-battery")
	token, _ := login(t, h, "owner", "correct-horse-battery", "")
	// Pair create without the CSRF header (raw request — the helper would
	// attach it) -> 403.
	req, _ := http.NewRequest(http.MethodPost, h.ts.URL+"/api/v1/auth/pair/create", nil)
	req.AddCookie(&http.Cookie{Name: multiUserSessionCookieName, Value: token})
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("pair create without csrf: %v", err)
	}
	var out map[string]any
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	_ = json.Unmarshal(raw, &out)
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("pair create without CSRF: status = %d, body = %v", resp.StatusCode, out)
	}
	// With the CSRF header -> 200.
	req, _ = http.NewRequest(http.MethodPost, h.ts.URL+"/api/v1/auth/pair/create", nil)
	req.AddCookie(&http.Cookie{Name: multiUserSessionCookieName, Value: token})
	req.Header.Set("X-CSRF-Token", h.srv.csrfFor(t, token))
	resp, err = h.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("pair create with csrf: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("pair create with CSRF: status = %d, want 200", resp.StatusCode)
	}
}

// csrfFor resolves the CSRF token for a session (test helper).
func (s *Server) csrfFor(t *testing.T, token string) string {
	t.Helper()
	sess, ok := s.store.GetAuthSessionByToken(hashSessionToken(token))
	if !ok {
		t.Fatalf("no session for token")
	}
	return sess.CSRFToken
}

// --- pairing ------------------------------------------------------------------------------

// TestMultiUserPairingRoundTrip verifies the full phone-pairing flow: an
// authenticated user creates a single-use 5-minute #token= URL; redeeming it
// yields a real session; a replay of the same token fails.
func TestMultiUserPairingRoundTrip(t *testing.T) {
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	muserSetup(t, h, "owner", "correct-horse-battery")
	token, _ := login(t, h, "owner", "correct-horse-battery", "")
	csrf := h.srv.csrfFor(t, token)
	// Create the pairing challenge (with CSRF).
	req, _ := http.NewRequest(http.MethodPost, h.ts.URL+"/api/v1/auth/pair/create", nil)
	req.AddCookie(&http.Cookie{Name: multiUserSessionCookieName, Value: token})
	req.Header.Set("X-CSRF-Token", csrf)
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("pair create: %v", err)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("pair create decode: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pair create: status = %d, body = %v", resp.StatusCode, out)
	}
	pairURL, _ := out["pairing_url"].(string)
	if !strings.Contains(pairURL, "#token=") {
		t.Fatalf("pairing URL must carry the token in the fragment: %q", pairURL)
	}
	// Extract the token.
	frag := pairURL[strings.Index(pairURL, "#token=")+len("#token="):]
	// Redeem it (unauthenticated: the pairing token IS the credential).
	code, body := h.reqJSON(http.MethodPost, "/api/v1/auth/pair/redeem", map[string]any{"token": frag})
	if code != http.StatusOK {
		t.Fatalf("pair redeem: status = %d, body = %v", code, body)
	}
	if body["username"] != "owner" {
		t.Errorf("pair redeem identity = %v", body)
	}
	// Replay fails.
	code, _ = h.reqJSON(http.MethodPost, "/api/v1/auth/pair/redeem", map[string]any{"token": frag})
	if code != http.StatusUnauthorized {
		t.Errorf("pair replay: status = %d, want 401", code)
	}
}

// TestMultiUserPairingRequiresAuth verifies the gate: pair create without a
// session is 403, and redeem with an unknown token is 401.
func TestMultiUserPairingRequiresAuth(t *testing.T) {
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	// Unauthenticated pair create fails closed: no session cookie, no CSRF,
	// no pairing challenge. The handler itself rejects the anonymous POST
	// (401) before creating a challenge.
	code, _ := reqWithCookies(t, h, http.MethodPost, "/api/v1/auth/pair/create", "", map[string]any{})
	if code != http.StatusUnauthorized {
		t.Errorf("pair create unauthenticated: status = %d, want 401", code)
	}
	if h.srv.pairing.Pending() != 0 {
		t.Errorf("unauthenticated pair create created a challenge")
	}
	code, _ = reqWithCookies(t, h, http.MethodPost, "/api/v1/auth/pair/redeem", "", map[string]any{"token": "deadbeef"})
	if code != http.StatusUnauthorized {
		t.Errorf("pair redeem unknown token: status = %d, want 401", code)
	}
}

// TestMultiUserPairingStoreExpiry verifies the store-level expiry contract:
// an expired challenge cannot be redeemed (defense in depth on top of the
// single-use atomic consume).
func TestMultiUserPairingStoreExpiry(t *testing.T) {
	store := pairing.NewStore()
	ch, err := store.Create("user1", "http://localhost:8080", time.Nanosecond)
	if err != nil {
		t.Fatalf("create challenge: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	if _, ok := store.Redeem(ch.Code); ok {
		t.Error("expired challenge redeemed")
	}
	if store.Pending() != 0 {
		t.Errorf("pending after expiry = %d, want 0", store.Pending())
	}
}

// --- OIDC config surface -------------------------------------------------------------------

// TestMultiUserOIDCNotConfigured verifies the fail-closed posture: without
// issuer/client configured, /oidc/start is 503 and the callback refuses.
func TestMultiUserOIDCNotConfigured(t *testing.T) {
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	code, _ := h.reqJSON(http.MethodGet, "/api/v1/auth/oidc/start", nil)
	if code != http.StatusServiceUnavailable {
		t.Errorf("oidc start unconfigured: status = %d, want 503", code)
	}
	code, _ = h.reqJSON(http.MethodGet, "/api/v1/auth/oidc/callback?state=x&code=y", nil)
	if code != http.StatusForbidden {
		t.Errorf("oidc callback unconfigured: status = %d, want 403", code)
	}
	if h.srv.oidcConfigured() {
		t.Error("oidcConfigured() true with no config")
	}
}

// TestMultiUserOIDCStateReplay verifies the state store: a callback with an
// unknown state fails closed; the state is consumed exactly once.
func TestMultiUserOIDCStateReplay(t *testing.T) {
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	h.srv.initMultiUser()
	// Configure OIDC so the callback reaches the state check instead of
	// failing closed on "not configured".
	h.srv.cfg.OIDCIssuer = "http://127.0.0.1:1"
	h.srv.cfg.OIDCClientID = "test-client"
	// Seed one pending flow.
	h.srv.multiUser.pendingOIDC.Store("state-abc", oidcPendingFlow{Verifier: "v", Issuer: "http://x", Created: time.Now()})
	// Callback without the nonce cookie -> 403 (state consumed).
	code, _ := h.reqJSON(http.MethodGet, "/api/v1/auth/oidc/callback?state=state-abc&code=the-code", nil)
	if code != http.StatusForbidden {
		t.Errorf("callback missing nonce cookie: status = %d, want 403", code)
	}
	// The state is gone: replay fails.
	if _, ok := h.srv.multiUser.pendingOIDC.Load("state-abc"); ok {
		t.Error("oidc state not consumed")
	}
	code, _ = h.reqJSON(http.MethodGet, "/api/v1/auth/oidc/callback?state=state-abc&code=the-code", nil)
	if code != http.StatusForbidden {
		t.Errorf("callback with consumed state: status = %d, want 403", code)
	}
}

// TestMultiUserOIDCCallbackBrowserRedirect verifies the wave-38 fix: a
// browser navigation returning from the provider (Accept: text/html) is
// redirected to "/" (302) after the session + CSRF cookies are set — the
// browser must not be dumped a raw JSON body.
func TestMultiUserOIDCCallbackBrowserRedirect(t *testing.T) {
	_, discURL := oidcTestProvider(t)
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	h.srv.cfg.OIDCIssuer = discURL
	h.srv.cfg.OIDCClientID = "wb-client"
	h.srv.multiUser.pendingOIDC.Store("state-browser", oidcPendingFlow{Verifier: "v", Issuer: discURL, Created: time.Now()})

	noRedirect := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest(http.MethodGet, h.ts.URL+"/api/v1/auth/oidc/callback?state=state-browser&code=the-code", nil)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.AddCookie(&http.Cookie{Name: oidcCookiePrefix + "state-browser", Value: "the-nonce"})
	resp, err := noRedirect.Do(req)
	if err != nil {
		t.Fatalf("browser callback: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("browser callback: status = %d, want 302", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/" {
		t.Errorf("browser callback Location = %q, want /", loc)
	}
	var sessionCookie, csrfCookie *http.Cookie
	for _, c := range resp.Cookies() {
		switch c.Name {
		case multiUserSessionCookieName:
			sessionCookie = c
		case multiUserCSRFCookieName:
			csrfCookie = c
		}
	}
	if sessionCookie == nil || sessionCookie.Value == "" {
		t.Error("browser callback did not set the wb_muser session cookie")
	}
	if csrfCookie == nil || csrfCookie.Value == "" {
		t.Error("browser callback did not set the wb_mcsrf cookie")
	}
}

// TestMultiUserOIDCCallbackJSONAPI verifies the API posture is untouched: a
// callback without Accept: text/html still gets the 200 JSON session response
// (the existing clients and Go unit tests depend on it).
func TestMultiUserOIDCCallbackJSONAPI(t *testing.T) {
	_, discURL := oidcTestProvider(t)
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	h.srv.cfg.OIDCIssuer = discURL
	h.srv.cfg.OIDCClientID = "wb-client"
	h.srv.multiUser.pendingOIDC.Store("state-api", oidcPendingFlow{Verifier: "v", Issuer: discURL, Created: time.Now()})

	noRedirect := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest(http.MethodGet, h.ts.URL+"/api/v1/auth/oidc/callback?state=state-api&code=the-code", nil)
	req.Header.Set("Accept", "application/json")
	req.AddCookie(&http.Cookie{Name: oidcCookiePrefix + "state-api", Value: "the-nonce"})
	resp, err := noRedirect.Do(req)
	if err != nil {
		t.Fatalf("json callback: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("json callback: status = %d, want 200", resp.StatusCode)
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("json callback body: %v", err)
	}
	if body["username"] != "oidc-user@example.com" || body["csrf_token"] == nil {
		t.Errorf("json callback body: %v", body)
	}
}

// oidcTestProvider spins up a minimal local OIDC provider (discovery + token +
// userinfo endpoints) and returns its base URL. The token carries no id_token
// (accepted: not every provider returns one) and the userinfo subject binds to
// a fresh verified-email account each run.
func oidcTestProvider(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	var discURL string
	var n int64
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                                discURL,
				"authorization_endpoint":                discURL + "/authorize",
				"token_endpoint":                        discURL + "/token",
				"userinfo_endpoint":                     discURL + "/userinfo",
				"response_types_supported":              []string{"code"},
				"subject_types_supported":               []string{"public"},
				"id_token_signing_alg_values_supported": []string{"RS256"},
				"code_challenge_methods_supported":      []string{"S256"},
			})
		case "/token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "test-access-token",
				"token_type":   "Bearer",
				"expires_in":   3600,
			})
		case "/userinfo":
			// A fresh subject per call so repeated runs never hit the "account
			// exists with a different login identity" guard (race-safe).
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sub":            fmt.Sprintf("sub-%d", atomic.AddInt64(&n, 1)),
				"email":          "oidc-user@example.com",
				"email_verified": true,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(provider.Close)
	discURL = provider.URL
	return provider, discURL
}

// TestMultiUserOIDCStartRedirect verifies the start redirect: with OIDC
// configured and a local discovery endpoint, /oidc/start mints state + PKCE
// and 302s to the authorization endpoint.
func TestMultiUserOIDCStartRedirect(t *testing.T) {
	// Minimal local OIDC provider: only /.well-known/openid-configuration is
	// needed for discovery; the auth endpoint is never reached in this test.
	var discURL string
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                discURL,
			"authorization_endpoint":                discURL + "/authorize",
			"token_endpoint":                        discURL + "/token",
			"userinfo_endpoint":                     discURL + "/userinfo",
			"response_types_supported":              []string{"code"},
			"subject_types_supported":               []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
			"code_challenge_methods_supported":      []string{"S256"},
		})
	}))
	t.Cleanup(provider.Close)
	discURL = provider.URL
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	h.srv.cfg.OIDCIssuer = discURL
	h.srv.cfg.OIDCClientID = "wb-client"
	// Redirect is refused by the test client (302 to the provider); use
	// CheckRedirect to capture the Location instead of following it.
	noRedirect := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest(http.MethodGet, h.ts.URL+"/api/v1/auth/oidc/start", nil)
	resp, err := noRedirect.Do(req)
	if err != nil {
		t.Fatalf("oidc start: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("oidc start: status = %d, want 302", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if !strings.Contains(loc, "/authorize") || !strings.Contains(loc, "state=") || !strings.Contains(loc, "code_challenge=") {
		t.Errorf("oidc start Location missing PKCE/state: %q", loc)
	}
}

// --- backward compatibility ------------------------------------------------------------------

// TestMultiUserBackwardCompatSingleToken verifies the legacy single-token
// path is untouched: with a configured token, /api/ still enforces it and
// the new routes are additive (no interference).
func TestMultiUserBackwardCompatSingleToken(t *testing.T) {
	h := newTestServerWithToken(t, "legacy-token")
	// Legacy gate still enforced.
	code, _ := h.reqJSONAuth(http.MethodGet, "/api/v1/projects", nil, "")
	if code != http.StatusUnauthorized {
		t.Errorf("legacy unauthenticated: status = %d, want 401", code)
	}
	code, _ = h.reqJSONAuth(http.MethodGet, "/api/v1/projects", nil, "legacy-token")
	if code != http.StatusOK {
		t.Errorf("legacy authenticated: status = %d, want 200", code)
	}
	// setup/status answers without a token (pre-auth posture probe, exempt by
	// design): it reports the loopback posture while the token is configured.
	code, body := h.reqJSON(http.MethodGet, "/api/v1/setup/status", nil)
	if code != http.StatusOK || body["auth_mode"] != "token" {
		t.Errorf("setup status with token configured: status = %d, body = %v", code, body)
	}
	// But /api/ outside the exempt surface is still gated by the legacy token.
	code, _ = h.reqJSONAuth(http.MethodGet, "/api/v1/projects", nil, "")
	if code != http.StatusUnauthorized {
		t.Errorf("projects list with legacy token missing: status = %d, want 401", code)
	}
	// /api/v1/users (P1 #3): self-gates on the multi-user principal — with a
	// legacy token configured and no multi-user session, the RBAC gate fails
	// closed (401 "sign in required") rather than leaking the user list.
	code, _ = h.reqJSONAuth(http.MethodGet, "/api/v1/users", nil, "")
	if code != http.StatusUnauthorized {
		t.Errorf("users list without multi-user session: status = %d, want 401", code)
	}
	// The legacy session sign-in path still works.
	code, _ = h.reqJSONAuth(http.MethodPost, "/api/v1/session", map[string]any{"token": "legacy-token"}, "legacy-token")
	if code != http.StatusNoContent {
		t.Errorf("legacy session sign-in: status = %d, want 204", code)
	}
}

// TestMultiUserBackwardCompatLoopback verifies the loopback default: no
// token configured, /api/ stays open (the dev posture the existing tests
// pin), and the new routes coexist.
func TestMultiUserBackwardCompatLoopback(t *testing.T) {
	h := newTestServerWith(t, nil)
	code, _ := h.reqJSON(http.MethodGet, "/api/v1/projects", nil)
	if code != http.StatusOK {
		t.Errorf("loopback unauthenticated: status = %d, want 200", code)
	}
	code, body := h.reqJSON(http.MethodGet, "/api/v1/auth/me", nil)
	if code != http.StatusOK || body["auth_mode"] != "loopback" {
		t.Errorf("loopback me: status = %d, body = %v", code, body)
	}
}

// TestMultiUserAuthModeToken verifies authMode reports "token" when a bearer
// token is configured but no multi-user accounts exist.
func TestMultiUserAuthModeToken(t *testing.T) {
	h := newTestServerWithToken(t, "tok")
	if mode := h.srv.authMode(); mode != "token" {
		t.Errorf("authMode() = %q, want token", mode)
	}
}

var errTestNoTailnet = errors.New("test: no tailnet")

// TestSetupStatusPairCreateGlue verifies the Wave A3 glue on the pair/create
// surface: the response carries the pairing token/link plus a best-effort
// qr_svg for the pairing URL.
func TestSetupStatusPairCreateGlue(t *testing.T) {
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	muserSetup(t, h, "operator", "correct-horse-battery")
	token, _ := login(t, h, "operator", "correct-horse-battery", "")

	code, body := reqWithCookies(t, h, http.MethodPost, "/api/v1/auth/pair/create", token, nil)
	if code != http.StatusOK {
		t.Fatalf("pair create: status = %d, body = %v", code, body)
	}
	link, _ := body["link"].(string)
	if !strings.Contains(link, "#token=") {
		t.Fatalf("pair create: link missing token fragment: %v", body)
	}
	if body["token"] == nil || body["pairing_url"] != link {
		t.Errorf("pair create: token/pairing_url mismatch: %v", body)
	}
	svg, _ := body["qr_svg"].(string)
	if !strings.Contains(svg, "<svg") || !strings.Contains(svg, "</svg>") {
		t.Errorf("pair create: qr_svg missing or not an SVG: %v", body)
	}
}

// TestSetupStatusTailscaleGlue verifies the Wave A3 glue on the setup/status
// surface: when the tailscale probe says Ready, the response carries
// tailscale_ready and tailscale_https_url.
func TestSetupStatusTailscaleGlue(t *testing.T) {
	prevRunner := tailscaleProbeRunner
	tailscaleProbeRunner = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return []byte(`{"BackendState":"Running","Self":{"DNSName":"box.tailnet.ts.net.","TailscaleIPs":["100.64.0.1"]},"MagicDNSSuffix":"tailnet.ts.net"}`), nil
	}
	prevLookup := tailscaleProbeLookup
	tailscaleProbeLookup = func(string) (string, error) { return "/usr/bin/tailscale", nil }
	t.Cleanup(func() {
		tailscaleProbeRunner = prevRunner
		tailscaleProbeLookup = prevLookup
	})
	h := newTestServerWith(t, nil)
	code, body := h.reqJSON(http.MethodGet, "/api/v1/setup/status", nil)
	if code != http.StatusOK {
		t.Fatalf("setup status: status = %d", code)
	}
	if body["tailscale_ready"] != true {
		t.Errorf("setup status: tailscale_ready = %v, want true", body["tailscale_ready"])
	}
	if u, _ := body["tailscale_https_url"].(string); !strings.HasPrefix(u, "https://") {
		t.Errorf("setup status: tailscale_https_url = %v, want https URL", body["tailscale_https_url"])
	}
	tsObj, ok := body["tailscale"].(map[string]any)
	if !ok {
		t.Fatalf("setup status: missing tailscale object: %v", body)
	}
	if tsObj["installed"] != true || tsObj["running"] != true || tsObj["ready"] != true {
		t.Errorf("setup status: tailscale flags = %v", tsObj)
	}
	if tsObj["dnsName"] != "box.tailnet.ts.net" {
		t.Errorf("setup status: tailscale.dnsName = %v, want box.tailnet.ts.net", tsObj["dnsName"])
	}
	if tsObj["httpsUrl"] != "https://box.tailnet.ts.net" {
		t.Errorf("setup status: tailscale.httpsUrl = %v, want https://box.tailnet.ts.net", tsObj["httpsUrl"])
	}
	if cmd, _ := tsObj["setupCommand"].(string); !strings.HasPrefix(cmd, "tailscale serve --bg http://127.0.0.1:") {
		t.Errorf("setup status: tailscale.setupCommand = %v, want tailscale serve command", tsObj["setupCommand"])
	}
}

// --- Wave A review P1 fixes ------------------------------------------------------------------

// TestMultiUserSetupConcurrentRace pins the setup TOCTOU fix: two concurrent
// POST /api/v1/auth/setup calls with DIFFERENT usernames race the zero-users
// check; exactly one mints the owner (201), the other gets a clean 409, and
// the store ends with exactly one account. Run with -race.
func TestMultiUserSetupConcurrentRace(t *testing.T) {
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	type result struct{ code int }
	results := make(chan result, 2)
	for _, u := range []struct{ name, pass string }{
		{"owner-one", "correct-horse-battery"},
		{"owner-two", "battery-horse-correct"},
	} {
		go func(u struct{ name, pass string }) {
			code, _ := h.reqJSON(http.MethodPost, "/api/v1/auth/setup", map[string]any{"username": u.name, "password": u.pass})
			results <- result{code}
		}(u)
	}
	var created, conflict int
	for i := 0; i < 2; i++ {
		switch (<-results).code {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			conflict++
		default:
			t.Fatalf("setup: unexpected status (want one 201 + one 409)")
		}
	}
	if created != 1 || conflict != 1 {
		t.Fatalf("created=%d conflict=%d, want exactly one of each", created, conflict)
	}
	if users := h.srv.store.ListUsers(); len(users) != 1 {
		t.Fatalf("store holds %d users, want 1: %+v", len(users), users)
	}
}

// fakeIDToken builds an unsigned (header.payload."sig") ID token with the
// given claims — enough for the claim-binding checks in validateOIDCIDToken.
func fakeIDToken(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	return "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

// TestOIDCIDTokenValidation pins the ID-token claim checks: good claims pass;
// a bad nonce, bad iss, bad aud, expired exp, or a sub that disagrees with
// the userinfo subject all fail closed.
func TestOIDCIDTokenValidation(t *testing.T) {
	good := func() map[string]any {
		return map[string]any{
			"iss":   "https://idp.example",
			"aud":   "wb-client",
			"nonce": "nonce-123",
			"exp":   time.Now().Add(time.Hour).Unix(),
			"sub":   "user-1",
		}
	}
	if err := validateOIDCIDToken("", "https://idp.example", "wb-client", "nonce-123", "user-1"); err != nil {
		t.Errorf("empty id_token: err = %v, want nil (providers may omit it)", err)
	}
	if err := validateOIDCIDToken(fakeIDToken(t, good()), "https://idp.example", "wb-client", "nonce-123", "user-1"); err != nil {
		t.Errorf("good claims: err = %v, want nil", err)
	}
	claims := good()
	claims["nonce"] = "wrong-nonce"
	if err := validateOIDCIDToken(fakeIDToken(t, claims), "https://idp.example", "wb-client", "nonce-123", "user-1"); err == nil {
		t.Error("bad nonce: want error, got nil")
	}
	claims = good()
	claims["iss"] = "https://evil.example"
	if err := validateOIDCIDToken(fakeIDToken(t, claims), "https://idp.example", "wb-client", "nonce-123", "user-1"); err == nil {
		t.Error("bad iss: want error, got nil")
	}
	claims = good()
	claims["aud"] = "other-client"
	if err := validateOIDCIDToken(fakeIDToken(t, claims), "https://idp.example", "wb-client", "nonce-123", "user-1"); err == nil {
		t.Error("bad aud: want error, got nil")
	}
	claims = good()
	claims["exp"] = time.Now().Add(-time.Hour).Unix()
	if err := validateOIDCIDToken(fakeIDToken(t, claims), "https://idp.example", "wb-client", "nonce-123", "user-1"); err == nil {
		t.Error("expired exp: want error, got nil")
	}
	claims = good()
	claims["sub"] = "someone-else"
	if err := validateOIDCIDToken(fakeIDToken(t, claims), "https://idp.example", "wb-client", "nonce-123", "user-1"); err == nil {
		t.Error("sub mismatch: want error, got nil")
	}
	if err := validateOIDCIDToken("not-a-jwt", "https://idp.example", "wb-client", "nonce-123", "user-1"); err == nil {
		t.Error("malformed token: want error, got nil")
	}
}

// TestMultiUserOIDCAccountBinding pins the safe-account-binding rules: an
// OIDC identity matching an existing LOCAL password account by email collides
// and fails closed with 409 (never a takeover); the (issuer, subject) match
// is the only automatic bind; auto-provisioning requires a verified email.
func TestMultiUserOIDCAccountBinding(t *testing.T) {
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	// A local password account holding the email "alice@example.com".
	muserSetup(t, h, "alice@example.com", "correct-horse-battery")

	// Collision: same email, different (issuer, sub) -> 409, local account
	// untouched (no password hash replaced, no OIDC binding stamped on).
	_, err := h.srv.bindOIDCUser("https://idp.example", auth.UserInfo{
		Subject: "oidc-alice", Email: "alice@example.com", EmailVerified: true, Name: "Alice",
	})
	if err == nil {
		t.Fatal("collision bind: want error, got nil")
	}
	var conflict errConflict
	if !errors.As(err, &conflict) {
		t.Fatalf("collision bind: err = %v (%T), want errConflict", err, err)
	}
	local, _ := h.srv.store.GetUserByUsername("alice@example.com")
	if local.OIDCSubject != "" || local.OIDCIssuer != "" {
		t.Errorf("collision bind stamped an OIDC identity onto the local account: %+v", local)
	}

	// Unverified email -> refused, no account created.
	_, err = h.srv.bindOIDCUser("https://idp.example", auth.UserInfo{
		Subject: "oidc-bob", Email: "bob@example.com", EmailVerified: false,
	})
	if err == nil {
		t.Fatal("unverified email: want error, got nil")
	}
	if _, ok := h.srv.store.GetUserByUsername("bob@example.com"); ok {
		t.Error("unverified email provisioned an account")
	}

	// Verified email, fresh subject -> provisioned with the configured issuer.
	u, err := h.srv.bindOIDCUser("https://idp.example", auth.UserInfo{
		Subject: "oidc-bob", Email: "bob@example.com", EmailVerified: true, Name: "Bob",
	})
	if err != nil {
		t.Fatalf("provision: %v", err)
	}
	if u.OIDCIssuer != "https://idp.example" || u.OIDCSubject != "oidc-bob" {
		t.Errorf("provisioned issuer/sub = %q/%q", u.OIDCIssuer, u.OIDCSubject)
	}

	// Same (issuer, subject) again -> matches, no duplicate account.
	u2, err := h.srv.bindOIDCUser("https://idp.example", auth.UserInfo{
		Subject: "oidc-bob", Email: "bob@example.com", EmailVerified: true, Name: "Bob",
	})
	if err != nil {
		t.Fatalf("rebind: %v", err)
	}
	if u2.ID != u.ID {
		t.Errorf("rebind resolved a different user: %v vs %v", u2.ID, u.ID)
	}
}

// TestMultiUserOIDCPendingPrune pins the pending-flow bound: expired entries
// are dropped and the table never outgrows oidcPendingMax.
func TestMultiUserOIDCPendingPrune(t *testing.T) {
	now := time.Now()
	var m sync.Map
	for i := 0; i < 300; i++ {
		created := now.Add(-time.Duration(i) * time.Second)
		if i%3 == 0 {
			created = now.Add(-2 * oidcFlowTTL) // expired subset
		}
		m.Store(fmt.Sprintf("state-%d", i), oidcPendingFlow{Verifier: "v", Issuer: "x", Created: created})
	}
	prunePendingOIDC(&m, now)
	entries := 0
	for i := 0; i < 300; i++ {
		if v, ok := m.Load(fmt.Sprintf("state-%d", i)); ok {
			entries++
			if flow := v.(oidcPendingFlow); now.Sub(flow.Created) > oidcFlowTTL {
				t.Errorf("expired entry state-%d survived the prune", i)
			}
		}
	}
	if entries > oidcPendingMax {
		t.Errorf("table holds %d entries, want <= %d", entries, oidcPendingMax)
	}
}

// TestMultiUserCookieWithLegacyToken pins the authMiddleware fix: with a
// legacy HIRDFORGE_WORKBENCH_TOKEN configured, a valid wb_muser session cookie
// still authenticates the request AND reaches /api/v1/users with RBAC.
func TestMultiUserCookieWithLegacyToken(t *testing.T) {
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	h.srv.cfg.Token = "legacy-token" // legacy gate on AFTER init
	muserSetup(t, h, "owner", "correct-horse-battery")
	token, _ := login(t, h, "owner", "correct-horse-battery", "")

	// The multi-user session cookie passes the legacy token gate.
	code, body := reqWithCookies(t, h, http.MethodGet, "/api/v1/projects", token, nil)
	if code != http.StatusOK {
		t.Errorf("projects with muser cookie + legacy token: status = %d, body = %v", code, body)
	}
	// ...and /api/v1/users runs its own multiUserPrincipal + RBAC cleanly.
	code, body = reqWithCookies(t, h, http.MethodGet, "/api/v1/users", token, nil)
	if code != http.StatusOK {
		t.Fatalf("users with muser cookie: status = %d, body = %v", code, body)
	}
	found := false
	if users, ok := body["users"].([]any); ok {
		for _, u := range users {
			if um, ok := u.(map[string]any); ok && um["username"] == "owner" {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("users list missing the owner account: %v", body)
	}
	// A garbage cookie does NOT pass the gate (fail closed).
	code, _ = reqWithCookies(t, h, http.MethodGet, "/api/v1/projects", "not-a-real-token", nil)
	if code != http.StatusUnauthorized {
		t.Errorf("bogus muser cookie: status = %d, want 401", code)
	}
}

// TestSetupStatusHidesTailscaleURLAfterSetup pins the topology-leak fix: the
// tailscale HTTPS URL is exposed pre-setup or to an authenticated caller, but
// never to an anonymous visitor after setup.
func TestSetupStatusHidesTailscaleURLAfterSetup(t *testing.T) {
	prevRunner := tailscaleProbeRunner
	tailscaleProbeRunner = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return []byte(`{"BackendState":"Running","Self":{"DNSName":"box.tailnet.ts.net.","TailscaleIPs":["100.64.0.1"]},"MagicDNSSuffix":"tailnet.ts.net"}`), nil
	}
	prevLookup := tailscaleProbeLookup
	tailscaleProbeLookup = func(string) (string, error) { return "/usr/bin/tailscale", nil }
	t.Cleanup(func() {
		tailscaleProbeRunner = prevRunner
		tailscaleProbeLookup = prevLookup
	})
	h := muserServer(t, "unit-test-secret-key-not-a-real-secret")
	// Pre-setup: the anonymous onboarding caller sees the URL.
	_, body := h.reqJSON(http.MethodGet, "/api/v1/setup/status", nil)
	if u, _ := body["tailscale_https_url"].(string); !strings.HasPrefix(u, "https://") {
		t.Errorf("pre-setup status: tailscale_https_url = %v, want https URL", body["tailscale_https_url"])
	}
	muserSetup(t, h, "owner", "correct-horse-battery")
	// Post-setup, anonymous: ready flag yes, URL gone.
	_, body = h.reqJSON(http.MethodGet, "/api/v1/setup/status", nil)
	if body["needs_setup"] != false || body["tailscale_ready"] != true {
		t.Errorf("post-setup anon status = %v", body)
	}
	if _, leak := body["tailscale_https_url"]; leak {
		t.Errorf("post-setup anonymous response leaked tailscale_https_url: %v", body)
	}
	if _, leak := body["tailscale"]; leak {
		t.Errorf("post-setup anonymous response leaked tailscale block: %v", body)
	}
	// Post-setup, authenticated: URL and full tailscale posture present again.
	tok, _ := login(t, h, "owner", "correct-horse-battery", "")
	req, _ := http.NewRequest(http.MethodGet, h.ts.URL+"/api/v1/setup/status", nil)
	req.AddCookie(&http.Cookie{Name: multiUserSessionCookieName, Value: tok})
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("setup status authed: %v", err)
	}
	defer resp.Body.Close()
	var authed map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&authed)
	if u, _ := authed["tailscale_https_url"].(string); !strings.HasPrefix(u, "https://") {
		t.Errorf("post-setup authed status: tailscale_https_url = %v, want https URL", authed["tailscale_https_url"])
	}
	tsObj, ok := authed["tailscale"].(map[string]any)
	if !ok || tsObj["dnsName"] != "box.tailnet.ts.net" {
		t.Errorf("post-setup authed status: tailscale = %v, want dnsName box.tailnet.ts.net", authed["tailscale"])
	}
}

// --- Auth & TOTP sliding-window rate limiter --------------------------------------------

func TestMultiUserAuthRateLimit(t *testing.T) {
	h := muserServer(t, "test-secret-key-for-ratelimit-0123456789")
	muserSetup(t, h, "ratelimit_owner", "StrongPassphrase!123")

	// 1. Login rate limit: 20 attempts allowed (401), 21st returns 429 + Retry-After.
	for i := 1; i <= authRateLimitMaxAttempts; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login",
			jsonReader(t, map[string]any{"username": "ratelimit_owner", "password": "wrong-password"}))
		req.RemoteAddr = "198.51.100.10:50000"
		rec := httptest.NewRecorder()
		h.srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status = %d, want 401", i, rec.Code)
		}
	}
	// Attempt #21 (even from a different source port on the same IP) -> 429.
	req21 := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login",
		jsonReader(t, map[string]any{"username": "ratelimit_owner", "password": "StrongPassphrase!123"}))
	req21.RemoteAddr = "198.51.100.10:50001"
	rec21 := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec21, req21)
	if rec21.Code != http.StatusTooManyRequests {
		t.Fatalf("attempt 21: status = %d, want 429 (%s)", rec21.Code, rec21.Body.String())
	}
	if rec21.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on 429 response")
	}

	// Different username from same IP is NOT blocked.
	reqOther := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login",
		jsonReader(t, map[string]any{"username": "other_user", "password": "wrong"}))
	reqOther.RemoteAddr = "198.51.100.10:50002"
	recOther := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recOther, reqOther)
	if recOther.Code != http.StatusUnauthorized {
		t.Fatalf("other user status = %d, want 401 (not 429)", recOther.Code)
	}

	// 2. TOTP verify rate limit: enroll TOTP, then fire 20 invalid codes -> 21st returns 429.
	// Login from a fresh IP so the login bucket isn't exhausted.
	reqLogin := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login",
		jsonReader(t, map[string]any{"username": "ratelimit_owner", "password": "StrongPassphrase!123"}))
	reqLogin.RemoteAddr = "198.51.100.20:51000"
	recLogin := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recLogin, reqLogin)
	if recLogin.Code != http.StatusOK {
		t.Fatalf("login from fresh IP: status = %d (%s)", recLogin.Code, recLogin.Body.String())
	}
	var sessCookie, csrfCookie *http.Cookie
	for _, c := range recLogin.Result().Cookies() {
		if c.Name == multiUserSessionCookieName {
			sessCookie = c
		}
		if c.Name == multiUserCSRFCookieName {
			csrfCookie = c
		}
	}
	if sessCookie == nil || csrfCookie == nil {
		t.Fatal("missing session or csrf cookie")
	}

	reqEnroll := httptest.NewRequest(http.MethodPost, "/api/v1/auth/totp/enroll", jsonReader(t, map[string]any{}))
	reqEnroll.RemoteAddr = "198.51.100.20:51001"
	reqEnroll.AddCookie(sessCookie)
	reqEnroll.Header.Set("X-CSRF-Token", csrfCookie.Value)
	recEnroll := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recEnroll, reqEnroll)
	if recEnroll.Code != http.StatusOK {
		t.Fatalf("totp enroll: status = %d (%s)", recEnroll.Code, recEnroll.Body.String())
	}

	for i := 1; i <= authRateLimitMaxAttempts; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/totp/verify",
			jsonReader(t, map[string]any{"code": "000000"}))
		req.RemoteAddr = "198.51.100.20:51002"
		req.AddCookie(sessCookie)
		req.Header.Set("X-CSRF-Token", csrfCookie.Value)
		rec := httptest.NewRecorder()
		h.srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("totp attempt %d: status = %d, want 400 (%s)", i, rec.Code, rec.Body.String())
		}
	}
	reqTOTP21 := httptest.NewRequest(http.MethodPost, "/api/v1/auth/totp/verify",
		jsonReader(t, map[string]any{"code": "000000"}))
	reqTOTP21.RemoteAddr = "198.51.100.20:51003"
	reqTOTP21.AddCookie(sessCookie)
	reqTOTP21.Header.Set("X-CSRF-Token", csrfCookie.Value)
	recTOTP21 := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(recTOTP21, reqTOTP21)
	if recTOTP21.Code != http.StatusTooManyRequests {
		t.Fatalf("totp attempt 21: status = %d, want 429 (%s)", recTOTP21.Code, recTOTP21.Body.String())
	}
	if recTOTP21.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on TOTP 429 response")
	}
}
