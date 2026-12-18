package tools

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fixturePage is the local page the browser round-trip test navigates to: a
// title, a heading, a button that rewrites a div on click, a text input, and
// a link — enough to exercise navigate, snapshot, click, and type.
const fixturePage = `<!DOCTYPE html>
<html><head><title>Fixture Page</title></head>
<body>
  <h1>Hello fixture</h1>
  <button id="btn" onclick="document.getElementById('out').textContent='clicked'">Click me</button>
  <div id="out">not yet</div>
  <input id="name" type="text" placeholder="your name">
  <a href="/other">a link</a>
</body></html>`

// newTestBrowser resolves the real Chromium and returns a Browser pointed at
// it, skipping loudly when no Chromium is available (the acceptance line
// needs a real browser; a skip names the reason).
func newTestBrowser(t *testing.T) *Browser {
	t.Helper()
	path, err := ResolveChrome()
	if err != nil {
		t.Skipf("no Chromium available: %v", err)
	}
	b := &Browser{chromePath: path, AllowPrivateNetwork: true}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

func startFixture(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(fixturePage))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestBrowserNavigateSnapshotRoundTrip is the acceptance line: navigate to a
// local fixture page and snapshot it; the snapshot carries the fixture's
// title, heading, and interactive elements.
func TestBrowserNavigateSnapshotRoundTrip(t *testing.T) {
	b := newTestBrowser(t)
	srv := startFixture(t)

	nav := b.Tools()[0] // browser-navigate
	res := nav.Execute(map[string]interface{}{"url": srv.URL})
	if res.Error != "" {
		t.Fatalf("navigate: %s", res.Error)
	}
	if !strings.Contains(res.Output, "Fixture Page") {
		t.Errorf("navigate output = %q, want the fixture title", res.Output)
	}

	snap := b.Tools()[1] // browser-snapshot
	res = snap.Execute(nil)
	if res.Error != "" {
		t.Fatalf("snapshot: %s", res.Error)
	}
	for _, want := range []string{"Hello fixture", `id="btn"`, `id="name"`, "a link"} {
		if !strings.Contains(res.Output, want) {
			t.Errorf("snapshot missing %q:\n%s", want, res.Output)
		}
	}
}

// TestBrowserClick pins the click tool: clicking the fixture's button
// rewrites the div, and a follow-up snapshot shows the change.
func TestBrowserClick(t *testing.T) {
	b := newTestBrowser(t)
	srv := startFixture(t)
	tools := b.Tools()
	if res := tools[0].Execute(map[string]interface{}{"url": srv.URL}); res.Error != "" {
		t.Fatalf("navigate: %s", res.Error)
	}
	if res := tools[2].Execute(map[string]interface{}{"selector": "#btn"}); res.Error != "" {
		t.Fatalf("click: %s", res.Error)
	}
	res := tools[1].Execute(nil)
	if res.Error != "" {
		t.Fatalf("snapshot: %s", res.Error)
	}
	if !strings.Contains(res.Output, "clicked") {
		t.Errorf("after click, snapshot = %q, want the rewritten div", res.Output)
	}
}

// TestBrowserType pins the type tool: typing into the fixture's input shows
// the value in a follow-up snapshot.
func TestBrowserType(t *testing.T) {
	b := newTestBrowser(t)
	srv := startFixture(t)
	tools := b.Tools()
	if res := tools[0].Execute(map[string]interface{}{"url": srv.URL}); res.Error != "" {
		t.Fatalf("navigate: %s", res.Error)
	}
	if res := tools[3].Execute(map[string]interface{}{"selector": "#name", "text": "Alice"}); res.Error != "" {
		t.Fatalf("type: %s", res.Error)
	}
	res := tools[1].Execute(nil)
	if res.Error != "" {
		t.Fatalf("snapshot: %s", res.Error)
	}
	if !strings.Contains(res.Output, "Alice") {
		t.Errorf("after type, snapshot = %q, want the typed value", res.Output)
	}
}

// TestBrowserMissingSelectorLoud pins the loud failure: a click/type on a
// selector that matches nothing is an error naming the selector, not a silent
// no-op.
func TestBrowserMissingSelectorLoud(t *testing.T) {
	b := newTestBrowser(t)
	// Real headless Chromium, real click, real error path — only the wait for
	// the (never-appearing) element is shortened (production default: 15s).
	b.actionTimeout = 400 * time.Millisecond
	srv := startFixture(t)
	tools := b.Tools()
	if res := tools[0].Execute(map[string]interface{}{"url": srv.URL}); res.Error != "" {
		t.Fatalf("navigate: %s", res.Error)
	}
	res := tools[2].Execute(map[string]interface{}{"selector": "#does-not-exist"})
	if res.Error == "" {
		t.Fatal("click on a missing selector must error")
	} else if !strings.Contains(res.Error, "#does-not-exist") {
		t.Errorf("error = %q, want the selector named", res.Error)
	}
}

// TestBrowserElementTimeoutDefault pins the production wait bound at 15s: the
// test-only actionTimeout override must never leak into the default.
func TestBrowserElementTimeoutDefault(t *testing.T) {
	if got := NewBrowser().elementTimeout(); got != 15*time.Second {
		t.Errorf("default elementTimeout = %v, want 15s", got)
	}
	if got := (&Browser{actionTimeout: time.Second}).elementTimeout(); got != time.Second {
		t.Errorf("override elementTimeout = %v, want 1s", got)
	}
}

// TestBrowserUnavailableLoud pins the no-Chromium path: a Browser with no
// resolved binary returns a loud error on every tool call, and the reason
// names the fix.
func TestBrowserUnavailableLoud(t *testing.T) {
	b := &Browser{} // chromePath empty
	for _, tool := range b.Tools() {
		res := tool.Execute(map[string]interface{}{"url": "http://x", "selector": "#a", "text": "t"})
		if res.Error == "" {
			t.Errorf("%s: expected a loud error with no Chromium", tool.Name())
		} else if !strings.Contains(res.Error, "browser unavailable") {
			t.Errorf("%s error = %q, want the unavailable reason", tool.Name(), res.Error)
		}
	}
}

// TestResolveChromeEnv pins the env-var resolution: a set
// HIRDFORGE_WORKBENCH_CHROME that is a file wins; one that is not a file is a
// loud error (not a silent fall-through to PATH).
func TestResolveChromeEnv(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "chrome")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HIRDFORGE_WORKBENCH_CHROME", fake)
	got, err := ResolveChrome()
	if err != nil {
		t.Fatalf("ResolveChrome with a valid env path: %v", err)
	}
	if got != fake {
		t.Errorf("ResolveChrome = %s, want the env path %s", got, fake)
	}

	t.Setenv("HIRDFORGE_WORKBENCH_CHROME", filepath.Join(dir, "missing"))
	if _, err := ResolveChrome(); err == nil {
		t.Fatal("a missing env path must be a loud error, not a fall-through")
	}
}

