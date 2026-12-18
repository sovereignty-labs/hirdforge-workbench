package main

// Task 9.9 — skills (contract §6): operator-provided skill files loaded per
// session into Deps.SkillsContent, appended to the system prompt after the
// procedure (the engine already does the append).
//
// Two roots, walked for every *.md (including SKILL.md):
//   - user:    <dataDir>/skills/
//   - project: <project path>/.workbench/skills/   (the project's PRIMARY
//     path, not the worktree — .workbench/ is product-owned, not repo-owned)
//
// Missing dir → empty, not an error. Unreadable file → loud (event
// skill.load_failed + warn log) and skipped. Order: user files then project
// files (project is more specific), each sorted by path. Bound: 64 KB total;
// overflow truncates at the last whole file that fits and appends a loud
// marker in the prompt itself.

import (
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/packs"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// skillsBudget is the contract's 64 KB total bound on the skills block.
const skillsBudget = 64 * 1024

// skillFile is one collected skill file: its scope (user/project), its path
// relative to the skills root (slash-separated), and its content.
type skillFile struct {
	scope   string
	relPath string
	content string
}

// collectSkillFiles walks root for every *.md file (including SKILL.md) and
// returns them sorted by relative path. A missing root yields an empty slice
// (not an error). Unreadable files/dirs are reported via onFail and skipped.
func collectSkillFiles(root string, onFail func(path, reason string)) []skillFile {
	if root == "" {
		return nil
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return nil // missing dir → empty, not an error
	}
	var paths []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			onFail(p, err.Error())
			return nil // skip this entry, keep walking
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
			return nil
		}
		paths = append(paths, p)
		return nil
	})
	out := make([]skillFile, 0, len(paths))
	for _, p := range paths {
		rel, _ := filepath.Rel(root, p)
		data, err := os.ReadFile(p)
		if err != nil {
			onFail(p, err.Error())
			continue
		}
		out = append(out, skillFile{relPath: filepath.ToSlash(rel), content: string(data)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].relPath < out[j].relPath })
	return out
}

// buildSkillsBlock renders the collected files in the contract's §6 format,
// bounded to skillsBudget: it drops whole files from the end until the block
// fits, then appends a loud truncation marker naming how many were omitted.
// An empty file list yields "" (the engine then appends nothing).
func buildSkillsBlock(files []skillFile) string {
	if len(files) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Skills\n\nOperator-provided skill files. Follow their guidance when relevant to the task.\n")
	omitted := 0
	for i, f := range files {
		seg := fmt.Sprintf("### %s/%s\n%s\n\n", f.scope, f.relPath, f.content)
		if b.Len()+len(seg) > skillsBudget {
			omitted = len(files) - i
			break
		}
		b.WriteString(seg)
	}
	if omitted > 0 {
		b.WriteString(fmt.Sprintf("[skills truncated at 64 KB: %d file(s) omitted]\n", omitted))
	}
	return b.String()
}

// loadSkills builds the session's Deps.SkillsContent (contract §6): user
// skill files (dataDir/skills) then project skill files
// (projectPath/.workbench/skills). Unreadable files are loud (event + warn)
// and skipped. projectPath "" skips the project root (non-git / SCM projects
// without a primary path).
func (s *Server) loadSkills(refs eventRefs, projectPath string) string {
	onFail := func(path, reason string) {
		s.event("skill.load_failed", refs, map[string]any{"path": path, "error": reason})
		s.logf("skill load failed: %s: %s", path, reason)
	}
	var files []skillFile
	for _, f := range collectSkillFiles(filepath.Join(s.dataDir, "skills"), onFail) {
		f.scope = "user"
		files = append(files, f)
	}
	if projectPath != "" {
		for _, f := range collectSkillFiles(filepath.Join(projectPath, ".workbench", "skills"), onFail) {
			f.scope = "project"
			files = append(files, f)
		}
	}
	return buildSkillsBlock(files)
}

// skillRef is one skill file the next turn will load. Name is the path
// relative to the skills root. Content stays in the prompt, not this list.
type skillRef struct {
	Scope string `json:"scope"`
	Name  string `json:"name"`
}

// mcpRef is one live MCP server. The URL and command stay in settings.
type mcpRef struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Transport string `json:"transport"`
}

