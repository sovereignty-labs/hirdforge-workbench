// Universal forge wiring (Wave A, Track A1): the server's s.forge field stays
// a scmspkg.Forge (Gitea today, unchanged for backward compatibility), while
// every pull-request operation that can target GitHub or GitLab routes
// through pkg/forge (forge.DetectKind + forge.ParseRepoURL + forge.New).
//
// Routing rules:
//   - github.com / gitea.com / forgejo.org / gitlab.com repo URLs route to
//     the matching pkg/forge provider (REST v3 / v4 / v1 respectively).
//   - any other host stays on the legacy s.forge Gitea path, with one
//     exception: a host that answers as GitLab (s.forge is GitLab — see
//     isGitLabForge) routes through the GitLab provider.
//   - GITHUB_TOKEN / GITLAB_TOKEN env credentials are scoped STRICTLY by
//     forge kind: a GitHub token never rides to a Gitea host and a GitLab
//     token never rides to GitHub (and vice versa). Each kind also reads its
//     HIRDFORGE_WORKBENCH_<KIND>_TOKEN (+ _HOST pair) as the deployment-scoped
//     equivalent; GITEA_TOKEN keeps working through the existing s.forge
//     resolver chain.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/forge"
	scmspkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/scms"
)

// Env token names for the universal forge routing (Track A1). GITEA_TOKEN is
// the per-host keychain account form the operator already uses; the
// HIRDFORGE_WORKBENCH_* forms are the deployment-scoped pairs (token + host).
const (
	envForgeGitHubToken = "HIRDFORGE_WORKBENCH_GITHUB_TOKEN"
	envForgeGitHubHost  = "HIRDFORGE_WORKBENCH_GITHUB_HOST"
	envForgeGitLabToken = "HIRDFORGE_WORKBENCH_GITLAB_TOKEN"
	envForgeGitLabHost  = "HIRDFORGE_WORKBENCH_GITLAB_HOST"
	envForgeGiteaToken  = "HIRDFORGE_WORKBENCH_GITEA_TOKEN"
	envForgeGiteaHost   = "HIRDFORGE_WORKBENCH_GITEA_HOST"
	envGitHubTokenAlias = "GITHUB_TOKEN"
	envGitLabTokenAlias = "GITLAB_TOKEN"
)

// --- forge env credential resolution (strictly kind-scoped) -----------------

// forgeEnvToken returns the deployment-scoped env token for kind, or "" when
// unset. A scoped pair (HIRDFORGE_WORKBENCH_<KIND>_TOKEN) is only honored
// when its _HOST names this host (canonicalized, port-flattened); a bare
// pair with no host is used for every host of that kind.
func forgeEnvToken(kind forge.Kind, host string) string {
	var tokEnv, hostEnv string
	switch kind {
	case forge.KindGitHub:
		tokEnv, hostEnv = envForgeGitHubToken, envForgeGitHubHost
	case forge.KindGitLab:
		tokEnv, hostEnv = envForgeGitLabToken, envForgeGitLabHost
	case forge.KindGitea:
		tokEnv, hostEnv = envForgeGiteaToken, envForgeGiteaHost
	default:
		return ""
	}
	tok := strings.TrimSpace(os.Getenv(tokEnv))
	if tok == "" {
		return ""
	}
	wantHost := strings.TrimSpace(os.Getenv(hostEnv))
	if wantHost == "" {
		// A bare scoped token rides only to its kind's public hosts; the
		// per-host credential store covers self-hosted forges.
		if isKnownForgeHost(host) {
			return tok
		}
		return ""
	}
	canon, err := scmspkg.CanonicalHost(wantHost)
	if err != nil || canon != host {
		return ""
	}
	return tok
}

