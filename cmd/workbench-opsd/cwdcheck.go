//go:build linux

package main

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// cwdChecker implements the real (non-string) cwd screen of D57 §3.3.
type cwdChecker struct {
	denyUIDs     []int
	denyPrefixes []string
	// agentGroups returns the gids the deny uids belong to (injectable).
	agentGroups func() map[int]bool
}

func systemAgentGroups(uids []int) func() map[int]bool {
	return func() map[int]bool {
		out := map[int]bool{}
		for _, uid := range uids {
			u, err := user.LookupId(strconv.Itoa(uid))
			if err != nil {
				continue
			}
			if g, err := strconv.Atoi(u.Gid); err == nil {
				out[g] = true
			}
			ids, err := u.GroupIds()
			if err != nil {
				continue
			}
			for _, s := range ids {
				if g, err := strconv.Atoi(s); err == nil {
					out[g] = true
				}
			}
		}
		return out
	}
}

func hasPrefixPath(p, prefix string) bool {
	prefix = filepath.Clean(prefix)
	return p == prefix || strings.HasPrefix(p, prefix+"/")
}

func (c *cwdChecker) uidDenied(uid int) bool {
	for _, u := range c.denyUIDs {
		if u == uid {
			return true
		}
	}
	return false
}

// unsafeEntry reports why a filesystem entry lets the agent plant files.
func (c *cwdChecker) unsafeEntry(st os.FileInfo, groups map[int]bool) string {
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	mode := st.Mode()
	if c.uidDenied(int(sys.Uid)) {
		return fmt.Sprintf("owned by uid %d", sys.Uid)
	}
	if mode.Perm()&0o020 != 0 && groups[int(sys.Gid)] {
		return fmt.Sprintf("group-writable by gid %d", sys.Gid)
	}
	if mode.Perm()&0o002 != 0 && mode&os.ModeSticky == 0 {
		return "world-writable without the sticky bit"
	}
	return ""
}

// Check validates cwd and returns the resolved path, or a refusal reason.
func (c *cwdChecker) Check(cwd string) (string, string) {
	if !filepath.IsAbs(cwd) {
		return "", "cwd must be an absolute path"
	}
	clean := filepath.Clean(cwd)
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", fmt.Sprintf("cwd cannot be resolved: %v", err)
	}
	st, err := os.Lstat(resolved)
	if err != nil || !st.IsDir() {
		return "", "cwd is not an existing directory"
	}
	for _, p := range c.denyPrefixes {
		if hasPrefixPath(clean, p) || hasPrefixPath(resolved, p) {
			return "", "cwd is under denied prefix " + filepath.Clean(p)
		}
	}
	groups := map[int]bool{}
	if c.agentGroups != nil {
		groups = c.agentGroups()
	}
	for p := resolved; ; p = filepath.Dir(p) {
		pst, err := os.Lstat(p)
		if err != nil {
			return "", fmt.Sprintf("cwd ancestor %s unreadable: %v", p, err)
		}
		if why := c.unsafeEntry(pst, groups); why != "" {
			return "", fmt.Sprintf("cwd %s is unsafe: %s %s", resolved, p, why)
		}
		if p == "/" {
			break
		}
	}
	return resolved, ""
}

// provenanceFlags tokenises the command for absolute-path-looking words, stats
// each without following symlinks and flags agent-controlled ones (§3.4).
func (c *cwdChecker) provenanceFlags(command string) []string {
	groups := map[int]bool{}
	if c.agentGroups != nil {
		groups = c.agentGroups()
	}
	f := strings.FieldsFunc(command, func(r rune) bool {
		switch r {
		case ' ', '\t', '\n', '\r', ';', '|', '&', '(', ')', '<', '>', '"', '\'', '=', '`', '$', '{', '}', ',':
			return true
		}
		return false
	})
	seen := map[string]bool{}
	var out []string
	for _, w := range f {
		if !strings.HasPrefix(w, "/") || seen[w] {
			continue
		}
		seen[w] = true
		st, err := os.Lstat(filepath.Clean(w))
		if err != nil {
			continue
		}
		if c.unsafeEntry(st, groups) != "" || c.hasDeniedPrefix(w) {
			out = append(out, "⚠ references an agent-writable path: "+w)
		}
		if len(out) >= 16 {
			break
		}
	}
	return out
}

func (c *cwdChecker) hasDeniedPrefix(p string) bool {
	for _, d := range c.denyPrefixes {
		if hasPrefixPath(filepath.Clean(p), d) {
			return true
		}
	}
	return false
}

// gitCommit reads .git/HEAD and the ref file directly (no git as root in a
// foreign repo). Returns "" when cwd is not a plain work tree.
func gitCommit(cwd string) string {
	read := func(p string) string {
		f, err := os.Open(p)
		if err != nil {
			return ""
		}
		defer f.Close()
		b := make([]byte, 256)
		n, _ := f.Read(b)
		return strings.TrimSpace(string(b[:n]))
	}
	head := read(filepath.Join(cwd, ".git", "HEAD"))
	if head == "" {
		return ""
	}
	if ref, ok := strings.CutPrefix(head, "ref: "); ok {
		if !strings.HasPrefix(ref, "refs/") || strings.Contains(ref, "..") {
			return ""
		}
		if sha := read(filepath.Join(cwd, ".git", ref)); sha != "" {
			return ref + " @ " + sha
		}
		return ref
	}
	return "detached @ " + head
}
