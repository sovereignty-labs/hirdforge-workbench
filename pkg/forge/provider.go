package forge

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// defaultHTTPTimeout bounds every forge API call. A hung remote must never
// pin a goroutine (the http.DefaultClient trap the wave brief calls out).
const defaultHTTPTimeout = 15 * time.Second

// maxResponseBytes bounds one API response read: a forge answering with a
// pathological body cannot exhaust memory.
const maxResponseBytes = 8 << 20

// Config builds a provider via New.
//
// Kind selects the implementation. BaseURL overrides the API base for
// self-hosted forges ("https://git.example.com", or "http://host:port" for a
// dev forge / test server); empty derives it from RepoURL (or
// https://<host>). Token is the API credential (never logged, never in an
// error). HTTPClient replaces the client entirely (tests). Timeout and TLS
// configure the default client.
type Config struct {
	Kind            Kind
	BaseURL         string
	RepoURL         string
	Token           string
	HTTPClient      *http.Client
	Timeout         time.Duration
	TLSClientConfig *tls.Config
}

// ForgeProvider is the unified forge API surface: everything the workbench
// needs to open, watch, and act on pull requests, provider-agnostic.
type ForgeProvider interface {
	// Kind reports the forge family ("github", "gitea", "gitlab").
	Kind() Kind

	// CreatePullRequest opens a pull request. When the forge already has an
	// open request for the same head and base, it returns that pull with
	// *PullExistsError (IsPullExists) so the caller can show the URL.
	CreatePullRequest(ctx context.Context, repo RepoRef, req CreatePRRequest) (*PullRequest, error)

	// GetPullRequest fetches one pull request by number.
	GetPullRequest(ctx context.Context, repo RepoRef, number int) (*PullRequest, error)

	// ListPullRequestChecks evaluates the combined CI state for the head
	// SHA: check runs plus commit statuses (GitHub, Gitea) or pipeline and
	// job statuses (GitLab), aggregated into success / failure / pending /
	// unknown plus the individual checks. State "" means the forge reported
	// no checks at all (never a silent error).
	ListPullRequestChecks(ctx context.Context, repo RepoRef, headSHA string) (*CIStatus, error)

	// ListPullRequestComments returns the pull request's issue comments and
	// submitted reviews, oldest data first as the forge orders them.
	ListPullRequestComments(ctx context.Context, repo RepoRef, number int) ([]Comment, error)

	// MergePullRequest merges the pull request. Method "" defaults to
	// "merge".
	MergePullRequest(ctx context.Context, repo RepoRef, number int, opts MergeOptions) error

	// ReviewRef returns the git ref the forge exposes for the head of pull
	// request number: refs/pull/<N>/head (GitHub, Gitea, Forgejo) or
	// refs/merge-requests/<N>/head (GitLab).
	ReviewRef(number int) string
}

// New builds the provider for cfg.Kind.
func New(cfg Config) (ForgeProvider, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" && strings.TrimSpace(cfg.RepoURL) != "" {
		ref, err := ParseRepoURL(cfg.RepoURL)
		if err != nil {
			return nil, err
		}
		if ref.Scheme == "http" {
			base = "http://" + ref.Host
		} else {
			base = "https://" + ref.Host
		}
	}
	if base != "" {
		u, err := parseBaseURL(base)
		if err != nil {
			return nil, err
		}
		base = u
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	client := cfg.HTTPClient
	if client == nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		if cfg.TLSClientConfig != nil {
			transport.TLSClientConfig = cfg.TLSClientConfig.Clone()
		}
		client = &http.Client{Timeout: timeout, Transport: transport}
	}
	switch cfg.Kind {
	case KindGitHub:
		return &githubProvider{baseProvider{base: base, token: cfg.Token, client: client, authFn: func(token string) string { return "Bearer " + token }}}, nil
	case KindGitea:
		return &giteaProvider{baseProvider{base: base, token: cfg.Token, client: client, authFn: func(token string) string { return "token " + token }}}, nil
	case KindGitLab:
		return &gitlabProvider{baseProvider{base: base, token: cfg.Token, client: client, authFn: func(token string) string { return "PRIVATE-TOKEN " + token }}}, nil
	}
	return nil, fmt.Errorf("forge: unsupported kind %q (want github, gitea, or gitlab)", cfg.Kind)
}

