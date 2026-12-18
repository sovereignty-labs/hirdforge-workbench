// Package forge is the provider-agnostic forge API layer (Wave 1B): one
// ForgeProvider interface over GitHub, Gitea / Forgejo, and GitLab, modelling
// every pull-request operation the workbench server uses today (pkg/scms's
// Gitea-only Forge and cmd/workbench-server's git panel / PR monitor) so Part
// 2 can wire gitpanel_pr.go and pr_monitor.go onto a single seam.
//
// The credential never appears in a returned error, an event payload, or a
// log line. Every HTTP call goes through a client with a bounded timeout —
// http.DefaultClient is never used, so a hung forge cannot pin a goroutine
// forever.
package forge

import (
	"net/url"
	"strconv"
	"strings"
)

// Kind identifies a forge family. KindGitea also covers Forgejo, which speaks
// the same API.
type Kind string

const (
	KindGitHub Kind = "github"
	KindGitea  Kind = "gitea"
	KindGitLab Kind = "gitlab"
)

// Valid reports whether k is one of the three supported kinds.
func (k Kind) Valid() bool {
	switch k {
	case KindGitHub, KindGitea, KindGitLab:
		return true
	}
	return false
}

// String returns the kind as its wire name.
func (k Kind) String() string { return string(k) }

// Known forge hosts used by DetectKind. Detection is a hint, not proof: a
// self-hosted Gitea behind git.example.com must be declared via Config.Kind
// (or Config.BaseURL), not detected.
const (
	hostGitHub  = "github.com"
	hostGitea   = "gitea.com"
	hostForgejo = "forgejo.org"
	hostGitLab  = "gitlab.com"
)

// DetectKind infers the forge kind from a remote URL's host. github.com →
// GitHub; gitea.com / forgejo.org → Gitea (Forgejo compatible); gitlab.com →
// GitLab. Unknown hosts return KindGitea as the workbench's historical default
// (the server today runs Gitea / Forgejo self-hosted).
func DetectKind(remoteURL string) Kind {
	host := urlHost(strings.TrimSpace(remoteURL))
	switch strings.ToLower(host) {
	case hostGitHub:
		return KindGitHub
	case hostGitea, hostForgejo:
		return KindGitea
	case hostGitLab:
		return KindGitLab
	}
	return KindGitea
}

// RepoRef is a parsed repository reference. Owner is the user or (on GitLab)
// the full "group/subgroup/..." path; Repo is the repository name with any
// .git suffix stripped. Scheme keeps the wire scheme (https, or http for a
// local dev forge / httptest server); empty defaults to https when the ref is
// rendered back into a URL.
type RepoRef struct {
	Kind   Kind
	Scheme string
	Host   string // host[:port] as written on the wire
	Owner  string
	Repo   string
}

// CanonicalURL renders the canonical https repository URL (no credentials,
// no .git suffix, no trailing slash).
func (r RepoRef) CanonicalURL() string {
	scheme := r.Scheme
	if scheme == "" {
		scheme = "https"
	}
	return scheme + "://" + r.Host + "/" + r.Owner + "/" + r.Repo
}

// ErrNoRepoURL is returned by ParseRepoURL for an empty remote URL.
var errEmptyRemoteURL = &parseError{"remote URL is empty"}

type parseError struct{ msg string }

func (e *parseError) Error() string { return e.msg }

