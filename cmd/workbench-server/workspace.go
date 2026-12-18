// P17 (D47) — Workspace Strategy (worktree selection, project worktree listing,
// root-to-worktree handoff, and top-level thread_launch).
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/packs"
	scmspkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/scms"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// WorkspaceStrategy selects how a thread binds to a git checkout (D47 §1.1).
type WorkspaceStrategy struct {
	Type            string `json:"type"`
	BaseRef         string `json:"base_ref,omitempty"`
	Branch          string `json:"branch,omitempty"`
	StartFromOrigin bool   `json:"start_from_origin,omitempty"`
	WorktreePath    string `json:"worktree_path,omitempty"`
	// PRNumber selects the pull request head to check out for type "review"
	// (H1-C): the reviewer lands detached on exactly that PR's head commit.
	PRNumber int `json:"pr_number,omitempty"`
}

// workspaceOwnershipReview marks a lightweight read-only detached checkout
// (H1-C). The store has no constant for it (pkg/store is owned elsewhere), so
// it lives here; the value is stored verbatim in workspace_ownership.
const workspaceOwnershipReview = "review"

// workspaceStrategyReview is the strategy type string for the read-only review
// workspace (H1-C), kept next to its ownership constant.
const workspaceStrategyReview = "review"

// WorktreeEntry describes one entry from `git worktree list --porcelain`.
type WorktreeEntry struct {
	Path              string   `json:"path"`
	Head              string   `json:"head,omitempty"`
	Branch            string   `json:"branch,omitempty"`
	IsRoot            bool     `json:"is_root"`
	Bare              bool     `json:"bare,omitempty"`
	Detached          bool     `json:"detached,omitempty"`
	AttachedThreadIDs []string `json:"attached_thread_ids,omitempty"`
}

type projectWorktreesResponse struct {
	ProjectRoot    string          `json:"project_root"`
	Worktrees      []WorktreeEntry `json:"worktrees"`
	Branches       []string        `json:"branches"`
	RemoteBranches []string        `json:"remote_branches"`
}

func normalizeWorkspaceStrategy(ws *WorkspaceStrategy) (WorkspaceStrategy, error) {
	if ws == nil {
		return WorkspaceStrategy{Type: storepkg.WorkspaceStrategyWorktree}, nil
	}
	if strings.TrimSpace(ws.Type) == "" {
		out := WorkspaceStrategy{
			Type:            storepkg.WorkspaceStrategyWorktree,
			BaseRef:         strings.TrimSpace(ws.BaseRef),
			Branch:          strings.TrimSpace(ws.Branch),
			StartFromOrigin: ws.StartFromOrigin,
			WorktreePath:    strings.TrimSpace(ws.WorktreePath),
			PRNumber:        ws.PRNumber,
		}
		return out, nil
	}
	out := WorkspaceStrategy{
		Type:            strings.TrimSpace(ws.Type),
		BaseRef:         strings.TrimSpace(ws.BaseRef),
		Branch:          strings.TrimSpace(ws.Branch),
		StartFromOrigin: ws.StartFromOrigin,
		WorktreePath:    strings.TrimSpace(ws.WorktreePath),
		PRNumber:        ws.PRNumber,
	}
	switch out.Type {
	case storepkg.WorkspaceStrategyWorktree,
		storepkg.WorkspaceStrategyExistingWorktree,
		storepkg.WorkspaceStrategyRoot:
		return out, nil
	case workspaceStrategyReview:
		if out.PRNumber < 0 {
			return WorkspaceStrategy{}, errInvalid("workspace_strategy.pr_number must be >= 0")
		}
		return out, nil
	default:
		return WorkspaceStrategy{}, errInvalid("workspace_strategy.type must be one of worktree, existing_worktree, root, review")
	}
}

func runGitCapture(ctx context.Context, repoRoot string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", pinnedGitArgs(repoRoot, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return string(out), nil
}

func validateGitBranchName(ctx context.Context, repoRoot, branch string) error {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return errInvalid("branch is required")
	}
	if strings.HasPrefix(branch, "-") {
		return errInvalid("invalid branch name " + branch)
	}
	cmd := exec.CommandContext(ctx, "git", "-C", repoRoot, "check-ref-format", "--branch", branch)
	if out, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return errInvalid("invalid branch name " + branch + ": " + msg)
	}
	return nil
}

func canonicalPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	}
	if eval, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(eval)
	}
	return filepath.Clean(abs)
}

func listGitWorktrees(ctx context.Context, repoRoot string) ([]WorktreeEntry, error) {
	raw, err := runGitCapture(ctx, repoRoot, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	rootCanon := canonicalPath(repoRoot)
	var entries []WorktreeEntry
	var cur *WorktreeEntry
	flush := func() {
		if cur != nil && cur.Path != "" {
			cur.IsRoot = canonicalPath(cur.Path) == rootCanon
			entries = append(entries, *cur)
		}
		cur = nil
	}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			flush()
			continue
		}
		switch {
		case strings.HasPrefix(line, "worktree "):
			flush()
			cur = &WorktreeEntry{Path: strings.TrimSpace(strings.TrimPrefix(line, "worktree "))}
		case cur == nil:
			continue
		case strings.HasPrefix(line, "HEAD "):
			cur.Head = strings.TrimSpace(strings.TrimPrefix(line, "HEAD "))
		case strings.HasPrefix(line, "branch "):
			ref := strings.TrimSpace(strings.TrimPrefix(line, "branch "))
			cur.Branch = strings.TrimPrefix(ref, "refs/heads/")
		case line == "bare":
			cur.Bare = true
		case line == "detached":
			cur.Detached = true
		}
	}
	flush()
	if entries == nil {
		entries = []WorktreeEntry{}
	}
	return entries, nil
}

