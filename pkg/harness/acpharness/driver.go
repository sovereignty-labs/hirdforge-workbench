// Package acpharness is the ACP driver (HARNESS_PLUGINS_DESIGN §5): it runs
// an open-source harness as a subprocess per turn, speaks ACP v1 to it, and
// translates between ACP and harness.TurnIO. Every effect the harness routes
// or asks about meets the session's policy through TurnIO.Decide; effects it
// performs on its own are flagged loudly (§6).
package acpharness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/acp"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/agentpolicy"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/sandbox"
)

// ClientVersion is the version Workbench reports as an ACP client.
const ClientVersion = "2.0.0"

// Harness is one manifest's driver instance. Safe for concurrent turns on
// different threads.
type Harness struct {
	M         harness.Manifest
	StateRoot string // <dataDir>/harness-state; the harness gets StateRoot/<id>
	// Log records a durable server event (thread-agnostic). May be nil.
	Log func(kind string, payload map[string]any)
	// PassEnv lists the server environment variables a harness inherits.
	// Nothing else passes: the server's own token and keys never reach a
	// harness except through the manifest's secrets.
	PassEnv []string
	// CancelGrace is how long a cancelled turn may take to stop before the
	// process group is terminated; KillGrace before SIGKILL.
	CancelGrace time.Duration
	KillGrace   time.Duration
	// SteerYieldGrace is how long a mid-turn steer gives the harness to answer
	// session/cancel before a second cancel and the KillGrace ceiling run. A
	// slow tool call or thinking phase (Antigravity gemini-4-neon routinely
	// exceeds 5s) must not hard-fail the whole turn: it waits out this window,
	// then the extended grace, and only then reports the yield failure. 0 means
	// CancelGrace.
	SteerYieldGrace time.Duration
	// Confine wraps the harness in `workbench-server harness-exec` so
	// Landlock applies. The server sets it when the kernel can enforce
	// filesystem and TCP-connect rules. A helper failure fails the start;
	// the harness is not launched unsandboxed.
	Confine bool
	// ExecPath is the workbench-server binary used as the helper. Empty
	// means this process's own executable.
	ExecPath string
	// ExtraPorts are server-configured extra TCP connect ports merged into
	// Landlock req.ExtraPorts alongside h.M.Sandbox.ExtraPorts.
	ExtraPorts []uint16
	// MaxDenyRecoveries bounds how many times RunTurn automatically resumes the
	// same ACP session when a harness (such as Antigravity) aborts a sub-prompt
	// with end_turn and no reply immediately after a policy denial. 0 uses
	// defaultMaxDenyRecoveries (3); negative disables recovery.
	MaxDenyRecoveries int

	mu       sync.Mutex
	probed   harness.Info
	probedAt time.Time
	probeErr error
	probeTTL time.Duration
	lookPath func(string) (string, error)

	models           []harness.ModelChoice
	modelsAt         time.Time
	modelsGen        uint64
	modelsRefreshing bool
	fetchModelsFn    func(context.Context) ([]harness.ModelChoice, error)
}

// DefaultPassEnv is what a harness inherits from the server's environment.
// The proxy variables are how a pod with no public route reaches a model
// API. They are absent on a machine that dials out directly, and nothing
// else from the server environment is copied.
var DefaultPassEnv = []string{
	"PATH", "HOME", "USER", "LOGNAME", "LANG", "LC_ALL", "TZ", "TMPDIR", "TERM", "SHELL",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
	"http_proxy", "https_proxy", "no_proxy",
}

// New builds the driver for one manifest.
func New(m harness.Manifest, stateRoot string, log func(string, map[string]any)) *Harness {
	return &Harness{
		M: m, StateRoot: stateRoot, Log: log,
		PassEnv:     DefaultPassEnv,
		CancelGrace: 5 * time.Second,
		KillGrace:   2 * time.Second,
		// The steer yield window is deliberately wider than the operator-stop
		// grace: an agent mid-tool-call may take far longer than 5s to reach a
		// yield boundary, and a steer must degrade, not fail the turn.
		SteerYieldGrace: 15 * time.Second,
		probeTTL:        60 * time.Second,
		lookPath:        exec.LookPath,
	}
}

var _ harness.Harness = (*Harness)(nil)
var _ harness.SessionForker = (*Harness)(nil)

const defaultMaxDenyRecoveries = 3

func (h *Harness) ID() string { return h.M.ID }

func (h *Harness) maxDenyRecoveries() int {
	if h.MaxDenyRecoveries < 0 {
		return 0
	}
	if h.MaxDenyRecoveries == 0 {
		return defaultMaxDenyRecoveries
	}
	return h.MaxDenyRecoveries
}

// steerYieldGrace is the mid-turn steer's yield window: SteerYieldGrace when
// set, else CancelGrace (the operator-stop grace). A slow agent gets the
// second-cancel-plus-KillGrace ceiling on top before the turn is failed.
func (h *Harness) steerYieldGrace() time.Duration {
	if h.SteerYieldGrace > 0 {
		return h.SteerYieldGrace
	}
	return h.CancelGrace
}

// StateDir is the harness's persistent state (its own config, caches,
// session store). Shared by its turns; never a worktree.
func (h *Harness) StateDir() string { return filepath.Join(h.StateRoot, h.M.ID) }

func (h *Harness) log(kind string, payload map[string]any) {
	if h.Log != nil {
		h.Log(kind, payload)
	}
}

func (h *Harness) baseInfo() harness.Info {
	return harness.Info{ID: h.M.ID, Name: h.M.Name, Driver: "acp", License: h.M.License, Homepage: h.M.Homepage}
}

func (h *Harness) firstRunPending() bool {
	if h.M.FirstRunMarker == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(h.StateDir(), h.M.FirstRunMarker))
	return err != nil
}

// --- process ------------------------------------------------------------------

type proc struct {
	cmd    *exec.Cmd
	stdin  interface{ Close() error }
	conn   *acp.Conn
	stderr *tailBuffer
	runErr chan error // the connection's read loop result
	waited chan error // the process exit
}

