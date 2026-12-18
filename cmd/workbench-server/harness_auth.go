package main

import (
	"bytes"
	"context"
	"crypto/rand"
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
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness/acpharness"
)

const (
	harnessAuthSessionTTL     = 10 * time.Minute
	harnessAuthStartWait      = 8 * time.Second
	harnessAuthCompleteWait   = 20 * time.Second
	harnessAuthImportTimeout  = 30 * time.Second
	harnessAuthMaxBodyBytes   = 64 << 10
	harnessAuthMaxOutputBytes = 16 << 10
)

// harnessAuthManager owns interactive CLI OAuth login subprocesses for plugin
// harnesses (Claude Code, Antigravity) and credential import for OpenCode.
type harnessReauthRecord struct {
	at      time.Time
	eventID int64
}

type harnessAuthManager struct {
	mu       sync.Mutex
	sessions map[string]*harnessAuthSession // keyed by harness ID
	reauthed map[string]harnessReauthRecord // keyed by harness ID

	// Injectable hooks for tests; nil uses production defaults.
	oauthCmdFor        func(harnessID, stateDir string) (bin string, args []string, extraEnv []string, hint string, err error)
	openCodeImportCmd  func(stateDir string) (bin string, args []string, extraEnv []string, err error)
	ownedLoopbackPorts func(rootPID int) (map[int]bool, error)
	httpClient         *http.Client
	sessionTTL         time.Duration
}

func newHarnessAuthManager() *harnessAuthManager {
	return &harnessAuthManager{
		sessions: map[string]*harnessAuthSession{},
		reauthed: map[string]harnessReauthRecord{},
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		sessionTTL: harnessAuthSessionTTL,
	}
}

func (m *harnessAuthManager) Close() {
	m.mu.Lock()
	list := make([]*harnessAuthSession, 0, len(m.sessions))
	for _, sess := range m.sessions {
		list = append(list, sess)
	}
	m.sessions = map[string]*harnessAuthSession{}
	m.mu.Unlock()
	for _, sess := range list {
		sess.cancel("server shutting down")
	}
}

type harnessAuthStatusResponse struct {
	SessionID string `json:"session_id"`
	HarnessID string `json:"harness_id"`
	Status    string `json:"status"` // starting | awaiting_callback | completed | failed | cancelled
	AuthURL   string `json:"auth_url,omitempty"`
	Hint      string `json:"hint,omitempty"`
	Error     string `json:"error,omitempty"`
	StartedAt string `json:"started_at"`
}

type harnessAuthSession struct {
	id        string
	harnessID string
	hint      string
	startedAt string

	cmd      *exec.Cmd
	stdin    io.WriteCloser
	pid      int
	cancelFn context.CancelFunc

	mu       sync.Mutex
	status   string
	authURL  string
	errMsg   string
	outBuf   bytes.Buffer
	urlReady chan struct{}
	done     chan struct{}
	closed   bool
}

func newAuthSessionID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "hauth_" + hex.EncodeToString(b[:])
}

func (sess *harnessAuthSession) snapshot() harnessAuthStatusResponse {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return harnessAuthStatusResponse{
		SessionID: sess.id,
		HarnessID: sess.harnessID,
		Status:    sess.status,
		AuthURL:   sess.authURL,
		Hint:      sess.hint,
		Error:     sess.errMsg,
		StartedAt: sess.startedAt,
	}
}

func (sess *harnessAuthSession) cancel(reason string) {
	sess.mu.Lock()
	alreadyTerminal := sess.status == "completed" || sess.status == "failed" || sess.status == "cancelled"
	if !alreadyTerminal {
		sess.status = "cancelled"
		if reason != "" {
			sess.errMsg = reason
		}
	}
	pid := sess.pid
	stdin := sess.stdin
	cancelFn := sess.cancelFn
	sess.mu.Unlock()

	if stdin != nil {
		_ = stdin.Close()
	}
	if cancelFn != nil {
		cancelFn()
	}
	if pid > 0 {
		killProcGroup(pid, func() {
			select {
			case <-sess.done:
			case <-time.After(1 * time.Second):
			}
		})
	}
}