func listGitBranches(ctx context.Context, repoRoot string) (local []string, remote []string, err error) {
	localRaw, err := runGitCapture(ctx, repoRoot, "for-each-ref", "--format=%(refname:short)", "refs/heads")
	if err != nil {
		return nil, nil, err
	}
	local = []string{}
	for _, line := range strings.Split(localRaw, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			local = append(local, s)
		}
	}
	remote = []string{}
	if remRaw, rerr := runGitCapture(ctx, repoRoot, "for-each-ref", "--format=%(refname:short)", "refs/remotes/origin"); rerr == nil {
		for _, line := range strings.Split(remRaw, "\n") {
			s := strings.TrimSpace(line)
			if s == "" || s == "origin" || s == "origin/HEAD" {
				continue
			}
			remote = append(remote, s)
		}
	}
	return local, remote, nil
}

func matchExistingWorktree(ctx context.Context, repoRoot, requestedPath string) (WorktreeEntry, error) {
	requestedPath = strings.TrimSpace(requestedPath)
	if requestedPath == "" {
		return WorktreeEntry{}, errInvalid("workspace_strategy.worktree_path is required for existing_worktree")
	}
	if !filepath.IsAbs(requestedPath) {
		return WorktreeEntry{}, errInvalid("workspace_strategy.worktree_path must be an absolute path")
	}
	reqCanon, err := filepath.EvalSymlinks(requestedPath)
	if err != nil {
		return WorktreeEntry{}, errInvalid("worktree_path does not exist or cannot be resolved: " + requestedPath)
	}
	reqCanon = filepath.Clean(reqCanon)

	entries, err := listGitWorktrees(ctx, repoRoot)
	if err != nil {
		return WorktreeEntry{}, errInternal("list git worktrees: " + err.Error())
	}
	for _, e := range entries {
		if e.Bare {
			continue
		}
		if canonicalPath(e.Path) == reqCanon {
			return e, nil
		}
	}
	return WorktreeEntry{}, errInvalid("worktree_path " + requestedPath + " is not a registered git worktree for this project")
}

// gitFetchEnv returns the allowlisted environment for `git fetch`, preserving
// any server-level proxy/CA variables (so airgapped pods can reach external
// forges via the configured egress proxy) while passing the forge auth header
// via GIT_CONFIG_COUNT/KEY_0/VALUE_0 instead of argv.
func gitFetchEnv(authHeader string) []string {
	env := gitPushEnv(authHeader)
	for _, k := range []string{
		"HTTPS_PROXY", "https_proxy",
		"HTTP_PROXY", "http_proxy",
		"NO_PROXY", "no_proxy",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "GIT_SSL_CAINFO",
	} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func serverHasHTTPProxy() bool {
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		if strings.TrimSpace(os.Getenv(k)) != "" {
			return true
		}
	}
	return false
}

// fetchOrigin runs `git fetch --prune origin` in repoRoot under the same config
// hardening as pushBranch, attaching the server's forge Authorization header
// via GIT_CONFIG_COUNT env when origin is an https forge URL with a stored
// credential. Any credential value is scrubbed from error output.
func (s *Server) fetchOrigin(ctx context.Context, repoRoot string) error {
	keys, err := unsafeRepoConfigKeys(ctx, repoRoot)
	if err != nil {
		return errInternal("reading the repo config for fetch origin: " + clipGitOutput(err.Error()))
	}
	if len(keys) > 0 {
		return errConflict("fetch origin refused: the repository config at " + repoRoot +
			" declares settings that can execute programs or redirect credentials (" +
			strings.Join(keys, ", ") + "); remove them before fetching")
	}

	readCtx, readCancel := context.WithTimeout(ctx, localGitTimeout)
	rawOriginBytes, _ := applyGitStdout(readCtx, repoRoot, "config", "--get", "remote.origin.url")
	readCancel()
	rawOrigin := strings.TrimSpace(string(rawOriginBytes))

	authHeader := ""
	secret := ""
	isHTTP := false
	isLocalFile := false
	forgeHost, forgeRepo := "", ""
	if rawOrigin != "" {
		if u, uerr := url.Parse(rawOrigin); uerr == nil {
			switch strings.ToLower(u.Scheme) {
			case "https", "http":
				isHTTP = true
				u.User = nil
				if canon, cerr := scmspkg.CanonicalizeRepoURL(u.String()); cerr == nil {
					forgeHost, forgeRepo = canon.Host, canon.Owner+"/"+canon.Repo
				}
				if canon, cerr := scmspkg.CanonicalizeRepoURL(u.String()); cerr == nil && s.forge != nil {
					if has, herr := s.forge.HasCredential(ctx, canon.URL); herr == nil && has {
						hdr, gerr := s.forge.GitHTTPHeader(ctx, canon.URL)
						if gerr != nil {
							return errInternal("forge credential is not usable for git fetch")
						}
						if strings.ContainsAny(hdr, "\r\n") {
							return errInternal("forge credential header is not safe to pass to git")
						}
						authHeader = hdr
						const prefix = "Authorization: token "
						if strings.HasPrefix(hdr, prefix) {
							secret = strings.TrimPrefix(hdr, prefix)
						} else if idx := strings.LastIndex(hdr, " "); idx >= 0 && idx+1 < len(hdr) {
							secret = strings.TrimSpace(hdr[idx+1:])
						}
					}
				}
			case "file", "":
				// Bare local path or file:// remote (common in local workflows & tests).
				if !strings.Contains(rawOrigin, ":") || strings.HasPrefix(strings.ToLower(rawOrigin), "file://") {
					isLocalFile = true
				}
			}
		}
	}

	args := []string{"-C", repoRoot}
	args = append(args, handoffGitConfig...)
	args = append(args, "-c", "http.sslVerify=true")
	if !serverHasHTTPProxy() {
		args = append(args, "-c", "http.proxy=")
	}
	if isLocalFile && !isHTTP && authHeader == "" {
		args = append(args, "-c", "protocol.file.allow=always")
	}
	args = append(args, "fetch", "--prune", "origin")

	fetchCtx, cancel := context.WithTimeout(ctx, pushGitTimeout)
	defer cancel()
	cmd := exec.CommandContext(fetchCtx, "git", args...)
	cmd.Env = gitFetchEnv(authHeader)
	cmd.WaitDelay = 500 * time.Millisecond
	out, ferr := cmd.CombinedOutput()
	if ferr != nil {
		msg := scrubSecret(strings.TrimSpace(string(out)), secret)
		if msg == "" {
			msg = scrubSecret(ferr.Error(), secret)
		}
		detail := "fetch origin: git fetch --prune origin: " + clipGitOutput(msg)
		if hint := s.fetchFailureHint(msg, forgeHost, forgeRepo, authHeader != ""); hint != "" {
			// The operator can fix this one (a credential), so it is a
			// conflict with a way out, not an internal error.
			return errConflict(detail + "\n\n" + hint)
		}
		return errInternal(detail)
	}
	return nil
}

