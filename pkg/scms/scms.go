// Package scms is the v2 workbench server's SCM adapter (Phase 4, Task
// 4.4): a Forge behind an interface, Gitea the only implementation. v1's
// transport for cloning is git itself (Clone is `git clone`); the one API
// surfaces are the Reachable pre-flight and the read-only open-PR listing
// (Phase 9, Task 9.8). Push, fetch, and PR WRITE ops are NOT in this
// interface — E2 scm_write stays denied (spec stop-and-ask #4; the Phase 9
// exit ratifies read-only PRs and keeps push out).
//
// The design contract is docs/specs/PHASE4_SCMS_ADAPTER_DESIGN_v1.md
// (stop-and-ask #5, approved as-drafted 2026-09-06).
package scms

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// EnvGiteaToken is the single credential source (config.go's
// HIRDFORGE_WORKBENCH_* family): read once at server start into the Forge
// constructor; absent = public repos only. Never a column, never an event
// payload, never an error string.
const EnvGiteaToken = "HIRDFORGE_WORKBENCH_GITEA_TOKEN"

// EnvGiteaHost names the one forge host EnvGiteaToken is for (a bare host,
// host:port, or a URL). A token is a credential for a forge, not for the
// internet: the server refuses to start with a token and no host, and the
// token is never sent anywhere else.
const EnvGiteaHost = "HIRDFORGE_WORKBENCH_GITEA_HOST"

// CloneDir returns the server-owned clone root for a canonical repo:
// <dataDir>/clones/<host>/<owner>/<repo>. Derived before insert from the
// canonicalized repo_url, so the path exists at insert time and the
// live-path uniqueness index dedupes two opens of the same URL to the
// same row for free.
func CloneDir(dataDir string, canon CanonicalRepo) string {
	return filepath.Join(dataDir, "clones", canon.Slug())
}

// EnsureCloneDir parents the clone root (0700, the dataDir posture). The
// clone itself creates the leaf; a non-empty leaf is the caller's loud
// error (Clone never overwrites), not this function's.
func EnsureCloneDir(dir string) error {
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return fmt.Errorf("mkdir %s: %w", parent, err)
	}
	return nil
}

// Forge is the seam between the server and a remote forge. The activity
// pane lists open pull requests and does not act on them. The git panel's
// Open pull request is the write: the operator's click pushes the thread
// branch (never with --force) and calls CreatePull. The agent shell still
// cannot push. The credential never appears in an event, a log line, or
// an error string.
type Forge interface {
	// Name is the forge kind ("gitea"); it lands in events so a future
	// second implementation is distinguishable in the log.
	Name() string
	// Reachable reports whether repoURL exists and the token (if the URL
	// needs auth) is accepted — a pre-flight before any row or clone
	// exists. Any failure is an error the caller surfaces loud; a
	// missing token for a private repo is an error, never a silent
	// public-repo probe (doctrine: escalate loudly).
	Reachable(ctx context.Context, repoURL string) error
	// Clone materializes repoURL at dir (a fresh, empty path). It is
	// clone-once-per-project: the server calls it only when the clone dir
	// does not already hold a valid clone.
	Clone(ctx context.Context, repoURL, dir string) error
	// HasCredential reports whether a forge credential resolves for
	// repoURL's host (env token, the keychain, or the git credential
	// already stored for that host). It answers existence only: the
	// secret never leaves the resolver. An error is a credential-store
	// fault (loud), distinct from "no credential".
	HasCredential(ctx context.Context, repoURL string) (bool, error)
	// ListPulls returns the repo's OPEN pull requests (read-only, Task
	// 9.8). Any failure — unreachable, rejected credential, no such repo
	// — is an error the caller surfaces loud in the pane; an empty list
	// means the forge answered and there are none, never a silent error.
	ListPulls(ctx context.Context, repoURL string) ([]Pull, error)
	// CreatePull opens a pull request. When the forge already has an open
	// request for the same head and base, it returns that pull with
	// *PullExistsError so the caller can show the URL instead of a crash.
	CreatePull(ctx context.Context, repoURL string, req PullRequest) (Pull, error)
	// GitHTTPHeader is the Authorization value for `git -c http.extraHeader`
	// when pushing over https, or "" when no credential resolves. Callers
	// must not log, store, or return it. A store fault is an error.
	GitHTTPHeader(ctx context.Context, repoURL string) (string, error)
	// GetPullSnapshot fetches a read-only point-in-time snapshot of one pull
	// request (P12, D42): PR state/mergeability/head SHA, combined CI commit
	// status, and issue comments + submitted reviews. Any failure is a loud
	// error; credentials never enter the snapshot or error text.
	GetPullSnapshot(ctx context.Context, repoURL string, number int) (PullSnapshot, error)
	// GetViewer returns the login of the account the resolved credential
	// for repoURL's host belongs to (GET /api/v1/user): the UI needs it to
	// know when a PR is self-authored (Gitea refuses self-approval with
	// 422). The host is resolved from repoURL so keychain / git-credential
	// auth (TokenForHost/CredentialForHost, which need a host but no
	// TokenHost) works, and multi-host setups never cross tokens. "" (with
	// a nil error) is the graceful fallback when no credential resolves or
	// the forge cannot answer — never a hard failure, never the token.
	GetViewer(ctx context.Context, repoURL string) (string, error)
}