func defaultOAuthCmd(harnessID, stateDir string) (bin string, args []string, extraEnv []string, hint string, err error) {
	switch harnessID {
	case "claude-code":
		bin, err = exec.LookPath("claude")
		if err != nil {
			return "", nil, nil, "", fmt.Errorf("claude CLI not found on PATH: %w", err)
		}
		return bin, []string{"auth", "login"},
			[]string{"HOME=" + stateDir, "DISABLE_AUTOUPDATER=1", "TERM=dumb"},
			"Open the Anthropic sign-in link in your browser. After signing in, copy the full callback URL from your browser's address bar (even if localhost fails to connect) or the authorization code, and paste it below.",
			nil
	case "antigravity":
		bin, err = exec.LookPath("agy")
		if err != nil {
			return "", nil, nil, "", fmt.Errorf("agy CLI not found on PATH: %w", err)
		}
		return bin, []string{"acp", "--login"},
			[]string{"HOME=" + stateDir, "TERM=dumb"},
			"Open the Google sign-in link in your browser. After signing in, copy the authorization code or the full callback URL from the page you land on, and paste it below.",
			nil
	default:
		return "", nil, nil, "", fmt.Errorf("harness %s does not support interactive OAuth re-auth", harnessID)
	}
}

func defaultOpenCodeImportCmd(stateDir string) (bin string, args []string, extraEnv []string, err error) {
	bin, err = exec.LookPath("opencode")
	if err != nil {
		return "", nil, nil, fmt.Errorf("opencode CLI not found on PATH: %w", err)
	}
	for _, sub := range []string{"data/opencode", "config", "state", "cache"} {
		if mkErr := os.MkdirAll(filepath.Join(stateDir, sub), 0o700); mkErr != nil {
			return "", nil, nil, fmt.Errorf("opencode state dir: %w", mkErr)
		}
	}
	extra := []string{
		"HOME=" + stateDir,
		"XDG_DATA_HOME=" + filepath.Join(stateDir, "data"),
		"XDG_CONFIG_HOME=" + filepath.Join(stateDir, "config"),
		"XDG_STATE_HOME=" + filepath.Join(stateDir, "state"),
		"XDG_CACHE_HOME=" + filepath.Join(stateDir, "cache"),
		"OPENCODE_DISABLE_AUTOUPDATE=1",
	}
	return bin, []string{"auth", "import", "--standalone"}, extra, nil
}

// cleanAuthEnv builds a minimal subprocess environment inheriting safe
// baseline + proxy variables (never Workbench server tokens or DISPLAY/BROWSER)
// and applying extraEnv overrides.
func cleanAuthEnv(extraEnv []string) []string {
	overrides := map[string]string{}
	for _, kv := range extraEnv {
		if k, v, ok := strings.Cut(kv, "="); ok {
			overrides[k] = v
		}
	}
	allowed := []string{
		"PATH", "USER", "LOGNAME", "LANG", "LC_ALL", "TZ", "TMPDIR", "SHELL",
		"SSL_CERT_FILE", "CURL_CA_BUNDLE", "NODE_EXTRA_CA_CERTS",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
		"http_proxy", "https_proxy", "no_proxy",
	}
	var env []string
	for _, k := range allowed {
		if _, overridden := overrides[k]; overridden {
			continue
		}
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = append(env, k+"="+overrides[k])
	}
	return env
}

var (
	ansiPattern = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	httpsURLRe  = regexp.MustCompile(`https://[^\s"'<>)\]]+`)
)

func stripANSI(s string) string {
	return ansiPattern.ReplaceAllString(s, "")
}

// extractOAuthURL finds the first HTTPS OAuth URL in CLI output.
func extractOAuthURL(raw string) string {
	clean := stripANSI(raw)
	matches := httpsURLRe.FindAllString(clean, -1)
	for _, m := range matches {
		u := strings.TrimRight(m, ".,;:")
		parsed, err := url.Parse(u)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
			continue
		}
		return u
	}
	return ""
}

// sanitizeAuthOutput cleans CLI output for UI error display while stripping
// ANSI codes and redacting any query-string values or secret literals.
func sanitizeAuthOutput(raw string, secrets ...string) string {
	clean := stripANSI(raw)
	for _, sec := range secrets {
		if len(sec) >= 4 {
			clean = strings.ReplaceAll(clean, sec, "[REDACTED]")
		}
	}
	// Redact any query string parameters from URLs in error text.
	clean = regexp.MustCompile(`(https?://[^\s?]+)\?[^\s]+`).ReplaceAllString(clean, "$1?[redacted]")
	lines := strings.Split(strings.ReplaceAll(clean, "\r\n", "\n"), "\n")
	var kept []string
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		kept = append(kept, ln)
	}
	if len(kept) == 0 {
		return ""
	}
	if len(kept) > 4 {
		kept = kept[len(kept)-4:]
	}
	out := strings.Join(kept, " | ")
	if len(out) > 400 {
		out = out[len(out)-400:]
	}
	return out
}

