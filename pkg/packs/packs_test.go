package packs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/automations"
)

func validManifest() Manifest {
	return Manifest{
		SchemaVersion: 1,
		ID:            "my-pack",
		Name:          "My Pack",
		Version:       "1.2.3",
		Homepage:      "https://example.com/pack",
		Themes:        []ThemeEntry{{ID: "dusk", Inline: json.RawMessage(`{"bg":"#000"}`)}},
		Skills:        []SkillEntry{{Name: "Review", Command: "/review", Content: "# hi"}},
		Loops: []LoopPreset{{ID: "verify", Name: "Verify", Kind: LoopVerifyUntilGreen, VerifyCommand: "go test ./...",
			MaxIterations: 20, MaxWallClockSeconds: 3600}},
		Automations: []AutomationPreset{{ID: "auto", Name: "Auto", TriggerEvent: "pr.check_failed", ActionKind: "enqueue_message",
			Filter: json.RawMessage(`{}`), ActionConfig: json.RawMessage(`{"x":1}`)}},
		MCPServers: []MCPServerPreset{
			{ID: "fs", Name: "FS", Transport: TransportStdio, Command: "mcp-fs", Args: []string{"--root", "."}, EnvKeys: []string{"FS_TOKEN"}},
			{ID: "remote", Name: "Remote", Transport: TransportHTTP, URL: "https://mcp.example.com/v1"},
		},
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeManifest(t *testing.T, dir string, m Manifest) {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, ManifestFileName), string(b))
}

func TestValidateManifest_Valid(t *testing.T) {
	if err := ValidateManifest(validManifest()); err != nil {
		t.Fatalf("expected valid, got %v", err)
	}
}

func TestValidateManifest_Rejections(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Manifest)
		want   string
	}{
		{"schema", func(m *Manifest) { m.SchemaVersion = 2 }, "schema_version"},
		{"bad id", func(m *Manifest) { m.ID = "Bad ID" }, "id"},
		{"short id", func(m *Manifest) { m.ID = "a" }, "id"},
		{"no name", func(m *Manifest) { m.Name = " " }, "name is required"},
		{"bad version", func(m *Manifest) { m.Version = "latest" }, "semver"},
		{"homepage scheme", func(m *Manifest) { m.Homepage = "javascript:alert(1)" }, "homepage"},
		{"homepage ftp", func(m *Manifest) { m.Homepage = "ftp://x.example" }, "homepage"},
		{"theme neither", func(m *Manifest) { m.Themes[0].Inline = nil }, "exactly one"},
		{"theme both", func(m *Manifest) { m.Themes[0].File = "t.json" }, "exactly one"},
		{"theme inline not object", func(m *Manifest) { m.Themes[0].Inline = json.RawMessage(`[1]`) }, "JSON object"},
		{"theme dotdot", func(m *Manifest) { m.Themes[0].Inline = nil; m.Themes[0].File = "../t.json" }, ".."},
		{"theme nested dotdot", func(m *Manifest) { m.Themes[0].Inline = nil; m.Themes[0].File = "a/../../t.json" }, ".."},
		{"theme abs", func(m *Manifest) { m.Themes[0].Inline = nil; m.Themes[0].File = "/etc/passwd" }, "relative"},
		{"theme backslash", func(m *Manifest) { m.Themes[0].Inline = nil; m.Themes[0].File = `a\..\b.json` }, "forbidden"},
		{"theme drive", func(m *Manifest) { m.Themes[0].Inline = nil; m.Themes[0].File = `C:/x.json` }, "relative"},
		{"theme ext", func(m *Manifest) { m.Themes[0].Inline = nil; m.Themes[0].File = "t.txt" }, "extension"},
		{"theme dup", func(m *Manifest) { m.Themes = append(m.Themes, m.Themes[0]) }, "duplicate"},
		{"skill dotdot", func(m *Manifest) { m.Skills[0].Content = ""; m.Skills[0].File = "../s.md" }, ".."},
		{"skill abs", func(m *Manifest) { m.Skills[0].Content = ""; m.Skills[0].File = "/s.md" }, "relative"},
		{"skill cmd", func(m *Manifest) { m.Skills[0].Command = "review" }, "command"},
		{"skill neither", func(m *Manifest) { m.Skills[0].Content = "" }, "exactly one"},
		{"skill content too big", func(m *Manifest) { m.Skills[0].Content = strings.Repeat("x", MaxAssetBytes+1) }, "exceeds"},
		{"loop kind", func(m *Manifest) { m.Loops[0].Kind = "forever" }, "kind"},
		{"loop iterations", func(m *Manifest) { m.Loops[0].MaxIterations = 21 }, "max_iterations"},
		{"loop negative iterations", func(m *Manifest) { m.Loops[0].MaxIterations = -1 }, "max_iterations"},
		{"loop wall clock", func(m *Manifest) { m.Loops[0].MaxWallClockSeconds = 3601 }, "max_wall_clock"},
		{"loop verify missing", func(m *Manifest) { m.Loops[0].VerifyCommand = "" }, "verify_command"},
		{"loop review missing", func(m *Manifest) { m.Loops[0].Kind = LoopImplementReviewFix }, "review_prompt"},
		{"automation trigger", func(m *Manifest) { m.Automations[0].TriggerEvent = "" }, "trigger_event"},
		{"automation filter", func(m *Manifest) { m.Automations[0].Filter = json.RawMessage(`{bad`) }, "valid JSON"},
		{"automation cooldown", func(m *Manifest) { m.Automations[0].CooldownSeconds = -1 }, "cooldown"},
		{"mcp transport", func(m *Manifest) { m.MCPServers[0].Transport = "carrier-pigeon" }, "transport"},
		{"mcp stdio no command", func(m *Manifest) { m.MCPServers[0].Command = "" }, "requires command"},
		{"mcp http no url", func(m *Manifest) { m.MCPServers[1].URL = "" }, "requires url"},
		{"mcp url scheme", func(m *Manifest) { m.MCPServers[1].URL = "file:///etc/passwd" }, "http"},
		{"mcp url creds", func(m *Manifest) { m.MCPServers[1].URL = "https://user:pw@mcp.example.com/" }, "credentials"},
		{"mcp url query secret", func(m *Manifest) { m.MCPServers[1].URL = "https://mcp.example.com/?api_key=abc123" }, "raw secret"},
		{"mcp env value not name", func(m *Manifest) { m.MCPServers[0].EnvKeys = []string{"TOKEN=abc"} }, "env_keys"},
		{"mcp env lowercase", func(m *Manifest) { m.MCPServers[0].EnvKeys = []string{"ghp" + "_" + "abcdefghijklmnopqrstuvwx"} }, "env_keys"},
		{"mcp arg secret assign", func(m *Manifest) { m.MCPServers[0].Args = []string{"--api-" + "key=abc123"} }, "raw secret"},
		{"mcp arg secret flag", func(m *Manifest) { m.MCPServers[0].Args = []string{"--token", "abc123"} }, "raw secret"},
		{"mcp arg secret shape", func(m *Manifest) { m.MCPServers[0].Args = []string{"ghp" + "_" + "abcdefghijklmnopqrstuvwxyz0123"} }, "credential-shaped"},
		{"mcp arg bearer", func(m *Manifest) { m.MCPServers[0].Args = []string{"Bear" + "er " + "abcdefghijkl"} }, "credential-shaped"},
		{"mcp arg auth assign", func(m *Manifest) { m.MCPServers[0].Args = []string{"--auth=abc123"} }, "raw secret"},
		{"mcp arg key assign", func(m *Manifest) { m.MCPServers[0].Args = []string{"--access-key=abc123"} }, "raw secret"},
		{"mcp arg pat assign", func(m *Manifest) { m.MCPServers[0].Args = []string{"--pat=abc123"} }, "raw secret"},
		{"mcp arg key flag", func(m *Manifest) { m.MCPServers[0].Args = []string{"--key", "abc123"} }, "raw secret"},
		{"mcp arg api key header", func(m *Manifest) { m.MCPServers[0].Args = []string{"-H", "X-API-" + "Key: abc123"} }, "header"},
		{"mcp arg authorization header", func(m *Manifest) { m.MCPServers[0].Args = []string{"Authoriz" + "ation: Basic " + "dXNlcjpwdw=="} }, "header"},
		{"mcp arg header flag form", func(m *Manifest) { m.MCPServers[0].Args = []string{"--header=Authoriz" + "ation: " + "hunter2"} }, "header"},
		{"loop verify secret", func(m *Manifest) {
			m.Loops[0].VerifyCommand = "curl -H 'Authoriz" + "ation: Bear" + "er " + "abcdefghijkl' x"
		}, "credential-shaped"},
		{"loop verify ghp", func(m *Manifest) { m.Loops[0].VerifyCommand = "GH=ghp" + "_" + "abcdefghijklmnopqrstuvwxyz0123 make" }, "credential-shaped"},
		{"automation config secret shape", func(m *Manifest) {
			m.Automations[0].ActionConfig = json.RawMessage(`{"prompt":"use ghp` + `_` + `abcdefghijklmnopqrstuvwxyz0123"}`)
		}, "credential-shaped"},
		{"automation config nested secret", func(m *Manifest) {
			m.Automations[0].ActionConfig = json.RawMessage(`{"a":{"b":["sk` + `-` + `abcdefghijklmnopqrstuvwx"]}}`)
		}, "credential-shaped"},
		{"automation url creds", func(m *Manifest) {
			m.Automations[0].ActionKind = "webhook_notify"
			m.Automations[0].ActionConfig = json.RawMessage(`{"url":"https://user:pw@hooks.example.com/x"}`)
		}, "credentials"},
		{"automation url secret query", func(m *Manifest) {
			m.Automations[0].ActionKind = "webhook_notify"
			m.Automations[0].ActionConfig = json.RawMessage(`{"url":"https://hooks.example.com/x?token=abc123"}`)
		}, "raw secret"},
		{"automation bad trigger", func(m *Manifest) { m.Automations[0].TriggerEvent = "not.a.real.event" }, "trigger_event"},
		{"automation bad action", func(m *Manifest) { m.Automations[0].ActionKind = "rm_rf" }, "action_kind"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := validManifest()
			tc.mutate(&m)
			err := ValidateManifest(m)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err, tc.want)
			}
		})
	}
}

