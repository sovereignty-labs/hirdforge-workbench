// Wave 1B memory tests for the preview browser idle reaper: lastFrame
// release on last viewer, reapIdle tab/proc reaping with synthetic
// in-memory tabs (no real Chromium), and zero goroutine leak from Close().
// None of these require loopback TCP — the manager is constructed directly
// with a nil server, and Chromium teardown paths are nil-safe by design.
package main

import (
	"runtime"
	"strings"
	"testing"
	"time"
)

// newTestPreviewManager builds a previewManager without a real Server:
// synthetic TTLs, an idle reapInterval (tests call reapIdle directly), and
// the real reaper goroutine so Close() has something to stop. t.Cleanup
// closes it, so every test path leaves zero goroutines behind.
func newTestPreviewManager(t *testing.T) *previewManager {
	t.Helper()
	m := &previewManager{
		tabs:           map[string]*previewTab{},
		byThread:       map[string][]string{},
		pendingOpens:   map[string]int{},
		activeTab:      map[string]string{},
		profiles:       map[string]*previewProfileProc{},
		profileFlights: map[string]*profileLaunchFlight{},
		tabIdleTTL:     50 * time.Millisecond,
		procIdleTTL:    50 * time.Millisecond,
		reapInterval:   time.Hour, // manual reapIdle calls; the ticker never fires in-test
		stopCh:         make(chan struct{}),
		doneCh:         make(chan struct{}),
	}
	go m.runIdleReaper()
	t.Cleanup(m.Close)
	return m
}

// addSyntheticTab registers a viewer-less tab pinned to now and wires it into
// byThread/activeTab the way OpenTab would.
func addSyntheticTab(m *previewManager, tabID, threadID string, lastActivity time.Time) *previewTab {
	tab := &previewTab{
		id:           tabID,
		threadID:     threadID,
		profileID:    previewProfileIncog,
		createdAt:    lastActivity,
		lastActivity: lastActivity,
		viewers:      map[uint64]*previewViewer{},
		owner:        previewOwnerAgent,
		width:        previewTabDefaultWidth,
		height:       previewTabDefaultHeight,
	}
	m.tabs[tabID] = tab
	m.byThread[threadID] = append(m.byThread[threadID], tabID)
	if _, ok := m.activeTab[threadID]; !ok {
		m.activeTab[threadID] = tabID
	}
	return tab
}

// backdate pins a tab's idle timestamp to ts, under the tab's own lock so
// the write is race-free against the reaper and any concurrent touch().
func backdate(tab *previewTab, ts time.Time) {
	tab.mu.Lock()
	tab.lastActivity = ts
	tab.mu.Unlock()
}

// TestPreviewRemoveViewerReleasesLastFrame pins the Wave 1B fix: when the
// last browser viewer leaves, the retained base64 JPEG screencast frame is
// dropped immediately instead of pinned until the tab closes; a viewer that
// remains keeps the frame available for a reconnecting peer.
func TestPreviewRemoveViewerReleasesLastFrame(t *testing.T) {
	tab := &previewTab{
		id:        "tab_1",
		threadID:  "th_1",
		viewers:   map[uint64]*previewViewer{},
		lastFrame: &previewScreencastFrame{Type: "frame", Data: "aGVsbG8="},
	}
	_, _, needStart := tab.addViewer(1)
	if !needStart {
		t.Fatal("first addViewer must report screencast start needed")
	}
	if tab.lastFrame == nil {
		t.Fatal("addViewer must not drop the retained frame")
	}

	// A second viewer stays: removing the first must keep lastFrame.
	_, _, _ = tab.addViewer(2)
	if stopped := tab.removeViewer(1); stopped {
		t.Error("removeViewer with a remaining viewer must not stop screencasting")
	}
	if tab.lastFrame == nil {
		t.Error("lastFrame dropped while another viewer remains")
	}

	// Last viewer leaves: the frame is released and screencasting stops.
	if stopped := tab.removeViewer(2); !stopped {
		t.Error("removeViewer of the last viewer must stop screencasting")
	}
	if tab.lastFrame != nil {
		t.Error("lastFrame retained after the last viewer left; want nil")
	}
	if len(tab.viewers) != 0 {
		t.Errorf("viewers = %d, want 0", len(tab.viewers))
	}
}

