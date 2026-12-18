// Package tools — the browser tool (Phase 9, Task 9.9): four tools
// (browser-navigate / browser-snapshot / browser-click / browser-type) that
// share one per-session headless Chromium instance, driven by chromedp. The
// instance is launched lazily on the first browser call and closed at
// session end; a session is one turn, so the page state is per-turn.
//
// Chromium resolution (first hit wins): the HIRDFORGE_WORKBENCH_CHROME env
// var, then PATH (google-chrome, google-chrome-stable, chromium,
// chromium-browser), then the Playwright cache
// (~/.cache/ms-playwright/chromium-<rev>/chrome-linux*/chrome, highest
// revision). No Chromium found, or a launch failure, makes every browser
// tool call return a loud error — never a silent fallback to another binary.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/chromedp"
)

// Browser is a per-session headless Chromium instance shared by the four
// browser-* tools. NewBrowser resolves the Chromium binary; the browser
// process itself is launched lazily on the first tool call.
type Browser struct {
	mu          sync.Mutex
	chromePath  string
	profile     string // ephemeral --user-data-dir (deleted on Close)
	allocCancel context.CancelFunc
	ctx         context.Context
	launched    bool
	failErr     error // set once launch fails; every later call returns it

	// AllowPrivateNetwork opts out of navigate's loopback/link-local/metadata
	// host rejection (the scheme allow-list of http/https still applies). Set
	// it for local preview tests that navigate to an httptest server. The
	// guard reads this field at call time, so it may be set after construction.
	AllowPrivateNetwork bool

	// actionTimeout bounds element-wait actions (click, focus). Zero means the
	// production default (defaultElementTimeout); tests shorten it so a
	// missing-selector path doesn't wait the full default.
	actionTimeout time.Duration
}

const defaultElementTimeout = 15 * time.Second

// elementTimeout is the wait bound for element-targeted actions.
func (b *Browser) elementTimeout() time.Duration {
	if b.actionTimeout > 0 {
		return b.actionTimeout
	}
	return defaultElementTimeout
}

// NewBrowser resolves the Chromium binary (env → PATH → Playwright cache).
// Resolution failure is not fatal here: the browser is created in an
// unavailable state and every tool call returns the loud reason.
func NewBrowser() *Browser {
	b := &Browser{}
	b.chromePath, _ = ResolveChrome()
	return b
}

// ResolveChrome finds the Chromium binary per the resolution order. The
// error names the reason (the loud "browser unavailable" source).
func ResolveChrome() (string, error) {
	if p := os.Getenv("HIRDFORGE_WORKBENCH_CHROME"); p != "" {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
		return "", fmt.Errorf("HIRDFORGE_WORKBENCH_CHROME=%s is not a file", p)
	}
	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser"} {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		dir := filepath.Join(home, ".cache", "ms-playwright")
		if entries, err := os.ReadDir(dir); err == nil {
			best, bestRev := "", -1
			for _, e := range entries {
				if !strings.HasPrefix(e.Name(), "chromium-") {
					continue
				}
				rev, err := strconv.Atoi(strings.TrimPrefix(e.Name(), "chromium-"))
				if err != nil {
					continue
				}
				matches, _ := filepath.Glob(filepath.Join(dir, e.Name(), "chrome-linux*", "chrome"))
				if len(matches) > 0 && rev > bestRev {
					best, bestRev = matches[0], rev
				}
			}
			if best != "" {
				return best, nil
			}
		}
	}
	return "", errors.New("no Chromium found (set HIRDFORGE_WORKBENCH_CHROME, or install chromium / a Playwright chromium)")
}

// Tools returns the four browser tools sharing this instance.
func (b *Browser) Tools() []Tool {
	return []Tool{
		&browserTool{name: "browser-navigate", b: b,
			desc:   "Load a URL into the session's page (waits for load). External network: the operator approves it.",
			params: map[string]string{"url": "Full URL to load (http/https)"},
			run:    browserNavigate},
		&browserTool{name: "browser-snapshot", b: b,
			desc:   "Return the current page's state: URL, title, interactive elements, and page text.",
			params: map[string]string{},
			run:    browserSnapshot},
		&browserTool{name: "browser-click", b: b,
			desc:   "Click the element matching the CSS selector on the current page.",
			params: map[string]string{"selector": "CSS selector of the element to click"},
			run:    browserClick},
		&browserTool{name: "browser-type", b: b,
			desc:   "Clear and type text into the element matching the CSS selector on the current page.",
			params: map[string]string{"selector": "CSS selector of the input", "text": "Text to type"},
			run:    browserType},
	}
}

// Close shuts the browser down (kills Chromium, removes the ephemeral
// profile). Idempotent; safe to call in a defer at session end.
func (b *Browser) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cleanupLocked()
}

