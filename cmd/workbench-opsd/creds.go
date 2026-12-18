package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
)

// Credential is one enrolled WebAuthn credential (D57 §1.2.3).
type Credential struct {
	ID        string `json:"id"` // base64url, no padding
	Label     string `json:"label"`
	SPKI      string `json:"spki_b64"` // standard base64 of the SPKI DER
	Alg       int    `json:"alg"`
	SignCount uint32 `json:"sign_count"`
	CreatedAt string `json:"created_at"`
	Revoked   bool   `json:"revoked"`
}

type credFile struct {
	Credentials []Credential `json:"credentials"`
}

// CredStore persists credentials.json (root:root 0600) atomically.
type CredStore struct {
	mu    sync.Mutex
	path  string
	creds []Credential
}

func LoadCredStore(path string) (*CredStore, error) {
	s := &CredStore{path: path}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var f credFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, err
	}
	s.creds = f.Credentials
	return s, nil
}

func (s *CredStore) saveLocked() error {
	b, err := json.MarshalIndent(credFile{Credentials: s.creds}, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.path, b, 0o600)
}

func writeFileAtomic(path string, b []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

func (s *CredStore) All() []Credential {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Credential(nil), s.creds...)
}

func (s *CredStore) Active() []Credential {
	var out []Credential
	for _, c := range s.All() {
		if !c.Revoked {
			out = append(out, c)
		}
	}
	return out
}

func (s *CredStore) Get(id string) (Credential, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.creds {
		if c.ID == id {
			return c, true
		}
	}
	return Credential{}, false
}

func (s *CredStore) Add(c Credential) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.creds {
		if e.ID == c.ID {
			return errors.New("credential already enrolled")
		}
	}
	s.creds = append(s.creds, c)
	return s.saveLocked()
}

func (s *CredStore) Revoke(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.creds {
		if s.creds[i].ID == id {
			s.creds[i].Revoked = true
			return true, s.saveLocked()
		}
	}
	return false, nil
}

func (s *CredStore) SetSignCount(id string, n uint32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.creds {
		if s.creds[i].ID == id {
			s.creds[i].SignCount = n
			return s.saveLocked()
		}
	}
	return errors.New("unknown credential")
}
