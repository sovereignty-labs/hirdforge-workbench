// Tests for the -version / -healthcheck CLI flags (Wave 3.5 Fix PR A):
// release.yml runs `workbench-server.exe -version` before launch, and service
// managers probe -healthcheck for liveness.
package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func TestVersionLinePrefersRealVersionOverBuildCommit(t *testing.T) {
	origVersion := Version
	origCommit := buildCommit
	defer func() {
		Version = origVersion
		buildCommit = origCommit
	}()

	// Release binary with both Version and full buildCommit injected must print
	// Version (matching /health) plus the short commit, not just the raw hash.
	Version = "0.1.0-alpha"
	buildCommit = "abcdef1234567890"
	if got := versionLine(); got != "0.1.0-alpha (abcdef1)" {
		t.Fatalf("versionLine() with release Version + buildCommit = %q, want %q", got, "0.1.0-alpha (abcdef1)")
	}

	// Short buildCommit (<= 7 chars) must not truncate or panic.
	buildCommit = "abc123"
	if got := versionLine(); got != "0.1.0-alpha (abc123)" {
		t.Fatalf("versionLine() with short buildCommit = %q, want %q", got, "0.1.0-alpha (abc123)")
	}

	// Without buildCommit, print Version alone (exact match with /health).
	buildCommit = ""
	if got := versionLine(); got != Version {
		t.Fatalf("versionLine() without buildCommit = %q, want %q", got, Version)
	}

	// When Version is "dev" or empty, fall back to buildCommit if injected.
	buildCommit = "abcdef1234567890"
	for _, devVer := range []string{"dev", ""} {
		Version = devVer
		if got := versionLine(); got != "abcdef1234567890" {
			t.Fatalf("versionLine() with Version=%q + buildCommit = %q, want %q", devVer, got, "abcdef1234567890")
		}
	}

	// When both Version ("dev" or "") and buildCommit are unset, print "dev".
	buildCommit = ""
	for _, devVer := range []string{"dev", ""} {
		Version = devVer
		if got := versionLine(); got != "dev" {
			t.Fatalf("versionLine() with Version=%q and no buildCommit = %q, want %q", devVer, got, "dev")
		}
	}
}

// TestVersionUnification asserts the single-source-of-truth rule (P1-12):
// -version prints the same value /health reports — the Version variable,
// overridable via -ldflags "-X main.Version=...". There is no second dev
// constant that can drift from it.
func TestVersionUnification(t *testing.T) {
	orig := Version
	origCommit := buildCommit
	defer func() {
		Version = orig
		buildCommit = origCommit
	}()
	buildCommit = ""

	Version = "9.9.9-test"
	if got := versionLine(); got != "9.9.9-test" {
		t.Fatalf("versionLine() must track Version: got %q", got)
	}
	// -version must never print the old drifting dev constant.
	Version = "0.1.0-alpha"
	if got := versionLine(); got != "0.1.0-alpha" {
		t.Fatalf("versionLine() default must be the unified Version: got %q", got)
	}
}

func TestHealthcheckPortResolution(t *testing.T) {
	t.Setenv("HIRDFORGE_WORKBENCH_PORT", "9311")

	if got := healthcheckPort("0.0.0.0:8443"); got != "8443" {
		t.Errorf("-addr port should win: got %q", got)
	}
	if got := healthcheckPort(""); got != "9311" {
		t.Errorf("HIRDFORGE_WORKBENCH_PORT should be used when -addr is empty: got %q", got)
	}
	if got := healthcheckPort("no-port-here"); got != "9311" {
		t.Errorf("-addr without a parseable port should fall back to env: got %q", got)
	}

	t.Setenv("HIRDFORGE_WORKBENCH_PORT", "")
	if got := healthcheckPort(""); got != "7777" {
		t.Errorf("default port should be 7777: got %q", got)
	}
}

func TestRunHealthcheckAgainstLiveServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if code := runHealthcheck(strconv.Itoa(srv.Listener.Addr().(*net.TCPAddr).Port)); code != 0 {
		t.Fatalf("runHealthcheck against a 200 /health server != 0")
	}

	// No listener on the port: connection refused must exit 1.
	if code := runHealthcheck(strconv.Itoa(deadTCPPort(t))); code != 1 {
		t.Fatalf("runHealthcheck with no listener != 1")
	}

	// A server that answers non-200 must exit 1.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer bad.Close()
	if code := runHealthcheck(strconv.Itoa(bad.Listener.Addr().(*net.TCPAddr).Port)); code != 1 {
		t.Fatalf("runHealthcheck against a 500 /health server != 1")
	}
}

// deadTCPPort binds and immediately closes a loopback port so connecting to
// it afterwards is refused.
func deadTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	return port
}
