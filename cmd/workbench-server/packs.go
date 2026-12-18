// packs.go adapts pack squad-role presets to the server-side squad-role ref:
// repo-aware prompt scoping so a user-level pack's role can ship
// project_prompts that only fire on the projects they name.
//
// resolvePackSquadRole stays the single resolution entry point (project >
// user > builtin precedence, ties by pack ID) — it now takes the full target
// project so pack-scope prompt selection needs no caller changes: both the
// `task` path (childtasks.go) and thread_launch resolve through it, and the
// returned ref's SystemPrompt is already the project-scoped effective prompt
// (packs.SquadRolePreset.EffectiveSystemPrompt). Roles without
// project_prompts are unaffected — 100% backward compatible.
package main

import (
	"sort"
	"strings"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/packs"
)

// packSquadRoleRefsFrom lists the squad role presets of the given packs, with
// the prompt resolved against projectName/projectPath/repoURL so a project-scoped
// prompt only fires on its matching repositories.
func packSquadRoleRefsFrom(found []packs.LoadedPack, projectName, projectPath, repoURL string) []packSquadRoleRef {
	out := []packSquadRoleRef{}
	for _, p := range found {
		for _, r := range p.Manifest.SquadRoles {
			out = append(out, packSquadRoleRef{
				PackID: p.Manifest.ID, PackSource: p.Source,
				ID: r.ID, Role: r.Role, Name: r.Name, Description: r.Description,
				Harness: r.Harness, Model: r.Model, BestFor: r.BestFor,
				SystemPrompt:      r.EffectiveSystemPrompt(projectName, projectPath, repoURL),
				WorkspaceStrategy: r.WorkspaceStrategy,
				MaxRounds:         r.MaxRounds,
			})
		}
	}
	return out
}

// resolvePackSquadRole resolves roleID across discovered packs for the target
// project using the exact packSkillBeats precedence (project > user > builtin,
// ties broken by pack ID). It also returns the sorted, deduplicated list of all
// available role IDs so callers can produce a loud error naming known roles.
func (s *Server) resolvePackSquadRole(projectPath, roleID string) (*packSquadRoleRef, []string) {
	return s.resolvePackSquadRoleForProject(projectPath, roleID, "", "")
}

// resolvePackSquadRoleForProject resolves roleID with the full project context
// (projectName, repoURL) so repo-scoped project_prompts fire only on their
// matching repositories. projectPath is matched by basename; repoURL is parsed
// into an "owner/repo" or bare "repo" slug.
func (s *Server) resolvePackSquadRoleForProject(projectPath, roleID, projectName, repoURL string) (*packSquadRoleRef, []string) {
	return resolvePackSquadRoleFromProject(s.discoverPacksForProject(projectPath), roleID, projectName, projectPath, repoURL)
}

func resolvePackSquadRoleFrom(found []packs.LoadedPack, roleID string) (*packSquadRoleRef, []string) {
	return resolvePackSquadRoleFromProject(found, roleID, "", "", "")
}

func resolvePackSquadRoleFromProject(found []packs.LoadedPack, roleID, projectName, projectPath, repoURL string) (*packSquadRoleRef, []string) {
	roleID = strings.TrimSpace(roleID)
	var best *packSquadRoleRef
	var sources []string
	seen := make(map[string]struct{})
	for _, ref := range packSquadRoleRefsFrom(found, projectName, projectPath, repoURL) {
		seen[ref.ID] = struct{}{}
		if roleID == "" || ref.ID != roleID {
			continue
		}
		sources = append(sources, ref.PackSource)
		if best == nil || packSkillBeats(ref.PackSource, ref.PackID, best.PackSource, best.PackID) {
			cp := ref
			best = &cp
		}
	}
	if best != nil {
		best.Overrides = overriddenPackSource(best.PackSource, sources)
	}
	avail := make([]string, 0, len(seen))
	for id := range seen {
		avail = append(avail, id)
	}
	sort.Strings(avail)
	return best, avail
}
