package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	scmspkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/scms"
)

// TestResolveConfigDefaults pins the loopback-only startup defaults:
// 127.0.0.1:7777 and a data dir under the operator's home.
func TestResolveConfigDefaults(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("HIRDFORGE_WORKBENCH_HOST", "")
	t.Setenv("HIRDFORGE_WORKBENCH_PORT", "")
	t.Setenv("HIRDFORGE_WORKBENCH_DATA_DIR", "")
	t.Setenv("HIRDFORGE_WORKBENCH_TOKEN", "")
	t.Setenv("HIRDFORGE_WORKBENCH_SANDBOX_EXTRA_PORTS", "")

	cfg, err := ResolveConfig("")
	if err != nil {
		t.Fatalf("ResolveConfig() error = %v", err)
	}
	if cfg.Addr != "127.0.0.1:7777" {
		t.Errorf("default addr = %q, want 127.0.0.1:7777", cfg.Addr)
	}
	wantDataDir := filepath.Join(home, ".hirdforge-workbench")
	if cfg.DataDir != wantDataDir {
		t.Errorf("default data dir = %q, want %q", cfg.DataDir, wantDataDir)
	}
	if cfg.Token != "" {
		t.Errorf("default token = %q, want empty", cfg.Token)
	}
	if len(cfg.SandboxExtraPorts) != 0 {
		t.Errorf("default SandboxExtraPorts = %v, want empty", cfg.SandboxExtraPorts)
	}
}

// TestResolveConfigEnvOverrides pins the HIRDFORGE_WORKBENCH_* variables.
func TestResolveConfigEnvOverrides(t *testing.T) {
	t.Setenv("HIRDFORGE_WORKBENCH_HOST", "127.0.0.1")
	t.Setenv("HIRDFORGE_WORKBENCH_PORT", "9999")
	t.Setenv("HIRDFORGE_WORKBENCH_TOKEN", "tok")
	t.Setenv("HIRDFORGE_WORKBENCH_DATA_DIR", t.TempDir())

	cfg, err := ResolveConfig("")
	if err != nil {
		t.Fatalf("ResolveConfig() error = %v", err)
	}
	if cfg.Addr != "127.0.0.1:9999" {
		t.Errorf("addr = %q, want 127.0.0.1:9999", cfg.Addr)
	}
	if cfg.Token != "tok" {
		t.Errorf("token = %q, want tok", cfg.Token)
	}
}

// TestResolveConfigAddrOverrideWins: the -addr flag beats the env vars.
func TestResolveConfigAddrOverrideWins(t *testing.T) {
	t.Setenv("HIRDFORGE_WORKBENCH_HOST", "127.0.0.1")
	t.Setenv("HIRDFORGE_WORKBENCH_PORT", "9999")
	t.Setenv("HIRDFORGE_WORKBENCH_DATA_DIR", t.TempDir())

	cfg, err := ResolveConfig("127.0.0.1:8888")
	if err != nil {
		t.Fatalf("ResolveConfig() error = %v", err)
	}
	if cfg.Addr != "127.0.0.1:8888" {
		t.Errorf("addr = %q, want 127.0.0.1:8888 (the -addr override must win)", cfg.Addr)
	}
}

// TestResolveConfigModels: the model list parses a comma-separated env value
// (trimmed, empties dropped) and the default model must be in it.
func TestResolveConfigModels(t *testing.T) {
	t.Setenv("HIRDFORGE_WORKBENCH_MODELS", " alpha, beta ,,gamma ")
	t.Setenv("HIRDFORGE_WORKBENCH_MODEL", "beta")
	t.Setenv("HIRDFORGE_WORKBENCH_DATA_DIR", t.TempDir())

	cfg, err := ResolveConfig("")
	if err != nil {
		t.Fatalf("ResolveConfig() error = %v", err)
	}
	if len(cfg.Models) != 3 || cfg.Models[0] != "alpha" || cfg.Models[1] != "beta" || cfg.Models[2] != "gamma" {
		t.Errorf("models = %v, want [alpha beta gamma]", cfg.Models)
	}
	if cfg.DefaultModel != "beta" {
		t.Errorf("default model = %q, want beta", cfg.DefaultModel)
	}
}

// TestResolveConfigDefaultModelNotInList: a default naming a model outside
// the list is a startup error, not a runtime surprise.
func TestResolveConfigDefaultModelNotInList(t *testing.T) {
	t.Setenv("HIRDFORGE_WORKBENCH_MODELS", "alpha")
	t.Setenv("HIRDFORGE_WORKBENCH_MODEL", "nope")
	t.Setenv("HIRDFORGE_WORKBENCH_DATA_DIR", t.TempDir())
	if _, err := ResolveConfig(""); err == nil {
		t.Fatal("expected an error for a default model outside the list, got nil")
	}
}

