// D57 — elevated host execution through the privilege-separated
// workbench-opsd daemon (contract §4.1–§4.4).
//
// The Workbench approval is the cheap, forgeable first stage; opsd's own
// security-key confirmation on a separate origin is the authority. Secret
// refs are resolved ONLY after opsd reports `confirmed`, so a rejected,
// expired or cancelled request never burns a secret ref (D56 invariant).
package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/hostexec"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

const (
	ruleHostExecElevated            = "host.exec.elevated"
	ruleHostExecElevatedInvalid     = "host.exec.elevated.invalid"
	ruleHostExecElevatedUnavailable = "host.exec.elevated.unavailable"
)

// parseHostExecElevation strictly parses `elevated` and `runAs`/`run_as`
// (§4.1). It is pure: policy classification and Execute both call it.
func parseHostExecElevation(args map[string]any) (elevated bool, runAs string, err error) {
	if v, ok := args["elevated"]; ok && v != nil {
		b, isBool := v.(bool)
		if !isBool {
			return false, "", errInvalid("elevated must be a JSON boolean")
		}
		elevated = b
	}
	var vals []string
	for _, k := range []string{"runAs", "run_as"} {
		v, ok := args[k]
		if !ok || v == nil {
			continue
		}
		s, isStr := v.(string)
		if !isStr {
			return false, "", errInvalid(k + " must be a string")
		}
		vals = append(vals, s)
	}
	if len(vals) == 2 && vals[0] != vals[1] {
		return false, "", errInvalid("runAs and run_as must be equal when both are given")
	}
	if len(vals) > 0 {
		runAs = vals[0]
		if !hostexec.ValidRunAs(runAs) {
			return false, "", errInvalid(`runAs must be "kit" or "root"`)
		}
		if !elevated {
			return false, "", errInvalid("runAs is only valid with elevated:true")
		}
	}
	if elevated && runAs == "" {
		runAs = hostexec.RunAsKit
	}
	return elevated, runAs, nil
}

// hostExecElevatedHoldReason names secret keys, never values.
func hostExecElevatedHoldReason(runAs string, args map[string]any) string {
	reason := "elevated host command as " + runAs + " (security-key confirmation required"
	if sec, err := parseHostExecSecretEnv(args); err == nil && len(sec) > 0 {
		reason += "; injects " + strings.Join(hostexec.SortedKeys(sec), ", ")
	}
	return reason + ")"
}

func (t *hostExecTool) emitElevated(kind string, payload map[string]any) {
	if t.server == nil || t.threadID == "" {
		return
	}
	var sesPtr *string
	if t.sessionID != "" {
		sid := t.sessionID
		sesPtr = &sid
	}
	t.server.emitThreadEvent(t.threadID, sesPtr, kind, payload)
	t.server.event(kind, eventRefs{threadID: t.threadID, sessionID: t.sessionID}, payload)
}