func (s *Server) acpHarnessForAuth(id string) (*acpharness.Harness, error) {
	h, ok := s.harnesses[id]
	if !ok {
		return nil, errNotFound("harness " + id)
	}
	acpH, ok := h.(*acpharness.Harness)
	if !ok {
		return nil, errInvalid("harness " + id + " does not support external re-auth")
	}
	return acpH, nil
}

// POST /api/v1/harnesses/{id}/auth/start
func (s *Server) handleHarnessAuthStart(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	acpH, err := s.acpHarnessForAuth(id)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	if acpharness.ReauthModeFor(id) != harness.ReauthModeOAuth {
		mapAPIError(w, errInvalid(fmt.Sprintf("harness %s does not use interactive OAuth sign-in", id)))
		return
	}
	stateDir := acpH.StateDir()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		mapAPIError(w, fmt.Errorf("create harness state dir: %w", err))
		return
	}

	cmdFn := s.harnessAuth.oauthCmdFor
	if cmdFn == nil {
		cmdFn = defaultOAuthCmd
	}
	bin, args, extraEnv, hint, err := cmdFn(id, stateDir)
	if err != nil {
		mapAPIError(w, errInvalid(err.Error()))
		return
	}

	// Cancel any existing login session for this harness before starting a new one.
	s.harnessAuth.mu.Lock()
	prev := s.harnessAuth.sessions[id]
	delete(s.harnessAuth.sessions, id)
	s.harnessAuth.mu.Unlock()
	if prev != nil {
		prev.cancel("superseded by a new sign-in attempt")
	}

	ttl := s.harnessAuth.sessionTTL
	if ttl <= 0 {
		ttl = harnessAuthSessionTTL
	}
	ctx, cancelFn := context.WithTimeout(s.bgContext(), ttl)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = stateDir
	cmd.Env = cleanAuthEnv(extraEnv)
	cmd.SysProcAttr = procGroupSysProcAttr()

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancelFn()
		mapAPIError(w, fmt.Errorf("auth stdin: %w", err))
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancelFn()
		_ = stdin.Close()
		mapAPIError(w, fmt.Errorf("auth stdout: %w", err))
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancelFn()
		_ = stdin.Close()
		mapAPIError(w, fmt.Errorf("auth stderr: %w", err))
		return
	}
	if err := cmd.Start(); err != nil {
		cancelFn()
		_ = stdin.Close()
		mapAPIError(w, errInvalid(fmt.Sprintf("start %s auth login: %v", id, err)))
		return
	}

	sess := &harnessAuthSession{
		id:        newAuthSessionID(),
		harnessID: id,
		hint:      hint,
		startedAt: nowRFC3339(),
		cmd:       cmd,
		stdin:     stdin,
		pid:       cmd.Process.Pid,
		cancelFn:  cancelFn,
		status:    "starting",
		urlReady:  make(chan struct{}),
		done:      make(chan struct{}),
	}

	s.harnessAuth.mu.Lock()
	s.harnessAuth.sessions[id] = sess
	s.harnessAuth.mu.Unlock()

	var urlOnce sync.Once
	var readWG sync.WaitGroup
	readStream := func(rc io.Reader) {
		defer readWG.Done()
		buf := make([]byte, 4096)
		for {
			n, rerr := rc.Read(buf)
			if n > 0 {
				chunk := buf[:n]
				sess.mu.Lock()
				if sess.outBuf.Len() < harnessAuthMaxOutputBytes {
					rem := harnessAuthMaxOutputBytes - sess.outBuf.Len()
					if len(chunk) > rem {
						sess.outBuf.Write(chunk[:rem])
					} else {
						sess.outBuf.Write(chunk)
					}
				}
				if sess.authURL == "" {
					if u := extractOAuthURL(sess.outBuf.String()); u != "" {
						sess.authURL = u
						if sess.status == "starting" {
							sess.status = "awaiting_callback"
						}
						urlOnce.Do(func() { close(sess.urlReady) })
					}
				}
				sess.mu.Unlock()
			}
			if rerr != nil {
				return
			}
		}
	}

	readWG.Add(2)
	go readStream(stdout)
	go readStream(stderr)

	go func() {
		defer close(sess.done)
		defer cancelFn()
		readWG.Wait()
		waitErr := cmd.Wait()
		urlOnce.Do(func() { close(sess.urlReady) })

		sess.mu.Lock()
		wasCancelled := sess.status == "cancelled"
		rawOut := sess.outBuf.String()
		if !wasCancelled {
			if waitErr == nil {
				sess.status = "completed"
				sess.errMsg = ""
			} else {
				sess.status = "failed"
				detail := sanitizeAuthOutput(rawOut)
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					sess.errMsg = "sign-in timed out before completing"
				} else if detail != "" {
					sess.errMsg = detail
				} else {
					sess.errMsg = waitErr.Error()
				}
			}
		}
		succeeded := !wasCancelled && waitErr == nil
		sess.mu.Unlock()

		if succeeded {
			if authPath := acpH.StateAuthPath(); authPath != "" {
				_ = os.Chmod(authPath, 0o600)
			}
			acpH.InvalidateCache()
			s.recordHarnessReauth(id, "oauth")
		}
	}()

	// Wait briefly for the OAuth URL to appear (or process to exit early).
	select {
	case <-sess.urlReady:
	case <-sess.done:
	case <-time.After(harnessAuthStartWait):
	case <-r.Context().Done():
	}

	writeJSON(w, http.StatusOK, sess.snapshot())
}

