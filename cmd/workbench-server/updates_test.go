package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/loops"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
)

// --- SemVer unit tests -----------------------------------------------------------------

func TestSemverOrdering(t *testing.T) {
	type pair struct {
		a, b string
		want int
	}
	for _, tc := range []pair{
		{"0.1.0-alpha", "0.1.1-alpha", -1}, // spec: 0.1.0-alpha < 0.1.1-alpha
		{"0.1.1-alpha", "0.1.1", -1},       // spec: 0.1.1-alpha < 0.1.1
		{"0.1.0-alpha", "0.1.0", -1},       // spec: prerelease < release
		{"v0.1.1", "0.1.1", 0},             // leading v stripped
		{"0.2.0", "0.1.99", 1},
		{"1.0.0", "0.9.9", 1},
		{"0.1.1-alpha.1", "0.1.1-alpha.2", -1},
		{"0.1.1-alpha", "0.1.1-alpha.1", -1}, // fewer identifiers wins (loses)
		{"0.1.1-alpha.1", "0.1.1-beta", -1},  // numeric < alphanumeric
		{"1.0.0-2", "1.0.0-10", -1},          // numeric ordering
		{"1.0.0-9999999999999999999999", "1.0.0-alpha", -1},
		{"0.1.1", "0.1.1", 0},
		{"0.1.1+build.5", "0.1.1", 0}, // build metadata ignored
	} {
		a, ok1 := parseSemVer(tc.a)
		b, ok2 := parseSemVer(tc.b)
		if !ok1 || !ok2 {
			t.Fatalf("parseSemVer(%q)=%v/%v, %q/%q ok=%v/%v", tc.a, a, b, tc.a, tc.b, ok1, ok2)
		}
		if got := compareSemVer(a, b); got != tc.want {
			t.Errorf("compareSemVer(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
	for _, bad := range []string{
		"not-a-version",
		"1.2",
		"1.0.0-alpha..1",
		"1.0.0-.alpha",
		"1.0.0-alpha.",
		"1.0.0+build..1",
		"1.0.0-alpha+build.",
	} {
		if _, ok := parseSemVer(bad); ok {
			t.Errorf("parseSemVer(%q) must reject invalid version", bad)
		}
	}
}

// TestSemverPrereleaseAwareReleaseSelection proves the checker never uses
// /releases/latest semantics: v0.1.0-alpha and v0.1.1-alpha are skipped as
// older, but a real higher release is picked even when prereleases exist.
func TestSemverPrereleaseAwareReleaseSelection(t *testing.T) {
	releases := []ghRelease{
		{TagName: "v0.1.1", Draft: false},
		{TagName: "v0.1.1-alpha", Draft: false},
		{TagName: "v0.1.0-alpha", Draft: false},
		{TagName: "v9.9.9", Draft: true}, // drafts ignored
	}
	info := pickLatestRelease(releases, "0.1.0")
	if info == nil {
		t.Fatal("expected to pick v0.1.1")
	}
	if info.Version != "v0.1.1" {
		t.Fatalf("picked %q, want v0.1.1", info.Version)
	}
	if info := pickLatestRelease(releases, "0.1.1"); info != nil {
		t.Fatalf("0.1.1 is latest, got %q", info.Version)
	}
	// A prerelease ABOVE the current release is still the newest.
	info = pickLatestRelease([]ghRelease{{TagName: "v0.2.0-alpha"}}, "0.1.0")
	if info == nil || info.Version != "v0.2.0-alpha" {
		t.Fatalf("expected v0.2.0-alpha, got %+v", info)
	}
}

// TestUpdateAssetNamesLiteral verifies real release asset names match
// .goreleaser.yaml and .github/workflows/release.yml literally.
func TestUpdateAssetNamesLiteral(t *testing.T) {
	cases := []struct {
		tag, goos, goarch string
		wantAsset         string
		wantChecksum      string
	}{
		{"v0.1.1-alpha", "linux", "amd64", "hirdforge-workbench_0.1.1-alpha_linux_amd64.tar.gz", "checksums.txt"},
		{"v0.1.1-alpha", "linux", "arm64", "hirdforge-workbench_0.1.1-alpha_linux_arm64.tar.gz", "checksums.txt"},
		{"v0.1.1-alpha", "darwin", "amd64", "hirdforge-workbench_0.1.1-alpha_darwin_amd64.tar.gz", "checksums.txt"},
		{"v0.1.1-alpha", "darwin", "arm64", "hirdforge-workbench_0.1.1-alpha_darwin_arm64.tar.gz", "checksums.txt"},
		{"v0.1.1-alpha", "windows", "amd64", "Hirdforge-Workbench-v0.1.1-alpha-x64.msi", "checksums-windows-desktop.txt"},
		{"v0.1.1-alpha", "windows", "arm64", "", ""},
		{"v0.1.1-alpha", "freebsd", "amd64", "", ""},
	}
	for _, tc := range cases {
		asset, checksum := updateAssetNamesFor(tc.tag, tc.goos, tc.goarch)
		if asset != tc.wantAsset || checksum != tc.wantChecksum {
			t.Errorf("updateAssetNamesFor(%q, %q, %q) = (%q, %q), want (%q, %q)",
				tc.tag, tc.goos, tc.goarch, asset, checksum, tc.wantAsset, tc.wantChecksum)
		}
	}
}

// literalPlatformAssetForTag returns the literal release asset and checksum
// names for the running GOOS/GOARCH without calling updateAssetNamesFor.
func literalPlatformAssetForTag(t *testing.T, tag string) (string, string) {
	t.Helper()
	ver := strings.TrimPrefix(tag, "v")
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "linux/amd64":
		return "hirdforge-workbench_" + ver + "_linux_amd64.tar.gz", "checksums.txt"
	case "linux/arm64":
		return "hirdforge-workbench_" + ver + "_linux_arm64.tar.gz", "checksums.txt"
	case "darwin/amd64":
		return "hirdforge-workbench_" + ver + "_darwin_amd64.tar.gz", "checksums.txt"
	case "darwin/arm64":
		return "hirdforge-workbench_" + ver + "_darwin_arm64.tar.gz", "checksums.txt"
	case "windows/amd64":
		return "Hirdforge-Workbench-" + tag + "-x64.msi", "checksums-windows-desktop.txt"
	default:
		t.Skipf("no release asset defined for %s/%s", runtime.GOOS, runtime.GOARCH)
		return "", ""
	}
}

// --- test fixture helpers ----------------------------------------------------------------

// updateMockServer is the injected GitHub Releases mock (the unit-test seam
// behind Server.updateBaseURL / updateClient — production always uses the
// fixed allowlist).
type updateMockServer struct {
	srv      *httptest.Server
	hits     int
	releases []ghRelease
}

func newUpdateMockServer(t *testing.T, releases []ghRelease) *updateMockServer {
	t.Helper()
	m := &updateMockServer{releases: releases}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.hits++
		if r.URL.Path != "/repos/sovereignty-labs/hirdforge-workbench/releases" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("per_page") != "10" {
			http.Error(w, "must query per_page=10", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(m.releases)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *updateMockServer) serveAsset(t *testing.T, name string, body []byte) {
	t.Helper()
	m.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/sovereignty-labs/hirdforge-workbench/releases" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(m.releases)
			return
		}
		if r.URL.Path == "/dl/"+name {
			_, _ = w.Write(body)
			return
		}
		http.NotFound(w, r)
	})
}

// newUpdatesTestServer builds a test server with the update subsystem
// injected to point at mock releases server m and isolated from the CI
// container's /.dockerenv.
func newUpdatesTestServer(t *testing.T, m *updateMockServer) *testServer {
	t.Helper()
	h := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = "http://127.0.0.1:9" // stub that never gets called
	})
	h.srv.updateBaseURL = m.srv.URL
	h.srv.updateClient = m.srv.Client()
	h.srv.updateInDockerFn = func() bool { return false }
	return h
}

