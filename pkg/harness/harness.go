// Package harness is the seam between a Workbench turn and the loop that runs
// it (HARNESS_PLUGINS_DESIGN §4, approved D40).
//
// Workbench owns everything around a turn: the session row, the worktree,
// stop, the steering queue, the durable transcript, the approval queue and
// the event log. A Harness owns only the loop inside the turn. The in-tree
// loop is the "native" harness; an ACP driver (H2) runs open-source harnesses
// as subprocesses behind the same interface.
package harness

import (
	"context"
	"errors"
	"fmt"
	"strings"

	agent "github.com/sovereignty-labs/hirdforge-workbench/pkg/agent"
	"github.com/sovereignty-labs/hirdforge-workbench/pkg/agentpolicy"
)

// NativeID is the in-tree loop's harness id, and every thread's default.
const NativeID = "native"

// Harness runs turns. Implementations are long-lived and safe for
// concurrent RunTurn calls on different threads.
type Harness interface {
	ID() string
	// Probe reports what the harness is and can do. Cheap; may be cached.
	Probe(ctx context.Context) (Info, error)
	// RunTurn runs one turn to its end: a final answer, an error, or ctx
	// cancellation (the operator's stop). It must not return before every
	// effect it started has settled.
	RunTurn(ctx context.Context, spec TurnSpec, io TurnIO) (TurnResult, error)
}

// ErrForkUnsupported is returned by SessionForker.ForkSession when the
// harness does not advertise ACP session/fork capability.
var ErrForkUnsupported = errors.New("harness does not support session/fork")

// ForkSpec carries the inputs for a native harness session fork.
type ForkSpec struct {
	ThreadID        string
	Workdir         string
	ArtifactsDir    string
	CompanionRoots  []CompanionRoot
	SourceResumeRef string
	Model           string
	Effort          string
	Endpoint        Endpoint
	MCPServers      []MCPServer
}

// SessionForker is an optional capability implemented by harnesses that
// can natively branch an existing session (e.g. ACP session/fork) without
// replaying transcript text.
type SessionForker interface {
	ForkSession(ctx context.Context, spec ForkSpec) (string, error)
}

// Re-auth modes advertised in Info.ReauthMode for Settings → Harnesses.
const (
	ReauthModeOAuth  = "oauth"
	ReauthModeAPIKey = "api_key"
)

// Info is what a probe found.
type Info struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Driver  string `json:"driver"` // native | acp
	Version string `json:"version,omitempty"`
	// Status is ready, not_installed, or error (Error says why).
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
	// Capabilities are the protocol features the harness advertised
	// (resume, load, mcp-http, image, …), for the settings page.
	Capabilities []string `json:"capabilities,omitempty"`
	// AuthHint is the harness's own login method, shown when credentials
	// are not yet present.
	AuthHint string `json:"auth_hint,omitempty"`
	// ReauthMode advertises how Settings → Harnesses can sign in or refresh
	// credentials for this harness: "oauth" (Claude Code, Antigravity) or
	// "api_key" (OpenCode). Empty when unsupported.
	ReauthMode string `json:"reauth_mode,omitempty"`
	// AuthConfigured is true when live credentials exist in the harness's
	// persistent PVC state directory (or ambient home).
	AuthConfigured bool `json:"auth_configured,omitempty"`
	// AuthStorage describes where live credentials persist (never a secret).
	AuthStorage string `json:"auth_storage,omitempty"`
	// FirstRun is true while the harness has not done its one-time setup
	// (its first turn will, e.g. installing a provider package).
	FirstRun bool   `json:"first_run,omitempty"`
	License  string `json:"license,omitempty"`
	Homepage string `json:"homepage,omitempty"`
	// Sandbox is "active" or "unavailable" for a plugin harness. The server
	// stamps it from the kernel; the probe does not. Empty for the native loop.
	Sandbox string `json:"sandbox,omitempty"`
	// SandboxNote says why standard stays unavailable when the kernel's
	// Landlock cannot restrict network connects.
	SandboxNote string `json:"sandbox_note,omitempty"`
	// Guarantee is the promise Workbench can make about this harness's side
	// effects, earned from what its recent finished turns recorded (see the
	// Guarantee* constants). The server stamps it from durable records; a
	// manifest never claims a guarantee for itself. Empty means those turns
	// recorded nothing about how their effects reached the client, and the
	// field is omitted rather than guessed.
	Guarantee string `json:"guarantee,omitempty"`
	// P18 (D48): number of built-in Workbench tools (P11-P17+) bridged to this
	// harness via the loopback Workbench MCP server on every turn.
	BuiltinMCPTools int `json:"builtin_mcp_tools,omitempty"`
	// UsesEndpoint is true when this harness routes turns through Workbench's
	// inference endpoint (native, or an ACP harness whose manifest declares a
	// non-empty model_prefix). Stamped by the server from harnessUsesEndpoint.
	// Always serialized (no omitempty) so explicit false overrides frontend
	// legacy fallbacks when an operator overrides a builtin manifest.
	UsesEndpoint bool `json:"uses_endpoint"`
}

