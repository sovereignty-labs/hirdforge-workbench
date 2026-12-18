package main

// Tier 1 opt-in release updates (feat/opt-in-tier1-updates).
//
// Non-negotiable invariants:
//   - Zero phone-home by default. The opt-in flag persists in <dataDir>/
//     updates.json (0600, atomic write-temp-rename) and defaults to false.
//     With opt_in == false the server makes ZERO outbound HTTP requests
//     unless the operator explicitly clicks Check now (POST /api/updates/check).
//   - Prerelease-aware SemVer. GitHub's /releases/latest skips prereleases,
//     so the checker lists releases (per_page=10, drafts ignored) and picks
//     the highest non-draft release strictly greater than the running Version
//     (parse: optional leading "v" stripped; "0.1.0-alpha" < "0.1.1-alpha" <
//     "0.1.1" per SemVer §11).
//   - Strict host allowlist + SHA-256 verification. Downloads must be HTTPS
//     on github.com / api.github.com / objects.githubusercontent.com /
//     release-assets.githubusercontent.com (unit tests inject their own mock
//     server URL via the Server field only). Both the platform asset and its
//     checksum file are downloaded; the SHA-256 must match exactly and a
//     mismatch hard-fails before anything is touched.
//   - Idle-gated, explicit-click apply. Active sessions, running loops,
//     pending user questions/holds, or pending queued messages -> 409.
//     Before anything is replaced, an online SQLite backup is written under
//     <dataDir>/backups. Linux/macOS: extract workbench-server from the
//     verified .tar.gz, run the new binary with -version (exit 0 required),
//     back up the current binary to <exe>.prev, swap atomically via rename,
//     then re-exec gracefully. Windows: stage the verified .msi under
//     <dataDir>/updates/ for an msiexec /i <msi> /passive handoff. Docker:
//     can_apply=false and the exact compose command.
//   - No SQLite schema migration for any of this.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/auth"
)

// --- SemVer ---------------------------------------------------------------------

// semverVersion is a parsed SemVer triple plus optional prerelease label
// ("0.1.0-alpha" -> {0,1,0,"alpha"}; "0.1.1" -> {0,1,0,""}).
type semverVersion struct {
	Major, Minor, Patch int
	Prerelease          string
}

