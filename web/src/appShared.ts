import {
  api,
  ApiError,
  type CreateProjectOptions,
  type HarnessInfo,
  type HarnessModel,
  type InferenceEndpoint,
  type Project,
  type Thread,
  type WorkspaceStrategy,
} from "./api";
import { hasUsableInferenceEndpoint } from "./components/FirstRunModelNudge";
import { harnessModelsCache } from "./threadCache";

// Wave 3.5 — smart first-run default harness. With at least one configured
// inference endpoint the built-in native harness can run against it, so that
// is the honest default. With none, prefer a ready external CLI harness in
// the same preference order the server uses (smartDefaultHarnessOrder in
// cmd/workbench-server/threads.go: codex-cli, gemini-cli, claude-code,
// antigravity, opencode) so the UI pre-selection matches what the backend
// would pick; fall back to any other ready non-native harness, then native.
//
// A CLI harness that advertises a sign-in flow (reauth_mode) without live
// credentials (auth_configured) is never auto-selected: it cannot answer
// without signing in, and its model-catalog probe 400s (ci / e2e saw
// "Antigravity authenticate (oauth-personal)" on a host where agy is
// installed but not signed in). Mirrors smartDefaultHarness in
// cmd/workbench-server/threads.go.
// Mirrors smartDefaultHarnessOrder in cmd/workbench-server/threads.go.
export const SMART_DEFAULT_HARNESS_ORDER = [
  "codex-cli",
  "gemini-cli",
  "claude-code",
  "antigravity",
  "opencode",
];

export function pickDefaultHarness(
  harnesses: HarnessInfo[] | null | undefined,
  endpoints: InferenceEndpoint[] | null | undefined,
): string {
  if (hasUsableInferenceEndpoint(endpoints)) return "native";
  const usable = (harnesses ?? []).filter(
    (h) =>
      h.id !== "native" &&
      !harnessUsesEndpoint(h) &&
      h.status === "ready" &&
      h.auth_configured === true,
  );
  for (const id of SMART_DEFAULT_HARNESS_ORDER) {
    if (usable.some((h) => h.id === id)) return id;
  }
  return usable[0]?.id ?? "native";
}

export const baseName = (p: string): string => {
  const parts = p.split("/").filter(Boolean);
  return parts.length > 0 ? parts[parts.length - 1] : p;
};

export const projectDisplayName = (p: { name?: string; path: string }): string => {
  const explicit = p.name?.trim();
  return explicit ? explicit : baseName(p.path);
};

// Keep in sync with backend nonChatModelSubstrings in cmd/workbench-server/endpoints.go.
const NON_CHAT_MODEL_RE =
  /(?:embed|rerank|whisper|tts|kokoro|dall-e|imagen|gpt-image|moderation|audio-|-audio|transcribe|speech|realtime-|-realtime|minilm|bge-|e5-|mxbai-|text-similarity|code-search)/i;

/** True when a discovered model id looks like an embedding, audio, or utility model. */
export function isLikelyNonChatModel(model: string): boolean {
  return NON_CHAT_MODEL_RE.test(model);
}

/** Filter discovered models down to chat-capable models (excluding embeddings, audio, rerank, etc.). */
export function filterSelectableChatModels(models: string[]): string[] {
  if (!Array.isArray(models)) return [];
  return models.filter(
    (m) => typeof m === "string" && m.trim() !== "" && !isLikelyNonChatModel(m),
  );
}

/** Prefer the first non-embedding chat model from a probed list; returns undefined when none exist. */
export function pickPreferredChatModel(models: string[]): string | undefined {
  return filterSelectableChatModels(models)[0];
}

export interface DiscoveredChatModelOption {
  model: string;
  endpointId: string;
  endpointName: string;
}

/**
 * Collect chat-capable models from active, healthy inference endpoints while
 * preserving each choice's originating endpointId (preferring the "default"
 * endpoint first to mirror the backend's preferredHealthyEndpoint() ordering).
 */