// sessionSurface is GET /threads/{id}/surface: the skills and MCP servers
// the next turn loads. Both slices are empty, never null, when nothing is configured.
type sessionSurface struct {
	Skills          []skillRef `json:"skills"`
	MCPServers      []mcpRef   `json:"mcp_servers"`
	BuiltinMCPTools []string   `json:"builtin_mcp_tools,omitempty"`
	// PackSkills are the slash-command skills shipped by discovered packs
	// (builtin + user + project). Empty, never null.
	PackSkills []packSkillRef `json:"pack_skills"`
	// PackLoopPresets / PackSquadRoles are the inert loop templates and
	// role-to-model routing profiles shipped by the same discovered packs.
	// Empty, never null.
	PackLoopPresets []packLoopPresetRef `json:"pack_loop_presets"`
	PackSquadRoles  []packSquadRoleRef  `json:"pack_squad_roles"`
}

// packLoopPresetRef is one pack-provided loop preset (data only).
type packLoopPresetRef struct {
	PackID         string `json:"pack_id"`
	PackSource     string `json:"pack_source"`
	ID             string `json:"id"`
	Name           string `json:"name"`
	Kind           string `json:"kind"`
	Description    string `json:"description,omitempty"`
	MaxIterations  int    `json:"max_iterations,omitempty"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
	VerifyCommand  string `json:"verify_command,omitempty"`
	ReviewPrompt   string `json:"review_prompt,omitempty"`
	ReviewHarness  string `json:"review_harness,omitempty"`
	ReviewModel    string `json:"review_model,omitempty"`
}

// packSquadRoleRef is one pack-provided squad role preset (data only).
type packSquadRoleRef struct {
	PackID            string   `json:"pack_id"`
	PackSource        string   `json:"pack_source"`
	ID                string   `json:"id"`
	Role              string   `json:"role"`
	Name              string   `json:"name"`
	Description       string   `json:"description,omitempty"`
	Harness           string   `json:"harness,omitempty"`
	Model             string   `json:"model,omitempty"`
	BestFor           []string `json:"best_for,omitempty"`
	SystemPrompt      string   `json:"system_prompt,omitempty"`
	WorkspaceStrategy string   `json:"workspace_strategy,omitempty"`
	// MaxRounds is the role's optional per-turn tool-round cap (H1-B): 0
	// means unset and keeps the server default.
	MaxRounds int `json:"max_rounds,omitempty"`
	// Overrides names the highest-precedence source whose role of the same
	// ID this one replaces ("builtin" or "user"); empty when it replaces
	// nothing. A repository can ship a pack, so a project role standing in
	// for a builtin one is something the operator should be able to see.
	Overrides string `json:"overrides,omitempty"`
}

// packSkillRef is one pack-provided skill. The markdown body stays in the
// pack; the surface only lists what is available.
type packSkillRef struct {
	PackID      string `json:"pack_id"`
	PackSource  string `json:"pack_source"`
	Command     string `json:"command"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Shadowed marks a /command entry that loses to a higher-precedence pack
	// defining the same command (project > user > builtin, ties by pack ID):
	// invoking the command runs the winner, never this entry.
	Shadowed bool `json:"shadowed,omitempty"`
	// Overrides names the highest-precedence source this (winning) entry
	// shadows, e.g. "builtin" or "user".
	Overrides string `json:"overrides,omitempty"`

	// Truncated / OriginalBytes are set by slash expansion when the skill body
	// exceeded skillsBudget and was cut. Not part of the surface JSON.
	Truncated     bool `json:"-"`
	OriginalBytes int  `json:"-"`
}

const (
	packCacheMaxEntries = 64
	packCacheTTL        = 10 * time.Second
)

type packCacheEntry struct {
	fingerprint string
	cachedAt    time.Time
	packs       []packs.LoadedPack
}

