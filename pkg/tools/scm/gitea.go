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

// Gitea implements SCM for a Gitea instance.
type Gitea struct {
	BaseURL string
	Client  *http.Client
}

// NewGitea returns an SCM backed by the given Gitea instance.
func NewGitea(baseURL string) *Gitea {
	return &Gitea{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Client:  &http.Client{Timeout: 30 * time.Second},
	}
}

func (g *Gitea) apiRequest(ctx context.Context, method, path string, body interface{}, token string) ([]byte, int, error) {
	var reqBody io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		reqBody = bytes.NewReader(data)
	}

	endpoint := g.BaseURL + "/api/v1" + path
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reqBody)
	if err != nil {
		return nil, 0, err
	}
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
func (g *Gitea) ListRepos(ctx context.Context, token string) ([]Repo, error) {
	resp, status, err := g.apiRequest(ctx, http.MethodGet, "/user/repos?limit=100", nil, token)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", status, string(resp))
	}
	var repos []Repo
	if err := json.Unmarshal(resp, &repos); err != nil {
		// Gitea may return fields in a different shape; try map-based parse.
		var raw []map[string]interface{}
		if err2 := json.Unmarshal(resp, &raw); err2 == nil {
			for _, m := range raw {
				owner, _ := m["owner"].(map[string]interface{})
				ownerName, _ := owner["login"].(string)
				repos = append(repos, Repo{
					Owner: ownerName,
					Name:  stringVal(m, "name"),
					Full:  stringVal(m, "full_name"),
					URL:   stringVal(m, "html_url"),
				})
			}
		}
	}
	return repos, nil
}

// CreatePR creates a new pull request.
func (g *Gitea) CreatePR(ctx context.Context, token string, in CreatePRInput) (*PR, error) {
	payload := map[string]interface{}{
		"title": in.Title,
		"body":  in.Body,
		"head":  in.Head,
		"base":  in.Base,
	}
	// Extract owner/repo from head (format "owner:branch")
	headParts := strings.SplitN(in.Head, ":", 2)
	owner := ""
	if len(headParts) >= 2 {
		owner = headParts[0]
	}
	resp, status, err := g.apiRequest(ctx, http.MethodPost, "/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(strings.Split(in.Base, ":")[0])+"/pulls", payload, token)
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
func (g *Gitea) ListPRs(ctx context.Context, token, owner, name string, state string) ([]PR, error) {
	q := url.Values{}
	if state != "" {
		q.Set("state", state)
	}
	resp, status, err := g.apiRequest(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/pulls?%s", url.PathEscape(owner), url.PathEscape(name), q.Encode()), nil, token)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", status, string(resp))
	}
	var prs []PR
	if err := json.Unmarshal(resp, &prs); err != nil {
		// Parse from raw maps for compatibility.
		var raw []map[string]interface{}
		if err2 := json.Unmarshal(resp, &raw); err2 == nil {
			for _, m := range raw {
				prs = append(prs, PR{
					Number: int(floatVal(m, "number")),
					Title:  stringVal(m, "title"),
					Body:   stringVal(m, "body"),
					Head:   fmt.Sprintf("%s:%s", stringVal(m, "head_owner"), stringVal(m, "head_ref")),
					Base:   fmt.Sprintf("%s:%s", stringVal(m, "base_owner"), stringVal(m, "base_ref")),
					URL:    stringVal(m, "html_url"),
					State:  stringVal(m, "state"),
				})
			}
		}
	}
	return prs, nil
}

// GetPR fetches a single pull request.
func (g *Gitea) GetPR(ctx context.Context, token, owner, name string, number int) (*PR, error) {
	resp, status, err := g.apiRequest(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/pulls/%d", url.PathEscape(owner), url.PathEscape(name), number), nil, token)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", status, string(resp))
	}
	var pr PR
	if err := json.Unmarshal(resp, &pr); err != nil {
		// Parse from raw map.
		var m map[string]interface{}
		if err2 := json.Unmarshal(resp, &m); err2 == nil {
			pr = PR{
				Number: int(floatVal(m, "number")),
				Title:  stringVal(m, "title"),
				Body:   stringVal(m, "body"),
				Head:   fmt.Sprintf("%s:%s", stringVal(m, "head_owner"), stringVal(m, "head_ref")),
				Base:   fmt.Sprintf("%s:%s", stringVal(m, "base_owner"), stringVal(m, "base_ref")),
				URL:    stringVal(m, "html_url"),
				State:  stringVal(m, "state"),
			}
		}
	}
	return &pr, nil
}

// MergePR merges a pull request.
func (g *Gitea) MergePR(ctx context.Context, token, owner, name string, number int) error {
	payload := map[string]interface{}{"merge_method": "merge"}
	resp, status, err := g.apiRequest(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/pulls/%d/merge", url.PathEscape(owner), url.PathEscape(name), number), payload, token)
	if err != nil {
		return err
	}
	if status >= 400 {
		return fmt.Errorf("HTTP %d: %s", status, string(resp))
	}
	return nil
}

// CreateReview submits a review on a pull request.
func (g *Gitea) CreateReview(ctx context.Context, token, owner, name string, number int, review Review) error {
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
func (g *Gitea) CloneURL(owner, name string) string {
	return g.BaseURL + "/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + ".git"
}

// RemoteName returns the conventional remote name.
func (g *Gitea) RemoteName() string { return "origin" }

// --- helpers ---

func stringVal(m map[string]interface{}, key string) string {
	v, _ := m[key].(string)
	return v
}

func floatVal(m map[string]interface{}, key string) float64 {
	v, _ := m[key].(float64)
	return v
}
