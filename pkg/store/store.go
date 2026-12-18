// Package store is the v2 workbench server's persistence (Phase 4, Task
// 4.1): the Store seam (projects/threads/sessions) on SQLite at
// <dataDir>/state.sqlite, per the approved column sets
// (docs/specs/PHASE4_PERSISTENCE_SCHEMA_v1.md). Behavior is memStore-frozen:
// run-unique ids, creation-ordered lists, conflict on a duplicate live path,
// archive-set-archived_at (never delete), SetThreadSession clears the summary
// on zero.
//
// The v1 line's donor patterns apply (D36.9): WAL plus a single serialized
// connection, forward-only schema versioning (a DB newer than the binary
// refuses to open), and the D29 Option-C fault posture — a datastore fault is
// a loud persist.fault, never a silent empty result.
package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // pure-Go driver, registered as "sqlite"
)

// schemaVersion is the DB table-layout version (PRAGMA user_version).
// Forward-only: a DB with a user_version newer than this binary refuses to open (loud, distinct
// error — never silently downgraded). v4 (Phase 9, Task 9.9): the
// mcp_servers table (operator-configured MCP servers: name, transport,
// url/command, the unmanaged-free allowlist flag). v6 (D40, H4):
// turns.harness_route — how each turn's side effects reached the client, the
// evidence a harness's Settings guarantee is measured from. v7 (D41, P11):
// the child_tasks table — the durable async child-task record, so a `task`
// that returned while its child was still running keeps a handle that survives
// the call, the session, and the process.
// v8 (D42, P12): thread_pull_requests and pr_wakes tables for PR linking
// and monitoring.
// v9 (D43, P14): secret_requests and secret_refs tables for request_secret
// and one-time secretRef handoff (metadata only; zero secret bytes in SQLite).
// v10 (D44, P13): scheduled_tasks and scheduled_task_runs tables for interval,
// fixed_time, and webhook scheduling (zero raw secrets or webhook tokens in SQLite).
// v11 (D45, P15): visual_artifacts table for published html_render visual artifacts.
// v12 (D46, P16): user_questions + thread_sends tables for thread interop & durable questions.
// v13 (D47, P17): workspace_strategy + workspace_ownership columns on threads.
// v14 (D49, P19): thread fork/merge-back lineage columns + queued_messages table.
// v15: linked companion repos (project_companions + thread_companions tables).
// v16: bounded loops (loop_runs + loop_iterations) and event automations (automation_rules + automation_runs).
// v17: loop_runs.review_harness / review_model (optional cross-model reviewer).
// v18 (P7.1): structured delegation & handoff fields on child_tasks (squad_role,
// harness_id, commit_sha, files_changed_json).
// v19 (P9.1): durable child-apply state (applied_sha, applied_at) on child_tasks.
// v20 (D56): turn-scoped secret leases (reuse_scope on secret_requests &
// secret_refs, plus session_id and use_count on secret_refs) for guarded
// host_exec workflows. Schema init and migrations run in a single transaction,
// so a failing step leaves user_version and the layout untouched.
// v22: editable display name on projects (projects.name).
// v23: thread kind / source / pinned (four-modes) + the tomtes table.
// v24: the tomte_skills table — a Tomte's dedicated skills library whose
// enabled entries are injected into every applicable Tomte turn's prompt.
// v25: tomtes.voice — the per-Tomte speech voice preference (single trimmed
// line, ” = the voice service's default.
// v26: thread_pull_requests.author — the PR author login ("" = unknown),
// so the UI can flag self-authored PRs Gitea refuses to self-approve.
// v27 (Wave 1D, Part 1): multi-user auth tables — users, auth_sessions
// (SHA-256 token hashes only, never raw tokens), user_secrets (ciphertext
// only), and project_members for per-user project scoping.
// v28 (Wave B1): scheduled_tasks.created_by_thread_id snapshot for dispatch
// access_mode clamping.
// v29 (Wave 3.5): rail_widgets table for user- and agent-extensible shareable
// right-rail widgets.
// v30 (Wave 3.7 QA): threads.updated_at — the 24h Active-projects grouping
// needs a latest-activity timestamp; it was previously derived only from live
// session state, so an idle-but-recently-messaged thread fell out of Active.
const schemaVersion = 30

// schemaDDL is the v1 schema (PHASE4_PERSISTENCE_SCHEMA_v1.md): the three
// Store tables plus approval_records and events, whose accessors land in
// Task 4.2 on this same layout (no migration between them), plus the v3
// additions (Task 9.2): the thread selectors, the project sort_key, and the
// inference_endpoints/turns/messages tables.
const schemaDDL = `
CREATE TABLE IF NOT EXISTS projects (
    id            TEXT PRIMARY KEY,
    path          TEXT NOT NULL,
    repo_url      TEXT,
    is_git_repo   INTEGER NOT NULL,
    default_model TEXT NOT NULL,
    created_at    TEXT NOT NULL,
    archived_at   TEXT,
    sort_key      INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_projects_live_path
    ON projects(path) WHERE archived_at IS NULL;

CREATE TABLE IF NOT EXISTS threads (
    id             TEXT PRIMARY KEY,
    project_id     TEXT NOT NULL,
    title          TEXT NOT NULL,
    branch         TEXT NOT NULL,
    base_branch    TEXT NOT NULL,
    worktree_path  TEXT NOT NULL,
    model_override TEXT,
    live_session   TEXT,
    created_at     TEXT NOT NULL,
    archived_at    TEXT,
    parent_thread_id TEXT,
    endpoint_id    TEXT,
    effort         TEXT,
    access_mode    TEXT NOT NULL DEFAULT 'standard'
);
CREATE INDEX IF NOT EXISTS idx_threads_project ON threads(project_id);
CREATE TABLE IF NOT EXISTS sessions (
    id            TEXT PRIMARY KEY,
    thread_id     TEXT NOT NULL,
    status        TEXT NOT NULL,
    task          TEXT NOT NULL,
    model         TEXT NOT NULL,
    mode          TEXT NOT NULL,
    started_at    TEXT NOT NULL,
    finished_at   TEXT,
    final_content TEXT,
    error         TEXT,
    child         INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_sessions_thread ON sessions(thread_id);

CREATE TABLE IF NOT EXISTS approval_records (
    id             TEXT PRIMARY KEY,
    thread_id      TEXT NOT NULL,
    session_id     TEXT NOT NULL,
    mode           TEXT NOT NULL,
    created_at     TEXT NOT NULL,
    step_json      TEXT NOT NULL,
    tier           TEXT NOT NULL,
    rule           TEXT NOT NULL,
    reason         TEXT NOT NULL,
    status         TEXT NOT NULL,
    decided_at     TEXT,
    decision       TEXT,
    decided_reason TEXT,
    modified_args  TEXT,
    evidence_json  TEXT
);
CREATE INDEX IF NOT EXISTS idx_approval_records_thread ON approval_records(thread_id);

CREATE TABLE IF NOT EXISTS events (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    project_id   TEXT,
    thread_id    TEXT,
    session_id   TEXT,
    ts           TEXT NOT NULL,
    kind         TEXT NOT NULL,
    payload_json TEXT
);

CREATE TABLE IF NOT EXISTS inference_endpoints (
    id          TEXT PRIMARY KEY,
    name        TEXT NOT NULL,
    base_url    TEXT NOT NULL,
    auth_ref    TEXT NOT NULL,
    created_at  TEXT NOT NULL,
    archived_at TEXT
);

CREATE TABLE IF NOT EXISTS turns (
    id            TEXT PRIMARY KEY,
    thread_id     TEXT NOT NULL,
    session_id    TEXT,
    endpoint_id   TEXT NOT NULL,
    model         TEXT NOT NULL,
    effort        TEXT,
    access_mode   TEXT NOT NULL,
    state         TEXT NOT NULL,
    started_at    TEXT,
    finished_at   TEXT
);
CREATE INDEX IF NOT EXISTS idx_turns_thread ON turns(thread_id);

CREATE TABLE IF NOT EXISTS messages (
    id               TEXT PRIMARY KEY,
    thread_id        TEXT NOT NULL,
    turn_id          TEXT NOT NULL,
    role             TEXT NOT NULL,
    text             TEXT NOT NULL,
    attachments_json TEXT,
    created_at       TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_messages_thread ON messages(thread_id);
CREATE INDEX IF NOT EXISTS idx_messages_turn ON messages(turn_id);`

// v3Migration is the v2→v3 step (Phase 9, Task 9.2): the thread selectors
// (endpoint_id/effort/access_mode), the project sort_key, and the
// inference_endpoints/turns/messages tables. Nullable/additive only: old
// rows read with the spec's defaults (access_mode 'standard' via the column
// default, nil endpoint_id, empty effort). A v1 database runs the v2 step
// and then this one.
var v3Migration = []string{
	`ALTER TABLE threads ADD COLUMN endpoint_id TEXT`,
	`ALTER TABLE threads ADD COLUMN effort TEXT`,
	`ALTER TABLE threads ADD COLUMN access_mode TEXT NOT NULL DEFAULT 'standard'`,
	`ALTER TABLE projects ADD COLUMN sort_key INTEGER NOT NULL DEFAULT 0`,
	`CREATE TABLE IF NOT EXISTS inference_endpoints (
	    id          TEXT PRIMARY KEY,
	    name        TEXT NOT NULL,
	    base_url    TEXT NOT NULL,
	    auth_ref    TEXT NOT NULL,
	    created_at  TEXT NOT NULL,
	    archived_at TEXT
	)`,
	`CREATE TABLE IF NOT EXISTS turns (
	    id            TEXT PRIMARY KEY,
	    thread_id     TEXT NOT NULL,
	    session_id    TEXT,
	    endpoint_id   TEXT NOT NULL,
	    model         TEXT NOT NULL,
	    effort        TEXT,
	    access_mode   TEXT NOT NULL,
	    state         TEXT NOT NULL,
	    started_at    TEXT,
	    finished_at   TEXT
	)`,
	`CREATE INDEX IF NOT EXISTS idx_turns_thread ON turns(thread_id)`,
	`CREATE TABLE IF NOT EXISTS messages (
	    id               TEXT PRIMARY KEY,
	    thread_id        TEXT NOT NULL,
	    turn_id          TEXT NOT NULL,
	    role             TEXT NOT NULL,
	    text             TEXT NOT NULL,
	    attachments_json TEXT,
	    created_at       TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_messages_thread ON messages(thread_id)`,
	`CREATE INDEX IF NOT EXISTS idx_messages_turn ON messages(turn_id)`,
}