// ParseRepoURL parses a git remote URL into a RepoRef. Supported shapes:
//
//	https://github.com/owner/repo.git
//	https://gitlab.example.com/group/subgroup/repo
//	http://localhost:3000/owner/repo        (local dev forge / tests)
//	git@github.com:owner/repo.git
//	ssh://git@host:port/owner/repo.git
//
// SSH forms are fully parsed (host and path) even though API calls ride
// https: the token never lives in SSH key material. An embedded password is
// dropped, an embedded username (https://user@host/...) is preserved as the
// forge user for API path building. .git suffixes are stripped; owner/repo
// (at least) are required.
func ParseRepoURL(remoteURL string) (RepoRef, error) {
	raw := strings.TrimSpace(remoteURL)
	if raw == "" {
		return RepoRef{}, errEmptyRemoteURL
	}
	if ssh, ok := parseSCPStyle(raw); ok {
		return ssh, nil
	}
	if strings.HasPrefix(strings.ToLower(raw), "ssh://") {
		return parseSSHURL(raw)
	}
	if strings.HasPrefix(strings.ToLower(raw), "git://") {
		return parseGenericURL(raw, "git")
	}
	if strings.HasPrefix(strings.ToLower(raw), "https://") || strings.HasPrefix(strings.ToLower(raw), "http://") {
		return parseHTTPURL(raw)
	}
	return RepoRef{}, &parseError{"unsupported remote URL " + firstWord(redactCredential(raw))}
}

// parseSCPStyle handles "git@host:owner/repo.git" (no scheme). The colon
// separates host from path; a Windows-style drive letter is not a remote.
func parseSCPStyle(raw string) (RepoRef, bool) {
	at := strings.LastIndex(raw, "@")
	colon := strings.Index(raw, ":")
	if at < 0 || colon < 0 || colon <= at+1 {
		return RepoRef{}, false
	}
	if strings.ContainsAny(raw[:at], "/?#") {
		return RepoRef{}, false
	}
	user := raw[:at]
	host := raw[at+1 : colon]
	path := raw[colon+1:]
	if user == "" || host == "" || path == "" || !strings.Contains(host, ".") && !strings.Contains(host, ":") && !strings.EqualFold(host, "localhost") {
		return RepoRef{}, false
	}
	owner, repo, err := splitOwnerRepo(path)
	if err != nil {
		return RepoRef{}, false
	}
	return RepoRef{Host: host, Owner: owner, Repo: repo}, true
}

func parseSSHURL(raw string) (RepoRef, error) {
	rest := raw[len("ssh://"):]
	// Optional userinfo (git@host or user:pass@host): drop everything up to
	// and including the first '@' so the remaining "host[:port]/path" parses
	// as host + path. The userinfo is never echoed in error messages.
	if at := strings.Index(rest, "@"); at >= 0 {
		rest = rest[at+1:]
	}
	if rest == "" {
		return RepoRef{}, &parseError{"ssh remote URL has no host"}
	}
	// Path starts at the first '/'; everything before it is host[:port].
	i := strings.Index(rest, "/")
	if i < 0 {
		return RepoRef{}, &parseError{"ssh remote URL " + firstWord(rest) + " has no path"}
	}
	host, path := rest[:i], rest[i:]
	owner, repo, err := splitOwnerRepo(path)
	if err != nil {
		return RepoRef{}, err
	}
	return RepoRef{Scheme: "https", Host: host, Owner: owner, Repo: repo}, nil
}

func parseHTTPURL(raw string) (RepoRef, error) {
	scheme := "https"
	if strings.HasPrefix(strings.ToLower(raw), "http://") {
		scheme = "http"
		raw = raw[len("http://"):]
	} else {
		raw = raw[len("https://"):]
	}
	// Hand the whole URL to net/url so userinfo splitting, percent-decoding,
	// and host parsing follow the standard — no hand-rolled '@' scanning.
	u, err := url.Parse(scheme + "://" + raw)
	if err != nil {
		return RepoRef{}, &parseError{"invalid remote URL"}
	}
	if strings.Contains(u.Hostname(), "@") || strings.Contains(u.Hostname(), ":") && !isPort(u.Port()) {
		return RepoRef{}, &parseError{"invalid remote URL host"}
	}
	_ = u.User // username kept only for callers that build authenticated paths
	host := u.Host
	if host == "" {
		return RepoRef{}, &parseError{"remote URL has no host"}
	}
	owner, repo, err := splitOwnerRepo(u.EscapedPath())
	if err != nil {
		return RepoRef{}, err
	}
	return RepoRef{Scheme: scheme, Host: host, Owner: owner, Repo: repo}, nil
}

