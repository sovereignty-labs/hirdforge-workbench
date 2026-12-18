package store

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func newUsersTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := New(filepath.Join(t.TempDir(), "state.sqlite"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func TestUsersCRUD(t *testing.T) {
	db := newUsersTestDB(t)

	u, err := db.CreateUser(User{Username: "alice", Email: "alice@example.test", DisplayName: "Alice", Role: "admin"})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if u.ID == "" || u.CreatedAt == "" || u.UpdatedAt != u.CreatedAt {
		t.Fatalf("bad user record: %+v", u)
	}
	// Password hash field is settable and never echoed by the struct's JSON
	// (the tag is "-"); verify the column persisted.
	u2, err := db.UpdateUser(u.ID, func(x *User) { x.PasswordHash = "$argon2id$v=19$fake$hash" })
	if err != nil || u2.PasswordHash == "" {
		t.Fatalf("UpdateUser password: %v %+v", err, u2)
	}
	got, ok := db.GetUser(u.ID)
	if !ok || got.Username != "alice" || got.Role != "admin" || got.PasswordHash == "" {
		t.Fatalf("GetUser round-trip failed: %+v", got)
	}
	byName, ok := db.GetUserByUsername("ALICE") // case-insensitive
	if !ok || byName.ID != u.ID {
		t.Fatalf("GetUserByUsername failed: %+v", byName)
	}
	if _, ok := db.GetUserByUsername("nobody"); ok {
		t.Fatal("GetUserByUsername found a nonexistent user")
	}
	if len(db.ListUsers()) != 1 {
		t.Fatal("ListUsers count")
	}

	// Duplicate username -> Conflict; duplicate email -> Conflict.
	if _, err := db.CreateUser(User{Username: "Alice", Role: "viewer"}); err == nil {
		t.Fatal("duplicate username accepted")
	} else if _, isConflict := err.(Conflict); !isConflict {
		t.Fatalf("duplicate username error is not Conflict: %v", err)
	}
	if _, err := db.CreateUser(User{Username: "bob", Email: "alice@example.test", Role: "viewer"}); err == nil {
		t.Fatal("duplicate email accepted")
	}
	if _, err := db.CreateUser(User{Username: "", Role: "viewer"}); err == nil {
		t.Fatal("empty username accepted")
	}

	// Mutations stamp updated_at and persist.
	u3, err := db.UpdateUser(u.ID, func(x *User) {
		x.DisplayName = "Alice A"
		x.Disabled = true
		x.TotpEnabled = true
		x.TotpSecretEnc = "v1:cipher"
	})
	if err != nil {
		t.Fatalf("UpdateUser: %v", err)
	}
	if u3.DisplayName != "Alice A" || !u3.Disabled || !u3.TotpEnabled || u3.TotpSecretEnc != "v1:cipher" {
		t.Fatalf("mutations not applied: %+v", u3)
	}
	if _, err := db.UpdateUser("usr_missing", func(x *User) {}); err == nil {
		t.Fatal("UpdateUser on a missing id succeeded")
	}

	// DeleteUser cascades sessions/secrets/memberships (tested below via
	// DeleteUser's own rows) and removes the user.
	if err := db.DeleteUser(u.ID); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	if _, ok := db.GetUser(u.ID); ok {
		t.Fatal("user still present after delete")
	}
}

func TestUsersOIDCBinding(t *testing.T) {
	db := newUsersTestDB(t)
	u, err := db.CreateUser(User{Username: "carol", Role: "member", OIDCSubject: "gh-1234", OIDCIssuer: "https://id.example.com"})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	got, ok := db.GetUserByOIDC("https://id.example.com", "gh-1234")
	if !ok || got.ID != u.ID {
		t.Fatalf("GetUserByOIDC failed: %+v", got)
	}
	if _, ok := db.GetUserByOIDC("https://other.example.com", "gh-1234"); ok {
		t.Fatal("issuer mismatch matched")
	}
	if _, ok := db.GetUserByOIDC("", ""); ok {
		t.Fatal("empty oidc binding matched")
	}
}

func TestAuthSessionsTokenHashLookupAndPruning(t *testing.T) {
	db := newUsersTestDB(t)
	u, err := db.CreateUser(User{Username: "dave", Role: "member"})
	if err != nil {
		t.Fatal(err)
	}

	rawToken := "raw-session-token-value"
	csrfTok := "csrf-token-value"
	exp := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	s, err := db.CreateAuthSession(AuthSession{
		UserID: u.ID, TokenHash: hashToken(rawToken), CSRFToken: csrfTok,
		ExpiresAt: exp, UserAgent: "test-agent", IPAddress: "192.0.2.1",
	})
	if err != nil {
		t.Fatalf("CreateAuthSession: %v", err)
	}
	// The raw token must never appear in the database.
	if strings.Contains(s.TokenHash, rawToken) {
		t.Fatal("raw token leaked into the session row")
	}

	// Token-hash lookup (login path) resolves the session.
	byToken, ok := db.GetAuthSessionByToken(hashToken(rawToken))
	if !ok || byToken.ID != s.ID || byToken.CSRFToken != csrfTok {
		t.Fatalf("GetAuthSessionByToken failed: %+v", byToken)
	}
	if _, ok := db.GetAuthSessionByToken(hashToken("other-token")); ok {
		t.Fatal("unknown token hash matched a session")
	}
	if err := db.TouchAuthSession(s.ID); err != nil {
		t.Fatalf("TouchAuthSession: %v", err)
	}
	if len(db.ListUserSessions(u.ID)) != 1 {
		t.Fatal("ListUserSessions count")
	}

	// Expired session pruning: an already-expired row is removed; the live one stays.
	expired, err := db.CreateAuthSession(AuthSession{
		UserID: u.ID, TokenHash: hashToken("expired-token"), CSRFToken: "x",
		ExpiresAt: time.Now().UTC().Add(-time.Minute).Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	n, err := db.PruneExpiredSessions()
	if err != nil {
		t.Fatalf("PruneExpiredSessions: %v", err)
	}
	if n != 1 {
		t.Fatalf("pruned %d rows, want 1", n)
	}
	if _, ok := db.GetAuthSessionByToken(hashToken("expired-token")); ok {
		t.Fatal("expired session survived pruning")
	}
	if _, ok := db.GetAuthSessionByToken(expired.TokenHash); ok {
		t.Fatal("pruned session still resolvable")
	}
	if _, ok := db.GetAuthSessionByToken(hashToken(rawToken)); !ok {
		t.Fatal("live session was pruned")
	}

	// DeleteAuthSession removes the live row.
	if err := db.DeleteAuthSession(s.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := db.GetAuthSessionByToken(hashToken(rawToken)); ok {
		t.Fatal("session survived delete")
	}

	// Concurrent token-hash lookups (race coverage) do not corrupt the row.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := db.CreateAuthSession(AuthSession{UserID: u.ID, TokenHash: hashToken("t" + time.Now().String()), CSRFToken: "c", ExpiresAt: exp})
			if err != nil {
				t.Errorf("concurrent CreateAuthSession: %v", err)
			}
		}()
	}
	wg.Wait()
}

func TestUserSecretsCRUD(t *testing.T) {
	db := newUsersTestDB(t)
	u, err := db.CreateUser(User{Username: "erin", Role: "member"})
	if err != nil {
		t.Fatal(err)
	}

	sec, err := db.PutUserSecret(u.ID, "totp", "primary", "v1:ciphertext-blob-1")
	if err != nil {
		t.Fatalf("PutUserSecret: %v", err)
	}
	if sec.ID == "" || sec.Ciphertext != "v1:ciphertext-blob-1" {
		t.Fatalf("bad secret row: %+v", sec)
	}
	got, ok := db.GetUserSecret(u.ID, "totp", "primary")
	if !ok || got.Ciphertext != "v1:ciphertext-blob-1" {
		t.Fatalf("GetUserSecret failed: %+v", got)
	}
	if _, ok := db.GetUserSecret(u.ID, "totp", "missing"); ok {
		t.Fatal("missing secret found")
	}

	// Same (scope,name) slot is replaced, keeping the same id.
	sec2, err := db.PutUserSecret(u.ID, "totp", "primary", "v1:ciphertext-blob-2")
	if err != nil {
		t.Fatalf("PutUserSecret replace: %v", err)
	}
	if sec2.ID != sec.ID {
		t.Fatal("replace minted a new id")
	}
	if got, _ := db.GetUserSecret(u.ID, "totp", "primary"); got.Ciphertext != "v1:ciphertext-blob-2" {
		t.Fatal("replace did not persist")
	}

	// A different scope is a different row.
	if _, err := db.PutUserSecret(u.ID, "smtp", "primary", "v1:other"); err != nil {
		t.Fatal(err)
	}

	okDel, err := db.DeleteUserSecret(u.ID, "totp", "primary")
	if err != nil || !okDel {
		t.Fatalf("DeleteUserSecret: %v %v", okDel, err)
	}
	if _, ok := db.GetUserSecret(u.ID, "totp", "primary"); ok {
		t.Fatal("secret survived delete")
	}
	if okDel, err := db.DeleteUserSecret(u.ID, "totp", "primary"); okDel || err != nil {
		t.Fatalf("deleting a missing secret: %v %v", okDel, err)
	}
	if _, err := db.PutUserSecret("", "scope", "name", "ct"); err == nil {
		t.Fatal("empty user_id accepted")
	}
}

func TestProjectMembersCRUD(t *testing.T) {
	db := newUsersTestDB(t)
	u, err := db.CreateUser(User{Username: "frank", Role: "member"})
	if err != nil {
		t.Fatal(err)
	}
	proj, err := db.CreateProject(Project{Path: t.TempDir(), DefaultModel: "m"})
	if err != nil {
		t.Fatal(err)
	}

	if err := db.AddProjectMember(proj.ID, u.ID, "member"); err != nil {
		t.Fatalf("AddProjectMember: %v", err)
	}
	m, ok := db.GetProjectMember(proj.ID, u.ID)
	if !ok || m.Role != "member" {
		t.Fatalf("GetProjectMember failed: %+v", ok)
	}
	// Idempotent role change.
	if err := db.AddProjectMember(proj.ID, u.ID, "viewer"); err != nil {
		t.Fatalf("AddProjectMember replace: %v", err)
	}
	m, _ = db.GetProjectMember(proj.ID, u.ID)
	if m.Role != "viewer" {
		t.Fatalf("role not replaced: %+v", m)
	}
	if len(db.ListProjectMembers(proj.ID)) != 1 {
		t.Fatal("ListProjectMembers count")
	}
	projects := db.ListUserProjects(u.ID)
	if len(projects) != 1 || projects[0] != proj.ID {
		t.Fatalf("ListUserProjects: %+v", projects)
	}

	okDel, err := db.RemoveProjectMember(proj.ID, u.ID)
	if err != nil || !okDel {
		t.Fatalf("RemoveProjectMember: %v %v", okDel, err)
	}
	if len(db.ListUserProjects(u.ID)) != 0 {
		t.Fatal("membership survived removal")
	}
	if okDel, err := db.RemoveProjectMember(proj.ID, u.ID); okDel || err != nil {
		t.Fatalf("removing a missing member: %v %v", okDel, err)
	}
	if err := db.AddProjectMember("", "", ""); err == nil {
		t.Fatal("empty AddProjectMember accepted")
	}
}

func TestDeleteUserCascadesAuthRows(t *testing.T) {
	db := newUsersTestDB(t)
	u, err := db.CreateUser(User{Username: "gina", Role: "member"})
	if err != nil {
		t.Fatal(err)
	}
	exp := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	if _, err := db.CreateAuthSession(AuthSession{UserID: u.ID, TokenHash: hashToken("tok"), CSRFToken: "c", ExpiresAt: exp}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.PutUserSecret(u.ID, "scope", "name", "ct"); err != nil {
		t.Fatal(err)
	}
	proj, err := db.CreateProject(Project{Path: t.TempDir(), DefaultModel: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AddProjectMember(proj.ID, u.ID, "member"); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteUser(u.ID); err != nil {
		t.Fatal(err)
	}
	if len(db.ListUserSessions(u.ID)) != 0 {
		t.Fatal("sessions survived user delete")
	}
	if _, ok := db.GetUserSecret(u.ID, "scope", "name"); ok {
		t.Fatal("secrets survived user delete")
	}
	if len(db.ListProjectMembers(proj.ID)) != 0 {
		t.Fatal("memberships survived user delete")
	}
}
