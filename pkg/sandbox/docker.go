package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Sensitive environment variables that must never leak into child
// processes (host or container), regardless of spec.Env contents.
var sensitiveEnvPrefixes = []string{
	"HIRDFORGE_WORKBENCH_TLS_",
	"WORKBENCH_",
	"VAULT_",
}

var sensitiveEnvExact = map[string]bool{
	"WORKBENCH_SECRET_KEY":           true,
	"HIRDFORGE_WORKBENCH_SECRET_KEY": true,
	"GITHUB_TOKEN":                   true,
	"GITLAB_TOKEN":                   true,
	"GITEA_TOKEN":                    true,
	"DOCKER_AUTH_CONFIG":             true,
}

// scrubEnv filters spec.Env: drops malformed entries and any key matching
// the sensitive prefixes above, the exact denylist, or any key ending in
// _VAULT_KEY or _SECRET_KEY (case-insensitive).
func scrubEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		i := strings.Index(kv, "=")
		if i <= 0 {
			continue // malformed KEY=VAL; drop
		}
		key := kv[:i]
		if isSensitiveKey(key) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func isSensitiveKey(key string) bool {
	upper := strings.ToUpper(key)
	if sensitiveEnvExact[upper] {
		return true
	}
	if strings.HasSuffix(upper, "_VAULT_KEY") || strings.HasSuffix(upper, "_SECRET_KEY") {
		return true
	}
	for _, p := range sensitiveEnvPrefixes {
		if strings.HasPrefix(upper, p) {
			return true
		}
	}
	return false
}

// Docker hardening defaults.
const (
	DefaultDockerImage     = "alpine:3.20"
	DefaultDockerUser      = "1000:1000"
	DefaultDockerMemoryMB  = 2048
	DefaultDockerCPUs      = 2
	DefaultDockerPidsLimit = 256
	DefaultDockerNetwork   = "none"
	DefaultDockerTimeout   = 120 * time.Second
	dockerTmpfsWritable    = "rw,nosuid,nodev,size=512m"
	dockerTmpfsReadOnly    = "rw,noexec,nosuid,size=256m"
)

// DockerRunner executes commands inside a hardened, per-user, short-lived
// container. It never mounts the Workbench data dir, the SQLite DB, or the
// Docker socket. DockerBin is injectable for unit testing with a stub.
type DockerRunner struct {
	// DockerBin is the docker CLI path (default "docker").
	DockerBin string
	// Image is the container image (default "alpine:3.20").
	Image string
	// User is the non-root user:gid for the container (default "1000:1000").
	// Root (uid 0) is rejected.
	User string
	// TmpfsWritable enables the Go-build-friendly /tmp tmpfs
	// (rw,nosuid,nodev) instead of the noexec variant.
	TmpfsWritable bool
	// DefaultTimeout applies when spec.Timeout <= 0. Zero means 120s.
	DefaultTimeout time.Duration
}

// Mode implements Runner.
func (d *DockerRunner) Mode() string { return "docker" }

func (d *DockerRunner) dockerBin() string {
	if d.DockerBin != "" {
		return d.DockerBin
	}
	return "docker"
}

func (d *DockerRunner) image() string {
	if d.Image != "" {
		return d.Image
	}
	return DefaultDockerImage
}

func (d *DockerRunner) containerUser() string {
	if d.User != "" {
		return d.User
	}
	return DefaultDockerUser
}

func (d *DockerRunner) timeout(spec ExecSpec) time.Duration {
	if spec.Timeout > 0 {
		return spec.Timeout
	}
	if d.DefaultTimeout > 0 {
		return d.DefaultTimeout
	}
	return DefaultDockerTimeout
}

// HealthCheck implements Runner: docker version round-trip.
func (d *DockerRunner) HealthCheck(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, d.dockerBin(), "version", "--format", "{{.Server.Version}}")
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("sandbox: docker health check failed: %w (%s)", err, out.String())
	}
	return nil
}

