package packs

import (
	"path/filepath"
	"runtime"
	"testing"
)

// TestRepoWorkbenchDevPackValid guarantees the repo-native dogfood pack under
// .workbench/packs/workbench-dev.workbench-pack.json stays valid under
// DiscoverPacks and ValidateManifest as the pack schema evolves.
func TestRepoWorkbenchDevPackValid(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))
	packsDir := filepath.Join(repoRoot, ".workbench", "packs")

	found, warns := DiscoverPacks([]PackRoot{{Source: SourceProject, Path: packsDir}})
	if len(warns) > 0 {
		t.Fatalf("unexpected pack discovery warnings: %+v", warns)
	}
	var devPack *LoadedPack
	for i := range found {
		if found[i].Manifest.ID == "workbench-dev" {
			devPack = &found[i]
			break
		}
	}
	if devPack == nil {
		t.Fatalf("expected workbench-dev pack in %s, found %d packs", packsDir, len(found))
	}
	if devPack.LoadError != "" {
		t.Fatalf("workbench-dev load error: %s", devPack.LoadError)
	}
	if err := ValidateManifest(devPack.Manifest); err != nil {
		t.Fatalf("ValidateManifest failed: %v", err)
	}
	if len(devPack.Manifest.Skills) < 2 {
		t.Errorf("expected at least 2 skills, got %d", len(devPack.Manifest.Skills))
	}
	if len(devPack.Manifest.Loops) < 2 {
		t.Errorf("expected at least 2 loop presets, got %d", len(devPack.Manifest.Loops))
	}
	if len(devPack.Manifest.SquadRoles) < 3 {
		t.Errorf("expected at least 3 squad roles, got %d", len(devPack.Manifest.SquadRoles))
	}
}
