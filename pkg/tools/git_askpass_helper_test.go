// Windows GIT_ASKPASS helper tests (Wave 3.5 Fix PR A): under cmd.exe the
// #!/bin/sh helper is useless, so forgeAuthEnv must write a .cmd batch file
// on Windows while keeping the token out of argv and .git/config.
package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestForgeAuthEnvWindowsWritesCmdHelper(t *testing.T) {
	dir := t.TempDir()
	token := "tok3n-SECRET"

	env := forgeAuthEnvForOS(dir, token, "windows")
	if len(env) != 1 {
		t.Fatalf("forgeAuthEnvForOS(windows) = %v, want one GIT_ASKPASS entry", env)
	}
	name, ok := strings.CutPrefix(env[0], "GIT_ASKPASS=")
	if !ok || name == "" {
		t.Fatalf("env entry %q does not name a GIT_ASKPASS helper", env[0])
	}
	if !strings.HasSuffix(name, ".cmd") {
		t.Errorf("helper name %q should end in .cmd so cmd.exe runs it", name)
	}
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatalf("read helper: %v", err)
	}
	script := string(b)
	if !strings.HasPrefix(script, "@echo off\r\n") {
		t.Errorf("helper must start with @echo off and use CRLF, got %q", script)
	}
	if strings.Contains(script, "#!/bin/sh") {
		t.Errorf("Windows helper must not be a shell script: %q", script)
	}
	if !strings.Contains(script, token) {
		t.Errorf("helper must echo the token: %q", script)
	}
	if !strings.Contains(strings.ToLower(script), "username") {
		t.Errorf("helper must answer username prompts: %q", script)
	}

	// Cleanup contract: removeForgeAuthHelper deletes the file.
	removeForgeAuthHelper(env)
	if _, err := os.Stat(name); !os.IsNotExist(err) {
		t.Errorf("helper %s not removed by removeForgeAuthHelper (stat err=%v)", name, err)
	}
}

func TestForgeAskPassCmdScriptEscapesMetacharacters(t *testing.T) {
	script := forgeAskPassCmdScript("ab&c|d")
	for _, metachar := range []string{"&", "|"} {
		if !strings.Contains(script, "^"+metachar) {
			t.Errorf("metacharacter %q not caret-escaped in %q", metachar, script)
		}
	}
	// Literal token chars survive escaping around the metacharacters.
	if !strings.Contains(script, "ab^&c^|d") {
		t.Errorf("token content lost: %q", script)
	}
}

func TestForgeAuthEnvEmptyInputsReturnNil(t *testing.T) {
	if got := forgeAuthEnvForOS("", "tok", "windows"); got != nil {
		t.Errorf("empty dir should yield nil, got %v", got)
	}
	if got := forgeAuthEnvForOS(t.TempDir(), "  ", "windows"); got != nil {
		t.Errorf("empty token should yield nil, got %v", got)
	}
}

func TestForgeAuthEnvUnixKeepsShellHelper(t *testing.T) {
	dir := t.TempDir()
	env := forgeAuthEnvForOS(dir, "tok3n", "linux")
	if len(env) != 1 {
		t.Fatalf("linux forgeAuthEnvForOS = %v, want one entry", env)
	}
	name := strings.TrimPrefix(env[0], "GIT_ASKPASS=")
	if strings.HasSuffix(name, ".cmd") {
		t.Errorf("linux helper should not be a .cmd file: %s", name)
	}
	b, err := os.ReadFile(filepath.Join(dir, filepath.Base(name)))
	if err != nil {
		t.Fatalf("read helper: %v", err)
	}
	if !strings.HasPrefix(string(b), "#!/bin/sh") {
		t.Errorf("linux helper must remain a /bin/sh script: %q", b)
	}
	if !strings.Contains(string(b), "tok3n") {
		t.Errorf("linux helper must echo the token: %q", b)
	}
	removeForgeAuthHelper(env)
}
