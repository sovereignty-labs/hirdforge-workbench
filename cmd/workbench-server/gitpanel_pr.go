package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/forge"
	scmspkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/scms"
)

// pushGitTimeout bounds the network leg of a push; localGitTimeout bounds the
// local reads around it (rev-list, log, config). Both are enforced inside the
// helpers because callers (the agent's push-branch / open-pull-request tools)
// may pass context.Background(), and s.gitPanelMu is held across all of it: a
// hung remote must not be able to hold the global git-panel mutex forever.
// They are variables only so a test can shorten them; nothing else assigns them.
var (
	pushGitTimeout  = 60 * time.Second
	localGitTimeout = 15 * time.Second
)

// gitStderrText renders a git failure including the stderr that Output()
// attaches to an ExitError (applyGitStdout does not mix stderr into stdout).
func gitStderrText(err error) string {
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(ee.Stderr) > 0 {
		return err.Error() + ": " + strings.TrimSpace(string(ee.Stderr))
	}
	return err.Error()
}

// pushThreadBranch pushes the thread branch to its forge without opening a
// pull request. The operator's click and the agent's push-branch tool are the
// decision. The push is never a force. A dirty worktree, the base branch, and
// a branch with nothing ahead of base are refused.
func (s *Server) pushThreadBranch(ctx context.Context, th Thread) (gitPanelResult, error) {
	if !validGitBranch(th.Branch) || !validGitBranch(th.BaseBranch) {
		return gitPanelResult{}, errInvalid("refusing to push: branch name is not a safe git ref")
	}
	if th.WorkspaceOwnership != workspaceOwnershipReview && th.Branch == th.BaseBranch {
		return gitPanelResult{}, errConflict("this thread is on " + th.BaseBranch + ": push from a worktree branch")
	}
	s.gitPanelMu.Lock()
	defer s.gitPanelMu.Unlock()

	repoURL, header, secret, err := s.prepareThreadPushLocked(ctx, th, "git.push_branch", "pushing")
	if err != nil {
		return gitPanelResult{}, err
	}
	pushOut, pushErr := pushBranch(ctx, th.WorktreePath, repoURL, th.Branch, header)
	pushOut = scrubSecret(pushOut, secret)
	if pushErr != nil {
		return gitPanelResult{}, s.pushFailure(th, "git.push_branch", pushOut, secret)
	}
	head := gitHeadShort(context.Background(), th.WorktreePath)
	output := fmt.Sprintf("pushed %s to %s (%s)", th.Branch, repoURL, head)
	if extra := strings.TrimSpace(clipGitOutput(pushOut)); extra != "" {
		output += "\n" + extra
	}
	s.event("git.push_branch", eventRefs{projectID: th.ProjectID, threadID: th.ID}, map[string]any{
		"branch": th.Branch, "base": th.BaseBranch, "head": head, "repo_url": repoURL,
	})
	return gitPanelResult{Action: "push-branch", Output: output, Head: head}, nil
}

// openPullRequest pushes the thread branch to its forge and opens a pull
// request into base_branch. The operator's click and the agent's
// open-pull-request tool are the decision. The push is never a force. A
// dirty worktree and a branch with nothing ahead of base are refused, so
// uncommitted work is not silently left out and an empty request is not
// opened. An existing request comes back as its URL.
const (
	maxPullRequestTitleBytes = 200
	maxPullRequestBodyBytes  = 64 * 1024
)

// openPullRequestOptions carries optional caller-supplied PR metadata. Empty
// fields fall back to commit subjects between origin/<base> (or local <base>)
// and the thread branch.
type openPullRequestOptions struct {
	Title string
	Body  string
}

func sanitizePRTitle(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.TrimSpace(s)
	if len(s) > maxPullRequestTitleBytes {
		s = strings.TrimSpace(s[:maxPullRequestTitleBytes])
	}
	return s
}

func sanitizePRBody(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > maxPullRequestBodyBytes {
		s = s[:maxPullRequestBodyBytes]
	}
	return s
}