// forgeKindToken resolves the env token to send for repoRef's host, scoped
// STRICTLY by forge kind: the GitHub token is never sent to a Gitea/GitLab
// host and the GitLab token is never sent to GitHub/Gitea. When kind is
// Gitea and no scoped env token matches, fall back to s.forge's credential
// chain (env HIRDFORGE_WORKBENCH_GITEA_TOKEN with its host pin, the keychain,
// the git credential store) so Gitea/Forgejo keeps 100% backward
// compatibility. The returned value is the token only; never log it.
func (s *Server) forgeKindToken(ctx context.Context, kind forge.Kind, ref forge.RepoRef) (string, error) {
	canonHost, err := scmspkg.CanonicalHost(ref.Host)
	if err != nil {
		return "", err
	}
	if tok := forgeEnvToken(kind, canonHost); tok != "" {
		return tok, nil
	}
	switch kind {
	case forge.KindGitHub:
		// GITHUB_TOKEN is STRICT: it rides ONLY to github.com — never to a
		// Gitea or self-hosted host discovered by probing.
		if canonHost == "github.com" {
			if tok := strings.TrimSpace(os.Getenv(envGitHubTokenAlias)); tok != "" {
				return tok, nil
			}
			// Keychain / git-credential fallback, host-matched ONLY to
			// github.com (the operator's `git push` credential).
			return s.forgeStoredHostToken(ctx, canonHost)
		}
		return "", nil
	case forge.KindGitLab:
		// GITLAB_TOKEN is STRICT: it rides ONLY to gitlab.com — never to
		// GitHub/Gitea or an arbitrary host discovered by probing. A
		// self-hosted GitLab needs an explicit HIRDFORGE_WORKBENCH_GITLAB_HOST
		// pin (the forgeEnvToken host-pinned branch above).
		if canonHost == "gitlab.com" {
			if tok := strings.TrimSpace(os.Getenv(envGitLabTokenAlias)); tok != "" {
				return tok, nil
			}
			// Keychain / git-credential fallback, host-matched ONLY to
			// gitlab.com (never the Gitea token in s.forge).
			return s.forgeStoredHostToken(ctx, canonHost)
		}
		return "", nil
	}
	// Gitea/Forgejo (and any host detected as the historical default): the
	// legacy resolver chain, which never crosses tokens either (its env token
	// is host-pinned and the keychain / git store are per-host).
	if s.forge == nil {
		return "", nil
	}
	has, err := s.forge.HasCredential(ctx, ref.CanonicalURL())
	if err != nil {
		return "", fmt.Errorf("forge credential lookup: %w", err)
	}
	if !has {
		return "", nil
	}
	hdr, err := s.forge.GitHTTPHeader(ctx, ref.CanonicalURL())
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(strings.TrimPrefix(hdr, "Authorization: token ")), nil
}

// forgeStoredHostToken resolves the stored credential for the EXACT canonical
// host (the keychain account form, then `git credential fill`) — the operator's
// `git push` credential for that host. The lookup key IS the canonical host, so
// a github.com entry never rides to gitlab.com or a Gitea host, and s.forge is
// never consulted (a fake/mock Gitea would answer every URL). A store fault is
// an error only when nothing later resolves; no credential anywhere is
// ("", nil) — the caller decides.
func (s *Server) forgeStoredHostToken(ctx context.Context, canonHost string) (string, error) {
	if canonHost == "" {
		return "", nil
	}
	_ = ctx // the stores are synchronous; ctx keeps the signature symmetrical
	var storeErr error
	if s.keychain != nil {
		tok, err := s.giteaTokenFor(canonHost)
		if err != nil {
			storeErr = err
		} else if tok != "" {
			return tok, nil
		}
	}
	if tok, err := gitStoredToken(canonHost); err != nil {
		if storeErr != nil {
			return "", storeErr
		}
		storeErr = err
	} else if tok != "" {
		return tok, nil
	}
	if storeErr != nil {
		return "", storeErr
	}
	return "", nil
}

// --- provider routing --------------------------------------------------------