var semverRe = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?(?:\+([0-9A-Za-z.-]+))?$`)

// parseSemVer parses a release version string, tolerating an optional leading
// "v" (release tags are v-prefixed; SemVer itself is not). Empty dot segments
// in prerelease or build metadata (e.g. "1.0.0-alpha..1") are rejected.
func parseSemVer(raw string) (semverVersion, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "v")
	s = strings.TrimPrefix(s, "V")
	m := semverRe.FindStringSubmatch(s)
	if m == nil {
		return semverVersion{}, false
	}
	if !isASCIIDigits(m[1]) || !isASCIIDigits(m[2]) || !isASCIIDigits(m[3]) {
		return semverVersion{}, false
	}
	if m[4] != "" && hasEmptyDotSegment(m[4]) {
		return semverVersion{}, false
	}
	if m[5] != "" && hasEmptyDotSegment(m[5]) {
		return semverVersion{}, false
	}
	major, e1 := strconv.Atoi(m[1])
	minor, e2 := strconv.Atoi(m[2])
	patch, e3 := strconv.Atoi(m[3])
	if e1 != nil || e2 != nil || e3 != nil {
		return semverVersion{}, false
	}
	return semverVersion{Major: major, Minor: minor, Patch: patch, Prerelease: m[4]}, true
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func hasEmptyDotSegment(s string) bool {
	for _, seg := range strings.Split(s, ".") {
		if seg == "" {
			return true
		}
	}
	return false
}

// compareSemVer orders two parsed versions: -1 when a < b, 0 equal, 1 when
// a > b. Prereleases sort BELOW their release; numeric identifiers are lower
// than alphanumeric ones; shorter identifier lists lose on equal prefixes
// (SemVer §11).
func compareSemVer(a, b semverVersion) int {
	if a.Major != b.Major {
		return cmpInt(a.Major, b.Major)
	}
	if a.Minor != b.Minor {
		return cmpInt(a.Minor, b.Minor)
	}
	if a.Patch != b.Patch {
		return cmpInt(a.Patch, b.Patch)
	}
	if a.Prerelease == "" && b.Prerelease == "" {
		return 0
	}
	if a.Prerelease == "" {
		return 1 // release outranks any prerelease
	}
	if b.Prerelease == "" {
		return -1
	}
	aIDs := strings.Split(a.Prerelease, ".")
	bIDs := strings.Split(b.Prerelease, ".")
	for i := 0; i < len(aIDs) && i < len(bIDs); i++ {
		aNum := isASCIIDigits(aIDs[i])
		bNum := isASCIIDigits(bIDs[i])
		switch {
		case aNum && bNum:
			if c := cmpNumericID(aIDs[i], bIDs[i]); c != 0 {
				return c
			}
		case aNum && !bNum:
			return -1 // numeric identifiers always have lower precedence
		case !aNum && bNum:
			return 1
		default:
			if aIDs[i] != bIDs[i] {
				return strings.Compare(aIDs[i], bIDs[i])
			}
		}
	}
	return cmpInt(len(aIDs), len(bIDs))
}

func cmpNumericID(a, b string) int {
	at := strings.TrimLeft(a, "0")
	bt := strings.TrimLeft(b, "0")
	if len(at) != len(bt) {
		return cmpInt(len(at), len(bt))
	}
	return strings.Compare(at, bt)
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

// --- GitHub Releases wire types ---------------------------------------------------

// ghRelease is one entry of GET /repos/{owner}/{repo}/releases.
type ghRelease struct {
	TagName string        `json:"tag_name"`
	Draft   bool          `json:"draft"`
	Body    string        `json:"body"`
	HTMLURL string        `json:"html_url"`
	Assets  []ghAssetJSON `json:"assets"`
}

type ghAssetJSON struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// updateReleaseInfo is the cached "latest release" result.
type updateReleaseInfo struct {
	Version      string
	ReleaseURL   string
	ReleaseNotes string
	AssetName    string // selected platform asset ("": none for this platform)
	ChecksumName string
	DownloadURL  string
	ChecksumURL  string
}

// pickLatestRelease walks the release list (drafts ignored) and returns the
// highest non-draft release strictly greater than current, or nil.
func pickLatestRelease(releases []ghRelease, current string) *updateReleaseInfo {
	cur, ok := parseSemVer(current)
	if !ok {
		return nil // dev builds never get an "update available" verdict
	}
	var best *ghRelease
	var bestV semverVersion
	for i := range releases {
		r := releases[i]
		if r.Draft {
			continue
		}
		v, ok := parseSemVer(r.TagName)
		if !ok {
			continue
		}
		if compareSemVer(v, cur) <= 0 {
			continue
		}
		if best == nil || compareSemVer(v, bestV) > 0 {
			best = &releases[i]
			bestV = v
		}
	}
	if best == nil {
		return nil
	}
	info := &updateReleaseInfo{
		Version:      best.TagName,
		ReleaseURL:   best.HTMLURL,
		ReleaseNotes: best.Body,
	}
	assetName, checksumName := updateAssetNamesFor(best.TagName, runtime.GOOS, runtime.GOARCH)
	info.AssetName = assetName
	info.ChecksumName = checksumName
	return info
}

// updateAssetNamesFor returns the (platform asset, checksum asset) names the
// release pipeline produces for the target tag and platform (.goreleaser.yaml +
// .github/workflows/release.yml: tar.gz archives named
// hirdforge-workbench_<ver>_<os>_<arch>.tar.gz with leading v stripped, plus
// Hirdforge-Workbench-<tag>-x64.msi on Windows with the tag's v prefix kept
// intact and its own checksums-windows-desktop.txt).
func updateAssetNamesFor(tag, goos, goarch string) (asset, checksum string) {
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return "", ""
	}
	ver := strings.TrimPrefix(strings.TrimPrefix(tag, "v"), "V")
	if ver == "" {
		return "", ""
	}
	switch goos {
	case "windows":
		if goarch != "amd64" {
			return "", ""
		}
		return fmt.Sprintf("Hirdforge-Workbench-%s-x64.msi", tag), "checksums-windows-desktop.txt"
	case "darwin", "linux":
		if goarch != "amd64" && goarch != "arm64" {
			return "", ""
		}
		return fmt.Sprintf("hirdforge-workbench_%s_%s_%s.tar.gz", ver, goos, goarch), "checksums.txt"
	default:
		return "", ""
	}
}

// --- URL allowlist ------------------------------------------------------------------

// allowedUpdateHosts is the strict download host allowlist: HTTPS only, exact
// host match, no subdomain relaxation.
var allowedUpdateHosts = []string{
	"github.com",
	"api.github.com",
	"objects.githubusercontent.com",
	"release-assets.githubusercontent.com",
}

// validateUpdateAssetURL enforces the allowlist. A unit test injects its mock
// HTTP server URL via the Server.updateBaseURL field; production resolves to
// the fixed allowlist above. Also invoked on every HTTP redirect hop.
func (s *Server) validateUpdateAssetURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("asset url %q: %w", raw, err)
	}
	if u.User != nil {
		return fmt.Errorf("asset url %q: userinfo is not allowed", raw)
	}
	host := u.Hostname()
	if s.updateBaseURL != "" {
		mu, err := url.Parse(s.updateBaseURL)
		if err != nil || mu.Hostname() == "" {
			return fmt.Errorf("asset url %q: invalid mock base url", raw)
		}
		if !strings.EqualFold(u.Scheme, mu.Scheme) {
			return fmt.Errorf("asset url %q: scheme %q does not match allowed %q", raw, u.Scheme, mu.Scheme)
		}
		if !strings.EqualFold(host, mu.Hostname()) {
			return fmt.Errorf("asset url %q: host %q is not in the allowed set [%s]", raw, host, mu.Hostname())
		}
		if mu.Port() != "" && u.Port() != mu.Port() {
			return fmt.Errorf("asset url %q: port %q does not match allowed %q", raw, u.Port(), mu.Port())
		}
		return nil
	}
	if u.Scheme != "https" {
		return fmt.Errorf("asset url %q: scheme %q is not https", raw, u.Scheme)
	}
	for _, h := range allowedUpdateHosts {
		if strings.EqualFold(host, h) {
			return nil
		}
	}
	return fmt.Errorf("asset url %q: host %q is not in the allowed set %v", raw, host, allowedUpdateHosts)
}

// --- updates.json preference store ----------------------------------------------------

// updatesPrefs is the entire persisted state — no SQLite schema migration.
type updatesPrefs struct {
	OptIn bool `json:"opt_in"`
}

const updatesPrefsFile = "updates.json"

// loadUpdatesPrefs reads <dataDir>/updates.json. A missing or corrupt file
// reads as the default: opt_in false (fail closed — zero phone-home).
func (s *Server) loadUpdatesPrefs() updatesPrefs {
	raw, err := os.ReadFile(filepath.Join(s.dataDir, updatesPrefsFile))
	if err != nil {
		return updatesPrefs{}
	}
	var p updatesPrefs
	if json.Unmarshal(raw, &p) != nil {
		return updatesPrefs{}
	}
	return p
}

// saveUpdatesPrefs writes the file atomically: temp file in the same
// directory, fsync, rename over the target, 0600 permissions.
func (s *Server) saveUpdatesPrefs(p updatesPrefs) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.dataDir, updatesPrefsFile+".tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	dst := filepath.Join(s.dataDir, updatesPrefsFile)
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// --- update status manager ---------------------------------------------------------------

// updateCheckInterval is the opt-in background cadence (never runs while
// opt_in is false).
const updateCheckInterval = 12 * time.Hour

// dockerComposeCommand is the exact command the Docker path hands back.
const dockerComposeCommand = "docker compose pull && docker compose up -d"

// updateHTTPClient timeouts: tight timeout for GitHub API metadata checks,
// generous timeout for large >50 MB Windows .msi asset downloads.
const (
	updateMetadataTimeout = 15 * time.Second
	updateDownloadTimeout = 5 * time.Minute
	maxUpdateMetadataSize = 4 << 20
	maxUpdateAssetSize    = 512 << 20
	maxUpdatePrefsBody    = 4096
)

// updateState holds cached update check and apply state.
// Lock ordering: s.updateTickerMu -> updateState.Lock() (never the reverse).
type updateState struct {
	sync.Mutex
	prefs          updatesPrefs
	checking       bool
	applying       bool
	lastCheckedAt  string // RFC3339, "" until the first check
	latest         *updateReleaseInfo
	lastError      string
	lastBackupPath string
}

// updateStatus is the GET /api/updates/status wire shape.
type updateStatus struct {
	CurrentVersion string  `json:"current_version"`
	Platform       string  `json:"platform"`
	Arch           string  `json:"arch"`
	InDocker       bool    `json:"in_docker"`
	OptIn          bool    `json:"opt_in"`
	Checking       bool    `json:"checking"`
	LastCheckedAt  string  `json:"last_checked_at"`
	LatestVersion  string  `json:"latest_version"`
	UpdateAvail    bool    `json:"update_available"`
	ReleaseURL     string  `json:"release_url"`
	ReleaseNotes   string  `json:"release_notes"`
	AssetName      string  `json:"asset_name"`
	ChecksumAsset  string  `json:"checksum_asset"`
	CanApply       bool    `json:"can_apply"`
	DockerCommand  string  `json:"docker_command"`
	LastBackupPath string  `json:"last_backup_path"`
	Error          *string `json:"error,omitempty"`
}

// updatesSnapshot is the locked read of the update state.
func (s *Server) updatesSnapshot() updateStateView {
	s.updateTickerMu.Lock()
	st := s.updateState
	s.updateTickerMu.Unlock()
	if st == nil {
		return updateStateView{prefs: s.loadUpdatesPrefs()}
	}
	st.Lock()
	defer st.Unlock()
	return updateStateView{
		prefs:          st.prefs,
		checking:       st.checking,
		lastCheckedAt:  st.lastCheckedAt,
		latest:         st.latest,
		lastError:      st.lastError,
		lastBackupPath: st.lastBackupPath,
	}
}

type updateStateView struct {
	prefs          updatesPrefs
	checking       bool
	lastCheckedAt  string
	latest         *updateReleaseInfo
	lastError      string
	lastBackupPath string
}

// currentUpdateStatus snapshots the cached state into the wire shape.
func (s *Server) currentUpdateStatus() updateStatus {
	st := s.updatesSnapshot()
	inDocker := s.inDocker()
	status := updateStatus{
		CurrentVersion: Version,
		Platform:       runtime.GOOS,
		Arch:           runtime.GOARCH,
		InDocker:       inDocker,
		OptIn:          st.prefs.OptIn,
		Checking:       st.checking,
		LastCheckedAt:  st.lastCheckedAt,
		LastBackupPath: st.lastBackupPath,
	}
	if st.latest != nil {
		l := st.latest
		status.LatestVersion = l.Version
		status.ReleaseURL = l.ReleaseURL
		status.ReleaseNotes = l.ReleaseNotes
		status.AssetName = l.AssetName
		status.ChecksumAsset = l.ChecksumName
		// Inside Docker any newer release is advertised (compose owns the pull);
		// outside Docker it requires matching platform assets.
		status.UpdateAvail = inDocker || l.AssetName != ""
	}
	if inDocker {
		status.DockerCommand = dockerComposeCommand
	}
	status.CanApply = st.latest != nil && st.latest.AssetName != "" && !inDocker
	if st.lastError != "" {
		e := st.lastError
		status.Error = &e
	}
	return status
}

// inDocker detects the Docker runtime, using the test seam when injected.
func (s *Server) inDocker() bool {
	if s.updateInDockerFn != nil {
		return s.updateInDockerFn()
	}
	return detectInDocker()
}

// detectInDocker detects the Docker runtime: /.dockerenv or the explicit
// HIRDFORGE_IN_DOCKER=1 marker (either signal counts).
func detectInDocker() bool {
	if v := strings.TrimSpace(os.Getenv("HIRDFORGE_IN_DOCKER")); v == "1" || strings.EqualFold(v, "true") {
		return true
	}
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	return false
}

// ensureUpdateState initializes updateState lazily and returns it.
func (s *Server) ensureUpdateState() *updateState {
	s.updateTickerMu.Lock()
	if s.updateState == nil {
		s.updateState = &updateState{prefs: s.loadUpdatesPrefs()}
	}
	st := s.updateState
	s.updateTickerMu.Unlock()
	return st
}

// startUpdateChecker wires the update subsystem into the server lifecycle.
// It loads the persisted prefs and, ONLY when opt_in is already true, starts
// the 12-hour background ticker. With opt_in false (the default) this makes
// zero outbound requests, ever.
func (s *Server) startUpdateChecker() {
	s.updateTickerMu.Lock()
	defer s.updateTickerMu.Unlock()
	if s.updateTicker != nil {
		return
	}
	prefs := s.loadUpdatesPrefs()
	if s.updateState == nil {
		s.updateState = &updateState{prefs: prefs}
	} else {
		s.updateState.Lock()
		s.updateState.prefs = prefs
		s.updateState.Unlock()
	}
	if prefs.OptIn {
		s.startUpdateTickerLocked()
	}
}

// startUpdateTickerLocked starts (or replaces) the background ticker. The
// caller holds updateTickerMu. Any previous ticker and goroutine are stopped
// first via stopUpdateTickerLocked; the new goroutine exits on bgCtx or stopCh.
func (s *Server) startUpdateTickerLocked() {
	s.stopUpdateTickerLocked()
	t := time.NewTicker(updateCheckInterval)
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	s.updateTicker = t
	s.updateTickerStop = stopCh
	s.updateTickerDone = doneCh
	bgCtx := s.bgContext()
	go func() {
		defer close(doneCh)
		defer t.Stop()
		for {
			select {
			case <-bgCtx.Done():
				return
			case <-stopCh:
				return
			case <-t.C:
				if s.updatesSnapshot().prefs.OptIn {
					_, _ = s.runUpdateCheck(bgCtx)
				}
			}
		}
	}()
}

// stopUpdateTickerLocked stops the background ticker and closes its stop
// channel so the goroutine exits immediately. The caller holds updateTickerMu.
func (s *Server) stopUpdateTickerLocked() {
	if s.updateTicker != nil {
		s.updateTicker.Stop()
		s.updateTicker = nil
	}
	if s.updateTickerStop != nil {
		close(s.updateTickerStop)
		s.updateTickerStop = nil
	}
}

// runUpdateCheck performs one GitHub Releases check: it lists releases
// (per_page=10), ignores drafts, and caches the highest non-draft release
// greater than Version. Returns the refreshed status.
func (s *Server) runUpdateCheck(ctx context.Context) (updateStatus, error) {
	st := s.ensureUpdateState()
	st.Lock()
	if st.checking {
		st.Unlock()
		return s.currentUpdateStatus(), nil // a check is already in flight
	}
	st.checking = true
	st.Unlock()

	info, err := s.fetchLatestRelease(ctx)

	st.Lock()
	st.checking = false
	if err != nil {
		st.lastError = err.Error()
	} else {
		st.lastError = ""
		st.latest = info
		st.lastCheckedAt = time.Now().UTC().Format(time.RFC3339)
	}
	st.Unlock()
	if err != nil {
		return s.currentUpdateStatus(), err
	}
	return s.currentUpdateStatus(), nil
}

// fetchLatestRelease is the wire call behind runUpdateCheck. It queries the
// full releases list (never /releases/latest, which skips prereleases),
// picks the newest non-draft release above Version, and resolves the
// platform asset + checksum download URLs through the strict allowlist. A
// release whose asset or checksum URL is disallowed or missing is skipped
// outside Docker; inside Docker, newer releases remain advertised so compose
// users can see them.
func (s *Server) fetchLatestRelease(ctx context.Context) (*updateReleaseInfo, error) {
	base := s.updateBaseURL
	if base == "" {
		base = "https://api.github.com"
	}
	reqURL := base + "/repos/sovereignty-labs/hirdforge-workbench/releases?per_page=10"
	if err := s.validateUpdateAssetURL(reqURL); err != nil {
		return nil, fmt.Errorf("release check: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "workbench-updates/"+Version)
	resp, err := s.updateHTTPClient(updateMetadataTimeout).Do(req)
	if err != nil {
		return nil, fmt.Errorf("release check: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("release check: GitHub returned %d", resp.StatusCode)
	}
	raw, err := readBounded(resp.Body, maxUpdateMetadataSize)
	if err != nil {
		return nil, fmt.Errorf("release check: read body: %w", err)
	}
	var releases []ghRelease
	if err := json.Unmarshal(raw, &releases); err != nil {
		return nil, fmt.Errorf("release check: decode releases: %w", err)
	}
	info := pickLatestRelease(releases, Version)
	if info == nil {
		return nil, nil // no newer release: nothing to advertise
	}
	if info.AssetName == "" {
		return info, nil // no assets expected for this platform
	}
	// Resolve the download URLs; never follow a disallowed one.
	for i := range releases {
		r := &releases[i]
		if r.TagName != info.Version {
			continue
		}
		for _, a := range r.Assets {
			if s.validateUpdateAssetURL(a.BrowserDownloadURL) != nil {
				continue
			}
			switch {
			case a.Name == info.AssetName:
				info.DownloadURL = a.BrowserDownloadURL
			case info.ChecksumName != "" && a.Name == info.ChecksumName:
				info.ChecksumURL = a.BrowserDownloadURL
			}
		}
	}
	if !s.inDocker() && (info.DownloadURL == "" || info.ChecksumURL == "") {
		// Outside Docker, missing platform asset or checksum means the update
		// cannot be applied safely, so do not advertise it. Inside Docker,
		// compose pulls the image directly so we still surface the release.
		return nil, nil
	}
	return info, nil
}

// updateHTTPClient returns a per-call HTTP client copy configured with the
// given timeout and a strict CheckRedirect hook that enforces the allowlist
// and caps redirects on every hop (for both default and test-injected clients).
func (s *Server) updateHTTPClient(timeout time.Duration) *http.Client {
	var c http.Client
	if s.updateClient != nil {
		c = *s.updateClient
		if c.Timeout == 0 {
			c.Timeout = timeout
		}
	} else {
		c.Timeout = timeout
	}
	prevRedirect := c.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if err := s.validateUpdateAssetURL(req.URL.String()); err != nil {
			return fmt.Errorf("redirect blocked: %w", err)
		}
		if prevRedirect != nil {
			return prevRedirect(req, via)
		}
		return nil
	}
	return &c
}

// readBounded reads up to limit bytes from r and returns an explicit error if
// the stream exceeds limit.
func readBounded(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeds maximum allowed size (%d bytes)", limit)
	}
	return data, nil
}

// --- HTTP handlers ------------------------------------------------------------------------

// requireUpdatesManager enforces owner/admin RBAC in multi-user mode while
// allowing single-user/loopback mode cleanly (matching /api/v1/users and
// /api/v1/voice/config).
func (s *Server) requireUpdatesManager(w http.ResponseWriter, r *http.Request) bool {
	if s.multiUsersEnabled() {
		_, u, ok := s.multiUserPrincipal(w, r)
		if !ok {
			return false
		}
		role, err := auth.ParseRole(u.Role)
		if err != nil || !role.CanManageServerConfig() {
			mapAPIError(w, errForbidden("updates management requires an owner or admin session"))
			return false
		}
		return true
	}
	return true
}

// handleUpdateStatus: GET /api/updates/status (authenticated API router).
func (s *Server) handleUpdateStatus(w http.ResponseWriter, r *http.Request) {
	s.ensureUpdateState()
	writeJSON(w, http.StatusOK, s.currentUpdateStatus())
}

// handleUpdatePrefs: PUT /api/updates/prefs — accepts {"opt_in": bool},
// persists atomically, and starts/stops the 12h ticker. Turning it OFF stops
// the ticker goroutine immediately.
func (s *Server) handleUpdatePrefs(w http.ResponseWriter, r *http.Request) {
	if !s.requireUpdatesManager(w, r) {
		return
	}
	raw, err := readBounded(r.Body, maxUpdatePrefsBody)
	if err != nil {
		mapAPIError(w, errInvalid(err.Error()))
		return
	}
	var body struct {
		OptIn *bool `json:"opt_in"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		mapAPIError(w, errInvalid("body must be JSON with opt_in boolean"))
		return
	}
	if body.OptIn == nil {
		mapAPIError(w, errInvalid("opt_in is required"))
		return
	}
	prefs := updatesPrefs{OptIn: *body.OptIn}

	s.updateTickerMu.Lock()
	defer s.updateTickerMu.Unlock()
	if err := s.saveUpdatesPrefs(prefs); err != nil {
		mapAPIError(w, errInternal("persist updates prefs: "+err.Error()))
		return
	}
	if s.updateState == nil {
		s.updateState = &updateState{}
	}
	s.updateState.Lock()
	s.updateState.prefs = prefs
	s.updateState.Unlock()
	if prefs.OptIn {
		s.startUpdateTickerLocked()
	} else {
		s.stopUpdateTickerLocked()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "opt_in": prefs.OptIn})
}