func (s *Server) openPullRequest(ctx context.Context, th Thread, opts openPullRequestOptions) (gitPanelResult, error) {
	if !validGitBranch(th.Branch) || !validGitBranch(th.BaseBranch) {
		return gitPanelResult{}, errInvalid("refusing to push: branch name is not a safe git ref")
	}
	if th.WorkspaceOwnership != workspaceOwnershipReview && th.Branch == th.BaseBranch {
		return gitPanelResult{}, errConflict("this thread is on " + th.BaseBranch + ": open a pull request from a worktree branch")
	}
	s.gitPanelMu.Lock()
	defer s.gitPanelMu.Unlock()

	// H1-C: the repository's .workbench/verify.yaml steps run first — before
	// the dirty-tree guard (the hook file itself may be untracked) and before
	// anything is pushed. A failing step blocks the push entirely.
	if verr := runPrePRVerify(ctx, th.WorktreePath); verr != nil {
		s.event("git.open_pull_request.refused", eventRefs{threadID: th.ID}, map[string]any{
			"reason": "pre-PR verification failed", "error": clipGitOutput(verr.Error()),
		})
		return gitPanelResult{}, verr
	}
	repoURL, header, secret, err := s.prepareThreadPushLocked(ctx, th, "git.open_pull_request", "opening a pull request")
	if err != nil {
		return gitPanelResult{}, err
	}
	title := sanitizePRTitle(opts.Title)
	body := sanitizePRBody(opts.Body)
	if title == "" || body == "" {
		autoTitle, autoBody, err := pullRequestText(ctx, th)
		if err != nil {
			return gitPanelResult{}, err
		}
		if title == "" {
			title = autoTitle
		}
		if body == "" {
			body = autoBody
		}
	}
	pushOut, pushErr := pushBranch(ctx, th.WorktreePath, repoURL, th.Branch, header)
	pushOut = scrubSecret(pushOut, secret)
	if pushErr != nil {
		return gitPanelResult{}, s.pushFailure(th, "git.open_pull_request", pushOut, secret)
	}
	// Universal forge routing (Wave A1): github.com / gitlab.com (and
	// Gitea-answering hosts routed through pkg/forge) go through the
	// provider-agnostic adapter; everything else keeps the legacy s.forge
	// Gitea path unchanged.
	pull, routed, ferr := s.forgeCreatePull(ctx, repoURL, scmspkg.PullRequest{
		Title: title, Body: body, Head: th.Branch, Base: th.BaseBranch,
	})
	if !routed {
		if s.forge == nil {
			return gitPanelResult{}, errConflict("no SCM forge is configured on this server")
		}
		pull, ferr = s.forge.CreatePull(ctx, repoURL, scmspkg.PullRequest{
			Title: title, Body: body, Head: th.Branch, Base: th.BaseBranch,
		})
	}
	if ferr != nil {
		ferr = scrubError(ferr, secret)
	}
	var exists *scmspkg.PullExistsError
	if errors.As(ferr, &exists) {
		return s.openedPull(th, repoURL, exists.Pull, true), nil
	}
	if ferr != nil {
		s.event("git.open_pull_request.failed", eventRefs{threadID: th.ID}, map[string]any{
			"error": scrubSecret(clipGitOutput(ferr.Error()), secret), "pushed": true,
		})
		return gitPanelResult{}, errInternal("pushed " + th.Branch + " but opening the pull request failed: " + scrubSecret(ferr.Error(), secret))
	}
	return s.openedPull(th, repoURL, pull, false), nil
}

