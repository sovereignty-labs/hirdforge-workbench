package main

// Deliverable 1 tests: GET /api/v1/harnesses/antigravity/usage drives the
// fake `agy` executables below through fake manifests. The live contract is
// pinned here: always HTTP 200, structured degradation, 60s cache with
// singleflight, ?refresh=1 re-execution, minimal env (HOME = state dir, no
// secret leakage), and stale-serving on failure.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness/acpharness"
)

// antigravityUsageLiveJSON is the verified live `agy 1.5.25 usage --json`
// shape: 2 groups, 4 buckets.
const antigravityUsageLiveJSON = `{
  "status": "SUCCESS",
  "command": {
    "name": "usage",
    "data": {
      "description": "Usage across your Gemini models.",
      "groups": [
        {
          "name": "Gemini Models",
          "description": "Models within this group: Gemini 4 Neon, Gemini 3.5 Flash.",
          "buckets": [
            {
              "id": "gemini-weekly",
              "name": "Weekly Limit Remaining",
              "description": "You have used some of your weekly limit, it will fully refresh in 5 days, 1 hour.",
              "window": "weekly",
              "remaining_fraction": 0.8147706389427185,
              "reset_time": "2026-12-10T21:40:29Z"
            },
            {
              "id": "gemini-5h",
              "name": "Five Hour Limit Remaining",
              "description": "You have used some of your 5 hour limit, it will fully refresh in 2 hours.",
              "window": "5h",
              "remaining_fraction": 0.8223532438278198,
              "reset_time": "2026-12-05T22:50:38Z"
            }
          ]
        },
        {
          "name": "Claude Models",
          "description": "Models within this group: Claude Opus 4.6.",
          "buckets": [
            {
              "id": "claude-weekly",
              "name": "Weekly Limit Remaining",
              "window": "weekly",
              "remaining_fraction": 0.5,
              "reset_time": "2026-12-10T21:40:29Z"
            },
            {
              "id": "claude-5h",
              "name": "Five Hour Limit Remaining",
              "window": "5h",
              "remaining_fraction": 0.62,
              "reset_time": "2026-12-05T22:50:38Z"
            }
          ]
        }
      ]
    }
  }
}`

const antigravitySignedOutStderr = "Error: Please sign in to view account usage. Launch the CLI without arguments to sign in."

// writeFakeAgy writes a fake `agy` executable running script (shebang-less
// shell body) into dir, returning its absolute path.
func writeFakeAgy(t *testing.T, dir, script string) string {
	t.Helper()
	p := filepath.Join(dir, "agy")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatalf("write fake agy: %v", err)
	}
	return p
}

// writeFakeAgyBody is writeFakeAgy for callers that keep the fixture's own
// temp dir: it writes into a fresh dir and returns the path.
func writeFakeAgyBody(t *testing.T, script string) string {
	t.Helper()
	return writeFakeAgy(t, t.TempDir(), script)
}

// antigravityUsageFixture is a server whose antigravity harness points at a
// fake `agy` script, with the cache tunables the test controls.
type antigravityUsageFixture struct {
	h        *testServer
	cache    *antigravityUsageCache
	stateDir string
}

func newAntigravityUsageFixture(t *testing.T, script string) *antigravityUsageFixture {
	t.Helper()
	h := newTestServerWith(t, nil)
	binDir := t.TempDir()
	bin := writeFakeAgy(t, binDir, script)
	h.srv.harnesses["antigravity"] = acpharness.New(
		harness.Manifest{ID: "antigravity", Name: "Antigravity", Driver: "acp", Command: bin},
		filepath.Join(h.srv.dataDir, "harness-state"), nil)
	cache := h.srv.antigravityUsage
	cache.timeout = 2 * time.Second
	cache.server = h.srv
	return &antigravityUsageFixture{
		h:        h,
		cache:    cache,
		stateDir: h.srv.harnesses["antigravity"].(*acpharness.Harness).StateDir(),
	}
}

func (f *antigravityUsageFixture) get(t *testing.T, path string) (int, AntigravityUsageResponse) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	f.h.srv.Handler().ServeHTTP(rec, req)
	var body AntigravityUsageResponse
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode body (status %d): %v", rec.Code, err)
	}
	return rec.Code, body
}

