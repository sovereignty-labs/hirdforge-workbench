package main

// The Antigravity quota surface (Deliverable 1): GET
// /api/v1/harnesses/antigravity/usage shells out to the harness's own CLI
// (`agy usage --json`) and returns the parsed quota buckets as structured
// JSON. Always HTTP 200 with the response shape below — a missing binary, a
// signed-out account, a timeout or malformed output degrade into fields on
// the body, never an error status.
//
// Discipline:
//   - The subprocess gets a minimal allowlisted environment (HOME points at
//     the harness state dir); Workbench tokens and API keys never pass.
//   - The fetch runs in its own process group and the group is SIGKILLed on
//     timeout, so no orphan child survives.
//   - stdout/stderr are capped buffers so malformed or huge output cannot
//     exhaust memory.
//   - Successful responses are cached for ttl (60s) and a cold cache is
//     singleflighted: N concurrent requests spawn the CLI exactly once.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness/acpharness"
)

const (
	// antigravityUsageTimeout bounds one `agy usage --json` invocation.
	antigravityUsageTimeout = 10 * time.Second
	// antigravityUsageTTL is how long a successful response is served from
	// cache.
	antigravityUsageTTL = 60 * time.Second
	// The live JSON is a few KiB; anything near these caps is malformed or
	// hostile, not a real quota report.
	antigravityStdoutCap = 256 << 10 // 256 KiB
	antigravityStderrCap = 32 << 10  // 32 KiB
)

// AntigravityUsageBucket is one quota bucket from `agy usage --json`.
type AntigravityUsageBucket struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	Description       string  `json:"description,omitempty"`
	Window            string  `json:"window"`
	RemainingFraction float64 `json:"remaining_fraction"`
	ResetTime         string  `json:"reset_time,omitempty"`
}

// AntigravityUsageGroup is one model group of buckets ("Gemini Models").
type AntigravityUsageGroup struct {
	Name        string                   `json:"name"`
	Description string                   `json:"description,omitempty"`
	Buckets     []AntigravityUsageBucket `json:"buckets"`
}

// AntigravityUsageResponse is the endpoint's contract. Groups and each
// group's Buckets are always non-nil so the JSON serializes `[]`, never
// `null`.
type AntigravityUsageResponse struct {
	Available   bool                    `json:"available"`
	SignedIn    bool                    `json:"signed_in"`
	FetchedAt   string                  `json:"fetched_at"`
	Stale       bool                    `json:"stale"`
	Error       string                  `json:"error,omitempty"`
	Description string                  `json:"description,omitempty"`
	Groups      []AntigravityUsageGroup `json:"groups"`
}

// agyUsageDoc mirrors the live `agy 1.5.25 usage --json` envelope.
type agyUsageDoc struct {
	Status  string `json:"status"`
	Command struct {
		Name string `json:"name"`
		Data struct {
			Description string                  `json:"description"`
			Groups      []AntigravityUsageGroup `json:"groups"`
		} `json:"data"`
	} `json:"command"`
}

// agyUsageResult is one fetch's outcome: a response body, or the error the
// degradation rules turn into a body.
type agyUsageResult struct {
	resp *AntigravityUsageResponse
	err  error
}

// agyFlight is the shared fetch every cold-cache caller joins: res is set
// exactly once before done closes, so any number of waiters can read it.
type agyFlight struct {
	done chan struct{}
	res  *agyUsageResult
}

// antigravityUsageCache is the endpoint's cache + singleflight state.
type antigravityUsageCache struct {
	mu sync.Mutex
	// cached is the last successful (Available && SignedIn) response.
	cached   *AntigravityUsageResponse
	cachedAt time.Time
	// inFlight is the shared fetch: the first caller creates it and runs it
	// in a goroutine, later callers wait on the same flight. A nil inFlight
	// means no fetch is running.
	inFlight *agyFlight
	// server is the owning server (harness manifest + dataDir fallbacks).
	// May be nil in isolated unit tests that use the overrides below.
	server *Server
	// ttl, timeout and now are tunables (zero values = the defaults).
	ttl     time.Duration
	timeout time.Duration
	now     func() time.Time
	// commandOverride and stateDirOverride replace the manifest-resolved
	// command / HOME; empty means resolve as usual.
	commandOverride  string
	stateDirOverride string
}

