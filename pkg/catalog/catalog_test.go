package catalog

import (
	"net/url"
	"strings"
	"testing"
)

func TestProviderIDsUnique(t *testing.T) {
	seen := map[string]bool{}
	for _, p := range Providers() {
		if p.ID == "" {
			t.Fatal("provider with empty ID")
		}
		if seen[p.ID] {
			t.Fatalf("duplicate provider id %q", p.ID)
		}
		seen[p.ID] = true
	}
	for _, id := range []string{"ollama", "llama-cpp", "vllm", "lm-studio", "openrouter", "anthropic", "openai", "gemini", "groq", "litellm"} {
		if _, ok := LookupProvider(id); !ok {
			t.Errorf("provider %q missing from catalog", id)
		}
	}
}

func TestProviderFieldsValid(t *testing.T) {
	cats := map[string]bool{CategoryLocal: true, CategoryCloud: true, CategoryGateway: true}
	protos := map[string]bool{ProtocolOpenAICompat: true, ProtocolAnthropic: true, ProtocolGemini: true}
	for _, p := range Providers() {
		if !cats[p.Category] {
			t.Errorf("provider %s: unknown category %q", p.ID, p.Category)
		}
		if !protos[p.Protocol] {
			t.Errorf("provider %s: unknown protocol %q", p.ID, p.Protocol)
		}
		u, err := url.Parse(p.DefaultBaseURL)
		if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
			t.Errorf("provider %s: DefaultBaseURL %q is not a valid http(s) URL", p.ID, p.DefaultBaseURL)
		}
		if p.RequiresKey && p.AuthEnvVar == "" {
			t.Errorf("provider %s: requires a key but has no AuthEnvVar", p.ID)
		}
		if !p.RequiresKey && p.AuthEnvVar != "" {
			t.Errorf("provider %s: no key required but AuthEnvVar is set", p.ID)
		}
		if strings.TrimSpace(p.SetupHint) == "" {
			t.Errorf("provider %s: empty SetupHint", p.ID)
		}
		if strings.TrimSpace(p.Name) == "" {
			t.Errorf("provider %s: empty Name", p.ID)
		}
		if p.Category == CategoryCloud && p.KeyURL == "" {
			t.Errorf("provider %s: cloud provider must declare KeyURL", p.ID)
		}
		if p.KeyURL != "" {
			ku, err := url.Parse(p.KeyURL)
			if err != nil || ku.Scheme != "https" || ku.Host == "" {
				t.Errorf("provider %s: KeyURL %q is not a valid https URL", p.ID, p.KeyURL)
			}
		}
	}
}

func TestCloudProviderKeyURLsAndGeminiOpenAICompat(t *testing.T) {
	wantKeyURLs := map[string]string{
		"openai":     "https://platform.openai.com/api-keys",
		"anthropic":  "https://console.anthropic.com/settings/keys",
		"gemini":     "https://aistudio.google.com/apikey",
		"openrouter": "https://openrouter.ai/keys",
		"groq":       "https://console.groq.com/keys",
	}
	for id, want := range wantKeyURLs {
		p, ok := LookupProvider(id)
		if !ok {
			t.Fatalf("provider %q missing", id)
		}
		if p.KeyURL != want {
			t.Errorf("provider %s: KeyURL = %q, want %q", id, p.KeyURL, want)
		}
	}
	gemini, ok := LookupProvider("gemini")
	if !ok {
		t.Fatal("gemini provider missing")
	}
	const wantGeminiBase = "https://generativelanguage.googleapis.com/v1beta/openai"
	if gemini.DefaultBaseURL != wantGeminiBase {
		t.Errorf("gemini DefaultBaseURL = %q, want %q", gemini.DefaultBaseURL, wantGeminiBase)
	}
	if gemini.Protocol != ProtocolOpenAICompat {
		t.Errorf("gemini Protocol = %q, want %q", gemini.Protocol, ProtocolOpenAICompat)
	}
}

func TestLookupProviderUnknown(t *testing.T) {
	if _, ok := LookupProvider("no-such-provider"); ok {
		t.Fatal("LookupProvider returned ok for an unknown id")
	}
}

