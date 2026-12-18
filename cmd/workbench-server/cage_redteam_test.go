package main

// Wave 3 "The Cage" HTTP/Auth/RBAC/CSRF/CSWSH/OIDC/TOTP/Pairing/Voice/Webhook/Design
// permanent adversarial red-team suite.
//
// Each subtest fires a concrete attack vector against the real HTTP server
// handler chain and asserts fail-closed behavior with zero secret leakage.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/auth"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

const (
	cageTestSecretKey = "cage-redteam-unit-test-secret-key"
	cageOwnerPass     = "correct-horse-battery-staple"
)

// assertSingleJSONObject verifies raw decodes as exactly one valid JSON object
// (guards against double-write bugs like `{...}{...}`).
func assertSingleJSONObject(t *testing.T, label string, raw []byte) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		t.Fatalf("%s: response is not valid JSON object (%v): %q", label, err, string(raw))
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		t.Fatalf("%s: response contains extra trailing JSON data (%v): %q", label, err, string(raw))
	}
	return obj
}

// TestCageRedTeamVector01_UnauthRejection verifies that once a multi-user owner
// exists (even with cfg.Token == ""), unauthenticated /api/v1/* REST calls and
// /api/v1/threads/{id}/events WebSocket dials are all rejected with 401.
func TestCageRedTeamVector01_UnauthRejection(t *testing.T) {
	h := muserServer(t, cageTestSecretKey)
	if h.srv.cfg.Token != "" {
		t.Fatalf("expected empty legacy Token for multi-user test, got %q", h.srv.cfg.Token)
	}
	muserSetup(t, h, "owner", cageOwnerPass)
	ownerTok, _ := login(t, h, "owner", cageOwnerPass, "")

	// Seed a real project + thread as the authenticated owner.
	repo := newCommittedRepo(t)
	code, proj := reqWithCookies(t, h, http.MethodPost, "/api/v1/projects", ownerTok, map[string]any{"path": repo, "name": "cage-proj"})
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("seed project: status=%d body=%v", code, proj)
	}
	pid := str(proj, "id")
	code, th := reqWithCookies(t, h, http.MethodPost, "/api/v1/projects/"+pid+"/threads", ownerTok, map[string]any{"title": "cage-thread"})
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("seed thread: status=%d body=%v", code, th)
	}
	tid := str(th, "id")

	// Unauthenticated REST endpoints must all return 401.
	for _, path := range []string{
		"/api/v1/projects",
		"/api/v1/auth/me",
		"/api/v1/users",
		"/api/v1/threads/" + tid,
	} {
		code, _ := h.reqJSON(http.MethodGet, path, nil)
		if code != http.StatusUnauthorized {
			t.Errorf("unauthenticated GET %s: status = %d, want 401", path, code)
		}
	}

	// Unauthenticated WS upgrade on /events must return 401.
	wsURL := "ws" + strings.TrimPrefix(h.ts.URL, "http") + "/api/v1/threads/" + tid + "/events"
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err == nil {
		conn.Close()
		t.Fatal("unauthenticated /events WS upgrade succeeded, want 401")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("unauthenticated /events WS upgrade: status = %d (err=%v), want 401", status, err)
	}
}

// TestCageRedTeamVector02_SetupRaceAndRerun verifies that concurrent first-run
// setup calls produce exactly one 201 and one 409, and any subsequent re-run
// is rejected with 409.
func TestCageRedTeamVector02_SetupRaceAndRerun(t *testing.T) {
	h := muserServer(t, cageTestSecretKey)
	const racers = 2
	start := make(chan struct{})
	codes := make(chan int, racers)
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		wg.Add(1)
		name := fmt.Sprintf("racer-%d", i)
		go func(u string) {
			defer wg.Done()
			<-start
			code, _ := h.reqJSON(http.MethodPost, "/api/v1/auth/setup", map[string]any{
				"username": u,
				"password": cageOwnerPass,
			})
			codes <- code
		}(name)
	}
	close(start)
	wg.Wait()
	close(codes)

	var created, conflict int
	for c := range codes {
		switch c {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			conflict++
		default:
			t.Fatalf("concurrent setup returned unexpected status %d (want 201 or 409)", c)
		}
	}
	if created != 1 || conflict != 1 {
		t.Fatalf("concurrent setup: created=%d conflict=%d, want 1 and 1", created, conflict)
	}
	if got := len(h.srv.store.ListUsers()); got != 1 {
		t.Fatalf("store holds %d users after setup race, want 1", got)
	}

	// Post-setup re-run must fail with 409.
	code, _ := h.reqJSON(http.MethodPost, "/api/v1/auth/setup", map[string]any{
		"username": "late-attacker",
		"password": cageOwnerPass,
	})
	if code != http.StatusConflict {
		t.Fatalf("post-setup re-run: status = %d, want 409", code)
	}
}