// packRootsFingerprint builds a lightweight stat fingerprint over the pack
// root directories, their immediate pack subdirectories, and key manifest/skill
// entries so any added/removed/edited pack invalidates the cache immediately
// without re-parsing every manifest and skill file on every /surface call.
func packRootsFingerprint(roots []packs.PackRoot) string {
	var b strings.Builder
	for _, r := range roots {
		if r.Path == "" {
			continue
		}
		b.WriteString(r.Source)
		b.WriteByte('=')
		b.WriteString(r.Path)
		b.WriteByte(':')
		fi, err := os.Stat(r.Path)
		if err != nil {
			b.WriteString("missing;")
			continue
		}
		b.WriteString(strconv.FormatInt(fi.ModTime().UnixNano(), 10))
		b.WriteByte('|')
		entries, err := os.ReadDir(r.Path)
		if err != nil {
			b.WriteString("unreadable;")
			continue
		}
		for _, de := range entries {
			name := de.Name()
			b.WriteString(name)
			b.WriteByte('@')
			sub := filepath.Join(r.Path, name)
			if sfi, serr := os.Stat(sub); serr == nil {
				b.WriteString(strconv.FormatInt(sfi.ModTime().UnixNano(), 10))
				b.WriteByte(':')
				b.WriteString(strconv.FormatInt(sfi.Size(), 10))
			}
			for _, rel := range []string{packs.ManifestFileName, packs.YAMLManifestFileName, "skills"} {
				if mfi, merr := os.Stat(filepath.Join(sub, rel)); merr == nil {
					b.WriteByte('/')
					b.WriteString(rel)
					b.WriteByte('=')
					b.WriteString(strconv.FormatInt(mfi.ModTime().UnixNano(), 10))
					b.WriteByte(':')
					b.WriteString(strconv.FormatInt(mfi.Size(), 10))
				}
			}
			b.WriteByte(',')
		}
		b.WriteByte(';')
	}
	return b.String()
}

// discoverPacksForProject runs pack discovery (builtin + user + project roots)
// with an mtime-fingerprinted, TTL-bounded cache so /surface and slash
// completion do not re-walk and re-parse pack manifests on every request.
// Discovery warnings are still logged on every cache fill.
func (s *Server) discoverPacksForProject(projectPath string) []packs.LoadedPack {
	roots := []packs.PackRoot{
		{Source: packs.SourceBuiltin},
		{Source: packs.SourceUser, Path: s.userPacksDir()},
	}
	if projectPath != "" {
		roots = append(roots, packs.PackRoot{Source: packs.SourceProject, Path: filepath.Join(projectPath, ".workbench", "packs")})
	}
	if s != nil {
		fp := packRootsFingerprint(roots)
		now := time.Now()
		s.packCacheMu.Lock()
		if entry, ok := s.packCache[projectPath]; ok && entry.fingerprint == fp && now.Sub(entry.cachedAt) < packCacheTTL {
			out := make([]packs.LoadedPack, len(entry.packs))
			copy(out, entry.packs)
			s.packCacheMu.Unlock()
			return out
		}
		s.packCacheMu.Unlock()

		found, warns := packs.DiscoverPacks(roots)
		for _, w := range warns {
			s.logf("packs.skills_discovery_warning: %s", w.String())
		}
		// Only cache clean discovery runs (if warnings occurred, re-run so
		// warning events remain observable and un-cached).
		if len(warns) == 0 {
			cachedCopy := make([]packs.LoadedPack, len(found))
			copy(cachedCopy, found)
			s.packCacheMu.Lock()
			if s.packCache == nil {
				s.packCache = make(map[string]packCacheEntry)
			}
			if len(s.packCache) >= packCacheMaxEntries {
				var oldestKey string
				var oldestAt time.Time
				for k, v := range s.packCache {
					if oldestKey == "" || v.cachedAt.Before(oldestAt) {
						oldestKey = k
						oldestAt = v.cachedAt
					}
				}
				if oldestKey != "" {
					delete(s.packCache, oldestKey)
				}
			}
			s.packCache[projectPath] = packCacheEntry{
				fingerprint: fp,
				cachedAt:    now,
				packs:       cachedCopy,
			}
			s.packCacheMu.Unlock()
		}
		return found
	}
	found, _ := packs.DiscoverPacks(roots)
	return found
}

// packSkillBeats reports whether a candidate (source, pack ID) beats the
// current best for the same /command: the most specific source wins
// (project > user > builtin), ties broken by pack ID. The single precedence
// rule shared by slash expansion and the /surface shadow marking.
func packSkillBeats(candSource, candID, bestSource, bestID string) bool {
	rc, rb := packSourceRank(candSource), packSourceRank(bestSource)
	return rc > rb || (rc == rb && candID < bestID)
}

