package forge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// githubAPIVersion pins the GitHub REST API version (docs call it mandatory
// for the v3 surface going forward).
const githubAPIVersion = "2022-11-28"

// githubProvider implements ForgeProvider against GitHub REST v3
// (api.github.com, or GHE / any BaseURL).
type githubProvider struct{ baseProvider }

func (p *githubProvider) Kind() Kind { return KindGitHub }

// ReviewRef implements ForgeProvider: GitHub (like Gitea) exposes
// refs/pull/<N>/head.
func (p *githubProvider) ReviewRef(number int) string {
	ref, _ := ReviewRef(KindGitHub, number)
	return ref
}

func githubHeaders() map[string]string {
	return map[string]string{
		"Accept":               "application/vnd.github+json",
		"X-GitHub-Api-Version": githubAPIVersion,
	}
}

// repoBase renders the REST repo root: <apiRoot>/repos/<owner>/<repo>. Each
// segment is escaped independently so a crafted owner or repo name cannot
// inject extra path segments or query parts (full parity with GitLab, whose
// whole project path is escaped as one unit).
func (p *githubProvider) repoBase(repo RepoRef) (string, error) {
	o, err := pathSegmentURL(repo.Owner)
	if err != nil {
		return "", fmt.Errorf("github repo path: %w", err)
	}
	r, err := pathSegmentURL(repo.Repo)
	if err != nil {
		return "", fmt.Errorf("github repo path: %w", err)
	}
	return p.apiRoot(repo) + "/repos/" + o + "/" + r, nil
}

// ghPR is the wire shape of a GitHub pull request.
type ghPR struct {
	Number    int    `json:"number"`
	HTMLURL   string `json:"html_url"`
	Title     string `json:"title"`
	State     string `json:"state"`
	Draft     bool   `json:"draft"`
	Merged    bool   `json:"merged"`
	CreatedAt string `json:"created_at"`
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
	Mergeable *bool `json:"mergeable"`
}

func (w ghPR) pullRequest() PullRequest {
	state := strings.ToLower(strings.TrimSpace(w.State))
	if state == "closed" && w.Merged {
		state = "merged"
	}
	return PullRequest{
		Number: w.Number, WebURL: w.HTMLURL, Title: w.Title, State: state,
		Author: w.User.Login, Draft: w.Draft, Merged: w.Merged, Mergeable: w.Mergeable,
		HeadRef: w.Head.Ref, HeadSHA: w.Head.SHA, BaseRef: w.Base.Ref, CreatedAt: w.CreatedAt,
	}
}

func decodeGHPR(raw []byte) (PullRequest, error) {
	var w ghPR
	if err := json.Unmarshal(raw, &w); err != nil {
		return PullRequest{}, err
	}
	if w.Number == 0 {
		return PullRequest{}, fmt.Errorf("response carries no pull request number")
	}
	return w.pullRequest(), nil
}

// CreatePullRequest implements ForgeProvider. POST /repos/<o>/<r>/pulls;
// GitHub answers 422 with "A pull request already exists" when one is open
// for the same head and base, which becomes *PullExistsError after a lookup.
func (p *githubProvider) CreatePullRequest(ctx context.Context, repo RepoRef, req CreatePRRequest) (*PullRequest, error) {
	req.Title = strings.TrimSpace(req.Title)
	req.Head = strings.TrimSpace(req.Head)
	req.Base = strings.TrimSpace(req.Base)
	if req.Title == "" || req.Head == "" || req.Base == "" {
		return nil, fmt.Errorf("github create pull request: title, head, and base are required")
	}
	op := "github create pull " + repo.CanonicalURL()
	payload := map[string]any{"title": req.Title, "body": req.Body, "head": req.Head, "base": req.Base}
	if req.Draft {
		payload["draft"] = true
	}
	base, berr := p.repoBase(repo)
	if berr != nil {
		return nil, fmt.Errorf("%s: %w", op, berr)
	}
	status, raw, err := p.do(ctx, KindGitHub, apiCall{
		method: http.MethodPost, url: base + "/pulls", body: payload, headers: githubHeaders(),
	})
	if err != nil {
		return nil, err
	}
	switch status {
	case http.StatusCreated, http.StatusOK:
		pr, derr := decodeGHPR(raw)
		if derr != nil {
			return nil, fmt.Errorf("%s: unparsable response: %s", op, clipBody(raw, p.token))
		}
		return &pr, nil
	case http.StatusUnprocessableEntity:
		if githubAlreadyExists(raw) {
			if existing, ok, lerr := p.findOpenPull(ctx, repo, req.Head, req.Base); lerr == nil && ok {
				return &existing, &PullExistsError{Pull: existing}
			}
			return nil, &PullExistsError{Pull: PullRequest{State: "open", Title: req.Title}}
		}
		return nil, checkAPIStatus(KindGitHub, op, status, raw, p.token)
	default:
		return nil, checkAPIStatus(KindGitHub, op, status, raw, p.token)
	}
}

