package agentpolicy

import (
	"os"
	"path/filepath"
	"strings"
)

// secretFragments are credential and server-secret names. Matching is a
// substring, same as the exec tier: a command or a path that merely names
// one of these is treated as access to it. The server database and the
// mounted/PVC CLI logins are in this list so an unmanaged shell cannot read
// them by being classified as an ordinary command.
var secretFragments = []string{
	".git-credentials", ".ssh", ".aws", ".gnupg", ".netrc",
	"keyring", "keystore", "keychain",
	"/etc/workbench-auth", "state.sqlite", "auth.json", "credentials.json", "hosts.yml",
	"antigravity-oauth-token", "opencode.db",
}

// SecretFragment returns the first secret fragment in s, or "".
func SecretFragment(s string) string {
	low := strings.ToLower(s)
	for _, frag := range secretFragments {
		if strings.Contains(low, frag) {
			return frag
		}
	}
	return ""
}

// UnmanagedSharedRead reports whether an unmanaged read of path may leave
// the thread worktree. The worktree is <data>/worktrees/<project>/<thread>.
// Reads may enter <data>/projects and <data>/worktrees, where the other
// checkouts and threads live. They may not enter <data> itself
// (state.sqlite sits there), a credential path, or anywhere else.
// Standard and managed stay confined to the worktree. The check is lexical,
// the same matched-not-confined rule as the rest of the tier table.
func UnmanagedSharedRead(mode, workspace, path string) bool {
	return UnmanagedSharedReadWithArtifacts(mode, workspace, "", path)
}