// v4Migration is the v3→v4 step (Phase 9, Task 9.9): the mcp_servers table.
// Additive only: no existing table changes. URL/command are stored as plain
// config (no auth-header field in v1 — a server that needs auth bakes it in;
// the operator's choice, documented in the settings UI).
var v4Migration = []string{
	`CREATE TABLE IF NOT EXISTS mcp_servers (
	    id              TEXT PRIMARY KEY,
	    name            TEXT NOT NULL,
	    transport       TEXT NOT NULL,
	    url             TEXT,
	    command         TEXT,
	    allow_unmanaged INTEGER NOT NULL DEFAULT 0,
	    created_at      TEXT NOT NULL,
	    archived_at     TEXT
	)`,
}

// v5Migration is the v4→v5 step (D40, harness plugins H2): which harness a
// thread runs on and its resume reference, and what ran each turn. Additive
// only: every pre-5 thread reads as the native harness via the default.
var v5Migration = []string{
	`ALTER TABLE threads ADD COLUMN harness_id TEXT NOT NULL DEFAULT 'native'`,
	`ALTER TABLE threads ADD COLUMN harness_session_ref TEXT`,
	`ALTER TABLE turns ADD COLUMN harness_id TEXT`,
	`ALTER TABLE turns ADD COLUMN harness_version TEXT`,
	`ALTER TABLE turns ADD COLUMN stop_reason TEXT`,
}

// v6Migration is the v5→v6 step (D40, harness plugins H4): how one turn's side
// effects reached the client. Additive only, nullable: a pre-6 turn simply has
// no route on the record, and the guarantee is measured over the turns that do
// (unrouted effects are already durable on the tool lines and as
// harness.unrouted_effect events, so they need no new column).
//
// Values: 'asked' — the harness asked (session/request_permission), Workbench
// answered, and the harness performed the effect; 'routed' — Workbench
// performed the effect itself through TurnIO.Decide and its own client call.
// NULL means the turn recorded no gate evidence: it made no effect, or its
// harness could not tell. Never 'reported' — that verdict comes from the
// unrouted evidence, which outranks both values here.
var v6Migration = []string{
	`ALTER TABLE turns ADD COLUMN harness_route TEXT`,
	`CREATE INDEX IF NOT EXISTS idx_turns_harness ON turns(harness_id, state, started_at)`,
}

// v7Migration is the v6→v7 step (D41, P11 §3): the child_tasks table. Additive
// only — no existing table is touched, and a pre-7 database simply has no
// child tasks until a `task` call creates one.
//
// state is the §2 machine ('queued' | 'running' | 'done' | 'cancelled' |
// 'failed'); the terminal three are terminal, and every transition is a
// compare-and-set on the state it expects (TransitionChildTask), so two
// writers racing for one child resolve in the DB. child_session_id/model/
// endpoint are NULL until the child actually starts: a spawn that dies
// mid-start is a record with no session, which is a fact the parent is owed,
// not a hole to paper over. The two indexes serve the two reads that must not
// scan the table: the parent's cap check (parent + state) and the TTL sweep /
// startup settlement (state + updated_at).
var v7Migration = []string{
	`CREATE TABLE IF NOT EXISTS child_tasks (
    id                TEXT PRIMARY KEY,
    parent_thread_id  TEXT NOT NULL,
    parent_session_id TEXT NOT NULL,
    project_id        TEXT NOT NULL,
    child_thread_id   TEXT NOT NULL,
    child_session_id  TEXT,
    prompt            TEXT NOT NULL,
    state             TEXT NOT NULL,
    result            TEXT,
    model             TEXT,
    endpoint          TEXT,
    worktree_path     TEXT NOT NULL,
    branch            TEXT NOT NULL,
    stopped_by        TEXT,
    created_at        TEXT NOT NULL,
    updated_at        TEXT NOT NULL
);`,
	`CREATE INDEX IF NOT EXISTS idx_child_tasks_parent ON child_tasks(parent_thread_id, state)`,
	`CREATE INDEX IF NOT EXISTS idx_child_tasks_state ON child_tasks(state, updated_at)`,
}

// v8Migration is the v7→v8 step (D42, P12 §3): thread_pull_requests and
// pr_wakes. Additive only — no existing table is touched.
var v8Migration = []string{
	`CREATE TABLE IF NOT EXISTS thread_pull_requests (
    id                 TEXT PRIMARY KEY,
    thread_id          TEXT NOT NULL,
    repo_url           TEXT NOT NULL,
    number             INTEGER NOT NULL,
    web_url            TEXT NOT NULL,
    title              TEXT NOT NULL DEFAULT '',
    head_ref           TEXT NOT NULL DEFAULT '',
    base_ref           TEXT NOT NULL DEFAULT '',
    watch_state        TEXT NOT NULL DEFAULT 'unwatched',
    pr_state           TEXT NOT NULL DEFAULT '',
    merged             INTEGER NOT NULL DEFAULT 0,
    mergeable          INTEGER,
    head_sha           TEXT NOT NULL DEFAULT '',
    ci_state           TEXT NOT NULL DEFAULT '',
    last_comment_id    INTEGER NOT NULL DEFAULT 0,
    last_review_id     INTEGER NOT NULL DEFAULT 0,
    comment_count      INTEGER NOT NULL DEFAULT 0,
    watched_at         TEXT,
    last_polled_at     TEXT,
    next_poll_at       TEXT,
    last_wake_at       TEXT,
    last_poll_error    TEXT,
    consecutive_errors INTEGER NOT NULL DEFAULT 0,
    escalated          INTEGER NOT NULL DEFAULT 0,
    created_at         TEXT NOT NULL,
    updated_at         TEXT NOT NULL
);`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_thread_prs_unique ON thread_pull_requests(thread_id, repo_url, number)`,
	`CREATE INDEX IF NOT EXISTS idx_thread_prs_thread ON thread_pull_requests(thread_id)`,
	`CREATE INDEX IF NOT EXISTS idx_thread_prs_watching ON thread_pull_requests(watch_state, next_poll_at) WHERE watch_state = 'watching'`,
	`CREATE TABLE IF NOT EXISTS pr_wakes (
    id            TEXT PRIMARY KEY,
    pr_link_id    TEXT NOT NULL,
    thread_id     TEXT NOT NULL,
    dedupe_key    TEXT NOT NULL,
    triggers_json TEXT NOT NULL,
    summary       TEXT NOT NULL,
    state         TEXT NOT NULL DEFAULT 'pending',
    turn_id       TEXT,
    error         TEXT,
    created_at    TEXT NOT NULL,
    dispatched_at TEXT
);`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_pr_wakes_dedupe ON pr_wakes(pr_link_id, dedupe_key)`,
	`CREATE INDEX IF NOT EXISTS idx_pr_wakes_thread ON pr_wakes(thread_id, created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_pr_wakes_pending ON pr_wakes(state) WHERE state = 'pending'`,
}

// v9Migration is the v8->v9 step (D43, P14 §3): secret_requests and
// secret_refs. Additive only — no existing table is touched. Strict D15
// invariant: neither table has a secret-value column; no secret bytes ever
// enter state.sqlite.
var v9Migration = []string{
	`CREATE TABLE IF NOT EXISTS secret_requests (
    id                TEXT PRIMARY KEY,
    thread_id         TEXT NOT NULL,
    session_id        TEXT,
    client_request_id TEXT,
    label             TEXT NOT NULL,
    reason            TEXT NOT NULL,
    placeholder       TEXT NOT NULL DEFAULT '',
    status            TEXT NOT NULL DEFAULT 'pending',
    secret_ref_id     TEXT,
    cancel_reason     TEXT,
    expires_at        TEXT NOT NULL,
    created_at        TEXT NOT NULL,
    resolved_at       TEXT
);`,
	`CREATE INDEX IF NOT EXISTS idx_secret_requests_thread ON secret_requests(thread_id, status, created_at)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_secret_requests_client ON secret_requests(thread_id, client_request_id) WHERE client_request_id IS NOT NULL AND client_request_id != ''`,
	`CREATE TABLE IF NOT EXISTS secret_refs (
    id                TEXT PRIMARY KEY,
    request_id        TEXT NOT NULL,
    thread_id         TEXT NOT NULL,
    label             TEXT NOT NULL,
    keychain_account  TEXT NOT NULL,
    state             TEXT NOT NULL DEFAULT 'available',
    consumed_by       TEXT,
    expires_at        TEXT NOT NULL,
    created_at        TEXT NOT NULL,
    consumed_at       TEXT
);`,
	`CREATE INDEX IF NOT EXISTS idx_secret_refs_state ON secret_refs(state, expires_at)`,
	`CREATE INDEX IF NOT EXISTS idx_secret_refs_thread ON secret_refs(thread_id, state)`,
}

// v10Migration is the v9->v10 step (D44, P13 §3): scheduled_tasks and
// scheduled_task_runs. Additive only — no existing table is touched. Zero
// signing secrets or raw webhook URL tokens are stored in SQLite (only
// webhook_token_hash = sha256(token) and webhook_keychain_account pointer).
var v10Migration = []string{
	`CREATE TABLE IF NOT EXISTS scheduled_tasks (
    id                       TEXT PRIMARY KEY,
    project_id               TEXT NOT NULL,
    bound_thread_id          TEXT,
    bind_to_current_thread   INTEGER NOT NULL DEFAULT 1,
    client_request_id        TEXT,
    title                    TEXT NOT NULL DEFAULT '',
    prompt                   TEXT NOT NULL,
    schedule_type            TEXT NOT NULL,
    schedule_json            TEXT NOT NULL,
    enabled                  INTEGER NOT NULL DEFAULT 1,
    model_override           TEXT,
    endpoint_id              TEXT,
    effort                   TEXT,
    access_mode              TEXT NOT NULL DEFAULT 'standard',
    harness_id               TEXT NOT NULL DEFAULT 'native',
    webhook_token_hash       TEXT,
    webhook_sig_header       TEXT,
    webhook_sig_encoding     TEXT,
    webhook_sig_prefix       TEXT,
    webhook_keychain_account TEXT,
    next_run_at              TEXT,
    last_run_at              TEXT,
    last_run_status          TEXT,
    last_run_error           TEXT,
    run_count                INTEGER NOT NULL DEFAULT 0,
    created_at               TEXT NOT NULL,
    updated_at               TEXT NOT NULL
);`,
	`CREATE INDEX IF NOT EXISTS idx_scheduled_tasks_due ON scheduled_tasks(enabled, schedule_type, next_run_at) WHERE enabled = 1 AND next_run_at IS NOT NULL`,
	`CREATE INDEX IF NOT EXISTS idx_scheduled_tasks_project ON scheduled_tasks(project_id)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_scheduled_tasks_webhook ON scheduled_tasks(webhook_token_hash) WHERE webhook_token_hash IS NOT NULL`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_scheduled_tasks_client ON scheduled_tasks(project_id, client_request_id) WHERE client_request_id IS NOT NULL AND client_request_id != ''`,
	`CREATE TABLE IF NOT EXISTS scheduled_task_runs (
    id              TEXT PRIMARY KEY,
    task_id         TEXT NOT NULL,
    project_id      TEXT NOT NULL,
    thread_id       TEXT,
    turn_id         TEXT,
    trigger         TEXT NOT NULL,
    dedupe_key      TEXT NOT NULL,
    state           TEXT NOT NULL DEFAULT 'pending',
    rendered_prompt TEXT NOT NULL,
    error           TEXT,
    scheduled_for   TEXT,
    created_at      TEXT NOT NULL,
    dispatched_at   TEXT
);`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_scheduled_runs_dedupe ON scheduled_task_runs(task_id, dedupe_key)`,
	`CREATE INDEX IF NOT EXISTS idx_scheduled_runs_task ON scheduled_task_runs(task_id, created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_scheduled_runs_pending ON scheduled_task_runs(state) WHERE state = 'pending'`,
}

