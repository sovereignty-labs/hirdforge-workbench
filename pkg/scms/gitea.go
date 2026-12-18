// Package scms — the Gitea forge (Phase 4, Task 4.4; PR listing added by
// Phase 9, Task 9.8; opening a pull request is the git panel's click).
// Gitea is the only Forge implementation. Clone's transport is git itself.
// The token is env-sourced (HIRDFORGE_WORKBENCH_GITEA_TOKEN), then the
// keychain (Task 6.4), then the git credential already stored for that
// host. It is header-plumbed and never persisted, logged, or placed in an
// error string.
package scms

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ForgeName is the Name() answer of the Gitea implementation; it lands in
// events so a future second forge is distinguishable in the log.
const ForgeName = "gitea"

// Gitea is the v1 Forge: clone-on-first-thread against a Gitea instance.
// Token is empty for public-only operation. Client, when non-nil, is the
// HTTP client for the Reachable probe (nil = default with a timeout);
// RunClone, when non-nil, replaces Clone's git invocation (tests).
type Gitea struct {
	Token string
	// TokenHost is the canonical host (CanonicalHost form) Token is for. The
	// server always sets it (ResolveConfig refuses a token with no host).
	// Empty means "any host" and exists only for callers that build a Gitea
	// around a single known forge themselves.
	TokenHost string
	// TokenForHost resolves a stored credential for a forge host when no
	// env token is set (Phase 6, Task 6.4: the OS keychain, account = the
	// canonical host — the 5.4 "until 6" credential boundary). ("", nil) =
	// no stored credential (public clone, as before); an error = the store
	// faulted (loud — never a silent public probe of a private repo). Nil =
	// no stored credentials at all (the pre-6.4 shape).
	TokenForHost func(host string) (string, error)
	// CredentialForHost is the last resolver: the git credential the
	// operator already stored for this https host (what `git push` would
	// use). Nil skips it. A store fault from TokenForHost still wins when
	// this returns nothing, so a broken keychain is not silenced.
	CredentialForHost func(host string) (string, error)
	Client            *http.Client
	RunClone          func(ctx context.Context, repoURL, dir, authHeader string) error
	RunOrigin         func(ctx context.Context, dir string) (string, error)

	// viewerMu guards the GetViewer login cache: the resolved login for a
	// host+token pair, refreshed at most every viewerCacheTTL. A nil map
	// means the cache has not been used yet.
	viewerMu     sync.Mutex
	viewerCached map[string]viewerCacheEntry
}

// viewerCacheTTL is how long a resolved GET /api/v1/user login is trusted
// before the next call re-probes the forge.
const viewerCacheTTL = 5 * time.Minute

type viewerCacheEntry struct {
	login     string
	fetchedAt time.Time
}

// tokenFor resolves the credential for host: the env token (Token) wins —
// explicit beats stored — but only for the host it was issued for
// (TokenHost). Every other host falls through to the per-host keychain,
// then the git credential already stored for the host. Any agent can name a
// URL (link_pull_request is a free tool), so an unbound token would be sent
// to whatever host the model chose. A store fault is an error when
// nothing later resolves; no credential anywhere is ("", nil) (the caller
// decides: Reachable turns it into the loud "private repo, no credential"
// error, Clone into a public clone that the pre-flight already gated).
func (g *Gitea) tokenFor(host string) (string, error) {
	if g.Token != "" && (g.TokenHost == "" || g.TokenHost == host) {
		return g.Token, nil
	}
	var storeErr error
	if g.TokenForHost != nil {
		tok, err := g.TokenForHost(host)
		if err != nil {
			storeErr = err
		} else if tok != "" {
			return tok, nil
		}
	}
	if g.CredentialForHost != nil {
		tok, err := g.CredentialForHost(host)
		if err != nil {
			if storeErr != nil {
				return "", storeErr
			}
			return "", err
		}
		if tok != "" {
			return tok, nil
		}
	}
	if storeErr != nil {
		return "", storeErr
	}
	return "", nil
}

// Name implements Forge.
func (g *Gitea) Name() string { return ForgeName }

// TokenHeader renders the clone-time Authorization header for a token. The
// header form (not URL embedding) is the boundary: it lives only in the
// clone process's argv, never in the clone's origin config or error text.
// Exported so the server — and the absence-of-side-effect tests — name the
// one header-plumbing site.
func TokenHeader(token string) string { return "Authorization: token " + token }