// isPort reports whether s is a valid port string (empty or 1-65535).
func isPort(s string) bool {
	if s == "" {
		return true
	}
	n, err := strconv.Atoi(s)
	return err == nil && n > 0 && n <= 65535
}

func parseGenericURL(raw, scheme string) (RepoRef, error) {
	rest := raw[len(scheme)+3:]
	// Drop userinfo (user:pass@host) before any error is formatted so an
	// embedded password never leaks.
	if at := strings.Index(rest, "@"); at >= 0 {
		rest = rest[at+1:]
	}
	i := strings.Index(rest, "/")
	if i < 0 {
		return RepoRef{}, &parseError{"remote URL " + firstWord(rest) + " has no path"}
	}
	host, path := rest[:i], rest[i:]
	owner, repo, err := splitOwnerRepo(path)
	if err != nil {
		return RepoRef{}, err
	}
	return RepoRef{Scheme: "https", Host: host, Owner: owner, Repo: repo}, nil
}

// redactCredential strips any "user:pass@" or "user@" userinfo from a URL
// before it is embedded in an error message, so a credential never rides into
// a returned error or log line.
func redactCredential(raw string) string {
	at := strings.Index(raw, "@")
	if at < 0 {
		return raw
	}
	// Replace the userinfo with its first character so shape is visible but
	// the password never is.
	return raw[:1] + "…" + raw[at:]
}

// splitOwnerRepo takes a path ("/owner/repo[/...]" or
// "/group/subgroup/repo") and returns the owner (everything before the last
// segment, joined — GitLab subgroup paths live here) and the repo (the last
// segment, .git suffix stripped).
func splitOwnerRepo(path string) (owner, repo string, err error) {
	segs := splitPath(path)
	if len(segs) < 2 {
		return "", "", &parseError{"remote path must contain at least owner/repo"}
	}
	for _, s := range segs {
		if s == "." || s == ".." {
			return "", "", &parseError{"remote path has an unsafe segment"}
		}
	}
	repo = strings.TrimSuffix(segs[len(segs)-1], ".git")
	owner = strings.Join(segs[:len(segs)-1], "/")
	if owner == "" || repo == "" {
		return "", "", &parseError{"remote path has an empty segment"}
	}
	return owner, repo, nil
}

func splitPath(path string) []string {
	segs := []string{}
	for _, s := range strings.Split(path, "/") {
		if s != "" {
			segs = append(segs, s)
		}
	}
	return segs
}