func TestValidateManifest_AllowsEnvPlaceholdersAndAuthorFlag(t *testing.T) {
	m := validManifest()
	m.MCPServers[0].Args = []string{"--token=${FS_TOKEN}", "--author", "kit", "--token", "$FS_TOKEN"}
	m.MCPServers[1].URL = "https://mcp.example.com/?token=${REMOTE_TOKEN}"
	if err := ValidateManifest(m); err != nil {
		t.Fatalf("env-var references must be allowed: %v", err)
	}
}

func TestValidateManifest_AllowsBenignLookalikes(t *testing.T) {
	m := validManifest()
	m.MCPServers[0].Args = []string{"--path=/srv/data", "--author=kit", "--monkey=1", "--keyboard", "us",
		"-H", "X-API-Key: ${MCP_KEY}", "Authorization: Bearer ${MCP_TOKEN}", "--pat", "${GH_PAT}", "Content-Type: application/json"}
	m.Automations[0].ActionKind = "webhook_notify"
	m.Automations[0].ActionConfig = json.RawMessage(`{"url":"https://hooks.example.com/x?token=${HOOK_TOKEN}"}`)
	if err := ValidateManifest(m); err != nil {
		t.Fatalf("benign values must pass: %v", err)
	}
}

func TestValidateManifest_AcceptsEveryEngineTriggerAndAction(t *testing.T) {
	for _, trig := range automations.ValidTriggerEvents {
		for _, act := range automations.ValidActionKinds {
			m := validManifest()
			m.Automations[0].TriggerEvent, m.Automations[0].ActionKind = trig, act
			if err := ValidateManifest(m); err != nil {
				t.Errorf("%s/%s: %v", trig, act, err)
			}
		}
	}
}

func TestParseManifest_Strict(t *testing.T) {
	// An "env" map of raw secret values is an unknown field and must be rejected, not ignored.
	bad := `{"schema_version":1,"id":"p1","name":"P","version":"1.0.0",
	  "mcp_servers":[{"id":"s1","name":"S","transport":"stdio","command":"x","env":{"API_KEY":"sk-live-123"}}]}`
	if _, err := ParseManifest([]byte(bad)); err == nil {
		t.Fatal("unknown field env must be rejected")
	}
	if _, err := ParseManifest([]byte(`{"schema_version":1} {"x":1}`)); err == nil {
		t.Fatal("trailing data must be rejected")
	}
	if _, err := ParseManifest([]byte(`not json`)); err == nil {
		t.Fatal("garbage must be rejected")
	}
}

