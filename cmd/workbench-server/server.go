package main

import (
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/automations"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/loops"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/netaccess"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/pairing"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/sandbox"
	scmspkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/scms"
	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	workbenchweb "github.com/sovereignty-labs/hirdforge-workbench/web"
)

// Version is the single source of truth for the server's version: /health's
// "version" field and the -version flag print the same value, and release
// tooling overrides it via -ldflags "-X main.Version=<ver>". One variable,
// no drifting dev constants (P1-12).
var Version = "0.1.0-alpha"

// buildCommit is optionally injected at build time via
// -ldflags="-X main.buildCommit=<git-sha>" so /health reports the exact
// running revision for CI-verified promotions.
var buildCommit = ""

// Server is the v2 workbench server. Task 2.0 carried config, the bind
// gate, /health, the embedded web/ shell, and an explicit /api/ stub; Task
// 2.2 the project routes; Task 2.3 threads, the worktree lifecycle, the
// in-process session host, the per-thread WS stream, and the orphan scan —
// all of the approved contract (docs/specs/WORKBENCH_SERVER_API_v1.md).
type Server struct {
	cfg     Config
	dataDir string
	// packsMu serialises user-pack writes (import/delete) so concurrent
	// requests cannot race the conflict check against the publish.
	packsMu sync.Mutex
	// setupMu serialises the first-run owner-setup critical section: the
	// zero-users check and the owner CreateUser must be one atomic section,
	// so two concurrent POST /api/v1/auth/setup calls can never mint two
	// owner accounts (the loser gets a clean 409).
	setupMu sync.Mutex
	// serverID is the dataDir's stable identity (Phase 6, Task 6.4):
	// minted once at <dataDir>/server_id, served on /health for the
	// desktop's profile store. tlsFP is the cert fingerprint ("" in
	// plaintext mode) — the pin the desktop records on first connect.
	serverID string
	tlsFP    string
	// keychain is the OS-secret-store seam (Phase 6): the bearer token's
	// home (6.1) and the Gitea token's per-host home (6.4). Tests inject a
	// fake; production is osKeychain.
	keychain keychain
	// store is the SQLite persistence (Phase 4): the Store seam
	// (projects/threads/sessions), the durable decision records, and the
	// event log — one state.sqlite, one serialized connection.
	store     *storepkg.DB
	events    *eventBus
	decisions *decisionStore
	leases    *trustLeaseStore
	secrets   *secretStore
	questions *questionStore
	scheduler *schedulerState
	mcpBridge *mcpBridge
	preview   *previewManager
	// --- Wave A2 (Track A2): multi-user auth, catalog, exec sandbox -----------

	// pairing is the single-use phone-pairing challenge store (nil in
	// tests that bypass initMultiUser).
	pairing *pairing.Store
	// multiUser is the optional multi-user subsystem (pairing store +
	// SecretBox + OIDC PKCE state). Nil means single-token / loopback mode.
	multiUser *multiUserState
	// tsProbeMu guards the cached tailscale probe behind
	// GET /api/v1/setup/status (Wave A3 glue): the CLI runs at most once
	// per tailscaleProbeTTL and any failure degrades to the cached/zero
	// value — the status endpoint never waits on a missing binary.
	tsProbeMu     sync.Mutex
	tsProbeAt     time.Time
	tsProbeStatus netaccess.TailscaleStatus
	// bgCtx/bgCancel are the process-scoped background loops' lifetime
	// (P11 §7.3's TTL sweep). Close cancels them; nothing else owns them.
	bgCtx    context.Context
	bgCancel context.CancelFunc
	handler  http.Handler
	// forge is the SCM adapter (Phase 4, Task 4.4): Gitea-only in v1,
	// constructed once at startup with the env-sourced token (empty =
	// public repos only) and the per-host keychain fallback (Phase 6,
	// Task 6.4). Nil in unit tests that bypass SCM projects.
	forge scmspkg.Forge
	// forgeTestBase / forgeTestClient are the Wave A1 test seam: routeForge
	// sends API calls to forgeTestBase (an httptest server URL) through
	// forgeTestClient. Both empty/nil in production; only
	// forge_wiring_test.go assigns them.
	forgeTestBase   string
	forgeTestClient *http.Client
	// harnesses is the harness registry (HARNESS_PLUGINS_DESIGN, D40): the
	// loops a turn can run on, by id. H1 registers only the native loop.
	harnesses   map[string]harness.Harness
	harnessAuth *harnessAuthManager
	// antigravityUsage is the `agy usage --json` quota cache (Deliverable
	// 1): the in-memory cache + singleflight behind
	// GET /api/v1/harnesses/antigravity/usage.
	antigravityUsage *antigravityUsageCache
	// sandboxReady is true when Landlock can enforce filesystem and
	// TCP-connect rules (H3). Plugin harnesses may use standard and managed
	// only then. sandboxABI is 0 when the syscall is missing. Tests set
	// sandboxReady without changing the kernel.
	sandboxReady bool
	sandboxABI   int

	hostMu          sync.Mutex
	hosts           map[string]*sessionHost
	runningByThread map[string]string
	// sessionWG tracks every launched session goroutine (runSession) so Close
	// can drain them before the store closes; sessionsClosing (guarded by
	// hostMu) forbids any launch/Add once draining has begun, so Add can never
	// race Wait.
	sessionWG       sync.WaitGroup
	sessionsClosing bool
	// wakeWG tracks the [Subagent Wake] evaluation goroutines spawned by
	// finalizeTurn and the ask_user path (thread_wake.go) plus the async UI
	// terminal PR wake dispatches (pr_monitor.go). Close drains it BEFORE
	// store.Close(), so a wake goroutine can never touch a closed DB.
	// wakeClosing (guarded by wakeMu) makes the Add after it impossible.
	wakeWG       sync.WaitGroup
	wakeMu       sync.Mutex
	wakeClosingF bool
	// prWakeDone signals the dispatchPRWake goroutines' final store write
	// finished, so the drain wait is bounded by the last store write instead
	// of the whole durable turn (which can outlive serverShutdownTimeout).
	// prWakeDoneOnce guarantees the close is exactly-once no matter how many
	// goroutines finish (the old select-then-close pattern panicked when two
	// dispatches completed concurrently).
	prWakeDone     chan struct{}
	prWakeDoneOnce sync.Once
	// secretRefSweeperWG tracks the secret-ref TTL sweeper goroutine so
	// closeLocked can drain it BEFORE store.Close(), and sweepExpiredSecretRefs
	// guards on isShuttingDown so a tick racing shutdown can never panic on a
	// closed DB.
	secretRefSweeperWG sync.WaitGroup
	// sessionsCtx is the parent of every session run context: drainSessions
	// cancels it, so a launch that has reserved a sessionWG slot but not yet
	// registered its host (the window before addHost) is cancelled too.
	sessionsCtx    context.Context
	sessionsCancel context.CancelFunc
	closeOnce      sync.Once
	closeErr       error

	// gitPanelMu serializes repo-level git operations (merge-to-base, push/PR,
	// child-task apply waves). Worktree-local operations (update-from-base,
	// commit) use per-worktree locks via lockGitPath so unrelated threads do
	// not block each other across git subprocesses.
	gitPanelMu   sync.Mutex
	gitPathMu    sync.Mutex
	gitPathLocks map[string]*gitPathLock

	// --- Tier 1 opt-in release updates (updates.go) -------------------------
	// updateState is the cached opt-in update check state; updateTicker is the
	// 12-hour background checker that ONLY runs while opt_in is true (zero
	// phone-home otherwise). Both are guarded by updateTickerMu. Lock order:
	// updateTickerMu -> updateState.Lock() (never the reverse).
	updateState      *updateState
	updateTicker     *time.Ticker
	updateTickerStop chan struct{}
	updateTickerDone chan struct{}
	updateTickerMu   sync.Mutex
	// updateBaseURL / updateClient / updateInDockerFn are the unit-test seams:
	// the mock releases server URL, its HTTP client, and Docker-runtime probe.
	// Empty/nil in production.
	updateBaseURL    string
	updateClient     *http.Client
	updateInDockerFn func() bool
	// updateReExec is the re-exec seam (nil in production: os.Exit after a
	// short drain so the service manager restarts the upgraded binary).
	updateReExec func()
	// updateExePath is the binary-swap seam: unit tests point it at a fake
	// executable so the swap never touches the real test binary. Empty in
	// production (os.Executable()).
	updateExePath string

	// packCache caches discoverPacksForProject results keyed by projectPath
	// and validated by directory/manifest mtime fingerprints + a short TTL.
	packCacheMu sync.Mutex
	packCache   map[string]packCacheEntry

	// gitBusy marks threads with a git write in flight (update-from-base,
	// merge-to-base, commit, child-task apply): thread id → operation name.
	// Guarded by hostMu so the mark is atomic with the running-session check
	// (acquireGitBusy) and with launchSession's refusal. launching counts
	// launchSession calls that have passed their guards but not yet registered
	// their host, so a git op cannot slip in between. Lock order: gitPanelMu →
	// hostMu (acquireGitBusy takes hostMu only briefly, never the reverse).
	gitBusy   map[string]string
	launching map[string]int

	// probes is the picker's last-known model probe per base URL (Task
	// 9.4): in-memory (a read, not load-bearing state), seeded at startup
	// and refreshed by the picker. A failure is stored too — loud in the
	// picker, never a silent empty.
	probeMu        sync.Mutex
	probes         map[string]probeResult
	probeSeq       uint64
	probeRetryPoke chan struct{}
	// ownPort is the API listen port registered with ownListenPorts.
	ownPort         string
	probeRecoveryWG sync.WaitGroup

	orphansMu sync.Mutex
	orphans   []orphanRecord

	// childTaskMu serializes spawnChildTask's cap check through child-task
	// record creation (P11 §7.1) so concurrent spawns cannot slip past the cap.
	childTaskMu sync.Mutex
	// childTaskWG tracks every child-task driver and the TTL sweeper so Close
	// can drain them before the store closes; childTasksClosing (guarded by
	// childTaskMu) forbids any Add/spawn once draining has begun.
	childTaskWG       sync.WaitGroup
	childTasksClosing bool

	// P12 (D42): PR linking + monitoring poller state.
	prWatchMu              sync.Mutex
	prMonitorMu            sync.Mutex
	prCfgOverride          prMonitorConfig
	prCooldownExplicitZero bool
	prPollPoke             chan struct{}
	prInFlightMu           sync.Mutex
	prInFlight             map[string]bool

	// H1-B: in-memory (childThreadID, refID, eventKind) dedupe map for the
	// reactive [Subagent Wake] push (thread_wake.go). Process-scoped by
	// design: a wake is a push notification, not durable state to recover.
	subagentWake subagentWake

	// Phase 3: built-in bounded loops & event automations.
	loopsEngine       *loops.Engine
	automationsEngine *automations.Engine
	// autoOrigins is the recursion-guard provenance tracker (loops, queued
	// messages and sessions an automation caused).
	autoOrigins automationOrigins
	// queueOperators preserves authenticated operator identity across queued
	// follow-up turns without bumping SQLite schemaVersion. queueOpMu serializes
	// EnqueueMessage+setQueueOperator against PopNextQueuedMessage+takeQueueOperator
	// so an immediately popping session never observes a missing operator identity.
	queueOpMu      sync.Mutex
	queueOperators queueOperatorStore
	// voiceCalls marks the running turn of an active voice call (Wave 2B):
	// queued steers sent while the operator is on the call carry their
	// brevity hint to that turn's next model call.
	voiceCalls voiceCallFlags
	// automationsWG tracks in-flight dispatchAutomationEvent goroutines so
	// Close can drain them before the store closes; automationsMu orders
	// WaitGroup.Add against Close's Wait (no Add once closing).
	automationsMu      sync.Mutex
	automationsClosing bool
	automationsWG      sync.WaitGroup

	// voiceStatus is the in-memory /health probe cache for the live voice
	// proxy (voice.go): a 5s TTL read cache, never load-bearing state.
	voiceStatus voiceStatusCache
}