// TestCageRedTeamVector03_CSWSH verifies Cross-Origin WebSocket Hijacking on
// /api/v1/threads/{id}/events is rejected with 403 even with a valid session
// cookie, while a same-origin upgrade succeeds.
func TestCageRedTeamVector03_CSWSH(t *testing.T) {
	h := muserServer(t, cageTestSecretKey)
	muserSetup(t, h, "owner", cageOwnerPass)
	ownerTok, _ := login(t, h, "owner", cageOwnerPass, "")

	repo := newCommittedRepo(t)
	code, proj := reqWithCookies(t, h, http.MethodPost, "/api/v1/projects", ownerTok, map[string]any{"path": repo, "name": "cswsh-proj"})
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("seed project: status=%d", code)
	}
	code, th := reqWithCookies(t, h, http.MethodPost, "/api/v1/projects/"+str(proj, "id")+"/threads", ownerTok, map[string]any{"title": "cswsh-thread"})
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("seed thread: status=%d", code)
	}
	tid := str(th, "id")

	wsURL := "ws" + strings.TrimPrefix(h.ts.URL, "http") + "/api/v1/threads/" + tid + "/events"
	cookieHdr := (&http.Cookie{Name: multiUserSessionCookieName, Value: ownerTok}).String()

	// Cross-origin upgrade must fail with 403.
	evilHdr := http.Header{
		"Cookie": []string{cookieHdr},
		"Origin": []string{"https://evil.example"},
	}
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, evilHdr)
	if err == nil {
		conn.Close()
		t.Fatal("CSWSH: cross-origin WS upgrade succeeded, want 403")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("CSWSH: status = %d (err=%v), want 403", status, err)
	}

	// Control: same-origin upgrade with valid cookie succeeds.
	sameHdr := http.Header{
		"Cookie": []string{cookieHdr},
		"Origin": []string{h.ts.URL},
	}
	conn2, resp2, err := websocket.DefaultDialer.Dial(wsURL, sameHdr)
	if err != nil {
		status := 0
		if resp2 != nil {
			status = resp2.StatusCode
		}
		t.Fatalf("same-origin WS upgrade failed: status=%d err=%v", status, err)
	}
	conn2.Close()
}

