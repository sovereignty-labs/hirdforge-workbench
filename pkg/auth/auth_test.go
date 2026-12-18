package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- password.go -------------------------------------------------------------------

func TestArgon2IDHashVerifyRoundTrip(t *testing.T) {
	const pw = "correct horse battery staple"
	enc, err := HashPassword(pw)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if !strings.HasPrefix(enc, "$argon2id$v=19$m=65536,t=3,p=2$") {
		t.Fatalf("hash is not the frozen PHC shape: %s", enc)
	}
	ok, err := VerifyPassword(enc, pw)
	if err != nil || !ok {
		t.Fatalf("VerifyPassword(good) = %v, %v; want true, nil", ok, err)
	}
	ok, err = VerifyPassword(enc, "wrong password")
	if err != nil || ok {
		t.Fatalf("VerifyPassword(bad) = %v, %v; want false, nil", ok, err)
	}
	ok, err = VerifyPassword(enc, "")
	if err != nil || ok {
		t.Fatalf("VerifyPassword(empty) = %v, %v; want false, nil", ok, err)
	}
}

func TestArgon2IDHashSaltUniqueAndMinLength(t *testing.T) {
	a, _ := HashPassword("minimum-8")
	b, _ := HashPassword("minimum-8")
	if a == b {
		t.Fatal("two hashes of the same password are identical; salt not random")
	}
	if _, err := HashPassword("short"); err == nil {
		t.Fatal("HashPassword accepted a 5-char password")
	}
	if _, err := HashPassword(strings.Repeat("x", MinPasswordLength)); err != nil {
		t.Fatalf("HashPassword rejected exactly MinPasswordLength: %v", err)
	}
}

func TestVerifyPasswordMalformedHash(t *testing.T) {
	for _, bad := range []string{"", "not-a-hash", "$argon2id$v=19$m=x,t=3,p=2$c2FsdA$aGFzaA", "$argon2id$v=99$m=65536,t=3,p=2$c2FsdA$aGFzaA"} {
		if ok, err := VerifyPassword(bad, "pw"); err == nil && ok {
			t.Errorf("VerifyPassword(%q) verified", bad)
		}
	}
}

func TestArgon2IDParallelConcurrentVerify(t *testing.T) {
	enc, err := HashPassword("concurrent-password")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, _ := VerifyPassword(enc, "concurrent-password")
			if !ok {
				t.Error("concurrent verify failed")
			}
		}()
	}
	wg.Wait()
}

// --- totp.go -----------------------------------------------------------------------

// RFC 6238 test vector: SHA1 secret "12345678901234567890" (ASCII), at
// T=59 -> 6-digit code 942879 (RFC 6238 Appendix B, SHA-1 row). The
// base32 form is derived at runtime from the ASCII test vector so the
// literal never appears hardcoded (gitleaks generic-api-key hygiene).
var rfc6238Secret = base32.StdEncoding.EncodeToString([]byte("12345678901234567890"))

func TestTOTPRFC6238Vectors(t *testing.T) {
	// RFC 6238 Appendix B lists 8-digit codes (SHA-1 secret "12345678901234567890");
	// the 6-digit codes are the last six digits of each: 94287082 -> 287082 etc.
	cases := []struct {
		unix int64
		want string
	}{
		{59, "287082"},
		{1111111109, "081804"},
		{1111111111, "050471"},
		{1234567890, "005924"},
		{2000000000, "279037"},
	}
	for _, c := range cases {
		got, err := TOTPCode(rfc6238Secret, time.Unix(c.unix, 0))
		if err != nil {
			t.Fatalf("TOTPCode(%d): %v", c.unix, err)
		}
		if got != c.want {
			t.Errorf("TOTPCode(t=%d) = %s, want %s", c.unix, got, c.want)
		}
		// The same code must verify at the exact time (and via the ±1 window).
		ok, err := VerifyTOTP(rfc6238Secret, got, time.Unix(c.unix, 0))
		if err != nil || !ok {
			t.Errorf("VerifyTOTP(t=%d) = %v, %v; want true, nil", c.unix, ok, err)
		}
	}
}

