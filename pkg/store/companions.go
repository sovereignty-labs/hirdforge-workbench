// Linked companion repositories (schema v15):
//   - project_companions: project-level companion links (e.g., oba -> infra-deploy, rw|ro)
//   - thread_companions: materialized per-thread companion worktrees owned by a thread
package store

import (
	"database/sql"
	"strings"
	"time"
)

const (
	CompanionAccessRW = "rw"
	CompanionAccessRO = "ro"
)

// ProjectCompanion links another Workbench project as a companion repo on a
// primary project. Name, Path, and RepoURL are derived at read time from the
// companion project row.
type ProjectCompanion struct {
	ProjectID          string  `json:"project_id"`
	CompanionProjectID string  `json:"companion_project_id"`
	Name               string  `json:"name,omitempty"`
	Path               string  `json:"path,omitempty"`
	RepoURL            *string `json:"repo_url,omitempty"`
	GitRemoteURL       string  `json:"git_remote_url,omitempty"`
	Access             string  `json:"access"` // "rw" | "ro"
	CreatedAt          string  `json:"created_at"`
}

// ThreadCompanion records a per-thread companion worktree materialized for a
// thread (branch wb/<companionProjectID>/<threadID>).
type ThreadCompanion struct {
	ThreadID           string `json:"thread_id"`
	CompanionProjectID string `json:"companion_project_id"`
	Name               string `json:"name"`
	Access             string `json:"access"` // "rw" | "ro"
	Branch             string `json:"branch"`
	BaseBranch         string `json:"base_branch"`
	WorktreePath       string `json:"worktree_path"`
	CreatedAt          string `json:"created_at"`
}

// ValidCompanionAccess reports whether access is a supported companion mode.
func ValidCompanionAccess(access string) bool {
	return access == CompanionAccessRW || access == CompanionAccessRO
}

