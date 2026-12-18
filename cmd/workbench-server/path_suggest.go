package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/auth"
)

const (
	pathSuggestMaxResults     = 8
	pathSuggestMaxScanEntries = 512
	pathSuggestTimeout        = 2 * time.Second
)

type pathSuggestRequest struct {
	Root   string `json:"root,omitempty"`
	Prefix string `json:"prefix"`
}

type pathSuggestion struct {
	Path      string `json:"path"`
	Name      string `json:"name"`
	IsGitRepo bool   `json:"is_git_repo"`
	Recent    bool   `json:"recent"`
}

type pathSuggestResponse struct {
	Suggestions []pathSuggestion `json:"suggestions"`
}

// requirePathSuggestOperator restricts local filesystem browsing to the local
// operator (single-token/loopback mode) or an owner/admin session when
// multi-user accounts are provisioned.
func (s *Server) requirePathSuggestOperator(w http.ResponseWriter, r *http.Request) bool {
	if s.multiUsersEnabled() {
		_, u, ok := s.multiUserPrincipal(w, r)
		if !ok {
			return false
		}
		role, err := auth.ParseRole(u.Role)
		if err != nil || !role.CanManageServerConfig() {
			mapAPIError(w, errForbidden("folder autocomplete requires an owner or admin session"))
			return false
		}
		return true
	}
	return true
}

func (s *Server) handleSuggestPaths(w http.ResponseWriter, r *http.Request) {
	if !s.requirePathSuggestOperator(w, r) {
		return
	}
	var req pathSuggestRequest
	if err := jsonDecodeBody(r, &req); err != nil {
		mapAPIError(w, errInvalid("invalid JSON body: "+err.Error()))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), pathSuggestTimeout)
	defer cancel()

	suggestions, err := s.suggestLocalPaths(ctx, req)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, pathSuggestResponse{Suggestions: suggestions})
}

func hasPathNULOrTraversal(raw string) bool {
	if strings.ContainsRune(raw, 0) {
		return true
	}
	// Check both POSIX and Windows separators before any cleaning so
	// "a/../b", "../etc", or "a\..\b" are rejected unconditionally.
	norm := strings.ReplaceAll(raw, "\\", "/")
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

var forbiddenSystemDirs = []string{
	"/etc",
	"/proc",
	"/sys",
	"/dev",
	"/run",
	"/boot",
	"/root",
	"/var/run",
}

func isFilesystemRoot(p string) bool {
	clean := filepath.Clean(p)
	vol := filepath.VolumeName(clean)
	rest := strings.TrimPrefix(clean, vol)
	return rest == string(filepath.Separator) || rest == ""
}

// isExcludedSystemPath is the single canonical guard rejecting the filesystem
// root and sensitive OS/system directories (and their symlink targets such as
// /var/run -> /run) across configured roots, inferred project parents, search
// directories, and returned candidates.
func isExcludedSystemPath(p string) bool {
	clean := filepath.Clean(p)
	if isFilesystemRoot(clean) {
		return true
	}
	for _, sysDir := range forbiddenSystemDirs {
		if suggestPathWithinRoot(clean, sysDir) {
			return true
		}
		if resolved, err := filepath.EvalSymlinks(sysDir); err == nil {
			resolved = filepath.Clean(resolved)
			if !isFilesystemRoot(resolved) && suggestPathWithinRoot(clean, resolved) {
				return true
			}
		}
	}
	return false
}

func hasHiddenRelativeSegment(target string, roots []string) bool {
	clean := filepath.Clean(target)
	if strings.HasPrefix(filepath.Base(clean), ".") {
		return true
	}
	for _, root := range roots {
		if !suggestPathWithinRoot(clean, root) {
			continue
		}
		rel, err := filepath.Rel(root, clean)
		if err != nil || rel == "." {
			return false
		}
		for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
			if strings.HasPrefix(seg, ".") && seg != "." {
				return true
			}
		}
		return false
	}
	return false
}

func prefixAllowsHidden(rawPrefix string) bool {
	trimmed := strings.TrimSpace(rawPrefix)
	if trimmed == "" {
		return false
	}
	norm := strings.ReplaceAll(trimmed, "\\", "/")
	for _, seg := range strings.Split(norm, "/") {
		if strings.HasPrefix(seg, ".") && seg != "." && seg != ".." {
			return true
		}
	}
	return false
}

