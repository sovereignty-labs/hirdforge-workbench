// Package packs implements Workbench Packs: shareable, pure-data bundles of
// reusable Workbench extensions (themes, skills, loop presets, automation
// templates and MCP server presets).
//
// Doctrine notes (see CLAUDE.md):
//   - Loading a pack is read-only and pure data. Nothing in this package
//     executes a command, spawns a process, or opens a network connection.
//     Loop/automation/MCP entries are *presets*: inert descriptions the
//     operator may later choose to instantiate through the normal, gated
//     paths.
//   - Packs never carry secrets. MCP presets may only declare the *names* of
//     required environment variables (EnvKeys); the manifest decoder rejects
//     unknown fields (so an "env": {"KEY": "value"} map cannot slip in) and
//     the validator rejects secret-looking values in commands, args and URLs.
//   - Failure is loud: every rejected pack surfaces a reason (LoadError /
//     LoadWarning); nothing is silently skipped or substituted.
//
// Manifest format: workbench-pack.json. YAML is NOT supported because no YAML
// parser is in go.mod; a pack that ships only workbench-pack.yaml is rejected
// with an explicit error rather than ignored.
package packs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/automations"
)

// Schema and size limits.
const (
	SchemaVersion = 1

	// ManifestFileName is the pack manifest file inside a pack directory.
	ManifestFileName = "workbench-pack.json"
	// YAMLManifestFileName is recognised only to produce a clear error.
	YAMLManifestFileName = "workbench-pack.yaml"

	// MaxAssetBytes bounds every referenced or inline asset (theme JSON,
	// skill markdown, ...).
	MaxAssetBytes = 256 * 1024
	// MaxManifestBytes bounds the manifest file itself.
	MaxManifestBytes = 1024 * 1024

	MaxLoopIterations      = 20
	MaxLoopWallClockSecond = 3600

	maxEntriesPerKind = 64
	maxNameLen        = 128
	maxDescriptionLen = 2000

	maxBestForEntries = 12
	maxBestForLen     = 64

	// maxSquadSystemPromptLen bounds a squad role's system_prompt (bytes).
	maxSquadSystemPromptLen = 8192
	// SquadMaxRoundsMin / SquadMaxRoundsMax bound an optional role's
	// max_rounds when set (H1-B). 0 means "unset" and keeps the server's
	// default tool-round cap.
	SquadMaxRoundsMin = 10
	SquadMaxRoundsMax = 500
	// maxSquadProjectPrompts bounds a role's project_prompts count;
	// maxSquadProjectPromptMatchLen bounds one match entry.
	maxSquadProjectPrompts        = 16
	maxSquadProjectPromptMatchLen = 128
)

// Squad role workspace strategies.
const (
	SquadWorkspaceWorktree = "worktree"
	SquadWorkspaceRoot     = "root"
)

// Loop kinds.
const (
	LoopVerifyUntilGreen   = "verify-until-green"
	LoopImplementReviewFix = "implement-review-fix"
	LoopQueueDrain         = "queue-drain"
)

// MCP transports.
const (
	TransportStdio = "stdio"
	TransportHTTP  = "http"
	TransportSSE   = "sse"
)

// Pack sources, in ascending precedence.
const (
	SourceBuiltin = "builtin"
	SourceUser    = "user"
	SourceProject = "project"
)

// secretNamePattern matches a flag/key name that names a secret (see
// secretAssignRE).
const secretNamePattern = `-{0,2}(?:[a-z0-9_.-]*(?:api[_-]?key|token|secret|passw(?:or)?d|credential|authorization)[a-z0-9_.-]*|(?:[a-z0-9]+[_.-])*(?:key|auth|pat)(?:[_.-][a-z0-9]+)*)`