func parseBaseURL(base string) (string, error) {
	if !strings.HasPrefix(strings.ToLower(base), "http://") && !strings.HasPrefix(strings.ToLower(base), "https://") {
		return "", fmt.Errorf("forge: base URL %q must be http(s)", base)
	}
	u, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("forge: base URL %q: %w", base, err)
	}
	if u.Host == "" {
		return "", fmt.Errorf("forge: base URL %q has no host", base)
	}
	// Host confusion guard: userinfo ("user@host") must never ride into an
	// API base — the effective host is what matters, and a base with
	// credentials is a misconfiguration at best.
	if u.User != nil || strings.Contains(u.Host, "@") {
		return "", fmt.Errorf("forge: base URL %q must not contain userinfo (@)", base)
	}
	return strings.TrimRight(base, "/"), nil
}

// apiBase returns the API root for a repo: the configured BaseURL when set,
// else https://<repo host> (http for a dev forge), plus the per-provider API
// prefix (githubProvider/giteaProvider prepend their own).
func (p *baseProvider) apiRoot(repo RepoRef) string {
	if p.base != "" {
		return p.base
	}
	scheme := repo.Scheme
	if scheme == "" || strings.EqualFold(scheme, "https") {
		scheme = "https"
	}
	return scheme + "://" + repo.Host
}

// baseProvider carries the fields shared by all three providers.
type baseProvider struct {
	base   string
	token  string
	client *http.Client
	// authFn renders the Authorization header value (GitHub: "Bearer",
	// Gitea: "token", GitLab: "PRIVATE-TOKEN"). Set by the factory.
	authFn func(token string) string
}

// apiCall is one API call: method, URL, optional JSON body, optional extra
// headers (GitHub version pins, GitLab's PRIVATE-TOKEN). It runs through the
// bounded-timeout client, redacts the token from any error text, and returns
// status + body.
type apiCall struct {
	method  string
	url     string
	body    any // nil, []byte, or a struct to JSON-encode
	headers map[string]string
}

func (p *baseProvider) do(ctx context.Context, kind Kind, call apiCall) (int, []byte, error) {
	var rdr io.Reader
	if call.body != nil {
		switch b := call.body.(type) {
		case []byte:
			rdr = bytes.NewReader(b)
		default:
			enc, err := json.Marshal(call.body)
			if err != nil {
				return 0, nil, err
			}
			rdr = bytes.NewReader(enc)
		}
	}
	req, err := http.NewRequestWithContext(ctx, call.method, call.url, rdr)
	if err != nil {
		return 0, nil, fmt.Errorf("%s: building request: %w", kind, err)
	}
	if p.token != "" {
		if strings.ContainsAny(p.token, "\r\n") {
			return 0, nil, fmt.Errorf("%s: credential is not safe for an HTTP header", kind)
		}
		req.Header.Set("Authorization", p.auth(p.token))
	}
	for k, v := range call.headers {
		req.Header.Set(k, v)
	}
	if call.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%s: %s %s: %s", kind, call.method, redactURL(call.url, p.token), redact(err.Error(), p.token))
	}
	defer resp.Body.Close()
	// Read maxResponseBytes+1: if the (max+1)-th byte exists, the body is
	// oversized and we refuse it explicitly instead of silently truncating
	// JSON mid-parse.
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if readErr != nil {
		return resp.StatusCode, nil, fmt.Errorf("%s: reading %s response: %s", kind, redactURL(call.url, p.token), redact(readErr.Error(), p.token))
	}
	if len(raw) > maxResponseBytes {
		return resp.StatusCode, nil, fmt.Errorf("%s: %s response exceeds %d bytes (refusing oversized body)", kind, redactURL(call.url, p.token), maxResponseBytes)
	}
	return resp.StatusCode, raw, nil
}

