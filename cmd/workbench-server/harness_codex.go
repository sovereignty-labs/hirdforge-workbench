package main

// Codex CLI adapter: `codex exec --json` streams one JSON event per line
// (NDJSON); the turn's answer arrives as {"type":"item.completed",
// "item":{"type":"agent_message","text":"..."}}. Events without that shape
// (thread.started, token_count, turn.completed, …) are streamed as status
// text when they carry a human-readable message, never fatal.
//
// Sign in with `codex login` (ChatGPT plan) or export OPENAI_API_KEY.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sovereignty-labs/hirdforge-workbench/pkg/harness"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

// CodexHarnessID is the registry id of the Codex CLI adapter.
const CodexHarnessID = "codex-cli"

// codexCommandOutputCap bounds tool_start/tool_end excerpts so huge tool
// inputs or outputs can never flood the frame stream.
const codexCommandOutputCap = 2000

const (
	// codexReauthMode advertises CLI-managed authentication (`codex login` or
	// OPENAI_API_KEY) so smartDefaultHarness and pickDefaultHarness skip
	// codex-cli when signed out without mislabeling it as an ACP browser-OAuth
	// or OpenCode API-key flow.
	codexReauthMode = "cli"

	codexAuthProbeTimeout = 2 * time.Second

	// codexWorkbenchMCPTokenEnvVar is the child environment variable holding
	// the per-turn Workbench MCP bridge bearer token. Its HIRDFORGE_WORKBENCH_*_TOKEN
	// name ensures tools.ChildEnv scrubs any stale inherited value before
	// injecting the fresh per-turn token, and referencing it via
	// bearer_token_env_var keeps the secret out of CLI argv / process listings.
	codexWorkbenchMCPTokenEnvVar = "HIRDFORGE_WORKBENCH_MCP_TOKEN"
)

// NewCodexHarness builds the Codex CLI adapter.
func NewCodexHarness() harness.Harness {
	return NewOSSCLIHarness(ossCLIDriver{
		ID:         CodexHarnessID,
		Name:       "Codex CLI",
		Binary:     "codex",
		Homepage:   "https://github.com/openai/codex",
		License:    "Apache-2.0",
		BaseArgs:   []string{"exec", "--json"},
		ModelFlag:  "-m",
		AuthHint:   "Run `codex login` for a ChatGPT-plan sign-in, or export OPENAI_API_KEY.",
		ReauthMode: codexReauthMode,
		AuthProbe:  codexAuthProbe,
		// The prompt is a positional argument and may itself begin with a
		// dash ("--full-auto", "-c model=...", or "-"): `--` separates it
		// from codex's own flags so it is never parsed as one, and never
		// read as stdin.
		PromptArgs: func(p string) []string { return []string{"--", p} },
		// P1-3 (Audit #7): a read-only review turn gets codex's own
		// read-only sandbox and never a write-capable approval mode.
		ModeArgs: func(mode string, base []string) (extra, baseOut []string) {
			if !readOnlyTurnMode(mode) {
				return nil, base
			}
			baseOut = dropArg(base, "--full-auto")
			return []string{"--sandbox", "read-only"}, baseOut
		},
		MCPArgs: codexMCPArgs,
		NewStream: func() func(line []byte, text func(string), done func(string)) {
			return newCodexStreamParser(nil)
		},
		NewStreamWithIO: func(io harness.TurnIO, done func(string)) func(line []byte, text func(string)) {
			stream := newCodexStreamParser(io)
			return func(line []byte, text func(string)) {
				stream(line, text, done)
			}
		},
	})
}

// parseCodexStream handles one stateless NDJSON line of `codex exec --json`
// (the plain-text shape kept for callers without a TurnIO).
func parseCodexStream(line []byte, text func(string), done func(string)) {
	parseCodexStreamWithIO(line, text, nil, done, nil)
}