// fetchFailureHint turns git's terse refusal into what the operator can do
// about it. A forge answers "repository not found" both when the repository
// is missing and when the token it was sent cannot see it, and git's output
// does not say which credential was used — the two facts needed to fix it.
// Empty when the failure does not look like a credential problem.
func (s *Server) fetchFailureHint(gitOutput, host, repo string, sentCredential bool) string {
	if host == "" {
		return ""
	}
	out := strings.ToLower(gitOutput)
	notFound := strings.Contains(out, "not found")
	denied := strings.Contains(out, "authentication failed") || strings.Contains(out, "could not read username") ||
		strings.Contains(out, "403") || strings.Contains(out, "401") || strings.Contains(out, "access denied")
	if !notFound && !denied {
		return ""
	}
	display := displayForgeHost(host)
	if !sentCredential {
		return "Workbench has no credential for " + display + ", so the fetch went out unauthenticated. " +
			"Add a token for that host under Settings → Forge credentials, or store a git credential for it on this machine. " +
			"To start the thread from the local branch without fetching, turn off \"start from origin\"."
	}
	source := s.forgeCredentialSource(host)
	what := "The forge refused the credential"
	if notFound {
		what = "The forge answered \"not found\", which is also what it says when a token cannot see a private repository"
	}
	return "Workbench sent the credential it holds for " + display + " (" + source + "). " + what + ". " +
		"Check that this token can read " + repo + ", and replace it under Settings → Forge credentials if not. " +
		"To start the thread from the local branch without fetching, turn off \"start from origin\"."
}

// forgeCredentialSource names where the credential for host comes from, in
// the order the forge adapter resolves it. It never returns a credential.
func (s *Server) forgeCredentialSource(host string) string {
	if s.cfg.GiteaToken != "" && (s.cfg.GiteaHost == "" || s.cfg.GiteaHost == host) {
		return "from the " + scmspkg.EnvGiteaToken + " environment variable"
	}
	if s.keychain != nil {
		if tok, err := s.keychain.Get(host); err == nil && tok != "" {
			return "saved under Settings → Forge credentials"
		}
	}
	if tok, err := gitStoredToken(host); err == nil && tok != "" {
		return "from this machine's git credential store"
	}
	return "source unknown"
}

// resolveBaseForWorktree resolves the commit-ish and human base branch label
// for a new worktree, fetching origin first when startFromOrigin is true.
func (s *Server) resolveBaseForWorktree(ctx context.Context, repoRoot, baseRef string, startFromOrigin bool) (commitRef string, baseBranchLabel string, err error) {
	if startFromOrigin {
		if ferr := s.fetchOrigin(ctx, repoRoot); ferr != nil {
			return "", "", ferr
		}
	}

	baseRef = strings.TrimSpace(baseRef)
	if baseRef == "" {
		headSHA, headBranch, herr := repoHeadAndBranch(ctx, repoRoot)
		if herr != nil {
			return "", "", errInternal(herr.Error())
		}
		if startFromOrigin && headBranch != "" {
			originRef := "origin/" + headBranch
			if sha, verr := runGitCapture(ctx, repoRoot, "rev-parse", "--verify", originRef+"^{commit}"); verr == nil {
				return strings.TrimSpace(sha), headBranch, nil
			}
			return "", "", errInvalid("origin branch " + originRef + " not found after fetch")
		}
		return headSHA, headBranch, nil
	}

	// Flag-injection gate (Drill-Sergeant Audit #2): base_ref is client
	// input that lands as a git argument. A value starting with "-" would
	// be parsed as a git flag (e.g. "--end-of-options"); it is rejected
	// loudly, never handed to rev-parse.
	if strings.HasPrefix(baseRef, "-") {
		return "", "", errInvalid("base_ref must not start with '-': " + baseRef)
	}

	if startFromOrigin {
		label := strings.TrimPrefix(baseRef, "origin/")
		originRef := "origin/" + label
		sha, verr := runGitCapture(ctx, repoRoot, "rev-parse", "--verify", originRef+"^{commit}")
		if verr != nil {
			return "", "", errInvalid("base_ref " + originRef + " not found after fetch")
		}
		return strings.TrimSpace(sha), label, nil
	}

	sha, verr := runGitCapture(ctx, repoRoot, "rev-parse", "--verify", baseRef+"^{commit}")
	if verr != nil {
		return "", "", errInvalid("base_ref " + baseRef + " does not resolve to a commit")
	}
	return strings.TrimSpace(sha), strings.TrimPrefix(baseRef, "origin/"), nil
}

