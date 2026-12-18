package agentpolicy

import "testing"

func TestSecretFragmentNamesTheServerSecrets(t *testing.T) {
	cases := []struct{ in, want string }{
		{"cat ~/.ssh/id_rsa", ".ssh"},
		{"cat /data/state.sqlite", "state.sqlite"},
		{"cat /etc/workbench-auth/opencode/auth.json", "/etc/workbench-auth"},
		{"cat /home/app/.local/share/opencode/auth.json", "auth.json"},
		{"cat credentials.json", "credentials.json"},
		{"cat ~/.config/gh/hosts.yml", "hosts.yml"},
		{"cat /data/harness-state/antigravity/.gemini/antigravity-cli/antigravity-oauth-token", "antigravity-oauth-token"},
		{"sqlite3 /data/harness-state/opencode/data/opencode/opencode.db .dump", "opencode.db"},
		{"ls README.md", ""},
	}
	for _, c := range cases {
		if got := SecretFragment(c.in); got != c.want {
			t.Errorf("SecretFragment(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestUnmanagedSharedReadStaysInsideTheDataTrees(t *testing.T) {
	const ws = "/data/worktrees/p_3/t_10"
	yes := []string{
		"/data/projects/infra-repo/README.md",
		"/data/worktrees/p_3",
		"/data/worktrees/p_3/t_10/main.go",
		"../README.md",
		"/data/projects",
		"/data/worktrees",
	}
	no := []string{
		"/data/state.sqlite",
		"/data",
		"/data/projects/infra-repo/auth.json",
		"/data/worktrees/p_3/t_other/.ssh/config",
		"/home/dev/.claude/projects/x",
		"/etc/passwd",
		"~/secret",
		"",
		"../../../state.sqlite",
	}
	for _, p := range yes {
		if !UnmanagedSharedRead("unmanaged", ws, p) {
			t.Errorf("unmanaged %q should be readable", p)
		}
		if UnmanagedSharedRead("standard", ws, p) || UnmanagedSharedRead("managed", ws, p) {
			t.Errorf("%q must stay confined in standard and managed", p)
		}
	}
	for _, p := range no {
		if UnmanagedSharedRead("unmanaged", ws, p) {
			t.Errorf("unmanaged %q should be refused", p)
		}
	}
	// A worktree that is not <data>/worktrees/<project>/<thread> opens nothing.
	if UnmanagedSharedRead("unmanaged", "/work/wb", "/work/projects/x") {
		t.Fatal("a non-server worktree must not gain shared reads")
	}
}

func TestThreadArtifactReadScopesToOwnThreadOnly(t *testing.T) {
	const ws = "/data/worktrees/p_3/t_10"
	yes := []string{
		"/data/artifacts/t_10",
		"/data/artifacts/t_10/previews/preview_vp_123.png",
		"/data/artifacts/t_10/preview/snapshot_tab_1.png",
		"../../../artifacts/t_10/previews/a.png",
	}
	no := []string{
		"/data/artifacts",
		"/data/artifacts/t_other/previews/preview_vp_123.png",
		"/data/artifacts/t_10_extra/previews/a.png",
		"/data/artifacts/t_10/auth.json",
		"/data/artifacts/t_10/../t_other/a.png",
		"/data/state.sqlite",
		"~/secret",
		"",
	}
	for _, p := range yes {
		if !ThreadArtifactRead(ws, p) {
			t.Errorf("ThreadArtifactRead(%q, %q) = false, want true", ws, p)
		}
	}
	for _, p := range no {
		if ThreadArtifactRead(ws, p) {
			t.Errorf("ThreadArtifactRead(%q, %q) = true, want false", ws, p)
		}
	}
	if ThreadArtifactRead("/work/wb", "/work/artifacts/wb/a.png") {
		t.Fatal("non-worktree workspace must not gain ThreadArtifactRead")
	}
}

func TestArtifactDirReadAllowsExplicitThreadArtifactsDir(t *testing.T) {
	const (
		ws  = "/data/projects/hirdforge"
		art = "/data/artifacts/t_root_1"
	)
	if !ArtifactDirRead(art, ws, "/data/artifacts/t_root_1/previews/p.png") {
		t.Fatal("expected thread preview PNG to be readable")
	}
	if ArtifactDirRead(art, ws, "/data/artifacts/t_root_2/previews/p.png") {
		t.Fatal("other thread artifacts must be refused")
	}
	if ArtifactDirRead(art, ws, "/data/artifacts/t_root_1/credentials.json") {
		t.Fatal("secret fragment inside artifacts dir must be refused")
	}
	if ArtifactDirRead("", ws, "/data/artifacts/t_root_1/previews/p.png") {
		t.Fatal("empty artifactsDir must refuse")
	}
}

func TestHarnessMCPReadAllowsAntigravitySchemasOnly(t *testing.T) {
	const (
		ws      = "/data/worktrees/p_3/t_10"
		rootWS  = "/home/dev/workbench"
		rootArt = "/data/artifacts/t_root_1"
	)
	yes := []string{
		"/data/harness-state/antigravity/.gemini/antigravity-cli/mcp/workbench/task.json",
		"/data/harness-state/antigravity/.gemini/antigravity-cli/mcp/workbench/thread_launch.json",
		"/data/harness-state/antigravity/.gemini/antigravity-cli/brain/53becc3b-7317-4aea-8ea5-bb709c9d56d1/mcp/workbench/task.json",
	}
	no := []string{
		"/data/harness-state/antigravity/.gemini/antigravity-cli/antigravity-oauth-token",
		"/data/harness-state/antigravity/.gemini/antigravity-cli/mcp/../antigravity-oauth-token",
		"/data/harness-state/antigravity/.gemini/antigravity-cli/conversations/abc.pb",
		"/data/harness-state/antigravity/.gemini/antigravity-cli/conversation_summaries.db",
		"/data/harness-state/antigravity/.gemini/antigravity-cli/brain/53becc3b/logs/transcript.jsonl",
		"/data/harness-state/antigravity/.gemini/antigravity-cli/mcp/workbench/credentials.json",
		"/data/harness-state/opencode/data/opencode/opencode.db",
		"/data/state.sqlite",
		"/etc/passwd",
		"~/secret",
		"",
	}
	for _, p := range yes {
		if !HarnessMCPRead(ws, "", p) {
			t.Errorf("HarnessMCPRead(worktree, %q) = false, want true", p)
		}
		if !HarnessMCPRead(rootWS, rootArt, p) {
			t.Errorf("HarnessMCPRead(root+art, %q) = false, want true", p)
		}
	}
	for _, p := range no {
		if HarnessMCPRead(ws, "", p) {
			t.Errorf("HarnessMCPRead(worktree, %q) = true, want false", p)
		}
		if HarnessMCPRead(rootWS, rootArt, p) {
			t.Errorf("HarnessMCPRead(root+art, %q) = true, want false", p)
		}
	}
	if HarnessMCPRead("/work/wb", "", "/work/harness-state/antigravity/.gemini/antigravity-cli/mcp/workbench/task.json") {
		t.Fatal("non-server workspace without server artifactsDir must not gain HarnessMCPRead")
	}
}

func TestUnmanagedSharedReadAllowsUserPacksReadOnly(t *testing.T) {
	const (
		ws      = "/data/worktrees/p_3/t_10"
		rootWS  = "/home/dev/workbench"
		rootArt = "/data/artifacts/t_root_1"
		pack    = "/data/packs/iac-squad.workbench-pack.json"
	)
	if !UnmanagedSharedRead("unmanaged", ws, pack) {
		t.Fatalf("unmanaged worktree read of %q should be allowed", pack)
	}
	if !UnmanagedSharedReadWithArtifacts("unmanaged", rootWS, rootArt, pack) {
		t.Fatalf("unmanaged root+artifacts read of %q should be allowed", pack)
	}
	for _, mode := range []string{"standard", "managed"} {
		if UnmanagedSharedRead(mode, ws, pack) || UnmanagedSharedReadWithArtifacts(mode, rootWS, rootArt, pack) {
			t.Fatalf("%s mode must refuse %q", mode, pack)
		}
	}
	if UnmanagedSharedRead("unmanaged", ws, "/data/packs/auth.json") {
		t.Fatal("secret fragment inside packs dir must be refused")
	}
}