// BuildArgs assembles the docker run argument list for spec. It is exported
// so unit tests can assert every hardening flag. All mount paths are
// validated; sensitive env vars are scrubbed; root users are rejected.
func (d *DockerRunner) BuildArgs(spec ExecSpec, containerName string) ([]string, error) {
	user := d.containerUser()
	if user == "" || isRootUser(user) {
		return nil, fmt.Errorf("sandbox: refusing to run container as root (user=%q)", user)
	}
	if spec.WorkDir == "" {
		return nil, errors.New("sandbox: WorkDir is required for docker execution")
	}
	if err := ValidateMountPath(spec.WorkDir); err != nil {
		return nil, err
	}

	network := spec.NetworkMode
	switch network {
	case "", "default":
		network = DefaultDockerNetwork
	case "none", "bridge":
	default:
		return nil, fmt.Errorf("sandbox: invalid network mode %q", spec.NetworkMode)
	}

	memMB := spec.MemoryMB
	if memMB <= 0 {
		memMB = DefaultDockerMemoryMB
	}
	cpus := spec.CPUs
	if cpus <= 0 {
		cpus = DefaultDockerCPUs
	}
	pids := spec.PidsLimit
	if pids <= 0 {
		pids = DefaultDockerPidsLimit
	}
	tmpfs := dockerTmpfsReadOnly
	if d.TmpfsWritable {
		tmpfs = dockerTmpfsWritable
	}

	args := []string{
		"run", "--rm",
		"--name", containerName,
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges:true",
		"--read-only",
		"--tmpfs", "/tmp:" + tmpfs,
		"--user", user,
		"--pids-limit", strconv.Itoa(pids),
		"--memory", fmt.Sprintf("%dm", memMB),
		"--cpus", strconv.FormatFloat(cpus, 'f', -1, 64),
		"--network", network,
	}
	for _, kv := range scrubEnv(spec.Env) {
		args = append(args, "-e", kv)
	}
	// WorkDir is the only read-write workspace mount.
	args = append(args, "-v", spec.WorkDir+":/workspace", "-w", "/workspace")
	for _, m := range spec.ExtraReadMounts {
		if err := ValidateMountPath(m); err != nil {
			return nil, fmt.Errorf("read mount: %w", err)
		}
		args = append(args, "-v", m+":ro")
	}
	for _, m := range spec.ExtraWriteMounts {
		if err := ValidateMountPath(m); err != nil {
			return nil, fmt.Errorf("write mount: %w", err)
		}
		args = append(args, "-v", m+":rw")
	}
	args = append(args, d.image(), "sh", "-c", spec.Command)
	return args, nil
}

func isRootUser(user string) bool {
	uid := user
	if i := strings.Index(user, ":"); i >= 0 {
		uid = user[:i]
	}
	switch uid {
	case "0", "root":
		return true
	}
	return false
}

// NewContainerName returns a deterministic-prefix, random container name:
// wb-exec-<user>-<rand>. The user slug is sanitized to [a-z0-9_-].
func NewContainerName(userID string) string {
	slug := make([]byte, 0, len(userID))
	for i := 0; i < len(userID) && len(slug) < 32; i++ {
		c := userID[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
			slug = append(slug, c)
		case c >= 'A' && c <= 'Z':
			slug = append(slug, c+32)
		default:
			slug = append(slug, '-')
		}
	}
	if len(slug) == 0 {
		slug = []byte("anon")
	}
	var rnd [6]byte
	// crypto/rand failure is essentially impossible; fall back to zeros.
	_, _ = rand.Read(rnd[:])
	return fmt.Sprintf("wb-exec-%s-%s", slug, hex.EncodeToString(rnd[:]))
}

// Run implements Runner. On context cancellation or timeout the container
// is force-removed (docker rm -f) so zombie containers never leak.
func (d *DockerRunner) Run(ctx context.Context, spec ExecSpec) (ExecResult, error) {
	name := NewContainerName(spec.UserID)
	args, err := d.BuildArgs(spec, name)
	if err != nil {
		return ExecResult{}, err
	}

	timeout := d.timeout(spec)
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, d.dockerBin(), args...)
	// If the CLI is killed but stray children keep the pipes open, don't
	// let Wait hang forever.
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr boundedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	start := time.Now()
	runErr := cmd.Run()
	res := ExecResult{
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		Duration: time.Since(start),
	}

	if runErr != nil {
		// Force-remove the container so nothing leaks, then report.
		rm := exec.Command(d.dockerBin(), "rm", "-f", name)
		_ = rm.Run()
		if runCtx.Err() != nil && errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			res.TimedOut = true
			return res, fmt.Errorf("%w after %s", ErrTimedOut, res.Duration)
		}
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
			return res, nil
		}
		return res, fmt.Errorf("sandbox: docker run failed: %w", runErr)
	}
	return res, nil
}
