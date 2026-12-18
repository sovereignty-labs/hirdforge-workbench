package acp

import "encoding/json"

// Method names (agent side unless noted).
const (
	MethodInitialize      = "initialize"
	MethodAuthenticate    = "authenticate"
	MethodSessionNew      = "session/new"
	MethodSessionLoad     = "session/load"
	MethodSessionResume   = "session/resume"
	MethodSessionFork     = "session/fork"
	MethodSessionPrompt   = "session/prompt"
	MethodSessionCancel   = "session/cancel" // notification
	MethodSessionSteering = "_session/steering"
	MethodSetConfigOption = "session/set_config_option"

	// Client side (agent → client).
	MethodSessionUpdate     = "session/update" // notification
	MethodRequestPermission = "session/request_permission"
	MethodReadTextFile      = "fs/read_text_file"
	MethodWriteTextFile     = "fs/write_text_file"
	MethodTerminalCreate    = "terminal/create"
	MethodTerminalOutput    = "terminal/output"
	MethodTerminalWait      = "terminal/wait_for_exit"
	MethodTerminalKill      = "terminal/kill"
	MethodTerminalRelease   = "terminal/release"
)

// --- initialize -----------------------------------------------------------------

type Implementation struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version,omitempty"`
}

type FSCapabilities struct {
	ReadTextFile  bool `json:"readTextFile"`
	WriteTextFile bool `json:"writeTextFile"`
}

type ClientCapabilities struct {
	FS       FSCapabilities `json:"fs"`
	Terminal bool           `json:"terminal"`
}

type InitializeParams struct {
	ProtocolVersion    int                `json:"protocolVersion"`
	ClientCapabilities ClientCapabilities `json:"clientCapabilities"`
	ClientInfo         Implementation     `json:"clientInfo"`
}

type PromptCapabilities struct {
	Image           bool `json:"image"`
	Audio           bool `json:"audio"`
	EmbeddedContext bool `json:"embeddedContext"`
}

type MCPCapabilities struct {
	HTTP bool `json:"http"`
	SSE  bool `json:"sse"`
}

type AgentCapabilities struct {
	LoadSession         bool                       `json:"loadSession"`
	PromptCapabilities  PromptCapabilities         `json:"promptCapabilities"`
	MCPCapabilities     MCPCapabilities            `json:"mcpCapabilities"`
	SessionCapabilities map[string]json.RawMessage `json:"sessionCapabilities,omitempty"`
	// Meta is the harness's own extension namespace on this object (ACP
	// `_meta`), e.g. {"antigravity": {"tier": true, "autoReview": {...}}}.
	// Preserving it is what lets harness-specific capability hints survive the
	// decode into Go structs.
	Meta map[string]any `json:"_meta,omitempty"`
}

// CanResume reports whether session/resume is advertised.
func (a AgentCapabilities) CanResume() bool {
	_, ok := a.SessionCapabilities["resume"]
	return ok
}

// CanFork reports whether session/fork is advertised.
func (a AgentCapabilities) CanFork() bool {
	_, ok := a.SessionCapabilities["fork"]
	return ok
}

// antigravityMeta returns the _meta.antigravity object (nil when absent or
// not an object).
func antigravityMeta(meta map[string]any) map[string]any {
	if len(meta) == 0 {
		return nil
	}
	m, ok := meta["antigravity"].(map[string]any)
	if !ok {
		return nil
	}
	return m
}

// ExtractAutoReview returns a shallow copy of _meta.antigravity.autoReview
// when present as a non-empty JSON object/map, or nil otherwise. The copy
// keeps callers from mutating the shared decoded metadata maps.
func ExtractAutoReview(meta map[string]any) map[string]any {
	ag := antigravityMeta(meta)
	if ag == nil {
		return nil
	}
	ar, ok := ag["autoReview"].(map[string]any)
	if !ok || len(ar) == 0 {
		return nil
	}
	out := make(map[string]any, len(ar))
	for k, v := range ar {
		out[k] = v
	}
	return out
}

// SupportsAutoReview reports whether the agent advertised a harness
// auto-review capability under _meta (e.g.
// agentCapabilities._meta.antigravity.autoReview). It is true when autoReview
// is a non-empty object or the boolean true; an absent or empty value means
// the harness has no auto-review mode Workbench can surface.
func (a AgentCapabilities) SupportsAutoReview() bool {
	if ExtractAutoReview(a.Meta) != nil {
		return true
	}
	flag, ok := antigravityMeta(a.Meta)["autoReview"].(bool)
	return ok && flag
}

