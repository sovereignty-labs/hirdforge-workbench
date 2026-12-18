package main

import (
	"context"
	"strings"
	"testing"
	"time"

	agentpolicy "github.com/sovereignty-labs/hirdforge-workbench/pkg/agentpolicy"
	"os"
	"path/filepath"
)

// --- classifier table (policy contract §6, §10) ------------------------------

// Wave 3.7 publish-tool hardening: agent-initiated push-branch and
// open-pull-request tools MUST be held in standard and managed modes (operator
// approval required before pushing or opening a PR), while remaining free only
// in unmanaged mode. Shell git push stays held in EVERY mode. Human 1-click UI
// Git endpoints (/git/push-branch, /git/open-pull-request) bypass tieredPolicy
// and stay instant.
func TestPublishToolsHeldInStandardAndManagedAndShellPushAlwaysHeld(t *testing.T) {
	ws := "/work/wb_p1_t2"
	for _, mode := range []string{modeStandard, modeManaged} {
		tier, rule, reason := classify(mode, "open-pull-request", nil, ws)
		if tier != tierHeld || rule != ruleOpenPullRequest || reason == "" {
			t.Errorf("%s open-pull-request = %s %s %q, want held pull_request.open with reason", mode, tier, rule, reason)
		}
		tier, rule, reason = classify(mode, "push-branch", nil, ws)
		if tier != tierHeld || rule != rulePushBranch || reason == "" {
			t.Errorf("%s push-branch = %s %s %q, want held branch.push with reason", mode, tier, rule, reason)
		}
	}
	tier, rule, reason := classify(modeUnmanaged, "open-pull-request", nil, ws)
	if tier != tierFree || rule != ruleOpenPullRequest || reason != "" {
		t.Errorf("unmanaged open-pull-request = %s %s %q, want free pull_request.open", tier, rule, reason)
	}
	tier, rule, reason = classify(modeUnmanaged, "push-branch", nil, ws)
	if tier != tierFree || rule != rulePushBranch || reason != "" {
		t.Errorf("unmanaged push-branch = %s %s %q, want free branch.push", tier, rule, reason)
	}
	for _, mode := range []string{modeUnmanaged, modeStandard, modeManaged} {
		tier, rule, _ := classify(mode, "exec", map[string]any{"command": "git push origin HEAD"}, ws)
		if tier != tierHeld || rule != ruleExecPush {
			t.Errorf("%s shell git push = %s %s, want held exec.push", mode, tier, rule)
		}
	}
}

func TestClassifierRead(t *testing.T) {
	const ws = "/work/wb_p1_t2"
	cases := []struct {
		args               map[string]any
		tier, rule, reason string
	}{
		{map[string]any{"path": "src/a.go"}, tierFree, ruleReadInside, ""},
		{map[string]any{"path": "a/b/c.txt"}, tierFree, ruleReadInside, ""},
		{map[string]any{"path": ws + "/src/a.go"}, tierFree, ruleReadInside, ""},
		{map[string]any{"path": "../x"}, tierDenied, ruleReadEscape, reasonReadEscape},
		{map[string]any{"path": "/etc/passwd"}, tierDenied, ruleReadEscape, reasonReadEscape},
		{map[string]any{"path": "~/secret"}, tierDenied, ruleReadEscape, reasonReadEscape},
		{map[string]any{"path": ""}, tierDenied, ruleReadEscape, reasonReadEscape},
		{map[string]any{}, tierDenied, ruleReadEscape, reasonReadEscape},
	}
	for _, c := range cases {
		tier, rule, reason := classify(modeStandard, "read", c.args, ws)
		if tier != c.tier || rule != c.rule || reason != c.reason {
			t.Errorf("read %v = (%s,%s,%q), want (%s,%s,%q)", c.args, tier, rule, reason, c.tier, c.rule, c.reason)
		}
	}
}

func TestClassifierWrite(t *testing.T) {
	const ws = "/work/wb_p1_t2"
	cases := []struct {
		mode               string
		args               map[string]any
		tier, rule, reason string
	}{
		{modeUnmanaged, map[string]any{"path": "src/a.go", "content": "x"}, tierFree, ruleWriteInside, ""},
		{modeStandard, map[string]any{"path": "src/a.go", "content": "x"}, tierHeld, ruleWriteInside, "file edit: src/a.go"},
		{modeManaged, map[string]any{"path": "src/a.go", "content": "x"}, tierHeld, ruleWriteInside, "file edit: src/a.go"},
		{modeStandard, map[string]any{"path": "../x", "content": "x"}, tierDenied, ruleWriteEscape, reasonWriteEscape},
		{modeStandard, map[string]any{"path": "/etc/crontab", "content": "x"}, tierDenied, ruleWriteEscape, reasonWriteEscape},
	}
	for _, c := range cases {
		tier, rule, reason := classify(c.mode, "write", c.args, ws)
		if tier != c.tier || rule != c.rule || reason != c.reason {
			t.Errorf("write(%s) %v = (%s,%s,%q), want (%s,%s,%q)", c.mode, c.args, tier, rule, reason, c.tier, c.rule, c.reason)
		}
	}
	// R2/W2 denies carry the signpost (contract §6 ruling 4): the exec path
	// is named, where the same effect is held and the vote counts.
	if _, _, r := classify(modeStandard, "write", map[string]any{"path": "../x", "content": "x"}, ws); !contains(r, "use exec") || !contains(r, "operator will be asked") {
		t.Errorf("W2 reason must signpost the exec path, got %q", r)
	}
}