func (b *Browser) cleanupLocked() error {
	ctx := b.ctx
	b.ctx = nil
	b.launched = false
	if b.allocCancel != nil {
		// Mirror preview_browser shutdown: cancel the browser cleanly and
		// allow a short bounded grace period for Chromium to stop writing
		// into the ephemeral user-data-dir before removing it.
		if ctx != nil {
			done := make(chan struct{})
			go func() {
				_ = chromedp.Cancel(ctx)
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
			}
		}
		b.allocCancel()
		b.allocCancel = nil
	}
	if b.profile != "" {
		_ = os.RemoveAll(b.profile)
		b.profile = ""
	}
	return nil
}

// ensureLaunched creates the allocator/context and forces Chromium to start
// (a navigate to about:blank), surfacing launch failures now and loud. Once
// launch fails, failErr is set and every later call returns it.
func (b *Browser) ensureLaunched() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failErr != nil {
		return b.failErr
	}
	if b.launched {
		return nil
	}
	if b.chromePath == "" {
		b.failErr = errors.New("browser unavailable: no Chromium found (set HIRDFORGE_WORKBENCH_CHROME or install chromium)")
		return b.failErr
	}
	profile, err := os.MkdirTemp("", "workbench-browser-")
	if err != nil {
		b.failErr = fmt.Errorf("browser unavailable: %v", err)
		return b.failErr
	}
	b.profile = profile
	sandbox, firstProbe := ProbeChromeSandbox(b.chromePath)
	if firstProbe && !sandbox.Usable {
		log.Printf("browser: running Chromium without its sandbox: %s", sandbox.Reason)
	}
	allocCtx, cancel := chromedp.NewExecAllocator(context.Background(),
		chromedp.ExecPath(b.chromePath),
		chromedp.Flag("headless", "new"),
		chromedp.Flag("no-sandbox", !sandbox.Usable),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("disable-dev-shm-usage", true),
		chromedp.Flag("download.default_directory", profile),
		chromedp.WindowSize(1280, 900),
		chromedp.UserDataDir(profile),
	)
	b.allocCancel = cancel
	b.ctx, _ = chromedp.NewContext(allocCtx)

	// Launch probe: chromedp.Run with no actions starts the browser process
	// and creates the target, surfacing launch failures now and loud. It
	// must use the long-lived session context (b.ctx), not a timeout child:
	// the Chrome process is launched via exec.CommandContext with this
	// context, so canceling a short-lived child would kill the browser. The
	// launch is already bounded by chromedp's WS-read timeout (20 s).
	if err := chromedp.Run(b.ctx); err != nil {
		b.failErr = fmt.Errorf("browser unavailable: %v", err)
		b.cleanupLocked()
		return b.failErr
	}
	b.launched = true
	return nil
}

// do runs one chromedp action under a timeout on the session's browser
// context, launching the browser first if needed. chromedp.Run (not
// action.Do) is the entry point: it initializes the browser and target.
func (b *Browser) do(d time.Duration, action chromedp.Action) error {
	if err := b.ensureLaunched(); err != nil {
		return err
	}
	b.mu.Lock()
	ctx := b.ctx
	b.mu.Unlock()
	tctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	return chromedp.Run(tctx, action)
}

type browserTool struct {
	name   string
	desc   string
	params map[string]string
	b      *Browser
	run    func(*Browser, map[string]interface{}) ToolResult
}

func (t *browserTool) Name() string                                   { return t.name }
func (t *browserTool) Description() string                            { return t.desc }
func (t *browserTool) Parameters() map[string]string                  { return t.params }
func (t *browserTool) Execute(args map[string]interface{}) ToolResult { return t.run(t.b, args) }

func browserNavigate(b *Browser, args map[string]interface{}) ToolResult {
	url, _ := args["url"].(string)
	if url == "" {
		return ToolResult{Error: "url is required"}
	}
	// Strict scheme allow-list (http/https only: file://, javascript:, data:,
	// chrome://, etc. are rejected) plus SSRF host rejection by default. The
	// validation precedes the launch probe so a rejected URL never starts a
	// browser at all.
	if err := validateNavigateURL(b, url); err != nil {
		return ToolResult{Error: err.Error()}
	}
	if err := b.do(30*time.Second, chromedp.Navigate(url)); err != nil {
		return ToolResult{Error: fmt.Sprintf("navigate failed: %s", err)}
	}
	var jsonStr string
	if err := b.do(5*time.Second, chromedp.Evaluate("JSON.stringify({url:location.href,title:document.title})", &jsonStr)); err != nil {
		return ToolResult{Output: "navigated to " + url}
	}
	var info struct {
		URL   string `json:"url"`
		Title string `json:"title"`
	}
	_ = json.Unmarshal([]byte(jsonStr), &info)
	return ToolResult{Output: fmt.Sprintf("Navigated to %s\nTitle: %s", info.URL, info.Title)}
}

