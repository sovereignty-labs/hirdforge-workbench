package store

import (
	"database/sql"
	"fmt"
	"strings"
)

// PR watch and wake states (D42, P12 §2).
const (
	PRWatchUnwatched = "unwatched"
	PRWatchWatching  = "watching"
	PRWatchSettled   = "settled"

	PRWakePending    = "pending"
	PRWakeDispatched = "dispatched"
	PRWakeFailed     = "failed"

	AttentionInbox    = "inbox"
	AttentionWatching = "watching"
)

// ThreadPullRequest is one PR linked to a thread (D42, P12 §3.1).
type ThreadPullRequest struct {
	ID                string  `json:"id"`
	ThreadID          string  `json:"thread_id"`
	RepoURL           string  `json:"repo_url"`
	Number            int     `json:"number"`
	WebURL            string  `json:"web_url"`
	Title             string  `json:"title"`
	Author            string  `json:"author"`
	HeadRef           string  `json:"head_ref"`
	BaseRef           string  `json:"base_ref"`
	WatchState        string  `json:"watch_state"`
	PRState           string  `json:"pr_state"`
	Merged            bool    `json:"merged"`
	Mergeable         *bool   `json:"mergeable"`
	HeadSHA           string  `json:"head_sha"`
	CIState           string  `json:"ci_state"`
	LastCommentID     int64   `json:"last_comment_id"`
	LastReviewID      int64   `json:"last_review_id"`
	CommentCount      int     `json:"comment_count"`
	WatchedAt         *string `json:"watched_at,omitempty"`
	LastPolledAt      *string `json:"last_polled_at,omitempty"`
	NextPollAt        *string `json:"next_poll_at,omitempty"`
	LastWakeAt        *string `json:"last_wake_at,omitempty"`
	LastPollError     *string `json:"last_poll_error,omitempty"`
	ConsecutiveErrors int     `json:"consecutive_errors"`
	Escalated         bool    `json:"escalated"`
	CreatedAt         string  `json:"created_at"`
	UpdatedAt         string  `json:"updated_at"`
}

// PRWake is one durable, idempotent wake emitted by the PR poller (D42, P12 §3.2).
type PRWake struct {
	ID           string  `json:"id"`
	PRLinkID     string  `json:"pr_link_id"`
	ThreadID     string  `json:"thread_id"`
	DedupeKey    string  `json:"dedupe_key"`
	TriggersJSON string  `json:"triggers_json"`
	Summary      string  `json:"summary"`
	State        string  `json:"state"`
	TurnID       *string `json:"turn_id,omitempty"`
	Error        *string `json:"error,omitempty"`
	CreatedAt    string  `json:"created_at"`
	DispatchedAt *string `json:"dispatched_at,omitempty"`
}

// PRSnapshotPatch carries the snapshot fields written to thread_pull_requests
// on link refresh, watch baseline, or poll commit.
type PRSnapshotPatch struct {
	WebURL        string
	Title         string
	Author        string
	HeadRef       string
	BaseRef       string
	PRState       string
	Merged        bool
	Mergeable     *bool
	HeadSHA       string
	CIState       string
	LastCommentID int64
	LastReviewID  int64
	CommentCount  int
}

const threadPRCols = `id, thread_id, repo_url, number, web_url, title, author, head_ref, base_ref,
	watch_state, pr_state, merged, mergeable, head_sha, ci_state,
	last_comment_id, last_review_id, comment_count,
	watched_at, last_polled_at, next_poll_at, last_wake_at,
	last_poll_error, consecutive_errors, escalated, created_at, updated_at`

func scanThreadPR(sc interface{ Scan(...any) error }) (ThreadPullRequest, error) {
	var pr ThreadPullRequest
	var merged, escalated int
	var mergeable sql.NullInt64
	var watchedAt, lastPolledAt, nextPollAt, lastWakeAt, lastPollErr sql.NullString
	if err := sc.Scan(
		&pr.ID, &pr.ThreadID, &pr.RepoURL, &pr.Number, &pr.WebURL, &pr.Title, &pr.Author, &pr.HeadRef, &pr.BaseRef,
		&pr.WatchState, &pr.PRState, &merged, &mergeable, &pr.HeadSHA, &pr.CIState,
		&pr.LastCommentID, &pr.LastReviewID, &pr.CommentCount,
		&watchedAt, &lastPolledAt, &nextPollAt, &lastWakeAt,
		&lastPollErr, &pr.ConsecutiveErrors, &escalated, &pr.CreatedAt, &pr.UpdatedAt,
	); err != nil {
		return ThreadPullRequest{}, err
	}
	pr.Merged = merged != 0
	pr.Escalated = escalated != 0
	if mergeable.Valid {
		b := mergeable.Int64 != 0
		pr.Mergeable = &b
	}
	pr.WatchedAt = nullStrPtr(watchedAt)
	pr.LastPolledAt = nullStrPtr(lastPolledAt)
	pr.NextPollAt = nullStrPtr(nextPollAt)
	pr.LastWakeAt = nullStrPtr(lastWakeAt)
	pr.LastPollError = nullStrPtr(lastPollErr)
	return pr, nil
}