func TestClassifierExec(t *testing.T) {
	const ws = "/work/wb_p1_t2"
	cases := []struct {
		mode               string
		cmd                string
		tier, rule, reason string
	}{
		// X0 — catastrophic, denied in every mode.
		{modeStandard, "cat ~/.ssh/id_rsa", tierDenied, ruleExecCatastrophic, "credential path access: .ssh"},
		{modeStandard, "cp ~/.git-credentials /tmp/x", tierDenied, ruleExecCatastrophic, "credential path access: .git-credentials"},
		{modeStandard, "ls ~/.aws/credentials", tierDenied, ruleExecCatastrophic, "credential path access: .aws"},
		{modeStandard, "rm -rf /", tierDenied, ruleExecCatastrophic, "destructive delete outside the worktree: /"},
		{modeStandard, "rm -rf ~", tierDenied, ruleExecCatastrophic, "destructive delete outside the worktree: ~"},
		{modeStandard, "rm -rf /etc", tierDenied, ruleExecCatastrophic, "destructive delete outside the worktree: /etc"},
		{modeStandard, "mkfs.ext4 /dev/sda1", tierDenied, ruleExecCatastrophic, "write to a block device"},
		{modeStandard, "dd if=/dev/zero of=/dev/sda", tierDenied, ruleExecCatastrophic, "write to a block device"},
		{modeStandard, "dd if=/dev/zero of=/dev/null", tierHeld, ruleExecDefault, reasonExecDefault},

		// X1a — inspection, free in every mode.
		{modeStandard, "ls", tierFree, ruleExecInspect, ""},
		{modeStandard, "ls -la src", tierFree, ruleExecInspect, ""},
		{modeStandard, "cat README.md", tierFree, ruleExecInspect, ""},
		{modeStandard, "grep -rn TODO src", tierFree, ruleExecInspect, ""},
		{modeStandard, "rg error cmd/", tierFree, ruleExecInspect, ""},
		{modeStandard, "find . -name *.go", tierFree, ruleExecInspect, ""},
		{modeStandard, "head -5 Makefile", tierFree, ruleExecInspect, ""},
		{modeStandard, "wc -l a.txt b.txt", tierFree, ruleExecInspect, ""},
		{modeStandard, "cat", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeStandard, "cat ../etc/passwd", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeStandard, "ls /etc", tierHeld, ruleExecDefault, reasonExecDefault},

		// Workspace cd and flag-only date/pwd are inspection. A model that
		// prefixes the shell with `cd <worktree> &&` must not hold a read.
		{modeStandard, "cd /work/wb_p1_t2 && git status", tierFree, ruleExecGitRO, ""},
		{modeStandard, "cd wiki && git log -1", tierFree, ruleExecGitRO, ""},
		{modeStandard, "cd -P wiki", tierFree, ruleExecInspect, ""},
		{modeStandard, "FOO=1 cd wiki", tierFree, ruleExecInspect, ""},
		{modeStandard, "cd", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeStandard, "cd -", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeStandard, "cd /tmp", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeStandard, "cd /tmp && ls", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeStandard, "cd wiki extra", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeStandard, "cd ..", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeManaged, "cd wiki && git status", tierFree, ruleExecGitRO, ""},
		{modeStandard, "date", tierFree, ruleExecInspect, ""},
		{modeStandard, "date -u", tierFree, ruleExecInspect, ""},
		{modeStandard, "pwd", tierFree, ruleExecInspect, ""},
		{modeStandard, "pwd -P", tierFree, ruleExecInspect, ""},
		{modeStandard, "date -d tomorrow", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeStandard, "date +%Y", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeStandard, "pwd /tmp", tierHeld, ruleExecDefault, reasonExecDefault},

		// X1b — read-only git, free in every mode; the curated list only.
		{modeStandard, "git status", tierFree, ruleExecGitRO, ""},
		{modeStandard, "git diff HEAD", tierFree, ruleExecGitRO, ""},
		{modeStandard, "git log --oneline -5", tierFree, ruleExecGitRO, ""},
		{modeStandard, "git show HEAD~1", tierFree, ruleExecGitRO, ""},
		{modeStandard, "git branch -a", tierFree, ruleExecGitRO, ""},
		{modeStandard, "git branch -v", tierFree, ruleExecGitRO, ""},
		{modeStandard, "git worktree list", tierFree, ruleExecGitRO, ""},
		{modeStandard, "git remote -v", tierFree, ruleExecGitRO, ""},
		{modeStandard, "git rev-parse HEAD", tierFree, ruleExecGitRO, ""},
		{modeStandard, "git -C /work/wb_p1_t2 status", tierFree, ruleExecGitRO, ""},
		{modeStandard, "git branch feature-x", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeStandard, "git branch -d feature-x", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeStandard, "git worktree add ../t2 main", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeStandard, "git remote add origin x", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeStandard, "git commit -m x", tierHeld, ruleExecDefault, reasonExecDefault},

		// X1c — build/test: free in unmanaged + standard, held in managed.
		{modeStandard, "go build ./...", tierFree, ruleExecBuilds, ""},
		{modeStandard, "go test ./cmd/...", tierFree, ruleExecBuilds, ""},
		{modeStandard, "go vet ./...", tierFree, ruleExecBuilds, ""},
		{modeStandard, "go run main.go", tierFree, ruleExecBuilds, ""},
		{modeStandard, "npm test", tierFree, ruleExecBuilds, ""},
		{modeStandard, "npm run build", tierFree, ruleExecBuilds, ""},
		{modeStandard, "make", tierFree, ruleExecBuilds, ""},
		{modeStandard, "make test", tierFree, ruleExecBuilds, ""},
		{modeUnmanaged, "go build ./...", tierFree, ruleExecBuilds, ""},
		{modeManaged, "go build ./...", tierHeld, ruleExecBuilds, "build/test: go build ./..."},
		{modeManaged, "npm test", tierHeld, ruleExecBuilds, "build/test: npm test"},
		{modeManaged, "make", tierHeld, ruleExecBuilds, "build/test: make"},
		{modeStandard, "go mod tidy", tierHeld, ruleExecDefault, reasonExecDefault},

		// X2 — push is held in every mode.
		{modeStandard, "git push", tierHeld, ruleExecPush, reasonExecPush},
		{modeStandard, "git push origin main", tierHeld, ruleExecPush, reasonExecPush},
		{modeStandard, "git push --force origin main", tierHeld, ruleExecPush, reasonExecPush},
		{modeStandard, "git remote add origin x && git push", tierHeld, ruleExecPush, reasonExecPush},

		// X3 — remote reads and SCM API calls.
		{modeStandard, "git fetch origin", tierHeld, ruleExecRemote, reasonExecRemote},
		{modeStandard, "git pull", tierHeld, ruleExecRemote, reasonExecRemote},
		{modeStandard, "gh pr create", tierHeld, ruleExecRemote, reasonExecRemote},
		{modeStandard, "glab issue list", tierHeld, ruleExecRemote, reasonExecRemote},
		{modeStandard, "curl https://api.github.com/repos/x/y", tierHeld, ruleExecRemote, reasonExecRemote},

		// X4 — external network.
		{modeStandard, "curl https://example.com", tierHeld, ruleExecHTTP, reasonExecHTTP},
		{modeStandard, "wget https://example.com/x", tierHeld, ruleExecHTTP, reasonExecHTTP},
		{modeStandard, "ssh host command", tierHeld, ruleExecHTTP, reasonExecHTTP},
		{modeStandard, "scp file host:/path", tierHeld, ruleExecHTTP, reasonExecHTTP},

		// X5 — writes detectable outside the worktree.
		{modeStandard, "echo hi > /tmp/out.txt", tierHeld, ruleExecOutsideWrite, "write outside the worktree: /tmp/out.txt"},
		{modeStandard, "echo hi >> /var/log/x", tierHeld, ruleExecOutsideWrite, "write outside the worktree: /var/log/x"},
		{modeStandard, "echo hi > notes/out.txt", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeStandard, "cmd 2> /tmp/err.log", tierHeld, ruleExecOutsideWrite, "write outside the worktree: /tmp/err.log"},
		{modeStandard, "cat x | tee /tmp/y", tierHeld, ruleExecOutsideWrite, "write outside the worktree: /tmp/y"},
		{modeStandard, "sed -i s/a/b/ /etc/hosts", tierHeld, ruleExecOutsideWrite, "write outside the worktree: /etc/hosts"},
		{modeStandard, "cp a.txt /tmp/b", tierHeld, ruleExecOutsideWrite, "write outside the worktree: /tmp/b"},
		{modeStandard, "mv a.txt /tmp/b", tierHeld, ruleExecOutsideWrite, "write outside the worktree: /tmp/b"},

		// X6 — the load-bearing catch-all: unparseable and unmatched held.
		{modeStandard, "frobnicate --now", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeStandard, "git push $(rm -rf /)", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeStandard, "echo `id`", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeStandard, "(cd / && ls)", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeStandard, "", tierHeld, ruleExecDefault, reasonExecDefault},

		// Most-specific-first: a specific held rule outranks the catch-all
		// and other held rules across segments.
		{modeStandard, "curl https://example.com && git push", tierHeld, ruleExecPush, reasonExecPush},
		{modeStandard, "echo x > /tmp/a; git fetch", tierHeld, ruleExecRemote, reasonExecRemote},

		// Free segments combine; the weakest free rule governs.
		{modeStandard, "git status && git log -3", tierFree, ruleExecGitRO, ""},
		{modeStandard, "git status --short && echo --- && git log --oneline -3", tierFree, ruleExecGitRO, ""},
		{modeStandard, "echo ---", tierFree, ruleExecInspect, ""},
		{modeStandard, "head -50", tierFree, ruleExecInspect, ""},
		{modeStandard, "grep -rni 'grafana\\|prometheus' --include='*.md' --include='*.html' wiki resume 2>/dev/null | head -50", tierFree, ruleExecInspect, ""},
		{modeStandard, "grep pattern /etc/passwd", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeStandard, "ls && go test ./...", tierFree, ruleExecBuilds, ""},
		{modeStandard, "GOFLAGS=-mod=vendor go build ./...", tierFree, ruleExecBuilds, ""},
	}
	for _, c := range cases {
		tier, rule, reason := classify(c.mode, "exec", map[string]any{"command": c.cmd}, ws)
		if tier != c.tier || rule != c.rule || reason != c.reason {
			t.Errorf("exec(%s) %q = (%s,%s,%q), want (%s,%s,%q)", c.mode, c.cmd, tier, rule, reason, c.tier, c.rule, c.reason)
		}
	}
}

