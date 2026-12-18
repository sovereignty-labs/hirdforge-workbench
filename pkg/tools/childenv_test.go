package tools

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A command the exec tool runs does not see the server's own credentials,
// and still sees the server's non-secret settings and the rest of the
// operator's environment.
func TestExecToolEnvOmitsServerCredentials(t *testing.T) {
	secrets := map[string]string{
		"HIRDFORGE_WORKBENCH_TOKEN":             "bearer-do-not-leak",
		"HIRDFORGE_WORKBENCH_GITEA_TOKEN":       "forge-do-not-leak",
		"HIRDFORGE_WORKBENCH_KEYRING_KEY":       "keyring-do-not-leak",
		"HIRDFORGE_WORKBENCH_INFERENCE_API_KEY": "inference-do-not-leak",
	}
	for k, v := range secrets {
		t.Setenv(k, v)
	}
	t.Setenv("HIRDFORGE_WORKBENCH_DATA_DIR", "/srv/wb-data")
	t.Setenv("HIRDFORGE_WORKBENCH_PORT", "7777")
	t.Setenv("MY_OWN_API_KEY", "operators-own-variable")

	tool := &ExecTool{Timeout: 10 * time.Second, WorkDir: t.TempDir()}
	res := tool.Execute(map[string]interface{}{"command": "env"})
	if res.Error != "" {
		t.Fatalf("exec env: %s", res.Error)
	}
	if strings.Contains(res.Output, "do-not-leak") {
		t.Fatalf("a server credential reached the command's environment:\n%s", res.Output)
	}
	for _, want := range []string{
		"HIRDFORGE_WORKBENCH_DATA_DIR=/srv/wb-data",
		"HIRDFORGE_WORKBENCH_PORT=7777",
		"MY_OWN_API_KEY=operators-own-variable",
	} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("command environment lost %s", want)
		}
	}
}

// H1-A: the entire HIRDFORGE_WORKBENCH_TLS_* namespace is stripped, not just
// the _KEY half — a child inheriting the cert without its key is worse off
// than one with neither.
func TestChildEnvStripsAllTLSEnv(t *testing.T) {
	t.Setenv("HIRDFORGE_WORKBENCH_TLS_CERT", "/srv/certs/wb.pem")
	t.Setenv("HIRDFORGE_WORKBENCH_TLS_KEY", "/srv/certs/wb-key.pem")
	t.Setenv("HIRDFORGE_WORKBENCH_DATA_DIR", "/srv/wb-data")

	env := ChildEnv()
	joined := strings.Join(env, "\n")
	for _, leak := range []string{"HIRDFORGE_WORKBENCH_TLS_CERT", "HIRDFORGE_WORKBENCH_TLS_KEY"} {
		if strings.Contains(joined, leak) {
			t.Errorf("%s must be stripped from ChildEnv", leak)
		}
	}
	// Non-TLS non-secret settings still pass through.
	if !strings.Contains(joined, "HIRDFORGE_WORKBENCH_DATA_DIR=/srv/wb-data") {
		t.Error("non-secret server settings must survive ChildEnv")
	}
	// Lowercase spellings are stripped too.
	t.Setenv("hirdforge_workbench_tls_cert", "/srv/certs/lower.pem")
	if strings.Contains(strings.Join(ChildEnv(), "\n"), "hirdforge_workbench_tls_cert") {
		t.Error("lowercase TLS env must be stripped too")
	}
}