func TestLoadPackDir_ValidWithAssets(t *testing.T) {
	dir := t.TempDir()
	m := validManifest()
	m.Themes = append(m.Themes, ThemeEntry{ID: "file-theme", File: "themes/dawn.json"})
	m.Skills = append(m.Skills, SkillEntry{Name: "File skill", Command: "/fileskill", File: "skills/file.md"})
	writeManifest(t, dir, m)
	writeFile(t, filepath.Join(dir, "themes/dawn.json"), `{"bg":"#fff"}`)
	writeFile(t, filepath.Join(dir, "skills/file.md"), "# From file\nbody")

	lp, err := LoadPackDir(dir, SourceUser)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if lp.LoadError != "" || lp.Source != SourceUser || lp.Manifest.ID != "my-pack" {
		t.Fatalf("unexpected pack: %+v", lp)
	}
	if len(lp.ResolvedThemes) != 2 || string(lp.ResolvedThemes[1]) != `{"bg":"#fff"}` {
		t.Fatalf("themes: %q", lp.ResolvedThemes)
	}
	if len(lp.ResolvedSkills) != 2 || lp.ResolvedSkills[0].Content != "# hi" || lp.ResolvedSkills[1].Content != "# From file\nbody" {
		t.Fatalf("skills: %+v", lp.ResolvedSkills)
	}
}

func TestLoadPackDir_SingleManifestFile(t *testing.T) {
	dir := t.TempDir()
	m := validManifest()
	b, _ := json.Marshal(m)
	path := filepath.Join(dir, "solo.workbench-pack.json")
	writeFile(t, path, string(b))
	lp, err := LoadPackDir(path, SourceProject)
	if err != nil || lp.Manifest.ID != "my-pack" {
		t.Fatalf("single-file load: %v %+v", err, lp)
	}

	// Single-file packs have no directory to be contained in: file refs are refused.
	m.Themes = []ThemeEntry{{ID: "t1", File: "sibling.json"}}
	b, _ = json.Marshal(m)
	writeFile(t, path, string(b))
	writeFile(t, filepath.Join(dir, "sibling.json"), `{}`)
	if _, err := LoadPackDir(path, SourceProject); err == nil || !strings.Contains(err.Error(), "require a pack directory") {
		t.Fatalf("expected file-ref refusal, got %v", err)
	}
}