func (h *Harness) passEnv() []string {
	var env []string
	for _, k := range h.PassEnv {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func (h *Harness) env(vars harness.Vars) ([]string, error) {
	env := h.passEnv()
	rendered, _, err := h.M.Render(vars)
	if err != nil {
		return nil, err
	}
	return append(env, rendered...), nil
}

func (h *Harness) start(cwd string, vars harness.Vars, spec *harness.TurnSpec, onReq acp.RequestHandler, onNotify acp.NotificationHandler) (*proc, error) {
	bin, err := h.lookPath(h.M.Command)
	if err != nil {
		return nil, fmt.Errorf("%s is not installed (%s not found on PATH)", h.M.Name, h.M.Command)
	}
	env, err := h.env(vars)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(h.StateDir(), 0o700); err != nil {
		return nil, fmt.Errorf("harness state dir: %w", err)
	}
	h.seedHarnessAuth()
	h.writeOpenCodeInstructions()
	if h.M.ID == "claude-code" {
		if claudeBin := h.resolvedClaudeBin(); claudeBin != "" && !envHasKey(env, "CLAUDE_CODE_EXECUTABLE") {
			env = append(env, "CLAUDE_CODE_EXECUTABLE="+claudeBin)
		}
	}
	argv0 := bin
	argv := append([]string{}, h.M.Args...)
	if !h.Confine && (h.M.ID == "claude-code" || h.M.ID == "antigravity") && h.hasStateAuth() {
		env = overrideHomeEnv(env, h.StateDir())
	}
	if h.Confine {
		pol, err := h.confinePolicy(cwd, bin, spec)
		if err != nil {
			return nil, err
		}
		policyPath, err := writePolicy(h.StateDir(), pol)
		if err != nil {
			return nil, err
		}
		helper, err := h.helperBin()
		if err != nil {
			_ = os.Remove(policyPath)
			return nil, err
		}
		env = confineEnv(env, h.StateDir())
		argv0 = helper
		argv = append([]string{"harness-exec", "--policy", policyPath, "--", bin}, h.M.Args...)
	}
	cmd := exec.Command(argv0, argv...)
	cmd.Dir = cwd
	cmd.Env = env
	// Its own process group, so a stop reaches every process it spawned.
	cmd.SysProcAttr = procGroupSysProcAttr()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	p := &proc{cmd: cmd, stdin: stdin, stderr: &tailBuffer{max: 8 << 10}, runErr: make(chan error, 1), waited: make(chan error, 1)}
	cmd.Stderr = p.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", h.M.Command, err)
	}
	p.conn = acp.NewConn(stdout, stdin, onReq, onNotify)
	go func() { p.runErr <- p.conn.Run(context.Background()) }()
	go func() { p.waited <- cmd.Wait() }()
	return p, nil
}

// stop ends the process: close stdin, then SIGTERM, then SIGKILL to the
// group. A forced kill is an event, never quiet.
func (h *Harness) stop(p *proc, threadID string) {
	_ = p.stdin.Close() // ACP shutdown: the client closes stdin
	select {
	case <-p.waited:
		return
	case <-time.After(300 * time.Millisecond):
	}
	procGroupTerm(p.cmd.Process.Pid)
	select {
	case <-p.waited:
		return
	case <-time.After(h.KillGrace):
	}
	procGroupKill(p.cmd.Process.Pid)
	<-p.waited
	h.log("harness.killed", map[string]any{"harness": h.M.ID, "thread_id": threadID})
}

// --- probe --------------------------------------------------------------------

func initParams() acp.InitializeParams {
	return acp.InitializeParams{
		ProtocolVersion:    acp.ProtocolVersion,
		ClientCapabilities: acp.ClientCapabilities{FS: acp.FSCapabilities{ReadTextFile: true, WriteTextFile: true}, Terminal: true},
		// OpenCode rejects an initialize without clientInfo.version.
		ClientInfo: acp.Implementation{Name: "workbench", Title: "Hirdforge Workbench", Version: ClientVersion},
	}
}

// Probe spawns the harness, sends initialize, and reports what it found.
// Cached for a minute; a failure is the Info's status, not a Go error.
func (h *Harness) Probe(ctx context.Context) (harness.Info, error) {
	h.mu.Lock()
	if !h.probedAt.IsZero() && time.Since(h.probedAt) < h.probeTTL {
		info := h.probed
		h.mu.Unlock()
		return info, nil
	}
	h.mu.Unlock()

	info := h.baseInfo()
	info.FirstRun = h.firstRunPending()
	info.ReauthMode = ReauthModeFor(h.M.ID)
	info.AuthStorage = AuthStorageLabel(h.M.ID)
	info.AuthConfigured = h.AuthPresent()
	if _, err := h.lookPath(h.M.Command); err != nil {
		info.Status = harness.StatusNotInstalled
		info.Error = fmt.Sprintf("%s not found on PATH", h.M.Command)
	} else {
		res, err := h.initialize(ctx)
		if err != nil {
			info.Status = harness.StatusError
			info.Error = err.Error()
		} else {
			info.Status = harness.StatusReady
			fillInfo(&info, res)
			// Harnesses with PVC/local login files (OpenCode, Claude Code,
			// Antigravity) still advertise login methods on initialize. Clear the
			// nag hint when live credentials are already present.
			if h.AuthPresent() {
				info.AuthConfigured = true
				info.AuthHint = ""
			}
		}
	}
	h.mu.Lock()
	h.probed, h.probedAt = info, time.Now()
	h.mu.Unlock()
	return info, nil
}

func fillInfo(info *harness.Info, res acp.InitializeResult) {
	if res.AgentInfo != nil {
		info.Version = res.AgentInfo.Version
	}
	c := res.AgentCapabilities
	var caps []string
	if c.CanResume() {
		caps = append(caps, "resume")
	}
	if c.CanFork() {
		caps = append(caps, "fork")
	}
	if c.LoadSession {
		caps = append(caps, "load")
	}
	if c.MCPCapabilities.HTTP {
		caps = append(caps, "mcp-http")
	}
	if c.PromptCapabilities.Image {
		caps = append(caps, "image")
	}
	if c.PromptCapabilities.EmbeddedContext {
		caps = append(caps, "embedded-context")
	}
	if c.SupportsAutoReview() {
		caps = append(caps, "auto-review")
	}
	info.Capabilities = caps
	if len(res.AuthMethods) > 0 {
		a := res.AuthMethods[0]
		info.AuthHint = a.Description
		if info.AuthHint == "" {
			info.AuthHint = a.Name
		}
	}
}

func (h *Harness) probeVars() harness.Vars {
	return harness.Vars{
		"state_dir": h.StateDir(), "workdir": h.StateDir(), "thread_id": "",
		"model": "", "effort": "", "endpoint.base_url": "", "endpoint.api_key": "",
	}
}

func (h *Harness) initialize(ctx context.Context) (acp.InitializeResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	p, err := h.start(h.StateDirOrTemp(), h.probeVars(), nil, nil, nil)
	if err != nil {
		return acp.InitializeResult{}, err
	}
	defer h.stop(p, "")
	var res acp.InitializeResult
	if err := p.conn.Call(ctx, acp.MethodInitialize, initParams(), &res); err != nil {
		return res, fmt.Errorf("initialize: %w%s", err, p.stderr.suffix())
	}
	if res.ProtocolVersion != acp.ProtocolVersion {
		return res, fmt.Errorf("speaks ACP v%d; this client speaks v%d", res.ProtocolVersion, acp.ProtocolVersion)
	}
	return res, nil
}

// confinePolicy is the Landlock allowlist for this launch. The real home
// is used only to expand ~ in the manifest. HOME in the child points at
// the state dir instead.
func (h *Harness) confinePolicy(cwd, bin string, spec *harness.TurnSpec) (sandbox.Policy, error) {
	tmp := os.TempDir()
	if v, ok := os.LookupEnv("TMPDIR"); ok && v != "" {
		tmp = v
	}
	home, _ := os.UserHomeDir()
	extraPorts := make([]uint16, 0, len(h.M.Sandbox.ExtraPorts)+len(h.ExtraPorts))
	extraPorts = append(extraPorts, h.M.Sandbox.ExtraPorts...)
	extraPorts = append(extraPorts, h.ExtraPorts...)
	req := sandbox.Request{
		Workdir:           cwd,
		StateDir:          h.StateDir(),
		TempDir:           tmp,
		ExtraRead:         append([]string{}, h.M.Sandbox.ExtraRead...),
		ExtraWrite:        append([]string{}, h.M.Sandbox.ExtraWrite...),
		ExtraPorts:        extraPorts,
		Binaries:          append([]string{bin}, absArgFiles(h.M.Args)...),
		Home:              home,
		ProxyURLs:         proxyURLs(),
		AllowEphemeralTCP: h.M.Sandbox.AllowEphemeralTCP,
	}
	if auth, rw := h.resolvedHarnessAuth(); auth != "" {
		req.ExtraRead = append(req.ExtraRead, auth)
		if rw {
			req.ExtraWrite = append(req.ExtraWrite, auth)
		}
	}
	if h.M.ID == "claude-code" {
		if claudeBin := h.resolvedClaudeBin(); claudeBin != "" {
			req.Binaries = append(req.Binaries, claudeBin)
		}
	}
	if spec != nil {
		if strings.TrimSpace(spec.ArtifactsDir) != "" {
			req.ExtraRead = append(req.ExtraRead, spec.ArtifactsDir)
		}
		if spec.Mode == "unmanaged" {
			if root := agentpolicy.DataRoot(cwd, spec.ArtifactsDir); root != "" {
				req.ExtraRead = append(req.ExtraRead, filepath.Join(root, "packs"))
			}
		}
		for _, cr := range spec.CompanionRoots {
			if strings.TrimSpace(cr.Path) == "" {
				continue
			}
			req.ExtraWorktrees = append(req.ExtraWorktrees, sandbox.ExtraWorktree{
				Path:     cr.Path,
				Writable: cr.Writable,
			})
		}
		req.Endpoint = spec.Endpoint.BaseURL
		for _, m := range spec.MCPServers {
			switch m.Transport {
			case "http":
				if m.URL != "" {
					req.HTTPURLs = append(req.HTTPURLs, m.URL)
				}
			case "stdio":
				fields := strings.Fields(m.Command)
				if len(fields) == 0 {
					continue
				}
				p, err := exec.LookPath(fields[0])
				if err != nil {
					continue
				}
				req.Binaries = append(req.Binaries, p)
			}
		}
	}
	return sandbox.Build(req)
}

func (h *Harness) helperBin() (string, error) {
	if h.ExecPath != "" {
		return h.ExecPath, nil
	}
	p, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("workbench-server binary: %w", err)
	}
	return p, nil
}

// harnessAuthSpec returns the ambient login file path (relative to real HOME),
// the target path relative to StateDir (where confined HOME points), and
// whether the harness may refresh/rewrite the file in place.
func harnessAuthSpec(id string) (srcRel, dstRel string, rw bool, ok bool) {
	switch id {
	case "opencode":
		return filepath.Join(".local", "share", "opencode", "auth.json"),
			filepath.Join("data", "opencode", "auth.json"), false, true
	case "claude-code":
		return filepath.Join(".claude", ".credentials.json"),
			filepath.Join(".claude", ".credentials.json"), true, true
	case "antigravity":
		return filepath.Join(".gemini", "antigravity-cli", "antigravity-oauth-token"),
			filepath.Join(".gemini", "antigravity-cli", "antigravity-oauth-token"), true, true
	default:
		return "", "", false, false
	}
}

func (h *Harness) resolvedHarnessAuth() (string, bool) {
	srcRel, _, rw, ok := harnessAuthSpec(h.M.ID)
	if !ok {
		return "", false
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", false
	}
	src := filepath.Join(home, srcRel)
	st, err := os.Stat(src)
	if err != nil || !st.Mode().IsRegular() {
		return "", false
	}
	if resolved, err := filepath.EvalSymlinks(src); err == nil {
		return resolved, rw
	}
	return src, rw
}

func (h *Harness) resolvedClaudeBin() string {
	p, err := exec.LookPath("claude")
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	return p
}

func envHasKey(env []string, key string) bool {
	prefix := key + "="
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			return true
		}
	}
	return false
}

func (h *Harness) authenticate(ctx context.Context, p *proc) error {
	if strings.TrimSpace(h.M.AuthMethod) == "" {
		return nil
	}
	if err := p.conn.Call(ctx, acp.MethodAuthenticate, acp.AuthenticateParams{MethodID: h.M.AuthMethod}, nil); err != nil {
		return fmt.Errorf("%s authenticate (%s): %w%s", h.M.Name, h.M.AuthMethod, err, p.stderr.suffix())
	}
	return nil
}

func proxyURLs() []string {
	var out []string
	for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "https_proxy", "http_proxy"} {
		if v, ok := os.LookupEnv(k); ok && v != "" {
			out = append(out, v)
		}
	}
	return out
}

func absArgFiles(args []string) []string {
	var out []string
	for _, a := range args {
		if !filepath.IsAbs(a) {
			continue
		}
		st, err := os.Stat(a)
		if err != nil || st.IsDir() {
			continue
		}
		out = append(out, a)
	}
	return out
}

func writePolicy(dir string, pol sandbox.Policy) (string, error) {
	f, err := os.CreateTemp(dir, "landlock-*.json")
	if err != nil {
		return "", fmt.Errorf("sandbox policy: %w", err)
	}
	err = json.NewEncoder(f).Encode(pol)
	cerr := f.Close()
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	if cerr != nil {
		_ = os.Remove(f.Name())
		return "", cerr
	}
	return f.Name(), nil
}

// confineEnv points HOME at the harness state dir and drops the ambient
// git config and the ssh agent socket. The socket is not a path Landlock
// can name.
func confineEnv(env []string, stateDir string) []string {
	drop := map[string]bool{
		"HOME": true, "SSH_AUTH_SOCK": true,
		"GIT_CONFIG_GLOBAL": true, "GIT_CONFIG_NOSYSTEM": true,
		"GIT_TERMINAL_PROMPT": true,
	}
	out := make([]string, 0, len(env)+3)
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if drop[k] {
			continue
		}
		out = append(out, kv)
	}
	return append(out,
		"HOME="+stateDir,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_GLOBAL=/dev/null",
	)
}

// StateDirOrTemp is the probe's cwd: the state dir (created on demand).
func (h *Harness) StateDirOrTemp() string {
	_ = os.MkdirAll(h.StateDir(), 0o700)
	return h.StateDir()
}

// --- turn -----------------------------------------------------------------------

// effectKinds are the ACP tool kinds that change something. One of these
// performed without a permission request or a routed client call is an
// unrouted effect (§6.2).
var effectKinds = map[string]bool{"edit": true, "delete": true, "move": true, "execute": true, "fetch": true}

type toolState struct {
	id        string
	kind      string
	title     string
	name      string
	meta      map[string]any
	rawInput  json.RawMessage
	locations []acp.Location
	started   time.Time
	ended     bool
	// autoReview is the harness's auto-review metadata seen on this call
	// (_meta.antigravity.autoReview). Operator visibility only: it never
	// changes the policy decision.
	autoReview map[string]any
}