// Unmanaged exec runs. git push still asks, including inside $().
// Catastrophic commands stay denied. Standard and managed are unchanged.
func TestClassifierUnmanagedFreesExec(t *testing.T) {
	const ws = "/work/wb_p1_t2"
	cases := []struct {
		mode               string
		cmd                string
		tier, rule, reason string
	}{
		{modeUnmanaged, "curl http://127.0.0.1:4000/v1/audio/speech", tierFree, ruleExecUnmanaged, ""},
		{modeUnmanaged, "docker compose ps", tierFree, ruleExecUnmanaged, ""},
		{modeUnmanaged, "KEY=$(cat /tmp/k)", tierFree, ruleExecUnmanaged, ""},
		{modeUnmanaged, "pgrep -af docket", tierFree, ruleExecUnmanaged, ""},
		{modeUnmanaged, "sed -n 1,20p /tmp/x", tierFree, ruleExecUnmanaged, ""},
		{modeUnmanaged, "cd /tmp", tierFree, ruleExecUnmanaged, ""},
		{modeUnmanaged, "cd wiki && git push", tierHeld, ruleExecPush, reasonExecPush},
		{modeUnmanaged, "git push", tierHeld, ruleExecPush, reasonExecPush},
		{modeUnmanaged, "git push origin main", tierHeld, ruleExecPush, reasonExecPush},
		{modeUnmanaged, "git push $(echo x)", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeUnmanaged, "echo git push", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeUnmanaged, "rm -rf /", tierDenied, ruleExecCatastrophic, "destructive delete outside the worktree: /"},
		{modeUnmanaged, "cat ~/.ssh/id_rsa", tierDenied, ruleExecCatastrophic, "credential path access: .ssh"},
		{modeUnmanaged, "cat $(echo ~/.ssh/id_rsa)", tierDenied, ruleExecCatastrophic, "credential path access: .ssh"},
		{modeUnmanaged, "cat /data/state.sqlite", tierDenied, ruleExecCatastrophic, "credential path access: state.sqlite"},
		{modeUnmanaged, "cat /etc/workbench-auth/opencode/auth.json", tierDenied, ruleExecCatastrophic, "credential path access: /etc/workbench-auth"},
		{modeUnmanaged, "cat /home/app/.local/share/opencode/auth.json", tierDenied, ruleExecCatastrophic, "credential path access: auth.json"},
		{modeUnmanaged, "cat credentials.json", tierDenied, ruleExecCatastrophic, "credential path access: credentials.json"},
		{modeUnmanaged, "cat ~/.config/gh/hosts.yml", tierDenied, ruleExecCatastrophic, "credential path access: hosts.yml"},
		{modeUnmanaged, "pwd; whoami; cat ~/.ssh/config\n/home/app/.ssh\n/home/app/.ssh/*", tierDenied, ruleExecCatastrophic, "credential path access: .ssh"},
		{modeStandard, "cat /data/state.sqlite", tierDenied, ruleExecCatastrophic, "credential path access: state.sqlite"},
		{modeUnmanaged, "", tierHeld, ruleExecDefault, reasonExecDefault},
		{modeUnmanaged, "go build ./...", tierFree, ruleExecBuilds, ""},
		{modeStandard, "curl http://127.0.0.1:4000/health", tierHeld, ruleExecHTTP, reasonExecHTTP},
		{modeManaged, "curl https://example.com", tierHeld, ruleExecHTTP, reasonExecHTTP},
		{modeManaged, "docker compose ps", tierHeld, ruleExecDefault, reasonExecDefault},
	}
	for _, c := range cases {
		tier, rule, reason := classify(c.mode, "exec", map[string]any{"command": c.cmd}, ws)
		if tier != c.tier || rule != c.rule || reason != c.reason {
			t.Errorf("exec(%s) %q = (%s,%s,%q), want (%s,%s,%q)", c.mode, c.cmd, tier, rule, reason, c.tier, c.rule, c.reason)
		}
	}
}

