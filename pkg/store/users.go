package store

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// UsersSchemaDDL is the Wave 1D multi-user auth layout (v27): the users,
// auth_sessions, user_secrets, and project_members tables. Strictly additive
// (CREATE TABLE IF NOT EXISTS only), so a partial migration or downgrade test
// stays clean.
//
// D15 posture carried forward: no raw secret bytes ever enter state.sqlite —
// auth_sessions stores only SHA-256(session_token), and user_secrets stores
// only ciphertext sealed by the auth.SecretBox (a box key from the environment
// or keyfile, never the DB).
var UsersSchemaDDL = []string{
	`CREATE TABLE IF NOT EXISTS users (
  id              TEXT PRIMARY KEY,
  username        TEXT NOT NULL UNIQUE,
  email           TEXT NOT NULL DEFAULT '',
  display_name    TEXT NOT NULL DEFAULT '',
  role            TEXT NOT NULL DEFAULT 'viewer',
  password_hash   TEXT NOT NULL DEFAULT '',
  totp_secret_enc TEXT NOT NULL DEFAULT '',
  totp_enabled    INTEGER NOT NULL DEFAULT 0,
  oidc_subject    TEXT NOT NULL DEFAULT '',
  oidc_issuer     TEXT NOT NULL DEFAULT '',
  disabled        INTEGER NOT NULL DEFAULT 0,
  created_at      TEXT NOT NULL,
  updated_at      TEXT NOT NULL
)`,
	`CREATE INDEX IF NOT EXISTS idx_users_email ON users(email)`,
	`CREATE INDEX IF NOT EXISTS idx_users_oidc ON users(oidc_issuer, oidc_subject)`,
	`CREATE TABLE IF NOT EXISTS auth_sessions (
  id            TEXT PRIMARY KEY,
  user_id       TEXT NOT NULL,
  token_hash    TEXT NOT NULL,
  csrf_token    TEXT NOT NULL,
  expires_at    TEXT NOT NULL,
  last_seen_at  TEXT,
  user_agent    TEXT NOT NULL DEFAULT '',
  ip_addr       TEXT NOT NULL DEFAULT '',
  created_at    TEXT NOT NULL
)`,
	`CREATE INDEX IF NOT EXISTS idx_auth_sessions_user ON auth_sessions(user_id)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_auth_sessions_token ON auth_sessions(token_hash)`,
	`CREATE TABLE IF NOT EXISTS user_secrets (
  id           TEXT PRIMARY KEY,
  user_id      TEXT NOT NULL,
  scope        TEXT NOT NULL DEFAULT '',
  name         TEXT NOT NULL,
  ciphertext   TEXT NOT NULL,
  created_at   TEXT NOT NULL,
  updated_at   TEXT NOT NULL
)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_user_secrets_scope_name ON user_secrets(user_id, scope, name)`,
	`CREATE TABLE IF NOT EXISTS project_members (
  project_id  TEXT NOT NULL,
  user_id     TEXT NOT NULL,
  role        TEXT NOT NULL DEFAULT 'member',
  created_at  TEXT NOT NULL,
  PRIMARY KEY (project_id, user_id)
)`,
	`CREATE INDEX IF NOT EXISTS idx_project_members_user ON project_members(user_id)`,
}

// User is a server account. PasswordHash is the Argon2id PHC string ("" for a
// pure-SSO account). TotpSecretEnc is an auth.SecretBox-sealed TOTP secret —
// never the base32 plaintext. OIDCSubject/OIDCIssuer bind an SSO identity;
// both "" for a local-password account.
type User struct {
	ID            string `json:"id"`
	Username      string `json:"username"`
	Email         string `json:"email"`
	DisplayName   string `json:"display_name"`
	Role          string `json:"role"`
	PasswordHash  string `json:"-"`
	TotpSecretEnc string `json:"-"`
	TotpEnabled   bool   `json:"totp_enabled"`
	OIDCSubject   string `json:"oidc_subject"`
	OIDCIssuer    string `json:"oidc_issuer"`
	Disabled      bool   `json:"disabled"`
	CreatedAt     string `json:"created_at"`
	UpdatedAt     string `json:"updated_at"`
}