// v11Migration is the v10->v11 step (D45, P15 §4): visual_artifacts table.
// Additive only — no existing table is touched.
var v11Migration = []string{
	`CREATE TABLE IF NOT EXISTS visual_artifacts (
    id          TEXT PRIMARY KEY,
    thread_id   TEXT NOT NULL,
    turn_id     TEXT,
    session_id  TEXT,
    title       TEXT NOT NULL,
    height      INTEGER NOT NULL,
    byte_length INTEGER NOT NULL,
    file_path   TEXT NOT NULL,
    created_at  TEXT NOT NULL
);`,
	`CREATE INDEX IF NOT EXISTS idx_visual_artifacts_thread ON visual_artifacts(thread_id, created_at, id)`,
	`CREATE INDEX IF NOT EXISTS idx_visual_artifacts_turn ON visual_artifacts(turn_id)`,
}

// v12Migration is the v11->v12 step (D46, P16 §3): user_questions and thread_sends tables.
// Additive only — no existing table is touched.
var v12Migration = []string{
	`CREATE TABLE IF NOT EXISTS user_questions (
    id                TEXT PRIMARY KEY,
    thread_id         TEXT NOT NULL,
    session_id        TEXT NOT NULL DEFAULT '',
    client_request_id TEXT,
    questions_json    TEXT NOT NULL,
    answers_json      TEXT,
    status            TEXT NOT NULL DEFAULT 'pending',
    answered_by       TEXT,
    cancel_reason     TEXT,
    expires_at        TEXT NOT NULL,
    created_at        TEXT NOT NULL,
    resolved_at       TEXT
);`,
	`CREATE INDEX IF NOT EXISTS idx_user_questions_thread ON user_questions(thread_id, status, created_at)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_user_questions_client_req ON user_questions(thread_id, client_request_id) WHERE client_request_id IS NOT NULL AND client_request_id != ''`,
	`CREATE TABLE IF NOT EXISTS thread_sends (
    id                TEXT PRIMARY KEY,
    sender_thread_id  TEXT NOT NULL,
    target_thread_id  TEXT NOT NULL,
    client_request_id TEXT,
    mode              TEXT NOT NULL,
    delivery          TEXT NOT NULL,
    turn_id           TEXT,
    message_excerpt   TEXT NOT NULL DEFAULT '',
    created_at        TEXT NOT NULL
);`,
	`CREATE INDEX IF NOT EXISTS idx_thread_sends_target ON thread_sends(target_thread_id, created_at)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_thread_sends_client_req ON thread_sends(sender_thread_id, target_thread_id, client_request_id) WHERE client_request_id IS NOT NULL AND client_request_id != ''`,
}

// Workspace strategy and ownership constants (D47, P17 §1).
const (
	WorkspaceStrategyWorktree         = "worktree"
	WorkspaceStrategyExistingWorktree = "existing_worktree"
	WorkspaceStrategyRoot             = "root"

	WorkspaceOwnershipOwned    = "owned"
	WorkspaceOwnershipExternal = "external"
	WorkspaceOwnershipRoot     = "root"
)

// v13Migration is the v12->v13 step (D47, P17 §3): workspace strategy & ownership on threads.
var v13Migration = []string{
	`ALTER TABLE threads ADD COLUMN workspace_strategy  TEXT NOT NULL DEFAULT 'worktree'`,
	`ALTER TABLE threads ADD COLUMN workspace_ownership TEXT NOT NULL DEFAULT 'owned'`,
}

// v14Migration is the v13->v14 step (D49, P19): fork/merge-back lineage columns
// on threads and durable editable follow-up queue table (queued_messages).
var v14Migration = []string{
	`ALTER TABLE threads ADD COLUMN forked_from_thread_id TEXT`,
	`ALTER TABLE threads ADD COLUMN forked_at_message_id  TEXT`,
	`ALTER TABLE threads ADD COLUMN merged_into_thread_id TEXT`,
	`ALTER TABLE threads ADD COLUMN merged_at             TEXT`,
	`CREATE TABLE IF NOT EXISTS queued_messages (
    id         TEXT PRIMARY KEY,
    thread_id  TEXT NOT NULL,
    position   INTEGER NOT NULL,
    text       TEXT NOT NULL,
    mode       TEXT NOT NULL DEFAULT 'queue',
    status     TEXT NOT NULL DEFAULT 'pending',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);`,
	`CREATE INDEX IF NOT EXISTS idx_queued_messages_thread_status_pos ON queued_messages(thread_id, status, position, created_at)`,
}

// v15Migration is the v14->v15 step: linked companion repositories
// (project-level defaults + materialized per-thread companion worktrees).
var v15Migration = []string{
	`CREATE TABLE IF NOT EXISTS project_companions (
    project_id           TEXT NOT NULL,
    companion_project_id TEXT NOT NULL,
    access               TEXT NOT NULL DEFAULT 'rw',
    created_at           TEXT NOT NULL,
    PRIMARY KEY (project_id, companion_project_id)
);`,
	`CREATE INDEX IF NOT EXISTS idx_project_companions_companion ON project_companions(companion_project_id)`,
	`CREATE TABLE IF NOT EXISTS thread_companions (
    thread_id            TEXT NOT NULL,
    companion_project_id TEXT NOT NULL,
    name                 TEXT NOT NULL,
    access               TEXT NOT NULL DEFAULT 'rw',
    branch               TEXT NOT NULL DEFAULT '',
    base_branch          TEXT NOT NULL DEFAULT '',
    worktree_path        TEXT NOT NULL,
    created_at           TEXT NOT NULL,
    PRIMARY KEY (thread_id, companion_project_id)
);`,
	`CREATE INDEX IF NOT EXISTS idx_thread_companions_thread ON thread_companions(thread_id)`,
}

// v16Migration is the v15->v16 step: bounded loop runs/iterations and event
// automation rules/runs.
var v16Migration = append(append([]string(nil), LoopsSchemaDDL...), AutomationsSchemaDDL...)

// v17Migration is the v16->v17 step: optional cross-model reviewer on loop
// runs (implement-review-fix review_harness / review_model).
var v17Migration = []string{
	`ALTER TABLE loop_runs ADD COLUMN review_harness TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE loop_runs ADD COLUMN review_model TEXT NOT NULL DEFAULT ''`,
}

// v18Migration is the v17->v18 step (P7.1): structured delegation & handoff
// fields on child_tasks. All nullable; pre-existing rows scan as zero values.
var v18Migration = []string{
	`ALTER TABLE child_tasks ADD COLUMN squad_role TEXT`,
	`ALTER TABLE child_tasks ADD COLUMN harness_id TEXT`,
	`ALTER TABLE child_tasks ADD COLUMN commit_sha TEXT`,
	`ALTER TABLE child_tasks ADD COLUMN files_changed_json TEXT`,
}

// v19Migration is the v18->v19 step (P9.1): durable child-apply state. Both
// columns are nullable; rows never applied (and every pre-v19 row) scan as "".
var v19Migration = []string{
	`ALTER TABLE child_tasks ADD COLUMN applied_sha TEXT`,
	`ALTER TABLE child_tasks ADD COLUMN applied_at TEXT`,
}

// v20Migration is the v19->v20 step (D56): turn-scoped secret leases on
// secret_requests and secret_refs. Additive only — existing rows default to
// reuse_scope='once', session_id=NULL, use_count=0. Strict D15 invariant
// preserved: zero secret bytes ever enter state.sqlite.
var v20Migration = []string{
	`ALTER TABLE secret_requests ADD COLUMN reuse_scope TEXT NOT NULL DEFAULT 'once'`,
	`ALTER TABLE secret_refs ADD COLUMN reuse_scope TEXT NOT NULL DEFAULT 'once'`,
	`ALTER TABLE secret_refs ADD COLUMN session_id TEXT`,
	`ALTER TABLE secret_refs ADD COLUMN use_count INTEGER NOT NULL DEFAULT 0`,
	`CREATE INDEX IF NOT EXISTS idx_secret_refs_session ON secret_refs(session_id, state) WHERE session_id IS NOT NULL`,
}

// v21Migration is the v20->v21 step: record caller thread lineage on threads
// created via thread_launch so the upper-right Sub-agents rail surfaces
// launched threads alongside child_tasks while keeping their top-level
// capabilities intact.
var v21Migration = []string{
	`ALTER TABLE threads ADD COLUMN launched_by_thread_id TEXT`,
	`CREATE INDEX IF NOT EXISTS idx_threads_launched_by ON threads(launched_by_thread_id) WHERE launched_by_thread_id IS NOT NULL`,
}

// v22Migration is the v21->v22 step: explicit editable display name on
// projects. Additive only — existing rows default to ” (UI/API falls back
// to path basename).
var v22Migration = []string{
	`ALTER TABLE projects ADD COLUMN name TEXT NOT NULL DEFAULT ''`,
}

// v23Migration is the v22->v23 step (four modes): thread kind
// (project|chat|design|tomte), the source thread a thread was derived from,
// a pinned flag, and the tomtes table. Additive only — every existing thread
// backfills to kind 'project', pinned 0.
var v23Migration = append([]string{
	`ALTER TABLE threads ADD COLUMN kind TEXT NOT NULL DEFAULT 'project'`,
	`ALTER TABLE threads ADD COLUMN source_thread_id TEXT`,
	`ALTER TABLE threads ADD COLUMN pinned INTEGER NOT NULL DEFAULT 0`,
	`CREATE INDEX IF NOT EXISTS idx_threads_kind ON threads(kind, archived_at, created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_threads_source ON threads(source_thread_id) WHERE source_thread_id IS NOT NULL`,
}, TomtesSchemaDDL...)

// v24Migration is the v23->v24 step: the tomte_skills table (Tomte skills
// library). Strictly additive — CREATE TABLE IF NOT EXISTS only, no column
// changes, so a downgrade test or a partial migration stays clean.
var v24Migration = append([]string(nil), TomteSkillsSchemaDDL...)

