package packs

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"unicode/utf8"
)

// ResolvedSkill is a skill with its markdown body loaded.
type ResolvedSkill struct {
	Name        string `json:"name"`
	Command     string `json:"command"`
	Description string `json:"description,omitempty"`
	Content     string `json:"content"`
}

// LoadedPack is a validated pack plus its resolved assets. LoadError is set
// (and the pack must not be used) when loading failed.
type LoadedPack struct {
	Manifest       Manifest          `json:"manifest"`
	Source         string            `json:"source"` // builtin | user | project
	Dir            string            `json:"dir,omitempty"`
	ResolvedThemes []json.RawMessage `json:"resolved_themes,omitempty"`
	ResolvedSkills []ResolvedSkill   `json:"resolved_skills,omitempty"`
	LoadError      string            `json:"load_error,omitempty"`
}

// PackRoot is an ordered discovery root. For SourceBuiltin with an empty
// Path, the in-memory BuiltInStarterPacks are used.
type PackRoot struct {
	Source string
	Path   string
}

// Warning kinds.
const (
	WarnInvalid    = "invalid"    // pack failed to load/validate and was skipped
	WarnUnreadable = "unreadable" // root or entry could not be read
	WarnShadowed   = "shadowed"   // pack overridden by a higher-precedence pack with the same ID
)

// LoadWarning is a non-fatal discovery problem. Discovery never aborts on a
// bad pack; it records one of these so the caller can surface it (event log /
// UI) instead of silently dropping or substituting the pack.
type LoadWarning struct {
	Kind    string `json:"kind"`
	Source  string `json:"source"`
	Path    string `json:"path"`
	PackID  string `json:"pack_id,omitempty"`
	Message string `json:"message"`
}

func (w LoadWarning) String() string {
	return fmt.Sprintf("%s [%s] %s: %s", w.Kind, w.Source, w.Path, w.Message)
}

func sourceRank(s string) int {
	switch s {
	case SourceProject:
		return 3
	case SourceUser:
		return 2
	case SourceBuiltin:
		return 1
	}
	return 0
}

// LoadPackDir loads a pack from a directory containing workbench-pack.json,
// or from a single manifest .json file (which may only use inline assets,
// because it has no pack directory of its own to be contained in).
// Loading is pure data: files are read and parsed, nothing is executed.
//
// On failure it returns a LoadedPack carrying Source/Dir/LoadError together
// with the error, so callers can report which pack failed.
func LoadPackDir(dir, source string) (LoadedPack, error) {
	lp := LoadedPack{Source: source, Dir: dir}
	fail := func(err error) (LoadedPack, error) {
		lp.LoadError = err.Error()
		return lp, err
	}
	if sourceRank(source) == 0 {
		return fail(fmt.Errorf("unknown pack source %q", source))
	}

	info, err := os.Stat(dir) // follows a symlinked pack dir; containment is checked against its real path
	if err != nil {
		return fail(err)
	}

	var manifestPath, root string // root == "" means: no file references allowed
	if info.IsDir() {
		root, err = filepath.EvalSymlinks(dir)
		if err != nil {
			return fail(err)
		}
		manifestPath = filepath.Join(root, ManifestFileName)
		if _, statErr := os.Stat(manifestPath); errors.Is(statErr, fs.ErrNotExist) {
			if _, yErr := os.Stat(filepath.Join(root, YAMLManifestFileName)); yErr == nil {
				return fail(fmt.Errorf("%s: YAML packs are not supported (no YAML parser available); provide %s",
					YAMLManifestFileName, ManifestFileName))
			}
			return fail(fmt.Errorf("no %s in %s", ManifestFileName, dir))
		}
	} else {
		if !strings.EqualFold(filepath.Ext(dir), ".json") {
			return fail(fmt.Errorf("single-file pack %q must be a .json manifest", dir))
		}
		manifestPath = dir
	}

	var data []byte
	if root != "" {
		data, err = readContained(root, ManifestFileName, MaxManifestBytes)
	} else {
		data, err = readRegular(manifestPath, MaxManifestBytes)
	}
	if err != nil {
		return fail(fmt.Errorf("read manifest: %w", err))
	}
	m, err := ParseManifest(data)
	if err != nil {
		return fail(err)
	}
	if err := ValidateManifest(m); err != nil {
		return fail(fmt.Errorf("invalid manifest %q: %w", m.ID, err))
	}
	lp.Manifest = m

	themes, skills, err := resolveAssets(m, root)
	if err != nil {
		return fail(err)
	}
	lp.ResolvedThemes, lp.ResolvedSkills = themes, skills
	return lp, nil
}