func newAntigravityUsageCache() *antigravityUsageCache {
	return &antigravityUsageCache{}
}

func (c *antigravityUsageCache) ttlDur() time.Duration {
	if c.ttl > 0 {
		return c.ttl
	}
	return antigravityUsageTTL
}

func (c *antigravityUsageCache) timeoutDur() time.Duration {
	if c.timeout > 0 {
		return c.timeout
	}
	return antigravityUsageTimeout
}

func (c *antigravityUsageCache) nowFunc() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// commandAndStateDir resolves the CLI command and the confined HOME: the
// antigravity manifest when it is an ACP harness (*acpharness.Harness),
// else the documented fallbacks. The test overrides win.
func (c *antigravityUsageCache) commandAndStateDir() (string, string) {
	command, stateDir := c.commandOverride, c.stateDirOverride
	if command == "" || stateDir == "" {
		var mCommand, mState string
		if c.server != nil {
			mCommand, mState = c.server.antigravityCommandAndStateDir()
		}
		if command == "" {
			command = mCommand
		}
		if stateDir == "" {
			stateDir = mState
		}
	}
	if strings.TrimSpace(command) == "" {
		command = "agy"
	}
	if strings.TrimSpace(stateDir) == "" && c.server != nil {
		stateDir = filepath.Join(c.server.dataDir, "harness-state", "antigravity")
	}
	return command, stateDir
}

// antigravityCommandAndStateDir reads the manifest command and state dir out
// of the harness registry.
func (s *Server) antigravityCommandAndStateDir() (string, string) {
	h, ok := s.harnesses["antigravity"]
	if !ok {
		return "", ""
	}
	acpH, ok := h.(*acpharness.Harness)
	if !ok {
		return "", ""
	}
	return acpH.M.Command, acpH.StateDir()
}

// get returns either a ready response (fresh cache hit) or the shared flight
// whose result the caller awaits. refresh bypasses the fresh cache but still
// joins an in-flight fetch rather than spawning a second one.
func (c *antigravityUsageCache) get(refresh bool) (*AntigravityUsageResponse, *agyFlight) {
	c.mu.Lock()
	if !refresh && c.cached != nil && c.nowFunc().Sub(c.cachedAt) < c.ttlDur() {
		cloned := cloneAntigravityUsage(c.cached)
		c.mu.Unlock()
		return cloned, nil
	}
	if c.inFlight != nil {
		f := c.inFlight
		c.mu.Unlock()
		return nil, f
	}
	f := &agyFlight{done: make(chan struct{})}
	c.inFlight = f
	c.mu.Unlock()
	// The fetch runs detached from any caller's context with its own strict
	// timeout, so one caller cancelling does not abort the shared work.
	go func() {
		res := c.fetch()
		c.mu.Lock()
		c.inFlight = nil
		c.mu.Unlock()
		f.res = res
		close(f.done)
	}()
	return nil, f
}

// cachedStale returns the last successful response regardless of age.
func (c *antigravityUsageCache) cachedStale() *AntigravityUsageResponse {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cached == nil {
		return nil
	}
	return cloneAntigravityUsage(c.cached)
}

// putSuccess records a successful response in the cache.
func (c *antigravityUsageCache) putSuccess(resp *AntigravityUsageResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cached = cloneAntigravityUsage(resp)
	c.cachedAt = c.nowFunc()
}

// clear drops the cached success (binary missing, signed out).
func (c *antigravityUsageCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cached = nil
}