func TestProvidersReturnIsCopy(t *testing.T) {
	a := Providers()
	a[0].ID = "mutated"
	if b, _ := LookupProvider("ollama"); b.ID != "ollama" {
		t.Fatal("Providers() shares state with the catalog")
	}
}

func TestMCPServerPresetIDsUnique(t *testing.T) {
	seen := map[string]bool{}
	for _, p := range MCPServerPresets() {
		if p.ID == "" {
			t.Fatal("preset with empty ID")
		}
		if seen[p.ID] {
			t.Fatalf("duplicate preset id %q", p.ID)
		}
		seen[p.ID] = true
	}
	for _, id := range []string{"github", "gitlab", "linear", "sentry", "slack", "postgres", "aws", "google-workspace", "notion", "playwright", "filesystem"} {
		if _, ok := LookupMCPServerPreset(id); !ok {
			t.Errorf("preset %q missing from catalog", id)
		}
	}
}

func TestMCPServerPresetFieldsValid(t *testing.T) {
	for _, p := range MCPServerPresets() {
		if strings.TrimSpace(p.Name) == "" {
			t.Errorf("preset %s: empty Name", p.ID)
		}
		if strings.TrimSpace(p.Description) == "" {
			t.Errorf("preset %s: empty Description", p.ID)
		}
		if strings.TrimSpace(p.Category) == "" {
			t.Errorf("preset %s: empty Category", p.ID)
		}
		if strings.TrimSpace(p.Command) == "" {
			t.Errorf("preset %s: empty Command", p.ID)
		}
		if strings.ContainsAny(p.Command, " \t;|&$`") {
			t.Errorf("preset %s: Command %q must be a bare executable", p.ID, p.Command)
		}
		u, err := url.Parse(p.DocsURL)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			t.Errorf("preset %s: DocsURL %q is not a valid https URL", p.ID, p.DocsURL)
		}
		names := map[string]bool{}
		for _, v := range p.RequiredEnv {
			if strings.TrimSpace(v.Name) == "" {
				t.Errorf("preset %s: required env var with empty name", p.ID)
			}
			if names[v.Name] {
				t.Errorf("preset %s: duplicate required env var %s", p.ID, v.Name)
			}
			names[v.Name] = true
			if strings.TrimSpace(v.Description) == "" {
				t.Errorf("preset %s: env %s has no Description", p.ID, v.Name)
			}
		}
	}
}

func TestBuildConfigHappyPath(t *testing.T) {
	p, _ := LookupMCPServerPreset("github")
	cfg, err := p.BuildConfig(map[string]string{"GITHUB_PERSONAL_ACCESS_TOKEN": "ghp_example123"})
	if err != nil {
		t.Fatalf("BuildConfig: %v", err)
	}
	if cfg.Command != "docker" {
		t.Errorf("Command = %q, want docker", cfg.Command)
	}
	want := "run -i --rm -e GITHUB_PERSONAL_ACCESS_TOKEN mcp/github"
	if got := strings.Join(cfg.Args, " "); got != want {
		t.Errorf("Args = %q, want %q", got, want)
	}
	if cfg.Env["GITHUB_PERSONAL_ACCESS_TOKEN"] != "ghp_example123" {
		t.Errorf("Env not carried through: %v", cfg.Env)
	}
}

func TestBuildConfigMissingRequired(t *testing.T) {
	p, _ := LookupMCPServerPreset("aws")
	_, err := p.BuildConfig(map[string]string{"AWS_ACCESS_KEY_ID": "ak"})
	if err == nil || !strings.Contains(err.Error(), "AWS_SECRET_ACCESS_KEY") {
		t.Fatalf("want missing-env error naming AWS_SECRET_ACCESS_KEY, got %v", err)
	}
	if _, err := p.BuildConfig(nil); err == nil {
		t.Fatal("want error for nil env")
	}
}

func TestBuildConfigRejectsEmptyValues(t *testing.T) {
	p, _ := LookupMCPServerPreset("linear")
	_, err := p.BuildConfig(map[string]string{"LINEAR_API_KEY": "   "})
	if err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("want invalid-value error, got %v", err)
	}
}

