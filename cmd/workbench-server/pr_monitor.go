// PR linking + monitoring (P12, D42): durable thread↔PR links, server-owned
// forge poller on Server.bgCtx, deterministic snapshot-diff wakes, and
// inbox/watching thread attention routing.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/forge"
	scmspkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/scms"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// Ratified D42 §7 defaults.
const (
	defaultPRPollInterval        = 30 * time.Second
	defaultPRMaxBackoff          = 5 * time.Minute
	defaultPREscalateErrors      = 5
	defaultPRWakeCooldown        = 60 * time.Second
	defaultPRMaxWatchesPerThread = 10
	defaultPRMaxWatchesServer    = 50
	defaultPRPollConcurrency     = 4
	defaultPRPollTimeout         = 15 * time.Second
	defaultPRPollTick            = 1 * time.Second
)

// prMonitorConfig holds runtime-tunable knobs for the PR poller. Zero values
// fall back to the ratified D42 §7 defaults; tests override them for fast,
// deterministic execution without changing production behavior.
type prMonitorConfig struct {
	pollInterval        time.Duration
	maxBackoff          time.Duration
	escalateErrors      int
	wakeCooldown        time.Duration
	maxWatchesPerThread int
	maxWatchesServer    int
	pollConcurrency     int
	pollTimeout         time.Duration
	pollTick            time.Duration
	nowFn               func() time.Time
}

func (s *Server) prCfg() prMonitorConfig {
	s.prMonitorMu.Lock()
	c := s.prCfgOverride
	s.prMonitorMu.Unlock()
	if c.pollInterval <= 0 {
		c.pollInterval = defaultPRPollInterval
	}
	if c.maxBackoff <= 0 {
		c.maxBackoff = defaultPRMaxBackoff
	}
	if c.escalateErrors <= 0 {
		c.escalateErrors = defaultPREscalateErrors
	}
	if c.wakeCooldown < 0 {
		c.wakeCooldown = 0
	} else if c.wakeCooldown == 0 && !s.prCooldownExplicitZero {
		c.wakeCooldown = defaultPRWakeCooldown
	}
	if c.maxWatchesPerThread <= 0 {
		c.maxWatchesPerThread = defaultPRMaxWatchesPerThread
	}
	if c.maxWatchesServer <= 0 {
		c.maxWatchesServer = defaultPRMaxWatchesServer
	}
	if c.pollConcurrency <= 0 {
		c.pollConcurrency = defaultPRPollConcurrency
	}
	if c.pollTimeout <= 0 {
		c.pollTimeout = defaultPRPollTimeout
	}
	if c.pollTick <= 0 {
		c.pollTick = defaultPRPollTick
	}
	if c.nowFn == nil {
		c.nowFn = func() time.Time { return time.Now().UTC() }
	}
	return c
}

func (s *Server) prNow() time.Time {
	return s.prCfg().nowFn().UTC()
}

func (s *Server) prNowRFC3339() string {
	return s.prNow().Format(time.RFC3339Nano)
}

func (s *Server) pokePRPoller() {
	if s.prPollPoke == nil {
		return
	}
	select {
	case s.prPollPoke <- struct{}{}:
	default:
	}
}

// isTerminalSessionStatus reports whether a session status is terminal and
// therefore must never be serialized as an active thread.session summary.
func isTerminalSessionStatus(status string) bool {
	switch status {
	case "finished", "error", "stopped", "cancelled":
		return true
	default:
		return false
	}
}

// reconcileThreadSession guarantees we never serialize a stale running
// thread.session when the underlying session row is already terminal (or
// missing). When drift is found it heals threads.live_session in SQLite on a
// best-effort basis and clears th.Session in the returned value.
func (s *Server) reconcileThreadSession(th Thread) Thread {
	if th.Session == nil {
		return th
	}
	stored, ok := s.store.GetSession(th.Session.ID)
	if !ok || isTerminalSessionStatus(stored.Status) {
		_ = s.store.ClearThreadSessionIf(th.ID, th.Session.ID)
		th.Session = nil
		return th
	}
	if stored.Status != th.Session.Status {
		sum := *th.Session
		sum.Status = stored.Status
		th.Session = &sum
	}
	return th
}

// annotateThread attaches derived P12 attention fields (attention_state and
// watched_pr_count) onto a Thread response without persisting redundant state.
func (s *Server) annotateThread(th Thread) Thread {
	th = s.reconcileThreadSession(th)
	attn, n := s.store.ThreadAttention(th.ID)
	th.AttentionState = attn
	th.WatchedPRCount = n
	th.PendingQuestionCount = s.store.CountPendingUserQuestions(th.ID)
	th.QueuedMessageCount = s.store.CountPendingQueuedMessages(th.ID)
	if th.WorktreePath != "" {
		if shared := s.store.CountLiveThreadsByWorktree(th.ProjectID, th.WorktreePath); shared > 1 {
			th.SharedWorkspaceThreads = shared
		}
	}
	if comps := s.store.ListThreadCompanions(th.ID); len(comps) > 0 {
		th.Companions = comps
	}
	th = s.annotateSubagentThread(th)
	return th
}

func (s *Server) annotateThreads(list []Thread) []Thread {
	if len(list) == 0 {
		return list
	}
	if len(list) == 1 {
		list[0] = s.annotateThread(list[0])
		return list
	}
	threadIDs := make([]string, len(list))
	pathsByProject := map[string][]string{}
	for i, th := range list {
		threadIDs[i] = th.ID
		if th.WorktreePath != "" {
			pathsByProject[th.ProjectID] = append(pathsByProject[th.ProjectID], th.WorktreePath)
		}
	}
	attns := s.store.ThreadAttentionBatch(threadIDs)
	qCounts := s.store.CountPendingUserQuestionsBatch(threadIDs)
	queuedCounts := s.store.PendingQueuedMessageCounts()
	companions := s.store.ListThreadCompanionsBatch(threadIDs)
	sharedByProj := make(map[string]map[string]int, len(pathsByProject))
	for pid, paths := range pathsByProject {
		sharedByProj[pid] = s.store.CountLiveThreadsByWorktreeBatch(pid, paths)
	}
	for i := range list {
		th := s.reconcileThreadSession(list[i])
		if a, ok := attns[th.ID]; ok {
			th.AttentionState = a.AttentionState
			th.WatchedPRCount = a.WatchedPRCount
		} else {
			th.AttentionState = storepkg.AttentionInbox
			th.WatchedPRCount = 0
		}
		th.PendingQuestionCount = qCounts[th.ID]
		th.QueuedMessageCount = queuedCounts[th.ID]
		if th.WorktreePath != "" {
			if shared := sharedByProj[th.ProjectID][th.WorktreePath]; shared > 1 {
				th.SharedWorkspaceThreads = shared
			}
		}
		if comps := companions[th.ID]; len(comps) > 0 {
			th.Companions = comps
		}
		th = s.annotateSubagentThread(th)
		list[i] = th
	}
	return list
}

// --- Core PR link / watch operations ---------------------------------------

type threadPullsResponse struct {
	AttentionState string                       `json:"attention_state"`
	WatchedCount   int                          `json:"watched_pr_count"`
	ViewerLogin    string                       `json:"viewer_login,omitempty"`
	Pulls          []storepkg.ThreadPullRequest `json:"pulls"`
}

