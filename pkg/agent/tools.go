package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	mcppkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/mcp"
	toolpkg "github.com/sovereignty-labs/hirdforge-workbench/pkg/tools"
)

type recallTool struct {
	memoryURL  string
	agentName  string
	scopes     []string // O-SKILL-BUNDLE memory_scopes: recall queries across these Seidr collections
	onMemories func(sessionID string, ids []string)
}

func (t *recallTool) Name() string { return "recall" }
func (t *recallTool) Description() string {
	return "Search your memories and the knowledge base for relevant information. Use this before starting a task to check if you've done something similar before."
}
func (t *recallTool) Parameters() map[string]string {
	return map[string]string{"query": "What to search for in memories"}
}
func (t *recallTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	query, _ := args["query"].(string)
	if strings.TrimSpace(query) == "" {
		return toolpkg.ToolResult{Output: "No relevant memories found."}
	}
	queryPayload := map[string]interface{}{
		"query": query,
		"agent": t.agentName,
		"limit": 5,
	}
	// O-SKILL-BUNDLE: when the bundle names memory scopes, recall queries across
	// exactly those Seidr collections — the agent sees only its scoped memory.
	if len(t.scopes) > 0 {
		queryPayload["collections"] = t.scopes
	}
	body, _ := json.Marshal(queryPayload)
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(t.memoryURL, "/")+"/query", bytes.NewReader(body))
	if err != nil {
		return toolpkg.ToolResult{Output: "No relevant memories found."}
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return toolpkg.ToolResult{Output: "No relevant memories found."}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return toolpkg.ToolResult{Output: "No relevant memories found."}
	}
	var out struct {
		Results []struct {
			ID         string  `json:"id"`
			Content    string  `json:"content"`
			Similarity float64 `json:"similarity"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || len(out.Results) == 0 {
		return toolpkg.ToolResult{Output: "No relevant memories found."}
	}
	memoryIDs := make([]string, 0, len(out.Results))
	for _, r := range out.Results {
		if id := strings.TrimSpace(r.ID); id != "" {
			memoryIDs = append(memoryIDs, id)
		}
	}
	sessionID, _ := args["_session_id"].(string)
	if t.onMemories != nil && strings.TrimSpace(sessionID) != "" && len(memoryIDs) > 0 {
		t.onMemories(sessionID, memoryIDs)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Found %d relevant memories:\n\n", len(out.Results))
	for i, r := range out.Results {
		fmt.Fprintf(&b, "%d. [%.2f] %s\n", i+1, r.Similarity, strings.TrimSpace(r.Content))
	}
	return toolpkg.ToolResult{Output: b.String()}
}

type rememberTool struct {
	memoryURL  string
	agentName  string
	collection string
}

// NewRememberTool exposes the remember tool to shell code that needs to
// write memories outside the registry (e.g. hunter quarantine reports).
func NewRememberTool(memoryURL, agentName, collection string) toolpkg.Tool {
	return &rememberTool{memoryURL: memoryURL, agentName: agentName, collection: collection}
}

func (t *rememberTool) Name() string { return "remember" }
func (t *rememberTool) Description() string {
	return "Store important information for future reference. Use this to save decisions, code patterns, lessons learned, or task completions."
}
func (t *rememberTool) Parameters() map[string]string {
	return map[string]string{
		"content": "The information to remember",
		"tags":    "Comma-separated tags for categorization (optional)",
	}
}
func (t *rememberTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	content, _ := args["content"].(string)
	if strings.TrimSpace(content) == "" {
		return toolpkg.ToolResult{Error: "content is required"}
	}
	tagsRaw, _ := args["tags"].(string)
	tags := make([]string, 0)
	for _, tag := range strings.Split(tagsRaw, ",") {
		tag = strings.TrimSpace(tag)
		if tag != "" {
			tags = append(tags, tag)
		}
	}
	payload := map[string]interface{}{
		"agent":   t.agentName,
		"content": content,
		"tags":    tags,
	}
	if strings.TrimSpace(t.collection) != "" {
		payload["collection"] = t.collection
		payload["metadata"] = map[string]interface{}{
			"source":     "hunter",
			"quarantine": true,
			"hunter_id":  t.collection,
		}
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(t.memoryURL, "/")+"/remember", bytes.NewReader(body))
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return toolpkg.ToolResult{Error: strings.TrimSpace(string(b))}
	}
	return toolpkg.ToolResult{Output: "Remembered."}
}

type memoryEditTool struct {
	memoryURL string
}

func (t *memoryEditTool) Name() string { return "memory-edit" }
func (t *memoryEditTool) Description() string {
	return "Edit your Seidr memories. Actions: update, delete, promote, reclassify."
}
func (t *memoryEditTool) Parameters() map[string]string {
	return map[string]string{
		"action":     "Memory action: update, delete, promote, or reclassify",
		"memory_id":  "Memory ID to modify",
		"content":    "Updated memory content for action=update (optional)",
		"type":       "Memory type for action=update or action=reclassify (general, failure, recovery, lesson, fact, observation)",
		"importance": "Importance value 0.0-1.0 for action=update (optional)",
	}
}
func (t *memoryEditTool) Execute(args map[string]interface{}) toolpkg.ToolResult {
	action := strings.TrimSpace(fmt.Sprint(args["action"]))
	memoryID := strings.TrimSpace(fmt.Sprint(args["memory_id"]))
	if action == "" {
		return toolpkg.ToolResult{Output: t.usage()}
	}
	switch action {
	case "update":
		if memoryID == "" || memoryID == "<nil>" {
			return toolpkg.ToolResult{Output: t.usage()}
		}
		payload := map[string]interface{}{}
		if content := strings.TrimSpace(fmt.Sprint(args["content"])); content != "" && content != "<nil>" {
			payload["content"] = content
		}
		if memoryType := strings.TrimSpace(fmt.Sprint(args["type"])); memoryType != "" && memoryType != "<nil>" {
			payload["type"] = memoryType
		}
		if importanceRaw := strings.TrimSpace(fmt.Sprint(args["importance"])); importanceRaw != "" && importanceRaw != "<nil>" {
			importance, err := strconv.ParseFloat(importanceRaw, 64)
			if err != nil {
				return toolpkg.ToolResult{Error: "importance must be a float between 0.0 and 1.0"}
			}
			payload["importance"] = importance
		}
		if len(payload) == 0 {
			return toolpkg.ToolResult{Output: t.usage()}
		}
		return t.patchMemory(memoryID, payload, "Memory updated.")
	case "delete":
		if memoryID == "" || memoryID == "<nil>" {
			return toolpkg.ToolResult{Output: t.usage()}
		}
		req, err := http.NewRequest(http.MethodDelete, strings.TrimRight(t.memoryURL, "/")+"/memories/"+url.PathEscape(memoryID), nil)
		if err != nil {
			return toolpkg.ToolResult{Error: err.Error()}
		}
		client := &http.Client{Timeout: 10 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			return toolpkg.ToolResult{Error: err.Error()}
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
			return toolpkg.ToolResult{Error: strings.TrimSpace(string(b))}
		}
		return toolpkg.ToolResult{Output: "Memory deleted: " + memoryID}
	case "promote":
		if memoryID == "" || memoryID == "<nil>" {
			return toolpkg.ToolResult{Output: t.usage()}
		}
		return t.patchMemory(memoryID, map[string]interface{}{"layer": "soul_candidate"}, "Memory promoted to soul_candidate.")
	case "reclassify":
		if memoryID == "" || memoryID == "<nil>" {
			return toolpkg.ToolResult{Output: t.usage()}
		}
		memoryType := strings.TrimSpace(fmt.Sprint(args["type"]))
		if memoryType == "" || memoryType == "<nil>" {
			return toolpkg.ToolResult{Output: t.usage()}
		}
		return t.patchMemory(memoryID, map[string]interface{}{"type": memoryType}, "Memory reclassified.")
	default:
		return toolpkg.ToolResult{Output: t.usage()}
	}
}

func (t *memoryEditTool) patchMemory(memoryID string, payload map[string]interface{}, successPrefix string) toolpkg.ToolResult {
	body, _ := json.Marshal(payload)
	req, err := http.NewRequest(http.MethodPatch, strings.TrimRight(t.memoryURL, "/")+"/memories/"+url.PathEscape(memoryID), bytes.NewReader(body))
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return toolpkg.ToolResult{Error: err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return toolpkg.ToolResult{Error: strings.TrimSpace(string(b))}
	}
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if strings.TrimSpace(string(respBody)) == "" {
		return toolpkg.ToolResult{Output: successPrefix + " " + memoryID}
	}
	return toolpkg.ToolResult{Output: successPrefix + "\n" + strings.TrimSpace(string(respBody))}
}

func (t *memoryEditTool) usage() string {
	return strings.TrimSpace(`memory-edit usage:
- update: action=update memory_id=<id> [content="..."] [type=general|failure|recovery|lesson|fact|observation] [importance=0.0-1.0]
- delete: action=delete memory_id=<id>
- promote: action=promote memory_id=<id>
- reclassify: action=reclassify memory_id=<id> type=general|failure|recovery|lesson|fact|observation`)
}

func buildToolDefs(reg *toolpkg.Registry) []ToolDef {
	names := reg.List()
	defs := make([]ToolDef, 0, len(names))
	for _, name := range names {
		t, ok := reg.Get(name)
		if !ok {
			continue
		}
		params := t.Parameters()
		var schemas map[string]toolpkg.PropertySchema
		if p, ok := t.(toolpkg.ParameterSchemaProvider); ok {
			schemas = p.ParameterSchemas()
		}
		required := make([]string, 0, len(params))
		props := make(map[string]ToolProperty, len(params))
		for k, desc := range params {
			props[k] = agentPropertyFromSchema(desc, schemas[k])
			if t.Name() == "remember" && k == "tags" {
				continue
			}
			// read's paging args are optional — the model reads whole files by
			// default and only pages when a budget marker tells it to.
			if t.Name() == "read" && (k == "offset" || k == "limit") {
				continue
			}
			required = append(required, k)
		}
		sort.Strings(required)
		if opt, ok := t.(interface{ OptionalParameters() map[string]string }); ok {
			for k, desc := range opt.OptionalParameters() {
				if _, exists := props[k]; !exists {
					props[k] = agentPropertyFromSchema(desc, schemas[k])
				}
			}
		}
		defs = append(defs, ToolDef{Type: "function", Function: ToolFunctionDef{
			Name: t.Name(), Description: t.Description(),
			Parameters: ToolParameters{Type: "object", Properties: props, Required: required},
		}})
	}
	return defs
}

// agentPropertyFromSchema builds one native tool property: the tool's typed
// schema when it declares one (falling back to the tool's description when the
// schema leaves it empty), else {type: "string", description: desc}. Local
// models obey the declared JSON types literally — an untyped "edits"
// ({"type":"string"}) gets serialized as a JSON string and rejected.
func agentPropertyFromSchema(desc string, s toolpkg.PropertySchema) ToolProperty {
	if s.Type == "" {
		return ToolProperty{Type: "string", Description: desc}
	}
	d := desc
	if s.Description != "" {
		d = s.Description
	}
	p := ToolProperty{Type: s.Type, Description: d}
	if s.Items != nil {
		item := agentPropertyFromSchema("", *s.Items)
		p.Items = &item
	}
	if s.Properties != nil {
		p.Properties = make(map[string]ToolProperty, len(s.Properties))
		for k, v := range s.Properties {
			p.Properties[k] = agentPropertyFromSchema("", v)
		}
	}
	if len(s.Required) > 0 {
		p.Required = append([]string(nil), s.Required...)
	}
	return p
}

type ToolSetupDeps struct {
	Workspace           string
	GiteaURL            string
	GiteaToken          string
	AgentName           string
	Peers               map[string]string
	PeerRoles           map[string]string
	GatewayURL          string
	MaxDelegationTokens int
	MemoryURL           string
	MemoryScopes        []string // O-SKILL-BUNDLE memory_scopes for recall/remember
	MemoryToolsEnabled  bool
	MCPServers          string
	ReviewTracker       *ReviewContextTracker
	Store               *SessionStore
	Enabled             map[string]bool
	DelegationGates     []string
	LegacyDelegate      bool
}

func ConfigureToolRegistry(reg *toolpkg.Registry, deps ToolSetupDeps) (*toolpkg.GiteaAPITool, []ToolDef) {
	var giteaTool *toolpkg.GiteaAPITool
	recallExec := &recallTool{
		memoryURL: deps.MemoryURL,
		agentName: deps.AgentName,
		scopes:    deps.MemoryScopes,
		onMemories: func(sessionID string, ids []string) {
			deps.Store.AddContextMemoryIDs(sessionID, ids)
		},
	}
	rememberExec := &rememberTool{memoryURL: deps.MemoryURL, agentName: deps.AgentName}
	// O-SKILL-BUNDLE: remember writes to the primary (first) scope so scoped
	// lessons land in the collection the bundle designates.
	if len(deps.MemoryScopes) > 0 {
		rememberExec.collection = deps.MemoryScopes[0]
	}
	memoryEditExec := &memoryEditTool{memoryURL: deps.MemoryURL}
	if deps.Enabled["todo"] {
		reg.Register(&TodoTool{})
	}
	if deps.Enabled["exec"] {
		execTool := toolpkg.NewExecTool()
		// Root exec in the workspace, so relative paths match read/write/edit.
		execTool.WorkDir = deps.Workspace
		// Builder profile policy: when the structured git-commit tool is
		// available, mutating shell git is redirected to it (the verified push
		// path). Agents without git-commit are unaffected.
		if deps.Enabled["git-commit"] {
			execTool.RedirectGitWrites = true
		}
		reg.Register(execTool)
	}
	if deps.Enabled["http"] {
		reg.Register(toolpkg.NewHTTPTool())
	}
	if deps.Enabled["list-dir"] {
		reg.Register(toolpkg.NewListDirTool(deps.Workspace))
	}
	if deps.Enabled["grep"] {
		reg.Register(toolpkg.NewGrepTool(deps.Workspace))
	}
	if deps.Enabled["glob"] {
		reg.Register(toolpkg.NewGlobTool(deps.Workspace))
	}
	if deps.Enabled["read"] {
		reg.Register(toolpkg.NewReadTool(deps.Workspace))
	}
	if deps.Enabled["write"] {
		reg.Register(toolpkg.NewWriteTool(deps.Workspace))
	}
	if deps.Enabled["edit"] {
		editTool := toolpkg.NewEditTool(deps.Workspace)
		// M3 rescue telemetry: record when a non-exact strategy absorbs an
		// imprecise old_str. This corpus, per model, drives what strategy #4 is.
		editTool.OnRescue = func(strategy, path, sample string) {
			LogJSON("info", "edit_rescue", map[string]interface{}{
				"agent":    deps.AgentName,
				"tool":     "edit",
				"strategy": strategy,
				"path":     path,
				"sample":   sample,
			})
		}
		reg.Register(editTool)
	}
	if deps.Enabled["git-clone"] || deps.Enabled["git-commit"] || deps.Enabled["git-diff"] || deps.Enabled["gitea"] || deps.Enabled["create-pr"] {
		if deps.Enabled["git-clone"] {
			reg.Register(toolpkg.NewGitCloneTool(deps.Workspace, deps.GiteaURL, deps.GiteaToken, deps.AgentName, deps.MemoryURL))
		}
		if deps.Enabled["git-commit"] {
			reg.Register(toolpkg.NewGitCommitTool(deps.Workspace, deps.GiteaURL, deps.GiteaToken, deps.AgentName))
		}
		if deps.Enabled["git-diff"] {
			reg.Register(toolpkg.NewGitDiffTool(deps.Workspace))
		}
		// Builder-tier agents only need create-pr from the gitea suite. Build
		// the GiteaAPITool once if either gitea or create-pr is enabled, then
		// register the full eleven-tool suite for gitea or just create-pr for
		// builders. reviewTracker.SetPRLookup is gitea-only — builders don't
		// drive PR review context.
		if deps.Enabled["gitea"] || deps.Enabled["create-pr"] || deps.Enabled["create-review"] ||
			deps.Enabled["list-issues"] || deps.Enabled["get-issue"] || deps.Enabled["list-pr-files"] {
			giteaTool = toolpkg.NewGiteaAPITool(deps.GiteaURL, deps.GiteaToken)
			// Origin-authoritative repo resolution: lets create-pr map a bare
			// repo name to its true owner/name via the checked-out remote.
			giteaTool.WorkDir = deps.Workspace
		}
		if deps.Enabled["gitea"] {
			deps.ReviewTracker.SetPRLookup(func(ref *PrRef) bool {
				if ref == nil || giteaTool == nil {
					return false
				}
				req, err := http.NewRequest(http.MethodGet, strings.TrimRight(giteaTool.GiteaURL, "/")+"/api/v1/repos/"+url.PathEscape(ref.Owner)+"/"+url.PathEscape(ref.Repo)+"/pulls/"+strconv.Itoa(ref.Index), nil)
				if err != nil {
					return false
				}
				if strings.TrimSpace(giteaTool.Token) != "" {
					req.Header.Set("Authorization", "token "+strings.TrimSpace(giteaTool.Token))
				}
				resp, err := giteaTool.Client.Do(req)
				if err != nil {
					return false
				}
				defer resp.Body.Close()
				return resp.StatusCode == http.StatusOK
			})
			reg.Register(toolpkg.NewCreateIssueTool(giteaTool))
			reg.Register(toolpkg.NewCreatePRTool(giteaTool))
			reg.Register(toolpkg.NewListIssuesTool(giteaTool))
			reg.Register(toolpkg.NewCloseIssueTool(giteaTool))
			reg.Register(toolpkg.NewCommentTool(giteaTool))
			reg.Register(toolpkg.NewCreateReviewTool(giteaTool, deps.MemoryURL, deps.AgentName))
			reg.Register(toolpkg.NewMergePRTool(giteaTool))
			reg.Register(toolpkg.NewListPRFilesTool(giteaTool))
			reg.Register(toolpkg.NewUpdateLabelsTool(giteaTool))
			reg.Register(toolpkg.NewGetIssueTool(giteaTool))
			reg.Register(toolpkg.NewListBranchesTool(giteaTool))
		} else if deps.Enabled["create-pr"] {
			reg.Register(toolpkg.NewCreatePRTool(giteaTool))
		} else if deps.Enabled["create-review"] {
			// Reviewer profile (O-PROFILE `reviewer`): the verdict tool + a
			// read-only file listing, and NOTHING mutating — no create-pr, no
			// merge, no edit/write/exec. A reviewer that physically lacks the
			// mutating tools cannot be prompt-injected into changing code.
			reg.Register(toolpkg.NewCreateReviewTool(giteaTool, deps.MemoryURL, deps.AgentName))
			if deps.Enabled["list-pr-files"] {
				reg.Register(toolpkg.NewListPRFilesTool(giteaTool))
			}
		}
		// Read-only issue reads for a non-mutating investigator (the interlocutor /
		// O-PROFILE `steward`): list-issues / get-issue and NOTHING that writes.
		// These also ship inside the full `gitea` bundle; here they bind WITHOUT it,
		// so a read-only profile can ground itself in the issue record without ever
		// carrying create/merge/close/comment/label. Idempotent when `gitea` already
		// registered them (Register overwrites by name with the same constructor).
		if giteaTool != nil {
			// Read-only PR file listing WITHOUT create-review: the judge profile
			// (Contract 11) sees the artifact but has no verdict-filing tool.
			// Idempotent when the reviewer branch above already registered it.
			if deps.Enabled["list-pr-files"] {
				reg.Register(toolpkg.NewListPRFilesTool(giteaTool))
			}
			if deps.Enabled["list-issues"] {
				reg.Register(toolpkg.NewListIssuesTool(giteaTool))
			}
			if deps.Enabled["get-issue"] {
				reg.Register(toolpkg.NewGetIssueTool(giteaTool))
			}
			// Cross-repo read (interlocutor): navigate ANY accessible repo's files
			// via the Gitea contents API, not just the one cloned into the
			// workspace. Read-only; the token is the boundary.
			if deps.Enabled["repo-read"] {
				reg.Register(toolpkg.NewRepoReadTool(giteaTool))
			}
		}
		// Interlocutor self-check: read-only status of the Cortex jobs it
		// dispatched (queued/building/review/merged/failed), via the gateway. It
		// needs no Gitea — just the gateway URL; agent-default permits egress to
		// the gateway on 8080. It observes the pipeline, never drives it.
		if deps.Enabled["cortex-status"] {
			reg.Register(toolpkg.NewCortexStatusTool(deps.GatewayURL))
		}
	}
	if deps.MemoryToolsEnabled && strings.TrimSpace(deps.MemoryURL) != "" {
		reg.Register(recallExec)
		reg.Register(rememberExec)
		reg.Register(memoryEditExec)
	}
	if deps.MCPServers != "" {
		for _, serverURL := range strings.Split(deps.MCPServers, ",") {
			serverURL = strings.TrimSpace(serverURL)
			if serverURL == "" {
				continue
			}
			LogJSON("info", "connecting to MCP server", map[string]interface{}{"url": serverURL})
			client := mcppkg.NewClientWithAgent(serverURL, deps.AgentName)
			if err := client.Initialize(); err != nil {
				LogJSON("warn", "MCP server unreachable, skipping", map[string]interface{}{"url": serverURL, "error": err.Error()})
				continue
			}
			tools, err := client.ListTools()
			if err != nil {
				LogJSON("warn", "MCP tool discovery failed, skipping", map[string]interface{}{"url": serverURL, "error": err.Error()})
				continue
			}
			for _, td := range tools {
				mcpTool := mcppkg.NewMCPTool(client, td)
				if _, exists := reg.Get(td.Name); exists {
					LogJSON("warn", "MCP tool name conflicts with native tool, skipping", map[string]interface{}{"tool": td.Name, "server": serverURL})
					continue
				}
				reg.Register(mcpTool)
				LogJSON("info", "registered MCP tool", map[string]interface{}{"tool": td.Name, "server": serverURL})
			}
		}
	}
	return giteaTool, buildToolDefs(reg)
}