// AuthSession is a server-side session row. TokenHash is SHA-256 of the
// bearer/cookie token (hex); the raw token never touches the database.
type AuthSession struct {
	ID         string `json:"id"`
	UserID     string `json:"user_id"`
	TokenHash  string `json:"-"`
	CSRFToken  string `json:"csrf_token"`
	ExpiresAt  string `json:"expires_at"`
	LastSeenAt string `json:"last_seen_at,omitempty"`
	UserAgent  string `json:"user_agent"`
	IPAddress  string `json:"ip_addr"`
	CreatedAt  string `json:"created_at"`
}

// UserSecret is one per-user encrypted-at-rest secret (auth.SecretBox
// ciphertext in Ciphertext).
type UserSecret struct {
	ID         string `json:"id"`
	UserID     string `json:"user_id"`
	Scope      string `json:"scope"`
	Name       string `json:"name"`
	Ciphertext string `json:"-"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
}

// ProjectMember is a per-user project scoping row.
type ProjectMember struct {
	ProjectID string `json:"project_id"`
	UserID    string `json:"user_id"`
	Role      string `json:"role"`
	CreatedAt string `json:"created_at"`
}

const userCols = `id, username, email, display_name, role, password_hash, totp_secret_enc, totp_enabled, oidc_subject, oidc_issuer, disabled, created_at, updated_at`
const authSessionCols = `id, user_id, token_hash, csrf_token, expires_at, last_seen_at, user_agent, ip_addr, created_at`
const userSecretCols = `id, user_id, scope, name, ciphertext, created_at, updated_at`

func scanUser(row interface{ Scan(...any) error }) (User, error) {
	var u User
	var totpEnabled, disabled int
	err := row.Scan(&u.ID, &u.Username, &u.Email, &u.DisplayName, &u.Role, &u.PasswordHash,
		&u.TotpSecretEnc, &totpEnabled, &u.OIDCSubject, &u.OIDCIssuer, &disabled, &u.CreatedAt, &u.UpdatedAt)
	u.TotpEnabled = totpEnabled == 1
	u.Disabled = disabled == 1
	return u, err
}

func scanAuthSession(row interface{ Scan(...any) error }) (AuthSession, error) {
	var s AuthSession
	var lastSeen sql.NullString
	err := row.Scan(&s.ID, &s.UserID, &s.TokenHash, &s.CSRFToken, &s.ExpiresAt, &lastSeen,
		&s.UserAgent, &s.IPAddress, &s.CreatedAt)
	if lastSeen.Valid {
		s.LastSeenAt = lastSeen.String
	}
	return s, err
}

func scanUserSecret(row interface{ Scan(...any) error }) (UserSecret, error) {
	var s UserSecret
	err := row.Scan(&s.ID, &s.UserID, &s.Scope, &s.Name, &s.Ciphertext, &s.CreatedAt, &s.UpdatedAt)
	return s, err
}

func scanProjectMember(row interface{ Scan(...any) error }) (ProjectMember, error) {
	var m ProjectMember
	err := row.Scan(&m.ProjectID, &m.UserID, &m.Role, &m.CreatedAt)
	return m, err
}

// --- users CRUD -------------------------------------------------------------------

// validUserRoles is the closed set of roles a user row may carry. Anything
// else (empty, misspelled, or a typo like "Admin ") is rejected at write time
// instead of being stored as garbage that locks the account out.
var validUserRoles = map[string]bool{
	"owner":  true,
	"admin":  true,
	"member": true,
	"viewer": true,
}

// normalizeUserRole trims and lowercases a role and validates it against the
// closed set. Returns the canonical role or an error.
func normalizeUserRole(role string) (string, error) {
	r := strings.ToLower(strings.TrimSpace(role))
	if !validUserRoles[r] {
		return "", Conflict("invalid role " + role + " (want owner, admin, member, or viewer)")
	}
	return r, nil
}

// CreateUser inserts a new user. A duplicate username or email is a Conflict.
// The ID, CreatedAt, and UpdatedAt are server-assigned.
func (d *DB) CreateUser(u User) (User, error) {
	username := strings.TrimSpace(u.Username)
	if username == "" {
		return User{}, Conflict("username is required")
	}
	role, err := normalizeUserRole(u.Role)
	if err != nil {
		return User{}, err
	}
	u.Role = role
	u.Email = strings.TrimSpace(u.Email)
	var n int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM users WHERE username=? COLLATE NOCASE`, username).Scan(&n); err != nil {
		return User{}, Fault{Op: "create user", Err: err}
	}
	if n > 0 {
		return User{}, Conflict("username " + username + " is already taken")
	}
	if strings.TrimSpace(u.Email) != "" {
		if err := d.db.QueryRow(`SELECT COUNT(*) FROM users WHERE email=? AND email <> '' COLLATE NOCASE`, strings.TrimSpace(u.Email)).Scan(&n); err != nil {
			return User{}, Fault{Op: "create user", Err: err}
		}
		if n > 0 {
			return User{}, Conflict("email " + u.Email + " is already registered")
		}
	}
	id, err := d.nextID("usr")
	if err != nil {
		return User{}, err
	}
	u.ID = id
	u.Username = username
	u.CreatedAt = now()
	u.UpdatedAt = u.CreatedAt
	_, err = d.db.Exec(`INSERT INTO users(`+userCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		u.ID, u.Username, u.Email, u.DisplayName, u.Role, u.PasswordHash, u.TotpSecretEnc,
		boolInt(u.TotpEnabled), u.OIDCSubject, u.OIDCIssuer, boolInt(u.Disabled), u.CreatedAt, u.UpdatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return User{}, Conflict("username " + username + " is already taken")
		}
		return User{}, Fault{Op: "create user", Err: err}
	}
	return u, nil
}