// newCodexStreamParser returns a per-turn NDJSON line parser that tracks
// started tool calls so paired tool_start/tool_end frames carry consistent
// call IDs and durations, and unpaired item.completed tool items still emit
// a matching tool_start before tool_end.
func newCodexStreamParser(io harness.TurnIO) func(line []byte, text func(string), done func(string)) {
	started := map[string]time.Time{}
	return func(line []byte, text func(string), done func(string)) {
		parseCodexStreamWithIO(line, text, io, done, started)
	}
}

// parseCodexStreamWithIO handles one NDJSON line of `codex exec --json`.
// Structured tool lifecycle (Wave 3.6): tool items (command_execution,
// mcp_tool_call, file_change, web_search, etc.) emit io.ToolStart/io.ToolEnd
// frames (unrouted — the CLI performed them without asking) instead of raw
// "$ cmd" prose. When io is nil the tool frames are dropped and the legacy
// plain-text fallback is streamed instead.
func parseCodexStreamWithIO(line []byte, text func(string), io harness.TurnIO, done func(string), started map[string]time.Time) {
	if len(line) == 0 || line[0] != '{' {
		// Plain-text lines (some codex versions log outside JSON mode):
		// stream them, but never treat them as the final answer.
		if s := trimNewline(line); s != "" {
			text(s + "\n")
		}
		return
	}
	var ev map[string]any
	if err := json.Unmarshal(line, &ev); err != nil {
		return
	}
	typ, _ := ev["type"].(string)
	switch typ {
	case "item.started":
		item, _ := ev["item"].(map[string]any)
		if io == nil || item == nil || codexIsBuiltinWorkbenchMCP(item) {
			return
		}
		info, isTool := codexToolInfo(item)
		if !isTool {
			return
		}
		if started != nil {
			started[info.callID] = time.Now()
		}
		io.ToolStart(harness.ToolStart{
			CallID:      info.callID,
			Tool:        info.tool,
			ArgsExcerpt: truncateUTF8(info.argsExcerpt, codexCommandOutputCap),
			AutoReview:  map[string]any{"unrouted": true, "cli": CodexHarnessID},
		})
	case "item.completed":
		item, _ := ev["item"].(map[string]any)
		if item == nil || codexIsBuiltinWorkbenchMCP(item) {
			return
		}
		kind, _ := item["type"].(string)
		switch kind {
		case "agent_message":
			body, _ := item["text"].(string)
			if body == "" {
				return
			}
			// The turn's answer: stream it, and it is final unless a later
			// agent_message replaces it.
			text(body + "\n")
			done(body)
		case "reasoning":
			body, _ := item["text"].(string)
			if body != "" && io != nil {
				io.Thought(body)
			} else if s, ok := item["title"].(string); ok && s != "" {
				text(s + "\n")
			}
		case "error":
			if msg, _ := item["message"].(string); msg != "" {
				text("error: " + msg + "\n")
			} else if msg, _ := item["text"].(string); msg != "" {
				text("error: " + msg + "\n")
			}
		default:
			info, isTool := codexToolInfo(item)
			if !isTool {
				if s, ok := item["title"].(string); ok && s != "" {
					text(s + "\n")
				}
				return
			}
			if io == nil {
				// No TurnIO (plain-text caller): keep the legacy shape.
				if kind == "command_execution" && info.command != "" {
					text("$ " + info.command + "\n")
				} else if s, ok := item["title"].(string); ok && s != "" {
					text(s + "\n")
				}
				return
			}
			var durationMS int64
			if started != nil {
				if startAt, ok := started[info.callID]; ok {
					durationMS = time.Since(startAt).Milliseconds()
					delete(started, info.callID)
				} else {
					io.ToolStart(harness.ToolStart{
						CallID:      info.callID,
						Tool:        info.tool,
						ArgsExcerpt: truncateUTF8(info.argsExcerpt, codexCommandOutputCap),
						AutoReview:  map[string]any{"unrouted": true, "cli": CodexHarnessID},
					})
				}
			}
			io.ToolEnd(harness.ToolEnd{
				CallID:        info.callID,
				Tool:          info.tool,
				OK:            info.ok,
				ResultExcerpt: truncateUTF8(info.resultExcerpt, codexCommandOutputCap),
				Error:         info.errText,
				ExitCode:      info.exitCode,
				DurationMS:    durationMS,
				Summary:       info.summary,
				Command:       truncateUTF8(info.command, codexCommandOutputCap),
				Path:          info.path,
				Unrouted:      true,
				AutoReview:    map[string]any{"unrouted": true, "cli": CodexHarnessID},
			})
		}
	case "turn.failed":
		if s := nestedString(ev, "error", "message"); s != "" {
			text("turn failed: " + s + "\n")
		}
	case "error":
		if s, ok := ev["message"].(string); ok && s != "" {
			text("error: " + s + "\n")
		}
	default:
		// Status events: stream a message when one is present.
		if s, ok := ev["message"].(string); ok && s != "" {
			text(s + "\n")
		}
	}
}

