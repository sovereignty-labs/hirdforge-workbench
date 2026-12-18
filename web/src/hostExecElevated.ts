import type { ElevatedRunAs } from "./api";
import type { HostExecElevatedState, HostExecElevatedStatus, ToolLine } from "./liveState";

export const DEFAULT_HOST_EXEC_TIMEOUT_MS = 120000;

export const ELEVATED_NOTICE_TEXT =
  "Nothing runs until you confirm with your security key on the ops console. Screens on this card are typo guards, not a guarantee.";

/** Resolve the elevated target identity ("kit" default, or "root"). */
export function resolveElevatedRunAs(args: Record<string, unknown> | undefined): ElevatedRunAs {
  const raw = args?.runAs ?? args?.run_as;
  return raw === "root" ? "root" : "kit";
}

/** Resolve timeoutMs / timeout_ms from args with the 120000ms default. */
export function resolveElevatedTimeoutMs(args: Record<string, unknown> | undefined): number {
  const raw = args?.timeoutMs ?? args?.timeout_ms;
  if (typeof raw === "number" && Number.isFinite(raw) && raw > 0) {
    return raw;
  }
  if (typeof raw === "string" && raw.trim() !== "") {
    const parsed = Number(raw);
    if (Number.isFinite(parsed) && parsed > 0) {
      return parsed;
    }
  }
  return DEFAULT_HOST_EXEC_TIMEOUT_MS;
}

/** Format a millisecond timeout as a compact seconds label (e.g. "120s"). */
export function formatElevatedTimeout(timeoutMs: number): string {
  const sec = timeoutMs / 1000;
  return Number.isInteger(sec) ? `${sec}s` : `${Number(sec.toFixed(1))}s`;
}

/** Open the separate-origin ops console confirmation URL in a safe new tab/window. */
export function openOpsConsole(confirmUrl: string): void {
  const trimmed = confirmUrl.trim();
  if (trimmed === "" || /^\s*(javascript|data|vbscript):/i.test(trimmed)) {
    return;
  }
  if (typeof window !== "undefined" && typeof window.open === "function") {
    window.open(trimmed, "_blank", "noopener,noreferrer");
  }
}

/**
 * The terminal event kinds the server emits (cmd/workbench-server/
 * host_exec_elevated.go; contract §4.4). Note the contract spells the
 * unavailable event with an underscore: `host_exec.elevated_unavailable`.
 */
export const HOST_EXEC_ELEVATED_UNAVAILABLE = "host_exec.elevated_unavailable";

const TERMINAL_EVENT_MAP: Record<string, Exclude<HostExecElevatedStatus, "awaiting_confirmation" | "completed">> = {
  "host_exec.elevated.rejected": "rejected",
  "host_exec.elevated.expired": "expired",
  "host_exec.elevated.cancelled": "cancelled",
  "host_exec.elevated.refused": "refused",
  "host_exec.elevated.failed": "failed",
  [HOST_EXEC_ELEVATED_UNAVAILABLE]: "unavailable",
};

/** Every event kind applyHostExecEvent handles (App.tsx routes these). */
export function isHostExecEventKind(kind: string): boolean {
  return (
    kind === "host_exec.completed" ||
    kind === "host_exec.elevated.awaiting_confirmation" ||
    kind in TERMINAL_EVENT_MAP
  );
}

function asRecord(value: unknown): Record<string, unknown> {
  return value !== null && typeof value === "object" && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : {};
}

function optString(p: Record<string, unknown>, key: string): string | undefined {
  const v = p[key];
  return typeof v === "string" && v.trim() !== "" ? v : undefined;
}

function optNumber(p: Record<string, unknown>, key: string): number | undefined {
  const v = p[key];
  return typeof v === "number" && Number.isFinite(v) ? v : undefined;
}

function findTargetHostExecIndex(
  tools: ToolLine[],
  callId: string | undefined,
  opsdRequestId: string | undefined,
  allowClosedFallback: boolean,
): number {
  if (callId !== undefined) {
    for (let i = tools.length - 1; i >= 0; i -= 1) {
      if (tools[i].call_id === callId) return i;
    }
  }
  if (opsdRequestId !== undefined) {
    for (let i = tools.length - 1; i >= 0; i -= 1) {
      if (tools[i].elevated?.opsd_request_id === opsdRequestId) return i;
    }
  }
  for (let i = tools.length - 1; i >= 0; i -= 1) {
    const t = tools[i];
    if (t.tool === "host_exec" && t.end === undefined && t.denied === undefined) {
      return i;
    }
  }
  if (allowClosedFallback) {
    for (let i = tools.length - 1; i >= 0; i -= 1) {
      if (tools[i].tool === "host_exec" && tools[i].elevated?.status === "awaiting_confirmation") {
        return i;
      }
    }
    for (let i = tools.length - 1; i >= 0; i -= 1) {
      if (tools[i].tool === "host_exec") return i;
    }
  }
  return -1;
}