// githubAlreadyExists detects GitHub's 422 for a duplicate pull request.
func githubAlreadyExists(raw []byte) bool {
	low := strings.ToLower(string(raw))
	return strings.Contains(low, "already exists")
}

func (p *githubProvider) findOpenPull(ctx context.Context, repo RepoRef, head, base string) (PullRequest, bool, error) {
	q := url.Values{}
	q.Set("state", "open")
	q.Set("head", repo.Owner+":"+head)
	q.Set("base", base)
	rbase, berr := p.repoBase(repo)
	if berr != nil {
		return PullRequest{}, false, berr
	}
	status, raw, err := p.do(ctx, KindGitHub, apiCall{
		method:  http.MethodGet,
		url:     rbase + "/pulls?" + q.Encode(),
		headers: githubHeaders(),
	})
	if err != nil {
		return PullRequest{}, false, err
	}
	if status != http.StatusOK {
		return PullRequest{}, false, checkAPIStatus(KindGitHub, "github list pulls "+repo.CanonicalURL(), status, raw, p.token)
	}
	var wire []ghPR
	if err := json.Unmarshal(raw, &wire); err != nil {
		return PullRequest{}, false, err
	}
	for _, w := range wire {
		if w.Head.Ref == head && w.Base.Ref == base {
			return w.pullRequest(), true, nil
		}
	}
	return PullRequest{}, false, nil
}

// GetPullRequest implements ForgeProvider: GET /repos/<o>/<r>/pulls/<n>.
func (p *githubProvider) GetPullRequest(ctx context.Context, repo RepoRef, number int) (*PullRequest, error) {
	if number <= 0 {
		return nil, fmt.Errorf("github pull #%d: invalid pull request number", number)
	}
	op := fmt.Sprintf("github pull #%d %s", number, repo.CanonicalURL())
	base, berr := p.repoBase(repo)
	if berr != nil {
		return nil, fmt.Errorf("%s: %w", op, berr)
	}
	status, raw, err := p.do(ctx, KindGitHub, apiCall{
		method: http.MethodGet, url: base + fmt.Sprintf("/pulls/%d", number), headers: githubHeaders(),
	})
	if err != nil {
		return nil, err
	}
	if err := checkAPIStatus(KindGitHub, op, status, raw, p.token); err != nil {
		return nil, err
	}
	pr, derr := decodeGHPR(raw)
	if derr != nil {
		return nil, fmt.Errorf("%s: unparsable pull request: %s", op, clipBody(raw, p.token))
	}
	return &pr, nil
}