func suggestPathWithinRoot(target, root string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return !filepath.IsAbs(rel)
}

func isWithinAnyRoot(target string, roots []string) bool {
	for _, root := range roots {
		if suggestPathWithinRoot(target, root) {
			return true
		}
	}
	return false
}

// authorizedBrowseRoots resolves the canonical (symlink-evaluated) list of
// directories this server is allowed to browse. Filesystem roots ("/") are
// never authorized.
func (s *Server) authorizedBrowseRoots() []string {
	var rawRoots []string
	if len(s.cfg.BrowseRoots) > 0 {
		rawRoots = append(rawRoots, s.cfg.BrowseRoots...)
	} else {
		if home, err := os.UserHomeDir(); err == nil && home != "" && filepath.IsAbs(home) {
			rawRoots = append(rawRoots, home)
		}
		for _, proj := range s.store.ListProjects() {
			if proj.ArchivedAt != nil || proj.Path == "" || !filepath.IsAbs(proj.Path) {
				continue
			}
			// Skip server-owned clone directories under dataDir when collecting
			// operator browse roots; keep real local project parents.
			if s.dataDir != "" && suggestPathWithinRoot(filepath.Clean(proj.Path), filepath.Clean(s.dataDir)) {
				continue
			}
			parent := filepath.Dir(filepath.Clean(proj.Path))
			if !isExcludedSystemPath(parent) {
				rawRoots = append(rawRoots, parent)
			}
		}
	}

	seen := map[string]struct{}{}
	out := make([]string, 0, len(rawRoots))
	for _, raw := range rawRoots {
		if raw == "" || !filepath.IsAbs(raw) || isExcludedSystemPath(raw) {
			continue
		}
		resolved, err := filepath.EvalSymlinks(raw)
		if err != nil {
			continue
		}
		resolved = filepath.Clean(resolved)
		if isExcludedSystemPath(resolved) {
			continue
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.IsDir() {
			continue
		}
		if _, dup := seen[resolved]; dup {
			continue
		}
		seen[resolved] = struct{}{}
		out = append(out, resolved)
	}
	return out
}

func isGitDirFast(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

func (s *Server) recentLocalProjects(roots []string) []pathSuggestion {
	projects := s.store.ListProjects()
	// Sort newest-created first so the most recently added projects rise to the top.
	sort.SliceStable(projects, func(i, j int) bool {
		if projects[i].CreatedAt != projects[j].CreatedAt {
			return projects[i].CreatedAt > projects[j].CreatedAt
		}
		return projects[i].ID > projects[j].ID
	})
	out := make([]pathSuggestion, 0, len(projects))
	seen := map[string]struct{}{}
	for _, p := range projects {
		if p.ArchivedAt != nil || p.Path == "" || !filepath.IsAbs(p.Path) {
			continue
		}
		resolved, err := filepath.EvalSymlinks(p.Path)
		if err != nil {
			continue
		}
		resolved = filepath.Clean(resolved)
		if isExcludedSystemPath(resolved) || !isWithinAnyRoot(resolved, roots) {
			continue
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.IsDir() {
			continue
		}
		if _, dup := seen[resolved]; dup {
			continue
		}
		seen[resolved] = struct{}{}
		name := filepath.Base(resolved)
		if strings.TrimSpace(p.Name) != "" {
			name = strings.TrimSpace(p.Name)
		}
		out = append(out, pathSuggestion{
			Path:      resolved,
			Name:      name,
			IsGitRepo: p.IsGitRepo || isGitDirFast(resolved),
			Recent:    true,
		})
	}
	return out
}

// resolveSearchDir validates that rawDir resolves inside one of the authorized
// roots without following any symlink escape outside those roots.
func resolveSearchDir(rawDir string, roots []string) (string, error) {
	if rawDir == "" || !filepath.IsAbs(rawDir) {
		return "", errForbidden("path is outside authorized browse roots")
	}
	clean := filepath.Clean(rawDir)
	if isExcludedSystemPath(clean) {
		return "", errForbidden("path is outside authorized browse roots")
	}
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		// Check deepest existing ancestor so non-existent paths under /etc or
		// /root still return a clean 403 forbidden.
		anc := clean
		for {
			parent := filepath.Dir(anc)
			if parent == anc {
				return "", errForbidden("path is outside authorized browse roots")
			}
			anc = parent
			if r, aerr := filepath.EvalSymlinks(anc); aerr == nil {
				rClean := filepath.Clean(r)
				if isExcludedSystemPath(rClean) || !isWithinAnyRoot(rClean, roots) {
					return "", errForbidden("path is outside authorized browse roots")
				}
				return "", nil // within authorized root, directory simply does not exist yet
			}
		}
	}
	resolved = filepath.Clean(resolved)
	if isExcludedSystemPath(resolved) || !isWithinAnyRoot(resolved, roots) {
		return "", errForbidden("path is outside authorized browse roots")
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", nil
	}
	return resolved, nil
}

func (s *Server) suggestLocalPaths(ctx context.Context, req pathSuggestRequest) ([]pathSuggestion, error) {
	if hasPathNULOrTraversal(req.Prefix) || hasPathNULOrTraversal(req.Root) {
		return nil, errInvalid("path traversal and NUL bytes are not allowed")
	}

	roots := s.authorizedBrowseRoots()
	if len(roots) == 0 {
		return []pathSuggestion{}, nil
	}

	// Optional explicit root narrowing: must itself resolve inside authorized roots.
	if strings.TrimSpace(req.Root) != "" {
		rawRoot := strings.TrimSpace(req.Root)
		if !filepath.IsAbs(rawRoot) {
			return nil, errInvalid("root must be an absolute path")
		}
		resolvedRoot, err := resolveSearchDir(rawRoot, roots)
		if err != nil {
			return nil, err
		}
		if resolvedRoot == "" {
			return []pathSuggestion{}, nil
		}
		roots = []string{resolvedRoot}
	}

	prefix := strings.TrimSpace(req.Prefix)
	// Expand leading "~" or "~/" to the user's home directory if authorized.
	if prefix == "~" || strings.HasPrefix(prefix, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if prefix == "~" {
				prefix = home + string(filepath.Separator)
			} else {
				prefix = filepath.Join(home, strings.TrimPrefix(prefix, "~/"))
				if strings.HasSuffix(req.Prefix, "/") {
					prefix += string(filepath.Separator)
				}
			}
		}
	}

	recent := s.recentLocalProjects(roots)
	recentMap := make(map[string]pathSuggestion, len(recent))
	for _, r := range recent {
		recentMap[r.Path] = r
	}

	candidates := map[string]pathSuggestion{}
	addCandidate := func(cand pathSuggestion) {
		if existing, ok := candidates[cand.Path]; ok {
			if cand.Recent {
				existing.Recent = true
			}
			if cand.IsGitRepo {
				existing.IsGitRepo = true
			}
			candidates[cand.Path] = existing
			return
		}
		if r, ok := recentMap[cand.Path]; ok {
			cand.Recent = true
			if r.IsGitRepo {
				cand.IsGitRepo = true
			}
		}
		candidates[cand.Path] = cand
	}

	allowHiddenTyped := prefixAllowsHidden(req.Prefix)

	scanDir := func(dir string, partial string) {
		if ctx.Err() != nil {
			return
		}
		allowHidden := strings.HasPrefix(partial, ".")
		lowerPartial := strings.ToLower(partial)

		f, err := os.Open(dir)
		if err != nil {
			return
		}
		defer f.Close()

		entries, err := f.ReadDir(pathSuggestMaxScanEntries)
		if err != nil && err != io.EOF {
			return
		}
		for _, entry := range entries {
			if ctx.Err() != nil {
				return
			}
			name := entry.Name()
			if name == "" || name == "." || name == ".." {
				continue
			}
			if strings.HasPrefix(name, ".") && !allowHidden {
				continue
			}
			if lowerPartial != "" && !strings.HasPrefix(strings.ToLower(name), lowerPartial) {
				continue
			}
			full := filepath.Join(dir, name)
			// Fast skip for non-dir, non-symlink entries without extra syscalls.
			mode := entry.Type()
			if !mode.IsDir() && mode&os.ModeSymlink == 0 {
				continue
			}
			resolved, rerr := filepath.EvalSymlinks(full)
			if rerr != nil {
				continue
			}
			resolved = filepath.Clean(resolved)
			if isExcludedSystemPath(resolved) || !isWithinAnyRoot(resolved, roots) {
				continue
			}
			// B1: Also apply hidden-directory filtering to the symlink-resolved
			// canonical path so a visible symlink pointing to a hidden directory
			// cannot bypass hidden filtering unless the user typed a dot segment.
			if !allowHidden && strings.HasPrefix(filepath.Base(resolved), ".") {
				continue
			}
			if !allowHidden && !allowHiddenTyped && hasHiddenRelativeSegment(resolved, roots) {
				continue
			}
			info, serr := os.Stat(resolved)
			if serr != nil || !info.IsDir() {
				continue
			}
			addCandidate(pathSuggestion{
				Path:      resolved,
				Name:      name,
				IsGitRepo: isGitDirFast(resolved),
				Recent:    false,
			})
		}
	}

	switch {
	case prefix == "":
		for _, r := range recent {
			if hasHiddenRelativeSegment(r.Path, roots) {
				continue
			}
			addCandidate(r)
		}
		for _, root := range roots {
			scanDir(root, "")
		}

	case filepath.IsAbs(prefix):
		endsWithSep := strings.HasSuffix(prefix, "/") || strings.HasSuffix(prefix, string(filepath.Separator))
		var searchDir, partial string
		if endsWithSep {
			searchDir = filepath.Clean(prefix)
			partial = ""
		} else {
			clean := filepath.Clean(prefix)
			if isExcludedSystemPath(clean) {
				return nil, errForbidden("path is outside authorized browse roots")
			}
			searchDir = filepath.Dir(clean)
			partial = filepath.Base(clean)
		}

		// If the typed path itself matches an authorized root (e.g. "/home/user"),
		// treat it as browsing inside that root rather than rejecting its parent ("/home").
		if !endsWithSep {
			if resolvedSelf, serr := filepath.EvalSymlinks(filepath.Clean(prefix)); serr == nil {
				resolvedSelf = filepath.Clean(resolvedSelf)
				for _, root := range roots {
					if resolvedSelf == root {
						searchDir = resolvedSelf
						partial = ""
						break
					}
				}
			}
		}

		resolvedDir, err := resolveSearchDir(searchDir, roots)
		if err != nil {
			return nil, err
		}
		if resolvedDir != "" {
			scanDir(resolvedDir, partial)
		}

		// Also include matching recent projects under the typed prefix (if non-hidden or explicitly hidden).
		lowerPrefix := strings.ToLower(filepath.Clean(prefix))
		allowHiddenPrefix := allowHiddenTyped || strings.HasPrefix(partial, ".")
		for _, r := range recent {
			if !allowHiddenPrefix && hasHiddenRelativeSegment(r.Path, roots) {
				continue
			}
			if strings.HasPrefix(strings.ToLower(r.Path), lowerPrefix) {
				addCandidate(r)
			}
		}

	default:
		// Relative prefix (e.g. "work"): match recent projects and top-level dirs inside roots.
		lowerPrefix := strings.ToLower(prefix)
		for _, r := range recent {
			if !allowHiddenTyped && hasHiddenRelativeSegment(r.Path, roots) {
				continue
			}
			base := filepath.Base(r.Path)
			if strings.HasPrefix(strings.ToLower(r.Name), lowerPrefix) ||
				strings.HasPrefix(strings.ToLower(base), lowerPrefix) ||
				strings.Contains(strings.ToLower(r.Path), lowerPrefix) {
				addCandidate(r)
			}
		}
		for _, root := range roots {
			scanDir(root, prefix)
		}
	}

	out := make([]pathSuggestion, 0, len(candidates))
	for _, cand := range candidates {
		if isExcludedSystemPath(cand.Path) || !isWithinAnyRoot(cand.Path, roots) {
			continue
		}
		out = append(out, cand)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Recent != out[j].Recent {
			return out[i].Recent
		}
		if out[i].IsGitRepo != out[j].IsGitRepo {
			return out[i].IsGitRepo
		}
		li, lj := strings.ToLower(out[i].Name), strings.ToLower(out[j].Name)
		if li != lj {
			return li < lj
		}
		return out[i].Path < out[j].Path
	})

	if len(out) > pathSuggestMaxResults {
		out = out[:pathSuggestMaxResults]
	}
	return out, nil
}
