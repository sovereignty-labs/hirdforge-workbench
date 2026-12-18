package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strings"

	scmspkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/scms"
)

// listableKeychain is an optional keychain capability (implemented by
// sealedFileKeychain) that returns stored account names — never secret values —
// so the Settings → Forge Credentials UI can list configured forge hosts.
type listableKeychain interface {
	List() ([]string, error)
}

type forgeCredentialHost struct {
	Host             string   `json:"host"`
	DisplayHost      string   `json:"display_host"`
	Stored           bool     `json:"stored"`
	Source           string   `json:"source"`
	Projects         []string `json:"projects"`
	HasOperatorToken bool     `json:"has_operator_token"`
}

type forgeCredentialsStatus struct {
	Backend           string                `json:"backend"`
	Available         bool                  `json:"available"`
	UnavailableReason string                `json:"unavailable_reason,omitempty"`
	EnvTokenSet       bool                  `json:"env_token_set"`
	Hosts             []forgeCredentialHost `json:"hosts"`
}

func displayForgeHost(canonHost string) string {
	host, port := splitCanonicalHost(canonHost)
	if port != "" {
		return host + ":" + port
	}
	return host
}

// normalizeForgeHost accepts a bare host ("forge.example.org",
// "git.example.com:8443") or an HTTPS repo URL
// ("https://forge.example.org/kit/hirdforge.git") and returns the canonical
// keychain account key used by scms.Gitea.
func normalizeForgeHost(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("host is required")
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil || u.Host == "" {
			return "", errors.New("host URL is invalid")
		}
		s = u.Host
	} else if idx := strings.IndexByte(s, '/'); idx >= 0 {
		s = s[:idx]
	}
	if strings.ContainsAny(s, " \t\r\n@") {
		return "", errors.New("host contains invalid characters")
	}
	return scmspkg.CanonicalHost(s)
}

func (s *Server) forgeKeychainStatus() (backend string, available bool, reason string) {
	if s.keychain == nil {
		return "none", false, "credential store unavailable: configure " + envKeyringKey
	}
	switch s.keychain.(type) {
	case *sealedFileKeychain:
		backend = "sealed"
	case osKeychain:
		backend = "os"
	default:
		backend = "custom"
	}
	_, err := s.keychain.Get("__workbench_probe__")
	if err == nil || errors.Is(err, errKeychainNotFound) {
		return backend, true, ""
	}
	return backend, false, "credential store unavailable (" + err.Error() + "): configure " + envKeyringKey
}

func (s *Server) isInternalKeychainAccount(acct string, endpointRefs map[string]bool) bool {
	if acct == "" || acct == bearerAccount(s.cfg.DataDir) || endpointRefs[acct] {
		return true
	}
	if strings.HasPrefix(acct, schedKeychainPrefix) ||
		strings.HasPrefix(acct, secretKeychainPrefix) ||
		strings.HasPrefix(acct, operatorMergeAccountPrefix) ||
		strings.HasPrefix(acct, "__") {
		return true
	}
	if strings.ContainsAny(acct, "/:@ \t\r\n") {
		return true
	}
	canon, err := scmspkg.CanonicalHost(acct)
	return err != nil || canon != acct
}

func (s *Server) projectForgeHosts(ctx context.Context) map[string][]string {
	byHost := map[string]map[string]struct{}{}
	for _, p := range s.store.ListProjects() {
		if p.ArchivedAt != nil {
			continue
		}
		rawURL := ""
		if p.RepoURL != nil && strings.TrimSpace(*p.RepoURL) != "" {
			rawURL = strings.TrimSpace(*p.RepoURL)
		} else if p.IsGitRepo && p.Path != "" {
			if out, err := runGitOutput(ctx, p.Path, "config", "--get", "remote.origin.url"); err == nil {
				rawURL = strings.TrimSpace(out)
			}
		}
		if rawURL == "" {
			continue
		}
		u, err := url.Parse(rawURL)
		if err != nil {
			continue
		}
		u.User = nil
		canon, err := scmspkg.CanonicalizeRepoURL(u.String())
		if err != nil || canon.Host == "" {
			continue
		}
		label := filepath.Base(strings.TrimRight(p.Path, "/"))
		if label == "" || label == "." || label == "/" {
			label = p.ID
		}
		if byHost[canon.Host] == nil {
			byHost[canon.Host] = map[string]struct{}{}
		}
		byHost[canon.Host][label] = struct{}{}
	}
	out := make(map[string][]string, len(byHost))
	for h, set := range byHost {
		names := make([]string, 0, len(set))
		for n := range set {
			names = append(names, n)
		}
		sort.Strings(names)
		out[h] = names
	}
	return out
}