// v25Migration is the v24->v25 step: the per-Tomte voice preference column.
// Strictly additive; a pre-v25 row reads with the column default ”.
var v25Migration = []string{
	`ALTER TABLE tomtes ADD COLUMN voice TEXT NOT NULL DEFAULT ''`,
}

// v26Migration is the v25->v26 step: the PR author login column. Strictly
// additive; the migration runner already skips a duplicate-column ALTER, so
// it stays idempotent. A pre-v26 row reads with the column default "".
var v26Migration = []string{
	`ALTER TABLE thread_pull_requests ADD COLUMN author TEXT NOT NULL DEFAULT ''`,
}

// v27Migration is the v26->v27 step: the multi-user auth layout (users,
// auth_sessions, user_secrets, project_members). Strictly additive —
// CREATE TABLE IF NOT EXISTS only; D15 posture preserved (no raw secret
// bytes in SQLite: session rows carry SHA-256 token hashes, secret rows
// carry auth.SecretBox ciphertext).
var v27Migration = append([]string(nil), UsersSchemaDDL...)

// v28Migration is the v27->v28 step (Wave B1, Audit #4 P0-1): the creating
// thread snapshot on scheduled_tasks so dispatch can clamp a stale task
// access_mode against the creating thread's current mode. Strictly additive;
// pre-v28 rows keep NULL and are clamped to the server default instead.
var v28Migration = []string{
	`ALTER TABLE scheduled_tasks ADD COLUMN created_by_thread_id TEXT`,
	`CREATE INDEX IF NOT EXISTS idx_scheduled_tasks_creator ON scheduled_tasks(created_by_thread_id) WHERE created_by_thread_id IS NOT NULL`,
}

// v29Migration is the v28->v29 step: the rail_widgets table for right-rail
// custom widgets. Strictly additive — CREATE TABLE/INDEX IF NOT EXISTS only.
var v29Migration = append([]string(nil), RailWidgetsSchemaDDL...)

// v30Migration is the v29->v30 step (Wave 3.7 QA Track Q3 fix 4): a
// last-activity timestamp on threads. Strictly additive — pre-v30 rows keep
// NULL and the UI falls back to created_at. SetThreadSession stamps it on
// every turn start/finish, so a project with an old but actively-messaged
// thread stays in the sidebar's Active group.
var v30Migration = []string{
	`ALTER TABLE threads ADD COLUMN updated_at TEXT`,
}

// Thread kinds. Everything created before v23 is a project thread.
const (
	ThreadKindProject = "project"
	ThreadKindChat    = "chat"
	ThreadKindDesign  = "design"
	ThreadKindTomte   = "tomte"
	// ThreadKindScheduled marks threads a scheduled task spawned for its own
	// runs (Backend PR A: dedicated Scheduled threads & Tomte isolation).
	// Tomte schedules never carry this kind — they stay kind "tomte".
	ThreadKindScheduled = "scheduled"

	// ChatScratchProjectID is the built-in hidden project that anchors chat
	// threads; ListProjects never returns it, GetProject does.
	ChatScratchProjectID = "__chat__"
)

// NormalizeThreadKind maps a thread kind onto its canonical stored value: the
// empty kind reads as "project" (everything created before v23 is a project
// thread), and every known kind — including "scheduled" — is recognized
// verbatim. An unrecognized kind falls back to "project" so a stray value can
// never widen the four-modes (now five) surface. This is the single
// normalization point CreateThread and UpdateThread funnel through; existing
// project/chat/design/tomte behavior is unchanged.
func NormalizeThreadKind(kind string) string {
	switch kind {
	case "", ThreadKindProject:
		return ThreadKindProject
	case ThreadKindChat:
		return ThreadKindChat
	case ThreadKindDesign:
		return ThreadKindDesign
	case ThreadKindTomte:
		return ThreadKindTomte
	case ThreadKindScheduled:
		return ThreadKindScheduled
	default:
		return ThreadKindProject
	}
}

// ValidThreadKind reports whether kind is a recognized thread kind ("" is not
// a kind; unset reads as project via NormalizeThreadKind).
func ValidThreadKind(kind string) bool {
	switch kind {
	case ThreadKindProject, ThreadKindChat, ThreadKindDesign, ThreadKindTomte, ThreadKindScheduled:
		return true
	default:
		return false
	}
}

// --- resource types (the contract's shapes; the JSON tags are the wire) ----

// Project is the contract's project resource (WORKBENCH_SERVER_API_v1.md).
// RepoURL is the SCM project's clone target (Phase 4, Task 4.4): read-only
// on the wire (null for local projects) — the operator-supplied URL the
// read surface echoes; never a credential (the token is header-plumbed,
// never in the URL).
type Project struct {
	ID           string  `json:"id"`
	Name         string  `json:"name,omitempty"`
	Path         string  `json:"path"`
	RepoURL      *string `json:"repo_url"`
	GitRemoteURL string  `json:"git_remote_url,omitempty"`
	IsGitRepo    bool    `json:"is_git_repo"`
	DefaultModel string  `json:"default_model"`
	CreatedAt    string  `json:"created_at"`
	// The contract (WORKBENCH_SERVER_API_v1.md) carries archived_at present
	// with null until archived — no omitempty, matching session/model_override.
	ArchivedAt *string `json:"archived_at"`
	// SortKey is the Phase 9 drag-reorder key (Task 9.2): unique per live
	// list by convention, not a DB unique. 0 for pre-9 projects.
	SortKey int `json:"sort_key"`
	// Companions are linked companion repositories (derived at read time).
	Companions []ProjectCompanion `json:"companions,omitempty"`
}

// Thread is the contract's thread resource (WORKBENCH_SERVER_API_v1.md).
// Session is the embedded live-session summary; it is null while no session
// runs.
//
// ParentThreadID is the Phase 5 parent↔child link (stop-and-ask #1): the
// id of the parent thread for child threads, nil otherwise (and nil for
// all pre-5 threads). Read-only on the wire: the link is structural
// identity, set once at child-thread create, never updated.
type Thread struct {
	ID             string          `json:"id"`
	ProjectID      string          `json:"project_id"`
	Title          string          `json:"title"`
	Branch         string          `json:"branch"`
	BaseBranch     string          `json:"base_branch"`
	WorktreePath   string          `json:"worktree_path"`
	ModelOverride  *string         `json:"model_override"`
	Session        *SessionSummary `json:"session"`
	CreatedAt      string          `json:"created_at"`
	ParentThreadID *string         `json:"parent_thread_id"`
	// Phase 9 selectors (Task 9.2): the NEXT turn's endpoint / effort /
	// access, snapshotted onto the turn at send time. EndpointID and Effort
	// are nil while unset; AccessMode is 'standard' for all pre-9 threads
	// (the column default) and one of unmanaged|standard|managed.
	EndpointID *string `json:"endpoint_id"`
	Effort     *string `json:"effort"`
	AccessMode string  `json:"access_mode"`
	// HarnessID is the loop the thread's turns run on (D40): "native" (the
	// column default) or a plugin manifest id. HarnessSessionRef is that
	// harness's own session id, kept for resume; internal, not on the wire.
	HarnessID         string  `json:"harness_id"`
	HarnessSessionRef *string `json:"-"`
	// Contract: present with null until archived (see Project.ArchivedAt).
	ArchivedAt *string `json:"archived_at"`
	// P12 (D42): derived from thread_pull_requests at read time (never stored
	// on threads, so it cannot drift from active watches).
	AttentionState string `json:"attention_state,omitempty"`
	WatchedPRCount int    `json:"watched_pr_count,omitempty"`
	// P16 (D46): derived from user_questions at read time.
	PendingQuestionCount int `json:"pending_question_count,omitempty"`
	// P17 (D47): persisted workspace strategy & ownership, plus derived shared count.
	WorkspaceStrategy      string `json:"workspace_strategy"`
	WorkspaceOwnership     string `json:"workspace_ownership"`
	SharedWorkspaceThreads int    `json:"shared_workspace_threads,omitempty"`
	// P19 (D49): fork/merge-back lineage and derived pending follow-up queue count.
	ForkedFromThreadID *string `json:"forked_from_thread_id,omitempty"`
	// LaunchedByThreadID records the calling thread when created via thread_launch.
	LaunchedByThreadID *string `json:"launched_by_thread_id,omitempty"`
	ForkedAtMessageID  *string `json:"forked_at_message_id,omitempty"`
	MergedIntoThreadID *string `json:"merged_into_thread_id,omitempty"`
	MergedAt           *string `json:"merged_at,omitempty"`
	QueuedMessageCount int     `json:"queued_message_count,omitempty"`
	// Companions are materialized per-thread companion worktrees (derived at read time).
	Companions []ThreadCompanion `json:"companions,omitempty"`
	// v23 (four modes): Kind is project|chat|design|tomte, extended by
	// scheduled (Backend PR A; unset reads as project); SourceThreadID is the
	// thread this one was derived from;
	// Pinned floats the thread first in kind listings.
	Kind           string  `json:"kind"`
	SourceThreadID *string `json:"source_thread_id,omitempty"`
	Pinned         bool    `json:"pinned,omitempty"`
	// Derived subagent metadata (workbench-008, computed at read time by
	// annotateThread so it cannot drift from live session/task/hold state).
	IsSubagent           bool   `json:"is_subagent,omitempty"`
	AutoHideOnComplete   bool   `json:"auto_hide_on_complete,omitempty"`
	SubagentStatus       string `json:"subagent_status,omitempty"`
	PendingDecisionCount int    `json:"pending_decision_count,omitempty"`
	PendingSecretCount   int    `json:"pending_secret_count,omitempty"`
	SquadRole            string `json:"squad_role,omitempty"`
	LastSessionStatus    string `json:"last_session_status,omitempty"`
	LastSessionModel     string `json:"last_session_model,omitempty"`
	// LastSessionFinishedAt dates a failed subagent's failure (read-time only,
	// never persisted) so the sidebar can age stale failures out.
	LastSessionFinishedAt string `json:"last_session_finished_at,omitempty"`
	// UpdatedAt is the thread's last-activity timestamp (Wave 3.7 QA): stamped
	// by SetThreadSession on every live-session change, so a thread that keeps
	// receiving turns never ages out of the sidebar's 24h Active grouping even
	// when its created_at is days old. Empty until first stamped (pre-v30 rows)
	// or never active; the UI falls back to created_at.
	UpdatedAt string `json:"updated_at,omitempty"`
}

type SessionSummary struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	StartedAt string `json:"started_at"`
	Model     string `json:"model"`
}