func snapshotToPatch(snap scmspkg.PullSnapshot) storepkg.PRSnapshotPatch {
	return storepkg.PRSnapshotPatch{
		WebURL:        snap.WebURL,
		Title:         snap.Title,
		Author:        snap.Author,
		HeadRef:       snap.HeadRef,
		BaseRef:       snap.BaseRef,
		PRState:       snap.State,
		Merged:        snap.Merged,
		Mergeable:     snap.Mergeable,
		HeadSHA:       snap.HeadSHA,
		CIState:       snap.CIState,
		LastCommentID: snap.MaxCommentID,
		LastReviewID:  snap.MaxReviewID,
		CommentCount:  snap.CommentCount,
	}
}

func (s *Server) requireLiveThread(threadID string) (Thread, error) {
	th, ok := s.store.GetThread(threadID)
	if !ok {
		return Thread{}, errNotFound("thread " + threadID)
	}
	if th.ArchivedAt != nil {
		return Thread{}, errConflict("thread " + threadID + " is archived")
	}
	return th, nil
}

// linkPullRequest parses rawURL, optionally enriches metadata from the forge
// when credentials resolve (surfacing explicit forge errors loudly), upserts
// the thread↔PR link idempotently, and emits pr.linked.
func (s *Server) linkPullRequest(ctx context.Context, threadID, rawURL string) (storepkg.ThreadPullRequest, bool, error) {
	if _, err := s.requireLiveThread(threadID); err != nil {
		return storepkg.ThreadPullRequest{}, false, err
	}
	canon, number, err := scmspkg.ParsePullURL(rawURL)
	if err != nil {
		return storepkg.ThreadPullRequest{}, false, errInvalid(err.Error())
	}

	row := storepkg.ThreadPullRequest{
		ThreadID:   threadID,
		RepoURL:    canon.URL,
		Number:     number,
		WebURL:     fmt.Sprintf("%s/pulls/%d", canon.URL, number),
		WatchState: storepkg.PRWatchUnwatched,
	}
	if strings.Contains(strings.ToLower(rawURL), "/pull/") && !strings.Contains(strings.ToLower(rawURL), "/pulls/") {
		row.WebURL = fmt.Sprintf("%s/pull/%d", canon.URL, number)
	}

	if s.forge != nil {
		hasCred, credErr := s.forge.HasCredential(ctx, canon.URL)
		if credErr != nil {
			return storepkg.ThreadPullRequest{}, false, errInternal("forge credential lookup: " + credErr.Error())
		}
		if hasCred {
			snap, snapErr := s.forge.GetPullSnapshot(ctx, canon.URL, number)
			if snapErr != nil {
				return storepkg.ThreadPullRequest{}, false, errConflict("forge lookup failed for " + row.WebURL + ": " + snapErr.Error())
			}
			applySnapshotToRow(&row, snap)
		}
	}

	saved, already, err := s.store.UpsertThreadPullRequest(row)
	if err != nil {
		return storepkg.ThreadPullRequest{}, false, err
	}
	s.emitPRLinked(saved, already)
	return saved, already, nil
}

func applySnapshotToRow(row *storepkg.ThreadPullRequest, snap scmspkg.PullSnapshot) {
	if snap.WebURL != "" {
		row.WebURL = snap.WebURL
	}
	row.Title = snap.Title
	row.Author = snap.Author
	row.HeadRef = snap.HeadRef
	row.BaseRef = snap.BaseRef
	row.PRState = snap.State
	row.Merged = snap.Merged
	row.Mergeable = snap.Mergeable
	row.HeadSHA = snap.HeadSHA
	row.CIState = snap.CIState
	row.LastCommentID = snap.MaxCommentID
	row.LastReviewID = snap.MaxReviewID
	row.CommentCount = snap.CommentCount
}

// autoLinkOpenedPull registers a PR opened via open-pull-request on the thread
// in unwatched state (D42 §1.1). Never fails the PR-open action.
func (s *Server) autoLinkOpenedPull(threadID, repoURL string, pull scmspkg.Pull) {
	var (
		canon  scmspkg.CanonicalRepo
		number int
		err    error
	)
	if pull.WebURL != "" {
		canon, number, err = scmspkg.ParsePullURL(pull.WebURL)
	}
	if err != nil || number <= 0 {
		if c, cerr := scmspkg.CanonicalizeRepoURL(repoURL); cerr == nil && pull.Number > 0 {
			canon = c
			number = pull.Number
			err = nil
		}
	}
	if err != nil || number <= 0 {
		return
	}
	webURL := pull.WebURL
	if webURL == "" {
		webURL = fmt.Sprintf("%s/pulls/%d", canon.URL, number)
	}
	saved, already, uerr := s.store.UpsertThreadPullRequest(storepkg.ThreadPullRequest{
		ThreadID:   threadID,
		RepoURL:    canon.URL,
		Number:     number,
		WebURL:     webURL,
		Title:      pull.Title,
		PRState:    strings.ToLower(strings.TrimSpace(pull.State)),
		WatchState: storepkg.PRWatchUnwatched,
	})
	if uerr != nil {
		s.logf("auto-link opened PR #%d on thread %s failed: %v", number, threadID, uerr)
		return
	}
	s.emitPRLinked(saved, already)
}

// resolveThreadPR resolves ref (either a pr_<seq>_<hex8> ID or a PR URL) to a
// linked row on threadID.
func (s *Server) resolveThreadPR(threadID, ref string) (storepkg.ThreadPullRequest, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return storepkg.ThreadPullRequest{}, errInvalid("url or pr_id is required")
	}
	if pr, ok := s.store.GetThreadPullRequest(ref); ok {
		if pr.ThreadID != threadID {
			return storepkg.ThreadPullRequest{}, errNotFound("pull request link " + ref + " on thread " + threadID)
		}
		return pr, nil
	}
	canon, number, err := scmspkg.ParsePullURL(ref)
	if err != nil {
		return storepkg.ThreadPullRequest{}, errNotFound("pull request link " + ref)
	}
	pr, ok := s.store.GetThreadPullRequestByRef(threadID, canon.URL, number)
	if !ok {
		return storepkg.ThreadPullRequest{}, errNotFound(fmt.Sprintf("pull request %s/pulls/%d is not linked to thread %s", canon.URL, number, threadID))
	}
	return pr, nil
}

func (s *Server) unlinkPullRequest(threadID, ref string) (storepkg.ThreadPullRequest, string, int, error) {
	if _, err := s.requireLiveThread(threadID); err != nil {
		return storepkg.ThreadPullRequest{}, "", 0, err
	}
	target, err := s.resolveThreadPR(threadID, ref)
	if err != nil {
		return storepkg.ThreadPullRequest{}, "", 0, err
	}
	deleted, ok, err := s.store.DeleteThreadPullRequest(threadID, target.ID)
	if err != nil {
		return storepkg.ThreadPullRequest{}, "", 0, err
	}
	if !ok {
		return storepkg.ThreadPullRequest{}, "", 0, errNotFound("pull request link " + target.ID)
	}
	attn, count := s.store.ThreadAttention(threadID)
	s.emitPRUnlinked(deleted, attn, count)
	return deleted, attn, count, nil
}

func (s *Server) listThreadPullRequests(ctx context.Context, threadID string) (threadPullsResponse, error) {
	if _, ok := s.store.GetThread(threadID); !ok {
		return threadPullsResponse{}, errNotFound("thread " + threadID)
	}
	pulls := s.store.ListThreadPullRequests(threadID)
	attn, count := s.store.ThreadAttention(threadID)
	viewer := ""
	if s.forge != nil && len(pulls) > 0 {
		// Graceful: "" when no credential resolves or the forge cannot answer.
		// The viewer host comes from a linked PR (they share one forge per
		// thread); with no linked PRs there is nothing to compare, so skip
		// the probe entirely.
		viewer, _ = s.forge.GetViewer(ctx, pulls[0].RepoURL)
	}
	return threadPullsResponse{
		AttentionState: attn,
		WatchedCount:   count,
		ViewerLogin:    viewer,
		Pulls:          pulls,
	}, nil
}