// packSkillRefsFrom lists the skills of the given packs in manifest order. When
// several packs define the same /command, losing entries are marked Shadowed
// and the winner's Overrides names the highest-precedence source it shadows —
// using exactly the precedence expandPackSlashCommandFrom applies.
func packSkillRefsFrom(found []packs.LoadedPack) []packSkillRef {
	out := []packSkillRef{}
	winner := map[string]int{} // command -> index into out
	for _, p := range found {
		for _, sk := range p.ResolvedSkills {
			out = append(out, packSkillRef{PackID: p.Manifest.ID, PackSource: p.Source,
				Command: sk.Command, Name: sk.Name, Description: sk.Description})
			i := len(out) - 1
			w, ok := winner[sk.Command]
			if !ok {
				winner[sk.Command] = i
				continue
			}
			if packSkillBeats(p.Source, p.Manifest.ID, out[w].PackSource, out[w].PackID) {
				winner[sk.Command] = i
			}
		}
	}
	for i := range out {
		if winner[out[i].Command] != i {
			out[i].Shadowed = true
		}
	}
	for i := range out {
		if out[i].Shadowed {
			w := &out[winner[out[i].Command]]
			if w.Overrides == "" || packSourceRank(out[i].PackSource) > packSourceRank(w.Overrides) {
				w.Overrides = out[i].PackSource
			}
		}
	}
	return out
}

// packLoopPresetRefsFrom lists the loop presets of the given packs.
func packLoopPresetRefsFrom(found []packs.LoadedPack) []packLoopPresetRef {
	out := []packLoopPresetRef{}
	for _, p := range found {
		for _, l := range p.Manifest.Loops {
			out = append(out, packLoopPresetRef{
				PackID: p.Manifest.ID, PackSource: p.Source,
				ID: l.ID, Name: l.Name, Kind: l.Kind, Description: l.Description,
				MaxIterations: l.MaxIterations, TimeoutSeconds: l.MaxWallClockSeconds,
				VerifyCommand: l.VerifyCommand, ReviewPrompt: l.ReviewPrompt,
				ReviewHarness: l.ReviewHarness, ReviewModel: l.ReviewModel,
			})
		}
	}
	return out
}

// effectivePackSquadRolesForThread returns the deduplicated, spawnable squad
// role presets configured for threadID's project (project > user > builtin),
// sorted by role ID. Project-pack roles that would be refused at spawn time
// (external harness or workspace_strategy=root) are filtered out so tool
// descriptions only advertise roles the caller can actually launch.
func (s *Server) effectivePackSquadRolesForThread(threadID string) []packSquadRoleRef {
	if s == nil || threadID == "" {
		return nil
	}
	projPath := s.resolveProjectPath(threadID)
	if projPath == "" {
		return nil
	}
	projName, repoURL := "", ""
	if th, ok := s.store.GetThread(threadID); ok {
		if proj, ok := s.store.GetProject(th.ProjectID); ok {
			projName = proj.Name
			if proj.RepoURL != nil {
				repoURL = *proj.RepoURL
			}
		}
	}
	return effectivePackSquadRolesFrom(s.discoverPacksForProject(projPath), projName, repoURL)
}

