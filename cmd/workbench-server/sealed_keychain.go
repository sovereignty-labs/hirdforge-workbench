package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Headless / Kubernetes sealed-file keychain backend.
//
// Desktop and workstation runs use the OS keychain (go-keyring). In headless
// Linux containers (e.g. Kubernetes pods without a D-Bus Secret Service daemon),
// operators can supply HIRDFORGE_WORKBENCH_KEYRING_KEY (e.g. from Vault via an
// ExternalSecret). When set, workbench-server seals all keychain entries
// (bearer token, Gitea tokens, endpoint keys, P13 webhook HMAC secrets, P14
// secret values) into <dataDir>/secrets.sealed using AES-256-GCM with a fresh
// random 96-bit nonce on every write and 0600 file permissions.
//
// D15 invariant preserved: zero secret bytes ever enter SQLite, logs, events,
// or plaintext files on disk.

const (
	sealedKeychainFile           = "secrets.sealed"
	sealedKeychainMinKeyLen      = 16
	sealedKeychainMagic          = "HFSEAL1\x00" // 8-byte header + AAD
	sealedKeychainNonceLen       = 12
	sealedKeychainFromSecretSalt = "hirdforge-workbench-sealed-keychain-from-secret-salt-v1"
	sealedKeychainFromSecretInfo = "hirdforge-workbench-sealed-keychain-from-secret-v1"
)

type sealedFileKeychain struct {
	mu   sync.Mutex
	path string
	aead cipher.AEAD
}

func validateKeyringKey(raw string) error {
	if len(strings.TrimSpace(raw)) < sealedKeychainMinKeyLen {
		return fmt.Errorf("%s must be at least %d non-whitespace characters", envKeyringKey, sealedKeychainMinKeyLen)
	}
	return nil
}

func newSealedFileKeychain(dataDir, rawKey string) (*sealedFileKeychain, error) {
	if err := validateKeyringKey(rawKey); err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte("hirdforge-workbench-sealed-keychain-v1:" + rawKey))
	return newSealedFileKeychainWithAESKey(dataDir, sum[:])
}

// newSealedFileKeychainFromSecretKey derives a domain-separated AES-256 key
// from HIRDFORGE_WORKBENCH_SECRET_KEY via HKDF-SHA256 so headless servers that
// set only one master key get a working sealed file keychain for endpoint keys
// and voice keys without sharing raw key material with auth.SecretBox.
func newSealedFileKeychainFromSecretKey(dataDir, secretKey string) (*sealedFileKeychain, error) {
	if len(strings.TrimSpace(secretKey)) < sealedKeychainMinKeyLen {
		return nil, fmt.Errorf("%s must be at least %d non-whitespace characters", envSecretKey, sealedKeychainMinKeyLen)
	}
	prk, err := hkdf.Extract(sha256.New, []byte(secretKey), []byte(sealedKeychainFromSecretSalt))
	if err != nil {
		return nil, fmt.Errorf("sealed keychain extract: %w", err)
	}
	derived, err := hkdf.Expand(sha256.New, prk, sealedKeychainFromSecretInfo, 32)
	if err != nil {
		return nil, fmt.Errorf("sealed keychain derive: %w", err)
	}
	return newSealedFileKeychainWithAESKey(dataDir, derived)
}

func newSealedFileKeychainWithAESKey(dataDir string, aesKey []byte) (*sealedFileKeychain, error) {
	if dataDir == "" {
		return nil, errors.New("sealed keychain requires a non-empty data dir")
	}
	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return nil, fmt.Errorf("sealed keychain cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("sealed keychain gcm: %w", err)
	}
	return &sealedFileKeychain{
		path: filepath.Join(dataDir, sealedKeychainFile),
		aead: aead,
	}, nil
}

