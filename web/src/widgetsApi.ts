// Typed REST client for custom shareable rail widgets (/api/v1/widgets*)
// and extended fleet telemetry types for GET /api/v1/lanes/capacity (Track U1).
//
// Auth + CSRF pattern mirrors ./api.ts: same-origin fetch, shared desktopToken()
// cache (clearing on 401), and X-CSRF-Token double-submit on state-changing calls.

import { ApiError, clearDesktopTokenCache, desktopToken, isAbortError } from "./api";
import {
  fetchLaneCapacity,
  type LaneCapacityEntry,
  type LaneCapacityResponse,
  type LaneOccupant,
} from "./laneCapacityApi";

// -----------------------------------------------------------------------------
// Extended Fleet / Sub-Lane Telemetry Types (Track U1 contract)
// -----------------------------------------------------------------------------

export interface SubLaneOccupant {
  thread_id: string;
  title: string;
  kind: "tomte" | "project" | "scratch" | "chat" | string;
  tomte_id?: string;
  tomte_name?: string;
  session_id?: string;
  model?: string;
}

export interface SubLaneTelemetry {
  slot: number;
  state: "decode" | "prefill" | "idle" | "busy" | "down" | string;
  held_tokens: number;
  window_tokens: number;
  tok_s?: number;
  occupant?: SubLaneOccupant | null;
}

export interface LaneTelemetry {
  reachable: boolean;
  engine_kind?: string;
  model?: string;
  live_state?: "decode" | "prefill" | "idle" | "down" | string;
  tok_s?: number;
  tok_s_mean?: number;
  last_tok_s?: number;
  prefill_tok_s?: number;
  tok_s_history?: number[];
  kv_reuse_pct?: number;
  mtp_accept_pct?: number;
  gpu_util_pct?: number;
  gpu_mem_used_mib?: number;
  gpu_mem_total_mib?: number;
  gpu_temp_c?: number;
  gpu_power_w?: number;
  gpu_power_limit_w?: number;
  queued?: number;
  sublanes?: SubLaneTelemetry[];
}

export interface LaneCapacityEntryWithTelemetry extends LaneCapacityEntry {
  telemetry?: LaneTelemetry | null;
}

export interface LanesCapacityResponse extends Omit<LaneCapacityResponse, "lanes"> {
  fleet_tok_s?: number;
  lanes: LaneCapacityEntryWithTelemetry[];
}

export type { LaneCapacityEntry, LaneCapacityResponse, LaneOccupant };

/** Fetch the current fleet lane capacity + optional live hardware/sub-lane telemetry. */
export async function fetchLanesCapacity(
  signal?: AbortSignal,
): Promise<LanesCapacityResponse> {
  const data = await fetchLaneCapacity(signal);
  return data as LanesCapacityResponse;
}

// -----------------------------------------------------------------------------
// Custom Shareable Widgets Types & REST Client
// -----------------------------------------------------------------------------

export const WIDGET_SUBSCRIPTION_TOPICS = [
  "lanes",
  "active_threads",
  "prs",
  "voice",
  "schedules",
] as const;

export type WidgetSubscriptionTopic =
  | (typeof WIDGET_SUBSCRIPTION_TOPICS)[number]
  | (string & {});

export interface RailWidget {
  id: string;
  name: string;
  description: string;
  author?: string;
  version?: string;
  icon?: string;
  enabled: boolean;
  position: number;
  height_px: number;
  subscriptions: WidgetSubscriptionTopic[];
  html: string;
  created_at?: string;
  updated_at?: string;
}

export interface CreateRailWidgetRequest {
  name: string;
  description: string;
  author?: string;
  version?: string;
  icon?: string;
  height_px: number;
  subscriptions: WidgetSubscriptionTopic[];
  html: string;
  enabled?: boolean;
  position?: number;
}

export type UpdateRailWidgetRequest = Partial<{
  name: string;
  description: string;
  author: string;
  version: string;
  icon: string;
  enabled: boolean;
  position: number;
  height_px: number;
  subscriptions: WidgetSubscriptionTopic[];
  html: string;
}>;

export interface ExportedWidgetBundle {
  schema_version: number;
  schema?: string;
  name: string;
  description: string;
  author?: string;
  version?: string;
  icon?: string;
  height_px: number;
  subscriptions: WidgetSubscriptionTopic[];
  html: string;
}

export const MIN_WIDGET_HEIGHT_PX = 80;
export const MAX_WIDGET_HEIGHT_PX = 420;
export const DEFAULT_WIDGET_HEIGHT_PX = 180;

/** Clamp a custom widget's height to the bounded rail limits [80..420]. */
export function clampWidgetHeight(px: unknown): number {
  const n = typeof px === "number" ? px : Number(px);
  if (!Number.isFinite(n)) return DEFAULT_WIDGET_HEIGHT_PX;
  return Math.max(
    MIN_WIDGET_HEIGHT_PX,
    Math.min(MAX_WIDGET_HEIGHT_PX, Math.round(n)),
  );
}