// routeForge decides the pkg/forge provider for repoURL, or returns ok=false
// to keep the legacy s.forge path. ok=false means: the URL is not https, the
// host is neither a known public forge nor a GitLab-answering s.forge, or
// nothing is configured. The s.forge path is the 100%-compatible Gitea
// default; routing only ADDS GitHub/GitLab.
func (s *Server) routeForge(ctx context.Context, repoURL string) (forge.ForgeProvider, forge.RepoRef, bool) {
	ref, err := forge.ParseRepoURL(repoURL)
	if err != nil {
		return nil, forge.RepoRef{}, false
	}
	if strings.TrimSpace(ref.Scheme) != "" && !strings.EqualFold(ref.Scheme, "https") && !strings.EqualFold(ref.Scheme, "http") {
		return nil, forge.RepoRef{}, false
	}
	kind := forge.DetectKind(repoURL)
	if kind == forge.KindGitea {
		if s.forgeIsGitLabHost(ctx, ref.Host) {
			// The probe (or a GitLab-implementation s.forge) decided the
			// kind: it must be GitLab from here on, so the provider and
			// every caller reading ref.Kind agree with the token scoped
			// for that kind. Exactly one probe per route.
			kind = forge.KindGitLab
		} else if !isKnownForgeHost(ref.Host) {
			// Unknown hosts stay unrouted; known public forges keep the
			// historical Gitea default.
			return nil, forge.RepoRef{}, false
		}
	}
	tok, err := s.forgeKindToken(ctx, kind, ref)
	if err != nil {
		// A known public forge (github.com, gitlab.com, …) must never fall
		// back to the legacy Gitea s.forge path when the local credential
		// store is unavailable (e.g. headless Linux / CI container without
		// D-Bus). Route with an empty token (public-repo posture): write
		// callers such as pullAuth call forgeKindToken directly and still
		// surface the loud credential-store fault naming this forge kind.
		tok = ""
	}
	prov, err := forge.New(forge.Config{
		Kind:       kind,
		BaseURL:    s.forgeBaseURLFor(kind, ref.Host),
		RepoURL:    repoURL,
		Token:      tok,
		HTTPClient: s.forgeHTTPClient(),
		// A pinned CA bundle (airgapped pods) rides into the provider's
		// default client, mirroring the git transport's SSL_CERT_FILE pin.
		TLSClientConfig: pinnedTLSConfig(),
	})
	if err != nil {
		return nil, forge.RepoRef{}, false
	}
	ref.Kind = kind
	return prov, ref, true
}

// envForgeTokenName is the env variable name a kind's env credential lives
// in (used in operator-facing refusal messages).
func envForgeTokenName(kind forge.Kind) string {
	switch kind {
	case forge.KindGitHub:
		return envForgeGitHubToken + " (or " + envGitHubTokenAlias + ")"
	case forge.KindGitLab:
		return envForgeGitLabToken + " (or " + envGitLabTokenAlias + ")"
	default:
		return scmspkg.EnvGiteaToken
	}
}

// isKnownForgeHost reports whether host is one of the public forge hosts
// DetectKind recognizes (the routing whitelist).
func isKnownForgeHost(host string) bool {
	switch strings.ToLower(host) {
	case "github.com", "gitea.com", "forgejo.org", "gitlab.com":
		return true
	}
	return false
}

// pinnedTLSConfig builds a tls.Config from the server's CA-bundle env
// (SSL_CERT_FILE / SSL_CERT_DIR / GIT_SSL_CAINFO), or nil when none is set —
// the provider default client then uses the system pool. Mirrors the git
// transport's pins (gitFetchEnv passes the same variables through).
func pinnedTLSConfig() *tls.Config {
	var cfg tls.Config
	changed := false
	if f := firstEnv("SSL_CERT_FILE", "GIT_SSL_CAINFO"); f != "" {
		if pool, err := loadCAPool(f); err == nil {
			cfg.RootCAs = pool
			changed = true
		}
	}
	if dir := firstEnv("SSL_CERT_DIR"); dir != "" {
		if pool, err := loadCAPoolDir(dir); err == nil {
			cfg.RootCAs = pool
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return &cfg
}

// loadCAPool reads one PEM bundle (or a concatenation of PEM certs) into a
// root pool.
func loadCAPool(file string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("no certificates in %s", file)
	}
	return pool, nil
}

// loadCAPoolDir loads every .pem/.crt file in dir into one root pool.
func loadCAPoolDir(dir string) (*x509.CertPool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	loaded := false
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(e.Name()))
		if ext != ".pem" && ext != ".crt" {
			continue
		}
		pem, rerr := os.ReadFile(filepath.Join(dir, e.Name()))
		if rerr != nil {
			continue
		}
		if pool.AppendCertsFromPEM(pem) {
			loaded = true
		}
	}
	if !loaded {
		return nil, fmt.Errorf("no certificates in %s", dir)
	}
	return pool, nil
}

