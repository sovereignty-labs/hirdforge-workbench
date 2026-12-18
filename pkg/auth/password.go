// Package auth holds the multi-user auth, RBAC, encrypted-secrets, TOTP,
// OIDC/SSO, and CSRF/WebSocket security primitives for the workbench server
// (Wave 1D, Part 1). The package is deliberately seam-shaped: HTTP routes and
// middleware are wired onto these primitives in Part 2 (cmd/workbench-server).
//
// Design notes:
//   - Password hashing is Argon2id (golang.org/x/crypto/argon2) in the
//     standard encoded form ($argon2id$v=19$m=...,t=...,p=...$salt$hash) so
//     hashes stay portable and interoperable with other tooling.
//   - TOTP is RFC 6238 on the stdlib HMAC-SHA1 primitive (crypto/hmac,
//     crypto/sha1, encoding/base32): 6 digits, 30s period, ±1 window skew.
//   - The encrypted-at-rest secret box (secrets.go) is AES-256-GCM with a
//     versioned "v1:" prefix and random 96-bit nonces; the master key is
//     derived via HKDF-SHA256 and never appears in errors or String().
//   - CSRF/session tokens are crypto/rand, 32 bytes, base64url; every
//     comparison is constant-time (crypto/subtle).
//   - The WebSocket origin validator defaults to deny: a cross-origin CSWSH
//     is rejected unless the origin explicitly matches the Host header or an
//     entry in the configured allowlist.
package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
)

// Argon2id parameters, frozen as the encoded PHC string:
// $argon2id$v=19$m=65536,t=3,p=2$<salt>$<hash>
// (memory=64 MiB, time=3 iterations, parallelism=2, 32-byte key).
const (
	argon2Version     = 19
	argon2MemoryKiB   = 64 * 1024
	argon2Time        = 3
	argon2Parallelism = 2
	argon2KeyLen      = 32
	argon2SaltLen     = 16

	// argon2MinMemoryKiB is the hard floor accepted when parsing a stored
	// hash: 19 MiB (OWASP-recommended Argon2id minimum). Weaker stored
	// hashes are rejected instead of silently verifying.
	argon2MinMemoryKiB = 19 * 1024

	// argon2MaxParallelism caps the stored-hash parallelism. The x/crypto
	// API takes parallelism as uint8 and truncates above 255, so a hostile
	// stored hash of p=256 would otherwise verify as p=0 (modulo) or an
	// unintended value. Reject anything outside [1, 255] instead.
	argon2MaxParallelism = 255
)

// MinPasswordLength is the strict minimum accepted for a new/changed password.
const MinPasswordLength = 8

// ErrPasswordTooShort is returned when a password is below MinPasswordLength.
var ErrPasswordTooShort = errors.New("password below minimum length")

// ErrMalformedHash is returned when a stored hash cannot be parsed.
var ErrMalformedHash = errors.New("malformed password hash")

// HashPassword produces an Argon2id PHC-encoded hash of password with a fresh
// crypto/rand salt. It refuses empty or too-short passwords.
func HashPassword(password string) (string, error) {
	if len(password) < MinPasswordLength {
		return "", fmt.Errorf("%w: minimum %d characters", ErrPasswordTooShort, MinPasswordLength)
	}
	var salt [argon2SaltLen]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return "", fmt.Errorf("hash password: salt: %w", err)
	}
	key := argon2.IDKey([]byte(password), salt[:], argon2Time, argon2MemoryKiB, argon2Parallelism, argon2KeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2Version, argon2MemoryKiB, argon2Time, argon2Parallelism,
		base64.RawStdEncoding.EncodeToString(salt[:]),
		base64.RawStdEncoding.EncodeToString(key),
	), nil
}

// VerifyPassword checks password against an encoded hash in constant time.
// It returns false (never an error leaking why beyond the parse failure) for
// a malformed hash, so a corrupted row does not panic the login path.
func VerifyPassword(encoded, password string) (bool, error) {
	version, memKiB, timeCost, par, saltB64, hashB64, err := parseArgon2PHC(encoded)
	if err != nil {
		return false, err
	}
	if version != argon2Version {
		return false, nil // unsupported version: fail closed
	}
	salt, err := base64.RawStdEncoding.DecodeString(saltB64)
	if err != nil {
		return false, fmt.Errorf("%w: salt", ErrMalformedHash)
	}
	want, err := base64.RawStdEncoding.DecodeString(hashB64)
	if err != nil {
		return false, fmt.Errorf("%w: hash", ErrMalformedHash)
	}
	got := argon2.IDKey([]byte(password), salt, timeCost, memKiB, uint8(par), uint32(len(want)))
	if subtle.ConstantTimeCompare(got, want) != 1 {
		return false, nil
	}
	return true, nil
}

// parseArgon2PHC splits an encoded Argon2 PHC string into its parameters.
// It enforces minimum cost bounds (memory >= 19 MiB, time >= 1, parallelism
// >= 1) so a weakened or hostile stored hash can never drive verification,
// and rejects trailing garbage after the p= parameter.
func parseArgon2PHC(encoded string) (version, memKiB, timeCost, par uint32, saltB64, hashB64 string, err error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return 0, 0, 0, 0, "", "", fmt.Errorf("%w: not an argon2id PHC string", ErrMalformedHash)
	}
	if !strings.HasPrefix(parts[2], "v=") {
		return 0, 0, 0, 0, "", "", fmt.Errorf("%w: missing version", ErrMalformedHash)
	}
	v64, err := strconv.ParseUint(parts[2][2:], 10, 32)
	if err != nil {
		return 0, 0, 0, 0, "", "", fmt.Errorf("%w: version", ErrMalformedHash)
	}
	version = uint32(v64)
	var mem, tc, p uint64
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &mem, &tc, &p); err != nil {
		return 0, 0, 0, 0, "", "", fmt.Errorf("%w: params", ErrMalformedHash)
	}
	// Sscanf may not consume the whole params field; require it to be exactly
	// the canonical m,t,p triple so trailing garbage ("p=2junk", "p=2,",
	// extra fields) is rejected.
	if parts[3] != fmt.Sprintf("m=%d,t=%d,p=%d", mem, tc, p) {
		return 0, 0, 0, 0, "", "", fmt.Errorf("%w: trailing data after params", ErrMalformedHash)
	}
	if mem < argon2MinMemoryKiB || tc < 1 || p < 1 || p > argon2MaxParallelism {
		return 0, 0, 0, 0, "", "", fmt.Errorf("%w: params below minimum cost (m>=%d,t>=1,p>=1) or parallelism above %d", ErrMalformedHash, argon2MinMemoryKiB, argon2MaxParallelism)
	}
	return uint32(version), uint32(mem), uint32(tc), uint32(p), parts[4], parts[5], nil
}
