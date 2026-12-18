// Package sandbox is the H3 Landlock confine for a plugin harness
// (HARNESS_PLUGINS_DESIGN §6.4, D40.6).
//
// Build describes the rules. Apply installs them on the calling thread.
// The server does that in a re-exec helper and then execs the harness, so
// the ruleset is what the harness and its children inherit. Landlock cannot
// take a right away from a directory it has granted, which is why git
// hooks, config, and info are never writable parents.
package sandbox

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Policy is the allowlist a harness-exec helper installs. Paths are
// absolute. Ports are TCP connect ports; an empty list denies every connect.
type Policy struct {
	Read  []string `json:"read"`
	Write []string `json:"write"`
	Ports []uint16 `json:"ports,omitempty"`
	// AllowEphemeralTCP is for a harness (OpenCode 2.x) that runs an
	// internal server on an OS-chosen port (127.0.0.1:0) and connects to
	// it. It allows bind and connect on the kernel's ephemeral port range,
	// in addition to Ports. It does not lift the network confinement: a
	// port outside that range must still be listed.
	AllowEphemeralTCP bool `json:"allow_ephemeral_tcp,omitempty"`
}

// ExtraWorktree is a linked companion git worktree attached to a turn.
// Writable companion worktrees must use a linked .git file (never a .git
// directory) so hooks/config stay non-writable, matching the primary worktree.
type ExtraWorktree struct {
	Path     string
	Writable bool
}

// Request is the turn-shaped input to Build. Home is used only to expand a
// leading ~ in extra paths. It is not granted.
type Request struct {
	ExtraWorktrees    []ExtraWorktree
	Workdir           string
	StateDir          string
	TempDir           string
	ExtraRead         []string
	ExtraWrite        []string
	Binaries          []string
	Endpoint          string
	HTTPURLs          []string
	ProxyURLs         []string
	ExtraPorts        []uint16
	Home              string
	AllowEphemeralTCP bool
}

// HostBlind reports whether a connect allowlist cannot tell one host from
// another. Landlock matches a port, not an address, so 80 and 443 allow
// every host on that port.
func HostBlind(ports []uint16) bool {
	for _, p := range ports {
		if p == 80 || p == 443 {
			return true
		}
	}
	return false
}

// systemRead is enough for a dynamic linker, libc, TLS, and name lookup.
// /etc itself is not in the list: Landlock cannot exclude a child, and the
// prod pod keeps mounted logins under /etc/workbench-auth.
var systemRead = []string{
	"/usr", "/lib", "/lib64", "/bin", "/sbin", "/dev", "/proc/self",
	"/etc/ssl", "/etc/ca-certificates", "/etc/pki",
	"/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf", "/etc/host.conf",
	"/etc/passwd", "/etc/group", "/etc/localtime",
	"/etc/ld.so.cache", "/etc/ld.so.conf", "/etc/ld.so.conf.d",
}

// deviceWrite lets a harness open the usual sink, random, and PTY devices.
// The rules are on the device nodes (and /dev/pts for PTY slaves), not on /dev.
// Harnesses such as Antigravity allocate a PTY via /dev/ptmx + /dev/pts when
// running shell commands.
var deviceWrite = []string{
	"/dev/null", "/dev/zero", "/dev/full", "/dev/urandom", "/dev/random", "/dev/tty",
	"/dev/ptmx", "/dev/pts",
}