// counterValue counts the invocations recorded in the counter file.
func counterValue(t *testing.T, count string) int {
	t.Helper()
	raw, err := os.ReadFile(count)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatalf("read counter: %v", err)
	}
	return strings.Count(string(raw), "x")
}

// --- happy path ----------------------------------------------------------------

func TestAntigravityUsageHappyPath(t *testing.T) {
	count := filepath.Join(t.TempDir(), "count")
	script := "echo x >> " + count + "\ncat <<'JSON'\n" + antigravityUsageLiveJSON + "\nJSON\n"
	f := newAntigravityUsageFixture(t, writeFakeAgyBody(t, script))

	status, body := f.get(t, "/api/v1/harnesses/antigravity/usage")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if !body.Available || !body.SignedIn {
		t.Fatalf("available/signed_in = %v/%v, want true/true (error=%q)", body.Available, body.SignedIn, body.Error)
	}
	if body.Stale || body.Error != "" {
		t.Fatalf("stale/error = %v/%q, want false/empty", body.Stale, body.Error)
	}
	if body.FetchedAt == "" {
		t.Fatal("fetched_at is empty")
	}
	if _, err := time.Parse(time.RFC3339, body.FetchedAt); err != nil {
		t.Fatalf("fetched_at %q not RFC3339: %v", body.FetchedAt, err)
	}
	if len(body.Groups) != 2 {
		t.Fatalf("groups = %d, want 2", len(body.Groups))
	}
	if body.Description == "" {
		t.Error("description is empty")
	}
	buckets := body.Groups[0].Buckets
	if len(buckets) != 2 {
		t.Fatalf("group 0 buckets = %d, want 2", len(buckets))
	}
	if buckets[0].ID != "gemini-weekly" || buckets[0].Window != "weekly" {
		t.Errorf("bucket 0 = %+v", buckets[0])
	}
	if buckets[0].RemainingFraction < 0.81 || buckets[0].RemainingFraction > 0.82 {
		t.Errorf("weekly fraction = %v", buckets[0].RemainingFraction)
	}
	if buckets[0].ResetTime != "2026-12-10T21:40:29Z" {
		t.Errorf("weekly reset_time = %q", buckets[0].ResetTime)
	}
	if buckets[1].ID != "gemini-5h" || buckets[1].Window != "5h" {
		t.Errorf("bucket 1 = %+v", buckets[1])
	}
	if body.Groups[1].Name != "Claude Models" || len(body.Groups[1].Buckets) != 2 {
		t.Errorf("group 1 = %+v", body.Groups[1])
	}
}

// --- caching + refresh ---------------------------------------------------------

func TestAntigravityUsageCachesAndRefreshes(t *testing.T) {
	count := filepath.Join(t.TempDir(), "count")
	script := "echo x >> " + count + "\ncat <<'JSON'\n" + antigravityUsageLiveJSON + "\nJSON\n"
	f := newAntigravityUsageFixture(t, writeFakeAgyBody(t, script))

	for i := 0; i < 3; i++ {
		if status, body := f.get(t, "/api/v1/harnesses/antigravity/usage"); status != 200 || !body.SignedIn {
			t.Fatalf("request %d: status=%d signed_in=%v err=%q", i, status, body.SignedIn, body.Error)
		}
	}
	if n := counterValue(t, count); n != 1 {
		t.Fatalf("script ran %d times over 3 requests within TTL, want 1", n)
	}
	// ?refresh=1 bypasses the fresh cache.
	if status, body := f.get(t, "/api/v1/harnesses/antigravity/usage?refresh=1"); status != 200 || !body.SignedIn {
		t.Fatalf("refresh request: status=%d signed_in=%v err=%q", status, body.SignedIn, body.Error)
	}
	if n := counterValue(t, count); n != 2 {
		t.Fatalf("script ran %d times after refresh, want 2", n)
	}
	// ?refresh=true also forces re-execution.
	if _, body := f.get(t, "/api/v1/harnesses/antigravity/usage?refresh=true"); !body.SignedIn {
		t.Fatalf("refresh=true: signed_in=%v err=%q", body.SignedIn, body.Error)
	}
	if n := counterValue(t, count); n != 3 {
		t.Fatalf("script ran %d times after refresh=true, want 3", n)
	}
}