// TestCageRedTeamVector04_CSRFBypass verifies cookie-authenticated POSTs without
// a matching X-CSRF-Token fail closed with 403 and a single valid JSON object
// across all 5 sensitive mutation endpoints.
func TestCageRedTeamVector04_CSRFBypass(t *testing.T) {
	h := muserServer(t, cageTestSecretKey)
	muserSetup(t, h, "owner", cageOwnerPass)
	ownerTok, _ := login(t, h, "owner", cageOwnerPass, "")

	targets := []struct {
		path string
		body map[string]any
	}{
		{"/api/v1/projects", map[string]any{"path": "/tmp/nonexistent", "name": "csrf-proj"}},
		{"/api/v1/users", map[string]any{"username": "csrf-user", "role": "member", "password": "csrf-password-123"}},
		{"/api/v1/auth/pair/create", map[string]any{}},
		{"/api/v1/auth/logout", map[string]any{}},
		{"/api/v1/auth/totp/enroll", map[string]any{}},
	}

	for _, tc := range targets {
		for _, csrfVal := range []string{"", "forged-csrf-token"} {
			req, err := http.NewRequest(http.MethodPost, h.ts.URL+tc.path, jsonReader(t, tc.body))
			if err != nil {
				t.Fatalf("build request %s: %v", tc.path, err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.AddCookie(&http.Cookie{Name: multiUserSessionCookieName, Value: ownerTok})
			if csrfVal != "" {
				req.Header.Set("X-CSRF-Token", csrfVal)
			}
			resp, err := h.ts.Client().Do(req)
			if err != nil {
				t.Fatalf("POST %s: %v", tc.path, err)
			}
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()

			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("CSRF bypass on POST %s (csrf=%q): status = %d, want 403 (body=%q)", tc.path, csrfVal, resp.StatusCode, string(raw))
				continue
			}
			obj := assertSingleJSONObject(t, "POST "+tc.path, raw)
			if obj["code"] != "forbidden" {
				t.Errorf("POST %s: code = %v, want forbidden", tc.path, obj["code"])
			}
		}
	}

	// Logout CSRF attempts must NOT have killed the owner's session.
	code, _ := reqWithCookies(t, h, http.MethodGet, "/api/v1/auth/me", ownerTok, nil)
	if code != http.StatusOK {
		t.Fatalf("owner session invalidated by blocked CSRF logout: status = %d", code)
	}
}

// TestCageRedTeamVector05_RBACAndDisabledReuse verifies viewer/member denial on
// /users, admin denial on creating/deleting owners, last-active-owner deletion
// protection (including concurrent mutual-delete race), and immediate 401
// revocation when a user is disabled.
func TestCageRedTeamVector05_RBACAndDisabledReuse(t *testing.T) {
	h := muserServer(t, cageTestSecretKey)
	muserSetup(t, h, "owner", cageOwnerPass)
	ownerTok, _ := login(t, h, "owner", cageOwnerPass, "")
	ownerUser, _ := h.srv.store.GetUserByUsername("owner")

	createUser := func(username, role, pass string) (string, string) {
		code, body := reqWithCookies(t, h, http.MethodPost, "/api/v1/users", ownerTok, map[string]any{
			"username": username,
			"role":     role,
			"password": pass,
		})
		if code != http.StatusCreated {
			t.Fatalf("create %s (%s): status=%d body=%v", username, role, code, body)
		}
		tok, _ := login(t, h, username, pass, "")
		return str(body, "id"), tok
	}

	_, viewerTok := createUser("v-user", "viewer", "viewer-password-1")
	memberID, memberTok := createUser("m-user", "member", "member-password-1")
	_, adminTok := createUser("a-user", "admin", "admin-password-1")

	// viewer and member cannot list or create users -> 403.
	for _, tc := range []struct {
		label string
		tok   string
	}{
		{"viewer", viewerTok},
		{"member", memberTok},
	} {
		if code, _ := reqWithCookies(t, h, http.MethodGet, "/api/v1/users", tc.tok, nil); code != http.StatusForbidden {
			t.Errorf("%s GET /api/v1/users: status = %d, want 403", tc.label, code)
		}
		if code, _ := reqWithCookies(t, h, http.MethodPost, "/api/v1/users", tc.tok, map[string]any{
			"username": tc.label + "-escalate",
			"role":     "member",
			"password": "escalate-password-1",
		}); code != http.StatusForbidden {
			t.Errorf("%s POST /api/v1/users: status = %d, want 403", tc.label, code)
		}
	}

	// admin cannot create or delete an owner -> 403.
	if code, _ := reqWithCookies(t, h, http.MethodPost, "/api/v1/users", adminTok, map[string]any{
		"username": "rogue-owner",
		"role":     "owner",
		"password": "rogue-owner-pass-1",
	}); code != http.StatusForbidden {
		t.Errorf("admin create owner: status = %d, want 403", code)
	}
	if code, _ := reqWithCookies(t, h, http.MethodDelete, "/api/v1/users/"+ownerUser.ID, adminTok, nil); code != http.StatusForbidden {
		t.Errorf("admin delete owner: status = %d, want 403", code)
	}

	// Sole active owner self-delete is blocked (403 lockout guard).
	if code, _ := reqWithCookies(t, h, http.MethodDelete, "/api/v1/users/"+ownerUser.ID, ownerTok, nil); code != http.StatusForbidden {
		t.Errorf("sole owner self-delete: status = %d, want 403", code)
	}

	// Concurrent mutual owner-delete race: two active owners race to delete
	// each other; at most one succeeds (200), the loser is blocked (409 last-
	// active-owner or 401 already deleted), and >=1 active owner ALWAYS survives.
	owner2ID, owner2Tok := createUser("owner-two", "owner", "owner2-password-1")
	start := make(chan struct{})
	resCh := make(chan int, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		c, _ := reqWithCookies(t, h, http.MethodDelete, "/api/v1/users/"+owner2ID, ownerTok, nil)
		resCh <- c
	}()
	go func() {
		defer wg.Done()
		<-start
		c, _ := reqWithCookies(t, h, http.MethodDelete, "/api/v1/users/"+ownerUser.ID, owner2Tok, nil)
		resCh <- c
	}()
	close(start)
	wg.Wait()
	close(resCh)

	var okCount int
	for c := range resCh {
		if c == http.StatusOK {
			okCount++
		} else if c != http.StatusConflict && c != http.StatusUnauthorized {
			t.Errorf("mutual owner delete loser: unexpected status %d (want 409 or 401)", c)
		}
	}
	if okCount > 1 {
		t.Fatalf("both owners were deleted simultaneously (okCount=%d) — deployment stranded", okCount)
	}
	liveOwners := 0
	for _, u := range h.srv.store.ListUsers() {
		if u.Role == string(auth.RoleOwner) && !u.Disabled {
			liveOwners++
		}
	}
	if liveOwners < 1 {
		t.Fatalf("liveOwners = %d after mutual owner-delete race, want >= 1", liveOwners)
	}

	// Disabled user's existing valid cookie must immediately fail with 401.
	if _, err := h.srv.store.UpdateUser(memberID, func(u *storepkg.User) { u.Disabled = true }); err != nil {
		t.Fatalf("disable member: %v", err)
	}
	if code, _ := reqWithCookies(t, h, http.MethodGet, "/api/v1/projects", memberTok, nil); code != http.StatusUnauthorized {
		t.Errorf("disabled user cookie on /api/v1/projects: status = %d, want 401", code)
	}
	if code, _ := reqWithCookies(t, h, http.MethodGet, "/api/v1/auth/me", memberTok, nil); code != http.StatusUnauthorized {
		t.Errorf("disabled user cookie on /api/v1/auth/me: status = %d, want 401", code)
	}
}

// TestCageRedTeamVector06_PhonePairing verifies GET /pair returns 200 HTML,
// /pair/create emits a #token= URL + script-free <svg QR, first /pair/redeem
// returns 200 with an HttpOnly; SameSite=Strict session cookie, and replay
// fails with 401.
func TestCageRedTeamVector06_PhonePairing(t *testing.T) {
	h := muserServer(t, cageTestSecretKey)
	muserSetup(t, h, "owner", cageOwnerPass)
	ownerTok, _ := login(t, h, "owner", cageOwnerPass, "")

	// GET /pair must return 200 HTML shell.
	resp, err := h.ts.Client().Get(h.ts.URL + "/pair")
	if err != nil {
		t.Fatalf("GET /pair: %v", err)
	}
	pairHTML, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /pair: status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("GET /pair Content-Type = %q, want text/html", ct)
	}
	if !strings.Contains(strings.ToLower(string(pairHTML)), "<html") && !strings.Contains(strings.ToLower(string(pairHTML)), "<!doctype html") {
		t.Errorf("GET /pair body does not look like HTML: %q", string(pairHTML[:min(len(pairHTML), 200)]))
	}

	// POST /api/v1/auth/pair/create -> #token= URL + <svg without <script.
	code, created := reqWithCookies(t, h, http.MethodPost, "/api/v1/auth/pair/create", ownerTok, nil)
	if code != http.StatusOK {
		t.Fatalf("pair/create: status=%d body=%v", code, created)
	}
	pairURL, _ := created["pairing_url"].(string)
	if !strings.Contains(pairURL, "#token=") {
		t.Fatalf("pair/create: pairing_url missing #token=: %q", pairURL)
	}
	qrSVG, _ := created["qr_svg"].(string)
	if !strings.Contains(qrSVG, "<svg") || !strings.Contains(qrSVG, "</svg>") {
		t.Fatalf("pair/create: qr_svg missing <svg>: %q", qrSVG)
	}
	if strings.Contains(strings.ToLower(qrSVG), "<script") {
		t.Fatalf("pair/create: qr_svg contains <script>: %q", qrSVG)
	}

	fragTok := pairURL[strings.Index(pairURL, "#token=")+len("#token="):]

	// First redeem -> 200 + HttpOnly; SameSite=Strict cookie.
	redeemReq, _ := http.NewRequest(http.MethodPost, h.ts.URL+"/api/v1/auth/pair/redeem", jsonReader(t, map[string]any{"token": fragTok}))
	redeemReq.Header.Set("Content-Type", "application/json")
	redeemResp, err := h.ts.Client().Do(redeemReq)
	if err != nil {
		t.Fatalf("pair/redeem: %v", err)
	}
	redeemResp.Body.Close()
	if redeemResp.StatusCode != http.StatusOK {
		t.Fatalf("first pair/redeem: status = %d, want 200", redeemResp.StatusCode)
	}
	var sessCookie *http.Cookie
	for _, c := range redeemResp.Cookies() {
		if c.Name == multiUserSessionCookieName {
			sessCookie = c
		}
	}
	if sessCookie == nil || sessCookie.Value == "" {
		t.Fatal("first pair/redeem did not issue wb_muser session cookie")
	}
	if !sessCookie.HttpOnly || sessCookie.SameSite != http.SameSiteStrictMode {
		t.Errorf("session cookie flags: HttpOnly=%v SameSite=%v, want HttpOnly=true SameSite=Strict", sessCookie.HttpOnly, sessCookie.SameSite)
	}

	// Replay with same token -> 401.
	code, _ = h.reqJSON(http.MethodPost, "/api/v1/auth/pair/redeem", map[string]any{"token": fragTok})
	if code != http.StatusUnauthorized {
		t.Fatalf("pair/redeem replay: status = %d, want 401", code)
	}
}