type turn struct {
	h    *Harness
	spec harness.TurnSpec
	io   harness.TurnIO
	ctx  context.Context

	sessionID  string
	builtinMCP map[string]bool

	mu                 sync.Mutex
	promptCtx          context.Context
	promptCancel       context.CancelFunc
	final              strings.Builder
	tools              map[string]*toolState
	order              []string
	asked              map[string]bool   // toolCallIds the harness asked about
	denied             map[string]string // toolCallIds denied by policy -> reason
	lastDenied         string            // most recent policy denial in the active sub-prompt
	lastDeniedTool     string            // human label for the denied tool call
	lastDeniedFinalLen int               // t.final.Len() at the moment of the denial
	routed             int               // routed client calls this turn
	approved           map[string]bool   // absolute paths an edit permission approved

	terms   map[string]*terminal
	termSeq int
}

// RunTurn runs one prompt turn (§5).
func (h *Harness) RunTurn(ctx context.Context, spec harness.TurnSpec, io harness.TurnIO) (res harness.TurnResult, err error) {
	if spec.Workdir == "" {
		return harness.TurnResult{}, errors.New("acp harness: turn has no worktree")
	}
	builtinMCP := map[string]bool{}
	for _, m := range spec.MCPServers {
		if m.Name == "workbench" {
			for _, name := range m.BuiltinTools {
				if name != "" {
					builtinMCP[name] = true
				}
			}
		}
	}
	t := &turn{h: h, spec: spec, io: io, ctx: ctx, builtinMCP: builtinMCP, tools: map[string]*toolState{}, asked: map[string]bool{}, denied: map[string]string{}, approved: map[string]bool{}, terms: map[string]*terminal{}}
	defer t.releaseTerminals()
	// However this turn ends, what it recorded at the effect gate goes on the
	// record with it: the server persists it, and a harness earns its Settings
	// guarantee from those records rather than from a manifest claim.
	defer func() { res.Effects = t.effects() }()

	if h.firstRunPending() {
		h.log("harness.first_run", map[string]any{"harness": h.M.ID, "thread_id": spec.ThreadID,
			"note": "the harness does its one-time setup on this turn (it may download its own packages)"})
	}
	p, err := h.start(spec.Workdir, h.turnVars(spec), &spec, t.onRequest, t.onNotify)
	if err != nil {
		return harness.TurnResult{}, err
	}
	defer h.stop(p, spec.ThreadID)

	var init acp.InitializeResult
	if err := p.conn.Call(ctx, acp.MethodInitialize, initParams(), &init); err != nil {
		return harness.TurnResult{}, fmt.Errorf("%s initialize: %w%s", h.M.Name, err, p.stderr.suffix())
	}
	version := ""
	if init.AgentInfo != nil {
		version = init.AgentInfo.Version
	}
	res.Version = version

	if err := h.authenticate(ctx, p); err != nil {
		return res, err
	}

	setup, err := t.openSession(p, init.AgentCapabilities)
	if err != nil {
		return res, err
	}
	res.ResumeRef = t.sessionID
	if err := t.selectModel(p, setup.ConfigOptions); err != nil {
		return res, err
	}

	defer t.endPrompt()

	currentPrompt := spec.Prompt
	if compCtx := harness.FormatCompanionPromptContext(spec.CompanionRoots); compCtx != "" {
		currentPrompt = compCtx + "\n\n" + currentPrompt
	}
	if pre := io.Steers(); len(pre) > 0 {
		currentPrompt = joinSteerPrompt(currentPrompt, pre)
	}
	steerCh := io.SteerNotify()

	type promptOut struct {
		r   acp.PromptResult
		err error
	}

	denyRecoveries := 0
	for {
		t.beginPrompt()
		done := make(chan promptOut, 1)
		promptText := currentPrompt
		go func() {
			var r acp.PromptResult
			err := p.conn.Call(context.Background(), acp.MethodSessionPrompt, acp.PromptParams{
				SessionID: t.sessionID,
				Prompt:    []acp.ContentBlock{{Type: "text", Text: promptText}},
			}, &r)
			done <- promptOut{r, err}
		}()

		var (
			out             promptOut
			pendingFollowUp []string
			steered         bool
		)
	waitPrompt:
		for {
			select {
			case out = <-done:
				t.endPrompt()
				break waitPrompt
			case <-ctx.Done():
				// The operator's stop: cancel the prompt turn and give the harness
				// a grace period to answer "cancelled" before the process goes.
				t.endPrompt()
				_ = p.conn.Notify(acp.MethodSessionCancel, acp.CancelParams{SessionID: t.sessionID})
				select {
				case out = <-done:
				case <-time.After(h.CancelGrace):
					out.err = errors.New("did not stop within the grace period")
				}
				t.settleOpenTools("cancelled")
				t.mu.Lock()
				res.Final = t.final.String()
				t.mu.Unlock()
				res.StopReason = acp.StopCancelled
				return res, ctx.Err()
			case <-steerCh:
				lines := io.Steers()
				if len(lines) == 0 {
					continue
				}
				steerText := strings.Join(lines, "\n\n")
				if init.SupportsSteering() {
					steerCtx, cancelSteer := context.WithTimeout(ctx, 10*time.Second)
					var sr acp.SteerResult
					serr := p.conn.Call(steerCtx, acp.MethodSessionSteering, acp.SteerParams{
						SessionID: t.sessionID,
						Prompt:    []acp.ContentBlock{{Type: "text", Text: steerText}},
						Meta:      map[string]any{"steering": map[string]any{"idleBehavior": "promptRequired"}},
					}, &sr)
					cancelSteer()
					if ctx.Err() != nil {
						continue
					}
					if serr == nil && (sr.Outcome == "injected" || sr.Outcome == "startedNewTurn") {
						continue
					}
					if serr == nil && sr.Outcome == "promptRequired" {
						pendingFollowUp = append(pendingFollowUp, lines...)
						continue
					}
					h.log("harness.steer_fallback", map[string]any{
						"harness": h.M.ID,
						"thread":  spec.ThreadID,
						"outcome": sr.Outcome,
						"error":   fmt.Sprint(serr),
					})
				}
				// Universal ACP mid-turn steer: interrupt the in-flight sub-prompt on
				// this session and immediately inject the steer as the next
				// session/prompt on the same sessionId without restarting the harness.
				t.endPrompt()
				_ = p.conn.Notify(acp.MethodSessionCancel, acp.CancelParams{SessionID: t.sessionID})
				select {
				case out = <-done:
				case <-ctx.Done():
					select {
					case <-done:
					case <-time.After(h.CancelGrace):
					}
					t.settleOpenTools("cancelled")
					t.mu.Lock()
					res.Final = t.final.String()
					t.mu.Unlock()
					res.StopReason = acp.StopCancelled
					return res, ctx.Err()
				case <-time.After(h.steerYieldGrace()):
					// A slow agent (Antigravity tool calls / thinking phases)
					// has not answered session/cancel within the yield window.
					// That must NOT hard-fail the whole turn: send one more
					// cancel and wait out KillGrace on top of the window — the
					// same ceiling an operator stop gets, doubled. Only if the
					// prompt still has not ended report the yield failure; an
					// operator stop stays responsive on every branch below.
					h.log("harness.steer_yield_slow", map[string]any{
						"harness": h.M.ID,
						"thread":  spec.ThreadID,
						"grace":   h.steerYieldGrace().String(),
						"kill":    h.KillGrace.String(),
					})
					_ = p.conn.Notify(acp.MethodSessionCancel, acp.CancelParams{SessionID: t.sessionID})
					select {
					case out = <-done:
					case <-ctx.Done():
						select {
						case <-done:
						case <-time.After(h.CancelGrace):
						}
						t.settleOpenTools("cancelled")
						t.mu.Lock()
						res.Final = t.final.String()
						t.mu.Unlock()
						res.StopReason = acp.StopCancelled
						return res, ctx.Err()
					case <-time.After(h.KillGrace):
						t.settleOpenTools("steered")
						t.mu.Lock()
						res.Final = t.final.String()
						t.mu.Unlock()
						return res, fmt.Errorf("%s did not yield to steer within %s (plus %s grace after a second cancel)",
							h.M.Name, h.steerYieldGrace(), h.KillGrace)
					}
				}
				t.settleOpenTools("steered")
				pendingFollowUp = append(pendingFollowUp, lines...)
				if more := io.Steers(); len(more) > 0 {
					pendingFollowUp = append(pendingFollowUp, more...)
				}
				steered = true
				break waitPrompt
			}
		}

		if steered {
			t.separateSteeredText()
			currentPrompt = strings.Join(pendingFollowUp, "\n\n")
			continue
		}

		t.settleOpenTools("the turn ended before the call reported a result")
		if out.err != nil {
			t.mu.Lock()
			res.Final = t.final.String()
			t.mu.Unlock()
			return res, fmt.Errorf("%s prompt: %w%s", h.M.Name, out.err, p.stderr.suffix())
		}
		res.StopReason = out.r.StopReason
		switch out.r.StopReason {
		case acp.StopEndTurn:
			if more := io.Steers(); len(more) > 0 {
				pendingFollowUp = append(pendingFollowUp, more...)
			}
			t.mu.Lock()
			res.Final = t.final.String()
			lastDenied := t.lastDenied
			lastDeniedTool := t.lastDeniedTool
			lastDeniedFinalLen := t.lastDeniedFinalLen
			t.mu.Unlock()
			if lastDeniedFinalLen > len(res.Final) {
				lastDeniedFinalLen = len(res.Final)
			}
			silentAfterDeny := lastDenied != "" && strings.TrimSpace(res.Final[lastDeniedFinalLen:]) == ""
			if len(pendingFollowUp) > 0 {
				t.separateSteeredText()
				if silentAfterDeny {
					currentPrompt = formatDenyRecoveryPrompt(lastDeniedTool, lastDenied, spec.Workdir) + "\n\n" + strings.Join(pendingFollowUp, "\n\n")
				} else {
					currentPrompt = strings.Join(pendingFollowUp, "\n\n")
				}
				continue
			}
			if silentAfterDeny {
				maxRec := h.maxDenyRecoveries()
				if denyRecoveries < maxRec {
					denyRecoveries++
					h.log("harness.deny_recover", map[string]any{
						"harness":   h.M.ID,
						"thread_id": spec.ThreadID,
						"attempt":   denyRecoveries,
						"max":       maxRec,
						"tool":      lastDeniedTool,
						"reason":    lastDenied,
					})
					t.separateSteeredText()
					currentPrompt = formatDenyRecoveryPrompt(lastDeniedTool, lastDenied, spec.Workdir)
					continue
				}
				return res, fmt.Errorf("%s ended without a reply after policy denied a tool call (%s)", h.M.Name, lastDenied)
			}
			return res, nil
		case acp.StopCancelled:
			t.mu.Lock()
			res.Final = t.final.String()
			t.mu.Unlock()
			return res, errors.New("the harness cancelled the turn")
		default:
			// max_tokens / max_turn_requests / refusal: the turn ended, and the
			// reason is on the record and in the error, never a silent "done".
			t.mu.Lock()
			res.Final = t.final.String()
			t.mu.Unlock()
			return res, fmt.Errorf("%s stopped: %s", h.M.Name, out.r.StopReason)
		}
	}
}

