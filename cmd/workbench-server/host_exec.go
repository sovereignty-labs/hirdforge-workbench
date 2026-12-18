// D56 — Guarded host execution (`host_exec`) with secretRef env injection.
//
// Keeps ACP harnesses (antigravity, claude-code, opencode) Landlock-confined
// to the thread worktree for all normal work, while giving depth-0 threads an
// explicit, server-side host execution seam for Vault, systemctl, and
// outside-worktree operations.
//
// Security invariants:
//   - Depth-0 only (omitted from child sessions).
//   - Held for explicit operator approval in managed and standard modes;
//     runs automatically in unmanaged mode (except catastrophic targets which
//     are hard-denied and git push which stays held in every mode).
//   - Catastrophic commands (block device writes, Workbench internal state /
//     secret stores) are hard-denied before reaching the approval queue.
//   - secretEnv values are resolved from the OS keychain strictly AFTER
//     operator approval (in Execute), so rejected calls never burn secretRefs.
//   - All HIRDFORGE_WORKBENCH_* env vars are stripped from the subprocess
//     environment, and dangerous loader/shell hijack variables are refused.
//   - All injected secret bytes (raw, trimmed, base64, URL-escaped,
//     JSON-escaped, multi-line segments) are scrubbed from stdout/stderr
//     before returning ToolResult or recording events.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/hostexec"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

const (
	hostExecToolName       = "host_exec"
	hostExecDefaultTimeout = hostexec.DefaultTimeout
	hostExecMinTimeout     = hostexec.MinTimeout
	hostExecMaxTimeout     = hostexec.MaxTimeout
	hostExecMaxOutputBytes = hostexec.MaxOutputBytes // 64 KiB per stream
	hostExecMaxSecretEnv   = hostexec.MaxSecretEnv
)

type hostExecTool struct {
	server    *Server
	threadID  string
	sessionID string
	ctx       context.Context
	// depth is the session depth (0 = top-level). Elevated execution (D57) is
	// refused when depth != 0; registration is already depth-0 only, this is
	// the structural backstop.
	depth int
}

func (t *hostExecTool) Name() string { return hostExecToolName }

func (t *hostExecTool) Description() string {
	return "Run a shell command on the Workbench host outside the Landlock worktree sandbox (for Vault CLI/API, systemctl, or host files outside the git worktree). Requires explicit operator approval in managed and standard modes; runs automatically in unmanaged mode (except catastrophic targets and git push). Never embed raw secrets in command — call request_secret first (use reuse='turn' for multi-step inspect/rotate/verify workflows) and pass secretEnv mapping env var names (e.g. {\"VAULT_TOKEN\": \"sref_...\"}) so Workbench injects them server-side and redacts secret bytes from stdout/stderr. Optional arguments: cwd (string, absolute host directory; defaults to thread worktree), secretEnv (object mapping env var name -> secretRef sref_...), timeoutMs (number, 1000..600000, default 120000), elevated (boolean; run through workbench-opsd instead — always held for operator approval AND a security-key confirmation on the separate ops console, in every mode including unmanaged; the default cwd is then the run-as user's home, never the worktree), runAs (\"kit\" (default) or \"root\"; only with elevated:true)."
}

// Parameters lists only the required argument because toolDefsFor marks every
// parameter key as required in the model's JSON schema.
func (t *hostExecTool) Parameters() map[string]string {
	return map[string]string{
		"command": "Shell command to execute on the host via /bin/bash -c (never embed raw secrets; reference secretEnv env vars instead)",
	}
}

// OptionalParameters documents the non-required arguments (D57 §4.1). They
// stay out of Parameters() because toolDefsFor marks every key there required.
func (t *hostExecTool) OptionalParameters() map[string]string {
	return map[string]string{
		"cwd":       "Absolute host directory. Non-elevated default: the thread worktree. Elevated default: the runAs user's home, never the worktree",
		"timeoutMs": "Integer 1000..600000 (default 120000)",
		"secretEnv": "Object mapping env var name -> secretRef (sref_...); values are injected server-side and redacted from output",
		"elevated":  "Boolean (default false). Run via workbench-opsd as kit or root; always held; requires security-key confirmation on the ops console",
		"runAs":     "\"kit\" (default) or \"root\"; only valid with elevated:true",
	}
}