// watchPullRequest links the PR if a URL was supplied and not yet linked,
// captures a live baseline snapshot from the forge (failing loudly if the
// forge is unavailable or rejects the request), enforces active watch caps,
// transitions watch_state -> watching (or settled if already merged/closed),
// and wakes the poller.
func (s *Server) watchPullRequest(ctx context.Context, threadID, ref string) (storepkg.ThreadPullRequest, string, int, error) {
	if _, err := s.requireLiveThread(threadID); err != nil {
		return storepkg.ThreadPullRequest{}, "", 0, err
	}
	if s.forge == nil {
		return storepkg.ThreadPullRequest{}, "", 0, errConflict("no SCM forge is configured on this server")
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return storepkg.ThreadPullRequest{}, "", 0, errInvalid("url or pr_id is required")
	}

	pr, err := s.resolveThreadPR(threadID, ref)
	if err != nil {
		// If ref is a valid PR URL not yet linked to this thread, auto-link it first.
		canon, number, perr := scmspkg.ParsePullURL(ref)
		if perr != nil {
			return storepkg.ThreadPullRequest{}, "", 0, err
		}
		webURL := fmt.Sprintf("%s/pulls/%d", canon.URL, number)
		if strings.Contains(strings.ToLower(ref), "/pull/") && !strings.Contains(strings.ToLower(ref), "/pulls/") {
			webURL = fmt.Sprintf("%s/pull/%d", canon.URL, number)
		}
		linked, already, uerr := s.store.UpsertThreadPullRequest(storepkg.ThreadPullRequest{
			ThreadID:   threadID,
			RepoURL:    canon.URL,
			Number:     number,
			WebURL:     webURL,
			WatchState: storepkg.PRWatchUnwatched,
		})
		if uerr != nil {
			return storepkg.ThreadPullRequest{}, "", 0, uerr
		}
		if !already {
			s.emitPRLinked(linked, false)
		}
		pr = linked
	}

	// Capture live baseline snapshot before entering watching so pre-existing
	// checks/comments never false-fire and unreachable/404 PRs fail loudly.
	cfg := s.prCfg()
	pollCtx, cancel := context.WithTimeout(ctx, cfg.pollTimeout)
	defer cancel()
	snap, snapErr := s.forge.GetPullSnapshot(pollCtx, pr.RepoURL, pr.Number)
	if snapErr != nil {
		return storepkg.ThreadPullRequest{}, "", 0, errConflict("cannot watch " + pr.WebURL + ": " + snapErr.Error())
	}

	nowTime := s.prNow()
	nowStr := nowTime.Format(time.RFC3339Nano)
	nextPollAt := nowTime.Add(cfg.pollInterval).Format(time.RFC3339Nano)
	patch := snapshotToPatch(snap)

	targetState := storepkg.PRWatchWatching
	if snap.Merged || snap.State == "closed" {
		targetState = storepkg.PRWatchSettled
		nextPollAt = ""
	}

	s.prWatchMu.Lock()
	cur, ok := s.store.GetThreadPullRequest(pr.ID)
	if !ok {
		s.prWatchMu.Unlock()
		return storepkg.ThreadPullRequest{}, "", 0, errNotFound("pull request link " + pr.ID)
	}
	if targetState == storepkg.PRWatchWatching && cur.WatchState != storepkg.PRWatchWatching {
		threadN, serverN, cerr := s.store.CountWatchingPullRequests(threadID)
		if cerr != nil {
			s.prWatchMu.Unlock()
			return storepkg.ThreadPullRequest{}, "", 0, cerr
		}
		if threadN >= cfg.maxWatchesPerThread {
			s.prWatchMu.Unlock()
			return storepkg.ThreadPullRequest{}, "", 0, errConflict(fmt.Sprintf(
				"thread %s already has %d active PR watches (cap %d): unwatch one before adding another",
				threadID, threadN, cfg.maxWatchesPerThread,
			))
		}
		if serverN >= cfg.maxWatchesServer {
			s.prWatchMu.Unlock()
			return storepkg.ThreadPullRequest{}, "", 0, errConflict(fmt.Sprintf(
				"server already has %d active PR watches (cap %d): unwatch one before adding another",
				serverN, cfg.maxWatchesServer,
			))
		}
	}
	updated, werr := s.store.StartWatchingPullRequest(cur.ID, cur.WatchState, patch, targetState, nowStr, nextPollAt)
	s.prWatchMu.Unlock()
	if werr != nil {
		return storepkg.ThreadPullRequest{}, "", 0, werr
	}

	attn, count := s.store.ThreadAttention(threadID)
	s.emitPRWatchState(updated, attn, count)
	if updated.WatchState == storepkg.PRWatchWatching {
		s.pokePRPoller()
	}
	return updated, attn, count, nil
}

func (s *Server) unwatchPullRequest(threadID, ref string) (storepkg.ThreadPullRequest, string, int, error) {
	if _, err := s.requireLiveThread(threadID); err != nil {
		return storepkg.ThreadPullRequest{}, "", 0, err
	}
	target, err := s.resolveThreadPR(threadID, ref)
	if err != nil {
		return storepkg.ThreadPullRequest{}, "", 0, err
	}
	updated, err := s.store.StopWatchingPullRequest(target.ID, s.prNowRFC3339())
	if err != nil {
		return storepkg.ThreadPullRequest{}, "", 0, err
	}
	attn, count := s.store.ThreadAttention(threadID)
	s.emitPRWatchState(updated, attn, count)
	return updated, attn, count, nil
}

// --- Deterministic Snapshot Diff (§2.3) ------------------------------------

func isTerminalCIState(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "success", "failure", "error", "warning":
		return true
	default:
		return false
	}
}

func derefBool(b *bool) any {
	if b == nil {
		return nil
	}
	return *b
}

func mergeableKey(b *bool) string {
	if b == nil {
		return "unknown"
	}
	if *b {
		return "true"
	}
	return "false"
}

