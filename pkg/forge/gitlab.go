package forge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// gitlabProvider implements ForgeProvider against GitLab REST v4 (gitlab.com
// or a self-hosted instance). Merge requests are GitLab's pull requests; the
// review ref is refs/merge-requests/<N>/head.
type gitlabProvider struct{ baseProvider }

func (p *gitlabProvider) Kind() Kind { return KindGitLab }

// ReviewRef implements ForgeProvider: refs/merge-requests/<N>/head.
func (p *gitlabProvider) ReviewRef(number int) string {
	ref, _ := ReviewRef(KindGitLab, number)
	return ref
}

// gitlabDo wraps p.do with GitLab's PRIVATE-TOKEN auth header (GitLab
// accepts it either as Authorization: PRIVATE-TOKEN <tok> — which do() sets
// — or the dedicated header; some proxies only honor the dedicated one, so
// it is set explicitly here as well).
func (p *gitlabProvider) gitlabDo(ctx context.Context, call apiCall) (int, []byte, error) {
	if p.token != "" {
		if call.headers == nil {
			call.headers = map[string]string{}
		}
		call.headers["PRIVATE-TOKEN"] = p.token
	}
	return p.do(ctx, KindGitLab, call)
}

// projectPath is the URL-encoded "group/subgroup/repo" identifier GitLab
// requires for nested groups.
func gitlabProjectPath(repo RepoRef) string {
	full := repo.Owner + "/" + repo.Repo
	return url.PathEscape(full)
}

// repoBase renders the project API root: <apiRoot>/api/v4/projects/<enc path>.
func (p *gitlabProvider) repoBase(repo RepoRef) string {
	return p.apiRoot(repo) + "/api/v4/projects/" + gitlabProjectPath(repo)
}

// gitlabMR is the wire shape of a GitLab merge request.
type gitlabMR struct {
	ID             int    `json:"id"`
	IID            int    `json:"iid"`
	WebURL         string `json:"web_url"`
	Title          string `json:"title"`
	State          string `json:"state"`
	Draft          bool   `json:"draft"`
	WorkInProgress bool   `json:"work_in_progress"`
	MergeStatus    string `json:"merge_status"`
	HasConflicts   bool   `json:"has_conflicts"`
	SourceBranch   string `json:"source_branch"`
	TargetBranch   string `json:"target_branch"`
	SHA            string `json:"sha"`
	CreatedAt      string `json:"created_at"`
	Author         struct {
		Username string `json:"username"`
	} `json:"author"`
}

func (w gitlabMR) pullRequest() PullRequest {
	state := strings.ToLower(strings.TrimSpace(w.State))
	// GitLab says "opened"; the workbench vocabulary is open/closed/merged.
	switch state {
	case "opened":
		state = "open"
	case "closed", "locked":
		state = "closed"
	case "merged":
		state = "merged"
	}
	draft := w.Draft || w.WorkInProgress
	mergeable := false
	switch strings.ToLower(w.MergeStatus) {
	case "can_be_merged":
		mergeable = true
	case "cannot_be_merged":
		mergeable = false
	default:
		// "unchecked" / "checking" / "": GitLab has not computed it yet.
		mergeable = false
		if strings.ToLower(w.MergeStatus) == "" {
			return w.basePull(draft, state, nil)
		}
	}
	return w.basePull(draft, state, &mergeable)
}

func (w gitlabMR) basePull(draft bool, state string, mergeable *bool) PullRequest {
	return PullRequest{
		Number: w.IID, WebURL: w.WebURL, Title: w.Title, State: state,
		Author: w.Author.Username, Draft: draft, Merged: state == "merged", Mergeable: mergeable,
		HeadRef: w.SourceBranch, HeadSHA: w.SHA, BaseRef: w.TargetBranch, CreatedAt: w.CreatedAt,
	}
}

func decodeGitlabMR(raw []byte) (PullRequest, error) {
	var w gitlabMR
	if err := json.Unmarshal(raw, &w); err != nil {
		return PullRequest{}, err
	}
	if w.IID == 0 {
		return PullRequest{}, fmt.Errorf("response carries no merge request IID")
	}
	return w.pullRequest(), nil
}