// ParameterSchemas declares the typed JSON Schema of the non-string knobs so
// local models serialize booleans, integers, and objects natively.
func (t *hostExecTool) ParameterSchemas() map[string]toolpkg.PropertySchema {
	return map[string]toolpkg.PropertySchema{
		"timeoutMs": {Type: "integer"},
		"elevated":  {Type: "boolean"},
		"secretEnv": {Type: "object"},
	}
}

// parseHostExecSecretEnv parses and validates optional secretEnv / secret_env
// without consuming any secretRefs. Used by both policy classification and
// Execute so invalid env var names fail before burning any secretRef.
func parseHostExecSecretEnv(args map[string]any) (map[string]string, error) {
	if args == nil {
		return nil, nil
	}
	var raw any
	var present bool
	for _, k := range []string{"secretEnv", "secret_env"} {
		if v, ok := args[k]; ok && v != nil {
			raw = v
			present = true
			break
		}
	}
	if !present {
		return nil, nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, errInvalid("secretEnv must be an object mapping env var names to secretRef strings")
	}
	if len(m) > hostExecMaxSecretEnv {
		return nil, errInvalid(fmt.Sprintf("secretEnv may bind at most %d secrets per call", hostExecMaxSecretEnv))
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		key := strings.TrimSpace(k)
		if err := hostexec.ValidEnvName(key); err != nil {
			return nil, errInvalid(err.Error())
		}
		refStr, ok := v.(string)
		if !ok || strings.TrimSpace(refStr) == "" {
			return nil, errInvalid(fmt.Sprintf("secretEnv[%q] must be a non-empty secretRef string", key))
		}
		out[key] = strings.TrimSpace(refStr)
	}
	return out, nil
}

// hostExecCatastrophic checks whether a host_exec call targets a block device
// or Workbench's own internal state/secret stores.
func hostExecCatastrophic(cmd, cwd string) string { return hostexec.Catastrophic(cmd, cwd) }

// hostExecHoldReason builds a sanitized, human-readable approval card summary
// (naming injected env var keys, NEVER values).
func hostExecHoldReason(args map[string]any) string {
	secretEnv, err := parseHostExecSecretEnv(args)
	if err == nil && len(secretEnv) > 0 {
		keys := make([]string, 0, len(secretEnv))
		for k := range secretEnv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return "host command (unsandboxed; injects " + strings.Join(keys, ", ") + ")"
	}
	return "host command (unsandboxed)"
}