func TestAntigravityUsageCacheExpiry(t *testing.T) {
	count := filepath.Join(t.TempDir(), "count")
	script := "echo x >> " + count + "\ncat <<'JSON'\n" + antigravityUsageLiveJSON + "\nJSON\n"
	f := newAntigravityUsageFixture(t, writeFakeAgyBody(t, script))
	var clockMu sync.Mutex
	cur := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	f.cache.ttl = 60 * time.Second
	f.cache.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	}

	if _, body := f.get(t, "/api/v1/harnesses/antigravity/usage"); !body.SignedIn {
		t.Fatalf("first: signed_in=%v err=%q", body.SignedIn, body.Error)
	}
	if _, body := f.get(t, "/api/v1/harnesses/antigravity/usage"); !body.SignedIn {
		t.Fatalf("second (cached): signed_in=%v err=%q", body.SignedIn, body.Error)
	}
	if n := counterValue(t, count); n != 1 {
		t.Fatalf("script ran %d times before TTL, want 1", n)
	}
	clockMu.Lock()
	cur = cur.Add(61 * time.Second)
	clockMu.Unlock()
	if _, body := f.get(t, "/api/v1/harnesses/antigravity/usage"); !body.SignedIn {
		t.Fatalf("third (expired): signed_in=%v err=%q", body.SignedIn, body.Error)
	}
	if n := counterValue(t, count); n != 2 {
		t.Fatalf("script ran %d times after TTL, want 2", n)
	}
}

// --- signed out -----------------------------------------------------------------

func TestAntigravityUsageSignedOut(t *testing.T) {
	script := "printf '%s\\n' 'Error: Please sign in to view account usage. Launch the CLI without arguments to sign in.' >&2\nexit 1\n"
	f := newAntigravityUsageFixture(t, writeFakeAgyBody(t, script))

	status, body := f.get(t, "/api/v1/harnesses/antigravity/usage")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if !body.Available || body.SignedIn || body.Stale {
		t.Fatalf("available/signed_in/stale = %v/%v/%v, want true/false/false", body.Available, body.SignedIn, body.Stale)
	}
	if !strings.Contains(strings.ToLower(body.Error), "sign in") {
		t.Errorf("error = %q, want it to mention sign-in", body.Error)
	}
	if strings.Contains(body.Error, "\n") {
		t.Errorf("error is not single-line: %q", body.Error)
	}
	if body.Groups == nil || len(body.Groups) != 0 {
		t.Errorf("groups = %#v, want empty non-nil", body.Groups)
	}
}

// --- binary missing --------------------------------------------------------------

func TestAntigravityUsageBinaryMissing(t *testing.T) {
	f := newAntigravityUsageFixture(t, "#!/bin/sh\nexit 0\n")
	missing := filepath.Join(t.TempDir(), "no-such-agy")
	f.h.srv.harnesses["antigravity"] = acpharness.New(
		harness.Manifest{ID: "antigravity", Name: "Antigravity", Driver: "acp", Command: missing},
		filepath.Join(f.h.dataDir, "harness-state"), nil)

	status, body := f.get(t, "/api/v1/harnesses/antigravity/usage")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if body.Available || body.SignedIn || body.Stale {
		t.Fatalf("available/signed_in/stale = %v/%v/%v, want false/false/false", body.Available, body.SignedIn, body.Stale)
	}
	if !strings.Contains(body.Error, "not found on PATH") {
		t.Errorf("error = %q, want 'not found on PATH'", body.Error)
	}
	if body.Groups == nil || len(body.Groups) != 0 {
		t.Errorf("groups = %#v, want empty non-nil", body.Groups)
	}
}

// --- degradation: timeout & malformed JSON --------------------------------------

func TestAntigravityUsageTimeoutCold(t *testing.T) {
	dir := t.TempDir()
	f := newAntigravityUsageFixture(t, writeFakeAgy(t, dir, "sleep 5\n"))
	f.cache.timeout = 150 * time.Millisecond

	status, body := f.get(t, "/api/v1/harnesses/antigravity/usage")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if body.Available != true || body.SignedIn || body.Stale {
		t.Fatalf("available/signed_in/stale = %v/%v/%v, want true/false/false", body.Available, body.SignedIn, body.Stale)
	}
	if !strings.Contains(strings.ToLower(body.Error), "timed out") {
		t.Errorf("error = %q, want a timeout reason", body.Error)
	}
	if body.Groups == nil || len(body.Groups) != 0 {
		t.Errorf("groups = %#v, want empty non-nil", body.Groups)
	}
}