// The active Go toolchain's bin directory is appended to PATH when present on
// disk and not already listed; existing PATH order is preserved; nothing
// happens when no Go binary is found or the directory is already listed.
func TestEnsureGoBinPath(t *testing.T) {
	sep := string(os.PathListSeparator)
	baseTmp := t.TempDir()
	dirA := filepath.Join(baseTmp, "a")
	dirB := filepath.Join(baseTmp, "b")
	basePath := dirA + sep + dirB
	binDir := goBinDir()

	got := ensureGoBinPath([]string{"PATH=" + basePath})
	if binDir == "" {
		if got[0] != "PATH="+basePath {
			t.Errorf("goBinDir absent: PATH must be untouched, got %q", got[0])
		}
	} else {
		listed := filepath.SplitList(strings.TrimPrefix(got[0], "PATH="))
		if listed[len(listed)-1] != binDir {
			t.Errorf("goBinDir present: must be appended last (%q), got %q", binDir, got[0])
		}
		if listed[0] != dirA || listed[1] != dirB {
			t.Errorf("existing PATH order must be preserved, got %q", got[0])
		}

		// Already present -> unchanged, no duplicate.
		already := "PATH=" + dirB + sep + binDir
		if gotAlready := ensureGoBinPath([]string{already}); gotAlready[0] != already {
			t.Errorf("an existing goBinDir entry must not be duplicated: got %q, want %q", gotAlready[0], already)
		}

		// No PATH at all -> a PATH is established pointing at binDir (never empty).
		gotNoPath := ensureGoBinPath(nil)
		if len(gotNoPath) != 1 || gotNoPath[0] != "PATH="+binDir {
			t.Errorf("a child with no PATH should get PATH=%s, got %v", binDir, gotNoPath)
		}
	}

	t.Run("prefers active PATH go over canonical fallback", func(t *testing.T) {
		fakeBin := filepath.Join(t.TempDir(), "hostedtoolcache", "go", "1.26.0", "x64", "bin")
		writeFakeGoBinary(t, fakeBin, 0o755)
		t.Setenv("PATH", fakeBin)
		t.Setenv("GOROOT", "")

		if gotDir := goBinDir(); gotDir != fakeBin {
			t.Fatalf("goBinDir() = %q, want %q", gotDir, fakeBin)
		}
		gotEnv := ensureGoBinPath([]string{"PATH=" + basePath})
		want := "PATH=" + basePath + sep + fakeBin
		if gotEnv[0] != want {
			t.Errorf("ensureGoBinPath() = %q, want %q", gotEnv[0], want)
		}
		gotNil := ensureGoBinPath(nil)
		if len(gotNil) != 1 || gotNil[0] != "PATH="+fakeBin {
			t.Errorf("ensureGoBinPath(nil) = %v, want [PATH=%s]", gotNil, fakeBin)
		}
	})

	t.Run("falls back to GOROOT when PATH has no go", func(t *testing.T) {
		emptyDir := t.TempDir()
		fakeRoot := t.TempDir()
		fakeBin := filepath.Join(fakeRoot, "bin")
		writeFakeGoBinary(t, fakeBin, 0o755)
		t.Setenv("PATH", emptyDir)
		t.Setenv("GOROOT", fakeRoot)

		if gotDir := goBinDir(); gotDir != fakeBin {
			t.Fatalf("goBinDir() = %q, want %q", gotDir, fakeBin)
		}
	})

	if runtime.GOOS != "windows" {
		t.Run("ignores non-executable go file on Unix", func(t *testing.T) {
			nonExecDir := t.TempDir()
			writeFakeGoBinary(t, nonExecDir, 0o644)
			t.Setenv("PATH", nonExecDir)
			t.Setenv("GOROOT", "")

			if gotDir := goBinDir(); gotDir == nonExecDir {
				t.Errorf("goBinDir() picked non-executable file in %q", nonExecDir)
			}
		})
	}

	t.Run("ensureGoBinPathDir handles absent dir and edge cases", func(t *testing.T) {
		if gotAbsent := ensureGoBinPathDir([]string{"PATH=" + basePath}, ""); gotAbsent[0] != "PATH="+basePath {
			t.Errorf("empty binDir must leave PATH untouched, got %q", gotAbsent[0])
		}
		if gotNil := ensureGoBinPathDir(nil, ""); len(gotNil) != 0 {
			t.Errorf("empty binDir with nil env must stay nil, got %v", gotNil)
		}
		sampleBin := filepath.Join(t.TempDir(), "go", "bin")
		if gotEmptyPath := ensureGoBinPathDir([]string{"PATH="}, sampleBin); gotEmptyPath[0] != "PATH="+sampleBin {
			t.Errorf("empty PATH= should become PATH=%s, got %q", sampleBin, gotEmptyPath[0])
		}
		if gotClean := ensureGoBinPathDir([]string{"PATH=" + sampleBin + string(filepath.Separator)}, sampleBin); gotClean[0] != "PATH="+sampleBin+string(filepath.Separator) {
			t.Errorf("trailing separator should still deduplicate, got %q", gotClean[0])
		}
	})
}