// diffPullSnapshot compares snap against prev's persisted baseline cursor and
// returns the coalesced list of triggers, whether the PR reached a terminal
// state (merged/closed), the deterministic dedupe key, and an evidence-rich
// summary for the wake prompt.
func diffPullSnapshot(prev storepkg.ThreadPullRequest, snap scmspkg.PullSnapshot) (triggers []string, terminal bool, dedupeKey string, summary string) {
	if !prev.Merged && snap.Merged {
		triggers = append(triggers, "pr_merged")
		terminal = true
	} else if prev.PRState == "open" && snap.State == "closed" && !snap.Merged {
		triggers = append(triggers, "pr_closed")
		terminal = true
	}

	prevCI := strings.ToLower(strings.TrimSpace(prev.CIState))
	newCI := strings.ToLower(strings.TrimSpace(snap.CIState))
	ciFinished := false
	switch {
	case prevCI == "pending" && isTerminalCIState(newCI):
		ciFinished = true
	case prevCI == "" && isTerminalCIState(newCI):
		ciFinished = true
	case snap.HeadSHA != "" && prev.HeadSHA != "" && snap.HeadSHA != prev.HeadSHA && isTerminalCIState(newCI):
		ciFinished = true
	case prevCI == "success" && (newCI == "failure" || newCI == "error"):
		ciFinished = true
	}
	if ciFinished {
		triggers = append(triggers, "checks_finished")
	}

	var newComments []scmspkg.PullComment
	for _, c := range snap.Comments {
		if c.Kind == "review" && c.ID > prev.LastReviewID {
			newComments = append(newComments, c)
		} else if c.Kind != "review" && c.ID > prev.LastCommentID {
			newComments = append(newComments, c)
		}
	}
	if snap.MaxCommentID > prev.LastCommentID || snap.MaxReviewID > prev.LastReviewID {
		triggers = append(triggers, "comment_added")
	}

	if prev.Mergeable != nil && *prev.Mergeable && snap.Mergeable != nil && !*snap.Mergeable && snap.State == "open" && !snap.Merged {
		triggers = append(triggers, "conflict_detected")
	}

	if len(triggers) == 0 {
		return nil, terminal, "", ""
	}

	dedupeKey = fmt.Sprintf(
		"sha:%s|ci:%s|m:%s|c:%d|r:%d|s:%s:%t",
		snap.HeadSHA, newCI, mergeableKey(snap.Mergeable),
		snap.MaxCommentID, snap.MaxReviewID, snap.State, snap.Merged,
	)

	webURL := snap.WebURL
	if webURL == "" {
		webURL = prev.WebURL
	}
	var b strings.Builder
	fmt.Fprintf(&b, "PR #%d (%s) — triggers: %s", prev.Number, webURL, strings.Join(triggers, ", "))
	if snap.Title != "" {
		fmt.Fprintf(&b, "\nTitle: %s", snap.Title)
	}
	if snap.HeadRef != "" || snap.BaseRef != "" || snap.HeadSHA != "" {
		sha := snap.HeadSHA
		if len(sha) > 7 {
			sha = sha[:7]
		}
		fmt.Fprintf(&b, "\nBranch: %s -> %s (head %s)", snap.HeadRef, snap.BaseRef, sha)
	}
	fmt.Fprintf(&b, "\nPR state: %s (merged=%t, mergeable=%s)", snap.State, snap.Merged, mergeableKey(snap.Mergeable))
	if newCI != "" || len(snap.Checks) > 0 {
		fmt.Fprintf(&b, "\nCI combined status: %s", newCI)
		for _, ck := range snap.Checks {
			line := fmt.Sprintf("\n  - %s: %s", ck.Context, ck.Status)
			if ck.Description != "" {
				line += " (" + clipSummary(ck.Description, 120) + ")"
			}
			if ck.TargetURL != "" {
				line += " " + ck.TargetURL
			}
			b.WriteString(line)
		}
	}
	if len(newComments) > 0 {
		fmt.Fprintf(&b, "\nNew comments/reviews (%d):", len(newComments))
		for _, c := range newComments {
			label := "comment"
			if c.Kind == "review" {
				label = "review"
				if c.State != "" {
					label += " " + c.State
				}
			}
			fmt.Fprintf(&b, "\n  - [%s #%d] @%s: %s", label, c.ID, c.Author, clipSummary(c.Body, 240))
		}
	}
	return triggers, terminal, dedupeKey, b.String()
}

func clipSummary(s string, max int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

func formatWakePrompt(prURL string, prNumber int, summary string, settled bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[PR Monitor Wake] Pull request #%d (%s) updated:\n\n%s", prNumber, prURL, summary)
	if settled {
		b.WriteString("\n\nThis PR is now terminal (watch settled); the thread has returned to inbox unless other PRs remain watched.")
	} else {
		b.WriteString("\n\nThe PR remains watched. Take any needed action, or call unwatch_pull_request to return the thread to the operator's inbox.")
	}
	return b.String()
}

// --- Background Poller & Wake Delivery (§4.2, §4.4) ------------------------

func (s *Server) startPRMonitor() {
	if s.prPollPoke == nil {
		s.prPollPoke = make(chan struct{}, 1)
	}
	ctx := s.bgContext()
	go func() {
		s.recoverPendingPRWakes()
		tick := s.prCfg().pollTick
		ticker := time.NewTicker(tick)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.pollDuePRsOnce(ctx)
			case <-s.prPollPoke:
				s.pollDuePRsOnce(ctx)
			}
		}
	}()
}

// recoverPendingPRWakes retries any pr_wakes rows still in state='pending'
// after a server restart (D42 §2.4).
func (s *Server) recoverPendingPRWakes() {
	pending := s.store.ListPendingPRWakes()
	for _, w := range pending {
		if s.bgContext().Err() != nil {
			return
		}
		s.dispatchPRWake(w, "", 0, false)
	}
}

