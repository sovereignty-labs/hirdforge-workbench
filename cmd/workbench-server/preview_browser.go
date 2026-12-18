// P20 (D50) — Collaborative inline browser manager, CDP screencast WebSocket
// stream, interactive human input proxy, and REST API.
//
// Tabs are scoped to a Workbench thread and survive across turns (unlike the
// legacy per-turn pkg/tools.Browser). Tabs sharing a persistent profile
// ("default" or a custom slug under <dataDir>/browser-profiles/<id>) share one
// headless Chromium process so logins, cookies, and localStorage persist across
// tabs and restarts; "incognito" tabs launch an ephemeral user-data-dir that is
// removed when the tab closes.
//
// Control ownership ("agent" vs "human", with a monotonic generation counter)
// lets the operator take over live in the Web UI (click, scroll, type, log in)
// without fighting the agent: while owner=="human", mutating agent actions fail
// loudly while read-only inspection (preview_status, preview_snapshot) remains
// available.
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"github.com/gorilla/websocket"

	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

const (
	previewOwnerAgent     = "agent"
	previewOwnerHuman     = "human"
	previewProfileDefault = "default"
	previewProfileIncog   = "incognito"

	previewTabDefaultWidth  = 1280
	previewTabDefaultHeight = 800
	previewMinViewport      = 320
	previewMaxViewport      = 2560
	previewMaxTabsPerThread = 8
	previewDiagRingCap      = 40
)

// Idle TTLs for the Wave 1B reaper. Package vars so tests can override them
// without real sleeping; the reaper goroutine reads them under m.mu on each
// pass. Each manager also snapshots them into tabIdleTTL/procIdleTTL/
// reapInterval at construction, and Close() stops the goroutine cleanly.
var (
	defaultPreviewTabIdleTTL   = 15 * time.Minute
	defaultPreviewProcIdleTTL  = 5 * time.Minute
	defaultPreviewReapInterval = 1 * time.Minute
)

// touch bumps the tab's idle timestamp under its own lock (callers must not
// hold t.mu when invoking it).
func (t *previewTab) touch() {
	t.mu.Lock()
	t.lastActivity = time.Now()
	t.mu.Unlock()
}

var previewProfileSlugRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,32}$`)

type previewControl struct {
	Owner      string `json:"owner"`
	Generation int64  `json:"generation"`
}

type previewViewport struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

type previewDialogState struct {
	Type          string `json:"type"`
	Message       string `json:"message"`
	DefaultPrompt string `json:"default_prompt,omitempty"`
	URL           string `json:"url,omitempty"`
}

type previewDiagEntry struct {
	Kind      string `json:"kind"` // "console" | "exception" | "network"
	Level     string `json:"level"`
	Text      string `json:"text"`
	URL       string `json:"url,omitempty"`
	Status    int64  `json:"status,omitempty"`
	Timestamp string `json:"timestamp"`
}

type previewProfileInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Incognito bool   `json:"incognito,omitempty"`
}

type previewTabSummary struct {
	TabID      string              `json:"tab_id"`
	ThreadID   string              `json:"thread_id"`
	ProfileID  string              `json:"profile_id"`
	URL        string              `json:"url"`
	Title      string              `json:"title"`
	Loading    bool                `json:"loading"`
	Control    previewControl      `json:"control"`
	Viewport   previewViewport     `json:"viewport"`
	Appearance string              `json:"appearance"`
	Dialog     *previewDialogState `json:"dialog"`
	CreatedAt  string              `json:"created_at"`
}

type previewStatusResponse struct {
	Available        bool                 `json:"available"`
	ChromeError      string               `json:"chrome_error,omitempty"`
	ThreadID         string               `json:"thread_id"`
	ActiveTabID      string               `json:"active_tab_id,omitempty"`
	Tabs             []previewTabSummary  `json:"tabs"`
	Profiles         []previewProfileInfo `json:"profiles"`
	DefaultProfileID string               `json:"default_profile_id"`
}

type previewScreencastFrame struct {
	Type      string             `json:"type"` // "frame" | "state" | "error"
	Tab       *previewTabSummary `json:"tab,omitempty"`
	Data      string             `json:"data,omitempty"` // base64 JPEG
	Width     int                `json:"width,omitempty"`
	Height    int                `json:"height,omitempty"`
	Timestamp string             `json:"timestamp,omitempty"`
	Error     string             `json:"error,omitempty"`
}

type previewInputMessage struct {
	Type       string  `json:"type"` // mouseMoved|mousePressed|mouseReleased|mouseWheel|keyDown|keyUp|char|navigate|back|forward|reload|takeover|release|resize
	X          float64 `json:"x,omitempty"`
	Y          float64 `json:"y,omitempty"`
	Button     string  `json:"button,omitempty"` // left|middle|right|none
	ClickCount int64   `json:"click_count,omitempty"`
	DeltaX     float64 `json:"delta_x,omitempty"`
	DeltaY     float64 `json:"delta_y,omitempty"`
	Modifiers  int64   `json:"modifiers,omitempty"`
	Key        string  `json:"key,omitempty"`
	Code       string  `json:"code,omitempty"`
	Text       string  `json:"text,omitempty"`
	KeyCode    int64   `json:"key_code,omitempty"`
	URL        string  `json:"url,omitempty"`
	Width      int     `json:"width,omitempty"`
	Height     int     `json:"height,omitempty"`
}

// previewProfileProc holds a long-lived Chromium process shared by all tabs
// using one persistent profile directory.
type previewProfileProc struct {
	profileID   string
	dir         string
	allocCancel context.CancelFunc
	rootCtx     context.Context
	rootCancel  context.CancelFunc
	refCount    int
	// lastUsed records the most recent tab attach/detach touching this proc,
	// so the idle reaper can evict pooled Chromium processes with zero open
	// tabs that have sat idle past the proc idle TTL.
	lastUsed time.Time
}

// shutdown closes the pooled Chromium process gracefully and waits up to 3s for
// it to exit so it is no longer flushing files into its UserDataDir when
// Server.Close() returns.
func (p *previewProfileProc) shutdown() {
	if p == nil {
		return
	}
	if p.rootCtx != nil {
		tctx, tcancel := context.WithTimeout(p.rootCtx, 3*time.Second)
		_ = chromedp.Cancel(tctx)
		tcancel()
	}
	if p.rootCancel != nil {
		p.rootCancel()
	}
	if p.allocCancel != nil {
		p.allocCancel()
	}
}

type previewViewer struct {
	id uint64
	ch chan previewScreencastFrame
}

type profileLaunchFlight struct {
	done chan struct{}
	proc *previewProfileProc
	err  error
}

type previewTab struct {
	id        string
	threadID  string
	profileID string
	incognito bool
	incogDir  string
	createdAt time.Time

	proc        *previewProfileProc // non-nil for persistent profile tabs
	allocCancel context.CancelFunc  // non-nil only for incognito tabs
	ctx         context.Context
	cancel      context.CancelFunc

	mu            sync.Mutex
	url           string
	title         string
	loading       bool
	owner         string
	generation    int64
	width         int
	height        int
	appearance    string
	dialog        *previewDialogState
	diags         []previewDiagEntry
	refs          map[string]string // ref ("e1") -> CSS selector from latest snapshot
	viewers       map[uint64]*previewViewer
	screencasting bool
	lastFrame     *previewScreencastFrame
	closed        bool
	// lastActivity is bumped by touch() on every open/navigate/action/
	// snapshot/viewer add-remove/frame broadcast, and drives the idle reaper:
	// a tab with no viewers idle past the tab idle TTL is closed.
	lastActivity time.Time
}

type previewManager struct {
	server         *Server
	mu             sync.Mutex
	chromePath     string
	chromeErr      string
	tabs           map[string]*previewTab          // tabID -> tab
	byThread       map[string][]string             // threadID -> ordered tabIDs
	pendingOpens   map[string]int                  // threadID -> in-flight OpenTab count
	activeTab      map[string]string               // threadID -> active tabID
	profiles       map[string]*previewProfileProc  // profileID -> shared browser process
	profileFlights map[string]*profileLaunchFlight // profileID -> in-flight launch singleflight
	seq            atomic.Uint64
	viewerSeq      atomic.Uint64
	closed         bool

	// Wave 1B idle reaper: tabIdleTTL/procIdleTTL/reapInterval are snapshots
	// of the package defaults taken at construction (tests may override the
	// package vars before constructing a manager, or set these directly).
	// stopCh signals the reaper goroutine to exit; doneCh is closed once it
	// has, so Close() can wait and leak nothing.
	tabIdleTTL   time.Duration
	procIdleTTL  time.Duration
	reapInterval time.Duration
	stopCh       chan struct{}
	doneCh       chan struct{}
}

func newPreviewManager(s *Server) *previewManager {
	path, err := toolpkg.ResolveChrome()
	errStr := ""
	if err != nil {
		errStr = err.Error()
	}
	m := &previewManager{
		server:         s,
		chromePath:     path,
		chromeErr:      errStr,
		tabs:           map[string]*previewTab{},
		byThread:       map[string][]string{},
		pendingOpens:   map[string]int{},
		activeTab:      map[string]string{},
		profiles:       map[string]*previewProfileProc{},
		profileFlights: map[string]*profileLaunchFlight{},
		tabIdleTTL:     defaultPreviewTabIdleTTL,
		procIdleTTL:    defaultPreviewProcIdleTTL,
		reapInterval:   defaultPreviewReapInterval,
		stopCh:         make(chan struct{}),
		doneCh:         make(chan struct{}),
	}
	go m.runIdleReaper()
	return m
}

func (m *previewManager) nextTabID() string {
	n := m.seq.Add(1)
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("tab_%d_%s", n, hex.EncodeToString(b[:]))
}

// runIdleReaper is the background loop that periodically reaps idle preview
// tabs and pooled Chromium processes. It stops cleanly when stopCh closes,
// and closes doneCh on exit so Close() can wait without leaking a goroutine.
func (m *previewManager) runIdleReaper() {
	defer close(m.doneCh)
	t := time.NewTicker(m.reapInterval)
	defer t.Stop()
	for {
		select {
		case <-m.stopCh:
			return
		case <-t.C:
			m.reapIdle(time.Now())
		}
	}
}

// reapIdle closes preview tabs with no viewers idle past tabIdleTTL and shuts
// down pooled Chromium processes with zero open tabs idle past procIdleTTL.
// Tab teardown (closeInternal) and proc shutdown happen outside m.mu so the
// lock is never held across Chromium work.
func (m *previewManager) reapIdle(now time.Time) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	// Tabs: collect IDs to close, then remove them from the maps under m.mu.
	var closeTabIDs []string
	var procsToShut []*previewProfileProc
	for tabID, tab := range m.tabs {
		tab.mu.Lock()
		viewers := len(tab.viewers)
		last := tab.lastActivity
		tab.mu.Unlock()
		if viewers == 0 && now.Sub(last) >= m.tabIdleTTL {
			closeTabIDs = append(closeTabIDs, tabID)
		}
	}
	var tabsToClose []*previewTab
	for _, tabID := range closeTabIDs {
		tab, ok := m.tabs[tabID]
		if !ok {
			continue
		}
		delete(m.tabs, tabID)
		ids := m.byThread[tab.threadID]
		next := make([]string, 0, len(ids))
		for _, id := range ids {
			if id != tabID {
				next = append(next, id)
			}
		}
		if len(next) == 0 {
			delete(m.byThread, tab.threadID)
			delete(m.activeTab, tab.threadID)
		} else {
			m.byThread[tab.threadID] = next
			if m.activeTab[tab.threadID] == tabID {
				m.activeTab[tab.threadID] = next[len(next)-1]
			}
		}
		if !tab.incognito && tab.proc != nil {
			tab.proc.refCount--
			if tab.proc.refCount <= 0 && m.profiles[tab.profileID] == tab.proc {
				delete(m.profiles, tab.profileID)
				procsToShut = append(procsToShut, tab.proc)
			}
		}
		tabsToClose = append(tabsToClose, tab)
	}
	m.mu.Unlock()

	// Close tabs and shut procs outside m.mu so the lock is never held across
	// Chromium teardown.
	for _, tab := range tabsToClose {
		tab.closeInternal()
	}
	for _, proc := range procsToShut {
		proc.shutdown()
	}

	// Procs: evict & close any remaining pooled procs with zero open tabs
	// idle past procIdleTTL.
	m.mu.Lock()
	procsToShut = procsToShut[:0]
	for profileID, proc := range m.profiles {
		if proc.refCount <= 0 && now.Sub(proc.lastUsed) >= m.procIdleTTL {
			delete(m.profiles, profileID)
			procsToShut = append(procsToShut, proc)
		}
	}
	m.mu.Unlock()
	for _, proc := range procsToShut {
		proc.shutdown()
	}
}

func (m *previewManager) profilesDir() string {
	return filepath.Join(m.server.dataDir, "browser-profiles")
}

func (m *previewManager) listProfilesLocked() []previewProfileInfo {
	out := []previewProfileInfo{
		{ID: previewProfileDefault, Name: "Default"},
		{ID: previewProfileIncog, Name: "Incognito", Incognito: true},
	}
	seen := map[string]bool{previewProfileDefault: true, previewProfileIncog: true}
	if entries, err := os.ReadDir(m.profilesDir()); err == nil {
		for _, e := range entries {
			if e.IsDir() && !seen[e.Name()] && previewProfileSlugRe.MatchString(e.Name()) {
				seen[e.Name()] = true
				out = append(out, previewProfileInfo{ID: e.Name(), Name: e.Name()})
			}
		}
	}
	for id := range m.profiles {
		if !seen[id] {
			seen[id] = true
			out = append(out, previewProfileInfo{ID: id, Name: id})
		}
	}
	return out
}

func (m *previewManager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	// Stop the idle-reaper goroutine before tearing down, then wait for it to
	// finish (doneCh) — zero goroutine leak, and Close() stays idempotent.
	if m.stopCh != nil {
		close(m.stopCh)
	}
	m.mu.Unlock()
	if m.doneCh != nil {
		<-m.doneCh
	}

	m.mu.Lock()
	tabs := make([]*previewTab, 0, len(m.tabs))
	for _, t := range m.tabs {
		tabs = append(tabs, t)
	}
	procs := make([]*previewProfileProc, 0, len(m.profiles))
	for _, p := range m.profiles {
		procs = append(procs, p)
	}
	m.tabs = map[string]*previewTab{}
	m.byThread = map[string][]string{}
	m.activeTab = map[string]string{}
	m.profiles = map[string]*previewProfileProc{}
	m.mu.Unlock()

	for _, t := range tabs {
		t.closeInternal()
	}
	for _, p := range procs {
		p.shutdown()
	}
}

// CloseThread closes all preview tabs owned by threadID (called on thread
// delete or archive).
func (m *previewManager) CloseThread(threadID string) {
	m.mu.Lock()
	ids := append([]string(nil), m.byThread[threadID]...)
	m.mu.Unlock()
	for _, id := range ids {
		_ = m.CloseTab(threadID, id)
	}
}

func (m *previewManager) Status(threadID string) previewStatusResponse {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := m.byThread[threadID]
	tabs := make([]previewTabSummary, 0, len(ids))
	for _, id := range ids {
		if t, ok := m.tabs[id]; ok {
			tabs = append(tabs, t.summary())
		}
	}
	active := m.activeTab[threadID]
	if active == "" && len(tabs) > 0 {
		active = tabs[len(tabs)-1].TabID
	}
	return previewStatusResponse{
		Available:        m.chromePath != "",
		ChromeError:      m.chromeErr,
		ThreadID:         threadID,
		ActiveTabID:      active,
		Tabs:             tabs,
		Profiles:         m.listProfilesLocked(),
		DefaultProfileID: previewProfileDefault,
	}
}

func normalizePreviewURL(raw string) (string, error) {
	u := strings.TrimSpace(raw)
	if u == "" || u == "about:blank" {
		return "about:blank", nil
	}
	if !strings.Contains(u, "://") {
		u = "http://" + u
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return "", errInvalid("invalid preview url: " + err.Error())
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
		if parsed.Host == "" {
			return "", errInvalid("preview url must include a host")
		}
		return parsed.String(), nil
	default:
		return "", errInvalid("preview url scheme must be http or https (got " + parsed.Scheme + ")")
	}
}

func isLoopbackPreviewURL(raw string) bool {
	u := strings.TrimSpace(raw)
	if u == "" || u == "about:blank" {
		return true
	}
	if !strings.Contains(u, "://") {
		u = "http://" + u
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	if host != "localhost" && host != "127.0.0.1" && host != "::1" {
		return false
	}
	// "Loopback is the app under development" has one exception: this
	// server. Its API answers on loopback too — unauthenticated when no
	// token is configured — and a page the agent opens there can read every
	// thread and decide its own held steps. That is not a preview.
	return !isOwnListenPort(effectiveURLPort(parsed))
}

// ownListenPorts are the ports this process serves the Workbench API on.
// Process-wide because the tier table is a pure function of its arguments;
// a Server registers its port when built and removes it when closed.
var ownListenPorts = struct {
	sync.Mutex
	n map[string]int
}{n: map[string]int{}}

func registerOwnListenPort(port string) {
	if port == "" || port == "0" {
		return
	}
	ownListenPorts.Lock()
	ownListenPorts.n[port]++
	ownListenPorts.Unlock()
}

func unregisterOwnListenPort(port string) {
	ownListenPorts.Lock()
	if ownListenPorts.n[port] > 1 {
		ownListenPorts.n[port]--
	} else {
		delete(ownListenPorts.n, port)
	}
	ownListenPorts.Unlock()
}

func isOwnListenPort(port string) bool {
	ownListenPorts.Lock()
	defer ownListenPorts.Unlock()
	return ownListenPorts.n[port] > 0
}

func effectiveURLPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

func clampViewport(w, h int) (int, int) {
	if w <= 0 {
		w = previewTabDefaultWidth
	}
	if h <= 0 {
		h = previewTabDefaultHeight
	}
	if w < previewMinViewport {
		w = previewMinViewport
	}
	if w > previewMaxViewport {
		w = previewMaxViewport
	}
	if h < previewMinViewport {
		h = previewMinViewport
	}
	if h > previewMaxViewport {
		h = previewMaxViewport
	}
	return w, h
}

// getOrLaunchProfileProc returns the pooled Chromium process for profileID,
// launching it via per-profile singleflight completely OUTSIDE m.mu so a slow
// or hung Chromium startup never stalls Status() or other threads' preview ops.
func (m *previewManager) getOrLaunchProfileProc(profileID string) (*previewProfileProc, error) {
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, errInternal("preview manager is closed")
		}
		if existing, ok := m.profiles[profileID]; ok {
			m.mu.Unlock()
			return existing, nil
		}
		if flight, inFlight := m.profileFlights[profileID]; inFlight {
			m.mu.Unlock()
			<-flight.done
			if flight.err != nil {
				return nil, flight.err
			}
			if flight.proc != nil {
				return flight.proc, nil
			}
			continue
		}
		chromePath := m.chromePath
		dir := filepath.Join(m.profilesDir(), profileID)
		flight := &profileLaunchFlight{done: make(chan struct{})}
		m.profileFlights[profileID] = flight
		m.mu.Unlock()

		// Launch Chromium completely outside m.mu.
		var proc *previewProfileProc
		var launchErr error
		if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
			launchErr = fmt.Errorf("create browser profile dir: %w", mkErr)
		} else {
			allocCtx, allocCancel := chromedp.NewExecAllocator(context.Background(),
				chromedp.ExecPath(chromePath),
				chromedp.Flag("headless", "new"),
				chromedp.Flag("no-sandbox", !m.chromeSandbox(chromePath)),
				chromedp.Flag("disable-gpu", true),
				chromedp.Flag("disable-dev-shm-usage", true),
				chromedp.Flag("hide-scrollbars", false),
				chromedp.WindowSize(previewTabDefaultWidth, previewTabDefaultHeight),
				chromedp.UserDataDir(dir),
			)
			rootCtx, rootCancel := chromedp.NewContext(allocCtx)
			if err := chromedp.Run(rootCtx); err != nil {
				rootCancel()
				allocCancel()
				launchErr = fmt.Errorf("launch Chromium for profile %s: %w", profileID, err)
			} else {
				proc = &previewProfileProc{
					profileID:   profileID,
					dir:         dir,
					allocCancel: allocCancel,
					rootCtx:     rootCtx,
					rootCancel:  rootCancel,
					lastUsed:    time.Now(),
				}
			}
		}

		var shutProc *previewProfileProc
		m.mu.Lock()
		delete(m.profileFlights, profileID)
		if launchErr == nil {
			if m.closed {
				shutProc = proc
				launchErr = errInternal("preview manager is closed")
				proc = nil
			} else {
				m.profiles[profileID] = proc
			}
		}
		flight.proc = proc
		flight.err = launchErr
		close(flight.done)
		m.mu.Unlock()

		if shutProc != nil {
			shutProc.rootCancel()
			shutProc.allocCancel()
		}
		return proc, launchErr
	}
}

// evictProfileProc removes dead from m.profiles via pointer-equality CAS and
// cancels its Chromium contexts outside m.mu so a crashed pooled browser is
// never cached forever.
func (m *previewManager) evictProfileProc(profileID string, dead *previewProfileProc) {
	if dead == nil {
		return
	}
	m.mu.Lock()
	if m.profiles[profileID] == dead {
		delete(m.profiles, profileID)
	}
	m.mu.Unlock()
	if dead.rootCancel != nil {
		dead.rootCancel()
	}
	if dead.allocCancel != nil {
		dead.allocCancel()
	}
}

// OpenTab launches a new persistent collaborative browser tab bound to threadID.
// All blocking Chromium launches and tab-creation chromedp.Run calls execute
// outside m.mu; if a cached pooled Chromium process crashed (OOM / kill -9),
// OpenTab evicts the dead proc and retries once with a fresh relaunch.
func (m *previewManager) OpenTab(threadID, rawURL, profileID string, width, height int, initialOwner string) (*previewTab, error) {
	targetURL, err := normalizePreviewURL(rawURL)
	if err != nil {
		return nil, err
	}
	profileID = strings.TrimSpace(profileID)
	if profileID == "" {
		profileID = previewProfileDefault
	}
	if profileID != previewProfileIncog && !previewProfileSlugRe.MatchString(profileID) {
		return nil, errInvalid("invalid profile_id (use default, incognito, or [a-zA-Z0-9_-]{1,32})")
	}
	if initialOwner != previewOwnerHuman {
		initialOwner = previewOwnerAgent
	}
	width, height = clampViewport(width, height)

	// Reserve a slot under m.mu, then release immediately before launching Chrome.
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errInternal("preview manager is closed")
	}
	if m.chromePath == "" {
		msg := m.chromeErr
		if msg == "" {
			msg = "no Chromium binary found"
		}
		m.mu.Unlock()
		return nil, errConflict("collaborative browser unavailable: " + msg)
	}
	if len(m.byThread[threadID])+m.pendingOpens[threadID] >= previewMaxTabsPerThread {
		m.mu.Unlock()
		return nil, errConflict(fmt.Sprintf("thread %s already has %d open preview tabs (close one first)", threadID, previewMaxTabsPerThread))
	}
	chromePath := m.chromePath
	m.pendingOpens[threadID]++
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.pendingOpens[threadID]--
		if m.pendingOpens[threadID] <= 0 {
			delete(m.pendingOpens, threadID)
		}
		m.mu.Unlock()
	}()

	var tabCtx context.Context
	var tabCancel context.CancelFunc
	var allocCancel context.CancelFunc
	var proc *previewProfileProc
	var incogDir string
	incognito := profileID == previewProfileIncog

	if incognito {
		dir, mkErr := os.MkdirTemp("", "workbench-preview-incog-")
		if mkErr != nil {
			return nil, errInternal("create incognito browser dir: " + mkErr.Error())
		}
		incogDir = dir
		allocCtx, aCancel := chromedp.NewExecAllocator(context.Background(),
			chromedp.ExecPath(chromePath),
			chromedp.Flag("headless", "new"),
			chromedp.Flag("no-sandbox", !m.chromeSandbox(chromePath)),
			chromedp.Flag("disable-gpu", true),
			chromedp.Flag("disable-dev-shm-usage", true),
			chromedp.WindowSize(width, height),
			chromedp.UserDataDir(dir),
		)
		allocCancel = aCancel
		tabCtx, tabCancel = chromedp.NewContext(allocCtx)
		if runErr := chromedp.Run(tabCtx); runErr != nil {
			tabCancel()
			allocCancel()
			_ = os.RemoveAll(dir)
			return nil, errInternal("launch incognito Chromium: " + runErr.Error())
		}
	} else {
		var lastErr error
		for attempt := 0; attempt < 2; attempt++ {
			cand, pErr := m.getOrLaunchProfileProc(profileID)
			if pErr != nil {
				return nil, errInternal(pErr.Error())
			}
			cCtx, cCancel := chromedp.NewContext(cand.rootCtx)
			if runErr := chromedp.Run(cCtx); runErr != nil {
				cCancel()
				lastErr = runErr
				// Pooled Chromium died (OOM / kill -9) or failed target creation:
				// evict via pointer-equality CAS (also prevents leaking a fresh idle
				// browser) and retry once with a clean relaunch.
				m.evictProfileProc(profileID, cand)
				continue
			}
			proc = cand
			tabCtx = cCtx
			tabCancel = cCancel
			lastErr = nil
			break
		}
		if lastErr != nil {
			return nil, errInternal("open Chromium tab: " + lastErr.Error())
		}
	}

	tab := &previewTab{
		id:           m.nextTabID(),
		threadID:     threadID,
		profileID:    profileID,
		incognito:    incognito,
		incogDir:     incogDir,
		createdAt:    time.Now().UTC(),
		proc:         proc,
		allocCancel:  allocCancel,
		ctx:          tabCtx,
		cancel:       tabCancel,
		url:          "about:blank",
		owner:        initialOwner,
		width:        width,
		height:       height,
		appearance:   "light",
		refs:         map[string]string{},
		viewers:      map[uint64]*previewViewer{},
		lastActivity: time.Now(),
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		tab.closeInternal()
		if proc != nil {
			m.evictProfileProc(profileID, proc)
		}
		return nil, errInternal("preview manager is closed")
	}
	if proc != nil {
		proc.refCount++
		proc.lastUsed = time.Now()
	}
	m.tabs[tab.id] = tab
	m.byThread[threadID] = append(m.byThread[threadID], tab.id)
	m.activeTab[threadID] = tab.id
	m.mu.Unlock()

	// Enable CDP domains and attach event listeners for diagnostics, dialogs,
	// and live screencast frames.
	m.attachListeners(tab)
	initCtx, initCancel := context.WithTimeout(tab.ctx, 15*time.Second)
	_ = chromedp.Run(initCtx,
		page.Enable(),
		runtime.Enable(),
		network.Enable(),
		emulation.SetDeviceMetricsOverride(int64(width), int64(height), 1, false),
	)
	initCancel()

	if targetURL != "about:blank" {
		if err := m.navigateTab(tab, targetURL, ""); err != nil {
			// Keep tab open even if initial load errors (e.g., dev server not up yet),
			// just record the error loudly via diagnostics and return the tab with URL.
			tab.recordDiag(previewDiagEntry{
				Kind:      "network",
				Level:     "error",
				Text:      "initial navigation error: " + err.Error(),
				URL:       targetURL,
				Timestamp: time.Now().UTC().Format(time.RFC3339),
			})
		}
	}

	m.emitUpdated(threadID, "opened", tab.summary())
	return tab, nil
}

func (m *previewManager) attachListeners(tab *previewTab) {
	chromedp.ListenTarget(tab.ctx, func(ev interface{}) {
		switch e := ev.(type) {
		case *page.EventScreencastFrame:
			// Acknowledge immediately on a separate goroutine so we never block
			// chromedp's event dispatcher.
			sid := e.SessionID
			go func() {
				ackCtx, cancel := context.WithTimeout(tab.ctx, 2*time.Second)
				defer cancel()
				_ = chromedp.Run(ackCtx, page.ScreencastFrameAck(sid))
			}()
			w, h := tab.viewportSize()
			if e.Metadata != nil && e.Metadata.DeviceWidth > 0 && e.Metadata.DeviceHeight > 0 {
				w = int(e.Metadata.DeviceWidth)
				h = int(e.Metadata.DeviceHeight)
			}
			frame := previewScreencastFrame{
				Type:      "frame",
				Data:      e.Data,
				Width:     w,
				Height:    h,
				Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
			}
			tab.broadcastFrame(frame)

		case *page.EventFrameNavigated:
			if e.Frame != nil && e.Frame.ParentID == "" {
				tab.mu.Lock()
				tab.url = e.Frame.URL
				tab.mu.Unlock()
				tab.broadcastState()
			}

		case *page.EventLoadEventFired:
			go func() {
				m.refreshTabMeta(tab)
				tab.broadcastState()
				m.emitUpdated(tab.threadID, "navigated", tab.summary())
			}()

		case *page.EventJavascriptDialogOpening:
			tab.mu.Lock()
			tab.dialog = &previewDialogState{
				Type:          string(e.Type),
				Message:       e.Message,
				DefaultPrompt: e.DefaultPrompt,
				URL:           e.URL,
			}
			tab.mu.Unlock()
			tab.broadcastState()
			m.emitUpdated(tab.threadID, "dialog_opened", tab.summary())

		case *page.EventJavascriptDialogClosed:
			tab.mu.Lock()
			tab.dialog = nil
			tab.mu.Unlock()
			tab.broadcastState()
			m.emitUpdated(tab.threadID, "dialog_closed", tab.summary())

		case *runtime.EventConsoleAPICalled:
			lvl := string(e.Type)
			if lvl == "error" || lvl == "warning" || lvl == "assert" {
				parts := make([]string, 0, len(e.Args))
				for _, a := range e.Args {
					if len(a.Value) > 0 {
						parts = append(parts, strings.Trim(string(a.Value), `"`))
					} else if a.Description != "" {
						parts = append(parts, a.Description)
					}
				}
				tab.recordDiag(previewDiagEntry{
					Kind:      "console",
					Level:     lvl,
					Text:      strings.Join(parts, " "),
					Timestamp: time.Now().UTC().Format(time.RFC3339),
				})
			}

		case *runtime.EventExceptionThrown:
			txt := "uncaught exception"
			if e.ExceptionDetails != nil {
				if e.ExceptionDetails.Exception != nil && e.ExceptionDetails.Exception.Description != "" {
					txt = e.ExceptionDetails.Exception.Description
				} else if e.ExceptionDetails.Text != "" {
					txt = e.ExceptionDetails.Text
				}
			}
			tab.recordDiag(previewDiagEntry{
				Kind:      "exception",
				Level:     "error",
				Text:      txt,
				Timestamp: time.Now().UTC().Format(time.RFC3339),
			})

		case *network.EventResponseReceived:
			if e.Response != nil && e.Response.Status >= 400 {
				tab.recordDiag(previewDiagEntry{
					Kind:      "network",
					Level:     "error",
					Text:      fmt.Sprintf("HTTP %d %s", e.Response.Status, e.Response.StatusText),
					URL:       e.Response.URL,
					Status:    e.Response.Status,
					Timestamp: time.Now().UTC().Format(time.RFC3339),
				})
			}

		case *network.EventLoadingFailed:
			if !e.Canceled && e.ErrorText != "" {
				tab.recordDiag(previewDiagEntry{
					Kind:      "network",
					Level:     "error",
					Text:      e.ErrorText,
					Timestamp: time.Now().UTC().Format(time.RFC3339),
				})
			}
		}
	})
}

