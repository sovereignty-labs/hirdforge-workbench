// REST client for the server API contract v1
// (docs/specs/WORKBENCH_SERVER_API_v1.md). Phase 2 is same-origin: no
// credentials, no polling — state changes re-fetch the affected resource.
//
// Phase 7 (Task 7.2): when the desktop shell's bridge is present and yields
// a token (remote mode), every /api/ call carries it as the Authorization
// header. A plain browser has no bridge. It signs in once with
// POST /api/v1/session; the server sets an HttpOnly cookie that later
// calls and the WebSocket send on their own. The token is never written
// to localStorage, never placed in a URL, never logged.

// Antigravity quota wire types (Wave 2B Deliverable 1): re-exported here so
// the header readout and callers can import them from the API module.
import type {
  AntigravityUsage,
  AntigravityUsageBucket,
  AntigravityUsageGroup,
} from "./antigravityUsage";

export type { AntigravityUsage, AntigravityUsageBucket, AntigravityUsageGroup };

// The desktop shell's bridge (Phase 7). Absent in a plain browser.
//
// The profile store (Task 7.3): the settings screen's surface. The token is
// never returned to the renderer — only the token_ref and the pin
// (server_id + tls_fingerprint).
export interface Profile {
  name: string;
  url: string;
  token_ref: string;
  server_id: string | null;
  tls_fingerprint: string | null;
  active: boolean;
}

interface WorkbenchDesktopBridge {
  version: string;
  mode: string;
  getToken?: () => Promise<string | null>;
  listProfiles?: () => Promise<{ active: string | null; profiles: Profile[] }>;
  createProfile?: (args: {
    name: string;
    url: string;
    token: string;
    ca?: string;
  }) => Promise<Profile>;
  editProfile?: (args: {
    name: string;
    newName?: string;
    url?: string;
    token?: string;
    ca?: string;
  }) => Promise<Profile>;
  deleteProfile?: (name: string) => Promise<boolean>;
  setActiveProfile?: (name: string) => Promise<boolean>;
  // Native notifications (7.4): the renderer asks the shell to raise the
  // OS notification; fire-and-forget. No token, no secrets in the payload.
  notify?: (payload: {
    kind: "held_step" | "done" | "error";
    threadId: string;
    title?: string;
    detail?: string;
  }) => void;
  // Open folder (Task 9.7): asks the shell to open a path in the OS file
  // manager. Answers "" on success or the OS error string; local mode only
  // (a remote server's worktree path means nothing to this machine — the
  // shell refuses it loudly, never opens a local path that happens to match).
  openPath?: (path: string) => Promise<string>;
  // Choose local directory (Wave 3.7 PR 3): narrow native folder picker for
  // local desktop mode only. Returns selected directory path or null.
  chooseDirectory?: () => Promise<string | null>;
  // Desktop system tray status sync (Four Modes).
  setTrayStatus?: (status: {
    needsYouCount: number;
    mood?: string;
    label?: string;
  }) => void;
}

declare global {
  interface Window {
    workbenchDesktop?: WorkbenchDesktopBridge;
  }
}

// The active profile's bearer token, or null (no bridge / local mode).
// Remote mode would otherwise await an IPC round-trip on every single HTTP
// request, so the result (including the null "no bridge" answer) is cached
// in memory for a few seconds. A 401 clears the cache so the next request
// re-asks the shell (a rotated profile token takes effect immediately).
const TOKEN_CACHE_MS = 5_000;
let tokenCache: { value: string | null; at: number } | null = null;
let tokenInFlight: Promise<string | null> | null = null;

export async function desktopToken(): Promise<string | null> {
  if (tokenCache && Date.now() - tokenCache.at < TOKEN_CACHE_MS) {
    return tokenCache.value;
  }
  if (tokenInFlight) return tokenInFlight;
  const bridge =
    typeof window !== "undefined" ? window.workbenchDesktop : undefined;
  if (!bridge || typeof bridge.getToken !== "function") {
    tokenCache = { value: null, at: Date.now() };
    return null;
  }
  const getToken = bridge.getToken;
  tokenInFlight = (async () => {
    try {
      return (await getToken()) ?? null;
    } catch {
      return null;
    }
  })();
  try {
    const value = await tokenInFlight;
    tokenCache = { value, at: Date.now() };
    return value;
  } finally {
    tokenInFlight = null;
  }
}

// Test/internal hook: drop the cached token so the next call re-asks the
// bridge (used on 401 responses). Exported so every module that rides the
// bridge token (e.g. laneCapacityApi.ts) shares THIS one cache: a 401 here
// invalidates the token for every consumer at once, and a rotated shell
// token is picked up by all of them without duplicate IPC round-trips.
export function clearDesktopTokenCache(): void {
  tokenCache = null;
}

// Uniform safe HTTP(S) URL guard (Audit #2 P1): a malformed or compromised
// backend response must never render or copy a `javascript:` / `data:` URL.
// Accepts ONLY strings that start (exactly, case-insensitively) with
// http:// or https:// — with no leading/trailing whitespace and no embedded
// control characters anywhere, because browsers strip those before parsing
// the scheme, so a value that merely LOOKS safe can still navigate elsewhere.
const SAFE_HTTP_URL_RE = /^https?:\/\//i;
export function safeHttpUrl(raw: string): string | null {
  if (typeof raw !== "string" || raw.length === 0) return null;
  if (raw !== raw.trim()) return null;
  if (/[\u0000-\u0020\u007f]/.test(raw)) return null;
  if (!SAFE_HTTP_URL_RE.test(raw)) return null;
  return raw;
}

// True when `err` is the abort error fetch rejects with (or any error the
// DOMException-shaped abort contract marks), so callers can tell a
// deliberate cancel from a failure without string-matching messages.
export function isAbortError(err: unknown): boolean {
  if (err === null || typeof err !== "object") return false;
  const e = err as { name?: unknown; code?: unknown };
  return e.name === "AbortError" || e.code === 20;
}

export type CompanionAccess = "rw" | "ro";

export interface ProjectCompanion {
  project_id: string;
  companion_project_id: string;
  name?: string;
  path?: string;
  repo_url?: string | null;
  git_remote_url?: string;
  access: CompanionAccess;
  created_at: string;
}

export interface ThreadCompanion {
  thread_id: string;
  companion_project_id: string;
  name: string;
  access: CompanionAccess;
  branch: string;
  base_branch: string;
  worktree_path: string;
  created_at: string;
}

export interface Project {
  id: string;
  name?: string;
  path: string;
  repo_url?: string | null;
  git_remote_url?: string;
  is_git_repo: boolean;
  default_model: string;
  created_at: string;
  archived_at?: string | null;
  // The rail's drag-reorder key (Task 9.6): the list reads sort_key, then
  // created_at, id. 0 for pre-9.6 projects.
  sort_key: number;
  companions?: ProjectCompanion[];
}

export interface SessionSummary {
  id: string;
  status: string;
  started_at: string;
  model: string;
}

export interface Thread {
  id: string;
  project_id: string;
  title: string;
  branch: string;
  base_branch: string;
  worktree_path: string;
  model_override?: string | null;
  endpoint_id?: string | null;
  effort?: string | null;
  access_mode?: string;
  kind?: "project" | "chat" | "design" | "tomte" | "scheduled";
  source_thread_id?: string | null;
  pinned?: boolean;
  session: SessionSummary | null;
  created_at: string;
  archived_at?: string | null;
  // The parent↔child link (Phase 5): set on child threads spawned by the
  // task tool; null for top-level threads. The rail nests children under
  // their parent (Task 9.6).
  parent_thread_id?: string | null;
  // The loop this thread's turns run on (D40). "native" is the in-process
  // default. Fixed after the first turn.
  harness_id?: string;
  // P12 (D42): thread attention state ("inbox" | "watching") and count of
  // actively watched pull requests.
  attention_state?: "inbox" | "watching";
  watched_pr_count?: number;
  pending_question_count?: number;
  // P17 (D47): persisted workspace strategy & ownership + derived live shared count.
  workspace_strategy?: "worktree" | "existing_worktree" | "root";
  workspace_ownership?: "owned" | "external" | "root";
  shared_workspace_threads?: number;
  // P19 (D49): fork/merge-back lineage & durable follow-up queue count.
  forked_from_thread_id?: string | null;
  // Calling thread ID when created via thread_launch.
  launched_by_thread_id?: string | null;
  forked_at_message_id?: string | null;
  merged_into_thread_id?: string | null;
  merged_at?: string | null;
  queued_message_count?: number;
  companions?: ThreadCompanion[];
  // Derived subagent metadata (workbench-008).
  is_subagent?: boolean;
  auto_hide_on_complete?: boolean;
  subagent_status?:
    | "queued"
    | "running"
    | "held"
    | "waiting"
    | "failed"
    | "cancelled"
    | "done"
    | "idle";
  pending_decision_count?: number;
  pending_secret_count?: number;
  squad_role?: string;
  last_session_status?: string;
  last_session_model?: string;
  // Read-time only: when a failed subagent's last session ended (RFC3339).
  last_session_finished_at?: string;
  // Wave 3.7 QA (Track Q3 fix 4): last-activity stamp (RFC3339), set by the
  // store whenever the thread's live session changes. Drives the sidebar's
  // 24h Active grouping so old-but-recently-messaged projects stay Active.
  updated_at?: string;
}

// P20 (D50): Collaborative inline browser types.
export interface PreviewControl {
  owner: "agent" | "human";
  generation: number;
}

export interface PreviewViewport {
  width: number;
  height: number;
}

export interface PreviewDialogState {
  type: string;
  message: string;
  default_prompt?: string;
  url?: string;
}

export interface PreviewProfileInfo {
  id: string;
  name: string;
  incognito?: boolean;
}

export interface PreviewTabSummary {
  tab_id: string;
  thread_id: string;
  profile_id: string;
  url: string;
  title: string;
  loading: boolean;
  control: PreviewControl;
  viewport: PreviewViewport;
  appearance: "light" | "dark";
  dialog: PreviewDialogState | null;
  created_at: string;
}

export interface PreviewStatusResponse {
  available: boolean;
  chrome_error?: string;
  thread_id: string;
  active_tab_id?: string;
  tabs: PreviewTabSummary[];
  profiles: PreviewProfileInfo[];
  default_profile_id: string;
}

export interface QueuedMessage {
  id: string;
  thread_id?: string;
  position?: number;
  text: string;
  mode: "queue" | "steer";
  status?: "pending" | "delivered" | "cancelled";
  created_at?: string;
  updated_at?: string;
}