type codexToolCallInfo struct {
	callID        string
	tool          string
	argsExcerpt   string
	resultExcerpt string
	errText       string
	exitCode      *int
	summary       string
	command       string
	path          string
	ok            bool
}

// codexIsBuiltinWorkbenchMCP reports whether a Codex NDJSON item represents an
// MCP tool call targeting Workbench's own built-in loopback MCP bridge.
// mcp_bridge.go is the single authoritative, policy-gated lifecycle emitter
// for those calls, so parseCodexStreamWithIO suppresses Codex's duplicate
// item.started / item.completed frames for them.
func codexIsBuiltinWorkbenchMCP(item map[string]any) bool {
	if kind, _ := item["type"].(string); kind != "mcp_tool_call" {
		return false
	}
	server, _ := item["server"].(string)
	return strings.TrimSpace(server) == builtinMCPServerName
}

// codexToolInfo extracts normalized Workbench ToolStart/ToolEnd metadata from a
// Codex NDJSON item. Non-tool items (empty kind, agent_message, reasoning,
// error) and built-in Workbench MCP calls (emitted authoritatively by
// mcp_bridge.go) return isTool=false.
func codexToolInfo(item map[string]any) (codexToolCallInfo, bool) {
	if codexIsBuiltinWorkbenchMCP(item) {
		return codexToolCallInfo{}, false
	}
	kind, _ := item["type"].(string)
	switch kind {
	case "", "agent_message", "reasoning", "error":
		return codexToolCallInfo{}, false
	}

	status, _ := item["status"].(string)
	ok := status != "failed" && status != "declined" && status != "error" && item["error"] == nil
	callID := codexCallID(item, kind)

	switch kind {
	case "command_execution":
		cmd, _ := item["command"].(string)
		var errText string
		if item["error"] != nil {
			errText = codexFormatAny(item["error"])
		} else if status == "declined" {
			errText = "command declined"
		}
		var exitCode *int
		if ec := codexExitCodeInt(item); ec != nil {
			if *ec != 0 {
				ok = false
			}
			if !ok {
				exitCode = ec
			}
		} else if (status == "failed" || status == "error") && errText == "" {
			errText = "command " + status
		}
		output := codexFirstString(item, "output", "aggregated_output")
		if output == "" && errText != "" {
			output = errText
		}
		return codexToolCallInfo{
			callID:        callID,
			tool:          "exec",
			argsExcerpt:   cmd,
			resultExcerpt: output,
			errText:       errText,
			exitCode:      exitCode,
			summary:       codexToolSummary(cmd, ok),
			command:       cmd,
			ok:            ok,
		}, true

	case "mcp_tool_call":
		server, _ := item["server"].(string)
		toolName, _ := item["tool"].(string)
		fullTool := toolName
		if server != "" && toolName != "" {
			fullTool = server + "/" + toolName
		} else if fullTool == "" {
			if server != "" {
				fullTool = server
			} else {
				fullTool = "mcp_tool_call"
			}
		}
		if rm, okMap := item["result"].(map[string]any); okMap {
			if isErr, _ := rm["isError"].(bool); isErr {
				ok = false
			} else if isErr, _ := rm["is_error"].(bool); isErr {
				ok = false
			}
		}
		args := codexFormatAny(item["arguments"])
		res := codexFormatAny(item["result"])
		var errText string
		if item["error"] != nil {
			errText = codexFormatAny(item["error"])
			res = errText
		}
		return codexToolCallInfo{
			callID:        callID,
			tool:          fullTool,
			argsExcerpt:   args,
			resultExcerpt: res,
			errText:       errText,
			summary:       codexNamedToolSummary(fullTool, ok, ""),
			ok:            ok,
		}, true

	case "file_change":
		firstPath, desc := codexDescribeFileChanges(item)
		res := codexFirstString(item, "output", "patch", "diff")
		if res == "" {
			res = desc
		}
		return codexToolCallInfo{
			callID:        callID,
			tool:          "file_change",
			argsExcerpt:   desc,
			resultExcerpt: res,
			summary:       codexNamedToolSummary("file_change", ok, desc),
			path:          firstPath,
			ok:            ok,
		}, true

	case "web_search":
		query := codexFirstString(item, "query", "text")
		if query == "" {
			query = codexFormatAny(item["action"])
		}
		res := codexFirstString(item, "output", "text")
		if res == "" {
			res = codexFormatAny(item["results"])
		}
		return codexToolCallInfo{
			callID:        callID,
			tool:          "web_search",
			argsExcerpt:   query,
			resultExcerpt: res,
			summary:       codexNamedToolSummary("web_search", ok, query),
			ok:            ok,
		}, true

	default:
		args := codexFirstString(item, "title", "text", "query", "command", "name")
		if args == "" {
			args = codexFormatAny(item["arguments"])
		}
		if args == "" {
			args = codexFormatAny(item["input"])
		}
		res := codexFirstString(item, "output", "text")
		if res == "" {
			res = codexFormatAny(item["result"])
		}
		var errText string
		if item["error"] != nil {
			errText = codexFormatAny(item["error"])
			res = errText
		}
		return codexToolCallInfo{
			callID:        callID,
			tool:          kind,
			argsExcerpt:   args,
			resultExcerpt: res,
			errText:       errText,
			summary:       codexNamedToolSummary(kind, ok, args),
			path:          codexFirstString(item, "path", "file_path"),
			ok:            ok,
		}, true
	}
}