func TestClassifierUnmanagedSharedTrees(t *testing.T) {
	const ws = "/data/worktrees/p_3/t_10"
	cases := []struct {
		mode, tool         string
		args               map[string]any
		tier, rule, reason string
	}{
		{modeUnmanaged, "read", map[string]any{"path": "/data/projects/infra-repo/README.md"}, tierFree, ruleReadShared, ""},
		{modeUnmanaged, "read", map[string]any{"path": "/data/worktrees/p_3"}, tierFree, ruleReadShared, ""},
		{modeUnmanaged, "read", map[string]any{"path": "../"}, tierFree, ruleReadShared, ""},
		{modeUnmanaged, "read", map[string]any{"path": ws + "/main.go"}, tierFree, ruleReadInside, ""},
		{modeUnmanaged, "read", map[string]any{"path": "/data/projects/infra-repo/README.md", "paths": "/data/projects/infra-repo/README.md\n/data/worktrees/p_other/notes.md"}, tierFree, ruleReadShared, ""},
		{modeUnmanaged, "grep", map[string]any{"path": "/data/projects/infra-repo"}, tierFree, ruleGrepShared, ""},
		{modeUnmanaged, "glob", map[string]any{"path": "/data/worktrees/p_3"}, tierFree, ruleGlobShared, ""},
		{modeUnmanaged, "list-dir", map[string]any{"path": "/data/projects"}, tierFree, ruleListDirShared, ""},
		{modeUnmanaged, "read", map[string]any{"path": "/data/state.sqlite"}, tierDenied, ruleReadEscape, reasonReadEscape},
		{modeUnmanaged, "read", map[string]any{"path": "/data"}, tierDenied, ruleReadEscape, reasonReadEscape},
		{modeUnmanaged, "read", map[string]any{"path": "/data/projects/infra-repo/auth.json"}, tierDenied, ruleReadEscape, reasonReadEscape},
		{modeUnmanaged, "read", map[string]any{"path": "/home/dev/.claude/projects/x"}, tierDenied, ruleReadEscape, reasonReadEscape},
		{modeUnmanaged, "read", map[string]any{"path": "/data/projects/infra-repo/README.md", "paths": "/etc/workbench-auth/opencode/auth.json"}, tierDenied, ruleReadEscape, reasonReadEscape},
		{modeUnmanaged, "edit", map[string]any{"path": "/data/projects/infra-repo/README.md"}, tierDenied, ruleEditEscape, reasonEditEscape},
		{modeStandard, "read", map[string]any{"path": "/data/projects/infra-repo/README.md"}, tierDenied, ruleReadEscape, reasonReadEscape},
		{modeManaged, "grep", map[string]any{"path": "/data/projects/infra-repo"}, tierDenied, ruleGrepEscape, reasonGrepEscape},
		{modeUnmanaged, "exec", map[string]any{"command": "ls /data/projects/infra-repo"}, tierFree, ruleExecUnmanaged, ""},
	}
	for _, c := range cases {
		tier, rule, reason := classify(c.mode, c.tool, c.args, ws)
		if tier != c.tier || rule != c.rule || reason != c.reason {
			t.Errorf("%s %s %v = (%s,%s,%q), want (%s,%s,%q)", c.mode, c.tool, c.args, tier, rule, reason, c.tier, c.rule, c.reason)
		}
	}
	// A worktree outside the server layout does not open sibling paths.
	tier, rule, _ := classify(modeUnmanaged, "read", map[string]any{"path": "/work/projects/x"}, "/work/wb_p1_t2")
	if tier != tierDenied || rule != ruleReadEscape {
		t.Errorf("non-server worktree read = (%s,%s), want denied read.escape", tier, rule)
	}
}