func TestAntigravityUsageMalformedCold(t *testing.T) {
	dir := t.TempDir()
	f := newAntigravityUsageFixture(t, writeFakeAgy(t, dir, "echo 'not json at all {'\n"))

	status, body := f.get(t, "/api/v1/harnesses/antigravity/usage")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if body.Available != true || body.SignedIn || body.Stale {
		t.Fatalf("available/signed_in/stale = %v/%v/%v, want true/false/false", body.Available, body.SignedIn, body.Stale)
	}
	if !strings.Contains(strings.ToLower(body.Error), "malformed") {
		t.Errorf("error = %q, want a malformed-output reason", body.Error)
	}
}

func TestAntigravityUsageNonSuccessStatusWarm(t *testing.T) {
	dir := t.TempDir()
	mode := filepath.Join(t.TempDir(), "mode")
	if err := os.WriteFile(mode, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "m=$(cat " + mode + ")\nif [ \"$m\" = bad ]; then echo '{\"status\":\"ERROR\"}'; else cat <<'JSON'\n" + antigravityUsageLiveJSON + "\nJSON\nfi\n"
	f := newAntigravityUsageFixture(t, writeFakeAgy(t, dir, script))

	// Warm the cache with a success.
	if _, body := f.get(t, "/api/v1/harnesses/antigravity/usage"); !body.SignedIn {
		t.Fatalf("warm: signed_in=%v err=%q", body.SignedIn, body.Error)
	}
	// Flip to a non-SUCCESS status: the cached success is served stale.
	if err := os.WriteFile(mode, []byte("bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	status, body := f.get(t, "/api/v1/harnesses/antigravity/usage?refresh=1")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if !body.Stale || !body.SignedIn {
		t.Fatalf("stale/signed_in = %v/%v, want true/true", body.Stale, body.SignedIn)
	}
	if len(body.Groups) != 2 || body.Groups[0].Buckets[0].ID != "gemini-weekly" {
		t.Errorf("cached groups not served: %+v", body.Groups)
	}
	if body.Error == "" {
		t.Error("stale response carries no error reason")
	}
}

func TestAntigravityUsageMalformedWarm(t *testing.T) {
	dir := t.TempDir()
	mode := filepath.Join(t.TempDir(), "mode")
	if err := os.WriteFile(mode, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "m=$(cat " + mode + ")\nif [ \"$m\" = bad ]; then echo 'garbage'; else cat <<'JSON'\n" + antigravityUsageLiveJSON + "\nJSON\nfi\n"
	f := newAntigravityUsageFixture(t, writeFakeAgy(t, dir, script))

	if _, body := f.get(t, "/api/v1/harnesses/antigravity/usage"); !body.SignedIn {
		t.Fatalf("warm: signed_in=%v err=%q", body.SignedIn, body.Error)
	}
	if err := os.WriteFile(mode, []byte("bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	status, body := f.get(t, "/api/v1/harnesses/antigravity/usage?refresh=1")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if !body.Stale || !body.SignedIn || len(body.Groups) != 2 {
		t.Fatalf("stale/signed_in/groups = %v/%v/%d, want true/true/2 (err=%q)", body.Stale, body.SignedIn, len(body.Groups), body.Error)
	}
}

func TestAntigravityUsageSignedOutClearsCache(t *testing.T) {
	dir := t.TempDir()
	mode := filepath.Join(t.TempDir(), "mode")
	if err := os.WriteFile(mode, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "m=$(cat " + mode + ")\nif [ \"$m\" = out ]; then echo 'Error: Please sign in to view account usage.' >&2; exit 1; else cat <<'JSON'\n" + antigravityUsageLiveJSON + "\nJSON\nfi\n"
	f := newAntigravityUsageFixture(t, writeFakeAgy(t, dir, script))

	if _, body := f.get(t, "/api/v1/harnesses/antigravity/usage"); !body.SignedIn {
		t.Fatalf("warm: signed_in=%v err=%q", body.SignedIn, body.Error)
	}
	// Sign-out clears the cached success: a later generic failure cannot
	// serve it stale.
	if err := os.WriteFile(mode, []byte("out"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Force the refetch: within the TTL the cached success would be served.
	if _, body := f.get(t, "/api/v1/harnesses/antigravity/usage?refresh=1"); body.SignedIn || body.Stale {
		t.Fatalf("signed-out: signed_in=%v stale=%v, want false/false", body.SignedIn, body.Stale)
	}
}

// --- singleflight under concurrency ----------------------------------------------

func TestAntigravityUsageConcurrentSingleflight(t *testing.T) {
	dir := t.TempDir()
	count := filepath.Join(t.TempDir(), "count")
	// Slow enough that all 10 requests pile onto the cold singleflight.
	script := "echo x >> " + count + "\nsleep 0.3\ncat <<'JSON'\n" + antigravityUsageLiveJSON + "\nJSON\n"
	f := newAntigravityUsageFixture(t, writeFakeAgy(t, dir, script))

	const n = 10
	var wg sync.WaitGroup
	results := make([]AntigravityUsageResponse, n)
	statuses := make([]int, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			req := httptest.NewRequest(http.MethodGet, "/api/v1/harnesses/antigravity/usage", nil)
			rec := httptest.NewRecorder()
			f.h.srv.Handler().ServeHTTP(rec, req)
			statuses[i] = rec.Code
			_ = json.NewDecoder(rec.Body).Decode(&results[i])
		}(i)
	}
	close(start)
	wg.Wait()

	for i := 0; i < n; i++ {
		if statuses[i] != http.StatusOK || !results[i].SignedIn {
			t.Fatalf("request %d: status=%d signed_in=%v err=%q", i, statuses[i], results[i].SignedIn, results[i].Error)
		}
	}
	if got := counterValue(t, count); got != 1 {
		t.Fatalf("script ran %d times for %d concurrent cold requests, want exactly 1", got, n)
	}
}

// --- env hygiene -------------------------------------------------------------------

func TestAntigravityUsageEnvHygiene(t *testing.T) {
	dir := t.TempDir()
	envDump := filepath.Join(t.TempDir(), "env.txt")
	script := "env > " + envDump + "\n" +
		"cat <<'JSON'\n" + antigravityUsageLiveJSON + "\nJSON\n"
	// The ambient secret the child must never see.
	t.Setenv("WORKBENCH_TEST_SECRET", "super-secret-value")
	t.Setenv("HOME", "/root-ambient-home")
	f := newAntigravityUsageFixture(t, writeFakeAgy(t, dir, script))

	if _, body := f.get(t, "/api/v1/harnesses/antigravity/usage"); !body.SignedIn {
		t.Fatalf("signed_in=%v err=%q", body.SignedIn, body.Error)
	}
	raw, err := os.ReadFile(envDump)
	if err != nil {
		t.Fatalf("read env dump: %v", err)
	}
	env := string(raw)
	wantHome := "HOME=" + f.stateDir
	if f.stateDir != filepath.Join(f.h.dataDir, "harness-state", "antigravity") {
		t.Fatalf("state dir = %q", f.stateDir)
	}
	if !strings.Contains(env, wantHome+"\n") {
		t.Errorf("child env missing %q", wantHome)
	}
	if strings.Contains(env, "WORKBENCH_TEST_SECRET") {
		t.Error("WORKBENCH_TEST_SECRET leaked to the subprocess")
	}
	if strings.Contains(env, "super-secret-value") {
		t.Error("secret value leaked to the subprocess")
	}
	if strings.Contains(env, "HOME=/root-ambient-home") {
		t.Error("ambient HOME leaked to the subprocess")
	}
	if !strings.Contains(env, "TERM=dumb\n") {
		t.Error("child env missing TERM=dumb")
	}
}

// --- cache clone isolation ----------------------------------------------------------

func TestAntigravityUsageCacheCloneIsolated(t *testing.T) {
	dir := t.TempDir()
	f := newAntigravityUsageFixture(t, writeFakeAgy(t, dir, "cat <<'JSON'\n"+antigravityUsageLiveJSON+"\nJSON\n"))
	if _, body := f.get(t, "/api/v1/harnesses/antigravity/usage"); !body.SignedIn {
		t.Fatalf("signed_in=%v err=%q", body.SignedIn, body.Error)
	}
	cached := f.cache.cachedStale()
	if cached == nil {
		t.Fatal("no cached response")
	}
	cached.Groups[0].Buckets[0].ID = "tampered"
	again := f.cache.cachedStale()
	if again.Groups[0].Buckets[0].ID != "gemini-weekly" {
		t.Fatalf("cache mutated through a returned copy: %q", again.Groups[0].Buckets[0].ID)
	}
}