// codexCallID derives a stable call id from the item's id (or its kind/command).
func codexCallID(item map[string]any, kind string) string {
	if id, ok := item["id"].(string); ok && id != "" {
		return "codex-" + id
	}
	if cmd, ok := item["command"].(string); ok && cmd != "" {
		return "codex-cmd-" + truncateUTF8(cmd, 64)
	}
	if kind != "" {
		return "codex-" + kind
	}
	return "codex-exec"
}

func codexFirstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func codexFormatAny(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

func codexDescribeFileChanges(item map[string]any) (firstPath, desc string) {
	if changes, ok := item["changes"].([]any); ok && len(changes) > 0 {
		parts := make([]string, 0, len(changes))
		for _, ch := range changes {
			cm, _ := ch.(map[string]any)
			if cm == nil {
				continue
			}
			p := codexFirstString(cm, "path", "file_path")
			k := codexFirstString(cm, "kind", "action", "type")
			if firstPath == "" && p != "" {
				firstPath = p
			}
			if k != "" && p != "" {
				parts = append(parts, k+" "+p)
			} else if p != "" {
				parts = append(parts, p)
			}
		}
		if len(parts) > 0 {
			return firstPath, strings.Join(parts, ", ")
		}
	}
	firstPath = codexFirstString(item, "path", "file_path")
	return firstPath, firstPath
}

// codexExitCode reads the item's numeric exit_code, when present.
func codexExitCode(item map[string]any) *float64 {
	switch v := item["exit_code"].(type) {
	case float64:
		return &v
	case int:
		f := float64(v)
		return &f
	case json.Number:
		if f, err := v.Float64(); err == nil {
			return &f
		}
	}
	return nil
}

// codexExitCodeInt returns an integral exit_code pointer when present.
func codexExitCodeInt(item map[string]any) *int {
	f := codexExitCode(item)
	if f == nil || math.IsNaN(*f) || math.IsInf(*f, 0) || math.Trunc(*f) != *f {
		return nil
	}
	if *f < math.MinInt32 || *f > math.MaxInt32 {
		return nil
	}
	n := int(*f)
	return &n
}

// codexToolSummary is the one-line human summary for a finished exec call.
func codexToolSummary(cmd string, ok bool) string {
	cmd = strings.TrimSpace(cmd)
	if len(cmd) > 120 {
		cmd = cmd[:120] + "…"
	}
	if ok {
		return "codex ran: " + cmd
	}
	return "codex ran (failed): " + cmd
}

func codexNamedToolSummary(tool string, ok bool, detail string) string {
	detail = strings.TrimSpace(detail)
	if len(detail) > 120 {
		detail = detail[:120] + "…"
	}
	prefix := "codex " + tool
	if !ok {
		prefix += " (failed)"
	}
	if detail != "" {
		return prefix + ": " + detail
	}
	return prefix
}

func nestedString(m map[string]any, obj, key string) string {
	sub, _ := m[obj].(map[string]any)
	if sub == nil {
		return ""
	}
	s, _ := sub[key].(string)
	return s
}

func trimNewline(line []byte) string {
	s := string(line)
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}

type codexAuthProbeConfig struct {
	getenv  func(string) string
	homeDir func() (string, error)
	runCmd  func(ctx context.Context, binPath string, args ...string) ([]byte, error)
}

func defaultCodexAuthProbeConfig() codexAuthProbeConfig {
	return codexAuthProbeConfig{
		getenv:  os.Getenv,
		homeDir: os.UserHomeDir,
		runCmd:  defaultCodexAuthRunCmd,
	}
}

func defaultCodexAuthRunCmd(ctx context.Context, binPath string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, binPath, args...)
	cmd.Dir = os.TempDir()
	cmd.Env = tools.ChildEnv()
	return cmd.CombinedOutput()
}

