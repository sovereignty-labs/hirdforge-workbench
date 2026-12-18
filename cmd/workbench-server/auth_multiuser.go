package main

import (
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/auth"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/netaccess"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/pairing"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// Wave A2 (Track A2): multi-user auth — first-run owner setup, Argon2id +
// optional TOTP login, OIDC PKCE, RBAC user management, and single-use phone
// pairing. Backward compatibility is absolute: the existing single-token and
// loopback-dev paths (auth.go) are untouched, and every route here is inert
// until the operator creates the first user.

const (
	// multiUserSessionCookieName is the multi-user session cookie, distinct
	// from the single-token wb_session cookie so the two never collide.
	multiUserSessionCookieName = "wb_muser"
	// multiUserCSRFCookieName carries the CSRF token (readable by the SPA so
	// it can echo X-CSRF-Token; the session itself stays HttpOnly).
	multiUserCSRFCookieName = "wb_mcsrf"
	// multiUserSessionTTL bounds a session's life.
	multiUserSessionTTL = 24 * 30 * time.Minute
	// multiUserCookiePath is the cookie Path (whole server).
	multiUserCookiePath = "/"
)

// multiUserState is the optional multi-user subsystem on Server. Nil (the
// default) means single-token / loopback mode: every handler in this file
// fails closed, and nothing here runs.
type multiUserState struct {
	pair   *pairing.Store
	sealer *auth.SecretBox
	// pendingOIDC is the short-lived PKCE/state store for the OIDC flow,
	// keyed by the state parameter the browser carries.
	pendingOIDC sync.Map // state -> oidcPendingFlow
	// authLimiter enforces a sliding-window rate limit on login and TOTP
	// verification attempts (20 attempts / 60s per remote IP + username).
	authLimiter authRateLimiter
}

const (
	authRateLimitWindow      = 60 * time.Second
	authRateLimitMaxAttempts = 20
	authRateLimitMaxKeys     = 4096
)

// authRateLimiter is an in-memory sliding-window limiter for password login
// and TOTP verification attempts. Memory is bounded by authRateLimitMaxKeys
// with expired buckets pruned on overflow.
type authRateLimiter struct {
	mu      sync.Mutex
	buckets map[string][]time.Time
}

func (l *authRateLimiter) allow(key string, now time.Time) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = make(map[string][]time.Time)
	}
	cutoff := now.Add(-authRateLimitWindow)
	if len(l.buckets) >= authRateLimitMaxKeys {
		for k, ts := range l.buckets {
			kept := ts[:0]
			for _, t := range ts {
				if t.After(cutoff) {
					kept = append(kept, t)
				}
			}
			if len(kept) == 0 {
				delete(l.buckets, k)
			} else {
				l.buckets[k] = kept
			}
		}
		if len(l.buckets) >= authRateLimitMaxKeys {
			l.buckets = make(map[string][]time.Time)
		}
	}
	ts := l.buckets[key]
	kept := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= authRateLimitMaxAttempts {
		l.buckets[key] = kept
		wait := int(kept[0].Add(authRateLimitWindow).Sub(now).Seconds()) + 1
		if wait < 1 {
			wait = 1
		}
		return false, wait
	}
	l.buckets[key] = append(kept, now)
	return true, 0
}

func (s *Server) checkAuthRateLimit(w http.ResponseWriter, r *http.Request, scope, username string) bool {
	if s.multiUser == nil {
		return true
	}
	ip := s.clientIP(r)
	if host, _, err := net.SplitHostPort(ip); err == nil && host != "" {
		ip = host
	}
	key := scope + "\x00" + strings.ToLower(strings.TrimSpace(ip)) + "\x00" + strings.ToLower(strings.TrimSpace(username))
	allowed, retryAfter := s.multiUser.authLimiter.allow(key, time.Now())
	if !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		s.event("auth.rate_limited", eventRefs{}, map[string]any{"method": r.Method, "path": r.URL.Path, "scope": scope})
		writeJSON(w, http.StatusTooManyRequests, apiError{
			Error: "too many authentication attempts; try again later",
			Code:  "rate_limited",
		})
		return false
	}
	return true
}

// oidcPendingFlow is one in-flight Authorization Code + PKCE flow.
type oidcPendingFlow struct {
	Verifier string
	Issuer   string
	Created  time.Time
}

const (
	oidcFlowTTL      = 10 * time.Minute
	oidcCookiePrefix = "wb_oidc_"
)

const (
	secretBoxFromKeyringSalt = "hirdforge-workbench-secretbox-from-keyring-salt-v1"
	secretBoxFromKeyringInfo = "hirdforge-workbench-secretbox-from-keyring-v1"
)

// deriveSecretBoxKeyFromKeyring derives a domain-separated 32-byte master key
// for auth.SecretBox from HIRDFORGE_WORKBENCH_KEYRING_KEY so headless servers
// with a single master key get TOTP sealing out of the box without reusing the
// sealed-file keychain's AES key.
func deriveSecretBoxKeyFromKeyring(rawKey string) ([]byte, error) {
	prk, err := hkdf.Extract(sha256.New, []byte(rawKey), []byte(secretBoxFromKeyringSalt))
	if err != nil {
		return nil, err
	}
	return hkdf.Expand(sha256.New, prk, secretBoxFromKeyringInfo, 32)
}

// initMultiUser wires the pairing store and (when a SecretKey or KeyringKey is
// configured) the SecretBox. It is idempotent and never fails the server: when
// neither key is set TOTP enrollment is simply unavailable (the single-token
// mode is unaffected); a set-but-broken key is logged and disables the box.
func (s *Server) initMultiUser() {
	s.pairing = pairing.NewStore()
	var master []byte
	switch {
	case s.cfg.SecretKey != "":
		master = []byte(s.cfg.SecretKey)
	case s.cfg.KeyringKey != "":
		derived, err := deriveSecretBoxKeyFromKeyring(s.cfg.KeyringKey)
		if err != nil {
			s.logf("multiuser.secret_box_disabled: %v", err)
			s.multiUser = &multiUserState{pair: s.pairing}
			return
		}
		master = derived
	}
	if len(master) > 0 {
		box, err := auth.NewSecretBox(master)
		if err != nil {
			s.logf("multiuser.secret_box_disabled: %v", err)
			s.multiUser = &multiUserState{pair: s.pairing}
			return
		}
		s.multiUser = &multiUserState{pair: s.pairing, sealer: box}
	} else {
		s.multiUser = &multiUserState{pair: s.pairing}
	}
}

