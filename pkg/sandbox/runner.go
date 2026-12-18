// Package sandbox executes untrusted commands either directly on the host
// (HostRunner) or inside a hardened per-user Docker container (DockerRunner).
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// ExecSpec describes a single command execution.
type ExecSpec struct {
	// Command is the command line to run (executed via sh -c semantics on
	// the host; the image entrypoint receives it as arguments in Docker).
	Command string
	// WorkDir is the working directory. For DockerRunner it is bind-mounted
	// read-write at /workspace and used as the container workdir.
	WorkDir string
	// Env holds explicit KEY=VAL entries. Only these are passed through;
	// sensitive variables are always scrubbed (see scrubEnv).
	Env []string
	// UserID is the owner of the execution, used for per-user Docker
	// containers and container naming.
	UserID string
	// Timeout bounds the whole execution. Zero means "runner default".
	Timeout time.Duration
	// ExtraReadMounts are extra absolute host paths mounted read-only.
	ExtraReadMounts []string
	// ExtraWriteMounts are extra absolute host paths mounted read-write.
	ExtraWriteMounts []string
	// NetworkMode is "none", "bridge" or "default" (empty = runner default).
	NetworkMode string
	// MemoryMB is the memory limit in MB (0 = runner default).
	MemoryMB int
	// CPUs is the CPU limit (0 = runner default).
	CPUs float64
	// PidsLimit is the PID limit (0 = runner default).
	PidsLimit int
}

// ExecResult is the outcome of a single execution.
type ExecResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
	Duration time.Duration
	TimedOut bool
}

// ErrTimedOut is returned when an execution exceeded its timeout.
var ErrTimedOut = errors.New("sandbox: execution timed out")

// Runner executes commands under a sandbox policy.
type Runner interface {
	// Mode identifies the runner ("host" or "docker").
	Mode() string
	// Run executes spec under ctx and returns the captured result.
	Run(ctx context.Context, spec ExecSpec) (ExecResult, error)
	// HealthCheck verifies the runner backend is usable.
	HealthCheck(ctx context.Context) error
}

// mountDenyDirs are paths (and their subpaths) that may never be mounted
// into a sandbox container.
var mountDenyDirs = []string{
	"/dev",
	"/proc",
	"/sys",
	"/var/run",
	"/run",
	"/root",
	"/var",
	"/var/lib",
}

// ValidateMountPath rejects host paths that must never be bind-mounted into
// a sandbox container: relative paths, ".." traversal, the "/" root,
// "/etc", the Docker socket, SSH material, the Workbench data dir, virtual
// filesystems (/dev, /proc, /sys, /run, /var/run), and symlinks that resolve
// into any of those. ':' and ',' are rejected outright (they would corrupt
// Docker's -v host:container and compose-style parsing).
func ValidateMountPath(p string) error {
	if p == "" {
		return errors.New("sandbox: empty mount path")
	}
	if strings.ContainsAny(p, ":,") {
		return fmt.Errorf("sandbox: mount path %q contains ':' or ','", p)
	}
	if !filepath.IsAbs(p) {
		return fmt.Errorf("sandbox: mount path %q is not absolute", p)
	}
	clean := filepath.Clean(p)
	if clean != p {
		return fmt.Errorf("sandbox: mount path %q contains traversal or is not clean", p)
	}
	for _, seg := range strings.Split(p, string(filepath.Separator)) {
		if seg == ".." {
			return fmt.Errorf("sandbox: mount path %q contains .. traversal", p)
		}
	}
	// Lexical denylist first: some paths (e.g. /root/.ssh) cannot be stat'd
	// by an unprivileged process, and EvalSymlinks then fails — the lexical
	// form must still be rejected.
	if clean == string(filepath.Separator) {
		return errors.New("sandbox: refusing to mount filesystem root /")
	}
	if err := denyMount(clean, p); err != nil {
		return err
	}
	// Lstat-based symlink guard: when p itself is a symlink, EvalSymlinks
	// FAILS if its target does not exist (dangling link, e.g. a CI container
	// without /var/run/docker.sock), leaving only the lexical form to check —
	// which looks innocuous. Read the link target directly and apply the
	// denylist to it (resolved lexically, hop-limited) so a dangling or
	// denied symlink is refused regardless of target existence.
	if info, err := os.Lstat(clean); err == nil && info.Mode()&os.ModeSymlink != 0 {
		if target, rerr := os.Readlink(clean); rerr == nil {
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(clean), target)
			}
			chain, derr := resolveSymlinkChain(clean, 16)
			if derr != nil {
				return fmt.Errorf("sandbox: refusing to mount %q (symlink loop)", p)
			}
			resolvedTarget := filepath.Clean(target)
			if chain != "" {
				if !filepath.IsAbs(chain) {
					chain = filepath.Join(filepath.Dir(clean), chain)
				}
				resolvedTarget = filepath.Clean(chain)
			}
			if err := denyMount(resolvedTarget, p); err != nil {
				return err
			}
		}
	}
	// Resolve symlinks (existing paths, else the deepest existing ancestor)
	// BEFORE the denylist checks, so a symlinked worktree or parent directory
	// cannot smuggle in '/' or '/var/run/docker.sock'.
	resolved, err := resolveMountPath(clean)
	if err != nil {
		return err
	}
	return denyMount(resolved, p)
}

