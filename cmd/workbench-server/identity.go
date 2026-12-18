package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Task 6.4 — client-profile surface (docs/specs/PHASE6_EXECUTION_SPEC_v1.md).
// The desktop's Phase 7 settings screen needs something to read: a stable
// server identity (server_id, per dataDir, minted once) and — when TLS is
// configured — the certificate fingerprint the desktop pins on first
// connect. The profile store itself (named remote + URL + token reference)
// is a Phase 7 Electron concern; its client-side token home is the OS
// keychain via safeStorage, never localStorage (contract sketch, ratified
// stop-and-ask #4).

const serverIDFile = "server_id"

// serverID returns the dataDir's stable identity: read from
// <dataDir>/server_id, minted once when absent. It is not a secret (0600
// with the dataDir posture anyway); a mint that cannot be persisted is a
// refuse-to-start — an identity that changes on every boot would break the
// profiles that key on it.
func serverID(dataDir string) (string, error) {
	p := filepath.Join(dataDir, serverIDFile)
	if b, err := os.ReadFile(p); err == nil {
		if s := strings.TrimSpace(string(b)); s != "" {
			return s, nil
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	id := "srv_" + hex.EncodeToString(b)
	if err := os.WriteFile(p, []byte(id+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("persisting server_id: %w", err)
	}
	return id, nil
}

// tlsFingerprint is the SHA-256 of the server certificate's DER — the pin
// the desktop records on first connect (TOFU). Empty when TLS is not
// configured (plaintext local mode has nothing to pin).
func tlsFingerprint(cfg Config) (string, error) {
	if cfg.TLSCert == "" || cfg.TLSKey == "" {
		return "", nil
	}
	cert, err := tls.LoadX509KeyPair(cfg.TLSCert, cfg.TLSKey)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(cert.Certificate[0])
	return hex.EncodeToString(sum[:]), nil
}