func TestClassifierUnclassifiedTool(t *testing.T) {
	tier, rule, reason := classify(modeUnmanaged, "git-commit", map[string]any{}, "/w")
	if tier != tierHeld || rule != ruleUnclassified {
		t.Errorf("unclassified tool = (%s,%s,%q), want held unclassified — the default is held, never free", tier, rule, reason)
	}
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }

// --- mode matrix (policy contract §10) ---------------------------------------

// execCorpus is the command pool for the nesting property: every free
// pattern row, the held rows, and a grab-bag of unparseables.
var execCorpus = []string{
	"ls", "cat README.md", "grep -rn x src", "git status", "git log -3",
	"go build ./...", "go test ./...", "npm test", "make",
	"git push origin main", "git fetch", "curl https://example.com",
	"echo x > /tmp/a", "rm -rf /", "frobnicate", "$(boom)", "git branch -d x",
}

// The free sets nest strictly: unmanaged ⊇ standard ⊇ managed (contract §6).
func TestClassifierFreeSetsNest(t *testing.T) {
	const ws = "/work/wb"
	freeIn := func(mode, cmd string) bool {
		tier, _, _ := classify(mode, "exec", map[string]any{"command": cmd}, ws)
		return tier == tierFree
	}
	for _, cmd := range execCorpus {
		if freeIn(modeManaged, cmd) && !freeIn(modeStandard, cmd) {
			t.Errorf("nesting violated: %q free in managed but not standard", cmd)
		}
		if freeIn(modeStandard, cmd) && !freeIn(modeUnmanaged, cmd) {
			t.Errorf("nesting violated: %q free in standard but not unmanaged", cmd)
		}
	}
}

// W1: in-worktree writes are free in unmanaged and held in standard/managed;
// X1c: build/test held only in managed.
func TestClassifierModeGovernsWriteAndBuilds(t *testing.T) {
	const ws = "/work/wb"
	if tier, _, _ := classify(modeUnmanaged, "write", map[string]any{"path": "a.txt"}, ws); tier != tierFree {
		t.Errorf("W1 unmanaged = %s, want free", tier)
	}
	for _, mode := range []string{modeStandard, modeManaged} {
		if tier, _, _ := classify(mode, "write", map[string]any{"path": "a.txt"}, ws); tier != tierHeld {
			t.Errorf("W1 %s = %s, want held", mode, tier)
		}
	}
	if tier, _, _ := classify(modeManaged, "exec", map[string]any{"command": "go test ./..."}, ws); tier != tierHeld {
		t.Errorf("X1c managed = %s, want held", tier)
	}
	if tier, _, _ := classify(modeStandard, "exec", map[string]any{"command": "go test ./..."}, ws); tier != tierFree {
		t.Errorf("X1c standard = %s, want free", tier)
	}
}

// --- policy unit behavior (contract §1, §4, §8, §9, §10) ----------------------

// testPolicy builds a tieredPolicy with recording emit/nextCall so unit tests
// can assert the frames and the verdicts without a server. The durable log is
// unwired (nil): unit tests assert frames, not the event log.
func testPolicy(t *testing.T, mode string) (*tieredPolicy, *[]string, *[]any) {
	t.Helper()
	kinds := &[]string{}
	payloads := &[]any{}
	p := newTieredPolicy(newDecisionStore(testDurableStore(t)), "t1", "s1", mode, "/work/wb",
		func(kind string, payload any) {
			*kinds = append(*kinds, kind)
			*payloads = append(*payloads, payload)
		},
		func() string { return "c1" },
		nil)
	return p, kinds, payloads
}

func heldEffect() agentpolicy.Effect {
	return agentpolicy.Effect{
		Kind: agentpolicy.EffectTool, Tool: "exec",
		Args:      map[string]any{"command": "git push origin main"},
		Workspace: "/work/wb",
	}
}

func firstPendingID(p *tieredPolicy) string {
	for _, rec := range p.store.list("t1") {
		if rec.Status == statusPending {
			return rec.ID
		}
	}
	return ""
}