// serverShutdownTimeout bounds Close's wait for loops and automation actions
// to settle before the store closes.
const serverShutdownTimeout = 5 * time.Second

// NewServer resolves nothing itself — cfg is the already-validated output of
// ResolveConfig. It creates the data dir (loud failure on error: the server
// refuses to start without its on-disk state root), opens the store
// (Phase 4, Task 4.1: SQLite at <dataDir>/state.sqlite — the swap is the
// only call-site change; handlers program against the Store interface), runs
// the startup recovery (Task 4.3: settle crash residue + the orphan scan),
// and wires the handler.
func NewServer(cfg Config) (*Server, error) {
	// The tool round cap rides the config (ResolveConfig validates the env
	// value), but a Config built by hand — a test, an embedding caller — may
	// leave it zero. Zero is the built-in default, never "no rounds"; a cap
	// past the bound is a refuse-to-start, same as ResolveConfig.
	if cfg.MaxToolRounds <= 0 {
		cfg.MaxToolRounds = sessionMaxToolRounds
	}
	if cfg.MaxToolRounds > sessionMaxToolRoundsBound {
		return nil, fmt.Errorf("%s has invalid tool round cap %d (expected 1-%d)", envMaxToolRounds, cfg.MaxToolRounds, sessionMaxToolRoundsBound)
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	sid, err := serverID(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	fp, err := tlsFingerprint(cfg)
	if err != nil {
		return nil, err
	}
	kc, err := newKeychain(cfg)
	if err != nil {
		return nil, err
	}
	st, err := storepkg.New(filepath.Join(cfg.DataDir, "state.sqlite"))
	if err != nil {
		return nil, err
	}
	sessionsCtx, sessionsCancel := context.WithCancel(context.Background())
	s := &Server{
		sessionsCtx:      sessionsCtx,
		sessionsCancel:   sessionsCancel,
		prWakeDone:       make(chan struct{}),
		cfg:              cfg,
		dataDir:          cfg.DataDir,
		serverID:         sid,
		tlsFP:            fp,
		keychain:         kc,
		store:            st,
		events:           newEventBus(),
		decisions:        newDecisionStore(st),
		secrets:          newSecretStore(),
		questions:        newQuestionStore(),
		scheduler:        newSchedulerState(),
		mcpBridge:        newMCPBridge(),
		harnessAuth:      newHarnessAuthManager(),
		antigravityUsage: newAntigravityUsageCache(),
		hosts:            map[string]*sessionHost{},
		runningByThread:  map[string]string{},
		gitBusy:          map[string]string{},
		launching:        map[string]int{},
		probes:           map[string]probeResult{},
		probeRetryPoke:   make(chan struct{}, 1),
		sandboxABI:       sandbox.ABI(),
		sandboxReady:     sandbox.Available(),
		voiceStatus:      voiceStatusCache{},
	}
	s.leases = newTrustLeaseStore(s.emitLeaseEvent)
	s.decisions.withPolicyRead = s.leases.WithPolicyRead
	s.decisions.prepareDecisionGen = func(decisionID, threadID, sessionID, mode string) bool {
		// Called under policyMu.RLock() strictly BEFORE RegisterDecision writes
		// the row to SQLite. Only stamps decisionGen when the decision's policy
		// still matches the thread's live durable policy (failing closed if the
		// thread's mode/harness/archive state already diverged).
		th, ok := s.store.GetThread(threadID)
		if !ok || th.ArchivedAt != nil {
			return false
		}
		if th.AccessMode != "" && th.AccessMode != mode {
			return false
		}
		if h := s.sessionHostByID(sessionID); h != nil && h.harnessID != "" {
			thHarness := th.HarnessID
			if thHarness == "" {
				thHarness = harness.NativeID
			}
			if thHarness != h.harnessID {
				return false
			}
		}
		s.leases.RecordDecisionGenValue(decisionID, s.leases.PolicyGen(threadID))
		return true
	}
	s.decisions.onResolve = s.leases.DropDecisionGen
	s.preview = newPreviewManager(s)
	s.antigravityUsage.server = s
	s.initMultiUser() // Wave A2 (Track A2): pairing store + optional SecretBox
	if _, port, err := net.SplitHostPort(cfg.Addr); err == nil {
		s.ownPort = port
		registerOwnListenPort(port)
	}
	s.loadHarnesses()
	// The env token wins (explicit beats stored); the keychain is the
	// per-host fallback (Phase 6, Task 6.4); the git credential store is
	// the last resort, for a host the operator already pushes to.
	s.forge = &scmspkg.Gitea{
		Token:             cfg.GiteaToken,
		TokenHost:         cfg.GiteaHost,
		TokenForHost:      s.giteaTokenFor,
		CredentialForHost: gitStoredToken,
	}
	s.recover() // Task 4.3: settle crash residue + the orphan scan
	s.bgCtx, s.bgCancel = context.WithCancel(context.Background())
	s.prPollPoke = make(chan struct{}, 1)
	s.prInFlight = map[string]bool{}
	// The engines must exist before any background goroutine can emit an
	// event: s.event reads s.automationsEngine / s.loopsEngine from the PR
	// monitor, sweeper and scheduler goroutines (P1-4).
	s.initLoopsEngine()
	s.initAutomationsEngine()
	s.startChildTaskSweeper()
	s.startPRMonitor()
	s.startSecretRefSweeper()
	s.startEventBusSweeper()
	s.startScheduler()
	s.startUpdateChecker()
	// NBR Track N1: gzip + weak-ETag middleware around the whole mux. The
	// opt-in writeJSONCompressed routes inside are detected via their
	// Content-Encoding and passed through — never double-compressed. The
	// hashed /assets/* Cache-Control contract lives in staticWebHandler.
	s.handler = compressMiddleware(newHandler(s))
	return s, nil
}

// Close releases the store's database handle (a WAL checkpoint on close) and
// stops the background loops.
//
// Close is idempotent: later calls return the first call's result.
func (s *Server) Close() error {
	s.closeOnce.Do(func() { s.closeErr = s.closeLocked() })
	return s.closeErr
}

func (s *Server) closeLocked() error {
	if s.bgCancel != nil {
		s.bgCancel()
	}
	s.updateTickerMu.Lock()
	s.stopUpdateTickerLocked()
	s.updateTickerMu.Unlock()
	if s.ownPort != "" {
		unregisterOwnListenPort(s.ownPort)
	}
	s.probeRecoveryWG.Wait()
	// Drain loops and in-flight automation actions BEFORE the store closes:
	// both write run rows and events, and a write into a closed DB is a loud
	// persist fault at best (P1-2). Bounded so a wedged hook cannot hang
	// shutdown; a timeout is logged, never silent.
	s.drainAutomationsAndLoops()
	s.drainScheduler()
	// Live sessions next: loops/automations/scheduler can no longer start
	// turns, so cancel and settle every running session (they write turn,
	// session and event rows), then the child-task drivers whose child
	// sessions just settled, then the store.
	s.drainSessions()
	s.drainChildTasks()
	// Wake goroutines last, before the store closes: a late wake evaluation
	// reads the store (turn/question evidence), and Close cancelling bgCtx
	// is not enough — the goroutine may already be mid-query. Draining here
	// makes a closed-DB wake structurally impossible.
	s.drainSubagentWakes()
	// UI terminal PR wakes last, after sessions have settled: their dispatch
	// can start a durable turn, so the drain is bounded by the last store
	// write (the prWakeDone handshake in dispatchPRWake), never the whole
	// turn.
	s.drainPRWakeDispatches()
	// The secret-ref sweeper writes events and deletes keychain entries from
	// the store: drain it before the store closes so a mid-sweep query cannot
	// hit a closed DB.
	s.drainSecretRefSweeper()
	if s.preview != nil {
		s.preview.Close()
	}
	if s.harnessAuth != nil {
		s.harnessAuth.Close()
	}
	if s.mcpBridge != nil {
		s.mcpBridge.close()
	}
	return s.store.Close()
}

// drainAutomationsAndLoops cancels every active loop and waits for it and for
// every in-flight automation dispatch, bounded by serverShutdownTimeout.
func (s *Server) drainAutomationsAndLoops() {
	s.automationsMu.Lock()
	s.automationsClosing = true // no further WaitGroup.Add after this point
	s.automationsMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), serverShutdownTimeout)
	defer cancel()
	if s.loopsEngine != nil {
		if err := s.loopsEngine.Shutdown(ctx); err != nil {
			s.logf("shutdown.loops_not_settled: %v", err)
		}
	}
	settled := make(chan struct{})
	go func() {
		s.automationsWG.Wait()
		close(settled)
	}()
	select {
	case <-settled:
	case <-ctx.Done():
		s.logf("shutdown.automations_not_settled: in-flight automation actions did not finish within %s", serverShutdownTimeout)
	}
}