// validateNavigateURL enforces navigate's URL policy: only http and https
// schemes are allowed (file://, javascript:, data:, chrome://, about:, etc.
// are rejected), and loopback / link-local / metadata hosts are rejected
// unless the browser opts into private networks (AllowPrivateNetwork).
func validateNavigateURL(b *Browser, rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("invalid url: %w", err)
	}
	switch u.Scheme {
	case "http", "https":
	case "":
		return fmt.Errorf("navigate url %q: missing scheme (only http and https are allowed)", rawURL)
	default:
		return fmt.Errorf("navigate url %q: scheme %q is not allowed (only http and https)", rawURL, u.Scheme)
	}
	if b != nil && b.AllowPrivateNetwork {
		return nil
	}
	return checkURLHostSafe(rawURL)
}

// snapshotJS collects the page state as a JSON string: URL, title, up to 200
// interactive elements (tag + key attributes + trimmed text), and the body
// text capped at 16 KB.
const snapshotJS = `(function(){
  var els = [];
  var nodes = document.querySelectorAll('a,button,input,select,textarea,[role="button"],[onclick]');
  for (var i = 0; i < nodes.length && i < 200; i++) {
    var el = nodes[i];
    var tag = el.tagName.toLowerCase();
    var attrs = '';
    var names = ['id','name','placeholder','href','type','value'];
    for (var j = 0; j < names.length; j++) {
      var v = el.getAttribute(names[j]);
      if (v) { attrs += ' ' + names[j] + '="' + v + '"'; }
    }
    var text = (el.innerText || el.value || '').trim().replace(/\s+/g, ' ').slice(0, 80);
    els.push('<' + tag + attrs + '>' + text + '</' + tag + '>');
  }
  var body = document.body ? document.body.innerText : '';
  return JSON.stringify({
    url: location.href,
    title: document.title,
    elements: els,
    text: body.slice(0, 16000)
  });
})()`

func browserSnapshot(b *Browser, args map[string]interface{}) ToolResult {
	var jsonStr string
	if err := b.do(15*time.Second, chromedp.Evaluate(snapshotJS, &jsonStr)); err != nil {
		return ToolResult{Error: fmt.Sprintf("snapshot failed: %s", err)}
	}
	var s struct {
		URL      string   `json:"url"`
		Title    string   `json:"title"`
		Elements []string `json:"elements"`
		Text     string   `json:"text"`
	}
	if err := json.Unmarshal([]byte(jsonStr), &s); err != nil {
		return ToolResult{Error: fmt.Sprintf("snapshot parse: %s", err)}
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "URL: %s\nTitle: %s\n\n", s.URL, s.Title)
	sb.WriteString("Interactive elements (cap 200):\n")
	for i, e := range s.Elements {
		fmt.Fprintf(&sb, "[%d] %s\n", i+1, e)
	}
	sb.WriteString("\nPage text (cap 16 KB):\n")
	sb.WriteString(s.Text)
	return ToolResult{Output: sb.String()}
}

func browserClick(b *Browser, args map[string]interface{}) ToolResult {
	sel, _ := args["selector"].(string)
	if sel == "" {
		return ToolResult{Error: "selector is required"}
	}
	if err := b.do(b.elementTimeout(), chromedp.Click(sel)); err != nil {
		return ToolResult{Error: fmt.Sprintf("click failed (no element matches selector %q?): %s", sel, err)}
	}
	return ToolResult{Output: "clicked " + sel}
}

func browserType(b *Browser, args map[string]interface{}) ToolResult {
	sel, _ := args["selector"].(string)
	text, _ := args["text"].(string)
	if sel == "" {
		return ToolResult{Error: "selector is required"}
	}
	if err := b.do(b.elementTimeout(), chromedp.Focus(sel)); err != nil {
		return ToolResult{Error: fmt.Sprintf("type failed (no element matches selector %q?): %s", sel, err)}
	}
	js := fmt.Sprintf(`(function(){ var el = document.querySelector(%q); if (!el) return 'no-element'; el.value = %q; el.dispatchEvent(new Event('input', {bubbles: true})); el.dispatchEvent(new Event('change', {bubbles: true})); return 'ok'; })()`, sel, text)
	var out string
	if err := b.do(15*time.Second, chromedp.Evaluate(js, &out)); err != nil {
		return ToolResult{Error: fmt.Sprintf("type failed: %s", err)}
	}
	if out != "ok" {
		return ToolResult{Error: "type failed: " + out}
	}
	return ToolResult{Output: "typed into " + sel}
}