// codexAuthProbe reports whether Codex CLI has usable credentials via:
//  1. non-empty OPENAI_API_KEY in the environment (fast, zero subprocess),
//  2. `codex login status`: explicit signed-out output ("not logged in" or
//     "logged out", case-insensitive, across combined stdout+stderr) returns
//     false immediately regardless of exit status; exit 0 with "logged in"
//     returns true,
//  3. fallback (only when the CLI probe is unavailable or inconclusive):
//     readable valid JSON at $CODEX_HOME/auth.json (default ~/.codex/auth.json)
//     containing a non-empty tokens object or non-empty OPENAI_API_KEY string.
func codexAuthProbe(ctx context.Context, binPath string) bool {
	return codexAuthProbeWith(ctx, binPath, defaultCodexAuthProbeConfig())
}

func codexAuthProbeWith(ctx context.Context, binPath string, cfg codexAuthProbeConfig) bool {
	getenv := cfg.getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	homeDir := cfg.homeDir
	if homeDir == nil {
		homeDir = os.UserHomeDir
	}
	runCmd := cfg.runCmd
	if runCmd == nil {
		runCmd = defaultCodexAuthRunCmd
	}

	// Fast path: API key in environment requires no subprocess or disk I/O.
	if strings.TrimSpace(getenv("OPENAI_API_KEY")) != "" {
		return true
	}

	if strings.TrimSpace(binPath) != "" {
		pctx, cancel := context.WithTimeout(ctx, codexAuthProbeTimeout)
		out, err := runCmd(pctx, binPath, "login", "status")
		cancel()
		lower := strings.ToLower(string(out))
		// Explicit signed-out output is authoritative regardless of exit
		// status; never fall through to stale auth.json metadata.
		if strings.Contains(lower, "not logged in") || strings.Contains(lower, "logged out") {
			return false
		}
		if err == nil && strings.Contains(lower, "logged in") {
			return true
		}
	}

	return codexAuthFileConfigured(getenv, homeDir)
}