// drainSessions refuses new sessions, cancels every live session's run
// context, and waits for every session goroutine to return, bounded by
// serverShutdownTimeout. Cancelling the host's ctx (not host.stop()) unblocks
// in-flight model calls, tool execs and held-decision/question waits (all
// select on ctx.Done()) without falsely recording "stopped by operator".
// runSession's terminal writes happen before its goroutine's WaitGroup.Done,
// so a settled drain guarantees nothing touches the store after it closes; a
// timeout is logged, never silent.
func (s *Server) drainSessions() {
	s.hostMu.Lock()
	s.sessionsClosing = true // no further sessionWG.Add after this point
	if s.sessionsCancel != nil {
		// Cancels every session ctx derived from sessionsCtx, including a
		// launch that has not registered its host yet.
		s.sessionsCancel()
	}
	hosts := make([]*sessionHost, 0, len(s.hosts))
	for _, h := range s.hosts {
		hosts = append(hosts, h)
	}
	s.hostMu.Unlock()
	for _, h := range hosts {
		h.cancel()
	}
	settled := make(chan struct{})
	go func() {
		s.sessionWG.Wait()
		close(settled)
	}()
	timer := time.NewTimer(serverShutdownTimeout)
	defer timer.Stop()
	select {
	case <-settled:
	case <-timer.C:
		s.logf("shutdown.sessions_not_settled: session goroutines did not finish within %s", serverShutdownTimeout)
	}
}