// TestPreviewReapIdleTabsAndProcs pins reapIdle on synthetic in-memory state:
// viewer-less tabs idle past the TTL are closed and removed from the manager
// maps; tabs with viewers or recent activity survive; pooled procs with zero
// open tabs idle past the TTL are evicted; procs still referenced by a tab,
// or used recently, survive.
func TestPreviewReapIdleTabsAndProcs(t *testing.T) {
	m := newTestPreviewManager(t)
	now := time.Now()
	stale := now.Add(-time.Hour)

	// A pooled proc still referenced by a surviving tab must not be evicted,
	// even though it is ancient.
	usedProc := &previewProfileProc{profileID: "used", refCount: 1, lastUsed: stale}
	idleProc := &previewProfileProc{profileID: previewProfileDefault, refCount: 0, lastUsed: stale}
	freshProc := &previewProfileProc{profileID: "fresh", refCount: 0, lastUsed: now}
	m.profiles["used"] = usedProc
	m.profiles[previewProfileDefault] = idleProc
	m.profiles["fresh"] = freshProc

	// Tab wired to usedProc: it survives (viewer), so the proc stays too.
	live := addSyntheticTab(m, "tab_live", "th_1", stale)
	live.proc = usedProc
	live.profileID = "used"
	live.incognito = false
	live.viewers[1] = &previewViewer{id: 1, ch: make(chan previewScreencastFrame, 1)}
	live.screencasting = true
	backdate(live, stale)

	// Recently-active viewer-less tab: spared by lastActivity.
	fresh := addSyntheticTab(m, "tab_fresh", "th_1", now)
	backdate(fresh, now)

	// Idle viewer-less tabs: reaped.
	idle1 := addSyntheticTab(m, "tab_idle1", "th_1", stale)
	backdate(idle1, stale)
	idle2 := addSyntheticTab(m, "tab_idle2", "th_2", stale)
	backdate(idle2, stale)

	// th_1 keeps live+fresh after the reaping, so only th_2's maps clear.
	m.reapIdle(now)

	for _, tab := range []*previewTab{idle1, idle2} {
		if !tab.closed {
			t.Errorf("%s: idle tab not closed", tab.id)
		}
		if _, ok := m.tabs[tab.id]; ok {
			t.Errorf("%s: idle tab still in manager tabs map", tab.id)
		}
	}
	if _, ok := m.byThread["th_2"]; ok {
		t.Error("byThread[th_2] survived reaping of its only tabs")
	}
	if _, ok := m.activeTab["th_2"]; ok {
		t.Error("activeTab[th_2] survived reaping")
	}
	if _, ok := m.byThread["th_1"]; !ok {
		t.Error("byThread[th_1] cleared despite surviving tabs")
	}
	if _, ok := m.tabs["tab_fresh"]; !ok {
		t.Error("fresh tab removed from tabs map")
	}
	if live.closed {
		t.Error("tab with an active viewer was closed")
	}
	if fresh.closed {
		t.Error("recently-active tab was closed")
	}
	if _, ok := m.tabs["tab_live"]; !ok {
		t.Error("live tab missing from tabs map")
	}

	// Procs: the idle unreferenced one is evicted; the referenced one (its
	// tab survived) and the recently-used one are spared.
	if _, ok := m.profiles[previewProfileDefault]; ok {
		t.Error("idle pooled proc survived eviction")
	}
	if _, ok := m.profiles["used"]; !ok {
		t.Error("proc still referenced by a live tab was evicted")
	}
	if _, ok := m.profiles["fresh"]; !ok {
		t.Error("recently-used proc was evicted")
	}

	// Second pass with everything idle: drop the live tab's viewer and
	// backdate it so it too becomes reapable; closing it releases the proc
	// reference, so the referenced proc goes as well. tab_fresh is still
	// viewer-less with a clock an hour stale, so it is reaped here too.
	delete(live.viewers, 1)
	backdate(live, stale)
	m.reapIdle(now.Add(2 * time.Hour))
	if _, ok := m.tabs["tab_live"]; ok {
		t.Error("tab_live survived the second pass (no viewers, stale)")
	}
	if _, ok := m.tabs["tab_fresh"]; ok {
		t.Error("tab_fresh survived the second pass (no viewers, stale)")
	}
	if _, ok := m.profiles["used"]; ok {
		t.Error("referenced proc survived after its last tab was reaped")
	}
	if len(m.profiles) != 0 {
		t.Errorf("profiles left after second pass = %d, want 0", len(m.profiles))
	}
}

// countGoroutinesWith captures all goroutine stacks (growing the buffer until
// untruncated) and counts frames matching needle, isolating leak checks from
// unrelated goroutines owned by other tests or the Go runtime.
func countGoroutinesWith(needle string) int {
	for size := 64 << 10; ; size *= 2 {
		buf := make([]byte, size)
		n := runtime.Stack(buf, true)
		if n < size {
			return strings.Count(string(buf[:n]), needle)
		}
	}
}

// TestPreviewManagerCloseStopsReaperWithoutLeak pins the goroutine contract:
// newPreviewManager's background reaper stops cleanly on Close(), Close() is
// idempotent, and no runIdleReaper goroutine is left behind afterward.
func TestPreviewManagerCloseStopsReaperWithoutLeak(t *testing.T) {
	const reaperFrame = "(*previewManager).runIdleReaper("
	before := countGoroutinesWith(reaperFrame)
	m := newPreviewManager(nil) // real constructor: real goroutine, real doneCh
	if m.stopCh == nil || m.doneCh == nil {
		t.Fatal("newPreviewManager must wire the reaper stop channels")
	}
	// The reaper goroutine is running: doneCh not yet closed.
	select {
	case <-m.doneCh:
		t.Fatal("reaper goroutine already exited before Close")
	default:
	}

	m.Close()
	m.Close() // idempotent: must not panic or double-close stopCh

	// Close() waits on doneCh, so the reaper has exited by the time it
	// returns. Wait briefly for the runtime stack view to observe the exit.
	deadline := time.Now().Add(2 * time.Second)
	for {
		select {
		case <-m.doneCh:
		default:
			t.Fatal("Close() returned but the reaper goroutine had not exited")
		}
		if countGoroutinesWith(reaperFrame) <= before {
			return
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("preview reaper goroutine leak: before = %d, after = %d", before, countGoroutinesWith(reaperFrame))
}
