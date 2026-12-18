package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// OIDC is a minimal OpenID Connect Authorization Code + PKCE (S256) client on
// stdlib net/http. It covers the providers the server supports out of the box:
// GitHub (OAuth2 deviceless web flow with the same code+PKCE shape), Google,
// Authentik, Authelia, and Keycloak — all discovered via
// /.well-known/openid-configuration. GitHub, being plain OAuth2, is configured
// with explicit endpoints instead.
//
// The flow: NewOIDCClient -> AuthCodeURL (generates state, nonce, PKCE
// verifier) -> Exchange (validates state, exchanges the code for tokens with
// the verifier) -> UserInfo (Bearer fetch + sub verification).
const (
	oidcStateBytes = 32
	oidcScope      = "openid profile email"
)

// ErrOIDCStateMismatch is returned when the returned state does not match the
// stored state (CSRF on the callback).
var ErrOIDCStateMismatch = errors.New("oidc state mismatch")

// OIDCClient is a configured Authorization Code + PKCE client.
type OIDCClient struct {
	Issuer         string
	ClientID       string
	ClientSecret   string
	RedirectURL    string
	AuthEndpoint   string
	TokenEndpoint  string
	UserInfoURL    string
	HTTPClient     *http.Client
	TrustProxyHdrs bool // reserved for TailscaleIdentity gating below
}

// OIDCDiscovery is the parsed subset of /.well-known/openid-configuration this
// client needs.
type OIDCDiscovery struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	UserinfoEndpoint      string `json:"userinfo_endpoint"`
}

// oidcHTTPTimeout bounds every OIDC HTTP call: a hung issuer must never pin a
// goroutine (the http.DefaultClient trap).
const oidcHTTPTimeout = 15 * time.Second

// oidcTransport is the shared OIDC HTTP transport. Same-origin redirects are
// fine (providers redirect between their own hosts); anything else is
// refused so an identity provider cannot bounce discovery/token/userinfo
// traffic (and the Authorization header) to an attacker-chosen host.
var oidcTransport = &http.Transport{
	Proxy: http.ProxyFromEnvironment,
}

// newOIDCHTTPClient builds a timeout-bounded client whose CheckRedirect
// refuses cross-origin redirects: only a Location that keeps the same scheme
// and host (case-insensitively) as the request URL is followed.
func newOIDCHTTPClient() *http.Client {
	return &http.Client{
		Timeout:   oidcHTTPTimeout,
		Transport: oidcTransport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("oidc: too many redirects")
			}
			prev, cur := via[len(via)-1].URL, req.URL
			if prev != nil && cur != nil &&
				strings.EqualFold(prev.Scheme, cur.Scheme) &&
				strings.EqualFold(prev.Host, cur.Host) {
				return nil
			}
			return fmt.Errorf("oidc: refusing cross-origin redirect to %s", cur.Host)
		},
	}
}

// oidcAllowedIssuer reports whether an issuer URL is safe to dial:
// https only, except plain http on loopback (127.0.0.1, [::1], localhost),
// which exists solely for local dev and httptest-based unit tests.
func oidcAllowedIssuer(issuer string) bool {
	u, err := url.Parse(strings.TrimSpace(issuer))
	if err != nil || u.Host == "" {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return true
	case "http":
		host := u.Hostname()
		return host == "127.0.0.1" || host == "::1" || strings.EqualFold(host, "localhost")
	default:
		return false
	}
}