export interface ThreadSearchHit {
  thread_id: string;
  project_id: string;
  thread_title: string;
  branch: string;
  archived: boolean;
  match_kind: "title" | "message";
  message_id?: string | null;
  role?: string;
  snippet: string;
  created_at: string;
  match_count: number;
}

export interface ForkThreadResult {
  thread: Thread;
  copied_messages: number;
  forked_from_thread_id: string;
  forked_at_message_id?: string | null;
  first_turn_session_id?: string;
}

export interface MergeBackResult {
  source_thread_id: string;
  target_thread_id: string;
  summary: string;
  delivery: string;
  archived_source: boolean;
  merged_at: string;
}

export interface WorkspaceStrategy {
  type: "worktree" | "existing_worktree" | "root";
  base_ref?: string;
  branch?: string;
  start_from_origin?: boolean;
  worktree_path?: string;
}

export interface WorktreeEntry {
  path: string;
  head?: string;
  branch?: string;
  is_root: boolean;
  bare?: boolean;
  detached?: boolean;
  attached_thread_ids?: string[];
}

export interface ProjectWorktreesResponse {
  project_root: string;
  worktrees: WorktreeEntry[];
  branches: string[];
  remote_branches: string[];
}

export interface HandoffWorktreeRequest {
  branch: string;
  base_ref?: string;
  start_from_origin?: boolean;
  continuation_prompt?: string;
}

export interface PathSuggestion {
  path: string;
  name: string;
  is_git_repo: boolean;
  recent: boolean;
}

export interface PathSuggestResponse {
  suggestions: PathSuggestion[];
}

export interface TurnReceiptFile {
  path: string;
  additions: number;
  deletions: number;
  status: "M" | "A" | "D" | "R" | "?" | string;
}

export interface TurnReceiptChecks {
  status: "passed" | "failed" | "none";
  summary: string;
  passed_count?: number;
  failed_count?: number;
  tool_call_id?: string;
}

export interface TurnReceipt {
  files: TurnReceiptFile[];
  total_files: number;
  total_additions: number;
  total_deletions: number;
  elapsed_ms: number;
  model?: string;
  endpoint_label?: string;
  worktree_head?: string;
  attribution: "turn_delta" | "worktree_changes" | string;
  incomplete?: boolean;
  checks: TurnReceiptChecks;
}

export interface CreateProjectOptions {
  name?: string;
  default_model?: string;
  repo_url?: string;
  git_init_confirmed?: boolean;
  git_init_declined?: boolean;
}

export interface UpdateProjectOptions {
  name?: string;
  repo_url?: string;
  default_model?: string;
}

export type DiffScope = "all" | "uncommitted";

export interface DiffFileItem {
  path: string;
  old_path?: string;
  status: "M" | "A" | "D" | "R" | "?" | string;
  section?: "staged" | "unstaged" | "untracked" | string;
  additions: number;
  deletions: number;
  binary: boolean;
  truncated: boolean;
  diff: string;
}

export interface DiffContextLine {
  line: number;
  text: string;
}

export interface DiffContextResponse {
  file: string;
  start: number;
  end: number;
  total_lines?: number;
  lines: DiffContextLine[];
  truncated?: boolean;
}

// The diff surface (contract): the worktree's git is the ground truth.
// Legacy callers receive staged/unstaged/untracked strings; scoped callers
// (?scope=all|uncommitted) additionally receive structured per-file diffs and
// exact ahead/behind counts.
export interface Diff {
  thread_id: string;
  branch: string;
  base_branch: string;
  staged: string;
  unstaged: string;
  untracked: string;
  ahead_commits: number;
  scope?: DiffScope;
  base_ref?: string;
  ahead?: number;
  behind?: number;
  files?: DiffFileItem[];
  total_files?: number;
  all_count?: number;
  uncommitted_count?: number;
  truncated?: boolean;
  base_unavailable?: boolean;
  comparison_warning?: string;
  worktree_head?: string;
}

// The git panel's merge answer (Task 9.7): what ran, git's own words, and
// the resulting head. A conflict is never a 200 — it is a loud ApiError.
export interface GitPanelResult {
  action: string;
  output: string;
  head: string;
  // Set when the action opened a pull request, or found one already open.
  url?: string;
}

// What the next turn loads. Skills are operator files; MCP servers are the
// live configured servers. Neither list carries file contents or commands.
export interface PackSkillRef {
  pack_id: string;
  pack_source: string;
  command: string; // e.g. "/wave-plan"
  name: string;
  description?: string;
  shadowed?: boolean;
  overrides?: string;
}

export interface PackLoopPresetRef {
  pack_id: string;
  pack_source: string;
  id: string;
  name: string;
  kind: "verify-until-green" | "implement-review-fix" | string;
  description?: string;
  max_iterations?: number;
  timeout_seconds?: number;
  verify_command?: string;
  review_prompt?: string;
  review_harness?: string;
  review_model?: string;
}

export interface PackSquadRoleRef {
  pack_id: string;
  pack_source: string;
  id: string;
  role: string;
  name: string;
  description?: string;
  harness?: string;
  model?: string;
  best_for?: string[];
  system_prompt?: string;
  workspace_strategy?: "worktree" | "root" | string;
}

export interface SessionSurface {
  skills: { scope: string; name: string }[];
  mcp_servers: { id: string; name: string; transport: string }[];
  // Built-in Workbench tools (P11–P18) available in-process or over the
  // per-turn loopback MCP bridge for external ACP harnesses (D48).
  builtin_mcp_tools?: string[];
  pack_skills?: PackSkillRef[];
  pack_loop_presets?: PackLoopPresetRef[];
  pack_squad_roles?: PackSquadRoleRef[];
}

export interface Session {
  id: string;
  thread_id: string;
  status: "running" | "stopping" | "finished" | "error";
  task: string;
  model: string;
  started_at: string;
  finished_at?: string | null;
  final_content?: string | null;
  error?: string | null;
}

// A connected inference endpoint (Task 9.4): an OpenAI-compatible base.
// The API key is never in a response — auth_ref is the keychain account
// (or the "none" sentinel), never the secret. models / probe_error are the
// picker's last-known probe state (an unreachable endpoint is loud in
// probe_error; the env HIRDFORGE_WORKBENCH_MODELS list, when set, filters
// the picker's models).
export interface ForgeCredentialHost {
  host: string;
  display_host: string;
  stored: boolean;
  // has_operator_token reports an Operator Merge Token stored for the host
  // (scope "operator"); the secret value itself is never returned.
  has_operator_token?: boolean;
  source: "env" | "keychain" | "git" | "none";
  projects: string[];
}

export interface ForgeCredentialsStatus {
  backend: "sealed" | "os" | "custom" | "none";
  available: boolean;
  unavailable_reason?: string;
  env_token_set: boolean;
  hosts: ForgeCredentialHost[];
}

export interface InferenceEndpoint {
  id: string;
  name: string;
  base_url: string;
  auth_ref: string;
  created_at: string;
  archived_at?: string | null;
  models: string[];
  probe_error?: string | null;
  probed_at?: string | null;
}

export interface EndpointTestResult {
  ok?: boolean;
  model?: string;
  reply?: string;
  content?: string;
  text?: string;
  message?: string;
  latency_ms?: number;
  error?: string;
}

export interface CreateEndpointArgs {
  name: string;
  base_url: string;
  api_key?: string;
}
export interface UpdateEndpointArgs {
  name?: string;
  base_url?: string;
  api_key?: string; // "" clears the key (deletes the keychain entry)
}

// An MCP server (Task 9.9): operator-configured tool plumbing. url is the
// http transport's field, command the stdio transport's; the other is null.
// allow_unmanaged gates the free tier (unmanaged mode + allowlisted → the
// tool runs without a hold; otherwise it is held for operator review).
export interface McpServer {
  id: string;
  name: string;
  transport: "http" | "stdio";
  url: string | null;
  command: string | null;
  allow_unmanaged: boolean;
  created_at: string;
  archived_at?: string | null;
}

export interface CreateMcpServerArgs {
  name: string;
  transport: "http" | "stdio";
  url?: string;
  command?: string;
  allow_unmanaged?: boolean;
}
export interface UpdateMcpServerArgs {
  name?: string;
  transport?: "http" | "stdio";
  url?: string;
  command?: string;
  allow_unmanaged?: boolean;
}

// The settings "test" answer: the discovered tool list, or a loud 502 (the
// ApiError carries the failure) when the server is unreachable/broken.
export interface McpProbeResult {
  server_id: string;
  tools: { name: string; description: string }[];
}

// The activity pane's Open PRs list (Task 9.8): read-only, from the forge.
// Three states, silence never one of them: unavailable (a reason — local
// project or no credential), a loud 502 (handled as an ApiError by req()),
// or the listing itself.
export interface Pull {
  number: number;
  title: string;
  state: string;
  author: string;
  web_url: string;
  created_at: string;
}

export interface PullsResponse {
  available: boolean;
  reason?: string;
  pulls: Pull[];
}

// The approval-queue row (policy contract §3): the record, the decision,
// the evidence. Pending first in the queue listing; append-only — status
// moves pending → terminal exactly once, outcome is filled once, after.
export interface DecisionOutcome {
  ran: boolean;
  tool_ok?: boolean;
  summary?: string;
  tool_error?: string;
}

export interface LeaseOption {
  scope: string;
  label: string;
  ttl_seconds: number;
  command_key?: string;
  description?: string;
}

export interface TrustLeaseUsage {
  ts: string;
  tool: string;
  summary: string;
  outcome: string;
}

export interface TrustLease {
  id: string;
  thread_id: string;
  session_id?: string;
  operator_id: string;
  workspace_path: string;
  harness_id: string;
  access_mode: string;
  scope: string;
  command_key?: string;
  created_at: string;
  expires_at: string;
  revoked_at?: string;
  use_count: number;
  usages: TrustLeaseUsage[];
}

export interface ThreadLeasesResponse {
  thread_id: string;
  eligible: boolean;
  ineligible_reason?: string;
  leases: TrustLease[];
}

export interface DecisionRecord {
  id: string;
  thread_id: string;
  session_id: string;
  mode: string;
  created_at: string;
  tool: string;
  args: Record<string, unknown>;
  tier: string;
  rule: string;
  reason: string;
  status: "pending" | "approved" | "rejected" | "modified" | "expired";
  decided_at: string | null;
  verdict: "approve" | "reject" | "modify" | "expired" | null;
  decided_reason: string | null;
  modified_args: Record<string, unknown> | null;
  outcome: DecisionOutcome | null;
  // Auto-review metadata (Wave 2B): present when a policy auto-review shaped
  // this decision; rendered as a calm chip by the held card, absent otherwise.
  auto_review?: Record<string, unknown>;
  // Server-verified Worktree Trust Lease options (Wave 3.7). The UI NEVER
  // guesses lease eligibility — it renders lease buttons strictly from this.
  lease_options?: LeaseOption[];
}