// SetProjectCompanion links companionProjectID onto projectID or updates its
// access mode if already linked.
func (d *DB) SetProjectCompanion(c ProjectCompanion) (ProjectCompanion, error) {
	if c.Access == "" {
		c.Access = CompanionAccessRW
	}
	if !ValidCompanionAccess(c.Access) {
		return ProjectCompanion{}, Conflict("invalid companion access mode: " + c.Access)
	}
	if strings.TrimSpace(c.ProjectID) == "" || strings.TrimSpace(c.CompanionProjectID) == "" {
		return ProjectCompanion{}, Conflict("project_id and companion_project_id are required")
	}
	if c.ProjectID == c.CompanionProjectID {
		return ProjectCompanion{}, Conflict("a project cannot be linked to itself")
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if c.CreatedAt == "" {
		c.CreatedAt = now
	}
	_, err := d.db.Exec(
		`INSERT INTO project_companions (project_id, companion_project_id, access, created_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(project_id, companion_project_id) DO UPDATE SET access = excluded.access`,
		c.ProjectID, c.CompanionProjectID, c.Access, c.CreatedAt,
	)
	if err != nil {
		return ProjectCompanion{}, Fault{Op: "set project companion", Err: err}
	}
	// Reload created_at in case of conflict update so timestamps stay stable.
	var storedCreatedAt string
	if err := d.db.QueryRow(
		`SELECT created_at FROM project_companions WHERE project_id = ? AND companion_project_id = ?`,
		c.ProjectID, c.CompanionProjectID,
	).Scan(&storedCreatedAt); err == nil && storedCreatedAt != "" {
		c.CreatedAt = storedCreatedAt
	}
	return c, nil
}

// RemoveProjectCompanion removes a project-level companion link.
func (d *DB) RemoveProjectCompanion(projectID, companionProjectID string) error {
	res, err := d.db.Exec(
		`DELETE FROM project_companions WHERE project_id = ? AND companion_project_id = ?`,
		projectID, companionProjectID,
	)
	if err != nil {
		return Fault{Op: "remove project companion", Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("companion link " + companionProjectID + " on project " + projectID)
	}
	return nil
}

// ListProjectCompanions returns all companion links configured on projectID in
// creation order.
func (d *DB) ListProjectCompanions(projectID string) []ProjectCompanion {
	rows, err := d.db.Query(
		`SELECT project_id, companion_project_id, access, created_at
		 FROM project_companions
		 WHERE project_id = ?
		 ORDER BY created_at ASC, companion_project_id ASC`,
		projectID,
	)
	if err != nil {
		panic(Fault{Op: "list project companions", Err: err})
	}
	defer rows.Close()
	out := []ProjectCompanion{}
	for rows.Next() {
		var c ProjectCompanion
		if err := rows.Scan(&c.ProjectID, &c.CompanionProjectID, &c.Access, &c.CreatedAt); err != nil {
			panic(Fault{Op: "scan project companion", Err: err})
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list project companions", Err: err})
	}
	return out
}

// UpsertThreadCompanion records or updates a materialized companion worktree on
// a thread.
func (d *DB) UpsertThreadCompanion(c ThreadCompanion) (ThreadCompanion, error) {
	if c.Access == "" {
		c.Access = CompanionAccessRW
	}
	if !ValidCompanionAccess(c.Access) {
		return ThreadCompanion{}, Conflict("invalid companion access mode: " + c.Access)
	}
	if c.CreatedAt == "" {
		c.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	_, err := d.db.Exec(
		`INSERT INTO thread_companions (
			thread_id, companion_project_id, name, access, branch, base_branch, worktree_path, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(thread_id, companion_project_id) DO UPDATE SET
			name = excluded.name,
			access = excluded.access,
			branch = excluded.branch,
			base_branch = excluded.base_branch,
			worktree_path = excluded.worktree_path`,
		c.ThreadID, c.CompanionProjectID, c.Name, c.Access, c.Branch, c.BaseBranch, c.WorktreePath, c.CreatedAt,
	)
	if err != nil {
		return ThreadCompanion{}, Fault{Op: "upsert thread companion", Err: err}
	}
	if existing, ok := d.GetThreadCompanion(c.ThreadID, c.CompanionProjectID); ok {
		return existing, nil
	}
	return c, nil
}

// GetThreadCompanion returns one materialized companion on a thread.
func (d *DB) GetThreadCompanion(threadID, companionProjectID string) (ThreadCompanion, bool) {
	var c ThreadCompanion
	err := d.db.QueryRow(
		`SELECT thread_id, companion_project_id, name, access, branch, base_branch, worktree_path, created_at
		 FROM thread_companions
		 WHERE thread_id = ? AND companion_project_id = ?`,
		threadID, companionProjectID,
	).Scan(&c.ThreadID, &c.CompanionProjectID, &c.Name, &c.Access, &c.Branch, &c.BaseBranch, &c.WorktreePath, &c.CreatedAt)
	if err == sql.ErrNoRows {
		return ThreadCompanion{}, false
	}
	if err != nil {
		panic(Fault{Op: "get thread companion", Err: err})
	}
	return c, true
}

// RemoveThreadCompanion deletes one companion row for a thread.
func (d *DB) RemoveThreadCompanion(threadID, companionProjectID string) error {
	res, err := d.db.Exec(
		`DELETE FROM thread_companions WHERE thread_id = ? AND companion_project_id = ?`,
		threadID, companionProjectID,
	)
	if err != nil {
		return Fault{Op: "remove thread companion", Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("companion " + companionProjectID + " on thread " + threadID)
	}
	return nil
}

// ListThreadCompanions returns all materialized companions for a thread in
// creation order.
func (d *DB) ListThreadCompanions(threadID string) []ThreadCompanion {
	rows, err := d.db.Query(
		`SELECT thread_id, companion_project_id, name, access, branch, base_branch, worktree_path, created_at
		 FROM thread_companions
		 WHERE thread_id = ?
		 ORDER BY created_at ASC, companion_project_id ASC`,
		threadID,
	)
	if err != nil {
		panic(Fault{Op: "list thread companions", Err: err})
	}
	defer rows.Close()
	out := []ThreadCompanion{}
	for rows.Next() {
		var c ThreadCompanion
		if err := rows.Scan(&c.ThreadID, &c.CompanionProjectID, &c.Name, &c.Access, &c.Branch, &c.BaseBranch, &c.WorktreePath, &c.CreatedAt); err != nil {
			panic(Fault{Op: "scan thread companion", Err: err})
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list thread companions", Err: err})
	}
	return out
}

// HasLiveCompanionWorktree reports whether (<companionProjectID>/<threadID>)
// belongs to a live (non-archived) thread's materialized companion worktree.
// Used by the startup orphan worktree scanner so companion worktrees are not
// flagged as orphans.
func (d *DB) HasLiveCompanionWorktree(companionProjectID, threadID string) bool {
	var n int
	err := d.db.QueryRow(
		`SELECT COUNT(*)
		 FROM thread_companions tc
		 JOIN threads t ON t.id = tc.thread_id
		 WHERE tc.companion_project_id = ? AND tc.thread_id = ? AND t.archived_at IS NULL`,
		companionProjectID, threadID,
	).Scan(&n)
	if err != nil {
		panic(Fault{Op: "check live companion worktree", Err: err})
	}
	return n > 0
}

// ListThreadCompanionsBatch returns materialized companions for multiple threads
// in chunked queries. Preserves exact ordering of ListThreadCompanions
// (ORDER BY created_at ASC, companion_project_id ASC).
func (d *DB) ListThreadCompanionsBatch(threadIDs []string) map[string][]ThreadCompanion {
	out := map[string][]ThreadCompanion{}
	seen := make(map[string]struct{}, len(threadIDs))
	unique := make([]string, 0, len(threadIDs))
	for _, tid := range threadIDs {
		if tid == "" {
			continue
		}
		if _, ok := seen[tid]; ok {
			continue
		}
		seen[tid] = struct{}{}
		unique = append(unique, tid)
	}
	if len(unique) == 0 {
		return out
	}
	const batchSize = 400
	for i := 0; i < len(unique); i += batchSize {
		end := i + batchSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[i:end]
		args := make([]any, len(chunk))
		for j, tid := range chunk {
			args[j] = tid
		}
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		rows, err := d.db.Query(
			`SELECT thread_id, companion_project_id, name, access, branch, base_branch, worktree_path, created_at
			 FROM thread_companions
			 WHERE thread_id IN (`+placeholders+`)
			 ORDER BY thread_id ASC, created_at ASC, companion_project_id ASC`,
			args...,
		)
		if err != nil {
			panic(Fault{Op: "list thread companions batch", Err: err})
		}
		for rows.Next() {
			var c ThreadCompanion
			if err := rows.Scan(&c.ThreadID, &c.CompanionProjectID, &c.Name, &c.Access, &c.Branch, &c.BaseBranch, &c.WorktreePath, &c.CreatedAt); err != nil {
				rows.Close()
				panic(Fault{Op: "scan thread companion batch", Err: err})
			}
			out[c.ThreadID] = append(out[c.ThreadID], c)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			panic(Fault{Op: "list thread companions batch", Err: err})
		}
	}
	return out
}
