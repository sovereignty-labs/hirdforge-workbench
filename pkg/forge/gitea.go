package forge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// giteaProvider implements ForgeProvider against Gitea / Forgejo's API v1,
// matching the semantics of pkg/scms's Gitea implementation (which
// cmd/workbench-server's git panel and PR monitor use today): "Authorization:
// token <tok>", /api/v1/repos/..., combined commit status + PR reviews,
// PullExistsError on a duplicate open request.
type giteaProvider struct{ baseProvider }

func (p *giteaProvider) Kind() Kind { return KindGitea }

// ReviewRef implements ForgeProvider: refs/pull/<N>/head.
func (p *giteaProvider) ReviewRef(number int) string {
	ref, _ := ReviewRef(KindGitea, number)
	return ref
}

// repoBase renders the repo API root: <apiRoot>/api/v1/repos/<owner>/<repo>.
// Each segment is escaped independently so a crafted owner or repo name
// cannot inject extra path segments or query parts (full parity with GitLab).
func (p *giteaProvider) repoBase(repo RepoRef) (string, error) {
	o, err := pathSegmentURL(repo.Owner)
	if err != nil {
		return "", fmt.Errorf("gitea repo path: %w", err)
	}
	r, err := pathSegmentURL(repo.Repo)
	if err != nil {
		return "", fmt.Errorf("gitea repo path: %w", err)
	}
	return p.apiRoot(repo) + "/api/v1/repos/" + o + "/" + r, nil
}

// giteaPR is the wire shape of a Gitea pull request.
type giteaPR struct {
	Number    int    `json:"number"`
	HTMLURL   string `json:"html_url"`
	Title     string `json:"title"`
	State     string `json:"state"`
	Merged    bool   `json:"merged"`
	Draft     bool   `json:"draft"`
	Mergeable *bool  `json:"mergeable"`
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
}