// fakeWorkbenchBinary is a tiny executable that exits 0 on -version, used as
// the "new" binary in tarball-apply tests.
func fakeWorkbenchBinary(t *testing.T) []byte {
	t.Helper()
	script := "#!/bin/sh\nexit 0\n"
	if runtime.GOOS == "windows" {
		return []byte("fake-msi")
	}
	return []byte(script)
}

// makeVerifiedTarball builds a .tar.gz containing workbench-server plus a
// matching checksums.txt entry for the given asset name.
func makeVerifiedTarball(t *testing.T, assetName string, bin []byte, corrupt bool) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	if err := tw.WriteHeader(&tar.Header{Name: "workbench-server", Mode: 0o755, Size: int64(len(bin))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(bin); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	sumLine := hex.EncodeToString(sum[:])
	if corrupt {
		sumLine = strings.Repeat("0", 64) // wrong hash -> hard fail
	}
	return buf.Bytes(), fmt.Sprintf("%s  %s\n", sumLine, assetName)
}

// seedCachedRelease primes the update state as if a check had already run.
func seedCachedRelease(t *testing.T, h *testServer, info *updateReleaseInfo) {
	t.Helper()
	st := h.srv.ensureUpdateState()
	st.Lock()
	st.latest = info
	st.Unlock()
}

// --- (d) opt_in false makes zero HTTP calls on startup ----------------------------------

func TestUpdateOptInDefaultOffZeroPhoneHome(t *testing.T) {
	m := newUpdateMockServer(t, []ghRelease{{TagName: "v9.9.9"}})
	h := newUpdatesTestServer(t, m)

	// startUpdateChecker ran inside newTestServerWith (server start); the
	// default opt_in is false, so NOTHING was fetched on startup.
	if m.hits != 0 {
		t.Fatalf("zero phone-home violated: mock got %d hits with opt_in unset", m.hits)
	}
	status := h.srv.currentUpdateStatus()
	if status.OptIn {
		t.Fatal("opt_in must default to false")
	}
	if status.UpdateAvail || status.LatestVersion != "" {
		t.Fatalf("no update must be cached at startup: %+v", status)
	}
	// updates.json is absent (fail-closed default), and prefs round-trip.
	if _, err := os.Stat(filepath.Join(h.srv.dataDir, updatesPrefsFile)); !os.IsNotExist(err) {
		t.Fatalf("updates.json must not exist until prefs are written, stat err=%v", err)
	}
	if err := h.srv.saveUpdatesPrefs(updatesPrefs{OptIn: true}); err != nil {
		t.Fatal(err)
	}
	p := h.srv.loadUpdatesPrefs()
	if !p.OptIn {
		t.Fatal("prefs round-trip failed")
	}
	// File must be 0600.
	fi, err := os.Stat(filepath.Join(h.srv.dataDir, updatesPrefsFile))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("updates.json perms = %v, want 0600", fi.Mode().Perm())
	}
}