// ListPullRequestChecks implements ForgeProvider: check runs for the head
// SHA plus the combined commit status, aggregated by combineCI.
func (p *githubProvider) ListPullRequestChecks(ctx context.Context, repo RepoRef, headSHA string) (*CIStatus, error) {
	if strings.TrimSpace(headSHA) == "" {
		return nil, fmt.Errorf("github checks %s: head SHA is required", repo.CanonicalURL())
	}
	op := fmt.Sprintf("github checks %s", repo.CanonicalURL())
	out := &CIStatus{}
	base, berr := p.repoBase(repo)
	if berr != nil {
		return nil, fmt.Errorf("%s: %w", op, berr)
	}

	// 1. Combined commit status (authoritative on GHE-era setups; GitHub
	// still answers it for classic integrations).
	ciStatus := fmt.Sprintf("%s/status/%s", base, url.PathEscape(headSHA))
	st, raw, err := p.do(ctx, KindGitHub, apiCall{method: http.MethodGet, url: ciStatus, headers: githubHeaders()})
	if err != nil {
		return nil, err
	}
	switch {
	case st == http.StatusOK:
		var wire struct {
			State    string `json:"state"`
			Statuses []struct {
				Context     string `json:"context"`
				Status      string `json:"state"`
				Description string `json:"description"`
				TargetURL   string `json:"target_url"`
			} `json:"statuses"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil {
			return nil, fmt.Errorf("%s: unparsable commit status: %s", op, clipBody(raw, p.token))
		}
		for _, s := range wire.Statuses {
			out.Checks = append(out.Checks, Check{
				Context: s.Context, Status: mapGitHubStatusState(s.Status),
				Description: s.Description, TargetURL: s.TargetURL, Source: SourceCommitStatus,
			})
		}
	case st == http.StatusNotFound:
		// No combined status recorded: check runs below decide.
	default:
		return nil, checkAPIStatus(KindGitHub, op+" commit status", st, raw, p.token)
	}

	// 2. Check runs for the head SHA.
	crURL := fmt.Sprintf("%s/check-runs/%s", base, url.PathEscape(headSHA))
	cs, craw, err := p.do(ctx, KindGitHub, apiCall{method: http.MethodGet, url: crURL, headers: githubHeaders()})
	if err != nil {
		return nil, err
	}
	switch cs {
	case http.StatusOK:
		var wire struct {
			CheckRuns []struct {
				Name       string `json:"name"`
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
				DetailsURL string `json:"html_url"`
				Output     struct {
					Title string `json:"title"`
				} `json:"output"`
			} `json:"check_runs"`
		}
		if err := json.Unmarshal(craw, &wire); err != nil {
			return nil, fmt.Errorf("%s: unparsable check runs: %s", op, clipBody(craw, p.token))
		}
		for _, r := range wire.CheckRuns {
			out.Checks = append(out.Checks, Check{
				Context: r.Name, Status: mapGitHubCheckRun(r.Status, r.Conclusion),
				Description: r.Output.Title, TargetURL: r.DetailsURL, Source: SourceCheckRun,
			})
		}
	case http.StatusNotFound:
		// No check runs recorded.
	default:
		return nil, checkAPIStatus(KindGitHub, op+" check runs", cs, craw, p.token)
	}

	out.State = combineCI(out.Checks)
	return out, nil
}

// mapGitHubStatusState normalizes a commit status "state" to the workbench
// CI vocabulary.
func mapGitHubStatusState(state string) string {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "success":
		return "success"
	case "failure":
		return "failure"
	case "error":
		return "error"
	case "pending":
		return "pending"
	default:
		return strings.ToLower(strings.TrimSpace(state))
	}
}

// mapGitHubCheckRun maps a check run's (status, conclusion) pair: a
// completed run reports its conclusion; an in-progress one is pending.
func mapGitHubCheckRun(status, conclusion string) string {
	s := strings.ToLower(strings.TrimSpace(status))
	if s != "completed" {
		return "pending"
	}
	c := strings.ToLower(strings.TrimSpace(conclusion))
	switch c {
	case "success", "neutral", "skipped":
		return "success"
	case "failure", "timed_out", "startup_failure", "stale", "cancelled":
		return "failure"
	case "action_required":
		return "pending"
	default:
		return c
	}
}

// ListPullRequestComments implements ForgeProvider: issue comments plus
// submitted PR reviews (PENDING drafts ignored, matching pkg/scms).
func (p *githubProvider) ListPullRequestComments(ctx context.Context, repo RepoRef, number int) ([]Comment, error) {
	if number <= 0 {
		return nil, fmt.Errorf("github comments #%d: invalid pull request number", number)
	}
	op := fmt.Sprintf("github comments #%d %s", number, repo.CanonicalURL())
	rbase, berr := p.repoBase(repo)
	if berr != nil {
		return nil, fmt.Errorf("%s: %w", op, berr)
	}
	base := rbase + fmt.Sprintf("/issues/%d", number)

	var out []Comment
	// Issue comments.
	ist, iraw, err := p.do(ctx, KindGitHub, apiCall{method: http.MethodGet, url: base + "/comments", headers: githubHeaders()})
	if err != nil {
		return nil, err
	}
	if ist == http.StatusOK {
		var wire []struct {
			ID        int64  `json:"id"`
			Body      string `json:"body"`
			CreatedAt string `json:"created_at"`
			User      struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		if err := json.Unmarshal(iraw, &wire); err != nil {
			return nil, fmt.Errorf("%s: unparsable issue comments: %s", op, clipBody(iraw, p.token))
		}
		for _, c := range wire {
			out = append(out, Comment{ID: c.ID, Author: c.User.Login, Body: c.Body, CreatedAt: c.CreatedAt, Kind: CommentIssue})
		}
	} else if ist != http.StatusNotFound {
		return nil, checkAPIStatus(KindGitHub, op+" issue comments", ist, iraw, p.token)
	}

	// Submitted reviews.
	rst, rraw, err := p.do(ctx, KindGitHub, apiCall{method: http.MethodGet, url: base + "/reviews", headers: githubHeaders()})
	if err != nil {
		return nil, err
	}
	if rst == http.StatusOK {
		var wire []struct {
			ID          int64  `json:"id"`
			Body        string `json:"body"`
			State       string `json:"state"`
			SubmittedAt string `json:"submitted_at"`
			User        struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		if err := json.Unmarshal(rraw, &wire); err != nil {
			return nil, fmt.Errorf("%s: unparsable reviews: %s", op, clipBody(rraw, p.token))
		}
		for _, r := range wire {
			state := strings.ToUpper(strings.TrimSpace(r.State))
			if state == "PENDING" {
				continue
			}
			out = append(out, Comment{ID: r.ID, Author: r.User.Login, Body: r.Body, CreatedAt: r.SubmittedAt, Kind: CommentReview, State: state})
		}
	} else if rst != http.StatusNotFound {
		return nil, checkAPIStatus(KindGitHub, op+" reviews", rst, rraw, p.token)
	}
	return out, nil
}

// MergePullRequest implements ForgeProvider: PUT /repos/<o>/<r>/pulls/<n>/merge.
func (p *githubProvider) MergePullRequest(ctx context.Context, repo RepoRef, number int, opts MergeOptions) error {
	if number <= 0 {
		return fmt.Errorf("github merge #%d: invalid pull request number", number)
	}
	method := strings.ToLower(strings.TrimSpace(opts.Method))
	switch method {
	case "", "merge", "squash", "rebase":
	default:
		return fmt.Errorf("github merge #%d %s: invalid merge method %q", number, repo.CanonicalURL(), opts.Method)
	}
	if method == "" {
		// GitHub answers 422 for an empty merge_method; default to merge
		// (matching giteaProvider.MergePullRequest).
		method = "merge"
	}
	op := fmt.Sprintf("github merge #%d %s", number, repo.CanonicalURL())
	payload := map[string]any{"merge_method": method}
	if opts.DeleteBranch {
		payload["delete_branch"] = true
	}
	if opts.CommitTitle != "" {
		payload["commit_title"] = opts.CommitTitle
	}
	rbase, berr := p.repoBase(repo)
	if berr != nil {
		return fmt.Errorf("%s: %w", op, berr)
	}
	status, raw, err := p.do(ctx, KindGitHub, apiCall{
		method: http.MethodPut,
		url:    rbase + fmt.Sprintf("/pulls/%d/merge", number),
		body:   payload, headers: githubHeaders(),
	})
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK, http.StatusCreated:
		return nil
	case http.StatusConflict, http.StatusMethodNotAllowed, http.StatusUnprocessableEntity:
		// 405: merging is disabled for this repo; 409: not mergeable yet;
		// 422: already merged or bad head SHA. Surface the body.
		return checkAPIStatus(KindGitHub, op, status, raw, p.token)
	default:
		return checkAPIStatus(KindGitHub, op, status, raw, p.token)
	}
}