func (m *previewManager) CloseTab(threadID, tabID string) error {
	m.mu.Lock()
	tab, ok := m.tabs[tabID]
	if !ok || tab.threadID != threadID {
		m.mu.Unlock()
		return errNotFound("preview tab " + tabID)
	}
	delete(m.tabs, tabID)
	ids := m.byThread[threadID]
	next := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != tabID {
			next = append(next, id)
		}
	}
	if len(next) == 0 {
		delete(m.byThread, threadID)
		delete(m.activeTab, threadID)
	} else {
		m.byThread[threadID] = next
		if m.activeTab[threadID] == tabID {
			m.activeTab[threadID] = next[len(next)-1]
		}
	}
	var procToShut *previewProfileProc
	if !tab.incognito && tab.proc != nil {
		tab.proc.refCount--
		tab.proc.lastUsed = time.Now()
		if tab.proc.refCount <= 0 {
			if m.profiles[tab.profileID] == tab.proc {
				delete(m.profiles, tab.profileID)
			}
			procToShut = tab.proc
		}
	}
	summary := tab.summary()
	m.mu.Unlock()

	tab.closeInternal()
	if procToShut != nil {
		procToShut.shutdown()
	}
	m.emitUpdated(threadID, "closed", summary)
	return nil
}

func (m *previewManager) resolveTab(threadID, tabID string) (*previewTab, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if strings.TrimSpace(tabID) != "" {
		t, ok := m.tabs[tabID]
		if !ok || t.threadID != threadID {
			return nil, errNotFound("preview tab " + tabID)
		}
		m.activeTab[threadID] = t.id
		t.touch()
		return t, nil
	}
	if aid := m.activeTab[threadID]; aid != "" {
		if t, ok := m.tabs[aid]; ok {
			t.touch()
			return t, nil
		}
	}
	if ids := m.byThread[threadID]; len(ids) > 0 {
		if t, ok := m.tabs[ids[len(ids)-1]]; ok {
			m.activeTab[threadID] = t.id
			t.touch()
			return t, nil
		}
	}
	return nil, errNotFound("no open preview tab for thread " + threadID + " (call preview_open first)")
}