// CreatePullRequest implements ForgeProvider. POST
// /api/v4/projects/<enc>/merge_requests. GitLab answers 409 when an open MR
// exists for the same source and target branch, which becomes
// *PullExistsError.
func (p *gitlabProvider) CreatePullRequest(ctx context.Context, repo RepoRef, req CreatePRRequest) (*PullRequest, error) {
	req.Title = strings.TrimSpace(req.Title)
	req.Head = strings.TrimSpace(req.Head)
	req.Base = strings.TrimSpace(req.Base)
	if req.Title == "" || req.Head == "" || req.Base == "" {
		return nil, fmt.Errorf("gitlab create merge request: title, source, and target branches are required")
	}
	op := "gitlab create merge request " + repo.CanonicalURL()
	payload := map[string]any{
		"title": req.Title, "description": req.Body,
		"source_branch": req.Head, "target_branch": req.Base,
	}
	if req.Draft {
		payload["draft"] = true
	}
	status, raw, err := p.gitlabDo(ctx, apiCall{
		method: http.MethodPost, url: p.repoBase(repo) + "/merge_requests", body: payload,
	})
	if err != nil {
		return nil, err
	}
	switch status {
	case http.StatusCreated, http.StatusOK:
		pr, derr := decodeGitlabMR(raw)
		if derr != nil {
			return nil, fmt.Errorf("%s: unparsable response: %s", op, clipBody(raw, p.token))
		}
		return &pr, nil
	case http.StatusConflict:
		if existing, ok, lerr := p.findOpenMR(ctx, repo, req.Head, req.Base); lerr == nil && ok {
			return &existing, &PullExistsError{Pull: existing}
		}
		return nil, &PullExistsError{Pull: PullRequest{State: "open", Title: req.Title}}
	default:
		return nil, checkAPIStatus(KindGitLab, op, status, raw, p.token)
	}
}

func (p *gitlabProvider) findOpenMR(ctx context.Context, repo RepoRef, head, base string) (PullRequest, bool, error) {
	q := url.Values{}
	q.Set("state", "opened")
	q.Set("source_branch", head)
	q.Set("target_branch", base)
	status, raw, err := p.gitlabDo(ctx, apiCall{
		method: http.MethodGet, url: p.repoBase(repo) + "/merge_requests?" + q.Encode(),
	})
	if err != nil {
		return PullRequest{}, false, err
	}
	if status != http.StatusOK {
		return PullRequest{}, false, checkAPIStatus(KindGitLab, "gitlab list merge requests "+repo.CanonicalURL(), status, raw, p.token)
	}
	var wire []gitlabMR
	if err := json.Unmarshal(raw, &wire); err != nil {
		return PullRequest{}, false, err
	}
	for _, w := range wire {
		if w.SourceBranch == head && w.TargetBranch == base {
			return w.pullRequest(), true, nil
		}
	}
	return PullRequest{}, false, nil
}

// GetPullRequest implements ForgeProvider: GET
// /api/v4/projects/<enc>/merge_requests/<iid>.
func (p *gitlabProvider) GetPullRequest(ctx context.Context, repo RepoRef, number int) (*PullRequest, error) {
	if number <= 0 {
		return nil, fmt.Errorf("gitlab merge request !%d: invalid number", number)
	}
	op := fmt.Sprintf("gitlab merge request !%d %s", number, repo.CanonicalURL())
	status, raw, err := p.gitlabDo(ctx, apiCall{
		method: http.MethodGet, url: p.repoBase(repo) + fmt.Sprintf("/merge_requests/%d", number),
	})
	if err != nil {
		return nil, err
	}
	if err := checkAPIStatus(KindGitLab, op, status, raw, p.token); err != nil {
		return nil, err
	}
	pr, derr := decodeGitlabMR(raw)
	if derr != nil {
		return nil, fmt.Errorf("%s: unparsable merge request: %s", op, clipBody(raw, p.token))
	}
	return &pr, nil
}

// ListPullRequestChecks implements ForgeProvider: the head pipeline's
// statuses plus each job's status (pipeline_status / job source), aggregated
// by combineCI.
func (p *gitlabProvider) ListPullRequestChecks(ctx context.Context, repo RepoRef, headSHA string) (*CIStatus, error) {
	if strings.TrimSpace(headSHA) == "" {
		return nil, fmt.Errorf("gitlab checks %s: head SHA is required", repo.CanonicalURL())
	}
	op := fmt.Sprintf("gitlab checks %s", repo.CanonicalURL())
	out := &CIStatus{}

	// 1. Pipelines for the head SHA — the newest one is the MR's head
	// pipeline (GitLab pins one pipeline per SHA).
	status, raw, err := p.gitlabDo(ctx, apiCall{
		method: http.MethodGet,
		url:    p.repoBase(repo) + "/pipelines?sha=" + url.QueryEscape(headSHA) + "&per_page=20",
	})
	if err != nil {
		return nil, err
	}
	if err := checkAPIStatus(KindGitLab, op, status, raw, p.token); err != nil {
		return nil, err
	}
	var pipelines []struct {
		ID     int    `json:"id"`
		Status string `json:"status"`
		Ref    string `json:"ref"`
	}
	if err := json.Unmarshal(raw, &pipelines); err != nil {
		return nil, fmt.Errorf("%s: unparsable pipelines: %s", op, clipBody(raw, p.token))
	}
	if len(pipelines) == 0 {
		out.State = CINone
		return out, nil
	}
	head := pipelines[0]
	out.Checks = append(out.Checks, Check{
		Context: "pipeline#" + itoa(head.ID), Status: mapGitlabPipelineStatus(head.Status),
		Description: "pipeline status for " + headSHA[:min(12, len(headSHA))], Source: SourceCommitStatus,
	})

	// 2. The head pipeline's jobs, as individual checks.
	jstatus, jraw, err := p.gitlabDo(ctx, apiCall{
		method: http.MethodGet,
		url:    fmt.Sprintf("%s/pipelines/%d/jobs", p.repoBase(repo), head.ID),
	})
	if err != nil {
		return nil, err
	}
	if jstatus == http.StatusOK {
		var jobs []struct {
			ID     int    `json:"id"`
			Name   string `json:"name"`
			Status string `json:"status"`
		}
		if err := json.Unmarshal(jraw, &jobs); err != nil {
			return nil, fmt.Errorf("%s: unparsable pipeline jobs: %s", op, clipBody(jraw, p.token))
		}
		for _, j := range jobs {
			out.Checks = append(out.Checks, Check{
				Context: j.Name, Status: mapGitlabJobStatus(j.Status), Source: SourceCheckRun,
			})
		}
	}

	out.State = combineCI(out.Checks)
	return out, nil
}

func mapGitlabPipelineStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "success", "passed":
		return "success"
	case "failed", "canceled":
		return "failure"
	case "running", "pending", "created", "waiting_for_resource", "preparing", "scheduled", "manual":
		return "pending"
	default:
		return CIUnknown
	}
}

func mapGitlabJobStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "success", "passed":
		return "success"
	case "failed", "canceled":
		return "failure"
	case "running", "pending", "created", "waiting_for_resource", "preparing", "scheduled", "manual", "skipped":
		if strings.ToLower(strings.TrimSpace(status)) == "skipped" {
			return "success"
		}
		return "pending"
	default:
		return CIUnknown
	}
}

// ListPullRequestComments implements ForgeProvider: MR notes (discussion
// notes are threaded comments; plain notes are the issue-comment analog).
func (p *gitlabProvider) ListPullRequestComments(ctx context.Context, repo RepoRef, number int) ([]Comment, error) {
	if number <= 0 {
		return nil, fmt.Errorf("gitlab comments !%d: invalid number", number)
	}
	op := fmt.Sprintf("gitlab comments !%d %s", number, repo.CanonicalURL())
	status, raw, err := p.gitlabDo(ctx, apiCall{
		method: http.MethodGet,
		url:    p.repoBase(repo) + fmt.Sprintf("/merge_requests/%d/notes?per_page=100", number),
	})
	if err != nil {
		return nil, err
	}
	if err := checkAPIStatus(KindGitLab, op, status, raw, p.token); err != nil {
		return nil, err
	}
	var wire []struct {
		ID        int64  `json:"id"`
		Body      string `json:"body"`
		CreatedAt string `json:"created_at"`
		System    bool   `json:"system"`
		Author    struct {
			Username string `json:"username"`
		} `json:"author"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, fmt.Errorf("%s: unparsable notes: %s", op, clipBody(raw, p.token))
	}
	out := make([]Comment, 0, len(wire))
	for _, n := range wire {
		if n.System {
			continue // system events are not human comments
		}
		out = append(out, Comment{ID: n.ID, Author: n.Author.Username, Body: n.Body, CreatedAt: n.CreatedAt, Kind: CommentIssue})
	}
	return out, nil
}

// MergePullRequest implements ForgeProvider: PUT
// /api/v4/projects/<enc>/merge_requests/<iid>/merge with squash /
// should_remove_source_branch. GitLab answers 405 when the MR is not
// mergeable and 406 when the sha does not match — both surface classified.
func (p *gitlabProvider) MergePullRequest(ctx context.Context, repo RepoRef, number int, opts MergeOptions) error {
	if number <= 0 {
		return fmt.Errorf("gitlab merge !%d: invalid number", number)
	}
	method := strings.ToLower(strings.TrimSpace(opts.Method))
	switch method {
	case "", "merge", "squash":
	default:
		if method == "rebase" {
			// GitLab has no rebase merge method on the accept endpoint
			// (rebase lives on PUT .../rebase); reject rather than silently
			// ignoring the caller's intent.
			return fmt.Errorf("gitlab merge !%d %s: rebase merge method is not supported on the GitLab merge endpoint", number, repo.CanonicalURL())
		}
		return fmt.Errorf("gitlab merge !%d %s: invalid merge method %q", number, repo.CanonicalURL(), opts.Method)
	}
	if method == "" {
		method = "merge"
	}
	op := fmt.Sprintf("gitlab merge !%d %s", number, repo.CanonicalURL())
	payload := map[string]any{}
	if method == "squash" {
		payload["squash"] = true
	}
	if opts.DeleteBranch {
		payload["should_remove_source_branch"] = true
	}
	status, raw, err := p.gitlabDo(ctx, apiCall{
		method: http.MethodPut,
		url:    p.repoBase(repo) + fmt.Sprintf("/merge_requests/%d/merge", number),
		body:   payload,
	})
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK, http.StatusCreated:
		return nil
	case http.StatusMethodNotAllowed, http.StatusNotAcceptable, http.StatusUnprocessableEntity, http.StatusConflict:
		return checkAPIStatus(KindGitLab, op, status, raw, p.token)
	default:
		return checkAPIStatus(KindGitLab, op, status, raw, p.token)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