// ForkSession branches the source session natively (ACP session/fork) and
// returns the child sessionId the agent minted. It never replays transcript
// text, so a fork is not a turn: no prompt, no policy decisions, no frames.
func (h *Harness) ForkSession(ctx context.Context, spec harness.ForkSpec) (string, error) {
	if strings.TrimSpace(spec.SourceResumeRef) == "" {
		return "", errors.New("acp harness: fork has no source session")
	}
	if strings.TrimSpace(spec.Workdir) == "" {
		return "", errors.New("acp harness: fork has no worktree")
	}
	// The same turn shape RunTurn would use, so the manifest's vars render
	// identically and the harness starts in the same configuration.
	turnSpec := harness.TurnSpec{
		ThreadID:       spec.ThreadID,
		Workdir:        spec.Workdir,
		ArtifactsDir:   spec.ArtifactsDir,
		CompanionRoots: spec.CompanionRoots,
		Model:          spec.Model,
		Effort:         spec.Effort,
		Endpoint:       spec.Endpoint,
		ResumeRef:      spec.SourceResumeRef,
		MCPServers:     spec.MCPServers,
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	p, err := h.start(spec.Workdir, h.turnVars(turnSpec), &turnSpec, nil, nil)
	if err != nil {
		return "", err
	}
	defer h.stop(p, spec.ThreadID)

	var init acp.InitializeResult
	if err := p.conn.Call(ctx, acp.MethodInitialize, initParams(), &init); err != nil {
		return "", fmt.Errorf("%s initialize: %w%s", h.M.Name, err, p.stderr.suffix())
	}
	if !init.AgentCapabilities.CanFork() {
		return "", harness.ErrForkUnsupported
	}
	if err := h.authenticate(ctx, p); err != nil {
		return "", err
	}
	var setup acp.SessionSetup
	if err := p.conn.Call(ctx, acp.MethodSessionFork, acp.ForkSessionParams{
		SessionID:  spec.SourceResumeRef,
		Cwd:        spec.Workdir,
		MCPServers: buildACPMCPServers(h, spec.MCPServers),
	}, &setup); err != nil {
		return "", fmt.Errorf("%s session/fork: %w%s", h.M.Name, err, p.stderr.suffix())
	}
	if strings.TrimSpace(setup.SessionID) == "" {
		return "", fmt.Errorf("%s session/fork: empty sessionId", h.M.Name)
	}
	return setup.SessionID, nil
}

func joinSteerPrompt(base string, steers []string) string {
	if len(steers) == 0 {
		return base
	}
	if strings.TrimSpace(base) == "" {
		return strings.Join(steers, "\n\n")
	}
	return base + "\n\n" + strings.Join(steers, "\n\n")
}

func (t *turn) beginPrompt() {
	t.mu.Lock()
	if t.promptCancel != nil {
		t.promptCancel()
	}
	t.lastDenied = ""
	t.lastDeniedTool = ""
	t.lastDeniedFinalLen = 0
	t.promptCtx, t.promptCancel = context.WithCancel(t.ctx)
	t.mu.Unlock()
}

func (t *turn) recordDeny(callID, toolLabel, why string) {
	why = strings.TrimSpace(why)
	if why == "" {
		why = "not allowed"
	}
	toolLabel = sanitizeSingleLine(toolLabel, 200)
	t.mu.Lock()
	t.lastDenied = why
	t.lastDeniedTool = toolLabel
	t.lastDeniedFinalLen = t.final.Len()
	if callID != "" {
		t.denied[callID] = why
	}
	t.mu.Unlock()
}

func sanitizeSingleLine(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	if maxLen > 0 {
		if runes := []rune(s); len(runes) > maxLen {
			s = strings.TrimSpace(string(runes[:maxLen])) + "…"
		}
	}
	return s
}

func describeDeniedCall(name, title, kind string, raw json.RawMessage) string {
	label := strings.TrimSpace(name)
	if label == "" {
		label = strings.TrimSpace(title)
	}
	if label == "" {
		label = strings.TrimSpace(kind)
	}
	if label == "" {
		label = "tool"
	}
	label = sanitizeSingleLine(label, 80)
	if paths := rawPaths(raw); len(paths) > 0 {
		return sanitizeSingleLine(label+" on "+paths[0], 200)
	}
	if cmd := rawString(raw, "command", "cmd", "commandLine", "command_line"); cmd != "" {
		return sanitizeSingleLine(label+": "+sanitizeSingleLine(cmd, 120), 200)
	}
	return label
}

func formatDenyRecoveryPrompt(toolLabel, reason, workdir string) string {
	var b strings.Builder
	b.WriteString("[Workbench policy] Your previous tool call")
	if toolLabel != "" {
		b.WriteString(" (")
		b.WriteString(toolLabel)
		b.WriteString(")")
	}
	b.WriteString(" was denied: ")
	b.WriteString(reason)
	b.WriteString(".\n")
	b.WriteString("Do not retry that exact denied call. Continue your task using an allowed path inside your current worktree")
	if strings.TrimSpace(workdir) != "" {
		b.WriteString(" (")
		b.WriteString(strings.TrimSpace(workdir))
		b.WriteString(")")
	}
	b.WriteString(" or another allowed tool, or reply to the user if you cannot proceed without it.")
	return b.String()
}

func (t *turn) endPrompt() {
	t.mu.Lock()
	cancel := t.promptCancel
	t.promptCancel = nil
	t.promptCtx = nil
	t.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (t *turn) requestCtx() context.Context {
	t.mu.Lock()
	ctx := t.promptCtx
	t.mu.Unlock()
	if ctx != nil {
		return ctx
	}
	return t.ctx
}

func (t *turn) separateSteeredText() {
	t.mu.Lock()
	cur := t.final.String()
	var sep string
	if cur != "" && !strings.HasSuffix(cur, "\n\n") {
		if strings.HasSuffix(cur, "\n") {
			sep = "\n"
		} else {
			sep = "\n\n"
		}
		t.final.WriteString(sep)
	}
	t.mu.Unlock()
	if sep != "" {
		t.io.Text(sep)
	}
}

func (h *Harness) turnVars(spec harness.TurnSpec) harness.Vars {
	return harness.Vars{
		"state_dir": h.StateDir(), "workdir": spec.Workdir, "thread_id": spec.ThreadID,
		"model": configModelName(h.M.ModelPrefix, spec.Model), "effort": spec.Effort,
		"endpoint.base_url": spec.Endpoint.BaseURL, "endpoint.api_key": spec.Endpoint.Key,
	}
}

// linkOpenCodeAuth lets the harness read the operator's OpenCode login
// without storing sessions in their TUI data dir. Credentials live in
// ~/.local/share/opencode/auth.json (Go, Zen). XDG_DATA_HOME points at the
// harness state dir, so a symlink is the whole bridge. A login the operator
// already made is left in place.
func harnessAuthPresent(id string) bool {
	srcRel, _, _, ok := harnessAuthSpec(id)
	if !ok {
		return false
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	st, err := os.Stat(filepath.Join(home, srcRel))
	return err == nil && st.Mode().IsRegular() && st.Size() > 0
}

// openCodeInstructionFile is loaded by the builtin manifest's instructions
// list. One refusal is not a reason to end the turn, and this process is
// not the operator's desktop.
const openCodeInstructionFile = "workbench.md"

const openCodeInstructionText = `# Workbench session

You are running inside the Workbench server, in this thread's worktree. This machine is not the operator's desktop. It does not have their home directory or the T3 thread list.

A refused tool call refuses that one call. Keep working on the request. Say what was refused and try a path you are allowed to use. Do not end the turn on the first refusal.

You may read the server's other project checkouts and thread worktrees (the projects and worktrees directories next to this worktree). Do not read the server database, login files, or credential paths. Writes stay in this thread's worktree unless a shell command was allowed.
`

func (h *Harness) writeOpenCodeInstructions() {
	if h.M.ID != "opencode" {
		return
	}
	dir := h.StateDir()
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		h.log("harness.instructions", map[string]any{"harness": h.M.ID, "error": err.Error()})
		return
	}
	path := filepath.Join(dir, openCodeInstructionFile)
	body := []byte(openCodeInstructionText)
	if cur, err := os.ReadFile(path); err == nil && bytes.Equal(cur, body) {
		return
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		h.log("harness.instructions", map[string]any{"harness": h.M.ID, "error": err.Error()})
	}
}

func (t *turn) mcpServers() []acp.MCPServer {
	return buildACPMCPServers(t.h, t.spec.MCPServers)
}

// buildACPMCPServers converts the turn's MCP servers into the ACP wire shape.
// Shared by a turn's session/new|resume|load and by ForkSession's session/fork
// so a fork hands the agent exactly the servers a turn would have.
func buildACPMCPServers(h *Harness, servers []harness.MCPServer) []acp.MCPServer {
	out := []acp.MCPServer{}
	for _, s := range servers {
		switch s.Transport {
		case "http":
			hdrs := make([]acp.HTTPHeader, 0, len(s.Headers))
			if len(s.Headers) > 0 {
				keys := make([]string, 0, len(s.Headers))
				for k := range s.Headers {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, k := range keys {
					hdrs = append(hdrs, acp.HTTPHeader{Name: k, Value: s.Headers[k]})
				}
			}
			out = append(out, acp.MCPServer{Type: "http", Name: s.Name, URL: s.URL, Headers: hdrs})
		case "stdio":
			fields := strings.Fields(s.Command)
			if len(fields) == 0 {
				continue
			}
			bin, err := exec.LookPath(fields[0])
			if err != nil {
				h.log("harness.mcp_skipped", map[string]any{"harness": h.M.ID, "server": s.Name, "error": err.Error()})
				continue
			}
			out = append(out, acp.MCPServer{Name: s.Name, Command: bin, Args: fields[1:], Env: []acp.EnvVariable{}})
		}
	}
	return out
}

// openSession resumes the thread's harness session when it can, and says so
// loudly when it cannot (§5.1).
func (t *turn) openSession(p *proc, caps acp.AgentCapabilities) (acp.SessionSetup, error) {
	var setup acp.SessionSetup
	if ref := t.spec.ResumeRef; ref != "" {
		var err error
		switch {
		case caps.CanResume():
			err = p.conn.Call(t.ctx, acp.MethodSessionResume, acp.ResumeSessionParams{SessionID: ref, Cwd: t.spec.Workdir, MCPServers: t.mcpServers()}, &setup)
		case caps.LoadSession:
			err = p.conn.Call(t.ctx, acp.MethodSessionLoad, acp.ResumeSessionParams{SessionID: ref, Cwd: t.spec.Workdir, MCPServers: t.mcpServers()}, &setup)
		default:
			err = errors.New("the harness cannot resume sessions")
		}
		if err == nil {
			t.sessionID = ref
			return setup, nil
		}
		t.h.log("harness.context_reset", map[string]any{"harness": t.h.M.ID, "thread_id": t.spec.ThreadID, "error": err.Error()})
		t.notice("context reset", "could not resume the harness session ("+err.Error()+"); this turn starts a new one without the earlier turns")
	}
	if err := p.conn.Call(t.ctx, acp.MethodSessionNew, acp.NewSessionParams{Cwd: t.spec.Workdir, MCPServers: t.mcpServers()}, &setup); err != nil {
		return setup, fmt.Errorf("%s session/new: %w%s", t.h.M.Name, err, p.stderr.suffix())
	}
	t.sessionID = setup.SessionID
	return setup, nil
}

// configModelName is the bare lane the manifest's workbench provider
// declares. A provider/model id (opencode/big-pickle) is not a lane, so the
// slot stays a placeholder and does not hide the harness's own catalog.
func configModelName(prefix, model string) string {
	if prefix != "" && strings.HasPrefix(model, prefix) {
		return strings.TrimPrefix(model, prefix)
	}
	if strings.Contains(model, "/") {
		return "_lane"
	}
	return model
}

// harnessModelID is the value session/set_config_option receives. A bare
// lane takes the manifest prefix (worker → workbench/worker). An id that
// already names a provider is sent unchanged.
func harnessModelID(prefix, model string) string {
	if model == "" || strings.Contains(model, "/") {
		return model
	}
	return prefix + model
}

// selectModel sets the thread's model through the harness's own model
// selector when it has one. A model the harness does not offer is an error.
func (t *turn) selectModel(p *proc, opts []acp.ConfigOption) error {
	if t.spec.Model == "" {
		return nil
	}
	want := harnessModelID(t.h.M.ModelPrefix, t.spec.Model)
	for _, o := range opts {
		if o.Category != "model" && o.ID != "model" {
			continue
		}
		var cur string
		_ = json.Unmarshal(o.CurrentValue, &cur)
		if cur == want {
			return nil
		}
		if err := p.conn.Call(t.ctx, acp.MethodSetConfigOption, acp.SetConfigOptionParams{SessionID: t.sessionID, ConfigID: o.ID, Value: want}, nil); err != nil {
			return fmt.Errorf("%s: select model %s: %w", t.h.M.Name, want, err)
		}
		return nil
	}
	return nil
}

// Models is the harness's own model selector, from a short session/new.
// A successful list is cached for the probe interval and refreshed
// stale-while-revalidate on subsequent calls so POST /messages never stalls on
// a cold ACP subprocess once warmed. InvalidateCache resets the cache so the
// next call blocks for fresh data (e.g. immediately after re-auth).
func (h *Harness) Models(ctx context.Context) ([]harness.ModelChoice, error) {
	h.mu.Lock()
	if !h.modelsAt.IsZero() {
		out := append([]harness.ModelChoice(nil), h.models...)
		stale := time.Since(h.modelsAt) >= h.probeTTL
		startRefresh := stale && !h.modelsRefreshing
		gen := h.modelsGen
		if startRefresh {
			h.modelsRefreshing = true
		}
		h.mu.Unlock()
		if startRefresh {
			go h.refreshModelsAsync(gen)
		}
		return out, nil
	}
	gen := h.modelsGen
	fetch := h.fetchModelsFn
	h.mu.Unlock()

	if fetch == nil {
		fetch = h.fetchModels
	}
	choices, err := fetch(ctx)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	if h.modelsGen == gen {
		h.models = append([]harness.ModelChoice(nil), choices...)
		h.modelsAt = time.Now()
	}
	h.mu.Unlock()
	return choices, nil
}

func (h *Harness) refreshModelsAsync(gen uint64) {
	h.mu.Lock()
	fetch := h.fetchModelsFn
	h.mu.Unlock()
	if fetch == nil {
		fetch = h.fetchModels
	}
	choices, err := fetch(context.Background())
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.modelsGen != gen {
		return
	}
	h.modelsRefreshing = false
	if err != nil {
		return
	}
	h.models = append([]harness.ModelChoice(nil), choices...)
	h.modelsAt = time.Now()
}

func (h *Harness) fetchModels(ctx context.Context) ([]harness.ModelChoice, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	vars := h.probeVars()
	vars["model"] = "_lane"
	p, err := h.start(h.StateDirOrTemp(), vars, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	defer h.stop(p, "")
	if err := p.conn.Call(ctx, acp.MethodInitialize, initParams(), &acp.InitializeResult{}); err != nil {
		return nil, fmt.Errorf("%s initialize: %w%s", h.M.Name, err, p.stderr.suffix())
	}
	if err := h.authenticate(ctx, p); err != nil {
		return nil, err
	}
	var setup acp.SessionSetup
	if err := p.conn.Call(ctx, acp.MethodSessionNew, acp.NewSessionParams{Cwd: h.StateDirOrTemp(), MCPServers: []acp.MCPServer{}}, &setup); err != nil {
		return nil, fmt.Errorf("%s session/new: %w%s", h.M.Name, err, p.stderr.suffix())
	}
	return modelChoices(setup.ConfigOptions), nil
}

func modelChoices(opts []acp.ConfigOption) []harness.ModelChoice {
	var out []harness.ModelChoice
	for _, o := range opts {
		if o.Category != "model" && o.ID != "model" {
			continue
		}
		var options []struct {
			Value string `json:"value"`
			Name  string `json:"name"`
		}
		if len(o.Options) > 0 {
			_ = json.Unmarshal(o.Options, &options)
		}
		for _, opt := range options {
			if opt.Value == "" || strings.HasSuffix(opt.Value, "/_lane") {
				continue
			}
			name := opt.Name
			if name == "" {
				name = opt.Value
			}
			out = append(out, harness.ModelChoice{Value: opt.Value, Name: name})
		}
		return out
	}
	return out
}

// notice puts a visible, failed tool line in the transcript: the way a
// driver says something went differently than asked, without new frames.
func (t *turn) notice(tool, text string) {
	id := fmt.Sprintf("acp:notice:%d", time.Now().UnixNano())
	t.io.ToolStart(harness.ToolStart{CallID: id, Tool: tool, ArgsExcerpt: text})
	t.io.ToolEnd(harness.ToolEnd{CallID: id, Tool: tool, OK: false, ResultExcerpt: text, Summary: text})
}

// --- session/update ---------------------------------------------------------------

func (t *turn) onNotify(method string, params json.RawMessage) {
	if method != acp.MethodSessionUpdate {
		return
	}
	var n acp.SessionNotification
	if err := json.Unmarshal(params, &n); err != nil {
		return
	}
	u := n.Update
	switch u.SessionUpdate {
	case acp.UpdateAgentMessageChunk:
		if txt := u.TextOf(); txt != "" {
			t.mu.Lock()
			t.final.WriteString(txt)
			t.mu.Unlock()
			t.io.Text(txt)
		}
	case acp.UpdateAgentThoughtChunk:
		if txt := u.TextOf(); txt != "" {
			t.io.Thought(txt)
		}
	case acp.UpdateToolCall:
		t.toolCall(u)
	case acp.UpdateToolCallUpdate:
		t.toolUpdate(u)
	case acp.UpdatePlan:
		p := harness.Plan{}
		for _, e := range u.Entries {
			p.Entries = append(p.Entries, harness.PlanEntry{Content: e.Content, Status: e.Status})
		}
		t.io.Plan(p)
	}
}

func (t *turn) toolName(st *toolState) string {
	if mcp := t.builtinMCPTool(st.title, st.name, st.meta, st.rawInput); mcp != "" {
		return mcp
	}
	if st.name != "" && !strings.ContainsAny(st.name, " /") {
		return st.name
	}
	if st.title != "" && !strings.ContainsAny(st.title, " /") {
		return st.title // OpenCode titles calls by tool name: bash, write, read
	}
	if st.kind != "" {
		return st.kind
	}
	return "tool"
}

func (t *turn) toolCall(u acp.SessionUpdate) {
	t.mu.Lock()
	st, seen := t.tools[u.ToolCallID]
	if !seen {
		st = &toolState{id: u.ToolCallID, started: time.Now()}
		t.tools[u.ToolCallID] = st
		t.order = append(t.order, u.ToolCallID)
	}
	mergeTool(st, u)
	start := harness.ToolStart{CallID: "acp:" + st.id, Tool: t.toolName(st), ArgsExcerpt: string(st.rawInput), AutoReview: cloneAnyMap(st.autoReview)}
	t.mu.Unlock()
	if !seen {
		t.io.ToolStart(start)
	}
	if u.Status == acp.ToolCompleted || u.Status == acp.ToolFailed {
		t.endTool(st, u)
	}
}

func (t *turn) toolUpdate(u acp.SessionUpdate) {
	t.mu.Lock()
	st, ok := t.tools[u.ToolCallID]
	if !ok {
		st = &toolState{id: u.ToolCallID, started: time.Now()}
		t.tools[u.ToolCallID] = st
		t.order = append(t.order, u.ToolCallID)
	}
	mergeTool(st, u)
	start := harness.ToolStart{CallID: "acp:" + st.id, Tool: t.toolName(st), ArgsExcerpt: string(st.rawInput), AutoReview: cloneAnyMap(st.autoReview)}
	t.mu.Unlock()
	if !ok {
		t.io.ToolStart(start)
	}
	if u.Status == acp.ToolCompleted || u.Status == acp.ToolFailed {
		t.endTool(st, u)
	}
}

// cloneAnyMap returns a shallow copy of m (nil when m is nil or empty) so a
// frame handed to the mapper never aliases the driver's own state.
func cloneAnyMap(m map[string]any) map[string]any {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func mergeTool(st *toolState, u acp.SessionUpdate) {
	if u.Kind != "" {
		st.kind = u.Kind
	}
	if u.Title != "" {
		st.title = u.Title
	}
	if u.Name != "" {
		st.name = u.Name
	}
	if len(u.Meta) > 0 {
		st.meta = u.Meta
	}
	if ar := acp.ExtractAutoReview(u.Meta); ar != nil {
		st.autoReview = ar
	}
	if len(u.RawInput) > 0 && string(u.RawInput) != "null" {
		st.rawInput = u.RawInput
	}
	if len(u.Locations) > 0 {
		st.locations = u.Locations
	}
}

func rawString(raw json.RawMessage, keys ...string) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	// Case-insensitive fallback so PascalCase inputs from harnesses such as
	// Antigravity (CommandLine, Path, TargetFile, AbsolutePath, Url) match.
	for _, k := range keys {
		want := strings.ToLower(k)
		for mk, mv := range m {
			if strings.ToLower(mk) == want {
				if s, ok := mv.(string); ok && s != "" {
					return s
				}
			}
		}
	}
	return ""
}

func (t *turn) endTool(st *toolState, u acp.SessionUpdate) {
	t.mu.Lock()
	if st.ended {
		t.mu.Unlock()
		return
	}
	st.ended = true
	unrouted := effectKinds[st.kind] && !t.asked[st.id]
	denyWhy := t.denied[st.id]
	autoReview := cloneAnyMap(st.autoReview)
	t.mu.Unlock()

	summary := ""
	for _, c := range u.ToolContents() {
		if c.Content != nil && c.Content.Text != "" {
			summary = c.Content.Text
			break
		}
		if c.Type == "diff" && c.Path != "" {
			summary = "edited " + c.Path
		}
	}
	if summary == "" && len(u.RawOutput) > 0 {
		summary = rawString(u.RawOutput, "output", "stdout", "result")
	}
	if summary == "" && u.Status != acp.ToolCompleted && denyWhy != "" {
		summary = "policy denied: " + denyWhy
	}
	path := rawString(st.rawInput, "filePath", "path", "filepath", "targetFile", "target_file", "absolutePath", "absolute_path")
	if path == "" && len(st.locations) > 0 && st.kind != "execute" {
		// A shell call's location is its cwd: not the evidence. The
		// command is.
		path = st.locations[0].Path
	}
	if rel, err := filepath.Rel(t.spec.Workdir, path); err == nil && path != "" && !strings.HasPrefix(rel, "..") {
		path = rel
	}
	t.io.ToolEnd(harness.ToolEnd{
		CallID:        "acp:" + st.id,
		Tool:          t.toolName(st),
		OK:            u.Status == acp.ToolCompleted,
		ResultExcerpt: summary,
		DurationMS:    time.Since(st.started).Milliseconds(),
		Summary:       summary,
		Command:       rawString(st.rawInput, "command", "cmd", "commandLine", "command_line"),
		Path:          path,
		Unrouted:      unrouted,
		AutoReview:    autoReview,
	})
	if unrouted {
		t.io.Unrouted(harness.Unrouted{CallID: "acp:" + st.id, Kind: st.kind, Title: st.title})
	}
}

// settleOpenTools ends every call the harness never closed (a cancel, or a
// harness that marked nothing): the transcript never shows a call running
// after its turn ended.
func (t *turn) settleOpenTools(why string) {
	t.mu.Lock()
	var open []*toolState
	for _, id := range t.order {
		if st := t.tools[id]; !st.ended {
			open = append(open, st)
		}
	}
	t.mu.Unlock()
	for _, st := range open {
		t.mu.Lock()
		st.ended = true
		denyWhy := t.denied[st.id]
		autoReview := cloneAnyMap(st.autoReview)
		t.mu.Unlock()
		msg := why
		if denyWhy != "" {
			msg = "policy denied: " + denyWhy
		}
		t.io.ToolEnd(harness.ToolEnd{CallID: "acp:" + st.id, Tool: t.toolName(st), OK: false, ResultExcerpt: msg, Summary: msg, DurationMS: time.Since(st.started).Milliseconds(), AutoReview: autoReview})
	}
}

// effects reports what this turn recorded at the effect gate, in the two ways
// a guarantee is earned: effects the harness asked about and Workbench
// answered, and effects Workbench performed itself through TurnIO.Decide.
// Unrouted effects are not counted here: they are already on the record, on the
// tool line and as a harness.unrouted_effect event, and they outrank both.
func (t *turn) effects() harness.TurnEffects {
	t.mu.Lock()
	defer t.mu.Unlock()
	asked := 0
	for _, ok := range t.asked {
		if ok {
			asked++
		}
	}
	return harness.TurnEffects{Asked: asked, Routed: t.routed}
}

// --- client requests (agent → Workbench) -----------------------------------------

func (t *turn) onRequest(_ context.Context, method string, params json.RawMessage) (any, *acp.RPCError) {
	// Decisions run on the active sub-prompt's context: an operator stop or a
	// mid-turn steer cancel unblocks any permission still waiting on a held card
	// (answering "cancelled").
	ctx := t.requestCtx()
	switch method {
	case acp.MethodRequestPermission:
		return t.permission(ctx, params)
	case acp.MethodReadTextFile:
		return t.readFile(ctx, params)
	case acp.MethodWriteTextFile:
		return t.writeFile(ctx, params)
	case acp.MethodTerminalCreate:
		return t.termCreate(ctx, params)
	case acp.MethodTerminalOutput, acp.MethodTerminalWait, acp.MethodTerminalKill, acp.MethodTerminalRelease:
		return t.termOp(ctx, method, params)
	}
	return nil, &acp.RPCError{Code: acp.CodeMethodNotFound, Message: "workbench does not provide " + method}
}

func badParams(err error) *acp.RPCError {
	return &acp.RPCError{Code: acp.CodeInvalidParams, Message: err.Error()}
}

func denied(reason string) *acp.RPCError {
	return &acp.RPCError{Code: -32000, Message: "policy denied: " + reason}
}

// effectFor maps a harness tool call onto the policy's tool vocabulary, so
// the same tier table applies (§6.1).
//
// OpenCode asks twice when a shell command touches a path outside the
// worktree. The first ask is kind "other" (external_directory) and carries
// the command plus the directories. That has to classify as exec, or it
// lands as an unclassified hold and the following execute ask can deny the
// same command after the operator approved it. Directories and patterns are
// appended to the command so a secret path is part of the classification
// even when the command text omits it. A kind "execute" ask is the command
// alone: OpenCode's cwd is not an extra path.
func (t *turn) effectFor(kind string, raw json.RawMessage) agentpolicy.Effect {
	return t.effectForCall(kind, "", "", nil, raw)
}

func builtinMCPEffect(mcpTool string, raw json.RawMessage) agentpolicy.Effect {
	args := map[string]any{}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m != nil {
		args = m
	}
	// If this came through a wrapper like call_mcp_tool({ServerName, ToolName, Arguments}),
	// unwrap Arguments so tieredPolicy sees the real tool arguments.
	if inner, ok := args["Arguments"].(map[string]any); ok {
		args = inner
	} else if inner, ok := args["arguments"].(map[string]any); ok {
		args = inner
	}
	return agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: mcpTool, Args: args}
}

func isNativeACPKind(kind string) bool {
	switch kind {
	case "execute", "bash", "shell", "edit", "delete", "move", "read", "search", "fetch":
		return true
	}
	return false
}

func (t *turn) effectForCall(kind, title, name string, meta map[string]any, raw json.RawMessage) agentpolicy.Effect {
	// Check unambiguous built-in Workbench MCP tool identifiers FIRST so tools
	// like host_exec (which carry a "command" arg) classify under their own
	// dedicated policy rule instead of being misrouted to sandboxed exec/read.
	if mcpTool := t.classifiedBuiltinMCP(kind, title, name, meta, raw); mcpTool != "" {
		return builtinMCPEffect(mcpTool, raw)
	}
	switch kind {
	case "execute", "bash", "shell":
		return execEffect(raw, false)
	case "edit", "delete", "move":
		return agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "edit", Args: map[string]any{"path": rawString(raw, "filePath", "filepath", "path", "targetFile", "target_file", "absolutePath", "absolute_path")}}
	case "read", "search":
		return readEffect(rawPaths(raw))
	case "fetch":
		return agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "http", Args: map[string]any{"url": rawString(raw, "url")}}
	default:
		if rawString(raw, "command", "cmd", "commandLine", "command_line") != "" {
			return execEffect(raw, true)
		}
		if paths := rawPaths(raw); len(paths) > 0 {
			return readEffect(paths)
		}
		if mcpTool := t.builtinMCPToolMatch(title, name, meta, raw, true, false); mcpTool != "" {
			return builtinMCPEffect(mcpTool, raw)
		}
		args := map[string]any{}
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		if m != nil {
			args = m
		}
		return agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "acp." + kind, Args: args}
	}
}