// multiUsersEnabled reports whether at least one user account exists: the
// flip from single-token/loopback mode into multi-user auth.
func (s *Server) multiUsersEnabled() bool {
	if s.store == nil {
		return false
	}
	return len(s.store.ListUsers()) > 0
}

// oidcConfigured reports whether the OIDC client is usable.
func (s *Server) oidcConfigured() bool {
	return s.cfg.OIDCIssuer != "" && s.cfg.OIDCClientID != ""
}

// registerOSSRoutes wires the Wave A2 multi-user, catalog, and setup routes.
// The setup-status and login/pairing-redeem endpoints must be reachable
// before sign-in; the rest self-gate on the session or RBAC.
func (s *Server) registerOSSRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/setup/status", s.handleSetupStatus)
	mux.HandleFunc("POST /api/v1/auth/setup", s.handleAuthSetup)
	mux.HandleFunc("POST /api/v1/auth/login", s.handleAuthLogin)
	mux.HandleFunc("POST /api/v1/auth/logout", s.handleAuthLogout)
	mux.HandleFunc("GET /api/v1/auth/me", s.handleAuthMe)
	mux.HandleFunc("POST /api/v1/auth/totp/enroll", s.handleTotpEnroll)
	mux.HandleFunc("POST /api/v1/auth/totp/verify", s.handleTotpVerify)
	mux.HandleFunc("GET /api/v1/auth/oidc/start", s.handleOIDCStart)
	mux.HandleFunc("GET /api/v1/auth/oidc/callback", s.handleOIDCCallback)
	mux.HandleFunc("GET /api/v1/users", s.handleListUsers)
	mux.HandleFunc("POST /api/v1/users", s.handleCreateUser)
	mux.HandleFunc("DELETE /api/v1/users/{id}", s.handleDeleteUser)
	mux.HandleFunc("POST /api/v1/auth/pair/create", s.handlePairCreate)
	mux.HandleFunc("POST /api/v1/auth/pair/redeem", s.handlePairRedeem)
	// Provider & MCP catalog (Track A2, catalog_http.go).
	mux.HandleFunc("GET /api/v1/catalog/providers", s.handleCatalogProviders)
	mux.HandleFunc("GET /api/v1/catalog/mcp-presets", s.handleCatalogMCPPresets)
	mux.HandleFunc("POST /api/v1/catalog/mcp-presets/{id}/validate", s.handleCatalogMCPValidate)
}

// --- setup status ------------------------------------------------------------------

// handleSetupStatus reports the first-run posture with zero secrets: what the
// shell needs to decide between the sign-in card, the setup wizard, or the
// regular UI.
func (s *Server) handleSetupStatus(w http.ResponseWriter, r *http.Request) {
	sandboxMode := s.cfg.ExecSandboxMode
	if sandboxMode == "" {
		sandboxMode = "host"
	}
	host, _, err := net.SplitHostPort(s.cfg.Addr)
	if err != nil {
		host = s.cfg.Addr
	}
	enabled := s.multiUsersEnabled()
	needsSetup := !enabled && s.cfg.Token == "" && (!isLoopbackHost(host) || s.cfg.SecretKey != "" || s.oidcConfigured())
	body := map[string]any{
		"needs_setup":        needsSetup,
		"multi_user_enabled": enabled,
		"auth_mode":          s.authMode(),
		"sandbox_mode":       sandboxMode,
		"oidc_configured":    s.oidcConfigured(),
		"totp_available":     s.multiUser != nil && s.multiUser.sealer != nil,
	}
	// Wave A3 / Wave 3.9 glue: the cached Tailscale probe (fast path — the CLI
	// is only invoked at most once per tailscaleProbeTTL, and a missing binary
	// resolves instantly, so /api/v1/setup/status never slows down when
	// Tailscale is absent).
	ts, installed := s.tailscaleStatusForSetup(r.Context())
	if s.cfg.TLSCert != "" && strings.Contains(ts.SetupCommand, "http://127.0.0.1:") {
		ts.SetupCommand = strings.Replace(ts.SetupCommand, "http://127.0.0.1:", "https+insecure://127.0.0.1:", 1)
	}
	// Topology details (MagicDNS name, IPs, HTTPS URL, listen port) are only
	// exposed before auth is active (pre-setup onboarding or solo loopback
	// mode) or to an authenticated caller (multi-user session or single-token)
	// — never to an anonymous visitor once single-token or multi-user auth is
	// in place.
	_, _, muserAuthed := s.multiUserPrincipalRaw(r)
	tokenAuthed := s.cfg.Token != "" && (bearerTokenMatch(r.Header.Get("Authorization"), s.cfg.Token) || sessionCookieMatch(r, s.cfg.Token))
	canRevealTopology := (!enabled && s.cfg.Token == "") || muserAuthed || tokenAuthed
	if installed {
		body["tailscale_ready"] = ts.Ready
		if ts.HTTPSURL != "" && canRevealTopology {
			body["tailscale_https_url"] = ts.HTTPSURL
		}
	}
	if canRevealTopology {
		body["tailscale"] = ts
	}
	writeJSON(w, http.StatusOK, body)
}

// tailscaleProbeTTL bounds how often the tailscale CLI is probed; between
// probes the cached status is served (zero-cost).
const tailscaleProbeTTL = 30 * time.Second

// tailscaleProbeRunner is the injectable seam for the setup-status tailscale
// probe (tests swap in a mock Runner); nil means the real exec path.
var tailscaleProbeRunner netaccess.Runner

// tailscaleProbeLookup is the injectable binary-lookup seam for the
// setup-status tailscale probe (tests inject a stub so the probe works on
// machines without the tailscale CLI installed); nil means exec.LookPath.
var tailscaleProbeLookup func(string) (string, error)

// tailscaleProbeLocalPort returns the local port the tailscale probe asks
// about: the server's configured listen port, falling back to 7777 (Workbench's
// default listen port).
func (s *Server) tailscaleProbeLocalPort() int {
	if _, portStr, err := net.SplitHostPort(s.cfg.Addr); err == nil {
		if n, cerr := strconv.Atoi(portStr); cerr == nil && n > 0 {
			return n
		}
	}
	return 7777
}