// newKeychain selects the sealed-file keychain when HIRDFORGE_WORKBENCH_KEYRING_KEY
// is configured, or falls back to a domain-separated key derived from
// HIRDFORGE_WORKBENCH_SECRET_KEY (when at least 16 non-whitespace chars) so
// headless deployments work out of the box with one master key. Otherwise it
// falls back to the OS keychain.
func newKeychain(cfg Config) (keychain, error) {
	if cfg.KeyringKey != "" {
		return newSealedFileKeychain(cfg.DataDir, cfg.KeyringKey)
	}
	if len(strings.TrimSpace(cfg.SecretKey)) >= sealedKeychainMinKeyLen {
		return newSealedFileKeychainFromSecretKey(cfg.DataDir, cfg.SecretKey)
	}
	return osKeychain{}, nil
}

func (k *sealedFileKeychain) loadLocked() (map[string]string, bool, error) {
	raw, err := os.ReadFile(k.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, false, nil
		}
		return nil, false, fmt.Errorf("read sealed keychain: %w", err)
	}
	headerLen := len(sealedKeychainMagic)
	if len(raw) < headerLen+sealedKeychainNonceLen+k.aead.Overhead() {
		return nil, false, errors.New("sealed keychain file is truncated or corrupt")
	}
	if string(raw[:headerLen]) != sealedKeychainMagic {
		return nil, false, errors.New("sealed keychain file has invalid header")
	}
	nonce := raw[headerLen : headerLen+sealedKeychainNonceLen]
	ciphertext := raw[headerLen+sealedKeychainNonceLen:]
	plaintext, err := k.aead.Open(nil, nonce, ciphertext, []byte(sealedKeychainMagic))
	if err != nil {
		return nil, false, errors.New("sealed keychain decryption failed (wrong key or tampered file)")
	}
	out := map[string]string{}
	if err := json.Unmarshal(plaintext, &out); err != nil {
		return nil, false, fmt.Errorf("sealed keychain payload invalid: %w", err)
	}
	return out, true, nil
}

func (k *sealedFileKeychain) saveLocked(entries map[string]string) error {
	if err := os.MkdirAll(filepath.Dir(k.path), 0o700); err != nil {
		return fmt.Errorf("create sealed keychain dir: %w", err)
	}
	plaintext, err := json.Marshal(entries)
	if err != nil {
		return fmt.Errorf("encode sealed keychain: %w", err)
	}
	nonce := make([]byte, sealedKeychainNonceLen)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return fmt.Errorf("sealed keychain nonce: %w", err)
	}
	ciphertext := k.aead.Seal(nil, nonce, plaintext, []byte(sealedKeychainMagic))
	buf := make([]byte, 0, len(sealedKeychainMagic)+len(nonce)+len(ciphertext))
	buf = append(buf, sealedKeychainMagic...)
	buf = append(buf, nonce...)
	buf = append(buf, ciphertext...)

	tmp, err := os.CreateTemp(filepath.Dir(k.path), ".secrets.sealed.*")
	if err != nil {
		return fmt.Errorf("create sealed keychain temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return fmt.Errorf("chmod sealed keychain temp file: %w", err)
	}
	if _, err := tmp.Write(buf); err != nil {
		cleanup()
		return fmt.Errorf("write sealed keychain temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync sealed keychain temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close sealed keychain temp file: %w", err)
	}
	if err := os.Rename(tmpPath, k.path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("commit sealed keychain file: %w", err)
	}
	return nil
}

func (k *sealedFileKeychain) Get(account string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	entries, exists, err := k.loadLocked()
	if err != nil {
		return "", err
	}
	if !exists {
		return "", errKeychainNotFound
	}
	v, ok := entries[account]
	if !ok {
		return "", errKeychainNotFound
	}
	return v, nil
}

func (k *sealedFileKeychain) Set(account, secret string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	entries, _, err := k.loadLocked()
	if err != nil {
		return err
	}
	entries[account] = secret
	return k.saveLocked(entries)
}

func (k *sealedFileKeychain) Delete(account string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	entries, exists, err := k.loadLocked()
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if _, ok := entries[account]; !ok {
		return nil
	}
	delete(entries, account)
	return k.saveLocked(entries)
}

func (k *sealedFileKeychain) List() ([]string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	entries, exists, err := k.loadLocked()
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	keys := make([]string, 0, len(entries))
	for acct := range entries {
		keys = append(keys, acct)
	}
	sort.Strings(keys)
	return keys, nil
}
