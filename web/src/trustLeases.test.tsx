import { isValidElement, type ReactElement, type ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";
import { api, type DecisionRecord, type TrustLease } from "./api";
import { HeldCardView } from "./HeldCards";
import {
  computePopoverPosition,
  formatLeaseRemaining,
  TrustLeasePill,
  TrustLeasePillView,
} from "./TrustLeasePill";
import {
  beginLeaseFetch,
  bumpLeaseSeq,
  nextLeaseExpiryDelayMs,
  pruneExpiredLeases,
  pruneExpiredLeasesMap,
  shouldApplyLeaseFetch,
  shouldRefreshLeasesOnFrame,
} from "./trustLeaseState";
import appSource from "./App.tsx?raw";
import themeCss from "./theme.css?raw";

function makeHeldRecord(
  overrides: Partial<DecisionRecord> = {},
): DecisionRecord {
  return {
    id: "d_100",
    thread_id: "t_1",
    session_id: "s_1",
    mode: "standard",
    created_at: "2026-12-13T18:00:00Z",
    tool: "edit",
    args: { path: "src/app.ts", old_str: "const a = 1;", new_str: "const a = 2;" },
    tier: "held",
    rule: "edit.inside",
    reason: "file edit: src/app.ts",
    status: "pending",
    decided_at: null,
    verdict: null,
    decided_reason: null,
    modified_args: null,
    outcome: null,
    ...overrides,
  };
}

function makeLease(overrides: Partial<TrustLease> = {}): TrustLease {
  return {
    id: "ls_abc123",
    thread_id: "t_1",
    session_id: "s_1",
    operator_id: "local-operator",
    workspace_path: "/tmp/wt/t_1",
    harness_id: "native",
    access_mode: "standard",
    scope: "worktree_edits_turn",
    created_at: "2026-12-13T18:00:00Z",
    expires_at: "2099-12-13T18:15:00Z",
    use_count: 3,
    usages: [
      {
        ts: "2026-12-13T18:01:05Z",
        tool: "edit",
        summary: "src/app.ts",
        outcome: "allowed",
      },
      {
        ts: "2026-12-13T18:02:14Z",
        tool: "write",
        summary: "src/helper.ts",
        outcome: "allowed",
      },
      {
        ts: "2026-12-13T18:03:22Z",
        tool: "edit",
        summary: "src/app.test.ts",
        outcome: "allowed",
      },
    ],
    ...overrides,
  };
}

function findElement(
  node: ReactNode,
  predicate: (el: ReactElement<Record<string, unknown>>) => boolean,
): ReactElement<Record<string, unknown>> | null {
  if (Array.isArray(node)) {
    for (const child of node) {
      const found = findElement(child, predicate);
      if (found) return found;
    }
    return null;
  }
  if (!isValidElement(node)) return null;
  const el = node as ReactElement<Record<string, unknown>>;
  if (predicate(el)) return el;
  return findElement(el.props.children as ReactNode, predicate);
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("HeldCardView worktree trust lease controls (Wave 3.7)", () => {
  it("shows Approve once + Allow edits this turn strictly when server sends lease_options", () => {
    const rec = makeHeldRecord({
      lease_options: [
        {
          scope: "worktree_edits_turn",
          label: "Allow edits this turn (15m max)",
          ttl_seconds: 900,
          description:
            "Bound to this exclusive worktree · auto-expires when turn ends",
        },
      ],
    });

    const html = renderToStaticMarkup(
      <HeldCardView rec={rec} onDecide={async () => true} onError={() => {}} />,
    );

    expect(html).toContain("data-approve-btn");
    expect(html).toContain(">Approve once</button>");
    expect(html).toContain('data-approve-lease="worktree_edits_turn"');
    expect(html).toContain("Allow edits this turn (15m max)");
    expect(html).toContain("Modify…");
    expect(html).toContain("Reject");
  });

  it("hides lease buttons when server omits or sends empty lease_options (shared/root, push-branch, host_exec, .git)", () => {
    for (const rec of [
      makeHeldRecord({ lease_options: undefined }),
      makeHeldRecord({ lease_options: [] }),
      makeHeldRecord({
        tool: "push-branch",
        args: {},
        rule: "branch.push",
        reason: "push thread branch to remote — operator review",
      }),
      makeHeldRecord({
        tool: "host_exec",
        args: { command: "ls -la" },
        rule: "host.exec",
        reason: "host exec",
      }),
    ]) {
      const html = renderToStaticMarkup(
        <HeldCardView rec={rec} onDecide={async () => true} onError={() => {}} />,
      );
      expect(html).not.toContain("data-approve-lease");
      expect(html).not.toContain("Allow edits this turn");
      expect(html).toContain("data-approve-btn");
      expect(html).toMatch(/data-approve-btn[^>]*>approve<\/button>/);
    }
  });
});

describe("TrustLeasePill live header pill, audit popover, and revocation (Wave 3.7)", () => {
  it("renders nothing when thread has no active leases", () => {
    const html = renderToStaticMarkup(
      <TrustLeasePill threadId="t_1" leases={[]} onRevoke={async () => {}} />,
    );
    expect(html).toBe("");
  });

  it("renders active lease count pill, opens compact audit popover, and revokes via DELETE", async () => {
    const lease = makeLease({ expires_at: "2026-12-13T18:15:00Z" });
    const nowMs = Date.parse("2026-12-13T18:05:00Z");

    // 1. Collapsed pill renders count & glyph without popover (using future expires_at for wall-clock TrustLeasePill).
    const collapsedHtml = renderToStaticMarkup(
      <TrustLeasePill
        threadId="t_1"
        leases={[makeLease()]}
        onRevoke={async () => {}}
      />,
    );
    expect(collapsedHtml).toContain('data-trust-lease-pill="ls_abc123"');
    expect(collapsedHtml).toContain("◈");
    expect(collapsedHtml).toContain("Edits allowed · this turn · 3 used");
    expect(collapsedHtml).toContain('data-trust-lease-revoke="ls_abc123"');
    expect(collapsedHtml).not.toContain("data-trust-lease-popover");

    // 2. Clicking pill toggles open the audit popover showing TTL, scope note, and edits.
    let openId: string | null = null;
    const toggleTree = TrustLeasePillView({
      threadId: "t_1",
      leases: [lease],
      openLeaseId: openId,
      revokingId: null,
      nowMs,
      onToggle: (id) => {
        openId = openId === id ? null : id;
      },
      onRevoke: () => {},
    });
    const toggleBtn = findElement(
      toggleTree,
      (el) =>
        el.type === "button" &&
        el.props["data-trust-lease-toggle"] === "ls_abc123",
    );
    expect(toggleBtn).not.toBeNull();
    (toggleBtn!.props.onClick as (ev: { stopPropagation: () => void }) => void)({
      stopPropagation: () => {},
    });
    expect(openId).toBe("ls_abc123");

    const openHtml = renderToStaticMarkup(
      <TrustLeasePillView
        threadId="t_1"
        leases={[lease]}
        openLeaseId={openId}
        revokingId={null}
        nowMs={nowMs}
        onToggle={() => {}}
        onRevoke={() => {}}
      />,
    );
    expect(openHtml).toContain('data-trust-lease-popover="ls_abc123"');
    expect(openHtml).toContain("10m 00s left");
    expect(openHtml).toContain(
      "Bound to this exclusive worktree · auto-expires when turn ends",
    );
    expect(openHtml).toContain("18:01:05");
    expect(openHtml).toContain("edit src/app.ts");
    expect(openHtml).toContain("write src/helper.ts");
    expect(openHtml).toContain("edit src/app.test.ts");

    // 3. Clicking × triggers DELETE /api/v1/threads/{id}/leases/{lease_id} and clears pill.
    const fetchMock = vi.fn(async () =>
      new Response(JSON.stringify({ revoked: true, lease }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }),
    );
    vi.stubGlobal("fetch", fetchMock);

    let activeLeases: TrustLease[] = [lease];
    let revokePromise: Promise<void> | null = null;
    const revokeTree = TrustLeasePillView({
      threadId: "t_1",
      leases: activeLeases,
      openLeaseId: "ls_abc123",
      revokingId: null,
      nowMs,
      onToggle: () => {},
      onRevoke: (leaseId) => {
        revokePromise = api.revokeLease("t_1", leaseId).then(() => {
          activeLeases = activeLeases.filter((l) => l.id !== leaseId);
        });
      },
    });
    const revokeBtn = findElement(
      revokeTree,
      (el) =>
        el.type === "button" &&
        el.props["data-trust-lease-revoke"] === "ls_abc123",
    );
    expect(revokeBtn).not.toBeNull();
    (revokeBtn!.props.onClick as (ev: { stopPropagation: () => void }) => void)({
      stopPropagation: () => {},
    });
    expect(revokePromise).not.toBeNull();
    await revokePromise;

    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [url, init] = fetchMock.mock.calls[0] as unknown as [
      string,
      RequestInit,
    ];
    expect(url).toBe("/api/v1/threads/t_1/leases/ls_abc123");
    expect(init.method).toBe("DELETE");
    expect(activeLeases).toHaveLength(0);

    // Re-rendering with cleared activeLeases removes the pill cleanly.
    const clearedHtml = renderToStaticMarkup(
      <TrustLeasePill
        threadId="t_1"
        leases={activeLeases}
        onRevoke={async () => {}}
      />,
    );
    expect(clearedHtml).toBe("");
  });

  it("posts grant field on api.decide and fetches GET /leases", async () => {
    const fetchMock = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.endsWith("/decision")) {
        return new Response(
          JSON.stringify({ ...makeHeldRecord({ status: "approved" }), lease: makeLease() }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      return new Response(
        JSON.stringify({ thread_id: "t_1", eligible: true, leases: [makeLease()] }),
        { status: 200, headers: { "Content-Type": "application/json" } },
      );
    });
    vi.stubGlobal("fetch", fetchMock);

    await api.decide("t_1", "d_100", {
      verdict: "approve",
      grant: "worktree_edits_turn",
    });
    const [decUrl, decInit] = fetchMock.mock.calls[0] as unknown as [
      string,
      RequestInit,
    ];
    expect(decUrl).toBe("/api/v1/threads/t_1/held/d_100/decision");
    expect(decInit.method).toBe("POST");
    expect(JSON.parse(String(decInit.body))).toEqual({
      verdict: "approve",
      grant: "worktree_edits_turn",
    });

    const list = await api.listLeases("t_1");
    expect(list.eligible).toBe(true);
    expect(list.leases).toHaveLength(1);
    expect(formatLeaseRemaining("2026-12-13T18:15:00Z", Date.parse("2026-12-13T18:14:55Z"))).toBe("5s left");
  });
});

describe("Trust lease sequencing, reconnect hydration, TTL cleanup & portal popover (Wave 3.7 hardening)", () => {
  it("discards late out-of-order listLeases response after revokeLease bumps sequence", async () => {
    const seqMap: Record<string, number> = {};
    const lease = makeLease();
    let leasesByThread: Record<string, TrustLease[]> = { t_1: [lease] };

    // 1. Start an in-flight listLeases fetch (seq=1) before revoke.
    const inflightSeq = beginLeaseFetch(seqMap, "t_1");
    let resolveInflight!: (leases: TrustLease[]) => void;
    const inflightFetch = new Promise<TrustLease[]>((resolve) => {
      resolveInflight = resolve;
    });

    // 2. Operator clicks revoke: bumpLeaseSeq invalidates inflightSeq immediately.
    bumpLeaseSeq(seqMap, "t_1");
    leasesByThread = { t_1: [] };

    // 3. Stale fetch resolves later with the old lease — MUST be rejected!
    resolveInflight([lease]);
    const staleResult = await inflightFetch;
    if (shouldApplyLeaseFetch(seqMap, "t_1", inflightSeq)) {
      leasesByThread = { t_1: staleResult };
    }
    expect(leasesByThread.t_1).toHaveLength(0);

    // 4. A subsequent fresh fetch (seq=3) IS applied cleanly.
    const freshSeq = beginLeaseFetch(seqMap, "t_1");
    expect(shouldApplyLeaseFetch(seqMap, "t_1", freshSeq)).toBe(true);
  });

  it("discards a listLeases fetch started WHILE revokeLease DELETE is in-flight when it resolves after DELETE succeeds", async () => {
    const seqMap: Record<string, number> = {};
    const lease = makeLease();
    let leasesByThread: Record<string, TrustLease[]> = { t_1: [lease] };

    // 1. Operator clicks revoke: bumpLeaseSeq on DELETE start & optimistically clear.
    bumpLeaseSeq(seqMap, "t_1");
    leasesByThread = { t_1: [] };
    let finishDelete!: () => void;
    const deletePromise = new Promise<void>((resolve) => {
      finishDelete = resolve;
    });

    // 2. While DELETE is still in-flight, a concurrent WS event starts listLeases (seq=2).
    const midFlightSeq = beginLeaseFetch(seqMap, "t_1");
    let resolveMidFlight!: (leases: TrustLease[]) => void;
    const midFlightFetch = new Promise<TrustLease[]>((resolve) => {
      resolveMidFlight = resolve;
    });

    // 3. DELETE finishes -> bumpLeaseSeq AGAIN on DELETE success (seq=3) and keep removed.
    finishDelete();
    await deletePromise;
    bumpLeaseSeq(seqMap, "t_1");
    leasesByThread = {
      t_1: (leasesByThread.t_1 ?? []).filter((l) => l.id !== lease.id),
    };

    // 4. Mid-flight listLeases resolves afterward with the stale pre-DELETE lease -> MUST be discarded!
    resolveMidFlight([lease]);
    const lateLeases = await midFlightFetch;
    if (shouldApplyLeaseFetch(seqMap, "t_1", midFlightSeq)) {
      leasesByThread = { t_1: lateLeases };
    }
    expect(leasesByThread.t_1).toHaveLength(0);

    // Pin App.tsx double-bump (before await api.revokeLease AND right after it resolves).
    expect(appSource).toMatch(
      /bumpLeaseSeq\(leaseReqSeqRef\.current,\s*tid\);[\s\S]*?await api\.revokeLease\(tid,\s*leaseId\);[\s\S]*?bumpLeaseSeq\(leaseReqSeqRef\.current,\s*tid\);/,
    );
  });

  it("hydrates leases on WS reconnect snapshots and truncated replay recovery", () => {
    expect(shouldRefreshLeasesOnFrame("snapshot")).toBe(true);
    expect(shouldRefreshLeasesOnFrame("lease.granted")).toBe(true);
    expect(shouldRefreshLeasesOnFrame("lease.used")).toBe(true);
    expect(shouldRefreshLeasesOnFrame("lease.revoked")).toBe(true);
    expect(shouldRefreshLeasesOnFrame("lease.expired")).toBe(true);
    expect(shouldRefreshLeasesOnFrame("session_stopped")).toBe(true);
    expect(shouldRefreshLeasesOnFrame("thread.workspace_changed")).toBe(true);
    expect(shouldRefreshLeasesOnFrame("text_delta")).toBe(false);

    // Pin App.tsx wiring for reconnect snapshots and truncated replay recovery.
    expect(appSource).toContain("shouldRefreshLeasesOnFrame(env.kind)");
    expect(appSource).toMatch(/onReplayTruncated:\s*\(\)\s*=>\s*\{[\s\S]*?void refreshLeases\(id\);/);
    expect(appSource).toContain("leaseReqSeqRef");
    expect(appSource).toContain("nextLeaseExpiryDelayMs");
  });

  it("computes earliest expiry delay and prunes expired leases automatically instead of sticking on expiring", () => {
    const l1 = makeLease({ id: "ls_soon", expires_at: "2026-12-13T18:05:00Z" });
    const l2 = makeLease({ id: "ls_later", expires_at: "2026-12-13T18:15:00Z" });
    const t0 = Date.parse("2026-12-13T18:04:50Z");

    expect(nextLeaseExpiryDelayMs({ t_1: [l2], t_2: [l1] }, t0)).toBe(10_000);

    // At 18:05:00Z, l1 expires while l2 stays active.
    const t1 = Date.parse("2026-12-13T18:05:00Z");
    const pruned = pruneExpiredLeasesMap({ t_1: [l2], t_2: [l1] }, t1);
    expect(pruned.changed).toBe(true);
    expect(pruned.expiredThreadIds).toEqual(["t_2"]);
    expect(pruned.next.t_2).toHaveLength(0);
    expect(pruned.next.t_1).toHaveLength(1);

    // TrustLeasePillView renders nothing once all leases have expired (never stuck on "expiring").
    expect(pruneExpiredLeases([l1], t1)).toHaveLength(0);
    const expiredHtml = renderToStaticMarkup(
      <TrustLeasePillView
        threadId="t_2"
        leases={[l1]}
        openLeaseId="ls_soon"
        revokingId={null}
        nowMs={t1}
        onToggle={() => {}}
        onRevoke={() => {}}
      />,
    );
    expect(expiredHtml).toBe("");
  });

  it("renders audit popover via createPortal into document.body with viewport-clamped fixed coordinates", () => {
    const lease = makeLease();
    const nowMs = Date.parse("2026-12-13T18:05:00Z");
    const fakeBody = { nodeType: 1, tagName: "BODY" } as unknown as Element;

    // Clamping on narrow mobile viewport (360x640) with pill near left edge & near bottom.
    const mobilePosLeft = computePopoverPosition(
      { top: 44, bottom: 72, left: 4, right: 120 },
      { width: 360, height: 640 },
      { width: 320, height: 200 },
    );
    expect(mobilePosLeft.left).toBe(8);
    expect(mobilePosLeft.top).toBe(78);
    expect(mobilePosLeft.maxWidth).toBe(344);
    expect(mobilePosLeft.left + Math.min(320, mobilePosLeft.maxWidth)).toBeLessThanOrEqual(360 - 8);

    // Near bottom of viewport flips above the pill without overflowing top.
    const mobilePosBottom = computePopoverPosition(
      { top: 580, bottom: 610, left: 100, right: 356 },
      { width: 360, height: 640 },
      { width: 320, height: 200 },
    );
    expect(mobilePosBottom.top).toBe(374);
    expect(mobilePosBottom.left).toBe(32);

    // Render with portalContainer=fakeBody and verify the popover is a React Portal targeting fakeBody!
    const tree = TrustLeasePillView({
      threadId: "t_1",
      leases: [lease],
      openLeaseId: "ls_abc123",
      revokingId: null,
      nowMs,
      popoverPosition: mobilePosLeft,
      portalContainer: fakeBody,
      onToggle: () => {},
      onRevoke: () => {},
    });

    function findPortal(node: ReactNode): { containerInfo: unknown; children: ReactNode } | null {
      if (Array.isArray(node)) {
        for (const c of node) {
          const hit = findPortal(c);
          if (hit) return hit;
        }
        return null;
      }
      if (node && typeof node === "object" && "$$typeof" in node) {
        const anyNode = node as unknown as {
          $$typeof: symbol;
          containerInfo?: unknown;
          children?: ReactNode;
          props?: { children?: ReactNode };
        };
        if (anyNode.$$typeof === Symbol.for("react.portal")) {
          return { containerInfo: anyNode.containerInfo, children: anyNode.children };
        }
        if (anyNode.props?.children !== undefined) {
          return findPortal(anyNode.props.children);
        }
      }
      return null;
    }

    const portal = findPortal(tree);
    expect(portal).not.toBeNull();
    expect(portal!.containerInfo).toBe(fakeBody);

    // Render the portaled popover element itself and verify fixed viewport-clamped inline style!
    const popHtml = renderToStaticMarkup(portal!.children as ReactElement);
    expect(popHtml).toContain('data-trust-lease-popover="ls_abc123"');
    expect(popHtml).toContain("position:fixed");
    expect(popHtml).toContain("top:78px");
    expect(popHtml).toContain("left:8px");
    expect(popHtml).toContain("max-width:344px");
    expect(popHtml).toContain("max-height:320px");
    expect(popHtml).toContain("overflow-y:auto");

    // Narrow & short viewport (240x220): inline top/left/maxWidth/maxHeight/overflowY MUST stay strictly inside!
    const tinyPos = computePopoverPosition(
      { top: 180, bottom: 205, left: 10, right: 235 },
      { width: 240, height: 220 },
      { width: 320, height: 220 },
    );
    expect(tinyPos.maxWidth).toBe(224);
    expect(tinyPos.maxHeight).toBe(204);
    expect(tinyPos.left).toBe(8);
    expect(tinyPos.top).toBe(8);
    expect(tinyPos.left + tinyPos.maxWidth).toBeLessThanOrEqual(240 - 8);
    expect(tinyPos.top + tinyPos.maxHeight).toBeLessThanOrEqual(220 - 8);

    const tinyTree = TrustLeasePillView({
      threadId: "t_1",
      leases: [lease],
      openLeaseId: "ls_abc123",
      revokingId: null,
      nowMs,
      popoverPosition: tinyPos,
      portalContainer: fakeBody,
      onToggle: () => {},
      onRevoke: () => {},
    });
    const tinyPortal = findPortal(tinyTree);
    expect(tinyPortal).not.toBeNull();
    const tinyHtml = renderToStaticMarkup(tinyPortal!.children as ReactElement);
    expect(tinyHtml).toContain("position:fixed");
    expect(tinyHtml).toContain("top:8px");
    expect(tinyHtml).toContain("left:8px");
    expect(tinyHtml).toContain("max-width:224px");
    expect(tinyHtml).toContain("max-height:204px");
    expect(tinyHtml).toContain("overflow-y:auto");

    // Pin CSS rule has min-width: 0 (no rigid 260px minimum that breaks narrow viewports).
    expect(themeCss).toMatch(/\.trust-lease-popover\s*\{[^}]*min-width:\s*0;/);
    expect(themeCss).toMatch(/\.trust-lease-popover\s*\{[^}]*overflow-y:\s*auto;/);
  });
});
