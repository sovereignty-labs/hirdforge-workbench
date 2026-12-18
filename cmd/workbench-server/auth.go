package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/auth"
)

// multiUserCookieAuthed reports whether the request carries a valid,
// non-expired multi-user session cookie bound to a LIVE user (the wb_muser
// cookie resolved through the store's session table, then re-checked against
// the user row so disabled or deleted accounts fail closed — a revoked user
// never keeps riding an old cookie). A signed-in multi-user user passes the
// legacy token gate too, so one browser session reaches the whole SPA whether
// or not HIRDFORGE_WORKBENCH_TOKEN is also configured. Unknown/expired tokens
// fail closed (the expiry check lives with the session row lookup).
func (s *Server) multiUserCookieAuthed(r *http.Request) bool {
	_, _, ok := s.multiUserPrincipalRaw(r)
	return ok
}

// Task 6.1 — bearer-token auth enforcement (docs/specs/PHASE6_EXECUTION_SPEC_v1.md).
// The D11 bind gate made the token a startup precondition; this is the
// enforcement point that was missing: every /api/ request (including the WS
// upgrade, which is under /api/) must carry the token. Header-only — a token
// in the query string is never accepted (query params land in access logs).
// /health and the embedded static shell stay open: /health carries no state
// (load-balancer probes) and the shell is same-origin with the API it calls
// (the API calls carry the token). Both are documented here, not accidental.

const bearerPrefix = "Bearer "

// sessionCookieName is the browser session. The value is an HMAC of a
// fixed label under the server token, not the token itself. A browser on
// another machine (host-b) posts the token once; after that the cookie is
// sent with every same-origin /api/ call and with the WebSocket upgrade.
const sessionCookieName = "wb_session"