// forgeIsGitLabHost reports whether repoURL's host should be treated as
// GitLab when DetectKind cannot tell (a self-hosted forge answering with the
// GitLab API). It probes s.forge first: when the legacy forge itself is a
// GitLab implementation (its Name() says so), every unknown host is GitLab.
func (s *Server) forgeIsGitLabHost(ctx context.Context, host string) bool {
	if s.forge != nil && strings.EqualFold(strings.TrimSpace(s.forge.Name()), "gitlab") {
		return true
	}
	canonHost, err := scmspkg.CanonicalHost(host)
	if err != nil {
		return false
	}
	tok, err := s.forgeKindToken(ctx, forge.KindGitLab, forge.RepoRef{Host: canonHost})
	if err != nil || tok == "" {
		return false
	}
	// Pinned TLS + cross-host-redirect refusal: the probe only ever talks to
	// the declared host, never a redirect target or an un-pinned CA peer.
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: pinnedTLSConfig(),
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return http.ErrUseLastResponse
			}
			if req.URL != nil && !strings.EqualFold(req.URL.Host, canonHost) {
				return errors.New("forge probe: cross-host redirect refused")
			}
			return nil
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/api/v4/version", nil)
	if err != nil {
		return false
	}
	req.Header.Set("PRIVATE-TOKEN", tok)
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	// GitLab answers /api/v4/version with its version JSON (200) for any
	// authenticated token; a Gitea host answers 404 (and any other host may
	// answer 401 — only a 200 carrying a "version" claim proves GitLab).
	if resp.StatusCode != http.StatusOK {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return false
	}
	var ver struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(body, &ver) != nil {
		return false
	}
	return ver.Version != ""
}

// --- pkg/forge provider -> scmspkg.Forge adapter ----------------------------

// forgeAdapter implements scmspkg.Forge on top of a pkg/forge provider so the
// PR monitor, link/watch flow, and PR actions stay provider-agnostic. The
// legacy Gitea server never routes through it; it is the GitHub/GitLab seam.
type forgeAdapter struct {
	prov forge.ForgeProvider
	ref  forge.RepoRef
	srv  *Server
}

func (a *forgeAdapter) Name() string { return a.prov.Kind().String() }

func (a *forgeAdapter) Reachable(ctx context.Context, repoURL string) error {
	ref, err := forge.ParseRepoURL(repoURL)
	if err != nil {
		return err
	}
	// Any classified API answer (including 404 on a private repo without a
	// credential) proves the API is reachable; only a transport fault fails.
	_, err = a.prov.GetPullRequest(ctx, ref, 1)
	var apiErr *forge.APIError
	if err != nil && !errors.As(err, &apiErr) {
		return err
	}
	return nil
}

func (a *forgeAdapter) Clone(ctx context.Context, repoURL, dir string) error {
	// Cloning is git itself; the provider carries no clone transport.
	return errors.New("forge: clone is not supported through the universal forge adapter")
}

func (a *forgeAdapter) HasCredential(ctx context.Context, repoURL string) (bool, error) {
	ref, err := forge.ParseRepoURL(repoURL)
	if err != nil {
		return false, err
	}
	tok, err := a.srv.forgeKindToken(ctx, a.prov.Kind(), ref)
	if err != nil {
		return false, err
	}
	return tok != "", nil
}

func (a *forgeAdapter) ListPulls(ctx context.Context, repoURL string) ([]scmspkg.Pull, error) {
	return nil, errors.New("forge: list pulls is not supported through the universal forge adapter")
}