// createWorktreeAt cuts a git worktree at wtPath on branch from baseCommit.
// When allowReuseBranch is true (default wb/<proj>/<thread> naming), a
// "branch already exists" collision retries reusing the branch.
func (s *Server) createWorktreeAt(ctx context.Context, repoRoot, wtPath, baseCommit, branch string, allowReuseBranch bool) (string, error) {
	if err := os.MkdirAll(filepath.Dir(wtPath), 0o700); err != nil {
		return "", errInternal("mkdir worktree parent: " + err.Error())
	}
	cmd := exec.CommandContext(ctx, "git", pinnedGitArgs(repoRoot, "worktree", "add", wtPath, "-b", branch, baseCommit)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(msg, "already exists") {
			if allowReuseBranch {
				cmd2 := exec.CommandContext(ctx, "git", pinnedGitArgs(repoRoot, "worktree", "add", wtPath, branch)...)
				if out2, err2 := cmd2.CombinedOutput(); err2 != nil {
					return "", errInternal("git worktree add (reuse): " + strings.TrimSpace(string(out2)))
				}
				if deps := linkWorktreeNodeModules(ctx, repoRoot, wtPath); !deps.Empty() {
					s.event("worktree.deps_linked", eventRefs{}, deps.eventPayload(wtPath))
				}
				return wtPath, nil
			}
			return "", errConflict("branch " + branch + " already exists")
		}
		if strings.Contains(msg, "already used by worktree") || strings.Contains(msg, "already checked out") {
			return "", errConflict("branch " + branch + " is already checked out in another worktree")
		}
		return "", errInternal("git worktree add: " + msg)
	}
	if deps := linkWorktreeNodeModules(ctx, repoRoot, wtPath); !deps.Empty() {
		s.event("worktree.deps_linked", eventRefs{}, deps.eventPayload(wtPath))
	}
	return wtPath, nil
}