// D57: elevated host execution daemon (`workbench-opsd`) status & event payloads.
export type ElevatedRunAs = "kit" | "root";

/** workbench-opsd GET /v1/health (pkg/hostexec.HealthResponse). */
export interface OpsdHealth {
  ok: boolean;
  protocol: number;
  version: string;
  approver_url: string;
  enrolled: number;
  run_as: Partial<Record<ElevatedRunAs, { uid: number; groups: string[] }>>;
}

/**
 * GET /api/v1/opsd/status (cmd/workbench-server handleOpsdStatus):
 * `{configured:false}` when the socket is unset; otherwise `reachable` plus
 * either `health` (the proxied opsd health) or `error`.
 */
export interface OpsdStatus {
  configured: boolean;
  reachable?: boolean;
  health?: OpsdHealth;
  error?: string;
}

export interface HostExecAwaitingConfirmationPayload {
  confirm_url: string;
  short: string;
  expires_at: string;
  run_as: ElevatedRunAs | string;
  opsd_request_id: string;
  call_id?: string;
}

export interface HostExecCompletedPayload {
  cwd?: string;
  exit_code: number;
  timed_out?: boolean;
  duration_ms?: number;
  secret_env_keys?: string[];
  command_excerpt?: string;
  elevated?: boolean;
  run_as?: ElevatedRunAs | string;
  opsd_request_id?: string;
  audit_seq?: number;
  call_id?: string;
}

export interface HostExecElevatedTerminalPayload {
  opsd_request_id?: string;
  short?: string;
  run_as?: ElevatedRunAs | string;
  reason?: string;
  error?: string;
  call_id?: string;
}

// --- the durable transcript (Phase 9, Tasks 9.3/9.5): the reload source ----

export interface MessageAttachment {
  id: string;
  name: string;
  mime: string;
  path: string;
}

export type MessageOrigin =
  | "operator"
  | "round"
  | "pr_wake"
  | "subagent_wake"
  | "loop";

export interface MessageView {
  id: string;
  turn_id: string;
  role: "user" | "assistant";
  text: string;
  attachments: MessageAttachment[] | null;
  created_at: string;
  origin?: MessageOrigin;
}

export interface ToolLineView {
  ts: string;
  kind: "tool_start" | "tool_end";
  payload: Record<string, unknown>;
}

// A harness's checklist step (D40). The latest plan replaces the one before it.
export interface PlanEntry {
  content: string;
  status: string;
}

// One installed harness, from GET /api/v1/harnesses. The probe is the
// server's; the key never appears here.
export interface HarnessInfo {
  id: string;
  name: string;
  driver: string;
  version?: string;
  status: string;
  error?: string;
  capabilities?: string[];
  auth_hint?: string;
  reauth_mode?: "oauth" | "api_key" | "cli" | string;
  auth_configured?: boolean;
  auth_storage?: string;
  first_run?: boolean;
  license?: string;
  homepage?: string;
  // active | unavailable. Empty for the in-process loop. The server stamps
  // it from the kernel; a missing field is the same as unavailable.
  sandbox?: string;
  sandbox_note?: string;
  // routed | asked | reported — the guarantee the harness earned over its
  // last finished turns, weakest evidence wins. Absent means those turns
  // hold no side-effecting evidence to earn one from.
  guarantee?: string;
  // Number of built-in Workbench tools available on depth-0 turns (native
  // in-process or bridged via loopback Streamable HTTP MCP for ACP, D48).
  builtin_mcp_tools?: number;
  // True when this harness routes turns through Workbench's inference endpoint
  // (native, or an ACP harness whose manifest declares a non-empty model_prefix).
  uses_endpoint?: boolean;
}

// One model a harness offers in its own selector (GET .../harnesses/{id}/models).
export interface HarnessModel {
  value: string;
  name: string;
}

// Active interactive OAuth login session for a plugin harness (Settings -> Harnesses).
export interface HarnessAuthSession {
  session_id: string;
  harness_id: string;
  status:
    | "idle"
    | "starting"
    | "awaiting_callback"
    | "completed"
    | "failed"
    | "cancelled";
  auth_url?: string;
  hint?: string;
  error?: string;
  started_at?: string;
}

export interface HarnessAuthImportResult {
  ok: boolean;
  harness_id: string;
  summary: string;
}

export interface TurnView {
  id: string;
  session_id: string | null;
  endpoint_id: string;
  model: string;
  effort: string | null;
  access_mode: string;
  state: "running" | "finished" | "error" | "stopped";
  started_at: string;
  finished_at: string | null;
  origin?: MessageOrigin;
  tool_lines: ToolLineView[];
  // What ran the turn. Absent on turns from before schema v5.
  harness_id?: string | null;
  harness_version?: string | null;
  stop_reason?: string | null;
  // Tool loop round budget for this turn. When the turn hit the cap
  // (stop_reason "max_turns_reached") tool_rounds_used equals it, and the UI
  // renders it as the MaxTurns badge. Absent on older turns.
  max_tool_rounds?: number;
  tool_rounds_used?: number;
  // Reasoning, kept out of the assistant text. Plan is the latest checklist.
  thought?: string;
  plan?: PlanEntry[];
  // Error text on failed turns; auth_expired is true when a re-authable
  // plugin harness failed due to expired/missing credentials.
  error?: string | null;
  auth_expired?: boolean;
  receipt?: TurnReceipt | null;
}

export interface MessagesResponse {
  thread_id: string;
  messages: MessageView[];
  turns: TurnView[];
  worktree_head?: string;
}

// P15 (D45): published visual artifact metadata bound to a thread/turn.
export interface VisualArtifact {
  id: string;
  thread_id: string;
  turn_id?: string | null;
  session_id?: string | null;
  title: string;
  height: number;
  byte_length: number;
  created_at: string;
  html_url: string;
}

// P11 (D41): durable async child task record.
export interface ChildTask {
  id: string;
  parent_thread_id: string;
  parent_session_id: string;
  project_id: string;
  child_thread_id: string;
  child_session_id?: string;
  prompt: string;
  state: "queued" | "running" | "done" | "cancelled" | "failed";
  result?: string;
  model?: string;
  endpoint?: string;
  worktree_path: string;
  branch: string;
  stopped_by?: string;
  created_at: string;
  updated_at: string;
  squad_role?: string;
  harness_id?: string;
  commit_sha?: string;
  files_changed?: string[];
  applied_sha?: string;
  applied_at?: string;
}

export interface CreateThreadTaskRequest {
  prompt: string;
  title?: string;
  squad_role?: string;
}

export interface ApplyThreadTaskResponse {
  task: ChildTask;
  applied_sha: string;
  source_sha: string;
  branch: string;
}

export interface ChildTaskDiffCommit {
  sha: string;
  short_sha: string;
  subject: string;
}

export interface ChildTaskDiffResponse {
  task_id: string;
  source_sha: string;
  base_sha?: string;
  applied_sha?: string;
  already_applied: boolean;
  commits: ChildTaskDiffCommit[];
  files_changed: string[];
  diff: string;
  truncated: boolean;
}

export interface ApplyAllSkippedTask {
  task_id: string;
  reason: string;
}

export interface ApplyAllFailedTask {
  task_id: string;
  error: string;
  code?: string;
}

export interface ApplyAllTasksResponse {
  applied: ApplyThreadTaskResponse[];
  skipped: ApplyAllSkippedTask[];
  failed?: ApplyAllFailedTask;
}

// P12 (D42): linked pull request on a thread.
export interface ThreadPullRequest {
  id: string;
  thread_id: string;
  repo_url: string;
  number: number;
  web_url: string;
  title: string;
  author?: string;
  head_ref: string;
  base_ref: string;
  watch_state: "unwatched" | "watching" | "settled";
  pr_state: string;
  merged: boolean;
  mergeable?: boolean | null;
  head_sha: string;
  ci_state: string;
  comment_count: number;
  last_poll_error?: string;
  escalated: boolean;
  updated_at: string;
}

export interface ThreadPullsResponse {
  attention_state: "inbox" | "watching";
  watched_pr_count: number;
  // Logged-in Gitea user; equals pr.author when the PR is self-authored
  // (Gitea rejects self-approval with 422).
  viewer_login?: string;
  pulls: ThreadPullRequest[];
}

// P13 (D44): persistent scheduled tasks and run history.
export interface ScheduleSpec {
  type: "interval" | "fixed_time" | "webhook";
  everyMs?: number;
  timeOfDay?: string;
  timesOfDay?: string[];
  weekdays?: number[];
  timezone?: string;
  maxDeliveryAgeMinutes?: number;
}

export interface ScheduledTask {
  id: string;
  scheduled_task_id: string;
  project_id: string;
  title: string;
  prompt: string;
  schedule_type: "interval" | "fixed_time" | "webhook";
  schedule: ScheduleSpec;
  enabled: boolean;
  bind_to_current_thread: boolean;
  bound_thread_id?: string | null;
  access_mode: string;
  harness_id: string;
  signature_configured: boolean;
  next_run_at?: string | null;
  last_run_at?: string | null;
  last_run_status?: string | null;
  last_run_error?: string | null;
  run_count: number;
  created_at: string;
  updated_at: string;
}

export interface CreateScheduledTaskResponse {
  scheduled_task: ScheduledTask;
  existing: boolean;
  webhook_path?: string;
  webhook_url?: string;
  notice?: string;
}

export interface ScheduledTaskRun {
  id: string;
  task_id: string;
  project_id: string;
  thread_id?: string | null;
  turn_id?: string | null;
  trigger: string;
  dedupe_key: string;
  state: string;
  rendered_prompt: string;
  error?: string | null;
  scheduled_for?: string | null;
  created_at: string;
  dispatched_at?: string | null;
}

// P14 (D43): secret handoff request (zero secret bytes on wire except submit body).
export interface QuestionOption {
  label: string;
  description?: string;
}

export interface QuestionItem {
  id: string;
  header?: string;
  question: string;
  options?: QuestionOption[];
  multiSelect?: boolean;
  allowCustom?: boolean;
}