func TestLoadPackDir_Rejects(t *testing.T) {
	t.Run("traversal in manifest", func(t *testing.T) {
		dir := t.TempDir()
		m := validManifest()
		m.Skills = []SkillEntry{{Name: "x", Command: "/x", File: "../secret.md"}}
		writeManifest(t, dir, m)
		writeFile(t, filepath.Join(filepath.Dir(dir), "secret.md"), "top secret")
		lp, err := LoadPackDir(dir, SourceUser)
		if err == nil || lp.LoadError == "" {
			t.Fatal("expected traversal rejection")
		}
		if len(lp.ResolvedSkills) != 0 {
			t.Fatal("no content may be resolved from a rejected pack")
		}
	})

	t.Run("symlink file escaping root", func(t *testing.T) {
		outside := t.TempDir()
		writeFile(t, filepath.Join(outside, "secret.md"), "top secret")
		dir := t.TempDir()
		m := validManifest()
		m.Skills = []SkillEntry{{Name: "x", Command: "/x", File: "skills/s.md"}}
		writeManifest(t, dir, m)
		if err := os.MkdirAll(filepath.Join(dir, "skills"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(dir, "skills/s.md")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		lp, err := LoadPackDir(dir, SourceUser)
		if err == nil || !strings.Contains(err.Error(), "outside the pack") {
			t.Fatalf("expected containment error, got %v", err)
		}
		if strings.Contains(lp.LoadError, "top secret") || len(lp.ResolvedSkills) != 0 {
			t.Fatal("escaped content leaked")
		}
	})

	t.Run("symlinked directory escaping root", func(t *testing.T) {
		outside := t.TempDir()
		writeFile(t, filepath.Join(outside, "t.json"), `{"leak":true}`)
		dir := t.TempDir()
		m := validManifest()
		m.Themes = []ThemeEntry{{ID: "t1", File: "linked/t.json"}}
		writeManifest(t, dir, m)
		if err := os.Symlink(outside, filepath.Join(dir, "linked")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if _, err := LoadPackDir(dir, SourceUser); err == nil || !strings.Contains(err.Error(), "outside the pack") {
			t.Fatalf("expected containment error, got %v", err)
		}
	})

	t.Run("symlink inside root is allowed", func(t *testing.T) {
		dir := t.TempDir()
		m := validManifest()
		m.Themes = []ThemeEntry{{ID: "t1", File: "alias.json"}}
		writeManifest(t, dir, m)
		writeFile(t, filepath.Join(dir, "real.json"), `{"ok":1}`)
		if err := os.Symlink("real.json", filepath.Join(dir, "alias.json")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if _, err := LoadPackDir(dir, SourceUser); err != nil {
			t.Fatalf("in-root symlink should load: %v", err)
		}
	})

	t.Run("symlinked manifest escaping root", func(t *testing.T) {
		outside := t.TempDir()
		m := validManifest()
		b, _ := json.Marshal(m)
		writeFile(t, filepath.Join(outside, "m.json"), string(b))
		dir := t.TempDir()
		if err := os.Symlink(filepath.Join(outside, "m.json"), filepath.Join(dir, ManifestFileName)); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if _, err := LoadPackDir(dir, SourceUser); err == nil {
			t.Fatal("manifest symlink escaping the pack must be rejected")
		}
	})

	t.Run("oversized asset", func(t *testing.T) {
		dir := t.TempDir()
		m := validManifest()
		m.Skills = []SkillEntry{{Name: "x", Command: "/x", File: "big.md"}}
		writeManifest(t, dir, m)
		writeFile(t, filepath.Join(dir, "big.md"), strings.Repeat("a", MaxAssetBytes+1))
		if _, err := LoadPackDir(dir, SourceUser); err == nil || !strings.Contains(err.Error(), "limit") {
			t.Fatalf("expected size rejection, got %v", err)
		}
	})

	t.Run("asset exactly at limit loads", func(t *testing.T) {
		dir := t.TempDir()
		m := validManifest()
		m.Skills = []SkillEntry{{Name: "x", Command: "/x", File: "ok.md"}}
		writeManifest(t, dir, m)
		writeFile(t, filepath.Join(dir, "ok.md"), strings.Repeat("a", MaxAssetBytes))
		if _, err := LoadPackDir(dir, SourceUser); err != nil {
			t.Fatalf("at-limit asset should load: %v", err)
		}
	})

	t.Run("theme file not json", func(t *testing.T) {
		dir := t.TempDir()
		m := validManifest()
		m.Themes = []ThemeEntry{{ID: "t1", File: "t.json"}}
		writeManifest(t, dir, m)
		writeFile(t, filepath.Join(dir, "t.json"), `{nope`)
		if _, err := LoadPackDir(dir, SourceUser); err == nil {
			t.Fatal("invalid theme JSON must be rejected")
		}
	})

	t.Run("missing asset", func(t *testing.T) {
		dir := t.TempDir()
		m := validManifest()
		m.Themes = []ThemeEntry{{ID: "t1", File: "nope.json"}}
		writeManifest(t, dir, m)
		if _, err := LoadPackDir(dir, SourceUser); err == nil {
			t.Fatal("missing asset must be rejected")
		}
	})

	t.Run("yaml only is loud", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, YAMLManifestFileName), "id: x\n")
		if _, err := LoadPackDir(dir, SourceUser); err == nil || !strings.Contains(err.Error(), "YAML") {
			t.Fatalf("expected explicit YAML error, got %v", err)
		}
	})

	t.Run("no manifest", func(t *testing.T) {
		if _, err := LoadPackDir(t.TempDir(), SourceUser); err == nil {
			t.Fatal("expected error")
		}
	})

	t.Run("unknown source", func(t *testing.T) {
		dir := t.TempDir()
		writeManifest(t, dir, validManifest())
		if _, err := LoadPackDir(dir, "mystery"); err == nil {
			t.Fatal("expected error")
		}
	})
}

func TestLoadPackDir_NeverExecutes(t *testing.T) {
	// A pack whose presets name commands (and which ships an executable file)
	// must load without running anything: assert the side-effect marker is absent.
	dir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "ran")
	m := validManifest()
	m.Loops[0].VerifyCommand = "touch " + marker
	m.MCPServers[0].Command = "touch"
	m.MCPServers[0].Args = []string{marker}
	writeManifest(t, dir, m)
	writeFile(t, filepath.Join(dir, "run.sh"), "#!/bin/sh\ntouch "+marker+"\n")
	if err := os.Chmod(filepath.Join(dir, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPackDir(dir, SourceUser); err != nil {
		t.Fatal(err)
	}
	DiscoverPacks([]PackRoot{{Source: SourceUser, Path: filepath.Dir(dir)}})
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("loading a pack executed a command")
	}
}

func mkPack(t *testing.T, root, dirName, id, name string) {
	t.Helper()
	m := validManifest()
	m.ID, m.Name = id, name
	writeManifest(t, filepath.Join(root, dirName), m)
}

func findPack(ps []LoadedPack, id string) (LoadedPack, bool) {
	for _, p := range ps {
		if p.Manifest.ID == id {
			return p, true
		}
	}
	return LoadedPack{}, false
}

func TestDiscoverPacks_Precedence(t *testing.T) {
	user, project := t.TempDir(), t.TempDir()
	mkPack(t, user, "shared", "shared-pack", "From User")
	mkPack(t, user, "only-user", "user-only", "User Only")
	mkPack(t, project, "shared", "shared-pack", "From Project")

	// Deliberately list project first and override a builtin ID from user.
	mkPack(t, user, "gocraft", "hirdforge-go-craft", "User Go Craft")
	roots := []PackRoot{
		{Source: SourceProject, Path: project},
		{Source: SourceBuiltin},
		{Source: SourceUser, Path: user},
	}
	packs, warns := DiscoverPacks(roots)

	sp, ok := findPack(packs, "shared-pack")
	if !ok || sp.Source != SourceProject || sp.Manifest.Name != "From Project" {
		t.Fatalf("project must beat user: %+v", sp)
	}
	gp, ok := findPack(packs, "hirdforge-go-craft")
	if !ok || gp.Source != SourceUser || gp.Manifest.Name != "User Go Craft" {
		t.Fatalf("user must beat builtin: %+v", gp)
	}
	if _, ok := findPack(packs, "user-only"); !ok {
		t.Fatal("non-conflicting user pack missing")
	}
	if _, ok := findPack(packs, "hirdforge-pr-hygiene"); !ok {
		t.Fatal("non-overridden builtin missing")
	}
	count := 0
	for _, p := range packs {
		if p.Manifest.ID == "shared-pack" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected dedupe to one shared-pack, got %d", count)
	}

	// Shadowing is reported, not silent.
	shadowed := 0
	for _, w := range warns {
		if w.Kind == WarnShadowed {
			shadowed++
		}
	}
	if shadowed != 2 {
		t.Fatalf("expected 2 shadow warnings, got %d: %v", shadowed, warns)
	}
	for i := 1; i < len(packs); i++ {
		if packs[i-1].Manifest.ID > packs[i].Manifest.ID {
			t.Fatal("result must be sorted by ID")
		}
	}
}

func TestDiscoverPacks_MalformedIsolation(t *testing.T) {
	user := t.TempDir()
	mkPack(t, user, "good", "good-pack", "Good")
	writeFile(t, filepath.Join(user, "broken-json", ManifestFileName), `{not json`)
	writeFile(t, filepath.Join(user, "bad-schema", ManifestFileName), `{"schema_version":9,"id":"x","name":"","version":"nope"}`)
	writeFile(t, filepath.Join(user, "yaml-only", YAMLManifestFileName), "id: y\n")
	writeFile(t, filepath.Join(user, "not-a-pack", "README.md"), "just a dir")
	writeFile(t, filepath.Join(user, ".hidden", ManifestFileName), `{}`)
	writeFile(t, filepath.Join(user, "stray.txt"), "ignored")

	packs, warns := DiscoverPacks([]PackRoot{
		{Source: SourceUser, Path: user},
		{Source: SourceUser, Path: filepath.Join(user, "does-not-exist")}, // missing root is not a warning
	})
	if len(packs) != 1 || packs[0].Manifest.ID != "good-pack" {
		t.Fatalf("valid pack must survive malformed siblings: %+v", packs)
	}
	if len(warns) != 3 {
		t.Fatalf("expected 3 warnings (broken-json, bad-schema, yaml-only), got %d: %v", len(warns), warns)
	}
	for _, w := range warns {
		if w.Kind != WarnInvalid || w.Message == "" || w.Path == "" || w.Source != SourceUser {
			t.Fatalf("malformed warning: %+v", w)
		}
	}
}

func TestDiscoverPacks_InvalidPackDoesNotShadow(t *testing.T) {
	user, project := t.TempDir(), t.TempDir()
	mkPack(t, user, "p", "same-id", "User Valid")
	m := validManifest()
	m.ID = "same-id"
	m.Loops[0].MaxIterations = 999 // invalid
	writeManifest(t, filepath.Join(project, "p"), m)
	packs, warns := DiscoverPacks([]PackRoot{{Source: SourceUser, Path: user}, {Source: SourceProject, Path: project}})
	p, ok := findPack(packs, "same-id")
	if !ok || p.Source != SourceUser {
		t.Fatalf("invalid higher-precedence pack must not hide the valid one: %+v", packs)
	}
	if len(warns) != 1 || warns[0].Kind != WarnInvalid || warns[0].Source != SourceProject {
		t.Fatalf("warnings: %v", warns)
	}
}

func TestDiscoverPacks_SingleFileAndSymlinkedDir(t *testing.T) {
	root := t.TempDir()
	m := validManifest()
	m.ID = "solo-pack"
	b, _ := json.Marshal(m)
	writeFile(t, filepath.Join(root, "solo.workbench-pack.json"), string(b))
	// A symlinked pack directory that stays INSIDE the root is legitimate.
	mkPack(t, filepath.Join(root, "store"), "real", "linked-pack", "Linked")
	if err := os.Symlink(filepath.Join(root, "store", "real"), filepath.Join(root, "linked")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	packs, warns := DiscoverPacks([]PackRoot{{Source: SourceProject, Path: root}})
	if len(warns) != 0 || len(packs) != 2 {
		t.Fatalf("packs=%d warns=%v", len(packs), warns)
	}
}

func TestDiscoverPacks_RejectsSymlinksEscapingRoot(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	m := validManifest()
	m.ID = "evil-file"
	b, _ := json.Marshal(m)
	writeFile(t, filepath.Join(outside, "evil.json"), string(b))
	mkPack(t, outside, "evil-dir", "evil-dir", "Evil")
	mkPack(t, root, "good", "good-pack", "Good")
	if err := os.Symlink(filepath.Join(outside, "evil.json"), filepath.Join(root, "evil.workbench-pack.json")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "evil-dir"), filepath.Join(root, "evil-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "missing.json"), filepath.Join(root, "dangling.workbench-pack.json")); err != nil {
		t.Fatal(err)
	}
	// A symlink that resolves to the root itself is not "strictly inside".
	if err := os.Symlink(root, filepath.Join(root, "self")); err != nil {
		t.Fatal(err)
	}

	got, warns := DiscoverPacks([]PackRoot{{Source: SourceUser, Path: root}})
	if len(got) != 1 || got[0].Manifest.ID != "good-pack" {
		t.Fatalf("only the in-root pack may load, got %+v", got)
	}
	byPath := map[string]LoadWarning{}
	for _, w := range warns {
		byPath[filepath.Base(w.Path)] = w
	}
	for _, name := range []string{"evil.workbench-pack.json", "evil-dir", "dangling.workbench-pack.json"} {
		w, ok := byPath[name]
		if !ok || w.Kind != WarnInvalid {
			t.Errorf("%s: want WarnInvalid warning, got %+v (all: %v)", name, w, warns)
		}
	}
	if !strings.Contains(byPath["evil-dir"].Message, "outside") {
		t.Errorf("escape message = %q", byPath["evil-dir"].Message)
	}
}

func TestDiscoverPacks_UnknownSourceWarns(t *testing.T) {
	packs, warns := DiscoverPacks([]PackRoot{{Source: "weird", Path: t.TempDir()}})
	if len(packs) != 0 || len(warns) != 1 {
		t.Fatalf("packs=%v warns=%v", packs, warns)
	}
}

func TestBuiltInStarterPacks(t *testing.T) {
	packs := BuiltInStarterPacks()
	if len(packs) != 3 {
		t.Fatalf("expected 3 starter packs, got %d", len(packs))
	}
	for _, p := range packs {
		if p.LoadError != "" {
			t.Fatalf("%s: %s", p.Manifest.ID, p.LoadError)
		}
		if p.Source != SourceBuiltin {
			t.Fatalf("%s source=%s", p.Manifest.ID, p.Source)
		}
		if err := ValidateManifest(p.Manifest); err != nil {
			t.Fatalf("%s does not validate: %v", p.Manifest.ID, err)
		}
		if len(p.ResolvedSkills) != len(p.Manifest.Skills) {
			t.Fatalf("%s: skills not resolved", p.Manifest.ID)
		}
		for _, s := range p.ResolvedSkills {
			if strings.TrimSpace(s.Content) == "" {
				t.Fatalf("%s: empty skill %s", p.Manifest.ID, s.Command)
			}
		}
	}

	goCraft, ok := findPack(packs, "hirdforge-go-craft")
	if !ok || len(goCraft.Manifest.Loops) != 1 || goCraft.Manifest.Loops[0].Kind != LoopVerifyUntilGreen ||
		goCraft.ResolvedSkills[0].Command != "/go-audit" {
		t.Fatalf("go-craft shape: %+v", goCraft.Manifest)
	}
	hygiene, ok := findPack(packs, "hirdforge-pr-hygiene")
	if !ok || hygiene.Manifest.Loops[0].Kind != LoopImplementReviewFix ||
		hygiene.Manifest.Automations[0].TriggerEvent != "pr.check_failed" ||
		hygiene.ResolvedSkills[0].Command != "/pr-checklist" {
		t.Fatalf("pr-hygiene shape: %+v", hygiene.Manifest)
	}

	squad, ok := findPack(packs, "hirdforge-multi-model-squad")
	if !ok || len(squad.Manifest.SquadRoles) != 4 || len(squad.Manifest.Loops) != 1 ||
		squad.Manifest.Loops[0].ID != "cross-model-audit-loop" || squad.Manifest.Loops[0].Kind != LoopImplementReviewFix ||
		squad.Manifest.Loops[0].MaxIterations != 4 || squad.Manifest.Loops[0].MaxWallClockSeconds != 1800 ||
		len(squad.ResolvedSkills) != 2 || squad.ResolvedSkills[0].Command != "/wave-plan" || squad.ResolvedSkills[1].Command != "/qb" {
		t.Fatalf("multi-model-squad shape: %+v", squad.Manifest)
	}
	wantRoles := map[string]struct{ harness, model string }{
		"qb":               {"antigravity", "gemini-4-neon-high"},
		"systems-backend":  {"claude-code", "claude-sonnet-5-5"},
		"frontend-e2e":     {"antigravity", "gemini-4-hydrogen-high"},
		"security-auditor": {"claude-code", "claude-opus-5-5"},
	}
	for _, r := range squad.Manifest.SquadRoles {
		w, ok := wantRoles[r.ID]
		if !ok || r.Role != r.ID || r.Harness != w.harness || r.Model != w.model || len(r.BestFor) == 0 {
			t.Fatalf("squad role %+v, want %+v", r, w)
		}
		if strings.TrimSpace(r.SystemPrompt) == "" || r.WorkspaceStrategy != "worktree" {
			t.Fatalf("squad role %s missing system_prompt/workspace_strategy: %+v", r.ID, r)
		}
		delete(wantRoles, r.ID)
	}
	if len(wantRoles) != 0 {
		t.Fatalf("missing squad roles: %v", wantRoles)
	}

	// Returned values are fresh: mutating one call's result must not affect the next.
	packs[0].Manifest.Name = "mutated"
	if BuiltInStarterPacks()[0].Manifest.Name == "mutated" {
		t.Fatal("built-in packs share state across calls")
	}

	// Round-trip through the JSON file loader to prove the manifests are valid on disk too.
	for _, p := range BuiltInStarterPacks() {
		dir := t.TempDir()
		writeManifest(t, dir, p.Manifest)
		if _, err := LoadPackDir(dir, SourceUser); err != nil {
			t.Fatalf("%s round-trip: %v", p.Manifest.ID, err)
		}
	}
}

func TestValidateManifest_SquadRoles(t *testing.T) {
	good := func() Manifest {
		m := validManifest()
		m.SquadRoles = []SquadRolePreset{{ID: "qb", Name: "QB", Role: "qb", Harness: "claude-code",
			Model: "claude-sonnet-5-5", Description: "plans waves", BestFor: []string{"wave-planning"}}}
		return m
	}
	if err := ValidateManifest(good()); err != nil {
		t.Fatalf("valid squad role rejected: %v", err)
	}
	secret := "ghp" + "_" + "abcdefghijklmnopqrstuvwxyz0123"
	cases := []struct {
		name   string
		mutate func(*Manifest)
		want   string
	}{
		{"dup id", func(m *Manifest) { m.SquadRoles = append(m.SquadRoles, m.SquadRoles[0]) }, "duplicate"},
		{"bad id", func(m *Manifest) { m.SquadRoles[0].ID = "Bad ID" }, "squad_roles[0]"},
		{"bad role slug", func(m *Manifest) { m.SquadRoles[0].Role = "Not A Slug" }, "role"},
		{"no name", func(m *Manifest) { m.SquadRoles[0].Name = " " }, "name is required"},
		{"secret in model", func(m *Manifest) { m.SquadRoles[0].Model = secret }, "credential-shaped"},
		{"secret in harness", func(m *Manifest) { m.SquadRoles[0].Harness = secret }, "credential-shaped"},
		{"secret in description", func(m *Manifest) { m.SquadRoles[0].Description = "use " + secret }, "credential-shaped"},
		{"secret in best_for", func(m *Manifest) { m.SquadRoles[0].BestFor = []string{secret} }, "credential-shaped"},
		{"empty best_for tag", func(m *Manifest) { m.SquadRoles[0].BestFor = []string{" "} }, "must not be empty"},
		{"long best_for tag", func(m *Manifest) { m.SquadRoles[0].BestFor = []string{strings.Repeat("x", 65)} }, "exceeds 64"},
		{"too many best_for", func(m *Manifest) {
			m.SquadRoles[0].BestFor = make([]string, 13)
			for i := range m.SquadRoles[0].BestFor {
				m.SquadRoles[0].BestFor[i] = "tag"
			}
		}, "limit is 12"},
		{"too many roles", func(m *Manifest) {
			m.SquadRoles = nil
			for i := 0; i < 65; i++ {
				m.SquadRoles = append(m.SquadRoles, SquadRolePreset{ID: "role-" + strings.Repeat("a", 3) + string(rune('a'+i%26)) + string(rune('a'+i/26)),
					Name: "R", Role: "qb"})
			}
		}, "exceeds limit"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := good()
			tc.mutate(&m)
			err := ValidateManifest(m)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestValidateManifest_SquadRoleSystemPromptAndWorkspace(t *testing.T) {
	with := func(mut func(*SquadRolePreset)) Manifest {
		m := validManifest()
		r := SquadRolePreset{ID: "qb", Name: "QB", Role: "qb"}
		mut(&r)
		m.SquadRoles = []SquadRolePreset{r}
		return m
	}
	valid := map[string]func(*SquadRolePreset){
		"empty":           func(r *SquadRolePreset) {},
		"multiline":       func(r *SquadRolePreset) { r.SystemPrompt = "line one\r\n\tindented line two\nline three" },
		"exactly max":     func(r *SquadRolePreset) { r.SystemPrompt = strings.Repeat("x", maxSquadSystemPromptLen) },
		"worktree":        func(r *SquadRolePreset) { r.WorkspaceStrategy = "worktree" },
		"root":            func(r *SquadRolePreset) { r.WorkspaceStrategy = "root" },
		"prompt+worktree": func(r *SquadRolePreset) { r.SystemPrompt = "be careful"; r.WorkspaceStrategy = "worktree" },
	}
	for name, mut := range valid {
		if err := ValidateManifest(with(mut)); err != nil {
			t.Fatalf("%s: valid role rejected: %v", name, err)
		}
	}
	invalid := []struct {
		name string
		mut  func(*SquadRolePreset)
		want string
	}{
		{"too long", func(r *SquadRolePreset) { r.SystemPrompt = strings.Repeat("x", maxSquadSystemPromptLen+1) }, "exceeds 8192"},
		{"NUL", func(r *SquadRolePreset) { r.SystemPrompt = "a\x00b" }, "control characters"},
		{"escape", func(r *SquadRolePreset) { r.SystemPrompt = "a\x1bb" }, "control characters"},
		{"DEL", func(r *SquadRolePreset) { r.SystemPrompt = "a\x7fb" }, "control characters"},
		{"bad strategy", func(r *SquadRolePreset) { r.WorkspaceStrategy = "docker" }, "worktree"},
		{"strategy case", func(r *SquadRolePreset) { r.WorkspaceStrategy = "Worktree" }, "workspace_strategy"},
		{"secret in prompt", func(r *SquadRolePreset) { r.SystemPrompt = "use ghp" + "_" + "abcdefghijklmnopqrstuvwxyz0123" }, "credential-shaped"},
	}
	for _, tc := range invalid {
		err := ValidateManifest(with(tc.mut))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: want error containing %q, got %v", tc.name, tc.want, err)
		}
	}
}

func reviewLoopManifest(mut func(*LoopPreset)) Manifest {
	m := validManifest()
	l := LoopPreset{ID: "review", Name: "Review", Kind: LoopImplementReviewFix, ReviewPrompt: "Review it."}
	if mut != nil {
		mut(&l)
	}
	m.Loops = []LoopPreset{l}
	return m
}

func TestValidateManifest_LoopReviewHarnessAndModel(t *testing.T) {
	if err := ValidateManifest(reviewLoopManifest(func(l *LoopPreset) {
		l.ReviewHarness, l.ReviewModel = "claude-code", "claude-opus-5-5"
	})); err != nil {
		t.Fatalf("valid cross-model loop rejected: %v", err)
	}
	cases := []struct {
		name string
		mut  func(*LoopPreset)
		want string
	}{
		{"harness-too-long", func(l *LoopPreset) { l.ReviewHarness = strings.Repeat("a", 129) }, "128"},
		{"model-too-long", func(l *LoopPreset) { l.ReviewModel = strings.Repeat("m", 129) }, "128"},
		{"harness-control", func(l *LoopPreset) { l.ReviewHarness = "claude\x00code" }, "control"},
		{"model-control", func(l *LoopPreset) { l.ReviewModel = "opus\n5" }, "control"},
		{"model-blank", func(l *LoopPreset) { l.ReviewModel = "   " }, "blank"},
		{"model-secret", func(l *LoopPreset) { l.ReviewModel = "sk-abcdefghijklmnopqrstuvwxyz0123" }, "credential"},
		{"harness-secret", func(l *LoopPreset) { l.ReviewHarness = "ghp_abcdefghijklmnopqrstuvwxyz0123" }, "credential"},
	}
	for _, c := range cases {
		err := ValidateManifest(reviewLoopManifest(c.mut))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err=%v, want containing %q", c.name, err, c.want)
		}
	}
	// Rejected on verify-until-green (and queue-drain).
	for _, kind := range []string{LoopVerifyUntilGreen, LoopQueueDrain} {
		m := validManifest()
		m.Loops = []LoopPreset{{ID: "v", Name: "V", Kind: kind, VerifyCommand: "go test ./...", ReviewModel: "claude-opus-5-5"}}
		err := ValidateManifest(m)
		if err == nil || !strings.Contains(err.Error(), "review_model is only allowed") {
			t.Errorf("kind %s: err=%v, want review_model rejection", kind, err)
		}
		m.Loops[0].ReviewModel, m.Loops[0].ReviewHarness = "", "claude-code"
		if err := ValidateManifest(m); err == nil || !strings.Contains(err.Error(), "review_harness is only allowed") {
			t.Errorf("kind %s: err=%v, want review_harness rejection", kind, err)
		}
	}
}

func TestBuiltInStarterPacks_ReviewPromptsAlignedAndCrossModel(t *testing.T) {
	seen := 0
	for _, lp := range BuiltInStarterPacks() {
		p := lp.Manifest
		if err := ValidateManifest(p); err != nil {
			t.Fatalf("built-in %s invalid: %v", p.ID, err)
		}
		for _, l := range p.Loops {
			if l.Kind != LoopImplementReviewFix {
				continue
			}
			seen++
			if strings.Contains(l.ReviewPrompt, "LGTM") {
				t.Errorf("%s/%s: review prompt still asks for 'LGTM', which the verdict parser does not accept", p.ID, l.ID)
			}
			if !strings.Contains(l.ReviewPrompt, "Begin your final verdict with APPROVED or NO_ISSUES only if there are none.") {
				t.Errorf("%s/%s: review prompt missing the APPROVED/NO_ISSUES instruction: %q", p.ID, l.ID, l.ReviewPrompt)
			}
			if l.ID == "cross-model-audit-loop" && (l.ReviewHarness != "claude-code" || l.ReviewModel != "claude-opus-5-5") {
				t.Errorf("cross-model-audit-loop must pin the reviewer: harness=%q model=%q", l.ReviewHarness, l.ReviewModel)
			}
		}
	}
	if seen < 2 {
		t.Fatalf("expected at least 2 implement-review-fix built-in loops, saw %d", seen)
	}
}

func TestValidateSquadRoleRejectsInvisibleFormatChars(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prompt string
	}{
		{"bidi override", "safe text \u202e hidden"},
		{"zero-width space", "safe\u200btext"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := Manifest{
				SchemaVersion: 1,
				ID:            "test-pack",
				Name:          "Test Pack",
				Version:       "1.0.0",
				SquadRoles: []SquadRolePreset{{
					ID:           "role-a",
					Name:         "Role A",
					Role:         "auditor",
					SystemPrompt: tc.prompt,
				}},
			}
			if err := ValidateManifest(m); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestValidateManifest_SquadRoleProjectPrompts(t *testing.T) {
	with := func(mut func(*SquadRolePreset)) Manifest {
		m := validManifest()
		r := SquadRolePreset{ID: "kws", Name: "KWS", Role: "iac-refactors"}
		mut(&r)
		m.SquadRoles = []SquadRolePreset{r}
		return m
	}
	secret := "ghp" + "_" + "abcdefghijklmnopqrstuvwxyz0123"
	valid := map[string]func(*SquadRolePreset){
		"none": func(r *SquadRolePreset) {},
		"single": func(r *SquadRolePreset) {
			r.ProjectPrompts = []SquadRoleProjectPrompt{{Match: []string{"platform/infra"}, Prompt: "Use ArgoCD Applications."}}
		},
		"multiple+globs": func(r *SquadRolePreset) {
			r.ProjectPrompts = []SquadRoleProjectPrompt{{Match: []string{"kws-*", "infra"}, Prompt: "a"}, {Match: []string{"docs"}, Prompt: "b"}}
		},
		"with-base": func(r *SquadRolePreset) {
			r.SystemPrompt = "base"
			r.ProjectPrompts = []SquadRoleProjectPrompt{{Match: []string{"infra"}, Prompt: "extra"}}
		},
		"exactly-max": func(r *SquadRolePreset) {
			r.ProjectPrompts = []SquadRoleProjectPrompt{{Match: []string{"x"}, Prompt: strings.Repeat("x", maxSquadSystemPromptLen)}}
		},
		"multiline-prompt": func(r *SquadRolePreset) {
			r.ProjectPrompts = []SquadRoleProjectPrompt{{Match: []string{"x"}, Prompt: "line one\r\n\tindented two\nthree"}}
		},
	}
	for name, mut := range valid {
		if err := ValidateManifest(with(mut)); err != nil {
			t.Fatalf("%s: valid role rejected: %v", name, err)
		}
	}
	invalid := []struct {
		name string
		mut  func(*SquadRolePreset)
		want string
	}{
		{"empty match list", func(r *SquadRolePreset) { r.ProjectPrompts = []SquadRoleProjectPrompt{{Match: nil, Prompt: "p"}} }, "match is required"},
		{"blank match entry", func(r *SquadRolePreset) {
			r.ProjectPrompts = []SquadRoleProjectPrompt{{Match: []string{" "}, Prompt: "p"}}
		}, "match[0] must not be empty"},
		{"empty prompt", func(r *SquadRolePreset) {
			r.ProjectPrompts = []SquadRoleProjectPrompt{{Match: []string{"x"}, Prompt: "  "}}
		}, "prompt is required"},
		{"secret in prompt", func(r *SquadRolePreset) {
			r.ProjectPrompts = []SquadRoleProjectPrompt{{Match: []string{"x"}, Prompt: "use " + secret}}
		}, "credential-shaped"},
		{"secret in match", func(r *SquadRolePreset) {
			r.ProjectPrompts = []SquadRoleProjectPrompt{{Match: []string{secret}, Prompt: "p"}}
		}, "credential-shaped"},
		{"control char in prompt", func(r *SquadRolePreset) {
			r.ProjectPrompts = []SquadRoleProjectPrompt{{Match: []string{"x"}, Prompt: "a\x00b"}}
		}, "control characters"},
		{"invisible format char", func(r *SquadRolePreset) {
			r.ProjectPrompts = []SquadRoleProjectPrompt{{Match: []string{"x"}, Prompt: "safe\u200btext"}}
		}, "control characters"},
		{"control char in match", func(r *SquadRolePreset) {
			r.ProjectPrompts = []SquadRoleProjectPrompt{{Match: []string{"a\nb"}, Prompt: "p"}}
		}, "control characters"},
		{"oversized prompt", func(r *SquadRolePreset) {
			r.ProjectPrompts = []SquadRoleProjectPrompt{{Match: []string{"x"}, Prompt: strings.Repeat("x", maxSquadSystemPromptLen+1)}}
		}, "exceeds 8192"},
		{"combined budget", func(r *SquadRolePreset) {
			r.SystemPrompt = strings.Repeat("s", maxSquadSystemPromptLen-10)
			r.ProjectPrompts = []SquadRoleProjectPrompt{{Match: []string{"x"}, Prompt: strings.Repeat("p", 100)}}
		}, "exceeds 8192"},
		{"too many entries", func(r *SquadRolePreset) {
			for i := 0; i <= maxSquadProjectPrompts; i++ {
				r.ProjectPrompts = append(r.ProjectPrompts, SquadRoleProjectPrompt{Match: []string{"m"}, Prompt: "p"})
			}
		}, "limit is 16"},
	}
	for _, tc := range invalid {
		err := ValidateManifest(with(tc.mut))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: want error containing %q, got %v", tc.name, tc.want, err)
		}
	}
}

func TestParseManifest_SquadRoleProjectPromptsRoundTrip(t *testing.T) {
	m, err := ParseManifest([]byte(`{
  "schema_version": 1, "id": "kws-iac-squad", "name": "KWS IAC Squad", "version": "1.0.0",
  "squad_roles": [
    {"id": "systems-backend", "name": "Systems", "role": "systems-backend",
     "system_prompt": "base role prompt",
     "project_prompts": [{"match": ["platform/infra"], "prompt": "ArgoCD Applications live under apps/"}]}
  ]
}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(m.SquadRoles) != 1 || len(m.SquadRoles[0].ProjectPrompts) != 1 ||
		m.SquadRoles[0].ProjectPrompts[0].Match[0] != "platform/infra" {
		t.Fatalf("round trip lost project_prompts: %+v", m.SquadRoles)
	}
	if err := ValidateManifest(m); err != nil {
		t.Fatalf("valid parsed manifest rejected: %v", err)
	}
}

func TestSquadRolePresetEffectiveSystemPrompt(t *testing.T) {
	base := SquadRolePreset{
		ID: "kws", Name: "KWS", Role: "iac-refactors",
		SystemPrompt: "BASE ROLE PROMPT",
		ProjectPrompts: []SquadRoleProjectPrompt{
			{Match: []string{"platform/infra"}, Prompt: "SCOPED: platform/infra rules"},
			{Match: []string{"kws-*"}, Prompt: "SCOPED: kws glob rules"},
		},
	}
	cases := []struct {
		name, projName, projPath, repoURL, want string
	}{
		{
			name: "no prompts is unchanged",
			want: "", // filled below
		},
		{
			name: "repo slug owner/repo", projName: "Whatever", projPath: "/srv/x/whatever",
			repoURL: "https://git.example.com/platform/infra.git",
			want:    "BASE ROLE PROMPT\n\nSCOPED: platform/infra rules",
		},
		{
			name: "ssh repo slug owner/repo", projName: "infra", projPath: "/srv/infra", repoURL: "git@github.com:platform/infra.git",
			want: "BASE ROLE PROMPT\n\nSCOPED: platform/infra rules",
		},
		{
			name: "case-insensitive exact match", projName: "INFRA", projPath: "/x", repoURL: "https://git.example.com/Platform/Infra.git",
			want: "BASE ROLE PROMPT\n\nSCOPED: platform/infra rules",
		},
		{
			name: "glob match on project name", projName: "kws-admin", projPath: "/srv/other", repoURL: "",
			want: "BASE ROLE PROMPT\n\nSCOPED: kws glob rules",
		},
		{
			name: "glob match on path basename", projName: "Deploy", projPath: "/srv/kws-deploy", repoURL: "",
			want: "BASE ROLE PROMPT\n\nSCOPED: kws glob rules",
		},
		{
			name: "non-matching repo gets nothing extra", projName: "workbench", projPath: "/home/user/workbench",
			repoURL: "https://git.example.test/org/workbench.git",
			want:    "BASE ROLE PROMPT",
		},
		{
			name: "empty context never matches", projName: "", projPath: "", repoURL: "",
			want: "BASE ROLE PROMPT",
		},
	}
	if got := base.EffectiveSystemPrompt("workbench", "/x", ""); got != "BASE ROLE PROMPT" {
		// sanity: non-matching returns base
		t.Errorf("non-matching: %q", got)
	}
	plain := base
	plain.ProjectPrompts = nil
	if got := plain.EffectiveSystemPrompt("anything", "/p", "https://x/y.git"); got != plain.SystemPrompt {
		t.Errorf("nil project_prompts must return SystemPrompt unchanged, got %q", got)
	}
	cases[0] = struct {
		name, projName, projPath, repoURL, want string
	}{name: "no prompts is unchanged", projName: "anything", projPath: "/p", repoURL: "https://x/y.git", want: plain.SystemPrompt}
	cases = append(cases, struct {
		name, projName, projPath, repoURL, want string
	}{name: "prompt appended to non-base system prompt is trimmed", projName: "platform/infra", projPath: "/x", repoURL: "", want: "BASE ROLE PROMPT\n\nSCOPED: platform/infra rules"})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := base
			if tc.name == "prompt appended to non-base system prompt is trimmed" {
				r.SystemPrompt = "BASE ROLE PROMPT\n\n\n"
			}
			got := r.EffectiveSystemPrompt(tc.projName, tc.projPath, tc.repoURL)
			if got != tc.want {
				t.Fatalf("EffectiveSystemPrompt(%q, %q, %q) = %q, want %q", tc.projName, tc.projPath, tc.repoURL, got, tc.want)
			}
		})
	}
}

func TestRepoSlug(t *testing.T) {
	cases := map[string]string{
		"": "",
		"https://git.example.com/platform/infra.git": "platform/infra",
		"git@github.com:acme/infra.git":              "acme/infra",
		"ssh://git@host:22/owner/repo":               "owner/repo",
		"https://host/a/b/c/repo.git":                "c/repo",
		"repo":                                       "repo",
		"/srv/local/repo":                            "local/repo",
		"https://host/deep/nested/group/repo":        "group/repo",
	}
	for in, want := range cases {
		if got := repoSlug(in); got != want {
			t.Errorf("repoSlug(%q) = %q, want %q", in, got, want)
		}
	}
}