export function discoveredChatModelOptions(
  endpoints: InferenceEndpoint[] | null | undefined,
): DiscoveredChatModelOption[] {
  const healthy = (endpoints ?? []).filter(
    (ep) => !ep.archived_at && !ep.probe_error && Array.isArray(ep.models),
  );
  const ordered = [
    ...healthy.filter((ep) => ep.name.trim().toLowerCase() === "default"),
    ...healthy.filter((ep) => ep.name.trim().toLowerCase() !== "default"),
  ];
  const seen = new Set<string>();
  const out: DiscoveredChatModelOption[] = [];
  for (const ep of ordered) {
    for (const raw of filterSelectableChatModels(ep.models)) {
      const m = raw.trim();
      const key = `${ep.id}\0${m}`;
      if (m !== "" && !seen.has(key)) {
        seen.add(key);
        out.push({
          model: m,
          endpointId: ep.id,
          endpointName: ep.name.trim() || ep.id,
        });
      }
    }
  }
  return out;
}

/**
 * Encode/decode a `<select>` option value pairing an endpointId and model id
 * without collisions on colons or slashes in model names.
 */
export function encodeEndpointModelOption(
  endpointId: string,
  model: string,
): string {
  return JSON.stringify([endpointId, model]);
}

export function decodeEndpointModelOption(
  value: string,
): { endpointId: string; model: string } | null {
  if (!value || !value.startsWith("[")) return null;
  try {
    const parsed: unknown = JSON.parse(value);
    if (
      Array.isArray(parsed) &&
      parsed.length === 2 &&
      typeof parsed[0] === "string" &&
      typeof parsed[1] === "string" &&
      parsed[0].trim() !== "" &&
      parsed[1].trim() !== ""
    ) {
      return { endpointId: parsed[0], model: parsed[1] };
    }
  } catch {
    return null;
  }
  return null;
}

/**
 * Collect deduplicated chat-capable model names from active, healthy inference
 * endpoints (preferring the "default" endpoint first to mirror the backend's
 * preferredHealthyEndpoint() ordering).
 */
export function discoveredChatModels(
  endpoints: InferenceEndpoint[] | null | undefined,
): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const opt of discoveredChatModelOptions(endpoints)) {
    if (!seen.has(opt.model)) {
      seen.add(opt.model);
      out.push(opt.model);
    }
  }
  return out;
}

/** True when a worktree-create failure indicates an unborn HEAD (0-commit git repo). */
export function isUnbornHeadError(message: string): boolean {
  return /no head|empty repo|unborn|not a valid object name/i.test(message);
}

/** Guard Escape / backdrop dismissal while any rail dialog mutation is in flight. */
export function canDismissRailDialog(state: {
  projectSubmitting: boolean;
  gitChoiceSubmitting: boolean;
}): boolean {
  return !state.projectSubmitting && !state.gitChoiceSubmitting;
}

export interface AddProjectInput {
  path: string;
  model: string;
  endpointId?: string;
  git_init_confirmed?: boolean;
  git_init_declined?: boolean;
  repo_url?: string;
}

export interface AddProjectFlowDeps {
  createProject: (
    path: string,
    opts: CreateProjectOptions,
  ) => Promise<Project>;
  createThread: (
    projectId: string,
    title: string,
    modelOverride?: string,
    workspaceStrategy?: WorkspaceStrategy,
    harnessId?: string,
    endpointId?: string,
  ) => Promise<Thread>;
  upsertProject: (project: Project) => void;
  upsertThread: (projectId: string, thread: Thread) => void;
  exitTiledModeIfActive: () => void;
  pinThreadSelection: (projectId: string, threadId: string | null) => void;
  selectProject: (projectId: string) => void;
  selectThread: (threadId: string | null) => void;
  switchToProjectsMode: (threadId?: string) => void;
  closeModal: () => void;
  openGitChoice: (path: string, model: string, endpointId?: string) => void;
  setBanner: (msg: string | null) => void;
  refreshAll: () => Promise<void>;
}

/**
 * Orchestrate Add Project -> immediate local upsert -> initial thread creation
 * (preserving endpointId and falling back to root workspace on unborn HEAD) ->
 * exit multi-tile mode -> select & focus -> best-effort background refresh.
 *
 * Returns null on success (or non-git confirmation handoff), or an error string
 * for inline display inside the modal.
 */