export interface UserQuestion {
  id: string;
  thread_id: string;
  session_id?: string;
  client_request_id?: string | null;
  /** Parsed questions. Legacy rows may carry only `questions_json` (string),
   *  so consumers should normalize via `normalizeQuestionItems`. Typed
   *  required (most API paths guarantee it) but runtime-tolerant. */
  questions: QuestionItem[] | null | undefined;
  /** Raw JSON-encoded questions from older server payloads (defense in depth). */
  questions_json?: string | null;
  answers?: Record<string, string | string[]> | null;
  status: "pending" | "answered" | "cancelled" | "timed_out" | "expired";
  answered_by?: string | null;
  cancel_reason?: string | null;
  expires_at: string;
  created_at: string;
  resolved_at?: string | null;
}

export interface ThreadSendRecord {
  id: string;
  sender_thread_id: string;
  sender_title?: string;
  target_thread_id: string;
  client_request_id?: string | null;
  mode: string;
  delivery: string;
  turn_id?: string | null;
  message_excerpt: string;
  created_at: string;
}

export interface SecretRequest {
  id: string;
  thread_id: string;
  label: string;
  reason: string;
  placeholder: string;
  reuse_scope?: "once" | "turn";
  status: "pending" | "submitted" | "cancelled" | "timed_out" | "expired";
  secret_ref_id?: string | null;
  cancel_reason?: string | null;
  expires_at: string;
  created_at: string;
  resolved_at?: string | null;
}

export class ApiError extends Error {
  constructor(
    public readonly code: string,
    message: string,
    public readonly status?: number,
  ) {
    super(message);
    this.name = "ApiError";
  }
}

async function req<T>(
  path: string,
  init?: RequestInit & { signal?: AbortSignal },
): Promise<T> {
  const multipart = init?.body instanceof FormData;
  const headers: Record<string, string> = {
    ...(multipart ? {} : { "Content-Type": "application/json" }),
    ...((init?.headers as Record<string, string>) ?? {}),
  };
  // CSRF (double-submit): every state-changing same-origin request echoes the
  // wb_mcsrf cookie value as X-CSRF-Token so the server's cookie-auth gate
  // can prove the request is same-origin (GET/HEAD/OPTIONS are exempt).
  const method = (init?.method ?? "GET").toUpperCase();
  if (
    method !== "GET" &&
    method !== "HEAD" &&
    method !== "OPTIONS" &&
    !headers["X-CSRF-Token"]
  ) {
    const csrf =
      typeof document !== "undefined"
        ? document.cookie
            .split(";")
            .map((c) => c.trim())
            .find((c) => c.startsWith("wb_mcsrf="))
            ?.slice("wb_mcsrf=".length)
        : undefined;
    if (csrf) {
      headers["X-CSRF-Token"] = csrf;
    }
  }
  // Remote mode: the bridge yields the active profile's token; send it as
  // the Authorization header. No bridge (local same-origin) → no header.
  const token = await desktopToken();
  if (token) {
    headers["Authorization"] = "Bearer " + token;
  }
  const resp = await fetch(path, {
    ...init,
    headers,
  });
  const text = await resp.text();
  let body: unknown = null;
  if (text.length > 0) {
    try {
      body = JSON.parse(text);
    } catch {
      body = text;
    }
  }
  if (!resp.ok) {
    if (resp.status === 401) {
      // The cached bridge token was rejected (rotated/revoked): drop it so
      // the next request re-asks the shell for a fresh one.
      clearDesktopTokenCache();
    }
    const be = body as { error?: string; code?: string } | null;
    throw new ApiError(
      be?.code ?? "internal",
      be?.error ?? `HTTP ${resp.status}`,
      resp.status,
    );
  }
  return body as T;
}

async function reqText(path: string, signal?: AbortSignal): Promise<string> {
  const headers: Record<string, string> = {};
  const token = await desktopToken();
  if (token) {
    headers["Authorization"] = "Bearer " + token;
  }
  const resp = await fetch(path, { headers, signal });
  const text = await resp.text();
  if (!resp.ok) {
    if (resp.status === 401) clearDesktopTokenCache();
    throw new ApiError("internal", text || `HTTP ${resp.status}`, resp.status);
  }
  return text;
}

