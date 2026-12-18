// Phase 3 Bounded Loops & Event Automations REST client.
// Follows the same-origin / desktop-bridge Bearer token and ApiError conventions as api.ts.

import { ApiError } from "./api";

export type LoopKind =
  "verify-until-green" | "implement-review-fix" | "queue-drain";

export type LoopStatus =
  "pending" | "running" | "completed" | "exhausted" | "failed" | "cancelled";

export interface LoopIteration {
  id: number;
  loop_id: string;
  iteration: number;
  phase: string;
  passed: boolean;
  summary: string;
  error: string;
  started_at: string;
  finished_at: string;
}

export interface LoopRun {
  id: string;
  thread_id: string;
  kind: LoopKind;
  status: LoopStatus;
  goal: string;
  verify_command: string;
  review_harness?: string;
  review_model?: string;
  max_iterations: number;
  current_iteration: number;
  max_wall_clock_sec: number;
  reason: string;
  created_at: string;
  started_at?: string | null;
  finished_at?: string | null;
  iterations?: LoopIteration[];
}

export interface StartLoopRequest {
  kind: LoopKind;
  goal?: string;
  verify_command?: string;
  review_prompt?: string;
  review_harness?: string;
  review_model?: string;
  max_iterations?: number;
  max_wall_clock_sec?: number;
  stop_on_error?: boolean;
}

export type AutomationTrigger =
  | "turn.ended"
  | "pr.check_failed"
  | "pr.checks_green"
  | "decision.held"
  | "loop.completed"
  | "loop.failed"
  | "loop.exhausted"
  | "session.stopped";

export type AutomationActionKind =
  "enqueue_message" | "start_loop" | "webhook_notify";

export interface AutomationRuleFilter {
  state?: string;
  branch_glob?: string;
  contains?: string;
  min_exit_code?: number;
}

export interface AutomationRule {
  id: string;
  project_id?: string;
  name: string;
  enabled: boolean;
  trigger_event: AutomationTrigger;
  filter: AutomationRuleFilter;
  action_kind: AutomationActionKind;
  action_config: Record<string, unknown>;
  cooldown_seconds: number;
  max_fires_per_hour: number;
  created_at?: string;
  updated_at?: string;
}

export interface AutomationRun {
  id: string;
  rule_id: string;
  thread_id: string;
  event_kind: string;
  outcome: string;
  error?: string;
  duration_ms: number;
  created_at: string;
}

async function desktopToken(): Promise<string | null> {
  const bridge = window.workbenchDesktop;
  if (!bridge || typeof bridge.getToken !== "function") return null;
  try {
    return await bridge.getToken();
  } catch {
    return null;
  }
}

async function req<T>(
  path: string,
  init?: RequestInit & { signal?: AbortSignal },
): Promise<T> {
  const headers: Record<string, string> = {
    "Content-Type": "application/json",
    ...((init?.headers as Record<string, string>) ?? {}),
  };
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
    const be = body as { error?: string; code?: string } | null;
    throw new ApiError(
      be?.code ?? "internal",
      be?.error ?? `HTTP ${resp.status}`,
    );
  }
  return body as T;
}

export const loopsApi = {
  listThreadLoops: (
    threadId: string,
    includeIterations = false,
    opts?: { signal?: AbortSignal },
  ): Promise<{ loops: LoopRun[]; active_loop_id: string }> =>
    req(
      `/api/v1/threads/${encodeURIComponent(threadId)}/loops${
        includeIterations ? "?include_iterations=true" : ""
      }`,
      { signal: opts?.signal },
    ),

  startThreadLoop: (
    threadId: string,
    body: StartLoopRequest,
  ): Promise<LoopRun> =>
    req(`/api/v1/threads/${encodeURIComponent(threadId)}/loops`, {
      method: "POST",
      body: JSON.stringify(body),
    }),

  getLoopRun: (
    loopId: string,
  ): Promise<{ loop: LoopRun; iterations: LoopIteration[] }> =>
    req(`/api/v1/loops/${encodeURIComponent(loopId)}`),

  cancelLoopRun: (loopId: string): Promise<{ loop: LoopRun }> =>
    req(`/api/v1/loops/${encodeURIComponent(loopId)}/cancel`, {
      method: "POST",
    }),

  listAutomations: (projectId?: string): Promise<{ rules: AutomationRule[] }> =>
    req(
      `/api/v1/automations${
        projectId ? `?project_id=${encodeURIComponent(projectId)}` : ""
      }`,
    ),

  createAutomation: (
    body: Omit<AutomationRule, "id" | "created_at" | "updated_at">,
  ): Promise<AutomationRule> =>
    req("/api/v1/automations", {
      method: "POST",
      body: JSON.stringify(body),
    }),

  updateAutomation: (
    ruleId: string,
    patch: Partial<AutomationRule>,
  ): Promise<AutomationRule> =>
    req(`/api/v1/automations/${encodeURIComponent(ruleId)}`, {
      method: "PATCH",
      body: JSON.stringify(patch),
    }),

  deleteAutomation: (ruleId: string): Promise<void> =>
    req(`/api/v1/automations/${encodeURIComponent(ruleId)}`, {
      method: "DELETE",
    }),

  listAutomationRuns: (
    ruleId: string,
    limit = 25,
  ): Promise<{ runs: AutomationRun[] }> =>
    req(
      `/api/v1/automations/${encodeURIComponent(ruleId)}/runs?limit=${limit}`,
    ),

  testAutomation: (
    ruleId: string,
    body: {
      thread_id?: string;
      project_id?: string;
      payload?: Record<string, unknown>;
      execute?: boolean;
    },
  ): Promise<{
    matched: boolean;
    rendered_prompt?: string;
    executed: boolean;
    runs?: AutomationRun[];
  }> =>
    req(`/api/v1/automations/${encodeURIComponent(ruleId)}/test`, {
      method: "POST",
      body: JSON.stringify(body),
    }),
};