func (a *forgeAdapter) CreatePull(ctx context.Context, repoURL string, req scmspkg.PullRequest) (scmspkg.Pull, error) {
	ref, err := forge.ParseRepoURL(repoURL)
	if err != nil {
		return scmspkg.Pull{}, err
	}
	pr, err := a.prov.CreatePullRequest(ctx, ref, forge.CreatePRRequest{
		Title: req.Title, Body: req.Body, Head: req.Head, Base: req.Base,
	})
	if err != nil {
		var exists *forge.PullExistsError
		if errors.As(err, &exists) {
			p := scmspkg.Pull{
				Number: exists.Pull.Number,
				Title:  exists.Pull.Title,
				State:  exists.Pull.State,
				WebURL: exists.Pull.WebURL,
			}
			return p, &scmspkg.PullExistsError{Pull: p}
		}
		return scmspkg.Pull{}, err
	}
	return scmspkg.Pull{
		Number: pr.Number, Title: pr.Title, State: pr.State,
		Author: pr.Author, WebURL: pr.WebURL, CreatedAt: pr.CreatedAt,
	}, nil
}

func (a *forgeAdapter) GitHTTPHeader(ctx context.Context, repoURL string) (string, error) {
	ref, err := forge.ParseRepoURL(repoURL)
	if err != nil {
		return "", err
	}
	tok, err := a.srv.forgeKindToken(ctx, a.prov.Kind(), ref)
	if err != nil {
		return "", err
	}
	if tok == "" {
		return "", nil
	}
	switch a.prov.Kind() {
	case forge.KindGitHub:
		return "Authorization: Bearer " + tok, nil
	case forge.KindGitLab:
		return "Authorization: Bearer " + tok, nil
	default:
		return "Authorization: token " + tok, nil
	}
}

func (a *forgeAdapter) GetPullSnapshot(ctx context.Context, repoURL string, number int) (scmspkg.PullSnapshot, error) {
	ref, err := forge.ParseRepoURL(repoURL)
	if err != nil {
		return scmspkg.PullSnapshot{}, err
	}
	pr, err := a.prov.GetPullRequest(ctx, ref, number)
	if err != nil {
		return scmspkg.PullSnapshot{}, err
	}
	snap := scmspkg.PullSnapshot{
		Number:    pr.Number,
		WebURL:    pr.WebURL,
		Title:     pr.Title,
		Author:    pr.Author,
		State:     pr.State,
		Merged:    pr.Merged,
		Draft:     pr.Draft,
		Mergeable: pr.Mergeable,
		HeadRef:   pr.HeadRef,
		HeadSHA:   pr.HeadSHA,
		BaseRef:   pr.BaseRef,
	}
	if snap.WebURL == "" {
		snap.WebURL = fmt.Sprintf("%s/pulls/%d", ref.CanonicalURL(), number)
	}
	if pr.HeadSHA != "" {
		ci, cerr := a.prov.ListPullRequestChecks(ctx, ref, pr.HeadSHA)
		if cerr != nil {
			return scmspkg.PullSnapshot{}, cerr
		}
		snap.CIState = ci.State
		for _, ck := range ci.Checks {
			snap.Checks = append(snap.Checks, scmspkg.CheckStatus{
				Context: ck.Context, Status: ck.Status,
				Description: ck.Description, TargetURL: ck.TargetURL,
			})
		}
	}
	comments, cerr := a.prov.ListPullRequestComments(ctx, ref, number)
	if cerr != nil {
		return scmspkg.PullSnapshot{}, cerr
	}
	var submittedReviews int
	for _, c := range comments {
		pc := scmspkg.PullComment{
			ID: c.ID, Author: c.Author, Body: c.Body,
			CreatedAt: c.CreatedAt, Kind: c.Kind, State: c.State,
		}
		if c.Kind == forge.CommentReview {
			submittedReviews++
			if c.ID > snap.MaxReviewID {
				snap.MaxReviewID = c.ID
			}
		} else if c.ID > snap.MaxCommentID {
			snap.MaxCommentID = c.ID
		}
		snap.Comments = append(snap.Comments, pc)
	}
	if total := len(snap.Comments) + submittedReviews; total > snap.CommentCount {
		snap.CommentCount = total
	}
	return snap, nil
}

func (a *forgeAdapter) GetViewer(ctx context.Context, repoURL string) (string, error) {
	// The universal provider surface has no viewer endpoint; "" (graceful) is
	// the documented fallback and never a hard failure.
	return "", nil
}

// --- scmspkg.PullActor on top of forge.MergePullRequest ---------------------