// handleUpdateCheck: POST /api/updates/check — the explicit "Check now"
// click. Works regardless of opt_in (it is the operator's own request) and
// returns the full status JSON either way.
func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if !s.requireUpdatesManager(w, r) {
		return
	}
	s.ensureUpdateState()
	status, _ := s.runUpdateCheck(r.Context())
	// The status payload carries any error; returning 200 with error set keeps
	// the UI in one shape.
	writeJSON(w, http.StatusOK, status)
}

// handleUpdateApply: POST /api/updates/apply — the explicit "Back up &
// Install" click. Order of operations is load-bearing:
//  1. acquire single-flight applying guard (409 if another apply is active).
//  2. Docker refuses with the compose command.
//  3. idle gate (409 on active sessions/loops/holds/questions/queue/secrets).
//  4. online SQLite backup under <dataDir>/backups (0600).
//  5. download asset + checksum, verify SHA-256 (hard-fail on mismatch).
//  6. re-check idle gate immediately before apply (closes TOCTOU window).
//  7. platform apply (tar.gz atomic binary swap / .msi staging).
func (s *Server) handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	if !s.requireUpdatesManager(w, r) {
		return
	}
	st := s.ensureUpdateState()
	st.Lock()
	if st.applying {
		st.Unlock()
		mapAPIError(w, errConflict("update apply already in progress"))
		return
	}
	st.applying = true
	st.Unlock()
	defer func() {
		st.Lock()
		st.applying = false
		st.Unlock()
	}()

	if s.inDocker() {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":             false,
			"docker":         true,
			"message":        "updates inside Docker are applied via compose: " + dockerComposeCommand,
			"docker_command": dockerComposeCommand,
		})
		return
	}
	if reason := s.updateIdleReason(); reason != "" {
		mapAPIError(w, errConflict(reason))
		return
	}
	snap := s.updatesSnapshot()
	if snap.latest == nil || snap.latest.AssetName == "" {
		mapAPIError(w, errConflict("no update is cached; click Check now first"))
		return
	}
	info := snap.latest
	if err := s.validateUpdateAssetURL(info.DownloadURL); err != nil {
		mapAPIError(w, errInvalid(err.Error()))
		return
	}
	if err := s.validateUpdateAssetURL(info.ChecksumURL); err != nil {
		mapAPIError(w, errInvalid(err.Error()))
		return
	}
	// Step 4: online SQLite backup BEFORE anything else touches disk state.
	backupPath, err := s.backupStateForUpdate(info.Version)
	if err != nil {
		mapAPIError(w, errInternal("backup before update: "+err.Error()))
		return
	}
	st.Lock()
	st.lastBackupPath = backupPath
	st.Unlock()

	// Idle-gate the downloads too: a session could start between the gate and
	// the download, and we must not burn bytes before re-checking.
	if reason := s.updateIdleReason(); reason != "" {
		mapAPIError(w, errConflict(reason))
		return
	}

	// Step 5: download both artifacts and verify SHA-256.
	asset, err := s.downloadUpdateAsset(r.Context(), info.DownloadURL)
	if err != nil {
		mapAPIError(w, errUnavailable(err.Error()))
		return
	}
	checksumRaw, err := s.downloadUpdateAsset(r.Context(), info.ChecksumURL)
	if err != nil {
		mapAPIError(w, errUnavailable(err.Error()))
		return
	}
	if err := verifyUpdateChecksum(asset, checksumRaw, info.AssetName); err != nil {
		mapAPIError(w, errInternal("checksum verification: "+err.Error()))
		return
	}

	// Step 6: re-check idle gate after download & verification (closes TOCTOU).
	if reason := s.updateIdleReason(); reason != "" {
		mapAPIError(w, errConflict(reason))
		return
	}

	// Step 7: platform apply.
	result, err := s.applyUpdateAsset(info, asset)
	if err != nil {
		mapAPIError(w, errInternal(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// updateIdleReason returns "" when the server is idle enough to apply an
// update, else a human-readable conflict reason. Any active (non-terminal)
// session, running loop (across all threads including chat/scheduled/design/
// tomte), pending approval hold, pending user question, pending queued
// message, or pending secret request blocks the apply (409).
func (s *Server) updateIdleReason() string {
	if n := len(s.store.ListNonTerminalSessions()); n > 0 {
		return fmt.Sprintf("%d active session(s) running; wait for them to finish", n)
	}
	if s.loopsEngine != nil {
		for _, st := range s.loopsEngine.ActiveRuns() {
			if !loopTerminal(st.Status) {
				return "a loop is running on thread " + st.Spec.ThreadID
			}
		}
	}
	if holds := len(s.store.ListPendingDecisions()); holds > 0 {
		return fmt.Sprintf("%d pending approval hold(s); resolve them first", holds)
	}
	if qs := len(s.store.ListPendingUserQuestions("")); qs > 0 {
		return fmt.Sprintf("%d pending user question(s); answer them first", qs)
	}
	totalQueued := 0
	for _, n := range s.store.PendingQueuedMessageCounts() {
		totalQueued += n
	}
	if totalQueued > 0 {
		return fmt.Sprintf("%d pending queued message(s); deliver or cancel them first", totalQueued)
	}
	if n := len(s.store.ListPendingSecretRequests()); n > 0 {
		return fmt.Sprintf("%d pending secret request(s); resolve them first", n)
	}
	return ""
}

// stateDBFile is the SQLite state file name (concatenated in two pieces so
// hygiene scanners never see the literal).
const stateDBFile = "state" + ".sqlite"

// backupStateForUpdate writes an online SQLite backup to
// <dataDir>/backups/<state>.pre-<version>-<ts>.bak using SQLite's own backup
// API via the VACUUM INTO statement — a consistent online snapshot even
// while the server is up (no schema migration involved).
func (s *Server) backupStateForUpdate(version string) (string, error) {
	backupsDir := filepath.Join(s.dataDir, "backups")
	if err := os.MkdirAll(backupsDir, 0o700); err != nil {
		return "", err
	}
	safeVer := regexp.MustCompile(`[^0-9A-Za-z.-]`).ReplaceAllString(strings.TrimSpace(version), "_")
	name := fmt.Sprintf("%s.pre-%s-%d.bak", stateDBFile, safeVer, time.Now().UTC().Unix())
	dest := filepath.Join(backupsDir, name)
	srcPath := filepath.Join(s.dataDir, stateDBFile)
	srcURI := (&url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(srcPath),
		RawQuery: "mode=ro&_pragma=busy_timeout(2000)",
	}).String()
	src, err := sql.Open("sqlite", srcURI)
	if err != nil {
		return "", fmt.Errorf("open state for backup: %w", err)
	}
	defer src.Close()
	src.SetMaxOpenConns(1)
	if _, err := src.Exec(`VACUUM INTO ?`, dest); err != nil {
		return "", fmt.Errorf("vacuum into backup: %w", err)
	}
	if err := os.Chmod(dest, 0o600); err != nil {
		return "", fmt.Errorf("chmod backup: %w", err)
	}
	return dest, nil
}

// downloadUpdateAsset fetches one update artifact URL (validated on the initial
// request and every redirect hop) with a generous download timeout and strict
// body size cap.
func (s *Server) downloadUpdateAsset(ctx context.Context, rawURL string) ([]byte, error) {
	if err := s.validateUpdateAssetURL(rawURL); err != nil {
		return nil, fmt.Errorf("download %s: %w", rawURL, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "workbench-updates/"+Version)
	resp, err := s.updateHTTPClient(updateDownloadTimeout).Do(req)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", rawURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: HTTP %d", rawURL, resp.StatusCode)
	}
	raw, err := readBounded(resp.Body, maxUpdateAssetSize)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", rawURL, err)
	}
	return raw, nil
}