export async function runAddProjectFlow(
  deps: AddProjectFlowDeps,
  input: AddProjectInput,
): Promise<string | null> {
  let created: Project;
  try {
    created = await deps.createProject(input.path, {
      ...(input.model ? { default_model: input.model } : {}),
      ...(input.git_init_confirmed ? { git_init_confirmed: true } : {}),
      ...(input.git_init_declined ? { git_init_declined: true } : {}),
      ...(input.repo_url ? { repo_url: input.repo_url } : {}),
    });
  } catch (e) {
    if (
      e instanceof ApiError &&
      e.code === "conflict" &&
      e.message.includes("not a git repository")
    ) {
      deps.openGitChoice(input.path, input.model, input.endpointId);
      deps.setBanner(null);
      return null;
    }
    return e instanceof Error ? e.message : String(e);
  }

  // Upsert immediately so the new project is visible even if refreshAll fails.
  deps.upsertProject(created);
  deps.closeModal();
  deps.setBanner(null);

  // Create initial thread: freshly git-init'd repos have an unborn HEAD (0
  // commits), so use { type: "root" } directly; also fall back to root if an
  // existing local git repo has 0 commits.
  let initialThread: Thread | null = null;
  let threadError: string | null = null;
  const initialStrategy: WorkspaceStrategy | undefined =
    created.is_git_repo && input.git_init_confirmed
      ? { type: "root" }
      : undefined;
  const threadModelOverride =
    input.endpointId && input.model ? input.model : undefined;

  try {
    initialThread = await deps.createThread(
      created.id,
      "",
      threadModelOverride,
      initialStrategy,
      undefined,
      input.endpointId,
    );
  } catch (err) {
    const msg = err instanceof Error ? err.message : String(err);
    if (
      created.is_git_repo &&
      initialStrategy === undefined &&
      isUnbornHeadError(msg)
    ) {
      try {
        initialThread = await deps.createThread(
          created.id,
          "",
          threadModelOverride,
          { type: "root" },
          undefined,
          input.endpointId,
        );
      } catch (fallbackErr) {
        threadError =
          fallbackErr instanceof Error
            ? fallbackErr.message
            : String(fallbackErr);
      }
    } else {
      threadError = msg;
    }
  }

  // Exit multi-tile mode before selecting so the tiled-selection effect never
  // snaps focus back to a previously tiled thread.
  deps.exitTiledModeIfActive();

  const notice =
    !initialThread && threadError
      ? `Project added, but could not start the initial thread: ${threadError}. Click + to start a thread.`
      : null;

  if (initialThread) {
    deps.upsertThread(created.id, initialThread);
    deps.pinThreadSelection(created.id, initialThread.id);
    deps.selectProject(created.id);
    deps.selectThread(initialThread.id);
    deps.switchToProjectsMode(initialThread.id);
  } else {
    deps.pinThreadSelection(created.id, null);
    deps.selectProject(created.id);
    deps.selectThread(null);
    deps.switchToProjectsMode();
    if (notice) deps.setBanner(notice);
  }

  // Best-effort reconciliation: never lose the created project/thread or clear
  // the initial-thread warning notice if refreshAll fails or succeeds cleanly.
  try {
    await deps.refreshAll();
  } catch {
    // Local upserted state already holds the created project and thread.
  }
  if (notice) {
    deps.setBanner(notice);
  }
  return null;
}

/**
 * True when a thread's title is blank or matches the backend's generated
 * placeholder (`"thread <id>"`).
 */
export function isDefaultThreadTitle(
  title: string | null | undefined,
  threadId?: string | null,
): boolean {
  const trimmed = (title ?? "").trim();
  if (trimmed === "") return true;
  if (threadId && trimmed === `thread ${threadId}`) return true;
  return false;
}

/**
 * Human-friendly title for a project thread: replaces blank titles and raw
 * generated placeholders (`"thread t_..."`) with `"New thread"`.
 */
export function threadDisplayTitle(
  thread: { id: string; title?: string | null },
  fallback = "New thread",
): string {
  const trimmed = (thread.title ?? "").trim();
  if (isDefaultThreadTitle(trimmed, thread.id)) return fallback;
  return trimmed;
}