// GetUser returns one user by id.
func (d *DB) GetUser(id string) (User, bool) {
	row := d.db.QueryRow(`SELECT `+userCols+` FROM users WHERE id=?`, id)
	u, err := scanUser(row)
	if err == sql.ErrNoRows {
		return User{}, false
	}
	if err != nil {
		panic(Fault{Op: "get user", Err: err})
	}
	return u, true
}

// GetUserByUsername returns one user by unique username (case-insensitive).
func (d *DB) GetUserByUsername(username string) (User, bool) {
	row := d.db.QueryRow(`SELECT `+userCols+` FROM users WHERE username=? COLLATE NOCASE`, username)
	u, err := scanUser(row)
	if err == sql.ErrNoRows {
		return User{}, false
	}
	if err != nil {
		panic(Fault{Op: "get user by username", Err: err})
	}
	return u, true
}

// GetUserByOIDC binds an SSO identity to a local user (both issuer and sub
// must match; rows with an empty oidc_issuer never match).
func (d *DB) GetUserByOIDC(issuer, subject string) (User, bool) {
	if issuer == "" || subject == "" {
		return User{}, false
	}
	row := d.db.QueryRow(`SELECT `+userCols+` FROM users WHERE oidc_issuer=? AND oidc_subject=?`, issuer, subject)
	u, err := scanUser(row)
	if err == sql.ErrNoRows {
		return User{}, false
	}
	if err != nil {
		panic(Fault{Op: "get user by oidc", Err: err})
	}
	return u, true
}

// ListUsers returns every user in creation order.
func (d *DB) ListUsers() []User {
	rows, err := d.db.Query(`SELECT ` + userCols + ` FROM users ORDER BY created_at, id`)
	if err != nil {
		panic(Fault{Op: "list users", Err: err})
	}
	defer rows.Close()
	out := []User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			panic(Fault{Op: "list users", Err: err})
		}
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list users", Err: err})
	}
	return out
}