func (t *hostExecTool) executeElevated(args map[string]any, runAs string) toolpkg.ToolResult {
	if t.depth != 0 {
		return toolpkg.ToolResult{Error: "elevated host_exec is not available to child sessions"}
	}
	// 1. Re-validate. An empty cwd stays empty: opsd picks the runAs home.
	command := strings.TrimSpace(argString(args, "command"))
	if err := hostexec.ValidateCommand(command); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	cwd := strings.TrimSpace(argString(args, "cwd"))
	if cwd != "" {
		if !filepath.IsAbs(cwd) {
			return toolpkg.ToolResult{Error: "cwd must be an absolute path"}
		}
		cwd = filepath.Clean(cwd)
		if err := hostexec.ValidateDisplayPath(cwd); err != nil {
			return toolpkg.ToolResult{Error: err.Error()}
		}
	}
	if why := hostexec.CatastrophicElevated(command, cwd); why != "" {
		return toolpkg.ToolResult{Error: "refused: " + why}
	}
	timeoutMs, err := parseOptionalInt64(args, "timeoutMs", "timeout_ms")
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	timeout, err := hostexec.ValidateTimeoutMS(timeoutMs)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	bindings, err := parseHostExecSecretEnv(args)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	envKeys := hostexec.SortedKeys(bindings)
	if err := hostexec.ValidateSecretEnvKeys(envKeys); err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}

	if t.server == nil || strings.TrimSpace(t.server.cfg.OpsdSocket) == "" {
		return toolpkg.ToolResult{Error: "elevated unavailable: elevated host execution is not configured on this host (" + envOpsdSocket + " unset)"}
	}
	sock := t.server.cfg.OpsdSocket
	parentCtx := t.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	client := newOpsdClient(sock)

	unavailable := func(reason string) toolpkg.ToolResult {
		t.emitElevated("host_exec.elevated_unavailable", map[string]any{"run_as": runAs, "reason": reason})
		return toolpkg.ToolResult{Error: "elevated unavailable: " + reason}
	}

	// 2. Health: nothing is spawned and no secret ref is touched on failure.
	h, err := client.health(parentCtx)
	if err != nil {
		return unavailable(fmt.Sprintf("workbench-opsd not reachable at %s: %v", sock, err))
	}
	if !h.OK || h.Protocol != hostexec.Protocol {
		return unavailable(fmt.Sprintf("workbench-opsd at %s is not ready (ok=%v protocol=%d)", sock, h.OK, h.Protocol))
	}
	if h.Enrolled == 0 {
		return unavailable("no approver enrolled on workbench-opsd")
	}

	// 3. Submit (names only, never values).
	rctx := hostexec.RequestContext{ThreadID: t.threadID, SessionID: t.sessionID}
	if th, ok := t.server.store.GetThread(t.threadID); ok {
		rctx.ThreadTitle = th.Title
	}
	created, err := client.create(parentCtx, hostexec.CreateRequest{
		Protocol: hostexec.Protocol, Command: command, Cwd: cwd, RunAs: runAs,
		TimeoutMS: timeout.Milliseconds(), SecretEnvKeys: envKeys, Context: rctx,
	})
	if err != nil {
		var oe *opsdError
		if errors.As(err, &oe) && oe.Status == 503 {
			return unavailable("no approver enrolled on workbench-opsd")
		}
		if errors.As(err, &oe) {
			t.emitElevated("host_exec.elevated.refused", map[string]any{"run_as": runAs, "code": oe.Code, "reason": oe.Message})
			return toolpkg.ToolResult{Error: "workbench-opsd refused the request: " + oe.Code + ": " + oe.Message}
		}
		return unavailable(fmt.Sprintf("workbench-opsd request failed: %v", err))
	}
	basePayload := map[string]any{"opsd_request_id": created.ID, "short": created.Short, "run_as": runAs}
	with := func(extra map[string]any) map[string]any {
		out := map[string]any{}
		for k, v := range basePayload {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	t.emitElevated("host_exec.elevated.awaiting_confirmation", with(map[string]any{
		"confirm_url": created.ConfirmURL, "expires_at": created.ExpiresAt,
	}))

	cancelRemote := func() {
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = client.cancel(cctx, created.ID, created.ExecToken)
	}

	// 4. Long-poll until terminal or confirmed.
	var confirmed bool
	for !confirmed {
		st, err := client.status(parentCtx, created.ID, created.ExecToken, opsdPollWait)
		if err != nil {
			if parentCtx.Err() != nil {
				cancelRemote()
				t.emitElevated("host_exec.elevated.cancelled", with(map[string]any{"reason": "session cancelled"}))
				return toolpkg.ToolResult{Error: "elevated host_exec cancelled before confirmation"}
			}
			var oe *opsdError
			if errors.As(err, &oe) && oe.Status == 404 {
				t.emitElevated("host_exec.elevated_unavailable", with(map[string]any{"reason": "opsd lost the request (restarted?)"}))
				return toolpkg.ToolResult{Error: "elevated unavailable: workbench-opsd no longer knows request " + created.ID + " (it restarted?); nothing ran"}
			}
			cancelRemote()
			t.emitElevated("host_exec.elevated_unavailable", with(map[string]any{"reason": err.Error()}))
			return toolpkg.ToolResult{Error: "elevated unavailable: lost contact with workbench-opsd while waiting: " + err.Error()}
		}
		switch st.State {
		case hostexec.StateConfirmed:
			confirmed = true
		case hostexec.StateRejected:
			t.emitElevated("host_exec.elevated.rejected", with(map[string]any{"reason": st.RejectReason}))
			return toolpkg.ToolResult{Error: "rejected on ops console: " + st.RejectReason}
		case hostexec.StateExpired:
			t.emitElevated("host_exec.elevated.expired", with(nil))
			return toolpkg.ToolResult{Error: "confirmation expired (not confirmed within 10m)"}
		case hostexec.StateCancelled:
			t.emitElevated("host_exec.elevated.cancelled", with(map[string]any{"reason": "cancelled on opsd"}))
			return toolpkg.ToolResult{Error: "elevated host_exec was cancelled"}
		case hostexec.StateAwaiting:
		default:
			t.emitElevated("host_exec.elevated_unavailable", with(map[string]any{"reason": "unexpected state " + st.State}))
			return toolpkg.ToolResult{Error: "elevated unavailable: unexpected opsd state " + st.State}
		}
	}

	// 5. Only now resolve secret refs (never burned for reject/expire/cancel).
	resolved := make(map[string]string, len(envKeys))
	for _, k := range envKeys {
		val, _, serr := t.server.useSecretRefForTurn(parentCtx, t.threadID, t.sessionID, bindings[k], "host_exec.elevated:"+k)
		if serr != nil {
			cancelRemote()
			t.emitElevated("host_exec.elevated.cancelled", with(map[string]any{"reason": "secret resolution failed"}))
			return toolpkg.ToolResult{Error: fmt.Sprintf("secretEnv[%s]: %v", k, serr)}
		}
		resolved[k] = val
	}
	res, err := client.execute(parentCtx, created.ID, created.ExecToken, resolved)
	if err != nil {
		msg := hostexec.Redact(err.Error(), resolved)
		t.emitElevated("host_exec.elevated.failed", with(map[string]any{"reason": msg}))
		return toolpkg.ToolResult{Error: "elevated host_exec failed: " + msg}
	}

	// 6. Report (double redaction: opsd already redacted).
	stdout := hostexec.Redact(res.Stdout, resolved)
	stderr := hostexec.Redact(res.Stderr, resolved)
	payload := with(map[string]any{
		"cwd": res.Cwd, "exit_code": res.ExitCode, "timed_out": res.TimedOut,
		"duration_ms": res.DurationMS, "secret_env_keys": envKeys,
		"command_excerpt": truncate(command),
		"elevated":        true, "audit_seq": res.AuditSeq,
	})
	t.emitElevated("host_exec.completed", payload)

	out := map[string]any{
		"exitCode": res.ExitCode, "cwd": res.Cwd, "stdout": stdout, "stderr": stderr,
		"truncated": res.Truncated, "timedOut": res.TimedOut, "durationMs": res.DurationMS,
		"elevated": true, "runAs": runAs, "opsdRequestId": created.ID, "auditSeq": res.AuditSeq,
	}
	if len(envKeys) > 0 {
		out["injectedEnv"] = envKeys
	}
	return jsonToolOutput(out)
}

// mustSecretEnv returns the parsed bindings (already validated by the caller;
// an error here yields an empty map).
func mustSecretEnv(args map[string]any) map[string]string {
	m, _ := parseHostExecSecretEnv(args)
	return m
}

// handleOpsdStatus proxies opsd's health for the settings panel (D57 §4.4).
// An unreachable opsd is reported as such in the body (200), never hidden.
func (s *Server) handleOpsdStatus(w http.ResponseWriter, r *http.Request) {
	sock := strings.TrimSpace(s.cfg.OpsdSocket)
	if sock == "" {
		writeJSON(w, http.StatusOK, map[string]any{"configured": false})
		return
	}
	h, err := newOpsdClient(sock).health(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"configured": true, "reachable": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"configured": true, "reachable": true, "health": h})
}