func writeFakeGoBinary(t *testing.T, dir string, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "go"
	if runtime.GOOS == "windows" {
		name = "go.exe"
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), perm); err != nil {
		t.Fatal(err)
	}
}

func TestIsServerSecretEnv(t *testing.T) {
	for name, want := range map[string]bool{
		"HIRDFORGE_WORKBENCH_TOKEN":             true,
		"HIRDFORGE_WORKBENCH_GITEA_TOKEN":       true,
		"HIRDFORGE_WORKBENCH_KEYRING_KEY":       true,
		"HIRDFORGE_WORKBENCH_INFERENCE_API_KEY": true,
		"hirdforge_workbench_token":             true,
		"HIRDFORGE_WORKBENCH_TLS_KEY":           true, // a path, but to a private key
		"HIRDFORGE_WORKBENCH_DATA_DIR":          false,
		"HIRDFORGE_WORKBENCH_INFERENCE_URL":     false,
		"HIRDFORGE_WORKBENCH_GITEA_HOST":        false,
		"GITHUB_TOKEN":                          false,
		"PATH":                                  false,
	} {
		if got := isServerSecretEnv(name); got != want {
			t.Errorf("isServerSecretEnv(%q) = %v, want %v", name, got, want)
		}
	}
}

// P1-6: the forge credentials reach the child environment by name, not just
// through the HIRDFORGE_WORKBENCH_ namespace: GITEA_TOKEN and
// GITEA_REVIEWERS_TOKEN are stripped from ChildEnv, while GITHUB_TOKEN (and
// everything else outside the stripped set) passes through untouched.
func TestChildEnvStripsForgeTokensButKeepsGitHubToken(t *testing.T) {
	t.Setenv("GITEA_TOKEN", "forge-do-not-leak")
	t.Setenv("GITEA_REVIEWERS_TOKEN", "reviewers-do-not-leak")
	t.Setenv("GITHUB_TOKEN", "github-operators-own")

	joined := strings.Join(ChildEnv(), "\n")
	for _, leak := range []string{"GITEA_TOKEN=forge-do-not-leak", "GITEA_REVIEWERS_TOKEN=reviewers-do-not-leak"} {
		if strings.Contains(joined, leak) {
			t.Errorf("%s must be stripped from ChildEnv", strings.SplitN(leak, "=", 2)[0])
		}
	}
	if !strings.Contains(joined, "GITHUB_TOKEN=github-operators-own") {
		t.Error("GITHUB_TOKEN passthrough must be preserved")
	}
}

// P1-3: edit refuses a file larger than the read cap instead of pulling the
// whole thing into memory (uncapped os.ReadFile could OOM the server).
func TestEditRefusesOversizedFile(t *testing.T) {
	ws := t.TempDir()
	big := strings.Repeat("x", 2*maxFileSize+1024)
	if err := os.WriteFile(filepath.Join(ws, "big.txt"), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	res := (&EditTool{WorkDir: ws}).Execute(map[string]interface{}{
		"path": "big.txt", "old_str": "x", "new_str": "y",
	})
	if res.Error == "" || !strings.Contains(res.Error, "exceeds") {
		t.Fatalf("edit of a huge file: error = %q, want a too-large refusal", res.Error)
	}
	if data, _ := os.ReadFile(filepath.Join(ws, "big.txt")); string(data) != big {
		t.Fatal("the huge file was modified despite the refusal")
	}
}