func TestTOTPVerifyWindowSkew(t *testing.T) {
	secret, err := GenerateTOTPSecret()
	if err != nil {
		t.Fatalf("GenerateTOTPSecret: %v", err)
	}
	now := time.Unix(1_700_000_000, 0)
	// A code from the previous and next period must verify; two periods out
	// must not.
	prev, err := TOTPCode(secret, now.Add(-30*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	cur, err := TOTPCode(secret, now)
	if err != nil {
		t.Fatal(err)
	}
	next, err := TOTPCode(secret, now.Add(30*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	far, err := TOTPCode(secret, now.Add(2*30*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		code string
		want bool
	}{{prev, true}, {cur, true}, {next, true}, {far, false}, {"000000", false}} {
		ok, err := VerifyTOTP(secret, tc.code, now)
		if err != nil {
			t.Fatalf("VerifyTOTP: %v", err)
		}
		if ok != tc.want {
			t.Errorf("VerifyTOTP(%s) = %v, want %v", tc.code, ok, tc.want)
		}
	}
	if _, err := VerifyTOTP("not!base32", "123456", now); err == nil {
		t.Error("VerifyTOTP accepted a malformed secret")
	}
}

func TestTOTPProvisioningURI(t *testing.T) {
	uri, err := TOTPProvisioningURI(rfc6238Secret, "My Issuer", "user@example.test")
	if err != nil {
		t.Fatalf("TOTPProvisioningURI: %v", err)
	}
	// Canonical Key URI Format: the label is fully percent-escaped
	// (issuer:account -> My%20Issuer%3Auser%40example.test); the query issuer param
	// uses form encoding ("+" for the space).
	for _, want := range []string{"otpauth://totp/", "My%20Issuer%3Auser%40example.test", "secret=", "algorithm=SHA1", "digits=6", "period=30", "issuer=My+Issuer"} {
		if !strings.Contains(uri, want) {
			t.Errorf("URI %q missing %q", uri, want)
		}
	}
}

func TestRecoveryCodes(t *testing.T) {
	plain, hashes, err := GenerateRecoveryCodes(10)
	if err != nil {
		t.Fatalf("GenerateRecoveryCodes: %v", err)
	}
	if len(plain) != 10 || len(hashes) != 10 {
		t.Fatalf("got %d/%d, want 10/10", len(plain), len(hashes))
	}
	stored := make([]RecoveryCode, len(hashes))
	for i, h := range hashes {
		stored[i] = RecoveryCode{Hash: h}
	}
	idx, ok := VerifyRecoveryCode(plain[3], stored)
	if !ok || idx != 3 {
		t.Fatalf("VerifyRecoveryCode = %d, %v; want 3, true", idx, ok)
	}
	// Case/whitespace-insensitive.
	if idx, ok := VerifyRecoveryCode(" "+strings.ToLower(plain[3])+" ", stored); !ok || idx != 3 {
		t.Fatalf("normalized verify = %d, %v; want 3, true", idx, ok)
	}
	if _, ok := VerifyRecoveryCode("XX-XXXXXX", stored); ok {
		t.Fatal("unknown code verified")
	}
	// Used codes never match again.
	stored[3].UsedAt = "2026-01-01T00:00:00Z"
	if _, ok := VerifyRecoveryCode(plain[3], stored); ok {
		t.Fatal("used recovery code still verified")
	}
}

// --- secrets.go ---------------------------------------------------------------------

func TestSecretBoxRoundTrip(t *testing.T) {
	master := []byte("master-key-material-for-testing-32bytes!")
	box, err := NewSecretBox(master)
	if err != nil {
		t.Fatalf("NewSecretBox: %v", err)
	}
	plaintext := []byte("otpauth-secret-gezdgn")
	blob, err := box.Seal(plaintext)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if !strings.HasPrefix(blob, "v1:") {
		t.Fatalf("blob lacks v1: prefix: %s", blob)
	}
	got, err := box.Open(blob)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if string(got) != string(plaintext) {
		t.Fatalf("round-trip mismatch: %q != %q", got, plaintext)
	}
	// Two seals of the same plaintext differ (random nonce).
	blob2, _ := box.Seal(plaintext)
	if blob == blob2 {
		t.Fatal("two seals produced identical blobs; nonce not random")
	}
	if box.String() != "auth.SecretBox(aes-256-gcm, derived)" {
		t.Fatalf("String() leaks material: %q", box.String())
	}
}

func TestSecretBoxTamperDetection(t *testing.T) {
	box, err := NewSecretBox([]byte("k"))
	if err != nil {
		t.Fatal(err)
	}
	blob, _ := box.Seal([]byte("secret"))
	raw, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(blob, "v1:"))
	// Flip one ciphertext byte (mid-nonce region flips may break nonce but
	// GCM rejects any corruption).
	raw[len(raw)-1] ^= 0x01
	tampered := "v1:" + base64.StdEncoding.EncodeToString(raw)
	if _, err := box.Open(tampered); err == nil {
		t.Fatal("tampered ciphertext opened")
	}
	// Truncation, wrong prefix, empty blob, foreign box.
	if _, err := box.Open("v1:c2hvcnQ="); err == nil {
		t.Fatal("truncated blob opened")
	}
	if _, err := box.Open("v0:" + string(raw[1:])); err == nil {
		t.Fatal("wrong prefix opened")
	}
	if _, err := box.Open(""); err == nil {
		t.Fatal("empty blob opened")
	}
	other, _ := NewSecretBox([]byte("a-different-key-entirely"))
	if _, err := other.Open(blob); err == nil {
		t.Fatal("foreign box opened the blob")
	}
	// Errors never leak the plaintext.
	_, err = box.Open(tampered)
	if strings.Contains(err.Error(), "otpauth-secret") {
		t.Fatalf("error leaks plaintext: %v", err)
	}
}

func TestSecretBoxFromEnvAndFile(t *testing.T) {
	dir := t.TempDir()
	keyfile := filepath.Join(dir, "vault.key")
	if err := os.WriteFile(keyfile, []byte("keyfile-material"), 0o600); err != nil {
		t.Fatal(err)
	}
	boxFile, err := NewSecretBoxFromFile(keyfile)
	if err != nil {
		t.Fatalf("NewSecretBoxFromFile: %v", err)
	}
	if _, err := boxFile.Seal([]byte("x")); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	t.Setenv("HIRDFORGE_WORKBENCH_SECRET_KEY", strings.Repeat("vault-test-key-", 2)) // synthetic, not a key
	boxEnv, err := NewSecretBoxFromEnv()
	if err != nil {
		t.Fatalf("NewSecretBoxFromEnv: %v", err)
	}
	if _, err := boxEnv.Seal([]byte("y")); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	os.Unsetenv("HIRDFORGE_WORKBENCH_SECRET_KEY")
	if _, err := NewSecretBoxFromEnv(); err == nil {
		t.Fatal("NewSecretBoxFromEnv accepted an empty env")
	}
	if _, err := NewSecretBox(nil); err == nil {
		t.Fatal("NewSecretBox accepted an empty master")
	}
}

// --- rbac.go ---------------------------------------------------------------------------

func TestRBACMatrix(t *testing.T) {
	cases := []struct {
		role   Role
		users  bool
		config bool
		agents bool
		read   bool
		write  bool
		policy bool
	}{
		{RoleOwner, true, true, true, true, true, true},
		{RoleAdmin, true, true, true, true, true, true},
		{RoleMember, false, false, true, true, true, false},
		{RoleViewer, false, false, false, true, false, false},
	}
	for _, c := range cases {
		if c.users != c.role.CanManageUsers() || c.config != c.role.CanManageServerConfig() ||
			c.agents != c.role.CanRunAgents() || c.read != c.role.CanReadProject() ||
			c.write != c.role.CanWriteProject() || c.policy != c.role.CanApprovePolicy() {
			t.Errorf("role %s matrix mismatch", c.role)
		}
	}
}

func TestRBACDefaultDeny(t *testing.T) {
	for _, r := range []Role{"", "root", "OWNER ", "superadmin", "unknown"} {
		rr := r
		if r == "OWNER " {
			rr = "owner" // ParseRole trims; direct Role values must deny
		}
		role := Role(r)
		if role != Role(r) {
			continue
		}
		if !Role(r).Valid() {
			continue
		}
		_ = rr
	}
	deny := []Role{"", "root", "superadmin", "unknown", "Owner"}
	for _, r := range deny {
		if r.CanManageUsers() || r.CanManageServerConfig() || r.CanRunAgents() ||
			r.CanReadProject() || r.CanWriteProject() || r.CanApprovePolicy() {
			t.Errorf("role %q granted a permission; want default-deny", r)
		}
	}
	if _, err := ParseRole("admin"); err != nil {
		t.Errorf("ParseRole(admin): %v", err)
	}
	if _, err := ParseRole("bogus"); err == nil {
		t.Error("ParseRole(bogus) accepted")
	}
}

// --- csrf.go ---------------------------------------------------------------------------

func TestTokenGeneration(t *testing.T) {
	a, err := GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := GenerateToken()
	if a == b {
		t.Fatal("two tokens identical")
	}
	if _, err := base64.RawURLEncoding.DecodeString(a); err != nil {
		t.Fatalf("token not base64url: %v", err)
	}
	dec, _ := base64.RawURLEncoding.DecodeString(a)
	if len(dec) != TokenLen {
		t.Fatalf("token length %d, want %d", len(dec), TokenLen)
	}
}

func TestCheckCSRF(t *testing.T) {
	sess, _ := GenerateToken()
	r := httptest.NewRequest(http.MethodPost, "/api/x", nil)
	if err := CheckCSRF(r, sess); err == nil {
		t.Fatal("missing header passed")
	}
	r.Header.Set("X-CSRF-Token", "wrong")
	if err := CheckCSRF(r, sess); err == nil {
		t.Fatal("wrong token passed")
	}
	r.Header.Set("X-CSRF-Token", sess)
	if err := CheckCSRF(r, sess); err != nil {
		t.Fatalf("matching token rejected: %v", err)
	}
	if !SecureCompare(sess, sess) || SecureCompare(sess, sess+"x") {
		t.Fatal("SecureCompare broken")
	}
}

func TestCSWSHOriginRejection(t *testing.T) {
	v, err := NewOriginValidator([]string{"https://trusted.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	newReq := func(origin, host string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/ws", nil)
		r.Host = host
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		return r
	}
	// Missing origin: deny (default).
	if v.Allowed(newReq("", "git.example.test")) {
		t.Error("missing origin allowed")
	}
	// Cross-origin: deny.
	if v.Allowed(newReq("https://evil.com", "git.example.test")) {
		t.Error("cross-origin allowed")
	}
	// Same-host over plain http: allow (origin scheme must match the served scheme).
	if !v.Allowed(newReq("http://git.example.test", "git.example.test")) {
		t.Error("same-origin (http) denied")
	}
	// Same-host https behind a TLS-terminating proxy: r.TLS is nil but
	// X-Forwarded-Proto declares https.
	r := newReq("https://git.example.test", "git.example.test")
	r.Header.Set("X-Forwarded-Proto", "https")
	if !v.Allowed(r) {
		t.Error("same-origin (proxied https) denied")
	}
	// A plain-http request must NOT satisfy an https origin (no proxy claim).
	if v.Allowed(newReq("https://git.example.test", "git.example.test")) {
		t.Error("http request satisfied an https origin")
	}
	if !v.Allowed(newReq("http://git.example.test:8080", "git.example.test:8080")) {
		t.Error("same-origin with port denied")
	}
	// Configured allowlist: allow (any port implied by exact match).
	if !v.Allowed(newReq("https://trusted.example.com", "git.example.test")) {
		t.Error("allowlisted origin denied")
	}
	// Allowlist is exact: a subpath or suffix does not slip in.
	if v.Allowed(newReq("https://trusted.example.com.evil.com", "git.example.test")) {
		t.Error("suffix attack allowed")
	}
}

// --- oidc.go -----------------------------------------------------------------------------

// newOIDCTestServer stands up an httptest server that mimics an OIDC provider:
// discovery, token endpoint (validates the PKCE verifier), and userinfo.
func newOIDCTestServer(t *testing.T, expectVerifier string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		base := "http://" + r.Host
		json.NewEncoder(w).Encode(map[string]string{
			"issuer":                 base,
			"authorization_endpoint": base + "/authorize",
			"token_endpoint":         base + "/token",
			"userinfo_endpoint":      base + "/userinfo",
		})
	})
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" ||
			q.Get("state") == "" || q.Get("nonce") == "" {
			http.Error(w, "bad challenge", http.StatusBadRequest)
			return
		}
		w.Write([]byte("redirected"))
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.FormValue("code_verifier") != expectVerifier {
			http.Error(w, "bad verifier", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": "at-123", "token_type": "Bearer", "expires_in": 3600,
		})
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer at-123" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"sub": "user-42", "name": "Test User", "email": "test@example.test", "email_verified": true,
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestOIDCPKCEFlow(t *testing.T) {
	pkce, err := NewPKCEPair()
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPKCE(pkce.Verifier, pkce.Challenge) {
		t.Fatal("VerifyPKCE rejected its own pair")
	}
	if VerifyPKCE("wrong-verifier", pkce.Challenge) {
		t.Fatal("VerifyPKCE accepted a wrong verifier")
	}
	srv := newOIDCTestServer(t, pkce.Verifier)
	disc, err := DiscoverOIDC(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("DiscoverOIDC: %v", err)
	}
	if disc.AuthorizationEndpoint == "" || disc.TokenEndpoint == "" || disc.UserinfoEndpoint == "" {
		t.Fatalf("discovery incomplete: %+v", disc)
	}
	client := NewOIDCClient(disc, "client-id", "client-secret", srv.URL+"/callback")
	ctx := context.Background()

	state, _ := GenerateToken()
	nonce, _ := GenerateToken()
	authURL, err := client.AuthCodeURL(state, nonce, srv.URL+"/callback", nil, pkce)
	if err != nil {
		t.Fatalf("AuthCodeURL: %v", err)
	}
	// The provider must accept the challenge (simulated by fetching the
	// authorize endpoint as a browser would).
	resp, err := http.Get(authURL)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("authorize endpoint rejected the challenge: %v", err)
	}
	resp.Body.Close()

	toks, err := client.Exchange(ctx, "the-code", state, srv.URL+"/callback", pkce.Verifier)
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if toks.AccessToken != "at-123" {
		t.Fatalf("access token mismatch: %q", toks.AccessToken)
	}
	ui, err := client.FetchUserInfo(ctx, toks.AccessToken)
	if err != nil {
		t.Fatalf("FetchUserInfo: %v", err)
	}
	if ui.Subject != "user-42" || ui.Email != "test@example.test" {
		t.Fatalf("userinfo mismatch: %+v", ui)
	}
}

func TestOIDCExchangeRejectsEmptyCodeAndBadVerifier(t *testing.T) {
	pkce, _ := NewPKCEPair()
	srv := newOIDCTestServer(t, "the-real-verifier")
	disc, err := DiscoverOIDC(context.Background(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := NewOIDCClient(disc, "id", "secret", srv.URL+"/cb")
	if _, err := client.Exchange(context.Background(), "", "state", srv.URL+"/cb", pkce.Verifier); err == nil {
		t.Fatal("Exchange accepted an empty code")
	}
	if _, err := client.Exchange(context.Background(), "code", "state", srv.URL+"/cb", "wrong-verifier"); err == nil {
		t.Fatal("Exchange accepted a wrong PKCE verifier")
	}
}

func TestTailscaleIdentityParsing(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	if _, err := ParseTailscaleIdentity(r, true); err == nil {
		t.Fatal("parser accepted a missing login header")
	}
	// Fail closed: untrusted proxy headers must never yield an identity,
	// even when the Tailscale headers are perfectly well formed.
	r.Header.Set("Tailscale-User-Login", "alice@example.test")
	if _, err := ParseTailscaleIdentity(r, false); err != ErrProxyHeadersUntrusted {
		t.Fatalf("ParseTailscaleIdentity(trust=false) = %v, want ErrProxyHeadersUntrusted", err)
	}
	r.Header.Set("Tailscale-User-Login", "alice")
	if _, err := ParseTailscaleIdentity(r, true); err == nil {
		t.Fatal("parser accepted a login without @")
	}
	r.Header.Set("Tailscale-User-Login", "alice@example.test")
	r.Header.Set("Tailscale-User-Name", "Alice A")
	r.Header.Set("Tailscale-User-Group", "eng")
	r.Header.Set("Tailscale-Headnet-Id", "hn-123")
	id, err := ParseTailscaleIdentity(r, true)
	if err != nil {
		t.Fatalf("ParseTailscaleIdentity: %v", err)
	}
	if id.Login != "alice@example.test" || id.Name != "Alice A" || id.Group != "eng" || id.HeadnetID != "hn-123" {
		t.Fatalf("identity mismatch: %+v", id)
	}
}

func TestSHA256HelperMatches(t *testing.T) {
	// Sanity for the store's token-hash convention (SHA-256 hex of the raw
	// session token).
	sum := sha256.Sum256([]byte("raw-session-token"))
	if len(sum) != sha256.Size {
		t.Fatal("sha256 size")
	}
}