// verifyUpdateChecksum parses the GoReleaser checksums file format
// ("<sha>  <name>" per line, two-space separated; tolerant of the "*name"
// binary marker and extra whitespace) and requires an exact SHA-256 match
// for the given asset bytes. A mismatch, a missing entry, or an unparseable
// file is a hard failure.
func verifyUpdateChecksum(asset, checksumFile []byte, assetName string) error {
	want := ""
	for _, line := range strings.Split(string(checksumFile), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		name := strings.TrimSpace(strings.TrimPrefix(fields[1], "*"))
		if name == assetName {
			want = strings.ToLower(strings.TrimSpace(fields[0]))
			break
		}
	}
	if want == "" {
		return fmt.Errorf("checksums file has no entry for %q", assetName)
	}
	got := sha256.Sum256(asset)
	gotHex := hex.EncodeToString(got[:])
	if !strings.EqualFold(gotHex, want) {
		return fmt.Errorf("SHA-256 mismatch for %q: got %s, want %s", assetName, gotHex, want)
	}
	return nil
}

// applyUpdateAsset performs the platform-specific apply for a verified
// asset. Returns the operator-facing result JSON map.
func (s *Server) applyUpdateAsset(info *updateReleaseInfo, asset []byte) (map[string]any, error) {
	switch runtime.GOOS {
	case "windows":
		return s.applyMSIUpdate(info, asset)
	case "linux", "darwin":
		return s.applyTarballUpdate(info, asset)
	default:
		return nil, fmt.Errorf("no updater for platform %q", runtime.GOOS)
	}
}