type AuthenticateParams struct {
	MethodID string `json:"methodId"`
}

type AuthMethod struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type InitializeResult struct {
	ProtocolVersion   int               `json:"protocolVersion"`
	AgentCapabilities AgentCapabilities `json:"agentCapabilities"`
	AgentInfo         *Implementation   `json:"agentInfo,omitempty"`
	AuthMethods       []AuthMethod      `json:"authMethods,omitempty"`
	Meta              map[string]any    `json:"_meta,omitempty"`
}

// SupportsSteering reports whether the agent advertises _meta.steering.supported=true
// (the pre-standard ACP _session/steering live injection extension used by
// claude-agent-acp and codex-acp).
func (r InitializeResult) SupportsSteering() bool {
	st, ok := r.Meta["steering"].(map[string]any)
	if !ok {
		return false
	}
	supported, _ := st["supported"].(bool)
	return supported
}

// --- sessions -------------------------------------------------------------------

type EnvVariable struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type HTTPHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// MCPServer is one MCP server config handed to the agent: stdio (Command
// set) or http (Type "http", URL set).
type MCPServer struct {
	Type    string        `json:"type,omitempty"`
	Name    string        `json:"name"`
	Command string        `json:"command,omitempty"`
	Args    []string      `json:"args,omitempty"`
	Env     []EnvVariable `json:"env,omitempty"`
	URL     string        `json:"url,omitempty"`
	Headers []HTTPHeader  `json:"headers,omitempty"`
}

type NewSessionParams struct {
	Cwd        string      `json:"cwd"`
	MCPServers []MCPServer `json:"mcpServers"`
}

type ResumeSessionParams struct {
	SessionID  string      `json:"sessionId"`
	Cwd        string      `json:"cwd"`
	MCPServers []MCPServer `json:"mcpServers"`
}

// ForkSessionParams is the session/fork request: branch the agent's own
// session identified by SessionID into a fresh child session. Same shape as
// ResumeSessionParams — the source session reference travels as sessionId.
type ForkSessionParams struct {
	SessionID  string      `json:"sessionId"`
	Cwd        string      `json:"cwd"`
	MCPServers []MCPServer `json:"mcpServers"`
}

// ConfigOption is one session config selector (model, mode, thought_level…).
type ConfigOption struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Category     string          `json:"category,omitempty"`
	Type         string          `json:"type"`
	CurrentValue json.RawMessage `json:"currentValue"`
	Options      json.RawMessage `json:"options,omitempty"`
}

// SessionSetup is the shared shape of session/new, load and resume results.
type SessionSetup struct {
	SessionID     string         `json:"sessionId,omitempty"`
	ConfigOptions []ConfigOption `json:"configOptions,omitempty"`
}

type SetConfigOptionParams struct {
	SessionID string `json:"sessionId"`
	ConfigID  string `json:"configId"`
	Value     string `json:"value"`
}

// --- prompt turn ----------------------------------------------------------------

