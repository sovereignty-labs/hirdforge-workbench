// Package pairing implements short-lived, single-use phone pairing
// challenge codes. Tokens are 32 bytes of crypto-random data; only their
// SHA-256 hashes are stored, and the pairing URL carries the token in the
// URL fragment (#) so it never appears in HTTP access logs or Referer
// headers.
package pairing

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Defaults for pairing challenges.
const (
	DefaultTTL      = 5 * time.Minute
	MaxPendingCodes = 1024
	tokenBytes      = 32
)

// ErrStoreFull is returned when the pending cap is reached; callers should
// Prune() and retry, or reject.
var ErrStoreFull = errors.New("pairing: too many pending codes")

// Challenge is returned by Create.
type Challenge struct {
	// Code is the raw token shown to the user / embedded in the URL.
	Code string
	// PairingURL is <baseURL>/pair#token=<code>. The token lives in the
	// URL fragment so servers and proxies never log it.
	PairingURL string
	// UserID the code will redeem for.
	UserID string
	// ExpiresAt is the absolute expiry time.
	ExpiresAt time.Time
}

type entry struct {
	hash      [sha256.Size]byte
	userID    string
	expiresAt time.Time
}

// Store is a concurrency-safe in-memory store of pairing challenges.
type Store struct {
	mu      sync.Mutex
	codes   map[string]entry // hex(token) -> entry
	maxPend int
	now     func() time.Time // injectable clock for tests; nil = time.Now
}

// NewStore returns a Store with the default pending cap.
func NewStore() *Store {
	return &Store{
		codes:   make(map[string]entry),
		maxPend: MaxPendingCodes,
	}
}

func (s *Store) nowFunc() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// validatePairingBaseURL checks that a pairing base URL is dialable:
// https only, except plain http on loopback (localhost / 127.0.0.1 / [::1],
// for local dev and tests). A query (?) or fragment (#) is refused — the
// pairing URL carries its token in a fragment and must not collide with
// caller-supplied ones.
func validatePairingBaseURL(baseURL string) error {
	u, err := url.Parse(baseURL)
	if err != nil {
		return fmt.Errorf("pairing: invalid baseURL: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		if u.Host == "" {
			return errors.New("pairing: baseURL has no host")
		}
		return nil
	case "http":
		host := u.Hostname()
		if host == "localhost" || host == "127.0.0.1" || host == "::1" {
			return nil
		}
		return fmt.Errorf("pairing: baseURL %q must be https (plain http only on loopback)", baseURL)
	default:
		return fmt.Errorf("pairing: baseURL %q must be https", baseURL)
	}
}

// Create mints a single-use, short-lived pairing code for userID.
func (s *Store) Create(userID, baseURL string, ttl time.Duration) (*Challenge, error) {
	if userID == "" {
		return nil, errors.New("pairing: empty userID")
	}
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	if strings.ContainsAny(baseURL, "?#") {
		return nil, errors.New("pairing: baseURL must not contain ? or #")
	}
	if err := validatePairingBaseURL(baseURL); err != nil {
		return nil, err
	}

	raw := make([]byte, tokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return nil, fmt.Errorf("pairing: token generation failed: %w", err)
	}
	code := hex.EncodeToString(raw)

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowFunc()
	s.pruneLocked(now)
	if len(s.codes) >= s.maxPend {
		return nil, ErrStoreFull
	}

	var h [sha256.Size]byte
	h = sha256.Sum256([]byte(code))
	s.codes[code] = entry{hash: h, userID: userID, expiresAt: now.Add(ttl)}

	return &Challenge{
		Code:       code,
		PairingURL: fmt.Sprintf("%s/pair#token=%s", baseURL, code),
		UserID:     userID,
		ExpiresAt:  now.Add(ttl),
	}, nil
}

// Redeem atomically consumes a token, returning the bound userID.
// Redeeming an unknown, already-consumed, or expired token always fails.
func (s *Store) Redeem(token string) (userID string, ok bool) {
	if token == "" {
		return "", false
	}
	var h [sha256.Size]byte
	h = sha256.Sum256([]byte(token))

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowFunc()

	e, found := s.codes[token]
	if !found {
		return "", false
	}
	// Constant-time hash comparison (defense in depth; map key already
	// matched, but keeps the security property explicit).
	if subtle.ConstantTimeCompare(e.hash[:], h[:]) != 1 {
		delete(s.codes, token)
		return "", false
	}
	// Single use: consume immediately, whether expired or not.
	delete(s.codes, token)
	if now.After(e.expiresAt) {
		return "", false
	}
	return e.userID, true
}

// Prune removes expired entries. It is safe to call concurrently; Create
// also prunes opportunistically.
func (s *Store) Prune() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(s.nowFunc())
}

func (s *Store) pruneLocked(now time.Time) {
	for k, e := range s.codes {
		if now.After(e.expiresAt) {
			delete(s.codes, k)
		}
	}
}

// Pending returns the number of live pending codes (tests / metrics).
func (s *Store) Pending() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.codes)
}