// prepareThreadPushLocked runs the shared pre-flight checks (clean worktree,
// commits ahead of base, https forge origin, and forge auth) for both
// push-branch and open-pull-request while s.gitPanelMu is held.
func (s *Server) prepareThreadPushLocked(ctx context.Context, th Thread, eventPrefix, dirtyVerb string) (string, string, string, error) {
	// H1-C: a review workspace is a detached, read-only checkout — there is no
	// thread branch to push and nothing to open a request from.
	if th.WorkspaceOwnership == workspaceOwnershipReview {
		s.event(eventPrefix+".refused", eventRefs{threadID: th.ID}, map[string]any{"reason": "review workspace is read-only"})
		return "", "", "", errConflict("review workspaces are read-only and cannot push or open pull requests")
	}
	// P0-2: the worktree's .git/config is agent-writable. A url.*.insteadOf,
	// remote.*.pushurl, http.*, credential.*, gpg.*, include or filter/merge
	// driver setting could redirect the header-bearing push to another host or
	// run a program; refuse before any git (or credential lookup) runs.
	cfgCtx, cancel := context.WithTimeout(ctx, localGitTimeout)
	err := s.refuseUnsafeConfigAt(cfgCtx, th.ID, th.WorktreePath, eventPrefix)
	cancel()
	if err != nil {
		return "", "", "", err
	}
	if err := s.refuseDirtyWorktree(ctx, th, eventPrefix, dirtyVerb); err != nil {
		return "", "", "", err
	}
	ahead, err := s.commitsAheadOfBase(ctx, th, eventPrefix)
	if err != nil {
		return "", "", "", err
	}
	if ahead == 0 {
		s.event(eventPrefix+".refused", eventRefs{threadID: th.ID}, map[string]any{"reason": "nothing ahead of base"})
		return "", "", "", errConflict("no commits on " + th.Branch + " ahead of " + th.BaseBranch)
	}
	repoURL, err := s.worktreeForgeURL(ctx, th, eventPrefix)
	if err != nil {
		return "", "", "", err
	}
	header, secret, err := s.pullAuth(ctx, th, repoURL, eventPrefix)
	if err != nil {
		return "", "", "", err
	}
	return repoURL, header, secret, nil
}

func (s *Server) openedPull(th Thread, repoURL string, pull scmspkg.Pull, already bool) gitPanelResult {
	head := gitHeadShort(context.Background(), th.WorktreePath)
	word := "opened"
	if already {
		word = "already open"
	}
	output := strings.TrimSpace(fmt.Sprintf("%s #%d %s", word, pull.Number, pull.WebURL))
	s.event("git.open_pull_request", eventRefs{projectID: th.ProjectID, threadID: th.ID}, map[string]any{
		"branch": th.Branch, "base": th.BaseBranch, "head": head,
		"url": pull.WebURL, "number": pull.Number, "already": already,
	})
	s.autoLinkOpenedPull(th.ID, repoURL, pull)
	return gitPanelResult{Action: "open-pull-request", Output: output, Head: head, URL: pull.WebURL}
}

func (s *Server) refuseDirtyWorktree(ctx context.Context, th Thread, eventPrefix, verb string) error {
	dirty, err := treeIsDirty(ctx, th.WorktreePath)
	if err != nil {
		s.event(eventPrefix+".failed", eventRefs{threadID: th.ID}, map[string]any{"error": clipGitOutput(err.Error())})
		return errInternal("git status: " + clipGitOutput(err.Error()))
	}
	if dirty {
		s.event(eventPrefix+".refused", eventRefs{threadID: th.ID}, map[string]any{"reason": "worktree dirty"})
		return errConflict("the worktree has uncommitted changes. Commit them before " + verb + " so they are not left out.")
	}
	return nil
}

// pullRequestBaseRef resolves the ref to compare a thread branch against for
// remote push / PR commit counts and auto-generated PR descriptions.
//
// Prefer refs/remotes/origin/<baseBranch> whenever it exists so threads cut
// from origin/<base> (or repos where local <base> has not been fast-forwarded)
// do not diff against a stale local <base> and dump already-merged commits
// into the PR description or miscount commits ahead. Falls back to local
// <baseBranch> when no origin tracking ref exists.
func pullRequestBaseRef(ctx context.Context, dir, baseBranch string) string {
	base := strings.TrimSpace(baseBranch)
	if base == "" || strings.HasPrefix(base, "origin/") || strings.HasPrefix(base, "refs/") {
		return base
	}
	remoteRef := "refs/remotes/origin/" + base
	if _, err := applyGitStdout(ctx, dir, "rev-parse", "--verify", "--quiet", remoteRef+"^{commit}"); err == nil {
		return remoteRef
	}
	return base
}