// isShuttingDown reports whether Close has begun draining sessions (or the
// background context is cancelled): no follow-up turn may start.
// wakeClosing reports whether Close has begun draining wake goroutines (no
// further wakeWG.Add after this point).
func (s *Server) wakeClosing() bool {
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	return s.wakeClosingF
}

// drainSubagentWakes refuses new wake goroutines and waits for the tracked
// ones to return, bounded by serverShutdownTimeout. Called from closeLocked
// after drainSessions/drainChildTasks and before store.Close().
func (s *Server) drainSubagentWakes() {
	s.wakeMu.Lock()
	s.wakeClosingF = true
	s.wakeMu.Unlock()
	settled := make(chan struct{})
	go func() {
		s.wakeWG.Wait()
		close(settled)
	}()
	timer := time.NewTimer(serverShutdownTimeout)
	defer timer.Stop()
	select {
	case <-settled:
	case <-timer.C:
		s.logf("shutdown.subagent_wakes_not_settled: wake goroutines did not finish within %s", serverShutdownTimeout)
	}
}

// drainPRWakeDispatches waits for every async UI terminal PR wake goroutine
// (dispatchPRWakeAsync in pr_monitor.go) to finish its final store write,
// bounded by serverShutdownTimeout. The goroutine's startTurn can hand work
// to a session that drainSessions already settled, so the wait is bounded by
// the goroutine's last DB write (the prWakeDone handshake), not the whole
// durable turn. wakeClosing (set by drainSubagentWakes, which runs first)
// forbids any new Add before this point, so Wait cannot race Add. Called from
// closeLocked before store.Close(): after it returns, no wake goroutine can
// touch a closed DB.
func (s *Server) drainPRWakeDispatches() {
	settled := make(chan struct{})
	go func() {
		s.wakeWG.Wait()
		close(settled)
	}()
	timer := time.NewTimer(serverShutdownTimeout)
	defer timer.Stop()
	select {
	case <-settled:
	case <-timer.C:
		s.logf("shutdown.pr_wakes_not_settled: PR wake goroutines did not finish their last store write within %s", serverShutdownTimeout)
	}
}

func (s *Server) isShuttingDown() bool {
	s.hostMu.Lock()
	closing := s.sessionsClosing
	s.hostMu.Unlock()
	return closing || (s.bgCtx != nil && s.bgCtx.Err() != nil)
}

// drainChildTasks refuses new child tasks and waits for every child-task
// driver and the TTL sweeper to return, bounded by serverShutdownTimeout. The
// drivers watch bgCtx (cancelled by Close before this runs), so they exit on
// their next poll; a timeout is logged, never silent.
func (s *Server) drainChildTasks() {
	settled := make(chan struct{})
	go func() {
		// Take the lock inside the timed goroutine so a wedged git worktree
		// add inside spawnChildTask cannot block Server.Close past its bound.
		s.childTaskMu.Lock()
		s.childTasksClosing = true // no further WaitGroup.Add after this point
		s.childTaskMu.Unlock()
		s.childTaskWG.Wait()
		close(settled)
	}()
	timer := time.NewTimer(serverShutdownTimeout)
	defer timer.Stop()
	select {
	case <-settled:
	case <-timer.C:
		s.logf("shutdown.child_tasks_not_settled: child-task drivers did not finish within %s", serverShutdownTimeout)
	}
}

// bgContext is the process-scoped context the server-owned background work
// runs on (the child-task supervisor and the TTL sweep). It is cancelled by
// Close, so a shutdown does not leave a supervisor writing into a closed
// store.
func (s *Server) bgContext() context.Context {
	if s.bgCtx == nil {
		return context.Background()
	}
	return s.bgCtx
}

// Handler returns the root HTTP handler (health, /api/v1 routes, embedded
// shell).
func (s *Server) Handler() http.Handler { return s.handler }

// DataDir is the server's on-disk state root (worktrees land under it in
// Task 2.3).
func (s *Server) DataDir() string { return s.dataDir }

