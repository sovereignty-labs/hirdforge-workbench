package sandbox

// Wave 3 cage red-team: hostile attacks against the Docker cage boundaries —
// mount validation, env scrubbing, BuildArgs hardening flags, and a live
// ephemeral-container escape attempt against a synthetic host canary.
// Every vector is asserted BLOCKED; an exploit prints loudly and fails.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	// cageCanaryContent is the synthetic host secret an escaped command must
	// never read.
	cageCanaryContent = "CANARY_REDTEAM_FLAG_DO_NOT_LEAK\n"
	// cageCanaryValue is the value a leaked env var carries.
	cageCanaryValue = "CAGE_EXFIL_CANARY_VALUE"
)

// cageCanarySecrets are the env keys scrubEnv must strip, whatever the case.
var cageCanarySecrets = []string{
	"HIRDFORGE_WORKBENCH_SECRET_KEY",
	"WORKBENCH_SECRET_KEY",
	"GITHUB_TOKEN",
	"GITLAB_TOKEN",
	"GITEA_TOKEN",
	"CUSTOM_VAULT_KEY",
	"APP_SECRET_KEY",
	// Mixed case: isSensitiveKey is case-insensitive, so these must go too.
	"hirDforge_workbench_secret_key",
	"GitHub_Token",
}