// PullRequest is one operator-clicked open of a pull request. Head and
// Base are branch names on the same repo. Title is the commit subject
// when the branch is one commit ahead.
type PullRequest struct {
	Title string
	Body  string
	Head  string
	Base  string
}

// PullExistsError carries the pull request the forge already has open for
// these branches. The WebURL is the review link.
type PullExistsError struct {
	Pull Pull
}

func (e *PullExistsError) Error() string {
	if e == nil {
		return "pull request already exists"
	}
	if e.Pull.WebURL != "" {
		return "pull request already exists: " + e.Pull.WebURL
	}
	return fmt.Sprintf("pull request #%d already exists", e.Pull.Number)
}

// Pull is the read-only open-PR row for the activity pane (Phase 9, Task
// 9.8). It carries exactly what the pane displays — no merge state, no
// review tooling: this surface cannot act on the forge, by design.
type Pull struct {
	Number    int    `json:"number"`
	Title     string `json:"title"`
	State     string `json:"state"`
	Author    string `json:"author"`
	WebURL    string `json:"web_url"`
	CreatedAt string `json:"created_at"`
}

// CheckStatus is one commit status / CI check entry on a pull request's head
// commit (P12, D42).
type CheckStatus struct {
	Context     string `json:"context"`
	Status      string `json:"status"`
	Description string `json:"description,omitempty"`
	TargetURL   string `json:"target_url,omitempty"`
}