var (
	slugRE    = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,63}$`)
	versionRE = regexp.MustCompile(`^\d+\.\d+\.\d+(?:[-+][0-9A-Za-z.+-]+)?$`)
	commandRE = regexp.MustCompile(`^/[a-z0-9][a-z0-9_-]{0,63}$`)
	envKeyRE  = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)

	// A value that is only an env-var reference, e.g. ${GITHUB_TOKEN} or $TOKEN.
	placeholderRE = regexp.MustCompile(`^\$(?:\{[A-Za-z_][A-Za-z0-9_]*\}|[A-Za-z_][A-Za-z0-9_]*)$`)
	// key=value (optionally with leading dashes) where the key names a secret.
	// Names containing api-key/token/secret/password/credential/authorization
	// match anywhere; the short names key/auth/pat only match as whole
	// delimiter-separated words, so --author, --path and --monkey are not
	// mistaken for secrets.
	secretAssignRE = regexp.MustCompile(`(?i)^` + secretNamePattern + `=(.*)$`)
	// A bare flag that names a secret; its *next* arg would be the value.
	secretFlagRE = regexp.MustCompile(`(?i)^` + secretNamePattern + `$`)
	// A header-shaped arg ("X-API-Key: raw", "Authorization: Bearer raw",
	// optionally prefixed by "--header=").
	secretHeaderRE = regexp.MustCompile(`(?i)^(?:-{0,2}[a-z0-9_.-]+=)?\s*(?:[a-z0-9]+-)*(?:api-?key|authorization|auth|token|secret|passw(?:or)?d|credential|key|pat)(?:-[a-z0-9]+)*\s*:\s*(.*)$`)
	// A scheme word that may precede an env placeholder in a header value.
	authSchemeRE = regexp.MustCompile(`(?i)^(?:bearer|basic|token)\s+`)
	// Well-known credential shapes.
	secretShapeRE = regexp.MustCompile(`(?:\bsk-[A-Za-z0-9_-]{16,}|\bgh[pousr]_[A-Za-z0-9]{20,}|\bxox[baprs]-[A-Za-z0-9-]{10,}|\bAKIA[0-9A-Z]{16}\b|\bAIza[0-9A-Za-z_-]{30,}|(?i:bearer\s+[A-Za-z0-9._~+/=-]{8,}))`)
	secretQueryRE = regexp.MustCompile(`(?i)token|key|secret|passw|credential|auth|sig`)
)

// Manifest is the parsed content of a workbench-pack.json (schema_version 1).
type Manifest struct {
	SchemaVersion int    `json:"schema_version"`
	ID            string `json:"id"`
	Name          string `json:"name"`
	Version       string `json:"version"`
	Author        string `json:"author,omitempty"`
	Description   string `json:"description,omitempty"`
	Homepage      string `json:"homepage,omitempty"`

	Themes      []ThemeEntry       `json:"themes,omitempty"`
	Skills      []SkillEntry       `json:"skills,omitempty"`
	Loops       []LoopPreset       `json:"loops,omitempty"`
	Automations []AutomationPreset `json:"automations,omitempty"`
	MCPServers  []MCPServerPreset  `json:"mcp_servers,omitempty"`
	SquadRoles  []SquadRolePreset  `json:"squad_roles,omitempty"`
}

// SquadRolePreset describes a recommended role-to-model routing profile
// for multi-provider swarm orchestration. Pure data — never carries secrets.
type SquadRolePreset struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Role        string   `json:"role"` // e.g. "qb", "systems-backend", "frontend-e2e", "security-auditor", "background"
	Description string   `json:"description,omitempty"`
	Harness     string   `json:"harness,omitempty"`  // e.g. "claude-code", "antigravity", "opencode", "native"
	Model       string   `json:"model,omitempty"`    // e.g. "claude-sonnet-5-5", "claude-opus-5-5", "gemini-4-hydrogen-high"
	BestFor     []string `json:"best_for,omitempty"` // short capability tags, max 12 items, <= 64 chars each

	// SystemPrompt is optional role instructions (multiline allowed, <= 8192 bytes).
	SystemPrompt string `json:"system_prompt,omitempty"`
	// WorkspaceStrategy is optional: "worktree" or "root".
	WorkspaceStrategy string `json:"workspace_strategy,omitempty"`
	// ProjectPrompts are optional repo-scoped supplemental instructions: each
	// entry appends its Prompt to SystemPrompt only when the target project
	// matches (see EffectiveSystemPrompt). Empty (the common case) leaves the
	// role 100% backward compatible.
	ProjectPrompts []SquadRoleProjectPrompt `json:"project_prompts,omitempty"`
	// MaxRounds is the optional per-turn tool-round cap a child running this
	// role gets (H1-B): when > 0 the native loop uses it instead of the
	// server default. 0 (unset) keeps the server's MaxToolRounds. Validated
	// in [SquadMaxRoundsMin, SquadMaxRoundsMax] when non-zero.
	MaxRounds int `json:"max_rounds,omitempty"`
}

// SquadRoleProjectPrompt is one repo-scoped supplemental prompt on a squad
// role. Match entries are compared case-insensitively as exact strings or as
// path.Match globs against the project name, the project path basename, and
// the repo slug parsed from the project's repo URL ("owner/repo" and bare
// "repo").
type SquadRoleProjectPrompt struct {
	// Match lists case-insensitive project names, repo slugs (e.g.
	// "platform/infra"), or path basenames/glob patterns (path.Match) this
	// supplemental prompt applies to.
	Match  []string `json:"match"`
	Prompt string   `json:"prompt"`
}

// EffectiveSystemPrompt returns the role's SystemPrompt with every matching
// ProjectPrompt appended cleanly (blank-line separated). projectPath is
// matched by basename and repoURL is matched by its parsed slug; empty or
// unparseable values simply never match. When ProjectPrompts is empty the
// SystemPrompt is returned unchanged.
func (r SquadRolePreset) EffectiveSystemPrompt(projectName, projectPath, repoURL string) string {
	if len(r.ProjectPrompts) == 0 {
		return r.SystemPrompt
	}
	candidates := []string{}
	if n := strings.TrimSpace(projectName); n != "" {
		candidates = append(candidates, n)
	}
	if b := strings.TrimSpace(filepath.Base(filepath.ToSlash(projectPath))); b != "" {
		candidates = append(candidates, b)
	}
	if slug := repoSlug(repoURL); slug != "" {
		candidates = append(candidates, slug)
	}
	if len(candidates) == 0 {
		return r.SystemPrompt
	}
	out := r.SystemPrompt
	for _, pp := range r.ProjectPrompts {
		if squadRolePromptMatches(pp.Match, candidates) {
			out = strings.TrimRight(out, "\n\r") + "\n\n" + pp.Prompt
		}
	}
	return out
}

// repoSlug parses an "owner/repo" (or bare "repo") slug out of a git URL,
// handling ssh/scp-style ("git@host:owner/repo.git") and scheme-style URLs.
func repoSlug(repoURL string) string {
	s := strings.TrimSpace(repoURL)
	if s == "" {
		return ""
	}
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.Index(s, "@"); i >= 0 {
		s = s[i+1:]
	}
	if i := strings.IndexAny(s, ":"); i >= 0 {
		s = s[i+1:]
	}
	s = strings.TrimPrefix(s, "/")
	if i := strings.Index(s, ".git"); i >= 0 {
		s = s[:i]
	}
	for _, c := range []string{"..", "./", "//"} {
		s = strings.ReplaceAll(s, c, "/")
	}
	parts := []string{}
	for _, p := range strings.Split(s, "/") {
		if p != "" && p != "." {
			parts = append(parts, p)
		}
	}
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return parts[0]
	default:
		return parts[len(parts)-2] + "/" + parts[len(parts)-1]
	}
}

// squadRolePromptMatches reports whether any pattern matches any candidate:
// exact case-insensitive equality, or a case-insensitive path.Match glob.
func squadRolePromptMatches(patterns, candidates []string) bool {
	for _, pat := range patterns {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		for _, cand := range candidates {
			if strings.EqualFold(pat, cand) {
				return true
			}
			ok, err := path.Match(strings.ToLower(pat), strings.ToLower(cand))
			if err == nil && ok {
				return true
			}
		}
	}
	return false
}

// ThemeEntry references a theme definition either as a relative JSON file
// inside the pack or inline. Exactly one of File / Inline must be set.
type ThemeEntry struct {
	ID     string          `json:"id"`
	File   string          `json:"file,omitempty"`
	Inline json.RawMessage `json:"inline,omitempty"`
}

// SkillEntry is a slash-command skill. Exactly one of File (relative .md
// path inside the pack) / Content (inline markdown) must be set.
type SkillEntry struct {
	Name        string `json:"name"`
	Command     string `json:"command"`
	Description string `json:"description,omitempty"`
	File        string `json:"file,omitempty"`
	Content     string `json:"content,omitempty"`
}

// LoopPreset describes a bounded loop template. It is inert data.
// MaxIterations / MaxWallClockSeconds of 0 mean "harness default applies";
// non-zero values are capped (<= 20 and <= 3600 respectively).
type LoopPreset struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Description   string `json:"description,omitempty"`
	Kind          string `json:"kind"`
	VerifyCommand string `json:"verify_command,omitempty"`
	ReviewPrompt  string `json:"review_prompt,omitempty"`
	// ReviewHarness / ReviewModel optionally pin the reviewer to a different
	// harness/model than the implementer (a genuinely cross-model loop).
	// Only valid on implement-review-fix.
	ReviewHarness       string `json:"review_harness,omitempty"`
	ReviewModel         string `json:"review_model,omitempty"`
	MaxIterations       int    `json:"max_iterations,omitempty"`
	MaxWallClockSeconds int    `json:"max_wall_clock_seconds,omitempty"`
}

// AutomationPreset is an inert automation template (trigger -> action).
type AutomationPreset struct {
	ID              string          `json:"id"`
	Name            string          `json:"name"`
	Description     string          `json:"description,omitempty"`
	TriggerEvent    string          `json:"trigger_event"`
	Filter          json.RawMessage `json:"filter,omitempty"`
	ActionKind      string          `json:"action_kind"`
	ActionConfig    json.RawMessage `json:"action_config,omitempty"`
	CooldownSeconds int             `json:"cooldown_seconds,omitempty"`
	MaxFiresPerHour int             `json:"max_fires_per_hour,omitempty"`
}

// MCPServerPreset describes an MCP server the operator may connect. It never
// embeds secret values; EnvKeys only names the env vars the operator must
// provide.
type MCPServerPreset struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Transport   string   `json:"transport"`
	Command     string   `json:"command,omitempty"`
	Args        []string `json:"args,omitempty"`
	URL         string   `json:"url,omitempty"`
	Description string   `json:"description,omitempty"`
	EnvKeys     []string `json:"env_keys,omitempty"`
}

// ParseManifest strictly decodes manifest JSON: unknown fields and trailing
// data are rejected (so e.g. an "env" map of secret values is an error, not
// silently ignored). It does not validate; call ValidateManifest.
func ParseManifest(data []byte) (Manifest, error) {
	var m Manifest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return Manifest{}, fmt.Errorf("decode manifest: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Manifest{}, errors.New("decode manifest: unexpected data after top-level JSON value")
	}
	return m, nil
}

// ValidateManifest checks a manifest in isolation (no filesystem access).
// All problems found are reported together via errors.Join. File references
// are checked lexically here (no "..", no absolute paths); the loader
// additionally enforces symlink containment on the real filesystem.
func ValidateManifest(m Manifest) error {
	v := &validator{}
	v.manifest(m)
	return errors.Join(v.errs...)
}

type validator struct{ errs []error }

func (v *validator) errf(format string, a ...any) {
	v.errs = append(v.errs, fmt.Errorf(format, a...))
}

func (v *validator) manifest(m Manifest) {
	if m.SchemaVersion != SchemaVersion {
		v.errf("schema_version must be %d, got %d", SchemaVersion, m.SchemaVersion)
	}
	if !slugRE.MatchString(m.ID) {
		v.errf("id %q must match %s", m.ID, slugRE)
	}
	v.text("name", m.Name, maxNameLen, true)
	if !versionRE.MatchString(m.Version) {
		v.errf("version %q must be semver-like (e.g. 1.0.0)", m.Version)
	}
	v.text("author", m.Author, maxNameLen, false)
	v.text("description", m.Description, maxDescriptionLen, false)
	if m.Homepage != "" {
		v.httpURL("homepage", m.Homepage)
	}

	v.themes(m.Themes)
	v.skills(m.Skills)
	v.loops(m.Loops)
	v.automations(m.Automations)
	v.mcpServers(m.MCPServers)
	v.squadRoles(m.SquadRoles)
}

func (v *validator) text(field, s string, max int, required bool) {
	if required && strings.TrimSpace(s) == "" {
		v.errf("%s is required", field)
	}
	if len(s) > max {
		v.errf("%s exceeds %d bytes", field, max)
	}
}

func (v *validator) httpURL(field, raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		v.errf("%s %q is not a valid URL: %v", field, raw, err)
		return nil
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		v.errf("%s %q must be an absolute http:// or https:// URL", field, raw)
		return nil
	}
	return u
}

func (v *validator) count(kind string, n int) {
	if n > maxEntriesPerKind {
		v.errf("%s: %d entries exceeds limit of %d", kind, n, maxEntriesPerKind)
	}
}

// uniqueSlug validates an entry ID and tracks duplicates within a category.
func (v *validator) uniqueSlug(kind string, i int, id string, seen map[string]bool) {
	if !slugRE.MatchString(id) {
		v.errf("%s[%d]: id %q must match %s", kind, i, id, slugRE)
		return
	}
	if seen[id] {
		v.errf("%s[%d]: duplicate id %q", kind, i, id)
	}
	seen[id] = true
}

func (v *validator) themes(ts []ThemeEntry) {
	v.count("themes", len(ts))
	seen := map[string]bool{}
	for i, t := range ts {
		v.uniqueSlug("themes", i, t.ID, seen)
		hasFile, hasInline := t.File != "", !emptyRaw(t.Inline)
		switch {
		case hasFile == hasInline:
			v.errf("themes[%d] (%s): exactly one of file / inline is required", i, t.ID)
		case hasFile:
			v.assetPath(fmt.Sprintf("themes[%d].file", i), t.File, ".json")
		default:
			v.rawObject(fmt.Sprintf("themes[%d].inline", i), t.Inline)
		}
	}
}

func (v *validator) skills(ss []SkillEntry) {
	v.count("skills", len(ss))
	names, cmds := map[string]bool{}, map[string]bool{}
	for i, s := range ss {
		v.text(fmt.Sprintf("skills[%d].name", i), s.Name, maxNameLen, true)
		if names[s.Name] && s.Name != "" {
			v.errf("skills[%d]: duplicate name %q", i, s.Name)
		}
		names[s.Name] = true
		if !commandRE.MatchString(s.Command) {
			v.errf("skills[%d]: command %q must match %s", i, s.Command, commandRE)
		} else if cmds[s.Command] {
			v.errf("skills[%d]: duplicate command %q", i, s.Command)
		}
		cmds[s.Command] = true
		v.text(fmt.Sprintf("skills[%d].description", i), s.Description, maxDescriptionLen, false)

		hasFile, hasContent := s.File != "", s.Content != ""
		switch {
		case hasFile == hasContent:
			v.errf("skills[%d] (%s): exactly one of file / content is required", i, s.Name)
		case hasFile:
			v.assetPath(fmt.Sprintf("skills[%d].file", i), s.File, ".md")
		case len(s.Content) > MaxAssetBytes:
			v.errf("skills[%d].content exceeds %d bytes", i, MaxAssetBytes)
		}
	}
}

func (v *validator) loops(ls []LoopPreset) {
	v.count("loops", len(ls))
	seen := map[string]bool{}
	for i, l := range ls {
		v.uniqueSlug("loops", i, l.ID, seen)
		v.text(fmt.Sprintf("loops[%d].name", i), l.Name, maxNameLen, true)
		v.text(fmt.Sprintf("loops[%d].description", i), l.Description, maxDescriptionLen, false)
		switch l.Kind {
		case LoopVerifyUntilGreen:
			if strings.TrimSpace(l.VerifyCommand) == "" {
				v.errf("loops[%d] (%s): kind %s requires verify_command", i, l.ID, l.Kind)
			}
		case LoopImplementReviewFix:
			if strings.TrimSpace(l.ReviewPrompt) == "" {
				v.errf("loops[%d] (%s): kind %s requires review_prompt", i, l.ID, l.Kind)
			}
		case LoopQueueDrain:
		default:
			v.errf("loops[%d] (%s): kind %q must be one of %s, %s, %s", i, l.ID, l.Kind,
				LoopVerifyUntilGreen, LoopImplementReviewFix, LoopQueueDrain)
		}
		for _, f := range []struct{ name, val string }{{"review_harness", l.ReviewHarness}, {"review_model", l.ReviewModel}} {
			if f.val == "" {
				continue
			}
			if l.Kind != LoopImplementReviewFix {
				v.errf("loops[%d] (%s): %s is only allowed on kind %s", i, l.ID, f.name, LoopImplementReviewFix)
				continue
			}
			t := strings.TrimSpace(f.val)
			switch {
			case t == "":
				v.errf("loops[%d] (%s): %s must not be blank", i, l.ID, f.name)
			case len(t) > 128:
				v.errf("loops[%d] (%s): %s exceeds 128 characters", i, l.ID, f.name)
			case strings.IndexFunc(f.val, unicode.IsControl) >= 0:
				v.errf("loops[%d] (%s): %s contains control characters", i, l.ID, f.name)
			case secretShapeRE.MatchString(f.val):
				v.errf("loops[%d] (%s): %s contains a credential-shaped value; packs never carry secrets", i, l.ID, f.name)
			}
		}
		if secretShapeRE.MatchString(l.VerifyCommand) {
			v.errf("loops[%d] (%s): verify_command contains a credential-shaped value; packs never carry secrets", i, l.ID)
		}
		if len(l.VerifyCommand) > maxDescriptionLen || len(l.ReviewPrompt) > MaxAssetBytes {
			v.errf("loops[%d] (%s): verify_command/review_prompt too long", i, l.ID)
		}
		if l.MaxIterations < 0 || l.MaxIterations > MaxLoopIterations {
			v.errf("loops[%d] (%s): max_iterations %d must be within 0..%d", i, l.ID, l.MaxIterations, MaxLoopIterations)
		}
		if l.MaxWallClockSeconds < 0 || l.MaxWallClockSeconds > MaxLoopWallClockSecond {
			v.errf("loops[%d] (%s): max_wall_clock_seconds %d must be within 0..%d", i, l.ID, l.MaxWallClockSeconds, MaxLoopWallClockSecond)
		}
	}
}

func (v *validator) automations(as []AutomationPreset) {
	v.count("automations", len(as))
	seen := map[string]bool{}
	for i, a := range as {
		v.uniqueSlug("automations", i, a.ID, seen)
		v.text(fmt.Sprintf("automations[%d].name", i), a.Name, maxNameLen, true)
		v.text(fmt.Sprintf("automations[%d].description", i), a.Description, maxDescriptionLen, false)
		switch {
		case strings.TrimSpace(a.TriggerEvent) == "":
			v.errf("automations[%d] (%s): trigger_event is required", i, a.ID)
		case !automations.IsValidTriggerEvent(a.TriggerEvent):
			v.errf("automations[%d] (%s): trigger_event %q must be one of %s", i, a.ID, a.TriggerEvent,
				strings.Join(automations.ValidTriggerEvents, ", "))
		}
		switch {
		case strings.TrimSpace(a.ActionKind) == "":
			v.errf("automations[%d] (%s): action_kind is required", i, a.ID)
		case !automations.IsValidActionKind(a.ActionKind):
			v.errf("automations[%d] (%s): action_kind %q must be one of %s", i, a.ID, a.ActionKind,
				strings.Join(automations.ValidActionKinds, ", "))
		}
		v.rawObject(fmt.Sprintf("automations[%d].filter", i), a.Filter)
		v.rawObject(fmt.Sprintf("automations[%d].action_config", i), a.ActionConfig)
		v.actionConfigSecrets(fmt.Sprintf("automations[%d] (%s)", i, a.ID), a.ActionConfig)
		if a.CooldownSeconds < 0 {
			v.errf("automations[%d] (%s): cooldown_seconds must be >= 0", i, a.ID)
		}
		if a.MaxFiresPerHour < 0 {
			v.errf("automations[%d] (%s): max_fires_per_hour must be >= 0", i, a.ID)
		}
	}
}

func (v *validator) mcpServers(ms []MCPServerPreset) {
	v.count("mcp_servers", len(ms))
	seen := map[string]bool{}
	for i, m := range ms {
		p := fmt.Sprintf("mcp_servers[%d] (%s)", i, m.ID)
		v.uniqueSlug("mcp_servers", i, m.ID, seen)
		v.text(fmt.Sprintf("mcp_servers[%d].name", i), m.Name, maxNameLen, true)
		v.text(fmt.Sprintf("mcp_servers[%d].description", i), m.Description, maxDescriptionLen, false)
		switch m.Transport {
		case TransportStdio:
			if strings.TrimSpace(m.Command) == "" {
				v.errf("%s: stdio transport requires command", p)
			}
			if m.URL != "" {
				v.errf("%s: stdio transport must not set url", p)
			}
		case TransportHTTP, TransportSSE:
			if m.URL == "" {
				v.errf("%s: %s transport requires url", p, m.Transport)
			}
			if m.Command != "" || len(m.Args) > 0 {
				v.errf("%s: %s transport must not set command/args", p, m.Transport)
			}
		default:
			v.errf("%s: transport %q must be one of stdio, http, sse", p, m.Transport)
		}
		if m.URL != "" {
			if u := v.httpURL(p+" url", m.URL); u != nil {
				v.urlSecrets(p, u)
			}
		}
		v.secrets(p, m)
		for _, k := range m.EnvKeys {
			if !envKeyRE.MatchString(k) {
				v.errf("%s: env_keys entry %q must be an env var NAME matching %s (never a value)", p, k, envKeyRE)
			}
		}
	}
}

func (v *validator) squadRoles(rs []SquadRolePreset) {
	v.count("squad_roles", len(rs))
	seen := map[string]bool{}
	for i, r := range rs {
		v.uniqueSlug("squad_roles", i, r.ID, seen)
		v.text(fmt.Sprintf("squad_roles[%d].name", i), r.Name, maxNameLen, true)
		if !slugRE.MatchString(r.Role) {
			v.errf("squad_roles[%d] (%s): role %q must match %s", i, r.ID, r.Role, slugRE)
		}
		for _, f := range []struct {
			field, val string
			max        int
		}{
			{"description", r.Description, maxDescriptionLen},
			{"harness", r.Harness, maxNameLen},
			{"model", r.Model, maxNameLen},
		} {
			field := fmt.Sprintf("squad_roles[%d].%s", i, f.field)
			v.text(field, f.val, f.max, false)
			if secretShapeRE.MatchString(f.val) {
				v.errf("%s contains a credential-shaped value; packs never carry secrets", field)
			}
		}
		if r.SystemPrompt != "" {
			field := fmt.Sprintf("squad_roles[%d].system_prompt", i)
			if len(r.SystemPrompt) > maxSquadSystemPromptLen {
				v.errf("%s exceeds %d bytes", field, maxSquadSystemPromptLen)
			}
			if strings.IndexFunc(r.SystemPrompt, func(c rune) bool {
				return (unicode.IsControl(c) && c != '\n' && c != '\r' && c != '\t') || unicode.Is(unicode.Cf, c)
			}) >= 0 {
				v.errf("%s contains disallowed control characters or invisible format characters (only newline, carriage return and tab are allowed)", field)
			}
			if secretShapeRE.MatchString(r.SystemPrompt) {
				v.errf("%s contains a credential-shaped value; packs never carry secrets", field)
			}
		}
		switch r.WorkspaceStrategy {
		case "", SquadWorkspaceWorktree, SquadWorkspaceRoot:
		default:
			v.errf("squad_roles[%d] (%s): workspace_strategy %q must be one of %q, %q", i, r.ID, r.WorkspaceStrategy, SquadWorkspaceWorktree, SquadWorkspaceRoot)
		}
		if len(r.BestFor) > maxBestForEntries {
			v.errf("squad_roles[%d] (%s): best_for has %d entries, limit is %d", i, r.ID, len(r.BestFor), maxBestForEntries)
		}
		for j, tag := range r.BestFor {
			field := fmt.Sprintf("squad_roles[%d].best_for[%d]", i, j)
			switch {
			case strings.TrimSpace(tag) == "":
				v.errf("%s must not be empty", field)
			case len(tag) > maxBestForLen:
				v.errf("%s exceeds %d bytes", field, maxBestForLen)
			}
			if secretShapeRE.MatchString(tag) {
				v.errf("%s contains a credential-shaped value; packs never carry secrets", field)
			}
		}
		v.squadProjectPrompts(i, r)
		if r.MaxRounds != 0 && (r.MaxRounds < SquadMaxRoundsMin || r.MaxRounds > SquadMaxRoundsMax) {
			v.errf("squad_roles[%d] (%s): max_rounds %d out of range (must be 0 or between %d and %d)",
				i, r.ID, r.MaxRounds, SquadMaxRoundsMin, SquadMaxRoundsMax)
		}
	}
}

// squadProjectPrompts validates a role's optional project_prompts: bounded
// entry count, non-empty and bounded match entries, non-empty prompts within
// the same control-char / secret rules as system_prompt, and a total combined
// prompt budget shared with system_prompt.
func (v *validator) squadProjectPrompts(i int, r SquadRolePreset) {
	if len(r.ProjectPrompts) == 0 {
		return
	}
	if len(r.ProjectPrompts) > maxSquadProjectPrompts {
		v.errf("squad_roles[%d] (%s): project_prompts has %d entries, limit is %d", i, r.ID, len(r.ProjectPrompts), maxSquadProjectPrompts)
	}
	total := len(r.SystemPrompt)
	for k, pp := range r.ProjectPrompts {
		field := fmt.Sprintf("squad_roles[%d].project_prompts[%d]", i, k)
		if len(pp.Match) == 0 {
			v.errf("%s: match is required and must not be empty", field)
		}
		for j, m := range pp.Match {
			mfield := fmt.Sprintf("%s.match[%d]", field, j)
			switch {
			case strings.TrimSpace(m) == "":
				v.errf("%s must not be empty", mfield)
			case len(m) > maxSquadProjectPromptMatchLen:
				v.errf("%s exceeds %d bytes", mfield, maxSquadProjectPromptMatchLen)
			case strings.IndexFunc(m, unicode.IsControl) >= 0:
				v.errf("%s contains control characters", mfield)
			}
			if _, err := path.Match(m, "x"); err != nil {
				v.errf("%s is not a valid glob pattern: %v", mfield, err)
			}
			if secretShapeRE.MatchString(m) {
				v.errf("%s contains a credential-shaped value; packs never carry secrets", mfield)
			}
		}
		if strings.TrimSpace(pp.Prompt) == "" {
			v.errf("%s: prompt is required and must not be empty", field)
		}
		if strings.IndexFunc(pp.Prompt, func(c rune) bool {
			return (unicode.IsControl(c) && c != '\n' && c != '\r' && c != '\t') || unicode.Is(unicode.Cf, c)
		}) >= 0 {
			v.errf("%s.prompt contains disallowed control characters or invisible format characters (only newline, carriage return and tab are allowed)", field)
		}
		if secretShapeRE.MatchString(pp.Prompt) {
			v.errf("%s.prompt contains a credential-shaped value; packs never carry secrets", field)
		}
		total += len(pp.Prompt)
	}
	if total > maxSquadSystemPromptLen {
		v.errf("squad_roles[%d] (%s): system_prompt plus project_prompts total %d bytes exceeds %d", i, r.ID, total, maxSquadSystemPromptLen)
	}
}

func (v *validator) urlSecrets(p string, u *url.URL) {
	if u.User != nil {
		v.errf("%s: url must not embed credentials", p)
	}
	for k, vals := range u.Query() {
		if !secretQueryRE.MatchString(k) {
			continue
		}
		for _, val := range vals {
			if val != "" && !placeholderRE.MatchString(val) {
				v.errf("%s: url query parameter %q looks like a raw secret; declare it in env_keys instead", p, k)
			}
		}
	}
}

// secrets rejects raw secret values in command/args. Values that are pure
// env-var references (${NAME} / $NAME) are allowed.
func (v *validator) secrets(p string, m MCPServerPreset) {
	check := func(field, s string) {
		if secretShapeRE.MatchString(s) {
			v.errf("%s: %s contains a credential-shaped value; use env_keys", p, field)
		}
	}
	check("command", m.Command)
	check("url", m.URL)
	for i, a := range m.Args {
		field := fmt.Sprintf("args[%d]", i)
		check(field, a)
		if hm := secretHeaderRE.FindStringSubmatch(a); hm != nil {
			if val := strings.TrimSpace(hm[1]); val != "" && !placeholderRE.MatchString(authSchemeRE.ReplaceAllString(val, "")) {
				v.errf("%s: %s is a header carrying a raw secret value; use env_keys", p, field)
			}
		}
		if sm := secretAssignRE.FindStringSubmatch(a); sm != nil && sm[1] != "" && !placeholderRE.MatchString(sm[1]) {
			v.errf("%s: %s assigns a raw secret value; use env_keys", p, field)
		}
		if secretFlagRE.MatchString(a) && !strings.Contains(a, "=") && i+1 < len(m.Args) {
			if next := m.Args[i+1]; !strings.HasPrefix(next, "-") && !placeholderRE.MatchString(next) {
				v.errf("%s: args[%d] supplies a raw secret value for %s; use env_keys", p, i+1, a)
			}
		}
	}
}

// actionConfigSecrets rejects credential-shaped values in an automation
// preset's action_config: any string value matching a known secret shape, and
// any "url" field that embeds credentials or a raw secret query parameter.
func (v *validator) actionConfigSecrets(p string, raw json.RawMessage) {
	if emptyRaw(raw) || !json.Valid(raw) {
		return // rawObject reports malformed config
	}
	var root any
	if err := json.Unmarshal(raw, &root); err != nil {
		return
	}
	var walk func(path, key string, val any)
	walk = func(path, key string, val any) {
		switch t := val.(type) {
		case map[string]any:
			for k, c := range t {
				walk(path+"."+k, k, c)
			}
		case []any:
			for i, c := range t {
				walk(fmt.Sprintf("%s[%d]", path, i), key, c)
			}
		case string:
			if secretShapeRE.MatchString(t) {
				v.errf("%s: action_config%s contains a credential-shaped value; packs never carry secrets", p, path)
			}
			if strings.EqualFold(key, "url") {
				if u, err := url.Parse(t); err == nil {
					v.urlSecrets(p+" action_config"+path, u)
				}
			}
		}
	}
	walk("", "", root)
}

// assetPath lexically validates a pack-relative file reference.
func (v *validator) assetPath(field, rel, wantExt string) {
	if err := checkRelPath(rel); err != nil {
		v.errf("%s: %v", field, err)
		return
	}
	if !strings.EqualFold(filepath.Ext(rel), wantExt) {
		v.errf("%s: %q must have extension %s", field, rel, wantExt)
	}
}

// rawObject validates an inline JSON value: valid JSON, bounded size, and
// a JSON object. Absent (empty/null) values are skipped by this check.
func (v *validator) rawObject(field string, raw json.RawMessage) {
	if emptyRaw(raw) {
		return
	}
	if len(raw) > MaxAssetBytes {
		v.errf("%s exceeds %d bytes", field, MaxAssetBytes)
		return
	}
	if !json.Valid(raw) {
		v.errf("%s is not valid JSON", field)
		return
	}
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || trimmed[0] != '{' {
		v.errf("%s must be a JSON object", field)
	}
}

func emptyRaw(r json.RawMessage) bool {
	t := bytes.TrimSpace(r)
	return len(t) == 0 || string(t) == "null"
}

// checkRelPath rejects anything that is not a plain, forward-relative path
// that stays inside the pack: empty, absolute, drive-qualified, containing
// backslashes/NUL, or with any ".." component.
func checkRelPath(rel string) error {
	switch {
	case rel == "":
		return errors.New("path is empty")
	case strings.ContainsAny(rel, "\x00\\"):
		return fmt.Errorf("path %q contains a forbidden character", rel)
	case strings.HasPrefix(rel, "/") || filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" || strings.Contains(strings.SplitN(rel, "/", 2)[0], ":"):
		return fmt.Errorf("path %q must be relative to the pack directory", rel)
	}
	for _, part := range strings.Split(rel, "/") {
		if part == ".." {
			return fmt.Errorf("path %q must not contain \"..\"", rel)
		}
	}
	if c := filepath.Clean(filepath.FromSlash(rel)); c == "." || strings.HasPrefix(c, "..") {
		return fmt.Errorf("path %q does not name a file inside the pack", rel)
	}
	return nil
}