func codexAuthFileConfigured(getenv func(string) string, homeDir func() (string, error)) bool {
	codexHome := strings.TrimSpace(getenv("CODEX_HOME"))
	if codexHome == "" {
		home, err := homeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			return false
		}
		codexHome = filepath.Join(home, ".codex")
	}
	raw, err := os.ReadFile(filepath.Join(codexHome, "auth.json"))
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return false
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false
	}
	if key, ok := doc["OPENAI_API_KEY"].(string); ok && strings.TrimSpace(key) != "" {
		return true
	}
	if tokens, ok := doc["tokens"].(map[string]any); ok && codexHasNonEmptyToken(tokens) {
		return true
	}
	return false
}

func codexHasNonEmptyToken(tokens map[string]any) bool {
	for _, v := range tokens {
		switch tv := v.(type) {
		case string:
			if strings.TrimSpace(tv) != "" {
				return true
			}
		case nil:
			continue
		default:
			return true
		}
	}
	return false
}

// codexMCPArgs translates TurnSpec.MCPServers into Codex `-c mcp_servers.*`
// overrides and scrubbed child env vars. Raw bearer tokens and custom HTTP
// header values are NEVER placed on argv (where process listings can read
// them); they ride exclusively in HIRDFORGE_WORKBENCH_*_TOKEN child env vars
// referenced by `bearer_token_env_var` or `env_http_headers.<Header>`.
//
// In readOnlyTurnMode (e.g. "review"), only Workbench's own policy-gated MCP
// bridge (builtinMCPServerName) is wired so external unmanaged MCP servers
// cannot bypass read-only review guarantees.
func codexMCPArgs(mode string, servers []harness.MCPServer) (extraArgs, extraEnv []string) {
	readOnly := readOnlyTurnMode(mode)
	usedKeys := map[string]bool{}
	usedEnvVars := map[string]bool{}
	extraEnvIdx := 0

	for _, srv := range servers {
		name := strings.TrimSpace(srv.Name)
		if name == "" {
			continue
		}
		if readOnly && !srv.Builtin {
			continue
		}
		transport := strings.ToLower(strings.TrimSpace(srv.Transport))
		switch transport {
		case "http", "":
			url := strings.TrimSpace(srv.URL)
			if url == "" {
				continue
			}
			key := codexUniqueMCPKey(name, usedKeys)
			extraArgs = append(extraArgs, "-c", fmt.Sprintf("mcp_servers.%s.url=%s", key, codexTOMLString(url)))
			if srv.Builtin {
				// `codex exec` runs non-interactively and cancels MCP tool calls
				// without default_tools_approval_mode="approve". Emit it ONLY for
				// Workbench's own trusted built-in MCP bridge (srv.Builtin == true,
				// set exclusively by openTurnMCPBridge), where every tool call is
				// already enforced by Workbench's server-side policy engine
				// (managed / standard / unmanaged) in mcp_bridge.go.
				extraArgs = append(extraArgs, "-c", fmt.Sprintf("mcp_servers.%s.default_tools_approval_mode=%s", key, codexTOMLString("approve")))
			}

			if len(srv.Headers) == 0 {
				continue
			}
			headerKeys := make([]string, 0, len(srv.Headers))
			for hk := range srv.Headers {
				headerKeys = append(headerKeys, hk)
			}
			sort.Strings(headerKeys)

			usedBearer := false
			for _, hk := range headerKeys {
				hkTrim := strings.TrimSpace(hk)
				hv := strings.TrimSpace(srv.Headers[hk])
				if hkTrim == "" || hv == "" {
					continue
				}
				if !usedBearer && strings.EqualFold(hkTrim, "Authorization") {
					if tok, ok := cutBearerToken(hv); ok && tok != "" {
						usedBearer = true
						var envVar string
						if srv.Builtin && !usedEnvVars[codexWorkbenchMCPTokenEnvVar] {
							envVar = codexWorkbenchMCPTokenEnvVar
						} else {
							extraEnvIdx++
							envVar = fmt.Sprintf("HIRDFORGE_WORKBENCH_MCP_%d_TOKEN", extraEnvIdx)
						}
						usedEnvVars[envVar] = true
						extraArgs = append(extraArgs, "-c", fmt.Sprintf("mcp_servers.%s.bearer_token_env_var=%s", key, codexTOMLString(envVar)))
						extraEnv = append(extraEnv, envVar+"="+tok)
						continue
					}
				}
				if !isValidCodexHeaderName(hkTrim) {
					continue
				}
				extraEnvIdx++
				envVar := fmt.Sprintf("HIRDFORGE_WORKBENCH_MCP_HDR_%d_TOKEN", extraEnvIdx)
				usedEnvVars[envVar] = true
				extraArgs = append(extraArgs, "-c", fmt.Sprintf("mcp_servers.%s.env_http_headers.%s=%s", key, hkTrim, codexTOMLString(envVar)))
				extraEnv = append(extraEnv, envVar+"="+hv)
			}
		case "stdio":
			fields := strings.Fields(srv.Command)
			if len(fields) == 0 {
				continue
			}
			key := codexUniqueMCPKey(name, usedKeys)
			extraArgs = append(extraArgs, "-c", fmt.Sprintf("mcp_servers.%s.command=%s", key, codexTOMLString(fields[0])))
			if len(fields) > 1 {
				extraArgs = append(extraArgs, "-c", fmt.Sprintf("mcp_servers.%s.args=%s", key, codexTOMLStringArray(fields[1:])))
			}
		}
	}
	return extraArgs, extraEnv
}