export const api = {
  // One-time browser sign-in. The server answers 204 and sets the cookie.
  // The token stays in this call's body and is not kept by the page.
  signIn: (token: string): Promise<void> =>
    req<void>("/api/v1/session", {
      method: "POST",
      body: JSON.stringify({ token }),
    }),

  // Multi-user sign-in (username + password + optional TOTP code). The
  // server sets the HttpOnly session + CSRF cookies, or signals totp_required.
  login: (args: LoginArgs): Promise<LoginResponse> =>
    req<LoginResponse>("/api/v1/auth/login", {
      method: "POST",
      body: JSON.stringify({
        username: args.username,
        password: args.password,
        ...(args.totp ? { totp_code: args.totp, totp: args.totp } : {}),
      }),
    }),

  // Sign out: deletes the server-side session row and clears both the
  // session and CSRF cookies (cmd/workbench-server/auth_multiuser.go
  // handleAuthLogout). The req() seam already echoes wb_mcsrf as
  // X-CSRF-Token, satisfying the logout CSRF gate.
  logout: (): Promise<{ ok: boolean }> =>
    req<{ ok: boolean }>("/api/v1/auth/logout", { method: "POST" }),

  authMe: (opts?: { signal?: AbortSignal }): Promise<AuthMeResponse> =>
    req<AuthMeResponse>("/api/v1/auth/me", { signal: opts?.signal }),

  listHarnesses: (opts?: { signal?: AbortSignal }): Promise<HarnessInfo[]> =>
    req("/api/v1/harnesses", { signal: opts?.signal }),

  harnessModels: (
    id: string,
    opts?: { signal?: AbortSignal },
  ): Promise<HarnessModel[]> =>
    req(`/api/v1/harnesses/${encodeURIComponent(id)}/models`, {
      signal: opts?.signal,
    }),

  // Antigravity live quota readout (Wave 2B Deliverable 1). refresh=true
  // bypasses the server's 60s cache.
  antigravityUsage: (
    refresh = false,
    opts?: { signal?: AbortSignal },
  ): Promise<AntigravityUsage> =>
    req(
      refresh
        ? "/api/v1/harnesses/antigravity/usage?refresh=1"
        : "/api/v1/harnesses/antigravity/usage",
      { signal: opts?.signal },
    ),

  startHarnessAuth: (id: string): Promise<HarnessAuthSession> =>
    req(`/api/v1/harnesses/${encodeURIComponent(id)}/auth/start`, {
      method: "POST",
      body: JSON.stringify({}),
    }),

  harnessAuthStatus: (
    id: string,
    sessionId?: string,
  ): Promise<HarnessAuthSession> => {
    const qs = sessionId ? `?session_id=${encodeURIComponent(sessionId)}` : "";
    return req(`/api/v1/harnesses/${encodeURIComponent(id)}/auth/status${qs}`);
  },

  completeHarnessAuth: (
    id: string,
    sessionId: string,
    input: string,
  ): Promise<HarnessAuthSession> =>
    req(`/api/v1/harnesses/${encodeURIComponent(id)}/auth/complete`, {
      method: "POST",
      body: JSON.stringify({ session_id: sessionId, input }),
    }),

  cancelHarnessAuth: (
    id: string,
  ): Promise<{ ok: boolean; harness_id: string }> =>
    req(`/api/v1/harnesses/${encodeURIComponent(id)}/auth/cancel`, {
      method: "POST",
      body: JSON.stringify({}),
    }),

  importHarnessAuth: (
    id: string,
    credential: string,
    integrationId?: string,
  ): Promise<HarnessAuthImportResult> =>
    req(`/api/v1/harnesses/${encodeURIComponent(id)}/auth/import`, {
      method: "POST",
      body: JSON.stringify({
        credential,
        ...(integrationId && integrationId.trim() !== ""
          ? { integration_id: integrationId.trim() }
          : {}),
      }),
    }),

  listProjects: (opts?: {
    includeArchived?: boolean;
    signal?: AbortSignal;
  }): Promise<Project[]> =>
    req(
      opts?.includeArchived
        ? "/api/v1/projects?include_archived=1"
        : "/api/v1/projects",
      { signal: opts?.signal },
    ),

  getProject: (id: string): Promise<Project> => req(`/api/v1/projects/${id}`),

  createProject: (path: string, opts: CreateProjectOptions = {}) =>
    req<Project>("/api/v1/projects", {
      method: "POST",
      body: JSON.stringify({ path, ...opts }),
    }),

  suggestPaths: (
    prefix: string,
    opts?: { root?: string; signal?: AbortSignal },
  ): Promise<PathSuggestResponse> =>
    req<PathSuggestResponse>("/api/v1/paths/suggest", {
      method: "POST",
      body: JSON.stringify({
        prefix,
        ...(opts?.root ? { root: opts.root } : {}),
      }),
      signal: opts?.signal,
    }),

  updateProject: (id: string, opts: UpdateProjectOptions) =>
    req<Project>(`/api/v1/projects/${id}`, {
      method: "PATCH",
      body: JSON.stringify(opts),
    }),

  archiveProject: (id: string) =>
    req<Project>(`/api/v1/projects/${id}/archive`, { method: "POST" }),

  unarchiveProject: (id: string) =>
    req<Project>(`/api/v1/projects/${id}/unarchive`, { method: "POST" }),

  // The rail's drag-reorder (Task 9.6): the full new order of every project,
  // archived included. The server renumbers sort_key and the list reads it.
  reorderProjects: (order: string[]): Promise<Project[]> =>
    req<Project[]>("/api/v1/projects/reorder", {
      method: "POST",
      body: JSON.stringify({ order }),
    }),

  listProjectCompanions: (projectId: string): Promise<ProjectCompanion[]> =>
    req(`/api/v1/projects/${projectId}/companions`),

  linkProjectCompanion: (
    projectId: string,
    companionProjectId: string,
    access: CompanionAccess = "rw",
  ): Promise<ProjectCompanion> =>
    req(`/api/v1/projects/${projectId}/companions`, {
      method: "POST",
      body: JSON.stringify({
        companion_project_id: companionProjectId,
        access,
      }),
    }),

  unlinkProjectCompanion: (
    projectId: string,
    companionProjectId: string,
  ): Promise<void> =>
    req(`/api/v1/projects/${projectId}/companions/${companionProjectId}`, {
      method: "DELETE",
    }),

  listThreadCompanions: (threadId: string): Promise<ThreadCompanion[]> =>
    req(`/api/v1/threads/${threadId}/companions`),

  attachThreadCompanion: (
    threadId: string,
    companionProjectId: string,
    access: CompanionAccess = "rw",
  ): Promise<ThreadCompanion> =>
    req(`/api/v1/threads/${threadId}/companions`, {
      method: "POST",
      body: JSON.stringify({
        companion_project_id: companionProjectId,
        access,
      }),
    }),

  detachThreadCompanion: (
    threadId: string,
    companionProjectId: string,
  ): Promise<void> =>
    req(`/api/v1/threads/${threadId}/companions/${companionProjectId}`, {
      method: "DELETE",
    }),

  listThreads: (
    projectId: string,
    opts?: { signal?: AbortSignal },
  ): Promise<Thread[]> =>
    req(`/api/v1/projects/${projectId}/threads`, { signal: opts?.signal }),

  createThread: (
    projectId: string,
    title: string,
    modelOverride?: string,
    workspaceStrategy?: WorkspaceStrategy,
    harnessId?: string,
    endpointId?: string,
  ) =>
    req<Thread>(`/api/v1/projects/${projectId}/threads`, {
      method: "POST",
      body: JSON.stringify({
        title,
        ...(modelOverride ? { model_override: modelOverride } : {}),
        ...(workspaceStrategy ? { workspace_strategy: workspaceStrategy } : {}),
        ...(harnessId && harnessId !== "native"
          ? { harness_id: harnessId }
          : {}),
        ...(endpointId ? { endpoint_id: endpointId } : {}),
      }),
    }),

  listProjectWorktrees: (
    projectId: string,
  ): Promise<ProjectWorktreesResponse> =>
    req(`/api/v1/projects/${projectId}/worktrees`),

  handoffWorktree: (
    threadId: string,
    body: HandoffWorktreeRequest,
  ): Promise<Thread> =>
    req(`/api/v1/threads/${threadId}/worktree/handoff`, {
      method: "POST",
      body: JSON.stringify(body),
    }),

  archiveThread: (id: string) =>
    req<Thread>(`/api/v1/threads/${id}/archive`, { method: "POST" }),

  unarchiveThread: (id: string) =>
    req<Thread>(`/api/v1/threads/${id}/unarchive`, { method: "POST" }),

  // Delete (ratified 2026-10-11): the thread, its conversation, and its
  // worktree go; the branch and the audit trail stay. 409 while running.
  deleteThread: (id: string) =>
    req<void>(`/api/v1/threads/${id}`, { method: "DELETE" }),

  threadDiff: (
    id: string,
    opts?: { signal?: AbortSignal; scope?: DiffScope },
  ): Promise<Diff> => {
    const qs = opts?.scope ? `?scope=${encodeURIComponent(opts.scope)}` : "";
    return req(`/api/v1/threads/${id}/diff${qs}`, { signal: opts?.signal });
  },

  threadDiffContext: (
    id: string,
    params: { file: string; start: number; end: number; section?: string },
    opts?: { signal?: AbortSignal },
  ): Promise<DiffContextResponse> => {
    const q = new URLSearchParams({
      file: params.file,
      start: String(params.start),
      end: String(params.end),
    });
    if (params.section) {
      q.set("section", params.section);
    }
    return req(`/api/v1/threads/${id}/diff/context?${q.toString()}`, {
      signal: opts?.signal,
    });
  },

  // Local branch names for the composer's base selector. The worktree
  // stays on its own branch; the selector changes the merge base.
  listBranches: (
    id: string,
    opts?: { signal?: AbortSignal },
  ): Promise<{ branch: string; base_branch: string; branches: string[] }> =>
    req(`/api/v1/threads/${id}/branches`, { signal: opts?.signal }),

  // The git panel (Task 9.7): the two operator-clicked merges. A conflict is
  // a loud ApiError (409) whose message carries git's own output — the click
  // is the decision; the server never auto-resolves.
  updateFromBase: (id: string) =>
    req<GitPanelResult>(`/api/v1/threads/${id}/git/update-from-base`, {
      method: "POST",
    }),

  mergeToBase: (id: string) =>
    req<GitPanelResult>(`/api/v1/threads/${id}/git/merge-to-base`, {
      method: "POST",
    }),

  // Commit every change in the worktree. The server does not push.
  commitWorktree: (id: string, message: string) =>
    req<GitPanelResult>(`/api/v1/threads/${id}/git/commit`, {
      method: "POST",
      body: JSON.stringify({ message }),
    }),

  // Push the thread branch (never a force) without opening a pull request.
  pushBranch: (id: string) =>
    req<GitPanelResult>(`/api/v1/threads/${id}/git/push-branch`, {
      method: "POST",
    }),

  // Push the thread branch (never a force) and open a pull request into
  // the thread's base branch. The click is the decision.
  openPullRequest: (id: string) =>
    req<GitPanelResult>(`/api/v1/threads/${id}/git/open-pull-request`, {
      method: "POST",
    }),

  // Skills and MCP servers the next turn loads. Names only.
  threadSurface: (
    id: string,
    opts?: { signal?: AbortSignal },
  ): Promise<SessionSurface> =>
    req(`/api/v1/threads/${id}/surface`, { signal: opts?.signal }),

  // Session control is REST; progress is the per-thread WS stream (events.ts).
  startSession: (
    threadId: string,
    task: string,
    modelOverride?: string,
    mode?: string,
  ) =>
    req<Session>(`/api/v1/threads/${threadId}/sessions`, {
      method: "POST",
      body: JSON.stringify({
        task,
        ...(modelOverride ? { model_override: modelOverride } : {}),
        ...(mode ? { mode } : {}),
      }),
    }),

  stopSession: (id: string) =>
    req<{ id: string; status: string }>(`/api/v1/sessions/${id}/stop`, {
      method: "POST",
    }),

  getSession: (id: string) => req<Session>(`/api/v1/sessions/${id}`),

  listSessions: (threadId: string) =>
    req<Session[]>(`/api/v1/threads/${threadId}/sessions`),

  // Approval queue (policy contract §7): the thread's decision records —
  // pending first (oldest first), then decided (newest first).
  listHeld: (threadId: string, opts?: { signal?: AbortSignal }) =>
    req<{ decisions: DecisionRecord[] }>(`/api/v1/threads/${threadId}/held`, {
      signal: opts?.signal,
    }),

  // Record the operator's verdict on a pending hold; the decision is what
  // unblocks the session's blocked Decide. reason is required on reject,
  // modified_args (a full replacement of args) on modify, grant optionally
  // activates a server-verified Worktree Trust Lease alongside approve.
  decide: (
    threadId: string,
    decisionId: string,
    body: {
      verdict: "approve" | "reject" | "modify";
      reason?: string;
      modified_args?: Record<string, unknown>;
      grant?: string;
    },
  ) =>
    req<DecisionRecord & { lease?: TrustLease }>(
      `/api/v1/threads/${threadId}/held/${decisionId}/decision`,
      { method: "POST", body: JSON.stringify(body) },
    ),

  // Worktree Trust Leases (Wave 3.7): inspect active leases and immediately
  // revoke a lease so subsequent operations return to held approval.
  listLeases: (threadId: string, opts?: { signal?: AbortSignal }) =>
    req<ThreadLeasesResponse>(`/api/v1/threads/${threadId}/leases`, {
      signal: opts?.signal,
    }),

  revokeLease: (threadId: string, leaseId: string) =>
    req<{ revoked: boolean; lease: TrustLease }>(
      `/api/v1/threads/${threadId}/leases/${leaseId}`,
      { method: "DELETE" },
    ),

  // Forge credentials: per-host Gitea tokens stored in the OS or sealed keychain.
  // Secret values are never returned to the client.
  getForgeCredentials: (): Promise<ForgeCredentialsStatus> =>
    req("/api/v1/forge/credentials"),

  // scope "operator" stores an Operator Merge Token under the namespaced
  // opmerge/<host> keychain account: it is used only when the human clicks
  // Merge/Review in the UI and never exposed to agents or git push.
  saveForgeCredential: (host: string, token: string, scope?: "default" | "operator") =>
    req<{ host: string; display_host: string; stored: boolean }>(
      "/api/v1/forge/credentials",
      {
        method: "PUT",
        body: JSON.stringify({ host, token, scope: scope ?? "default" }),
      },
    ),

  deleteForgeCredential: (host: string, scope?: "default" | "operator") =>
    req<{ host: string; stored: boolean }>(
      `/api/v1/forge/credentials/${encodeURIComponent(host)}` +
        (scope && scope !== "default" ? `?scope=${scope}` : ""),
      { method: "DELETE" },
    ),

  // Inference endpoints (Task 9.4): the connected model sources. The key
  // is written only to the OS keychain (the server stores auth_ref); it
  // is never returned to this client and never shown again.
  listEndpoints: (opts?: {
    signal?: AbortSignal;
  }): Promise<InferenceEndpoint[]> =>
    req("/api/v1/endpoints", { signal: opts?.signal }),

  createEndpoint: (args: CreateEndpointArgs) =>
    req<InferenceEndpoint>("/api/v1/endpoints", {
      method: "POST",
      body: JSON.stringify(args),
    }),

  updateEndpoint: (id: string, args: UpdateEndpointArgs) =>
    req<InferenceEndpoint>(`/api/v1/endpoints/${id}`, {
      method: "PATCH",
      body: JSON.stringify(args),
    }),

  archiveEndpoint: (id: string) =>
    req<InferenceEndpoint>(`/api/v1/endpoints/${id}`, { method: "DELETE" }),

  refreshEndpointModels: (id: string) =>
    req<{ endpoint_id: string; models: string[]; probed_at: string }>(
      `/api/v1/endpoints/${encodeURIComponent(id)}/models`,
    ),

  // Alias used by the onboarding wizard after createEndpoint.
  probeEndpoint: (id: string) =>
    req<{ endpoint_id: string; models: string[]; probed_at: string }>(
      `/api/v1/endpoints/${encodeURIComponent(id)}/models`,
    ),

  // Live single-turn response test for an inference endpoint (used by the
  // guided setup wizard after probing models).
  testEndpoint: (id: string, model?: string) =>
    req<EndpointTestResult>(
      `/api/v1/endpoints/${encodeURIComponent(id)}/test`,
      {
        method: "POST",
        body: JSON.stringify(model ? { model } : {}),
      },
    ),

  // MCP servers (Task 9.9): operator-configured tool plumbing. The url/
  // command is the transport's field; allow_unmanaged gates the free tier
  // (unmanaged mode + allowlisted → the tool runs without a hold). The probe
  // runs discovery now and is loud (502) on an unreachable server.
  listMcpServers: (): Promise<McpServer[]> => req("/api/v1/mcp-servers"),

  createMcpServer: (args: CreateMcpServerArgs) =>
    req<McpServer>("/api/v1/mcp-servers", {
      method: "POST",
      body: JSON.stringify(args),
    }),

  updateMcpServer: (id: string, args: UpdateMcpServerArgs) =>
    req<McpServer>(`/api/v1/mcp-servers/${id}`, {
      method: "PATCH",
      body: JSON.stringify(args),
    }),

  archiveMcpServer: (id: string) =>
    req<McpServer>(`/api/v1/mcp-servers/${id}`, { method: "DELETE" }),

  probeMcpServer: (id: string) =>
    req<McpProbeResult>(`/api/v1/mcp-servers/${id}/tools`),

  // Open PRs (Task 9.8): read-only for the activity pane. A 502 reaches the
  // caller as an ApiError — a failed listing renders loud, never as "none".
  listPulls: (projectId: string): Promise<PullsResponse> =>
    req(`/api/v1/projects/${projectId}/pulls`),

  // The conversation (Task 9.3/9.5): the durable transcript is the reload
  // source; the WS ring is live-tail only. A turn is one operator prompt
  // plus the loop until the agent yields.
  listMessages: (
    threadId: string,
    opts?: { signal?: AbortSignal },
  ): Promise<MessagesResponse> =>
    req(`/api/v1/threads/${threadId}/messages`, { signal: opts?.signal }),

  postMessage: (
    threadId: string,
    text: string,
    attachmentIds: string[] = [],
    mode?: "steer" | "queue",
    voiceCall = false,
  ) =>
    req<Session & { queued?: boolean; queue_item?: QueuedMessage }>(
      `/api/v1/threads/${threadId}/messages`,
      {
        method: "POST",
        body: JSON.stringify({
          text,
          ...(attachmentIds.length > 0
            ? { attachment_ids: attachmentIds }
            : {}),
          ...(mode ? { mode } : {}),
          // Wave 2B: only the active-call utterance path flags the turn; the
          // server keeps the stored transcript clean and hints the model.
          ...(voiceCall ? { voice_call: true } : {}),
        }),
      },
    ),

  // P19 (D49): cross-thread full-text search, fork/merge-back, and editable queue.
  searchThreads: (
    q: string,
    opts?: { projectId?: string; includeArchived?: boolean; limit?: number },
  ) => {
    const params = new URLSearchParams({ q });
    if (opts?.projectId) params.set("project_id", opts.projectId);
    if (opts?.includeArchived) params.set("include_archived", "true");
    if (opts?.limit) params.set("limit", String(opts.limit));
    return req<{ query: string; results: ThreadSearchHit[] }>(
      `/api/v1/threads/search?${params.toString()}`,
    );
  },

  forkThread: (
    threadId: string,
    body: {
      title?: string;
      up_to_message_id?: string;
      workspace_strategy?: WorkspaceStrategy;
      harness_id?: string;
      model?: string;
      access_mode?: string;
      message?: string;
    } = {},
  ) =>
    req<ForkThreadResult>(`/api/v1/threads/${threadId}/fork`, {
      method: "POST",
      body: JSON.stringify(body),
    }),

  mergeBackThread: (
    threadId: string,
    body: {
      target_thread_id?: string;
      summary?: string;
      include_git_diff_summary?: boolean;
      archive_source?: boolean;
      mode?: "auto" | "queue" | "steer";
    } = {},
  ) =>
    req<MergeBackResult>(`/api/v1/threads/${threadId}/merge-back`, {
      method: "POST",
      body: JSON.stringify(body),
    }),

  listQueue: (threadId: string, opts?: { signal?: AbortSignal }) =>
    req<{ thread_id: string; items: QueuedMessage[] }>(
      `/api/v1/threads/${threadId}/queue`,
      { signal: opts?.signal },
    ),

  enqueueMessage: (
    threadId: string,
    text: string,
    mode: "queue" | "steer" = "queue",
  ) =>
    req<QueuedMessage>(`/api/v1/threads/${threadId}/queue`, {
      method: "POST",
      body: JSON.stringify({ text, mode }),
    }),

  editQueueItem: (threadId: string, queueId: string, text: string) =>
    req<QueuedMessage>(`/api/v1/threads/${threadId}/queue/${queueId}`, {
      method: "PATCH",
      body: JSON.stringify({ text }),
    }),

  cancelQueueItem: (threadId: string, queueId: string) =>
    req<QueuedMessage>(`/api/v1/threads/${threadId}/queue/${queueId}`, {
      method: "DELETE",
    }),

  reorderQueue: (threadId: string, itemIds: string[]) =>
    req<{ thread_id: string; items: QueuedMessage[] }>(
      `/api/v1/threads/${threadId}/queue/reorder`,
      {
        method: "POST",
        body: JSON.stringify({ item_ids: itemIds }),
      },
    ),

  promoteQueueItem: (threadId: string, queueId: string) =>
    req<QueuedMessage>(`/api/v1/threads/${threadId}/queue/${queueId}/promote`, {
      method: "POST",
    }),

  // P20 (D50): collaborative inline browser endpoints.
  listPreviewTabs: (
    threadId: string,
    opts?: { signal?: AbortSignal },
  ): Promise<PreviewStatusResponse> =>
    req(`/api/v1/threads/${threadId}/preview/tabs`, { signal: opts?.signal }),

  openPreviewTab: (
    threadId: string,
    body: {
      url?: string;
      profile_id?: string;
      width?: number;
      height?: number;
      owner?: "human" | "agent";
    } = {},
  ): Promise<{ tab: PreviewTabSummary; status: PreviewStatusResponse }> =>
    req(`/api/v1/threads/${threadId}/preview/tabs`, {
      method: "POST",
      body: JSON.stringify(body),
    }),

  closePreviewTab: (
    threadId: string,
    tabId: string,
  ): Promise<PreviewStatusResponse> =>
    req(
      `/api/v1/threads/${threadId}/preview/tabs/${encodeURIComponent(tabId)}`,
      {
        method: "DELETE",
      },
    ),

  navigatePreviewTab: (
    threadId: string,
    tabId: string,
    body: { url?: string; action?: "back" | "forward" | "reload" },
  ): Promise<PreviewTabSummary> =>
    req(
      `/api/v1/threads/${threadId}/preview/tabs/${encodeURIComponent(tabId)}/navigate`,
      {
        method: "POST",
        body: JSON.stringify(body),
      },
    ),

  controlPreviewTab: (
    threadId: string,
    tabId: string,
    owner: "human" | "agent",
  ): Promise<PreviewTabSummary> =>
    req(
      `/api/v1/threads/${threadId}/preview/tabs/${encodeURIComponent(tabId)}/control`,
      {
        method: "POST",
        body: JSON.stringify({ owner }),
      },
    ),

  resizePreviewTab: (
    threadId: string,
    tabId: string,
    width: number,
    height: number,
  ): Promise<PreviewTabSummary> =>
    req(
      `/api/v1/threads/${threadId}/preview/tabs/${encodeURIComponent(tabId)}/resize`,
      {
        method: "POST",
        body: JSON.stringify({ width, height }),
      },
    ),

  setPreviewAppearance: (
    threadId: string,
    tabId: string,
    appearance: "light" | "dark",
  ): Promise<PreviewTabSummary> =>
    req(
      `/api/v1/threads/${threadId}/preview/tabs/${encodeURIComponent(tabId)}/appearance`,
      {
        method: "POST",
        body: JSON.stringify({ appearance }),
      },
    ),

  handlePreviewDialog: (
    threadId: string,
    tabId: string,
    action: "accept" | "dismiss",
    promptText?: string,
  ): Promise<PreviewTabSummary> =>
    req(
      `/api/v1/threads/${threadId}/preview/tabs/${encodeURIComponent(tabId)}/dialog`,
      {
        method: "POST",
        body: JSON.stringify({
          action,
          ...(promptText !== undefined ? { prompt_text: promptText } : {}),
        }),
      },
    ),

  previewStreamUrl: (threadId: string, tabId: string): string => {
    const proto = location.protocol === "https:" ? "wss" : "ws";
    return `${proto}://${location.host}/api/v1/threads/${threadId}/preview/tabs/${encodeURIComponent(tabId)}/stream`;
  },

  patchThread: (threadId: string, body: { pinned?: boolean; [key: string]: unknown }) =>
    req<Thread>(`/api/v1/threads/${threadId}`, {
      method: "PATCH",
      body: JSON.stringify(body),
    }),

  // Attachments (Task 9.5): the upload lands under the thread's directory
  // on the server; the id rides on the next message.
  uploadAttachment: (
    threadId: string,
    file: File,
  ): Promise<MessageAttachment> => {
    const fd = new FormData();
    fd.append("file", file, file.name);
    return req(`/api/v1/threads/${threadId}/attachments`, {
      method: "POST",
      body: fd,
    });
  },

  // P15 (D45): visual artifacts (authenticated list, HTML bundle fetch, delete).
  listArtifacts: (
    threadId: string,
    opts?: { signal?: AbortSignal },
  ): Promise<VisualArtifact[]> =>
    req(`/api/v1/threads/${threadId}/artifacts`, { signal: opts?.signal }),

  getArtifactHtml: (
    threadId: string,
    artifactId: string,
    opts?: { signal?: AbortSignal },
  ): Promise<string> =>
    reqText(
      `/api/v1/threads/${threadId}/artifacts/${artifactId}/html`,
      opts?.signal,
    ),

  deleteArtifact: (threadId: string, artifactId: string): Promise<void> =>
    req<void>(`/api/v1/threads/${threadId}/artifacts/${artifactId}`, {
      method: "DELETE",
    }),

  // P11 (D41): child tasks on a parent thread.
  listThreadTasks: (
    threadId: string,
    opts?: { signal?: AbortSignal },
  ): Promise<{ tasks: ChildTask[] }> =>
    req(`/api/v1/threads/${encodeURIComponent(threadId)}/tasks`, {
      signal: opts?.signal,
    }),

  createThreadTask: (
    threadId: string,
    body: CreateThreadTaskRequest,
  ): Promise<{ task: ChildTask }> =>
    req(`/api/v1/threads/${encodeURIComponent(threadId)}/tasks`, {
      method: "POST",
      body: JSON.stringify(body),
    }),

  getThreadTaskDiff: (
    threadId: string,
    taskId: string,
  ): Promise<ChildTaskDiffResponse> =>
    req(
      `/api/v1/threads/${encodeURIComponent(threadId)}/tasks/${encodeURIComponent(taskId)}/diff`,
    ),

  applyThreadTask: (
    threadId: string,
    taskId: string,
  ): Promise<ApplyThreadTaskResponse> =>
    req(
      `/api/v1/threads/${encodeURIComponent(threadId)}/tasks/${encodeURIComponent(taskId)}/apply`,
      {
        method: "POST",
      },
    ),

  applyAllThreadTasks: async (
    threadId: string,
  ): Promise<{ ok: boolean; status: number; data: ApplyAllTasksResponse }> => {
    const headers: Record<string, string> = {
      "Content-Type": "application/json",
    };
    const token = await desktopToken();
    if (token) {
      headers["Authorization"] = "Bearer " + token;
    }
    const resp = await fetch(
      `/api/v1/threads/${encodeURIComponent(threadId)}/tasks/apply-all`,
      {
        method: "POST",
        headers,
      },
    );
    const text = await resp.text();
    let body: unknown = null;
    if (text.length > 0) {
      try {
        body = JSON.parse(text);
      } catch {
        body = text;
      }
    }
    if (resp.ok) {
      const d = (
        body && typeof body === "object" ? body : {}
      ) as Partial<ApplyAllTasksResponse>;
      return {
        ok: true,
        status: resp.status,
        data: {
          applied: Array.isArray(d.applied) ? d.applied : [],
          skipped: Array.isArray(d.skipped) ? d.skipped : [],
          ...(d.failed ? { failed: d.failed } : {}),
        },
      };
    }
    if (resp.status === 409 && body && typeof body === "object") {
      const d = body as Partial<ApplyAllTasksResponse> & {
        error?: string;
        code?: string;
      };
      if (Array.isArray(d.applied) || d.failed) {
        return {
          ok: false,
          status: resp.status,
          data: {
            applied: Array.isArray(d.applied) ? d.applied : [],
            skipped: Array.isArray(d.skipped) ? d.skipped : [],
            failed: d.failed ?? {
              task_id: "",
              error: d.error ?? `HTTP ${resp.status}`,
              ...(d.code ? { code: d.code } : {}),
            },
          },
        };
      }
    }
    if (resp.status === 401) {
      clearDesktopTokenCache();
    }
    const be = body as { error?: string; code?: string } | null;
    throw new ApiError(
      be?.code ?? "internal",
      be?.error ?? `HTTP ${resp.status}`,
      resp.status,
    );
  },

  cancelThreadTask: (
    threadId: string,
    taskId: string,
  ): Promise<{ task: ChildTask; note: string }> =>
    req(
      `/api/v1/threads/${encodeURIComponent(threadId)}/tasks/${encodeURIComponent(taskId)}/cancel`,
      {
        method: "POST",
      },
    ),

  // P12 (D42): linked pull requests and watch/unwatch monitoring.
  listThreadPulls: (
    threadId: string,
    opts?: { signal?: AbortSignal },
  ): Promise<ThreadPullsResponse> =>
    req(`/api/v1/threads/${threadId}/pulls`, { signal: opts?.signal }),

  linkThreadPull: (
    threadId: string,
    url: string,
  ): Promise<{
    pull: ThreadPullRequest;
    already_linked: boolean;
    attention_state: "inbox" | "watching";
    watched_pr_count: number;
  }> =>
    req(`/api/v1/threads/${threadId}/pulls`, {
      method: "POST",
      body: JSON.stringify({ url }),
    }),

  unlinkThreadPull: (
    threadId: string,
    prId: string,
  ): Promise<{
    unlinked: boolean;
    attention_state: "inbox" | "watching";
    watched_pr_count: number;
  }> =>
    req(`/api/v1/threads/${threadId}/pulls/${prId}`, {
      method: "DELETE",
    }),

  watchThreadPull: (
    threadId: string,
    prId: string,
  ): Promise<{
    pull: ThreadPullRequest;
    attention_state: "inbox" | "watching";
    watched_pr_count: number;
  }> =>
    req(`/api/v1/threads/${threadId}/pulls/${prId}/watch`, {
      method: "POST",
    }),

  unwatchThreadPull: (
    threadId: string,
    prId: string,
  ): Promise<{
    pull: ThreadPullRequest;
    attention_state: "inbox" | "watching";
    watched_pr_count: number;
  }> =>
    req(`/api/v1/threads/${threadId}/pulls/${prId}/watch`, {
      method: "DELETE",
    }),

  actOnThreadPullRequest: (
    threadId: string,
    prId: string,
    body: {
      action: "merge" | "close" | "approve" | "request_changes";
      body?: string;
      merge_method?: "merge" | "squash" | "rebase";
      // Gitea delete_branch_after_merge (merge action only).
      delete_branch?: boolean;
    },
  ): Promise<{
    pull: ThreadPullRequest;
    attention_state: "inbox" | "watching";
    watched_pr_count: number;
  }> =>
    req(`/api/v1/threads/${threadId}/pulls/${prId}/action`, {
      method: "POST",
      body: JSON.stringify(body),
    }),

  // P13 (D44): persistent scheduled tasks and run history.
  listScheduledTasks: (
    projectId: string,
  ): Promise<{ scheduled_tasks: ScheduledTask[] }> =>
    req(`/api/v1/projects/${projectId}/scheduled-tasks`),

  createScheduledTask: (
    projectId: string,
    body: {
      title: string;
      prompt: string;
      schedule: ScheduleSpec;
      bound_thread_id?: string;
      bind_to_current_thread?: boolean;
      enabled?: boolean;
    },
  ): Promise<CreateScheduledTaskResponse> =>
    req(`/api/v1/projects/${projectId}/scheduled-tasks`, {
      method: "POST",
      body: JSON.stringify(body),
    }),

  updateScheduledTask: (
    taskId: string,
    body: {
      title?: string;
      prompt?: string;
      schedule?: ScheduleSpec;
      enabled?: boolean;
      bind_to_current_thread?: boolean;
      thread_id?: string;
    },
  ): Promise<{ scheduled_task: ScheduledTask }> =>
    req(`/api/v1/scheduled-tasks/${taskId}`, {
      method: "PATCH",
      body: JSON.stringify(body),
    }),

  deleteScheduledTask: (taskId: string): Promise<void> =>
    req<void>(`/api/v1/scheduled-tasks/${taskId}`, {
      method: "DELETE",
    }),

  runScheduledTaskNow: (taskId: string): Promise<{ run: ScheduledTaskRun }> =>
    req(`/api/v1/scheduled-tasks/${taskId}/run`, {
      method: "POST",
    }),

  listScheduledTaskRuns: (
    taskId: string,
  ): Promise<{ runs: ScheduledTaskRun[] }> =>
    req(`/api/v1/scheduled-tasks/${taskId}/runs`),

  // P14 (D43): private operator secret handoff.
  listSecretRequests: (
    threadId: string,
    opts?: { signal?: AbortSignal },
  ): Promise<{ secret_requests: SecretRequest[] }> =>
    req(`/api/v1/threads/${threadId}/secret-requests`, {
      signal: opts?.signal,
    }),

  submitSecretRequest: (
    threadId: string,
    reqId: string,
    value: string,
  ): Promise<{
    request: SecretRequest;
    secret_ref: { id: string; expires_at: string };
  }> =>
    req(`/api/v1/threads/${threadId}/secret-requests/${reqId}/submit`, {
      method: "POST",
      body: JSON.stringify({ value }),
    }),

  cancelSecretRequest: (
    threadId: string,
    reqId: string,
    reason?: string,
  ): Promise<{ request: SecretRequest }> =>
    req(`/api/v1/threads/${threadId}/secret-requests/${reqId}/cancel`, {
      method: "POST",
      body: JSON.stringify(reason ? { reason } : {}),
    }),

  // P16 (D46): durable pending user questions & cross-thread send provenance.
  listQuestions: (
    threadId: string,
    opts?: { signal?: AbortSignal },
  ): Promise<{ questions: UserQuestion[] }> =>
    req(`/api/v1/threads/${threadId}/questions`, { signal: opts?.signal }),

  respondQuestion: (
    threadId: string,
    qId: string,
    answers: Record<string, string | string[]>,
  ): Promise<{ question: UserQuestion }> =>
    req(`/api/v1/threads/${threadId}/questions/${qId}/respond`, {
      method: "POST",
      body: JSON.stringify({ answers }),
    }),

  cancelQuestion: (
    threadId: string,
    qId: string,
    reason?: string,
  ): Promise<{ question: UserQuestion }> =>
    req(`/api/v1/threads/${threadId}/questions/${qId}/cancel`, {
      method: "POST",
      body: JSON.stringify(reason ? { reason } : {}),
    }),

  listThreadSends: (
    threadId: string,
    opts?: { signal?: AbortSignal },
  ): Promise<{ sends: ThreadSendRecord[] }> =>
    req(`/api/v1/threads/${threadId}/sends`, { signal: opts?.signal }),

  // D57: workbench-opsd elevated host execution daemon status.
  getOpsdStatus: (): Promise<OpsdStatus> => req("/api/v1/opsd/status"),

  // --- Wave A4: OSS onboarding, phone pairing, MCP catalog -----------------
  // First-run setup status. A server without the setup endpoints answers 404
  // (or any error); the caller treats "anything but needs_setup: true" as
  // "never show the wizard" so existing installs and Playwright tests are
  // untouched.
  setupStatus: (opts?: { signal?: AbortSignal }): Promise<SetupStatus> =>
    req("/api/v1/setup/status", { signal: opts?.signal }),

  // Create the first admin account (one-shot; the server refuses once setup
  // has run). Empty password = Solo Local Mode is NOT created here — the
  // wizard only calls this with a real account.
  completeSetup: (input: {
    username: string;
    password: string;
  }): Promise<SetupStatus & { user_id?: string; username?: string; role?: string }> =>
    req("/api/v1/auth/setup", {
      method: "POST",
      body: JSON.stringify(input),
    }),

  // Phone pairing: create a one-shot pairing challenge (5-minute TTL).
  createPhonePairing: (): Promise<PhonePairing> =>
    req("/api/v1/auth/pair/create", { method: "POST", body: JSON.stringify({}) }),

  // Redeem a pairing token from a phone (the /pair#token=... flow). The
  // server answers 204 and sets the session cookie.
  redeemPhonePairing: (token: string): Promise<void> =>
    req("/api/v1/auth/pair/redeem", {
      method: "POST",
      body: JSON.stringify({ token }),
    }),

  // LLM provider presets (the wizard's step 2 catalog).
  listProviderPresets: async (opts?: { signal?: AbortSignal }): Promise<LlmProviderPreset[]> => {
    const body = await req<{ providers?: LlmProviderPreset[] }>("/api/v1/catalog/providers", {
      signal: opts?.signal,
    });
    return Array.isArray(body?.providers) ? body.providers : [];
  },

  // One-click MCP catalog: presets grouped by category, per-preset validation,
  // and the generated server config.
  listMcpPresets: async (opts?: { signal?: AbortSignal }): Promise<McpPreset[]> => {
    const body = await req<{ presets?: McpPreset[] }>("/api/v1/catalog/mcp-presets", {
      signal: opts?.signal,
    });
    return Array.isArray(body?.presets) ? body.presets : [];
  },

  // POST /api/v1/catalog/mcp-presets/{id}/validate: the server builds the
  // launch-ready command for a complete env map. The frontend renders the
  // validated command (env keys echoed, secret values never returned) as the
  // copyable config.
  validateMcpPreset: async (
    id: string,
    env: Record<string, string>,
  ): Promise<McpPresetValidation> => {
    const body = await req<{
      preset_id?: string;
      command?: string;
      args?: string[];
      env_keys?: string[];
      error?: string;
    }>(`/api/v1/catalog/mcp-presets/${encodeURIComponent(id)}/validate`, {
      method: "POST",
      body: JSON.stringify({ env }),
    });
    const command = String(body?.command ?? "") + " " + (body?.args ?? []).join(" ");
    return { valid: true, config: command.trim(), args: body?.args ?? [] };
  },

  // Harness Telemetry Scorecard: read-only last-N-days aggregation over the
  // durable store (GET /api/v1/metrics/harness?days=N).
  getHarnessMetrics: (
    days = 7,
    opts?: { signal?: AbortSignal },
  ): Promise<HarnessMetrics> =>
    req(`/api/v1/metrics/harness?days=${encodeURIComponent(String(days))}`, {
      signal: opts?.signal,
    }),
};