// UpdateUser applies the mutable profile fields (display name, email, role,
// password hash, TOTP binding, OIDC binding, disabled) and stamps updated_at.
func (d *DB) UpdateUser(id string, mutate func(*User)) (User, error) {
	u, ok := d.GetUser(id)
	if !ok {
		return User{}, Fault{Op: "update user", Err: sql.ErrNoRows}
	}
	mutate(&u)
	// Normalize and validate the mutated role/email the same way CreateUser
	// does: garbage roles ("ADMIN ", "", "superuser") must never reach the
	// row, or the account is locked out with no way back through RBAC.
	role, err := normalizeUserRole(u.Role)
	if err != nil {
		return User{}, err
	}
	u.Role = role
	u.Email = strings.TrimSpace(u.Email)
	u.UpdatedAt = now()
	_, err = d.db.Exec(`UPDATE users SET username=?, email=?, display_name=?, role=?, password_hash=?, totp_secret_enc=?, totp_enabled=?, oidc_subject=?, oidc_issuer=?, disabled=?, updated_at=? WHERE id=?`,
		u.Username, u.Email, u.DisplayName, u.Role, u.PasswordHash, u.TotpSecretEnc, boolInt(u.TotpEnabled),
		u.OIDCSubject, u.OIDCIssuer, boolInt(u.Disabled), u.UpdatedAt, u.ID)
	if err != nil {
		if isUniqueViolation(err) {
			return User{}, Conflict("username or email already taken")
		}
		return User{}, Fault{Op: "update user", Err: err}
	}
	return u, nil
}

