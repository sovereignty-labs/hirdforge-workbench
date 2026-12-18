package store

import (
	"strings"
	"testing"
	"time"
)

// --- P0-1 / P2-7: role normalization and validation -------------------------------

func TestCreateUserNormalizesAndValidatesRole(t *testing.T) {
	db := newUsersTestDB(t)

	// Mixed case + surrounding whitespace normalizes instead of being stored.
	u, err := db.CreateUser(User{Username: "role-check", Role: "  AdMiN  ", Email: " role@example.com "})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if u.Role != "admin" {
		t.Fatalf("role not normalized: %q", u.Role)
	}
	if u.Email != "role@example.com" {
		t.Fatalf("email not trimmed: %q", u.Email)
	}

	// Every valid role round-trips (case-insensitively).
	for i, role := range []string{"Owner", "admin", " member ", "viewer"} {
		_, err := db.CreateUser(User{Username: "valid-role-" + string(rune('a'+i)), Role: role})
		if err != nil {
			t.Fatalf("valid role %q rejected: %v", role, err)
		}
	}

	// Garbage roles are rejected instead of stored (which would lock the
	// account out through RBAC).
	for _, role := range []string{"", "  ", "superuser", "root", "owner2"} {
		_, err := db.CreateUser(User{Username: "bad-role-" + strings.ReplaceAll(role, " ", "_"), Role: role})
		if err == nil {
			t.Fatalf("accepted garbage role %q", role)
		}
	}
}

func TestUpdateUserValidatesRole(t *testing.T) {
	db := newUsersTestDB(t)
	u, err := db.CreateUser(User{Username: "upd-role", Role: "member"})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// Normalizing mutation works.
	upd, err := db.UpdateUser(u.ID, func(x *User) { x.Role = "  Owner " })
	if err != nil {
		t.Fatalf("UpdateUser: %v", err)
	}
	if upd.Role != "owner" {
		t.Fatalf("role not normalized: %q", upd.Role)
	}

	// Garbage role mutations are refused and leave the row untouched.
	_, err = db.UpdateUser(u.ID, func(x *User) { x.Role = "superuser" })
	if err == nil {
		t.Fatal("UpdateUser accepted garbage role")
	}
	got, ok := db.GetUser(u.ID)
	if !ok {
		t.Fatal("user vanished after failed update")
	}
	if got.Role != "owner" {
		t.Fatalf("failed update mutated role to %q", got.Role)
	}
}

// --- P1-6: no orphaned sessions from a missing user --------------------------------

func TestCreateAuthSessionRequiresExistingUser(t *testing.T) {
	db := newUsersTestDB(t)

	// Unknown user: refused.
	_, err := db.CreateAuthSession(AuthSession{
		UserID:    "usr_does-not-exist",
		TokenHash: hashToken("synthetic"),
		CSRFToken: "c",
		ExpiresAt: time.Now().Add(time.Hour).Format(time.RFC3339),
	})
	if err == nil {
		t.Fatal("session created for missing user")
	}

	// Session for a real user succeeds, and DeleteUser removes it with the
	// row (no orphaned live session).
	u, err := db.CreateUser(User{Username: "sess-user", Role: "member"})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if _, err := db.CreateAuthSession(AuthSession{
		UserID:    u.ID,
		TokenHash: hashToken("synthetic"),
		CSRFToken: "c",
		ExpiresAt: time.Now().Add(time.Hour).Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("CreateAuthSession: %v", err)
	}
	if err := db.DeleteUser(u.ID); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	if _, ok := db.GetAuthSessionByToken(hashToken("synthetic")); ok {
		t.Fatal("orphaned session survived DeleteUser")
	}
}