/** One model's row in the scorecard's by_model table. */
export interface HarnessModelMetrics {
  model: string;
  turns: number;
  avg_tools_per_turn: number;
  failed_tools: number;
  /** Ordinary non-zero shell exits, split out of failed_tools (optional: older servers omit it). */
  non_zero_exec_exits?: number;
}

/** GET /api/v1/metrics/harness response body (cmd/workbench-server/harness_metrics.go). */
export interface HarnessMetrics {
  window_days: number;
  total_turns: number;
  finished_turns: number;
  abnormal_turns: number;
  max_rounds_hits: number;
  total_tool_calls: number;
  failed_tool_calls: number;
  /** Ordinary non-zero shell exits (grep zero-match, failing tests), split out of failed_tool_calls. */
  non_zero_exec_exits?: number;
  read_before_edit_errors: number;
  subagent_wakes: number;
  avg_wake_handoff_ms: number;
  prompt_tokens: number;
  completion_tokens: number;
  by_model: HarnessModelMetrics[];
}

// --- Wave A4: OSS onboarding wire types --------------------------------------

// Wave 3.9 (Track D1): the Tailscale posture block of GET /api/v1/setup/status.
// Mirrors pkg/netaccess.TailscaleStatus exactly — Go emits the struct's JSON
// tags, so the wire names are camelCase (installed, running, dnsName,
// serveActive, setupCommand, …). The shell renders the server's ACTUAL
// one-command serve hint (built from the real listen port) — never a
// hardcoded port.
export interface SetupTailscale {
  installed: boolean;
  running: boolean;
  backendState?: string;
  // MagicDNS name of this node, e.g. "mybox.tailnet.ts.net" (omitted when off).
  dnsName?: string;
  // tailscale IPs of this node (omitted when unavailable).
  ips?: string[];
  magicDNSSuffix?: string;
  serveActive?: boolean;
  // "https://<dnsName>" when a URL can be derived (authed or pre-setup only).
  httpsUrl?: string;
  ready?: boolean;
  // The server's copy-paste serve command, built from its ACTUAL listen port.
  setupCommand?: string;
  hint?: string;
}