// resolveAssets loads theme/skill assets. root == "" (builtin or single-file
// packs) means file references are not permitted.
func resolveAssets(m Manifest, root string) ([]json.RawMessage, []ResolvedSkill, error) {
	var themes []json.RawMessage
	for _, t := range m.Themes {
		if t.File == "" {
			themes = append(themes, append(json.RawMessage(nil), t.Inline...))
			continue
		}
		if root == "" {
			return nil, nil, fmt.Errorf("theme %q: file references require a pack directory", t.ID)
		}
		b, err := readContained(root, t.File, MaxAssetBytes)
		if err != nil {
			return nil, nil, fmt.Errorf("theme %q: %w", t.ID, err)
		}
		if !json.Valid(b) {
			return nil, nil, fmt.Errorf("theme %q: %s is not valid JSON", t.ID, t.File)
		}
		if first := firstNonSpace(b); first != '{' {
			return nil, nil, fmt.Errorf("theme %q: %s must be a JSON object", t.ID, t.File)
		}
		themes = append(themes, json.RawMessage(b))
	}

	var skills []ResolvedSkill
	for _, s := range m.Skills {
		rs := ResolvedSkill{Name: s.Name, Command: s.Command, Description: s.Description, Content: s.Content}
		if s.File != "" {
			if root == "" {
				return nil, nil, fmt.Errorf("skill %q: file references require a pack directory", s.Name)
			}
			b, err := readContained(root, s.File, MaxAssetBytes)
			if err != nil {
				return nil, nil, fmt.Errorf("skill %q: %w", s.Name, err)
			}
			if !utf8.Valid(b) {
				return nil, nil, fmt.Errorf("skill %q: %s is not valid UTF-8", s.Name, s.File)
			}
			rs.Content = string(b)
		}
		skills = append(skills, rs)
	}
	return themes, skills, nil
}

func firstNonSpace(b []byte) byte {
	for _, c := range b {
		switch c {
		case ' ', '\t', '\r', '\n':
		default:
			return c
		}
	}
	return 0
}

// readContained reads root/rel after enforcing that the fully symlink-resolved
// target lies inside root (which must already be symlink-resolved), is a
// regular file, and is at most max bytes.
func readContained(root, rel string, max int64) ([]byte, error) {
	if err := checkRelPath(rel); err != nil {
		return nil, err
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return nil, fmt.Errorf("resolve %q: %w", rel, err)
	}
	within, err := filepath.Rel(root, resolved)
	if err != nil || within == ".." || strings.HasPrefix(within, ".."+string(filepath.Separator)) || filepath.IsAbs(within) {
		return nil, fmt.Errorf("%q resolves outside the pack directory", rel)
	}
	return readRegular(resolved, max)
}

// readRegular reads a regular file, refusing anything over max bytes. The size
// is enforced both from stat and while reading, so a file that grows after the
// stat cannot exceed the bound.
func readRegular(path string, max int64) ([]byte, error) {
	// Refuse FIFOs, sockets and devices BEFORE opening: opening a FIFO for
	// reading blocks until a writer appears, which would hang discovery (and
	// so every packs endpoint) on one hostile directory entry.
	pre, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !pre.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	// O_NONBLOCK closes the stat->open race: if the path is swapped for a FIFO
	// in between, the open returns immediately and the post-open check below
	// rejects it.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	if fi.Size() > max {
		return nil, fmt.Errorf("%s is %d bytes, exceeds the %d byte limit", filepath.Base(path), fi.Size(), max)
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%s exceeds the %d byte limit", filepath.Base(path), max)
	}
	return b, nil
}