// pollDuePRsOnce fetches all due watched PRs and polls them with bounded
// concurrency. Exposed as a method so tests can also drive single poll ticks
// deterministically.
func (s *Server) pollDuePRsOnce(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	cfg := s.prCfg()
	nowStr := s.prNowRFC3339()
	due := s.store.ListDueWatchedPullRequests(nowStr, cfg.maxWatchesServer)
	if len(due) == 0 {
		return
	}
	if s.forge == nil {
		return
	}
	sem := make(chan struct{}, cfg.pollConcurrency)
	var wg sync.WaitGroup
	for _, pr := range due {
		if ctx.Err() != nil {
			break
		}
		if !s.tryClaimPRPoll(pr.ID) {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(row storepkg.ThreadPullRequest) {
			defer wg.Done()
			defer func() { <-sem }()
			defer s.releasePRPoll(row.ID)
			s.pollOnePR(ctx, row)
		}(pr)
	}
	wg.Wait()
}

func (s *Server) tryClaimPRPoll(prID string) bool {
	s.prInFlightMu.Lock()
	defer s.prInFlightMu.Unlock()
	if s.prInFlight == nil {
		s.prInFlight = map[string]bool{}
	}
	if s.prInFlight[prID] {
		return false
	}
	s.prInFlight[prID] = true
	return true
}

func (s *Server) releasePRPoll(prID string) {
	s.prInFlightMu.Lock()
	delete(s.prInFlight, prID)
	s.prInFlightMu.Unlock()
}

func pollBackoff(base, maxBackoff time.Duration, consecutiveErrors int) time.Duration {
	if consecutiveErrors <= 1 {
		return base
	}
	d := base
	for i := 1; i < consecutiveErrors; i++ {
		d *= 2
		if d >= maxBackoff {
			return maxBackoff
		}
	}
	if d > maxBackoff {
		return maxBackoff
	}
	return d
}

func (s *Server) pollOnePR(ctx context.Context, pr storepkg.ThreadPullRequest) {
	if s.forge == nil || ctx.Err() != nil {
		return
	}
	cfg := s.prCfg()
	pollCtx, cancel := context.WithTimeout(ctx, cfg.pollTimeout)
	snap, err := s.forge.GetPullSnapshot(pollCtx, pr.RepoURL, pr.Number)
	cancel()

	nowTime := s.prNow()
	nowStr := nowTime.Format(time.RFC3339Nano)

	if err != nil {
		if ctx.Err() != nil {
			return
		}
		backoff := pollBackoff(cfg.pollInterval, cfg.maxBackoff, pr.ConsecutiveErrors+1)
		nextPoll := nowTime.Add(backoff).Format(time.RFC3339Nano)
		updated, committed, _, recErr := s.store.RecordPullPollError(pr.ID, err.Error(), nowStr, nextPoll, cfg.escalateErrors)
		if recErr != nil {
			s.logf("pr monitor: record poll error %s: %v", pr.ID, recErr)
			return
		}
		if committed {
			attn, count := s.store.ThreadAttention(pr.ThreadID)
			s.emitPRWatchState(updated, attn, count)
		}
		return
	}

	triggers, terminal, dedupeKey, summary := diffPullSnapshot(pr, snap)

	// Non-terminal wake cooldown (D42 §7.2): keep the baseline cursor intact
	// and schedule the next poll right when cooldown expires so pending deltas
	// coalesce and flush cleanly instead of being dropped.
	if len(triggers) > 0 && !terminal && cfg.wakeCooldown > 0 && pr.LastWakeAt != nil {
		if lastWake, perr := parseStoreTime(*pr.LastWakeAt); perr == nil {
			cooldownUntil := lastWake.Add(cfg.wakeCooldown)
			if nowTime.Before(cooldownUntil) {
				if derr := s.store.DeferPullPollCooldown(pr.ID, nowStr, cooldownUntil.Format(time.RFC3339Nano)); derr != nil {
					s.logf("pr monitor: defer cooldown %s: %v", pr.ID, derr)
				}
				return
			}
		}
	}

	nextWatchState := storepkg.PRWatchWatching
	nextPoll := nowTime.Add(cfg.pollInterval).Format(time.RFC3339Nano)
	if terminal || snap.Merged || snap.State == "closed" {
		nextWatchState = storepkg.PRWatchSettled
		nextPoll = ""
	}

	var wakeReq *storepkg.PRWake
	if len(triggers) > 0 {
		tb, _ := json.Marshal(triggers)
		wakeReq = &storepkg.PRWake{
			PRLinkID:     pr.ID,
			ThreadID:     pr.ThreadID,
			DedupeKey:    dedupeKey,
			TriggersJSON: string(tb),
			Summary:      summary,
		}
	}

	updated, wakeRow, wakeCreated, committed, cerr := s.store.CommitPullPollSuccess(
		pr.ID, snapshotToPatch(snap), nextWatchState, nowStr, nextPoll, wakeReq,
	)
	if cerr != nil {
		s.logf("pr monitor: commit poll %s: %v", pr.ID, cerr)
		return
	}
	if !committed {
		return
	}

	stateChanged := updated.WatchState != pr.WatchState ||
		updated.CIState != pr.CIState ||
		updated.PRState != pr.PRState ||
		updated.Merged != pr.Merged ||
		pr.ConsecutiveErrors > 0 ||
		pr.Escalated ||
		mergeableKey(updated.Mergeable) != mergeableKey(pr.Mergeable)
	if stateChanged {
		attn, count := s.store.ThreadAttention(pr.ThreadID)
		s.emitPRWatchState(updated, attn, count)
	}

	// Automations triggers: the CI result of this poll, emitted only after
	// the baseline committed (a deferred/uncommitted poll re-diffs next time,
	// so a transition fires exactly once).
	s.emitPRCheckEvents(updated, triggers, snap)

	if wakeCreated && wakeRow != nil {
		s.dispatchPRWake(*wakeRow, updated.WebURL, updated.Number, updated.WatchState == storepkg.PRWatchSettled)
	}
}

// emitPRCheckEvents publishes pr.check_failed / pr.checks_green when a polled
// snapshot finished the PR's checks (diffPullSnapshot's checks_finished
// trigger). failure/error -> pr.check_failed; success -> pr.checks_green; any
// other terminal state (e.g. warning) is neither and emits nothing.
func (s *Server) emitPRCheckEvents(pr storepkg.ThreadPullRequest, triggers []string, snap scmspkg.PullSnapshot) {
	finished := false
	for _, t := range triggers {
		if t == "checks_finished" {
			finished = true
			break
		}
	}
	if !finished {
		return
	}
	ci := strings.ToLower(strings.TrimSpace(snap.CIState))
	var kind string
	switch ci {
	case "failure", "error":
		kind = "pr.check_failed"
	case "success":
		kind = "pr.checks_green"
	default:
		return
	}
	s.event(kind, eventRefs{threadID: pr.ThreadID}, map[string]any{
		"pr_id":  pr.ID,
		"url":    pr.WebURL,
		"number": pr.Number,
		"branch": snap.HeadRef,
		"state":  ci,
	})
}

func parseStoreTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, s)
}

// dispatchPRWake delivers one recorded wake. It is safe on both sides of
// shutdown: it re-checks bgCtx before every store write (async dispatches
// may reach it mid-Close, after drainSessions has settled every session but
// before store.Close), and on the shutdown path it skips the writes and
// leaves the wake row pending so recoverPendingPRWakes retries it.
func (s *Server) dispatchPRWake(wake storepkg.PRWake, prURL string, prNumber int, settled bool) {
	if prURL == "" || prNumber == 0 {
		if pr, ok := s.store.GetThreadPullRequest(wake.PRLinkID); ok {
			prURL = pr.WebURL
			prNumber = pr.Number
			if pr.WatchState == storepkg.PRWatchSettled {
				settled = true
			}
		}
	}
	if s.prWakeShutdown() {
		s.finishPRWake()
		return
	}
	th, ok := s.store.GetThread(wake.ThreadID)
	if !ok || th.ArchivedAt != nil {
		reason := "thread not found or archived"
		if !s.prWakeShutdown() {
			_ = s.store.MarkPRWakeFailed(wake.ID, reason, s.prNowRFC3339())
			s.finishPRWake()
			s.emitPRWake(wake, prURL, "failed", "", reason)
			return
		}
		return
	}

	prompt := formatWakePrompt(prURL, prNumber, wake.Summary, settled)

	// Deliver via shared FIFO-queue-first wake path (never steers/clobbers an
	// in-flight turn, waits out closing hosts, falls back to durable startTurn).
	ses, enqueued, turnID, err := s.enqueueOrStartBackgroundWake(s.bgContext(), wake.ThreadID, prompt)
	if enqueued {
		if !s.prWakeShutdown() {
			_ = s.store.MarkPRWakeDispatched(wake.ID, turnID, s.prNowRFC3339())
			s.finishPRWake()
			s.emitPRWake(wake, prURL, "enqueued", turnID, "")
		}
		return
	}
	if err != nil {
		if !s.prWakeShutdown() {
			_ = s.store.MarkPRWakeFailed(wake.ID, err.Error(), s.prNowRFC3339())
			s.finishPRWake()
			s.emitPRWake(wake, prURL, "failed", "", err.Error())
		}
		return
	}
	if s.prWakeShutdown() {
		// Close cancelled bgCtx mid-startTurn: the turn (if any) rides its own
		// session and settles during the drain; leave the row pending.
		s.finishPRWake()
		return
	}

	turnID = s.turnIDForSession(wake.ThreadID, ses.ID)
	_ = s.store.MarkPRWakeDispatched(wake.ID, turnID, s.prNowRFC3339())
	s.finishPRWake()
	s.emitPRWake(wake, prURL, "turn", turnID, "")
}

// prWakeShutdown reports whether Close has begun (bgCtx cancelled or session
// draining), so the caller must stop touching the store and leave the wake
// pending for recoverPendingPRWakes.
func (s *Server) prWakeShutdown() bool {
	return s.isShuttingDown()
}

// finishPRWake signals the shutdown drain that this wake goroutine's final
// store write is done. Exactly-once via sync.Once: the old
// select-then-close pattern panicked with "close of closed channel" when two
// dispatch goroutines finished concurrently (P1-4). Safe when prWakeDone is
// absent (hand-built Servers in unit tests).
func (s *Server) finishPRWake() {
	if s.prWakeDone == nil {
		return
	}
	s.prWakeDoneOnce.Do(func() { close(s.prWakeDone) })
}

