// Package hostexec holds the validation, redaction, buffering and wire types
// shared by workbench-server (D56 host_exec) and workbench-opsd (D57). The
// server's checks are a convenience; opsd re-runs them and is authoritative.
// Stdlib only.
package hostexec

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	DefaultTimeout = 120 * time.Second
	MinTimeout     = 1 * time.Second
	MaxTimeout     = 600 * time.Second
	MaxOutputBytes = 64 * 1024 // per stream
	MaxSecretEnv   = 8

	MaxCommandBytes     = 16384
	MaxSecretValueBytes = 64 * 1024

	RunAsKit  = "kit"
	RunAsRoot = "root"
)

var envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ForbiddenEnvVars is the D56 list of names secretEnv may never bind.
var ForbiddenEnvVars = map[string]bool{
	"PATH":                  true,
	"LD_PRELOAD":            true,
	"LD_LIBRARY_PATH":       true,
	"LD_AUDIT":              true,
	"LD_DEBUG":              true,
	"LD_ORIGIN_PATH":        true,
	"BASH_ENV":              true,
	"ENV":                   true,
	"IFS":                   true,
	"SHELLOPTS":             true,
	"BASHOPTS":              true,
	"PS4":                   true,
	"PROMPT_COMMAND":        true,
	"PYTHONPATH":            true,
	"PYTHONSTARTUP":         true,
	"NODE_OPTIONS":          true,
	"GODEBUG":               true,
	"DYLD_INSERT_LIBRARIES": true,
	"DYLD_LIBRARY_PATH":     true,
	"HOME":                  true,
}

// ElevatedExtraForbiddenEnvVars are additionally forbidden for elevated
// requests (D57 §3.1): opsd sets these itself.
var ElevatedExtraForbiddenEnvVars = map[string]bool{
	"USER":    true,
	"LOGNAME": true,
	"SHELL":   true,
}

// BlockedFragments are Workbench internal state & secret paths host_exec must
// never touch, even with operator approval (D56).
var BlockedFragments = []string{
	"state.sqlite",
	"sealed-keychain",
	"/etc/workbench-auth",
	"workbench-tls",
	"antigravity-oauth-token",
	"opencode.db",
	"hirdforge_workbench_keyring_key",
	"secrets.sealed",
}

// ElevatedBlockedFragments are the D57 additions (§3.2): opsd's own paths.
var ElevatedBlockedFragments = []string{
	"/etc/workbench-opsd",
	"/var/lib/workbench-opsd",
	"/var/log/workbench-opsd",
	"/run/workbench-opsd",
	"libexec/workbench-opsd",
}

var opsdTamperVerbs = []string{"stop", "disable", "mask", "edit", "kill"}

// ValidEnvName checks a D56 secretEnv variable name. The returned error text
// never contains a value.
func ValidEnvName(name string) error {
	if !envNameRe.MatchString(name) {
		return fmt.Errorf("invalid secretEnv variable name %q", name)
	}
	upper := strings.ToUpper(name)
	if ForbiddenEnvVars[upper] || strings.HasPrefix(upper, "HIRDFORGE_WORKBENCH_") {
		return fmt.Errorf("secretEnv variable %q is forbidden", name)
	}
	return nil
}

// ValidElevatedEnvName is ValidEnvName plus the D57 additions.
func ValidElevatedEnvName(name string) error {
	if err := ValidEnvName(name); err != nil {
		return err
	}
	if ElevatedExtraForbiddenEnvVars[strings.ToUpper(name)] {
		return fmt.Errorf("secretEnv variable %q is forbidden", name)
	}
	return nil
}

// Catastrophic reports (non-empty reason) when a call targets Workbench
// internal state/secret stores or a block device. D56 behaviour, unchanged.
func Catastrophic(cmd, cwd string) string {
	for _, field := range []string{cmd, cwd} {
		low := strings.ToLower(field)
		for _, frag := range BlockedFragments {
			if strings.Contains(low, frag) {
				return "workbench internal state/secret access: " + frag
			}
		}
	}
	low := strings.ToLower(cmd)
	if strings.Contains(low, "mkfs") {
		return "write to a block device"
	}
	if strings.Contains(low, "of=/dev/") && !strings.Contains(low, "of=/dev/null") {
		return "write to a block device"
	}
	return ""
}

// CatastrophicElevated is Catastrophic plus the D57 screens (§3.2). These are
// typo guards, not a guarantee: root can do anything; the confirmation is the
// control.
func CatastrophicElevated(cmd, cwd string) string {
	if why := Catastrophic(cmd, cwd); why != "" {
		return why
	}
	for _, field := range []string{cmd, cwd} {
		low := strings.ToLower(field)
		for _, frag := range ElevatedBlockedFragments {
			if strings.Contains(low, frag) {
				return "workbench-opsd internal path: " + frag
			}
		}
	}
	low := strings.ToLower(cmd)
	if strings.Contains(low, "wipefs") {
		return "write to a block device"
	}
	if strings.Contains(low, "workbench-opsd") {
		for _, v := range opsdTamperVerbs {
			if strings.Contains(low, v) {
				return "tampering with workbench-opsd: " + v
			}
		}
	}
	return ""
}