// Session is the contract's session resource.
//
// Child is Phase 5 depth enforcement (structural, not a counter): a child
// session's registry never carries the task tool, so grandchildren are
// "unknown tool". Persisted (not on the wire) so recovery and the
// walkthrough can distinguish child sessions after a restart.
type Session struct {
	ID       string `json:"id"`
	ThreadID string `json:"thread_id"`
	Status   string `json:"status"` // running | stopping | finished | error
	Task     string `json:"task"`
	Child    bool   `json:"-"`
	Model    string `json:"model"`
	// Mode is the session's policy mode (policy contract §6, §7):
	// unmanaged | standard | managed. Recorded as evidence; immutable for
	// the session's lifetime.
	Mode         string  `json:"mode"`
	StartedAt    string  `json:"started_at"`
	FinishedAt   *string `json:"finished_at,omitempty"`
	FinalContent *string `json:"final_content,omitempty"`
	Error        *string `json:"error,omitempty"`
}

// Store is the server's persistence seam. The in-memory Phase 2 reference
// implementation lives in cmd/workbench-server; this package's DB is the
// server's store (Phase 4, Task 4.1).
type Store interface {
	CreateProject(p Project) (Project, error)
	ListProjects() []Project
	GetProject(id string) (Project, bool)
	UpdateProject(id, name string, repoURL *string, defaultModel string) (Project, error)
	ArchiveProject(id string) error
	UnarchiveProject(id string) error
	// UpdateProjectSortKey sets the project's drag-reorder key (Phase 9,
	// Task 9.6): the rail's project order is sort_key, then created_at, id.
	// The key is unique per live list by convention (the reorder endpoint
	// renumbers), not a DB unique.
	UpdateProjectSortKey(id string, key int) error

	CreateThread(th Thread) (Thread, error)
	UpdateThread(th Thread) error
	DeleteThread(id string) error
	// PurgeThread deletes a thread with its turns and messages (one
	// transaction); events, approval records and sessions are kept.
	PurgeThread(id string) error
	ListThreads(projectID string) []Thread
	GetThread(id string) (Thread, bool)
	ListChildThreads(parentThreadID string) []Thread
	ArchiveThread(id string) error
	// UnarchiveThread clears archived_at so the thread is live again.
	// A missing thread is NotFound. A thread that is not archived is Conflict.
	UnarchiveThread(id string) error
	SetThreadSession(threadID string, sum SessionSummary) error

	CreateSession(s Session) (Session, error)
	ListSessions(threadID string) []Session
	ListSessionsByStatus(status string) []Session
	GetSession(id string) (Session, bool)
	UpdateSession(s Session) error
}

// --- errors ------------------------------------------------------------------

// Conflict is the store's 409: a rule the operator tripped (duplicate live
// path, re-archive, ...). The server maps it to the contract's conflict
// error.
type Conflict string

func (e Conflict) Error() string { return string(e) }

// NotFound is the store's 404.
type NotFound string

func (e NotFound) Error() string { return string(e) }

// Fault is a persistence fault: the database could not complete the
// operation. Methods with an error return return it; methods without one
// (List/Get) panic with it — a silent empty result is the failure the D29
// Option-C posture forbids. The server's recover middleware turns a Fault at
// the HTTP seam into a loud persist.fault event + 500.
type Fault struct {
	Op  string
	Err error
}

func (f Fault) Error() string { return "persistence fault (" + f.Op + "): " + f.Err.Error() }
func (f Fault) Unwrap() error { return f.Err }

// --- the store ----------------------------------------------------------------

// DB is the SQLite Store. One serialized connection (WAL): the server is the
// single writer, and serializing on one connection makes multi-statement
// operations race-free without an app-level lock (donor pattern).
type DB struct {
	db *sql.DB

	seqMu sync.Mutex
	seq   map[string]int // per-kind id counter, continued past the stored max at open
}

// accessIndexes are indexes that only make existing queries faster. They are
// created on every open, outside the versioned schema: an index changes no
// table layout, so it needs no user_version bump, and an older binary (the
// rollback copy) still opens a database that has them.
//
// idx_events_session: a thread's transcript reads each turn's events by
// session. Without it every turn was a scan of the whole event log, so a
// long thread on a busy server took seconds to open.
var accessIndexes = []string{
	`CREATE INDEX IF NOT EXISTS idx_events_session ON events(session_id, id)`,
	`CREATE INDEX IF NOT EXISTS idx_events_thread ON events(thread_id, id) WHERE thread_id IS NOT NULL`,
	`CREATE INDEX IF NOT EXISTS idx_threads_project_worktree ON threads(project_id, worktree_path) WHERE archived_at IS NULL`,
	`CREATE INDEX IF NOT EXISTS idx_approval_records_thread_status ON approval_records(thread_id, status)`,
	`CREATE INDEX IF NOT EXISTS idx_thread_prs_thread_watch ON thread_pull_requests(thread_id, watch_state)`,
	`CREATE INDEX IF NOT EXISTS idx_child_tasks_child_thread ON child_tasks(child_thread_id, created_at, id)`,
}

// New opens (creating if needed) the state database at path and runs the
// forward-only schema check. A DB with a user_version newer than this binary
// refuses to open.
func New(path string) (*DB, error) {
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)" +
		"&_pragma=synchronous(NORMAL)" +
		"&_pragma=cache_size(-64000)" +
		"&_pragma=temp_store(MEMORY)" +
		"&_pragma=journal_size_limit(67109120)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxIdleTime(0)
	db.SetConnMaxLifetime(0)

	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	if v > schemaVersion {
		_ = db.Close()
		return nil, fmt.Errorf("state.sqlite schema version %d is newer than this binary supports (%d); refusing to open", v, schemaVersion)
	}
	if v < schemaVersion {
		tx, err := db.Begin()
		if err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("begin schema transaction in %s: %w", path, err)
		}
		fail := func(err error) (*DB, error) {
			_ = tx.Rollback()
			_ = db.Close()
			return nil, err
		}
		// Re-read user_version inside the transaction so a concurrent opener
		// that finished migrating first cannot cause steps to run twice.
		if err := tx.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
			return fail(fmt.Errorf("read schema version in %s: %w", path, err))
		}
		if v > schemaVersion {
			return fail(fmt.Errorf("state.sqlite schema version %d is newer than this binary supports (%d); refusing to open", v, schemaVersion))
		}
		if v == schemaVersion {
			_ = tx.Rollback()
		} else {
			if v == 0 {
				if _, err := tx.Exec(schemaDDL); err != nil {
					return fail(fmt.Errorf("create schema in %s: %w", path, err))
				}
				var initStmts []string
				for _, m := range [][]string{v4Migration, v5Migration, v6Migration, v7Migration, v8Migration, v9Migration, v10Migration, v11Migration, v12Migration, v13Migration, v14Migration, v15Migration, v16Migration, v17Migration, v18Migration, v19Migration, v20Migration, v21Migration, v22Migration, v23Migration, v24Migration, v25Migration, v26Migration, v27Migration, v28Migration, v29Migration, v30Migration} {
					initStmts = append(initStmts, m...)
				}
				for _, stmt := range initStmts {
					if _, err := tx.Exec(stmt); err != nil {
						// A fresh DB runs every migration after the base DDL; an
						// additive ALTER TABLE whose column already exists (e.g. the
						// v25 voice column that TomtesSchemaDDL now carries) is the
						// expected duplicate, not a fault.
						if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(stmt)), "ALTER TABLE ") &&
							strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
							continue
						}
						return fail(fmt.Errorf("create schema in %s: %w", path, err))
					}
				}
			} else {
				v2Migration := []string{
					`ALTER TABLE threads ADD COLUMN parent_thread_id TEXT`,
					`ALTER TABLE sessions ADD COLUMN child INTEGER NOT NULL DEFAULT 0`,
				}
				allSteps := [][]string{
					nil,          // 0 (unused here)
					v2Migration,  // 1 -> 2
					v3Migration,  // 2 -> 3
					v4Migration,  // 3 -> 4
					v5Migration,  // 4 -> 5
					v6Migration,  // 5 -> 6
					v7Migration,  // 6 -> 7
					v8Migration,  // 7 -> 8
					v9Migration,  // 8 -> 9
					v10Migration, // 9 -> 10
					v11Migration, // 10 -> 11
					v12Migration, // 11 -> 12
					v13Migration, // 12 -> 13
					v14Migration, // 13 -> 14
					v15Migration, // 14 -> 15
					v16Migration, // 15 -> 16
					v17Migration, // 16 -> 17
					v18Migration, // 17 -> 18
					v19Migration, // 18 -> 19
					v20Migration, // 19 -> 20
					v21Migration, // 20 -> 21
					v22Migration, // 21 -> 22
					v23Migration, // 22 -> 23
					v24Migration, // 23 -> 24
					v25Migration, // 24 -> 25
					v26Migration, // 25 -> 26
					v27Migration, // 26 -> 27
					v28Migration, // 27 -> 28
					v29Migration, // 28 -> 29
					v30Migration, // 29 -> 30
				}
				var stmts []string
				for step := v; step < schemaVersion; step++ {
					stmts = append(stmts, allSteps[step]...)
				}
				for _, stmt := range stmts {
					if _, err := tx.Exec(stmt); err != nil {
						// Make additive ALTER TABLE ... ADD COLUMN steps idempotent (matching
						// CREATE TABLE IF NOT EXISTS for partial migrations and downgrade tests).
						if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(stmt)), "ALTER TABLE ") &&
							strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
							continue
						}
						return fail(fmt.Errorf("migrate schema to v%d in %s: %w", schemaVersion, path, err))
					}
				}
			}
			if _, err := tx.Exec(`PRAGMA user_version = ` + strconv.Itoa(schemaVersion)); err != nil {
				return fail(fmt.Errorf("set schema version in %s: %w", path, err))
			}
			if err := tx.Commit(); err != nil {
				return fail(fmt.Errorf("commit schema in %s: %w", path, err))
			}
		}
	}

	for _, stmt := range accessIndexes {
		if _, err := db.Exec(stmt); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("create index in %s: %w", path, err)
		}
	}

	d := &DB{db: db, seq: map[string]int{}}
	if err := d.loadSeqs(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return d, nil
}

// Close releases the database handle (a WAL checkpoint on close).
func (d *DB) Close() error { return d.db.Close() }