const prWakeCols = `id, pr_link_id, thread_id, dedupe_key, triggers_json, summary, state, turn_id, error, created_at, dispatched_at`

func scanPRWake(sc interface{ Scan(...any) error }) (PRWake, error) {
	var w PRWake
	var turnID, errStr, dispatchedAt sql.NullString
	if err := sc.Scan(
		&w.ID, &w.PRLinkID, &w.ThreadID, &w.DedupeKey, &w.TriggersJSON, &w.Summary,
		&w.State, &turnID, &errStr, &w.CreatedAt, &dispatchedAt,
	); err != nil {
		return PRWake{}, err
	}
	w.TurnID = nullStrPtr(turnID)
	w.Error = nullStrPtr(errStr)
	w.DispatchedAt = nullStrPtr(dispatchedAt)
	return w, nil
}

func nullStrPtr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	s := ns.String
	return &s
}

func nullableBoolInt(b *bool) any {
	if b == nil {
		return nil
	}
	if *b {
		return 1
	}
	return 0
}

func nullableNonEmpty(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

// UpsertThreadPullRequest links (thread_id, repo_url, number) idempotently.
// When the link already exists, it refreshes cached metadata without changing
// watch_state or resetting an active watch's baseline cursor, and returns
// alreadyLinked = true.
func (d *DB) UpsertThreadPullRequest(pr ThreadPullRequest) (ThreadPullRequest, bool, error) {
	if strings.TrimSpace(pr.ThreadID) == "" || strings.TrimSpace(pr.RepoURL) == "" || pr.Number <= 0 {
		return ThreadPullRequest{}, false, fmt.Errorf("thread_id, repo_url, and positive number are required")
	}
	if pr.WatchState == "" {
		pr.WatchState = PRWatchUnwatched
	}
	ts := now()
	tx, err := d.db.Begin()
	if err != nil {
		return ThreadPullRequest{}, false, Fault{Op: "upsert thread pr", Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	existing, err := scanThreadPR(tx.QueryRow(
		`SELECT `+threadPRCols+` FROM thread_pull_requests WHERE thread_id=? AND repo_url=? AND number=?`,
		pr.ThreadID, pr.RepoURL, pr.Number,
	))
	if err == nil {
		// Refresh descriptive metadata if provided; never clobber an active watch's cursor.
		webURL := existing.WebURL
		if pr.WebURL != "" {
			webURL = pr.WebURL
		}
		title := existing.Title
		if pr.Title != "" {
			title = pr.Title
		}
		headRef := existing.HeadRef
		if pr.HeadRef != "" {
			headRef = pr.HeadRef
		}
		baseRef := existing.BaseRef
		if pr.BaseRef != "" {
			baseRef = pr.BaseRef
		}
		author := existing.Author
		if pr.Author != "" {
			author = pr.Author
		}
		if existing.WatchState == PRWatchUnwatched && (pr.PRState != "" || pr.HeadSHA != "" || pr.CIState != "") {
			_, err = tx.Exec(`UPDATE thread_pull_requests
				SET web_url=?, title=?, author=?, head_ref=?, base_ref=?, pr_state=?, merged=?, mergeable=?,
				    head_sha=?, ci_state=?, last_comment_id=?, last_review_id=?, comment_count=?, updated_at=?
				WHERE id=?`,
				webURL, title, author, headRef, baseRef, pr.PRState, boolInt(pr.Merged), nullableBoolInt(pr.Mergeable),
				pr.HeadSHA, pr.CIState, pr.LastCommentID, pr.LastReviewID, pr.CommentCount, ts, existing.ID,
			)
		} else {
			_, err = tx.Exec(`UPDATE thread_pull_requests
				SET web_url=?, title=?, author=?, head_ref=?, base_ref=?, updated_at=?
				WHERE id=?`,
				webURL, title, author, headRef, baseRef, ts, existing.ID,
			)
		}
		if err != nil {
			return ThreadPullRequest{}, false, Fault{Op: "refresh thread pr " + existing.ID, Err: err}
		}
		updated, err := scanThreadPR(tx.QueryRow(`SELECT `+threadPRCols+` FROM thread_pull_requests WHERE id=?`, existing.ID))
		if err != nil {
			return ThreadPullRequest{}, false, Fault{Op: "read refreshed thread pr " + existing.ID, Err: err}
		}
		if err := tx.Commit(); err != nil {
			return ThreadPullRequest{}, false, Fault{Op: "commit refreshed thread pr " + existing.ID, Err: err}
		}
		return updated, true, nil
	}
	if err != sql.ErrNoRows {
		return ThreadPullRequest{}, false, Fault{Op: "lookup thread pr", Err: err}
	}

	id, err := d.nextID("pr")
	if err != nil {
		return ThreadPullRequest{}, false, err
	}
	_, err = tx.Exec(`INSERT INTO thread_pull_requests
		(id, thread_id, repo_url, number, web_url, title, author, head_ref, base_ref,
		 watch_state, pr_state, merged, mergeable, head_sha, ci_state,
		 last_comment_id, last_review_id, comment_count, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, pr.ThreadID, pr.RepoURL, pr.Number, pr.WebURL, pr.Title, pr.Author, pr.HeadRef, pr.BaseRef,
		pr.WatchState, pr.PRState, boolInt(pr.Merged), nullableBoolInt(pr.Mergeable),
		pr.HeadSHA, pr.CIState, pr.LastCommentID, pr.LastReviewID, pr.CommentCount, ts, ts,
	)
	if err != nil {
		return ThreadPullRequest{}, false, Fault{Op: "insert thread pr", Err: err}
	}
	created, err := scanThreadPR(tx.QueryRow(`SELECT `+threadPRCols+` FROM thread_pull_requests WHERE id=?`, id))
	if err != nil {
		return ThreadPullRequest{}, false, Fault{Op: "read inserted thread pr " + id, Err: err}
	}
	if err := tx.Commit(); err != nil {
		return ThreadPullRequest{}, false, Fault{Op: "commit inserted thread pr " + id, Err: err}
	}
	return created, false, nil
}

// GetThreadPullRequest fetches one linked PR by id.
func (d *DB) GetThreadPullRequest(id string) (ThreadPullRequest, bool) {
	pr, err := scanThreadPR(d.db.QueryRow(`SELECT `+threadPRCols+` FROM thread_pull_requests WHERE id=?`, id))
	if err != nil {
		return ThreadPullRequest{}, false
	}
	return pr, true
}

// GetThreadPullRequestByRef fetches one linked PR by (thread_id, repo_url, number).
func (d *DB) GetThreadPullRequestByRef(threadID, repoURL string, number int) (ThreadPullRequest, bool) {
	pr, err := scanThreadPR(d.db.QueryRow(
		`SELECT `+threadPRCols+` FROM thread_pull_requests WHERE thread_id=? AND repo_url=? AND number=?`,
		threadID, repoURL, number,
	))
	if err != nil {
		return ThreadPullRequest{}, false
	}
	return pr, true
}

// ListThreadPullRequests returns all PRs linked to threadID in creation order.
func (d *DB) ListThreadPullRequests(threadID string) []ThreadPullRequest {
	rows, err := d.db.Query(`SELECT `+threadPRCols+` FROM thread_pull_requests WHERE thread_id=? ORDER BY created_at, id`, threadID)
	if err != nil {
		return []ThreadPullRequest{}
	}
	defer rows.Close()
	out := []ThreadPullRequest{}
	for rows.Next() {
		if pr, err := scanThreadPR(rows); err == nil {
			out = append(out, pr)
		}
	}
	return out
}

// DeleteThreadPullRequest removes one PR link belonging to threadID.
// Historical pr_wakes rows are intentionally retained as immutable audit trail.
func (d *DB) DeleteThreadPullRequest(threadID, id string) (ThreadPullRequest, bool, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return ThreadPullRequest{}, false, Fault{Op: "delete thread pr " + id, Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	pr, err := scanThreadPR(tx.QueryRow(`SELECT `+threadPRCols+` FROM thread_pull_requests WHERE id=? AND thread_id=?`, id, threadID))
	if err == sql.ErrNoRows {
		return ThreadPullRequest{}, false, nil
	}
	if err != nil {
		return ThreadPullRequest{}, false, Fault{Op: "lookup thread pr " + id, Err: err}
	}
	if _, err := tx.Exec(`DELETE FROM thread_pull_requests WHERE id=? AND thread_id=?`, id, threadID); err != nil {
		return ThreadPullRequest{}, false, Fault{Op: "delete thread pr " + id, Err: err}
	}
	if err := tx.Commit(); err != nil {
		return ThreadPullRequest{}, false, Fault{Op: "commit delete thread pr " + id, Err: err}
	}
	return pr, true, nil
}

// CountWatchingPullRequests returns the active watch counts for threadID and
// server-wide (used to enforce D42 §7.4 caps: 10/thread, 50/server).
func (d *DB) CountWatchingPullRequests(threadID string) (threadCount, serverCount int, err error) {
	if err := d.db.QueryRow(
		`SELECT COUNT(*) FROM thread_pull_requests WHERE thread_id=? AND watch_state=?`,
		threadID, PRWatchWatching,
	).Scan(&threadCount); err != nil {
		return 0, 0, Fault{Op: "count thread watches", Err: err}
	}
	if err := d.db.QueryRow(
		`SELECT COUNT(*) FROM thread_pull_requests WHERE watch_state=?`,
		PRWatchWatching,
	).Scan(&serverCount); err != nil {
		return 0, 0, Fault{Op: "count server watches", Err: err}
	}
	return threadCount, serverCount, nil
}

// ThreadAttention derives the thread's inbox/watching posture (D42, P12 §2.2).
// A thread is "watching" iff it has >= 1 active watching PR and 0 escalated
// watching PRs; otherwise it is in "inbox".
func (d *DB) ThreadAttention(threadID string) (attentionState string, watchedCount int) {
	var escalatedCount int
	if err := d.db.QueryRow(
		`SELECT COUNT(*), COALESCE(SUM(CASE WHEN escalated != 0 THEN 1 ELSE 0 END), 0)
		 FROM thread_pull_requests
		 WHERE thread_id=? AND watch_state=?`,
		threadID, PRWatchWatching,
	).Scan(&watchedCount, &escalatedCount); err != nil {
		return AttentionInbox, 0
	}
	if watchedCount > 0 && escalatedCount == 0 {
		return AttentionWatching, watchedCount
	}
	return AttentionInbox, watchedCount
}

// ThreadAttentionSummary holds the attention posture for one thread.
type ThreadAttentionSummary struct {
	AttentionState string
	WatchedPRCount int
}

// ThreadAttentionBatch returns the attention posture for multiple threads in
// chunked queries. Matches ThreadAttention semantics identically: a thread is
// "watching" iff it has >= 1 active watching PR and 0 escalated watching PRs;
// otherwise it is "inbox".
func (d *DB) ThreadAttentionBatch(threadIDs []string) map[string]ThreadAttentionSummary {
	out := map[string]ThreadAttentionSummary{}
	if len(threadIDs) == 0 {
		return out
	}
	const batchSize = 400
	for i := 0; i < len(threadIDs); i += batchSize {
		end := i + batchSize
		if end > len(threadIDs) {
			end = len(threadIDs)
		}
		chunk := threadIDs[i:end]
		args := make([]any, len(chunk))
		for j, tid := range chunk {
			args[j] = tid
		}
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		rows, err := d.db.Query(
			`SELECT thread_id, COUNT(*) as watched_count,
			 COALESCE(SUM(CASE WHEN escalated != 0 THEN 1 ELSE 0 END), 0) as escalated_count
			 FROM thread_pull_requests
			 WHERE thread_id IN (`+placeholders+`) AND watch_state=?
			 GROUP BY thread_id`,
			append(args, PRWatchWatching)...,
		)
		if err != nil {
			panic(Fault{Op: "thread attention batch", Err: err})
		}
		found := map[string]bool{}
		for rows.Next() {
			var tid string
			var watchedCount, escalatedCount int
			if err := rows.Scan(&tid, &watchedCount, &escalatedCount); err != nil {
				rows.Close()
				panic(Fault{Op: "scan thread attention batch", Err: err})
			}
			found[tid] = true
			if watchedCount > 0 && escalatedCount == 0 {
				out[tid] = ThreadAttentionSummary{AttentionState: AttentionWatching, WatchedPRCount: watchedCount}
			} else {
				out[tid] = ThreadAttentionSummary{AttentionState: AttentionInbox, WatchedPRCount: watchedCount}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			panic(Fault{Op: "thread attention batch", Err: err})
		}
		// Threads with no watching PRs get default inbox/0
		for _, tid := range chunk {
			if !found[tid] {
				out[tid] = ThreadAttentionSummary{AttentionState: AttentionInbox, WatchedPRCount: 0}
			}
		}
	}
	return out
}

// StartWatchingPullRequest performs a CAS transition from expectedState into
// targetState ("watching" for an open PR, or "settled" when the live baseline
// snapshot shows the PR is already merged/closed), storing the baseline cursor
// and clearing any prior poll error / escalation.
func (d *DB) StartWatchingPullRequest(id, expectedState string, snap PRSnapshotPatch, targetState, ts, nextPollAt string) (ThreadPullRequest, error) {
	if targetState != PRWatchWatching && targetState != PRWatchSettled {
		return ThreadPullRequest{}, fmt.Errorf("invalid target watch_state: %s", targetState)
	}
	if ts == "" {
		ts = now()
	}
	var watchedAtVal, nextPollVal any
	if targetState == PRWatchWatching {
		watchedAtVal = ts
		nextPollVal = nullableNonEmpty(nextPollAt)
	}
	tx, err := d.db.Begin()
	if err != nil {
		return ThreadPullRequest{}, Fault{Op: "start watch " + id, Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(`UPDATE thread_pull_requests
		SET watch_state=?, web_url=CASE WHEN ?!='' THEN ? ELSE web_url END,
		    title=?, author=CASE WHEN ?!='' THEN ? ELSE author END, head_ref=?, base_ref=?, pr_state=?, merged=?, mergeable=?,
		    head_sha=?, ci_state=?, last_comment_id=?, last_review_id=?, comment_count=?,
		    watched_at=?, last_polled_at=?, next_poll_at=?,
		    last_poll_error=NULL, consecutive_errors=0, escalated=0, updated_at=?
		WHERE id=? AND watch_state=?`,
		targetState, snap.WebURL, snap.WebURL,
		snap.Title, snap.Author, snap.Author, snap.HeadRef, snap.BaseRef, snap.PRState, boolInt(snap.Merged), nullableBoolInt(snap.Mergeable),
		snap.HeadSHA, snap.CIState, snap.LastCommentID, snap.LastReviewID, snap.CommentCount,
		watchedAtVal, ts, nextPollVal, ts,
		id, expectedState,
	)
	if err != nil {
		return ThreadPullRequest{}, Fault{Op: "start watch " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var cur string
		if qerr := tx.QueryRow(`SELECT watch_state FROM thread_pull_requests WHERE id=?`, id).Scan(&cur); qerr == sql.ErrNoRows {
			return ThreadPullRequest{}, NotFound("pull request link " + id)
		} else if qerr != nil {
			return ThreadPullRequest{}, Fault{Op: "check watch " + id, Err: qerr}
		}
		return ThreadPullRequest{}, Conflict("pull request " + id + " watch_state changed concurrently (now " + cur + ")")
	}
	updated, err := scanThreadPR(tx.QueryRow(`SELECT `+threadPRCols+` FROM thread_pull_requests WHERE id=?`, id))
	if err != nil {
		return ThreadPullRequest{}, Fault{Op: "read watched pr " + id, Err: err}
	}
	if err := tx.Commit(); err != nil {
		return ThreadPullRequest{}, Fault{Op: "commit start watch " + id, Err: err}
	}
	return updated, nil
}

// StopWatchingPullRequest transitions a watched PR to "unwatched" and clears
// next_poll_at / escalation. Calling it on an already-unwatched or settled PR
// leaves settled intact and returns the current row idempotently.
func (d *DB) StopWatchingPullRequest(id, ts string) (ThreadPullRequest, error) {
	if ts == "" {
		ts = now()
	}
	tx, err := d.db.Begin()
	if err != nil {
		return ThreadPullRequest{}, Fault{Op: "stop watch " + id, Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanThreadPR(tx.QueryRow(`SELECT `+threadPRCols+` FROM thread_pull_requests WHERE id=?`, id))
	if err == sql.ErrNoRows {
		return ThreadPullRequest{}, NotFound("pull request link " + id)
	}
	if err != nil {
		return ThreadPullRequest{}, Fault{Op: "read pr " + id, Err: err}
	}
	if cur.WatchState == PRWatchWatching {
		if _, err := tx.Exec(`UPDATE thread_pull_requests
			SET watch_state=?, next_poll_at=NULL, escalated=0, updated_at=?
			WHERE id=? AND watch_state=?`,
			PRWatchUnwatched, ts, id, PRWatchWatching,
		); err != nil {
			return ThreadPullRequest{}, Fault{Op: "stop watch " + id, Err: err}
		}
		cur, err = scanThreadPR(tx.QueryRow(`SELECT `+threadPRCols+` FROM thread_pull_requests WHERE id=?`, id))
		if err != nil {
			return ThreadPullRequest{}, Fault{Op: "read unwatched pr " + id, Err: err}
		}
	}
	if err := tx.Commit(); err != nil {
		return ThreadPullRequest{}, Fault{Op: "commit stop watch " + id, Err: err}
	}
	return cur, nil
}

// StopAllThreadWatches stops all active watches for threadID (used on archive).
func (d *DB) StopAllThreadWatches(threadID, ts string) error {
	if ts == "" {
		ts = now()
	}
	if _, err := d.db.Exec(`UPDATE thread_pull_requests
		SET watch_state=?, next_poll_at=NULL, escalated=0, updated_at=?
		WHERE thread_id=? AND watch_state=?`,
		PRWatchUnwatched, ts, threadID, PRWatchWatching,
	); err != nil {
		return Fault{Op: "stop thread watches " + threadID, Err: err}
	}
	return nil
}

// ListDueWatchedPullRequests returns active watching PRs whose next_poll_at is
// due (<= ts or NULL), excluding archived threads.
func (d *DB) ListDueWatchedPullRequests(ts string, limit int) []ThreadPullRequest {
	if ts == "" {
		ts = now()
	}
	if limit <= 0 {
		limit = 32
	}
	rows, err := d.db.Query(
		`SELECT p.id, p.thread_id, p.repo_url, p.number, p.web_url, p.title, p.author, p.head_ref, p.base_ref,
		        p.watch_state, p.pr_state, p.merged, p.mergeable, p.head_sha, p.ci_state,
		        p.last_comment_id, p.last_review_id, p.comment_count,
		        p.watched_at, p.last_polled_at, p.next_poll_at, p.last_wake_at,
		        p.last_poll_error, p.consecutive_errors, p.escalated, p.created_at, p.updated_at
		 FROM thread_pull_requests p
		 INNER JOIN threads t ON t.id = p.thread_id AND t.archived_at IS NULL
		 WHERE p.watch_state=? AND (p.next_poll_at IS NULL OR p.next_poll_at <= ?)
		 ORDER BY COALESCE(p.next_poll_at, ''), p.id
		 LIMIT ?`,
		PRWatchWatching, ts, limit,
	)
	if err != nil {
		return []ThreadPullRequest{}
	}
	defer rows.Close()
	out := []ThreadPullRequest{}
	for rows.Next() {
		if pr, err := scanThreadPR(rows); err == nil {
			out = append(out, pr)
		}
	}
	return out
}

// CommitPullPollSuccess atomically advances the PR's baseline cursor, resets
// poll error counters, optionally transitions watch_state (watching -> settled),
// and — when wake != nil — inserts the idempotent pr_wakes row guarded by
// UNIQUE(pr_link_id, dedupe_key).
//
// CAS-guarded on watch_state='watching': if the PR was unwatched or deleted
// while the forge request was in flight, no cursor update or wake is written
// and committed=false is returned.
func (d *DB) CommitPullPollSuccess(
	id string,
	snap PRSnapshotPatch,
	nextWatchState, ts, nextPollAt string,
	wake *PRWake,
) (pr ThreadPullRequest, insertedWake *PRWake, wakeCreated bool, committed bool, err error) {
	if nextWatchState != PRWatchWatching && nextWatchState != PRWatchSettled {
		return ThreadPullRequest{}, nil, false, false, fmt.Errorf("invalid next watch_state: %s", nextWatchState)
	}
	if ts == "" {
		ts = now()
	}
	var nextPollVal any
	if nextWatchState == PRWatchWatching {
		nextPollVal = nullableNonEmpty(nextPollAt)
	}

	tx, err := d.db.Begin()
	if err != nil {
		return ThreadPullRequest{}, nil, false, false, Fault{Op: "commit poll " + id, Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(`UPDATE thread_pull_requests
		SET watch_state=?, web_url=CASE WHEN ?!='' THEN ? ELSE web_url END,
		    title=?, author=CASE WHEN ?!='' THEN ? ELSE author END, head_ref=?, base_ref=?, pr_state=?, merged=?, mergeable=?,
		    head_sha=?, ci_state=?, last_comment_id=?, last_review_id=?, comment_count=?,
		    last_polled_at=?, next_poll_at=?, last_poll_error=NULL,
		    consecutive_errors=0, escalated=0, updated_at=?
		WHERE id=? AND watch_state=?`,
		nextWatchState, snap.WebURL, snap.WebURL,
		snap.Title, snap.Author, snap.Author, snap.HeadRef, snap.BaseRef, snap.PRState, boolInt(snap.Merged), nullableBoolInt(snap.Mergeable),
		snap.HeadSHA, snap.CIState, snap.LastCommentID, snap.LastReviewID, snap.CommentCount,
		ts, nextPollVal, ts,
		id, PRWatchWatching,
	)
	if err != nil {
		return ThreadPullRequest{}, nil, false, false, Fault{Op: "commit poll update " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ThreadPullRequest{}, nil, false, false, nil
	}

	if wake != nil {
		wakeID, idErr := d.nextID("pw")
		if idErr != nil {
			return ThreadPullRequest{}, nil, false, false, idErr
		}
		wRes, wErr := tx.Exec(`INSERT OR IGNORE INTO pr_wakes
			(id, pr_link_id, thread_id, dedupe_key, triggers_json, summary, state, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			wakeID, id, wake.ThreadID, wake.DedupeKey, wake.TriggersJSON, wake.Summary, PRWakePending, ts,
		)
		if wErr != nil {
			return ThreadPullRequest{}, nil, false, false, Fault{Op: "insert pr_wake " + id, Err: wErr}
		}
		if n, _ := wRes.RowsAffected(); n > 0 {
			wakeCreated = true
			if _, err := tx.Exec(`UPDATE thread_pull_requests SET last_wake_at=? WHERE id=?`, ts, id); err != nil {
				return ThreadPullRequest{}, nil, false, false, Fault{Op: "stamp last_wake_at " + id, Err: err}
			}
			wRow, err := scanPRWake(tx.QueryRow(`SELECT `+prWakeCols+` FROM pr_wakes WHERE id=?`, wakeID))
			if err != nil {
				return ThreadPullRequest{}, nil, false, false, Fault{Op: "read pr_wake " + wakeID, Err: err}
			}
			insertedWake = &wRow
		}
	}

	updated, err := scanThreadPR(tx.QueryRow(`SELECT `+threadPRCols+` FROM thread_pull_requests WHERE id=?`, id))
	if err != nil {
		return ThreadPullRequest{}, nil, false, false, Fault{Op: "read polled pr " + id, Err: err}
	}
	if err := tx.Commit(); err != nil {
		return ThreadPullRequest{}, nil, false, false, Fault{Op: "commit poll tx " + id, Err: err}
	}
	return updated, insertedWake, wakeCreated, true, nil
}

// DeferPullPollCooldown updates last_polled_at/next_poll_at and clears poll
// errors without advancing the baseline cursor, so non-terminal changes
// suppressed by the wake cooldown flush cleanly once the cooldown expires.
func (d *DB) DeferPullPollCooldown(id, ts, nextPollAt string) error {
	if ts == "" {
		ts = now()
	}
	if _, err := d.db.Exec(`UPDATE thread_pull_requests
		SET last_polled_at=?, next_poll_at=?, last_poll_error=NULL,
		    consecutive_errors=0, escalated=0, updated_at=?
		WHERE id=? AND watch_state=?`,
		ts, nullableNonEmpty(nextPollAt), ts, id, PRWatchWatching,
	); err != nil {
		return Fault{Op: "defer poll cooldown " + id, Err: err}
	}
	return nil
}

// RecordPullPollError records a forge poll error on a watching PR, increments
// consecutive_errors, schedules backoff via nextPollAt, and sets escalated=1
// once consecutive_errors >= escalateThreshold (returning newlyEscalated=true
// on the crossing edge).
func (d *DB) RecordPullPollError(id, errMsg, ts, nextPollAt string, escalateThreshold int) (pr ThreadPullRequest, committed bool, newlyEscalated bool, err error) {
	if ts == "" {
		ts = now()
	}
	if escalateThreshold <= 0 {
		escalateThreshold = 5
	}
	tx, err := d.db.Begin()
	if err != nil {
		return ThreadPullRequest{}, false, false, Fault{Op: "record poll error " + id, Err: err}
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := scanThreadPR(tx.QueryRow(`SELECT `+threadPRCols+` FROM thread_pull_requests WHERE id=? AND watch_state=?`, id, PRWatchWatching))
	if err == sql.ErrNoRows {
		return ThreadPullRequest{}, false, false, nil
	}
	if err != nil {
		return ThreadPullRequest{}, false, false, Fault{Op: "read pr for poll error " + id, Err: err}
	}
	nextErrors := cur.ConsecutiveErrors + 1
	escalated := cur.Escalated || nextErrors >= escalateThreshold
	newlyEscalated = !cur.Escalated && escalated

	if _, err := tx.Exec(`UPDATE thread_pull_requests
		SET last_polled_at=?, next_poll_at=?, last_poll_error=?,
		    consecutive_errors=?, escalated=?, updated_at=?
		WHERE id=? AND watch_state=?`,
		ts, nullableNonEmpty(nextPollAt), errMsg, nextErrors, boolInt(escalated), ts, id, PRWatchWatching,
	); err != nil {
		return ThreadPullRequest{}, false, false, Fault{Op: "update poll error " + id, Err: err}
	}
	updated, err := scanThreadPR(tx.QueryRow(`SELECT `+threadPRCols+` FROM thread_pull_requests WHERE id=?`, id))
	if err != nil {
		return ThreadPullRequest{}, false, false, Fault{Op: "read poll error pr " + id, Err: err}
	}
	if err := tx.Commit(); err != nil {
		return ThreadPullRequest{}, false, false, Fault{Op: "commit poll error " + id, Err: err}
	}
	return updated, true, newlyEscalated, nil
}

// ListPendingPRWakes returns all pr_wakes in state='pending' ordered oldest-first
// (used on startup recovery so a crash between cursor commit and turn launch
// never loses a wake).
func (d *DB) ListPendingPRWakes() []PRWake {
	rows, err := d.db.Query(`SELECT `+prWakeCols+` FROM pr_wakes WHERE state=? ORDER BY created_at, id`, PRWakePending)
	if err != nil {
		return []PRWake{}
	}
	defer rows.Close()
	out := []PRWake{}
	for rows.Next() {
		if w, err := scanPRWake(rows); err == nil {
			out = append(out, w)
		}
	}
	return out
}

// ListThreadPRWakes returns all wakes recorded for threadID in chronological order.
func (d *DB) ListThreadPRWakes(threadID string) []PRWake {
	rows, err := d.db.Query(`SELECT `+prWakeCols+` FROM pr_wakes WHERE thread_id=? ORDER BY created_at, id`, threadID)
	if err != nil {
		return []PRWake{}
	}
	defer rows.Close()
	out := []PRWake{}
	for rows.Next() {
		if w, err := scanPRWake(rows); err == nil {
			out = append(out, w)
		}
	}
	return out
}

// MarkPRWakeDispatched transitions a pending wake to dispatched.
func (d *DB) MarkPRWakeDispatched(wakeID, turnID, ts string) error {
	if ts == "" {
		ts = now()
	}
	if _, err := d.db.Exec(`UPDATE pr_wakes SET state=?, turn_id=?, error=NULL, dispatched_at=? WHERE id=? AND state=?`,
		PRWakeDispatched, nullableNonEmpty(turnID), ts, wakeID, PRWakePending,
	); err != nil {
		return Fault{Op: "mark pr_wake dispatched " + wakeID, Err: err}
	}
	return nil
}

// MarkPRWakeFailed transitions a pending wake to failed with an explicit error.
func (d *DB) MarkPRWakeFailed(wakeID, errMsg, ts string) error {
	if ts == "" {
		ts = now()
	}
	if _, err := d.db.Exec(`UPDATE pr_wakes SET state=?, error=?, dispatched_at=? WHERE id=? AND state=?`,
		PRWakeFailed, errMsg, ts, wakeID, PRWakePending,
	); err != nil {
		return Fault{Op: "mark pr_wake failed " + wakeID, Err: err}
	}
	return nil
}