/** GET /api/v1/setup/status response. */
export interface SetupStatus {
  needs_setup: boolean;
  // Wave A2: the multi-user posture fields the wizard and App consume.
  multi_user_enabled?: boolean;
  auth_mode?: string;
  sandbox_mode?: string;
  oidc_configured?: boolean;
  totp_available?: boolean;
  // Wave A3 glue: cached Tailscale posture (omitted when absent).
  tailscale_ready?: boolean;
  tailscale_https_url?: string;
  // Wave 3.9 (Track D1): the full live Tailscale probe block (omitted when the
  // probe never ran). Degrades gracefully — every consumer treats it as
  // optional and falls back to a client-side command hint.
  tailscale?: SetupTailscale;
}

/** POST /api/v1/auth/pair/create response: the one-shot pairing challenge. */
export interface PhonePairing {
  pairing_id: string;
  token: string;
  // Absolute pairing link the phone opens (contains the token).
  link: string;
  // RFC3339 expiry (5 minutes after creation).
  expires_at: string;
  // Best-effort QR code for `link`, pre-rendered by the server (omitted on
  // any server-side error; the card renders its own QR from `link`).
  qr_svg?: string;
}

export interface LoginArgs {
  username: string;
  password: string;
  totp?: string;
}

export interface LoginResponse {
  user_id?: string;
  username?: string;
  role?: string;
  csrf_token?: string;
  totp_required?: boolean;
}