func (s *Server) handleListForgeCredentials(w http.ResponseWriter, r *http.Request) {
	backend, available, reason := s.forgeKeychainStatus()
	projHosts := s.projectForgeHosts(r.Context())

	hostSet := map[string]struct{}{}
	for h := range projHosts {
		hostSet[h] = struct{}{}
	}

	if available {
		if lk, ok := s.keychain.(listableKeychain); ok {
			endpointRefs := map[string]bool{}
			for _, ep := range s.store.ListEndpoints() {
				if ep.AuthRef != "" && ep.AuthRef != endpointNone {
					endpointRefs[ep.AuthRef] = true
				}
			}
			if accts, err := lk.List(); err == nil {
				for _, acct := range accts {
					if !s.isInternalKeychainAccount(acct, endpointRefs) {
						hostSet[acct] = struct{}{}
					}
				}
			}
		}
	}

	sortedHosts := make([]string, 0, len(hostSet))
	for h := range hostSet {
		sortedHosts = append(sortedHosts, h)
	}
	sort.Strings(sortedHosts)

	envSet := s.cfg.GiteaToken != ""
	hosts := make([]forgeCredentialHost, 0, len(sortedHosts))
	for _, h := range sortedHosts {
		stored := false
		if available && s.keychain != nil {
			if tok, err := s.keychain.Get(h); err == nil && tok != "" {
				stored = true
			}
		}
		source := "none"
		switch {
		case envSet && (s.cfg.GiteaHost == "" || s.cfg.GiteaHost == h):
			source = "env"
		case stored:
			source = "keychain"
		default:
			if tok, err := gitStoredToken(h); err == nil && tok != "" {
				source = "git"
			}
		}
		projects := projHosts[h]
		if projects == nil {
			projects = []string{}
		}
		opTok, _ := s.operatorMergeTokenFor(h)
		hosts = append(hosts, forgeCredentialHost{
			Host:             h,
			DisplayHost:      displayForgeHost(h),
			Stored:           stored,
			Source:           source,
			Projects:         projects,
			HasOperatorToken: opTok != "",
		})
	}

	writeJSON(w, http.StatusOK, forgeCredentialsStatus{
		Backend:           backend,
		Available:         available,
		UnavailableReason: reason,
		EnvTokenSet:       envSet,
		Hosts:             hosts,
	})
}

// operatorTokenScope reports whether the credentials request body targets the
// operator-scoped namespace (opmerge/<host>). An empty scope or "default" is
// the main forge token; "operator" selects the operator merge token.
func operatorTokenScope(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "default":
		return "default", nil
	case "operator":
		return "operator", nil
	default:
		return "", errInvalid("scope must be \"default\" or \"operator\"")
	}
}

// operatorTokenHint is the actionable message when the forge refuses a
// merge/review as the agent bot account (Gitea answers 405 "User not allowed
// to merge PR"): the human operator's personal token is what's missing.
const operatorTokenHint = "User not allowed to merge PR — store a personal Operator Merge Token for this host in Settings → Forge Credentials."

func (s *Server) handleSaveForgeCredential(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Host  string `json:"host"`
		Token string `json:"token"`
		Scope string `json:"scope,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		mapAPIError(w, errInvalid("invalid JSON body"))
		return
	}
	canonHost, err := normalizeForgeHost(body.Host)
	if err != nil {
		mapAPIError(w, errInvalid(err.Error()))
		return
	}
	scope, err := operatorTokenScope(body.Scope)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	tok := strings.TrimSpace(body.Token)
	if tok == "" {
		mapAPIError(w, errInvalid("token is required"))
		return
	}
	if strings.ContainsAny(tok, "\r\n") {
		mapAPIError(w, errInvalid("token must not contain newlines"))
		return
	}
	if s.keychain == nil {
		mapAPIError(w, errUnavailable("credential store unavailable: configure "+envKeyringKey))
		return
	}
	account := canonHost
	if scope == "operator" {
		account = operatorMergeAccountFor(canonHost)
	}
	if err := s.keychain.Set(account, tok); err != nil {
		safe := scrubSecret(err.Error(), tok)
		mapAPIError(w, errUnavailable("failed to store forge credential ("+safe+"): configure "+envKeyringKey))
		return
	}
	s.event("forge.credential.saved", eventRefs{}, map[string]any{"host": canonHost, "scope": scope})
	writeJSON(w, http.StatusOK, map[string]any{
		"host":               canonHost,
		"display_host":       displayForgeHost(canonHost),
		"scope":              scope,
		"stored":             true,
		"has_operator_token": scope == "operator",
	})
}

func (s *Server) handleDeleteForgeCredential(w http.ResponseWriter, r *http.Request) {
	canonHost, err := normalizeForgeHost(r.PathValue("host"))
	if err != nil {
		mapAPIError(w, errInvalid(err.Error()))
		return
	}
	scope, err := operatorTokenScope(r.URL.Query().Get("scope"))
	if err != nil {
		mapAPIError(w, err)
		return
	}
	if s.keychain == nil {
		mapAPIError(w, errUnavailable("credential store unavailable: configure "+envKeyringKey))
		return
	}
	account := canonHost
	if scope == "operator" {
		account = operatorMergeAccountFor(canonHost)
	}
	if err := s.keychain.Delete(account); err != nil {
		mapAPIError(w, errUnavailable("failed to delete forge credential ("+err.Error()+"): configure "+envKeyringKey))
		return
	}
	s.event("forge.credential.deleted", eventRefs{}, map[string]any{"host": canonHost, "scope": scope})
	writeJSON(w, http.StatusOK, map[string]any{
		"host":   canonHost,
		"scope":  scope,
		"stored": false,
	})
}