// --- (e) + check endpoint: prerelease-aware fetch & stale-state clearing ----------------

func TestUpdateCheckEndpointSemVer(t *testing.T) {
	assetName, checksumName := literalPlatformAssetForTag(t, "v0.1.1-alpha")
	tarGz, checksums := makeVerifiedTarball(t, assetName, fakeWorkbenchBinary(t), false)
	m := newUpdateMockServer(t, nil)
	m.releases = []ghRelease{
		{TagName: "v0.1.1-alpha", Draft: false, Body: "release notes", HTMLURL: "https://github.com/r/rel/v0.1.1-alpha",
			Assets: []ghAssetJSON{
				{Name: assetName, BrowserDownloadURL: m.srv.URL + "/dl/" + assetName},
				{Name: checksumName, BrowserDownloadURL: m.srv.URL + "/dl/" + checksumName},
			}},
		{TagName: "v0.1.0-alpha", Draft: false, Assets: []ghAssetJSON{}},
	}
	h := newUpdatesTestServer(t, m)

	code, body := h.reqJSON("POST", "/api/updates/check", nil)
	if code != http.StatusOK {
		t.Fatalf("POST /api/updates/check = %d, want 200 (%v)", code, body)
	}
	if got := body["latest_version"]; got != "v0.1.1-alpha" {
		t.Fatalf("latest_version = %v, want v0.1.1-alpha (prerelease-aware)", got)
	}
	if got := body["update_available"]; got != true {
		t.Fatalf("update_available = %v, want true", got)
	}
	if got := body["can_apply"]; got != true {
		t.Fatalf("can_apply = %v, want true", got)
	}
	if got := body["asset_name"]; got != assetName {
		t.Fatalf("asset_name = %v, want %q", got, assetName)
	}
	if got := body["checksum_asset"]; got != checksumName {
		t.Fatalf("checksum_asset = %v, want %q", got, checksumName)
	}
	if body["last_checked_at"] == "" {
		t.Fatal("last_checked_at must be set after a check")
	}

	// Subsequent check when already up-to-date must ALWAYS update last_checked_at
	// AND clear stale cached release state.
	st := h.srv.ensureUpdateState()
	st.Lock()
	st.lastCheckedAt = "2020-01-01T00:00:00Z"
	st.Unlock()
	m.releases = []ghRelease{{TagName: "v" + Version, Draft: false}}

	code, body = h.reqJSON("POST", "/api/updates/check", nil)
	if code != http.StatusOK {
		t.Fatalf("POST /api/updates/check up-to-date = %d (%v)", code, body)
	}
	if body["update_available"] != false {
		t.Fatalf("stale update_available was not cleared: %v", body["update_available"])
	}
	if body["latest_version"] != "" {
		t.Fatalf("stale latest_version was not cleared: %v", body["latest_version"])
	}
	if body["last_checked_at"] == "" || body["last_checked_at"] == "2020-01-01T00:00:00Z" {
		t.Fatalf("last_checked_at must be refreshed on up-to-date check, got %v", body["last_checked_at"])
	}
	_ = tarGz
	_ = checksums
}

// --- prefs endpoint + ticker goroutine termination ---------------------------------------