// diffAheadBaseRef resolves the base ref for the GitPanel's AheadCommits count.
// When refs/remotes/origin/<base> exists and local <base> is absent or an
// ancestor of origin/<base> (i.e. local <base> is stale/behind or equal),
// prefer origin/<base>; if local <base> has unpushed commits strictly ahead of
// origin/<base>, keep local <base> so local merge-to-base counts stay accurate.
func diffAheadBaseRef(ctx context.Context, dir, baseBranch string) string {
	base := strings.TrimSpace(baseBranch)
	if base == "" || strings.HasPrefix(base, "origin/") || strings.HasPrefix(base, "refs/") {
		return base
	}
	remoteRef := "refs/remotes/origin/" + base
	if _, err := applyGitStdout(ctx, dir, "rev-parse", "--verify", "--quiet", remoteRef+"^{commit}"); err != nil {
		return base
	}
	localRef := "refs/heads/" + base
	if _, err := applyGitStdout(ctx, dir, "rev-parse", "--verify", "--quiet", localRef+"^{commit}"); err != nil {
		return remoteRef
	}
	if _, err := applyGitStdout(ctx, dir, "merge-base", "--is-ancestor", localRef, remoteRef); err == nil {
		return remoteRef
	}
	return base
}

func (s *Server) commitsAheadOfBase(ctx context.Context, th Thread, eventPrefix string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, localGitTimeout)
	defer cancel()
	baseRef := pullRequestBaseRef(ctx, th.WorktreePath, th.BaseBranch)
	out, err := applyGitStdout(ctx, th.WorktreePath, "rev-list", "--count", baseRef+".."+th.Branch)
	if err != nil {
		msg := clipGitOutput(gitStderrText(err))
		s.event(eventPrefix+".failed", eventRefs{threadID: th.ID}, map[string]any{"error": msg})
		return 0, errInternal("git rev-list " + baseRef + ".." + th.Branch + ": " + msg)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0, errInternal("git rev-list returned " + clipGitOutput(string(out)))
	}
	return n, nil
}

// worktreeForgeURL is the https repo the branch is pushed to / pull request
// is opened against, taken from origin with any userinfo stripped. A local
// path or an SSH remote is a loud refusal: this server authenticates via the
// forge token header.
func (s *Server) worktreeForgeURL(ctx context.Context, th Thread, eventPrefix string) (string, error) {
	// config --get, not `remote get-url`: get-url applies insteadOf and would
	// hand the forge API a rewritten mirror path. The stored URL is the forge.
	ctx, cancel := context.WithTimeout(ctx, localGitTimeout)
	defer cancel()
	out, err := applyGitStdout(ctx, th.WorktreePath, "config", "--get", "remote.origin.url")
	if err != nil {
		s.event(eventPrefix+".refused", eventRefs{threadID: th.ID}, map[string]any{"reason": "no origin"})
		return "", errConflict("this worktree has no origin remote to push to")
	}
	raw := strings.TrimSpace(string(out))
	u, err := url.Parse(raw)
	if err != nil {
		return "", errConflict("origin is not an https forge URL")
	}
	u.User = nil
	canon, err := scmspkg.CanonicalizeRepoURL(u.String())
	if err != nil {
		s.event(eventPrefix+".refused", eventRefs{threadID: th.ID}, map[string]any{"reason": "origin is not https"})
		return "", errConflict("origin is not an https forge URL this server can open a pull request on: " + err.Error())
	}
	return canon.URL, nil
}