// authMiddleware rejects any /api/ request that does not carry the
// configured bearer token or a valid session cookie (constant-time
// compare). It is a no-op when no token is configured (the loopback
// default — D11 unchanged). POST and DELETE /api/v1/session are the
// sign-in and sign-out and check the token themselves. A rejection is a
// loud auth.rejected event (that a bad credential was presented — never
// the value) plus a 401 in the contract's error shape. A token in the
// query string is never accepted.
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		// Wave A3: a valid, LIVE multi-user session is a full credential for
		// the whole /api/ surface — it passes whether or not a legacy bearer
		// token is configured (multiUsersEnabled alone would otherwise arm
		// the legacy 401 gate and lock the owner out of /api/v1/projects).
		// CSRF is enforced separately at the handler seam (principal gate)
		// and for the pre-auth auth surface here.
		if s.multiUserCookieAuthed(r) {
			if err := s.csrfCheck(r); err != nil {
				writeJSON(w, http.StatusForbidden, apiError{Error: "forbidden: " + err.Error(), Code: "forbidden"})
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		// The gate is armed when ANY auth posture is configured or the server
		// is bound beyond loopback: legacy bearer token, live multi-user
		// accounts, OIDC, SecretKey, or a non-loopback bind address (including
		// wildcard ":port"). An empty Addr only occurs in in-process unit
		// tests (ResolveConfig always sets host:port and validateBindAddrAuth
		// refuses empty Addr in production). Even pre-setup (0 users exist
		// yet), every /api/v1/* endpoint fails closed with 401 except
		// /api/v1/setup/status and /api/v1/auth/*; loopback dev with none of
		// those configured remains open (D11 unchanged).
		nonLoopback := false
		if strings.TrimSpace(s.cfg.Addr) != "" {
			bindHost := s.cfg.Addr
			if host, _, err := net.SplitHostPort(s.cfg.Addr); err == nil {
				bindHost = host
			}
			nonLoopback = !isLoopbackHost(bindHost)
		}
		gateArmed := s.cfg.Token != "" || s.multiUsersEnabled() || s.oidcConfigured() || s.cfg.SecretKey != "" || nonLoopback
		if !gateArmed {
			next.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/api/v1/session" && (r.Method == http.MethodPost || r.Method == http.MethodDelete) {
			// Same-origin screen: browsers always send Origin on cross-site
			// fetches. When present and not same-origin with Host, this is a
			// cross-origin form/fetch POST — refuse it (403). Requests with NO
			// Origin header (CLI/curl/desktop clients) pass through.
			if err := sameOriginCheck(r); err != nil {
				writeJSON(w, http.StatusForbidden, apiError{Error: "forbidden: " + err.Error(), Code: "forbidden"})
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		// Wave A2 (Track A2): the multi-user auth surface authenticates by
		// itself (password, TOTP, OIDC, or session cookie) and the setup
		// status is a pre-auth posture probe — both must answer before a
		// legacy bearer token exists. Everything else under /api/ still
		// enforces the token as before.
		if strings.HasPrefix(r.URL.Path, "/api/v1/auth/") || r.URL.Path == "/api/v1/setup/status" {
			if err := s.csrfCheck(r); err != nil {
				writeJSON(w, http.StatusForbidden, apiError{Error: "forbidden: " + err.Error(), Code: "forbidden"})
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		// /api/v1/users self-gates on the multi-user principal + RBAC
		// (requireUserManager -> CanManageUsers), so a signed-in owner/admin
		// can manage users even while a legacy bearer token is configured.
		if r.URL.Path == "/api/v1/users" {
			next.ServeHTTP(w, r)
			return
		}
		if s.cfg.Token != "" && (bearerTokenMatch(r.Header.Get("Authorization"), s.cfg.Token) || sessionCookieMatch(r, s.cfg.Token)) {
			next.ServeHTTP(w, r)
			return
		}
		s.event("auth.rejected", eventRefs{}, map[string]any{
			"method": r.Method,
			"path":   r.URL.Path,
		})
		writeJSON(w, http.StatusUnauthorized, apiError{
			Error: "unauthorized: missing or invalid bearer token",
			Code:  "unauthorized",
		})
	})
}

// csrfCheck enforces the double-submit CSRF token for state-changing
// requests carrying a wb_muser session cookie: the X-CSRF-Token header must
// echo the session row's CSRFToken exactly (constant-time compare). GET/HEAD
// and token-authorized requests pass. Returns nil on pass, else the 403 error
// for the caller to write (exactly one JSON body, never a double-write).
func (s *Server) csrfCheck(r *http.Request) error {
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
		return nil
	}
	sess, _, ok := s.multiUserPrincipalRaw(r)
	if !ok {
		return nil // no session cookie: nothing CSRF-protected here
	}
	return auth.CheckCSRF(r, sess.CSRFToken)
}

// sameOriginCheck rejects a request whose Origin header is present and does
// not match the request's Host. An absent Origin header is allowed —
// CLI/curl/desktop clients never send one. The Origin host:port must match
// Host (case-insensitive); the Origin scheme is not compared because the
// served scheme behind a TLS proxy is not knowable from r alone.
func sameOriginCheck(r *http.Request) error {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return nil
	}
	originURL, err := url.Parse(origin)
	if err != nil || originURL.Host == "" {
		return errors.New("cross-origin request (malformed Origin)")
	}
	host := strings.TrimSpace(r.Host)
	if host == "" {
		return errors.New("cross-origin request (missing Host)")
	}
	if !strings.EqualFold(originURL.Host, host) {
		return fmt.Errorf("cross-origin request: Origin %s does not match Host %s", originURL.Host, host)
	}
	return nil
}

// handleSession is the browser sign-in. POST {token} sets the cookie when
// the token matches. DELETE clears it. The token is not echoed, logged, or
// stored in the cookie value.
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		http.SetCookie(w, &http.Cookie{
			Name:     sessionCookieName,
			Value:    "",
			Path:     "/",
			MaxAge:   -1,
			HttpOnly: true,
			SameSite: http.SameSiteStrictMode,
		})
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if s.cfg.Token == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := jsonDecodeBody(r, &body); err != nil {
		mapAPIError(w, err)
		return
	}
	if subtle.ConstantTimeCompare([]byte(body.Token), []byte(s.cfg.Token)) != 1 {
		s.event("auth.rejected", eventRefs{}, map[string]any{
			"method": r.Method,
			"path":   r.URL.Path,
		})
		writeJSON(w, http.StatusUnauthorized, apiError{
			Error: "unauthorized: missing or invalid bearer token",
			Code:  "unauthorized",
		})
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    sessionCookieValue(s.cfg.Token),
		Path:     "/",
		MaxAge:   60 * 60 * 24 * 30,
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteStrictMode,
	})
	w.WriteHeader(http.StatusNoContent)
}

func sessionCookieValue(token string) string {
	mac := hmac.New(sha256.New, []byte(token))
	_, _ = mac.Write([]byte("hirdforge-workbench-session-v1"))
	return hex.EncodeToString(mac.Sum(nil))
}

func sessionCookieMatch(r *http.Request, token string) bool {
	if token == "" {
		return false
	}
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(c.Value), []byte(sessionCookieValue(token))) == 1
}

// bearerTokenMatch constant-time-compares the Authorization header against
// the configured token. Missing header, empty configured token, wrong scheme,
// or wrong value all fail the same way (the 401 does not distinguish them).
func bearerTokenMatch(authHeader, want string) bool {
	if want == "" {
		return false
	}
	if !strings.HasPrefix(authHeader, bearerPrefix) {
		return false
	}
	got := strings.TrimPrefix(authHeader, bearerPrefix)
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}