func (m *previewManager) emitUpdated(threadID, action string, tab previewTabSummary) {
	if m.server == nil {
		return
	}
	m.server.event("preview.updated", eventRefs{threadID: threadID}, map[string]any{
		"action": action,
		"tab_id": tab.TabID,
		"url":    tab.URL,
		"owner":  tab.Control.Owner,
	})
	if m.server.events != nil {
		st := m.Status(threadID)
		if env, err := mustEnvelope(threadID, nil, "preview.updated", map[string]any{
			"action": action,
			"tab":    tab,
			"status": st,
		}); err == nil {
			m.server.events.publish(threadID, env)
		}
	}
}

func (t *previewTab) closeInternal() {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.closed = true
	for id, v := range t.viewers {
		close(v.ch)
		delete(t.viewers, id)
	}
	t.screencasting = false
	t.mu.Unlock()

	if t.incognito && t.ctx != nil {
		tctx, tcancel := context.WithTimeout(t.ctx, 3*time.Second)
		_ = chromedp.Cancel(tctx)
		tcancel()
	}
	if t.cancel != nil {
		t.cancel()
	}
	if t.allocCancel != nil {
		t.allocCancel()
	}
	if t.incogDir != "" {
		_ = os.RemoveAll(t.incogDir)
	}
}