// loadSeqs continues each kind's id counter past the stored max (the schema
// doc's hygiene line: the hex suffix already makes a collision impossible;
// this keeps the seq meaningful across restarts).
func (d *DB) loadSeqs() error {
	for kind, table := range map[string]string{
		"p": "projects", "t": "threads", "s": "sessions", "d": "approval_records",
		"e": "inference_endpoints", "u": "turns", "m": "messages", "mc": "mcp_servers",
		"ct": "child_tasks", "pr": "thread_pull_requests", "pw": "pr_wakes",
		"sr": "secret_requests", "sref": "secret_refs",
		"st": "scheduled_tasks", "srn": "scheduled_task_runs",
		"va": "visual_artifacts",
		"uq": "user_questions", "ts": "thread_sends",
		"qm": "queued_messages", "tomte": "tomtes", "tskill": "tomte_skills",
		"rw": "rail_widgets",
	} {
		rows, err := d.db.Query(`SELECT id FROM ` + table)
		if err != nil {
			return fmt.Errorf("load %s seq: %w", kind, err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return fmt.Errorf("load %s seq: %w", kind, err)
			}
			if n := idSeq(id, kind); n > d.seq[kind] {
				d.seq[kind] = n
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("load %s seq: %w", kind, err)
		}
		rows.Close()
	}
	return nil
}

// idSeq extracts the <seq> from <kind>_<seq>_<hex8>. A malformed id is
// skipped, not fatal: the store is the only writer, and the hex suffix makes
// a collision impossible regardless.
func idSeq(id, kind string) int {
	rest, ok := strings.CutPrefix(id, kind+"_")
	if !ok {
		return 0
	}
	seqStr, _, ok := strings.Cut(rest, "_")
	if !ok {
		return 0
	}
	n, _ := strconv.Atoi(seqStr)
	return n
}

// nextID mints one opaque id: <kind>_<seq>_<8 hex of crypto/rand>. The hex
// suffix is the cross-run collision guard (D39): the worktree/branch layout
// derives from the ids, so a restart must not reuse a prior run's ids.
// Failure is loud: an id without its random component could collide across
// server runs, so the create fails instead of proceeding.
func (d *DB) nextID(kind string) (string, error) {
	d.seqMu.Lock()
	d.seq[kind]++
	n := d.seq[kind]
	d.seqMu.Unlock()

	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", Fault{Op: "id " + kind, Err: err}
	}
	return fmt.Sprintf("%s_%d_%s", kind, n, hex.EncodeToString(b[:])), nil
}

// --- helpers -------------------------------------------------------------------

func now() string { return time.Now().UTC().Format(time.RFC3339) }

func nullStr(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

// strPtr is the inverse for the empty-string-is-NULL convention: "" stores
// as NULL (an absent value), a non-empty string as itself.
func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// sessionJSON is the thread's live-session summary as its stored JSON column
// (NULL while none).
func sessionJSON(sum *SessionSummary) (any, error) {
	if sum == nil {
		return nil, nil
	}
	raw, err := json.Marshal(sum)
	if err != nil {
		return nil, err
	}
	return string(raw), nil
}

// isUniqueViolation recognizes the driver's UNIQUE-constraint failure (the
// live-path index's backstop; with the single serialized connection the
// pre-check makes it a dead path, but the mapping keeps the error honest).
func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// --- row scanning ----------------------------------------------------------------

const projectCols = `id, name, path, repo_url, is_git_repo, default_model, created_at, archived_at, sort_key`

func scanProject(sc interface{ Scan(...any) error }) (Project, error) {
	var p Project
	var repoURL, archived sql.NullString
	var isGit int
	if err := sc.Scan(&p.ID, &p.Name, &p.Path, &repoURL, &isGit, &p.DefaultModel, &p.CreatedAt, &archived, &p.SortKey); err != nil {
		return Project{}, err
	}
	if repoURL.Valid {
		s := repoURL.String
		p.RepoURL = &s
	}
	if archived.Valid {
		s := archived.String
		p.ArchivedAt = &s
	}
	p.IsGitRepo = isGit != 0
	return p, nil
}

const threadCols = `id, project_id, title, branch, base_branch, worktree_path, model_override, live_session, created_at, archived_at, parent_thread_id, endpoint_id, effort, access_mode, harness_id, harness_session_ref, workspace_strategy, workspace_ownership, forked_from_thread_id, forked_at_message_id, merged_into_thread_id, merged_at, launched_by_thread_id, kind, source_thread_id, pinned, updated_at`

func scanThread(sc interface{ Scan(...any) error }) (Thread, error) {
	var th Thread
	var modelOverride, liveSession, archived, parent, endpoint, effort, harnessRef, forkedFrom, forkedAtMsg, mergedInto, mergedAt, launchedBy, sourceThread, updatedAt sql.NullString
	var pinned int
	if err := sc.Scan(&th.ID, &th.ProjectID, &th.Title, &th.Branch, &th.BaseBranch, &th.WorktreePath, &modelOverride, &liveSession, &th.CreatedAt, &archived, &parent, &endpoint, &effort, &th.AccessMode, &th.HarnessID, &harnessRef, &th.WorkspaceStrategy, &th.WorkspaceOwnership, &forkedFrom, &forkedAtMsg, &mergedInto, &mergedAt, &launchedBy, &th.Kind, &sourceThread, &pinned, &updatedAt); err != nil {
		return Thread{}, err
	}
	th.Pinned = pinned != 0
	if updatedAt.Valid {
		th.UpdatedAt = updatedAt.String
	}
	if sourceThread.Valid {
		s := sourceThread.String
		th.SourceThreadID = &s
	}
	if launchedBy.Valid {
		s := launchedBy.String
		th.LaunchedByThreadID = &s
	}
	if forkedFrom.Valid {
		s := forkedFrom.String
		th.ForkedFromThreadID = &s
	}
	if forkedAtMsg.Valid {
		s := forkedAtMsg.String
		th.ForkedAtMessageID = &s
	}
	if mergedInto.Valid {
		s := mergedInto.String
		th.MergedIntoThreadID = &s
	}
	if mergedAt.Valid {
		s := mergedAt.String
		th.MergedAt = &s
	}
	if harnessRef.Valid {
		s := harnessRef.String
		th.HarnessSessionRef = &s
	}
	if parent.Valid {
		s := parent.String
		th.ParentThreadID = &s
	}
	if endpoint.Valid {
		s := endpoint.String
		th.EndpointID = &s
	}
	if effort.Valid {
		s := effort.String
		th.Effort = &s
	}
	if modelOverride.Valid {
		s := modelOverride.String
		th.ModelOverride = &s
	}
	if liveSession.Valid {
		var sum SessionSummary
		if err := json.Unmarshal([]byte(liveSession.String), &sum); err != nil {
			return Thread{}, fmt.Errorf("thread %s live_session: %w", th.ID, err)
		}
		th.Session = &sum
	}
	if archived.Valid {
		s := archived.String
		th.ArchivedAt = &s
	}
	return th, nil
}

const sessionCols = `id, thread_id, status, task, model, mode, started_at, finished_at, final_content, error, child`

func scanSession(sc interface{ Scan(...any) error }) (Session, error) {
	var s Session
	var finished, final, errText sql.NullString
	var child int
	if err := sc.Scan(&s.ID, &s.ThreadID, &s.Status, &s.Task, &s.Model, &s.Mode, &s.StartedAt, &finished, &final, &errText, &child); err != nil {
		return Session{}, err
	}
	s.Child = child != 0
	if finished.Valid {
		v := finished.String
		s.FinishedAt = &v
	}
	if final.Valid {
		v := final.String
		s.FinalContent = &v
	}
	if errText.Valid {
		v := errText.String
		s.Error = &v
	}
	return s, nil
}

// --- projects ---------------------------------------------------------------------

func (d *DB) CreateProject(p Project) (Project, error) {
	var n int
	if err := d.db.QueryRow(`SELECT COUNT(*) FROM projects WHERE path=? AND archived_at IS NULL`, p.Path).Scan(&n); err != nil {
		return Project{}, Fault{Op: "create project", Err: err}
	}
	if n > 0 {
		return Project{}, Conflict("a project is already open at " + p.Path)
	}
	id, err := d.nextID("p")
	if err != nil {
		return Project{}, err
	}
	p.ID = id
	p.Name = strings.TrimSpace(p.Name)
	p.CreatedAt = now()
	_, err = d.db.Exec(`INSERT INTO projects(id,name,path,repo_url,is_git_repo,default_model,created_at,archived_at,sort_key) VALUES(?,?,?,?,?,?,?,?,?)`,
		p.ID, p.Name, p.Path, nullStr(p.RepoURL), boolInt(p.IsGitRepo), p.DefaultModel, p.CreatedAt, nullStr(p.ArchivedAt), p.SortKey)
	if err != nil {
		if isUniqueViolation(err) {
			return Project{}, Conflict("a project is already open at " + p.Path)
		}
		return Project{}, Fault{Op: "create project", Err: err}
	}
	return p, nil
}

// ListProjects returns every project (except the hidden chat scratch project)
// in the rail's order: sort_key (the
// Phase 9 drag-reorder key) first, then created_at, id. Pre-9.6 projects all
// carry sort_key 0, so they read in creation order exactly as before.
func (d *DB) ListProjects() []Project {
	rows, err := d.db.Query(`SELECT `+projectCols+` FROM projects WHERE id <> ? ORDER BY sort_key, created_at, id`, ChatScratchProjectID)
	if err != nil {
		panic(Fault{Op: "list projects", Err: err})
	}
	defer rows.Close()
	out := []Project{}
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			panic(Fault{Op: "list projects", Err: err})
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list projects", Err: err})
	}
	return out
}

func (d *DB) GetProject(id string) (Project, bool) {
	row := d.db.QueryRow(`SELECT `+projectCols+` FROM projects WHERE id=?`, id)
	p, err := scanProject(row)
	if err == sql.ErrNoRows {
		return Project{}, false
	}
	if err != nil {
		panic(Fault{Op: "get project " + id, Err: err})
	}
	return p, true
}

