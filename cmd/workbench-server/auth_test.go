package main

import (
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Task 6.1 — bearer-token auth enforcement tests
// (docs/specs/PHASE6_EXECUTION_SPEC_v1.md).

func newTestServerWithToken(t *testing.T, token string) *testServer {
	t.Helper()
	return newTestServerWith(t, func(c *Config) { c.Token = token })
}

// TestAuthRejectsMissingAndWrongToken: every /api/ request without the
// token — or with a wrong one — is a 401 in the contract's error shape;
// the correct token passes.
func TestAuthRejectsMissingAndWrongToken(t *testing.T) {
	const tok = "sekret"
	h := newTestServerWithToken(t, tok)

	code, body := h.reqJSONAuth(http.MethodGet, "/api/v1/projects", nil, "")
	if code != http.StatusUnauthorized {
		t.Fatalf("missing header: status = %d, want 401", code)
	}
	if str(body, "code") != "unauthorized" {
		t.Errorf("401 code = %q, want unauthorized", str(body, "code"))
	}
	if str(body, "error") == "" {
		t.Error("the 401 must carry an error message")
	}

	code, _ = h.reqJSONAuth(http.MethodGet, "/api/v1/projects", nil, "wrong")
	if code != http.StatusUnauthorized {
		t.Fatalf("wrong token: status = %d, want 401", code)
	}

	code, _ = h.reqJSONAuth(http.MethodGet, "/api/v1/projects", nil, tok)
	if code != http.StatusOK {
		t.Fatalf("correct token: status = %d, want 200", code)
	}
}

// TestAuthBadTokenCreatesNoState is the spec's absence test: a bad-token
// POST /threads is a 401 that touches no state — no row is created.
func TestAuthBadTokenCreatesNoState(t *testing.T) {
	const tok = "sekret"
	h := newTestServerWithToken(t, tok)

	code, proj := h.reqJSONAuth(http.MethodPost, "/api/v1/projects", map[string]any{"path": newCommittedRepo(t)}, tok)
	if code != http.StatusCreated {
		t.Fatalf("open project: status = %d, body = %v", code, proj)
	}
	pid := str(proj, "id")

	code, _ = h.reqJSONAuth(http.MethodPost, "/api/v1/projects/"+pid+"/threads", map[string]any{}, "wrong")
	if code != http.StatusUnauthorized {
		t.Fatalf("bad-token POST /threads: status = %d, want 401", code)
	}
	if got := h.srv.store.ListThreads(pid); len(got) != 0 {
		t.Errorf("a rejected request must create no state; threads = %d, want 0", len(got))
	}
}

// TestHealthAndStaticUnauthenticated: /health (load-balancer probes, no
// state) and the embedded shell (same-origin with the API it calls) stay
// open even with a token configured — documented, not accidental.
func TestHealthAndStaticUnauthenticated(t *testing.T) {
	h := newTestServerWithToken(t, "sekret")

	resp, err := http.Get(h.ts.URL + "/health")
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /health without a token: status = %d, want 200", resp.StatusCode)
	}

	resp, err = http.Get(h.ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET / without a token: status = %d, want 200", resp.StatusCode)
	}
}

// TestAuthWSUpgradeRequiresToken: the WS upgrade path is under /api/ and is
// checked before the upgrade — a missing token is a plain HTTP 401
// handshake failure, never an open socket; the correct token gets the
// snapshot.
func TestAuthWSUpgradeRequiresToken(t *testing.T) {
	const tok = "sekret"
	h := newTestServerWithToken(t, tok)

	code, proj := h.reqJSONAuth(http.MethodPost, "/api/v1/projects", map[string]any{"path": newCommittedRepo(t)}, tok)
	if code != http.StatusCreated {
		t.Fatalf("open project: status = %d, body = %v", code, proj)
	}
	code, th := h.reqJSONAuth(http.MethodPost, "/api/v1/projects/"+str(proj, "id")+"/threads", map[string]any{}, tok)
	if code != http.StatusCreated {
		t.Fatalf("create thread: status = %d, body = %v", code, th)
	}
	wsURL := "ws" + strings.TrimPrefix(h.ts.URL, "http") + "/api/v1/threads/" + str(th, "id") + "/events"

	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err == nil {
		conn.Close()
		t.Fatal("a WS dial without a token must fail the handshake")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("WS handshake without a token: status = %v, want 401", respStatus(resp))
	}

	header := http.Header{}
	header.Set("Authorization", "Bearer "+tok)
	conn, _, err = websocket.DefaultDialer.Dial(wsURL, header)
	if err != nil {
		t.Fatalf("WS dial with the token: %v", err)
	}
	defer conn.Close()
	f := readWSFrame(t, conn, 2*time.Second)
	if f.Kind != "snapshot" {
		t.Fatalf("first frame with the token = %q, want snapshot", f.Kind)
	}
}

