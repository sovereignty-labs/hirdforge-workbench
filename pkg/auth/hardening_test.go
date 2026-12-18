package auth

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// --- P1-1: deterministic cross-instance SecretBox -------------------------------

// TestSecretBoxCrossInstanceRoundTrip proves two separate NewSecretBox calls
// derive the exact same key: a blob sealed in box1 opens in a fresh box2
// (the "process restart" scenario).
func TestSecretBoxCrossInstanceRoundTrip(t *testing.T) {
	master := []byte(strings.Repeat("a", 32)) // synthetic, not a real key
	box1, err := NewSecretBox(master)
	if err != nil {
		t.Fatalf("NewSecretBox(box1): %v", err)
	}
	box2, err := NewSecretBox(master)
	if err != nil {
		t.Fatalf("NewSecretBox(box2): %v", err)
	}
	blob1, err := box1.Seal([]byte("round-trip-payload"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	got, err := box2.Open(blob1)
	if err != nil {
		t.Fatalf("fresh box2 could not open box1's blob: %v", err)
	}
	if string(got) != "round-trip-payload" {
		t.Fatalf("plaintext mismatch: %q", got)
	}
	// And the reverse direction.
	blob2, err := box2.Seal([]byte("reverse"))
	if err != nil {
		t.Fatalf("Seal(reverse): %v", err)
	}
	if _, err := box1.Open(blob2); err != nil {
		t.Fatalf("box1 could not open box2's blob: %v", err)
	}
}

// TestSecretBoxFromEnvName checks the env var rename: the legacy name is
// gone; HIRDFORGE_WORKBENCH_SECRET_KEY and WORKBENCH_SECRET_KEY work.
func TestSecretBoxFromEnvName(t *testing.T) {
	synthetic := strings.Repeat("a", 32) // synthetic, not a real key
	if _, err := NewSecretBoxFromEnv(); err == nil {
		t.Fatal("NewSecretBoxFromEnv accepted an empty env")
	}
	t.Setenv("HIRDFORGE_WORKBENCH_SECRET_KEY", synthetic)
	if _, err := NewSecretBoxFromEnv(); err != nil {
		t.Fatalf("HIRDFORGE_WORKBENCH_SECRET_KEY: %v", err)
	}
	// Legacy name alone must not work anymore.
	t.Setenv("KWS_VAULT_KEY", synthetic)
	t.Setenv("HIRDFORGE_WORKBENCH_SECRET_KEY", "")
	t.Setenv("WORKBENCH_SECRET_KEY", "")
	if _, err := NewSecretBoxFromEnv(); err == nil {
		t.Fatal("NewSecretBoxFromEnv still honours the legacy vault key env var")
	}
}

// --- P2-2: Argon2id cost bounds and trailing garbage ----------------------------

func validPHC(params string) string {
	salt := base64.RawStdEncoding.EncodeToString([]byte("0123456789abcdef"))
	hash := base64.RawStdEncoding.EncodeToString([]byte("fakehashvalue12345"))
	return "$argon2id$v=19$" + params + "$" + salt + "$" + hash
}

func TestParseArgon2PHCBounds(t *testing.T) {
	// Below-minimum memory is rejected (hostile/weakened stored hash).
	for _, params := range []string{
		"m=1024,t=3,p=2",      // 1 MiB memory — too weak
		"m=65536,t=0,p=2",     // zero time cost
		"m=65536,t=3,p=0",     // zero parallelism
		"m=65536,t=3,p=2,x=1", // trailing garbage (extra field)
		"m=65536,t=3,p=2junk", // trailing garbage after p=
		"m=65536,t=3,p=2,",    // trailing comma
		"m=65536,t=3,p=256",   // x/crypto truncates uint8 above 255 (p=256 -> 0)
		"m=65536,t=3,p=4096",  // parallelism far above the uint8 cap
	} {
		if _, _, _, _, _, _, err := parseArgon2PHC(validPHC(params)); err == nil {
			t.Fatalf("accepted weak/garbled params %q", params)
		}
	}
	// At the floor (19 MiB) and above, well-formed params parse.
	if _, _, _, _, _, _, err := parseArgon2PHC(validPHC("m=19456,t=1,p=1")); err != nil {
		t.Fatalf("rejected floor params m=19456,t=1,p=1: %v", err)
	}
	if _, _, _, _, _, _, err := parseArgon2PHC(validPHC("m=65536,t=3,p=2")); err != nil {
		t.Fatalf("rejected valid params: %v", err)
	}
	// p=255 is the largest parallelism representable as uint8: accepted.
	if _, _, _, par, _, _, err := parseArgon2PHC(validPHC("m=65536,t=3,p=255")); err != nil || par != 255 {
		t.Fatalf("p=255 should parse as the uint8 ceiling, got par=%d err=%v", par, err)
	}
}

// --- P1-2: OIDC issuer scheme guard ----------------------------------------------

func TestDiscoverOIDCRejectsNonLoopbackHTTP(t *testing.T) {
	ctx := t.Context()
	for _, bad := range []string{
		"http://issuer.example.com",
		"http://192.0.2.5:9000",
		"ftp://issuer.example.com",
		"issuer.example.com",
	} {
		if _, err := DiscoverOIDC(ctx, bad); err == nil {
			t.Fatalf("DiscoverOIDC accepted %q", bad)
		}
	}
}

func TestDiscoverOIDCAllowsLoopbackHTTP(t *testing.T) {
	var issuer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"issuer":"` + issuer + `","authorization_endpoint":"http://127.0.0.1/auth","token_endpoint":"http://127.0.0.1/token"}`))
	}))
	t.Cleanup(srv.Close)
	issuer = srv.URL
	if _, err := DiscoverOIDC(t.Context(), srv.URL); err != nil {
		t.Fatalf("DiscoverOIDC rejected loopback http issuer %q: %v", srv.URL, err)
	}
}

// TestOIDCRedirectGuard checks the dedicated client refuses cross-origin
// redirects (an identity provider cannot bounce discovery traffic to an
// attacker host) while following same-origin ones.
func TestOIDCRedirectGuard(t *testing.T) {
	var served int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		served++
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(redir.Close)

	// Cross-origin: refused.
	resp, err := newOIDCHTTPClient().Get(redir.URL + "/probe")
	if err == nil {
		resp.Body.Close()
		t.Fatal("cross-origin redirect was followed")
	}
	if !strings.Contains(err.Error(), "cross-origin") {
		t.Fatalf("unexpected error: %v", err)
	}
	if served != 0 {
		t.Fatalf("cross-origin target was contacted (%d)", served)
	}

	// Same-origin: followed.
	same := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/final", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(same.Close)
	resp, err = newOIDCHTTPClient().Get(same.URL + "/start")
	if err != nil {
		t.Fatalf("same-origin redirect failed: %v", err)
	}
	resp.Body.Close()
}