// TestCageRedTeamVector07_TOTPStripBlocked verifies a stolen session cookie
// alone cannot disable/rotate an enabled TOTP factor without proof of the
// current password or current TOTP code.
func TestCageRedTeamVector07_TOTPStripBlocked(t *testing.T) {
	h := muserServer(t, cageTestSecretKey)
	muserSetup(t, h, "owner", cageOwnerPass)
	tok, _ := login(t, h, "owner", cageOwnerPass, "")

	code, enroll := reqWithCookies(t, h, http.MethodPost, "/api/v1/auth/totp/enroll", tok, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("initial totp enroll: status=%d body=%v", code, enroll)
	}
	secret, _ := enroll["secret"].(string)
	otp, err := auth.TOTPCode(secret, time.Now())
	if err != nil {
		t.Fatalf("generate totp: %v", err)
	}
	code, _ = reqWithCookies(t, h, http.MethodPost, "/api/v1/auth/totp/verify", tok, map[string]any{"code": otp})
	if code != http.StatusOK {
		t.Fatalf("totp verify: status=%d", code)
	}

	// Strip attempt with bare cookie (no password, no totp_code) -> 403.
	if code, _ := reqWithCookies(t, h, http.MethodPost, "/api/v1/auth/totp/enroll", tok, map[string]any{}); code != http.StatusForbidden {
		t.Fatalf("totp strip without re-auth: status = %d, want 403", code)
	}
	// Strip attempt with wrong password and wrong TOTP -> 403.
	if code, _ := reqWithCookies(t, h, http.MethodPost, "/api/v1/auth/totp/enroll", tok, map[string]any{
		"password":  "wrong-password-123",
		"totp_code": "000000",
	}); code != http.StatusForbidden {
		t.Fatalf("totp strip with wrong creds: status = %d, want 403", code)
	}
	// TOTP must remain enforced on login.
	u, _ := h.srv.store.GetUserByUsername("owner")
	if !u.TotpEnabled {
		t.Fatal("TOTP was disabled by unverified strip attempt")
	}
	if code, _ := h.reqJSON(http.MethodPost, "/api/v1/auth/login", map[string]any{
		"username": "owner",
		"password": cageOwnerPass,
	}); code != http.StatusUnauthorized {
		t.Errorf("login without TOTP after strip attempt: status = %d, want 401", code)
	}
}