// checkAPIStatus maps a non-2xx status to a classified APIError. The body is
// clipped so a huge error page cannot bloat the message; the token never
// appears in it.
func checkAPIStatus(kind Kind, op string, status int, raw []byte, token string) error {
	switch {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusUnauthorized:
		return &APIError{Kind: kind, Status: status, Class: ErrUnauthorized,
			Message: op + ": the configured credential was rejected (401)"}
	case status == http.StatusForbidden:
		return &APIError{Kind: kind, Status: status, Class: ErrForbidden,
			Message: op + ": the configured credential lacks permission (403)"}
	case status == http.StatusNotFound:
		return &APIError{Kind: kind, Status: status, Class: ErrNotFound,
			Message: op + ": not found, or the credential may not see it (404): " + clipBody(raw, token)}
	case status == http.StatusMethodNotAllowed:
		return &APIError{Kind: kind, Status: status, Class: ErrNone,
			Message: op + ": the forge refused the method (405): " + clipBody(raw, token)}
	case status == http.StatusUnprocessableEntity:
		return &APIError{Kind: kind, Status: status, Class: ErrUnprocessable,
			Message: op + ": the forge refused the request (422): " + clipBody(raw, token)}
	case status == http.StatusConflict:
		return &APIError{Kind: kind, Status: status, Class: ErrConflict,
			Message: op + ": conflict (409): " + clipBody(raw, token)}
	case status == http.StatusTooManyRequests:
		return &APIError{Kind: kind, Status: status, Class: ErrRateLimited,
			Message: op + ": rate limit exceeded (429); slow down and retry later"}
	case status >= 500:
		return &APIError{Kind: kind, Status: status, Class: ErrServer,
			Message: op + ": forge server error (" + strconv.Itoa(status) + "): " + clipBody(raw, token)}
	default:
		return &APIError{Kind: kind, Status: status, Class: ErrNone,
			Message: op + ": unexpected status " + strconv.Itoa(status) + ": " + clipBody(raw, token)}
	}
}

// clipBody bounds a response body's share of an error message.
func clipBody(raw []byte, token string) string {
	const max = 200
	s := strings.TrimSpace(string(raw))
	if len(s) > max {
		s = s[:max] + "…"
	}
	return redact(s, token)
}

// redact removes the credential from text that might reach the operator.
func redact(s, secret string) string {
	if secret == "" || s == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "[redacted]")
}

// redactURL hides a token that could appear in a URL path or query.
func redactURL(u, token string) string { return redact(u, token) }

// (errors is used by asError below.)

// itoa avoids pulling strconv into tiny string-build sites.
func itoa(n int) string { return strconv.Itoa(n) }

// asError is errors.As, kept in one place so callers need no errors import.
func asError(err error, target any) bool { return errors.As(err, target) }

// auth renders the provider's Authorization value. Go has no virtual methods,
// so each provider installs a closure into baseProvider.auth (see New).
func (p *baseProvider) auth(token string) string {
	if p.authFn != nil {
		return p.authFn(token)
	}
	return token
}

// pathSegmentURL renders one path segment (owner or repo name) for a REST
// URL path. Each segment is escaped independently (url.PathEscape) so a
// segment containing '/', '?', '#', or '%' cannot inject extra path segments
// or query parts. Segments that are empty or resolve to "." / ".." (after
// unescaping, e.g. "%2e%2e") are rejected.
func pathSegmentURL(seg string) (string, error) {
	if seg == "" || seg == "." || seg == ".." {
		return "", fmt.Errorf("invalid repository path segment %q", seg)
	}
	if decoded, err := url.PathUnescape(seg); err == nil {
		if decoded == "" || decoded == "." || decoded == ".." {
			return "", fmt.Errorf("invalid repository path segment %q", seg)
		}
	}
	if strings.ContainsAny(seg, "/?#") {
		return "", fmt.Errorf("invalid repository path segment %q", seg)
	}
	return url.PathEscape(seg), nil
}

// combineCI aggregates individual check outcomes into one state: any
// failure/error/canceled → failure; else any pending/running/queued →
// pending; else all successful/neutral → success; anything else → unknown.
// The full set is scanned so priority holds regardless of order; no checks is
// "" (the caller distinguishes "no CI" from "CI ok").
func combineCI(checks []Check) string {
	if len(checks) == 0 {
		return CINone
	}
	var sawSuccess bool
	for _, c := range checks {
		switch strings.ToLower(c.Status) {
		case "failure", "error", "failed", "canceled", "cancelled":
			return CIFailure
		}
	}
	for _, c := range checks {
		switch strings.ToLower(c.Status) {
		case "pending", "running", "queued", "in_progress", "waiting", "created", "expected", "manual":
			return CIPending
		}
	}
	for _, c := range checks {
		switch strings.ToLower(c.Status) {
		case "success", "passed", "ok", "neutral":
			sawSuccess = true
		default:
			return CIUnknown
		}
	}
	if sawSuccess {
		return CISuccess
	}
	return CIUnknown
}