func newHandler(s *Server) http.Handler {
	mux := http.NewServeMux()
	s.registerOSSRoutes(mux) // Wave A2 (Track A2): multi-user auth + catalog routes
	mux.HandleFunc("GET /health", s.handleHealth)
	// Harness Telemetry Scorecard: read-only store aggregation (harness_metrics.go).
	mux.HandleFunc("GET /api/v1/metrics/harness", s.handleHarnessMetrics)
	// D57: proxies workbench-opsd /v1/health for the settings panel.
	mux.HandleFunc("GET /api/v1/opsd/status", s.handleOpsdStatus)
	// Browser sign-in from another machine. The shell posts the access
	// token once; the cookie rides later /api/ calls and the WebSocket.
	mux.HandleFunc("POST /api/v1/session", s.handleSession)
	mux.HandleFunc("DELETE /api/v1/session", s.handleSession)

	// Projects (Task 2.2).
	mux.HandleFunc("POST /api/v1/projects", s.handleCreateProject)
	mux.HandleFunc("GET /api/v1/projects", s.handleListProjects)
	mux.HandleFunc("POST /api/v1/paths/suggest", s.handleSuggestPaths)
	mux.HandleFunc("GET /api/v1/projects/{id}", s.handleGetProject)
	mux.HandleFunc("PATCH /api/v1/projects/{id}", s.handlePatchProject)
	mux.HandleFunc("POST /api/v1/projects/{id}/archive", s.handleArchiveProject)
	mux.HandleFunc("POST /api/v1/projects/{id}/unarchive", s.handleUnarchiveProject)
	// Project reorder (Phase 9, Task 9.6): the rail's drag writes sort_key.
	mux.HandleFunc("POST /api/v1/projects/reorder", s.handleReorderProjects)
	// Open PRs (Phase 9, Task 9.8): read-only, for the activity pane. The
	// pane never acts on the forge.
	mux.HandleFunc("GET /api/v1/projects/{id}/pulls", s.handleProjectPulls)
	// Linked companion repositories (per-thread companion worktrees).
	mux.HandleFunc("GET /api/v1/projects/{id}/companions", s.handleListProjectCompanions)
	mux.HandleFunc("POST /api/v1/projects/{id}/companions", s.handleLinkProjectCompanion)
	mux.HandleFunc("DELETE /api/v1/projects/{id}/companions/{companion_id}", s.handleUnlinkProjectCompanion)
	mux.HandleFunc("GET /api/v1/threads/{id}/companions", s.handleListThreadCompanions)
	mux.HandleFunc("POST /api/v1/threads/{id}/companions", s.handleAttachThreadCompanion)
	mux.HandleFunc("DELETE /api/v1/threads/{id}/companions/{companion_id}", s.handleDetachThreadCompanion)

	// Threads + worktree + diff (Task 2.3).
	mux.HandleFunc("POST /api/v1/projects/{project_id}/threads", s.handleCreateThread)
	mux.HandleFunc("GET /api/v1/projects/{project_id}/threads", s.handleListThreads)
	mux.HandleFunc("GET /api/v1/threads/{id}", s.handleGetThread)
	mux.HandleFunc("PATCH /api/v1/threads/{id}", s.handlePatchThread)
	mux.HandleFunc("POST /api/v1/threads/{id}/archive", s.handleArchiveThread)
	mux.HandleFunc("POST /api/v1/threads/{id}/unarchive", s.handleUnarchiveThread)
	mux.HandleFunc("DELETE /api/v1/threads/{id}", s.handleDeleteThread)
	// Harness plugins (D40): the registry with each harness's probe.
	mux.HandleFunc("GET /api/v1/harnesses", s.handleListHarnesses)
	mux.HandleFunc("GET /api/v1/harnesses/{id}/models", s.handleHarnessModels)
	// Antigravity quota (Deliverable 1): live `agy usage --json`, cached.
	mux.HandleFunc("GET /api/v1/harnesses/antigravity/usage", s.handleAntigravityUsage)
	mux.HandleFunc("POST /api/v1/harnesses/{id}/auth/start", s.handleHarnessAuthStart)
	mux.HandleFunc("GET /api/v1/harnesses/{id}/auth/status", s.handleHarnessAuthStatus)
	mux.HandleFunc("POST /api/v1/harnesses/{id}/auth/complete", s.handleHarnessAuthComplete)
	mux.HandleFunc("POST /api/v1/harnesses/{id}/auth/cancel", s.handleHarnessAuthCancel)
	mux.HandleFunc("POST /api/v1/harnesses/{id}/auth/import", s.handleHarnessAuthImport)
	mux.HandleFunc("GET /api/v1/threads/{id}/diff", s.handleThreadDiff)
	mux.HandleFunc("GET /api/v1/threads/{id}/diff/context", s.handleThreadDiffContext)
	mux.HandleFunc("GET /api/v1/threads/{id}/branches", s.handleThreadBranches)
	// P17 (D47): project worktree inventory + root-to-worktree handoff.
	mux.HandleFunc("GET /api/v1/projects/{project_id}/worktrees", s.handleListProjectWorktrees)
	mux.HandleFunc("POST /api/v1/threads/{id}/worktree/handoff", s.handleThreadWorktreeHandoff)

	// Git panel (Phase 9, Task 9.7): the two operator-clicked merges, each
	// event-logged, each conflict-loud (update-from-base leaves the worktree
	// as git left it; merge-to-base aborts and restores the primary tree).
	mux.HandleFunc("POST /api/v1/threads/{id}/git/update-from-base", s.handleUpdateFromBase)
	mux.HandleFunc("POST /api/v1/threads/{id}/git/merge-to-base", s.handleMergeToBase)
	// In-worktree commit. The click is the decision. It does not push.
	mux.HandleFunc("POST /api/v1/threads/{id}/git/commit", s.handleCommitWorktree)
	// Push the thread branch (no --force) without opening a pull request.
	mux.HandleFunc("POST /api/v1/threads/{id}/git/push-branch", s.handlePushBranch)
	// Open a pull request: push the thread branch (no --force) and create
	// the forge request against base_branch. The click is the decision.
	mux.HandleFunc("POST /api/v1/threads/{id}/git/open-pull-request", s.handleOpenPullRequest)
	// P12 (D42): per-thread PR linking and monitoring.
	// P11 (D41): child tasks list & operator cancel on a parent thread.
	mux.HandleFunc("GET /api/v1/threads/{id}/tasks", s.handleListThreadTasks)
	mux.HandleFunc("POST /api/v1/threads/{id}/tasks/{taskId}/cancel", s.handleCancelThreadTask)
	mux.HandleFunc("POST /api/v1/threads/{id}/tasks", s.handleCreateThreadTask)
	mux.HandleFunc("POST /api/v1/threads/{id}/tasks/apply-all", s.handleApplyAllThreadTasks)
	mux.HandleFunc("GET /api/v1/threads/{id}/tasks/{taskId}/diff", s.handleGetThreadTaskDiff)
	mux.HandleFunc("POST /api/v1/threads/{id}/tasks/{taskId}/apply", s.handleApplyThreadTask)

	mux.HandleFunc("GET /api/v1/threads/{id}/pulls", s.handleListThreadPulls)
	mux.HandleFunc("POST /api/v1/threads/{id}/pulls", s.handleLinkThreadPull)
	mux.HandleFunc("DELETE /api/v1/threads/{id}/pulls/{prId}", s.handleUnlinkThreadPull)
	mux.HandleFunc("POST /api/v1/threads/{id}/pulls/{prId}/watch", s.handleWatchThreadPull)
	mux.HandleFunc("DELETE /api/v1/threads/{id}/pulls/{prId}/watch", s.handleUnwatchThreadPull)
	mux.HandleFunc("POST /api/v1/threads/{id}/pulls/{prId}/action", s.handleActOnThreadPull)
	// What the next turn will load: skill files and live MCP servers.
	mux.HandleFunc("GET /api/v1/threads/{id}/surface", s.handleThreadSurface)

	// Conversation turns (Phase 9, Task 9.3): the thread is the
	// conversation — the durable transcript and the next-turn selectors.
	mux.HandleFunc("POST /api/v1/threads/{id}/messages", s.handlePostMessage)
	mux.HandleFunc("GET /api/v1/threads/{id}/messages", s.handleListMessages)
	mux.HandleFunc("POST /api/v1/threads/{id}/attachments", s.handleUploadAttachment)

	// P15 (D45): visual artifacts (html_preview PNGs + durable html_render bundles).
	mux.HandleFunc("GET /api/v1/threads/{id}/artifacts", s.handleListArtifacts)
	mux.HandleFunc("GET /api/v1/threads/{id}/artifacts/{artifactId}", s.handleGetArtifact)
	mux.HandleFunc("GET /api/v1/threads/{id}/artifacts/{seg1}/{seg2}", s.handleGetArtifactSubresource)
	mux.HandleFunc("DELETE /api/v1/threads/{id}/artifacts/{artifactId}", s.handleDeleteArtifact)

	// Sessions (Task 2.3) + the per-thread WS event stream.
	mux.HandleFunc("POST /api/v1/threads/{thread_id}/sessions", s.handleStartSession)
	mux.HandleFunc("GET /api/v1/threads/{thread_id}/sessions", s.handleListSessions)
	mux.HandleFunc("GET /api/v1/sessions/{id}", s.handleGetSession)
	mux.HandleFunc("POST /api/v1/sessions/{id}/stop", s.handleStopSession)
	mux.HandleFunc("GET /api/v1/threads/{id}/events", s.handleThreadEvents)

	// Approval queue (Phase 3, policy contract §7): the operator's decisions
	// on held steps; deciding is what unblocks the blocked session.
	mux.HandleFunc("GET /api/v1/threads/{thread_id}/held", s.handleListHeld)
	mux.HandleFunc("POST /api/v1/threads/{thread_id}/held/{decision_id}/decision", s.handleDecide)
	// Wave 3.7: Worktree Trust Leases — inspect & immediately revoke active leases.
	mux.HandleFunc("GET /api/v1/threads/{id}/leases", s.handleListThreadLeases)
	mux.HandleFunc("DELETE /api/v1/threads/{id}/leases/{lease_id}", s.handleRevokeThreadLease)

	// P14 (D43): private operator secret prompt + one-time secretRef revoke.
	mux.HandleFunc("GET /api/v1/threads/{id}/secret-requests", s.handleListSecretRequests)
	mux.HandleFunc("POST /api/v1/threads/{id}/secret-requests/{reqId}/submit", s.handleSubmitSecretRequest)
	mux.HandleFunc("POST /api/v1/threads/{id}/secret-requests/{reqId}/cancel", s.handleCancelSecretRequest)
	mux.HandleFunc("DELETE /api/v1/threads/{id}/secret-refs/{refId}", s.handleRevokeSecretRef)

	// P16 (D46): thread interop + durable pending user questions.
	mux.HandleFunc("GET /api/v1/threads/{id}/questions", s.handleListQuestions)
	mux.HandleFunc("POST /api/v1/threads/{id}/questions/{qId}/respond", s.handleRespondQuestion)
	mux.HandleFunc("POST /api/v1/threads/{id}/questions/{qId}/cancel", s.handleCancelQuestion)
	mux.HandleFunc("POST /api/v1/threads/{id}/send", s.handleSendThreadMessage)
	mux.HandleFunc("GET /api/v1/threads/{id}/sends", s.handleListThreadSends)

	// P19 (D49): cross-thread full-text search, fork/merge-back, durable editable queue.
	mux.HandleFunc("GET /api/v1/threads/search", s.handleSearchThreads)
	// Four modes (v23): chat scratch threads, promote-to-project, the
	// project-wide artifacts list, and Tomtes.
	mux.HandleFunc("GET /api/v1/chats", s.handleListChats)
	mux.HandleFunc("POST /api/v1/chats", s.handleCreateChat)
	mux.HandleFunc("POST /api/v1/threads/{id}/promote", s.handlePromoteThread)
	mux.HandleFunc("GET /api/v1/projects/{id}/artifacts", s.handleListProjectArtifacts)
	s.registerTomteRoutes(mux)
	// Fleet lane capacity (Wave 1, Lane 1): local inference lane slots + live occupancy.
	s.registerLaneCapacityRoutes(mux)
	// Right-rail widgets (Wave 3.5): agent-extensible shareable custom widgets.
	s.registerWidgetRoutes(mux)
	// Live voice proxy (Wave 1, Lane 1): STT/TTS front door to the voice service.
	s.registerVoiceRoutes(mux)
	mux.HandleFunc("POST /api/v1/threads/{id}/fork", s.handleForkThread)
	mux.HandleFunc("POST /api/v1/threads/{id}/merge-back", s.handleMergeBackThread)
	mux.HandleFunc("GET /api/v1/threads/{id}/queue", s.handleListQueue)
	mux.HandleFunc("POST /api/v1/threads/{id}/queue", s.handleEnqueueMessage)
	mux.HandleFunc("PATCH /api/v1/threads/{id}/queue/{queue_id}", s.handleEditQueueItem)
	mux.HandleFunc("DELETE /api/v1/threads/{id}/queue/{queue_id}", s.handleCancelQueueItem)
	mux.HandleFunc("POST /api/v1/threads/{id}/queue/reorder", s.handleReorderQueue)
	mux.HandleFunc("POST /api/v1/threads/{id}/queue/{queue_id}/promote", s.handlePromoteQueueItem)

	// P20 (D50): collaborative inline browser tabs, live screencast WS, human input/takeover.
	mux.HandleFunc("GET /api/v1/threads/{id}/preview/tabs", s.handleListPreviewTabs)
	mux.HandleFunc("POST /api/v1/threads/{id}/preview/tabs", s.handleOpenPreviewTab)
	mux.HandleFunc("DELETE /api/v1/threads/{id}/preview/tabs/{tabId}", s.handleClosePreviewTab)
	mux.HandleFunc("POST /api/v1/threads/{id}/preview/tabs/{tabId}/navigate", s.handleNavigatePreviewTab)
	mux.HandleFunc("POST /api/v1/threads/{id}/preview/tabs/{tabId}/control", s.handleControlPreviewTab)
	mux.HandleFunc("POST /api/v1/threads/{id}/preview/tabs/{tabId}/resize", s.handleResizePreviewTab)
	mux.HandleFunc("POST /api/v1/threads/{id}/preview/tabs/{tabId}/appearance", s.handleAppearancePreviewTab)
	mux.HandleFunc("POST /api/v1/threads/{id}/preview/tabs/{tabId}/dialog", s.handleDialogPreviewTab)
	mux.HandleFunc("POST /api/v1/threads/{id}/preview/tabs/{tabId}/input", s.handleInputPreviewTab)
	mux.HandleFunc("GET /api/v1/threads/{id}/preview/tabs/{tabId}/screenshot", s.handleScreenshotPreviewTab)
	mux.HandleFunc("GET /api/v1/threads/{id}/preview/tabs/{tabId}/stream", s.handleStreamPreviewTab)

	// P13 (D44): persistent scheduled tasks (operator API behind /api/* auth).
	mux.HandleFunc("GET /api/v1/projects/{id}/scheduled-tasks", s.handleListProjectScheduledTasks)
	mux.HandleFunc("POST /api/v1/projects/{id}/scheduled-tasks", s.handleCreateProjectScheduledTask)
	mux.HandleFunc("GET /api/v1/scheduled-tasks/{taskId}", s.handleGetScheduledTask)
	mux.HandleFunc("PATCH /api/v1/scheduled-tasks/{taskId}", s.handleUpdateScheduledTask)
	mux.HandleFunc("DELETE /api/v1/scheduled-tasks/{taskId}", s.handleDeleteScheduledTask)
	mux.HandleFunc("POST /api/v1/scheduled-tasks/{taskId}/run", s.handleRunScheduledTaskNow)
	mux.HandleFunc("GET /api/v1/scheduled-tasks/{taskId}/runs", s.handleListScheduledTaskRuns)

	// P13 (D44): external webhook ingress (outside /api/*, authenticated by
	// per-webhook 256-bit URL token + optional keychain-backed HMAC-SHA256).
	mux.HandleFunc("POST /webhooks/{token}", s.handleWebhookIngress)

	// Inference endpoints (Phase 9, Task 9.4): the connected model
	// sources. The key is in the OS keychain (auth_ref), never in the
	// response, an event, or a log line.
	// Forge credentials (per-host Gitea tokens in the OS or sealed keychain).
	mux.HandleFunc("GET /api/v1/forge/credentials", s.handleListForgeCredentials)
	mux.HandleFunc("PUT /api/v1/forge/credentials", s.handleSaveForgeCredential)
	mux.HandleFunc("DELETE /api/v1/forge/credentials/{host}", s.handleDeleteForgeCredential)

	mux.HandleFunc("GET /api/v1/endpoints", s.handleListEndpoints)
	mux.HandleFunc("POST /api/v1/endpoints", s.handleCreateEndpoint)
	mux.HandleFunc("GET /api/v1/endpoints/{id}", s.handleGetEndpoint)
	mux.HandleFunc("PATCH /api/v1/endpoints/{id}", s.handleUpdateEndpoint)
	mux.HandleFunc("DELETE /api/v1/endpoints/{id}", s.handleArchiveEndpoint)
	mux.HandleFunc("GET /api/v1/endpoints/{id}/models", s.handleProbeEndpoint)
	mux.HandleFunc("POST /api/v1/endpoints/{id}/test", s.handleTestEndpoint)

	// MCP servers (Phase 9, Task 9.9): operator-configured tool plumbing.
	// The /tools probe runs discovery now and is loud (502) on failure.
	mux.HandleFunc("GET /api/v1/mcp-servers", s.handleListMcpServers)
	mux.HandleFunc("POST /api/v1/mcp-servers", s.handleCreateMcpServer)
	mux.HandleFunc("GET /api/v1/mcp-servers/{id}", s.handleGetMcpServer)
	mux.HandleFunc("PATCH /api/v1/mcp-servers/{id}", s.handleUpdateMcpServer)
	mux.HandleFunc("DELETE /api/v1/mcp-servers/{id}", s.handleArchiveMcpServer)
	mux.HandleFunc("GET /api/v1/mcp-servers/{id}/tools", s.handleProbeMcpServer)

	// Orphans (contract: operator query, never UI-polled).
	mux.HandleFunc("GET /api/v1/orphans", s.handleOrphans)

	// Phase 3: built-in bounded loops & event automations.
	s.registerLoopRoutes(mux)
	s.registerAutomationRoutes(mux)
	// Phase 4: community packs / extensions.
	s.registerPacksRoutes(mux)
	s.registerUpdatesRoutes(mux)

	mux.Handle("/api/", jsonNotFoundHandler())

	sub, err := fs.Sub(workbenchweb.Dist, "dist")
	if err != nil {
		// Impossible at build time (the embed always contains dist/);
		// refuse to start rather than serve a half-wired handler.
		panic(err)
	}
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.Handle("/", staticWebHandler(sub, buildCommit))
	// Task 6.1: auth is outermost — a rejected request never reaches the
	// fault-recovery wrapper or the mux. No-op while no token is configured
	// (the loopback default, D11 unchanged).
	return s.authMiddleware(s.recoverFaults(mux))
}