// GET /api/v1/harnesses/{id}/auth/status
func (s *Server) handleHarnessAuthStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.acpHarnessForAuth(id); err != nil {
		mapAPIError(w, err)
		return
	}
	wantSession := strings.TrimSpace(r.URL.Query().Get("session_id"))
	s.harnessAuth.mu.Lock()
	sess := s.harnessAuth.sessions[id]
	s.harnessAuth.mu.Unlock()
	if sess == nil || (wantSession != "" && sess.id != wantSession) {
		writeJSON(w, http.StatusOK, harnessAuthStatusResponse{
			HarnessID: id,
			Status:    "idle",
		})
		return
	}
	writeJSON(w, http.StatusOK, sess.snapshot())
}

// POST /api/v1/harnesses/{id}/auth/cancel
func (s *Server) handleHarnessAuthCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.acpHarnessForAuth(id); err != nil {
		mapAPIError(w, err)
		return
	}
	s.harnessAuth.mu.Lock()
	sess := s.harnessAuth.sessions[id]
	delete(s.harnessAuth.sessions, id)
	s.harnessAuth.mu.Unlock()
	if sess != nil {
		sess.cancel("cancelled by operator")
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "harness_id": id})
}

type harnessAuthCompleteRequest struct {
	SessionID string `json:"session_id"`
	Input     string `json:"input"`
}