// pullAuth resolves the header used for the push. secret is the credential
// value, kept so a git error can be scrubbed. It is not returned to the
// client and not written to the event log.
func (s *Server) pullAuth(ctx context.Context, th Thread, repoURL, eventPrefix string) (string, string, error) {
	// Universal forge routing (Wave A1): when the repo resolves to GitHub or
	// GitLab, the push credential comes from that kind's scoped env token —
	// never from the legacy Gitea chain, and s.forge may stay nil.
	if _, ref, ok := s.routeForge(ctx, repoURL); ok {
		// routeForge already resolved the kind (including a GitLab probe
		// upgrade); ref.Kind is authoritative — never recompute it here.
		kind := ref.Kind
		tok, err := s.forgeKindToken(ctx, kind, ref)
		if err != nil {
			s.event(eventPrefix+".failed", eventRefs{threadID: th.ID}, map[string]any{"error": "credential lookup failed"})
			return "", "", errUnavailable("forge credential lookup failed (credential store unavailable): set " + envForgeTokenName(kind))
		}
		if tok == "" {
			s.event(eventPrefix+".refused", eventRefs{threadID: th.ID}, map[string]any{"reason": "no credential"})
			return "", "", errConflict("no forge credential for " + repoURL + ": set " + envForgeTokenName(kind) + " or store a git credential for this host")
		}
		header := "Authorization: Bearer " + tok
		if kind == forge.KindGitea {
			header = "Authorization: token " + tok
		}
		return header, tok, nil
	}
	if s.forge == nil {
		return "", "", errConflict("no SCM forge is configured on this server")
	}
	has, err := s.forge.HasCredential(ctx, repoURL)
	if err != nil {
		s.event(eventPrefix+".failed", eventRefs{threadID: th.ID}, map[string]any{"error": "credential lookup failed"})
		return "", "", errUnavailable("forge credential lookup failed (credential store unavailable): set " + scmspkg.EnvGiteaToken + " or configure " + envKeyringKey)
	}
	if !has {
		s.event(eventPrefix+".refused", eventRefs{threadID: th.ID}, map[string]any{"reason": "no credential"})
		return "", "", errConflict("no forge credential for " + repoURL + ": set " + scmspkg.EnvGiteaToken + " or store a git credential for this host")
	}
	header, err := s.forge.GitHTTPHeader(ctx, repoURL)
	if err != nil {
		s.event(eventPrefix+".failed", eventRefs{threadID: th.ID}, map[string]any{"error": "credential header refused"})
		return "", "", errInternal("forge credential is not usable for git push")
	}
	if strings.ContainsAny(header, "\r\n") {
		return "", "", errInternal("forge credential header is not safe to pass to git")
	}
	secret := ""
	const prefix = "Authorization: token "
	if strings.HasPrefix(header, prefix) {
		secret = strings.TrimPrefix(header, prefix)
	}
	return header, secret, nil
}

func (s *Server) pushFailure(th Thread, eventPrefix, output, secret string) error {
	msg := scrubSecret(clipGitOutput(output), secret)
	s.event(eventPrefix+".failed", eventRefs{threadID: th.ID}, map[string]any{"error": msg})
	if pushRefused(output) {
		return errConflict("git push of " + th.Branch + " was refused (not a force push):\n" + msg)
	}
	return errInternal("git push of " + th.Branch + " failed:\n" + msg)
}

func pushRefused(output string) bool {
	low := strings.ToLower(output)
	for _, phrase := range []string{
		"rejected", "non-fast-forward", "fetch first",
		"authentication", "could not read", "terminal prompts disabled",
	} {
		if strings.Contains(low, phrase) {
			return true
		}
	}
	return false
}

func pullRequestText(ctx context.Context, th Thread) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, localGitTimeout)
	defer cancel()
	// This helper can be reached on its own, so it re-checks the config itself
	// (no event: the caller that owns the thread records refusals).
	if keys, kerr := unsafeRepoConfigKeys(ctx, th.WorktreePath); kerr != nil {
		return "", "", errInternal("reading the repo config: " + clipGitOutput(kerr.Error()))
	} else if len(keys) > 0 {
		return "", "", errConflict("pull request text refused: the repository config declares settings that can execute programs or redirect git (" + strings.Join(keys, ", ") + "); remove them first")
	}
	// --no-show-signature: log.showSignature in the agent-writable repo config
	// would otherwise run gpg.program per commit (P0-1).
	baseRef := pullRequestBaseRef(ctx, th.WorktreePath, th.BaseBranch)
	out, err := applyGitStdout(ctx, th.WorktreePath, "log", "--no-show-signature", "--reverse", "--format=%s", baseRef+".."+th.Branch)
	if err != nil {
		return "", "", errInternal("git log: " + clipGitOutput(gitStderrText(err)))
	}
	var subjects []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			subjects = append(subjects, line)
		}
	}
	title := th.Branch
	if len(subjects) > 0 {
		title = subjects[len(subjects)-1]
		if len(subjects) == 1 {
			title = subjects[0]
		}
	}
	if len(title) > 200 {
		title = title[:200]
	}
	return title, strings.Join(subjects, "\n"), nil
}