func (a *forgeAdapter) ActOnPullRequest(ctx context.Context, repoURL string, number int, req scmspkg.PullActionRequest) error {
	ref, err := forge.ParseRepoURL(repoURL)
	if err != nil {
		return err
	}
	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "merge":
		return a.prov.MergePullRequest(ctx, ref, number, forge.MergeOptions{
			Method: req.MergeMethod, DeleteBranch: req.DeleteBranch, CommitTitle: req.Body,
		})
	case "close":
		// Every provider family answers a state transition through its pull
		// endpoint; pkg/forge has no close verb, so refuse loudly rather than
		// silently succeed.
		return fmt.Errorf("forge: close is not supported through the universal forge adapter for %s", ref.Kind.String())
	default:
		return fmt.Errorf("forge: action %q is not supported through the universal forge adapter", req.Action)
	}
}

// --- gitpanel_pr.go integration ----------------------------------------------

// forgeCreatePull routes one open-pull-request intent through pkg/forge when
// the repo resolves to GitHub or GitLab, and reports routed=true so the
// caller skips the legacy s.forge.CreatePull. When routed=false the caller
// uses the existing Gitea path unchanged.
func (s *Server) forgeCreatePull(ctx context.Context, repoURL string, req scmspkg.PullRequest) (scmspkg.Pull, bool, error) {
	prov, ref, ok := s.routeForge(ctx, repoURL)
	if !ok {
		return scmspkg.Pull{}, false, nil
	}
	pull, err := (&forgeAdapter{prov: prov, ref: ref, srv: s}).CreatePull(ctx, repoURL, req)
	if err != nil {
		return scmspkg.Pull{}, true, err
	}
	return pull, true, nil
}

// --- small helpers -----------------------------------------------------------

func firstEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

// scrubForgeSecret redacts a token from error text that may reach the client.
func scrubForgeSecret(err error, secret string) error {
	if err == nil || secret == "" {
		return err
	}
	msg := strings.ReplaceAll(err.Error(), secret, "[redacted]")
	return errors.New(msg)
}

// --- universal review fetch ref (workspace.go) -------------------------------

// reviewFetchRef derives the forge-specific pull-request fetch ref for a
// repository checkout: GitHub/Gitea/Forgejo answer refs/pull/<N>/head,
// GitLab refs/merge-requests/<N>/head (pkg/forge's ReviewRef). The kind is
// decided from the repo's origin remote URL (forge.ParseRepoURL +
// DetectKind), upgraded to GitLab when the configured s.forge itself is a
// GitLab implementation. Returns "" when the remote is missing, unparseable,
// or its kind has no review ref — callers fall back to the GitHub-style
// convention (the historical behavior).
func (s *Server) reviewFetchRef(ctx context.Context, repoRoot string, number int) string {
	remote := gitOriginRemoteURL(ctx, repoRoot)
	if remote == "" {
		return ""
	}
	ref, err := forge.ParseRepoURL(remote)
	if err != nil {
		return ""
	}
	out, err := forge.ReviewRef(s.forgeKindFor(ctx, ref), number)
	if err != nil {
		return ""
	}
	return out
}

// forgeKindFor decides the kind for a parsed ref: DetectKind, upgraded to
// GitLab when s.forge itself is a GitLab implementation.
func (s *Server) forgeKindFor(ctx context.Context, ref forge.RepoRef) forge.Kind {
	kind := forge.DetectKind(ref.CanonicalURL())
	if kind == forge.KindGitea && s.forge != nil && strings.EqualFold(strings.TrimSpace(s.forge.Name()), "gitlab") {
		return forge.KindGitLab
	}
	return kind
}

// forgeBaseURLFor returns the API base URL override (the Wave A1 httptest
// seam), or "" so the provider derives https://<host>.
func (s *Server) forgeBaseURLFor(kind forge.Kind, host string) string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(s.forgeTestBase)
}

// forgeHTTPClient returns the test-injected HTTP client (the httptest server's
// client, which trusts its certificate), or nil so the provider builds its
// bounded-timeout default client.
func (s *Server) forgeHTTPClient() *http.Client {
	if s != nil && s.forgeTestClient != nil {
		return s.forgeTestClient
	}
	return nil
}