// ValidRunAs reports whether s is a permitted identity.
func ValidRunAs(s string) bool { return s == RunAsKit || s == RunAsRoot }

// ValidateCommand applies the §3.1 command rules, plus display integrity:
// the operator approves what the ops page and the break-glass terminal
// prompt show, so a command must not carry characters that make the shown
// text differ from what runs (carriage return, ANSI escapes, C1 controls,
// bidi overrides, zero-width or other invisible format characters).
func ValidateCommand(cmd string) error {
	if len(cmd) < 1 || len(cmd) > MaxCommandBytes {
		return fmt.Errorf("command must be 1..%d bytes", MaxCommandBytes)
	}
	if !utf8.ValidString(cmd) {
		return errors.New("command must be valid UTF-8")
	}
	if strings.IndexByte(cmd, 0) >= 0 {
		return errors.New("command must not contain NUL bytes")
	}
	if r, ok := firstDisplayUnsafe(cmd, true); ok {
		return fmt.Errorf("command contains a character that would hide what runs from the approver (U+%04X); only printable text, tab and newline are allowed", r)
	}
	return nil
}

// ValidateDisplayPath rejects a cwd that cannot be shown faithfully (no
// control or invisible format characters at all, newline included).
func ValidateDisplayPath(p string) error {
	if !utf8.ValidString(p) {
		return errors.New("cwd must be valid UTF-8")
	}
	if r, ok := firstDisplayUnsafe(p, false); ok {
		return fmt.Errorf("cwd contains a character that cannot be shown faithfully to the approver (U+%04X)", r)
	}
	return nil
}

// SanitizeDisplay replaces display-unsafe characters with U+FFFD. It is used
// for caller-claimed context (thread title), which is informational and must
// not make a proposal fail.
func SanitizeDisplay(s string) string {
	return strings.Map(func(r rune) rune {
		if displayUnsafe(r, false) {
			return utf8.RuneError
		}
		return r
	}, strings.ToValidUTF8(s, string(utf8.RuneError)))
}

// displayUnsafe reports C0/C1 controls (except tab, and newline when
// allowNewline), DEL, Unicode format characters (category Cf: bidi
// embeddings/overrides/isolates, zero-width space/joiners, BOM, soft hyphen)
// and the line/paragraph separators.
func displayUnsafe(r rune, allowNewline bool) bool {
	switch {
	case r == '\t':
		return false
	case r == '\n':
		return !allowNewline
	case r < 0x20, r == 0x7f, r >= 0x80 && r <= 0x9f:
		return true
	case r == 0x2028, r == 0x2029:
		return true
	}
	return unicode.Is(unicode.Cf, r)
}

func firstDisplayUnsafe(s string, allowNewline bool) (rune, bool) {
	for _, r := range s {
		if displayUnsafe(r, allowNewline) {
			return r, true
		}
	}
	return 0, false
}

// ValidateTimeoutMS applies the §3.1 timeout rule; 0 selects the default.
func ValidateTimeoutMS(ms int64) (time.Duration, error) {
	if ms == 0 {
		return DefaultTimeout, nil
	}
	d := time.Duration(ms) * time.Millisecond
	if ms < 0 || d < MinTimeout || d > MaxTimeout {
		return 0, fmt.Errorf("timeout_ms must be between %d and %d", MinTimeout.Milliseconds(), MaxTimeout.Milliseconds())
	}
	return d, nil
}

// ValidateSecretEnvKeys applies the §3.1 key rules for elevated requests.
func ValidateSecretEnvKeys(keys []string) error {
	if len(keys) > MaxSecretEnv {
		return fmt.Errorf("at most %d secret_env_keys", MaxSecretEnv)
	}
	seen := map[string]bool{}
	for _, k := range keys {
		if seen[k] {
			return fmt.Errorf("duplicate secret_env_key %q", k)
		}
		seen[k] = true
		if err := ValidElevatedEnvName(k); err != nil {
			return err
		}
	}
	return nil
}

// ValidateSecretEnvValues checks execute-time values: each <=64 KiB, no NUL,
// and the key set equals keys exactly. Errors never include values.
func ValidateSecretEnvValues(keys []string, values map[string]string) error {
	if len(values) != len(keys) {
		return errors.New("secret_env keys do not match the proposal")
	}
	for _, k := range keys {
		v, ok := values[k]
		if !ok {
			return errors.New("secret_env keys do not match the proposal")
		}
		if len(v) > MaxSecretValueBytes {
			return fmt.Errorf("secret_env[%s] exceeds %d bytes", k, MaxSecretValueBytes)
		}
		if strings.IndexByte(v, 0) >= 0 {
			return fmt.Errorf("secret_env[%s] contains a NUL byte", k)
		}
	}
	return nil
}

// SortedKeys returns the map's keys sorted.
func SortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
