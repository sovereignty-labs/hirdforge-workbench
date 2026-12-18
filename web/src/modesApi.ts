// Four-Modes (Projects / Chat / Design / Tomte) REST client.
// Follows the same-origin / desktop-bridge Bearer token and ApiError conventions as api.ts.

import {
  ApiError,
  type SecretRequest,
  type Thread,
  type UserQuestion,
  type VisualArtifact,
  type WorkspaceStrategy,
} from "./api";
import type { TomteMood } from "./tomte";

export type ThreadKind = "project" | "chat" | "design" | "tomte" | "scheduled";

export interface ChatThread extends Thread {
  kind?: ThreadKind;
  source_thread_id?: string | null;
  pinned?: boolean;
}

export interface CreateChatRequest {
  title?: string;
  harness_id?: string;
  endpoint_id?: string;
  model_override?: string;
  effort?: string;
  access_mode?: string;
}

export interface PromoteThreadRequest {
  project_id?: string;
  project_path?: string;
  project_name?: string;
  create_project?: boolean;
  title?: string;
  brief?: string;
  branch?: string;
  workspace_strategy?: WorkspaceStrategy;
  start_turn?: boolean;
}

export interface PromoteThreadResponse {
  source_thread_id: string;
  target_thread_id: string;
  target_project_id: string;
  target_project_name: string;
  target_title: string;
  branch: string;
  brief: string;
  url_hash: string;
  thread: Thread;
}

export type TomteAutonomy = "ask_first" | "chores" | "trusted";
export type TomteServerMood =
  | "asleep"
  | "working"
  | "done"
  | "needs_you"
  | "unwell";

export interface TomteActiveLoop {
  id: string;
  status: string;
  iteration: number;
  max_iterations: number;
  preset?: string;
}

export interface TomteJournalEntry {
  id: string;
  kind: "loop" | "turn" | "schedule" | "escalation";
  title: string;
  status: string;
  evidence_chip: string;
  exit_code?: number | null;
  created_at: string;
  finished_at?: string | null;
  summary?: string;
  origin?: "operator" | "round" | "pr_wake" | "subagent_wake" | "loop";
}

export interface TomteRecord {
  id: string;
  name: string;
  role: string;
  soul_md: string;
  project_ids: string[];
  harness: string;
  endpoint_id?: string | null;
  model: string;
  // Live voice ID for TTS (server v25). Empty string = server default voice.
  voice?: string;
  autonomy_level: TomteAutonomy;
  schedule_id?: string | null;
  schedule_summary?: string | null;
  loop_preset: string;
  thread_id: string;
  paused: boolean;
  mood: TomteServerMood;
  evidence_chip: string;
  pending_holds: number;
  pending_questions: number;
  active_loop?: TomteActiveLoop | null;
  last_run_at?: string | null;
  created_at: string;
  updated_at: string;
}

export interface TomteDetailResponse {
  tomte: TomteRecord;
  held: unknown[];
  questions: UserQuestion[];
  journal: TomteJournalEntry[];
  // P14 (D43): metadata-only secret handoff requests for the Tomte's thread
  // (backend #215; always an array, may be [] on older payloads).
  secret_requests?: SecretRequest[];
}

export interface TomteScheduleInput {
  type: "interval" | "fixed_time";
  every_ms?: number;
  time_of_day?: string;
  times_of_day?: string[];
  weekdays?: number[];
  enabled?: boolean;
}

export interface CreateTomteRequest {
  name: string;
  role: string;
  soul_md: string;
  project_ids?: string[];
  harness?: string;
  endpoint_id?: string | null;
  model?: string;
  voice?: string;
  autonomy_level?: TomteAutonomy;
  loop_preset?: string;
  paused?: boolean;
  schedule?: TomteScheduleInput | null;
}

export interface UpdateTomteRequest {
  name?: string;
  role?: string;
  soul_md?: string;
  project_ids?: string[];
  harness?: string;
  endpoint_id?: string | null;
  model?: string;
  voice?: string;
  autonomy_level?: TomteAutonomy;
  loop_preset?: string;
  paused?: boolean;
  schedule?: TomteScheduleInput | null;
}

export interface EscalateTomteRequest {
  project_id?: string;
  title?: string;
  note?: string;
}

export interface EscalateTomteResponse {
  thread: Thread;
  project_id: string;
  url_hash: string;
}

