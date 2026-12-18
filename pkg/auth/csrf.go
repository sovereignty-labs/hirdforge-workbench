package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// TokenLen is the byte length of session and CSRF tokens (256 bits).
const TokenLen = 32

// ErrCSRFMismatch is returned when the presented CSRF token does not match the
// session token.
var ErrCSRFMismatch = errors.New("csrf token mismatch")

// GenerateToken returns 32 crypto/rand bytes, base64url (no padding) encoded,
// suitable as a session cookie value or CSRF token.
func GenerateToken() (string, error) {
	var b [TokenLen]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// SecureCompare is the constant-time string comparison used for CSRF tokens
// and any other secret-string check in this package.
func SecureCompare(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// CheckCSRF verifies a request's CSRF token against its session token in
// constant time. The token must ride in X-CSRF-Token (state-changing requests
// from the SPA cannot rely on cookies alone).
func CheckCSRF(r *http.Request, sessionToken string) error {
	presented := r.Header.Get("X-CSRF-Token")
	if presented == "" {
		return fmt.Errorf("%w: missing X-CSRF-Token header", ErrCSRFMismatch)
	}
	if !SecureCompare(presented, sessionToken) {
		return ErrCSRFMismatch
	}
	return nil
}

// OriginValidator is the WebSocket origin gate (cross-site WebSocket hijacking
// defense). Default posture: DENY. An origin is accepted only when it
// explicitly matches the request's Host header (same-host) or appears in the
// configured allowlist. An empty/missing Origin is rejected — a browser
// WebSocket handshake always carries one; its absence means a non-browser
// client that must present a bearer token through another path.
type OriginValidator struct {
	allowedOrigins []string // exact origins, e.g. https://git.example.test
}

// NewOriginValidator builds the validator. Origins are normalized
// (scheme://host[:port], lowercased scheme+host) so an allowlist entry
// matches exactly.
func NewOriginValidator(allowedOrigins []string) (*OriginValidator, error) {
	v := &OriginValidator{allowedOrigins: make([]string, 0, len(allowedOrigins))}
	for _, o := range allowedOrigins {
		norm, err := normalizeOrigin(o)
		if err != nil {
			return nil, err
		}
		v.allowedOrigins = append(v.allowedOrigins, norm)
	}
	return v, nil
}

// Allowed reports whether the Origin header of an upgrade request is
// acceptable: same-host against r.Host, or in the configured allowlist.
// Default-deny on missing/empty/malformed Origin.
func (v *OriginValidator) Allowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	norm, err := normalizeOrigin(origin)
	if err != nil {
		return false
	}
	// Same-host match: the origin's scheme://host[:port] equals what the
	// request was served on. Behind a TLS-terminating proxy r.TLS is nil
	// even though the public origin is https, so X-Forwarded-Proto decides
	// the scheme; without it (and without r.TLS) the request is treated as
	// plain http.
	if host := r.Host; host != "" {
		host = strings.ToLower(host)
		// Direct TLS: https on the same host.
		if r.TLS != nil && "https://"+host == norm {
			return true
		}
		// Plain http on the same host (the common dev/test case).
		if "http://"+host == norm {
			return true
		}
		// Behind a TLS-terminating proxy: the public origin is https even
		// though r.TLS is nil; X-Forwarded-Proto declares that.
		if strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") && "https://"+host == norm {
			return true
		}
	}
	for _, a := range v.allowedOrigins {
		if a == norm {
			return true
		}
	}
	return false
}

// normalizeOrigin lowercases scheme+host of a "scheme://host[:port]" origin
// and rejects anything without a scheme or host.
func normalizeOrigin(origin string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(origin))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid origin %q", origin)
	}
	out := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
	if u.Path != "" && u.Path != "/" {
		return "", fmt.Errorf("invalid origin %q: paths not allowed in origins", origin)
	}
	return out, nil
}