// Session modes (policy contract §6, ruled 2026-08-30): strictly nested
// free sets, unmanaged ⊃ standard ⊃ managed; standard is the default. The
// thread's access selector (Task 9.5): a change PATCHes the thread and
// applies to the NEXT turn — a running turn holds its snapshot.
export const SESSION_MODES = [
  {
    value: "standard",
    label: "standard",
    displayLabel: "Standard",
    hint: "asks before editing files",
  },
  {
    value: "unmanaged",
    label: "unmanaged",
    displayLabel: "Unmanaged",
    hint: "runs unattended; git push still asks; credential paths stay denied",
  },
  {
    value: "managed",
    label: "managed",
    displayLabel: "Managed",
    hint: "asks before file edits, builds, and tests; read-only is free",
  },
];

export function formatSessionModeSummary(access: string): {
  label: string;
  hint: string;
} {
  const found = SESSION_MODES.find((m) => m.value === access);
  if (found) {
    return { label: found.displayLabel, hint: found.hint };
  }
  return { label: access, hint: "" };
}

// Workbench-internal branches (wb/…) are machine bookkeeping; the operator
// reads them in plain English ("Isolated worktree · based on <base>"). Custom
// branches show as themselves.
export function worktreeBranchLabel(
  branch: string | null | undefined,
  baseBranch: string | null | undefined,
): string | null {
  if (!branch) return null;
  if (baseBranch && branch === baseBranch) return null;
  return branch.startsWith("wb/")
    ? `Isolated worktree · based on ${baseBranch || "main"}`
    : branch;
}

export function harnessName(id: string | null | undefined, list: HarnessInfo[] | null): string {
  const key = id && id !== "" ? id : "native";
  return list?.find((h) => h.id === key)?.name ?? key;
}

// Wave 3.6 — the honest model label for a thread with no explicit
// model_override. An external CLI harness (codex-cli, claude-code, …) runs
// on whatever model its own CLI is configured with; the UI must NOT claim
// the native server's default model (e.g. HIRDFORGE_WORKBENCH_MODEL's
// "swarm1") — that misleads operators into thinking their CLI thread runs
// on a local model. Returns "<Harness> default" (e.g. "Codex CLI default"),
// or "CLI default" when the harness id has no display name.
export function harnessDefaultModelLabel(
  harnessId: string | null | undefined,
  list: HarnessInfo[] | null | undefined,
): string {
  const id = harnessId && harnessId !== "" ? harnessId : "";
  if (id === "" || id === "native") return "server default";
  const name = harnessName(id, list ?? null);
  return name === id || name === "" ? "CLI default" : `${name} default`;
}

export interface RefreshSelectionInput {
  projects: Project[];
  previousThreads: Record<string, Thread[]>;
  fetchedThreads: Record<string, Thread[]>;
  failedProjectIds: ReadonlySet<string>;
  pinned: { projectId: string; threadId: string | null } | null;
  persistedProjectId: string | null;
  persistedThreadId: string | null;
  restoreFn: (
    savedPid: string | null,
    savedTid: string | null,
    liveProjectIds: string[],
    threadsByProject: Record<string, Thread[]>,
  ) => { projectId: string | null; threadId: string | null };
}

export interface RefreshSelectionResult {
  mergedThreads: Record<string, Thread[]>;
  selectedProject: string | null;
  selectedThread: string | null;
  usedPin: boolean;
}

/**
 * Merge newly fetched per-project thread lists with already-known local threads
 * for any project whose `listThreads()` call failed (or was superseded), then
 * resolve sticky selection so a partial refresh failure never drops a newly
 * created/pinned thread or snaps focus to an older project.
 */