// gitPushArgs is the non-force push of branch to repoURL (the canonical
// https URL, no userinfo). The refspec names the same branch on both sides.
//
// P0-2: the argv carries the pinned handoffGitConfig plus TLS/proxy pins and
// never the credential: the forge auth header travels in the command's
// environment (gitPushEnv), where it is invisible to `ps` and to argv logging.
// authHeader is accepted only so a caller cannot be tempted to re-add it.
func gitPushArgs(dir, repoURL, branch, _ string) []string {
	return gitPushArgsTo(dir, repoURL, branch, nil)
}

// gitPushArgsTo is gitPushArgs with extra `-c` pairs after the pins (the test
// transport hook is the only user).
func gitPushArgsTo(dir, target, branch string, extra []string) []string {
	args := []string{"-C", dir}
	args = append(args, handoffGitConfig...)
	args = append(args,
		"-c", "http.sslVerify=true",
		"-c", "http.proxy=",
		"-c", "push.gpgSign=false",
	)
	args = append(args, extra...)
	args = append(args, "push", "--no-verify", target, branch+":"+branch)
	return args
}

// gitPushEnv is the allowlisted environment plus the forge auth header passed
// as GIT_CONFIG_COUNT/KEY_0/VALUE_0 (http.extraHeader), so it never appears on
// argv.
func gitPushEnv(authHeader string) []string {
	env := applyGitEnv()
	if authHeader == "" {
		return env
	}
	return append(env,
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.extraHeader",
		"GIT_CONFIG_VALUE_0="+authHeader,
	)
}

// pushTransportForTest, when non-nil, rewrites the push destination and may add
// `-c` pairs. It exists only so tests can push to a local bare repository now
// that repo-config url.*.insteadOf (the old way to do that) is refused. It is
// nil in every production path.
var pushTransportForTest func(repoURL string) (target string, extraConfig []string)

func pushBranch(ctx context.Context, dir, repoURL, branch, authHeader string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, pushGitTimeout)
	defer cancel()
	target, extra := repoURL, []string(nil)
	if pushTransportForTest != nil {
		target, extra = pushTransportForTest(repoURL)
	}
	cmd := exec.CommandContext(ctx, "git", gitPushArgsTo(dir, target, branch, extra)...)
	cmd.Env = gitPushEnv(authHeader)
	cmd.WaitDelay = 500 * time.Millisecond
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func scrubSecret(s, secret string) string {
	if secret == "" || s == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "[redacted]")
}

func scrubError(err error, secret string) error {
	if err == nil || secret == "" || !strings.Contains(err.Error(), secret) {
		return err
	}
	return errors.New(scrubSecret(err.Error(), secret))
}

func (s *Server) handlePushBranch(w http.ResponseWriter, r *http.Request) {
	th, err := s.panelThread(r.PathValue("id"))
	if err != nil {
		mapAPIError(w, err)
		return
	}
	res, err := s.pushThreadBranch(r.Context(), th)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleOpenPullRequest(w http.ResponseWriter, r *http.Request) {
	th, err := s.panelThread(r.PathValue("id"))
	if err != nil {
		mapAPIError(w, err)
		return
	}
	var req struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPullRequestBodyBytes+4096)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
			return
		}
	}
	res, err := s.openPullRequest(r.Context(), th, openPullRequestOptions{
		Title: req.Title,
		Body:  req.Body,
	})
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