// tailscaleStatusForSetup probes Tailscale with a small cache: a probe runs
// at most once per tailscaleProbeTTL, bounded by a 2-second context, and any
// failure degrades to ok=false (the status field is simply omitted).
func (s *Server) tailscaleStatusForSetup(ctx context.Context) (netaccess.TailscaleStatus, bool) {
	s.tsProbeMu.Lock()
	if time.Since(s.tsProbeAt) < tailscaleProbeTTL && !s.tsProbeAt.IsZero() {
		st := s.tsProbeStatus
		s.tsProbeMu.Unlock()
		return st, st.Installed
	}
	s.tsProbeMu.Unlock()

	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var st netaccess.TailscaleStatus
	switch {
	case tailscaleProbeRunner != nil && tailscaleProbeLookup != nil:
		st = netaccess.ProbeTailscaleWithLookup(probeCtx, s.tailscaleProbeLocalPort(), tailscaleProbeRunner, tailscaleProbeLookup)
	case tailscaleProbeRunner != nil:
		st = netaccess.ProbeTailscaleWith(probeCtx, s.tailscaleProbeLocalPort(), tailscaleProbeRunner)
	default:
		st = netaccess.ProbeTailscale(probeCtx, s.tailscaleProbeLocalPort())
	}
	s.tsProbeMu.Lock()
	s.tsProbeAt = time.Now()
	s.tsProbeStatus = st
	s.tsProbeMu.Unlock()
	return st, st.Installed
}

// authMode names the current auth posture: "multi_user" once accounts exist,
// "token" with a bearer token configured, "loopback" otherwise.
func (s *Server) authMode() string {
	if s.multiUsersEnabled() {
		return "multi_user"
	}
	if s.cfg.Token != "" {
		return "token"
	}
	return "loopback"
}

// --- first-run setup -----------------------------------------------------------------

type authSetupRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Email    string `json:"email"`
}

// handleAuthSetup creates the initial owner account. It succeeds only when
// zero users exist (409 once any account does — the owner can never be
// re-minted through this door). Passwords are Argon2id; the password itself
// is never echoed or logged.
func (s *Server) handleAuthSetup(w http.ResponseWriter, r *http.Request) {
	var req authSetupRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	if s.store == nil {
		mapAPIError(w, errInternal("multi-user auth is not available"))
		return
	}
	// The zero-users check and the owner CreateUser are ONE critical section
	// (setupMu): two concurrent setups can never both pass the check, so two
	// owner accounts can never be minted — the loser gets a clean 409.
	s.setupMu.Lock()
	defer s.setupMu.Unlock()
	if len(s.store.ListUsers()) > 0 {
		writeJSON(w, http.StatusConflict, apiError{Error: "an owner account already exists", Code: "conflict"})
		return
	}
	username := strings.TrimSpace(req.Username)
	if username == "" {
		mapAPIError(w, errInvalid("username is required"))
		return
	}
	if len(req.Password) < auth.MinPasswordLength {
		mapAPIError(w, errInvalid("password below minimum length "+strconv.Itoa(auth.MinPasswordLength)))
		return
	}
	hash, err := auth.HashPassword(req.Password)
	if err != nil {
		mapAPIError(w, errInternal("hash password"))
		return
	}
	u, err := s.store.CreateUser(storepkg.User{
		Username:     username,
		Email:        strings.TrimSpace(req.Email),
		DisplayName:  username,
		Role:         string(auth.RoleOwner),
		PasswordHash: hash,
	})
	if err != nil {
		mapAPIError(w, err)
		return
	}
	s.event("auth.setup_owner", eventRefs{}, map[string]any{"user_id": u.ID, "username": u.Username})
	// First-run setup signs the owner right in: issue the session + CSRF
	// cookies for the freshly created owner so the wizard's next call
	// (GET /api/v1/auth/me, project listing, …) is already authenticated.
	if _, err := s.issueMultiUserSessionFor(w, r, u, true); err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"user_id": u.ID, "username": u.Username, "role": u.Role})
}

// --- login / logout / me -------------------------------------------------------------

type authLoginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	TOTPCard string `json:"totp_code"`
}

// handleAuthLogin verifies Argon2id credentials (plus a TOTP code when the
// account has one) and issues a session: a crypto-random token whose
// SHA-256 hash is the only thing persisted (store.CreateAuthSession), set as
// an HttpOnly SameSite=Strict cookie (Secure when the request is TLS). The
// CSRF token rides a separate readable cookie.
func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	var req authLoginRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	if !s.checkAuthRateLimit(w, r, "login", req.Username) {
		return
	}
	reject := func() {
		s.event("auth.rejected", eventRefs{}, map[string]any{"method": r.Method, "path": r.URL.Path})
		writeJSON(w, http.StatusUnauthorized, apiError{Error: "invalid username or password", Code: "unauthorized"})
	}
	if s.store == nil {
		reject()
		return
	}
	u, ok := s.store.GetUserByUsername(strings.TrimSpace(req.Username))
	if !ok || u.Disabled || u.PasswordHash == "" {
		reject()
		return
	}
	pwOK, err := auth.VerifyPassword(u.PasswordHash, req.Password)
	if err != nil || !pwOK {
		reject()
		return
	}
	if u.TotpEnabled {
		if s.multiUser == nil || s.multiUser.sealer == nil {
			reject()
			return
		}
		if strings.TrimSpace(req.TOTPCard) == "" {
			s.event("auth.rejected", eventRefs{}, map[string]any{"method": r.Method, "path": r.URL.Path})
			writeJSON(w, http.StatusUnauthorized, apiError{Error: "authenticator (TOTP) code required", Code: "totp_required"})
			return
		}
		if !s.verifyUserTOTP(u, req.TOTPCard) {
			reject()
			return
		}
	}
	s.issueMultiUserSession(w, r, u)
}

