package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// Task 6.4 — client profiles + keychain homes tests
// (docs/specs/PHASE6_EXECUTION_SPEC_v1.md): the /health identity surface,
// the remember action, and the secret boundary (neither token in SQLite,
// event payloads, or logs).

const (
	bearerSentinel = "wb-bearer-SENTINEL-42"
	giteaSentinel  = "gitea-SENTINEL-42"
)

// TestServerIDMintedOnce: server_id is minted once per dataDir — stable
// across calls (restarts), unique per dir, srv_-prefixed. An identity that
// changed on every boot would break the profiles that key on it.
func TestServerIDMintedOnce(t *testing.T) {
	dir := t.TempDir()
	id1, err := serverID(dir)
	if err != nil {
		t.Fatalf("serverID: %v", err)
	}
	if !strings.HasPrefix(id1, "srv_") || len(id1) != len("srv_")+32 {
		t.Errorf("server_id %q, want srv_ + 32 hex chars", id1)
	}
	id2, err := serverID(dir)
	if err != nil {
		t.Fatalf("serverID (second read): %v", err)
	}
	if id1 != id2 {
		t.Errorf("server_id changed across a restart: %q vs %q", id1, id2)
	}
	other, err := serverID(t.TempDir())
	if err != nil {
		t.Fatalf("serverID (other dir): %v", err)
	}
	if other == id1 {
		t.Error("two data dirs must not share a server_id")
	}
}

// TestHealthServerIDStableAcrossRestart: /health carries the dataDir's
// stable identity; a restart over the same dataDir serves the same value.
func TestHealthServerIDStableAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	first := newTestServerWithDir(t, dir)
	code, body := first.reqJSON(http.MethodGet, "/health", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /health: %d", code)
	}
	id := str(body, "server_id")
	if id == "" {
		t.Fatal("/health must carry server_id")
	}
	first.srv.Close()
	first.ts.Close()

	second := newTestServerWithDir(t, dir)
	code, body = second.reqJSON(http.MethodGet, "/health", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /health (restart): %d", code)
	}
	if got := str(body, "server_id"); got != id {
		t.Errorf("server_id changed across a restart: %q vs %q", got, id)
	}
}

// TestHealthTLSFingerprint: plaintext mode carries nothing to pin; with
// certs configured the fingerprint is the SHA-256 of the served cert's DER
// (the pin the desktop records on first connect).
func TestHealthTLSFingerprint(t *testing.T) {
	plain := newTestServerWith(t, nil)
	code, body := plain.reqJSON(http.MethodGet, "/health", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /health: %d", code)
	}
	if _, ok := body["tls_fingerprint"]; ok {
		t.Error("plaintext mode must not carry a tls_fingerprint")
	}

	certPath, keyPath, _ := fixtureCA(t)
	ts := newTestServerWith(t, func(c *Config) {
		c.TLSCert = certPath
		c.TLSKey = keyPath
	})
	code, body = ts.reqJSON(http.MethodGet, "/health", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /health (TLS): %d", code)
	}
	fp := str(body, "tls_fingerprint")
	if len(fp) != 64 {
		t.Fatalf("tls_fingerprint = %q, want 64 hex chars", fp)
	}
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(pair.Certificate[0])
	if fp != hex.EncodeToString(sum[:]) {
		t.Errorf("tls_fingerprint = %q, want the served cert's SHA-256 %x", fp, sum)
	}
}

// TestRememberGiteaToken: the remember action stores under the canonical
// host (the same spelling the clone-time lookup uses), refuses malformed
// specs, and stores nothing on refusal.
func TestRememberGiteaToken(t *testing.T) {
	fk := &fakeKeychain{}
	account, err := rememberGiteaToken(fk, "Forge.Example.org:3000="+giteaSentinel)
	if err != nil {
		t.Fatalf("rememberGiteaToken: %v", err)
	}
	if account != "forge.example.org_3000" {
		t.Errorf("account = %q, want the canonical host", account)
	}
	if fk.m["forge.example.org_3000"] != giteaSentinel {
		t.Errorf("keychain holds %v, want the token under the canonical host", fk.m)
	}

	for _, spec := range []string{"", "host-only", "=tok", "host="} {
		if _, err := rememberGiteaToken(fk, spec); err == nil {
			t.Errorf("rememberGiteaToken(%q) must refuse", spec)
		}
	}
	if len(fk.m) != 1 {
		t.Errorf("refusals must store nothing; the keychain now holds %v", fk.m)
	}
}