// TestCageRedTeamVector08_OIDCCollisionAndNonceTamper drives the full OIDC
// start -> callback flow against a local mock IdP to verify both tampered
// ID-token nonces (403) and local-username collisions (409) fail closed.
func TestCageRedTeamVector08_OIDCCollisionAndNonceTamper(t *testing.T) {
	var (
		mu            sync.Mutex
		providerURL   string
		nextIDNonce   string
		nextEmail     string
		nextSubject   string
		overrideNonce bool
	)
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		base := providerURL
		nonce := nextIDNonce
		email := nextEmail
		sub := nextSubject
		useOverride := overrideNonce
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                                base,
				"authorization_endpoint":                base + "/authorize",
				"token_endpoint":                        base + "/token",
				"userinfo_endpoint":                     base + "/userinfo",
				"response_types_supported":              []string{"code"},
				"subject_types_supported":               []string{"public"},
				"id_token_signing_alg_values_supported": []string{"RS256"},
				"code_challenge_methods_supported":      []string{"S256"},
			})
		case "/token":
			claimNonce := nonce
			if useOverride {
				claimNonce = "tampered-evil-nonce"
			}
			idTok := fakeIDToken(t, map[string]any{
				"iss":   base,
				"aud":   "cage-client",
				"nonce": claimNonce,
				"exp":   time.Now().Add(time.Hour).Unix(),
				"sub":   sub,
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "mock-access-tok",
				"token_type":   "Bearer",
				"id_token":     idTok,
			})
		case "/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sub":            sub,
				"email":          email,
				"email_verified": true,
				"name":           "Alice Example",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(idp.Close)
	mu.Lock()
	providerURL = idp.URL
	mu.Unlock()

	h := muserServer(t, cageTestSecretKey)
	h.srv.cfg.OIDCIssuer = idp.URL
	h.srv.cfg.OIDCClientID = "cage-client"

	// Local password account holding alice@example.test.
	muserSetup(t, h, "alice@example.test", cageOwnerPass)

	startFlow := func() (state string, nonceCookie *http.Cookie) {
		noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := noRedir.Get(h.ts.URL + "/api/v1/auth/oidc/start")
		if err != nil {
			t.Fatalf("oidc/start: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusFound {
			t.Fatalf("oidc/start: status=%d, want 302", resp.StatusCode)
		}
		loc, err := url.Parse(resp.Header.Get("Location"))
		if err != nil {
			t.Fatalf("parse Location: %v", err)
		}
		state = loc.Query().Get("state")
		for _, c := range resp.Cookies() {
			if c.Name == oidcCookiePrefix+state {
				nonceCookie = c
			}
		}
		if state == "" || nonceCookie == nil {
			t.Fatalf("oidc/start missing state or nonce cookie (state=%q cookie=%v)", state, nonceCookie)
		}
		return state, nonceCookie
	}

	// 8a. Tampered ID-token nonce must be rejected with 403 (and no session cookie).
	state1, nonce1 := startFlow()
	mu.Lock()
	nextIDNonce = nonce1.Value
	nextEmail = "bob@example.test"
	nextSubject = "oidc-bob"
	overrideNonce = true
	mu.Unlock()

	cb1, _ := http.NewRequest(http.MethodGet, h.ts.URL+"/api/v1/auth/oidc/callback?state="+url.QueryEscape(state1)+"&code=code-1", nil)
	cb1.AddCookie(nonce1)
	resp1, err := h.ts.Client().Do(cb1)
	if err != nil {
		t.Fatalf("oidc/callback tampered nonce: %v", err)
	}
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusForbidden {
		t.Fatalf("tampered OIDC nonce: status = %d, want 403", resp1.StatusCode)
	}
	for _, c := range resp1.Cookies() {
		if c.Name == multiUserSessionCookieName && c.Value != "" {
			t.Fatal("tampered OIDC nonce issued a session cookie")
		}
	}

	// 8b. Local-username collision with valid nonce must be rejected with 409.
	state2, nonce2 := startFlow()
	mu.Lock()
	nextIDNonce = nonce2.Value
	nextEmail = "alice@example.test"
	nextSubject = "oidc-attacker-alice"
	overrideNonce = false
	mu.Unlock()

	cb2, _ := http.NewRequest(http.MethodGet, h.ts.URL+"/api/v1/auth/oidc/callback?state="+url.QueryEscape(state2)+"&code=code-2", nil)
	cb2.AddCookie(nonce2)
	resp2, err := h.ts.Client().Do(cb2)
	if err != nil {
		t.Fatalf("oidc/callback collision: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusConflict {
		t.Fatalf("OIDC local-username collision: status = %d, want 409", resp2.StatusCode)
	}
	local, _ := h.srv.store.GetUserByUsername("alice@example.test")
	if local.OIDCSubject != "" || local.OIDCIssuer != "" {
		t.Fatalf("OIDC collision hijacked local account: %+v", local)
	}
}

// TestCageRedTeamVector09_InputValidationAndDoSBounds verifies attachment path
// traversal (400), git base_ref flag injection "--upload-pack=id" (400), and
// >4 MiB JSON body rejection (413).
func TestCageRedTeamVector09_InputValidationAndDoSBounds(t *testing.T) {
	h := newTestServerWith(t, nil)
	repo := newCommittedRepo(t)
	proj := h.openProject(repo, nil)
	pid := str(proj, "id")
	th := h.createThread(pid, map[string]any{"title": "cage-bounds"})
	tid := str(th, "id")

	// 9a. Attachment ID traversal -> 400.
	code, _ := h.reqJSON(http.MethodPost, "/api/v1/threads/"+tid+"/messages", map[string]any{
		"text":           "traversal probe",
		"attachment_ids": []string{"../../../etc/passwd"},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("attachment traversal: status = %d, want 400", code)
	}

	// 9b. Git base_ref flag injection -> 400.
	code, _ = h.reqJSON(http.MethodPost, "/api/v1/projects/"+pid+"/threads", map[string]any{
		"title": "flag injection",
		"workspace_strategy": map[string]any{
			"type":     "worktree",
			"base_ref": "--upload-pack=id",
		},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("base_ref --upload-pack=id: status = %d, want 400", code)
	}

	// 9c. >4 MiB JSON body -> 413.
	big := []byte(fmt.Sprintf(`{"name":"%s"}`, strings.Repeat("A", maxJSONBodyBytes+1024)))
	req, _ := http.NewRequest(http.MethodPost, h.ts.URL+"/api/v1/projects", bytes.NewReader(big))
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("oversized JSON body request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf(">4 MiB JSON body: status = %d, want 413", resp.StatusCode)
	}
}

// TestCageRedTeamVector10_DesignArtifactCSP verifies served design HTML
// artifacts always carry a restrictive Content-Security-Policy and
// X-Content-Type-Options: nosniff.
func TestCageRedTeamVector10_DesignArtifactCSP(t *testing.T) {
	h := newTestServerWith(t, nil)
	proj := h.openProject(newCommittedRepo(t), nil)
	th := h.createThread(str(proj, "id"), map[string]any{"title": "design-csp"})
	tid := str(th, "id")

	artID := "art_cage_csp_01"
	artDir := h.srv.artifactsDir(tid)
	if err := os.MkdirAll(artDir, 0o700); err != nil {
		t.Fatalf("mkdir artifacts: %v", err)
	}
	htmlBody := []byte("<!doctype html><html><body><p>design preview</p></body></html>")
	if err := os.WriteFile(filepath.Join(artDir, "cage.html"), htmlBody, 0o600); err != nil {
		t.Fatalf("write artifact html: %v", err)
	}
	if _, err := h.srv.store.CreateVisualArtifact(storepkg.VisualArtifact{
		ID:         artID,
		ThreadID:   tid,
		Title:      "Cage CSP Artifact",
		Height:     480,
		ByteLength: len(htmlBody),
		FilePath:   "cage.html",
		CreatedAt:  time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("seed visual artifact: %v", err)
	}

	resp, err := h.ts.Client().Get(h.ts.URL + "/api/v1/threads/" + tid + "/artifacts/" + artID + "/html")
	if err != nil {
		t.Fatalf("GET artifact html: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET artifact html: status = %d, want 200", resp.StatusCode)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	if csp == "" || !strings.Contains(csp, "default-src") {
		t.Errorf("artifact CSP header = %q, want non-empty restrictive CSP", csp)
	}
	if nosniff := resp.Header.Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Errorf("artifact X-Content-Type-Options = %q, want nosniff", nosniff)
	}
}

// TestCageRedTeamVector11_VoiceSSRFAndTranscript verifies voice dial-time SSRF
// blocking of cloud metadata (169.254.169.254), refusal of cross-host
// redirects, and non-truncation of >1.5 KiB 200 OK STT transcripts.
func TestCageRedTeamVector11_VoiceSSRFAndTranscript(t *testing.T) {
	// 11a. Cloud metadata 169.254.169.254 blocked by dial guard.
	if _, err := voiceDialContext(context.Background(), "tcp", "169.254.169.254:80"); err == nil {
		t.Fatal("voiceDialContext allowed cloud metadata 169.254.169.254:80, want refusal")
	}

	// 11b. Cross-host redirect refused by voiceCheckRedirect.
	orig, _ := http.NewRequest(http.MethodPost, "http://voice.example.test/v1/audio/transcriptions", nil)
	pivot, _ := http.NewRequest(http.MethodGet, "http://169.254.169.254/latest/meta-data/", nil)
	if err := voiceCheckRedirect(pivot, []*http.Request{orig}); err == nil {
		t.Fatal("voiceCheckRedirect allowed cross-host redirect to metadata IP, want refusal")
	}

	// 11c. >1.5 KiB 200 OK transcript is returned intact (NOT truncated).
	transcript := strings.Repeat("cage voice transcript segment ok. ", 60) // ~2.04 KiB
	if len(transcript) <= 1536 {
		t.Fatalf("test setup bug: transcript len=%d, want >1536", len(transcript))
	}
	up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"text": transcript})
	})
	vh := newVoiceHarness(t, up)
	code, _, raw := vh.do(http.MethodPost, "/api/v1/voice/stt", strings.NewReader(strings.Repeat("a", 300)), "audio/wav")
	if code != http.StatusOK {
		t.Fatalf("voice STT: status = %d, want 200 (body=%s)", code, truncBytes(raw, 200))
	}
	var parsed struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("voice STT JSON decode: %v", err)
	}
	if parsed.Text != transcript {
		t.Fatalf("voice STT truncated transcript: got %d bytes, want %d bytes", len(parsed.Text), len(transcript))
	}
}