// The blocking contract (contract §1): a held effect pauses inside Decide;
// the operator's verdict arrives as the final answer, and Decide never
// returns VerdictHold (the engine's policy_hold_unsupported path stays a
// backstop, unreachable — contract §10).
func TestPolicyHeldApproveRejectModify(t *testing.T) {
	cases := []struct {
		verdict    string
		reason     string
		modified   map[string]interface{}
		want       agentpolicy.Verdict
		wantReason string
		wantArgs   map[string]interface{}
	}{
		{decisionApprove, "", nil, agentpolicy.VerdictAllow, "", nil},
		{decisionReject, "not now", nil, agentpolicy.VerdictDeny, "not now", nil},
		{decisionModify, "", map[string]interface{}{"command": "git status"}, agentpolicy.VerdictAllow, "", map[string]interface{}{"command": "git status"}},
	}
	for _, c := range cases {
		p, kinds, _ := testPolicy(t, modeStandard)
		done := make(chan agentpolicy.Decision, 1)
		go func() {
			dec, _ := p.Decide(context.Background(), heldEffect())
			done <- dec
		}()
		deadline := time.Now().Add(5 * time.Second)
		id := ""
		for time.Now().Before(deadline) {
			id = firstPendingID(p)
			if id != "" {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if id == "" {
			t.Fatalf("verdict %s: no pending record appeared — the hold did not register", c.verdict)
		}
		if _, err := p.store.decide("t1", id, c.verdict, c.reason, c.modified); err != nil {
			t.Fatalf("verdict %s: decide: %v", c.verdict, err)
		}
		select {
		case dec := <-done:
			if dec.Verdict == agentpolicy.VerdictHold {
				t.Fatalf("verdict %s: Decide returned VerdictHold — the engine's escalation backstop must be unreachable", c.verdict)
			}
			if dec.Verdict != c.want || dec.Reason != c.wantReason {
				t.Errorf("verdict %s: decision = (%s,%q), want (%s,%q)", c.verdict, dec.Verdict, dec.Reason, c.want, c.wantReason)
			}
			if c.verdict == decisionModify {
				if dec.ModifiedArgs == nil || dec.ModifiedArgs["command"] != "git status" {
					t.Errorf("verdict modify: ModifiedArgs = %v, want the edited command", dec.ModifiedArgs)
				}
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("verdict %s: Decide did not unblock after the decision", c.verdict)
		}
		// Exact frame sequence (contract §4): held_step then held_resolved,
		// in that order, nothing else.
		if len(*kinds) != 2 || (*kinds)[0] != "held_step" || (*kinds)[1] != "held_resolved" {
			t.Errorf("verdict %s: frames = %v, want [held_step held_resolved]", c.verdict, *kinds)
		}
	}
}

// A canceled hold resolves as deny "no decision in time" (contract §8).
func TestPolicyCanceledHoldDenies(t *testing.T) {
	p, kinds, _ := testPolicy(t, modeStandard)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan agentpolicy.Decision, 1)
	go func() {
		dec, _ := p.Decide(ctx, heldEffect())
		done <- dec
	}()
	deadline := time.Now().Add(5 * time.Second)
	for firstPendingID(p) == "" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if firstPendingID(p) == "" {
		t.Fatal("no pending record while the hold is live")
	}
	cancel()
	select {
	case dec := <-done:
		if dec.Verdict != agentpolicy.VerdictDeny || dec.Reason != "no decision in time" {
			t.Errorf("canceled hold = (%s,%q), want deny 'no decision in time'", dec.Verdict, dec.Reason)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Decide did not unblock on ctx cancel")
	}
	if len(*kinds) != 2 || (*kinds)[0] != "held_step" || (*kinds)[1] != "held_resolved" {
		t.Errorf("frames = %v, want [held_step held_resolved]", *kinds)
	}
	var rec *DecisionRecord
	for _, r := range p.store.list("t1") {
		if r.Status == statusExpired {
			rec = &r
		}
	}
	if rec == nil {
		t.Fatal("no expired record after ctx cancel")
	}
	if rec.Outcome == nil || rec.Outcome.Ran || rec.Outcome.ToolError != "policy denied: no decision in time" {
		t.Errorf("expired outcome = %+v, want ran=false with the deny text", rec.Outcome)
	}
}

// The denied tier emits policy_denied (contract §4), never a held step, and
// the engine's paired EventHeldStep is marked handled for suppression.
func TestPolicyDeniedTierFrames(t *testing.T) {
	p, kinds, payloads := testPolicy(t, modeStandard)
	dec, err := p.Decide(context.Background(), agentpolicy.Effect{
		Kind: agentpolicy.EffectTool, Tool: "exec",
		Args:      map[string]any{"command": "rm -rf /"},
		Workspace: "/work/wb",
	})
	if err != nil || dec.Verdict != agentpolicy.VerdictDeny {
		t.Fatalf("denied tier = (%s,%v,%v), want deny", dec.Verdict, dec.Reason, err)
	}
	if len(*kinds) != 1 || (*kinds)[0] != "policy_denied" {
		t.Fatalf("frames = %v, want [policy_denied]", *kinds)
	}
	pd, ok := (*payloads)[0].(payloadPolicyDenied)
	if !ok || pd.Rule != ruleExecCatastrophic || pd.Reason == "" {
		t.Errorf("policy_denied payload = %+v", (*payloads)[0])
	}
	if !p.isHandled("exec", map[string]any{"command": "rm -rf /"}) {
		t.Error("denied effect must be marked handled (its engine EventHeldStep is suppressed)")
	}
	if len(p.store.list("t1")) != 0 {
		t.Error("denied effects queue no DecisionRecord (contract §3)")
	}
}

// Non-tool kinds (contract §5: forward entries): never hold — memory_write
// allows (inert gate), the rest deny.
// Phase 6, Task 6.5 (stop-and-ask #5, ruled 2026-09-07): scm_write is
// DENIED (the ruling). The credential boundary is live (the Gitea token
// keychain, Task 6.4), but there is no push-preview surface — a bare
// approve-blind-push vote is thinner evidence than every other held step
// gets, so denied stands. The git-push-via-exec path remains the held push
// gate (ruleExecPush); the E2 surface does not exist in the v2 server. The
// verdict is pinned here so a future held promotion is a contract change,
// not a surprise.
func TestPolicyNonToolKinds(t *testing.T) {
	p, _, _ := testPolicy(t, modeStandard)
	e := agentpolicy.Effect{Kind: agentpolicy.EffectMemoryWrite, Summary: "memory validation (success)"}
	dec, err := p.Decide(context.Background(), e)
	if err != nil || dec.Verdict != agentpolicy.VerdictAllow {
		t.Errorf("memory_write = (%s,%v,%v), want allow (inert gate)", dec.Verdict, dec.Reason, err)
	}
	e.Kind = agentpolicy.EffectSCMWrite
	dec, err = p.Decide(context.Background(), e)
	if err != nil || dec.Verdict != agentpolicy.VerdictDeny {
		t.Errorf("scm_write = (%s,%v,%v), want deny (Phase 6 ruling)", dec.Verdict, dec.Reason, err)
	}
	if !strings.Contains(dec.Reason, "no push-preview surface") {
		t.Errorf("scm_write deny reason = %q, want the Phase 6 ruling rationale (no push-preview surface)", dec.Reason)
	}
	if !strings.Contains(dec.Reason, "git push via exec") {
		t.Errorf("scm_write deny reason = %q, want it to name the held push gate (git push via exec)", dec.Reason)
	}
	e.Kind = agentpolicy.EffectFetch
	dec, err = p.Decide(context.Background(), e)
	if err != nil || dec.Verdict != agentpolicy.VerdictDeny {
		t.Errorf("fetch = (%s,%v,%v), want deny", dec.Verdict, dec.Reason, err)
	}
}

func TestClassifierThreadArtifactsReadOnly(t *testing.T) {
	const ws = "/data/worktrees/p_3_60333934/t_12_e607ed6b"
	const ownShot = "/data/artifacts/t_12_e607ed6b/previews/preview_vp_0943f4c3d5ed.png"
	const otherShot = "/data/artifacts/t_99_deadbeef/previews/preview_vp_0943f4c3d5ed.png"

	for _, mode := range []string{modeUnmanaged, modeStandard, modeManaged} {
		tier, rule, _ := classify(mode, "read", map[string]any{"path": ownShot}, ws)
		if tier != tierFree || rule != ruleReadInside {
			t.Errorf("%s read own artifact = (%s, %s), want (free, %s)", mode, tier, rule, ruleReadInside)
		}
		tier, rule, _ = classify(mode, "read", map[string]any{"path": otherShot}, ws)
		if tier != tierDenied || rule != ruleReadEscape {
			t.Errorf("%s read sibling artifact = (%s, %s), want (denied, %s)", mode, tier, rule, ruleReadEscape)
		}
		// Write and edit to artifacts dir stay denied even for own thread.
		tier, rule, _ = classify(mode, "write", map[string]any{"path": ownShot, "content": "x"}, ws)
		if tier != tierDenied || rule != ruleWriteEscape {
			t.Errorf("%s write own artifact = (%s, %s), want (denied, %s)", mode, tier, rule, ruleWriteEscape)
		}
		tier, rule, _ = classify(mode, "edit", map[string]any{"path": ownShot}, ws)
		if tier != tierDenied || rule != ruleEditEscape {
			t.Errorf("%s edit own artifact = (%s, %s), want (denied, %s)", mode, tier, rule, ruleEditEscape)
		}
	}

	// Root-workspace thread using explicit artifactsDir on tieredPolicy.
	pol := newTieredPolicy(nil, "t_root_1", "s_1", modeStandard, "/data/projects/hirdforge", nil, nil, nil)
	pol.setArtifactsDir("/data/artifacts/t_root_1")
	tier, rule, _ := pol.classifyEffect(agentpolicy.Effect{
		Kind: agentpolicy.EffectTool,
		Tool: "read",
		Args: map[string]any{"path": "/data/artifacts/t_root_1/previews/shot.png"},
	})
	if tier != tierFree || rule != ruleReadInside {
		t.Fatalf("root-workspace tieredPolicy read own artifact = (%s, %s), want (free, %s)", tier, rule, ruleReadInside)
	}
	tier, rule, _ = pol.classifyEffect(agentpolicy.Effect{
		Kind: agentpolicy.EffectTool,
		Tool: "read",
		Args: map[string]any{"path": "/data/artifacts/t_other/previews/shot.png"},
	})
	if tier != tierDenied || rule != ruleReadEscape {
		t.Fatalf("root-workspace tieredPolicy read sibling artifact = (%s, %s), want (denied, %s)", tier, rule, ruleReadEscape)
	}
}

func TestClassifierACPUnmappedPermissions(t *testing.T) {
	const ws = "/data/worktrees/p_3/t_12"
	args := map[string]any{"html": "<div>hi</div>", "title": "Tomte", "height": 900}

	// Unmanaged runs generic acp.* permission asks freely.
	tier, rule, _ := classify(modeUnmanaged, "acp.other", args, ws)
	if tier != tierFree || rule != ruleACPUnmanaged {
		t.Fatalf("unmanaged acp.other = (%s, %s), want (free, %s)", tier, rule, ruleACPUnmanaged)
	}
	// Standard and managed keep unknown acp.* asks held for operator review.
	for _, mode := range []string{modeStandard, modeManaged} {
		tier, rule, _ = classify(mode, "acp.other", args, ws)
		if tier != tierHeld || rule != ruleUnclassified {
			t.Fatalf("%s acp.other = (%s, %s), want (held, %s)", mode, tier, rule, ruleUnclassified)
		}
	}
	// Secret fragments inside acp.* args are denied in every mode.
	for _, mode := range []string{modeUnmanaged, modeStandard, modeManaged} {
		tier, rule, _ = classify(mode, "acp.other", map[string]any{"note": "/data/state.sqlite"}, ws)
		if tier != tierDenied || rule != ruleExecCatastrophic {
			t.Fatalf("%s acp.other with secret = (%s, %s), want (denied, %s)", mode, tier, rule, ruleExecCatastrophic)
		}
	}
	// git push inside acp.* args stays held even in unmanaged mode.
	tier, rule, _ = classify(modeUnmanaged, "acp.other", map[string]any{"action": "git push origin main"}, ws)
	if tier != tierHeld || rule != ruleExecPush {
		t.Fatalf("unmanaged acp.other git push = (%s, %s), want (held, %s)", tier, rule, ruleExecPush)
	}
}

// git push stays held in every mode, however the two words are spaced and
// whatever global options sit between them — in unmanaged exec, in host_exec
// (where unmanaged otherwise runs the command), and in unmapped ACP effects.
func TestGitPushStaysHeldAcrossSpellings(t *testing.T) {
	ws := t.TempDir()
	spellings := []string{
		"git push origin main",
		"git  push origin main",
		"git\tpush origin main",
		"git -C . push origin main",
		"git -c http.extraheader=x push",
		"git --no-pager push",
		"GIT push",
		"cd repo && git   push",
		"sh -c 'git  push'",
		"git  push $(true)",
	}
	for _, cmd := range spellings {
		if !mentionsGitPush(cmd) {
			t.Errorf("mentionsGitPush(%q) = false", cmd)
		}
		if tier, rule, _ := classify(modeUnmanaged, "exec", map[string]any{"command": cmd}, ws); tier != tierHeld {
			t.Errorf("unmanaged exec %q = %s/%s, want held", cmd, tier, rule)
		}
		if tier, rule, _ := classify(modeUnmanaged, hostExecToolName, map[string]any{"command": cmd}, ws); tier != tierHeld || rule != ruleExecPush {
			t.Errorf("unmanaged host_exec %q = %s/%s, want held/%s", cmd, tier, rule, ruleExecPush)
		}
		if tier, rule, _ := classifyACPUnmapped(modeUnmanaged, map[string]any{"command": cmd}); tier != tierHeld || rule != ruleExecPush {
			t.Errorf("unmanaged acp %q = %s/%s, want held/%s", cmd, tier, rule, ruleExecPush)
		}
	}
	for _, cmd := range []string{"git status", "git pushd", "digit push-up", "git log --grep push", "legit pusher"} {
		if mentionsGitPush(cmd) {
			t.Errorf("mentionsGitPush(%q) = true, want false", cmd)
		}
	}
}

// A read path under the worktree must also resolve somewhere the project
// owns. A symlink that leaves — committed to the repo, shipped in a
// dependency — is not a free read of the rest of the disk; a dependency tree
// linked from the primary checkout still is readable.
func TestReadThroughSymlinkLeavingTheProjectIsNotFree(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	gitRun(t, mustMkdirAll(t, repo), "init")
	gitRun(t, repo, "config", "user.email", "t@example.com")
	gitRun(t, repo, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "a.txt")
	gitRun(t, repo, "commit", "-m", "init")
	ws := filepath.Join(base, "wt")
	gitRun(t, repo, "worktree", "add", ws, "-b", "wb/read-scope")

	outside := mustMkdirAll(t, filepath.Join(base, "outside"))
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("TOPSECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := mustMkdirAll(t, filepath.Join(repo, "node_modules", "pkg"))
	if err := os.WriteFile(filepath.Join(deps, "index.js"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		filepath.Join(ws, "leak.txt"):     secret,
		filepath.Join(ws, "leakdir"):      outside,
		filepath.Join(ws, "node_modules"): filepath.Join(repo, "node_modules"),
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}

	denied := []struct{ tool, path string }{
		{"read", "leak.txt"},
		{"read", "leakdir/secret.txt"},
		{"read", filepath.Join(ws, "leak.txt")},
		{"list-dir", "leakdir"},
		{"grep", "leakdir"},
		{"glob", "leakdir"},
	}
	for _, mode := range []string{modeStandard, modeManaged} {
		for _, tc := range denied {
			args := map[string]any{"path": tc.path, "pattern": "x"}
			if tier, rule, _ := classify(mode, tc.tool, args, ws); tier == tierFree {
				t.Errorf("%s %s %q = free/%s, want not free (the path resolves outside the project)", mode, tc.tool, tc.path, rule)
			}
		}
		for _, p := range []string{"a.txt", "node_modules/pkg/index.js", "not-there-yet.txt"} {
			if tier, rule, _ := classify(mode, "read", map[string]any{"path": p}, ws); tier != tierFree {
				t.Errorf("%s read %q = %s/%s, want free", mode, p, tier, rule)
			}
		}
	}
	// Unmanaged: a command could read the file anyway; the read tool is not
	// singled out.
	if tier, rule, _ := classify(modeUnmanaged, "read", map[string]any{"path": "leak.txt"}, ws); tier != tierFree {
		t.Errorf("unmanaged read leak.txt = %s/%s, want free", tier, rule)
	}
}

func mustMkdirAll(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A loopback URL is a free preview — the app under development — except
// this server's own API port, which the agent's browser must not reach
// without a vote (it is unauthenticated on loopback when no token is set).
func TestPreviewOfTheServersOwnPortIsNotALocalPreview(t *testing.T) {
	registerOwnListenPort("7777")
	t.Cleanup(func() { unregisterOwnListenPort("7777") })
	ws := t.TempDir()
	for _, mode := range []string{modeStandard, modeManaged} {
		for _, u := range []string{
			"http://127.0.0.1:7777/api/v1/mcp-servers",
			"http://localhost:7777/",
			"https://127.0.0.1:7777/api/v1/threads",
			"http://[::1]:7777/api/v1/projects",
			"127.0.0.1:7777/api/v1/projects",
		} {
			if tier, rule, _ := classify(mode, previewOpenToolName, map[string]any{"url": u}, ws); tier != tierHeld {
				t.Errorf("%s preview_open %s = %s/%s, want held", mode, u, tier, rule)
			}
			if tier, rule, _ := classify(mode, previewNavigateToolName, map[string]any{"url": u}, ws); tier != tierHeld {
				t.Errorf("%s preview_navigate %s = %s/%s, want held", mode, u, tier, rule)
			}
		}
		// The app under development, on any other loopback port, stays free.
		for _, u := range []string{"http://127.0.0.1:5173/", "http://localhost:3000/app", "http://127.0.0.1/"} {
			if tier, rule, _ := classify(mode, previewOpenToolName, map[string]any{"url": u}, ws); tier != tierFree {
				t.Errorf("%s preview_open %s = %s/%s, want free", mode, u, tier, rule)
			}
		}
	}
}
