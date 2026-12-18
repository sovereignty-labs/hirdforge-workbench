package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeChrome writes a script standing in for Chromium: it exits with the
// given code, printing msg to stderr.
func fakeChrome(t *testing.T, exit int, msg string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "chrome")
	body := "#!/bin/sh\n"
	if msg != "" {
		body += "echo '" + msg + "' >&2\n"
	}
	body += "exit " + string(rune('0'+exit)) + "\n"
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// The sandbox is used where Chromium starts with it and not where it does
// not, decided once per binary; an explicit setting overrides the probe.
func TestChromeSandboxProbe(t *testing.T) {
	t.Setenv(EnvChromeSandbox, "")

	ok := fakeChrome(t, 0, "")
	res, first := ProbeChromeSandbox(ok)
	if !res.Usable || !first {
		t.Fatalf("a Chromium that starts sandboxed: %+v first=%v, want usable on the first call", res, first)
	}
	if _, again := ProbeChromeSandbox(ok); again {
		t.Fatal("the probe ran a second time for the same binary")
	}

	bad := fakeChrome(t, 1, "No usable sandbox! Update your kernel or see the docs")
	res, first = ProbeChromeSandbox(bad)
	if res.Usable || !first {
		t.Fatalf("a Chromium that aborts sandboxed: %+v first=%v, want not usable", res, first)
	}
	if want := "No usable sandbox"; !strings.Contains(res.Reason, want) {
		t.Errorf("reason = %q, want it to carry Chromium's own line about the sandbox", res.Reason)
	}

	// Overrides skip the probe entirely.
	t.Setenv(EnvChromeSandbox, "off")
	if res, _ := ProbeChromeSandbox(fakeChrome(t, 0, "")); res.Usable {
		t.Fatalf("%s=off: %+v, want the sandbox off", EnvChromeSandbox, res)
	}
	t.Setenv(EnvChromeSandbox, "on")
	if res, _ := ProbeChromeSandbox(fakeChrome(t, 1, "No usable sandbox!")); !res.Usable {
		t.Fatalf("%s=on: %+v, want the sandbox on without probing", EnvChromeSandbox, res)
	}
}
