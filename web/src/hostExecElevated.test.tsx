import { isValidElement, type ReactElement, type ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";
import { api, type DecisionRecord } from "./api";
import { HeldCardView } from "./HeldCards";
import { applyHostExecEvent, openOpsConsole } from "./hostExecElevated";
import type { ToolLine } from "./liveState";
import { HostExecElevatedStatusView, ToolLineRow } from "./ToolLines";

function makeHeldRecord(overrides: Partial<DecisionRecord> = {}): DecisionRecord {
  return {
    id: "dec_1",
    thread_id: "t_1",
    session_id: "ses_1",
    mode: "standard",
    created_at: "2026-12-01T00:00:00Z",
    tool: "host_exec",
    args: {
      command: "docker inspect caddy",
      elevated: true,
    },
    tier: "held",
    rule: "host.exec.elevated",
    reason: "Elevated host execution requires operator approval and security-key confirmation.",
    status: "pending",
    decided_at: null,
    verdict: null,
    decided_reason: null,
    modified_args: null,
    outcome: null,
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

describe("HeldCardView for elevated host_exec (§4.5)", () => {
  it("renders kit defaults, exact body order, secret chips, notice, and approve button", () => {
    const longCommand =
      "ansible-playbook -i ansible/inventory.yml ansible/kws-home.yml --tags caddy,systemd --extra-vars " +
      "x=".repeat(180);
    const rec = makeHeldRecord({
      args: {
        command: longCommand,
        elevated: true,
        secretEnv: {
          API_TOKEN: "sref_abc123",
        },
      },
    });

    const html = renderToStaticMarkup(
      <HeldCardView rec={rec} onDecide={async () => true} onError={() => {}} />,
    );

    expect(html).toContain("held-card-host-elevated");
    expect(html).not.toContain("held-card-host-elevated-root");
    expect(html).toContain('data-host-exec-elevated="kit"');
    expect(html).toContain('class="pill pill-host-elevated"');
    expect(html).not.toContain("pill-host-elevated-root");
    expect(html).toContain("HOST · ELEVATED (KIT)");
    expect(html).not.toContain("HOST · UNSANDBOXED");

    // Full command is never truncated while pending.
    expect(html).toContain(longCommand);
    expect(html).toContain("cwd: (default) /home/user");
    expect(html).toContain("runs as kit — uid 1000 · groups kit, docker (docker is root-equivalent)");
    expect(html).toContain("API_TOKEN ← sref_abc123");
    expect(html).toContain("held-host-secrets");
    expect(html).toContain("held-secret-chip");
    expect(html).toContain("timeout 120s");
    expect(html).toContain("data-host-elevated-notice");
    expect(html).toContain(
      "Nothing runs until you confirm with your security key on the ops console. Screens on this card are typo guards, not a guarantee.",
    );

    // Exact body order: command -> cwd -> identity -> secrets -> timeout -> notice.
    const idxCmd = html.indexOf("data-host-elevated-command");
    const idxCwd = html.indexOf("data-host-exec-cwd");
    const idxId = html.indexOf("data-host-elevated-identity");
    const idxSecrets = html.indexOf("data-host-exec-secrets");
    const idxTimeout = html.indexOf("data-host-elevated-timeout");
    const idxNotice = html.indexOf("data-host-elevated-notice");
    expect(idxCmd).toBeGreaterThan(-1);
    expect(idxCwd).toBeGreaterThan(idxCmd);
    expect(idxId).toBeGreaterThan(idxCwd);
    expect(idxSecrets).toBeGreaterThan(idxId);
    expect(idxTimeout).toBeGreaterThan(idxSecrets);
    expect(idxNotice).toBeGreaterThan(idxTimeout);

    // Approve button label + unchanged reject/modify buttons.
    expect(html).toMatch(/data-approve-btn[^>]*>approve → confirm on ops console<\/button>/);
    expect(html).toMatch(/data-reject-btn[^>]*>reject<\/button>/);
    expect(html).toMatch(/data-modify-btn[^>]*>modify<\/button>/);
  });

  it("renders root variant, explicit cwd, and snake_case args", () => {
    const rec = makeHeldRecord({
      args: {
        command: "systemctl restart kws-topo-voice",
        elevated: true,
        run_as: "root",
        cwd: "/etc/kws",
        timeout_ms: 45000,
      },
    });

    const html = renderToStaticMarkup(
      <HeldCardView rec={rec} onDecide={async () => true} onError={() => {}} />,
    );

    expect(html).toContain("held-card-host-elevated held-card-host-elevated-root");
    expect(html).toContain('data-host-exec-elevated="root"');
    expect(html).toContain("pill pill-host-elevated pill-host-elevated-root");
    expect(html).toContain("HOST · ELEVATED (ROOT)");
    expect(html).toContain("cwd: /etc/kws");
    expect(html).toContain("runs as root — uid 0");
    expect(html).toContain("timeout 45s");
  });

  it("uses /root default cwd when root omits cwd", () => {
    const rec = makeHeldRecord({
      args: {
        command: "systemctl status caddy",
        elevated: true,
        runAs: "root",
      },
    });

    const html = renderToStaticMarkup(
      <HeldCardView rec={rec} onDecide={async () => true} onError={() => {}} />,
    );

    expect(html).toContain("cwd: (default) /root");
    expect(html).toContain("runs as root — uid 0");
  });

  it("keeps non-elevated host_exec cards unchanged (HOST · UNSANDBOXED)", () => {
    const rec = makeHeldRecord({
      rule: "host.exec",
      args: {
        command: "uname -a",
        cwd: "/tmp",
      },
    });

    const html = renderToStaticMarkup(
      <HeldCardView rec={rec} onDecide={async () => true} onError={() => {}} />,
    );

    expect(html).toContain("held-card-host-exec");
    expect(html).not.toContain("held-card-host-elevated");
    expect(html).toContain("HOST · UNSANDBOXED");
    expect(html).toContain("data-host-exec-badge");
    expect(html).not.toContain("data-host-exec-elevated");
    expect(html).not.toContain("data-host-elevated-notice");
    expect(html).toMatch(/data-approve-btn[^>]*>approve<\/button>/);
  });
});

describe("Elevated host_exec live tool timeline & ops console open", () => {
  it("handles awaiting_confirmation and opens confirm_url with noopener,noreferrer", () => {
    const baseTools: ToolLine[] = [
      {
        call_id: "call_1",
        tool: "host_exec",
        args_excerpt: '{"command":"docker restart caddy","elevated":true}',
      },
    ];

    const awaitingTools = applyHostExecEvent(
      baseTools,
      "host_exec.elevated.awaiting_confirmation",
      {
        confirm_url: "https://ops.workbench.git.example.test/confirm/req_99",
        short: "K7M2-P9QX",
        expires_at: "2026-12-01T00:02:00Z",
        run_as: "kit",
        opsd_request_id: "req_99",
      },
    );

    expect(awaitingTools[0].elevated).toMatchObject({
      status: "awaiting_confirmation",
      confirm_url: "https://ops.workbench.git.example.test/confirm/req_99",
      short: "K7M2-P9QX",
      run_as: "kit",
      opsd_request_id: "req_99",
    });

    const html = renderToStaticMarkup(<ToolLineRow t={awaitingTools[0]} />);
    expect(html).toContain("data-host-elevated-awaiting");
    expect(html).toContain("awaiting security-key confirmation · ");
    expect(html).toContain("K7M2-P9QX");
    expect(html).toContain("data-host-elevated-open");
    expect(html).toContain("open ops console ↗");

    const openSpy = vi.fn();
    vi.stubGlobal("window", { open: openSpy });

    const tree = HostExecElevatedStatusView({
      elevated: awaitingTools[0].elevated!,
    });
    const openBtn = findElement(
      tree,
      (el) => el.type === "button" && "data-host-elevated-open" in el.props,
    );
    expect(openBtn).not.toBeNull();
    (openBtn!.props.onClick as () => void)();
    expect(openSpy).toHaveBeenCalledTimes(1);
    expect(openSpy).toHaveBeenCalledWith(
      "https://ops.workbench.git.example.test/confirm/req_99",
      "_blank",
      "noopener,noreferrer",
    );

    // Rejects unsafe schemes.
    openOpsConsole("javascript:alert(1)");
    expect(openSpy).toHaveBeenCalledTimes(1);
  });

  it("renders clean terminal status lines for completed and elevated failure states", () => {
    const startTools: ToolLine[] = [
      {
        call_id: "call_2",
        tool: "host_exec",
        args_excerpt: '{"command":"systemctl restart kws-topo-voice","elevated":true,"runAs":"root"}',
        elevated: {
          status: "awaiting_confirmation",
          confirm_url: "https://ops.workbench.git.example.test/confirm/req_100",
          short: "A1B2-C3D4",
          run_as: "root",
          opsd_request_id: "req_100",
        },
      },
    ];

    const completed = applyHostExecEvent(startTools, "host_exec.completed", {
      elevated: true,
      run_as: "root",
      opsd_request_id: "req_100",
      audit_seq: 42,
      exit_code: 0,
    });
    const completedHtml = renderToStaticMarkup(<ToolLineRow t={completed[0]} />);
    expect(completedHtml).toContain('data-host-elevated-status="completed"');
    expect(completedHtml).toContain("elevated · root · audit #42");
    expect(completedHtml).not.toContain("data-host-elevated-open");

    const rejected = applyHostExecEvent(startTools, "host_exec.elevated.rejected", {
      opsd_request_id: "req_100",
      run_as: "root",
      reason: "wrong host",
    });
    const rejectedHtml = renderToStaticMarkup(<ToolLineRow t={rejected[0]} />);
    expect(rejectedHtml).toContain('data-host-elevated-status="rejected"');
    expect(rejectedHtml).toContain("elevated · rejected on ops console · root");
    expect(rejectedHtml).toContain("wrong host");

    const expired = applyHostExecEvent(startTools, "host_exec.elevated.expired", {
      opsd_request_id: "req_100",
      run_as: "kit",
    });
    const expiredHtml = renderToStaticMarkup(<ToolLineRow t={expired[0]} />);
    expect(expiredHtml).toContain('data-host-elevated-status="expired"');
    expect(expiredHtml).toContain("elevated · confirmation expired · kit");

    const cancelled = applyHostExecEvent(startTools, "host_exec.elevated.cancelled", {
      opsd_request_id: "req_100",
      run_as: "kit",
    });
    const cancelledHtml = renderToStaticMarkup(<ToolLineRow t={cancelled[0]} />);
    expect(cancelledHtml).toContain('data-host-elevated-status="cancelled"');
    expect(cancelledHtml).toContain("elevated · confirmation cancelled · kit");

    // The contract (§4.4) and the server spell this one with an underscore.
    expect(applyHostExecEvent([], "host_exec.elevated.unavailable", { run_as: "root" })).toHaveLength(0);
    const unavailable = applyHostExecEvent([], "host_exec.elevated_unavailable", {
      run_as: "root",
      error: "workbench-opsd socket unreachable",
    });
    expect(unavailable).toHaveLength(1);
    const unavailableHtml = renderToStaticMarkup(<ToolLineRow t={unavailable[0]} />);
    expect(unavailableHtml).toContain('data-host-elevated-status="unavailable"');
    expect(unavailableHtml).toContain("elevated · opsd unavailable · root");
    expect(unavailableHtml).toContain("workbench-opsd socket unreachable");
  });

  it("renders refused and failed (server events host_exec.elevated.refused / .failed)", () => {
    const open: ToolLine[] = [
      { call_id: "call_rf", tool: "host_exec", args_excerpt: '{"command":"docker restart caddy","elevated":true}' },
    ];
    const refused = applyHostExecEvent(open, "host_exec.elevated.refused", {
      run_as: "kit",
      code: "refused",
      reason: "refused: cwd /home/user is unsafe",
    });
    const refusedHtml = renderToStaticMarkup(<ToolLineRow t={refused[0]} />);
    expect(refusedHtml).toContain('data-host-elevated-status="refused"');
    expect(refusedHtml).toContain("elevated · refused by opsd · kit");
    expect(refusedHtml).toContain("cwd /home/user is unsafe");

    // A failure after confirmation must leave the awaiting state (no live
    // "open ops console" button on a request that can no longer be confirmed).
    const awaiting = applyHostExecEvent(open, "host_exec.elevated.awaiting_confirmation", {
      opsd_request_id: "opr_f",
      short: "aaaa-bbbb",
      confirm_url: "https://ops.workbench.git.example.test/r/opr_f",
      expires_at: "2026-12-01T00:10:00Z",
      run_as: "root",
    });
    const failed = applyHostExecEvent(awaiting, "host_exec.elevated.failed", {
      opsd_request_id: "opr_f",
      run_as: "root",
      reason: "opsd 500 exec_failed: start: permission denied",
    });
    expect(failed[0].elevated?.status).toBe("failed");
    const failedHtml = renderToStaticMarkup(<ToolLineRow t={failed[0]} />);
    expect(failedHtml).toContain('data-host-elevated-status="failed"');
    expect(failedHtml).not.toContain("data-host-elevated-open");
  });

  it("does not mark non-elevated host_exec.completed as elevated", () => {
    const plainTools: ToolLine[] = [
      {
        call_id: "call_plain",
        tool: "host_exec",
        args_excerpt: '{"command":"uname -a"}',
      },
    ];
    const next = applyHostExecEvent(plainTools, "host_exec.completed", {
      exit_code: 0,
      elevated: false,
    });
    expect(next[0].elevated).toBeUndefined();
  });

  it("queries GET /api/v1/opsd/status cleanly via api.getOpsdStatus", async () => {
    const fetchMock = vi.fn().mockResolvedValue({
      ok: true,
      status: 200,
      text: async () =>
        JSON.stringify({
          configured: true,
          reachable: true,
          health: {
            ok: true,
            protocol: 1,
            version: "abc1234",
            approver_url: "https://ops.workbench.git.example.test",
            enrolled: 1,
            run_as: { kit: { uid: 1000, groups: ["kit", "docker"] }, root: { uid: 0, groups: ["root"] } },
          },
        }),
    });
    vi.stubGlobal("fetch", fetchMock);
    vi.stubGlobal("window", {});

    const status = await api.getOpsdStatus();
    expect(status.configured).toBe(true);
    expect(status.reachable).toBe(true);
    expect(status.health?.approver_url).toBe("https://ops.workbench.git.example.test");
    expect(status.health?.enrolled).toBe(1);
    expect(status.health?.run_as.kit?.groups).toEqual(["kit", "docker"]);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(fetchMock.mock.calls[0][0]).toBe("/api/v1/opsd/status");
  });
});