// Reachable implements Forge: the pre-flight before any row or clone
// exists. It probes GET <scheme>://<host>/api/v1/repos/<owner>/<repo>:
//   - 200 without a token → public; reachable, no token needed.
//   - 401/403/404 without a token → maybe private: retry with the token
//     when one is configured. Success → reachable (private). Failure →
//     loud error (missing-or-wrong token, or no such repo — git's clone
//     will say which; this probe only says "no").
//   - 401/403/404 with a token already attached → loud error.
//   - 5xx / unreachable host / anything else → loud error, never a guess.
//
// A missing token for a private repo is an error, never a silent
// public-repo probe (doctrine: escalate loudly). Public repos never
// receive the token (it would leak its existence into access logs).
func (g *Gitea) Reachable(ctx context.Context, repoURL string) error {
	canon, err := CanonicalizeRepoURL(repoURL)
	if err != nil {
		return err
	}
	scheme := "https"
	api := scheme + "://" + canon.Host + "/api/v1/repos/" + canon.Owner + "/" + canon.Repo
	// NOTE: canon.Host flattens an explicit port (host_port); the probe
	// re-derives the real host below. A URL with a non-default port keeps
	// working: split the flattening off for the request.
	host := apiHost(repoURL)
	if host != "" {
		api = scheme + "://" + host + "/api/v1/repos/" + canon.Owner + "/" + canon.Repo
	}
	client := g.Client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	status, err := probeRepo(ctx, client, api, "")
	if err != nil {
		return fmt.Errorf("gitea probe %s: %w", api, err)
	}
	switch {
	case status == http.StatusOK:
		return nil // public
	case status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound:
		tok, err := g.tokenFor(canon.Host)
		if err != nil {
			return fmt.Errorf("gitea %s not publicly reachable (probe %d): %w", canon.URL, status, err)
		}
		if tok == "" {
			return fmt.Errorf("gitea %s not publicly reachable (probe %d): set %s or remember a token for this host", canon.URL, status, EnvGiteaToken)
		}
		status2, err := probeRepo(ctx, client, api, tok)
		if err != nil {
			return fmt.Errorf("gitea probe %s (authenticated): %w", api, err)
		}
		if status2 == http.StatusOK {
			return nil // private, token accepted
		}
		return fmt.Errorf("gitea %s not reachable with the configured token (probe %d)", canon.URL, status2)
	default:
		return fmt.Errorf("gitea probe %s: unexpected status %d", api, status)
	}
}

// apiHost re-derives host[:port] from the raw URL (the canonical slug
// flattens ports for the filesystem; the wire needs the real host).
func apiHost(repoURL string) string {
	u := strings.TrimSpace(repoURL)
	u = strings.TrimPrefix(u, "https://")
	u = strings.TrimPrefix(u, "HTTPS://")
	if i := strings.Index(u, "/"); i >= 0 {
		return u[:i]
	}
	return ""
}