// urlHost extracts the lowercased host[:port] from any remote URL shape
// (used by DetectKind). Returns "" when nothing parses.
func urlHost(raw string) string {
	ref, err := ParseRepoURL(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(ref.Host)
}

func firstWord(s string) string {
	if i := strings.IndexAny(s, " \t\n"); i >= 0 {
		return s[:i] + "…"
	}
	return s
}

// --- API request / response types -------------------------------------------

// CreatePRRequest is one open-pull-request intent: head and base are branch
// names on the same repository.
type CreatePRRequest struct {
	Title string
	Body  string
	Head  string
	Base  string
	Draft bool
}

// MergeOptions tunes MergePullRequest. Method is "merge" | "squash" |
// "rebase" (empty defaults to "merge"); DeleteBranch asks the forge to
// delete the head branch after merging.
type MergeOptions struct {
	Method       string
	DeleteBranch bool
	CommitTitle  string
}

// PullRequest is the normalized pull request / merge request row returned by
// CreatePullRequest and GetPullRequest. State is lowercase ("open",
// "closed"). Mergeable is nil when the forge has not computed mergeability.
type PullRequest struct {
	Number    int    `json:"number"`
	WebURL    string `json:"web_url"`
	Title     string `json:"title"`
	State     string `json:"state"`
	Author    string `json:"author"`
	Draft     bool   `json:"draft"`
	Merged    bool   `json:"merged"`
	Mergeable *bool  `json:"mergeable"`
	HeadRef   string `json:"head_ref"`
	HeadSHA   string `json:"head_sha"`
	BaseRef   string `json:"base_ref"`
	CreatedAt string `json:"created_at"`
}

// Comment is one pull request comment: an issue comment (KindComment) or a
// submitted review (KindReview). State carries a review's verdict
// ("APPROVED", "REQUEST_CHANGES", "COMMENT", ...).
type Comment struct {
	ID        int64  `json:"id"`
	Author    string `json:"author"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
	Kind      string `json:"kind"`
	State     string `json:"state,omitempty"`
}

const (
	CommentIssue  = "comment"
	CommentReview = "review"
)

// Combined CI states (matching the workbench PR monitor's vocabulary).
const (
	CISuccess  = "success"
	CIFailure  = "failure"
	CIPending  = "pending"
	CIUnknown  = "unknown"
	CINone     = ""
	CIError    = "error"
	CIWarning  = "warning"
	CINeutral  = "neutral"
	CIExpected = "expected"
)

// Check is one individual CI check on the head SHA: a combined commit status
// (SourceCommitStatus) or a check run / pipeline (SourceCheckRun).
type Check struct {
	Context     string `json:"context"`
	Status      string `json:"status"`
	Description string `json:"description,omitempty"`
	TargetURL   string `json:"target_url,omitempty"`
	Source      string `json:"source"`
}

// Source values for Check.
const (
	SourceCommitStatus = "commit_status"
	SourceCheckRun     = "check_run"
)

// CIStatus is the combined CI evaluation for one head SHA: the aggregate
// State (CISuccess / CIFailure / CIPending / CIUnknown, or "" when the forge
// reported no checks at all) plus the individual checks it was derived from.
// Aggregation: any failure/error → failure; else any pending/running/queued
// → pending; else all successful/neutral/passed → success; else unknown.
type CIStatus struct {
	State  string  `json:"state"`
	Checks []Check `json:"checks,omitempty"`
}

// PullExistsError wraps ErrPullExists and carries the pull request the forge
// already has open for the same head and base, so a caller can show its URL
// instead of crashing (pkg/scms's PullExistsError, generalized).
type PullExistsError struct {
	Pull PullRequest
}

func (e *PullExistsError) Error() string {
	if e == nil {
		return "pull request already exists"
	}
	if e.Pull.WebURL != "" {
		return "pull request already exists: " + e.Pull.WebURL
	}
	return "pull request #" + itoa(e.Pull.Number) + " already exists"
}

// IsPullExists reports whether err (or anything it wraps) is a
// PullExistsError.
func IsPullExists(err error) bool {
	var e *PullExistsError
	return asError(err, &e)
}

// Error classification, so callers do not string-match.
type ErrorClass int

const (
	ErrNone ErrorClass = iota
	ErrUnauthorized
	ErrForbidden
	ErrNotFound
	ErrUnprocessable
	ErrConflict
	ErrRateLimited
	ErrServer
	ErrTransport
)

// APIError is a non-2xx answer from the forge API. Message never contains
// the credential (it is redacted at the single error-building site).
type APIError struct {
	Kind    Kind
	Status  int
	Class   ErrorClass
	Message string
}

func (e *APIError) Error() string {
	return e.Kind.String() + " " + e.Message
}

// ReviewRef returns the git ref a forge exposes for the head of pull
// request / merge request N: refs/pull/<N>/head on GitHub, Gitea, and
// Forgejo; refs/merge-requests/<N>/head on GitLab.
func ReviewRef(kind Kind, number int) (string, error) {
	if number <= 0 {
		return "", &parseError{"invalid pull request number " + itoa(number)}
	}
	switch kind {
	case KindGitHub, KindGitea:
		return "refs/pull/" + itoa(number) + "/head", nil
	case KindGitLab:
		return "refs/merge-requests/" + itoa(number) + "/head", nil
	}
	return "", &parseError{"unknown forge kind " + kind.String()}
}

// It is the pull request "already exists" sentinel: providers return
// *PullExistsError wrapping it.
var ErrPullExists = &parseError{"pull request already exists"}