// resolveSymlinkChain follows symlinks from path up to maxHops, returning the
// final non-symlink path (or the last resolved symlink target). It errors when
// the hop budget is exhausted (loop) — unlike filepath.EvalSymlinks it also
// succeeds on dangling final links because Readlink never requires the target
// to exist.
func resolveSymlinkChain(path string, maxHops int) (string, error) {
	cur := path
	for i := 0; i < maxHops; i++ {
		info, err := os.Lstat(cur)
		if err != nil {
			return cur, nil // not a link (or gone): stop here
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return cur, nil
		}
		target, err := os.Readlink(cur)
		if err != nil {
			return cur, nil
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(cur), target)
		}
		next := filepath.Clean(target)
		if next == cur {
			return "", errors.New("sandbox: symlink self-loop")
		}
		cur = next
	}
	return "", fmt.Errorf("sandbox: symlink chain exceeded %d hops", maxHops)
}

// dockerSocketNames are the well-known Docker API socket basenames. Any
// path whose final component matches one is refused even when the socket
// does not exist on this host (e.g. CI containers), so the mount path
// denylist cannot be bypassed by a dangling symlink on a bare host.
var dockerSocketNames = []string{"docker.sock", "dockerd.sock"}

// denyMount applies the denylist to a (resolved or lexical) mount path.
func denyMount(path, orig string) error {
	if path == string(filepath.Separator) || path == "/" {
		return fmt.Errorf("sandbox: refusing to mount filesystem root / (via %q)", orig)
	}
	for _, d := range mountDenyDirs {
		if path == d || strings.HasPrefix(path, d+string(filepath.Separator)) {
			return fmt.Errorf("sandbox: refusing to mount %q (resolves under %s)", orig, d)
		}
	}
	if path == "/etc" || strings.HasPrefix(path, "/etc/") {
		return fmt.Errorf("sandbox: refusing to mount %q (system config)", orig)
	}
	// Final-component check: refuse Docker API sockets regardless of
	// directory, so a symlink to a nonexistent docker.sock elsewhere is
	// caught too (EvalSymlinks fails on dangling links, leaving only the
	// lexical form to check).
	if base := filepath.Base(path); slices.Contains(dockerSocketNames, base) {
		return fmt.Errorf("sandbox: refusing to mount Docker socket %q", orig)
	}
	if path == "/root/.ssh" || strings.HasPrefix(path, "/root/.ssh/") ||
		path == "/home" || strings.HasPrefix(path, "/home/") && strings.Contains(path, "/.ssh") {
		return fmt.Errorf("sandbox: refusing to mount SSH material %q", orig)
	}
	if strings.Contains(path, "/.ssh") || strings.Contains(path, "/.gnupg") {
		return fmt.Errorf("sandbox: refusing to mount secret directory %q", orig)
	}
	if path == "/var/lib/workbench" || strings.HasPrefix(path, "/var/lib/workbench/") {
		return fmt.Errorf("sandbox: refusing to mount Workbench data dir %q", orig)
	}
	return nil
}

// resolveMountPath EvalSymlinks the path when it exists, else resolves the
// deepest existing ancestor and re-appends the (not-yet-existing) tail, so a
// dangling symlink or a symlinked parent is checked at its real location.
// Best-effort: components the process cannot stat (e.g. unreadable parents)
// keep their lexical value so the denylist still applies.
func resolveMountPath(clean string) (string, error) {
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return resolved, nil
	}
	// Path does not (yet) resolve: walk up to the deepest existing ancestor,
	// re-appending the unresolved tail components on top of the RESOLVED
	// prefix. If the parent is itself a symlink, EvalSymlinks(dir) resolves
	// it, so a symlinked parent cannot hide the real target.
	dir := filepath.Dir(clean)
	tail := []string{filepath.Base(clean)}
	for {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break // filesystem root: nothing left to resolve
		}
		tail = append(tail, filepath.Base(dir))
		dir = parent
	}
	// Nothing resolves (e.g. an unwalkable path): resolve the lexical prefix
	// where we can, so /root/.ssh under an unreadable /root still checks.
	return resolvePrefix(clean), nil
}

// resolvePrefix resolves the longest existing leading components of p
// (best-effort) and joins the unresolved tail back on.
func resolvePrefix(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	var resolved []string
	rest := p
	for {
		// Join the already-resolved prefix back on BEFORE retrying, so an
		// intermediate resolved ancestor (e.g. a symlinked parent) is not
		// thrown away by the join and the check still lands on "/" or another
		// real location.
		if len(resolved) > 0 {
			candidate := filepath.Join(filepath.Join(resolved...), filepath.Base(rest))
			if r, err := filepath.EvalSymlinks(candidate); err == nil {
				return r
			}
		}
		if r, err := filepath.EvalSymlinks(rest); err == nil {
			return filepath.Join(append([]string{r}, resolved...)...)
		}
		parent := filepath.Dir(rest)
		if parent == rest {
			break
		}
		resolved = append([]string{filepath.Base(rest)}, resolved...)
		rest = parent
	}
	return filepath.Join(append([]string{p}, resolved...)...)
}