func TestUpdatePrefsToggle(t *testing.T) {
	m := newUpdateMockServer(t, nil)
	h := newUpdatesTestServer(t, m)

	code, body := h.reqJSON("PUT", "/api/updates/prefs", map[string]any{"opt_in": true})
	if code != http.StatusOK {
		t.Fatalf("PUT prefs = %d (%v)", code, body)
	}
	if body["opt_in"] != true {
		t.Fatalf("opt_in echo = %v", body["opt_in"])
	}
	// Persisted atomically.
	raw, err := os.ReadFile(filepath.Join(h.srv.dataDir, updatesPrefsFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"opt_in":true`) {
		t.Fatalf("updates.json content = %q", raw)
	}
	h.srv.updateTickerMu.Lock()
	firstTicker := h.srv.updateTicker
	firstDone := h.srv.updateTickerDone
	h.srv.updateTickerMu.Unlock()
	if firstTicker == nil || firstDone == nil {
		t.Fatal("ticker and done channel must start when opt_in turns on")
	}

	// Repeated PUT {"opt_in": true} replaces cleanly without leaking the first goroutine.
	code, _ = h.reqJSON("PUT", "/api/updates/prefs", map[string]any{"opt_in": true})
	if code != http.StatusOK {
		t.Fatalf("repeat PUT prefs on = %d", code)
	}
	select {
	case <-firstDone:
	case <-time.After(2 * time.Second):
		t.Fatal("first ticker goroutine leaked when replaced by repeated opt_in=true")
	}
	h.srv.updateTickerMu.Lock()
	secondDone := h.srv.updateTickerDone
	h.srv.updateTickerMu.Unlock()

	// Turn it back off: ticker stops and goroutine exits immediately.
	code, _ = h.reqJSON("PUT", "/api/updates/prefs", map[string]any{"opt_in": false})
	if code != http.StatusOK {
		t.Fatalf("PUT prefs off = %d", code)
	}
	select {
	case <-secondDone:
	case <-time.After(2 * time.Second):
		t.Fatal("ticker goroutine leaked when opt_in toggled true -> false")
	}
	h.srv.updateTickerMu.Lock()
	nilTicker := h.srv.updateTicker == nil
	h.srv.updateTickerMu.Unlock()
	if !nilTicker {
		t.Fatal("ticker must stop when opt_in turns off")
	}
	if h.srv.loadUpdatesPrefs().OptIn {
		t.Fatal("opt_in must persist as false")
	}
	// Missing opt_in is a 400.
	code, _ = h.reqJSON("PUT", "/api/updates/prefs", map[string]any{})
	if code != http.StatusBadRequest {
		t.Fatalf("PUT prefs without opt_in = %d, want 400", code)
	}
}

// --- BLOCKING #1: Redirect bypass to off-allowlist host or http:// downgrade blocked -----

func TestUpdateRedirectBlocked(t *testing.T) {
	// 1. 302 redirect to an off-allowlist host is blocked in downloadUpdateAsset.
	m := newUpdateMockServer(t, nil)
	m.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://evil.example.com/payload.tar.gz", http.StatusFound)
	})
	h := newUpdatesTestServer(t, m)
	if _, err := h.srv.downloadUpdateAsset(context.Background(), m.srv.URL+"/dl/asset.tar.gz"); err == nil || !strings.Contains(err.Error(), "redirect blocked") {
		t.Fatalf("expected off-allowlist redirect to be blocked, got err=%v", err)
	}
	// Off-allowlist redirect during fetchLatestRelease is also blocked.
	if _, err := h.srv.fetchLatestRelease(context.Background()); err == nil || !strings.Contains(err.Error(), "redirect blocked") {
		t.Fatalf("expected metadata redirect to be blocked, got err=%v", err)
	}

	// 2. 302 redirect from HTTPS mock to an http:// downgrade is blocked.
	var tlsURL string
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downgrade := strings.Replace(tlsURL, "https://", "http://", 1) + "/downgraded"
		http.Redirect(w, r, downgrade, http.StatusFound)
	}))
	t.Cleanup(tlsSrv.Close)
	tlsURL = tlsSrv.URL

	hTLS := newTestServerWith(t, func(cfg *Config) {
		cfg.InferenceURL = "http://127.0.0.1:9"
	})
	hTLS.srv.updateBaseURL = tlsSrv.URL
	hTLS.srv.updateClient = tlsSrv.Client()
	hTLS.srv.updateInDockerFn = func() bool { return false }

	if _, err := hTLS.srv.downloadUpdateAsset(context.Background(), tlsSrv.URL+"/dl/asset.tar.gz"); err == nil || !strings.Contains(err.Error(), "redirect blocked") {
		t.Fatalf("expected http:// downgrade redirect to be blocked, got err=%v", err)
	}
}

// --- (b) + BLOCKING #4: busy server (sessions, holds, multi-thread queue) returns 409 ---

func TestUpdateApplyRejectsWhenBusy(t *testing.T) {
	assetName, checksumName := literalPlatformAssetForTag(t, "v0.1.1")
	m := newUpdateMockServer(t, nil)
	h := newUpdatesTestServer(t, m)

	seedCachedRelease(t, h, &updateReleaseInfo{
		Version: "v0.1.1", AssetName: assetName, ChecksumName: checksumName,
		DownloadURL: m.srv.URL + "/dl/" + assetName, ChecksumURL: m.srv.URL + "/dl/" + checksumName,
	})

	// Idle server first: the idle gate must pass — apply proceeds to the
	// download step, which 503s on the empty mock (proving no 409).
	code, _ := h.reqJSON("POST", "/api/updates/apply", nil)
	if code == http.StatusConflict {
		t.Fatalf("idle apply must not 409, got 409")
	}

	// 1. Active session -> 409.
	pid := str(h.openProject(newCommittedRepo(t), nil), "id")
	th := h.createThread(pid, map[string]any{"title": "busy"})
	cid := str(th, "id")
	ses, err := h.srv.store.CreateSession(storepkg.Session{ThreadID: cid, Status: "running", Task: "busy"})
	if err != nil {
		t.Fatal(err)
	}
	code, body := h.reqJSON("POST", "/api/updates/apply", nil)
	if code != http.StatusConflict {
		t.Fatalf("apply with active session = %d, want 409 (%v)", code, body)
	}

	// Finish session, then add a pending approval hold -> 409.
	ses.Status = "finished"
	if err := h.srv.store.UpdateSession(ses); err != nil {
		t.Fatal(err)
	}
	dec, err := h.srv.store.RegisterDecision(storepkg.DecisionRecord{
		ThreadID: cid, SessionID: ses.ID, Mode: "enforce", Tool: "bash", Tier: "approve", Reason: "hold",
	})
	if err != nil {
		t.Fatal(err)
	}
	code, body = h.reqJSON("POST", "/api/updates/apply", nil)
	if code != http.StatusConflict {
		t.Fatalf("apply with pending hold = %d, want 409 (%v)", code, body)
	}
	if !strings.Contains(fmt.Sprint(body), "hold") {
		t.Fatalf("conflict reason must mention hold: %v", body)
	}

	// Resolve hold, then queue messages across two threads -> 409 summing both threads.
	if _, err := h.srv.store.ExpireDecision(dec.ID); err != nil {
		t.Fatal(err)
	}
	th2 := h.createThread(pid, map[string]any{"title": "queued-2"})
	cid2 := str(th2, "id")
	if _, err := h.srv.store.EnqueueMessage(cid, "msg1", storepkg.QueueModeQueue); err != nil {
		t.Fatal(err)
	}
	if _, err := h.srv.store.EnqueueMessage(cid2, "msg2", storepkg.QueueModeQueue); err != nil {
		t.Fatal(err)
	}
	if _, err := h.srv.store.EnqueueMessage(cid2, "msg3", storepkg.QueueModeQueue); err != nil {
		t.Fatal(err)
	}
	code, body = h.reqJSON("POST", "/api/updates/apply", nil)
	if code != http.StatusConflict {
		t.Fatalf("apply with queued messages = %d, want 409 (%v)", code, body)
	}
	if !strings.Contains(fmt.Sprint(body), "3 pending queued message(s)") {
		t.Fatalf("conflict reason must sum queued messages across all threads (want 3): %v", body)
	}
}

// --- BLOCKING #4: standalone-thread loop + post-download TOCTOU -------------------------

func TestUpdateApplyRejectsWhenLoopRunning(t *testing.T) {
	assetName, checksumName := literalPlatformAssetForTag(t, "v0.1.1")
	m := newUpdateMockServer(t, nil)
	h := newUpdatesTestServer(t, m)
	seedCachedRelease(t, h, &updateReleaseInfo{
		Version: "v0.1.1", AssetName: assetName, ChecksumName: checksumName,
		DownloadURL: m.srv.URL + "/dl/" + assetName, ChecksumURL: m.srv.URL + "/dl/" + checksumName,
	})

	// Test with a standalone Chat thread (ChatScratchProjectID, NOT in ListProjects!).
	if _, err := h.srv.store.EnsureChatScratchProject(filepath.Join(h.srv.dataDir, "chat")); err != nil {
		t.Fatal(err)
	}
	chatThread, err := h.srv.store.CreateThread(storepkg.Thread{
		ProjectID: storepkg.ChatScratchProjectID,
		Title:     "standalone chat loop",
		Kind:      storepkg.ThreadKindChat,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.srv.loopsEngine = loops.NewEngine(loops.Hooks{
		RunCheck: func(ctx context.Context, threadID, command string) (loops.CheckResult, error) {
			<-ctx.Done()
			return loops.CheckResult{}, ctx.Err()
		},
		RunTurn: func(ctx context.Context, threadID, prompt string) (loops.TurnResult, error) {
			<-ctx.Done()
			return loops.TurnResult{}, ctx.Err()
		},
	})
	spec := loops.NewSpec(chatThread.ID, loops.KindVerifyUntilGreen)
	spec.VerifyCommand = "true"
	loopCtx, loopCancel := context.WithCancel(context.Background())
	if _, err := h.srv.loopsEngine.Start(loopCtx, spec); err != nil {
		t.Fatalf("start loop: %v", err)
	}
	t.Cleanup(func() {
		loopCancel()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		_ = h.srv.loopsEngine.Shutdown(shutdownCtx)
	})
	st, ok := h.srv.loopsEngine.ActiveForThread(chatThread.ID)
	if !ok || loopTerminal(st.Status) {
		t.Fatalf("expected active loop on standalone chat thread, got ok=%v status=%q", ok, st.Status)
	}
	code, body := h.reqJSON("POST", "/api/updates/apply", nil)
	if code != http.StatusConflict {
		t.Fatalf("apply with standalone-thread running loop = %d, want 409 (%v)", code, body)
	}
	if !strings.Contains(fmt.Sprint(body), "loop") {
		t.Fatalf("conflict reason must mention the loop: %v", body)
	}
}

func TestUpdateApplyPostDownloadTOCTOU(t *testing.T) {
	assetName, checksumName := literalPlatformAssetForTag(t, "v0.1.1")
	tarGz, checksums := makeVerifiedTarball(t, assetName, fakeWorkbenchBinary(t), false)

	var h *testServer
	var sesCreated sync.Once
	m := newUpdateMockServer(t, nil)
	m.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dl/" + assetName:
			// Simulate work starting mid-download after the pre-download idle check passed.
			sesCreated.Do(func() {
				pid := str(h.openProject(newCommittedRepo(t), nil), "id")
				cid := str(h.createThread(pid, map[string]any{"title": "toctou"}), "id")
				if _, err := h.srv.store.CreateSession(storepkg.Session{ThreadID: cid, Status: "running", Task: "toctou"}); err != nil {
					t.Errorf("CreateSession: %v", err)
				}
			})
			_, _ = w.Write(tarGz)
		case "/dl/" + checksumName:
			_, _ = w.Write([]byte(checksums))
		default:
			http.NotFound(w, r)
		}
	})
	h = newUpdatesTestServer(t, m)
	seedCachedRelease(t, h, &updateReleaseInfo{
		Version: "v0.1.1", AssetName: assetName, ChecksumName: checksumName,
		DownloadURL: m.srv.URL + "/dl/" + assetName, ChecksumURL: m.srv.URL + "/dl/" + checksumName,
	})
	fakeExe := filepath.Join(h.srv.dataDir, "workbench-server")
	if err := os.WriteFile(fakeExe, []byte("ORIGINAL"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.srv.updateExePath = fakeExe

	code, body := h.reqJSON("POST", "/api/updates/apply", nil)
	if code != http.StatusConflict {
		t.Fatalf("post-download TOCTOU apply = %d, want 409 (%v)", code, body)
	}
	raw, _ := os.ReadFile(fakeExe)
	if string(raw) != "ORIGINAL" {
		t.Fatalf("binary must remain untouched on post-download TOCTOU conflict: %q", raw)
	}
}

// --- BLOCKING #6: concurrent apply guard -------------------------------------------------

func TestUpdateApplyConcurrentGuard(t *testing.T) {
	assetName, checksumName := literalPlatformAssetForTag(t, "v0.1.1")
	inFlight := make(chan struct{})
	releaseDownload := make(chan struct{})
	m := newUpdateMockServer(t, nil)
	m.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dl/"+assetName {
			close(inFlight)
			<-releaseDownload
		}
		http.NotFound(w, r)
	})
	h := newUpdatesTestServer(t, m)
	seedCachedRelease(t, h, &updateReleaseInfo{
		Version: "v0.1.1", AssetName: assetName, ChecksumName: checksumName,
		DownloadURL: m.srv.URL + "/dl/" + assetName, ChecksumURL: m.srv.URL + "/dl/" + checksumName,
	})

	done1 := make(chan int, 1)
	go func() {
		c, _ := h.reqJSON("POST", "/api/updates/apply", nil)
		done1 <- c
	}()
	<-inFlight

	code2, body2 := h.reqJSON("POST", "/api/updates/apply", nil)
	close(releaseDownload)
	<-done1

	if code2 != http.StatusConflict {
		t.Fatalf("concurrent apply = %d, want 409 (%v)", code2, body2)
	}
	if !strings.Contains(fmt.Sprint(body2), "already in progress") {
		t.Fatalf("unexpected concurrent conflict message: %v", body2)
	}
}

// --- (a) checksum mismatch aborts cleanly without touching the binary ----------------------

func TestUpdateApplyChecksumMismatchAborts(t *testing.T) {
	assetName, checksumName := literalPlatformAssetForTag(t, "v0.1.1")
	tarGz, checksums := makeVerifiedTarball(t, assetName, fakeWorkbenchBinary(t), true /*corrupt*/)
	m := newUpdateMockServer(t, nil)
	m.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dl/" + assetName:
			_, _ = w.Write(tarGz)
		case "/dl/" + checksumName:
			_, _ = w.Write([]byte(checksums))
		default:
			http.NotFound(w, r)
		}
	})

	h := newUpdatesTestServer(t, m)
	seedCachedRelease(t, h, &updateReleaseInfo{
		Version: "v0.1.1", AssetName: assetName, ChecksumName: checksumName,
		DownloadURL: m.srv.URL + "/dl/" + assetName, ChecksumURL: m.srv.URL + "/dl/" + checksumName,
	})

	// Fake current executable that must remain untouched.
	fakeExe := filepath.Join(h.srv.dataDir, "workbench-server")
	if err := os.WriteFile(fakeExe, []byte("ORIGINAL"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.srv.updateExePath = fakeExe

	code, body := h.reqJSON("POST", "/api/updates/apply", nil)
	if code != http.StatusInternalServerError {
		t.Fatalf("checksum mismatch apply = %d, want 500 (%v)", code, body)
	}
	if !strings.Contains(fmt.Sprint(body), "SHA-256 mismatch") {
		t.Fatalf("error must mention SHA-256 mismatch: %v", body)
	}
	// Binary untouched, no .prev backup.
	raw, err := os.ReadFile(fakeExe)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "ORIGINAL" {
		t.Fatalf("binary was modified: %q", raw)
	}
	if _, err := os.Stat(fakeExe + ".prev"); !os.IsNotExist(err) {
		t.Fatal(".prev must not exist after abort")
	}
}

// --- (c) valid tarball + matching SHA-256 -> backup (0600) + .prev + atomic swap --------

func TestUpdateApplyValidTarballSwapsBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("tarball swap test runs on unix")
	}
	assetName, checksumName := literalPlatformAssetForTag(t, "v0.1.1")
	tarGz, checksums := makeVerifiedTarball(t, assetName, fakeWorkbenchBinary(t), false)
	m := newUpdateMockServer(t, nil)
	m.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dl/" + assetName:
			_, _ = w.Write(tarGz)
		case "/dl/" + checksumName:
			_, _ = w.Write([]byte(checksums))
		default:
			http.NotFound(w, r)
		}
	})

	h := newUpdatesTestServer(t, m)
	seedCachedRelease(t, h, &updateReleaseInfo{
		Version: "v0.1.1", AssetName: assetName, ChecksumName: checksumName,
		DownloadURL: m.srv.URL + "/dl/" + assetName, ChecksumURL: m.srv.URL + "/dl/" + checksumName,
	})

	// Put fakeExe in a separate directory from dataDir to prove staging in exeDir
	// never hits cross-mount issues.
	exeDir := t.TempDir()
	fakeExe := filepath.Join(exeDir, "workbench-server")
	if err := os.WriteFile(fakeExe, []byte("ORIGINAL"), 0o755); err != nil {
		t.Fatal(err)
	}
	h.srv.updateExePath = fakeExe
	reexecCalled := false
	h.srv.updateReExec = func() { reexecCalled = true }

	code, body := h.reqJSON("POST", "/api/updates/apply", nil)
	if code != http.StatusOK {
		t.Fatalf("valid apply = %d, want 200 (%v)", code, body)
	}
	if body["ok"] != true {
		t.Fatalf("apply result = %v", body)
	}

	// SQLite backup exists under <dataDir>/backups with 0600 permissions.
	backups, err := filepath.Glob(filepath.Join(h.srv.dataDir, "backups", "*.bak"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("expected exactly one backup, got %v err=%v", backups, err)
	}
	if !strings.Contains(filepath.Base(backups[0]), "pre-v0.1.1") {
		t.Fatalf("backup name must carry the version: %q", backups[0])
	}
	bfi, err := os.Stat(backups[0])
	if err != nil {
		t.Fatal(err)
	}
	if bfi.Mode().Perm() != 0o600 {
		t.Fatalf("backup perms = %v, want 0600", bfi.Mode().Perm())
	}

	// .prev holds the old binary; the exe is now the new (fake) one.
	prev, err := os.ReadFile(fakeExe + ".prev")
	if err != nil {
		t.Fatalf(".prev missing: %v", err)
	}
	if string(prev) != "ORIGINAL" {
		t.Fatalf(".prev content = %q, want ORIGINAL", prev)
	}
	newBin, err := os.ReadFile(fakeExe)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(newBin, []byte("#!/bin/sh")) {
		t.Fatalf("binary was not replaced: %q", newBin[:min(20, len(newBin))])
	}
	if !reexecCalled {
		t.Fatal("re-exec must be scheduled after swap")
	}
	st := h.srv.currentUpdateStatus()
	if st.LastBackupPath == "" {
		t.Fatal("status must report last_backup_path after apply")
	}
}

// --- BLOCKING #5: Docker path: update_available true + can_apply false + compose cmd -----

func TestUpdateDockerPath(t *testing.T) {
	m := newUpdateMockServer(t, []ghRelease{{TagName: "v0.1.1", Draft: false}})
	h := newUpdatesTestServer(t, m)
	h.srv.updateInDockerFn = func() bool { return true }

	// Check inside Docker advertises newer release even without platform tar.gz assets.
	code, body := h.reqJSON("POST", "/api/updates/check", nil)
	if code != http.StatusOK {
		t.Fatalf("docker check = %d (%v)", code, body)
	}
	if body["in_docker"] != true {
		t.Fatalf("in_docker = %v, want true", body["in_docker"])
	}
	if body["update_available"] != true {
		t.Fatalf("update_available = %v, want true inside Docker", body["update_available"])
	}
	if body["can_apply"] != false {
		t.Fatalf("can_apply = %v, want false inside Docker", body["can_apply"])
	}
	if body["docker_command"] != "docker compose pull && docker compose up -d" {
		t.Fatalf("docker_command = %v", body["docker_command"])
	}

	// Status matches too.
	code, body = h.reqJSON("GET", "/api/updates/status", nil)
	if code != http.StatusOK || body["update_available"] != true || body["can_apply"] != false {
		t.Fatalf("docker status = %d %v", code, body)
	}

	// Apply refuses with the compose command.
	code, body = h.reqJSON("POST", "/api/updates/apply", nil)
	if code != http.StatusOK || body["docker"] != true || body["docker_command"] != "docker compose pull && docker compose up -d" {
		t.Fatalf("docker apply = %d %v", code, body)
	}
}

// --- URL allowlist ----------------------------------------------------------------------------

func TestUpdateURLAllowlist(t *testing.T) {
	s := &Server{}
	ok := []string{
		"https://github.com/o/r/releases/download/v1/f.tar.gz",
		"https://api.github.com/repos/o/r/releases/1",
		"https://objects.githubusercontent.com/asset?sig=1",
		"https://release-assets.githubusercontent.com/asset",
	}
	for _, u := range ok {
		if err := s.validateUpdateAssetURL(u); err != nil {
			t.Errorf("allowed URL %q rejected: %v", u, err)
		}
	}
	bad := []string{
		"http://github.com/o/r/f.tar.gz", // not https
		"https://evil.com/f.tar.gz",      // wrong host
		"https://github.com.evil.com/f",  // suffix trick
		"https://user:pw@github.com/f",   // userinfo
	}
	for _, u := range bad {
		if err := s.validateUpdateAssetURL(u); err == nil {
			t.Errorf("disallowed URL %q accepted", u)
		}
	}
	// Injected mock server URL is allowed via the test seam, and enforces scheme/port.
	s.updateBaseURL = "https://127.0.0.1:12345"
	if err := s.validateUpdateAssetURL("https://127.0.0.1:12345/dl/x"); err != nil {
		t.Errorf("injected mock URL rejected: %v", err)
	}
	if err := s.validateUpdateAssetURL("http://127.0.0.1:12345/dl/x"); err == nil {
		t.Error("mock seam must reject http:// downgrade when base is https://")
	}
	if err := s.validateUpdateAssetURL("https://elsewhere.com:12345/x"); err == nil {
		t.Error("mock seam must still reject other hosts")
	}
}

// --- verifyUpdateChecksum unit ----------------------------------------------------------------

func TestVerifyUpdateChecksum(t *testing.T) {
	data := []byte("hello world\n")
	sum := sha256.Sum256(data)
	hexStr := hex.EncodeToString(sum[:])
	if err := verifyUpdateChecksum(data, []byte(hexStr+"  asset.tar.gz\n"), "asset.tar.gz"); err != nil {
		t.Fatalf("valid checksum rejected: %v", err)
	}
	if err := verifyUpdateChecksum(data, []byte(strings.Repeat("0", 64)+"  asset.tar.gz\n"), "asset.tar.gz"); err == nil {
		t.Fatal("mismatch must hard-fail")
	}
	if err := verifyUpdateChecksum(data, []byte(hexStr+"  other.tar.gz\n"), "asset.tar.gz"); err == nil {
		t.Fatal("missing entry must hard-fail")
	}
}

// --- BLOCKING #9: Multi-user RBAC & strict size caps --------------------------------------

func TestUpdateRBACMultiUser(t *testing.T) {
	m := newUpdateMockServer(t, nil)
	h := muserServer(t, "test-secret-key-updates-rbac")
	h.srv.updateBaseURL = m.srv.URL
	h.srv.updateClient = m.srv.Client()
	h.srv.updateInDockerFn = func() bool { return false }

	muserSetup(t, h, "owner1", "owner-password-123")
	ownerTok, _ := login(t, h, "owner1", "owner-password-123", "")

	for _, u := range []struct{ name, role string }{
		{"admin1", "admin"},
		{"member1", "member"},
		{"viewer1", "viewer"},
	} {
		code, body := reqWithCookies(t, h, http.MethodPost, "/api/v1/users", ownerTok, map[string]any{
			"username": u.name,
			"role":     u.role,
			"password": u.name + "-password-123",
		})
		if code != http.StatusCreated {
			t.Fatalf("create %s: %d %v", u.name, code, body)
		}
	}
	adminTok, _ := login(t, h, "admin1", "admin1-password-123", "")
	memberTok, _ := login(t, h, "member1", "member1-password-123", "")
	viewerTok, _ := login(t, h, "viewer1", "viewer1-password-123", "")

	endpoints := []struct {
		method, path string
		body         any
	}{
		{http.MethodPut, "/api/updates/prefs", map[string]any{"opt_in": false}},
		{http.MethodPost, "/api/updates/check", nil},
		{http.MethodPost, "/api/updates/apply", nil},
	}
	// Member and viewer must get 403 Forbidden on every mutating update endpoint.
	for _, tc := range []struct {
		role, tok string
	}{
		{"member", memberTok},
		{"viewer", viewerTok},
	} {
		for _, ep := range endpoints {
			code, body := reqWithCookies(t, h, ep.method, ep.path, tc.tok, ep.body)
			if code != http.StatusForbidden {
				t.Errorf("%s %s %s = %d, want 403 (%v)", tc.role, ep.method, ep.path, code, body)
			}
		}
	}
	// Owner and admin are permitted (not 401/403).
	for _, tc := range []struct {
		role, tok string
	}{
		{"owner", ownerTok},
		{"admin", adminTok},
	} {
		code, body := reqWithCookies(t, h, http.MethodPut, "/api/updates/prefs", tc.tok, map[string]any{"opt_in": false})
		if code != http.StatusOK {
			t.Errorf("%s PUT /api/updates/prefs = %d, want 200 (%v)", tc.role, code, body)
		}
		code, body = reqWithCookies(t, h, http.MethodPost, "/api/updates/check", tc.tok, nil)
		if code != http.StatusOK {
			t.Errorf("%s POST /api/updates/check = %d, want 200 (%v)", tc.role, code, body)
		}
		code, _ = reqWithCookies(t, h, http.MethodPost, "/api/updates/apply", tc.tok, nil)
		if code == http.StatusForbidden || code == http.StatusUnauthorized {
			t.Errorf("%s POST /api/updates/apply rejected with %d", tc.role, code)
		}
	}
}

func TestReadBoundedAndMSIApply(t *testing.T) {
	if _, err := readBounded(strings.NewReader("12345"), 5); err != nil {
		t.Fatalf("exact limit failed: %v", err)
	}
	if _, err := readBounded(strings.NewReader("123456"), 5); err == nil || !strings.Contains(err.Error(), "response exceeds maximum allowed size") {
		t.Fatalf("over-limit error = %v, want 'response exceeds maximum allowed size'", err)
	}

	h := newUpdatesTestServer(t, newUpdateMockServer(t, nil))
	if _, err := h.srv.applyMSIUpdate(&updateReleaseInfo{Version: "v0.1.1-alpha", AssetName: "../evil.msi"}, []byte("x")); err == nil {
		t.Fatal("path traversal asset name must be rejected")
	}
	if _, err := h.srv.applyMSIUpdate(&updateReleaseInfo{Version: "v0.1.1-alpha", AssetName: `bad"name.msi`}, []byte("x")); err == nil {
		t.Fatal("quoted asset name must be rejected")
	}
	res, err := h.srv.applyMSIUpdate(&updateReleaseInfo{
		Version:   "v0.1.1-alpha",
		AssetName: "Hirdforge-Workbench-v0.1.1-alpha-x64.msi",
	}, []byte("msi-bytes"))
	if err != nil {
		t.Fatalf("valid applyMSIUpdate: %v", err)
	}
	cmdStr := fmt.Sprint(res["msiexec_command"])
	stagedStr := fmt.Sprint(res["staged_msi"])
	wantCmd := fmt.Sprintf("msiexec /i \"%s\" /passive", stagedStr)
	if cmdStr != wantCmd {
		t.Fatalf("msiexec_command = %q, want %q", cmdStr, wantCmd)
	}
}