// P1-2: navigate rejects non-http(s) schemes before any browser launch, and
// rejects loopback/link-local/metadata hosts unless AllowPrivateNetwork is
// set (the httptest-backed tests opt in explicitly).
func TestValidateNavigateURLPolicy(t *testing.T) {
	for _, rawURL := range []string{
		"file:///etc/passwd",
		"javascript:alert(1)",
		"data:text/html,<script>alert(1)</script>",
		"chrome://settings",
		"about:blank",
		"gitea://owner/repo",
		"/relative/path",
	} {
		if err := validateNavigateURL(&Browser{}, rawURL); err == nil {
			t.Errorf("navigate %q should be refused", rawURL)
		}
	}

	// Public hosts pass even without the opt-in.
	for _, rawURL := range []string{"https://example.com", "http://example.com:8080/x"} {
		if err := validateNavigateURL(&Browser{}, rawURL); err != nil {
			t.Errorf("navigate %q should be allowed: %v", rawURL, err)
		}
	}

	// Loopback and metadata hosts are refused by default ...
	b := &Browser{}
	for _, rawURL := range []string{
		"http://127.0.0.1:8080/x",
		"http://localhost:8080/",
		"http://169.254.169.254/latest/meta-data/",
		"http://[::1]/",
		"http://0.0.0.0/",
	} {
		if err := validateNavigateURL(b, rawURL); err == nil {
			t.Errorf("navigate %q should be refused by default", rawURL)
		}
	}
	// ... and allowed only with the explicit opt-in.
	optIn := &Browser{AllowPrivateNetwork: true}
	for _, rawURL := range []string{"http://127.0.0.1:8080/x", "http://localhost:8080/"} {
		if err := validateNavigateURL(optIn, rawURL); err != nil {
			t.Errorf("navigate %q with AllowPrivateNetwork should pass: %v", rawURL, err)
		}
	}
}