func (t *previewTab) viewportSize() (int, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.width, t.height
}

func (t *previewTab) summary() previewTabSummary {
	t.mu.Lock()
	defer t.mu.Unlock()
	var dlg *previewDialogState
	if t.dialog != nil {
		cp := *t.dialog
		dlg = &cp
	}
	return previewTabSummary{
		TabID:     t.id,
		ThreadID:  t.threadID,
		ProfileID: t.profileID,
		URL:       t.url,
		Title:     t.title,
		Loading:   t.loading,
		Control: previewControl{
			Owner:      t.owner,
			Generation: t.generation,
		},
		Viewport: previewViewport{
			Width:  t.width,
			Height: t.height,
		},
		Appearance: t.appearance,
		Dialog:     dlg,
		CreatedAt:  t.createdAt.Format(time.RFC3339),
	}
}

func (t *previewTab) checkAgentControl() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return errConflict("preview tab " + t.id + " is closed")
	}
	if t.owner == previewOwnerHuman {
		return errConflict(fmt.Sprintf(
			"human operator currently has control of preview tab %s (generation %d); wait for the operator to hand back control or use read-only preview_status / preview_snapshot",
			t.id, t.generation,
		))
	}
	return nil
}

func (t *previewTab) setOwner(owner string) (previewTabSummary, bool) {
	t.mu.Lock()
	changed := false
	if owner == previewOwnerHuman || owner == previewOwnerAgent {
		if t.owner != owner {
			t.owner = owner
			t.generation++
			changed = true
		}
	}
	t.mu.Unlock()
	if changed {
		t.broadcastState()
	}
	return t.summary(), changed
}

func (t *previewTab) recordDiag(d previewDiagEntry) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.diags) >= previewDiagRingCap {
		t.diags = append(t.diags[1:], d)
	} else {
		t.diags = append(t.diags, d)
	}
}

func (t *previewTab) diagnostics() []previewDiagEntry {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]previewDiagEntry, len(t.diags))
	copy(out, t.diags)
	return out
}

func (t *previewTab) broadcastFrame(f previewScreencastFrame) {
	t.mu.Lock()
	if t.closed || len(t.viewers) == 0 {
		t.mu.Unlock()
		return
	}
	t.lastActivity = time.Now()
	cp := f
	t.lastFrame = &cp
	for _, v := range t.viewers {
		select {
		case v.ch <- f:
		default:
			// Drop oldest frame if viewer is slow so live stream stays real-time.
			select {
			case <-v.ch:
			default:
			}
			select {
			case v.ch <- f:
			default:
			}
		}
	}
	t.mu.Unlock()
}

func (t *previewTab) broadcastState() {
	sum := t.summary()
	msg := previewScreencastFrame{
		Type:      "state",
		Tab:       &sum,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.lastActivity = time.Now()
	for _, v := range t.viewers {
		select {
		case v.ch <- msg:
		default:
		}
	}
	t.mu.Unlock()
}

func (t *previewTab) addViewer(id uint64) (*previewViewer, *previewScreencastFrame, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, nil, false
	}
	t.lastActivity = time.Now()
	v := &previewViewer{id: id, ch: make(chan previewScreencastFrame, 8)}
	t.viewers[id] = v
	needStart := !t.screencasting
	if needStart {
		t.screencasting = true
	}
	var last *previewScreencastFrame
	if t.lastFrame != nil {
		cp := *t.lastFrame
		last = &cp
	}
	return v, last, needStart
}

func (t *previewTab) removeViewer(id uint64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if v, ok := t.viewers[id]; ok {
		delete(t.viewers, id)
		close(v.ch)
	}
	if len(t.viewers) == 0 {
		t.lastActivity = time.Now()
		// The retained screencast frame is a base64 JPEG payload; with no
		// browser viewer left to serve it, drop it now so the memory is
		// freed instead of pinned until the tab closes.
		t.lastFrame = nil
	}
	if len(t.viewers) == 0 && t.screencasting {
		t.screencasting = false
		return true
	}
	return false
}

