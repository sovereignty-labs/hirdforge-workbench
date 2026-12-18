// API client for the persistent fleet lane capacity readout
// (GET /api/v1/lanes/capacity). Wave 1 / Lane 3 of the lane capacity panel.
//
// Auth pattern copied from ./api.ts `req()`: same-origin GET with no
// credentials in a plain browser; when the desktop shell's bridge is present
// (remote mode) the active profile's token rides along as an Authorization
// Bearer header. A 401 clears the shared cached token so the next poll
// re-asks the shell (a rotated profile token takes effect immediately).

/** One active session occupying a slot on a lane. */
export interface LaneOccupant {
  thread_id: string;
  title: string;
  kind: "tomte" | "project" | "scratch" | string;
  tomte_id?: string;
  tomte_name?: string;
  session_id: string;
  model: string;
}

/** Capacity + occupancy for a single inference lane. */
export interface LaneCapacityEntry {
  id: string;
  host: string;
  card: string;
  max_slots: number;
  used_slots: number;
  free_slots: number;
  overbooked: boolean;
  state: "up" | "disabled" | "down" | string;
  window_per_slot?: number;
  occupants: LaneOccupant[];
}

/** Wire payload of GET /api/v1/lanes/capacity. */
export interface LaneCapacityResponse {
  lanes: LaneCapacityEntry[];
  total_used: number;
  total_max: number;
  updated_at: string;
}

// The desktop shell's bridge type is declared globally by ./api.ts
// (interface Window { workbenchDesktop?: ... }), so this module reads the
// same window property without re-declaring it.
//
// Audit #2 P1: this module used to carry its OWN copy of desktopToken().
// Two caches meant a 401 from either consumer left the other holding a
// revoked token for up to 5s, and both round-tripped IPC on cold polls.
// Both consumers now ride the SINGLE cached desktopToken() + shared
// clearDesktopTokenCache() exported by ./api.ts.
import { ApiError, clearDesktopTokenCache, desktopToken, isAbortError } from "./api";

/** Fetch the current fleet lane capacity snapshot. */
export async function fetchLaneCapacity(
  signal?: AbortSignal,
): Promise<LaneCapacityResponse> {
  const headers: Record<string, string> = {};
  // Remote mode: the bridge yields the active profile's token; send it as
  // the Authorization header. No bridge (local same-origin) → no header.
  const token = await desktopToken();
  if (token) {
    headers["Authorization"] = "Bearer " + token;
  }
  let resp: Response;
  try {
    resp = await fetch("/api/v1/lanes/capacity", { headers, signal });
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
  return body as LaneCapacityResponse;
}