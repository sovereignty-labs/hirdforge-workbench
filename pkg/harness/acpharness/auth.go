package acpharness

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
)

// OpenCodeSeedMarker records that OpenCode 2.x v2 credentials have been
// imported into <StateDir>/data/opencode/opencode.db (either seeded from
// /etc/workbench-auth on first boot or imported via Settings → Harnesses).
const OpenCodeSeedMarker = ".auth-v2-seeded"

// ReauthModeFor returns the Settings → Harnesses re-auth flow supported by id.
func ReauthModeFor(id string) string {
	switch id {
	case "claude-code", "antigravity":
		return harness.ReauthModeOAuth
	case "opencode":
		return harness.ReauthModeAPIKey
	default:
		return ""
	}
}

// AuthStorageLabel returns a human-readable description of where live
// credentials persist for id (never containing secret contents).
func AuthStorageLabel(id string) string {
	switch id {
	case "claude-code":
		return "harness-state/claude-code/.claude/.credentials.json"
	case "antigravity":
		return "harness-state/antigravity/.gemini/antigravity-cli/antigravity-oauth-token"
	case "opencode":
		return "harness-state/opencode/data/opencode/opencode.db"
	default:
		return ""
	}
}

// StateAuthPath returns the PVC-persisted credential file path inside StateDir
// for harnesses that store a credential file, or "" for other harnesses.
func (h *Harness) StateAuthPath() string {
	_, dstRel, _, ok := harnessAuthSpec(h.M.ID)
	if !ok {
		return ""
	}
	return filepath.Join(h.StateDir(), dstRel)
}

// InvalidateCache clears cached Probe and Models results so the next call
// re-probes the harness (e.g., right after Settings → Harnesses re-auth).
func (h *Harness) InvalidateCache() {
	h.mu.Lock()
	h.probedAt = time.Time{}
	h.modelsAt = time.Time{}
	h.modelsGen++
	h.modelsRefreshing = false
	h.mu.Unlock()
}

// MarkOpenCodeAuthSeeded writes the marker file indicating OpenCode's PVC SQLite
// state DB has been seeded or updated via UI import, so pod restarts will not
// overwrite it from a mounted K8s Secret.
func (h *Harness) MarkOpenCodeAuthSeeded() error {
	if err := os.MkdirAll(h.StateDir(), 0o700); err != nil {
		return err
	}
	p := filepath.Join(h.StateDir(), OpenCodeSeedMarker)
	return os.WriteFile(p, []byte("seeded\n"), 0o600)
}

func isNonEmptyRegularFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular() && st.Size() > 0
}

func (h *Harness) hasStateAuth() bool {
	if dst := h.StateAuthPath(); dst != "" && isNonEmptyRegularFile(dst) {
		return true
	}
	if h.M.ID == "opencode" {
		if _, err := os.Stat(filepath.Join(h.StateDir(), OpenCodeSeedMarker)); err == nil {
			return true
		}
	}
	return false
}

// AuthPresent reports whether live credentials exist for this harness,
// checking the persistent PVC StateDir first and falling back to ambient HOME.
func (h *Harness) AuthPresent() bool {
	if h.hasStateAuth() {
		return true
	}
	return harnessAuthPresent(h.M.ID)
}

// seedHarnessAuth ensures live credentials live as a regular 0600 file inside
// StateDir (on the /data PVC) so in-place OAuth refreshes and UI re-auth
// survive pod restarts and never mutate the operator's host HOME.
//
// Precedence:
//  1. Existing regular non-empty file in StateDir → kept untouched.
//  2. Legacy symlink in StateDir pointing to a regular file → materialized into
//     a regular 0600 file in StateDir (dangling symlinks are removed).
//  3. Missing in StateDir, regular non-empty file in ambient HOME → one-time
//     atomic copy (0600) into StateDir.
func (h *Harness) seedHarnessAuth() {
	srcRel, dstRel, _, ok := harnessAuthSpec(h.M.ID)
	if !ok {
		return
	}
	dst := filepath.Join(h.StateDir(), dstRel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return
	}
	if cur, err := os.Lstat(dst); err == nil {
		if cur.Mode()&os.ModeSymlink == 0 {
			if cur.Mode().IsRegular() && cur.Size() > 0 {
				return // PVC / UI-managed credential already present.
			}
		} else {
			// Migrate legacy symlink into a real PVC-owned file.
			if data, rerr := os.ReadFile(dst); rerr == nil && len(data) > 0 {
				_ = writeFileAtomic0600(dst, data)
				return
			}
			_ = os.Remove(dst)
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	src := filepath.Join(home, srcRel)
	if !isNonEmptyRegularFile(src) {
		return
	}
	data, err := os.ReadFile(src)
	if err != nil || len(data) == 0 {
		return
	}
	_ = writeFileAtomic0600(dst, data)
}

func writeFileAtomic0600(dst string, data []byte) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".auth-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// overrideHomeEnv returns env with HOME set to stateDir (used for HOME-based
// OAuth harnesses like Claude Code and Antigravity when running unconfined so
// PVC / UI-reauthed credentials in StateDir are always read and refreshed in
// place).
func overrideHomeEnv(env []string, stateDir string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); k == "HOME" {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "HOME="+stateDir)
}