// UnmanagedSharedReadWithArtifacts is UnmanagedSharedRead with an optional
// thread artifacts directory (<data>/artifacts/<thread>) used to locate <data>
// for root-workspace threads whose workdir is outside <data>/worktrees.
// Allows read-only access to <data>/projects, <data>/worktrees, and
// <data>/packs (user-installed pack manifests). Credentials, state.sqlite, and
// harness auth files remain strictly refused.
func UnmanagedSharedReadWithArtifacts(mode, workspace, artifactsDir, path string) bool {
	if mode != "unmanaged" {
		return false
	}
	abs, ok := absPath(workspace, path)
	if !ok || SecretFragment(abs) != "" {
		return false
	}
	root := dataRoot(workspace)
	if root == "" {
		root = dataRootFromArtifacts(artifactsDir)
	}
	if root == "" {
		return false
	}
	for _, name := range []string{"projects", "worktrees", "packs"} {
		dir := filepath.Join(root, name)
		if abs == dir || strings.HasPrefix(abs, dir+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

// HarnessMCPRead reports whether path sits inside a plugin harness's generated
// lazy MCP tool schema directory (<data>/harness-state/antigravity/.gemini/
// antigravity-cli/mcp/ or .../brain/<conv>/mcp/). Antigravity instructs its
// model to read these JSON schemas before calling lazy MCP tools; credential
// files and conversation stores under harness-state remain strictly refused.
func HarnessMCPRead(workspace, artifactsDir, path string) bool {
	abs, ok := absPath(workspace, path)
	if !ok || SecretFragment(abs) != "" {
		return false
	}
	root := dataRoot(workspace)
	if root == "" {
		root = dataRootFromArtifacts(artifactsDir)
	}
	if root == "" {
		return false
	}
	agRoot := filepath.Join(root, "harness-state", "antigravity", ".gemini", "antigravity-cli")
	mcpDir := filepath.Join(agRoot, "mcp")
	if abs == mcpDir || strings.HasPrefix(abs, mcpDir+string(os.PathSeparator)) {
		return true
	}
	brainDir := filepath.Join(agRoot, "brain")
	if strings.HasPrefix(abs, brainDir+string(os.PathSeparator)) {
		rel := strings.TrimPrefix(abs, brainDir+string(os.PathSeparator))
		parts := strings.Split(rel, string(os.PathSeparator))
		if len(parts) >= 2 && parts[0] != "" && parts[0] != "." && parts[0] != ".." && parts[1] == "mcp" {
			return true
		}
	}
	return false
}

// ThreadArtifactRead reports whether path sits inside this thread's own
// artifacts directory (<data>/artifacts/<thread>) when workspace is a server
// thread worktree (<data>/worktrees/<project>/<thread>). Thread artifacts
// (such as html_preview and preview_snapshot PNG screenshots) are created by
// Workbench for this thread and are readable read-only in every policy mode;
// sibling threads' artifact directories and secret fragments remain refused.
func ThreadArtifactRead(workspace, path string) bool {
	abs, ok := absPath(workspace, path)
	if !ok || SecretFragment(abs) != "" {
		return false
	}
	root := dataRoot(workspace)
	if root == "" {
		return false
	}
	thread := filepath.Base(filepath.Clean(strings.TrimSpace(workspace)))
	if thread == "" || thread == "." || thread == ".." {
		return false
	}
	dir := filepath.Join(root, "artifacts", thread)
	return abs == dir || strings.HasPrefix(abs, dir+string(os.PathSeparator))
}

// ArtifactDirRead reports whether path resolves inside an explicit
// thread-owned artifactsDir without naming a secret fragment. Used alongside
// ThreadArtifactRead so root-workspace threads (whose workdir is not under
// <data>/worktrees/<project>/<thread>) can still read their own artifacts.
func ArtifactDirRead(artifactsDir, workspace, path string) bool {
	art := filepath.Clean(strings.TrimSpace(artifactsDir))
	if art == "" || art == "." || !filepath.IsAbs(art) {
		return false
	}
	abs, ok := absPath(workspace, path)
	if !ok || SecretFragment(abs) != "" {
		return false
	}
	return abs == art || strings.HasPrefix(abs, art+string(os.PathSeparator))
}

// DataRoot returns the server data directory for a thread workspace or its
// artifacts directory (<data>/worktrees/<project>/<thread> or
// <data>/artifacts/<thread>), or "" for any other layout.
func DataRoot(workspace, artifactsDir string) string {
	if root := dataRoot(workspace); root != "" {
		return root
	}
	return dataRootFromArtifacts(artifactsDir)
}

// dataRoot is the server data directory when workspace is a thread worktree.
// Any other layout returns "", and shared reads do not apply.
func dataRoot(workspace string) string {
	clean := filepath.Clean(strings.TrimSpace(workspace))
	if clean == "" || clean == "." {
		return ""
	}
	projectDir := filepath.Dir(clean)
	worktrees := filepath.Dir(projectDir)
	if filepath.Base(worktrees) != "worktrees" {
		return ""
	}
	project := filepath.Base(projectDir)
	thread := filepath.Base(clean)
	if project == "" || project == "." || project == ".." || project == "worktrees" {
		return ""
	}
	if thread == "" || thread == "." || thread == ".." {
		return ""
	}
	return filepath.Dir(worktrees)
}

// dataRootFromArtifacts is the server data directory when artifactsDir is
// <data>/artifacts/<thread>. Any other layout returns "".
func dataRootFromArtifacts(artifactsDir string) string {
	art := filepath.Clean(strings.TrimSpace(artifactsDir))
	if art == "" || art == "." || !filepath.IsAbs(art) {
		return ""
	}
	parent := filepath.Dir(art)
	if filepath.Base(parent) != "artifacts" {
		return ""
	}
	thread := filepath.Base(art)
	if thread == "" || thread == "." || thread == ".." {
		return ""
	}
	return filepath.Dir(parent)
}

// absPath cleans path the way the tier table cleans tool paths: relative
// joins the workspace, absolute is used as-is. Empty paths and "~" are
// rejected.
func absPath(workspace, path string) (string, bool) {
	path = strings.TrimSpace(path)
	if path == "" || strings.HasPrefix(path, "~") {
		return "", false
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path), true
	}
	workspace = strings.TrimSpace(workspace)
	if workspace == "" {
		return "", false
	}
	return filepath.Clean(filepath.Join(workspace, path)), true
}