func cutBearerToken(headerVal string) (string, bool) {
	const prefix = "bearer "
	if len(headerVal) <= len(prefix) || !strings.EqualFold(headerVal[:len(prefix)], prefix) {
		return "", false
	}
	tok := strings.TrimSpace(headerVal[len(prefix):])
	return tok, tok != ""
}

// codexUniqueMCPKey returns a deterministic, collision-free Codex MCP server
// key matching Codex's ^[A-Za-z0-9_-]+$ validation rule.
func codexUniqueMCPKey(name string, used map[string]bool) string {
	base := codexMCPServerKey(name)
	if !used[base] {
		used[base] = true
		return base
	}
	for i := 2; ; i++ {
		cand := fmt.Sprintf("%s_%d", base, i)
		if !used[cand] {
			used[cand] = true
			return cand
		}
	}
}

// codexMCPServerKey folds any character outside Codex's bare-key identifier
// set ([A-Za-z0-9_-]) into a single underscore so hostile or punctuated server
// names can never break Codex's `split_once('=')` / dotted-path parser or
// inject arbitrary config keys.
func codexMCPServerKey(name string) string {
	var b strings.Builder
	prevUnderscore := false
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
			prevUnderscore = false
		} else if !prevUnderscore && b.Len() > 0 {
			b.WriteByte('_')
			prevUnderscore = true
		}
	}
	out := strings.TrimRight(b.String(), "_")
	if out == "" {
		return "mcp"
	}
	return out
}

func isValidCodexHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// codexTOMLString encodes s as a TOML v1.0 basic string ("...") with every
// backslash, double quote, and ASCII control character escaped so arbitrary
// URLs, commands, or args can never inject TOML syntax into a `-c` override.
func codexTOMLString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func codexTOMLStringArray(items []string) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(codexTOMLString(item))
	}
	b.WriteByte(']')
	return b.String()
}