function buildUpdatedElevatedState(
  prev: HostExecElevatedState | undefined,
  kind: string,
  p: Record<string, unknown>,
): HostExecElevatedState | null {
  const runAs = optString(p, "run_as");
  const opsdRequestId = optString(p, "opsd_request_id");
  const short = optString(p, "short");

  if (kind === "host_exec.elevated.awaiting_confirmation") {
    return {
      ...prev,
      status: "awaiting_confirmation",
      confirm_url: optString(p, "confirm_url") ?? prev?.confirm_url,
      short: short ?? prev?.short,
      expires_at: optString(p, "expires_at") ?? prev?.expires_at,
      run_as: runAs ?? prev?.run_as,
      opsd_request_id: opsdRequestId ?? prev?.opsd_request_id,
    };
  }

  if (kind === "host_exec.completed") {
    const isElevated = p.elevated === true || prev !== undefined;
    if (!isElevated) return null;
    // Do not overwrite an explicit terminal failure state if already recorded.
    if (prev && prev.status !== "awaiting_confirmation" && prev.status !== "completed") {
      return prev;
    }
    const auditSeq = optNumber(p, "audit_seq");
    const exitCode = optNumber(p, "exit_code");
    const timedOut = typeof p.timed_out === "boolean" ? p.timed_out : prev?.timed_out;
    return {
      ...prev,
      status: "completed",
      ...(runAs !== undefined ? { run_as: runAs } : {}),
      ...(opsdRequestId !== undefined ? { opsd_request_id: opsdRequestId } : {}),
      ...(auditSeq !== undefined ? { audit_seq: auditSeq } : {}),
      ...(exitCode !== undefined ? { exit_code: exitCode } : {}),
      ...(timedOut !== undefined ? { timed_out: timedOut } : {}),
    };
  }

  const terminalStatus = TERMINAL_EVENT_MAP[kind];
  if (!terminalStatus) return null;

  const reason = optString(p, "reason") ?? prev?.reason;
  const error = optString(p, "error") ?? prev?.error;
  return {
    ...prev,
    status: terminalStatus,
    ...(short !== undefined ? { short } : {}),
    ...(runAs !== undefined ? { run_as: runAs } : {}),
    ...(opsdRequestId !== undefined ? { opsd_request_id: opsdRequestId } : {}),
    ...(reason !== undefined ? { reason } : {}),
    ...(error !== undefined ? { error } : {}),
  };
}

/**
 * Apply a `host_exec.completed` or `host_exec.elevated.*` thread event to the
 * active turn's tool lines, returning the updated list (or the original list if
 * the event does not apply).
 */
export function applyHostExecEvent(
  tools: ToolLine[],
  kind: string,
  payload: unknown,
): ToolLine[] {
  if (!isHostExecEventKind(kind)) {
    return tools;
  }
  const p = asRecord(payload);
  const callId = optString(p, "call_id");
  const opsdRequestId = optString(p, "opsd_request_id");
  const isElevatedEvent = kind !== "host_exec.completed" || p.elevated === true;
  const idx = findTargetHostExecIndex(tools, callId, opsdRequestId, isElevatedEvent);

  if (idx >= 0) {
    const existing = tools[idx];
    const nextElevated = buildUpdatedElevatedState(existing.elevated, kind, p);
    if (nextElevated === null) return tools;
    const next = tools.slice();
    next[idx] = { ...existing, elevated: nextElevated };
    return next;
  }

  if (!isElevatedEvent) {
    return tools;
  }

  const nextElevated = buildUpdatedElevatedState(undefined, kind, p);
  if (nextElevated === null) return tools;

  const syntheticCallId = callId ?? opsdRequestId ?? "host_exec:elevated";
  return [
    ...tools,
    {
      call_id: syntheticCallId,
      tool: "host_exec",
      args_excerpt: "",
      elevated: nextElevated,
    },
  ];
}