// TestResolveConfigRejectsRelativeDataDir: on-disk state must not depend on
// the process working directory.
func TestResolveConfigRejectsRelativeDataDir(t *testing.T) {
	t.Setenv("HIRDFORGE_WORKBENCH_DATA_DIR", "relative/dir")
	if _, err := ResolveConfig(""); err == nil {
		t.Fatal("expected an error for a relative data dir, got nil")
	}
}

// TestResolveConfigRejectsUnparseableAddr: a malformed -addr is a startup
// error, not a silent fallback.
func TestResolveConfigRejectsUnparseableAddr(t *testing.T) {
	t.Setenv("HIRDFORGE_WORKBENCH_DATA_DIR", t.TempDir())
	if _, err := ResolveConfig("garbage"); err == nil {
		t.Fatal("expected an error for an unparseable listen address, got nil")
	}
}

func TestResolveConfigSandboxExtraPorts(t *testing.T) {
	t.Run("valid with spaces and duplicates", func(t *testing.T) {
		t.Setenv("HIRDFORGE_WORKBENCH_DATA_DIR", t.TempDir())
		t.Setenv("HIRDFORGE_WORKBENCH_SANDBOX_EXTRA_PORTS", " 8011, 8003 , , 8011, 8204 ")

		cfg, err := ResolveConfig("")
		if err != nil {
			t.Fatalf("ResolveConfig() error = %v", err)
		}
		want := []uint16{8003, 8011, 8204}
		if !slices.Equal(cfg.SandboxExtraPorts, want) {
			t.Errorf("SandboxExtraPorts = %v, want %v", cfg.SandboxExtraPorts, want)
		}
	})

	t.Run("empty env", func(t *testing.T) {
		t.Setenv("HIRDFORGE_WORKBENCH_DATA_DIR", t.TempDir())
		t.Setenv("HIRDFORGE_WORKBENCH_SANDBOX_EXTRA_PORTS", "")

		cfg, err := ResolveConfig("")
		if err != nil {
			t.Fatalf("ResolveConfig() error = %v", err)
		}
		if len(cfg.SandboxExtraPorts) != 0 {
			t.Errorf("SandboxExtraPorts = %v, want empty", cfg.SandboxExtraPorts)
		}
	})

	for _, bad := range []string{"0", "65536", "abc", "-1"} {
		t.Run("invalid_"+bad, func(t *testing.T) {
			t.Setenv("HIRDFORGE_WORKBENCH_DATA_DIR", t.TempDir())
			t.Setenv("HIRDFORGE_WORKBENCH_SANDBOX_EXTRA_PORTS", bad)

			_, err := ResolveConfig("")
			if err == nil {
				t.Fatalf("ResolveConfig() with %q = nil error, want non-nil", bad)
			}
			if !strings.Contains(err.Error(), "HIRDFORGE_WORKBENCH_SANDBOX_EXTRA_PORTS") {
				t.Errorf("error %q should name HIRDFORGE_WORKBENCH_SANDBOX_EXTRA_PORTS", err.Error())
			}
			if !strings.Contains(err.Error(), bad) {
				t.Errorf("error %q should mention offending token %q", err.Error(), bad)
			}
		})
	}
}

// The env forge token is a credential for one forge. A token with no host
// is a refuse-to-start, and the host setting accepts the spellings an
// operator would type.
func TestResolveConfigBindsGiteaTokenToHost(t *testing.T) {
	t.Setenv(envDataDir, t.TempDir())
	t.Setenv(envGiteaToken, "s3cr3t-forge-value")
	t.Setenv(scmspkg.EnvGiteaHost, "")
	if _, err := ResolveConfig(""); err == nil || !strings.Contains(err.Error(), scmspkg.EnvGiteaHost) {
		t.Fatalf("token without host: err = %v, want a refusal naming %s", err, scmspkg.EnvGiteaHost)
	} else if strings.Contains(err.Error(), "s3cr3t-forge-value") {
		t.Fatalf("refusal leaks the token: %v", err)
	}
	for raw, want := range map[string]string{
		"git.example.com":                 "git.example.com",
		"Git.Example.com":                 "git.example.com",
		"git.example.com:3000":            "git.example.com_3000",
		"https://git.example.com":         "git.example.com",
		"https://git.example.com:3000/x/": "git.example.com_3000",
	} {
		t.Setenv(scmspkg.EnvGiteaHost, raw)
		cfg, err := ResolveConfig("")
		if err != nil || cfg.GiteaHost != want {
			t.Errorf("host %q: GiteaHost = %q, err = %v, want %q", raw, cfg.GiteaHost, err, want)
		}
	}
	for _, bad := range []string{"git.example.com/owner", "user@git.example.com", "git.example.com:http"} {
		t.Setenv(scmspkg.EnvGiteaHost, bad)
		if _, err := ResolveConfig(""); err == nil {
			t.Errorf("host %q accepted, want an error", bad)
		}
	}
	// No token: the host setting alone is harmless and nothing is required.
	t.Setenv(envGiteaToken, "")
	t.Setenv(scmspkg.EnvGiteaHost, "")
	if _, err := ResolveConfig(""); err != nil {
		t.Fatalf("no token, no host: %v", err)
	}
}