// fetch runs one `agy usage --json` invocation and classifies the outcome.
func (c *antigravityUsageCache) fetch() *agyUsageResult {
	now := c.nowFunc().UTC()
	command, stateDir := c.commandAndStateDir()
	bin, err := exec.LookPath(command)
	if err != nil {
		c.clear()
		return &agyUsageResult{resp: &AntigravityUsageResponse{
			Available: false,
			SignedIn:  false,
			FetchedAt: now.Format(time.RFC3339),
			Error:     fmt.Sprintf("%s not found on PATH", command),
			Groups:    []AntigravityUsageGroup{},
		}}
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.timeoutDur())
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "usage", "--json")
	// The state dir is the confined HOME; it may not exist yet, and a missing
	// cmd.Dir makes fork/exec fail with ENOENT before the binary starts.
	if stateDir != "" {
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			c.clear()
			return &agyUsageResult{resp: &AntigravityUsageResponse{
				Available: false,
				SignedIn:  false,
				FetchedAt: now.Format(time.RFC3339),
				Error:     fmt.Sprintf("cannot create state dir %s: %v", stateDir, err),
				Groups:    []AntigravityUsageGroup{},
			}}
		}
	}
	cmd.Dir = stateDir
	cmd.Env = antigravityUsageEnv(stateDir)
	cmd.SysProcAttr = procGroupSysProcAttr()
	cmd.Cancel = func() error {
		return procGroupKill(cmd)
	}
	cmd.WaitDelay = 500 * time.Millisecond
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &usageCapBuffer{buf: &stdout, remaining: antigravityStdoutCap}
	cmd.Stderr = &usageCapBuffer{buf: &stderr, remaining: antigravityStderrCap}
	runErr := cmd.Run()
	// Belt and braces on top of cmd.Cancel: ensure the whole process tree
	// is gone on timeout/cancel so no agy grandchild survives as an orphan.
	if ctx.Err() != nil && cmd.Process != nil {
		killProcGroupForce(cmd.Process.Pid)
	}
	if runErr == nil {
		var doc agyUsageDoc
		if jerr := json.Unmarshal(stdout.Bytes(), &doc); jerr != nil {
			return &agyUsageResult{err: fmt.Errorf("malformed JSON output from %s usage --json", command)}
		}
		if !strings.EqualFold(strings.TrimSpace(doc.Status), "SUCCESS") {
			status := strings.TrimSpace(doc.Status)
			if len(status) > 80 {
				status = status[:80]
			}
			return &agyUsageResult{err: fmt.Errorf("%s usage reported status %q", command, status)}
		}
		groups := doc.Command.Data.Groups
		if groups == nil {
			groups = []AntigravityUsageGroup{}
		}
		for i := range groups {
			if groups[i].Buckets == nil {
				groups[i].Buckets = []AntigravityUsageBucket{}
			}
		}
		resp := &AntigravityUsageResponse{
			Available:   true,
			SignedIn:    true,
			FetchedAt:   now.Format(time.RFC3339),
			Description: doc.Command.Data.Description,
			Groups:      groups,
		}
		c.putSuccess(resp)
		return &agyUsageResult{resp: cloneAntigravityUsage(resp)}
	}
	// Failure: the signed-out state first (the CLI's own wording, exit 1).
	combined := strings.ToLower(stderr.String() + "\n" + stdout.String())
	if antigravitySignedOut(combined) {
		c.clear()
		msg := sanitizeUsageError(stderr.String(), stdout.String())
		if msg == "" {
			msg = "account is not signed in"
		}
		return &agyUsageResult{resp: &AntigravityUsageResponse{
			Available: true,
			SignedIn:  false,
			FetchedAt: now.Format(time.RFC3339),
			Error:     msg,
			Groups:    []AntigravityUsageGroup{},
		}}
	}
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return &agyUsageResult{err: fmt.Errorf("%s usage timed out after %s", command, c.timeoutDur())}
		}
		return &agyUsageResult{err: fmt.Errorf("%s usage cancelled", command)}
	}
	msg := sanitizeUsageError(stderr.String(), stdout.String())
	if msg == "" {
		msg = runErr.Error()
	}
	return &agyUsageResult{err: errors.New(msg)}
}

// respond degrades a fetch result: a success (including the signed-out and
// missing-binary bodies the fetch already finalized) is returned as-is; a
// generic failure serves the cached success stale, or a signed_in:false body
// when there is nothing to serve stale.
func (c *antigravityUsageCache) respond(res *agyUsageResult) *AntigravityUsageResponse {
	if res.err == nil {
		resp := res.resp
		if resp.Groups == nil {
			resp.Groups = []AntigravityUsageGroup{}
		}
		for i := range resp.Groups {
			if resp.Groups[i].Buckets == nil {
				resp.Groups[i].Buckets = []AntigravityUsageBucket{}
			}
		}
		return resp
	}
	if cached := c.cachedStale(); cached != nil {
		cached.Stale = true
		cached.Error = res.err.Error()
		return cached
	}
	return &AntigravityUsageResponse{
		Available: true,
		SignedIn:  false,
		FetchedAt: c.nowFunc().UTC().Format(time.RFC3339),
		Error:     res.err.Error(),
		Groups:    []AntigravityUsageGroup{},
	}
}

