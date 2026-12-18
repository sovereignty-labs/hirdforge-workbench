package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// serverEnvPrefix is the namespace of the Workbench server's own settings.
const serverEnvPrefix = "HIRDFORGE_WORKBENCH_"

// secretEnvSuffixes mark a server setting as a credential rather than
// configuration: the bearer token, the forge token, the keyring key, the
// inference API key, and anything named the same way later.
var secretEnvSuffixes = []string{"_TOKEN", "_KEY", "_SECRET", "_PASSWORD"}

// tlsEnvPrefix namespaces the server's own TLS material. The whole namespace is
// stripped from child environments, not just the `_KEY` half: a child (a
// Playwright run, a nested workbench-server) that inherited HIRDFORGE_WORKBENCH_TLS_CERT
// without its key is worse off than one with neither — a half-configured cert
// pair breaks it silently.
const tlsEnvPrefix = "HIRDFORGE_WORKBENCH_TLS_"

// canonicalUnixGoBinDirs are fallback Go toolchain bin directories checked on
// Unix when neither PATH nor GOROOT resolves an executable `go` binary (e.g.
// daemon/GUI launches with a minimal PATH).
var canonicalUnixGoBinDirs = []string{
	"/usr/local/go/bin",
	"/opt/homebrew/bin",
	"/opt/homebrew/opt/go/libexec/bin",
	"/usr/local/bin",
}

// scrubbedChildEnv names the exact secret environment variables stripped
// from child environments regardless of namespace: the forge credentials a
// model-written command must not read (or `env` into the transcript). The
// GITHUB_TOKEN passthrough contract is preserved — only these exact names are
// removed.
var scrubbedChildEnv = map[string]bool{
	"GITEA_TOKEN":           true,
	"GITEA_REVIEWERS_TOKEN": true,
}

// ChildEnv is the environment a command run by a tool inherits: the server's
// environment without the server's own credentials and TLS material. A model-
// written command has no business reading the token that authenticates the
// operator to this server, the key that unseals its keychain, or the TLS cert/
// key pair; `env` would print them into the transcript.
//
// Non-secret server settings (data dir, host, port, URLs) stay: scripts that
// operate on a Workbench install read them. Everything outside the
// HIRDFORGE_WORKBENCH_ namespace is passed through untouched — the
// operator's own shell environment is theirs to shape.
func ChildEnv(extra ...string) []string {
	base := os.Environ()
	out := make([]string, 0, len(base)+len(extra))
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		if isServerSecretEnv(name) || isServerTLSEnv(name) || scrubbedChildEnv[name] {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, extra...)
	return ensureGoBinPath(out)
}

func isServerSecretEnv(name string) bool {
	upper := strings.ToUpper(name)
	if !strings.HasPrefix(upper, serverEnvPrefix) {
		return false
	}
	for _, suffix := range secretEnvSuffixes {
		if strings.HasSuffix(upper, suffix) {
			return true
		}
	}
	return false
}

// isServerTLSEnv reports true for anything in the HIRDFORGE_WORKBENCH_TLS_
// namespace (cert, key, or future material), so the pair is stripped whole.
func isServerTLSEnv(name string) bool {
	return strings.HasPrefix(strings.ToUpper(name), tlsEnvPrefix)
}

// goBinDir returns the active Go toolchain's bin directory, or "" if no
// executable `go` binary can be found on disk.
//
// Resolution order:
//  1. `exec.LookPath("go")` so active toolchain managers (`setup-go` toolcache,
//     Homebrew, Windows installers, custom PATHs) win over any stale system install.
//  2. `GOROOT` environment variable (`$GOROOT/bin`).
//  3. Canonical OS install locations (for minimal-PATH daemon/GUI launches).
//  4. Compile-time `runtime.GOROOT()` (`<GOROOT>/bin`) as a last resort.
func goBinDir() string {
	if p, err := exec.LookPath("go"); err == nil {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if dir := filepath.Dir(p); hasGoBinary(dir) {
			return dir
		}
	}

	if goroot := strings.TrimSpace(os.Getenv("GOROOT")); goroot != "" {
		if dir := filepath.Join(goroot, "bin"); hasGoBinary(dir) {
			return filepath.Clean(dir)
		}
	}

	for _, dir := range canonicalGoBinDirs() {
		if hasGoBinary(dir) {
			return filepath.Clean(dir)
		}
	}

	//nolint:staticcheck // Last-resort fallback after PATH, $GOROOT, and canonical dirs.
	if goroot := runtime.GOROOT(); goroot != "" {
		if dir := filepath.Join(goroot, "bin"); hasGoBinary(dir) {
			return filepath.Clean(dir)
		}
	}

	return ""
}

func canonicalGoBinDirs() []string {
	if runtime.GOOS == "windows" {
		var dirs []string
		if pf := os.Getenv("ProgramFiles"); pf != "" {
			dirs = append(dirs, filepath.Join(pf, "Go", "bin"))
		}
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			dirs = append(dirs, filepath.Join(local, "Programs", "Go", "bin"))
		}
		return dirs
	}
	return canonicalUnixGoBinDirs
}

func hasGoBinary(dir string) bool {
	if dir == "" {
		return false
	}
	name := "go"
	if runtime.GOOS == "windows" {
		name = "go.exe"
	}
	info, err := os.Stat(filepath.Join(dir, name))
	if err != nil || info.IsDir() {
		return false
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		return false
	}
	return true
}

// ensureGoBinPath appends the active Go toolchain's bin directory to PATH when
// an executable Go binary is present on disk and its directory is not already
// in PATH. Any other PATH entry keeps its position; a child with no PATH at all
// gets one pointing only at the Go bin (never an empty PATH, which would leave
// `go`, `sh`, and friends unfindable).
func ensureGoBinPath(env []string) []string {
	return ensureGoBinPathDir(env, goBinDir())
}

func ensureGoBinPathDir(env []string, binDir string) []string {
	if binDir == "" {
		return env
	}
	cleanBin := filepath.Clean(binDir)
	pathIdx := -1
	pathKey := "PATH"
	var cur string
	for i, kv := range env {
		name, val, hasEq := strings.Cut(kv, "=")
		if !hasEq {
			continue
		}
		if name == "PATH" || (runtime.GOOS == "windows" && strings.EqualFold(name, "PATH")) {
			pathIdx = i
			pathKey = name
			cur = val
			break
		}
	}
	if pathIdx < 0 {
		return append(env, "PATH="+cleanBin)
	}
	if cur == "" {
		env[pathIdx] = pathKey + "=" + cleanBin
		return env
	}
	for _, p := range filepath.SplitList(cur) {
		if p != "" && samePathEntry(p, cleanBin) {
			return env
		}
	}
	env[pathIdx] = pathKey + "=" + cur + string(os.PathListSeparator) + cleanBin
	return env
}

func samePathEntry(a, b string) bool {
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}