// The native tool loop's per-turn round cap is operator-tunable: unset
// takes the built-in default, a value in range is honoured, and anything
// else is a refuse-to-start naming the variable and the offending token —
// the same convention as the sandbox port list.
func TestResolveConfigMaxToolRounds(t *testing.T) {
	t.Setenv(envDataDir, t.TempDir())

	t.Setenv(envMaxToolRounds, "")
	cfg, err := ResolveConfig("")
	if err != nil {
		t.Fatalf("unset %s: %v", envMaxToolRounds, err)
	}
	if cfg.MaxToolRounds != sessionMaxToolRounds {
		t.Errorf("unset %s: MaxToolRounds = %d, want the default %d", envMaxToolRounds, cfg.MaxToolRounds, sessionMaxToolRounds)
	}

	t.Setenv(envMaxToolRounds, " 45 ")
	cfg, err = ResolveConfig("")
	if err != nil {
		t.Fatalf("%s=45: %v", envMaxToolRounds, err)
	}
	if cfg.MaxToolRounds != 45 {
		t.Errorf("%s=45: MaxToolRounds = %d, want 45", envMaxToolRounds, cfg.MaxToolRounds)
	}

	for _, bad := range []string{"0", "-1", "501", "abc", "45.9", "45,46"} {
		t.Setenv(envMaxToolRounds, bad)
		cfg, err := ResolveConfig("")
		if err == nil {
			t.Errorf("%s=%q accepted (MaxToolRounds = %d), want a refusal", envMaxToolRounds, bad, cfg.MaxToolRounds)
			continue
		}
		if !strings.Contains(err.Error(), envMaxToolRounds) || !strings.Contains(err.Error(), bad) {
			t.Errorf("%s=%q: err = %v, want a refusal naming the variable and %q", envMaxToolRounds, bad, err, bad)
		}
	}

	// The widest cap an operator may ask for is accepted verbatim.
	t.Setenv(envMaxToolRounds, "500")
	cfg, err = ResolveConfig("")
	if err != nil || cfg.MaxToolRounds != 500 {
		t.Errorf("%s=500: MaxToolRounds = %d, err = %v, want 500", envMaxToolRounds, cfg.MaxToolRounds, err)
	}
}

// The private-network opt-out (Wave 2 P1-1/P1-2) is one unambiguous switch:
// unset or any value other than "1" keeps the SSRF guards on; exactly "1"
// lifts them.
func TestResolveConfigAllowPrivateNetwork(t *testing.T) {
	t.Setenv(envDataDir, t.TempDir())

	t.Setenv(envAllowPrivateNet, "")
	cfg, err := ResolveConfig("")
	if err != nil {
		t.Fatalf("unset %s: %v", envAllowPrivateNet, err)
	}
	if cfg.AllowPrivateNetwork {
		t.Errorf("unset %s: AllowPrivateNetwork = true, want the guards on", envAllowPrivateNet)
	}

	t.Setenv(envAllowPrivateNet, " 1 ")
	cfg, err = ResolveConfig("")
	if err != nil {
		t.Fatalf("%s=1: %v", envAllowPrivateNet, err)
	}
	if !cfg.AllowPrivateNetwork {
		t.Errorf("%s=1: AllowPrivateNetwork = false, want true", envAllowPrivateNet)
	}

	for _, off := range []string{"0", "true", "yes", "True", "10"} {
		t.Setenv(envAllowPrivateNet, off)
		cfg, err := ResolveConfig("")
		if err != nil {
			t.Fatalf("%s=%q: %v", envAllowPrivateNet, off, err)
		}
		if cfg.AllowPrivateNetwork {
			t.Errorf("%s=%q: AllowPrivateNetwork = true, want the guards on (only \"1\" opts out)", envAllowPrivateNet, off)
		}
	}
}
