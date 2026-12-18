package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	scmspkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/scms"
)

type failingKeychain struct{ err error }

func (f failingKeychain) Set(string, string) error   { return f.err }
func (f failingKeychain) Get(string) (string, error) { return "", f.err }
func (f failingKeychain) Delete(string) error        { return f.err }

func TestForgeCredentialsSealedKeychainCRUDAndMultiHostLookup(t *testing.T) {
	h := newTestServerWith(t, nil)
	kc, err := newSealedFileKeychain(h.srv.cfg.DataDir, "test-sealed-keychain-passphrase-1234")
	if err != nil {
		t.Fatalf("newSealedFileKeychain: %v", err)
	}
	h.srv.keychain = kc
	// Seed internal keychain accounts that must NOT show up as forge hosts.
	if err := kc.Set(bearerAccount(h.srv.cfg.DataDir), "bearer-secret"); err != nil {
		t.Fatal(err)
	}
	if err := kc.Set(schedKeychainPrefix+"sched_1", "webhook-secret"); err != nil {
		t.Fatal(err)
	}
	if err := kc.Set(secretKeychainPrefix+"sref_1", "p14-secret"); err != nil {
		t.Fatal(err)
	}

	// Wire real Gitea forge backed by h.srv.giteaTokenFor.
	gitea := &scmspkg.Gitea{TokenForHost: h.srv.giteaTokenFor}
	h.srv.forge = gitea

	const tokHirdforge = "hf-secret-token-alpha"
	const tokKws = "forge-secret-token-beta"

	// Save using a full repo URL — must normalize to canonical host.
	code, res := h.reqJSON(http.MethodPut, "/api/v1/forge/credentials", map[string]any{
		"host":  "https://forge.example.org/kit/hirdforge.git",
		"token": tokHirdforge,
	})
	if code != http.StatusOK || str(res, "host") != "forge.example.org" {
		t.Fatalf("save hirdforge: status=%d body=%v", code, res)
	}

	// Save a second host with explicit port.
	code, res = h.reqJSON(http.MethodPut, "/api/v1/forge/credentials", map[string]any{
		"host":  "git.example.com:8443",
		"token": tokKws,
	})
	if code != http.StatusOK || str(res, "host") != "git.example.com_8443" || str(res, "display_host") != "git.example.com:8443" {
		t.Fatalf("save second host: status=%d body=%v", code, res)
	}

	// List must show both forge hosts, exclude internal accounts, and never leak tokens.
	code, listRes := h.reqJSON(http.MethodGet, "/api/v1/forge/credentials", nil)
	if code != http.StatusOK {
		t.Fatalf("list: status=%d body=%v", code, listRes)
	}
	if str(listRes, "backend") != "sealed" || listRes["available"] != true {
		t.Fatalf("unexpected backend/available: %v", listRes)
	}
	hosts, _ := listRes["hosts"].([]any)
	if len(hosts) != 2 {
		t.Fatalf("hosts len = %d (%v), want 2", len(hosts), hosts)
	}
	got := map[string]map[string]any{}
	for _, raw := range hosts {
		m := raw.(map[string]any)
		got[str(m, "host")] = m
	}
	if got["forge.example.org"]["stored"] != true || str(got["forge.example.org"], "source") != "keychain" {
		t.Fatalf("forge.example.org entry = %v", got["forge.example.org"])
	}
	if got["git.example.com_8443"]["stored"] != true || str(got["git.example.com_8443"], "display_host") != "git.example.com:8443" {
		t.Fatalf("git.example.com_8443 entry = %v", got["git.example.com_8443"])
	}
	if eventPayloadsContain(h.srv, tokHirdforge) || eventPayloadsContain(h.srv, tokKws) {
		t.Fatal("event payload leaked forge token")
	}

	// Verify Gitea resolves distinct per-host headers from the sealed keychain.
	hdr1, err := gitea.GitHTTPHeader(context.Background(), "https://forge.example.org/kit/hirdforge")
	if err != nil || hdr1 != "Authorization: token "+tokHirdforge {
		t.Fatalf("header(hirdforge) = %q, err=%v", hdr1, err)
	}
	hdr2, err := gitea.GitHTTPHeader(context.Background(), "https://git.example.com:8443/acme/workbench")
	if err != nil || hdr2 != "Authorization: token "+tokKws {
		t.Fatalf("header(second host) = %q, err=%v", hdr2, err)
	}

	// Delete forge.example.org and confirm it's gone.
	code, delRes := h.reqJSON(http.MethodDelete, "/api/v1/forge/credentials/forge.example.org", nil)
	if code != http.StatusOK || delRes["stored"] != false {
		t.Fatalf("delete: status=%d body=%v", code, delRes)
	}
	has, err := gitea.HasCredential(context.Background(), "https://forge.example.org/kit/hirdforge")
	if err != nil || has {
		t.Fatalf("after delete HasCredential = (%v, %v), want (false, nil)", has, err)
	}
}

func TestForgeCredentialsUnavailableKeychainReturnsActionableError(t *testing.T) {
	h := newTestServerWith(t, nil)
	h.srv.keychain = failingKeychain{err: errors.New("dbus-launch missing")}

	code, listRes := h.reqJSON(http.MethodGet, "/api/v1/forge/credentials", nil)
	if code != http.StatusOK {
		t.Fatalf("list: status=%d body=%v", code, listRes)
	}
	if listRes["available"] != false || !strings.Contains(str(listRes, "unavailable_reason"), envKeyringKey) {
		t.Fatalf("expected unavailable with %s guidance: %v", envKeyringKey, listRes)
	}

	code, putRes := h.reqJSON(http.MethodPut, "/api/v1/forge/credentials", map[string]any{
		"host":  "forge.example.org",
		"token": "secret-val",
	})
	if code != http.StatusServiceUnavailable || !strings.Contains(str(putRes, "error"), envKeyringKey) {
		t.Fatalf("put: status=%d body=%v, want 503 naming %s", code, putRes, envKeyringKey)
	}
}

func TestForgeCredentialsAutoDiscoversProjectHost(t *testing.T) {
	h, _, repo := gitpanelFixture(t)
	kc, err := newSealedFileKeychain(h.srv.cfg.DataDir, "test-sealed-keychain-passphrase-1234")
	if err != nil {
		t.Fatal(err)
	}
	h.srv.keychain = kc
	gitRun(t, repo, "remote", "add", "origin", "https://forge.example.org/kit/hirdforge.git")

	code, listRes := h.reqJSON(http.MethodGet, "/api/v1/forge/credentials", nil)
	if code != http.StatusOK {
		t.Fatalf("list: status=%d body=%v", code, listRes)
	}
	hosts, _ := listRes["hosts"].([]any)
	found := false
	for _, raw := range hosts {
		m := raw.(map[string]any)
		if str(m, "host") == "forge.example.org" {
			found = true
			if m["stored"] != false {
				t.Fatalf("expected stored=false before saving, got %v", m)
			}
			projs, _ := m["projects"].([]any)
			if len(projs) == 0 {
				t.Fatalf("expected project name attached to host, got %v", m)
			}
		}
	}
	if !found {
		t.Fatalf("expected forge.example.org auto-discovered from project origin, got %v", hosts)
	}
}