func respStatus(resp *http.Response) string {
	if resp == nil {
		return "<nil>"
	}
	return http.StatusText(resp.StatusCode)
}

// TestAuthRejectedEventCarriesNoToken: the loud event records that a bad
// credential was presented — never the value (neither the presented one nor
// the configured one).
func TestAuthRejectedEventCarriesNoToken(t *testing.T) {
	const tok = "SENTINEL-TOKEN-42"
	h := newTestServerWithToken(t, tok)

	code, _ := h.reqJSONAuth(http.MethodGet, "/api/v1/projects", nil, "wrong")
	if code != http.StatusUnauthorized {
		t.Fatalf("bad token: status = %d, want 401", code)
	}

	found := false
	for _, e := range h.srv.store.ListEvents() {
		if e.Kind != "auth.rejected" {
			continue
		}
		found = true
		if strings.Contains(string(e.Payload), tok) {
			t.Fatal("the auth.rejected payload must never carry the token value")
		}
	}
	if !found {
		t.Fatal("a rejected request must append an auth.rejected event")
	}
}

// TestSessionCookieSignsInABrowser: posting the token once sets a cookie
// that is not the token. Later /api/ calls and the WebSocket succeed with
// no Authorization header. A wrong token sets no cookie.
func TestSessionCookieSignsInABrowser(t *testing.T) {
	const tok = "SENTINEL-TOKEN-42"
	h := newTestServerWithToken(t, tok)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}

	res, err := client.Post(h.ts.URL+"/api/v1/session", "application/json", strings.NewReader(`{"token":"wrong"}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong sign-in: status = %d, want 401", res.StatusCode)
	}
	if cookies := jar.Cookies(mustURL(t, h.ts.URL)); len(cookies) != 0 {
		t.Fatalf("a rejected sign-in must set no cookie, got %d", len(cookies))
	}

	res, err = client.Post(h.ts.URL+"/api/v1/session", "application/json", strings.NewReader(`{"token":"`+tok+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("sign-in: status = %d, want 204", res.StatusCode)
	}
	cookies := jar.Cookies(mustURL(t, h.ts.URL))
	if len(cookies) != 1 || cookies[0].Name != sessionCookieName {
		t.Fatalf("sign-in cookies = %v", cookies)
	}
	if strings.Contains(cookies[0].Value, tok) {
		t.Fatal("the session cookie must not contain the token")
	}

	res, err = client.Get(h.ts.URL + "/api/v1/projects")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /projects with the cookie: status = %d, want 200", res.StatusCode)
	}

	for _, e := range h.srv.store.ListEvents() {
		if strings.Contains(string(e.Payload), tok) {
			t.Fatal("an auth event must not carry the token")
		}
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// TestAuthPreSetupFailClosed verifies the critical security invariant: on any
// OIDC, SecretKey, or non-loopback server — even when 0 users exist yet —
// every /api/v1/* endpoint fails closed with 401 (including empty-token bypass
// attempts), allowing only /api/v1/setup/status, /api/v1/auth/*, and /health.
// Loopback dev with none of those configured remains open (D11 unchanged).
func TestAuthPreSetupFailClosed(t *testing.T) {
	// Mock OIDC discovery server so /api/v1/auth/oidc/start returns 302 Found.
	var idpURL string
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/openid-configuration" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 idpURL,
				"authorization_endpoint": idpURL + "/authorize",
				"token_endpoint":         idpURL + "/token",
				"userinfo_endpoint":      idpURL + "/userinfo",
			})
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(idp.Close)
	idpURL = idp.URL

	cases := []struct {
		name      string
		mutate    func(*Config)
		checkOIDC bool
	}{
		{
			name: "OIDC configured pre-setup (0 users)",
			mutate: func(c *Config) {
				c.OIDCIssuer = idpURL
				c.OIDCClientID = "wb-oidc-client"
			},
			checkOIDC: true,
		},
		{
			name: "non-loopback bind pre-setup (0 users)",
			mutate: func(c *Config) {
				c.Addr = "192.0.2.10:7799"
			},
		},
		{
			name: "wildcard bind pre-setup (0 users)",
			mutate: func(c *Config) {
				c.Addr = ":7799"
			},
		},
		{
			name: "SecretKey configured pre-setup (0 users)",
			mutate: func(c *Config) {
				c.SecretKey = "unit-test-secret-key-pre-setup"
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestServerWith(t, tc.mutate)
			h.srv.initMultiUser()
			if h.srv.multiUsersEnabled() {
				t.Fatal("precondition failed: expected 0 users")
			}

			// 1. Protected API endpoint must fail closed with 401.
			code, _ := h.reqJSON(http.MethodGet, "/api/v1/projects", nil)
			if code != http.StatusUnauthorized {
				t.Fatalf("GET /api/v1/projects pre-setup = %d, want 401", code)
			}

			// 1b. Empty Bearer header and empty-key wb_session cookie must NOT bypass auth.
			reqEmptyBearer, _ := http.NewRequest(http.MethodGet, h.ts.URL+"/api/v1/projects", nil)
			reqEmptyBearer.Header.Set("Authorization", "Bearer ")
			resp, err := h.ts.Client().Do(reqEmptyBearer)
			if err != nil {
				t.Fatalf("empty bearer req: %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("empty Bearer header = %d, want 401", resp.StatusCode)
			}

			reqEmptyCookie, _ := http.NewRequest(http.MethodGet, h.ts.URL+"/api/v1/projects", nil)
			reqEmptyCookie.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sessionCookieValue("")})
			resp, err = h.ts.Client().Do(reqEmptyCookie)
			if err != nil {
				t.Fatalf("empty-key cookie req: %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("empty-key wb_session cookie = %d, want 401", resp.StatusCode)
			}

			// 2. /health stays 200.
			resp, err = h.ts.Client().Get(h.ts.URL + "/health")
			if err != nil {
				t.Fatalf("GET /health: %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET /health = %d, want 200", resp.StatusCode)
			}

			// 3. GET /api/v1/setup/status stays 200 with needs_setup=true.
			code, setupStatus := h.reqJSON(http.MethodGet, "/api/v1/setup/status", nil)
			if code != http.StatusOK {
				t.Fatalf("GET /api/v1/setup/status = %d, want 200", code)
			}
			if needs, _ := setupStatus["needs_setup"].(bool); !needs {
				t.Fatalf("setup/status needs_setup = %v, want true (body=%v)", setupStatus["needs_setup"], setupStatus)
			}

			// 4. GET /api/v1/auth/oidc/start is allowed (302 redirect, not 401).
			if tc.checkOIDC {
				noFollow := &http.Client{
					CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
				}
				resp, err := noFollow.Get(h.ts.URL + "/api/v1/auth/oidc/start")
				if err != nil {
					t.Fatalf("GET /api/v1/auth/oidc/start: %v", err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusFound {
					t.Fatalf("GET /api/v1/auth/oidc/start = %d, want 302", resp.StatusCode)
				}
			}

			// 5. POST /api/v1/auth/setup is allowed (201 Created).
			code, body := h.reqJSON(http.MethodPost, "/api/v1/auth/setup", map[string]any{
				"username": "firstowner",
				"password": "a-very-strong-passphrase-123!",
			})
			if code != http.StatusCreated {
				t.Fatalf("POST /api/v1/auth/setup = %d, want 201 (body=%v)", code, body)
			}
		})
	}

	// Verify loopback dev (no token, no users, no OIDC, no SecretKey) remains open.
	t.Run("loopback dev without auth config remains open", func(t *testing.T) {
		h := newTestServerWith(t, nil)
		code, _ := h.reqJSON(http.MethodGet, "/api/v1/projects", nil)
		if code != http.StatusOK {
			t.Fatalf("loopback dev GET /api/v1/projects = %d, want 200", code)
		}
	})
}
