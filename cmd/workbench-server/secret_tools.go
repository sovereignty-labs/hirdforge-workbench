// P14 (D43) agent tool: request_secret.
//
// Blocks the calling depth-0 turn until the operator submits a secret value
// privately via the workbench UI/REST endpoint, cancels, or timeoutMs elapses.
// Never returns the secret value — returns only an opaque one-time secretRef
// handle scoped to this thread.
package main

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	storepkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/store"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

const requestSecretToolName = "request_secret"

type requestSecretTool struct {
	server    *Server
	threadID  string
	sessionID string
	ctx       context.Context
}

func (t *requestSecretTool) Name() string { return requestSecretToolName }

func (t *requestSecretTool) Description() string {
	return "Ask the operator to enter a secret privately without ever exposing the secret value to the model, transcript, or logs. Blocks until the operator submits, cancels, or the timeout expires. On submit, returns an opaque secretRef (valid for 15 minutes, scoped to this thread) to pass into host_exec (via secretEnv) or schedule_task (via signature.secretRef). Optional arguments: reuse (string, 'once' [default, single-use] or 'turn' [reusable across approved host_exec calls in this turn and auto-revoked when the turn ends]), placeholder (string, input hint), timeoutMs (number, 1000..3600000, default 600000), clientRequestId (string, idempotency key so retries attach to the same prompt without re-asking)."
}

// Parameters lists only the required arguments because toolDefsFor marks every
// parameter key as required in the model's JSON schema. Optional arguments
// (placeholder, timeoutMs, clientRequestId) are documented in Description and
// parsed in Execute.
func (t *requestSecretTool) Parameters() map[string]string {
	return map[string]string{
		"label":  "Short human-readable name for the secret (e.g. 'Webhook signing secret')",
		"reason": "Clear explanation of why the secret is needed and what tool will consume it",
	}
}

func (t *requestSecretTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	label, _ := args["label"].(string)
	reason, _ := args["reason"].(string)
	placeholder, _ := args["placeholder"].(string)

	var reuse string
	for _, k := range []string{"reuse", "reuseScope", "reuse_scope"} {
		if s, ok := args[k].(string); ok && strings.TrimSpace(s) != "" {
			reuse = strings.TrimSpace(s)
			break
		}
	}

	var clientReqID string
	for _, k := range []string{"clientRequestId", "client_request_id"} {
		if s, ok := args[k].(string); ok && strings.TrimSpace(s) != "" {
			clientReqID = strings.TrimSpace(s)
			break
		}
	}

	timeoutMs, err := parseOptionalInt64(args, "timeoutMs", "timeout_ms")
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}

	ctx := t.ctx
	if ctx == nil {
		ctx = context.Background()
	}

	res, err := t.server.requestSecret(ctx, t.threadID, t.sessionID, requestSecretInput{
		Label:           label,
		Reason:          reason,
		Placeholder:     placeholder,
		Reuse:           reuse,
		TimeoutMs:       timeoutMs,
		ClientRequestID: clientReqID,
	})
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}

	out := map[string]any{
		"status":    res.Status,
		"requestId": res.RequestID,
	}
	switch res.Status {
	case storepkg.SecretRequestSubmitted:
		out["secretRef"] = res.SecretRef
		out["expiresAt"] = res.ExpiresAt
		out["label"] = res.Label
		if res.ReuseScope != "" {
			out["reuse"] = res.ReuseScope
		}
	case storepkg.SecretRequestCancelled:
		if res.Reason != "" {
			out["reason"] = res.Reason
		}
	}
	return jsonToolOutput(out)
}

func parseOptionalInt64(args map[string]interface{}, keys ...string) (int64, error) {
	for _, k := range keys {
		raw, ok := args[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case float64:
			return int64(v), nil
		case int:
			return int64(v), nil
		case int64:
			return v, nil
		case json.Number:
			n, err := v.Int64()
			if err != nil {
				return 0, errInvalid(k + " must be an integer")
			}
			return n, nil
		case string:
			s := strings.TrimSpace(v)
			if s == "" {
				return 0, nil
			}
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil {
				return 0, errInvalid(k + " must be an integer")
			}
			return n, nil
		default:
			return 0, errInvalid(k + " must be a number")
		}
	}
	return 0, nil
}