// classifiedBuiltinMCP names the built-in Workbench MCP tool a call should be
// classified as. It decides only which policy rule applies — the call is
// still gated by Decide — so it may read the title; delegatedBuiltinMCP, which
// skips the gate, may not.
func (t *turn) classifiedBuiltinMCP(kind, title, name string, meta map[string]any, raw json.RawMessage) string {
	if len(t.builtinMCP) == 0 {
		return ""
	}
	// Native Antigravity shell calls carry CommandLine; no Workbench MCP tool uses it.
	if rawString(raw, "commandLine", "command_line") != "" {
		return ""
	}
	return t.builtinMCPToolMatch(title, name, meta, raw, false, isNativeACPKind(kind))
}

// delegatedBuiltinMCP reports the built-in Workbench MCP tool name when an ACP
// permission request unambiguously targets Workbench's loopback MCP server
// (mcp_bridge.go), where tieredPolicy is enforced server-side. Native shell/file
// calls (e.g. Antigravity run_command with CommandLine or an LLM-supplied
// toolSummary) and external MCP servers MUST return "".
//
// A hit here skips the ACP-layer policy decision entirely, so a wrong hit on a
// native call is an ungated effect: nothing downstream re-checks it. The match
// therefore only trusts evidence the model cannot write:
//
//   - the harness-set name field and _meta tool names always count;
//   - the call_mcp_tool wrapper ({ServerName, ToolName, Arguments}) counts only
//     when the request carries no top-level command, path, or URL of its own —
//     wrapper keys tacked onto a native shell call are not a wrapper;
//   - the title counts only when the request could not be a native effect at
//     all (a non-native kind with no top-level command, path, or URL). Harnesses
//     commonly put the command text or a model-written description in the
//     title, so a title token such as "mcp_workbench_host_exec" proves nothing.
//
// A call that fails these tests is not refused: it falls through to
// effectForCall + Decide, which still classifies it under the built-in tool's
// own rule and gates it at this layer.
func (t *turn) delegatedBuiltinMCP(kind, title, name string, meta map[string]any, raw json.RawMessage) string {
	if len(t.builtinMCP) == 0 {
		return ""
	}
	nativeShaped := isNativeACPKind(kind) || rawNamesNativeEffect(raw)
	if nativeShaped {
		if rawString(raw, "serverName", "server_name") != "" && rawNamesNativeEffect(raw) {
			return ""
		}
		title = ""
	}
	// On native effect kinds (execute/edit/read/fetch), require an explicit
	// Workbench server identifier (ServerName="workbench" or mcp_workbench_* prefix).
	return t.builtinMCPToolMatch(title, name, meta, raw, false, isNativeACPKind(kind))
}