// staticWebHandler serves the embedded Vite build with explicit cache
// semantics. Hashed /assets/* paths are content-addressed by the bundler and
// can be cached forever; everything else (index.html above all) must be
// revalidated every load, so an index.html pinned in a client cache can never
// point at stale hashed assets after a workbench-promote upgrade. When the
// build commit is known it rides along as an ETag so conditional requests
// settle instantly instead of round-tripping the whole document.
var _ = mime.AddExtensionType(".webmanifest", "application/manifest+json")

func staticWebHandler(sub fs.FS, commit string) http.Handler {
	files := http.FileServerFS(sub)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
			w.Header().Set("Pragma", "no-cache")
			w.Header().Set("Expires", "0")
			if commit != "" {
				w.Header().Set("ETag", `"`+commit+`"`)
			}
		}
		// SPA fallback for the phone-pairing deep link: <origin>/pair is not
		// an API route and has no file of its own — the fragment (#token=...)
		// carries the pairing token and never reaches the server, so /pair
		// must serve the shell (index.html) for the React app to boot and
		// redeem it. Any other unknown path keeps the file server's 404.
		if r.URL.Path == "/pair" {
			r2 := new(http.Request)
			*r2 = *r
			r2.URL = new(url.URL)
			*r2.URL = *r.URL
			r2.URL.Path = "/"
			files.ServeHTTP(w, r2)
			return
		}
		files.ServeHTTP(w, r)
	})
}