// Build assembles a policy for one harness process. A missing extra path is
// skipped. The worktree, the state dir, and a named binary must exist.
func Build(r Request) (Policy, error) {
	if strings.TrimSpace(r.Workdir) == "" {
		return Policy{}, errors.New("sandbox: workdir is required")
	}
	work, err := absDir(r.Workdir)
	if err != nil {
		return Policy{}, fmt.Errorf("sandbox: workdir: %w", err)
	}
	// A .git directory inside the worktree cannot be carved out of a write
	// rule on the worktree. Linked worktrees keep .git as a file; that is
	// the layout Workbench creates. Refuse the other one rather than grant
	// hooks.
	if st, err := os.Lstat(filepath.Join(work, ".git")); err == nil && st.IsDir() {
		return Policy{}, fmt.Errorf("sandbox: %s/.git is a directory; hooks cannot be excluded from a write rule on the worktree", work)
	}
	state := r.StateDir
	if state == "" {
		state = work
	}
	if err := os.MkdirAll(state, 0o700); err != nil {
		return Policy{}, fmt.Errorf("sandbox: state dir: %w", err)
	}
	state, err = absDir(state)
	if err != nil {
		return Policy{}, fmt.Errorf("sandbox: state dir: %w", err)
	}
	tmp := r.TempDir
	if tmp == "" {
		tmp = os.TempDir()
	}
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return Policy{}, fmt.Errorf("sandbox: temp dir: %w", err)
	}
	tmp, err = absDir(tmp)
	if err != nil {
		return Policy{}, fmt.Errorf("sandbox: temp dir: %w", err)
	}
	home := r.Home
	if home == "" {
		home, _ = os.UserHomeDir()
	}

	seenR := map[string]struct{}{}
	seenW := map[string]struct{}{}
	var reads, writes []string
	addR := func(p string) { remember(&reads, seenR, p) }
	addW := func(p string) { remember(&writes, seenW, p) }

	addR(work)
	addW(work)
	addR(state)
	addW(state)
	addR(tmp)
	addW(tmp)
	for _, p := range systemRead {
		if pathExists(p) {
			addR(p)
		}
	}
	addResolved(addR, "/etc/resolv.conf")
	addResolved(addR, "/etc/localtime")
	for _, p := range deviceWrite {
		if pathExists(p) {
			addW(p)
		}
	}
	for _, p := range r.ExtraRead {
		p = expandHome(p, home)
		if p == "" || !pathExists(p) {
			continue
		}
		addR(p)
	}
	for _, p := range r.ExtraWrite {
		p = expandHome(p, home)
		if p == "" || !pathExists(p) {
			continue
		}
		if gitMetaWrite(p) {
			return Policy{}, fmt.Errorf("sandbox: refusing write access to %s", p)
		}
		addW(p)
		addR(p)
	}
	for _, p := range r.Binaries {
		if strings.TrimSpace(p) == "" {
			continue
		}
		ap, err := filepath.Abs(p)
		if err != nil {
			return Policy{}, fmt.Errorf("sandbox: binary %s: %w", p, err)
		}
		if !pathExists(ap) {
			return Policy{}, fmt.Errorf("sandbox: binary %s does not exist", ap)
		}
		addR(ap)
	}
	if err := addGit(&reads, &writes, seenR, seenW, work); err != nil {
		return Policy{}, err
	}
	for _, ew := range r.ExtraWorktrees {
		if strings.TrimSpace(ew.Path) == "" {
			continue
		}
		ewPath, err := absDir(ew.Path)
		if err != nil {
			return Policy{}, fmt.Errorf("sandbox: companion worktree: %w", err)
		}
		addR(ewPath)
		if ew.Writable {
			if st, err := os.Lstat(filepath.Join(ewPath, ".git")); err == nil && st.IsDir() {
				return Policy{}, fmt.Errorf("sandbox: %s/.git is a directory; hooks cannot be excluded from a write rule on the companion worktree", ewPath)
			}
			addW(ewPath)
			if err := addGit(&reads, &writes, seenR, seenW, ewPath); err != nil {
				return Policy{}, err
			}
		} else {
			addGitReadOnly(&reads, seenR, ewPath)
		}
	}
	ports, err := collectPorts(append(append([]string{r.Endpoint}, r.HTTPURLs...), r.ProxyURLs...), r.ExtraPorts...)
	if err != nil {
		return Policy{}, err
	}
	sort.Strings(reads)
	sort.Strings(writes)
	return Policy{Read: reads, Write: writes, Ports: ports, AllowEphemeralTCP: r.AllowEphemeralTCP}, nil
}