// DiscoverPacks loads packs from the given roots. Precedence is by source,
// project > user > builtin (not by slice position); among roots of equal
// source, the earlier one wins. Packs are deduplicated by manifest ID, the
// winner is returned, and every displaced or broken pack is reported as a
// LoadWarning. A bad pack never prevents other packs from loading.
// A missing root directory is normal (e.g. no ~/.workbench/packs yet) and is
// not a warning. The result is sorted by pack ID.
func DiscoverPacks(roots []PackRoot) ([]LoadedPack, []LoadWarning) {
	var (
		warns []LoadWarning
		cands []candidate
	)
	for ri, r := range roots {
		if sourceRank(r.Source) == 0 {
			warns = append(warns, LoadWarning{Kind: WarnInvalid, Source: r.Source, Path: r.Path,
				Message: fmt.Sprintf("unknown pack source %q; root ignored", r.Source)})
			continue
		}
		if r.Source == SourceBuiltin && r.Path == "" {
			for _, p := range BuiltInStarterPacks() {
				if p.LoadError != "" {
					warns = append(warns, LoadWarning{Kind: WarnInvalid, Source: p.Source, Path: "builtin:" + p.Manifest.ID,
						PackID: p.Manifest.ID, Message: p.LoadError})
					continue
				}
				cands = append(cands, candidate{pack: p, path: "builtin:" + p.Manifest.ID, rootIdx: ri})
			}
			continue
		}
		// Resolve the root once: every symlinked entry must stay inside it.
		realRoot, err := filepath.EvalSymlinks(r.Path)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				warns = append(warns, LoadWarning{Kind: WarnUnreadable, Source: r.Source, Path: r.Path, Message: err.Error()})
			}
			continue
		}
		entries, err := os.ReadDir(realRoot)
		if err != nil {
			warns = append(warns, LoadWarning{Kind: WarnUnreadable, Source: r.Source, Path: r.Path, Message: err.Error()})
			continue
		}
		for _, e := range entries { // ReadDir is sorted by name: deterministic
			path := filepath.Join(r.Path, e.Name())
			if strings.HasPrefix(e.Name(), ".") {
				continue
			}
			isPackDir := e.IsDir()
			if e.Type()&fs.ModeSymlink != 0 {
				// A symlinked entry (single-file manifest or pack directory) is
				// only honoured when it resolves INSIDE the discovery root; one
				// that escapes it, or dangles, is rejected loudly, never loaded.
				resolved, rerr := filepath.EvalSymlinks(path)
				if rerr != nil {
					warns = append(warns, LoadWarning{Kind: WarnInvalid, Source: r.Source, Path: path,
						Message: fmt.Sprintf("symlinked entry cannot be resolved (dangling?): %v", rerr)})
					continue
				}
				if st, serr := os.Stat(resolved); serr == nil && st.IsDir() {
					isPackDir = true
				}
				looksLikePack := (isPackDir && hasManifest(resolved)) || (!isPackDir && strings.HasSuffix(e.Name(), ".workbench-pack.json"))
				if !looksLikePack {
					continue
				}
				if !insideRoot(realRoot, resolved) {
					warns = append(warns, LoadWarning{Kind: WarnInvalid, Source: r.Source, Path: path,
						Message: fmt.Sprintf("symlinked pack resolves outside the %s packs root (%s); refusing to load it", r.Source, resolved)})
					continue
				}
			}
			isManifestFile := !isPackDir && strings.HasSuffix(e.Name(), ".workbench-pack.json")
			if isPackDir {
				if !hasManifest(path) {
					continue // not a pack; nothing was degraded
				}
			} else if !isManifestFile {
				continue
			}
			lp, err := LoadPackDir(path, r.Source)
			if err != nil {
				warns = append(warns, LoadWarning{Kind: WarnInvalid, Source: r.Source, Path: path,
					PackID: lp.Manifest.ID, Message: err.Error()})
				continue
			}
			cands = append(cands, candidate{pack: lp, path: path, rootIdx: ri})
		}
	}

	// Highest precedence first; stable on discovery order for equal source.
	sort.SliceStable(cands, func(i, j int) bool {
		ri, rj := sourceRank(cands[i].pack.Source), sourceRank(cands[j].pack.Source)
		if ri != rj {
			return ri > rj
		}
		return cands[i].rootIdx < cands[j].rootIdx
	})
	winners := map[string]candidate{}
	var out []LoadedPack
	for _, c := range cands {
		id := c.pack.Manifest.ID
		if w, dup := winners[id]; dup {
			warns = append(warns, LoadWarning{Kind: WarnShadowed, Source: c.pack.Source, Path: c.path, PackID: id,
				Message: fmt.Sprintf("pack %q is overridden by %s pack at %s", id, w.pack.Source, w.path)})
			continue
		}
		winners[id] = c
		out = append(out, c.pack)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Manifest.ID < out[j].Manifest.ID })
	return out, warns
}