// cloneAntigravityUsage deep-copies a response so the cache and the wire can
// never alias.
func cloneAntigravityUsage(r *AntigravityUsageResponse) *AntigravityUsageResponse {
	out := *r
	out.Groups = make([]AntigravityUsageGroup, len(r.Groups))
	for i, g := range r.Groups {
		out.Groups[i] = g
		out.Groups[i].Buckets = append([]AntigravityUsageBucket(nil), g.Buckets...)
		if out.Groups[i].Buckets == nil {
			out.Groups[i].Buckets = []AntigravityUsageBucket{}
		}
	}
	if out.Groups == nil {
		out.Groups = []AntigravityUsageGroup{}
	}
	return &out
}

// antigravitySignedOut classifies a failure body as the account being signed
// out, case-insensitively, matching the CLI's own wording.
func antigravitySignedOut(lowered string) bool {
	return strings.Contains(lowered, "please sign in") ||
		strings.Contains(lowered, "not signed in") ||
		strings.Contains(lowered, "sign in")
}

// sanitizeUsageError folds a failure's stdout/stderr into one short,
// single-line message. The subprocess only ever receives the allowlisted
// env, so nothing token-shaped can appear here beyond what the CLI itself
// printed; the fold keeps it a single bounded line regardless.
func sanitizeUsageError(stderr, stdout string) string {
	src := strings.TrimSpace(stderr)
	if src == "" {
		src = strings.TrimSpace(stdout)
	}
	src = strings.ReplaceAll(src, "\r\n", " ")
	src = strings.ReplaceAll(src, "\n", " ")
	src = strings.Join(strings.Fields(src), " ")
	if len(src) > 300 {
		src = src[:300] + "…"
	}
	return src
}

// antigravityUsageEnv builds the subprocess environment: the
// acpharness.DefaultPassEnv allowlist minus HOME (the server's home must
// never leak), plus HOME=<stateDir> and TERM=dumb. No Workbench token or API
// key is in the allowlist, so none can reach the child.
func antigravityUsageEnv(stateDir string) []string {
	out := make([]string, 0, len(acpharness.DefaultPassEnv)+2)
	for _, key := range acpharness.DefaultPassEnv {
		if key == "HOME" || key == "TERM" {
			continue
		}
		if v, ok := os.LookupEnv(key); ok {
			out = append(out, key+"="+v)
		}
	}
	out = append(out, "HOME="+stateDir, "TERM=dumb")
	return out
}

// usageCapBuffer is an io.Writer that stops accumulating after remaining
// bytes; the stream keeps draining so the child never blocks on a full pipe.
type usageCapBuffer struct {
	buf       *bytes.Buffer
	remaining int
}

func (c *usageCapBuffer) Write(p []byte) (int, error) {
	if c.remaining > 0 {
		n := len(p)
		if n > c.remaining {
			n = c.remaining
		}
		c.buf.Write(p[:n])
		c.remaining -= n
	}
	return len(p), nil
}

// handleAntigravityUsage serves GET /api/v1/harnesses/antigravity/usage.
// Every outcome is HTTP 200; degradation lives in the body's fields.
// ?refresh=1 (or true) bypasses the fresh cache but still deduplicates
// concurrent refreshes through the shared fetch.
func (s *Server) handleAntigravityUsage(w http.ResponseWriter, r *http.Request) {
	cache := s.antigravityUsage
	q := r.URL.Query().Get("refresh")
	force := q == "1" || strings.EqualFold(q, "true")
	resp, wait := cache.get(force)
	if resp != nil {
		writeJSON(w, http.StatusOK, resp)
		return
	}
	// Wait for the shared fetch or the caller's own disconnect, whichever
	// comes first. A caller leaving does not abort the shared fetch.
	select {
	case <-wait.done:
		writeJSON(w, http.StatusOK, cache.respond(wait.res))
	case <-r.Context().Done():
		// The shared fetch continues for the other waiters; with the client
		// gone there is nothing left to write.
	}
}
