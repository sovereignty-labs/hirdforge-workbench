package main

import (
	"net"
	"strings"
	"testing"
)

func TestOpenBrowserCommandPerPlatform(t *testing.T) {
	const u = "http://127.0.0.1:7777"

	bin, args, err := openBrowserCommand("windows", u)
	if err != nil {
		t.Fatalf("windows: %v", err)
	}
	if bin != "rundll32" {
		t.Errorf("windows bin = %q, want rundll32", bin)
	}
	if len(args) != 2 || args[0] != "url.dll,FileProtocolHandler" || args[1] != u {
		t.Errorf("windows args = %q, want [url.dll,FileProtocolHandler %s]", args, u)
	}

	bin, args, err = openBrowserCommand("darwin", u)
	if err != nil {
		t.Fatalf("darwin: %v", err)
	}
	if bin != "open" {
		t.Errorf("darwin bin = %q, want open", bin)
	}
	if len(args) != 1 || args[0] != u {
		t.Errorf("darwin args = %q, want [%s]", args, u)
	}

	bin, args, err = openBrowserCommand("linux", u)
	if err != nil {
		t.Fatalf("linux: %v", err)
	}
	if bin != "xdg-open" {
		t.Errorf("linux bin = %q, want xdg-open", bin)
	}
	if len(args) != 1 || args[0] != u {
		t.Errorf("linux args = %q, want [%s]", args, u)
	}
}

func TestOpenBrowserCommandRejectsBadInput(t *testing.T) {
	for _, goos := range []string{"windows", "darwin", "linux"} {
		for _, bad := range []string{
			"ftp://example.test/x",
			"file:///etc/passwd",
			"javascript:alert(1)",
			"ssh://host",
			"",
			"not a url at all",
			"http://",
		} {
			if _, _, err := openBrowserCommand(goos, bad); err == nil {
				t.Errorf("%s: openBrowserCommand(%q) accepted a bad URL", goos, bad)
			}
		}
	}
	if _, _, err := openBrowserCommand("plan9", "http://127.0.0.1:7777"); err == nil {
		t.Error("unknown platform accepted")
	}
}

func TestBrowserURL(t *testing.T) {
	cases := []struct {
		addr string
		tls  bool
		want string
	}{
		{"127.0.0.1:7777", false, "http://127.0.0.1:7777"},
		{"127.0.0.1:8443", true, "https://127.0.0.1:8443"},
		{"localhost:7777", false, "http://localhost:7777"},
		{":7777", false, "http://127.0.0.1:7777"},
		{"0.0.0.0:7777", false, "http://127.0.0.1:7777"},
		{"[::]:8443", true, "https://127.0.0.1:8443"},
		{"[::1]:7777", false, "http://[::1]:7777"},
		{"192.0.2.5:7777", false, "http://192.0.2.5:7777"},
	}
	for _, c := range cases {
		got, err := browserURL(c.addr, c.tls)
		if err != nil {
			t.Errorf("browserURL(%q): %v", c.addr, err)
			continue
		}
		if got != c.want {
			t.Errorf("browserURL(%q) = %q, want %q", c.addr, got, c.want)
		}
	}
	if _, err := browserURL("not-an-address", false); err == nil {
		t.Error("browserURL accepted a non address:port string")
	}
}

func TestBrowserURLAlwaysLoopbackSafe(t *testing.T) {
	// Every wildcard/wildcard-ish bind must map to a loopback host, never
	// stay unbound-looking or echo 0.0.0.0 back at the browser.
	for _, addr := range []string{":7777", "0.0.0.0:7777", "[::]:7777"} {
		got, err := browserURL(addr, false)
		if err != nil {
			t.Fatalf("browserURL(%q): %v", addr, err)
		}
		host, _, err := net.SplitHostPort(strings.TrimPrefix(got, "http://"))
		if err != nil {
			t.Fatalf("split %q: %v", got, err)
		}
		if host != "127.0.0.1" && host != "[::1]" {
			t.Errorf("browserURL(%q) = %q, host %q is not loopback", addr, got, host)
		}
	}
}

func TestEnvOpenRequested(t *testing.T) {
	for _, yes := range []string{"1", "true", "TRUE", "True"} {
		if !envOpenRequested(yes) {
			t.Errorf("envOpenRequested(%q) = false, want true", yes)
		}
	}
	for _, no := range []string{"", "0", "false", "FALSE", "yes", "on", "2"} {
		if envOpenRequested(no) {
			t.Errorf("envOpenRequested(%q) = true, want false", no)
		}
	}
}

func TestOpenBrowserAsyncRejectsBadURL(t *testing.T) {
	// A refused scheme must fail before anything is spawned (no process, no
	// error swallowed).
	if err := openBrowserAsync("file:///etc/passwd", "linux"); err == nil {
		t.Error("openBrowserAsync accepted a file:// URL")
	}
	if err := openBrowserAsync("http://127.0.0.1:1", "plan9"); err == nil {
		t.Error("openBrowserAsync accepted an unknown platform")
	}
}
