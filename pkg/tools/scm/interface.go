// Package scm defines the provider-agnostic interface for source-control
// operations. Implementations exist for Gitea and GitHub; others can be added
// without touching callers that depend on this package.
package scm

import "context"

// Repo is a repository as returned by the provider's list/repo endpoint.
type Repo struct {
	Owner string `json:"owner"`
	Name  string `json:"name"`
	Full  string `json:"full_name"` // "owner/name", used for display and clone URLs
	URL   string `json:"url"`
}

// PR is a pull request as returned by or submitted to the provider.
type PR struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	Head   string `json:"head"` // "owner:branch"
	Base   string `json:"base"` // "owner:branch"
	URL    string `json:"url"`
	State  string `json:"state"` // "open" | "closed"
}

// CreatePRInput carries the fields needed to create a new pull request.
type CreatePRInput struct {
	Title string
	Body  string
	Head  string // "owner:branch"
	Base  string // "owner:branch"
}

// Review carries the verdict and comment a reviewer submits on a PR.
type Review struct {
	Body  string
	State string // "APPROVED" | "REQUEST_CHANGES"
}

// SCM is the interface that every provider implementation must satisfy.
type SCM interface {
	// Repo listing
	ListRepos(ctx context.Context, token string) ([]Repo, error)

	// PR lifecycle
	CreatePR(ctx context.Context, token string, in CreatePRInput) (*PR, error)
	ListPRs(ctx context.Context, token, owner, name string, state string) ([]PR, error)
	GetPR(ctx context.Context, token, owner, name string, number int) (*PR, error)
	MergePR(ctx context.Context, token, owner, name string, number int) error

	// Review
	CreateReview(ctx context.Context, token, owner, name string, number int, review Review) error

	// Git remote helpers
	// CloneURL builds the HTTPS URL for cloning a repo: {baseURL}/{owner}/{name}.git
	CloneURL(owner, name string) string

	// RemoteName returns the conventional remote name (always "origin").
	RemoteName() string
}