func (s *Server) turnIDForSession(threadID, sessionID string) string {
	for _, t := range s.store.ListTurns(threadID) {
		if t.SessionID != nil && *t.SessionID == sessionID {
			return t.ID
		}
	}
	return ""
}

// --- WS + durable event emission (§4.3) ------------------------------------

func (s *Server) emitPRLinked(pr storepkg.ThreadPullRequest, already bool) {
	payload := map[string]any{
		"pr_id":          pr.ID,
		"url":            pr.WebURL,
		"repo_url":       pr.RepoURL,
		"number":         pr.Number,
		"title":          pr.Title,
		"pr_state":       pr.PRState,
		"watch_state":    pr.WatchState,
		"already_linked": already,
	}
	s.emitThreadEvent(pr.ThreadID, nil, "pr.linked", payload)
	s.event("pr.linked", eventRefs{threadID: pr.ThreadID}, payload)
}

func (s *Server) emitPRUnlinked(pr storepkg.ThreadPullRequest, attn string, count int) {
	payload := map[string]any{
		"pr_id":            pr.ID,
		"url":              pr.WebURL,
		"attention_state":  attn,
		"watched_pr_count": count,
	}
	s.emitThreadEvent(pr.ThreadID, nil, "pr.unlinked", payload)
	s.event("pr.unlinked", eventRefs{threadID: pr.ThreadID}, payload)
}

func (s *Server) emitPRWatchState(pr storepkg.ThreadPullRequest, attn string, count int) {
	payload := map[string]any{
		"pr_id":              pr.ID,
		"url":                pr.WebURL,
		"watch_state":        pr.WatchState,
		"attention_state":    attn,
		"watched_pr_count":   count,
		"ci_state":           pr.CIState,
		"pr_state":           pr.PRState,
		"merged":             pr.Merged,
		"mergeable":          derefBool(pr.Mergeable),
		"consecutive_errors": pr.ConsecutiveErrors,
		"escalated":          pr.Escalated,
	}
	if pr.LastPollError != nil {
		payload["last_poll_error"] = *pr.LastPollError
	}
	s.emitThreadEvent(pr.ThreadID, nil, "pr.watch_state", payload)
	s.event("pr.watch_state", eventRefs{threadID: pr.ThreadID}, payload)
}

func (s *Server) emitPRWake(wake storepkg.PRWake, prURL, delivery, turnID, errMsg string) {
	var triggers []string
	_ = json.Unmarshal([]byte(wake.TriggersJSON), &triggers)
	payload := map[string]any{
		"wake_id":  wake.ID,
		"pr_id":    wake.PRLinkID,
		"url":      prURL,
		"triggers": triggers,
		"summary":  wake.Summary,
		"delivery": delivery,
		"turn_id":  turnID,
	}
	if errMsg != "" {
		payload["error"] = errMsg
	}
	s.emitThreadEvent(wake.ThreadID, nil, "pr.wake", payload)
	s.event("pr.wake", eventRefs{threadID: wake.ThreadID}, payload)
}

// --- Operator REST handlers (§1.2) -----------------------------------------

func (s *Server) handleListThreadPulls(w http.ResponseWriter, r *http.Request) {
	res, err := s.listThreadPullRequests(r.Context(), r.PathValue("id"))
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleLinkThreadPull(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL string `json:"url"`
	}
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	pr, already, err := s.linkPullRequest(r.Context(), r.PathValue("id"), req.URL)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	status := http.StatusCreated
	if already {
		status = http.StatusOK
	}
	attn, count := s.store.ThreadAttention(pr.ThreadID)
	writeJSON(w, status, map[string]any{
		"pull":             pr,
		"already_linked":   already,
		"attention_state":  attn,
		"watched_pr_count": count,
	})
}

func (s *Server) handleUnlinkThreadPull(w http.ResponseWriter, r *http.Request) {
	pr, attn, count, err := s.unlinkPullRequest(r.PathValue("id"), r.PathValue("prId"))
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pr_id":            pr.ID,
		"unlinked":         true,
		"attention_state":  attn,
		"watched_pr_count": count,
	})
}

func (s *Server) handleWatchThreadPull(w http.ResponseWriter, r *http.Request) {
	pr, attn, count, err := s.watchPullRequest(r.Context(), r.PathValue("id"), r.PathValue("prId"))
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pull":             pr,
		"attention_state":  attn,
		"watched_pr_count": count,
	})
}

func (s *Server) handleUnwatchThreadPull(w http.ResponseWriter, r *http.Request) {
	pr, attn, count, err := s.unwatchPullRequest(r.PathValue("id"), r.PathValue("prId"))
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pull":             pr,
		"attention_state":  attn,
		"watched_pr_count": count,
	})
}

// --- PR actions (§1.2) ------------------------------------------------------

type actOnPullRequestReq struct {
	Action      string `json:"action"`
	Body        string `json:"body,omitempty"`
	Note        string `json:"note,omitempty"`
	MergeMethod string `json:"merge_method,omitempty"`
	// DeleteBranch asks the forge to delete the head branch after a merge.
	DeleteBranch bool `json:"delete_branch,omitempty"`
}

// actOnPullAction performs the action with the operator's personal merge
// token when one is stored for the repo's host (opmerge/<host> in the
// keychain) and the existing bot/default credential otherwise. The Gitea
// path gets a per-call scms.Gitea carrying the operator token; routed
// GitHub/GitLab hosts get a provider built with the same token. When no
// operator token is set, the existing s.forge behavior is identical.
func (s *Server) actOnPullAction(ctx context.Context, actor scmspkg.PullActor, repoURL string, number int, req actOnPullRequestReq, body string) error {
	forward := func(a scmspkg.PullActor) error {
		return a.ActOnPullRequest(ctx, repoURL, number, scmspkg.PullActionRequest{
			Action:       req.Action,
			Body:         body,
			MergeMethod:  req.MergeMethod,
			DeleteBranch: req.DeleteBranch,
		})
	}
	ref, parseErr := forge.ParseRepoURL(repoURL)
	if parseErr == nil {
		kind := forge.DetectKind(repoURL)
		if kind == forge.KindGitea {
			kind = s.forgeKindFor(ctx, ref)
		}
		if kind != forge.KindGitea {
			// Routed GitHub/GitLab hosts: use the operator token when set,
			// substituted for the kind-scoped token (the routeForge tests
			// never set opmerge tokens, so their behavior is unchanged).
			if opTok, err := s.operatorMergeTokenFor(ref.Host); err == nil && opTok != "" {
				if prov, ok := s.forgeProviderForAction(kind, ref.Host, repoURL, opTok); ok {
					return (&forgeAdapter{prov: prov, srv: s}).ActOnPullRequest(ctx, repoURL, number, scmspkg.PullActionRequest{
						Action:       req.Action,
						Body:         body,
						MergeMethod:  req.MergeMethod,
						DeleteBranch: req.DeleteBranch,
					})
				}
			}
			return forward(actor)
		}
	}
	// Gitea/legacy path: build a per-call Gitea carrying the operator token,
	// preserving the configured HTTP client (TLS transport / httptest seam).
	if parseErr != nil {
		return forward(actor)
	}
	canonHost, err := scmspkg.CanonicalHost(ref.Host)
	if err != nil || canonHost == "" {
		return forward(actor)
	}
	opTok, err := s.operatorMergeTokenFor(canonHost)
	if err != nil || opTok == "" || s.forgeHasTokenFor(opTok, repoURL) {
		return forward(actor)
	}
	if _, ok := s.forge.(*scmspkg.Gitea); !ok {
		return forward(actor)
	}
	perCall := &scmspkg.Gitea{
		Token:     opTok,
		TokenHost: canonHost,
		Client:    s.forgeHTTPClient(),
	}
	if perCall.Client == nil {
		// Preserve the live forge's configured HTTP client (TLS transport /
		// httptest seam) when the test seam is absent.
		if g, ok := s.forge.(*scmspkg.Gitea); ok {
			perCall.Client = g.Client
		}
	}
	return perCall.ActOnPullRequest(ctx, repoURL, number, scmspkg.PullActionRequest{
		Action:       req.Action,
		Body:         body,
		MergeMethod:  req.MergeMethod,
		DeleteBranch: req.DeleteBranch,
	})
}