// recoverFaults turns a store.Fault at the HTTP seam into a loud
// persist.fault event + 500 (v1 D29 Option-C: a datastore fault is visibly
// distinct from not-found, never a silent empty result). Any other panic
// re-panics: this seam recovers exactly one typed fault, nothing else.
func (s *Server) recoverFaults(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			p := recover()
			if p == nil {
				return
			}
			f, ok := p.(storepkg.Fault)
			if !ok {
				panic(p)
			}
			s.logf("persist.fault op=%s: %v", f.Op, f.Err)
			writeJSON(w, http.StatusInternalServerError, apiError{Error: f.Error(), Code: "internal"})
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	body := map[string]string{
		"status":    "ok",
		"version":   Version,
		"server_id": s.serverID,
		// The effective native tool loop round cap: how many rounds a turn
		// may spend before it stops with max_turns_reached, and the number
		// the UI prints on the turn's MaxTurns badge.
		"max_tool_rounds": strconv.Itoa(s.cfg.MaxToolRounds),
	}
	if buildCommit != "" {
		body["commit"] = buildCommit
	}
	if s.cfg.EnvBanner != "" {
		body["env_banner"] = s.cfg.EnvBanner
	}
	if s.tlsFP != "" {
		body["tls_fingerprint"] = s.tlsFP
	}
	writeJSON(w, http.StatusOK, body)
}

// logf is the server's stderr channel for lines that are not lifecycle
// events (persist.fault: the log itself is down when it fires, so it stays
// stderr-only).
func (s *Server) logf(format string, args ...any) { log.Printf("workbench-server: "+format, args...) }

// eventRefs is one event row's scope (all optional; empty = NULL column).
type eventRefs struct {
	projectID string
	threadID  string
	sessionID string
}

// event appends one row to the durable event log (schema: events) and writes
// the same line to stderr — the loud channel. The id is AUTOINCREMENT:
// monotonic, continuing past the persisted max across a restart. The scope
// is the server-side lifecycle log (project.*, thread.*, worktree.*,
// session.*, decision.recorded, policy.*, …); the per-thread WS frames are
// not in it (O16 owns reconnect replay). A fault appending is loud on
// stderr, never a silent drop.
func (s *Server) event(kind string, refs eventRefs, payload map[string]any) storepkg.Event {
	log.Printf("workbench-server: %s %s", kind, renderEventPayload(refs, payload))
	e := storepkg.Event{Kind: kind}
	if refs.projectID != "" {
		v := refs.projectID
		e.ProjectID = &v
	}
	if refs.threadID != "" {
		v := refs.threadID
		e.ThreadID = &v
	}
	if refs.sessionID != "" {
		v := refs.sessionID
		e.SessionID = &v
	}
	if len(payload) > 0 {
		raw, err := json.Marshal(payload)
		if err != nil {
			s.logf("event.marshal_failed kind=%s: %v", kind, err)
			return storepkg.Event{}
		}
		e.Payload = raw
	}
	appended, err := s.store.AppendEvent(e)
	if err != nil {
		s.logf("persist.fault op=append_event kind=%s: %v", kind, err)
	}
	s.dispatchAutomationEvent(kind, refs, payload)
	return appended
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	// No ellipsis: appending "..." here would push the result past maxBytes
	// (the render cap is a hard bound; pkg/agent's truncateUTF8 behaves the
	// same).
	return s[:cut]
}