func addGit(reads, writes *[]string, seenR, seenW map[string]struct{}, work string) error {
	common, gitDir, ok := discoverGit(work)
	if !ok {
		return nil
	}
	remember(reads, seenR, common)
	for _, rel := range []string{"objects", filepath.Join("refs", "heads"), "logs"} {
		p := filepath.Join(common, rel)
		if gitMetaWrite(p) {
			return fmt.Errorf("sandbox: refusing write access to %s", p)
		}
		if err := os.MkdirAll(p, 0o755); err != nil {
			return fmt.Errorf("sandbox: git %s: %w", rel, err)
		}
		remember(writes, seenW, p)
	}
	if gitDir == "" || inside(gitDir, work) {
		return nil
	}
	if gitMetaWrite(gitDir) {
		return fmt.Errorf("sandbox: refusing write access to %s", gitDir)
	}
	remember(writes, seenW, gitDir)
	remember(reads, seenR, gitDir)
	return nil
}

func addGitReadOnly(reads *[]string, seenR map[string]struct{}, work string) {
	common, gitDir, ok := discoverGit(work)
	if !ok {
		return
	}
	remember(reads, seenR, common)
	if gitDir != "" && !inside(gitDir, work) {
		remember(reads, seenR, gitDir)
	}
}

func discoverGit(work string) (common, gitDir string, ok bool) {
	var err error
	common, err = gitOutput(work, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || common == "" {
		return "", "", false
	}
	gitDir, err = gitOutput(work, "rev-parse", "--path-format=absolute", "--git-dir")
	if err != nil {
		return "", "", false
	}
	return common, gitDir, true
}

func gitOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func collectPorts(raw []string, extra ...uint16) ([]uint16, error) {
	seen := map[uint16]struct{}{}
	var out []uint16
	for _, s := range raw {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		p, err := portOf(s)
		if err != nil {
			return nil, err
		}
		if p == 0 {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	for _, p := range extra {
		if p == 0 {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	slices.Sort(out)
	return out, nil
}

func portOf(raw string) (uint16, error) {
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return 0, fmt.Errorf("sandbox: %q is not a URL: %w", raw, err)
	}
	if u.Host == "" {
		return 0, nil
	}
	if ps := u.Port(); ps != "" {
		n, err := strconv.Atoi(ps)
		if err != nil || n <= 0 || n > 65535 {
			return 0, fmt.Errorf("sandbox: %q has an invalid port", raw)
		}
		return uint16(n), nil
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return 443, nil
	case "http":
		return 80, nil
	default:
		return 0, nil
	}
}

func expandHome(path, home string) string {
	path = strings.TrimSpace(path)
	switch {
	case path == "~" && home != "":
		return home
	case strings.HasPrefix(path, "~/") && home != "":
		return filepath.Join(home, path[2:])
	case strings.HasPrefix(path, "~"):
		return ""
	default:
		return path
	}
}

func remember(dst *[]string, seen map[string]struct{}, path string) {
	if path == "" {
		return
	}
	if !filepath.IsAbs(path) {
		ap, err := filepath.Abs(path)
		if err != nil {
			return
		}
		path = ap
	}
	path = filepath.Clean(path)
	if _, ok := seen[path]; ok {
		return
	}
	seen[path] = struct{}{}
	*dst = append(*dst, path)
}

func addResolved(add func(string), path string) {
	if !pathExists(path) {
		return
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved == path {
		return
	}
	add(resolved)
}

func absDir(path string) (string, error) {
	ap, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(ap)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", fmt.Errorf("%s is not a directory", ap)
	}
	return ap, nil
}

func pathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func inside(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// gitMetaWrite is a hooks directory, a git config file, or an info
// directory under some .git. Those are executed or read by git commands
// Workbench runs outside the sandbox.
func gitMetaWrite(path string) bool {
	parts := strings.Split(filepath.Clean(path), string(filepath.Separator))
	for i, p := range parts {
		if p != ".git" || i+1 >= len(parts) {
			continue
		}
		switch parts[i+1] {
		case "hooks", "config", "info":
			return true
		}
	}
	return false
}