func (m *previewManager) startScreencast(tab *previewTab) {
	w, h := tab.viewportSize()
	ctx, cancel := context.WithTimeout(tab.ctx, 5*time.Second)
	defer cancel()
	_ = chromedp.Run(ctx,
		page.StartScreencast().
			WithFormat(page.ScreencastFormatJpeg).
			WithQuality(72).
			WithMaxWidth(int64(w)).
			WithMaxHeight(int64(h)).
			WithEveryNthFrame(1),
	)
	// Also capture one immediate JPEG screenshot so static pages (which don't
	// repaint until interacted with) show immediately in the UI.
	go func() {
		sctx, scancel := context.WithTimeout(tab.ctx, 5*time.Second)
		defer scancel()
		var raw []byte
		if err := chromedp.Run(sctx, chromedp.ActionFunc(func(ctx context.Context) error {
			var err error
			raw, err = page.CaptureScreenshot().
				WithFormat(page.CaptureScreenshotFormatJpeg).
				WithQuality(72).
				Do(ctx)
			return err
		})); err == nil && len(raw) > 0 {
			w, h := tab.viewportSize()
			tab.broadcastFrame(previewScreencastFrame{
				Type:      "frame",
				Data:      base64.StdEncoding.EncodeToString(raw),
				Width:     w,
				Height:    h,
				Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
			})
		}
	}()
}

func (m *previewManager) stopScreencast(tab *previewTab) {
	ctx, cancel := context.WithTimeout(tab.ctx, 3*time.Second)
	defer cancel()
	_ = chromedp.Run(ctx, page.StopScreencast())
}

func (m *previewManager) refreshTabMeta(tab *previewTab) {
	ctx, cancel := context.WithTimeout(tab.ctx, 5*time.Second)
	defer cancel()
	var raw string
	if err := chromedp.Run(ctx, chromedp.Evaluate(`JSON.stringify({url: location.href, title: document.title})`, &raw)); err == nil {
		var meta struct {
			URL   string `json:"url"`
			Title string `json:"title"`
		}
		if json.Unmarshal([]byte(raw), &meta) == nil {
			tab.mu.Lock()
			if meta.URL != "" {
				tab.url = meta.URL
			}
			tab.title = meta.Title
			tab.loading = false
			tab.mu.Unlock()
		}
	}
}

func (m *previewManager) navigateTab(tab *previewTab, rawURL, action string) error {
	ctx, cancel := context.WithTimeout(tab.ctx, 30*time.Second)
	defer cancel()

	tab.mu.Lock()
	tab.loading = true
	tab.mu.Unlock()
	tab.broadcastState()

	var err error
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "back":
		err = chromedp.Run(ctx, chromedp.NavigateBack())
	case "forward":
		err = chromedp.Run(ctx, chromedp.NavigateForward())
	case "reload":
		err = chromedp.Run(ctx, chromedp.Reload())
	default:
		u, nerr := normalizePreviewURL(rawURL)
		if nerr != nil {
			tab.mu.Lock()
			tab.loading = false
			tab.mu.Unlock()
			return nerr
		}
		err = chromedp.Run(ctx, chromedp.Navigate(u))
	}
	m.refreshTabMeta(tab)
	tab.mu.Lock()
	tab.loading = false
	tab.mu.Unlock()
	tab.broadcastState()
	if err != nil {
		return err
	}
	m.emitUpdated(tab.threadID, "navigated", tab.summary())
	return nil
}

func (m *previewManager) resizeTab(tab *previewTab, width, height int) error {
	w, h := clampViewport(width, height)
	ctx, cancel := context.WithTimeout(tab.ctx, 10*time.Second)
	defer cancel()
	if err := chromedp.Run(ctx, emulation.SetDeviceMetricsOverride(int64(w), int64(h), 1, false)); err != nil {
		return err
	}
	tab.mu.Lock()
	tab.width = w
	tab.height = h
	streaming := tab.screencasting
	tab.mu.Unlock()
	if streaming {
		m.startScreencast(tab)
	}
	tab.broadcastState()
	m.emitUpdated(tab.threadID, "resized", tab.summary())
	return nil
}

func (m *previewManager) setAppearance(tab *previewTab, appearance string) error {
	ap := strings.ToLower(strings.TrimSpace(appearance))
	if ap != "light" && ap != "dark" {
		return errInvalid("appearance must be \"light\" or \"dark\"")
	}
	ctx, cancel := context.WithTimeout(tab.ctx, 10*time.Second)
	defer cancel()
	if err := chromedp.Run(ctx, emulation.SetEmulatedMedia().WithFeatures([]*emulation.MediaFeature{
		{Name: "prefers-color-scheme", Value: ap},
	})); err != nil {
		return err
	}
	tab.mu.Lock()
	tab.appearance = ap
	tab.mu.Unlock()
	tab.broadcastState()
	m.emitUpdated(tab.threadID, "appearance", tab.summary())
	return nil
}

func (m *previewManager) handleDialog(tab *previewTab, action, promptText string) error {
	act := strings.ToLower(strings.TrimSpace(action))
	if act != "accept" && act != "dismiss" {
		return errInvalid("dialog action must be \"accept\" or \"dismiss\"")
	}
	ctx, cancel := context.WithTimeout(tab.ctx, 10*time.Second)
	defer cancel()
	p := page.HandleJavaScriptDialog(act == "accept")
	if act == "accept" && promptText != "" {
		p = p.WithPromptText(promptText)
	}
	if err := chromedp.Run(ctx, p); err != nil {
		return err
	}
	tab.mu.Lock()
	tab.dialog = nil
	tab.mu.Unlock()
	tab.broadcastState()
	m.emitUpdated(tab.threadID, "dialog_handled", tab.summary())
	return nil
}

func (m *previewManager) capturePNG(tab *previewTab) ([]byte, error) {
	ctx, cancel := context.WithTimeout(tab.ctx, 15*time.Second)
	defer cancel()
	var buf []byte
	if err := chromedp.Run(ctx, chromedp.ActionFunc(func(ctx context.Context) error {
		var err error
		buf, err = page.CaptureScreenshot().WithFormat(page.CaptureScreenshotFormatPng).Do(ctx)
		return err
	})); err != nil {
		return nil, err
	}
	return buf, nil
}

func mouseButtonFromString(b string) input.MouseButton {
	switch strings.ToLower(strings.TrimSpace(b)) {
	case "right":
		return input.Right
	case "middle":
		return input.Middle
	case "none":
		return input.None
	default:
		return input.Left
	}
}

func (m *previewManager) dispatchHumanInput(tab *previewTab, msg previewInputMessage) error {
	switch msg.Type {
	case "takeover":
		sum, changed := tab.setOwner(previewOwnerHuman)
		if changed {
			m.emitUpdated(tab.threadID, "takeover", sum)
		}
		return nil
	case "release":
		sum, changed := tab.setOwner(previewOwnerAgent)
		if changed {
			m.emitUpdated(tab.threadID, "release", sum)
		}
		return nil
	case "navigate":
		return m.navigateTab(tab, msg.URL, "")
	case "back", "forward", "reload":
		return m.navigateTab(tab, "", msg.Type)
	case "resize":
		return m.resizeTab(tab, msg.Width, msg.Height)
	}

	// Any direct interactive pointer/keyboard input from the human operator
	// automatically claims control so the agent never fights the user's cursor.
	if msg.Type == "mousePressed" || msg.Type == "keyDown" || msg.Type == "char" {
		if sum, changed := tab.setOwner(previewOwnerHuman); changed {
			m.emitUpdated(tab.threadID, "takeover", sum)
		}
	}

	ctx, cancel := context.WithTimeout(tab.ctx, 5*time.Second)
	defer cancel()

	switch msg.Type {
	case "mouseMoved":
		return chromedp.Run(ctx, input.DispatchMouseEvent(input.MouseMoved, msg.X, msg.Y).
			WithModifiers(input.Modifier(msg.Modifiers)))
	case "mousePressed":
		cc := msg.ClickCount
		if cc <= 0 {
			cc = 1
		}
		return chromedp.Run(ctx, input.DispatchMouseEvent(input.MousePressed, msg.X, msg.Y).
			WithButton(mouseButtonFromString(msg.Button)).
			WithClickCount(cc).
			WithModifiers(input.Modifier(msg.Modifiers)))
	case "mouseReleased":
		cc := msg.ClickCount
		if cc <= 0 {
			cc = 1
		}
		return chromedp.Run(ctx, input.DispatchMouseEvent(input.MouseReleased, msg.X, msg.Y).
			WithButton(mouseButtonFromString(msg.Button)).
			WithClickCount(cc).
			WithModifiers(input.Modifier(msg.Modifiers)))
	case "mouseWheel":
		return chromedp.Run(ctx, input.DispatchMouseEvent(input.MouseWheel, msg.X, msg.Y).
			WithDeltaX(msg.DeltaX).
			WithDeltaY(msg.DeltaY).
			WithModifiers(input.Modifier(msg.Modifiers)))
	case "keyDown":
		p := input.DispatchKeyEvent(input.KeyDown).
			WithKey(msg.Key).
			WithCode(msg.Code).
			WithWindowsVirtualKeyCode(msg.KeyCode).
			WithNativeVirtualKeyCode(msg.KeyCode).
			WithModifiers(input.Modifier(msg.Modifiers))
		if msg.Text != "" {
			p = p.WithText(msg.Text).WithUnmodifiedText(msg.Text)
		}
		return chromedp.Run(ctx, p)
	case "keyUp":
		return chromedp.Run(ctx, input.DispatchKeyEvent(input.KeyUp).
			WithKey(msg.Key).
			WithCode(msg.Code).
			WithWindowsVirtualKeyCode(msg.KeyCode).
			WithNativeVirtualKeyCode(msg.KeyCode).
			WithModifiers(input.Modifier(msg.Modifiers)))
	case "char":
		return chromedp.Run(ctx, input.DispatchKeyEvent(input.KeyChar).
			WithText(msg.Text).
			WithUnmodifiedText(msg.Text).
			WithModifiers(input.Modifier(msg.Modifiers)))
	default:
		return errInvalid("unsupported preview input type: " + msg.Type)
	}
}