func (w giteaPR) pullRequest() PullRequest {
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

func decodeGiteaPR(raw []byte) (PullRequest, error) {
	var w giteaPR
	if err := json.Unmarshal(raw, &w); err != nil {
		return PullRequest{}, err
	}
	if w.Number == 0 {
		return PullRequest{}, fmt.Errorf("response carries no pull request number")
	}
	return w.pullRequest(), nil
}

// CreatePullRequest implements ForgeProvider. POST /api/v1/repos/<o>/<r>/pulls;
// a 409 (forge already has this head and base) becomes *PullExistsError after
// a lookup — pkg/scms's CreatePull contract, generalized.
func (p *giteaProvider) CreatePullRequest(ctx context.Context, repo RepoRef, req CreatePRRequest) (*PullRequest, error) {
	req.Title = strings.TrimSpace(req.Title)
	req.Head = strings.TrimSpace(req.Head)
	req.Base = strings.TrimSpace(req.Base)
	if req.Title == "" || req.Head == "" || req.Base == "" {
		return nil, fmt.Errorf("gitea create pull request: title, head, and base are required")
	}
	op := "gitea create pull " + repo.CanonicalURL()
	payload := map[string]any{"title": req.Title, "body": req.Body, "head": req.Head, "base": req.Base}
	if req.Draft {
		payload["draft"] = true
	}
	rbase, berr := p.repoBase(repo)
	if berr != nil {
		return nil, fmt.Errorf("%s: %w", op, berr)
	}
	status, raw, err := p.do(ctx, KindGitea, apiCall{
		method: http.MethodPost, url: rbase + "/pulls", body: payload,
	})
	if err != nil {
		return nil, err
	}
	switch status {
	case http.StatusCreated, http.StatusOK:
		pr, derr := decodeGiteaPR(raw)
		if derr != nil {
			return nil, fmt.Errorf("%s: unparsable response: %s", op, clipBody(raw, p.token))
		}
		return &pr, nil
	case http.StatusConflict:
		if existing, ok, lerr := p.findOpenPull(ctx, repo, req.Head, req.Base); lerr == nil && ok {
			return &existing, &PullExistsError{Pull: existing}
		}
		// The 409 body may name the existing request's URL.
		var body struct {
			Message string `json:"message"`
			URL     string `json:"url"`
		}
		if json.Unmarshal(raw, &body) == nil && body.URL != "" &&
			strings.Contains(strings.ToLower(body.Message), "already exists") {
			return nil, &PullExistsError{Pull: PullRequest{WebURL: body.URL, State: "open"}}
		}
		return nil, fmt.Errorf("%s: the forge says a pull request already exists: %s", op, clipBody(raw, p.token))
	default:
		return nil, checkAPIStatus(KindGitea, op, status, raw, p.token)
	}
}

func (p *giteaProvider) findOpenPull(ctx context.Context, repo RepoRef, head, base string) (PullRequest, bool, error) {
	q := url.Values{}
	q.Set("state", "open")
	q.Set("limit", "50")
	q.Set("head", repo.Owner+":"+head)
	q.Set("base", base)
	rbase, berr := p.repoBase(repo)
	if berr != nil {
		return PullRequest{}, false, berr
	}
	status, raw, err := p.do(ctx, KindGitea, apiCall{
		method: http.MethodGet, url: rbase + "/pulls?" + q.Encode(),
	})
	if err != nil {
		return PullRequest{}, false, err
	}
	if status != http.StatusOK {
		return PullRequest{}, false, checkAPIStatus(KindGitea, "gitea list pulls "+repo.CanonicalURL(), status, raw, p.token)
	}
	var wire []giteaPR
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

// GetPullRequest implements ForgeProvider: GET /api/v1/repos/<o>/<r>/pulls/<n>.
func (p *giteaProvider) GetPullRequest(ctx context.Context, repo RepoRef, number int) (*PullRequest, error) {
	if number <= 0 {
		return nil, fmt.Errorf("gitea pull #%d: invalid pull request number", number)
	}
	op := fmt.Sprintf("gitea pull #%d %s", number, repo.CanonicalURL())
	rbase, berr := p.repoBase(repo)
	if berr != nil {
		return nil, fmt.Errorf("%s: %w", op, berr)
	}
	status, raw, err := p.do(ctx, KindGitea, apiCall{
		method: http.MethodGet, url: rbase + fmt.Sprintf("/pulls/%d", number),
	})
	if err != nil {
		return nil, err
	}
	if err := checkAPIStatus(KindGitea, op, status, raw, p.token); err != nil {
		return nil, err
	}
	pr, derr := decodeGiteaPR(raw)
	if derr != nil {
		return nil, fmt.Errorf("%s: unparsable pull request: %s", op, clipBody(raw, p.token))
	}
	return &pr, nil
}

// ListPullRequestChecks implements ForgeProvider: the combined commit status
// for the head SHA (Gitea's authoritative CI surface — the same endpoint
// pkg/scms's GetPullSnapshot reads) plus any actions/check runs a Gitea
// instance reports through the combined endpoint.
func (p *giteaProvider) ListPullRequestChecks(ctx context.Context, repo RepoRef, headSHA string) (*CIStatus, error) {
	if strings.TrimSpace(headSHA) == "" {
		return nil, fmt.Errorf("gitea checks %s: head SHA is required", repo.CanonicalURL())
	}
	op := fmt.Sprintf("gitea checks %s", repo.CanonicalURL())
	rbase, berr := p.repoBase(repo)
	if berr != nil {
		return nil, fmt.Errorf("%s: %w", op, berr)
	}
	stURL := fmt.Sprintf("%s/commits/%s/status", rbase, url.PathEscape(headSHA))
	status, raw, err := p.do(ctx, KindGitea, apiCall{method: http.MethodGet, url: stURL})
	if err != nil {
		return nil, err
	}
	if err := checkAPIStatus(KindGitea, op, status, raw, p.token); err != nil {
		return nil, err
	}
	var wire struct {
		State      string `json:"state"`
		TotalCount int    `json:"total_count"`
		Statuses   []struct {
			Context     string `json:"context"`
			Status      string `json:"status"`
			Description string `json:"description"`
			TargetURL   string `json:"target_url"`
		} `json:"statuses"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, fmt.Errorf("%s: unparsable commit status: %s", op, clipBody(raw, p.token))
	}
	out := &CIStatus{}
	if wire.TotalCount > 0 || len(wire.Statuses) > 0 {
		for _, s := range wire.Statuses {
			out.Checks = append(out.Checks, Check{
				Context: s.Context, Status: strings.ToLower(strings.TrimSpace(s.Status)),
				Description: s.Description, TargetURL: s.TargetURL, Source: SourceCommitStatus,
			})
		}
	}
	// Gitea's combined status aggregates per-context; trust its State when
	// it names one (it already folds the individual statuses together).
	out.State = combineCI(out.Checks)
	if out.Checks == nil && strings.TrimSpace(wire.State) != "" {
		out.State = mapGiteaCombinedState(wire.State)
	}
	return out, nil
}

func mapGiteaCombinedState(state string) string {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "success":
		return CISuccess
	case "failure":
		return CIFailure
	case "pending":
		return CIPending
	default:
		return CIUnknown
	}
}

// ListPullRequestComments implements ForgeProvider: issue comments plus
// submitted PR reviews (PENDING drafts ignored, matching pkg/scms).
func (p *giteaProvider) ListPullRequestComments(ctx context.Context, repo RepoRef, number int) ([]Comment, error) {
	if number <= 0 {
		return nil, fmt.Errorf("gitea comments #%d: invalid pull request number", number)
	}
	op := fmt.Sprintf("gitea comments #%d %s", number, repo.CanonicalURL())
	base, berr := p.repoBase(repo)
	if berr != nil {
		return nil, fmt.Errorf("%s: %w", op, berr)
	}

	var out []Comment
	cURL := fmt.Sprintf("%s/issues/%d/comments", base, number)
	cStatus, cRaw, err := p.do(ctx, KindGitea, apiCall{method: http.MethodGet, url: cURL})
	if err != nil {
		return nil, err
	}
	if cStatus == http.StatusOK {
		var wire []struct {
			ID        int64  `json:"id"`
			Body      string `json:"body"`
			CreatedAt string `json:"created_at"`
			User      struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		if err := json.Unmarshal(cRaw, &wire); err != nil {
			return nil, fmt.Errorf("%s: unparsable comments: %s", op, clipBody(cRaw, p.token))
		}
		for _, c := range wire {
			out = append(out, Comment{ID: c.ID, Author: c.User.Login, Body: c.Body, CreatedAt: c.CreatedAt, Kind: CommentIssue})
		}
	} else if cStatus != http.StatusForbidden && cStatus != http.StatusNotFound {
		return nil, checkAPIStatus(KindGitea, op+" comments", cStatus, cRaw, p.token)
	}

	rURL := fmt.Sprintf("%s/pulls/%d/reviews", base, number)
	rStatus, rRaw, err := p.do(ctx, KindGitea, apiCall{method: http.MethodGet, url: rURL})
	if err != nil {
		return nil, err
	}
	if rStatus == http.StatusOK {
		var wire []struct {
			ID          int64  `json:"id"`
			Body        string `json:"body"`
			State       string `json:"state"`
			SubmittedAt string `json:"submitted_at"`
			UpdatedAt   string `json:"updated_at"`
			User        struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		if err := json.Unmarshal(rRaw, &wire); err != nil {
			return nil, fmt.Errorf("%s: unparsable reviews: %s", op, clipBody(rRaw, p.token))
		}
		for _, r := range wire {
			state := strings.ToUpper(strings.TrimSpace(r.State))
			if state == "PENDING" {
				continue
			}
			ts := r.SubmittedAt
			if ts == "" {
				ts = r.UpdatedAt
			}
			out = append(out, Comment{ID: r.ID, Author: r.User.Login, Body: r.Body, CreatedAt: ts, Kind: CommentReview, State: state})
		}
	} else if rStatus != http.StatusForbidden && rStatus != http.StatusNotFound {
		return nil, checkAPIStatus(KindGitea, op+" reviews", rStatus, rRaw, p.token)
	}
	return out, nil
}

// MergePullRequest implements ForgeProvider: POST
// /api/v1/repos/<o>/<r>/pulls/<n>/merge with {"Do": method,
// "delete_branch_after_merge": bool} — pkg/scms's merge action, generalized.
func (p *giteaProvider) MergePullRequest(ctx context.Context, repo RepoRef, number int, opts MergeOptions) error {
	if number <= 0 {
		return fmt.Errorf("gitea merge #%d: invalid pull request number", number)
	}
	method := strings.ToLower(strings.TrimSpace(opts.Method))
	switch method {
	case "", "merge", "squash", "rebase":
	default:
		return fmt.Errorf("gitea merge #%d %s: invalid merge method %q", number, repo.CanonicalURL(), opts.Method)
	}
	if method == "" {
		method = "merge"
	}
	op := fmt.Sprintf("gitea merge #%d %s", number, repo.CanonicalURL())
	payload := map[string]any{
		"Do":                        method,
		"delete_branch_after_merge": opts.DeleteBranch,
	}
	if opts.CommitTitle != "" {
		payload["merge_title_field"] = opts.CommitTitle
	}
	rbase, berr := p.repoBase(repo)
	if berr != nil {
		return fmt.Errorf("%s: %w", op, berr)
	}
	status, raw, err := p.do(ctx, KindGitea, apiCall{
		method: http.MethodPost,
		url:    rbase + fmt.Sprintf("/pulls/%d/merge", number),
		body:   payload,
	})
	if err != nil {
		return err
	}
	if err := checkAPIStatus(KindGitea, op, status, raw, p.token); err != nil {
		return err
	}
	return nil
}