// handleAuthLogout deletes the session row and clears both cookies.
func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	// CSRF is enforced at the authMiddleware seam for every cookie-
	// authenticated state-changing request, and here for the /api/v1/auth/*
	// surface the middleware lets through unauthenticated (logout among them):
	// a cross-site POST must prove itself with the X-CSRF-Token header echoed
	// from the wb_mcsrf cookie, never the cookie alone.
	if sess, _, ok := s.multiUserPrincipalRaw(r); ok {
		if err := auth.CheckCSRF(r, sess.CSRFToken); err != nil {
			writeJSON(w, http.StatusForbidden, apiError{Error: "forbidden: " + err.Error(), Code: "forbidden"})
			return
		}
	}
	if s.store != nil {
		if sess, ok := s.multiUserSession(r); ok {
			_ = s.store.DeleteAuthSession(sess.ID)
		}
	}
	http.SetCookie(w, &http.Cookie{Name: multiUserSessionCookieName, Value: "", Path: multiUserCookiePath, MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	http.SetCookie(w, &http.Cookie{Name: multiUserCSRFCookieName, Value: "", Path: multiUserCookiePath, MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	if s.cfg.Token != "" {
		http.SetCookie(w, &http.Cookie{Name: sessionCookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleAuthMe reports the signed-in multi-user identity (and whether the
// legacy single-token posture is active).
func (s *Server) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	if s.multiUsersEnabled() {
		// Multi-user is the active posture: there is no anonymous fallback.
		// Without a valid session the answer is a clean 401 — never the
		// loopback {"authenticated": true} shape that would tell the SPA it
		// is signed in when it is not.
		if sess, u, ok := s.multiUserPrincipalRaw(r); ok {
			writeJSON(w, http.StatusOK, map[string]any{
				"authenticated":   true,
				"auth_mode":       "multi_user",
				"user_id":         u.ID,
				"username":        u.Username,
				"role":            u.Role,
				"totp_enabled":    u.TotpEnabled,
				"csrf_required":   true,
				"session_expires": sess.ExpiresAt,
			})
			return
		}
		writeJSON(w, http.StatusUnauthorized, apiError{Error: "not signed in", Code: "unauthorized"})
		return
	}
	if s.cfg.Token == "" {
		writeJSON(w, http.StatusOK, map[string]any{"authenticated": true, "auth_mode": "loopback"})
		return
	}
	if s.tokenPresented(r) {
		writeJSON(w, http.StatusOK, map[string]any{"authenticated": true, "auth_mode": "token"})
		return
	}
	writeJSON(w, http.StatusUnauthorized, apiError{Error: "not signed in", Code: "unauthorized"})
}

// --- TOTP -----------------------------------------------------------------------------

// handleTotpEnroll generates a fresh TOTP secret for the signed-in user,
// stores the SecretBox-sealed ciphertext on the user row, and returns the
// provisioning URI + the secret (once — the plaintext never persists).
// When TOTP is ALREADY enabled, the request must also carry proof of the
// current factor — a valid password or a valid current TOTP code — before
// the existing secret is rotated/disabled (a stolen session cookie alone
// must never strip 2FA).
func (s *Server) handleTotpEnroll(w http.ResponseWriter, r *http.Request) {
	// The principal gate owns the single rejection write (401 when signed
	// out, 403 on CSRF mismatch) — the body is decoded only afterwards so a
	// rejection never becomes a second JSON body; the optional re-auth fields
	// default to empty when absent.
	_, u, ok := s.multiUserPrincipal(w, r)
	if !ok {
		return
	}
	var req struct {
		Password string `json:"password"`
		TOTPCard string `json:"totp_code"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if u.TotpEnabled {
		pwOK := false
		if req.Password != "" {
			if cur, exists := s.store.GetUser(u.ID); exists && cur.PasswordHash != "" {
				if verified, err := auth.VerifyPassword(cur.PasswordHash, req.Password); err == nil {
					pwOK = verified
				}
			}
		}
		totpOK := req.TOTPCard != "" && s.verifyUserTOTP(u, req.TOTPCard)
		if !pwOK && !totpOK {
			mapAPIError(w, errForbidden("TOTP is enabled: re-authenticate with your password or a current TOTP code first"))
			return
		}
	}
	if s.multiUser == nil || s.multiUser.sealer == nil {
		mapAPIError(w, errUnavailable("multi-user secrets are not configured (HIRDFORGE_WORKBENCH_SECRET_KEY)"))
		return
	}
	secret, err := auth.GenerateTOTPSecret()
	if err != nil {
		mapAPIError(w, errInternal("generate totp secret"))
		return
	}
	seal, err := s.multiUser.sealer.Seal([]byte(secret))
	if err != nil {
		mapAPIError(w, errInternal("seal totp secret"))
		return
	}
	uri, err := auth.TOTPProvisioningURI(secret, "Workbench", u.Username)
	if err != nil {
		mapAPIError(w, errInternal("totp provisioning uri"))
		return
	}
	updated, err := s.store.UpdateUser(u.ID, func(mu *storepkg.User) {
		mu.TotpSecretEnc = seal
		mu.TotpEnabled = false // enabled only after verify
	})
	if err != nil {
		mapAPIError(w, err)
		return
	}
	s.event("auth.totp_enroll", eventRefs{}, map[string]any{"user_id": updated.ID})
	writeJSON(w, http.StatusOK, map[string]any{
		"provisioning_uri": uri,
		"secret":           secret,
		"enabled":          false,
	})
}

type totpVerifyRequest struct {
	Code string `json:"code"`
}

// handleTotpVerify activates TOTP for the signed-in user after a successful
// code check against the just-enrolled (still disabled) secret.
func (s *Server) handleTotpVerify(w http.ResponseWriter, r *http.Request) {
	_, u, ok := s.multiUserPrincipal(w, r)
	if !ok {
		return
	}
	if s.multiUser == nil || s.multiUser.sealer == nil || u.TotpSecretEnc == "" {
		mapAPIError(w, errUnavailable("no pending TOTP enrollment"))
		return
	}
	var req totpVerifyRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	if !s.checkAuthRateLimit(w, r, "totp", u.Username) {
		return
	}
	secret, err := s.multiUser.sealer.Open(u.TotpSecretEnc)
	if err != nil {
		mapAPIError(w, errInternal("open totp secret"))
		return
	}
	okCode, err := auth.VerifyTOTP(string(secret), req.Code, time.Now())
	if err != nil || !okCode {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid TOTP code", Code: "invalid"})
		return
	}
	updated, err := s.store.UpdateUser(u.ID, func(mu *storepkg.User) { mu.TotpEnabled = true })
	if err != nil {
		mapAPIError(w, err)
		return
	}
	s.event("auth.totp_enabled", eventRefs{}, map[string]any{"user_id": updated.ID})
	writeJSON(w, http.StatusOK, map[string]any{"enabled": true})
}

// verifyUserTOTP checks a login-time TOTP code against the user's sealed
// secret (never logs the secret or the code).
func (s *Server) verifyUserTOTP(u storepkg.User, code string) bool {
	if s.multiUser == nil || s.multiUser.sealer == nil || u.TotpSecretEnc == "" {
		return false
	}
	secret, err := s.multiUser.sealer.Open(u.TotpSecretEnc)
	if err != nil {
		return false
	}
	okCode, err := auth.VerifyTOTP(string(secret), code, time.Now())
	return err == nil && okCode
}

// --- OIDC PKCE -------------------------------------------------------------------------

// handleOIDCStart begins the Authorization Code + PKCE flow: it mints the
// PKCE pair, state, and nonce, stashes them server-side keyed by state, and
// redirects to the provider.
func (s *Server) handleOIDCStart(w http.ResponseWriter, r *http.Request) {
	if !s.oidcConfigured() {
		mapAPIError(w, errUnavailable("OIDC is not configured"))
		return
	}
	if s.multiUser == nil {
		mapAPIError(w, errInternal("multi-user state missing"))
		return
	}
	ctx := r.Context()
	disc, err := auth.DiscoverOIDC(ctx, s.cfg.OIDCIssuer)
	if err != nil {
		mapAPIError(w, errUnavailable("oidc discovery: "+err.Error()))
		return
	}
	client := auth.NewOIDCClient(disc, s.cfg.OIDCClientID, s.cfg.OIDCClientSecret, s.oidcRedirectURL(r))
	pkce, err := auth.NewPKCEPair()
	if err != nil {
		mapAPIError(w, errInternal("pkce"))
		return
	}
	state, err := auth.GenerateToken()
	if err != nil {
		mapAPIError(w, errInternal("state"))
		return
	}
	nonce, err := auth.GenerateToken()
	if err != nil {
		mapAPIError(w, errInternal("nonce"))
		return
	}
	prunePendingOIDC(&s.multiUser.pendingOIDC, time.Now())
	s.multiUser.pendingOIDC.Store(state, oidcPendingFlow{Verifier: pkce.Verifier, Issuer: disc.Issuer, Created: time.Now()})
	secure := s.requestScheme(r) == "https"
	http.SetCookie(w, &http.Cookie{Name: oidcCookiePrefix + state, Value: nonce, Path: multiUserCookiePath, MaxAge: int(oidcFlowTTL.Seconds()), HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode})
	target, err := client.AuthCodeURL(state, nonce, s.oidcRedirectURL(r), nil, pkce)
	if err != nil {
		mapAPIError(w, errInternal("oidc auth url"))
		return
	}
	s.event("auth.oidc_start", eventRefs{}, map[string]any{"issuer": disc.Issuer})
	http.Redirect(w, r, target, http.StatusFound)
}

// handleOIDCCallback completes the flow: it validates state, exchanges the
// code with the verifier, fetches the userinfo, binds (or creates) the local
// user, and issues a session cookie. A real browser returning from the
// provider (Accept: text/html) is redirected to "/" after the cookies are
// set; JSON clients keep the 200 JSON response.
func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	if state == "" {
		s.oidcError("missing_state", errors.New("missing state"))
		mapAPIError(w, errInvalid("missing state"))
		return
	}
	// Unknown state is always a 403 — even with OIDC unconfigured (an unknown
	// state can never start a flow; failing open here would leak the posture).
	if !s.oidcConfigured() || s.multiUser == nil {
		s.oidcError("unconfigured_state", errors.New("oidc not configured for state"))
		mapAPIError(w, errForbidden("unknown or expired state"))
		return
	}
	// Consume the state exactly once (atomic): a replay — even with the nonce
	// cookie present — fails. The state is removed before any other
	// validation so a flow can never be redeemed twice.
	flowAny, ok := s.multiUser.pendingOIDC.LoadAndDelete(state)
	if !ok {
		s.oidcError("unknown_state", errors.New("unknown or expired state"))
		mapAPIError(w, errForbidden("unknown or expired state"))
		return
	}
	flow := flowAny.(oidcPendingFlow)
	// Consume the state exactly once (atomic): a replay — even with the nonce
	// cookie present — fails. LoadAndDelete removes it before any other
	// validation, so a flow can never be redeemed twice.
	if time.Since(flow.Created) > oidcFlowTTL {
		s.oidcError("state_expired", errors.New("state expired"))
		mapAPIError(w, errForbidden("state expired"))
		return
	}
	nonceCookie, err := r.Cookie(oidcCookiePrefix + state)
	if err != nil || nonceCookie.Value == "" {
		s.oidcError("missing_nonce_cookie", errors.New("missing nonce cookie"))
		mapAPIError(w, errForbidden("missing nonce cookie"))
		return
	}
	http.SetCookie(w, &http.Cookie{Name: oidcCookiePrefix + state, Value: "", Path: multiUserCookiePath, MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	ctx := r.Context()
	disc, err := auth.DiscoverOIDC(ctx, flow.Issuer)
	if err != nil {
		s.oidcError("discovery", err)
		mapAPIError(w, errUnavailable("oidc discovery: "+err.Error()))
		return
	}
	client := auth.NewOIDCClient(disc, s.cfg.OIDCClientID, s.cfg.OIDCClientSecret, s.oidcRedirectURL(r))
	tok, err := client.Exchange(ctx, r.URL.Query().Get("code"), state, s.oidcRedirectURL(r), flow.Verifier)
	if err != nil {
		s.oidcError("token_exchange", err)
		mapAPIError(w, errUnavailable("oidc token exchange: "+err.Error()))
		return
	}
	info, err := client.FetchUserInfo(ctx, tok.AccessToken)
	if err != nil {
		s.oidcError("userinfo", err)
		mapAPIError(w, errUnavailable("oidc userinfo: "+err.Error()))
		return
	}
	// Validate the ID token claims when the provider issued one (the signature
	// is the provider's business — verified upstream; here the flow-binding
	// claims must match the flow we started).
	if err := validateOIDCIDToken(tok.IDToken, s.cfg.OIDCIssuer, s.cfg.OIDCClientID, nonceCookie.Value, info.Subject); err != nil {
		s.oidcError("id_token", err)
		mapAPIError(w, err)
		return
	}
	u, err := s.bindOIDCUser(flow.Issuer, info)
	if err != nil {
		s.oidcError("bind_user", err)
		mapAPIError(w, err)
		return
	}
	csrf, err := s.issueMultiUserSessionFor(w, r, u, true)
	if err != nil {
		s.oidcError("session", err)
		mapAPIError(w, err)
		return
	}
	// Browser navigation returning from Keycloak/Google/Authentik: the
	// session + CSRF cookies are already set — send the browser home instead
	// of dumping JSON at it. JSON clients keep the 200 body.
	if strings.Contains(r.Header.Get("Accept"), "text/html") {
		s.event("auth.oidc_login", eventRefs{}, map[string]any{"user_id": u.ID, "username": u.Username})
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user_id": u.ID, "username": u.Username, "role": u.Role, "csrf_token": csrf})
}

// oidcError logs one OIDC callback rejection so operators can diagnose
// Keycloak/Google/Authentik issues from the server journal. The stage names
// the failing step; the error text never carries the authorization code,
// tokens, or the client secret (the client's error strings are status-level
// only).
func (s *Server) oidcError(stage string, err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	s.event("auth.oidc_error", eventRefs{}, map[string]any{"stage": stage, "error": msg})
}

// validateOIDCIDToken parses the ID-token payload (unverified signature — the
// client reached the provider's own token endpoint over TLS) and checks the
// flow-binding claims: iss equals the configured issuer, aud contains this
// client, nonce equals the flow nonce, exp is in the future, and a present
// sub matches the userinfo subject. An empty token is accepted (not every
// provider returns one); a malformed or mismatched token fails closed.
func validateOIDCIDToken(idToken, issuer, clientID, nonce, userinfoSub string) error {
	if idToken == "" {
		return nil
	}
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return errForbidden("oidc id_token malformed")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return errForbidden("oidc id_token payload undecodable")
	}
	var claims struct {
		Iss   string `json:"iss"`
		Aud   any    `json:"aud"`
		Nonce string `json:"nonce"`
		Exp   int64  `json:"exp"`
		Sub   string `json:"sub"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return errForbidden("oidc id_token claims unparseable")
	}
	if issuer != "" && claims.Iss != issuer {
		return errForbidden("oidc id_token issuer mismatch")
	}
	if clientID != "" {
		audOK := false
		switch aud := claims.Aud.(type) {
		case string:
			audOK = aud == clientID
		case []any:
			for _, a := range aud {
				if s, ok := a.(string); ok && s == clientID {
					audOK = true
					break
				}
			}
		}
		if !audOK {
			return errForbidden("oidc id_token audience mismatch")
		}
	}
	if nonce != "" && !auth.SecureCompare(claims.Nonce, nonce) {
		return errForbidden("oidc id_token nonce mismatch")
	}
	if claims.Exp <= time.Now().Unix() {
		return errForbidden("oidc id_token expired")
	}
	if claims.Sub != "" && userinfoSub != "" && claims.Sub != userinfoSub {
		return errForbidden("oidc id_token subject mismatch")
	}
	return nil
}

// oidcPendingMax bounds the pending-flow table so abandoned /oidc/start calls
// (never redeemed, never expired out) cannot grow memory unboundedly.
const oidcPendingMax = 256

// prunePendingOIDC drops expired flows and, when the table is still at or over
// the cap, the oldest entries until it fits. sync.Map has no ordering, so
// pruning is a best-effort sweep: the TTL sweep removes every expired flow,
// and the cap only bounds memory.
func prunePendingOIDC(m *sync.Map, now time.Time) {
	entries := 0
	m.Range(func(k, v any) bool {
		entries++
		if flow, ok := v.(oidcPendingFlow); ok && now.Sub(flow.Created) > oidcFlowTTL {
			m.Delete(k)
			entries--
		}
		return true
	})
	for entries > oidcPendingMax {
		var oldestKey any
		var oldest oidcPendingFlow
		first := true
		m.Range(func(k, v any) bool {
			flow, ok := v.(oidcPendingFlow)
			if !ok {
				return true
			}
			if first || flow.Created.Before(oldest.Created) {
				oldestKey, oldest, first = k, flow, false
			}
			return true
		})
		if oldestKey == nil {
			return
		}
		m.Delete(oldestKey)
		entries--
	}
}

// bindOIDCUser resolves the provider identity to a local account.
//
// Fail-closed rules (Wave A review P1):
//   - existing accounts match ONLY on the (OIDCIssuer, OIDCSubject) pair;
//     an OIDC login NEVER takes over a local password account on an
//     email/username collision — that is a 409, not a silent bind;
//   - the userinfo identity must carry a subject and a verified email before
//     a new account is auto-provisioned (role member);
//   - a disabled bound account fails closed.
func (s *Server) bindOIDCUser(issuer string, info auth.UserInfo) (storepkg.User, error) {
	if info.Subject == "" {
		return storepkg.User{}, errInvalid("provider returned no subject")
	}
	if u, ok := s.store.GetUserByOIDC(issuer, info.Subject); ok {
		if u.Disabled {
			return storepkg.User{}, errForbidden("account disabled")
		}
		return u, nil
	}
	if info.Email == "" || !info.EmailVerified {
		return storepkg.User{}, errForbidden("provider identity lacks a verified email")
	}
	username := info.Email
	if local, ok := s.store.GetUserByUsername(username); ok {
		// A local account already holds this username/email but carries no
		// matching (issuer, subject) binding: refuse rather than take it over.
		if !local.Disabled && local.OIDCSubject != info.Subject {
			return storepkg.User{}, errConflict("account already exists with a different login identity")
		}
	}
	return s.store.CreateUser(storepkg.User{
		Username:    username,
		Email:       info.Email,
		DisplayName: info.Name,
		Role:        string(auth.RoleMember),
		OIDCSubject: info.Subject,
		OIDCIssuer:  issuer,
	})
}

// requestScheme is the scheme the request arrived over: TLS direct, or the
// X-Forwarded-Proto claim when the operator explicitly trusts proxy headers.
func (s *Server) requestScheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	if s.cfg.TrustProxyHeaders && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		return "https"
	}
	return "http"
}

// oidcRedirectURL builds the absolute callback URL for the configured redirect
// (falling back to the request's own origin).
func (s *Server) oidcRedirectURL(r *http.Request) string {
	if s.cfg.OIDCRedirectURL != "" {
		return s.cfg.OIDCRedirectURL
	}
	return s.requestScheme(r) + "://" + r.Host + "/api/v1/auth/oidc/callback"
}

// --- users CRUD (RBAC) ------------------------------------------------------------------

type createUserRequest struct {
	Username    string `json:"username"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"`
	Password    string `json:"password"`
	Disabled    bool   `json:"disabled"`
}

// requireUserManager gates a handler on an authenticated multi-user session
// whose role may manage users (owner/admin only — the CanManageUsers matrix).
func (s *Server) requireUserManager(w http.ResponseWriter, r *http.Request) (storepkg.User, bool) {
	_, u, ok := s.multiUserPrincipal(w, r)
	if !ok {
		return storepkg.User{}, false
	}
	role, err := auth.ParseRole(u.Role)
	if err != nil || !role.CanManageUsers() {
		mapAPIError(w, errForbidden("role does not manage users"))
		return storepkg.User{}, false
	}
	return u, true
}

// handleListUsers lists every account (manager-only; secrets are json:"-" so
// nothing hash-like ever serializes).
func (s *Server) handleListUsers(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireUserManager(w, r); !ok {
		return
	}
	users := s.store.ListUsers()
	writeJSON(w, http.StatusOK, map[string]any{"users": users})
}

// handleCreateUser creates an account under the RBAC manager gate. The role
// is validated (default-deny on unknown), a password is mandatory, and ONLY
// an owner may mint another owner (an admin creating an owner is a 403 —
// otherwise an admin could escalate past the owner's authority).
func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	mgr, ok := s.requireUserManager(w, r)
	if !ok {
		return
	}
	var req createUserRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	role, err := auth.ParseRole(req.Role)
	if err != nil {
		mapAPIError(w, errInvalid("unknown role"))
		return
	}
	if role == auth.RoleOwner && mgr.Role != string(auth.RoleOwner) {
		mapAPIError(w, errForbidden("only an owner may create an owner account"))
		return
	}
	username := strings.TrimSpace(req.Username)
	if username == "" {
		mapAPIError(w, errInvalid("username is required"))
		return
	}
	if len(req.Password) < auth.MinPasswordLength {
		mapAPIError(w, errInvalid("password below minimum length "+strconv.Itoa(auth.MinPasswordLength)))
		return
	}
	hash, err := auth.HashPassword(req.Password)
	if err != nil {
		mapAPIError(w, errInternal("hash password"))
		return
	}
	u, err := s.store.CreateUser(storepkg.User{
		Username:     username,
		Email:        strings.TrimSpace(req.Email),
		DisplayName:  strings.TrimSpace(req.DisplayName),
		Role:         role.String(),
		PasswordHash: hash,
		Disabled:     req.Disabled,
	})
	if err != nil {
		mapAPIError(w, err)
		return
	}
	s.event("user.created", eventRefs{}, map[string]any{"creator": mgr.ID, "user_id": u.ID, "username": u.Username, "role": u.Role})
	writeJSON(w, http.StatusCreated, u)
}

// handleDeleteUser removes an account (manager-only). The acting manager can
// never delete themselves (a lockout guard), a non-owner can never delete an
// owner, and the LAST active (non-disabled) owner can never be deleted —
// that would strand the deployment with zero owners. setupMu serialises the
// owner-count check and the delete so two concurrent deletes cannot both
// pass the "last owner" test.
func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	mgr, ok := s.requireUserManager(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if id == mgr.ID {
		mapAPIError(w, errForbidden("cannot delete your own account"))
		return
	}
	target, exists := s.store.GetUser(id)
	if !exists {
		mapAPIError(w, errNotFound("user not found"))
		return
	}
	if target.Role == string(auth.RoleOwner) && mgr.Role != string(auth.RoleOwner) {
		mapAPIError(w, errForbidden("only an owner may delete an owner account"))
		return
	}
	if target.Role == string(auth.RoleOwner) && !target.Disabled {
		s.setupMu.Lock()
		defer s.setupMu.Unlock()
		liveOwners := 0
		for _, u := range s.store.ListUsers() {
			if u.Role == string(auth.RoleOwner) && !u.Disabled {
				liveOwners++
			}
		}
		if liveOwners <= 1 {
			mapAPIError(w, errConflict("cannot delete the last active owner"))
			return
		}
	}
	if err := s.store.DeleteUser(id); err != nil {
		mapAPIError(w, err)
		return
	}
	s.event("user.deleted", eventRefs{}, map[string]any{"actor": mgr.ID, "user_id": id, "username": target.Username})
	writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
}

// --- phone pairing ------------------------------------------------------------------------

// handlePairCreate mints a single-use 5-minute pairing URL for the signed-in
// user (token in the URL fragment: never logged, never in Referer).
func (s *Server) handlePairCreate(w http.ResponseWriter, r *http.Request) {
	_, u, ok := s.multiUserPrincipal(w, r)
	if !ok {
		// No multi-user session (or CSRF mismatch) — the principal gate
		// already wrote the single 401/403 body. Fail closed, no double-write.
		return
	}
	if s.pairing == nil {
		mapAPIError(w, errUnavailable("pairing store not initialized"))
		return
	}
	base := s.pairBaseURL(r)
	ch, err := s.pairing.Create(u.ID, base, pairing.DefaultTTL)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	s.event("pair.created", eventRefs{}, map[string]any{"user_id": u.ID, "expires_at": ch.ExpiresAt.Format(time.RFC3339)})
	resp := map[string]any{
		"pairing_id":  u.ID,
		"token":       ch.Code,
		"link":        ch.PairingURL,
		"pairing_url": ch.PairingURL,
		"expires_at":  ch.ExpiresAt.Format(time.RFC3339),
	}
	// Wave A3 glue: a best-effort QR for the pairing link (pure-Go SVG,
	// zero deps). On any error the field is simply omitted — the link is the
	// contract, the QR is a convenience.
	if svg, qerr := netaccess.EncodeSVG(ch.PairingURL); qerr == nil {
		resp["qr_svg"] = svg
	}
	writeJSON(w, http.StatusOK, resp)
}

type pairRedeemRequest struct {
	Token string `json:"token"`
}

// handlePairRedeem exchanges a single-use pairing token (JSON body) for a
// real session cookie. The token is consumed atomically: a replay fails.
func (s *Server) handlePairRedeem(w http.ResponseWriter, r *http.Request) {
	var req pairRedeemRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	if s.pairing == nil || s.store == nil {
		mapAPIError(w, errUnavailable("pairing store not initialized"))
		return
	}
	userID, ok := s.pairing.Redeem(strings.TrimSpace(req.Token))
	if !ok {
		writeJSON(w, http.StatusUnauthorized, apiError{Error: "invalid, expired, or already-redeemed pairing token", Code: "unauthorized"})
		return
	}
	u, exists := s.store.GetUser(userID)
	if !exists || u.Disabled {
		writeJSON(w, http.StatusUnauthorized, apiError{Error: "pairing account unavailable", Code: "unauthorized"})
		return
	}
	s.issueMultiUserSession(w, r, u)
}

// pairBaseURL is the base the pairing URL is built against: the configured
// public URL when set, else the request's own origin.
func (s *Server) pairBaseURL(r *http.Request) string {
	if s.cfg.PublicURL != "" {
		return s.cfg.PublicURL
	}
	// requestScheme honors the X-Forwarded-Proto claim when the operator
	// explicitly trusts proxy headers (TLS or proxy: both resolve to https).
	return s.requestScheme(r) + "://" + r.Host
}

// --- session plumbing ----------------------------------------------------------------------

// hashSessionToken is the SHA-256 (hex) of the raw session token: the only
// form the store ever persists.
func hashSessionToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// issueMultiUserSessionFor creates the session row and (optionally) sets the
// wb_muser + wb_mcsrf cookies for an already-authenticated user, returning
// the CSRF token. When withCookies is false (the first-run setup call, whose
// request is already authenticated by the act of creating the owner) no
// cookies are set — the SPA stores the CSRF token and the session cookie is
// issued by the immediate re-login the wizard performs.
func (s *Server) issueMultiUserSessionFor(w http.ResponseWriter, r *http.Request, u storepkg.User, withCookies bool) (string, error) {
	token, err := auth.GenerateToken()
	if err != nil {
		return "", errInternal("generate session token")
	}
	csrf, err := auth.GenerateToken()
	if err != nil {
		return "", errInternal("generate csrf token")
	}
	if _, err := s.store.CreateAuthSession(storepkg.AuthSession{
		UserID:    u.ID,
		TokenHash: hashSessionToken(token),
		CSRFToken: csrf,
		ExpiresAt: time.Now().UTC().Add(multiUserSessionTTL).Format(time.RFC3339),
		UserAgent: r.UserAgent(),
		IPAddress: s.clientIP(r),
	}); err != nil {
		return "", err
	}
	if withCookies {
		s.setMultiUserCookies(w, r, token, csrf, multiUserSessionTTL)
	}
	return csrf, nil
}

// issueMultiUserSession creates the auth_sessions row and sets the session +
// CSRF cookies for an already-authenticated user (login, OIDC callback,
// pairing redeem — one path, one cookie shape).
func (s *Server) issueMultiUserSession(w http.ResponseWriter, r *http.Request, u storepkg.User) {
	csrf, err := s.issueMultiUserSessionFor(w, r, u, true)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user_id": u.ID, "username": u.Username, "role": u.Role, "csrf_token": csrf})
}

// setMultiUserCookies issues the session cookie (HttpOnly, SameSite=Strict,
// Secure on TLS or a trusted https proxy) and the readable CSRF cookie.
func (s *Server) setMultiUserCookies(w http.ResponseWriter, r *http.Request, token, csrf string, ttl time.Duration) {
	secure := s.requestScheme(r) == "https"
	http.SetCookie(w, &http.Cookie{
		Name:     multiUserSessionCookieName,
		Value:    token,
		Path:     multiUserCookiePath,
		MaxAge:   int(ttl.Seconds()),
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
	})
	http.SetCookie(w, &http.Cookie{
		Name:     multiUserCSRFCookieName,
		Value:    csrf,
		Path:     multiUserCookiePath,
		MaxAge:   int(ttl.Seconds()),
		HttpOnly: false, // the SPA must read it to echo X-CSRF-Token
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
	})
}

// multiUserSession resolves the request's multi-user session cookie to its
// session row (expiry enforced here; unknown/expired tokens fail closed).
func (s *Server) multiUserSession(r *http.Request) (storepkg.AuthSession, bool) {
	if s.store == nil {
		return storepkg.AuthSession{}, false
	}
	c, err := r.Cookie(multiUserSessionCookieName)
	if err != nil || c.Value == "" {
		return storepkg.AuthSession{}, false
	}
	sess, ok := s.store.GetAuthSessionByToken(hashSessionToken(c.Value))
	if !ok {
		return storepkg.AuthSession{}, false
	}
	if exp, err := time.Parse(time.RFC3339, sess.ExpiresAt); err == nil && !time.Now().UTC().After(exp) {
		return sess, true
	}
	return storepkg.AuthSession{}, false
}

// multiUserPrincipal resolves the signed-in multi-user principal (session +
// live, non-disabled user). CSRF is enforced on state-changing requests that
// carry the session cookie: a cross-site POST cannot rely on cookies alone.
// multiUserPrincipal resolves the request's multi-user principal: the session
// row plus the user. State-changing methods additionally require a matching
// X-CSRF-Token header (the SPA echoes the CSRF token from the wb_mcsrf
// cookie); a mismatch is written as a clean 403 in the contract error shape.
func (s *Server) multiUserPrincipal(w http.ResponseWriter, r *http.Request) (storepkg.AuthSession, storepkg.User, bool) {
	sess, u, ok := s.multiUserPrincipalRaw(r)
	if !ok {
		// No live session: the gate owns the ONLY rejection write — a 401 in
		// the contract error shape (callers simply return on ok=false).
		writeJSON(w, http.StatusUnauthorized, apiError{Error: "unauthorized: sign in required", Code: "unauthorized"})
		return storepkg.AuthSession{}, storepkg.User{}, false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
		if err := auth.CheckCSRF(r, sess.CSRFToken); err != nil {
			writeJSON(w, http.StatusForbidden, apiError{Error: "forbidden: " + err.Error(), Code: "forbidden"})
			return storepkg.AuthSession{}, storepkg.User{}, false
		}
	}
	return sess, u, true
}

// multiUserPrincipalChecked resolves the signed-in multi-user principal AND
// enforces CSRF on state-changing requests (POST/PUT/PATCH/DELETE) — the one
// error write for the whole gate: callers that receive ok=false simply
// return, so a rejection is ALWAYS exactly one JSON body (never a
// {...}{...} double-write). ok=false covers three cases: no/live session,
// a disabled/deleted user, or a CSRF mismatch (which also writes 403 here).
func (s *Server) multiUserPrincipalChecked(w http.ResponseWriter, r *http.Request) (storepkg.AuthSession, storepkg.User, bool) {
	return s.multiUserPrincipal(w, r)
}

// multiUserPrincipalRaw resolves the session + user WITHOUT the CSRF check
// (the shared principal gate; error-free by contract).
func (s *Server) multiUserPrincipalRaw(r *http.Request) (storepkg.AuthSession, storepkg.User, bool) {
	sess, ok := s.multiUserSession(r)
	if !ok {
		return storepkg.AuthSession{}, storepkg.User{}, false
	}
	u, exists := s.store.GetUser(sess.UserID)
	if !exists || u.Disabled {
		return storepkg.AuthSession{}, storepkg.User{}, false
	}
	_ = s.store.TouchAuthSession(sess.ID)
	return sess, u, true
}

// tokenPresented reports whether the legacy single-token credentials were
// presented (bearer header or the wb_session cookie) — used only by
// GET /api/v1/auth/me to name the active posture.
func (s *Server) tokenPresented(r *http.Request) bool {
	if s.cfg.Token == "" {
		return false
	}
	return bearerTokenMatch(r.Header.Get("Authorization"), s.cfg.Token) || sessionCookieMatch(r, s.cfg.Token)
}

// clientIP is the request's client address for the session row. Proxy
// headers (X-Forwarded-For) are honored only when the operator explicitly
// trusts proxy headers; otherwise the transport peer is authoritative.
func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.TrustProxyHeaders && r.Header.Get("X-Forwarded-For") != "" {
		// first hop is the client; the rest is the proxy chain
		if xff := strings.Split(r.Header.Get("X-Forwarded-For"), ",")[0]; strings.TrimSpace(xff) != "" {
			return strings.TrimSpace(xff)
		}
	}
	return r.RemoteAddr
}