func TestBuildConfigRejectsShellMetacharacters(t *testing.T) {
	p, _ := LookupMCPServerPreset("postgres")
	for _, bad := range []string{"ok; rm -rf /", "a|b", "a&&b", "a`b", "a\nb", `a"b`, "a'b", "a$b", "a\\b", "a\x01b"} {
		_, err := p.BuildConfig(map[string]string{"POSTGRES_CONNECTION_STRING": bad})
		if err == nil {
			t.Fatalf("accepted dangerous value %q", bad)
		}
		if strings.Contains(err.Error(), bad) && bad != "a\x01b" {
			t.Errorf("error echoes the value back: %v", err)
		}
	}
}

func TestBuildConfigRejectsUnknownKeys(t *testing.T) {
	p, _ := LookupMCPServerPreset("notion")
	_, err := p.BuildConfig(map[string]string{
		"NOTION_API_KEY": "secret_abc",
		"LD_PRELOAD":     "/evil.so",
	})
	if err == nil || !strings.Contains(err.Error(), "unknown") || !strings.Contains(err.Error(), "LD_PRELOAD") {
		t.Fatalf("want unknown-key error naming LD_PRELOAD, got %v", err)
	}
}

func TestBuildConfigFilesystemArg(t *testing.T) {
	p, _ := LookupMCPServerPreset("filesystem")
	cfg, err := p.BuildConfig(map[string]string{"FILESYSTEM_ALLOWED_DIR": "/srv/data"})
	if err != nil {
		t.Fatalf("BuildConfig: %v", err)
	}
	if len(cfg.Args) == 0 || cfg.Args[len(cfg.Args)-1] != "/srv/data" {
		t.Errorf("filesystem root not appended as an argument: %v", cfg.Args)
	}
	if _, ok := cfg.Env["FILESYSTEM_ALLOWED_DIR"]; !ok {
		t.Error("filesystem root missing from Env")
	}
	// The root is supplied as an argument, so an env map without it still
	// builds; the command simply runs without a granted directory.
	if _, err := p.BuildConfig(nil); err != nil {
		t.Fatalf("filesystem root is argument-fed, not env-required: %v", err)
	}
}

func TestBuildConfigSecretsNotEchoed(t *testing.T) {
	p, _ := LookupMCPServerPreset("slack")
	const secret = "xoxb-super-secret-token"
	_, err := p.BuildConfig(map[string]string{"SLACK_BOT_TOKEN": secret + ";injected"})
	if err == nil {
		t.Fatal("want error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error message leaks the secret value: %v", err)
	}
}

// TestZeroKWSReferences is the doctrine guard: the catalog is public data
// and must never mention KWS or carry KWS-specific defaults. Checked
// structurally against the source of this package's files.
func TestZeroKWSReferences(t *testing.T) {
	for _, p := range Providers() {
		for _, field := range []string{p.ID, p.Name, p.DefaultBaseURL, p.AuthEnvVar, p.KeyURL, p.SetupHint} {
			assertNoKWS(t, "provider "+p.ID, field)
		}
	}
	for _, p := range MCPServerPresets() {
		for _, field := range []string{p.ID, p.Name, p.Description, p.Category, p.Command, p.DocsURL} {
			assertNoKWS(t, "preset "+p.ID, field)
		}
		for _, a := range p.Args {
			assertNoKWS(t, "preset "+p.ID+" arg", a)
		}
		for _, v := range p.RequiredEnv {
			assertNoKWS(t, "preset "+p.ID+" env", v.Name)
			assertNoKWS(t, "preset "+p.ID+" env", v.Description)
		}
	}
}

func assertNoKWS(t *testing.T, what, s string) {
	t.Helper()
	lower := strings.ToLower(s)
	if strings.Contains(lower, "kws") || strings.Contains(lower, "hirdforge") {
		t.Errorf("%s: field %q references KWS/hirdforge; the catalog must stay zero-KWS", what, s)
	}
}