/**
 * Parse and validate a `.wb-widget.json` payload before importing or saving.
 * Throws an Error with a clear message if required fields are missing.
 */
export function parseWidgetImportBundle(raw: string): ExportedWidgetBundle {
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch (err) {
    throw new Error(
      `Invalid widget JSON: ${err instanceof Error ? err.message : String(err)}`,
    );
  }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
    throw new Error("Widget bundle must be a JSON object.");
  }
  const obj = parsed as Record<string, unknown>;
  const name = typeof obj.name === "string" ? obj.name.trim() : "";
  const html = typeof obj.html === "string" ? obj.html : "";
  if (!name) {
    throw new Error("Widget bundle requires a non-empty 'name'.");
  }
  if (!html.trim()) {
    throw new Error("Widget bundle requires non-empty 'html'.");
  }
  const description =
    typeof obj.description === "string" ? obj.description.trim() : "";
  const subscriptions = Array.isArray(obj.subscriptions)
    ? obj.subscriptions.filter(
        (s): s is string => typeof s === "string" && s.trim().length > 0,
      )
    : [];
  const schemaVersion =
    typeof obj.schema_version === "number" && Number.isInteger(obj.schema_version)
      ? obj.schema_version
      : 1;
  return {
    schema_version: schemaVersion,
    name,
    description,
    author: typeof obj.author === "string" ? obj.author.trim() : undefined,
    version: typeof obj.version === "string" ? obj.version.trim() : undefined,
    icon: typeof obj.icon === "string" ? obj.icon.trim() : undefined,
    height_px: clampWidgetHeight(obj.height_px),
    subscriptions,
    html,
  };
}

function readCsrfCookie(): string | undefined {
  if (typeof document === "undefined") return undefined;
  return document.cookie
    .split(";")
    .map((c) => c.trim())
    .find((c) => c.startsWith("wb_mcsrf="))
    ?.slice("wb_mcsrf=".length);
}

async function req<T>(
  path: string,
  init?: RequestInit & { signal?: AbortSignal },
): Promise<T> {
  const headers: Record<string, string> = {
    "Content-Type": "application/json",
    ...((init?.headers as Record<string, string>) ?? {}),
  };
  const method = (init?.method ?? "GET").toUpperCase();
  if (
    method !== "GET" &&
    method !== "HEAD" &&
    method !== "OPTIONS" &&
    !headers["X-CSRF-Token"]
  ) {
    const csrf = readCsrfCookie();
    if (csrf) {
      headers["X-CSRF-Token"] = csrf;
    }
  }
  const token = await desktopToken();
  if (token) {
    headers["Authorization"] = "Bearer " + token;
  }
  let resp: Response;
  try {
    resp = await fetch(path, {
      credentials: "same-origin",
      ...init,
      headers,
    });
  } catch (err) {
    if (isAbortError(err)) throw err;
    throw new ApiError("internal", err instanceof Error ? err.message : String(err));
  }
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
    if (resp.status === 401) clearDesktopTokenCache();
    const be = body as { error?: string; code?: string } | null;
    throw new ApiError(
      be?.code ?? "internal",
      be?.error ?? `HTTP ${resp.status}`,
    );
  }
  return body as T;
}

export const widgetsApi = {
  listWidgets: (signal?: AbortSignal): Promise<{ widgets: RailWidget[] }> =>
    req("/api/v1/widgets", { signal }),

  createWidget: (body: CreateRailWidgetRequest): Promise<RailWidget> =>
    req("/api/v1/widgets", {
      method: "POST",
      body: JSON.stringify({
        ...body,
        height_px: clampWidgetHeight(body.height_px),
      }),
    }),

  updateWidget: (
    id: string,
    patch: UpdateRailWidgetRequest,
  ): Promise<RailWidget> =>
    req(`/api/v1/widgets/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify({
        ...patch,
        ...(patch.height_px !== undefined
          ? { height_px: clampWidgetHeight(patch.height_px) }
          : {}),
      }),
    }),

  deleteWidget: (id: string): Promise<void> =>
    req(`/api/v1/widgets/${encodeURIComponent(id)}`, {
      method: "DELETE",
    }),

  importWidget: (bundle: ExportedWidgetBundle | Record<string, unknown>): Promise<RailWidget> =>
    req("/api/v1/widgets/import", {
      method: "POST",
      body: JSON.stringify(bundle),
    }),

  exportWidget: (id: string, signal?: AbortSignal): Promise<ExportedWidgetBundle> =>
    req(`/api/v1/widgets/${encodeURIComponent(id)}/export`, { signal }),
};