// rawNamesNativeEffect reports whether a permission request's top-level input
// names something a native tool acts on: a command, a file path, or a URL.
func rawNamesNativeEffect(raw json.RawMessage) bool {
	if rawString(raw, "command", "cmd", "commandLine", "command_line", "url") != "" {
		return true
	}
	return len(rawPaths(raw)) > 0
}

// builtinMCPTool extracts a known built-in Workbench MCP tool name from an ACP
// tool call's metadata, name, title, or call_mcp_tool rawInput so permission
// prompts for Workbench's own MCP tools classify under the tool's real policy
// rule instead of falling into acp.other / unclassified.
func (t *turn) builtinMCPTool(title, name string, meta map[string]any, raw json.RawMessage) string {
	return t.builtinMCPToolMatch(title, name, meta, raw, true, false)
}

func (t *turn) builtinMCPToolMatch(title, name string, meta map[string]any, raw json.RawMessage, allowBareProseToken, requireExplicitServer bool) string {
	if len(t.builtinMCP) == 0 {
		return ""
	}
	matchPrefixed := func(candidate string) string {
		c := strings.TrimSpace(candidate)
		for _, prefix := range []string{"mcp__workbench__", "mcp_workbench_", "workbench:", "workbench/", "workbench."} {
			if strings.HasPrefix(c, prefix) {
				rest := strings.TrimPrefix(c, prefix)
				if t.builtinMCP[rest] {
					return rest
				}
			}
		}
		return ""
	}
	match := func(candidate string) string {
		c := strings.TrimSpace(candidate)
		if c == "" {
			return ""
		}
		if !requireExplicitServer && t.builtinMCP[c] {
			return c
		}
		return matchPrefixed(c)
	}
	// 1. Direct call_mcp_tool wrapper: {"ServerName": "workbench", "ToolName": "..."}.
	if serverName := strings.TrimSpace(rawString(raw, "serverName", "server_name")); serverName != "" {
		if !strings.EqualFold(serverName, "workbench") {
			return ""
		}
		tname := strings.TrimSpace(rawString(raw, "toolName", "tool_name"))
		if t.builtinMCP[tname] {
			return tname
		}
		return matchPrefixed(tname)
	}
	// 2. Explicit name field: if populated with a non-workbench tool name, never
	// fall through to an LLM-supplied title.
	if strings.TrimSpace(name) != "" {
		return match(name)
	}
	// 3. Harness _meta fields (e.g. mcpToolName, toolName, claudeCode.toolName).
	metaNamed := false
	var walkMeta func(m map[string]any, depth int) string
	walkMeta = func(m map[string]any, depth int) string {
		if depth > 3 || m == nil {
			return ""
		}
		for _, k := range []string{"mcpToolName", "toolName", "tool_name", "name"} {
			if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
				metaNamed = true
				if hit := match(s); hit != "" {
					return hit
				}
			}
		}
		for _, v := range m {
			if sub, ok := v.(map[string]any); ok {
				if hit := walkMeta(sub, depth+1); hit != "" {
					return hit
				}
			}
		}
		return ""
	}
	if hit := walkMeta(meta, 0); hit != "" {
		return hit
	}
	if metaNamed {
		return ""
	}
	// 4. Title (exact match, prefix match, or identifier token inside a phrase).
	if hit := match(title); hit != "" {
		return hit
	}
	for _, tok := range strings.FieldsFunc(title, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == ':' || r == '/' || r == '.')
	}) {
		if hit := matchPrefixed(tok); hit != "" {
			return hit
		}
		if !requireExplicitServer && (allowBareProseToken || strings.Contains(tok, "_")) && t.builtinMCP[tok] {
			return tok
		}
	}
	return ""
}