// probeRepo is one GET with an optional token; it returns the status and
// discards the body (the probe only says "yes/no", never repo content).
func probeRepo(ctx context.Context, client *http.Client, api, token string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, api, nil)
	if err != nil {
		return 0, err
	}
	if token != "" {
		req.Header.Set("Authorization", "token "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// NeedsAuth reports whether repoURL needs the token: true when the
// unauthenticated probe is anything but 200. The server calls it once at
// thread-create time so public clones never carry the header.
func (g *Gitea) NeedsAuth(ctx context.Context, repoURL string) (bool, error) {
	canon, err := CanonicalizeRepoURL(repoURL)
	if err != nil {
		return false, err
	}
	host := apiHost(repoURL)
	if host == "" {
		return false, fmt.Errorf("gitea %s has no host", canon.URL)
	}
	client := g.Client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	api := "https://" + host + "/api/v1/repos/" + canon.Owner + "/" + canon.Repo
	status, err := probeRepo(ctx, client, api, "")
	if err != nil {
		return false, fmt.Errorf("gitea probe %s: %w", api, err)
	}
	return status != http.StatusOK, nil
}

// Clone implements Forge: `git clone` into dir (fresh, empty — the caller
// decides when; Clone never overwrites). Auth attaches only when the repo
// is private (NeedsAuth probe): public clones never carry the header.
// The header form is the credential boundary (scms.go Clone doc).
func (g *Gitea) Clone(ctx context.Context, repoURL, dir string) error {
	canon, err := CanonicalizeRepoURL(repoURL)
	if err != nil {
		return err
	}
	header := ""
	tok, err := g.tokenFor(canon.Host)
	if err != nil {
		// A down credential store (the pod has no D-Bus) must not block a
		// repo the unauthenticated probe calls public. A private repo still
		// returns the store error, so a missing token is not an anonymous clone.
		priv, perr := g.NeedsAuth(ctx, repoURL)
		if perr != nil || priv {
			return err
		}
		tok = ""
	}
	if tok != "" {
		priv, err := g.NeedsAuth(ctx, repoURL)
		if err != nil {
			return err
		}
		if priv {
			header = TokenHeader(tok)
		}
	}
	run := g.RunClone
	if run == nil {
		run = Clone
	}
	if err := run(ctx, repoURL, dir, header); err != nil {
		return fmt.Errorf("gitea clone %s: %w", repoURL, err)
	}
	return nil
}

// OriginFor returns the clone's origin remote (the reuse-validity check's
// read side); RunOrigin replaces it in tests.
func (g *Gitea) OriginFor(ctx context.Context, dir string) (string, error) {
	if g.RunOrigin != nil {
		return g.RunOrigin(ctx, dir)
	}
	return OriginURL(ctx, dir)
}

// HasCredential implements Forge: does a token resolve for this repo's
// host? Existence only — the value never crosses the return boundary. A
// store fault is an error (loud), so "no credential" is a true answer,
// never a swallowed failure.
func (g *Gitea) HasCredential(ctx context.Context, repoURL string) (bool, error) {
	canon, err := CanonicalizeRepoURL(repoURL)
	if err != nil {
		return false, err
	}
	tok, err := g.tokenFor(canon.Host)
	if err != nil {
		return false, err
	}
	return tok != "", nil
}

// ListPulls implements Forge (Phase 9, Task 9.8): the read-only open-PR
// listing for the activity pane. GET
// <scheme>://<host>/api/v1/repos/<owner>/<repo>/pulls?state=open
// (bounded page size; the pane is a glance surface, not a browser). Unlike
// the clone-time posture, the resolved credential rides the request WHEN
// PRESENT even for a public repo: an authenticated read of one's own forge
// is the expected API shape (the unauthenticated probe's leak concern —
// announcing the token's existence to a stranger's access log — is a
// clone-preflight fact, not an operator listing their own forge).
//
// Every failure is an error: 401/403 says the credential was rejected, 404
// says no such repo, anything else says what the forge answered. An empty
// list means the forge answered 200 with none open — never a silent error,
// never a silent empty (doctrine: escalate loudly).
func (g *Gitea) ListPulls(ctx context.Context, repoURL string) ([]Pull, error) {
	canon, err := CanonicalizeRepoURL(repoURL)
	if err != nil {
		return nil, err
	}
	tok, err := g.tokenFor(canon.Host)
	if err != nil {
		return nil, fmt.Errorf("gitea pulls %s: credential: %w", canon.URL, err)
	}
	api := "https://" + canon.Host + "/api/v1/repos/" + canon.Owner + "/" + canon.Repo + "/pulls?state=open&limit=50"
	if host := apiHost(repoURL); host != "" {
		api = "https://" + host + "/api/v1/repos/" + canon.Owner + "/" + canon.Repo + "/pulls?state=open&limit=50"
	}
	client := g.Client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, api, nil)
	if err != nil {
		return nil, err
	}
	if tok != "" {
		req.Header.Set("Authorization", "token "+tok)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gitea pulls %s: %w", canon.URL, err)
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20)) // bounded read
	if readErr != nil {
		return nil, fmt.Errorf("gitea pulls %s: reading the response: %w", canon.URL, readErr)
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, fmt.Errorf("gitea pulls %s: the configured credential was rejected (%d)", canon.URL, resp.StatusCode)
	case http.StatusNotFound:
		return nil, fmt.Errorf("gitea pulls %s: no such repo, or the credential may not see it (%d)", canon.URL, resp.StatusCode)
	default:
		return nil, fmt.Errorf("gitea pulls %s: unexpected status %d", canon.URL, resp.StatusCode)
	}
	var wire []struct {
		Number    int    `json:"number"`
		Title     string `json:"title"`
		State     string `json:"state"`
		HTMLURL   string `json:"html_url"`
		CreatedAt string `json:"created_at"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, fmt.Errorf("gitea pulls %s: unparsable listing (%v): %s", canon.URL, err, clipBody(raw))
	}
	out := make([]Pull, 0, len(wire))
	for _, p := range wire {
		out = append(out, Pull{
			Number: p.Number, Title: p.Title, State: p.State,
			Author: p.User.Login, WebURL: p.HTMLURL, CreatedAt: p.CreatedAt,
		})
	}
	return out, nil
}

// clipBody bounds an error message's share of a response body.
func clipBody(raw []byte) string {
	const max = 200
	s := strings.TrimSpace(string(raw))
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// redact removes a credential from text that might be shown to the operator.
func redact(s, secret string) string {
	if secret == "" || s == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "[redacted]")
}

// GitHTTPHeader implements Forge. The value is safe to pass as one git
// config argument: no newlines, no leading dash. Empty means push without
// an extra header (a public remote).
func (g *Gitea) GitHTTPHeader(ctx context.Context, repoURL string) (string, error) {
	canon, err := CanonicalizeRepoURL(repoURL)
	if err != nil {
		return "", err
	}
	tok, err := g.tokenFor(canon.Host)
	if err != nil {
		return "", err
	}
	if tok == "" {
		return "", nil
	}
	if strings.ContainsAny(tok, "\r\n ") || strings.HasPrefix(tok, "-") {
		return "", fmt.Errorf("gitea credential for %s is not safe to pass to git", canon.Host)
	}
	return "Authorization: token " + tok, nil
}

// CreatePull implements Forge. POST
// /api/v1/repos/<owner>/<repo>/pulls with the resolved credential. A 409
// (the forge already has this head and base) looks up the open request and
// returns it with *PullExistsError. The credential is never part of the
// error text.
func (g *Gitea) CreatePull(ctx context.Context, repoURL string, req PullRequest) (Pull, error) {
	req.Title = strings.TrimSpace(req.Title)
	req.Head = strings.TrimSpace(req.Head)
	req.Base = strings.TrimSpace(req.Base)
	if req.Title == "" || req.Head == "" || req.Base == "" {
		return Pull{}, fmt.Errorf("gitea create pull: title, head, and base are required")
	}
	canon, err := CanonicalizeRepoURL(repoURL)
	if err != nil {
		return Pull{}, err
	}
	tok, err := g.tokenFor(canon.Host)
	if err != nil {
		return Pull{}, fmt.Errorf("gitea create pull %s: credential: %s", canon.URL, err.Error())
	}
	if tok == "" {
		return Pull{}, fmt.Errorf("gitea create pull %s: no credential (set %s or store a git credential for this host)", canon.URL, EnvGiteaToken)
	}
	payload, err := json.Marshal(map[string]string{
		"title": req.Title,
		"body":  req.Body,
		"head":  req.Head,
		"base":  req.Base,
	})
	if err != nil {
		return Pull{}, err
	}
	api := repoAPI(repoURL, canon) + "/pulls"
	status, raw, err := g.forgeDo(ctx, http.MethodPost, api, tok, payload)
	if err != nil {
		return Pull{}, fmt.Errorf("gitea create pull %s: %s", canon.URL, redact(err.Error(), tok))
	}
	switch status {
	case http.StatusCreated, http.StatusOK:
		pull, decErr := decodeOnePull(raw)
		if decErr != nil {
			return Pull{}, fmt.Errorf("gitea create pull %s: unparsable response (%v): %s", canon.URL, decErr, redact(clipBody(raw), tok))
		}
		return pull, nil
	case http.StatusConflict:
		return g.pullAlreadyExists(ctx, api, canon, tok, req, raw)
	case http.StatusUnauthorized, http.StatusForbidden:
		return Pull{}, fmt.Errorf("gitea create pull %s: the configured credential was rejected (%d)", canon.URL, status)
	case http.StatusNotFound:
		return Pull{}, fmt.Errorf("gitea create pull %s: no such repo or branch (%d): %s", canon.URL, status, redact(clipBody(raw), tok))
	case http.StatusUnprocessableEntity:
		return Pull{}, fmt.Errorf("gitea create pull %s: the forge refused the request (%d): %s", canon.URL, status, redact(clipBody(raw), tok))
	default:
		return Pull{}, fmt.Errorf("gitea create pull %s: unexpected status %d: %s", canon.URL, status, redact(clipBody(raw), tok))
	}
}

// pullAlreadyExists turns a 409 into the open pull request, or a loud error
// when the forge says one exists and neither the list nor the body names it.
func (g *Gitea) pullAlreadyExists(ctx context.Context, api string, canon CanonicalRepo, tok string, req PullRequest, raw []byte) (Pull, error) {
	found, ok, err := g.findOpenPull(ctx, api, tok, canon.Owner, req.Head, req.Base)
	if err != nil {
		return Pull{}, fmt.Errorf("gitea create pull %s: already exists, and listing it failed: %s", canon.URL, redact(err.Error(), tok))
	}
	if !ok {
		if pull, bodyOK := pullFromConflictBody(raw); bodyOK {
			found = pull
			ok = true
		}
	}
	if !ok {
		return Pull{}, fmt.Errorf("gitea create pull %s: the forge says a pull request already exists, but it was not in the open list: %s", canon.URL, redact(clipBody(raw), tok))
	}
	return found, &PullExistsError{Pull: found}
}

func (g *Gitea) findOpenPull(ctx context.Context, api, tok, owner, head, base string) (Pull, bool, error) {
	q := url.Values{}
	q.Set("state", "open")
	q.Set("limit", "50")
	q.Set("head", owner+":"+head)
	q.Set("base", base)
	status, raw, err := g.forgeDo(ctx, http.MethodGet, api+"?"+q.Encode(), tok, nil)
	if err != nil {
		return Pull{}, false, err
	}
	if status != http.StatusOK {
		return Pull{}, false, fmt.Errorf("status %d: %s", status, redact(clipBody(raw), tok))
	}
	var wire []giteaPullWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return Pull{}, false, fmt.Errorf("unparsable listing: %s", redact(clipBody(raw), tok))
	}
	for _, w := range wire {
		if w.Head.Ref == head && w.Base.Ref == base {
			return w.pull(), true, nil
		}
	}
	return Pull{}, false, nil
}

type giteaPullWire struct {
	Number    int    `json:"number"`
	Title     string `json:"title"`
	State     string `json:"state"`
	HTMLURL   string `json:"html_url"`
	CreatedAt string `json:"created_at"`
	User      struct {
		Login string `json:"login"`
	} `json:"user"`
	Head struct {
		Ref string `json:"ref"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

func (w giteaPullWire) pull() Pull {
	return Pull{
		Number: w.Number, Title: w.Title, State: w.State,
		Author: w.User.Login, WebURL: w.HTMLURL, CreatedAt: w.CreatedAt,
	}
}

func decodeOnePull(raw []byte) (Pull, error) {
	var w giteaPullWire
	if err := json.Unmarshal(raw, &w); err != nil {
		return Pull{}, err
	}
	if w.Number == 0 || w.HTMLURL == "" {
		return Pull{}, fmt.Errorf("response has no number or url")
	}
	return w.pull(), nil
}

// pullFromConflictBody reads a JSON 409 that names the existing request's
// URL. A plain-text 409 is not one (the caller lists instead).
func pullFromConflictBody(raw []byte) (Pull, bool) {
	var body struct {
		Message string `json:"message"`
		URL     string `json:"url"`
	}
	if json.Unmarshal(raw, &body) != nil || body.URL == "" {
		return Pull{}, false
	}
	if !strings.Contains(strings.ToLower(body.Message), "already exists") {
		return Pull{}, false
	}
	return Pull{WebURL: body.URL, State: "open", Title: "existing pull request"}, true
}

func repoAPI(repoURL string, canon CanonicalRepo) string {
	host := apiHost(repoURL)
	if host == "" {
		host = canon.Host
	}
	return "https://" + host + "/api/v1/repos/" + canon.Owner + "/" + canon.Repo
}

// forgeDo is one forge API call. The token rides the header only. Errors
// from the transport do not include the request, so they cannot carry it.
func (g *Gitea) forgeDo(ctx context.Context, method, api, tok string, body []byte) (int, []byte, error) {
	client := g.Client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, api, rdr)
	if err != nil {
		return 0, nil, err
	}
	if tok != "" {
		req.Header.Set("Authorization", "token "+tok)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if readErr != nil {
		return resp.StatusCode, nil, readErr
	}
	return resp.StatusCode, raw, nil
}

// GetPullSnapshot implements Forge (P12, D42): fetches the pull request's
// state/mergeability/head SHA, combined commit CI status, issue comments, and
// submitted PR reviews from Gitea's read-only REST endpoints. Any HTTP or
// decode fault fails loudly with the credential redacted.
func (g *Gitea) GetPullSnapshot(ctx context.Context, repoURL string, number int) (PullSnapshot, error) {
	if number <= 0 {
		return PullSnapshot{}, fmt.Errorf("gitea pull snapshot: invalid pull number %d", number)
	}
	canon, err := CanonicalizeRepoURL(repoURL)
	if err != nil {
		return PullSnapshot{}, err
	}
	tok, err := g.tokenFor(canon.Host)
	if err != nil {
		return PullSnapshot{}, fmt.Errorf("gitea pull #%d %s: credential: %s", number, canon.URL, redact(err.Error(), tok))
	}
	baseAPI := repoAPI(repoURL, canon)

	// 1. Pull request detail.
	prURL := fmt.Sprintf("%s/pulls/%d", baseAPI, number)
	code, raw, err := g.forgeDo(ctx, http.MethodGet, prURL, tok, nil)
	if err != nil {
		return PullSnapshot{}, fmt.Errorf("gitea pull #%d %s: %s", number, canon.URL, redact(err.Error(), tok))
	}
	if err := giteaCheckStatus(code, raw, tok, fmt.Sprintf("gitea pull #%d %s", number, canon.URL)); err != nil {
		return PullSnapshot{}, err
	}
	var prWire struct {
		Number    int    `json:"number"`
		Title     string `json:"title"`
		State     string `json:"state"`
		Merged    bool   `json:"merged"`
		Draft     bool   `json:"draft"`
		Mergeable *bool  `json:"mergeable"`
		HTMLURL   string `json:"html_url"`
		Comments  int    `json:"comments"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			Ref string `json:"ref"`
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	if err := json.Unmarshal(raw, &prWire); err != nil {
		return PullSnapshot{}, fmt.Errorf("gitea pull #%d %s: unparsable pull (%v): %s", number, canon.URL, err, redact(clipBody(raw), tok))
	}
	snap := PullSnapshot{
		Number:       prWire.Number,
		WebURL:       prWire.HTMLURL,
		Title:        prWire.Title,
		Author:       prWire.User.Login,
		State:        strings.ToLower(strings.TrimSpace(prWire.State)),
		Merged:       prWire.Merged,
		Draft:        prWire.Draft,
		Mergeable:    prWire.Mergeable,
		HeadRef:      prWire.Head.Ref,
		HeadSHA:      prWire.Head.SHA,
		BaseRef:      prWire.Base.Ref,
		CommentCount: prWire.Comments,
	}
	if snap.Number == 0 {
		snap.Number = number
	}
	if snap.WebURL == "" {
		snap.WebURL = fmt.Sprintf("%s/pulls/%d", canon.URL, number)
	}

	// 2. Combined commit status for head SHA (Gitea's authoritative CI surface).
	if snap.HeadSHA != "" {
		stURL := fmt.Sprintf("%s/commits/%s/status", baseAPI, url.PathEscape(snap.HeadSHA))
		stCode, stRaw, stErr := g.forgeDo(ctx, http.MethodGet, stURL, tok, nil)
		if stErr != nil {
			return PullSnapshot{}, fmt.Errorf("gitea pull #%d status %s: %s", number, canon.URL, redact(stErr.Error(), tok))
		}
		if err := giteaCheckStatus(stCode, stRaw, tok, fmt.Sprintf("gitea pull #%d status %s", number, canon.URL)); err != nil {
			return PullSnapshot{}, err
		}
		var stWire struct {
			State      string `json:"state"`
			TotalCount int    `json:"total_count"`
			Statuses   []struct {
				Context     string `json:"context"`
				Status      string `json:"status"`
				Description string `json:"description"`
				TargetURL   string `json:"target_url"`
			} `json:"statuses"`
		}
		if err := json.Unmarshal(stRaw, &stWire); err != nil {
			return PullSnapshot{}, fmt.Errorf("gitea pull #%d status %s: unparsable status (%v): %s", number, canon.URL, err, redact(clipBody(stRaw), tok))
		}
		if stWire.TotalCount > 0 || len(stWire.Statuses) > 0 {
			snap.CIState = strings.ToLower(strings.TrimSpace(stWire.State))
			snap.Checks = make([]CheckStatus, 0, len(stWire.Statuses))
			for _, st := range stWire.Statuses {
				snap.Checks = append(snap.Checks, CheckStatus{
					Context:     st.Context,
					Status:      strings.ToLower(strings.TrimSpace(st.Status)),
					Description: st.Description,
					TargetURL:   st.TargetURL,
				})
			}
		}
	}

	// 3. Issue comments. On 403 (missing issue:read scope) try one unauthenticated
	// GET (public repos on Gitea answer it); if that also fails, degrade to empty.
	cURL := fmt.Sprintf("%s/issues/%d/comments", baseAPI, number)
	cCode, cRaw, cErr := g.forgeDo(ctx, http.MethodGet, cURL, tok, nil)
	if cErr == nil && cCode == http.StatusForbidden {
		cCode, cRaw, cErr = g.forgeDo(ctx, http.MethodGet, cURL, "", nil)
	}
	if cErr != nil {
		return PullSnapshot{}, fmt.Errorf("gitea pull #%d comments %s: %s", number, canon.URL, redact(cErr.Error(), tok))
	}
	if cCode != http.StatusOK {
		if cCode != http.StatusForbidden && cCode != http.StatusNotFound {
			return PullSnapshot{}, fmt.Errorf("%s: unexpected status %d on comments: %s", fmt.Sprintf("gitea pull #%d comments %s", number, canon.URL), cCode, redact(clipBody(cRaw), tok))
		}
	} else {
		var cWire []struct {
			ID        int64  `json:"id"`
			Body      string `json:"body"`
			CreatedAt string `json:"created_at"`
			User      struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		if err := json.Unmarshal(cRaw, &cWire); err != nil {
			return PullSnapshot{}, fmt.Errorf("gitea pull #%d comments %s: unparsable comments (%v): %s", number, canon.URL, err, redact(clipBody(cRaw), tok))
		}
		for _, c := range cWire {
			if c.ID > snap.MaxCommentID {
				snap.MaxCommentID = c.ID
			}
			snap.Comments = append(snap.Comments, PullComment{
				ID:        c.ID,
				Author:    c.User.Login,
				Body:      c.Body,
				CreatedAt: c.CreatedAt,
				Kind:      "comment",
			})
		}
	}

	// 4. Submitted pull request reviews (ignore unsubmitted PENDING drafts).
	rURL := fmt.Sprintf("%s/pulls/%d/reviews", baseAPI, number)
	rCode, rRaw, rErr := g.forgeDo(ctx, http.MethodGet, rURL, tok, nil)
	if rErr == nil && rCode == http.StatusForbidden {
		rCode, rRaw, rErr = g.forgeDo(ctx, http.MethodGet, rURL, "", nil)
	}
	if rErr != nil {
		return PullSnapshot{}, fmt.Errorf("gitea pull #%d reviews %s: %s", number, canon.URL, redact(rErr.Error(), tok))
	}
	if rCode != http.StatusOK {
		if rCode != http.StatusForbidden && rCode != http.StatusNotFound {
			return PullSnapshot{}, fmt.Errorf("%s: unexpected status %d on reviews: %s", fmt.Sprintf("gitea pull #%d reviews %s", number, canon.URL), rCode, redact(clipBody(rRaw), tok))
		}
	} else {
		var rWire []struct {
			ID          int64  `json:"id"`
			Body        string `json:"body"`
			State       string `json:"state"`
			SubmittedAt string `json:"submitted_at"`
			UpdatedAt   string `json:"updated_at"`
			User        struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		if err := json.Unmarshal(rRaw, &rWire); err != nil {
			return PullSnapshot{}, fmt.Errorf("gitea pull #%d reviews %s: unparsable reviews (%v): %s", number, canon.URL, err, redact(clipBody(rRaw), tok))
		}
		submittedReviews := 0
		for _, rv := range rWire {
			state := strings.ToUpper(strings.TrimSpace(rv.State))
			if state == "PENDING" {
				continue
			}
			submittedReviews++
			if rv.ID > snap.MaxReviewID {
				snap.MaxReviewID = rv.ID
			}
			ts := rv.SubmittedAt
			if ts == "" {
				ts = rv.UpdatedAt
			}
			snap.Comments = append(snap.Comments, PullComment{
				ID:        rv.ID,
				Author:    rv.User.Login,
				Body:      rv.Body,
				CreatedAt: ts,
				Kind:      "review",
				State:     state,
			})
		}
		if total := len(snap.Comments) + submittedReviews; total > snap.CommentCount {
			snap.CommentCount = total
		}
	}
	return snap, nil
}

func giteaCheckStatus(code int, raw []byte, tok, label string) error {
	switch code {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("%s: the configured credential was rejected (%d)", label, code)
	case http.StatusNotFound:
		return fmt.Errorf("%s: not found, or the credential may not see it (%d)", label, code)
	default:
		return fmt.Errorf("%s: unexpected status %d: %s", label, code, redact(clipBody(raw), tok))
	}
}

// ActOnPullRequest implements PullActor: performs a write action on the PR.
func (g *Gitea) ActOnPullRequest(ctx context.Context, repoURL string, number int, req PullActionRequest) error {
	if number <= 0 {
		return fmt.Errorf("gitea pull action: invalid pull number %d", number)
	}
	canon, err := CanonicalizeRepoURL(repoURL)
	if err != nil {
		return err
	}
	tok, err := g.tokenFor(canon.Host)
	if err != nil {
		return fmt.Errorf("gitea pull #%d %s: credential: %s", number, canon.URL, redact(err.Error(), tok))
	}
	if tok == "" {
		return fmt.Errorf("gitea pull #%d %s: no credential (set %s or store a git credential for this host)", number, canon.URL, EnvGiteaToken)
	}
	baseAPI := repoAPI(repoURL, canon)

	var method, api string
	var payload []byte

	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "merge":
		api = fmt.Sprintf("%s/pulls/%d/merge", baseAPI, number)
		method = http.MethodPost
		mergeMethod := strings.ToLower(strings.TrimSpace(req.MergeMethod))
		if mergeMethod == "" {
			mergeMethod = "merge"
		}
		switch mergeMethod {
		case "merge", "squash", "rebase":
		default:
			return fmt.Errorf("gitea pull #%d %s: invalid merge_method %q", number, canon.URL, req.MergeMethod)
		}
		payload, err = json.Marshal(map[string]any{
			"Do":                        mergeMethod,
			"delete_branch_after_merge": req.DeleteBranch,
		})
		if err != nil {
			return err
		}
	case "close":
		api = fmt.Sprintf("%s/pulls/%d", baseAPI, number)
		method = http.MethodPatch
		payload, err = json.Marshal(map[string]string{"state": "closed"})
		if err != nil {
			return err
		}
	case "approve", "request_changes":
		api = fmt.Sprintf("%s/pulls/%d/reviews", baseAPI, number)
		method = http.MethodPost
		event := "APPROVED"
		if req.Action == "request_changes" {
			event = "REQUEST_CHANGES"
		}
		body := strings.TrimSpace(req.Body)
		if event == "REQUEST_CHANGES" && body == "" {
			body = "Changes requested via Workbench"
		}
		payload, err = json.Marshal(map[string]string{"event": event, "body": body})
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("gitea pull #%d %s: invalid action %q", number, canon.URL, req.Action)
	}

	status, raw, err := g.forgeDo(ctx, method, api, tok, payload)
	if err != nil {
		return fmt.Errorf("gitea pull #%d %s action %s: %s", number, canon.URL, req.Action, redact(err.Error(), tok))
	}
	switch status {
	case http.StatusOK, http.StatusCreated:
		return nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("gitea pull #%d %s action %s: the configured credential was rejected (%d)", number, canon.URL, req.Action, status)
	case http.StatusNotFound:
		return fmt.Errorf("gitea pull #%d %s action %s: not found, or the credential may not see it (%d)", number, canon.URL, req.Action, status)
	case http.StatusMethodNotAllowed:
		// The bot-account merge refusal ("User not allowed to merge PR"):
		// carry the forge's message through so the caller can point the
		// operator at a personal Operator Merge Token instead of a bare 500.
		msg := strings.TrimSpace(strings.Trim(string(raw), `"{}`))
		if msg == "" {
			msg = fmt.Sprintf("not allowed (%d)", status)
		}
		return fmt.Errorf("gitea pull #%d %s action %s: %s (%d)", number, canon.URL, req.Action, redact(msg, tok), status)
	default:
		return fmt.Errorf("gitea pull #%d %s action %s: unexpected status %d: %s", number, canon.URL, req.Action, status, redact(clipBody(raw), tok))
	}
}

// GetViewer implements Forge: GET /api/v1/user with the resolved credential
// for repoURL's host. The host comes from repoURL (scheme included), so the
// per-host keychain (TokenForHost) and stored git credentials work even when
// TokenHost is "" — and multi-host setups each resolve their own token. With
// no repoURL the TokenHost env-token host is the only fallback. Returns the
// account's login, cached per host+token for viewerCacheTTL. "" with nil
// error is the graceful fallback when no credential resolves or the forge
// cannot answer (401/403/etc) — the UI then simply shows the Approve button
// and lets Gitea's 422 (also mapped cleanly upstream) be the backstop.
func (g *Gitea) GetViewer(ctx context.Context, repoURL string) (string, error) {
	repoURL = strings.TrimSpace(repoURL)
	scheme := "https"
	host := strings.TrimSpace(g.TokenHost)
	if repoURL != "" {
		// Take scheme + host from repoURL itself, mirroring how the rest of
		// gitea.go builds API URLs: production forges are https, but local
		// httptest servers and dev forges speak http. url.Parse handles both
		// (and any explicit port) generically — CanonicalizeRepoURL rejects
		// http:// and flattens ports, neither of which we want here.
		if u, err := url.Parse(repoURL); err == nil {
			if s := u.Scheme; s != "" {
				scheme = s
			}
			if h := u.Host; h != "" {
				host = h
			}
		} else if h := apiHost(repoURL); h != "" {
			host = h
		}
	}
	if host == "" {
		return "", nil
	}
	tok, err := g.tokenFor(host)
	if err != nil {
		return "", nil // graceful: credential store faulted, fall through
	}
	if tok == "" {
		return "", nil
	}

	cacheKey := host + "\x00" + tok
	g.viewerMu.Lock()
	if g.viewerCached == nil {
		g.viewerCached = map[string]viewerCacheEntry{}
	}
	if e, ok := g.viewerCached[cacheKey]; ok && time.Since(e.fetchedAt) < viewerCacheTTL {
		g.viewerMu.Unlock()
		return e.login, nil
	}
	g.viewerMu.Unlock()

	api := scheme + "://" + host + "/api/v1/user"
	code, raw, err := g.forgeDo(ctx, http.MethodGet, api, tok, nil)
	if err != nil {
		return "", nil
	}
	if code != http.StatusOK {
		return "", nil
	}
	var user struct {
		Login string `json:"login"`
	}
	if err := json.Unmarshal(raw, &user); err != nil || user.Login == "" {
		return "", nil
	}
	g.viewerMu.Lock()
	g.viewerCached[cacheKey] = viewerCacheEntry{login: user.Login, fetchedAt: time.Now()}
	g.viewerMu.Unlock()
	return user.Login, nil
}
