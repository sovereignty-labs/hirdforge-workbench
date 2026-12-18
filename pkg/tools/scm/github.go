package scm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// GitHub implements SCM for GitHub (public or Enterprise).
type GitHub struct {
	BaseURL string // "https://github.com" or enterprise URL
	Client  *http.Client
}

// NewGitHub returns an SCM backed by GitHub.
func NewGitHub(baseURL string) *GitHub {
	return &GitHub{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Client:  &http.Client{Timeout: 30 * time.Second},
	}
}

func (g *GitHub) apiRequest(ctx context.Context, method, path string, body interface{}, token string) ([]byte, int, error) {
	var reqBody interface{}
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		reqBody = data
	}

	endpoint := g.BaseURL + "/api/v3" + path
	var req *http.Request
	var err error
	if reqBody != nil {
		req, err = http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(reqBody.([]byte)))
	} else {
		req, err = http.NewRequestWithContext(ctx, method, endpoint, nil)
	}
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/vnd.github.v3+json")
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "token "+token)
	}

	resp, err := g.Client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return respBody, resp.StatusCode, nil
}

// ListRepos lists the authenticated user's repositories.
func (g *GitHub) ListRepos(ctx context.Context, token string) ([]Repo, error) {
	resp, status, err := g.apiRequest(ctx, http.MethodGet, "/user/repos?per_page=100&type=all", nil, token)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", status, string(resp))
	}
	var repos []Repo
	if err := json.Unmarshal(resp, &repos); err != nil {
		return nil, err
	}
	return repos, nil
}

// CreatePR creates a new pull request.
func (g *GitHub) CreatePR(ctx context.Context, token string, in CreatePRInput) (*PR, error) {
	payload := map[string]interface{}{
		"title": in.Title,
		"body":  in.Body,
		"head":  in.Head,
		"base":  in.Base,
	}
	// Extract owner/repo from head (format "owner:branch")
	headParts := strings.SplitN(in.Head, ":", 2)
	owner := ""
	repo := ""
	if len(headParts) >= 2 {
		owner = headParts[0]
		repo = strings.Split(in.Base, ":")[0]
	}
	resp, status, err := g.apiRequest(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/pulls", url.PathEscape(owner), url.PathEscape(repo)), payload, token)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", status, string(resp))
	}
	var pr PR
	if err := json.Unmarshal(resp, &pr); err != nil {
		return nil, err
	}
	return &pr, nil
}

// ListPRs lists pull requests in a repo.
func (g *GitHub) ListPRs(ctx context.Context, token, owner, name string, state string) ([]PR, error) {
	resp, status, err := g.apiRequest(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/pulls?state=%s", url.PathEscape(owner), url.PathEscape(name), url.QueryEscape(state)), nil, token)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", status, string(resp))
	}
	var prs []PR
	if err := json.Unmarshal(resp, &prs); err != nil {
		return nil, err
	}
	return prs, nil
}

// GetPR fetches a single pull request.
func (g *GitHub) GetPR(ctx context.Context, token, owner, name string, number int) (*PR, error) {
	resp, status, err := g.apiRequest(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/pulls/%d", url.PathEscape(owner), url.PathEscape(name), number), nil, token)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", status, string(resp))
	}
	var pr PR
	if err := json.Unmarshal(resp, &pr); err != nil {
		return nil, err
	}
	return &pr, nil
}

// MergePR merges a pull request.
func (g *GitHub) MergePR(ctx context.Context, token, owner, name string, number int) error {
	resp, status, err := g.apiRequest(ctx, "MERGE", fmt.Sprintf("/repos/%s/%s/pulls/%d/merge", url.PathEscape(owner), url.PathEscape(name), number), map[string]interface{}{"merge_method": "merge"}, token)
	if err != nil {
		return err
	}
	if status >= 400 {
		return fmt.Errorf("HTTP %d: %s", status, string(resp))
	}
	return nil
}

// CreateReview submits a review on a pull request.
func (g *GitHub) CreateReview(ctx context.Context, token, owner, name string, number int, review Review) error {
	payload := map[string]interface{}{
		"body":  review.Body,
		"event": review.State,
	}
	resp, status, err := g.apiRequest(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", url.PathEscape(owner), url.PathEscape(name), number), payload, token)
	if err != nil {
		return err
	}
	if status >= 400 {
		return fmt.Errorf("HTTP %d: %s", status, string(resp))
	}
	return nil
}

// CloneURL returns the HTTPS clone URL for a repo.
func (g *GitHub) CloneURL(owner, name string) string {
	return g.BaseURL + "/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + ".git"
}

// RemoteName returns the conventional remote name.
func (g *GitHub) RemoteName() string { return "origin" }