// fetchReviewOriginMain best-effort refreshes origin's default branch and
// detaches the review onto FETCH_HEAD (Wave A integrator fix: non-PR review
// checkouts must not land on a stale local main). It returns fetched=true
// only when the fetch succeeded AND FETCH_HEAD resolves to a commit; any
// missing remote, offline origin, or refspec failure returns false with the
// error so the caller falls back to the local HEAD.
func fetchReviewOriginMain(ctx context.Context, repoRoot string) (bool, error) {
	// No origin remote (or no repo) → nothing to refresh.
	if _, err := runGitCapture(ctx, repoRoot, "remote", "get-url", "origin"); err != nil {
		return false, nil
	}
	// Refuse repos with hostile .git/config keys before invoking git fetch.
	if keys, err := unsafeRepoConfigKeys(ctx, repoRoot); err != nil {
		return false, errInternal("reading repo config for review fetch: " + clipGitOutput(err.Error()))
	} else if len(keys) > 0 {
		return false, errConflict("review fetch refused: unsafe repo config keys (" + strings.Join(keys, ", ") + ")")
	}
	// Explicitly fetch origin's default branch into FETCH_HEAD (origin/HEAD if
	// set, else main, falling back to remote HEAD) under the allowlisted fetch
	// environment + hardening pins minus protocol.file.allow so local test
	// origins over the file transport work.
	targetRef := "main"
	if sym, err := runGitCapture(ctx, repoRoot, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil {
		if b := strings.TrimPrefix(strings.TrimSpace(string(sym)), "origin/"); b != "" {
			targetRef = b
		}
	}
	runFetch := func(refspec string) ([]byte, error) {
		fetchArgs := append([]string{"-C", repoRoot}, handoffGitConfig...)
		fetchArgs = append(fetchArgs, "-c", "protocol.file.allow=always", "fetch", "origin", refspec)
		cmd := exec.CommandContext(ctx, "git", fetchArgs...)
		cmd.Env = gitFetchEnv("")
		return cmd.CombinedOutput()
	}
	if out, err := runFetch(targetRef); err != nil {
		if targetRef != "HEAD" {
			if out2, err2 := runFetch("HEAD"); err2 != nil {
				return false, errInvalid("fetching origin for review: " + clipGitOutput(strings.TrimSpace(string(out2))))
			}
		} else {
			return false, errInvalid("fetching origin for review: " + clipGitOutput(strings.TrimSpace(string(out))))
		}
	}
	if _, err := runGitCapture(ctx, repoRoot, "rev-parse", "--verify", "FETCH_HEAD^{commit}"); err != nil {
		return false, errInvalid("review fetch left no usable FETCH_HEAD")
	}
	return true, nil
}

// createReviewWorktree cuts a lightweight detached worktree for a "review"
// strategy (H1-C): `git worktree add --detach <path> <ref>` with no local
// branch. When strat.PRNumber > 0 it fetches the forge's pull ref
// (`refs/pull/<n>/head`, the Gitea/GitHub convention) and detaches onto it so
// the reviewer starts on the exact PR head commit. Returns the human label
// for branch/base (the resolved commit, or the PR number).
func (s *Server) createReviewWorktree(ctx context.Context, repoRoot, threadID string, strat WorkspaceStrategy) (string, string, error) {
	ref := strings.TrimSpace(strat.BaseRef)
	label := ""
	if ref != "" {
		if _, verr := runGitCapture(ctx, repoRoot, "rev-parse", "--verify", ref+"^{commit}"); verr != nil {
			return "", "", errInvalid("workspace_strategy.base_ref " + ref + " does not resolve to a commit")
		}
		label = strings.TrimPrefix(ref, "origin/")
	} else {
		headSHA, headBranch, herr := repoHeadAndBranch(ctx, repoRoot)
		if herr != nil {
			return "", "", errInternal(herr.Error())
		}
		ref = headSHA
		label = headBranch
		if label == "" {
			label = headSHA
		}
	}
	if strat.PRNumber == 0 {
		// Non-PR review (no PR specified): the local `main` may lag a shared
		// origin (the reviewer's checkout was cut days ago). Refresh origin's
		// default branch best-effort and detach onto FETCH_HEAD so the review
		// reflects the newest origin/main. Offline / no-remote repos fall
		// through to the stale local HEAD gracefully.
		if fetched, fres := fetchReviewOriginMain(ctx, repoRoot); fres == nil && fetched {
			// Detach onto the just-fetched origin default branch (FETCH_HEAD),
			// not the local HEAD which still lags.
			if out, rerr := runGitCapture(ctx, repoRoot, "rev-parse", "FETCH_HEAD"); rerr == nil {
				ref = strings.TrimSpace(string(out))
				label = "origin/main"
			}
		}
	}
	if strat.PRNumber > 0 {
		// Fetching a pull ref may legitimately come over the file transport in
		// local/test setups, so the fetch runs with the hardening pins minus
		// protocol.file.allow (the same trade fetchOrigin makes for local
		// origins) rather than the default never.
		// The fetch ref is forge-specific (Wave A1): GitHub/Gitea/Forgejo use
		// refs/pull/<n>/head, GitLab refs/merge-requests/<n>/head — derived
		// from the repo's origin remote via pkg/forge, falling back to the
		// GitHub-style convention when the remote is unknown.
		fetchRef := s.reviewFetchRef(ctx, repoRoot, strat.PRNumber)
		if fetchRef == "" {
			fetchRef = fmt.Sprintf("refs/pull/%d/head", strat.PRNumber)
		}
		fetchArgs := append([]string{"-C", repoRoot}, handoffGitConfig...)
		fetchArgs = append(fetchArgs, "-c", "protocol.file.allow=always", "fetch", "origin",
			fetchRef+":refs/review/pr-"+strconv.Itoa(strat.PRNumber))
		fetchCmd := exec.CommandContext(ctx, "git", fetchArgs...)
		if out, ferr := fetchCmd.CombinedOutput(); ferr != nil {
			return "", "", errInvalid("fetching origin pull/" + strconv.Itoa(strat.PRNumber) + " failed: " + clipGitOutput(strings.TrimSpace(string(out))))
		}
		ref = fmt.Sprintf("refs/review/pr-%d", strat.PRNumber)
		label = "pull/" + strconv.Itoa(strat.PRNumber)
	}
	wtPath := filepath.Join(s.dataDir, "worktrees", "review", threadID)
	if err := os.MkdirAll(filepath.Dir(wtPath), 0o700); err != nil {
		return "", "", errInternal("mkdir worktree parent: " + err.Error())
	}
	cmd := exec.CommandContext(ctx, "git", pinnedGitArgs(repoRoot, "worktree", "add", "--detach", wtPath, ref)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", "", errInternal("git worktree add --detach: " + strings.TrimSpace(string(out)))
	}
	if deps := linkWorktreeNodeModules(ctx, repoRoot, wtPath); !deps.Empty() {
		s.event("worktree.deps_linked", eventRefs{}, deps.eventPayload(wtPath))
	}
	return label, wtPath, nil
}

// applyThreadWorkspace binds a freshly-created Thread row according to strategy
// (D47 §1.1). Any failure rolls the thread row back cleanly.
func (s *Server) applyThreadWorkspace(ctx context.Context, proj Project, repoRoot string, created Thread, ws *WorkspaceStrategy, defaultTitle bool) (Thread, error) {
	// Non-git (read-only) project: explicit strategy is 409; omitted strategy
	// keeps the existing read-only thread (empty worktree_path).
	if !proj.IsGitRepo {
		if ws != nil && (strings.TrimSpace(ws.Type) != "" || strings.TrimSpace(ws.Branch) != "" || strings.TrimSpace(ws.BaseRef) != "" || strings.TrimSpace(ws.WorktreePath) != "" || ws.StartFromOrigin) {
			s.rollbackThread(created.ID)
			return Thread{}, errConflict("project " + proj.ID + " is not a git repository: workspace_strategy requires a git repo")
		}
		if defaultTitle {
			created.Title = "thread " + created.ID
		}
		created.WorkspaceStrategy = storepkg.WorkspaceStrategyWorktree
		created.WorkspaceOwnership = storepkg.WorkspaceOwnershipOwned
		if err := s.store.UpdateThread(created); err != nil {
			s.rollbackThread(created.ID)
			return Thread{}, err
		}
		s.event("thread.created", eventRefs{projectID: proj.ID, threadID: created.ID},
			map[string]any{"note": "non-git project: no worktree"})
		return created, nil
	}

	strat, err := normalizeWorkspaceStrategy(ws)
	if err != nil {
		s.rollbackThread(created.ID)
		return Thread{}, err
	}

	switch strat.Type {
	case storepkg.WorkspaceStrategyWorktree:
		baseCommit, baseBranch, berr := s.resolveBaseForWorktree(ctx, repoRoot, strat.BaseRef, strat.StartFromOrigin)
		if berr != nil {
			s.rollbackThread(created.ID)
			s.event("thread.create_failed", eventRefs{projectID: proj.ID, threadID: created.ID},
				map[string]any{"error": berr.Error()})
			return Thread{}, berr
		}
		branch := strat.Branch
		allowReuse := false
		if branch == "" {
			branch = "wb/" + proj.ID + "/" + created.ID
			allowReuse = true
		} else {
			if verr := validateGitBranchName(ctx, repoRoot, branch); verr != nil {
				s.rollbackThread(created.ID)
				return Thread{}, verr
			}
		}
		wtPath := filepath.Join(s.dataDir, "worktrees", proj.ID, created.ID)
		wt, werr := s.createWorktreeAt(ctx, repoRoot, wtPath, baseCommit, branch, allowReuse)
		if werr != nil {
			s.rollbackThread(created.ID)
			s.event("thread.create_failed", eventRefs{projectID: proj.ID, threadID: created.ID},
				map[string]any{"error": "worktree create for thread " + created.ID + ": " + werr.Error()})
			return Thread{}, werr
		}
		created.Branch = branch
		created.BaseBranch = baseBranch
		created.WorktreePath = wt
		created.WorkspaceStrategy = storepkg.WorkspaceStrategyWorktree
		created.WorkspaceOwnership = storepkg.WorkspaceOwnershipOwned

	case storepkg.WorkspaceStrategyExistingWorktree:
		entry, merr := matchExistingWorktree(ctx, repoRoot, strat.WorktreePath)
		if merr != nil {
			s.rollbackThread(created.ID)
			return Thread{}, merr
		}
		br := entry.Branch
		if br == "" {
			br = entry.Head
		}
		created.Branch = br
		created.BaseBranch = br
		created.WorktreePath = entry.Path
		created.WorkspaceStrategy = storepkg.WorkspaceStrategyExistingWorktree
		created.WorkspaceOwnership = storepkg.WorkspaceOwnershipExternal

	case storepkg.WorkspaceStrategyRoot:
		headSHA, headBranch, herr := repoHeadAndBranch(ctx, repoRoot)
		if herr != nil {
			// A freshly `git init`'d repo has an unborn HEAD (0 commits): root
			// workspace runs directly in repoRoot without cutting a worktree,
			// so read the unborn branch name from symbolic-ref and allow it.
			if unbornBranch, uerr := runGitOutput(ctx, repoRoot, "symbolic-ref", "--short", "HEAD"); uerr == nil && strings.TrimSpace(unbornBranch) != "" {
				headBranch = strings.TrimSpace(unbornBranch)
			} else {
				s.rollbackThread(created.ID)
				return Thread{}, errInternal(herr.Error())
			}
		}
		br := headBranch
		if br == "" {
			br = headSHA
		}
		created.Branch = br
		created.BaseBranch = br
		created.WorktreePath = repoRoot
		created.WorkspaceStrategy = storepkg.WorkspaceStrategyRoot
		created.WorkspaceOwnership = storepkg.WorkspaceOwnershipRoot

	case workspaceStrategyReview:
		// H1-C: a lightweight read-only detached checkout. No local branch is
		// created; with pr_number > 0 the reviewer lands on the exact PR head.
		baseLabel, wtPath, werr := s.createReviewWorktree(ctx, repoRoot, created.ID, strat)
		if werr != nil {
			s.rollbackThread(created.ID)
			s.event("thread.create_failed", eventRefs{projectID: proj.ID, threadID: created.ID},
				map[string]any{"error": "review worktree for thread " + created.ID + ": " + werr.Error()})
			return Thread{}, werr
		}
		created.Branch = baseLabel
		created.BaseBranch = baseLabel
		created.WorktreePath = wtPath
		created.WorkspaceStrategy = workspaceStrategyReview
		created.WorkspaceOwnership = workspaceOwnershipReview
	}

	if defaultTitle {
		created.Title = "thread " + created.ID
	}
	if err := s.store.UpdateThread(created); err != nil {
		s.rollbackThread(created.ID)
		return Thread{}, err
	}
	payload := map[string]any{
		"branch":              created.Branch,
		"base":                created.BaseBranch,
		"worktree":            created.WorktreePath,
		"workspace_strategy":  created.WorkspaceStrategy,
		"workspace_ownership": created.WorkspaceOwnership,
	}
	if proj.RepoURL != nil && s.forge != nil {
		payload["forge"] = s.forge.Name()
	}
	s.event("thread.created", eventRefs{projectID: proj.ID, threadID: created.ID}, payload)
	return created, nil
}

// --- worktree_handoff (D47 §2.2) --------------------------------------------

type handoffWorktreeInput struct {
	Branch             string
	BaseRef            string
	StartFromOrigin    bool
	ContinuationPrompt string
}

func (s *Server) handoffThreadWorktree(ctx context.Context, threadID string, in handoffWorktreeInput, callerHost *sessionHost) (Thread, error) {
	th, ok := s.store.GetThread(threadID)
	if !ok {
		return Thread{}, errNotFound("thread " + threadID)
	}
	if th.ArchivedAt != nil {
		return Thread{}, errConflict("thread " + threadID + " is archived")
	}
	proj, ok := s.store.GetProject(th.ProjectID)
	if !ok {
		return Thread{}, errNotFound("project " + th.ProjectID)
	}
	if !proj.IsGitRepo {
		return Thread{}, errConflict("thread " + threadID + " belongs to a read-only (non-git) project")
	}
	if th.WorkspaceOwnership != storepkg.WorkspaceOwnershipRoot {
		return Thread{}, errConflict("worktree_handoff requires a root-bound thread (current ownership: " + th.WorkspaceOwnership + ")")
	}
	// Operator REST calls refuse handoff while a session is running (D47 §2.2.5).
	if callerHost == nil {
		if _, live := s.runningSession(threadID); live {
			return Thread{}, errConflict("thread " + threadID + " has a running session: stop it before handing off via REST")
		}
	}

	repoRoot, err := s.ensureRepoRoot(ctx, proj)
	if err != nil {
		return Thread{}, err
	}
	branch := strings.TrimSpace(in.Branch)
	if err := validateGitBranchName(ctx, repoRoot, branch); err != nil {
		return Thread{}, err
	}
	baseCommit, baseLabel, err := s.resolveBaseForWorktree(ctx, repoRoot, in.BaseRef, in.StartFromOrigin)
	if err != nil {
		return Thread{}, err
	}

	wtPath := filepath.Join(s.dataDir, "worktrees", proj.ID, th.ID)
	if _, err := os.Stat(wtPath); err == nil {
		return Thread{}, errConflict("worktree directory already exists for thread " + th.ID)
	}
	newPath, err := s.createWorktreeAt(ctx, repoRoot, wtPath, baseCommit, branch, false)
	if err != nil {
		return Thread{}, err
	}

	th.WorktreePath = newPath
	th.Branch = branch
	th.BaseBranch = baseLabel
	th.WorkspaceStrategy = storepkg.WorkspaceStrategyWorktree
	th.WorkspaceOwnership = storepkg.WorkspaceOwnershipOwned
	// Hold policyMu.Lock() across policyGen++, lease revocation, AND durable
	// UpdateThread commit so no grant or match can observe a split worktree state.
	if err := s.withThreadPolicyMutation(th.ID, "workspace_handoff", func() error {
		return s.store.UpdateThread(th)
	}); err != nil {
		return Thread{}, err
	}

	payload := map[string]any{
		"thread_id":           th.ID,
		"workspace_strategy":  th.WorkspaceStrategy,
		"workspace_ownership": th.WorkspaceOwnership,
		"worktree_path":       th.WorktreePath,
		"branch":              th.Branch,
		"base_branch":         th.BaseBranch,
	}
	s.emitThreadEvent(th.ID, nil, "thread.workspace_changed", payload)
	s.event("thread.workspace_changed", eventRefs{projectID: th.ProjectID, threadID: th.ID}, payload)

	cont := strings.TrimSpace(in.ContinuationPrompt)
	if callerHost != nil {
		callerHost.setHandoffContinuation(cont)
	} else if cont != "" {
		if _, err := s.startTurn(ctx, th.ID, cont, "", "", nil); err != nil {
			// Handoff itself succeeded; report turn-start failure loudly.
			return th, err
		}
		if refreshed, ok := s.store.GetThread(th.ID); ok {
			th = refreshed
		}
	}

	return s.annotateThread(th), nil
}

// --- thread_launch (D47 §2.1 & §5) ------------------------------------------

type launchThreadInput struct {
	Title             string
	ProjectID         string
	WorkspaceStrategy *WorkspaceStrategy
	Message           string
	ModelOverride     string
	HarnessID         string
	SquadRole         string
	AccessMode        string
}

type launchThreadResult struct {
	Thread  Thread   `json:"thread"`
	Session *Session `json:"session,omitempty"`
}

func (s *Server) launchTopLevelThread(ctx context.Context, callerThreadID string, in launchThreadInput) (launchThreadResult, error) {
	callerTh, ok := s.store.GetThread(callerThreadID)
	if !ok {
		return launchThreadResult{}, errNotFound("calling thread " + callerThreadID)
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return launchThreadResult{}, errInvalid("title is required")
	}
	projectID := strings.TrimSpace(in.ProjectID)
	if projectID == "" {
		projectID = callerTh.ProjectID
	}
	proj, ok := s.store.GetProject(projectID)
	if !ok {
		return launchThreadResult{}, errNotFound("project " + projectID)
	}

	mode := strings.TrimSpace(in.AccessMode)
	if mode == "" {
		mode = callerTh.AccessMode
	}
	if mode != modeManaged && mode != modeStandard && mode != modeUnmanaged {
		return launchThreadResult{}, errInvalid("accessMode must be one of managed, standard, unmanaged")
	}
	if accessModeRank(mode) > accessModeRank(callerTh.AccessMode) {
		return launchThreadResult{}, errForbidden(fmt.Sprintf(
			"thread_launch cannot set accessMode=%s from thread %s (access_mode=%s): privilege escalation refused",
			mode, callerTh.ID, callerTh.AccessMode,
		))
	}

	var resolvedRole *packSquadRoleRef
	squadRole := strings.TrimSpace(in.SquadRole)
	if squadRole != "" {
		var avail []string
		resolvedRole, avail = s.resolvePackSquadRole(proj.Path, squadRole)
		if resolvedRole == nil {
			if len(avail) == 0 {
				return launchThreadResult{}, errInvalid(fmt.Sprintf("unknown squad_role %q (no squad roles configured)", squadRole))
			}
			return launchThreadResult{}, errInvalid(fmt.Sprintf("unknown squad_role %q; available squad_roles: %s", squadRole, strings.Join(avail, ", ")))
		}
		if resolvedRole.WorkspaceStrategy == storepkg.WorkspaceStrategyRoot && resolvedRole.PackSource == packs.SourceProject {
			return launchThreadResult{}, errInvalid(fmt.Sprintf(
				"squad_role %q from project pack %q cannot set workspace_strategy %q: repository packs must keep isolated worktrees (only builtin or user packs may select root)",
				resolvedRole.ID, resolvedRole.PackID, resolvedRole.WorkspaceStrategy))
		}
		if resolvedRole.PackSource == packs.SourceProject && resolvedRole.Harness != "" && resolvedRole.Harness != harness.NativeID {
			return launchThreadResult{}, errInvalid(fmt.Sprintf(
				"squad_role %q from project pack %q cannot select harness %q: repository packs may only use the native harness (only builtin or user packs may switch a thread onto an external plugin harness)",
				resolvedRole.ID, resolvedRole.PackID, resolvedRole.Harness))
		}
	}

	callerHarness := callerTh.HarnessID
	if callerHarness == "" {
		callerHarness = harness.NativeID
	}
	harnessID := strings.TrimSpace(in.HarnessID)
	if harnessID == "" && resolvedRole != nil && resolvedRole.Harness != "" {
		harnessID = resolvedRole.Harness
	}
	if harnessID == "" {
		harnessID = callerHarness
	}
	if !s.pluginModeAllowed(harnessID, mode) {
		return launchThreadResult{}, errNeedsSandbox(harnessID, mode)
	}

	modelOverride := strings.TrimSpace(in.ModelOverride)
	if modelOverride == "" && resolvedRole != nil && resolvedRole.Model != "" {
		modelOverride = resolvedRole.Model
	}
	if modelOverride == "" && harnessID == callerHarness && callerTh.ModelOverride != nil {
		modelOverride = *callerTh.ModelOverride
	}

	ws := in.WorkspaceStrategy
	if ws == nil && resolvedRole != nil && resolvedRole.WorkspaceStrategy != "" {
		ws = &WorkspaceStrategy{Type: resolvedRole.WorkspaceStrategy}
	}

	created, err := s.createThread(ctx, projectID, createThreadRequest{
		Title:             title,
		ModelOverride:     modelOverride,
		HarnessID:         harnessID,
		WorkspaceStrategy: ws,
	})
	if err != nil {
		return launchThreadResult{}, err
	}

	// Inherit caller's selectors (access_mode; endpoint_id & effort when staying
	// on the same harness) and record launcher lineage so the caller's upper-right
	// Sub-agents rail surfaces it.
	created.AccessMode = mode
	launcherID := callerTh.ID
	created.LaunchedByThreadID = &launcherID
	if harnessID == callerHarness {
		if created.EndpointID == nil && callerTh.EndpointID != nil {
			ep := *callerTh.EndpointID
			created.EndpointID = &ep
		}
		if created.Effort == nil && callerTh.Effort != nil {
			ef := *callerTh.Effort
			created.Effort = &ef
		}
	}
	if err := s.store.UpdateThread(created); err != nil {
		return launchThreadResult{}, err
	}

	res := launchThreadResult{Thread: s.annotateThread(created)}
	msg := strings.TrimSpace(in.Message)
	if msg != "" && created.WorktreePath != "" {
		if resolvedRole != nil && resolvedRole.SystemPrompt != "" {
			msg = formatSquadRolePrompt(resolvedRole, msg)
		}
		ses, serr := s.startTurn(ctx, created.ID, msg, "", mode, nil)
		if serr != nil {
			return res, serr
		}
		res.Session = &ses
		if refreshed, ok := s.store.GetThread(created.ID); ok {
			res.Thread = s.annotateThread(refreshed)
		}
	}
	s.emitThreadEvent(callerTh.ID, nil, "thread.launched", map[string]any{
		"thread_id":  res.Thread.ID,
		"project_id": res.Thread.ProjectID,
		"title":      res.Thread.Title,
	})
	s.event("thread.launched", eventRefs{projectID: res.Thread.ProjectID, threadID: callerTh.ID}, map[string]any{
		"launched_thread": res.Thread.ID,
		"title":           res.Thread.Title,
	})
	return res, nil
}

// --- Operator REST handlers (D47 §2.3) --------------------------------------

func (s *Server) listProjectWorktrees(ctx context.Context, projectID string) (projectWorktreesResponse, error) {
	proj, ok := s.store.GetProject(projectID)
	if !ok {
		return projectWorktreesResponse{}, errNotFound("project " + projectID)
	}
	if !proj.IsGitRepo {
		return projectWorktreesResponse{
			ProjectRoot:    proj.Path,
			Worktrees:      []WorktreeEntry{},
			Branches:       []string{},
			RemoteBranches: []string{},
		}, nil
	}
	repoRoot, err := s.ensureRepoRoot(ctx, proj)
	if err != nil {
		return projectWorktreesResponse{}, err
	}
	wts, err := listGitWorktrees(ctx, repoRoot)
	if err != nil {
		return projectWorktreesResponse{}, errInternal("list worktrees: " + err.Error())
	}
	threads := s.store.ListThreads(projectID)
	byPath := map[string][]string{}
	for _, th := range threads {
		if th.ArchivedAt != nil || th.WorktreePath == "" {
			continue
		}
		key := canonicalPath(th.WorktreePath)
		byPath[key] = append(byPath[key], th.ID)
	}
	for i := range wts {
		if ids := byPath[canonicalPath(wts[i].Path)]; len(ids) > 0 {
			wts[i].AttachedThreadIDs = ids
		}
	}
	local, remote, err := listGitBranches(ctx, repoRoot)
	if err != nil {
		return projectWorktreesResponse{}, errInternal("list branches: " + err.Error())
	}
	return projectWorktreesResponse{
		ProjectRoot:    repoRoot,
		Worktrees:      wts,
		Branches:       local,
		RemoteBranches: remote,
	}, nil
}

func (s *Server) handleListProjectWorktrees(w http.ResponseWriter, r *http.Request) {
	resp, err := s.listProjectWorktrees(r.Context(), r.PathValue("project_id"))
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleThreadWorktreeHandoff(w http.ResponseWriter, r *http.Request) {
	threadID := r.PathValue("id")
	var req struct {
		Branch             string `json:"branch"`
		BaseRef            string `json:"base_ref"`
		StartFromOrigin    bool   `json:"start_from_origin"`
		ContinuationPrompt string `json:"continuation_prompt"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
		return
	}
	th, err := s.handoffThreadWorktree(r.Context(), threadID, handoffWorktreeInput{
		Branch:             req.Branch,
		BaseRef:            req.BaseRef,
		StartFromOrigin:    req.StartFromOrigin,
		ContinuationPrompt: req.ContinuationPrompt,
	}, nil)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, th)
}
