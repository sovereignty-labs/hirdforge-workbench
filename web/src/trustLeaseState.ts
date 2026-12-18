import type { TrustLease } from "./api";

/**
 * Per-thread monotonic request sequence helpers for trust lease hydration and
 * revocation. Bumping the sequence on revoke ensures any in-flight listLeases
 * response that resolves late is discarded instead of resurrecting a revoked
 * lease.
 */
export function beginLeaseFetch(
  seqByThread: Record<string, number>,
  tid: string,
): number {
  const next = (seqByThread[tid] ?? 0) + 1;
  seqByThread[tid] = next;
  return next;
}

export function bumpLeaseSeq(
  seqByThread: Record<string, number>,
  tid: string,
): number {
  const next = (seqByThread[tid] ?? 0) + 1;
  seqByThread[tid] = next;
  return next;
}

export function shouldApplyLeaseFetch(
  seqByThread: Record<string, number>,
  tid: string,
  seq: number,
): boolean {
  return seqByThread[tid] === seq;
}

export function isLeaseExpired(
  lease: TrustLease,
  nowMs: number = Date.now(),
): boolean {
  const expMs = Date.parse(lease.expires_at);
  if (Number.isNaN(expMs)) return false;
  return expMs <= nowMs;
}

export function pruneExpiredLeases(
  leases: TrustLease[],
  nowMs: number = Date.now(),
): TrustLease[] {
  let changed = false;
  const kept: TrustLease[] = [];
  for (const l of leases) {
    if (isLeaseExpired(l, nowMs)) {
      changed = true;
    } else {
      kept.push(l);
    }
  }
  return changed ? kept : leases;
}

export function pruneExpiredLeasesMap(
  leasesByThread: Record<string, TrustLease[]>,
  nowMs: number = Date.now(),
): {
  next: Record<string, TrustLease[]>;
  expiredThreadIds: string[];
  changed: boolean;
} {
  let changed = false;
  const expiredThreadIds: string[] = [];
  const next: Record<string, TrustLease[]> = {};
  for (const [tid, list] of Object.entries(leasesByThread)) {
    const pruned = pruneExpiredLeases(list, nowMs);
    next[tid] = pruned;
    if (pruned !== list) {
      changed = true;
      expiredThreadIds.push(tid);
    }
  }
  return { next: changed ? next : leasesByThread, expiredThreadIds, changed };
}

/**
 * Returns milliseconds until the earliest active lease expires across all
 * threads, or null when there are no active leases with a valid expires_at.
 */
export function nextLeaseExpiryDelayMs(
  leasesByThread: Record<string, TrustLease[]>,
  nowMs: number = Date.now(),
): number | null {
  let earliestMs: number | null = null;
  for (const list of Object.values(leasesByThread)) {
    for (const lease of list) {
      const expMs = Date.parse(lease.expires_at);
      if (Number.isNaN(expMs)) continue;
      if (earliestMs === null || expMs < earliestMs) {
        earliestMs = expMs;
      }
    }
  }
  if (earliestMs === null) return null;
  return Math.max(0, earliestMs - nowMs);
}

/**
 * Reports whether an incoming WS envelope should trigger trust-lease
 * hydration for tid (covers live lease.* transitions, turn end, workspace
 * change, and reconnect snapshots).
 */
export function shouldRefreshLeasesOnFrame(kind: string): boolean {
  return (
    kind === "snapshot" ||
    kind === "lease.granted" ||
    kind === "lease.used" ||
    kind === "lease.revoked" ||
    kind === "lease.expired" ||
    kind === "session_stopped" ||
    kind === "thread.workspace_changed"
  );
}