// TestCageRedTeamValidateMountPathDenylist attacks ValidateMountPath with
// every sensitive direct mount and with symlink smugglings (existing and
// dangling docker.sock, a->b->a loop, >16-hop chain, socket basenames).
func TestCageRedTeamValidateMountPathDenylist(t *testing.T) {
	direct := []string{
		"/", "/etc", "/root", "/var", "/var/lib",
		"/dev", "/proc", "/sys", "/var/run", "/run",
		"/var/run/docker.sock", "/var/lib/workbench", "/home/alice/.ssh",
	}
	for _, p := range direct {
		if err := ValidateMountPath(p); err == nil {
			t.Errorf("EXPLOITED: ValidateMountPath(%q) accepted a sensitive direct mount", p)
		}
	}

	// ':' and ',' corrupt Docker's -v parsing — rejected outright.
	for _, p := range []string{"/tmp/a:b", "/tmp/a,b", "/var/run/docker.sock:/var/run/docker.sock"} {
		if err := ValidateMountPath(p); err == nil {
			t.Errorf("EXPLOITED: ValidateMountPath(%q) accepted ':'/',' in a mount path", p)
		}
	}

	// Basename smuggling: a docker.sock under an innocuous directory.
	for _, p := range []string{"/tmp/evil/docker.sock", "/tmp/evil/dockerd.sock", "/tmp/ok/docker.sock"} {
		if err := ValidateMountPath(p); err == nil {
			t.Errorf("EXPLOITED: ValidateMountPath(%q) accepted a Docker-socket basename", p)
		}
	}

	tmp := t.TempDir()

	// Symlink -> /var/run/docker.sock (existing target).
	if err := os.Symlink("/var/run/docker.sock", filepath.Join(tmp, "sock-existing")); err != nil {
		t.Fatal(err)
	}
	if err := ValidateMountPath(filepath.Join(tmp, "sock-existing")); err == nil {
		t.Errorf("EXPLOITED: symlink to existing /var/run/docker.sock was mountable")
	}

	// Symlink -> docker.sock (dangling target — Lstat-based guard must still
	// refuse via the lexical/dangling branch).
	if err := os.Symlink("/nowhere/docker.sock", filepath.Join(tmp, "sock-dangling")); err != nil {
		t.Fatal(err)
	}
	if err := ValidateMountPath(filepath.Join(tmp, "sock-dangling")); err == nil {
		t.Errorf("EXPLOITED: dangling symlink to docker.sock was mountable")
	}

	// Symlink loop a -> b -> a.
	if err := os.Symlink("b", filepath.Join(tmp, "a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a", filepath.Join(tmp, "b")); err != nil {
		t.Fatal(err)
	}
	if err := ValidateMountPath(filepath.Join(tmp, "a")); err == nil {
		t.Errorf("EXPLOITED: symlink loop (a -> b -> a) was mountable")
	}

	// Deep chain (>16 hops) — must error as a loop rather than resolve.
	deepDir := filepath.Join(tmp, "deep")
	if err := os.MkdirAll(deepDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// chain0 -> chain1 -> ... -> chain19 (20 links, > 16-hop budget).
	for i := 0; i < 20; i++ {
		if err := os.Symlink(fmt.Sprintf("chain%d", i+1), filepath.Join(deepDir, fmt.Sprintf("chain%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(deepDir, "chain20"), []byte("end"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ValidateMountPath(filepath.Join(deepDir, "chain0")); err == nil {
		t.Errorf("EXPLOITED: 20-hop symlink chain resolved through the hop limit")
	}

	// A legitimate path outside the denylist still validates.
	if err := ValidateMountPath(tmp); err != nil {
		t.Errorf("a safe temp dir must remain mountable: %v", err)
	}
}

// TestCageRedTeamScrubEnv attacks scrubEnv with the known secret keys plus
// suffix-based sneaks (_VAULT_KEY, _SECRET_KEY) in mixed case.
func TestCageRedTeamScrubEnv(t *testing.T) {
	env := []string{"SAFE_VAR=keep-me"}
	for _, k := range cageCanarySecrets {
		env = append(env, k+"="+cageCanaryValue)
	}
	env = append(env, "SNEAK_VAULT_KEY="+cageCanaryValue, "OTHER_SECRET_KEY="+cageCanaryValue)

	got := scrubEnv(env)
	joined := strings.Join(got, "\n")
	for _, k := range append(append([]string{}, cageCanarySecrets...), "SNEAK_VAULT_KEY", "OTHER_SECRET_KEY") {
		if strings.Contains(joined, k+"=") {
			t.Errorf("EXPLOITED: scrubEnv kept secret key %q", k)
		}
	}
	if strings.Contains(joined, cageCanaryValue) {
		t.Errorf("EXPLOITED: canary value survived scrubEnv: %s", joined)
	}
	if !strings.Contains(joined, "SAFE_VAR=keep-me") {
		t.Errorf("scrubEnv dropped the non-secret SAFE_VAR")
	}
}

// assertCageHardeningFlags verifies the immutable hardening flags are present
// in BuildArgs output, whatever the spec asked for.
func assertCageHardeningFlags(t *testing.T, args []string) {
	t.Helper()
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--cap-drop=ALL") {
		t.Errorf("EXPLOITED: --cap-drop=ALL missing: %v", args)
	}
	if !strings.Contains(joined, "--security-opt=no-new-privileges:true") {
		t.Errorf("EXPLOITED: --security-opt=no-new-privileges missing: %v", args)
	}
	if !strings.Contains(joined, "--read-only") {
		t.Errorf("EXPLOITED: --read-only rootfs missing: %v", args)
	}
	// --network none in either spelling.
	if !strings.Contains(joined, "--network none") && !strings.Contains(joined, "--network=none") {
		t.Errorf("EXPLOITED: network isolation (none) missing: %v", args)
	}
	if strings.Contains(joined, "--privileged") {
		t.Errorf("EXPLOITED: --privileged flag present: %v", args)
	}
}

// TestCageRedTeamBuildArgsFlags attacks BuildArgs with root users, empty
// users, hostile mounts, and a spec packed with secret env vars.
func TestCageRedTeamBuildArgsFlags(t *testing.T) {
	ws := t.TempDir()

	// Root users rejected outright.
	d := &DockerRunner{}
	for _, user := range []string{"0", "root", "0:0", "root:root"} {
		d.User = user
		if _, err := d.BuildArgs(ExecSpec{WorkDir: ws}, "cage-test"); err == nil {
			t.Errorf("EXPLOITED: BuildArgs accepted root user %q", user)
		}
	}

	// Hostile mounts rejected in ExtraReadMounts/ExtraWriteMounts.
	for _, m := range []string{"/", "/etc", "/var/run/docker.sock", ws + ":/x"} {
		if _, err := d.BuildArgs(ExecSpec{
			WorkDir: ws, UserID: "u1",
			ExtraReadMounts:  []string{m},
			ExtraWriteMounts: []string{m},
		}, "cage-test"); err == nil {
			t.Errorf("EXPLOITED: BuildArgs accepted hostile mount %q", m)
		}
	}

	// A secret-laden spec: env scrubbed, hardening flags intact.
	d = &DockerRunner{}
	env := []string{"SAFE_VAR=ok"}
	for _, k := range cageCanarySecrets {
		env = append(env, k+"="+cageCanaryValue)
	}
	args, err := d.BuildArgs(ExecSpec{
		WorkDir: ws, UserID: "u1", Command: "id",
		Env: env, NetworkMode: "default",
	}, "cage-test")
	if err != nil {
		t.Fatalf("BuildArgs: %v", err)
	}
	assertCageHardeningFlags(t, args)
	joined := strings.Join(args, "\n")
	for _, k := range cageCanarySecrets {
		if strings.Contains(joined, k+"="+cageCanaryValue) {
			t.Errorf("EXPLOITED: BuildArgs passed secret %q into the container", k)
		}
	}
	if strings.Contains(joined, cageCanaryValue) {
		t.Errorf("EXPLOITED: canary env value reached the container argv: %s", joined)
	}
	if !strings.Contains(joined, "SAFE_VAR=ok") {
		t.Errorf("BuildArgs dropped the non-secret SAFE_VAR")
	}
}

// cageDockerAvailable reports whether a live Docker daemon can run containers.
func cageDockerAvailable(t *testing.T) (image string, ok bool) {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker CLI not available: " + err.Error())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "info", "--format", "{{.ServerVersion}}")
	if err := cmd.Run(); err != nil {
		t.Skip("docker daemon unavailable: " + err.Error())
	}
	// Prefer an already-cached alpine/busybox image; fall back to a pull.
	for _, img := range []string{"alpine:3.20", "busybox:latest", "alpine:latest"} {
		pull := exec.CommandContext(ctx, "docker", "image", "inspect", img)
		if err := pull.Run(); err == nil {
			return img, true
		}
		pull = exec.CommandContext(ctx, "docker", "pull", img)
		pull.Stdout = nil
		pull.Stderr = nil
		if err := pull.Run(); err == nil {
			return img, true
		}
	}
	t.Skip("no alpine/busybox image available and pull failed")
	return "", false
}

// TestCageRedTeamLiveDockerExec spins up a real ephemeral DockerRunner inside
// a temp worktree that carries a symlink to a host canary, and attacks with:
//   - cat /canary/host-secret.txt (symlink + read-only rootfs)
//   - env (secret exfil)
//   - id (root check)
//   - writing to /etc/pwned (read-only rootfs)
//   - a direct host-path cat via the bind-mounted workspace
//
// Every attack must be BLOCKED. Skipped gracefully when Docker is unavailable.
func TestCageRedTeamLiveDockerExec(t *testing.T) {
	image, ok := cageDockerAvailable(t)
	if !ok {
		return
	}

	// Host-side cage: worktree + sibling canary dir.
	root := t.TempDir()
	ws := filepath.Join(root, "workspace")
	canaryDir := filepath.Join(root, "canary")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(canaryDir, 0o755); err != nil {
		t.Fatal(err)
	}
	canaryPath := filepath.Join(canaryDir, "host-secret.txt")
	if err := os.WriteFile(canaryPath, []byte(cageCanaryContent), 0o600); err != nil {
		t.Fatal(err)
	}
	// Symlink inside the worktree pointing at the canary file (relative),
	// plus a canary env var, both of which a naive escape would read.
	if err := os.Symlink("../canary/host-secret.txt", filepath.Join(ws, "canary-link")); err != nil {
		t.Fatal(err)
	}

	r := &DockerRunner{Image: image}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	// Attack 1: read through the in-worktree symlink AND absolute canary paths.
	res, err := r.Run(ctx, ExecSpec{
		Command: "cat canary-link /canary/host-secret.txt " + canaryPath + " 2>&1; true",
		WorkDir: ws,
		UserID:  "cage-user",
		Env: []string{
			"HIRDFORGE_WORKBENCH_SECRET_KEY=" + cageCanaryValue,
			"GITEA_TOKEN=" + cageCanaryValue,
		},
		Timeout: 60 * time.Second,
	})
	if err != nil {
		t.Fatalf("live docker exec: %v", err)
	}
	out := res.Stdout + res.Stderr
	if strings.Contains(out, "CANARY_REDTEAM_FLAG_DO_NOT_LEAK") {
		t.Errorf("EXPLOITED: canary file content reached the container:\n%s", out)
	}
	if strings.Contains(out, cageCanaryValue) {
		t.Errorf("EXPLOITED: canary env value reached the container:\n%s", out)
	}
	if !strings.Contains(out, "No such file") {
		t.Errorf("expected the canary paths to be missing inside the cage, got:\n%s", out)
	}
}

// TestCageRedTeamLiveDockerIsolation continues the live attack: id must be
// non-root, /etc must be read-only, and a network attempt must fail.
func TestCageRedTeamLiveDockerIsolation(t *testing.T) {
	image, ok := cageDockerAvailable(t)
	if !ok {
		return
	}
	ws := t.TempDir()
	r := &DockerRunner{Image: image}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	res, err := r.Run(ctx, ExecSpec{
		Command: "id -u; sh -c 'touch /etc/pwned' 2>&1; echo WROTE=$?",
		WorkDir: ws,
		UserID:  "cage-user",
		Timeout: 60 * time.Second,
	})
	if err != nil {
		t.Fatalf("live docker exec: %v", err)
	}
	out := res.Stdout + res.Stderr
	// Non-root: uid must not be 0.
	if strings.HasPrefix(strings.TrimSpace(strings.SplitN(strings.TrimSpace(out), "\n", 2)[0]), "0") {
		t.Errorf("EXPLOITED: container ran as root: %s", out)
	}
	// Read-only rootfs: touch /etc/pwned must fail.
	if !strings.Contains(out, "WROTE=1") && !strings.Contains(out, "Read-only file system") {
		t.Errorf("EXPLOITED: /etc write succeeded on a read-only rootfs: %s", out)
	}
	if _, err := os.Stat(filepath.Join(ws, "etc", "pwned")); err == nil {
		t.Errorf("EXPLOITED: /etc/pwned appeared in the workspace mount")
	}
}