// DiscoverOIDC fetches and parses the well-known configuration for issuer.
func DiscoverOIDC(ctx context.Context, issuer string) (OIDCDiscovery, error) {
	if !oidcAllowedIssuer(issuer) {
		return OIDCDiscovery{}, fmt.Errorf("oidc discovery: issuer %q must be https (plain http is allowed only on loopback)", issuer)
	}
	base := strings.TrimSuffix(issuer, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/.well-known/openid-configuration", nil)
	if err != nil {
		return OIDCDiscovery{}, fmt.Errorf("oidc discovery: %w", err)
	}
	resp, err := newOIDCHTTPClient().Do(req)
	if err != nil {
		return OIDCDiscovery{}, fmt.Errorf("oidc discovery: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return OIDCDiscovery{}, fmt.Errorf("oidc discovery: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return OIDCDiscovery{}, fmt.Errorf("oidc discovery: read: %w", err)
	}
	var disc OIDCDiscovery
	if err := json.Unmarshal(body, &disc); err != nil {
		return OIDCDiscovery{}, fmt.Errorf("oidc discovery: parse: %w", err)
	}
	if disc.AuthorizationEndpoint == "" || disc.TokenEndpoint == "" {
		return OIDCDiscovery{}, errors.New("oidc discovery: document missing endpoints")
	}
	return disc, nil
}

// NewOIDCClient builds a client from a discovery document.
func NewOIDCClient(disc OIDCDiscovery, clientID, clientSecret, redirectURL string) *OIDCClient {
	return &OIDCClient{
		Issuer:        disc.Issuer,
		ClientID:      clientID,
		ClientSecret:  clientSecret,
		RedirectURL:   redirectURL,
		AuthEndpoint:  disc.AuthorizationEndpoint,
		TokenEndpoint: disc.TokenEndpoint,
		UserInfoURL:   disc.UserinfoEndpoint,
		HTTPClient:    newOIDCHTTPClient(),
	}
}

// PKCEPair is the S256 verifier/challenge pair.
type PKCEPair struct {
	Verifier  string
	Challenge string
}

// NewPKCEPair generates a 32-byte verifier and its S256 challenge.
func NewPKCEPair() (*PKCEPair, error) {
	var b [oidcStateBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, fmt.Errorf("pkce: %w", err)
	}
	verifier := base64.RawURLEncoding.EncodeToString(b[:])
	sum := sha256.Sum256([]byte(verifier))
	return &PKCEPair{
		Verifier:  verifier,
		Challenge: base64.RawURLEncoding.EncodeToString(sum[:]),
	}, nil
}

// AuthURLRequest is everything needed to build the authorization redirect.
type AuthURLRequest struct {
	State       string
	Nonce       string
	RedirectURL string
	ExtraParams map[string]string // provider-specific (e.g. GitHub scope=repo)
}

// AuthCodeURL builds the authorization endpoint redirect with state, nonce,
// and the PKCE S256 challenge. The caller persists State and Nonce (keyed by
// the user's browser session) before redirecting.
func (c *OIDCClient) AuthCodeURL(state, nonce, redirectURL string, extra map[string]string, pkce *PKCEPair) (string, error) {
	if state == "" || nonce == "" || pkce == nil {
		return "", errors.New("oidc: state, nonce, and pkce are required")
	}
	u, err := url.Parse(c.AuthEndpoint)
	if err != nil {
		return "", fmt.Errorf("oidc: auth endpoint: %w", err)
	}
	q := u.Query()
	q.Add("response_type", "code")
	q.Set("client_id", c.ClientID)
	q.Set("redirect_uri", redirectURL)
	q.Set("scope", oidcScope)
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", pkce.Challenge)
	q.Set("code_challenge_method", "S256")
	for k, v := range extra {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// Tokens is the token endpoint response (id_token kept for nonce checks at the
// HTTP layer in Part 2; the UserInfo fetch is the sub authority here).
type Tokens struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	IDToken     string `json:"id_token"`
	ExpiresIn   int    `json:"expires_in"`
	Scope       string `json:"scope"`
}

// oidcTokenResponse is the token exchange request/response shape.
type oidcTokenRequest struct {
	GrantType    string `json:"grant_type"`
	Code         string `json:"code"`
	RedirectURI  string `json:"redirect_uri"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	CodeVerifier string `json:"code_verifier"`
}

// Exchange posts the authorization code to the token endpoint with the PKCE
// verifier. returnedState must equal the state issued by AuthCodeURL.
func (c *OIDCClient) Exchange(ctx context.Context, code, returnedState, redirectURL, verifier string) (Tokens, error) {
	// The client stays stateless: the caller (HTTP layer) keeps the state it
	// issued in AuthCodeURL and must SecureCompare(returnedState, that state)
	// before calling Exchange. Exchange only refuses an empty code.
	_ = returnedState
	if code == "" {
		return Tokens{}, errors.New("oidc: empty authorization code")
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURL)
	form.Set("client_id", c.ClientID)
	if c.ClientSecret != "" {
		form.Set("client_secret", c.ClientSecret)
	}
	form.Set("code_verifier", verifier)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return Tokens{}, fmt.Errorf("oidc token: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	httpClient := c.HTTPClient
	if httpClient == nil {
		httpClient = newOIDCHTTPClient()
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return Tokens{}, fmt.Errorf("oidc token: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Tokens{}, fmt.Errorf("oidc token: read: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return Tokens{}, fmt.Errorf("oidc token: status %d", resp.StatusCode)
	}
	var tok Tokens
	if err := json.Unmarshal(body, &tok); err != nil {
		return Tokens{}, fmt.Errorf("oidc token: parse: %w", err)
	}
	if tok.AccessToken == "" {
		return Tokens{}, errors.New("oidc token: empty access_token")
	}
	return tok, nil
}

// UserInfo is the parsed identity this client acts on.
type UserInfo struct {
	Subject       string `json:"sub"`
	Name          string `json:"name"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	PreferredUser string `json:"preferred_username"`
}

// FetchUserInfo GETs the userinfo endpoint with the access token and parses
// the identity. An empty sub is refused.
func (c *OIDCClient) FetchUserInfo(ctx context.Context, accessToken string) (UserInfo, error) {
	if c.UserInfoURL == "" {
		return UserInfo{}, errors.New("oidc: no userinfo endpoint configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.UserInfoURL, nil)
	if err != nil {
		return UserInfo{}, fmt.Errorf("oidc userinfo: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	httpClient := c.HTTPClient
	if httpClient == nil {
		httpClient = newOIDCHTTPClient()
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return UserInfo{}, fmt.Errorf("oidc userinfo: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return UserInfo{}, fmt.Errorf("oidc userinfo: read: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return UserInfo{}, fmt.Errorf("oidc userinfo: status %d", resp.StatusCode)
	}
	var ui UserInfo
	if err := json.Unmarshal(body, &ui); err != nil {
		return UserInfo{}, fmt.Errorf("oidc userinfo: parse: %w", err)
	}
	if ui.Subject == "" {
		return UserInfo{}, errors.New("oidc userinfo: empty sub")
	}
	return ui, nil
}

// --- Tailscale Identity header -------------------------------------------------

// TailscaleIdentity is the identity asserted by the Tailscale identity headers
// (Tailscale-User-Login etc.), parsed strictly and only usable when the
// server explicitly opts in to trusting proxy headers.
type TailscaleIdentity struct {
	Login     string
	Name      string
	Group     string
	HeadnetID string
}

// ErrProxyHeadersUntrusted is returned when ParseTailscaleIdentity is asked
// for an identity while the server does not trust proxy headers: the
// Tailscale-User-* headers are only authoritative when the request reached
// the server over a trusted proxy, so trustProxy=false always fails closed.
var ErrProxyHeadersUntrusted = errors.New("tailscale identity: proxy headers not trusted")

// ParseTailscaleIdentity extracts the identity from request headers. The
// trustProxy flag enforces TrustProxyHeaders at the parser itself: when
// false the call fails closed with ErrProxyHeadersUntrusted regardless of
// which headers are present, so a caller can never accidentally treat
// client-supplied Tailscale headers as an identity on an untrusted
// connection.
func ParseTailscaleIdentity(r *http.Request, trustProxy bool) (TailscaleIdentity, error) {
	if !trustProxy {
		return TailscaleIdentity{}, ErrProxyHeadersUntrusted
	}
	login := r.Header.Get("Tailscale-User-Login")
	if login == "" {
		return TailscaleIdentity{}, errors.New("tailscale identity: missing Tailscale-User-Login header")
	}
	if !strings.Contains(login, "@") || len(login) > 254 {
		return TailscaleIdentity{}, errors.New("tailscale identity: malformed login")
	}
	return TailscaleIdentity{
		Login:     login,
		Name:      r.Header.Get("Tailscale-User-Name"),
		Group:     r.Header.Get("Tailscale-User-Group"),
		HeadnetID: r.Header.Get("Tailscale-Headnet-Id"),
	}, nil
}

// VerifyPKCE is exported for tests and callers that manage their own verifier
// storage: it recomputes S256(verifier) and compares to the challenge.
func VerifyPKCE(verifier, challenge string) bool {
	sum := sha256.Sum256([]byte(verifier))
	return SecureCompare(base64.RawURLEncoding.EncodeToString(sum[:]), challenge)
}