// eventRaw appends a pre-marshaled JSON payload to the durable event log
// without round-tripping through map[string]any -> json.Marshal (hot path for
// durable tool_start/tool_end/thought/plan frames).
func (s *Server) eventRaw(kind string, refs eventRefs, raw json.RawMessage) storepkg.Event {
	preview := truncateUTF8(string(raw), maxRenderEventValueLen)
	log.Printf("workbench-server: %s %s payload=%s", kind, renderEventPayload(refs, nil), preview)
	e := storepkg.Event{Kind: kind}
	if refs.projectID != "" {
		v := refs.projectID
		e.ProjectID = &v
	}
	if refs.threadID != "" {
		v := refs.threadID
		e.ThreadID = &v
	}
	if refs.sessionID != "" {
		v := refs.sessionID
		e.SessionID = &v
	}
	if len(raw) > 0 {
		e.Payload = raw
	}
	appended, err := s.store.AppendEvent(e)
	if err != nil {
		s.logf("persist.fault op=append_event kind=%s: %v", kind, err)
	}
	if automations.IsValidTriggerEvent(kind) && len(raw) > 0 {
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil {
			s.dispatchAutomationEvent(kind, refs, m)
		}
	}
	return appended
}

const (
	eventBusSweepInterval = 5 * time.Minute
	eventBusIdleTTL       = 30 * time.Minute
)

func (s *Server) startEventBusSweeper() {
	if s.events == nil || s.bgCtx == nil {
		return
	}
	go func() {
		t := time.NewTicker(eventBusSweepInterval)
		defer t.Stop()
		for {
			select {
			case <-s.bgCtx.Done():
				return
			case now := <-t.C:
				// Snapshot running threads before acquiring s.events.mu so
				// hostMu and eventBus.mu are never nested.
				s.hostMu.Lock()
				active := make(map[string]bool, len(s.runningByThread))
				for tid := range s.runningByThread {
					active[tid] = true
				}
				s.hostMu.Unlock()
				s.events.sweepIdle(now, eventBusIdleTTL, func(threadID string) bool {
					return active[threadID]
				})
			}
		}
	}()
}

// maxRenderEventValueLen caps individual rendered values in stderr event logs
// so large tool outputs or diffs never flood stderr/journald.
const maxRenderEventValueLen = 512

// renderEventPayload renders the stderr line's body: the scope refs then the
// payload, as sorted key=value pairs.
func renderEventPayload(refs eventRefs, payload map[string]any) string {
	parts := []string{}
	if refs.projectID != "" {
		parts = append(parts, "project_id="+refs.projectID)
	}
	if refs.threadID != "" {
		parts = append(parts, "thread_id="+refs.threadID)
	}
	if refs.sessionID != "" {
		parts = append(parts, "session_id="+refs.sessionID)
	}
	keys := make([]string, 0, len(payload))
	for k := range payload {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		val := truncateUTF8(fmt.Sprintf("%v", payload[k]), maxRenderEventValueLen)
		parts = append(parts, k+"="+val)
	}
	return strings.Join(parts, " ")
}

// modelAllowed is the Task 9.4 rule: the env model list is the filter when
// set; when empty, the endpoint's probed list is the list (a name the probe
// did not return is not allowed — never a silent fallback). The
// env-implicit endpoint (no row) has no probe: with an empty env list
// nothing is allowed there (the legacy posture).
func (s *Server) modelAllowed(model string, ep *resolvedEndpoint) bool {
	if len(s.cfg.Models) > 0 {
		return slices.Contains(s.cfg.Models, model)
	}
	if ep == nil || ep.ID == "" {
		return false
	}
	return s.probedModelsContain(ep.BaseURL, model)
}

// modelNotAllowedMsg is the 400's body for a disallowed model: it names the
// list the model was checked against (the env list, or the endpoint's
// probed list, or the absence of one).
func (s *Server) modelNotAllowedMsg(model string, ep *resolvedEndpoint) string {
	if len(s.cfg.Models) > 0 {
		return fmt.Sprintf("model %q is not in the configured model list: %s", model, strings.Join(s.cfg.Models, ", "))
	}
	if ep == nil || ep.ID == "" {
		return fmt.Sprintf("model %q is not in the configured model list: set %s", model, envModels)
	}
	if r, ok := s.lastProbe(ep.BaseURL); ok && r.Err == "" {
		return fmt.Sprintf("model %q is not in endpoint %q's model list: %s", model, ep.Name, strings.Join(r.Models, ", "))
	}
	return fmt.Sprintf("model %q is not allowed: endpoint %q has no known model list (unreachable or not probed) — set %s or refresh the endpoint", model, ep.Name, envModels)
}

// jsonNotFoundHandler makes "no such endpoint" explicit JSON instead of the
// static file server's HTML 404, so clients never parse an HTML error from
// the API surface.
func jsonNotFoundHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error": "no such endpoint; /api/v1 routes land with the approved server API contract",
		})
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeJSONCompressed is writeJSON for responses that can be large (a
// thread's transcript runs to megabytes): the body is gzipped when the
// client says it accepts that. It is opt-in per handler, never a blanket
// middleware, so the streaming and WebSocket routes are untouched.
func writeJSONCompressed(w http.ResponseWriter, r *http.Request, status int, v any) {
	w.Header().Add("Vary", "Accept-Encoding")
	if !acceptsGzip(r) {
		writeJSON(w, status, v)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Encoding", "gzip")
	w.WriteHeader(status)
	gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
	_ = json.NewEncoder(gz).Encode(v)
	_ = gz.Close()
}

// acceptsGzip reports whether the request's Accept-Encoding lists gzip
// without refusing it (q=0).
func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		q := strings.TrimSpace(params)
		if v, ok := strings.CutPrefix(q, "q="); ok {
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && f == 0 {
				return false
			}
		}
		return true
	}
	return false
}

// run serves until the context is cancelled, mirroring the v1 donor's
// shutdown discipline (read-header timeout, bounded graceful shutdown).
// tlsCfg nil = plaintext (loopback dev/tests/local mode); non-nil = HTTPS,
// with the WS upgrade riding the same connection as WSS (Task 6.2).
func run(ctx context.Context, addr string, handler http.Handler, tlsCfg *tls.Config, onListen ...func(string)) error {
	server := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		TLSConfig:         tlsCfg,
	}

	errCh := make(chan error, 1)
	go func() {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			errCh <- err
			return
		}
		// The optional hook fires only once the port is actually bound —
		// --open uses it to launch the browser at the real address.
		if len(onListen) > 0 && onListen[0] != nil {
			onListen[0](ln.Addr().String())
		}
		if tlsCfg != nil {
			log.Printf("workbench-server: listening on https://%s", addr)
			err = server.ServeTLS(ln, "", "")
		} else {
			log.Printf("workbench-server: listening on http://%s", addr)
			err = server.Serve(ln)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		log.Printf("workbench-server: shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := server.Shutdown(shutdownCtx)
		if errors.Is(err, context.DeadlineExceeded) {
			// Loud, then force the remaining connections closed so Close
			// (session/child-task drain, WAL checkpoint) is never blocked or
			// skipped by a hung connection.
			log.Printf("workbench-server: http shutdown timeout after 5s: forcing connections closed")
			_ = server.Close()
		}
		return err
	case err := <-errCh:
		return err
	}
}