// The guarantees Settings reports. They answer a different question from
// Sandbox: a confined harness can still edit the worktree around Workbench, and
// an unconfined harness can still route every write through the approval gate.
// A harness's guarantee is the weakest one its recent turns earned — one effect
// that bypassed the gate outranks a hundred clean ones.
const (
	// GuaranteeRouted: every effect Workbench saw reached the client through
	// the gate Workbench controls (TurnIO.Decide, then Workbench's own
	// fs/terminal calls), so Workbench both held the decision and performed
	// the effect. The native loop holds this by construction, so a native
	// session is routed before it has any turns.
	GuaranteeRouted = "routed"
	// GuaranteeAsked: the harness gated its own effects — it asked
	// (session/request_permission), Workbench answered, and the harness
	// performed the effect. Workbench recorded the decision, but the promise
	// that the effect matched what was approved is the harness's.
	GuaranteeAsked = "asked"
	// GuaranteeReported: an effect happened without Workbench being asked
	// about it, so the harness acted on its own and Workbench only reported
	// it afterwards.
	GuaranteeReported = "reported"
)

// GuaranteeRank orders the guarantees from weakest to strongest. A value that
// is not one of these ranks below every known one (-1), so an unexpected value
// can never strengthen a badge — and a reader that only accepts known values
// never shows one at all.
var GuaranteeRank = map[string]int{
	GuaranteeReported: 0,
	GuaranteeAsked:    1,
	GuaranteeRouted:   2,
}

// WeakerGuarantee reports whether a earns a weaker badge than b.
func WeakerGuarantee(a, b string) bool {
	return rankOfGuarantee(a) <= rankOfGuarantee(b)
}

func rankOfGuarantee(g string) int {
	if r, ok := GuaranteeRank[g]; ok {
		return r
	}
	return -1
}

// Sandbox statuses stamped onto a plugin harness's probe result.
const (
	SandboxActive      = "active"
	SandboxUnavailable = "unavailable"
)

// ModelChoice is one model a harness offers in its own selector
// (ACP config option category "model"). Value is what a turn stores
// and sends back, like "opencode/big-pickle". Name is the harness's label.
type ModelChoice struct {
	Value string `json:"value"`
	Name  string `json:"name"`
}

// Probe statuses.
const (
	StatusReady        = "ready"
	StatusNotInstalled = "not_installed"
	StatusError        = "error"
)

// MCPServer is an MCP server a turn may hand to its harness.
type MCPServer struct {
	Name      string
	Transport string // http | stdio
	URL       string
	Command   string
	Headers   map[string]string
	// Builtin marks Workbench's own policy-governed loopback MCP bridge.
	// It is never deserialized from user config or JSON and is set strictly
	// by Workbench's built-in bridge constructor (openTurnMCPBridge).
	Builtin bool `json:"-"`
	// BuiltinTools lists the tool names exposed by Workbench's built-in
	// loopback MCP server (Name == "workbench") so ACP harnesses can map
	// kind="other" permission prompts back to the exact Workbench tool name.
	BuiltinTools []string
}

// Endpoint is the turn's resolved inference endpoint. Key is the RAM-only
// secret: never logged, never echoed into an event.
type Endpoint struct {
	ID      string
	BaseURL string
	Key     string
}

// CompanionRoot describes one linked companion repository worktree attached to
// a turn (per-thread isolated git worktree).
type CompanionRoot struct {
	ProjectID  string
	Name       string
	Path       string // absolute worktree path
	Branch     string
	BaseBranch string
	Writable   bool
}

// FormatCompanionPromptContext returns a concise context block describing the
// thread's attached companion worktrees, or "" when none are attached.
func FormatCompanionPromptContext(roots []CompanionRoot) string {
	if len(roots) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("[Linked Companion Repositories]\n")
	b.WriteString("This thread has dedicated per-thread git worktrees for the following companion repositories.\n")
	b.WriteString("You may read/search them directly at their absolute paths, edit and commit inside read-write companions, and push or open PRs with `push-branch` / `open-pull-request` by passing `repo` set to the companion name:\n")
	for _, r := range roots {
		mode := "read-only"
		if r.Writable {
			mode = "read-write"
		}
		fmt.Fprintf(&b, "- %s (%s): path=%s branch=%s base=%s\n", r.Name, mode, r.Path, r.Branch, r.BaseBranch)
	}
	return strings.TrimRight(b.String(), "\n")
}