func effectivePackSquadRolesFrom(found []packs.LoadedPack, projectName, repoURL string) []packSquadRoleRef {
	byID := make(map[string]packSquadRoleRef)
	sourcesByID := make(map[string][]string)
	for _, ref := range packSquadRoleRefsFrom(found, projectName, "", repoURL) {
		id := strings.TrimSpace(ref.ID)
		if id == "" {
			continue
		}
		ref.ID = id
		sourcesByID[id] = append(sourcesByID[id], ref.PackSource)
		if cur, ok := byID[id]; !ok || packSkillBeats(ref.PackSource, ref.PackID, cur.PackSource, cur.PackID) {
			byID[id] = ref
		}
	}
	for id, r := range byID {
		r.Overrides = overriddenPackSource(r.PackSource, sourcesByID[id])
		byID[id] = r
	}
	out := make([]packSquadRoleRef, 0, len(byID))
	for _, r := range byID {
		if r.PackSource == packs.SourceProject {
			if r.WorkspaceStrategy == storepkg.WorkspaceStrategyRoot {
				continue
			}
			if r.Harness != "" && r.Harness != harness.NativeID {
				continue
			}
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func sanitizeRoleHintToken(s string, maxLen int) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= maxLen {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

// formatAvailableSquadRolesHint renders a compact, metadata-only summary of
// configured squad roles for task / thread_launch tool descriptions so agents
// can pick appropriate cross-model roles automatically without needing /qb.
func (s *Server) formatAvailableSquadRolesHint(threadID string) string {
	roles := s.effectivePackSquadRolesForThread(threadID)
	if len(roles) == 0 {
		return ""
	}
	entries := make([]string, 0, len(roles))
	for _, r := range roles {
		id := sanitizeRoleHintToken(r.ID, 64)
		if id == "" {
			continue
		}
		h := sanitizeRoleHintToken(r.Harness, 32)
		m := sanitizeRoleHintToken(r.Model, 64)
		var target string
		switch {
		case h != "" && m != "":
			target = h + "/" + m
		case h != "":
			target = h
		case m != "":
			target = m
		}
		var tags []string
		for _, tag := range r.BestFor {
			if clean := sanitizeRoleHintToken(tag, 32); clean != "" {
				tags = append(tags, clean)
				if len(tags) >= 5 {
					break
				}
			}
		}
		var details []string
		if target != "" {
			details = append(details, target)
		}
		if len(tags) > 0 {
			details = append(details, strings.Join(tags, ", "))
		}
		if len(details) > 0 {
			entries = append(entries, fmt.Sprintf("%s (%s)", id, strings.Join(details, "; ")))
		} else {
			entries = append(entries, id)
		}
	}
	if len(entries) == 0 {
		return ""
	}
	return "Configured squad_roles (prefer passing squad_role matched to the work instead of omitting it, which inherits the parent thread's harness/model): " + strings.Join(entries, ", ") + "."
}

func (s *Server) availableSquadRoleIDsForThread(threadID string) []string {
	roles := s.effectivePackSquadRolesForThread(threadID)
	if len(roles) == 0 {
		return nil
	}
	ids := make([]string, 0, len(roles))
	for _, r := range roles {
		if id := sanitizeRoleHintToken(r.ID, 64); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// packSkillRefs lists the skills of every discovered pack for a project.
func (s *Server) packSkillRefs(projectPath string) []packSkillRef {
	return packSkillRefsFrom(s.discoverPacksForProject(projectPath))
}

// slashCommandTokenRE is the command-token syntax a slash invocation must
// match (the manifest's commandRE, without its length cap — an overlong
// token simply matches no skill).
var slashCommandTokenRE = regexp.MustCompile(`^/[a-z0-9][a-z0-9_-]*$`)

// packSourceRank orders pack sources by specificity: project > user > builtin.
// overriddenPackSource names the highest-precedence source, among those that
// define the same name, that the winner outranks. Empty when the winner
// replaces nothing from a lower-precedence source.
func overriddenPackSource(winner string, sources []string) string {
	best, bestRank := "", 0
	for _, src := range sources {
		if r := packSourceRank(src); r < packSourceRank(winner) && r > bestRank {
			best, bestRank = src, r
		}
	}
	return best
}

func packSourceRank(source string) int {
	switch source {
	case packs.SourceProject:
		return 3
	case packs.SourceUser:
		return 2
	case packs.SourceBuiltin:
		return 1
	}
	return 0
}

// expandPackSlashCommand expands a leading "/command [args]" prompt into the
// matching pack skill's markdown plus the operator's args. It triggers only
// when the prompt (left-trimmed of spaces/tabs) STARTS with a valid command
// token followed by whitespace or end of string; a mid-sentence "/cmd", an
// unknown command, or a non-slash prompt is returned untouched with a nil
// ref. When several packs define the same command the most specific source
// wins (project > user > builtin), ties broken by pack ID. The injected
// skill body is bounded to skillsBudget (loud marker on truncation; the ref
// carries Truncated/OriginalBytes so the caller can record it). The
// caller keeps the original prompt for the durable transcript.
func (s *Server) expandPackSlashCommand(projectPath, prompt string) (string, *packSkillRef) {
	trimmed := strings.TrimLeft(prompt, " \t")
	if !strings.HasPrefix(trimmed, "/") {
		return prompt, nil
	}
	token, rest := trimmed, ""
	if i := strings.IndexAny(trimmed, " \t\r\n"); i >= 0 {
		token, rest = trimmed[:i], trimmed[i:]
	}
	if !slashCommandTokenRE.MatchString(token) {
		return prompt, nil
	}
	return expandPackSlashCommandFrom(s.discoverPacksForProject(projectPath), token, strings.TrimSpace(rest), prompt)
}

func expandPackSlashCommandFrom(found []packs.LoadedPack, command, args, prompt string) (string, *packSkillRef) {
	var (
		best     *packs.LoadedPack
		bestSkil *packs.ResolvedSkill
		sources  []string
	)
	for i := range found {
		p := &found[i]
		for j := range p.ResolvedSkills {
			sk := &p.ResolvedSkills[j]
			if sk.Command != command {
				continue
			}
			sources = append(sources, p.Source)
			if best == nil {
				best, bestSkil = p, sk
				continue
			}
			rp, rb := packSourceRank(p.Source), packSourceRank(best.Source)
			if rp > rb || (rp == rb && p.Manifest.ID < best.Manifest.ID) {
				best, bestSkil = p, sk
			}
		}
	}
	if best == nil {
		return prompt, nil
	}
	body := bestSkil.Content
	truncated, originalBytes := false, 0
	if len(body) > skillsBudget {
		truncated, originalBytes = true, len(body)
		cut := skillsBudget
		for cut > 0 && !utf8.RuneStart(body[cut]) {
			cut--
		}
		body = body[:cut] + "\n\n[skill truncated at 64 KB]"
	}
	if args == "" {
		args = "Apply the " + command + " skill above to the current workspace."
	}
	// The skill body sits between explicit boundary tags so a (project-supplied)
	// body cannot spoof the "User request:" boundary; a literal closing tag
	// inside the body is neutralised so it cannot end the block early.
	body = strings.ReplaceAll(body, "</pack-skill", "<\\/pack-skill")
	expanded := fmt.Sprintf("<pack-skill command=%q pack_id=%q source=%q>\n%s\n</pack-skill>\n\nUser request:\n%s",
		command, best.Manifest.ID, best.Source, body, args)
	ref := &packSkillRef{PackID: best.Manifest.ID, PackSource: best.Source,
		Command: bestSkil.Command, Name: bestSkil.Name, Description: bestSkil.Description,
		Truncated: truncated, OriginalBytes: originalBytes,
		Overrides: overriddenPackSource(best.Source, sources)}
	return expanded, ref
}

func (s *Server) skillRefs(projectPath string) []skillRef {
	out := []skillRef{}
	onFail := func(path, reason string) {
		s.event("skill.load_failed", eventRefs{}, map[string]any{"path": path, "error": reason})
	}
	for _, f := range collectSkillFiles(filepath.Join(s.dataDir, "skills"), onFail) {
		out = append(out, skillRef{Scope: "user", Name: f.relPath})
	}
	if projectPath != "" {
		for _, f := range collectSkillFiles(filepath.Join(projectPath, ".workbench", "skills"), onFail) {
			out = append(out, skillRef{Scope: "project", Name: f.relPath})
		}
	}
	return out
}

func (s *Server) mcpRefs() []mcpRef {
	out := []mcpRef{}
	for _, srv := range s.store.ListMcpServers() {
		if srv.ArchivedAt != nil {
			continue
		}
		out = append(out, mcpRef{ID: srv.ID, Name: srv.Name, Transport: srv.Transport})
	}
	return out
}

// handleThreadSurface serves GET /api/v1/threads/{id}/surface.
func (s *Server) handleThreadSurface(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	th, ok := s.store.GetThread(id)
	if !ok {
		mapAPIError(w, errNotFound("thread "+id))
		return
	}
	projPath := ""
	projName, repoURL := "", ""
	if proj, ok := s.store.GetProject(th.ProjectID); ok {
		projPath = proj.Path
		projName = proj.Name
		if proj.RepoURL != nil {
			repoURL = *proj.RepoURL
		}
	}
	found := s.discoverPacksForProject(projPath) // mtime-cached pack walk
	writeJSONCompressed(w, r, http.StatusOK, sessionSurface{
		Skills:          s.skillRefs(projPath),
		MCPServers:      s.mcpRefs(),
		BuiltinMCPTools: s.builtinWorkbenchToolNames(th.ParentThreadID != nil),
		PackSkills:      packSkillRefsFrom(found),
		PackLoopPresets: packLoopPresetRefsFrom(found),
		PackSquadRoles:  packSquadRoleRefsFrom(found, projName, projPath, repoURL),
	})
}

// resolveProjectPath returns the project's primary path for a session's
// thread ("" when the thread or project is gone). The skills loader wants
// the primary path, not the worktree.
func (s *Server) resolveProjectPath(threadID string) string {
	th, ok := s.store.GetThread(threadID)
	if !ok {
		return ""
	}
	proj, ok := s.store.GetProject(th.ProjectID)
	if !ok {
		return ""
	}
	return proj.Path
}