export function serverMoodToTomteMood(m: TomteServerMood): TomteMood {
  if (m === "needs_you") return "needs";
  return m;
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

async function req<T>(path: string, init?: RequestInit): Promise<T> {
  const headers: Record<string, string> = {
    "Content-Type": "application/json",
    ...((init?.headers as Record<string, string>) ?? {}),
  };
  const token = await desktopToken();
  if (token) {
    headers["Authorization"] = "Bearer " + token;
  }
  const resp = await fetch(path, {
    credentials: "same-origin",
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

function asArray<T>(raw: unknown, wrapperKey?: string): T[] {
  if (Array.isArray(raw)) return raw as T[];
  if (raw && typeof raw === "object" && wrapperKey) {
    const nested = (raw as Record<string, unknown>)[wrapperKey];
    if (Array.isArray(nested)) return nested as T[];
  }
  return [];
}

function normalizeTomteRecord(raw: TomteRecord): TomteRecord {
  if (!raw || typeof raw !== "object") return raw;
  return {
    ...raw,
    project_ids: Array.isArray(raw.project_ids) ? raw.project_ids : [],
  };
}

export const modesApi = {
  listChats: async (): Promise<ChatThread[]> => {
    const raw = await req<unknown>("/api/v1/chats");
    return asArray<ChatThread>(raw, "chats");
  },

  createChat: (body: CreateChatRequest = {}): Promise<ChatThread> =>
    req<ChatThread>("/api/v1/chats", {
      method: "POST",
      body: JSON.stringify(body),
    }),

  pinThread: (threadId: string, pinned: boolean): Promise<ChatThread> =>
    req<ChatThread>(`/api/v1/threads/${encodeURIComponent(threadId)}`, {
      method: "PATCH",
      body: JSON.stringify({ pinned }),
    }),

  promoteThread: (
    threadId: string,
    body: PromoteThreadRequest,
  ): Promise<PromoteThreadResponse> =>
    req<PromoteThreadResponse>(
      `/api/v1/threads/${encodeURIComponent(threadId)}/promote`,
      {
        method: "POST",
        body: JSON.stringify(body),
      },
    ),

  listProjectArtifacts: async (
    projectId: string,
  ): Promise<VisualArtifact[]> => {
    const raw = await req<unknown>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/artifacts`,
    );
    return asArray<VisualArtifact>(raw, "artifacts");
  },

  listTomtes: async (): Promise<TomteRecord[]> => {
    const raw = await req<unknown>("/api/v1/tomtes");
    return asArray<TomteRecord>(raw, "tomtes").map(normalizeTomteRecord);
  },

  getTomte: async (id: string): Promise<TomteDetailResponse> => {
    const raw = await req<unknown>(
      `/api/v1/tomtes/${encodeURIComponent(id)}`,
    );
    const obj =
      raw && typeof raw === "object" && !Array.isArray(raw)
        ? (raw as Partial<TomteDetailResponse>)
        : {};
    return {
      tomte: normalizeTomteRecord(obj.tomte as TomteRecord),
      held: Array.isArray(obj.held) ? obj.held : [],
      questions: Array.isArray(obj.questions) ? obj.questions : [],
      journal: Array.isArray(obj.journal) ? obj.journal : [],
    };
  },

  createTomte: async (body: CreateTomteRequest): Promise<TomteRecord> => {
    const raw = await req<TomteRecord>("/api/v1/tomtes", {
      method: "POST",
      body: JSON.stringify(body),
    });
    return normalizeTomteRecord(raw);
  },

  updateTomte: async (
    id: string,
    body: UpdateTomteRequest,
  ): Promise<TomteRecord> => {
    const raw = await req<TomteRecord>(
      `/api/v1/tomtes/${encodeURIComponent(id)}`,
      {
        method: "PATCH",
        body: JSON.stringify(body),
      },
    );
    return normalizeTomteRecord(raw);
  },

  deleteTomte: async (id: string): Promise<void> => {
    await req<void>(`/api/v1/tomtes/${encodeURIComponent(id)}`, {
      method: "DELETE",
    });
  },

  pauseTomte: async (id: string): Promise<TomteRecord> => {
    const raw = await req<TomteRecord>(
      `/api/v1/tomtes/${encodeURIComponent(id)}/pause`,
      {
        method: "POST",
      },
    );
    return normalizeTomteRecord(raw);
  },

  wakeTomte: async (id: string): Promise<TomteRecord> => {
    const raw = await req<TomteRecord>(
      `/api/v1/tomtes/${encodeURIComponent(id)}/wake`,
      {
        method: "POST",
      },
    );
    return normalizeTomteRecord(raw);
  },

  runTomteNow: async (
    id: string,
    prompt?: string,
  ): Promise<{ tomte: TomteRecord; run_id?: string; session_id?: string }> => {
    const raw = await req<{
      tomte: TomteRecord;
      run_id?: string;
      session_id?: string;
    }>(`/api/v1/tomtes/${encodeURIComponent(id)}/run`, {
      method: "POST",
      body: JSON.stringify(prompt !== undefined ? { prompt } : {}),
    });
    return {
      ...raw,
      tomte: normalizeTomteRecord(raw.tomte),
    };
  },

  escalateTomte: (
    id: string,
    body: EscalateTomteRequest,
  ): Promise<EscalateTomteResponse> =>
    req<EscalateTomteResponse>(
      `/api/v1/tomtes/${encodeURIComponent(id)}/escalate`,
      {
        method: "POST",
        body: JSON.stringify(body),
      },
    ),
};