func execEffect(raw json.RawMessage, withPaths bool) agentpolicy.Effect {
	cmd := rawString(raw, "command", "cmd", "commandLine", "command_line")
	if withPaths {
		if paths := rawPaths(raw); len(paths) > 0 {
			cmd = cmd + "\n" + strings.Join(paths, "\n")
		}
	}
	return agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "exec", Args: map[string]any{"command": cmd}}
}

func readEffect(paths []string) agentpolicy.Effect {
	args := map[string]any{}
	if len(paths) > 0 {
		args["path"] = paths[0]
	}
	if len(paths) > 1 {
		args["paths"] = strings.Join(paths, "\n")
	}
	return agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "read", Args: args}
}

// rawPaths collects the file paths a permission names. "command" is not a path.
func rawPaths(raw json.RawMessage) []string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	singleKeys := []string{
		"filePath", "filepath", "path", "directory",
		"targetFile", "target_file", "absolutePath", "absolute_path",
		"directoryPath", "directory_path", "searchPath", "search_path",
	}
	for _, k := range singleKeys {
		if s, ok := m[k].(string); ok {
			add(s)
			continue
		}
		want := strings.ToLower(k)
		for mk, mv := range m {
			if strings.ToLower(mk) == want {
				if s, ok := mv.(string); ok {
					add(s)
				}
			}
		}
	}
	for _, k := range []string{"directories", "paths", "patterns"} {
		for mk, mv := range m {
			if strings.ToLower(mk) != k {
				continue
			}
			switch v := mv.(type) {
			case string:
				add(v)
			case []any:
				for _, e := range v {
					if s, ok := e.(string); ok {
						add(s)
					}
				}
			}
		}
	}
	return out
}

func (t *turn) permission(ctx context.Context, params json.RawMessage) (any, *acp.RPCError) {
	var p acp.RequestPermissionParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, badParams(err)
	}
	pick := func(kinds ...string) any {
		for _, k := range kinds {
			for _, o := range p.Options {
				if o.Kind == k {
					return acp.RequestPermissionResult{Outcome: acp.PermissionOutcome{Outcome: "selected", OptionID: o.OptionID}}
				}
			}
		}
		return acp.RequestPermissionResult{Outcome: acp.PermissionOutcome{Outcome: "cancelled"}}
	}
	t.mu.Lock()
	kind := p.ToolCall.Kind
	title := p.ToolCall.Title
	name := p.ToolCall.Name
	meta := p.ToolCall.Meta
	raw := p.ToolCall.RawInput
	if st, ok := t.tools[p.ToolCall.ToolCallID]; ok {
		if kind == "" {
			kind = st.kind
		}
		if title == "" {
			title = st.title
		}
		if name == "" {
			name = st.name
		}
		if len(meta) == 0 {
			meta = st.meta
		}
		if len(raw) == 0 || string(raw) == "null" {
			raw = st.rawInput
		}
	}
	t.asked[p.ToolCall.ToolCallID] = true
	t.mu.Unlock()

	// Harness auto-review metadata (Antigravity `_meta.antigravity.autoReview`)
	// rides along for operator visibility. It is read from wherever the harness
	// put it and never changes the classification below.
	autoReview := acp.ExtractAutoReview(p.Meta)
	if autoReview == nil {
		autoReview = acp.ExtractAutoReview(p.ToolCall.Meta)
	}
	if autoReview == nil {
		autoReview = acp.ExtractAutoReview(meta)
	}
	if autoReview == nil {
		t.mu.Lock()
		if st, ok := t.tools[p.ToolCall.ToolCallID]; ok {
			autoReview = cloneAnyMap(st.autoReview)
		}
		t.mu.Unlock()
	}
	if autoReview != nil {
		t.mu.Lock()
		if st, ok := t.tools[p.ToolCall.ToolCallID]; ok {
			st.autoReview = cloneAnyMap(autoReview)
		}
		t.mu.Unlock()
	}

	// Built-in Workbench MCP tools (host_exec, thread_launch, start_loop, etc.)
	// are gated server-side by Workbench's loopback MCP bridge (mcp_bridge.go)
	// through the exact same tieredPolicy. Delegating permission here avoids
	// double-gating held calls, enables operator "modify" verdicts, and lets
	// policy denials return cleanly as MCP isError tool results instead of an
	// ACP reject_once that aborts the entire turn and cancels sibling calls.
	if t.delegatedBuiltinMCP(kind, title, name, meta, raw) != "" {
		return pick("allow_once"), nil
	}

	eff := t.effectForCall(kind, title, name, meta, raw)
	eff.AutoReview = cloneAnyMap(autoReview)
	d, err := t.io.Decide(ctx, eff)
	if err != nil {
		// The turn is ending (a stop) or the policy failed: never an allow.
		return acp.RequestPermissionResult{Outcome: acp.PermissionOutcome{Outcome: "cancelled"}}, nil
	}
	if d.Verdict != agentpolicy.VerdictAllow {
		t.recordDeny(p.ToolCall.ToolCallID, describeDeniedCall(name, title, kind, raw), denyReason(d, nil))
		return pick("reject_once", "reject_always"), nil
	}
	if d.ModifiedArgs != nil {
		// ACP has no way to hand edited arguments back; running the
		// original would not be what the operator approved. Refuse loudly.
		t.h.log("harness.modify_unsupported", map[string]any{"harness": t.h.M.ID, "thread_id": t.spec.ThreadID, "tool_call": p.ToolCall.ToolCallID})
		t.recordDeny(p.ToolCall.ToolCallID, describeDeniedCall(name, title, kind, raw), "modified arguments are not supported over ACP")
		return pick("reject_once", "reject_always"), nil
	}
	if kind == "edit" || kind == "delete" || kind == "move" {
		if path := rawString(raw, "filePath", "filepath", "path", "targetFile", "target_file", "absolutePath", "absolute_path"); path != "" {
			t.mu.Lock()
			t.approved[t.abs(path)] = true
			t.mu.Unlock()
		}
	}
	// Never allow_always: every call is its own recorded decision.
	return pick("allow_once"), nil
}

func (t *turn) abs(p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(t.spec.Workdir, p))
}

// confined resolves p and refuses anything that is not inside the worktree
// once symlinks are followed (the policy's check is lexical). The deepest
// existing ancestor is resolved; the not-yet-existing tail is appended.
func (t *turn) companionAllowed(resolved string, writableOnly bool) bool {
	if agentpolicy.SecretFragment(resolved) != "" {
		return false
	}
	for _, cr := range t.spec.CompanionRoots {
		if writableOnly && !cr.Writable {
			continue
		}
		if strings.TrimSpace(cr.Path) == "" {
			continue
		}
		if root, err := filepath.EvalSymlinks(cr.Path); err == nil && pathInside(root, resolved) {
			return true
		}
	}
	return false
}