// DeleteUser hard-deletes a user row plus its sessions, secrets, and
// memberships in a single SQLite transaction: a mid-delete failure rolls the
// whole delete back, so a user can never be orphaned from (or leave behind)
// stale auth_sessions / user_secrets rows.
func (d *DB) DeleteUser(id string) error {
	tx, err := d.db.BeginTx(context.Background(), nil)
	if err != nil {
		return Fault{Op: "begin delete user", Err: err}
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	if _, err := tx.Exec(`DELETE FROM auth_sessions WHERE user_id=?`, id); err != nil {
		return Fault{Op: "delete user sessions", Err: err}
	}
	if _, err := tx.Exec(`DELETE FROM user_secrets WHERE user_id=?`, id); err != nil {
		return Fault{Op: "delete user secrets", Err: err}
	}
	if _, err := tx.Exec(`DELETE FROM project_members WHERE user_id=?`, id); err != nil {
		return Fault{Op: "delete user memberships", Err: err}
	}
	if _, err := tx.Exec(`DELETE FROM users WHERE id=?`, id); err != nil {
		return Fault{Op: "delete user", Err: err}
	}
	if err := tx.Commit(); err != nil {
		return Fault{Op: "commit delete user", Err: err}
	}
	return nil
}

// --- auth sessions -------------------------------------------------------------------

// CreateAuthSession inserts a session row. TokenHash must already be
// SHA-256(token); the raw token is never stored. The user_id must exist and
// the existence check plus insert run in ONE transaction, so a concurrent
// DeleteUser cannot leave an orphaned live session behind.
func (d *DB) CreateAuthSession(s AuthSession) (AuthSession, error) {
	id, err := d.nextID("as")
	if err != nil {
		return AuthSession{}, err
	}
	s.ID = id
	s.CreatedAt = now()
	if s.ExpiresAt == "" {
		return AuthSession{}, Fault{Op: "create auth session", Err: sql.ErrNoRows}
	}
	tx, err := d.db.BeginTx(context.Background(), nil)
	if err != nil {
		return AuthSession{}, Fault{Op: "begin create auth session", Err: err}
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM users WHERE id=?`, s.UserID).Scan(&n); err != nil {
		return AuthSession{}, Fault{Op: "check session user", Err: err}
	}
	if n == 0 {
		return AuthSession{}, Conflict("user " + s.UserID + " does not exist")
	}
	_, err = tx.Exec(`INSERT INTO auth_sessions(`+authSessionCols+`) VALUES(?,?,?,?,?,?,?,?,?)`,
		s.ID, s.UserID, s.TokenHash, s.CSRFToken, s.ExpiresAt, nullStr(strPtr(s.LastSeenAt)),
		s.UserAgent, s.IPAddress, s.CreatedAt)
	if err != nil {
		return AuthSession{}, Fault{Op: "create auth session", Err: err}
	}
	if err := tx.Commit(); err != nil {
		return AuthSession{}, Fault{Op: "commit create auth session", Err: err}
	}
	return s, nil
}

// GetAuthSessionByToken looks a session up by its SHA-256 token hash (the
// login path: the server hashes the presented bearer token and matches).
func (d *DB) GetAuthSessionByToken(tokenHash string) (AuthSession, bool) {
	row := d.db.QueryRow(`SELECT `+authSessionCols+` FROM auth_sessions WHERE token_hash=?`, tokenHash)
	s, err := scanAuthSession(row)
	if err == sql.ErrNoRows {
		return AuthSession{}, false
	}
	if err != nil {
		panic(Fault{Op: "get auth session by token", Err: err})
	}
	return s, true
}

// TouchAuthSession stamps last_seen_at on a session.
func (d *DB) TouchAuthSession(id string) error {
	_, err := d.db.Exec(`UPDATE auth_sessions SET last_seen_at=? WHERE id=?`, now(), id)
	return err
}

// DeleteAuthSession removes one session (logout).
func (d *DB) DeleteAuthSession(id string) error {
	_, err := d.db.Exec(`DELETE FROM auth_sessions WHERE id=?`, id)
	return err
}

// ListUserSessions returns a user's live sessions (expired ones are pruned by
// PruneExpiredSessions, not filtered here).
func (d *DB) ListUserSessions(userID string) []AuthSession {
	rows, err := d.db.Query(`SELECT `+authSessionCols+` FROM auth_sessions WHERE user_id=? ORDER BY created_at, id`, userID)
	if err != nil {
		panic(Fault{Op: "list user sessions", Err: err})
	}
	defer rows.Close()
	out := []AuthSession{}
	for rows.Next() {
		s, err := scanAuthSession(rows)
		if err != nil {
			panic(Fault{Op: "list user sessions", Err: err})
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list user sessions", Err: err})
	}
	return out
}

// PruneExpiredSessions deletes every session whose expires_at is at or before
// now and returns how many rows were removed.
func (d *DB) PruneExpiredSessions() (int64, error) {
	res, err := d.db.Exec(`DELETE FROM auth_sessions WHERE expires_at <= ?`, now())
	if err != nil {
		return 0, Fault{Op: "prune sessions", Err: err}
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, Fault{Op: "prune sessions", Err: err}
	}
	return n, nil
}

// --- user secrets -------------------------------------------------------------------

// PutUserSecret inserts or replaces the user's secret in a (scope, name)
// slot. Ciphertext must be an auth.SecretBox blob, never plaintext.
func (d *DB) PutUserSecret(userID, scope, name, ciphertext string) (UserSecret, error) {
	if userID == "" || name == "" {
		return UserSecret{}, Conflict("user_id and name are required")
	}
	var existing UserSecret
	var n int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM user_secrets WHERE user_id=? AND scope=? AND name=?`, userID, scope, name).Scan(&n); err != nil {
		return UserSecret{}, Fault{Op: "put user secret", Err: err}
	}
	ts := now()
	if n > 0 {
		if err := d.db.QueryRow(`SELECT `+userSecretCols+` FROM user_secrets WHERE user_id=? AND scope=? AND name=?`, userID, scope, name).Scan(
			&existing.ID, &existing.UserID, &existing.Scope, &existing.Name, &existing.Ciphertext, &existing.CreatedAt, &existing.UpdatedAt); err != nil {
			return UserSecret{}, Fault{Op: "put user secret", Err: err}
		}
		_, err := d.db.Exec(`UPDATE user_secrets SET ciphertext=?, updated_at=? WHERE id=?`, ciphertext, ts, existing.ID)
		if err != nil {
			return UserSecret{}, Fault{Op: "put user secret", Err: err}
		}
		existing.Ciphertext = ciphertext
		existing.UpdatedAt = ts
		return existing, nil
	}
	id, err := d.nextID("usec")
	if err != nil {
		return UserSecret{}, err
	}
	_, err = d.db.Exec(`INSERT INTO user_secrets(`+userSecretCols+`) VALUES(?,?,?,?,?,?,?)`,
		id, userID, scope, name, ciphertext, ts, ts)
	if err != nil {
		if isUniqueViolation(err) {
			return UserSecret{}, Conflict("secret " + scope + "/" + name + " already exists")
		}
		return UserSecret{}, Fault{Op: "put user secret", Err: err}
	}
	return UserSecret{ID: id, UserID: userID, Scope: scope, Name: name, Ciphertext: ciphertext, CreatedAt: ts, UpdatedAt: ts}, nil
}

// GetUserSecret fetches one secret by (user, scope, name).
func (d *DB) GetUserSecret(userID, scope, name string) (UserSecret, bool) {
	row := d.db.QueryRow(`SELECT `+userSecretCols+` FROM user_secrets WHERE user_id=? AND scope=? AND name=?`, userID, scope, name)
	s, err := scanUserSecret(row)
	if err == sql.ErrNoRows {
		return UserSecret{}, false
	}
	if err != nil {
		panic(Fault{Op: "get user secret", Err: err})
	}
	return s, true
}

// DeleteUserSecret removes one secret; ok reports whether a row existed.
func (d *DB) DeleteUserSecret(userID, scope, name string) (bool, error) {
	res, err := d.db.Exec(`DELETE FROM user_secrets WHERE user_id=? AND scope=? AND name=?`, userID, scope, name)
	if err != nil {
		return false, Fault{Op: "delete user secret", Err: err}
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, Fault{Op: "delete user secret", Err: err}
	}
	return n > 0, nil
}

// --- project members -------------------------------------------------------------------

// AddProjectMember grants a user a role on a project (idempotent replace).
func (d *DB) AddProjectMember(projectID, userID, role string) error {
	if projectID == "" || userID == "" || role == "" {
		return Conflict("project_id, user_id, and role are required")
	}
	_, err := d.db.Exec(`INSERT INTO project_members(project_id,user_id,role,created_at) VALUES(?,?,?,?)
ON CONFLICT(project_id,user_id) DO UPDATE SET role=excluded.role`,
		projectID, userID, role, now())
	if err != nil {
		return Fault{Op: "add project member", Err: err}
	}
	return nil
}

// RemoveProjectMember revokes a user's project membership; ok reports whether
// a row existed.
func (d *DB) RemoveProjectMember(projectID, userID string) (bool, error) {
	res, err := d.db.Exec(`DELETE FROM project_members WHERE project_id=? AND user_id=?`, projectID, userID)
	if err != nil {
		return false, Fault{Op: "remove project member", Err: err}
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, Fault{Op: "remove project member", Err: err}
	}
	return n > 0, nil
}

// GetProjectMember returns one membership row.
func (d *DB) GetProjectMember(projectID, userID string) (ProjectMember, bool) {
	row := d.db.QueryRow(`SELECT project_id, user_id, role, created_at FROM project_members WHERE project_id=? AND user_id=?`, projectID, userID)
	m, err := scanProjectMember(row)
	if err == sql.ErrNoRows {
		return ProjectMember{}, false
	}
	if err != nil {
		panic(Fault{Op: "get project member", Err: err})
	}
	return m, true
}

// ListProjectMembers returns a project's membership in creation order.
func (d *DB) ListProjectMembers(projectID string) []ProjectMember {
	rows, err := d.db.Query(`SELECT project_id, user_id, role, created_at FROM project_members WHERE project_id=? ORDER BY created_at, user_id`, projectID)
	if err != nil {
		panic(Fault{Op: "list project members", Err: err})
	}
	defer rows.Close()
	out := []ProjectMember{}
	for rows.Next() {
		m, err := scanProjectMember(rows)
		if err != nil {
			panic(Fault{Op: "list project members", Err: err})
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list project members", Err: err})
	}
	return out
}

// ListUserProjects returns the project ids a user is a member of.
func (d *DB) ListUserProjects(userID string) []string {
	rows, err := d.db.Query(`SELECT project_id FROM project_members WHERE user_id=? ORDER BY project_id`, userID)
	if err != nil {
		panic(Fault{Op: "list user projects", Err: err})
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			panic(Fault{Op: "list user projects", Err: err})
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list user projects", Err: err})
	}
	return out
}

// sessionExpiryAt formats a duration from now as the session expiry column.
func sessionExpiryAt(d time.Duration) string {
	return time.Now().UTC().Add(d).Format(time.RFC3339)
}