// forgeHasTokenFor reports whether the configured s.forge already carries
// tok as its env token for repoURL's host (nothing to swap in that case).
func (s *Server) forgeHasTokenFor(tok, repoURL string) bool {
	g, ok := s.forge.(*scmspkg.Gitea)
	if !ok {
		return false
	}
	if g.Token == "" || g.Token != tok {
		return false
	}
	ref, err := forge.ParseRepoURL(repoURL)
	if err != nil {
		return false
	}
	canon, err := scmspkg.CanonicalHost(ref.Host)
	if err != nil {
		return false
	}
	return g.TokenHost == "" || g.TokenHost == canon
}

// forgeProviderForAction builds a pkg/forge provider for the routed action
// path with the operator token, mirroring routeForge's transport seams
// (pinned TLS + the test-injected HTTP client).
func (s *Server) forgeProviderForAction(kind forge.Kind, host, repoURL, tok string) (forge.ForgeProvider, bool) {
	prov, err := forge.New(forge.Config{
		Kind:            kind,
		BaseURL:         s.forgeBaseURLFor(kind, host),
		RepoURL:         repoURL,
		Token:           tok,
		HTTPClient:      s.forgeHTTPClient(),
		TLSClientConfig: pinnedTLSConfig(),
	})
	if err != nil {
		return nil, false
	}
	return prov, true
}

// settleThreadPRAfterAction persists the terminal merged/closed patch and
// transitions a watching PR to settled, then emits pr.watch_state so WebSocket
// clients see the settled state immediately without waiting for a poll. Falls
// back to a state-preserving refresh when the CAS commit cannot run (the PR
// stopped being watched underneath us). When the CAS actually transitioned a
// watching PR to settled, wakeReq (when non-nil) records the terminal
// [PR Monitor Wake] in the SAME transaction; the caller then delivers it
// asynchronously (wake dispatch must never block the HTTP response).
func (s *Server) settleThreadPRAfterAction(cur storepkg.ThreadPullRequest, patch storepkg.PRSnapshotPatch, wakeReq *storepkg.PRWake) *storepkg.PRWake {
	_, wakeRow, wakeCreated, committed, cerr := s.store.CommitPullPollSuccess(
		cur.ID, patch, storepkg.PRWatchSettled, s.prNowRFC3339(), "", wakeReq,
	)
	if cerr != nil {
		s.logf("pr monitor: settle after action %s: %v", cur.ID, cerr)
	}
	if !committed {
		s.refreshUnwatchedThreadPR(cur, patch)
		return nil
	}
	updated, ok := s.store.GetThreadPullRequest(cur.ID)
	if !ok {
		return nil
	}
	attn, count := s.store.ThreadAttention(cur.ThreadID)
	s.emitPRWatchState(updated, attn, count)
	if wakeCreated && wakeRow != nil {
		return wakeRow
	}
	return nil
}

// dispatchPRWakeAsync delivers a recorded PR wake without blocking the caller:
// dispatchPRWake may start a full durable turn, which must never stretch the
// HTTP response that triggered it. The goroutine runs on Server.bgContext
// (dispatchPRWake passes it to startTurn), so the short-lived HTTP request
// context is never captured. It is tracked on wakeWG (wakeClosing refuses any
// Add after Close began) and drained by drainPRWakeDispatches before
// store.Close(), so it can never touch a closed DB. Wakes still pending when
// the process dies are retried by recoverPendingPRWakes.
func (s *Server) dispatchPRWakeAsync(wake storepkg.PRWake, prURL string, prNumber int, settled bool) {
	if s.wakeClosing() || s.prWakeShutdown() {
		return
	}
	s.wakeWG.Add(1)
	go func() {
		defer s.wakeWG.Done()
		s.dispatchPRWake(wake, prURL, prNumber, settled)
	}()
}

// dispatchActionTerminalWakes delivers the terminal wakes recorded by a merge
// or close in the UI: settleThreadPRAfterAction already persisted them in the
// watching -> settled transaction, and the thread must still receive the
// [PR Monitor Wake] (pr_merged / pr_closed) the background poller used to send
// within seconds. Wakes left pending (dispatch failure or restart) are retried
// by recoverPendingPRWakes, so a lost async dispatch degrades to the poller's
// old behavior, never silence.
func (s *Server) dispatchActionTerminalWakes(wakes []*storepkg.PRWake, prURL string, prNumber int) {
	for _, w := range wakes {
		if w == nil {
			continue
		}
		s.dispatchPRWakeAsync(*w, prURL, prNumber, true)
	}
}

// refreshUnwatchedThreadPR writes terminal cached fields (pr_state/merged)
// onto an already unwatched or settled link without touching watch_state.
func (s *Server) refreshUnwatchedThreadPR(cur storepkg.ThreadPullRequest, patch storepkg.PRSnapshotPatch) {
	patchRow := storepkg.ThreadPullRequest{
		ThreadID:  cur.ThreadID,
		RepoURL:   cur.RepoURL,
		Number:    cur.Number,
		WebURL:    patch.WebURL,
		Title:     patch.Title,
		Author:    patch.Author,
		HeadRef:   patch.HeadRef,
		BaseRef:   patch.BaseRef,
		PRState:   patch.PRState,
		Merged:    patch.Merged,
		Mergeable: patch.Mergeable,
		HeadSHA:   patch.HeadSHA,
		CIState:   patch.CIState,
	}
	if patch.WebURL == "" {
		patchRow.WebURL = cur.WebURL
	}
	if _, _, uerr := s.store.UpsertThreadPullRequest(patchRow); uerr != nil {
		s.logf("pr monitor: refresh unwatched pr %s after action: %v", cur.ID, uerr)
	}
}

