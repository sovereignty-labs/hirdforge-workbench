package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
)

// SecretBox is the AEAD AES-256-GCM encrypted-at-rest box for user secrets
// (e.g. TOTP secrets on disk in user_secrets / users.totp_secret_enc).
//
// Layout of an encrypted blob: "v1:" prefix + 96-bit random nonce + GCM
// ciphertext (tag appended by GCM). The blob is base64(std) encoded so it
// round-trips through TEXT columns. The master key is never used directly:
// an HKDF-SHA256 expansion derives the AES key from it, and no plaintext or
// derived-key material ever appears in an error or String().
const (
	secretBoxPrefix   = "v1:"
	secretBoxNonceLen = 12 // 96-bit nonce, the GCM standard
	secretBoxKeyLen   = 32 // AES-256
)

// hkdfInfo is the domain-separation label for key derivation.
var hkdfInfo = []byte("workbench-vault-v1")

// hkdfSalt is the HKDF-SHA256 extract salt: a FIXED public domain string
// (not secret material, never rotated silently). HKDF-Expand is deterministic
// given (IKM, salt, info), so with this constant salt two separate
// NewSecretBox(master) calls — across process restarts or instances — always
// derive the exact same AES key and can open each other's blobs.
var hkdfSalt = []byte("workbench-vault-salt-v1")

// ErrSecretBoxCorrupt is returned when a blob's prefix, nonce length, or
// authentication tag is wrong (a tampered or foreign ciphertext).
var ErrSecretBoxCorrupt = errors.New("secret box: corrupt ciphertext")

// SecretBox seals and opens user secrets with one derived AES-256-GCM key.
type SecretBox struct {
	aead cipher.AEAD
}

// NewSecretBox derives the AES-256 key from master (any length: HKDF extracts
// first) and returns a ready SecretBox. An empty master is refused — a server
// with no configured master key must fail loudly at startup, never silently
// store secrets under an empty key.
func NewSecretBox(master []byte) (*SecretBox, error) {
	if len(master) == 0 {
		return nil, errors.New("secret box: empty master key")
	}
	// HKDF-Extract with the fixed public salt makes the derivation
	// deterministic across process restarts: two separate NewSecretBox calls
	// with the same master always derive the exact same AES key and can open
	// each other's blobs.
	prk, err := hkdf.Extract(sha256.New, master, hkdfSalt)
	if err != nil {
		return nil, fmt.Errorf("secret box: extract: %w", err)
	}
	key, err := hkdf.Expand(sha256.New, prk, string(hkdfInfo), secretBoxKeyLen)
	if err != nil {
		return nil, fmt.Errorf("secret box: derive: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("secret box: cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("secret box: gcm: %w", err)
	}
	return &SecretBox{aead: aead}, nil
}

// NewSecretBoxFromEnv derives from the HIRDFORGE_WORKBENCH_SECRET_KEY (or
// WORKBENCH_SECRET_KEY) environment variable (hex or raw UTF-8; hex is
// preferred so the key is not visible in process listings' environment dumps
// as printable text).
func NewSecretBoxFromEnv() (*SecretBox, error) {
	raw := os.Getenv("HIRDFORGE_WORKBENCH_SECRET_KEY")
	if raw == "" {
		raw = os.Getenv("WORKBENCH_SECRET_KEY")
	}
	if raw == "" {
		return nil, errors.New("secret box: HIRDFORGE_WORKBENCH_SECRET_KEY is not set")
	}
	master, err := decodeMasterKey(raw)
	if err != nil {
		return nil, err
	}
	return NewSecretBox(master)
}

// NewSecretBoxFromFile derives from a keyfile (raw bytes; empty file refused).
func NewSecretBoxFromFile(path string) (*SecretBox, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("secret box: read keyfile: %w", err)
	}
	return NewSecretBox(b)
}

// decodeMasterKey accepts hex-encoded or raw material.
func decodeMasterKey(raw string) ([]byte, error) {
	if len(raw)%2 == 0 {
		if dec, err := base64.StdEncoding.DecodeString(raw); err == nil && isHex(raw) {
			return dec, nil
		}
	}
	return []byte(raw), nil
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
			continue
		}
		return false
	}
	return len(s) > 0
}

// Seal encrypts plaintext and returns the portable blob string
// ("v1:" + base64(nonce||ciphertext||tag)).
func (b *SecretBox) Seal(plaintext []byte) (string, error) {
	var nonce [secretBoxNonceLen]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", fmt.Errorf("secret box: nonce: %w", err)
	}
	// Seal appends the GCM tag; nonce||ct||tag is what we store.
	ct := b.aead.Seal(nil, nonce[:], plaintext, nil)
	blob := make([]byte, 0, len(nonce)+len(ct))
	blob = append(blob, nonce[:]...)
	blob = append(blob, ct...)
	return secretBoxPrefix + base64.StdEncoding.EncodeToString(blob), nil
}

// Open decrypts a blob produced by Seal. A tampered, truncated, or foreign
// blob fails with ErrSecretBoxCorrupt and never returns partial plaintext.
func (b *SecretBox) Open(blob string) ([]byte, error) {
	raw, ok := strings.CutPrefix(blob, secretBoxPrefix)
	if !ok {
		return nil, fmt.Errorf("%w: missing %q prefix", ErrSecretBoxCorrupt, secretBoxPrefix)
	}
	data, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: base64", ErrSecretBoxCorrupt)
	}
	if len(data) < secretBoxNonceLen {
		return nil, fmt.Errorf("%w: truncated", ErrSecretBoxCorrupt)
	}
	nonce, body := data[:secretBoxNonceLen], data[secretBoxNonceLen:]
	pt, err := b.aead.Open(nil, nonce, body, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: authentication failed", ErrSecretBoxCorrupt)
	}
	return pt, nil
}

// String keeps the box itself free of key material if ever printed.
func (b *SecretBox) String() string { return "auth.SecretBox(aes-256-gcm, derived)" }