// POST /api/v1/harnesses/{id}/auth/complete
func (s *Server) handleHarnessAuthComplete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.acpHarnessForAuth(id); err != nil {
		mapAPIError(w, err)
		return
	}
	var req harnessAuthCompleteRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, harnessAuthMaxBodyBytes))
	if err := dec.Decode(&req); err != nil {
		mapAPIError(w, errInvalid("invalid JSON body"))
		return
	}
	// Single-line, trimmed; NEVER logged or echoed.
	rawInput := strings.TrimSpace(req.Input)
	rawInput = strings.ReplaceAll(rawInput, "\r", "")
	rawInput = strings.ReplaceAll(rawInput, "\n", "")
	if rawInput == "" {
		mapAPIError(w, errInvalid("callback URL or authorization code is required"))
		return
	}

	s.harnessAuth.mu.Lock()
	sess := s.harnessAuth.sessions[id]
	s.harnessAuth.mu.Unlock()
	if sess == nil {
		mapAPIError(w, errConflict("no active sign-in session for "+id+"; click Re-auth to start one"))
		return
	}
	if req.SessionID != "" && sess.id != req.SessionID {
		mapAPIError(w, errConflict("sign-in session has changed; use the latest Re-auth prompt"))
		return
	}
	snap := sess.snapshot()
	if snap.Status == "completed" {
		writeJSON(w, http.StatusOK, snap)
		return
	}
	if snap.Status == "failed" || snap.Status == "cancelled" {
		mapAPIError(w, errConflict("sign-in session is no longer active ("+snap.Status+"); click Re-auth to start again"))
		return
	}

	// If the operator pasted a localhost/127.0.0.1 callback URL, check whether
	// this login subprocess owns that loopback port. If so, forward the HTTP
	// callback directly inside the pod (with strict PID-owned port verification
	// so there is zero SSRF against Workbench or sidecars).
	if port, pathAndQuery, isLoopback := parseLoopbackCallbackURL(rawInput); isLoopback {
		portFinder := s.harnessAuth.ownedLoopbackPorts
		if portFinder == nil {
			portFinder = findProcessGroupLoopbackPorts
		}
		ports, _ := portFinder(sess.pid)
		if ports[port] {
			target := fmt.Sprintf("http://127.0.0.1:%d%s", port, pathAndQuery)
			httpReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target, nil)
			if err != nil {
				mapAPIError(w, errInvalid("could not construct callback request"))
				return
			}
			resp, err := s.harnessAuth.httpClient.Do(httpReq)
			if err != nil {
				mapAPIError(w, errInvalid("could not reach the sign-in callback listener inside the pod"))
				return
			}
			bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if resp.StatusCode >= 400 {
				detail := sanitizeAuthOutput(string(bodyBytes), rawInput)
				if detail == "" {
					detail = fmt.Sprintf("callback listener returned HTTP %d", resp.StatusCode)
				}
				mapAPIError(w, errInvalid(detail))
				return
			}
			// Wait for the CLI to finish exchanging the code and writing credentials.
			select {
			case <-sess.done:
			case <-time.After(harnessAuthCompleteWait):
			case <-r.Context().Done():
			}
			writeJSON(w, http.StatusOK, sess.snapshot())
			return
		}
		if len(ports) > 0 {
			// The CLI IS listening on a different loopback port — refuse to dial
			// an unowned port and tell the user clearly.
			mapAPIError(w, errInvalid(fmt.Sprintf("callback port %d does not match this active sign-in session; click Re-auth to start a fresh sign-in", port)))
			return
		}
		// len(ports) == 0: CLI is not using a loopback HTTP server (e.g. agy
		// accepts full callback URLs on stdin); fall through to stdin delivery.
	}

	// Deliver code or full callback URL to the CLI's stdin prompt.
	sess.mu.Lock()
	stdin := sess.stdin
	sess.mu.Unlock()
	if stdin == nil {
		mapAPIError(w, errConflict("sign-in stdin is closed; click Re-auth to start again"))
		return
	}
	if _, err := io.WriteString(stdin, rawInput+"\n"); err != nil {
		mapAPIError(w, errInvalid("could not submit authorization code to sign-in process"))
		return
	}

	select {
	case <-sess.done:
	case <-time.After(harnessAuthCompleteWait):
	case <-r.Context().Done():
	}
	writeJSON(w, http.StatusOK, sess.snapshot())
}

// parseLoopbackCallbackURL returns (port, pathAndQuery, true) if raw is an
// http://localhost:<port>/... or http://127.0.0.1:<port>/... callback URL.
func parseLoopbackCallbackURL(raw string) (int, string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Host == "" {
		return 0, "", false
	}
	host := strings.ToLower(u.Hostname())
	if host != "localhost" && host != "127.0.0.1" && host != "::1" {
		return 0, "", false
	}
	portStr := u.Port()
	if portStr == "" {
		return 0, "", false
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return 0, "", false
	}
	pq := u.EscapedPath()
	if pq == "" {
		pq = "/"
	}
	if u.RawQuery != "" {
		pq += "?" + u.RawQuery
	}
	return port, pq, true
}

type harnessAuthImportRequest struct {
	Credential    string `json:"credential"`
	IntegrationID string `json:"integration_id,omitempty"`
}

var integrationIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// buildOpenCodeImportPayload normalizes either:
//   - an `opencode auth export --standalone` JSON array ([...]),
//   - a v1 OpenCode auth.json object ({"opencode": {"type":"api","key":"..."}}), or
//   - a plain API key string
//
// into the JSON array accepted on stdin by `opencode auth import --standalone`.
func buildOpenCodeImportPayload(rawCredential, integrationID string) ([]byte, error) {
	cred := strings.TrimSpace(rawCredential)
	if cred == "" {
		return nil, errInvalid("credential (API key or opencode auth export JSON) is required")
	}
	if strings.HasPrefix(cred, "[") {
		var arr []map[string]any
		if err := json.Unmarshal([]byte(cred), &arr); err != nil {
			return nil, errInvalid("invalid opencode auth export JSON array")
		}
		if len(arr) == 0 {
			return nil, errInvalid("opencode auth export JSON array is empty")
		}
		return []byte(cred), nil
	}
	if strings.HasPrefix(cred, "{") {
		var v1 map[string]struct {
			Type string `json:"type"`
			Key  string `json:"key"`
		}
		if err := json.Unmarshal([]byte(cred), &v1); err != nil || len(v1) == 0 {
			return nil, errInvalid("invalid JSON object; paste a plain API key or `opencode auth export` JSON array")
		}
		ids := make([]string, 0, len(v1))
		for k := range v1 {
			ids = append(ids, k)
		}
		sort.Strings(ids)
		var out []map[string]any
		for _, k := range ids {
			key := strings.TrimSpace(v1[k].Key)
			if key == "" {
				continue
			}
			out = append(out, map[string]any{
				"id":            k,
				"integrationID": k,
				"label":         k,
				"active":        true,
				"value": map[string]any{
					"type": "key",
					"key":  key,
				},
			})
		}
		if len(out) == 0 {
			return nil, errInvalid("JSON object contained no API keys")
		}
		return json.Marshal(out)
	}
	// Plain API key string.
	if strings.ContainsAny(cred, "\r\n") {
		return nil, errInvalid("API key must be a single line (or paste JSON from `opencode auth export`)")
	}
	id := strings.TrimSpace(strings.ToLower(integrationID))
	if id == "" {
		id = "opencode"
	}
	if !integrationIDRe.MatchString(id) {
		return nil, errInvalid("integration_id must contain only lowercase letters, digits, dots, dashes, or underscores")
	}
	payload := []map[string]any{{
		"id":            id,
		"integrationID": id,
		"label":         id,
		"active":        true,
		"value": map[string]any{
			"type": "key",
			"key":  cred,
		},
	}}
	return json.Marshal(payload)
}

// POST /api/v1/harnesses/{id}/auth/import
func (s *Server) handleHarnessAuthImport(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	acpH, err := s.acpHarnessForAuth(id)
	if err != nil {
		mapAPIError(w, err)
		return
	}
	if acpharness.ReauthModeFor(id) != harness.ReauthModeAPIKey {
		mapAPIError(w, errInvalid(fmt.Sprintf("harness %s does not support API key import", id)))
		return
	}
	var req harnessAuthImportRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, harnessAuthMaxBodyBytes))
	if err := dec.Decode(&req); err != nil {
		mapAPIError(w, errInvalid("invalid JSON body"))
		return
	}
	payload, err := buildOpenCodeImportPayload(req.Credential, req.IntegrationID)
	if err != nil {
		mapAPIError(w, err)
		return
	}

	stateDir := acpH.StateDir()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		mapAPIError(w, fmt.Errorf("create harness state dir: %w", err))
		return
	}
	cmdFn := s.harnessAuth.openCodeImportCmd
	if cmdFn == nil {
		cmdFn = defaultOpenCodeImportCmd
	}
	bin, args, extraEnv, err := cmdFn(stateDir)
	if err != nil {
		mapAPIError(w, errInvalid(err.Error()))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), harnessAuthImportTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = stateDir
	cmd.Env = cleanAuthEnv(extraEnv)
	cmd.Stdin = bytes.NewReader(payload)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out

	if err := cmd.Run(); err != nil {
		detail := sanitizeAuthOutput(out.String(), strings.TrimSpace(req.Credential))
		if detail == "" {
			detail = err.Error()
		}
		mapAPIError(w, errInvalid("opencode auth import failed: "+detail))
		return
	}

	if err := acpH.MarkOpenCodeAuthSeeded(); err != nil {
		mapAPIError(w, fmt.Errorf("mark opencode auth seeded: %w", err))
		return
	}
	acpH.InvalidateCache()
	s.recordHarnessReauth(id, "import")

	summary := sanitizeAuthOutput(out.String(), strings.TrimSpace(req.Credential))
	if summary == "" {
		summary = "Credentials imported into persistent PVC state DB."
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"harness_id": id,
		"summary":    summary,
	})
}