func (t *turn) confined(p string) (string, error) {
	abs, resolved, err := t.resolve(p)
	if err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(t.spec.Workdir)
	if err != nil {
		return "", err
	}
	if pathInside(root, resolved) || t.companionAllowed(resolved, true) {
		return abs, nil
	}
	return "", fmt.Errorf("%s resolves outside the worktree", p)
}

// readable is confined, plus read-only access to this thread's own artifacts
// directory (html_preview / preview_snapshot PNGs) in every mode, plus an
// unmanaged read of another checkout under the server data directory. The
// symlink-resolved path has to land in an allowed tree: a link out of it, or
// onto the server database, is still refused.
func (t *turn) readable(p string) (string, error) {
	if abs, err := t.confined(p); err == nil {
		return abs, nil
	}
	_, resolved, err := t.resolve(p)
	if err != nil {
		return "", err
	}
	workRoot := t.spec.Workdir
	if evalWork, err := filepath.EvalSymlinks(workRoot); err == nil {
		workRoot = evalWork
	}
	artRoot := strings.TrimSpace(t.spec.ArtifactsDir)
	if artRoot != "" {
		if evalArt, err := filepath.EvalSymlinks(artRoot); err == nil {
			artRoot = evalArt
		}
	}
	if agentpolicy.ThreadArtifactRead(workRoot, resolved) {
		return resolved, nil
	}
	if artRoot != "" && agentpolicy.SecretFragment(resolved) == "" && pathInside(artRoot, resolved) {
		return resolved, nil
	}
	if agentpolicy.HarnessMCPRead(workRoot, artRoot, resolved) {
		return resolved, nil
	}
	if t.companionAllowed(resolved, false) {
		return resolved, nil
	}
	if !agentpolicy.UnmanagedSharedReadWithArtifacts(t.spec.Mode, workRoot, artRoot, resolved) {
		return "", fmt.Errorf("%s resolves outside the worktree", p)
	}
	return resolved, nil
}

func (t *turn) resolve(p string) (lexical, resolved string, err error) {
	abs := t.abs(p)
	cur, rest := abs, []string{}
	for {
		if _, statErr := os.Lstat(cur); statErr == nil {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", "", fmt.Errorf("%s: no existing parent", p)
		}
		rest = append([]string{filepath.Base(cur)}, rest...)
		cur = parent
	}
	real, err := filepath.EvalSymlinks(cur)
	if err != nil {
		return "", "", err
	}
	return abs, filepath.Join(append([]string{real}, rest...)...), nil
}

func pathInside(root, path string) bool {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	return path == root || strings.HasPrefix(path, root+string(os.PathSeparator))
}

func (t *turn) readFile(ctx context.Context, params json.RawMessage) (any, *acp.RPCError) {
	var p acp.ReadTextFileParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, badParams(err)
	}
	if d, err := t.io.Decide(ctx, agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "read", Args: map[string]any{"path": p.Path}}); err != nil || d.Verdict != agentpolicy.VerdictAllow {
		why := denyReason(d, err)
		if ctx.Err() == nil {
			t.recordDeny("", "read_file on "+p.Path, why)
		}
		return nil, denied(why)
	}
	abs, err := t.readable(p.Path)
	if err != nil {
		if ctx.Err() == nil {
			t.recordDeny("", "read_file on "+p.Path, err.Error())
		}
		return nil, denied(err.Error())
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, &acp.RPCError{Code: -32000, Message: err.Error()}
	}
	t.mu.Lock()
	t.routed++
	t.mu.Unlock()
	text := string(data)
	if p.Line != nil || p.Limit != nil {
		lines := strings.SplitAfter(text, "\n")
		start := 0
		if p.Line != nil && *p.Line > 1 {
			start = *p.Line - 1
		}
		if start > len(lines) {
			start = len(lines)
		}
		end := len(lines)
		if p.Limit != nil && start+*p.Limit < end {
			end = start + *p.Limit
		}
		text = strings.Join(lines[start:end], "")
	}
	return acp.ReadTextFileResult{Content: text}, nil
}

func denyReason(d agentpolicy.Decision, err error) string {
	if err != nil {
		return err.Error()
	}
	if d.Reason != "" {
		return d.Reason
	}
	return "not allowed"
}

func (t *turn) writeFile(ctx context.Context, params json.RawMessage) (any, *acp.RPCError) {
	var p acp.WriteTextFileParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, badParams(err)
	}
	abs := t.abs(p.Path)
	t.mu.Lock()
	preApproved := t.approved[abs]
	delete(t.approved, abs)
	t.mu.Unlock()
	// A write the operator (or the tier table) already decided as an edit
	// permission is not asked twice; any other write meets the policy now.
	if !preApproved {
		d, err := t.io.Decide(ctx, agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "write", Args: map[string]any{"path": p.Path, "content": p.Content}})
		if err != nil || d.Verdict != agentpolicy.VerdictAllow {
			why := denyReason(d, err)
			if ctx.Err() == nil {
				t.recordDeny("", "write_file on "+p.Path, why)
			}
			return nil, denied(why)
		}
	}
	if _, err := t.confined(p.Path); err != nil {
		if ctx.Err() == nil {
			t.recordDeny("", "write_file on "+p.Path, err.Error())
		}
		return nil, denied(err.Error())
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return nil, &acp.RPCError{Code: -32000, Message: err.Error()}
	}
	if err := os.WriteFile(abs, []byte(p.Content), 0o644); err != nil {
		return nil, &acp.RPCError{Code: -32000, Message: err.Error()}
	}
	t.mu.Lock()
	t.routed++
	t.mu.Unlock()
	return struct{}{}, nil
}

// --- terminals --------------------------------------------------------------------

type terminal struct {
	cmd    *exec.Cmd
	out    *tailBuffer
	done   chan struct{}
	status acp.ExitStatus
}

func shellQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n'\"\\$`;&|<>(){}*?[]#~") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (t *turn) termCreate(ctx context.Context, params json.RawMessage) (any, *acp.RPCError) {
	var p acp.CreateTerminalParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, badParams(err)
	}
	line := p.Command
	for _, a := range p.Args {
		line += " " + shellQuote(a)
	}
	d, err := t.io.Decide(ctx, agentpolicy.Effect{Kind: agentpolicy.EffectTool, Tool: "exec", Args: map[string]any{"command": line}})
	if err != nil || d.Verdict != agentpolicy.VerdictAllow {
		why := denyReason(d, err)
		if ctx.Err() == nil {
			t.recordDeny("", "exec: "+sanitizeSingleLine(line, 120), why)
		}
		return nil, denied(why)
	}
	if cmdline, ok := d.ModifiedArgs["command"].(string); ok && cmdline != "" {
		line = cmdline // a terminal can run exactly what the operator approved
	}
	cwd := t.spec.Workdir
	if p.Cwd != "" {
		c, err := t.confined(p.Cwd)
		if err != nil {
			if ctx.Err() == nil {
				t.recordDeny("", "exec in "+p.Cwd, err.Error())
			}
			return nil, denied(err.Error())
		}
		cwd = c
	}
	limit := 1 << 20
	if p.OutputByteLimit != nil && *p.OutputByteLimit > 0 {
		limit = *p.OutputByteLimit
	}
	cmd := exec.Command(shellExe(), shellFlag(), line)
	cmd.Dir = cwd
	// The harness's pass-through environment, never the server's own (its
	// token and keys stay out of every command a harness runs).
	cmd.Env = t.h.passEnv()
	for _, e := range p.Env {
		cmd.Env = append(cmd.Env, e.Name+"="+e.Value)
	}
	cmd.SysProcAttr = procGroupSysProcAttr()
	term := &terminal{cmd: cmd, out: &tailBuffer{max: limit}, done: make(chan struct{})}
	cmd.Stdout, cmd.Stderr = term.out, term.out
	if err := cmd.Start(); err != nil {
		return nil, &acp.RPCError{Code: -32000, Message: err.Error()}
	}
	go func() {
		err := cmd.Wait()
		code := 0
		if sig, ok := exitSignalName(err); ok {
			term.status.Signal = &sig
		} else {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ExitCode()
			}
		}
		if term.status.Signal == nil {
			term.status.ExitCode = &code
		}
		close(term.done)
	}()
	t.mu.Lock()
	t.termSeq++
	id := fmt.Sprintf("term-%d", t.termSeq)
	t.terms[id] = term
	t.routed++
	t.mu.Unlock()
	return acp.CreateTerminalResult{TerminalID: id}, nil
}

func (t *turn) termOp(ctx context.Context, method string, params json.RawMessage) (any, *acp.RPCError) {
	var ref acp.TerminalRef
	if err := json.Unmarshal(params, &ref); err != nil {
		return nil, badParams(err)
	}
	t.mu.Lock()
	term, ok := t.terms[ref.TerminalID]
	t.mu.Unlock()
	if !ok {
		return nil, &acp.RPCError{Code: acp.CodeInvalidParams, Message: "unknown terminal " + ref.TerminalID}
	}
	switch method {
	case acp.MethodTerminalOutput:
		res := acp.TerminalOutputResult{Output: term.out.String(), Truncated: term.out.truncated()}
		select {
		case <-term.done:
			st := term.status
			res.ExitStatus = &st
		default:
		}
		return res, nil
	case acp.MethodTerminalWait:
		select {
		case <-term.done:
			return term.status, nil
		case <-ctx.Done():
			return nil, &acp.RPCError{Code: -32000, Message: "turn ended"}
		}
	case acp.MethodTerminalKill:
		procGroupKill(term.cmd.Process.Pid)
		return struct{}{}, nil
	default: // release
		procGroupKill(term.cmd.Process.Pid)
		t.mu.Lock()
		delete(t.terms, ref.TerminalID)
		t.mu.Unlock()
		return struct{}{}, nil
	}
}

func (t *turn) releaseTerminals() {
	t.mu.Lock()
	terms := make([]*terminal, 0, len(t.terms))
	for _, term := range t.terms {
		terms = append(terms, term)
	}
	t.terms = map[string]*terminal{}
	t.mu.Unlock()
	for _, term := range terms {
		procGroupKill(term.cmd.Process.Pid)
		<-term.done
	}
}

// --- helpers ----------------------------------------------------------------------

// tailBuffer keeps the last max bytes written (stderr, terminal output).
type tailBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	max   int
	trunc bool
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Write(p)
	if over := b.buf.Len() - b.max; over > 0 {
		b.buf.Next(over)
		b.trunc = true
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *tailBuffer) truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.trunc
}

// suffix renders the stderr tail for an error message ("" when empty).
func (b *tailBuffer) suffix() string {
	s := strings.TrimSpace(b.String())
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	if len(lines) > 6 {
		lines = lines[len(lines)-6:]
	}
	return " (stderr: " + strings.Join(lines, " | ") + ")"
}