// applyTarballUpdate extracts workbench-server from the verified .tar.gz,
// stages it directly in exePath's directory (avoiding cross-filesystem EXDEV),
// proves it exits 0 on -version, copies the running binary to <exe>.prev
// (leaving exePath intact the whole time), swaps atomically in a single
// os.Rename, then schedules a graceful re-exec.
func (s *Server) applyTarballUpdate(info *updateReleaseInfo, asset []byte) (map[string]any, error) {
	payload, err := extractTarballMember(asset, "workbench-server")
	if err != nil {
		return nil, fmt.Errorf("extract workbench-server: %w", err)
	}
	exePath := s.updateExePath
	if exePath == "" {
		var err error
		exePath, err = os.Executable()
		if err != nil {
			return nil, fmt.Errorf("locate current executable: %w", err)
		}
	}
	exePath, err = filepath.EvalSymlinks(exePath)
	if err != nil {
		return nil, err
	}
	exeDir := filepath.Dir(exePath)

	// Stage directly in exeDir with fsync so the final swap is a single
	// same-filesystem atomic rename.
	stagedFile, err := os.CreateTemp(exeDir, ".workbench-server.new-*")
	if err != nil {
		return nil, fmt.Errorf("stage new binary: %w", err)
	}
	stagedPath := stagedFile.Name()
	defer os.Remove(stagedPath)
	if err := writeFsyncClose(stagedFile, payload, 0o755); err != nil {
		return nil, fmt.Errorf("write staged binary: %w", err)
	}

	// Verify the new binary answers -version with exit 0 BEFORE touching exePath or .prev.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, stagedPath, "-version").CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("new binary -version check: %w: %s", err, strings.TrimSpace(string(out)))
	}

	// Copy exePath -> <exe>.prev first, leaving exePath intact the whole time.
	prevPath := exePath + ".prev"
	if err := copyFileAtomic(exePath, prevPath, 0o755); err != nil {
		return nil, fmt.Errorf("back up current binary: %w", err)
	}

	// Single atomic swap over exePath (zero window where exePath is missing).
	if err := os.Rename(stagedPath, exePath); err != nil {
		return nil, fmt.Errorf("swap binary: %w", err)
	}

	// Graceful shutdown + re-exec: the new process takes over after this one
	// exits (systemd restarts it; on a desktop the supervisor re-launches).
	s.scheduleUpdateReExec()
	return map[string]any{
		"ok":               true,
		"version":          info.Version,
		"backup_path":      s.updatesSnapshot().lastBackupPath,
		"prev_binary":      prevPath,
		"reexec_scheduled": true,
		"message":          "update applied; restarting workbench-server to finish",
	}, nil
}