// UpdateProject updates a project's display name, optional repo_url, and
// default_model. Returns NotFound if id does not exist.
func (d *DB) UpdateProject(id, name string, repoURL *string, defaultModel string) (Project, error) {
	if repoURL != nil && strings.TrimSpace(*repoURL) == "" {
		repoURL = nil
	} else if repoURL != nil {
		trimmed := strings.TrimSpace(*repoURL)
		repoURL = &trimmed
	}
	res, err := d.db.Exec(
		`UPDATE projects SET name=?, repo_url=?, default_model=? WHERE id=?`,
		strings.TrimSpace(name), nullStr(repoURL), strings.TrimSpace(defaultModel), id,
	)
	if err != nil {
		return Project{}, Fault{Op: "update project " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Project{}, NotFound("project " + id)
	}
	p, ok := d.GetProject(id)
	if !ok {
		return Project{}, NotFound("project " + id)
	}
	return p, nil
}

func (d *DB) ArchiveProject(id string) error {
	p, ok := d.GetProject(id)
	if !ok {
		return NotFound("project " + id)
	}
	if p.ArchivedAt != nil {
		return Conflict("project " + id + " is already archived")
	}
	if _, err := d.db.Exec(`UPDATE projects SET archived_at=? WHERE id=?`, now(), id); err != nil {
		return Fault{Op: "archive project " + id, Err: err}
	}
	return nil
}

// UnarchiveProject clears archived_at: the project is live again and
// takes new threads. Its threads keep their own archive state.
func (d *DB) UnarchiveProject(id string) error {
	p, ok := d.GetProject(id)
	if !ok {
		return NotFound("project " + id)
	}
	if p.ArchivedAt == nil {
		return Conflict("project " + id + " is not archived")
	}
	if _, err := d.db.Exec(`UPDATE projects SET archived_at=NULL WHERE id=?`, id); err != nil {
		if isUniqueViolation(err) {
			return Conflict("a project is already open at " + p.Path)
		}
		return Fault{Op: "unarchive project " + id, Err: err}
	}
	return nil
}

// UpdateProjectSortKey sets the project's drag-reorder key (Phase 9, Task
// 9.6). The reorder endpoint renumbers the live list, so the key is unique
// per live list by convention; this method writes one row.
func (d *DB) UpdateProjectSortKey(id string, key int) error {
	res, err := d.db.Exec(`UPDATE projects SET sort_key=? WHERE id=?`, key, id)
	if err != nil {
		return Fault{Op: "update project sort_key " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("project " + id)
	}
	return nil
}

// --- threads ------------------------------------------------------------------------

func (d *DB) CreateThread(th Thread) (Thread, error) {
	if th.ID != "" {
		var n int
		if err := d.db.QueryRow(`SELECT COUNT(*) FROM threads WHERE id=?`, th.ID).Scan(&n); err != nil {
			return Thread{}, Fault{Op: "create thread", Err: err}
		}
		if n > 0 {
			return Thread{}, Conflict("thread " + th.ID + " already exists")
		}
	}
	id, err := d.nextID("t")
	if err != nil {
		return Thread{}, err
	}
	th.ID = id
	th.CreatedAt = now()
	// The column is NOT NULL DEFAULT 'standard'; an unset selector reads
	// back as the default, so the struct and the row agree.
	if th.AccessMode == "" {
		th.AccessMode = "standard"
	}
	if th.HarnessID == "" {
		th.HarnessID = "native"
	}
	if th.WorkspaceStrategy == "" {
		th.WorkspaceStrategy = WorkspaceStrategyWorktree
	}
	if th.WorkspaceOwnership == "" {
		th.WorkspaceOwnership = WorkspaceOwnershipOwned
	}
	th.Kind = NormalizeThreadKind(th.Kind)
	sum, err := sessionJSON(th.Session)
	if err != nil {
		return Thread{}, Fault{Op: "create thread", Err: err}
	}
	_, err = d.db.Exec(`INSERT INTO threads(id,project_id,title,branch,base_branch,worktree_path,model_override,live_session,created_at,archived_at,parent_thread_id,endpoint_id,effort,access_mode,harness_id,harness_session_ref,workspace_strategy,workspace_ownership,forked_from_thread_id,forked_at_message_id,merged_into_thread_id,merged_at,launched_by_thread_id,kind,source_thread_id,pinned) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		th.ID, th.ProjectID, th.Title, th.Branch, th.BaseBranch, th.WorktreePath, nullStr(th.ModelOverride), sum, th.CreatedAt, nullStr(th.ArchivedAt), nullStr(th.ParentThreadID), nullStr(th.EndpointID), nullStr(th.Effort), th.AccessMode, th.HarnessID, nullStr(th.HarnessSessionRef), th.WorkspaceStrategy, th.WorkspaceOwnership, nullStr(th.ForkedFromThreadID), nullStr(th.ForkedAtMessageID), nullStr(th.MergedIntoThreadID), nullStr(th.MergedAt), nullStr(th.LaunchedByThreadID), th.Kind, nullStr(th.SourceThreadID), boolInt(th.Pinned))
	if err != nil {
		return Thread{}, Fault{Op: "create thread", Err: err}
	}
	return th, nil
}

func (d *DB) UpdateThread(th Thread) error {
	sum, err := sessionJSON(th.Session)
	if err != nil {
		return Fault{Op: "update thread " + th.ID, Err: err}
	}
	if th.WorkspaceStrategy == "" {
		th.WorkspaceStrategy = WorkspaceStrategyWorktree
	}
	if th.WorkspaceOwnership == "" {
		th.WorkspaceOwnership = WorkspaceOwnershipOwned
	}
	th.Kind = NormalizeThreadKind(th.Kind)
	res, err := d.db.Exec(`UPDATE threads SET project_id=?, title=?, branch=?, base_branch=?, worktree_path=?, model_override=?, live_session=?, archived_at=?, parent_thread_id=?, endpoint_id=?, effort=?, access_mode=?, harness_id=?, harness_session_ref=?, workspace_strategy=?, workspace_ownership=?, forked_from_thread_id=?, forked_at_message_id=?, merged_into_thread_id=?, merged_at=?, launched_by_thread_id=?, kind=?, source_thread_id=?, pinned=? WHERE id=?`,
		th.ProjectID, th.Title, th.Branch, th.BaseBranch, th.WorktreePath, nullStr(th.ModelOverride), sum, nullStr(th.ArchivedAt), nullStr(th.ParentThreadID), nullStr(th.EndpointID), nullStr(th.Effort), th.AccessMode, harnessOrNative(th.HarnessID), nullStr(th.HarnessSessionRef), th.WorkspaceStrategy, th.WorkspaceOwnership, nullStr(th.ForkedFromThreadID), nullStr(th.ForkedAtMessageID), nullStr(th.MergedIntoThreadID), nullStr(th.MergedAt), nullStr(th.LaunchedByThreadID), th.Kind, nullStr(th.SourceThreadID), boolInt(th.Pinned), th.ID)
	if err != nil {
		return Fault{Op: "update thread " + th.ID, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("thread " + th.ID)
	}
	return nil
}

// CountLiveThreadsByWorktree returns how many non-archived threads in a project
// currently share the exact worktree_path (D47, P17 §1.2).
func (d *DB) CountLiveThreadsByWorktree(projectID, worktreePath string) int {
	if worktreePath == "" {
		return 0
	}
	var n int
	if err := d.db.QueryRow(
		`SELECT COUNT(*) FROM threads WHERE project_id = ? AND worktree_path = ? AND archived_at IS NULL`,
		projectID, worktreePath,
	).Scan(&n); err != nil {
		panic(Fault{Op: "count shared worktree threads", Err: err})
	}
	return n
}

// CountLiveThreadsByWorktreeBatch returns live-thread counts for multiple
// worktree paths in one project. Deduplicates non-empty paths.
func (d *DB) CountLiveThreadsByWorktreeBatch(projectID string, worktreePaths []string) map[string]int {
	seen := make(map[string]struct{}, len(worktreePaths))
	unique := make([]string, 0, len(worktreePaths))
	for _, p := range worktreePaths {
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		unique = append(unique, p)
	}
	out := make(map[string]int, len(unique))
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
		args := make([]any, 0, len(chunk)+1)
		args = append(args, projectID)
		for _, p := range chunk {
			args = append(args, p)
		}
		placeholders := make([]string, len(chunk))
		for j := range placeholders {
			placeholders[j] = "?"
		}
		rows, err := d.db.Query(
			`SELECT worktree_path, COUNT(*) FROM threads WHERE project_id = ? AND archived_at IS NULL AND worktree_path IN (`+strings.Join(placeholders, ",")+`) GROUP BY worktree_path`,
			args...,
		)
		if err != nil {
			panic(Fault{Op: "count live threads by worktree batch", Err: err})
		}
		for rows.Next() {
			var wp string
			var n int
			if err := rows.Scan(&wp, &n); err != nil {
				rows.Close()
				panic(Fault{Op: "scan live threads by worktree batch", Err: err})
			}
			out[wp] = n
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			panic(Fault{Op: "count live threads by worktree batch", Err: err})
		}
	}
	return out
}

// PurgeThread deletes a thread and its conversation (turns, messages) in
// one transaction. The audit trail is not the conversation: the event log
// and approval records keep their rows, as do session rows.
func (d *DB) PurgeThread(id string) error {
	tx, err := d.db.Begin()
	if err != nil {
		return Fault{Op: "purge thread " + id, Err: err}
	}
	defer func() { _ = tx.Rollback() }()
	for _, q := range []string{
		`DELETE FROM messages WHERE thread_id=?`,
		`DELETE FROM turns WHERE thread_id=?`,
		`DELETE FROM thread_pull_requests WHERE thread_id=?`,
		`DELETE FROM visual_artifacts WHERE thread_id=?`,
		`DELETE FROM user_questions WHERE thread_id=?`,
		`DELETE FROM queued_messages WHERE thread_id=?`,
		`DELETE FROM thread_companions WHERE thread_id=?`,
		`DELETE FROM loop_iterations WHERE loop_id IN (SELECT id FROM loop_runs WHERE thread_id=?)`,
		`DELETE FROM loop_runs WHERE thread_id=?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return Fault{Op: "purge thread " + id, Err: err}
		}
	}
	if _, err := tx.Exec(`DELETE FROM thread_sends WHERE sender_thread_id=? OR target_thread_id=?`, id, id); err != nil {
		return Fault{Op: "purge thread " + id, Err: err}
	}
	res, err := tx.Exec(`DELETE FROM threads WHERE id=?`, id)
	if err != nil {
		return Fault{Op: "purge thread " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("thread " + id)
	}
	if err := tx.Commit(); err != nil {
		return Fault{Op: "purge thread " + id, Err: err}
	}
	return nil
}

func (d *DB) DeleteThread(id string) error {
	res, err := d.db.Exec(`DELETE FROM threads WHERE id=?`, id)
	if err != nil {
		return Fault{Op: "delete thread " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("thread " + id)
	}
	return nil
}

func (d *DB) ListThreads(projectID string) []Thread {
	rows, err := d.db.Query(`SELECT `+threadCols+` FROM threads WHERE project_id=? ORDER BY created_at, id`, projectID)
	if err != nil {
		panic(Fault{Op: "list threads " + projectID, Err: err})
	}
	defer rows.Close()
	out := []Thread{}
	for rows.Next() {
		th, err := scanThread(rows)
		if err != nil {
			panic(Fault{Op: "list threads " + projectID, Err: err})
		}
		out = append(out, th)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list threads " + projectID, Err: err})
	}
	return out
}

// ListChildThreads returns the child threads spawned from a parent thread
// (Phase 5, Task 5.2: the parent↔child link, queryable). Creation-ordered,
// like ListThreads.
func (d *DB) ListChildThreads(parentThreadID string) []Thread {
	rows, err := d.db.Query(`SELECT `+threadCols+` FROM threads WHERE parent_thread_id=? ORDER BY created_at, id`, parentThreadID)
	if err != nil {
		panic(Fault{Op: "list child threads " + parentThreadID, Err: err})
	}
	defer rows.Close()
	out := []Thread{}
	for rows.Next() {
		th, err := scanThread(rows)
		if err != nil {
			panic(Fault{Op: "list child threads " + parentThreadID, Err: err})
		}
		out = append(out, th)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list child threads " + parentThreadID, Err: err})
	}
	return out
}

// EnsureChatScratchProject idempotently creates (or returns) the hidden
// built-in project that anchors chat threads. scratchPath is only used on
// first creation; a repeat call returns the existing row unchanged.
func (d *DB) EnsureChatScratchProject(scratchPath string) (Project, error) {
	if p, ok := d.GetProject(ChatScratchProjectID); ok {
		return p, nil
	}
	_, err := d.db.Exec(`INSERT OR IGNORE INTO projects(id,name,path,repo_url,is_git_repo,default_model,created_at,archived_at,sort_key) VALUES(?,?,?,?,?,?,?,?,?)`,
		ChatScratchProjectID, "Chat", scratchPath, nil, 0, "", now(), nil, 0)
	if err != nil {
		return Project{}, Fault{Op: "ensure chat scratch project", Err: err}
	}
	p, ok := d.GetProject(ChatScratchProjectID)
	if !ok {
		// INSERT OR IGNORE swallowed a unique-path violation.
		return Project{}, Conflict("a project is already open at " + scratchPath)
	}
	return p, nil
}

// ListThreadsByKind returns the non-archived threads of one kind, pinned
// first, then newest first.
func (d *DB) ListThreadsByKind(kind string) []Thread {
	rows, err := d.db.Query(`SELECT `+threadCols+` FROM threads WHERE kind=? AND archived_at IS NULL ORDER BY pinned DESC, created_at DESC, id DESC`, kind)
	if err != nil {
		panic(Fault{Op: "list threads by kind " + kind, Err: err})
	}
	defer rows.Close()
	out := []Thread{}
	for rows.Next() {
		th, err := scanThread(rows)
		if err != nil {
			panic(Fault{Op: "list threads by kind " + kind, Err: err})
		}
		out = append(out, th)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list threads by kind " + kind, Err: err})
	}
	return out
}

// ListThreadsBySource returns the non-archived threads derived from
// sourceThreadID, newest first (uses idx_threads_source).
func (d *DB) ListThreadsBySource(sourceThreadID string) []Thread {
	rows, err := d.db.Query(`SELECT `+threadCols+` FROM threads WHERE source_thread_id = ? AND archived_at IS NULL ORDER BY created_at DESC, id DESC`, sourceThreadID)
	if err != nil {
		panic(Fault{Op: "list threads by source " + sourceThreadID, Err: err})
	}
	defer rows.Close()
	out := []Thread{}
	for rows.Next() {
		th, err := scanThread(rows)
		if err != nil {
			panic(Fault{Op: "list threads by source " + sourceThreadID, Err: err})
		}
		out = append(out, th)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list threads by source " + sourceThreadID, Err: err})
	}
	return out
}

// SetThreadPinned sets the thread's pinned flag. A missing thread is NotFound.
func (d *DB) SetThreadPinned(id string, pinned bool) error {
	res, err := d.db.Exec(`UPDATE threads SET pinned=? WHERE id=?`, boolInt(pinned), id)
	if err != nil {
		return Fault{Op: "set thread pinned " + id, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("thread " + id)
	}
	return nil
}

func (d *DB) GetThread(id string) (Thread, bool) {
	row := d.db.QueryRow(`SELECT `+threadCols+` FROM threads WHERE id=?`, id)
	th, err := scanThread(row)
	if err == sql.ErrNoRows {
		return Thread{}, false
	}
	if err != nil {
		panic(Fault{Op: "get thread " + id, Err: err})
	}
	return th, true
}

func (d *DB) ArchiveThread(id string) error {
	th, ok := d.GetThread(id)
	if !ok {
		return NotFound("thread " + id)
	}
	if th.ArchivedAt != nil {
		return Conflict("thread " + id + " is already archived")
	}
	if _, err := d.db.Exec(`UPDATE threads SET archived_at=? WHERE id=?`, now(), id); err != nil {
		return Fault{Op: "archive thread " + id, Err: err}
	}
	return nil
}

// UnarchiveThread clears archived_at. The row stays; the worktree was never
// removed. A live thread is a conflict, the same way a second archive is.
func (d *DB) UnarchiveThread(id string) error {
	th, ok := d.GetThread(id)
	if !ok {
		return NotFound("thread " + id)
	}
	if th.ArchivedAt == nil {
		return Conflict("thread " + id + " is not archived")
	}
	if _, err := d.db.Exec(`UPDATE threads SET archived_at=NULL WHERE id=?`, id); err != nil {
		return Fault{Op: "unarchive thread " + id, Err: err}
	}
	return nil
}

// SetThreadSession updates the live-session summary embedded in the thread
// resource (contract: thread.session). A zero summary clears it.
func (d *DB) SetThreadSession(threadID string, sum SessionSummary) error {
	var v any
	if sum.ID != "" {
		raw, err := json.Marshal(sum)
		if err != nil {
			return Fault{Op: "set thread session " + threadID, Err: err}
		}
		v = string(raw)
	}
	res, err := d.db.Exec(`UPDATE threads SET live_session=?, updated_at=? WHERE id=?`, v, now(), threadID)
	if err != nil {
		return Fault{Op: "set thread session " + threadID, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("thread " + threadID)
	}
	return nil
}

// ClearThreadSessionIf clears the thread's live-session summary only when it
// still names sessionID (Task 9.3: the running slot releases before the
// finishing session's terminal record, so a follow-up turn may have claimed
// the summary while the old one settles — its summary must not be wiped).
// A summary that is gone or names another session is left alone; that is the
// normal outcome, not an error.
func (d *DB) ClearThreadSessionIf(threadID, sessionID string) error {
	_, err := d.db.Exec(`UPDATE threads SET live_session=NULL, updated_at=? WHERE id=? AND json_extract(live_session, '$.id')=?`, now(), threadID, sessionID)
	if err != nil {
		return Fault{Op: "clear thread session " + threadID, Err: err}
	}
	return nil
}

// --- sessions ------------------------------------------------------------------------

func (d *DB) CreateSession(ses Session) (Session, error) {
	id, err := d.nextID("s")
	if err != nil {
		return Session{}, err
	}
	ses.ID = id
	ses.StartedAt = now()
	_, err = d.db.Exec(`INSERT INTO sessions(id,thread_id,status,task,model,mode,started_at,finished_at,final_content,error,child) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		ses.ID, ses.ThreadID, ses.Status, ses.Task, ses.Model, ses.Mode, ses.StartedAt,
		nullStr(ses.FinishedAt), nullStr(ses.FinalContent), nullStr(ses.Error), boolInt(ses.Child))
	if err != nil {
		return Session{}, Fault{Op: "create session", Err: err}
	}
	return ses, nil
}

func (d *DB) ListSessions(threadID string) []Session {
	// sessions' creation timestamp is started_at (the schema has no separate
	// created_at for sessions).
	rows, err := d.db.Query(`SELECT `+sessionCols+` FROM sessions WHERE thread_id=? ORDER BY started_at ASC, rowid ASC`, threadID)
	if err != nil {
		panic(Fault{Op: "list sessions " + threadID, Err: err})
	}
	defer rows.Close()
	out := []Session{}
	for rows.Next() {
		s, err := scanSession(rows)
		if err != nil {
			panic(Fault{Op: "list sessions " + threadID, Err: err})
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list sessions " + threadID, Err: err})
	}
	return out
}

// ListNonTerminalSessions returns every session that is not terminal (running
// or stopping) — the ones a crash leaves in-flight. Task 4.3's recovery
// settles them; a session that was running at crash cannot resume its
// in-flight model call.
func (d *DB) ListNonTerminalSessions() []Session {
	rows, err := d.db.Query(`SELECT ` + sessionCols + ` FROM sessions WHERE status IN ('running','stopping') ORDER BY started_at ASC, rowid ASC`)
	if err != nil {
		panic(Fault{Op: "list non-terminal sessions", Err: err})
	}
	defer rows.Close()
	out := []Session{}
	for rows.Next() {
		s, err := scanSession(rows)
		if err != nil {
			panic(Fault{Op: "list non-terminal sessions", Err: err})
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list non-terminal sessions", Err: err})
	}
	return out
}

// ListSessionsByStatus returns every session with the given status,
// creation-ordered (Phase 5, Task 5.3: recovery finds the sessions this
// boot just settled to error).
func (d *DB) ListSessionsByStatus(status string) []Session {
	rows, err := d.db.Query(`SELECT `+sessionCols+` FROM sessions WHERE status=? ORDER BY started_at ASC, rowid ASC`, status)
	if err != nil {
		panic(Fault{Op: "list sessions by status " + status, Err: err})
	}
	defer rows.Close()
	out := []Session{}
	for rows.Next() {
		s, err := scanSession(rows)
		if err != nil {
			panic(Fault{Op: "list sessions by status " + status, Err: err})
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		panic(Fault{Op: "list sessions by status " + status, Err: err})
	}
	return out
}

func (d *DB) GetSession(id string) (Session, bool) {
	row := d.db.QueryRow(`SELECT `+sessionCols+` FROM sessions WHERE id=?`, id)
	s, err := scanSession(row)
	if err == sql.ErrNoRows {
		return Session{}, false
	}
	if err != nil {
		panic(Fault{Op: "get session " + id, Err: err})
	}
	return s, true
}

// LatestSession returns the most recently started session for a thread.
func (d *DB) LatestSession(threadID string) (Session, bool) {
	row := d.db.QueryRow(`SELECT `+sessionCols+` FROM sessions WHERE thread_id=? ORDER BY started_at DESC, rowid DESC LIMIT 1`, threadID)
	s, err := scanSession(row)
	if err == sql.ErrNoRows {
		return Session{}, false
	}
	if err != nil {
		panic(Fault{Op: "latest session " + threadID, Err: err})
	}
	return s, true
}

func (d *DB) UpdateSession(ses Session) error {
	res, err := d.db.Exec(`UPDATE sessions SET thread_id=?, status=?, task=?, model=?, mode=?, started_at=?, finished_at=?, final_content=?, error=?, child=? WHERE id=?`,
		ses.ThreadID, ses.Status, ses.Task, ses.Model, ses.Mode, ses.StartedAt,
		nullStr(ses.FinishedAt), nullStr(ses.FinalContent), nullStr(ses.Error), boolInt(ses.Child), ses.ID)
	if err != nil {
		return Fault{Op: "update session " + ses.ID, Err: err}
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return NotFound("session " + ses.ID)
	}
	return nil
}

// harnessOrNative keeps the NOT NULL harness_id column honest for callers
// that built a Thread without one (the column default only applies on insert).
func harnessOrNative(id string) string {
	if id == "" {
		return "native"
	}
	return id
}
