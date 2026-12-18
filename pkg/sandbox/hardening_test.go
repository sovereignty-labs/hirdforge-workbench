package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// --- P1-7: symlink and virtual-fs denylist ---------------------------------------

func TestValidateMountPathSymlinkEscape(t *testing.T) {
	dir := t.TempDir()
	// A symlink inside the worktree pointing at '/' — mounting it must be
	// refused because it RESOLVES to the root.
	link := filepath.Join(dir, "root-link")
	if err := os.Symlink("/", link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := ValidateMountPath(link); err == nil {
		t.Fatalf("symlink to / accepted: %q", link)
	}
	// A symlink pointing at the Docker socket.
	sock := filepath.Join(dir, "docker-sock")
	if err := os.Symlink("/var/run/docker.sock", sock); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := ValidateMountPath(sock); err == nil {
		t.Fatalf("symlink to docker.sock accepted: %q", sock)
	}
	// A symlinked parent directory that resolves under /proc.
	procParent := filepath.Join(dir, "proc-dir")
	if err := os.Mkdir(procParent, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/proc", filepath.Join(procParent, "inner")); err != nil {
		t.Fatal(err)
	}
	if err := ValidateMountPath(filepath.Join(procParent, "inner")); err == nil {
		t.Fatal("symlink resolving under /proc accepted")
	}
	// Ordinary paths still validate.
	ok := filepath.Join(dir, "workspace")
	if err := os.Mkdir(ok, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ValidateMountPath(ok); err != nil {
		t.Fatalf("ordinary dir rejected: %v", err)
	}
}

func TestValidateMountPathDenyDirs(t *testing.T) {
	for _, bad := range []string{
		"/dev", "/dev/null/x",
		"/proc", "/proc/1/root",
		"/sys", "/sys/kernel",
		"/run", "/run/x",
		"/var/run", "/var/run/docker.sock",
	} {
		if err := ValidateMountPath(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestValidateMountPathColonComma(t *testing.T) {
	for _, bad := range []string{
		"/tmp/a:b",
		"/tmp/a,b",
		"/var/lib/workbench:x",
	} {
		if err := ValidateMountPath(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

// --- P1-8: scrubEnv expanded denylist --------------------------------------------

func TestScrubEnvExpandedDenylist(t *testing.T) {
	env := []string{
		"HIRDFORGE_WORKBENCH_SECRET_KEY=synthetic-value-not-a-real-key",
		"WORKBENCH_SECRET_KEY=synthetic",
		"GITHUB_TOKEN=synthetic",
		"GITLAB_TOKEN=synthetic",
		"GITEA_TOKEN=synthetic",
		"MY_VAULT_KEY=synthetic",
		"OTHER_SECRET_KEY=synthetic",
		"SOME_LOWER_SECRET_KEY=synthetic",
		"SAFE_VAR=ok",
		"HOME=/tmp/sandbox-home",
		"malformed-no-equals",
	}
	out := scrubEnv(env)
	joined := strings.Join(out, "|")
	for _, must := range []string{"SAFE_VAR=ok", "HOME=/tmp/sandbox-home"} {
		if !strings.Contains(joined, must) {
			t.Fatalf("scrubEnv dropped safe entry %q: %v", must, out)
		}
	}
	for _, leak := range []string{"SECRET_KEY", "TOKEN", "VAULT_KEY"} {
		if strings.Contains(joined, leak) {
			t.Fatalf("scrubEnv leaked %q: %v", leak, out)
		}
	}
	if strings.Contains(joined, "malformed") {
		t.Fatalf("scrubEnv kept malformed entry: %v", out)
	}
}