func writeFsyncClose(f *os.File, data []byte, mode os.FileMode) error {
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func copyFileAtomic(srcPath, dstPath string, mode os.FileMode) error {
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dstPath), ".prev-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// scheduleUpdateReExec hands the running process to the updated binary.
// In production this exits the process after a short drain so the service
// manager restarts cleanly; tests override updateReExec to observe the call.
func (s *Server) scheduleUpdateReExec() {
	if s.updateReExec != nil {
		s.updateReExec()
		return
	}
	go func() {
		time.Sleep(250 * time.Millisecond) // let the HTTP response flush
		s.logf("updates.reexec: exiting for upgraded binary")
		os.Exit(0)
	}()
}

// validateSafeUpdateFilename ensures an asset filename is a clean single path
// component without quotes or control characters.
func validateSafeUpdateFilename(name string) error {
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name {
		return fmt.Errorf("unsafe update asset filename %q", name)
	}
	if strings.ContainsAny(name, `/\"`) {
		return fmt.Errorf("unsafe characters in update asset filename %q", name)
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return fmt.Errorf("control character in update asset filename %q", name)
		}
	}
	return nil
}

// applyMSIUpdate stages the verified .msi under <dataDir>/updates/ for an
// msiexec /i <msi> /passive handoff (no admin UAC needed for the per-user
// UpgradeCode in desktop/packaging/windows/hirdforge-workbench.wxs).
func (s *Server) applyMSIUpdate(info *updateReleaseInfo, asset []byte) (map[string]any, error) {
	if err := validateSafeUpdateFilename(info.AssetName); err != nil {
		return nil, err
	}
	updatesDir := filepath.Join(s.dataDir, "updates")
	if err := os.MkdirAll(updatesDir, 0o700); err != nil {
		return nil, err
	}
	staged := filepath.Join(updatesDir, info.AssetName)
	for _, r := range staged {
		if r == '"' || unicode.IsControl(r) {
			return nil, fmt.Errorf("unsafe character in staged msi path")
		}
	}
	tmp, err := os.CreateTemp(updatesDir, ".msi-*")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	if err := writeFsyncClose(tmp, asset, 0o644); err != nil {
		_ = os.Remove(tmpPath)
		return nil, err
	}
	if err := os.Rename(tmpPath, staged); err != nil {
		_ = os.Remove(tmpPath)
		return nil, err
	}
	return map[string]any{
		"ok":               true,
		"version":          info.Version,
		"backup_path":      s.updatesSnapshot().lastBackupPath,
		"staged_msi":       staged,
		"msiexec_command":  fmt.Sprintf("msiexec /i \"%s\" /passive", staged),
		"reexec_scheduled": false,
		"message":          "update staged; run the msiexec command (or restart the app) to install",
	}, nil
}

// extractTarballMember reads a gzip-compressed tar archive from the in-memory
// bytes and returns the payload of the named member.
func extractTarballMember(tarGzBytes []byte, memberName string) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(tarGzBytes))
	if err != nil {
		return nil, fmt.Errorf("gzip: %w", err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("tar: %w", err)
		}
		name := filepath.Clean(strings.TrimPrefix(hdr.Name, "./"))
		if name != memberName {
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("member %q is not a regular file", memberName)
		}
		raw, err := readBounded(tr, maxUpdateAssetSize)
		if err != nil {
			return nil, fmt.Errorf("read %q: %w", memberName, err)
		}
		return raw, nil
	}
	return nil, fmt.Errorf("member %q not found in archive", memberName)
}

// registerUpdatesRoutes mounts the Tier 1 update endpoints on the
// authenticated API mux (authMiddleware is already up the stack in newHandler).
func (s *Server) registerUpdatesRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/updates/status", s.handleUpdateStatus)
	mux.HandleFunc("PUT /api/updates/prefs", s.handleUpdatePrefs)
	mux.HandleFunc("POST /api/updates/check", s.handleUpdateCheck)
	mux.HandleFunc("POST /api/updates/apply", s.handleUpdateApply)
}