// --- Snapshot & DOM automation helpers --------------------------------------

type previewSnapshotElement struct {
	Ref         string `json:"ref"`
	Tag         string `json:"tag"`
	Role        string `json:"role,omitempty"`
	Text        string `json:"text,omitempty"`
	Type        string `json:"type,omitempty"`
	Name        string `json:"name,omitempty"`
	Placeholder string `json:"placeholder,omitempty"`
	Href        string `json:"href,omitempty"`
	Value       string `json:"value,omitempty"`
	Selector    string `json:"selector"`
}

type previewSnapshotResult struct {
	Tab            previewTabSummary        `json:"tab"`
	Elements       []previewSnapshotElement `json:"elements"`
	Text           string                   `json:"text"`
	Diagnostics    []previewDiagEntry       `json:"diagnostics,omitempty"`
	ScreenshotPath string                   `json:"screenshot_path,omitempty"`
}

const previewSnapshotScript = `(function() {
  function cssEscape(s) {
    if (window.CSS && typeof window.CSS.escape === 'function') return window.CSS.escape(s);
    return String(s).replace(/([^a-zA-Z0-9_-])/g, '\\$1');
  }
  function selectorFor(el) {
    if (el.id) return '#' + cssEscape(el.id);
    var parts = [];
    var cur = el;
    while (cur && cur.nodeType === 1 && parts.length < 6) {
      var tag = cur.tagName.toLowerCase();
      if (cur.id) {
        parts.unshift('#' + cssEscape(cur.id));
        break;
      }
      var idx = 1;
      var sib = cur.previousElementSibling;
      while (sib) {
        if (sib.tagName === cur.tagName) idx++;
        sib = sib.previousElementSibling;
      }
      parts.unshift(tag + ':nth-of-type(' + idx + ')');
      cur = cur.parentElement;
    }
    return parts.join(' > ');
  }
  document.querySelectorAll('[data-wb-ref]').forEach(function(el) { el.removeAttribute('data-wb-ref'); });
  var nodes = document.querySelectorAll('a,button,input,select,textarea,summary,[role="button"],[role="link"],[role="tab"],[role="checkbox"],[role="menuitem"],[contenteditable="true"],[onclick]');
  var out = [];
  for (var i = 0; i < nodes.length && out.length < 200; i++) {
    var el = nodes[i];
    var rect = el.getBoundingClientRect();
    if (rect.width === 0 && rect.height === 0 && el.tagName.toLowerCase() !== 'input') continue;
    var ref = 'e' + (out.length + 1);
    el.setAttribute('data-wb-ref', ref);
    var tag = el.tagName.toLowerCase();
    var role = el.getAttribute('role') || (tag === 'summary' ? 'button' : '');
    var text = (el.innerText || el.getAttribute('aria-label') || el.getAttribute('title') || el.value || '').trim().replace(/\s+/g, ' ').slice(0, 120);
    out.push({
      ref: ref,
      tag: tag,
      role: role,
      text: text,
      type: el.getAttribute('type') || '',
      name: el.getAttribute('name') || '',
      placeholder: el.getAttribute('placeholder') || '',
      href: el.getAttribute('href') || '',
      value: (tag === 'input' || tag === 'textarea' || tag === 'select') ? String(el.value || '').slice(0, 120) : '',
      selector: selectorFor(el)
    });
  }
  var bodyText = document.body ? document.body.innerText : '';
  return JSON.stringify({
    url: location.href,
    title: document.title,
    elements: out,
    text: bodyText.slice(0, 16000)
  });
})()`

