package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	scmspkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/scms"
)

// Task 6.4 — the Gitea token keychain (the 5.4 "until 6"). The credential
// half of 5.4's condition: the forge token gets a proper boundary — the OS
// keychain (service hirdforge-workbench, account = the canonical forge
// host), never SQLite, never logged, unavailable-refuses-loudly. The tier
// half (scm_write held-vs-denied) is Task 6.5's ruling.

// giteaTokenFor is the per-host keychain lookup the Forge consults when no
// env token is set: ("", nil) = no stored credential (public clone, as
// before); an error = the credential store faulted (loud — never a silent
// public probe of a private repo).
func (s *Server) giteaTokenFor(host string) (string, error) {
	v, err := s.keychain.Get(host)
	if err == nil {
		return v, nil
	}
	if errors.Is(err, errKeychainNotFound) {
		return "", nil
	}
	return "", fmt.Errorf("gitea credential store unavailable for %s: %v", host, err)
}

// rememberGiteaToken is the explicit operator action that stores a forge
// token: the spec is <host>=<token>; the host is canonicalized (lowercased,
// port flattened — the same form the clone-time lookup uses, via
// scms.CanonicalHost). The token is printed nowhere.
func rememberGiteaToken(kc keychain, spec string) (account string, err error) {
	host, tok, ok := strings.Cut(spec, "=")
	if !ok || host == "" || tok == "" {
		return "", fmt.Errorf("remember-gitea-token takes <host>=<token>")
	}
	canon, err := scmspkg.CanonicalHost(host)
	if err != nil {
		return "", err
	}
	if err := kc.Set(canon, tok); err != nil {
		return "", fmt.Errorf("remembering the gitea token for %s: the OS keychain is unavailable (%v)", canon, err)
	}
	return canon, nil
}

// operatorMergeAccount is the namespaced keychain account prefix for the
// operator's personal merge tokens ("opmerge/<canonical-host>"). The account
// is deliberately distinct from the per-host token account so the agent-side
// lookups (giteaTokenFor, forgeStoredHostToken, gitPushEnv/gitFetchEnv, PR
// polling, MCP tools) can never reach it: they only ever read the bare host
// account or the git credential store.
const operatorMergeAccountPrefix = "opmerge/"

// operatorMergeAccountFor builds the keychain account name for the host's
// operator merge token.
func operatorMergeAccountFor(canonHost string) string {
	return operatorMergeAccountPrefix + canonHost
}

// operatorMergeTokenFor is the UI-only lookup: the operator's personal
// merge/review token for canonHost, or "" when none is stored. It exists for
// the human PR action path (actOnThreadPullRequest) and NOTHING else — never
// giteaTokenFor, gitPushEnv, gitFetchEnv, forgeStoredHostToken, PR polling,
// or any MCP/agent tool (the agent bot token must stay unable to merge).
// ("", nil) = no operator token; an error = the credential store faulted.
func (s *Server) operatorMergeTokenFor(canonHost string) (string, error) {
	if s == nil || s.keychain == nil || canonHost == "" {
		return "", nil
	}
	v, err := s.keychain.Get(operatorMergeAccountFor(canonHost))
	if err == nil {
		return v, nil
	}
	if errors.Is(err, errKeychainNotFound) {
		return "", nil
	}
	return "", fmt.Errorf("operator merge credential store unavailable for %s: %v", canonHost, err)
}

// gitStoredToken is the forge credential `git credential fill` already has
// for this canonical host. It is what a push as the operator would use
// when no env token and no keychain token are set. The secret is the
// return value only: a failed fill returns ("", nil) and its output is
// discarded, because that output can be the secret itself.
func gitStoredToken(account string) (string, error) {
	host, port := splitCanonicalHost(account)
	if host == "" {
		return "", nil
	}
	var in strings.Builder
	fmt.Fprintf(&in, "protocol=https\nhost=%s\n", host)
	if port != "" {
		fmt.Fprintf(&in, "port=%s\n", port)
	}
	in.WriteString("\n")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "credential", "fill")
	cmd.Stdin = strings.NewReader(in.String())
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		return "", nil
	}
	var secret string
	for _, line := range strings.Split(string(out), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok && k == "password" {
			secret = v
		}
	}
	return secret, nil
}

// splitCanonicalHost undoes CanonicalHost's port flattening (host_port)
// so git credential fill can be asked for the real host. A trailing
// _<digits> is a port; anything else is part of the host.
func splitCanonicalHost(account string) (host, port string) {
	account = strings.TrimSpace(account)
	i := strings.LastIndex(account, "_")
	if i <= 0 {
		return account, ""
	}
	maybe := account[i+1:]
	if _, err := strconv.Atoi(maybe); err != nil {
		return account, ""
	}
	return account[:i], maybe
}