// insideRoot reports whether resolved lies strictly inside realRoot (both
// already symlink-resolved).
func insideRoot(realRoot, resolved string) bool {
	rel, err := filepath.Rel(realRoot, resolved)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

type candidate struct {
	pack    LoadedPack
	path    string
	rootIdx int
}

func hasManifest(dir string) bool {
	for _, n := range []string{ManifestFileName, YAMLManifestFileName} {
		if _, err := os.Stat(filepath.Join(dir, n)); err == nil {
			return true
		}
	}
	return false
}

// BuiltInStarterPacks returns the packs shipped with the binary. They are
// defined in code with inline content only (no filesystem access) and are
// validated through the same path as user packs; a failure is reported in
// LoadError rather than hidden.
func BuiltInStarterPacks() []LoadedPack {
	manifests := []Manifest{goCraftManifest(), prHygieneManifest(), multiModelSquadManifest()}
	out := make([]LoadedPack, 0, len(manifests))
	for _, m := range manifests {
		lp := LoadedPack{Manifest: m, Source: SourceBuiltin}
		if err := ValidateManifest(m); err != nil {
			lp.LoadError = fmt.Sprintf("invalid built-in pack %q: %v", m.ID, err)
		} else if themes, skills, err := resolveAssets(m, ""); err != nil {
			lp.LoadError = err.Error()
		} else {
			lp.ResolvedThemes, lp.ResolvedSkills = themes, skills
		}
		out = append(out, lp)
	}
	return out
}

func goCraftManifest() Manifest {
	return Manifest{
		SchemaVersion: SchemaVersion,
		ID:            "hirdforge-go-craft",
		Name:          "Hirdforge Go Craft",
		Version:       "1.0.0",
		Author:        "Hirdforge",
		Description:   "Go project hygiene: a verify-until-green loop and a /go-audit skill.",
		Loops: []LoopPreset{{
			ID:                  "go-verify",
			Name:                "Go verify until green",
			Description:         "Build, vet and test until the tree is green.",
			Kind:                LoopVerifyUntilGreen,
			VerifyCommand:       "go build ./... && go vet ./... && go test -race ./...",
			MaxIterations:       8,
			MaxWallClockSeconds: 1800,
		}},
		Skills: []SkillEntry{{
			Name:        "Go audit",
			Command:     "/go-audit",
			Description: "Audit the current Go change for common correctness and safety problems.",
			Content: `# Go audit

Review the current change as a Go specialist. Do not edit files; report findings.

1. Errors: every returned error is checked, wrapped with %w, and not logged-and-returned.
2. Concurrency: goroutine lifetimes are bounded by a context or WaitGroup; shared state is guarded; run the tests with -race.
3. Resources: files, response bodies and rows are closed on every path (defer immediately after the error check).
4. Context: exported blocking functions take a context.Context first and honour cancellation.
5. API surface: no new exported identifiers without a caller; doc comments start with the identifier name.
6. Tests: every behavior change has a test, including a negative case.

Report each finding as file:line, severity (blocker/major/nit) and a one-line fix.
`,
		}},
	}
}

func prHygieneManifest() Manifest {
	return Manifest{
		SchemaVersion: SchemaVersion,
		ID:            "hirdforge-pr-hygiene",
		Name:          "Hirdforge PR Hygiene",
		Version:       "1.0.0",
		Author:        "Hirdforge",
		Description:   "Pull-request discipline: an implement-review-fix loop, a failed-check automation template and a /pr-checklist skill.",
		Loops: []LoopPreset{{
			ID:          "pr-review-fix",
			Name:        "Implement, review, fix",
			Description: "Implement the change, review the diff critically, then fix what the review found.",
			Kind:        LoopImplementReviewFix,
			ReviewPrompt: "Review the diff against the task as a skeptical maintainer. " +
				"List concrete defects (correctness, missing tests, scope creep) with file:line. Begin your final verdict with APPROVED or NO_ISSUES only if there are none.",
			MaxIterations:       5,
			MaxWallClockSeconds: 1800,
		}},
		Automations: []AutomationPreset{{
			ID:              "pr-check-failed-triage",
			Name:            "Triage failed PR checks",
			Description:     "When a PR check fails, open a triage turn that proposes a fix. The fix still passes through the normal held-step gate.",
			TriggerEvent:    "pr.check_failed",
			Filter:          json.RawMessage(`{}`),
			ActionKind:      "enqueue_message",
			ActionConfig:    json.RawMessage(`{"prompt":"A check failed on this pull request. Read the failure log, identify the root cause and propose a minimal fix."}`),
			CooldownSeconds: 300,
			MaxFiresPerHour: 6,
		}},
		Skills: []SkillEntry{{
			Name:        "PR checklist",
			Command:     "/pr-checklist",
			Description: "Run a pre-submission checklist over the current branch.",
			Content: `# PR checklist

Before this branch is proposed, verify and report pass/fail for each item:

- [ ] The change does one thing; unrelated edits are split out.
- [ ] Every behavior change has a test, and the tests pass locally.
- [ ] No secrets, tokens or machine-local paths in the diff.
- [ ] Commit messages are small, single-concern and reference the task ID.
- [ ] The description states what changed, why, and how it was verified.
- [ ] Follow-ups that were out of scope are noted rather than silently included.
`,
		}},
	}
}

func multiModelSquadManifest() Manifest {
	return Manifest{
		SchemaVersion: SchemaVersion,
		ID:            "hirdforge-multi-model-squad",
		Name:          "Hirdforge Multi-Model Squad",
		Version:       "1.0.0",
		Author:        "Hirdforge",
		Description:   "Wave-balanced multi-provider orchestration preset: fast UI/E2E lanes, defensive systems backend lanes, and cross-model Opus security audits.",
		SquadRoles: []SquadRolePreset{
			{
				ID: "qb", Name: "Orchestrator (QB)", Role: "qb",
				Harness: "antigravity", Model: "gemini-4-neon-high",
				BestFor:           []string{"wave-planning", "integration", "pr-flow"},
				SystemPrompt:      "You are the orchestrator (QB). Plan work as balanced waves of sub-tasks with zero-overlap file ownership, delegate each lane to the best-suited role, integrate the results, and own the PR flow. Do not implement lane work yourself; verify every handoff (commit SHA, files changed, passing tests) before merging.",
				WorkspaceStrategy: "worktree",
			},
			{
				ID: "systems-backend", Name: "Systems & Backend", Role: "systems-backend",
				Harness: "claude-code", Model: "claude-sonnet-5-5",
				BestFor:           []string{"go-engines", "concurrency", "http-apis", "race-tests"},
				SystemPrompt:      "You are the systems and backend engineer. Work only on the files your task owns. Keep changes small and deterministic, handle errors loudly, never degrade silently, and ship tests with every behavior change (run with -race). Finish by committing and reporting the commit SHA, files changed, and test results.",
				WorkspaceStrategy: "worktree",
			},
			{
				ID: "frontend-e2e", Name: "Frontend & E2E", Role: "frontend-e2e",
				Harness: "antigravity", Model: "gemini-4-hydrogen-high",
				BestFor:           []string{"react-ui", "typescript", "playwright-e2e", "css-tokens"},
				SystemPrompt:      "You are the frontend and E2E engineer. Work only on the UI files your task owns, follow the existing design tokens, and cover changes with executable tests. Verify affected flows end to end. Finish by committing and reporting the commit SHA, files changed, and test results.",
				WorkspaceStrategy: "worktree",
			},
			{
				ID: "security-auditor", Name: "Cross-Model Security Auditor", Role: "security-auditor",
				Harness: "claude-code", Model: "claude-opus-5-5",
				BestFor:           []string{"security-review", "concurrency-audit", "coupled-refactors"},
				SystemPrompt:      "You are a skeptical cross-model security and concurrency auditor. Review the diff for correctness, races, injection, secret leakage, and escapes from the worktree boundary. Report concrete defects with file:line and a failing scenario; do not edit code. Begin your verdict with APPROVED only if you find no issues.",
				WorkspaceStrategy: "worktree",
			},
		},
		Loops: []LoopPreset{{
			ID:          "cross-model-audit-loop",
			Name:        "Cross-model implement, audit, fix",
			Description: "Implement with one model, audit the diff with a different model family, then fix what the audit found.",
			Kind:        LoopImplementReviewFix,
			// Genuinely cross-model: the audit runs on a different harness/model
			// than the implementer.
			ReviewHarness: "claude-code",
			ReviewModel:   "claude-opus-5-5",
			ReviewPrompt: "Audit the diff as a skeptical reviewer from a different model family than the implementer. " +
				"List concrete defects (correctness, concurrency, security, missing tests) with file:line. Begin your final verdict with APPROVED or NO_ISSUES only if there are none.",
			MaxIterations:       4,
			MaxWallClockSeconds: 1800,
		}},
		Skills: []SkillEntry{
			{
				Name:        "Wave plan",
				Command:     "/wave-plan",
				Description: "Split a task into balanced waves with zero-overlap file ownership.",
				Content: `# Wave plan

Plan the work as parallel waves of sub-tasks. Do not edit files; produce the plan.

- [ ] Each sub-task lists the exact files it may edit; no file appears in two sub-tasks of the same wave.
- [ ] Shared files (registries, routers, schemas) are owned by exactly one sub-task, or deferred to the integrator.
- [ ] Waves are balanced: comparable size and risk per lane, so no lane idles waiting on another.
- [ ] Dependencies between sub-tasks are explicit; dependent work lands in a later wave.
- [ ] Every sub-task names its verification command and expected result.
- [ ] Route each lane to the role best suited to it (backend, frontend/E2E, security audit).
`,
			},
			{
				Name:        "QB Orchestrator",
				Command:     "/qb",
				Description: "Run end-to-end multi-model Quarterback wave execution: zero-overlap delegation, Opus adversarial audit, hardening, verification gates, and PR delivery.",
				Content: `# QB Orchestrator

Act as the Quarterback (QB): own scope, wave design, file-ownership boundaries, integration, verification gates, and PR delivery while delegating implementation and adversarial audit lanes to specialized models.

## 1. Baseline & Branch Discipline
- Start from an up-to-date base branch in a dedicated worktree/branch; never work directly on main or mutate an active daily-driver server.
- Inspect the repo's test commands, linters, CI workflow, and security/design invariants before launching Wave 1 so every lane receives exact constraints upfront.

## 2. Fast Balanced Waves (Zero-Overlap Ownership)
- Target 2-4 minute parallel lanes; every lane gets an explicit list of owned files. No file appears in two lanes of the same wave.
- Defer shared touchpoints (routers, registries, schemas, dist bundles) to a single designated lane or a short QB integration step after the wave lands.
- Every delegated lane specifies: owned files, acceptance criteria/edge cases, and the exact verification command to run before reporting back.
- Launch waves asynchronously and never poll in a loop; integrate cleanly with one commit per logical unit (or inspect child diffs and Apply / Apply all).

## 3. Multi-Model Role Routing
- **QB / Integrator (gemini-4-neon-high):** planning, shared wiring, gates, PR lifecycle.
- **Systems / Backend / Infra (claude-sonnet-5-5):** backend engines, concurrency, security, infra scripts, race tests.
- **Frontend / UI / E2E (gemini-4-hydrogen-high):** React/TS UI, locked design tokens, Playwright/browser E2E.
- **Docs / Chores (fast model):** ADRs, decision logs, READMEs.
- **Adversarial Auditor (claude-opus-5-5, read-only):** mandatory cross-model review over origin/main..HEAD.

## 4. Cross-Model Audit & Hardening Wave
- Before opening the PR on non-trivial work, run a read-only Opus audit classifying P0 (security/data-loss, reproduced where possible), P1 (bugs/races/edge cases), and P2 (polish).
- Fix all P0 and P1 findings in a file-disjoint hardening wave with regression tests for every vector.

## 5. Verification Gates & Root-Cause CI
- Run static checks, unit/race tests, secret scan (gitleaks on origin/main..HEAD), build/conformance/E2E gates, and verify a clean working tree (no leftover symlinks or temp artifacts).
- Open and link the PR with exact verification results. Fix any CI failure at its root cause (never blind-retry races or ignore fixable CVEs).
`,
			},
		},
	}
}