func (t *hostExecTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	command := strings.TrimSpace(argString(args, "command"))
	if command == "" {
		return toolpkg.ToolResult{Error: "command is required"}
	}
	elevated, runAs, err := parseHostExecElevation(args)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if elevated {
		return t.executeElevated(args, runAs)
	}

	cwd := strings.TrimSpace(argString(args, "cwd"))
	if cwd != "" {
		if !filepath.IsAbs(cwd) {
			return toolpkg.ToolResult{Error: "cwd must be an absolute path"}
		}
		cwd = filepath.Clean(cwd)
	} else if t.server != nil && t.threadID != "" {
		if th, ok := t.server.store.GetThread(t.threadID); ok && strings.TrimSpace(th.WorktreePath) != "" {
			cwd = th.WorktreePath
		}
	}
	if cwd == "" {
		if wd, err := os.Getwd(); err == nil {
			cwd = wd
		}
	}

	// Defense-in-depth: re-check catastrophic block inside Execute in case the
	// tool was ever invoked directly without the policy wrapper.
	if why := hostExecCatastrophic(command, cwd); why != "" {
		return toolpkg.ToolResult{Error: "refused: " + why}
	}

	info, err := os.Stat(cwd)
	if err != nil {
		return toolpkg.ToolResult{Error: fmt.Sprintf("invalid cwd %q: %v", cwd, err)}
	}
	if !info.IsDir() {
		return toolpkg.ToolResult{Error: fmt.Sprintf("cwd %q is not a directory", cwd)}
	}

	timeout := hostExecDefaultTimeout
	timeoutMs, err := parseOptionalInt64(args, "timeoutMs", "timeout_ms")
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	if timeoutMs < 0 {
		return toolpkg.ToolResult{Error: "timeoutMs must be positive"}
	}
	if timeoutMs > 0 {
		timeout = time.Duration(timeoutMs) * time.Millisecond
		if timeout < hostExecMinTimeout || timeout > hostExecMaxTimeout {
			return toolpkg.ToolResult{Error: fmt.Sprintf("timeoutMs must be between %dms and %dms", hostExecMinTimeout.Milliseconds(), hostExecMaxTimeout.Milliseconds())}
		}
	}

	secretBindings, err := parseHostExecSecretEnv(args)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}

	parentCtx := t.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}

	// Resolve secrets strictly after all validation & operator approval.
	envKeys := make([]string, 0, len(secretBindings))
	for k := range secretBindings {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)

	resolvedSecrets := make(map[string]string, len(envKeys))
	for _, envKey := range envKeys {
		refID := secretBindings[envKey]
		val, _, serr := t.server.useSecretRefForTurn(parentCtx, t.threadID, t.sessionID, refID, "host_exec:"+envKey)
		if serr != nil {
			return toolpkg.ToolResult{Error: fmt.Sprintf("secretEnv[%s]: %v", envKey, serr)}
		}
		resolvedSecrets[envKey] = val
	}

	env := buildHostExecEnv(os.Environ(), resolvedSecrets)

	execCtx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	shell, flag := hostExecShellCmd()
	cmd := exec.Command(shell, flag, command)
	cmd.Dir = cwd
	cmd.Env = env
	cmd.SysProcAttr = procGroupSysProcAttr()

	stdoutBuf := hostexec.NewLimitedBuffer(hostExecMaxOutputBytes)
	stderrBuf := hostexec.NewLimitedBuffer(hostExecMaxOutputBytes)
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	started := time.Now()
	if err := cmd.Start(); err != nil {
		safeErr := redactHostExecSecrets(err.Error(), resolvedSecrets)
		return toolpkg.ToolResult{Error: "start host_exec: " + safeErr}
	}

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	var waitErr error
	timedOut := false
	select {
	case waitErr = <-waitDone:
	case <-execCtx.Done():
		timedOut = errors.Is(execCtx.Err(), context.DeadlineExceeded)
		if cmd.Process != nil {
			// Kill the entire process tree so backgrounded children cannot outlive
			// the approved call with injected secrets in their environment.
			killProcGroupForce(cmd.Process.Pid)
		}
		waitErr = <-waitDone
	}
	durMS := time.Since(started).Milliseconds()

	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	if timedOut && exitCode == 0 {
		exitCode = 124
	}

	stdout := redactHostExecSecrets(stdoutBuf.String(), resolvedSecrets)
	stderr := redactHostExecSecrets(stderrBuf.String(), resolvedSecrets)
	truncated := stdoutBuf.Truncated() || stderrBuf.Truncated()

	if t.server != nil && t.threadID != "" {
		payload := map[string]any{
			"cwd":             cwd,
			"exit_code":       exitCode,
			"timed_out":       timedOut,
			"duration_ms":     durMS,
			"secret_env_keys": envKeys,
			"command_excerpt": truncate(command),
		}
		var sesPtr *string
		if t.sessionID != "" {
			sid := t.sessionID
			sesPtr = &sid
		}
		t.server.emitThreadEvent(t.threadID, sesPtr, "host_exec.completed", payload)
		t.server.event("host_exec.completed", eventRefs{threadID: t.threadID, sessionID: t.sessionID}, payload)
	}

	out := map[string]any{
		"exitCode":   exitCode,
		"cwd":        cwd,
		"stdout":     stdout,
		"stderr":     stderr,
		"truncated":  truncated,
		"timedOut":   timedOut,
		"durationMs": durMS,
	}
	if len(envKeys) > 0 {
		out["injectedEnv"] = envKeys
	}
	return jsonToolOutput(out)
}

// buildHostExecEnv returns a sanitized copy of baseEnv with all
// HIRDFORGE_WORKBENCH_* variables stripped and secrets overlaid cleanly.
func buildHostExecEnv(baseEnv []string, secrets map[string]string) []string {
	out := make([]string, 0, len(baseEnv)+len(secrets))
	for _, kv := range baseEnv {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		key := kv[:eq]
		if strings.HasPrefix(strings.ToUpper(key), "HIRDFORGE_WORKBENCH_") {
			continue
		}
		if _, override := secrets[key]; override {
			continue
		}
		out = append(out, kv)
	}
	keys := make([]string, 0, len(secrets))
	for k := range secrets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, k+"="+secrets[k])
	}
	return out
}

// redactHostExecSecrets is the shared D56 redactor (moved to pkg/hostexec by D57).
func redactHostExecSecrets(text string, secrets map[string]string) string {
	return hostexec.Redact(text, secrets)
}