// TurnSpec is everything a harness needs to run one turn. Every field is a
// snapshot taken when the turn started; a later selector change reaches the
// next turn, never this one.
type TurnSpec struct {
	ThreadID  string
	SessionID string
	TurnID    string // "" on the legacy one-shot session paths
	Workdir   string // the thread's worktree, absolute
	// ArtifactsDir is this thread's own artifacts directory
	// (<data>/artifacts/<thread>), absolute. Plugin harnesses receive read-only
	// access (both in Landlock and ACP fs/read_text_file) so they can inspect
	// html_preview / preview_snapshot PNGs produced for this thread.
	ArtifactsDir string
	// CompanionRoots are linked companion repository worktrees attached to this
	// thread. Each companion has its own isolated per-thread git worktree.
	CompanionRoots []CompanionRoot
	Prompt         string
	Mode           string // unmanaged | standard | managed
	Model          string
	Effort         string
	Endpoint       Endpoint
	// Child is true for a task-tool child session (Phase 5): depth 1, so a
	// child never gets the task tool.
	Child bool
	// History is the thread's prior conversation, for harnesses that keep
	// no memory of their own (native). ACP harnesses resume by ResumeRef.
	History []agent.Message
	// ResumeRef is the harness's own session reference from the thread's
	// previous turn ("" on a first turn).
	ResumeRef string
	// MCPServers are the MCP servers this turn may use (plugin harnesses).
	MCPServers []MCPServer
	// MaxToolRounds is the per-turn tool-round cap override (H1-B): when > 0
	// a harness that owns its tool loop (native) uses it instead of the
	// server default. 0 keeps the server default.
	MaxToolRounds int
}

// TurnResult is how a turn ended.
type TurnResult struct {
	Final string
	// StopReason is the harness's own reason when it has one (ACP
	// stopReason); "" means the error return says everything.
	StopReason string
	// ResumeRef is persisted on the thread for the next turn.
	ResumeRef string
	// Version is the harness version that ran the turn ("" for native).
	Version string
	// Effects counts how the turn's side effects reached the client, as the
	// driver saw them at the gate. The server records it on the turn, which is
	// how a guarantee is measured from what happened rather than from what a
	// manifest claims. Zero means the turn recorded no gate evidence: the
	// native loop fills nothing (it is routed by construction), and a driver
	// that cannot tell has to leave it zero.
	Effects TurnEffects
}

// TurnEffects is one turn's evidence at the effect gate.
type TurnEffects struct {
	// Asked is how many effects the harness asked about
	// (session/request_permission) and Workbench answered. The harness then
	// performed them: the decision is Workbench's, the execution is the
	// harness's.
	Asked int
	// Routed is how many effects Workbench performed itself, through
	// TurnIO.Decide and then its own client call (fs/read_text_file,
	// fs/write_text_file, terminal/create).
	Routed int
}

// ToolStart is a tool call beginning (frame tool_start).
type ToolStart struct {
	CallID      string
	Tool        string
	ArgsExcerpt string
	// DecisionID links the call to the held decision that approved it.
	DecisionID string
	// AutoReview carries harness auto-review metadata the harness attached to
	// the call (e.g. Antigravity _meta.antigravity.autoReview) so the operator
	// can see it. It never changes what the policy decided.
	AutoReview map[string]any
}

// ToolEnd is a tool call settling (frame tool_end).
type ToolEnd struct {
	CallID        string
	Tool          string
	OK            bool
	ResultExcerpt string
	Error         string // optional explicit error diagnostic (pre-truncation)
	ExitCode      *int   // optional numeric exit code when reported by the executor
	TimedOut      bool   // optional timeout signal from the executor
	DurationMS    int64
	Summary       string
	Command       string // evidence: the command that ran, for exec-like calls
	Path          string // evidence: the path touched, for file calls
	// Unrouted marks a call the harness performed without asking or
	// routing it (§6.2); the tool line carries it.
	Unrouted bool
	// AutoReview is the harness auto-review metadata the call carried,
	// repeated on the settling frame so the transcript keeps it.
	AutoReview map[string]any
}

// Plan is a harness's execution plan, replaced whole on each update.
type Plan struct {
	Entries []PlanEntry `json:"entries"`
}

// PlanEntry is one step of a plan.
type PlanEntry struct {
	Content string `json:"content"`
	Status  string `json:"status"` // pending | in_progress | completed
}

// Unrouted reports an effect a harness performed without routing it
// through the client or asking first (§6.2). It is always loud.
type Unrouted struct {
	CallID string
	Kind   string // the harness's tool kind: edit, execute, fetch, ...
	Title  string
}

// TurnIO is what a harness may do during a turn. One implementation lives
// in the server, over the session's event mapper and tiered policy, so every
// harness produces the same frames and meets the same policy.
type TurnIO interface {
	// AgentEvent forwards an in-tree loop event (agent.Event) to the
	// session's mapper. Drivers that run the in-tree loop use this; the
	// typed methods below are for drivers that translate another protocol.
	AgentEvent(e agent.Event)

	Text(delta string)
	Thought(delta string)
	ToolStart(t ToolStart)
	ToolEnd(t ToolEnd)
	Plan(p Plan)
	Unrouted(u Unrouted)

	// Decide is the effect-point policy seam (D38): the session's tiered
	// policy. It blocks while the operator decides a hold.
	Decide(ctx context.Context, e agentpolicy.Effect) (agentpolicy.Decision, error)

	// Steers drains the follow-ups queued while the turn runs. A harness
	// that cannot inject mid-turn never calls it; the queue then becomes
	// the next turn.
	Steers() []string

	// SteerNotify returns a channel signalled whenever a steer follow-up is
	// enqueued or promoted while the turn is running, allowing event-driven
	// harnesses (such as ACP) to inject it immediately. May return nil.
	SteerNotify() <-chan struct{}
}