// TestRememberGiteaTokenKeychainUnavailableRefuses: a faulting keychain is
// a loud refusal — nothing is stored, and the lookup side is loud too (a
// store fault is an error, never a silent "no credential"). The env-token
// path is unaffected: the forge never consults the store when the env token
// is set (pinned in pkg/scms).
func TestRememberGiteaTokenKeychainUnavailableRefuses(t *testing.T) {
	fk := &fakeKeychain{setErr: errors.New("no secret service")}
	if _, err := rememberGiteaToken(fk, "forge.example.org="+giteaSentinel); err == nil {
		t.Fatal("a keychain fault on remember must refuse loudly")
	}
	if len(fk.m) != 0 {
		t.Error("nothing must be stored when the keychain faults")
	}

	ts := newTestServerWith(t, nil)
	ts.srv.keychain = &fakeKeychain{getErr: errors.New("no secret service")}
	if _, err := ts.srv.giteaTokenFor("forge.example.org"); err == nil {
		t.Error("a store fault at lookup time must be loud, not a silent miss")
	}
}

// dumpStateDB opens the server's state.sqlite on a second connection and
// concatenates every cell of every table — the key-never-persisted scan
// surface (the donor's dumpAllTables, re-derived for the v2 schema).
func dumpStateDB(t *testing.T, dataDir string) string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "state.sqlite")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open state.sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	var b strings.Builder
	for _, table := range []string{"projects", "threads", "sessions", "approval_records", "events"} {
		rows, err := db.Query("SELECT * FROM " + table)
		if err != nil {
			t.Fatalf("scan %s: %v", table, err)
		}
		for rows.Next() {
			cols, _ := rows.Columns()
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatalf("scan %s row: %v", table, err)
			}
			for _, v := range vals {
				switch x := v.(type) {
				case []byte:
					b.Write(x)
				case nil:
				default:
					fmt.Fprintf(&b, "%v", x)
				}
			}
			b.WriteByte('\n')
		}
		rows.Close()
	}
	return b.String()
}

// TestTokensNeverPersistedOrLogged is the secret boundary (the donor's three
// invariants, transplanted): a remembered Gitea token and the bearer token
// appear in NO SQLite table, NO event payload, and NO log line. The
// positive controls (the repo path IS in the DB, the keychain DOES hold the
// token, the authenticated calls DID use the bearer) prove the scan is real.
func TestTokensNeverPersistedOrLogged(t *testing.T) {
	var logBuf bytes.Buffer
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	fk := &fakeKeychain{}
	ts := newTestServerWith(t, func(c *Config) { c.Token = bearerSentinel })
	ts.srv.keychain = fk

	if _, err := rememberGiteaToken(fk, "Forge.Example.org="+giteaSentinel); err != nil {
		t.Fatalf("rememberGiteaToken: %v", err)
	}

	repo := newCommittedRepo(t)
	code, proj := ts.reqJSONAuth(http.MethodPost, "/api/v1/projects", map[string]any{"path": repo}, bearerSentinel)
	if code != http.StatusCreated {
		t.Fatalf("open project: %d %v", code, proj)
	}
	code, th := ts.reqJSONAuth(http.MethodPost, "/api/v1/projects/"+str(proj, "id")+"/threads", map[string]any{}, bearerSentinel)
	if code != http.StatusCreated {
		t.Fatalf("create thread: %d %v", code, th)
	}
	// The auth-rejection path: a wrong token is refused, and the refusal's
	// event payload must not carry a credential.
	code, _ = ts.reqJSONAuth(http.MethodGet, "/api/v1/projects", nil, "wrong-token")
	if code != http.StatusUnauthorized {
		t.Fatalf("wrong token: status = %d, want 401", code)
	}

	dump := dumpStateDB(t, ts.dataDir)
	logs := logBuf.String()
	for _, surface := range []struct{ where, content string }{
		{"the DB dump", dump},
		{"the log lines", logs},
	} {
		if strings.Contains(surface.content, bearerSentinel) {
			t.Errorf("the bearer sentinel appeared in %s — secret boundary breached", surface.where)
		}
		if strings.Contains(surface.content, giteaSentinel) {
			t.Errorf("the gitea sentinel appeared in %s — secret boundary breached", surface.where)
		}
	}

	// Positive controls: the scan is real, and the credentials are where
	// they belong.
	if !strings.Contains(dump, repo) {
		t.Fatal("scan control failed: the project path is not in the DB dump")
	}
	if fk.m["forge.example.org"] != giteaSentinel {
		t.Errorf("the gitea token must be stored in the keychain under the canonical host, got %v", fk.m)
	}
}

func TestHealthBuildCommit(t *testing.T) {
	prev := buildCommit
	t.Cleanup(func() { buildCommit = prev })

	buildCommit = ""
	ts := newTestServerWith(t, nil)
	code, body := ts.reqJSON(http.MethodGet, "/health", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /health: %d", code)
	}
	if _, ok := body["commit"]; ok {
		t.Fatalf("expected commit omitted when buildCommit is empty, got %v", body["commit"])
	}

	buildCommit = "deadbeef1234"
	code, body = ts.reqJSON(http.MethodGet, "/health", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /health (with commit): %d", code)
	}
	if got := str(body, "commit"); got != "deadbeef1234" {
		t.Fatalf("commit = %q, want deadbeef1234", got)
	}
}