// PullComment is one issue comment or submitted PR review on a pull request
// (P12, D42). Kind is "comment" or "review"; State is set for reviews
// (e.g. APPROVED, REQUEST_CHANGES, COMMENT).
type PullComment struct {
	ID        int64  `json:"id"`
	Author    string `json:"author"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
	Kind      string `json:"kind"`
	State     string `json:"state,omitempty"`
}

// PullActionRequest is one action on a pull request via PullActor.
type PullActionRequest struct {
	// Action is "merge" | "close" | "approve" | "request_changes".
	Action string `json:"action"`
	// Body is an optional review comment (required for some forges/actions).
	Body string `json:"body,omitempty"`
	// MergeMethod is "merge" | "squash" | "rebase" (defaults to "merge").
	MergeMethod string `json:"merge_method,omitempty"`
	// DeleteBranch asks the forge to delete the head branch after a merge
	// (Gitea's delete_branch_after_merge). Ignored for other actions.
	DeleteBranch bool `json:"delete_branch,omitempty"`
}

// PullActor is the optional interface for performing write actions on PRs
// (e.g. merge, close, approve). Implementations must validate Action and
// MergeMethod strictly.
type PullActor interface {
	ActOnPullRequest(ctx context.Context, repoURL string, number int, req PullActionRequest) error
}

// PullSnapshot is a read-only point-in-time snapshot of a pull request for
// P12 PR monitoring (D42). Mergeable is nil when the forge has not computed
// mergeability yet; CIState is "" when no commit statuses exist.
type PullSnapshot struct {
	Number       int           `json:"number"`
	WebURL       string        `json:"web_url"`
	Title        string        `json:"title"`
	Author       string        `json:"author"`
	State        string        `json:"state"`
	Merged       bool          `json:"merged"`
	Draft        bool          `json:"draft"`
	Mergeable    *bool         `json:"mergeable"`
	HeadRef      string        `json:"head_ref"`
	HeadSHA      string        `json:"head_sha"`
	BaseRef      string        `json:"base_ref"`
	CIState      string        `json:"ci_state"`
	Checks       []CheckStatus `json:"checks,omitempty"`
	Comments     []PullComment `json:"comments,omitempty"`
	MaxCommentID int64         `json:"max_comment_id"`
	MaxReviewID  int64         `json:"max_review_id"`
	CommentCount int           `json:"comment_count"`
}

// CanonicalRepo is a repo_url parsed and normalized for the clone root:
// url-slug clones/<host>/<owner>/<repo>. Non-canonical spellings of the
// same repo (.git suffix, case variants) normalize identically; two
// genuinely different URLs that normalize identically are a real 409.
type CanonicalRepo struct {
	// Host is the lowercased host (port flattened: host_port).
	Host string
	// Owner is the lowercased owner/org.
	Owner string
	// Repo is the lowercased repo name, .git suffix stripped.
	Repo string
	// URL is the canonical https URL (no credentials, no trailing .git).
	URL string
}

// Slug is the clone-root path fragment: <host>/<owner>/<repo>.
func (c CanonicalRepo) Slug() string { return c.Host + "/" + c.Owner + "/" + c.Repo }

// CanonicalHost normalizes a bare forge host to the same form
// CanonicalizeRepoURL's Host takes: lowercased, an explicit port flattened
// (host_port). It is the keychain account form for the Gitea token (Phase 6,
// Task 6.4) — the remember action and the clone-time lookup must agree on
// the spelling, so both go through this one function.
func CanonicalHost(host string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return "", fmt.Errorf("empty host")
	}
	if i := strings.LastIndex(h, ":"); i >= 0 {
		port := h[i+1:]
		if _, err := strconv.Atoi(port); err != nil {
			return "", fmt.Errorf("host %q has a malformed port", host)
		}
		h = h[:i] + "_" + port
	}
	return h, nil
}

// CanonicalizeRepoURL parses repoURL and returns its canonical form. Only
// HTTPS is accepted: SSH (git@…, ssh://) is rejected — key material has
// no Phase 4 boundary (keyring is Phase 6), and the server must not
// silently use ambient ~/.ssh keys. Anything unparsable, non-HTTPS, or
// without exactly an owner/repo path is an error the caller surfaces as
// 400 invalid, loudly at the surface.
func CanonicalizeRepoURL(repoURL string) (CanonicalRepo, error) {
	u, err := url.Parse(strings.TrimSpace(repoURL))
	if err != nil {
		return CanonicalRepo{}, fmt.Errorf("unparsable repo_url %q: %w", repoURL, err)
	}
	if u.User != nil {
		// A credential in the URL is key material in the row/event path:
		// refuse it outright rather than strip-and-continue silently.
		return CanonicalRepo{}, fmt.Errorf("repo_url %q must not embed credentials", repoURL)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return CanonicalRepo{}, fmt.Errorf("repo_url %q must be https (ssh has no Phase 4 credential boundary)", repoURL)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return CanonicalRepo{}, fmt.Errorf("repo_url %q has no host", repoURL)
	}
	// Flatten an explicit port into the slug: "host:port" is legal on
	// disk but ugly; "host_port" keeps Slug() one segment per level.
	if port := u.Port(); port != "" {
		host = host + "_" + port
	}
	// Exactly owner/repo (leading/trailing slashes tolerated, deeper
	// paths and bare hosts rejected).
	segs := []string{}
	for _, s := range strings.Split(u.EscapedPath(), "/") {
		if s != "" {
			segs = append(segs, s)
		}
	}
	if len(segs) != 2 {
		return CanonicalRepo{}, fmt.Errorf("repo_url %q must be https://<host>/<owner>/<repo>", repoURL)
	}
	owner := strings.ToLower(segs[0])
	repo := strings.ToLower(strings.TrimSuffix(segs[1], ".git"))
	if owner == "" || repo == "" || owner == "." || owner == ".." || repo == "." || repo == ".." {
		return CanonicalRepo{}, fmt.Errorf("repo_url %q has an empty or unsafe path segment", repoURL)
	}
	return CanonicalRepo{
		Host:  host,
		Owner: owner,
		Repo:  repo,
		URL:   "https://" + strings.ToLower(u.Host) + "/" + owner + "/" + repo,
	}, nil
}

// ParsePullURL parses a pull request web URL into its canonical repository
// and positive pull request number (P12, D42). Accepts both Gitea
// (https://<host>/<owner>/<repo>/pulls/<n>) and GitHub
// (https://<host>/<owner>/<repo>/pull/<n>) URL shapes, tolerating trailing
// subpaths (e.g. /files, /commits), queries, and fragments. Enforces the same
// https-only and no-embedded-credentials boundary as CanonicalizeRepoURL.
func ParsePullURL(rawURL string) (CanonicalRepo, int, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return CanonicalRepo{}, 0, fmt.Errorf("unparsable pull request URL %q: %w", rawURL, err)
	}
	if u.User != nil {
		return CanonicalRepo{}, 0, fmt.Errorf("pull request URL %q must not embed credentials", rawURL)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return CanonicalRepo{}, 0, fmt.Errorf("pull request URL %q must be https", rawURL)
	}
	segs := []string{}
	for _, s := range strings.Split(u.EscapedPath(), "/") {
		if s != "" {
			segs = append(segs, s)
		}
	}
	if len(segs) < 4 || (segs[2] != "pulls" && segs[2] != "pull") {
		return CanonicalRepo{}, 0, fmt.Errorf("pull request URL %q must be https://<host>/<owner>/<repo>/pulls/<number>", rawURL)
	}
	num, err := strconv.Atoi(segs[3])
	if err != nil || num <= 0 {
		return CanonicalRepo{}, 0, fmt.Errorf("pull request URL %q has invalid pull number %q", rawURL, segs[3])
	}
	canon, err := CanonicalizeRepoURL("https://" + u.Host + "/" + segs[0] + "/" + segs[1])
	if err != nil {
		return CanonicalRepo{}, 0, err
	}
	return canon, num, nil
}

// Clone runs `git clone <url> <dir>`; dir must be a fresh, empty path (the
// caller decides when to clone — Clone never overwrites). authHeader, when
// non-empty, is plumbed via `git -c http.extraHeader=...`, never embedded
// in the URL: a URL-embedded token would persist in the clone's origin
// config, in error text, and in every future `git remote -v` — persistence
// of key material by side effect.
func Clone(ctx context.Context, repoURL, dir, authHeader string) error {
	args := []string{}
	if authHeader != "" {
		args = append(args, "-c", "http.extraHeader="+authHeader)
	}
	args = append(args, "clone", repoURL, dir)
	cmd := exec.CommandContext(ctx, "git", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// OriginURL reads the clone's origin remote (the reuse-validity check:
// the dir must be a repo whose origin matches the project's repo_url
// after canonicalization). A missing/invalid origin is an error — never a
// guess that the dir is "probably ours".
func OriginURL(ctx context.Context, dir string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "config", "--get", "remote.origin.url")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// ValidCloneOrigin reports whether dir is a git repo whose origin matches
// want (both sides canonicalized). Any failure — not a repo, no origin,
// mismatch, or an uncanonicalizable stored URL — is false with a reason;
// the caller surfaces it loud (thread.create_failed), never silently
// re-cloning over operator data.
func ValidCloneOrigin(ctx context.Context, dir, wantURL string) (bool, string) {
	got, err := OriginURL(ctx, dir)
	if err != nil {
		return false, "not a git repo or no origin: " + err.Error()
	}
	gotCanon, err := CanonicalizeRepoURL(got)
	if err != nil {
		// The origin may be an SSH URL from a previous life (or hand-set
		// by the operator): compare raw as a fallback before refusing.
		if strings.TrimSpace(got) == strings.TrimSpace(wantURL) {
			return true, ""
		}
		return false, "origin " + got + " is not an https repo_url"
	}
	wantCanon, err := CanonicalizeRepoURL(wantURL)
	if err != nil {
		// The stored URL passed validation at create; if it no longer
		// parses, that is a fault, not a mismatch.
		return false, "stored repo_url no longer parses: " + err.Error()
	}
	if gotCanon.URL != wantCanon.URL {
		return false, "origin " + gotCanon.URL + " != project repo " + wantCanon.URL
	}
	return true, ""
}