export interface AuthMeResponse {
  authenticated: boolean;
  auth_mode?: string;
  user_id?: string;
  username?: string;
  role?: string;
  totp_enabled?: boolean;
}

/** GET /api/v1/catalog/providers response item (wizard step 2). */
export interface LlmProviderPreset {
  id: string;
  name: string;
  category?: "local" | "cloud" | "gateway" | string;
  default_base_url?: string;
  auth_env_var?: string;
  requires_key?: boolean;
  protocol?: string;
  key_url?: string;
  description?: string;
  // Copyable setup hint (install/run lines, endpoint URL, model notes).
  setup_hint?: string;
}

/** GET /api/v1/catalog/mcp-presets response item. */
export interface McpPreset {
  id: string;
  name: string;
  category: string;
  description?: string;
  // Env var names the preset needs; values matching a secret heuristic are
  // masked (rendered type="password") by the catalog card.
  required_env: Array<{ name: string; label?: string; secret?: boolean }>;
  // The MCP server config template with {{ENV_NAME}} placeholders.
  config_template?: string;
}

/** POST /api/v1/catalog/mcp-presets/{id}/validate response. */
export interface McpPresetValidation {
  valid: boolean;
  // Rendered launch-ready config (the server's validated command + args).
  // Secret env values are never echoed back.
  config?: string;
  // The validated command's argument list (when the server sent one).
  args?: string[];
  error?: string;
}

// --- Tier 1 opt-in release updates (cmd/workbench-server/updates.go) --------
// Zero phone-home by default: opt_in is false until the operator enables it.
// While it is false the server makes no outbound HTTP requests at all — the
// only outbound call is the explicit "Check now" click below.

/** GET /api/updates/status response (full cached status shape). */
export interface UpdateStatus {
  current_version: string;
  platform: string;
  arch: string;
  in_docker: boolean;
  opt_in: boolean;
  checking: boolean;
  // RFC3339 timestamp of the last completed check ("" if never checked).
  last_checked_at: string;
  latest_version: string;
  update_available: boolean;
  release_url: string;
  release_notes: string;
  asset_name: string;
  checksum_asset: string;
  // False when the server cannot apply (Docker) or is not idle yet.
  can_apply: boolean;
  // The exact compose command shown instead of applying inside Docker.
  docker_command: string;
  last_backup_path: string;
  // Server-side error from the last check (omitted when none).
  error?: string;
}

/** PUT /api/updates/prefs response. */
export interface UpdatePrefsResponse {
  ok: boolean;
  opt_in: boolean;
}

/** POST /api/updates/apply response (200 OK). */
export interface UpdateApplyResult {
  ok: boolean;
  // Present when the server runs inside Docker and refuses to apply.
  docker?: boolean;
  version?: string;
  message?: string;
  docker_command?: string;
  backup_path?: string;
  prev_binary?: string;
  staged_msi?: string;
  msiexec_command?: string;
  reexec_scheduled?: boolean;
}

export const apiUpdates = {
  /** GET /api/updates/status — the cached status (never triggers a check). */
  getStatus: (opts?: { signal?: AbortSignal }): Promise<UpdateStatus> =>
    req<UpdateStatus>("/api/updates/status", { signal: opts?.signal }),

  /** PUT /api/updates/prefs — persist {"opt_in": bool} atomically. */
  setPrefs: (optIn: boolean): Promise<UpdatePrefsResponse> =>
    req<UpdatePrefsResponse>("/api/updates/prefs", {
      method: "PUT",
      body: JSON.stringify({ opt_in: optIn }),
    }),

  /** POST /api/updates/check — the explicit "Check now"; full status JSON. */
  check: (opts?: { signal?: AbortSignal }): Promise<UpdateStatus> =>
    req<UpdateStatus>("/api/updates/check", {
      method: "POST",
      signal: opts?.signal,
    }),

  /** POST /api/updates/apply — idle-gated, backup-then-swap. 409 when busy. */
  apply: (opts?: { signal?: AbortSignal }): Promise<UpdateApplyResult> =>
    req<UpdateApplyResult>("/api/updates/apply", {
      method: "POST",
      signal: opts?.signal,
    }),
};

/** The Tier 1 updates helpers, also reachable via the `api` object. */
export async function getUpdateStatus(
  opts?: { signal?: AbortSignal },
): Promise<UpdateStatus> {
  return apiUpdates.getStatus(opts);
}

/** Persist the opt-in flag; starts/stops the 12h server ticker cleanly. */
export async function setUpdatePrefs(optIn: boolean): Promise<UpdatePrefsResponse> {
  return apiUpdates.setPrefs(optIn);
}

/** Check GitHub Releases immediately (works regardless of opt_in). */
export async function checkForUpdates(
  opts?: { signal?: AbortSignal },
): Promise<UpdateStatus> {
  return apiUpdates.check(opts);
}

/** Back up SQLite, verify SHA-256, and swap/stage the update. */
export async function applyUpdate(
  opts?: { signal?: AbortSignal },
): Promise<UpdateApplyResult> {
  return apiUpdates.apply(opts);
}