// recordHarnessReauth logs a durable harness.auth_updated event and records
// the completion timestamp and monotonic event ID so chat transcripts clear
// stale auth-expired banners immediately without waiting for a new turn.
func (s *Server) recordHarnessReauth(id, method string) {
	ev := s.event("harness.auth_updated", eventRefs{}, map[string]any{
		"harness": id,
		"method":  method,
	})
	now := time.Now().UTC()
	if s.harnessAuth != nil {
		s.harnessAuth.mu.Lock()
		if s.harnessAuth.reauthed == nil {
			s.harnessAuth.reauthed = map[string]harnessReauthRecord{}
		}
		prev := s.harnessAuth.reauthed[id]
		rec := harnessReauthRecord{at: now, eventID: ev.ID}
		if prev.at.After(rec.at) {
			rec.at = prev.at
		}
		if prev.eventID > rec.eventID {
			rec.eventID = prev.eventID
		}
		s.harnessAuth.reauthed[id] = rec
		s.harnessAuth.mu.Unlock()
	}
}

// harnessAuthSuperseded reports whether harnessID was re-authenticated after a
// failed turn (either via Settings → Harnesses or via an updated PVC credential
// file on disk across restarts).
func (s *Server) harnessAuthSuperseded(harnessID string, maxSessionEventID int64, failedAt time.Time) bool {
	if harnessID == "" {
		return false
	}
	var rec harnessReauthRecord
	if s.harnessAuth != nil {
		s.harnessAuth.mu.Lock()
		rec = s.harnessAuth.reauthed[harnessID]
		s.harnessAuth.mu.Unlock()
	}
	// Exact causal ordering via monotonic durable event IDs when both sides
	// recorded events, avoiding sub-second RFC3339 truncation ambiguity.
	if maxSessionEventID > 0 && rec.eventID > 0 {
		if rec.eventID > maxSessionEventID {
			return true
		}
	} else if !rec.at.IsZero() {
		if failedAt.IsZero() || !rec.at.Before(failedAt) {
			return true
		}
	}
	// Durable fallback across server restarts or out-of-band CLI re-auth:
	// check the persistent PVC credential file mtime, truncated to whole seconds
	// to match RFC3339 turn/session timestamps.
	if !failedAt.IsZero() {
		if mtime := s.harnessAuthFileModTime(harnessID); !mtime.IsZero() && mtime.Truncate(time.Second).After(failedAt) {
			return true
		}
	}
	return false
}

func (s *Server) harnessAuthFileModTime(harnessID string) time.Time {
	acpH, err := s.acpHarnessForAuth(harnessID)
	if err != nil {
		return time.Time{}
	}
	var latest time.Time
	check := func(p string) {
		if p == "" {
			return
		}
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Size() > 0 {
			if mt := st.ModTime().UTC(); mt.After(latest) {
				latest = mt
			}
		}
	}
	check(acpH.StateAuthPath())
	if harnessID == "opencode" {
		check(filepath.Join(acpH.StateDir(), acpharness.OpenCodeSeedMarker))
	}
	return latest
}

// isHarnessAuthError reports whether a failed turn error from a re-authable
// plugin harness indicates expired, revoked, or missing credentials, so the UI
// can surface a direct "Auth expired — Re-auth in Settings → Harnesses" action.
func isHarnessAuthError(harnessID, errText string) bool {
	if acpharness.ReauthModeFor(harnessID) == "" {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(errText))
	if low == "" {
		return false
	}
	needles := []string{
		"authenticate (",
		"authentication required",
		"authentication failed",
		"authentication_error",
		"not authenticated",
		"unauthenticated",
		"not logged in",
		"please run /login",
		"needs_auth",
		"oauth token",
		"token has been expired",
		"token expired",
		"invalid_grant",
		"refresh token",
		"invalid api key",
		"invalid_api_key",
		"invalid bearer token",
		"api error: 401",
		"status 401",
		"http 401",
		"401 unauthorized",
		"unauthorized",
	}
	for _, n := range needles {
		if strings.Contains(low, n) {
			return true
		}
	}
	return false
}