export function resolveRefreshedSelection(
  input: RefreshSelectionInput,
): RefreshSelectionResult {
  const mergedThreads: Record<string, Thread[]> = { ...input.fetchedThreads };
  for (const p of input.projects) {
    if (
      !(p.id in mergedThreads) &&
      (input.failedProjectIds.has(p.id) || p.id in input.previousThreads)
    ) {
      const existing = input.previousThreads[p.id];
      if (existing !== undefined) {
        mergedThreads[p.id] = existing;
      }
    }
  }

  const liveProjectIds = input.projects.map((p) => p.id);
  const hasProject = (pid: string): boolean => liveProjectIds.includes(pid);

  if (input.pinned !== null && hasProject(input.pinned.projectId)) {
    if (input.pinned.threadId === null) {
      return {
        mergedThreads,
        selectedProject: input.pinned.projectId,
        selectedThread: null,
        usedPin: true,
      };
    }
    const pinList = mergedThreads[input.pinned.projectId];
    const pinThread =
      pinList?.find((t) => t.id === input.pinned!.threadId) ?? null;
    if (
      pinThread &&
      pinThread.kind !== "tomte" &&
      pinThread.kind !== "chat"
    ) {
      return {
        mergedThreads,
        selectedProject: input.pinned.projectId,
        selectedThread: pinThread.id,
        usedPin: true,
      };
    }
  }

  const restored = input.restoreFn(
    input.persistedProjectId,
    input.persistedThreadId,
    liveProjectIds,
    mergedThreads,
  );
  return {
    mergedThreads,
    selectedProject:
      restored.projectId !== null
        ? restored.projectId
        : input.projects.length > 0
          ? input.projects[0].id
          : null,
    selectedThread: restored.threadId,
    usedPin: false,
  };
}

// Harnesses that route through Workbench's inference endpoint keep the local
// roster: native always, plus any ACP harness whose manifest declares a
// non-empty model_prefix. Prefer the server-derived `uses_endpoint` boolean
// from GET /api/v1/harnesses whenever present; fall back to the legacy ID set
// only when `uses_endpoint` is undefined (older servers or bare-ID callers).
// Mirrors cmd/workbench-server/harnesses.go (*Server).harnessUsesEndpoint.
const WORKBENCH_ENDPOINT_HARNESSES = new Set(["native", "opencode"]);

export function harnessUsesEndpoint(
  harnessOrId: string | HarnessInfo | null | undefined,
  harnesses?: HarnessInfo[] | null,
): boolean {
  if (harnessOrId && typeof harnessOrId === "object") {
    if (typeof harnessOrId.uses_endpoint === "boolean") {
      return harnessOrId.uses_endpoint;
    }
    const key = harnessOrId.id.trim() || "native";
    return WORKBENCH_ENDPOINT_HARNESSES.has(key);
  }
  const key =
    harnessOrId && harnessOrId.trim() !== "" ? harnessOrId.trim() : "native";
  const match = harnesses?.find((h) => h.id === key);
  if (match && typeof match.uses_endpoint === "boolean") {
    return match.uses_endpoint;
  }
  return WORKBENCH_ENDPOINT_HARNESSES.has(key);
}

// Shared, TTL-cached, inflight-deduped fetcher for GET /api/v1/harnesses/{id}/models.
// Errors are never cached so a transient probe failure recovers on the next
// switch or retry.
const harnessModelsInflight = new Map<string, Promise<HarnessModel[]>>();

export function getCachedHarnessModels(harnessId: string): HarnessModel[] | null {
  if (!harnessId || harnessId === "native") return null;
  if (!harnessModelsCache.getFresh(harnessId)) return null;
  const hit = harnessModelsCache.get(harnessId);
  return Array.isArray(hit) ? (hit as HarnessModel[]) : null;
}

export function fetchHarnessModels(harnessId: string): Promise<HarnessModel[]> {
  if (!harnessId || harnessId === "native") {
    return Promise.resolve([]);
  }
  const cached = getCachedHarnessModels(harnessId);
  if (cached !== null) {
    return Promise.resolve(cached);
  }
  const existing = harnessModelsInflight.get(harnessId);
  if (existing !== undefined) {
    return existing;
  }
  const req = api
    .harnessModels(harnessId)
    .then((list) => {
      const normalized = Array.isArray(list) ? list : [];
      harnessModelsCache.set(harnessId, normalized);
      return normalized;
    })
    .finally(() => {
      harnessModelsInflight.delete(harnessId);
    });
  harnessModelsInflight.set(harnessId, req);
  return req;
}