func (s *Server) actOnThreadPullRequest(ctx context.Context, threadID, prRef string, req actOnPullRequestReq) (storepkg.ThreadPullRequest, string, int, error) {
	if _, err := s.requireLiveThread(threadID); err != nil {
		return storepkg.ThreadPullRequest{}, "", 0, err
	}
	if s.forge == nil {
		return storepkg.ThreadPullRequest{}, "", 0, errConflict("no SCM forge is configured on this server")
	}
	actor, ok := s.forge.(scmspkg.PullActor)
	if !ok {
		return storepkg.ThreadPullRequest{}, "", 0, errConflict("the configured forge does not support PR actions")
	}
	pr, err := s.resolveThreadPR(threadID, prRef)
	if err != nil {
		return storepkg.ThreadPullRequest{}, "", 0, err
	}

	// Validate action strictly here as well so we return 400 on unknown actions early.
	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "merge", "close", "approve", "request_changes":
	default:
		return storepkg.ThreadPullRequest{}, "", 0, errInvalid(fmt.Sprintf("invalid action %q", req.Action))
	}

	// Accept both `body` and `note` payloads: the web client sends
	// request_changes notes under `note`, so fall back to it when `body`
	// is empty.
	body := req.Body
	if body == "" {
		body = req.Note
	}

	// Gitea refuses self-approval with 422 ("approve your own pull is not
	// allowed"). When we know the resolved credential's login and it matches
	// the PR author, fail cleanly with 409 instead of a raw 500. The
	// viewer=="" fallback lets Gitea's own 422 be the backstop below.
	action := strings.ToLower(strings.TrimSpace(req.Action))
	if (action == "approve" || action == "request_changes") && pr.Author != "" {
		if viewer, _ := s.forge.GetViewer(ctx, pr.RepoURL); viewer != "" && strings.EqualFold(viewer, pr.Author) {
			return storepkg.ThreadPullRequest{}, "", 0, errConflict("cannot approve your own PR on Gitea — use Merge directly.")
		}
	}

	if err := s.actOnPullAction(ctx, actor, pr.RepoURL, pr.Number, req, body); err != nil {
		low := strings.ToLower(err.Error())
		if strings.Contains(low, "credential was rejected") || strings.Contains(low, "not found") {
			return storepkg.ThreadPullRequest{}, "", 0, errConflict(err.Error())
		}
		// Backstop: Gitea's own self-approve rejection (viewer cache cold or
		// author unknown to us) is a conflict, not an internal error.
		if strings.Contains(low, "approve your own pull") {
			return storepkg.ThreadPullRequest{}, "", 0, errConflict("cannot approve your own PR on Gitea — use Merge directly.")
		}
		// Gitea refuses merges/reviews as the agent bot account (405 "User
		// not allowed to merge PR"): surface the actionable fix — the human
		// Operator Merge Token — as a 403 instead of a raw 500.
		if strings.Contains(low, "user not allowed to merge") {
			return storepkg.ThreadPullRequest{}, "", 0, errForbidden(operatorTokenHint)
		}
		return storepkg.ThreadPullRequest{}, "", 0, errInternal(err.Error())
	}

	// Post-action snapshot: reconcile the linked row with the PR's real state.
	// Terminal actions (merge/close) MUST persist the terminal patch even when
	// the forge snapshot lags (read-after-write) or errors: StopWatching alone
	// left merged=false/pr_state=open behind, flipping the chip to "Watch" and
	// making a merged PR look open until a fresh poll caught up.
	cfg := s.prCfg()
	terminalAction := action == "merge" || action == "close"
	// wakeRows collects the terminal wakes recorded inside the watching ->
	// settled CAS below; they are delivered asynchronously after the response
	// path is free (dispatch can start a full durable turn).
	var wakeRows []*storepkg.PRWake
	settle := func(patch storepkg.PRSnapshotPatch) {
		s.prWatchMu.Lock()
		defer s.prWatchMu.Unlock()
		cur, ok := s.store.GetThreadPullRequest(pr.ID)
		if !ok {
			return
		}
		switch cur.WatchState {
		case storepkg.PRWatchWatching:
			// CAS commit: watching -> settled with the merged/closed patch,
			// recording the terminal [PR Monitor Wake] in the same
			// transaction. Without it the settled watch_state stopped the
			// poller from ever emitting the pr_merged / pr_closed wake the
			// thread used to receive when the operator merged in Gitea.
			wake := actionTerminalWakeRequest(cur, patch, action)
			if row := s.settleThreadPRAfterAction(cur, patch, wake); row != nil {
				wakeRows = append(wakeRows, row)
			}
		default:
			// unwatched or settled: refresh cached fields without changing
			// watch_state (never resurrect a watch the operator dropped, and
			// never wake for a PR nobody is watching).
			s.refreshUnwatchedThreadPR(cur, patch)
		}
	}

	if s.forge != nil {
		snapCtx, cancel := context.WithTimeout(ctx, cfg.pollTimeout)
		defer cancel()
		if snap, snapErr := s.forge.GetPullSnapshot(snapCtx, pr.RepoURL, pr.Number); snapErr == nil {
			patch := snapshotToPatch(snap)
			switch action {
			case "merge":
				// Trust the operator's terminal action over a lagging
				// read-after-write snapshot: a merge always ends merged and
				// closed, even when the snapshot still reads open.
				patch.Merged = true
				patch.PRState = "closed"
			case "close":
				patch.PRState = "closed"
			}
			if terminalAction || snap.Merged || snap.State == "closed" {
				settle(patch)
			} else if pr.WatchState == storepkg.PRWatchWatching {
				// Non-terminal on a watching PR: record the fresh snapshot as
				// the new baseline so the next poll diffs against it (the
				// poller will not re-fire for a state we've seen).
				_, _, _, _, _ = s.store.CommitPullPollSuccess(pr.ID, patch, storepkg.PRWatchWatching, s.prNowRFC3339(), "", nil)
			}
			// Non-terminal on an unwatched PR: leave the cached row alone.
		} else if terminalAction {
			// Snapshot failed (or lagged into an error) right after the merge
			// or close landed: still persist the terminal state so the DB
			// never stays stale.
			patch := storepkg.PRSnapshotPatch{PRState: "closed"}
			if action == "merge" {
				patch.Merged = true
			}
			settle(patch)
		}
	}

	updated, ok := s.store.GetThreadPullRequest(pr.ID)
	if !ok {
		return storepkg.ThreadPullRequest{}, "", 0, errNotFound("pull request link " + pr.ID)
	}
	attn, count := s.store.ThreadAttention(threadID)
	// Terminal UI merge/close on a watching PR: deliver the wake recorded in
	// the settle transaction through the poller's dispatch path. Asynchronous
	// (a wake can start a full durable turn on Server.bgContext) so the HTTP
	// response never waits on it. approve / request_changes record no wake.
	s.dispatchActionTerminalWakes(wakeRows, updated.WebURL, updated.Number)
	return updated, attn, count, nil
}

// actionTerminalWakeRequest builds the wake a UI merge/close records inside
// the watching -> settled CAS: the exact [PR Monitor Wake] the background
// poller emitted (triggers pr_merged / pr_closed) when it observed the
// terminal state in Gitea. The dedupe key is namespaced "ui-action:" so it
// can never collide with a poller wake key. Non-terminal actions record
// nothing.
func actionTerminalWakeRequest(cur storepkg.ThreadPullRequest, patch storepkg.PRSnapshotPatch, action string) *storepkg.PRWake {
	var trigger, verb string
	switch action {
	case "merge":
		trigger, verb = "pr_merged", "merged"
	case "close":
		trigger, verb = "pr_closed", "closed"
	default:
		return nil
	}
	tb, _ := json.Marshal([]string{trigger})
	state := patch.PRState
	if state == "" {
		state = cur.PRState
	}
	return &storepkg.PRWake{
		PRLinkID:     cur.ID,
		ThreadID:     cur.ThreadID,
		DedupeKey:    fmt.Sprintf("ui-action:%s|s:%s:m:%t", action, state, patch.Merged),
		TriggersJSON: string(tb),
		Summary: fmt.Sprintf("PR #%d (%s) — triggers: %s; the operator %s this pull request from the Workbench PR Approve Bar.",
			cur.Number, cur.WebURL, trigger, verb),
	}
}

func (s *Server) handleActOnThreadPull(w http.ResponseWriter, r *http.Request) {
	var req actOnPullRequestReq
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	pr, attn, count, err := s.actOnThreadPullRequest(r.Context(), r.PathValue("id"), r.PathValue("prId"), req)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pull":             pr,
		"attention_state":  attn,
		"watched_pr_count": count,
	})
}