// ContentBlock is a prompt or message content block. Only the fields the
// client sends or reads are modeled; unknown blocks pass through raw.
type ContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	URI      string `json:"uri,omitempty"`
	Name     string `json:"name,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

type PromptParams struct {
	SessionID string         `json:"sessionId"`
	Prompt    []ContentBlock `json:"prompt"`
}

type PromptResult struct {
	StopReason string          `json:"stopReason"`
	Usage      json.RawMessage `json:"usage,omitempty"`
}

type SteerParams struct {
	SessionID string         `json:"sessionId"`
	Prompt    []ContentBlock `json:"prompt"`
	Meta      map[string]any `json:"_meta,omitempty"`
}

type SteerResult struct {
	Outcome string `json:"outcome"` // injected | startedNewTurn | promptRequired | failed
	Reason  string `json:"reason,omitempty"`
}

// Stop reasons (prompt-turn spec).
const (
	StopEndTurn         = "end_turn"
	StopMaxTokens       = "max_tokens"
	StopMaxTurnRequests = "max_turn_requests"
	StopRefusal         = "refusal"
	StopCancelled       = "cancelled"
)

type CancelParams struct {
	SessionID string `json:"sessionId"`
}

// --- session/update -------------------------------------------------------------

type SessionNotification struct {
	SessionID string        `json:"sessionId"`
	Update    SessionUpdate `json:"update"`
}

// Location is a file a tool call touches.
type Location struct {
	Path string `json:"path"`
	Line *int   `json:"line,omitempty"`
}

// SessionUpdate is the union of session/update variants, keyed by
// SessionUpdate. Content is raw because its shape depends on the variant
// (one block for message chunks, an array for tool calls).
type SessionUpdate struct {
	SessionUpdate string          `json:"sessionUpdate"`
	Content       json.RawMessage `json:"content,omitempty"`
	ToolCallID    string          `json:"toolCallId,omitempty"`
	Title         string          `json:"title,omitempty"`
	Kind          string          `json:"kind,omitempty"`
	Status        string          `json:"status,omitempty"`
	Name          string          `json:"name,omitempty"`
	RawInput      json.RawMessage `json:"rawInput,omitempty"`
	RawOutput     json.RawMessage `json:"rawOutput,omitempty"`
	Locations     []Location      `json:"locations,omitempty"`
	Entries       []PlanEntry     `json:"entries,omitempty"`
	Meta          map[string]any  `json:"_meta,omitempty"`
}

// Update kinds.
const (
	UpdateAgentMessageChunk = "agent_message_chunk"
	UpdateAgentThoughtChunk = "agent_thought_chunk"
	UpdateUserMessageChunk  = "user_message_chunk"
	UpdateToolCall          = "tool_call"
	UpdateToolCallUpdate    = "tool_call_update"
	UpdatePlan              = "plan"
	UpdateUsage             = "usage_update"
)

// Tool call statuses.
const (
	ToolPending    = "pending"
	ToolInProgress = "in_progress"
	ToolCompleted  = "completed"
	ToolFailed     = "failed"
)

type PlanEntry struct {
	Content  string `json:"content"`
	Priority string `json:"priority,omitempty"`
	Status   string `json:"status"`
}

// TextOf returns a message chunk's text ("" for non-text blocks).
func (u SessionUpdate) TextOf() string {
	var b ContentBlock
	if json.Unmarshal(u.Content, &b) != nil || b.Type != "text" {
		return ""
	}
	return b.Text
}

// ToolContent is one entry of a tool call's content array.
type ToolContent struct {
	Type    string        `json:"type"` // content | diff | terminal
	Content *ContentBlock `json:"content,omitempty"`
	Path    string        `json:"path,omitempty"`
	OldText *string       `json:"oldText,omitempty"`
	NewText string        `json:"newText,omitempty"`
}

// ToolContents decodes a tool call's content array (nil if absent/other).
func (u SessionUpdate) ToolContents() []ToolContent {
	var out []ToolContent
	if json.Unmarshal(u.Content, &out) != nil {
		return nil
	}
	return out
}

// --- client methods ---------------------------------------------------------------

type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"` // allow_once | allow_always | reject_once | reject_always
}

type RequestPermissionParams struct {
	SessionID string             `json:"sessionId"`
	ToolCall  SessionUpdate      `json:"toolCall"`
	Options   []PermissionOption `json:"options"`
	// Meta is the harness's extension namespace on the permission request
	// itself (ACP `_meta`), separate from toolCall._meta.
	Meta map[string]any `json:"_meta,omitempty"`
}

type PermissionOutcome struct {
	Outcome  string `json:"outcome"` // selected | cancelled
	OptionID string `json:"optionId,omitempty"`
}

type RequestPermissionResult struct {
	Outcome PermissionOutcome `json:"outcome"`
}

type ReadTextFileParams struct {
	SessionID string `json:"sessionId"`
	Path      string `json:"path"`
	Line      *int   `json:"line,omitempty"`
	Limit     *int   `json:"limit,omitempty"`
}

type ReadTextFileResult struct {
	Content string `json:"content"`
}

type WriteTextFileParams struct {
	SessionID string `json:"sessionId"`
	Path      string `json:"path"`
	Content   string `json:"content"`
}

type CreateTerminalParams struct {
	SessionID       string        `json:"sessionId"`
	Command         string        `json:"command"`
	Args            []string      `json:"args,omitempty"`
	Env             []EnvVariable `json:"env,omitempty"`
	Cwd             string        `json:"cwd,omitempty"`
	OutputByteLimit *int          `json:"outputByteLimit,omitempty"`
}

type CreateTerminalResult struct {
	TerminalID string `json:"terminalId"`
}

type TerminalRef struct {
	SessionID  string `json:"sessionId"`
	TerminalID string `json:"terminalId"`
}

type ExitStatus struct {
	ExitCode *int    `json:"exitCode"`
	Signal   *string `json:"signal"`
}

type TerminalOutputResult struct {
	Output     string      `json:"output"`
	Truncated  bool        `json:"truncated"`
	ExitStatus *ExitStatus `json:"exitStatus,omitempty"`
}