func (m *previewManager) snapshotTab(tab *previewTab, includeDiags, saveScreenshot bool) (previewSnapshotResult, error) {
	ctx, cancel := context.WithTimeout(tab.ctx, 15*time.Second)
	defer cancel()
	var raw string
	if err := chromedp.Run(ctx, chromedp.Evaluate(previewSnapshotScript, &raw)); err != nil {
		return previewSnapshotResult{}, err
	}
	var parsed struct {
		URL      string                   `json:"url"`
		Title    string                   `json:"title"`
		Elements []previewSnapshotElement `json:"elements"`
		Text     string                   `json:"text"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return previewSnapshotResult{}, fmt.Errorf("parse snapshot: %w", err)
	}
	refMap := make(map[string]string, len(parsed.Elements))
	for _, el := range parsed.Elements {
		refMap[el.Ref] = el.Selector
	}
	tab.mu.Lock()
	if parsed.URL != "" {
		tab.url = parsed.URL
	}
	tab.title = parsed.Title
	tab.refs = refMap
	tab.mu.Unlock()

	res := previewSnapshotResult{
		Tab:      tab.summary(),
		Elements: parsed.Elements,
		Text:     parsed.Text,
	}
	if includeDiags {
		res.Diagnostics = tab.diagnostics()
	}
	if saveScreenshot {
		if pngBytes, err := m.capturePNG(tab); err == nil && len(pngBytes) > 0 {
			dir := filepath.Join(m.server.artifactsDir(tab.threadID), "preview")
			if mkErr := os.MkdirAll(dir, 0o700); mkErr == nil {
				fname := fmt.Sprintf("snapshot_%s_%d.png", tab.id, time.Now().UnixMilli())
				full := filepath.Join(dir, fname)
				if wErr := os.WriteFile(full, pngBytes, 0o600); wErr == nil {
					res.ScreenshotPath = full
				}
			}
		}
	}
	return res, nil
}

func (tab *previewTab) resolveSelector(ref, selector string) (string, error) {
	if s := strings.TrimSpace(selector); s != "" {
		return s, nil
	}
	r := strings.TrimSpace(ref)
	if r == "" {
		return "", errInvalid("ref or selector is required")
	}
	// Prefer the live data-wb-ref attribute stamped during snapshot, falling
	// back to the recorded CSS selector.
	tab.mu.Lock()
	recorded := tab.refs[r]
	tab.mu.Unlock()
	if recorded != "" {
		return fmt.Sprintf(`[data-wb-ref=%q], %s`, r, recorded), nil
	}
	return fmt.Sprintf(`[data-wb-ref=%q]`, r), nil
}

// --- REST & WebSocket HTTP handlers -----------------------------------------

func (s *Server) handleListPreviewTabs(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("id")
	if _, ok := s.store.GetThread(tid); !ok {
		mapAPIError(w, errNotFound("thread "+tid))
		return
	}
	writeJSON(w, http.StatusOK, s.preview.Status(tid))
}

func (s *Server) handleOpenPreviewTab(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("id")
	if _, ok := s.store.GetThread(tid); !ok {
		mapAPIError(w, errNotFound("thread "+tid))
		return
	}
	var req struct {
		URL       string `json:"url"`
		ProfileID string `json:"profile_id"`
		Width     int    `json:"width"`
		Height    int    `json:"height"`
		Owner     string `json:"owner"`
	}
	_ = decodePreviewJSON(r, &req)
	owner := req.Owner
	if owner == "" {
		// Tabs opened by the operator from the Web UI default to human control
		// until handed back (or agent if explicitly specified).
		owner = previewOwnerHuman
	}
	tab, err := s.preview.OpenTab(tid, req.URL, req.ProfileID, req.Width, req.Height, owner)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"tab":    tab.summary(),
		"status": s.preview.Status(tid),
	})
}

func (s *Server) handleClosePreviewTab(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("id")
	tabID := r.PathValue("tabId")
	if _, ok := s.store.GetThread(tid); !ok {
		mapAPIError(w, errNotFound("thread "+tid))
		return
	}
	if err := s.preview.CloseTab(tid, tabID); err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.preview.Status(tid))
}

func (s *Server) handleNavigatePreviewTab(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("id")
	tabID := r.PathValue("tabId")
	tab, err := s.preview.resolveTab(tid, tabID)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	var req struct {
		URL    string `json:"url"`
		Action string `json:"action"` // back | forward | reload
	}
	if err := decodePreviewJSON(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	if strings.TrimSpace(req.URL) == "" && strings.TrimSpace(req.Action) == "" {
		mapAPIError(w, errInvalid("url or action ('back'|'forward'|'reload') is required"))
		return
	}
	if err := s.preview.navigateTab(tab, req.URL, req.Action); err != nil {
		mapAPIError(w, errInternal("preview navigate: "+err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, tab.summary())
}

func (s *Server) handleControlPreviewTab(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("id")
	tabID := r.PathValue("tabId")
	tab, err := s.preview.resolveTab(tid, tabID)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	var req struct {
		Owner string `json:"owner"` // "human" | "agent"
	}
	if err := decodePreviewJSON(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	if req.Owner != previewOwnerHuman && req.Owner != previewOwnerAgent {
		mapAPIError(w, errInvalid("owner must be \"human\" or \"agent\""))
		return
	}
	sum, changed := tab.setOwner(req.Owner)
	if changed {
		act := "release"
		if req.Owner == previewOwnerHuman {
			act = "takeover"
		}
		s.preview.emitUpdated(tid, act, sum)
	}
	writeJSON(w, http.StatusOK, sum)
}

func (s *Server) handleResizePreviewTab(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("id")
	tabID := r.PathValue("tabId")
	tab, err := s.preview.resolveTab(tid, tabID)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	var req struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	}
	if err := decodePreviewJSON(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	if err := s.preview.resizeTab(tab, req.Width, req.Height); err != nil {
		mapAPIError(w, errInternal("preview resize: "+err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, tab.summary())
}

func (s *Server) handleAppearancePreviewTab(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("id")
	tabID := r.PathValue("tabId")
	tab, err := s.preview.resolveTab(tid, tabID)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	var req struct {
		Appearance string `json:"appearance"`
	}
	if err := decodePreviewJSON(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	if err := s.preview.setAppearance(tab, req.Appearance); err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tab.summary())
}

func (s *Server) handleDialogPreviewTab(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("id")
	tabID := r.PathValue("tabId")
	tab, err := s.preview.resolveTab(tid, tabID)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	var req struct {
		Action     string `json:"action"`
		PromptText string `json:"prompt_text"`
	}
	if err := decodePreviewJSON(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	if err := s.preview.handleDialog(tab, req.Action, req.PromptText); err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tab.summary())
}

func (s *Server) handleInputPreviewTab(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("id")
	tabID := r.PathValue("tabId")
	tab, err := s.preview.resolveTab(tid, tabID)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	var req previewInputMessage
	if err := decodePreviewJSON(r, &req); err != nil {
		mapAPIError(w, err)
		return
	}
	if err := s.preview.dispatchHumanInput(tab, req); err != nil {
		mapAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tab.summary())
}

func (s *Server) handleScreenshotPreviewTab(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("id")
	tabID := r.PathValue("tabId")
	tab, err := s.preview.resolveTab(tid, tabID)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	buf, err := s.preview.capturePNG(tab)
	if err != nil {
		mapAPIError(w, errInternal("preview screenshot: "+err.Error()))
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf)
}

// handleStreamPreviewTab upgrades to a bidirectional WebSocket:
//
//	server -> client: screencast JPEG frames & live tab state updates
//	client -> server: live human mouse / wheel / keyboard / control events
func (s *Server) handleStreamPreviewTab(w http.ResponseWriter, r *http.Request) {
	tid := r.PathValue("id")
	tabID := r.PathValue("tabId")
	tab, err := s.preview.resolveTab(tid, tabID)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	upgrader := websocket.Upgrader{
		CheckOrigin: s.checkWSOrigin,
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()

	vid := s.preview.viewerSeq.Add(1)
	viewer, lastFrame, needStart := tab.addViewer(vid)
	if viewer == nil {
		return
	}
	defer func() {
		if tab.removeViewer(vid) {
			s.preview.stopScreencast(tab)
		}
	}()

	if needStart {
		s.preview.startScreencast(tab)
	}

	var writeMu sync.Mutex
	writeFrame := func(f previewScreencastFrame) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		return conn.WriteJSON(f)
	}

	sum := tab.summary()
	if err := writeFrame(previewScreencastFrame{
		Type:      "state",
		Tab:       &sum,
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
	}); err != nil {
		return
	}
	if lastFrame != nil {
		_ = writeFrame(*lastFrame)
	}

	done := make(chan struct{})
	// Reader loop: receive human input events from the Web UI.
	go func() {
		defer close(done)
		for {
			_, payload, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var msg previewInputMessage
			if json.Unmarshal(payload, &msg) != nil || msg.Type == "" {
				continue
			}
			if err := s.preview.dispatchHumanInput(tab, msg); err != nil && !errors.Is(err, context.Canceled) {
				_ = writeFrame(previewScreencastFrame{
					Type:  "error",
					Error: err.Error(),
				})
			}
		}
	}()

	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()

	for {
		select {
		case <-done:
			return
		case f, ok := <-viewer.ch:
			if !ok {
				return
			}
			if err := writeFrame(f); err != nil {
				return
			}
		case <-ping.C:
			writeMu.Lock()
			_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			err := conn.WriteMessage(websocket.PingMessage, nil)
			writeMu.Unlock()
			if err != nil {
				return
			}
		}
	}
}

// sortedKeys helper kept local for deterministic diagnostics if needed.
func sortedStringKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func decodePreviewJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		return errInvalid("invalid json body: " + err.Error())
	}
	return nil
}

// checkPreviewWSOrigin enforces same-origin on browser-initiated WebSocket
// upgrades while supporting reverse-proxied TLS hosts and desktop WebView
// origins (delegating to checkWSOriginWithPublicURL).
func checkPreviewWSOrigin(r *http.Request) bool {
	return checkWSOriginWithPublicURL(r, "")
}

// chromeSandbox reports whether to launch chromePath with Chromium's own
// sandbox, and records — once per binary — when it cannot be used. The
// browser still runs then; what changes is that the operator is told the
// agent's browser has one protection fewer on this host.
func (m *previewManager) chromeSandbox(chromePath string) bool {
	res, first := toolpkg.ProbeChromeSandbox(chromePath)
	if first && m != nil && m.server != nil {
		kind := "browser.sandbox_enabled"
		if !res.Usable {
			kind = "browser.sandbox_unavailable"
		}
		m.server.event(kind, eventRefs{}, map[string]any{"chrome": chromePath, "reason": res.Reason})
	}
	return res.Usable
}