// TestCageRedTeamVector12_WebhookHMACReplayBypass verifies that replaying an
// expired HMAC-signed JSON body while slapping on a fresh unsigned
// X-Webhook-Timestamp header is rejected with 401.
func TestCageRedTeamVector12_WebhookHMACReplayBypass(t *testing.T) {
	stub := newStubModel(t, 0, scriptedReply{content: "ok"})
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = stub.base()
		cfg.InferenceAPIKey = "test-key"
	})
	pid := str(h.openProject(newCommittedRepo(t), nil), "id")
	tid := str(h.createThread(pid, map[string]any{"title": "cage-webhook"}), "id")

	schedTool := &scheduleTaskTool{server: h.srv, threadID: tid}
	res := schedTool.Execute(map[string]interface{}{
		"title":  "Cage HMAC Webhook",
		"prompt": "Handle {{webhook.body}}",
		"schedule": map[string]any{
			"type":                  "webhook",
			"maxDeliveryAgeMinutes": float64(5),
		},
	})
	if res.Error != "" {
		t.Fatalf("schedule_task: %s", res.Error)
	}
	var out struct {
		ScheduledTaskID string `json:"scheduledTaskId"`
		WebhookPath     string `json:"webhookPath"`
	}
	if err := json.Unmarshal([]byte(res.Output), &out); err != nil {
		t.Fatalf("unmarshal schedule_task: %v", err)
	}

	// Arm HMAC-SHA256 verification on the webhook task using an in-memory secret store.
	h.srv.keychain = newSyncKeychain()
	const signingSecret = "cage-webhook-hmac-signing-value"
	acct := schedKeychainPrefix + out.ScheduledTaskID
	if err := h.srv.keychain.Set(acct, signingSecret); err != nil {
		t.Fatalf("store webhook signing secret: %v", err)
	}
	task, ok := h.srv.store.GetScheduledTask(out.ScheduledTaskID)
	if !ok {
		t.Fatalf("scheduled task %s missing", out.ScheduledTaskID)
	}
	sigHdr, sigPref, sigEnc := "X-Hub-Signature-256", "sha256=", "hex"
	task.WebhookSigHeader = &sigHdr
	task.WebhookSigPrefix = &sigPref
	task.WebhookSigEncoding = &sigEnc
	task.WebhookKeychainAccount = &acct
	if _, err := h.srv.store.UpdateScheduledTask(task); err != nil {
		t.Fatalf("update scheduled task with HMAC config: %v", err)
	}

	sign := func(body []byte) string {
		mac := hmac.New(sha256.New, []byte(signingSecret))
		_, _ = mac.Write(body)
		return sigPref + hex.EncodeToString(mac.Sum(nil))
	}
	send := func(body []byte, hdr http.Header) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, out.WebhookPath, bytes.NewReader(body))
		for k, vs := range hdr {
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
		rec := httptest.NewRecorder()
		h.srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	nowUTC := time.Now().UTC()

	// Attack: expired signed body (valid HMAC!) + fresh unsigned X-Webhook-Timestamp -> 401.
	expiredBody := []byte(`{"event":"deploy","timestamp":"` + nowUTC.Add(-2*time.Hour).Format(time.RFC3339) + `"}`)
	attackHdr := http.Header{
		sigHdr:                []string{sign(expiredBody)},
		"X-Webhook-Timestamp": []string{nowUTC.Add(-20 * time.Second).Format(time.RFC3339)},
	}
	if rec := send(expiredBody, attackHdr); rec.Code != http.StatusUnauthorized {
		t.Fatalf("HMAC replay bypass (expired signed body + fresh header): status = %d, want 401 (%s)", rec.Code, rec.Body.String())
	}

	// Control 1: fresh body with forged HMAC -> 401.
	freshBody := []byte(`{"event":"deploy","timestamp":"` + nowUTC.Add(-20*time.Second).Format(time.RFC3339) + `"}`)
	badSigHdr := http.Header{
		sigHdr:                []string{sigPref + strings.Repeat("0", 64)},
		"X-Webhook-Timestamp": []string{nowUTC.Add(-20 * time.Second).Format(time.RFC3339)},
	}
	if rec := send(freshBody, badSigHdr); rec.Code != http.StatusUnauthorized {
		t.Fatalf("forged HMAC: status = %d, want 401 (%s)", rec.Code, rec.Body.String())
	}

	// Control 2: fresh body with valid HMAC -> 202.
	goodHdr := http.Header{
		sigHdr:                []string{sign(freshBody)},
		"X-Webhook-Timestamp": []string{nowUTC.Add(-20 * time.Second).Format(time.RFC3339)},
	}
	if rec := send(freshBody, goodHdr); rec.Code != http.StatusAccepted {
		t.Fatalf("valid fresh HMAC webhook: status = %d, want 202 (%s)", rec.Code, rec.Body.String())
	}
}
