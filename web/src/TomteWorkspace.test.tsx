// Vitest unit tests for the Tomte Talk upgrade (Lane 3).
//
// The repo runs Vitest in the node environment (no jsdom installed), so
// markup assertions use react-dom/server's renderToStaticMarkup (matching
// hostExecElevated.test.tsx). Interactive behavior is exercised by calling
// the function component directly and invoking its element props.

import { isValidElement, type ReactElement, type ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import { api, type InferenceEndpoint, type TurnView } from "./api";
import { emptyTranscript, type Transcript } from "./liveState";
import type { TomteRecord } from "./modesApi";
import {
  describeSchedule,
  formatExecutionSummary,
  loopPresetLabel,
} from "./tomtePresets";
import {
  TomteModelSwitcher,
  TomteTalkStream,
  TomteTalkTurn,
  TomteWorkspace,
  buildScheduleInput,
  talkKeyDownAction,
  MAX_TIMES_OF_DAY,
  collectNoReplyTurns,
  harnessUsesEndpoint,
  noReplyNotice,
  terminalTurnWithoutReply,
  tomteModelOptions,
  mergeThoughtText,
  normalizeTimesOfDay,
  pairToolLines,
  resolveQuickModelUpdate,
  splitThinkBlocks,
} from "./TomteWorkspace";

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

function makeTurn(overrides: Partial<TurnView> = {}): TurnView {
  return {
    id: "turn_1",
    session_id: null,
    endpoint_id: "",
    model: "swarm2",
    effort: null,
    access_mode: "standard",
    state: "finished",
    started_at: "2026-12-01T00:00:00Z",
    finished_at: "2026-12-01T00:00:05Z",
    tool_lines: [],
    ...overrides,
  };
}

function makeEndpoint(
  id: string,
  models: string[],
  archived = false,
): InferenceEndpoint {
  return {
    id,
    name: id,
    base_url: "http://localhost",
    auth_ref: "",
    created_at: "2026-12-01T00:00:00Z",
    archived_at: archived ? "2026-12-02T00:00:00Z" : null,
    models,
  };
}

// --- <think>…</think> extraction ---------------------------------------------

describe("splitThinkBlocks", () => {
  it("extracts an inline think block and strips it from the body", () => {
    const out = splitThinkBlocks(
      "before <think>the secret reasoning</think> after",
    );
    expect(out.thoughts).toEqual(["the secret reasoning"]);
    expect(out.body).not.toContain("secret reasoning");
    expect(out.body).toContain("before");
    expect(out.body).toContain("after");
  });

  it("extracts multiple blocks in order, including <thinking> variants", () => {
    const out = splitThinkBlocks(
      "a<think>one</think>b<thinking>two</thinking>c",
    );
    expect(out.thoughts).toEqual(["one", "two"]);
    expect(out.body).toBe("abc");
  });

  it("passes text through untouched when there are no think blocks", () => {
    const out = splitThinkBlocks("plain **markdown** reply");
    expect(out.thoughts).toEqual([]);
    expect(out.body).toBe("plain **markdown** reply");
  });

  it("drops empty think blocks from the thoughts list", () => {
    const out = splitThinkBlocks("x<think>   </think>y");
    expect(out.thoughts).toEqual([]);
    expect(out.body).toBe("xy");
  });

  it("handles empty and null-ish input", () => {
    expect(splitThinkBlocks("")).toEqual({ body: "", thoughts: [] });
  });
});

describe("mergeThoughtText", () => {
  it("merges base thought with extracted thoughts, deduplicated", () => {
    expect(mergeThoughtText("base", ["extra", "base", "  ", "third"])).toBe(
      "base\n\nextra\n\nthird",
    );
  });

  it("returns the base alone when there is nothing extra", () => {
    expect(mergeThoughtText("only", [])).toBe("only");
    expect(mergeThoughtText("", ["a"])).toBe("a");
    expect(mergeThoughtText("", [])).toBe("");
  });
});

// --- persisted tool-line pairing ----------------------------------------------

describe("pairToolLines", () => {
  it("pairs tool_start/tool_end frames by call_id", () => {
    const turn = makeTurn({
      tool_lines: [
        {
          ts: "2026-12-01T00:00:01Z",
          kind: "tool_start",
          payload: {
            call_id: "c1",
            tool: "read",
            args_excerpt: '{"path":"a.ts"}',
          },
        },
        {
          ts: "2026-12-01T00:00:02Z",
          kind: "tool_end",
          payload: {
            call_id: "c1",
            tool: "read",
            ok: true,
            duration_ms: 120,
            evidence: { summary: "read a.ts", path: "a.ts" },
          },
        },
      ],
    });
    const lines = pairToolLines(turn);
    expect(lines).toHaveLength(1);
    expect(lines[0].call_id).toBe("c1");
    expect(lines[0].tool).toBe("read");
    expect(lines[0].end?.ok).toBe(true);
    expect(lines[0].end?.duration_ms).toBe(120);
    expect(lines[0].end?.evidence.path).toBe("a.ts");
  });

  it("creates a line for an end frame without a start, and skips empty call_ids", () => {
    const turn = makeTurn({
      tool_lines: [
        { ts: "", kind: "tool_start", payload: { tool: "ghost" } },
        {
          ts: "",
          kind: "tool_end",
          payload: { call_id: "c2", ok: false, duration_ms: 5 },
        },
      ],
    });
    const lines = pairToolLines(turn);
    expect(lines).toHaveLength(1);
    expect(lines[0].call_id).toBe("c2");
    expect(lines[0].end?.ok).toBe(false);
  });

  it("carries unrouted and auto_review metadata", () => {
    const turn = makeTurn({
      tool_lines: [
        {
          ts: "",
          kind: "tool_start",
          payload: {
            call_id: "c3",
            tool: "exec",
            args_excerpt: "",
            auto_review: { badge: "reviewed" },
          },
        },
        {
          ts: "",
          kind: "tool_end",
          payload: {
            call_id: "c3",
            ok: true,
            duration_ms: 1,
            unrouted: true,
            evidence: {},
          },
        },
      ],
    });
    const lines = pairToolLines(turn);
    expect(lines[0].unrouted).toBe(true);
    expect(lines[0].auto_review).toEqual({ badge: "reviewed" });
    expect(lines[0].end?.unrouted).toBe(true);
  });
});

// --- quick model switch payload ------------------------------------------------

describe("resolveQuickModelUpdate", () => {
  it("pins the endpoint when a live endpoint serves the model", () => {
    const endpoints = [
      makeEndpoint("ep_swarm", ["swarm1", "swarm2"]),
      makeEndpoint("ep_cyber", ["cyber1"]),
    ];
    expect(resolveQuickModelUpdate("cyber1", endpoints)).toEqual({
      model: "cyber1",
      endpoint_id: "ep_cyber",
    });
  });

  it("omits endpoint_id when no endpoint serves the model", () => {
    const endpoints = [makeEndpoint("ep_swarm", ["swarm1"])];
    const upd = resolveQuickModelUpdate("mystery", endpoints);
    expect(upd.model).toBe("mystery");
    expect(upd.endpoint_id).toBeUndefined();
    expect("endpoint_id" in upd).toBe(false);
  });
});

// --- live Talk stream (ToolFold/ThoughtFold parity) ----------------------------

describe("TomteTalkStream (live)", () => {
  it("renders collapsed ToolFold and ThoughtFold instead of raw tool rows", () => {
    const transcript: Transcript = emptyTranscript("qwen4");
    transcript.thought = "pondering the roster";
    transcript.text = "hello <think>inner thought</think> world";
    transcript.plan = [{ content: "check gates", status: "completed" }];
    transcript.tools = [1, 2, 3].map((i) => ({
      call_id: `c${i}`,
      tool: "read",
      args_excerpt: `{"path":"f${i}.ts"}`,
      end: {
        ok: true,
        duration_ms: 10 * i,
        evidence: { summary: `read f${i}.ts` },
      },
    }));
    transcript.done = {
      ok: true,
      content: "",
      evidence: { diff_ref: "", tool_calls: 3, duration_ms: 1200 },
    };
    const html = renderToStaticMarkup(
      <TomteTalkStream
        liveKey="th_1"
        transcript={transcript}
        working={false}
        held={false}
        name="Nisse"
      />,
    );
    // The shared folds render, not the legacy raw dump. pinLatest keeps the
    // newest call visible and folds the earlier ones into one summary line.
    expect(html).toContain("data-tool-fold");
    expect(html).toContain("2 earlier");
    expect(html).toContain("data-tool-line");
    expect(html).toContain("data-thought-fold");
    expect(html).toContain("data-plan");
    expect(html).not.toContain("tomte-talk-tool-row");
    expect(html).not.toContain("tomte-talk-tools");
    // Inline <think> is extracted out of the streaming body.
    expect(html).toContain("world");
    expect(html).not.toContain("inner thought");
    // Done evidence chips.
    expect(html).toContain("data-done-row");
    expect(html).toContain("3 tools");
    expect(html).toContain("1200ms");
  });

  it("shows the working indicator with activity while a turn runs", () => {
    const transcript: Transcript = emptyTranscript("qwen4");
    transcript.tools = [
      {
        call_id: "c1",
        tool: "host_exec",
        args_excerpt: "",
        // No end frame: still running.
      },
    ];
    const html = renderToStaticMarkup(
      <TomteTalkStream
        liveKey="th_2"
        transcript={transcript}
        working={true}
        held={false}
        name="Nisse"
        startedAt={new Date(Date.now() - 5000).toISOString()}
      />,
    );
    expect(html).toContain("data-working");
    expect(html).toContain("running host_exec");
    // Elapsed time chip is present (started 5s ago).
    expect(html).toMatch(/data-working[\s\S]*?\d+s/);
  });

  it("renders the failed pill with the error when the turn errored", () => {
    const transcript: Transcript = emptyTranscript("qwen4");
    transcript.done = {
      ok: false,
      content: "",
      error: "harness crashed",
      evidence: { diff_ref: "", tool_calls: 0, duration_ms: 42 },
    };
    const html = renderToStaticMarkup(
      <TomteTalkStream
        liveKey="th_3"
        transcript={transcript}
        working={false}
        held={false}
        name="Nisse"
      />,
    );
    expect(html).toContain("failed");
    expect(html).toContain("harness crashed");
  });
});

// --- persisted Talk turns -------------------------------------------------------

describe("TomteTalkTurn (persisted)", () => {
  it("renders PlanList, ToolFold, and ThoughtFold around the reply", () => {
    const turn = makeTurn({
      thought: "the deep reasoning",
      plan: [{ content: "step one", status: "completed" }],
      tool_lines: [
        {
          ts: "",
          kind: "tool_start",
          payload: { call_id: "c1", tool: "read", args_excerpt: '{"p":1}' },
        },
        {
          ts: "",
          kind: "tool_end",
          payload: { call_id: "c1", ok: true, duration_ms: 9, evidence: {} },
        },
      ],
    });
    const tools = pairToolLines(turn);
    const html = renderToStaticMarkup(
      <TomteTalkTurn
        turn={turn}
        tools={tools}
        thought={mergeThoughtText(turn.thought ?? "", ["extracted"])}
      >
        <div className="msg-assistant md">reply body</div>
      </TomteTalkTurn>,
    );
    expect(html).toContain("data-tomte-talk-turn");
    expect(html).toContain("data-plan");
    expect(html).toContain("step one");
    expect(html).toContain("data-tool-fold");
    expect(html).toContain("data-thought-fold");
    expect(html).toContain("reply body");
    expect(html).not.toContain("tomte-talk-tool-row");
  });

  it("passes the reply through untouched for a running or unknown turn", () => {
    const running = makeTurn({ state: "running" });
    const htmlRunning = renderToStaticMarkup(
      <TomteTalkTurn turn={running} tools={[]} thought="">
        <div>streaming…</div>
      </TomteTalkTurn>,
    );
    expect(htmlRunning).toContain("streaming…");
    expect(htmlRunning).not.toContain("data-tool-fold");
    expect(htmlRunning).not.toContain("data-thought-fold");

    const htmlNull = renderToStaticMarkup(
      <TomteTalkTurn turn={null} tools={[]} thought="">
        <div>orphan reply</div>
      </TomteTalkTurn>,
    );
    expect(htmlNull).toContain("orphan reply");
    expect(htmlNull).not.toContain("data-tomte-talk-turn");
  });
});

describe("Terminal turns with no assistant reply (interrupted/stopped/error)", () => {
  function makeMsg(
    id: string,
    turnId: string,
    role: "user" | "assistant",
    text = "",
  ) {
    return {
      id,
      turn_id: turnId,
      role,
      text,
      attachments: null,
      created_at: "2026-12-01T00:00:00Z",
    };
  }

  it("noReplyNotice matches the honest copy for each terminal state", () => {
    expect(
      noReplyNotice(
        makeTurn({ state: "stopped", stop_reason: "server_restart" }),
      ),
    ).toBe("Interrupted by a server restart before replying.");
    expect(noReplyNotice(makeTurn({ state: "stopped", stop_reason: null }))).toBe(
      "Stopped before replying.",
    );
    expect(noReplyNotice(makeTurn({ state: "error" }))).toBe(
      "Stopped with an error before replying.",
    );
    expect(noReplyNotice(makeTurn({ state: "finished" }))).toBe(
      "Finished with no reply.",
    );
  });

  it("only stopped/error/finished turns count as terminal-no-reply", () => {
    expect(terminalTurnWithoutReply(makeTurn({ state: "stopped" }))).toBe(true);
    expect(terminalTurnWithoutReply(makeTurn({ state: "error" }))).toBe(true);
    expect(terminalTurnWithoutReply(makeTurn({ state: "finished" }))).toBe(true);
    expect(terminalTurnWithoutReply(makeTurn({ state: "running" }))).toBe(false);
  });

  it("collectNoReplyTurns maps terminal turns without replies to their LAST user message", () => {
    const stopped = makeTurn({ id: "t_stopped", state: "stopped", stop_reason: "server_restart" });
    const errored = makeTurn({ id: "t_error", state: "error" });
    const running = makeTurn({ id: "t_running", state: "running" });
    const answered = makeTurn({ id: "t_ok", state: "finished" });
    const turns = new Map(
      [stopped, errored, running, answered].map((t) => [t.id, t]),
    );
    const messages = [
      makeMsg("u1", "t_stopped", "user", "first"),
      makeMsg("u2", "t_stopped", "user", "second"),
      makeMsg("u3", "t_error", "user", "boom"),
      makeMsg("u4", "t_running", "user", "still working"),
      makeMsg("u5", "t_ok", "user", "hello"),
      makeMsg("a5", "t_ok", "assistant", "hi"),
    ];
    const hits = collectNoReplyTurns(messages, turns);
    expect(hits.size).toBe(2);
    expect(hits.get("t_stopped")!.id).toBe("u2"); // LAST user message of the turn
    expect(hits.get("t_error")!.id).toBe("u3");
    expect(hits.has("t_running")).toBe(false); // live turns are never no-reply
    expect(hits.has("t_ok")).toBe(false); // answered turns never no-reply
  });

  it("a stopped turn renders its tool folds, the honest notice, and Retry", () => {
    const turn = makeTurn({
      id: "t_stop",
      state: "stopped",
      stop_reason: "server_restart",
      tool_lines: [
        {
          ts: "",
          kind: "tool_start",
          payload: { call_id: "c1", tool: "read", args_excerpt: '{"p":1}' },
        },
        {
          ts: "",
          kind: "tool_end",
          payload: { call_id: "c1", ok: true, duration_ms: 3, evidence: {} },
        },
      ],
    });
    const html = renderToStaticMarkup(
      <TomteTalkTurn
        turn={turn}
        tools={pairToolLines(turn)}
        thought=""
        noReply
        onRetry={() => undefined}
      >
        <span />
      </TomteTalkTurn>,
    );
    expect(html).toContain("data-tool-fold"); // persisted tool calls still render
    expect(html).toContain("data-turn-no-reply=\"stopped\"");
    expect(html).toContain("Interrupted by a server restart before replying.");
    expect(html).toContain("data-turn-retry=\"t_stop\"");
    expect(html).toContain("Retry");
  });

  it("an error turn renders the error notice and Retry; clicking Retry re-sends", () => {
    const turn = makeTurn({ id: "t_err", state: "error" });
    const onRetry = vi.fn();
    const el = (
      <TomteTalkTurn turn={turn} tools={[]} thought="" noReply onRetry={onRetry}>
        <span />
      </TomteTalkTurn>
    );
    const html = renderToStaticMarkup(el);
    expect(html).toContain("data-turn-no-reply=\"error\"");
    expect(html).toContain("Stopped with an error before replying.");
    // Call the component directly so its element tree is walkable (JSX
    // creation is opaque to findElement).
    const tree = TomteTalkTurn({
      turn,
      tools: [],
      thought: "",
      noReply: true,
      onRetry,
    } as never);
    const btn = findElement(tree, (e) => e.props["data-turn-retry"] !== undefined);
    expect(btn).not.toBeNull();
    (btn!.props.onClick as () => void)();
    expect(onRetry).toHaveBeenCalledTimes(1);
  });

  it("a finished turn with no reply shows the quiet notice and NO retry", () => {
    const turn = makeTurn({ id: "t_fin", state: "finished" });
    const html = renderToStaticMarkup(
      <TomteTalkTurn
        turn={turn}
        tools={[]}
        thought=""
        noReply
        onRetry={() => undefined}
      >
        <span />
      </TomteTalkTurn>,
    );
    expect(html).toContain("data-turn-no-reply=\"finished\"");
    expect(html).toContain("Finished with no reply.");
    expect(html).not.toContain("data-turn-retry");
  });
});

// --- quick model roster switcher -------------------------------------------------

describe("TomteModelSwitcher", () => {
  const options = ["swarm1", "swarm2", "cyber1"];

  it("renders every live model option and the active selection", () => {
    const html = renderToStaticMarkup(
      <TomteModelSwitcher
        name="Nisse"
        options={options}
        value="swarm1"
        busy={false}
        onSwitch={() => {}}
      />,
    );
    for (const m of options) {
      expect(html).toContain(`<option value="${m}"`);
    }
    expect(html).toContain('value="swarm1" selected=""');
    expect(html).toContain("data-tomte-model-switch");
    expect(html).toContain('aria-label="Active model for Nisse"');
  });

  it("invokes onSwitch immediately with the selected model on change", () => {
    const onSwitch = vi.fn();
    const tree = TomteModelSwitcher({
      name: "Nisse",
      options,
      value: "swarm1",
      busy: false,
      onSwitch,
    });
    const select = findElement(tree, (el) => el.type === "select");
    expect(select).not.toBeNull();
    const onChange = select!.props.onChange as (ev: {
      target: { value: string };
    }) => void;
    onChange({ target: { value: "cyber1" } });
    expect(onSwitch).toHaveBeenCalledTimes(1);
    expect(onSwitch).toHaveBeenCalledWith("cyber1");
  });

  it("disables the select and shows the busy dot while saving", () => {
    const html = renderToStaticMarkup(
      <TomteModelSwitcher
        name="Nisse"
        options={options}
        value="swarm1"
        busy={true}
        onSwitch={() => {}}
      />,
    );
    expect(html).toContain("disabled");
    expect(html).toContain("data-tomte-model-busy");
  });
});

// --- Skills tab wiring -------------------------------------------------------

function makeTomteRecord(overrides: Partial<TomteRecord> = {}): TomteRecord {
  return {
    id: "t_nisse",
    name: "Nisse",
    role: "Frontend lane",
    soul_md: "Be kind.",
    project_ids: [],
    harness: "native",
    model: "swarm1",
    autonomy_level: "chores",
    loop_preset: "verify-fix",
    thread_id: "th_nisse",
    paused: false,
    mood: "done",
    evidence_chip: "ok",
    pending_holds: 0,
    pending_questions: 0,
    created_at: "2026-12-01T00:00:00Z",
    updated_at: "2026-12-01T00:00:00Z",
    ...overrides,
  };
}

type WorkspaceProps = Parameters<typeof TomteWorkspace>[0];

function makeWorkspaceProps(
  overrides: Partial<WorkspaceProps> = {},
): WorkspaceProps {
  const nisse = makeTomteRecord();
  return {
    tomtes: [nisse],
    selectedTomteId: nisse.id,
    detail: {
      tomte: nisse,
      held: [],
      questions: [],
      journal: [],
    },
    detailLoading: false,
    projects: [],
    harnesses: [],
    endpoints: [],
    models: ["swarm1"],
    defaultModel: "swarm1",
    talkMessages: [],
    createOpen: false,
    onCloseCreate: () => {},
    onOpenCreate: () => {},
    onRefreshTomte: async () => {},
    onCreateTomte: async (req) =>
      makeTomteRecord({ id: "t_created", name: req.name }),
    onUpdateTomte: async (id) => makeTomteRecord({ id }),
    onDeleteTomte: async () => {},
    onPauseTomte: async () => {},
    onWakeTomte: async () => {},
    onRunNow: async () => {},
    onEscalate: async () => ({
      thread: {
        id: "th_escalated",
        project_id: "p_1",
        title: "Escalated",
        branch: "",
        base_branch: "",
        worktree_path: "",
        session: null,
        created_at: "2026-12-01T00:00:00Z",
      },
      project_id: "p_1",
      url_hash: "abc",
    }),
    onOpenEscalated: () => {},
    onDecideHeld: async () => {},
    onAnswerQuestion: async () => {},
    onSendTalk: async () => {},
    onStopTalk: async () => {},
    onSelectTomte: () => {},
    ...overrides,
  };
}

describe("TomteWorkspace Talk-first & Skills tabs", () => {
  it("renders tabs in Talk-first order: Talk, Autonomous Log, Needs You, Playbooks, Soul & Schedule", () => {
    const html = renderToStaticMarkup(<TomteWorkspace {...makeWorkspaceProps()} />);
    expect(html).toContain('data-tomte-tab="skills"');
    expect(html).toContain(
      'class="tomte-tab tomte-tab-quiet" data-tomte-tab="skills" aria-selected="false"',
    );
    const talkIdx = html.indexOf('data-tomte-tab="talk"');
    const logIdx = html.indexOf('data-tomte-tab="log"');
    const needsIdx = html.indexOf('data-tomte-tab="needs"');
    const skillsIdx = html.indexOf('data-tomte-tab="skills"');
    const soulIdx = html.indexOf('data-tomte-tab="soul"');
    expect(talkIdx).toBeGreaterThan(-1);
    expect(logIdx).toBeGreaterThan(talkIdx);
    expect(needsIdx).toBeGreaterThan(logIdx);
    expect(skillsIdx).toBeGreaterThan(needsIdx);
    expect(soulIdx).toBeGreaterThan(skillsIdx);
  });

  it("defaults to the Talk panel with inline needs banner when a hold is pending", () => {
    const heldTomte = makeTomteRecord({
      mood: "needs_you",
      pending_holds: 1,
      pending_questions: 0,
    });
    const html = renderToStaticMarkup(
      <TomteWorkspace
        {...makeWorkspaceProps({
          tomtes: [heldTomte],
          detail: {
            tomte: heldTomte,
            held: [
              {
                id: "dec_1",
                thread_id: heldTomte.thread_id,
                session_id: "s_1",
                mode: "standard",
                created_at: "2026-12-01T00:00:00Z",
                tool: "shell",
                args: { command: "git push origin main" },
                tier: "high",
                rule: "git_push",
                reason: "git push origin main",
                status: "pending",
              },
            ],
            questions: [],
            journal: [],
          },
        })}
      />,
    );
    expect(html).toContain('data-tomte-tab="talk" aria-selected="true"');
    expect(html).toContain('data-tomte-panel="talk"');
    expect(html).toContain("data-tomte-needs-banner");
    expect(html).toContain("1 held — Review");
    expect(html).toContain("data-tomte-talk-input");
    expect(html).not.toContain('data-tomte-panel="needs"');
  });

  it("maps legacy ?tomteTab=journal seed to the Autonomous Log panel", () => {
    vi.stubGlobal("window", { location: { search: "?tomteTab=journal" } });
    try {
      const html = renderToStaticMarkup(
        <TomteWorkspace {...makeWorkspaceProps()} />,
      );
      expect(html).toContain('data-tomte-tab="log" aria-selected="true"');
      expect(html).toContain('data-tomte-panel="log"');
      expect(html).not.toContain('data-tomte-panel="talk"');
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("seeding the skills tab renders the Skills panel wired to the active Tomte", () => {
    vi.stubGlobal("window", { location: { search: "?tomteTab=skills" } });
    try {
      const nisse = makeTomteRecord();
      const odin = makeTomteRecord({
        id: "t_odin",
        name: "Odin",
        thread_id: "th_odin",
      });
      const html = renderToStaticMarkup(
        <TomteWorkspace
          {...makeWorkspaceProps({
            tomtes: [nisse, odin],
            detail: { tomte: nisse, held: [], questions: [], journal: [] },
          })}
        />,
      );
      expect(html).toContain('data-tomte-panel="skills"');
      // The panel is the standalone TomteSkillsPanel (data hook from PR #124),
      // scoped to the active Tomte with the full roster available for scope labels.
      expect(html).toContain("data-tomte-skills-panel");
      expect(html).toContain("Playbooks and checklists for Nisse");
      expect(html).toContain('data-tomte-tab="skills" aria-selected="true"');
      expect(html).toContain(
        'class="tomte-tab tomte-tab-quiet active" data-tomte-tab="skills"',
      );
      // Only one panel body is mounted at a time.
      expect(html).not.toContain('data-tomte-panel="log"');
      expect(html).not.toContain('data-tomte-panel="soul"');
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("renders the talk panel by default when no tab seed is present", () => {
    const html = renderToStaticMarkup(
      <TomteWorkspace {...makeWorkspaceProps()} />,
    );
    expect(html).toContain('data-tomte-panel="talk"');
    expect(html).not.toContain('data-tomte-panel="skills"');
  });

  it("does not trigger client-side listMessages during static SSR render", () => {
    const listMessages = vi
      .spyOn(api, "listMessages")
      .mockResolvedValue({ thread_id: "th_nisse", messages: [], turns: [] });
    const html = renderToStaticMarkup(
      <TomteWorkspace {...makeWorkspaceProps()} />,
    );
    expect(html).toContain('data-tomte-panel="talk"');
    expect(listMessages).not.toHaveBeenCalled();
    listMessages.mockRestore();
  });
});
describe("compact hero + collapsible details tray (UX Simplification)", () => {
  it("keeps the details tray collapsed by default with only essentials in the hero", () => {
    const html = renderToStaticMarkup(
      <TomteWorkspace {...makeWorkspaceProps()} />,
    );
    // Collapsed by default: the bells and whistles are not rendered at all.
    expect(html).not.toContain("data-tomte-details-tray");
    // Pause/Resume now lives in the header beside Run (P2 #16), not the tray.
    expect(html).toContain("data-tomte-pause-toggle");
    expect(html).not.toContain("data-tomte-escalate-open");
    // Essentials stay front-and-center.
    expect(html).toContain("data-tomte-run-now");
    expect(html).toContain("data-tomte-details-toggle");
    expect(html).toContain('aria-expanded="false"');
    expect(html).toContain("tomte-hero-name");
    expect(html).toContain("tomte-mood-label");
  });

  it("exposes a working details toggle in the hero", () => {
    const props = makeWorkspaceProps();
    // renderToStaticMarkup works without a DOM renderer; assert the toggle
    // contract in the rendered markup (closed by default, aria-expanded).
    const html = renderToStaticMarkup(<TomteWorkspace {...props} />);
    expect(html).toContain("data-tomte-details-toggle");
    expect(html).toContain('aria-expanded="false"');
    expect(html).toContain("Details");
    // Run (primary action) stays visible in the compact hero.
    expect(html).toContain("data-tomte-run-now");
  });

  it("shortens the Log tab label but keeps every tab data hook", () => {
    const html = renderToStaticMarkup(
      <TomteWorkspace {...makeWorkspaceProps()} />,
    );
    expect(html).toContain("<span>Log</span>");
    expect(html).not.toContain("<span>Autonomous Log</span>");
    for (const tab of ["talk", "log", "needs", "skills", "soul"]) {
      expect(html).toContain(`data-tomte-tab="${tab}"`);
    }
  });
});

describe("multi-time daily schedules (Round 2)", () => {
  it("normalizeTimesOfDay dedupes, sorts, validates, and falls back", () => {
    expect(
      normalizeTimesOfDay({ type: "fixed_time", times_of_day: ["16:00", "07:30", "07:30"] }),
    ).toEqual(["07:30", "16:00"]);
    expect(normalizeTimesOfDay({ type: "fixed_time", time_of_day: "08:30" })).toEqual([
      "08:30",
    ]);
    expect(normalizeTimesOfDay({ type: "fixed_time" })).toEqual(["06:00"]);
    expect(
      normalizeTimesOfDay({ type: "fixed_time", times_of_day: ["24:00", "7:30", "nope", ""] }),
    ).toEqual(["07:30"]);
    expect(
      normalizeTimesOfDay({ type: "fixed_time", times_of_day: ["25:00", "nope"] }),
    ).toEqual(["06:00"]);
  });

  it("MAX_TIMES_OF_DAY caps the editor at 12", () => {
    expect(MAX_TIMES_OF_DAY).toBe(12);
  });
});

// --- harness-aware model options (Tomte create + edit) ------------------------
//
// Kit QA (prod :7778): selecting antigravity on a Tomte still listed the local
// endpoint models. The pickers must show the chosen harness's own catalog and
// never the local roster.

describe("harnessUsesEndpoint", () => {
  it("routes native and opencode through the Workbench endpoint", () => {
    expect(harnessUsesEndpoint("native")).toBe(true);
    expect(harnessUsesEndpoint("opencode")).toBe(true);
    expect(harnessUsesEndpoint("")).toBe(true);
  });

  it("does not route external provider harnesses", () => {
    expect(harnessUsesEndpoint("antigravity")).toBe(false);
    expect(harnessUsesEndpoint("claude-code")).toBe(false);
    expect(harnessUsesEndpoint("codex")).toBe(false);
  });
});

describe("tomteModelOptions", () => {
  const localModels = ["qwen4", "primary-swarm", "cyber1"];
  const endpoints = [makeEndpoint("ep_local", localModels)];

  it("switching native -> antigravity lists the harness's models, not the local roster", () => {
    const antigravityModels = [
      { value: "gemini-4-neon", name: "Gemini 4 Neon" },
      { value: "cyber-frost", name: "Cyber Frost" },
    ];
    const options = tomteModelOptions(
      "antigravity",
      antigravityModels,
      localModels,
      endpoints,
      "ep_local",
      "qwen4",
    );
    expect(options).toEqual(["gemini-4-neon", "cyber-frost"]);
    expect(options).not.toContain("qwen4");
    expect(options).not.toContain("primary-swarm");
  });

  it("switching back to native restores the local roster", () => {
    const options = tomteModelOptions(
      "native",
      null,
      localModels,
      endpoints,
      "ep_local",
      "qwen4",
    );
    expect(options).toEqual(["qwen4", "primary-swarm", "cyber1"]);
    expect(options).not.toContain("gemini-4-neon");
  });

  it("an antigravity catalog that has not loaded stays empty (harness default only)", () => {
    expect(
      tomteModelOptions("antigravity", null, localModels, endpoints, "ep_local", ""),
    ).toEqual([]);
    expect(
      tomteModelOptions("claude-code", [], localModels, endpoints, "ep_local", ""),
    ).toEqual([]);
  });

  it("dedupes and drops blank catalog values", () => {
    expect(
      tomteModelOptions(
        "antigravity",
        [
          { value: "gemini-4-neon", name: "a" },
          { value: "gemini-4-neon", name: "a dup" },
          { value: "  ", name: "blank" },
          { value: "", name: "empty" },
        ],
        localModels,
        endpoints,
        "",
        "",
      ),
    ).toEqual(["gemini-4-neon"]);
  });
});

describe("resolveQuickModelUpdate", () => {
  const endpoints = [makeEndpoint("ep_local", ["qwen4"])];

  it("pairs a local model with its endpoint on endpoint harnesses", () => {
    expect(resolveQuickModelUpdate("qwen4", endpoints, true)).toEqual({
      model: "qwen4",
      endpoint_id: "ep_local",
    });
  });

  it("never pins an endpoint for an external harness", () => {
    expect(resolveQuickModelUpdate("qwen4", endpoints, false)).toEqual({
      model: "qwen4",
    });
    expect(resolveQuickModelUpdate("gemini-4-neon", endpoints, false)).toEqual({
      model: "gemini-4-neon",
    });
  });
});

describe("talkKeyDownAction (Enter-to-send keydown contract)", () => {
  const idle = { running: false, sendKey: "enter" as const };
  const working = { running: true, sendKey: "enter" as const };
  const enter = { key: "Enter" };

  it("idle + plain Enter submits as a normal send (mode undefined)", () => {
    expect(talkKeyDownAction(enter, idle)).toEqual({
      submit: true,
      mode: undefined,
    });
  });

  it("working + plain Enter submits as a queued follow-up (mode 'queue')", () => {
    expect(talkKeyDownAction(enter, working)).toEqual({
      submit: true,
      mode: "queue",
    });
  });

  it("working + Alt/Ctrl/Cmd+Enter submits as a steer", () => {
    for (const mod of [
      { altKey: true },
      { ctrlKey: true },
      { metaKey: true },
    ]) {
      expect(talkKeyDownAction({ ...enter, ...mod }, working)).toEqual({
        submit: true,
        mode: "steer",
      });
    }
  });

  it("idle + Alt/Ctrl/Cmd+Enter is a plain send (no turn exists to steer)", () => {
    expect(talkKeyDownAction({ ...enter, altKey: true }, idle)).toEqual({
      submit: true,
      mode: undefined,
    });
  });

  it("Shift+Enter inserts a newline and never submits", () => {
    expect(talkKeyDownAction({ ...enter, shiftKey: true }, idle)).toEqual({
      submit: false,
    });
    expect(talkKeyDownAction({ ...enter, shiftKey: true }, working)).toEqual({
      submit: false,
    });
  });

  it("mid-IME Enter (isComposing) is ignored entirely", () => {
    expect(talkKeyDownAction({ ...enter, isComposing: true }, idle)).toBeNull();
    expect(
      talkKeyDownAction({ ...enter, isComposing: true }, working),
    ).toBeNull();
  });

  it("non-Enter keys are ignored entirely", () => {
    expect(talkKeyDownAction({ key: "a" }, idle)).toBeNull();
    expect(talkKeyDownAction({ key: "Escape" }, working)).toBeNull();
  });

  it("'mod-enter' preference: plain Enter inserts a newline, Ctrl/Cmd+Enter sends", () => {
    const modIdle = { running: false, sendKey: "mod-enter" as const };
    const modWorking = { running: true, sendKey: "mod-enter" as const };
    expect(talkKeyDownAction(enter, modIdle)).toEqual({ submit: false });
    // The preference only relaxes the idle send key; while a turn runs a
    // plain Enter still queues (sendMode.resolveEnterAction: running wins).
    expect(talkKeyDownAction(enter, modWorking)).toEqual({
      submit: true,
      mode: "queue",
    });
    expect(talkKeyDownAction({ ...enter, ctrlKey: true }, modIdle)).toEqual({
      submit: true,
      mode: undefined,
    });
    expect(talkKeyDownAction({ ...enter, metaKey: true }, modIdle)).toEqual({
      submit: true,
      mode: undefined,
    });
    // Ctrl/Cmd+Enter while working steers, exactly like the "enter" preference.
    expect(talkKeyDownAction({ ...enter, ctrlKey: true }, modWorking)).toEqual({
      submit: true,
      mode: "steer",
    });
  });
});

describe("inline approvals strip in Talk (data-tomte-talk-approvals)", () => {
  const heldRecord = (id: string) => ({
    id,
    thread_id: "th_nisse",
    session_id: "s_1",
    mode: "standard" as const,
    created_at: "2026-12-01T00:00:00Z",
    tool: "shell",
    args: { command: "git push origin main" },
    tier: "high" as const,
    rule: "git_push",
    reason: "git push origin main",
    status: "pending" as const,
  });

  const pendingQuestion = (id: string) => ({
    id,
    thread_id: "th_nisse",
    questions: [{ id: "qi_1", question: "Ship it?", allowCustom: false }],
    status: "pending" as const,
    expires_at: "2026-12-01T01:00:00Z",
    created_at: "2026-12-01T00:00:00Z",
  });

  it("renders held cards and questions inline in Talk right above the composer", () => {
    const heldTomte = makeTomteRecord({ pending_holds: 1, pending_questions: 1 });
    const html = renderToStaticMarkup(
      <TomteWorkspace
        {...makeWorkspaceProps({
          tomtes: [heldTomte],
          detail: {
            tomte: heldTomte,
            held: [heldRecord("dec_1")],
            questions: [pendingQuestion("uq_1")],
            journal: [],
          },
        })}
      />,
    );
    // The strip exists in the Talk panel with a live count of both items.
    expect(html).toContain("data-tomte-talk-approvals");
    expect(html).toContain("Needs your approval (2)");
    // HeldCardView and QuestionCard render inline inside the strip.
    expect(html).toContain('data-held-card="dec_1"');
    expect(html).toContain('data-question-card="uq_1"');
    // It sits in the Talk panel above the composer, not the Needs tab.
    const stripIdx = html.indexOf("data-tomte-talk-approvals");
    const inputIdx = html.indexOf("data-tomte-talk-input");
    expect(stripIdx).toBeGreaterThan(-1);
    expect(stripIdx).toBeLessThan(inputIdx);
    expect(html).not.toContain('data-tomte-panel="needs"');
  });

  it("renders nothing when there are no pending holds or questions", () => {
    const html = renderToStaticMarkup(
      <TomteWorkspace {...makeWorkspaceProps()} />,
    );
    expect(html).toContain('data-tomte-panel="talk"');
    expect(html).not.toContain("data-tomte-talk-approvals");
    expect(html).not.toContain("Needs your approval");
  });

  it("renders a pending SecretRequestCard inline in Talk and counts it in the header", () => {
    const secretTomte = makeTomteRecord();
    const html = renderToStaticMarkup(
      <TomteWorkspace
        {...makeWorkspaceProps({
          tomtes: [secretTomte],
          detail: {
            tomte: secretTomte,
            held: [],
            questions: [],
            journal: [],
            secret_requests: [
              {
                id: "sr_1",
                thread_id: "th_nisse",
                label: "Vault token",
                reason: "Needed for deploy",
                placeholder: "Enter secret value…",
                status: "pending",
                expires_at: "2026-12-01T01:00:00Z",
                created_at: "2026-12-01T00:00:00Z",
              },
            ],
          },
        })}
      />,
    );
    // SecretRequestCard (data-secret-card) renders inside the Talk strip.
    expect(html).toContain("data-tomte-talk-approvals");
    expect(html).toContain('data-secret-card="sr_1"');
    // It counts toward the "Needs your approval" header count.
    expect(html).toContain("Needs your approval (1)");
    const stripIdx = html.indexOf("data-tomte-talk-approvals");
    const cardIdx = html.indexOf('data-secret-card="sr_1"');
    expect(stripIdx).toBeGreaterThan(-1);
    expect(cardIdx).toBeGreaterThan(stripIdx);
    expect(html).not.toContain('data-tomte-panel="needs"');
  });

  it("does not count resolved secret requests", () => {
    const secretTomte = makeTomteRecord();
    const html = renderToStaticMarkup(
      <TomteWorkspace
        {...makeWorkspaceProps({
          tomtes: [secretTomte],
          detail: {
            tomte: secretTomte,
            held: [],
            questions: [],
            journal: [],
            secret_requests: [
              {
                id: "sr_done",
                thread_id: "th_nisse",
                label: "Old token",
                reason: "",
                placeholder: "",
                status: "submitted",
                expires_at: "2026-12-01T01:00:00Z",
                created_at: "2026-12-01T00:00:00Z",
              },
            ],
          },
        })}
      />,
    );
    expect(html).not.toContain("data-tomte-talk-approvals");
    expect(html).not.toContain("data-secret-card");
  });
});

// --- Full-suite polish PR 3: plain English, pause/controls, exec summary ----

describe("TomteWorkspace plain-English polish (P2 #15, #16, #17)", () => {
  it("leaks no D57, workbench-opsd, or raw enum codes in rendered copy", () => {
    const html = renderToStaticMarkup(
      <TomteWorkspace {...makeWorkspaceProps()} />,
    );
    expect(html).not.toContain("D57");
    expect(html).not.toContain("workbench-opsd");
    expect(html).not.toContain(">ask_first<");
    expect(html).not.toContain("ask_first —");
    expect(html).not.toContain(">Soul Markdown<");
    // Plain-language titles are present in the create form instead.
    vi.stubGlobal("window", { location: { search: "" } });
    try {
      const createHtml = renderToStaticMarkup(
        <TomteWorkspace
          {...makeWorkspaceProps({ tomtes: [], createOpen: true })}
        />,
      );
      expect(createHtml).toContain("Ask before acting");
      expect(createHtml).toContain("Verify &amp; fix");
      expect(createHtml).toContain("Build, review &amp; fix");
      expect(createHtml).not.toContain("workbench-opsd");
      expect(createHtml).not.toContain("D57");
      expect(createHtml).not.toContain(">Soul Markdown<");
    } finally {
      vi.unstubAllGlobals();
    }
  });

  it("shows a single lowercase paused badge (never done + paused) with Pause/Resume beside Run", () => {
    const pausedTomte = makeTomteRecord({ paused: true, mood: "done" });
    const html = renderToStaticMarkup(
      <TomteWorkspace
        {...makeWorkspaceProps({
          tomtes: [pausedTomte],
          detail: { tomte: pausedTomte, held: [], questions: [], journal: [] },
        })}
      />,
    );
    // The header shows the lifecycle Pause/Resume control next to Run.
    const runIdx = html.indexOf("data-tomte-run-now");
    const pauseIdx = html.indexOf("data-tomte-pause-toggle");
    expect(runIdx).toBeGreaterThan(-1);
    expect(pauseIdx).toBeGreaterThan(-1);
    expect(html).toContain("Resume");
    // Exactly one operational status badge, and it is the lowercase paused pill
    // (matching working/asleep/done and E2E selector .pill-muted -> "paused").
    const badges = [...html.matchAll(/data-tomte-status-badge="([^"]+)"/g)].map(
      (m) => m[1],
    );
    expect(badges).toEqual(["paused"]);
    expect(html).toContain(">paused<");
    expect(html).not.toContain(">Paused<");
    // The mood badge (and its "done" copy) is suppressed while paused.
    expect(html).not.toContain('data-tomte-status-badge="mood"');
  });

  it("keeps execution summary and submitted fixed_time schedule in 06:00 parity on empty times", () => {
    for (const rawTimes of [[""], ["   ", ""], ["", "9:05", "09:05"]]) {
      const submitted = buildScheduleInput("fixed_time", 60, rawTimes, [1, 3]);
      expect(submitted).not.toBeNull();
      const expectedTimesText = submitted!.times_of_day!.join(" and ");
      const summary = formatExecutionSummary({
        scheduleKind: "fixed_time",
        timesOfDay: rawTimes,
        weekdays: [1, 3],
        projectCount: 1,
        autonomy: "chores",
      });
      expect(describeSchedule("fixed_time", { timesOfDay: rawTimes, weekdays: [1, 3] })).toBe(
        `Runs Mon, Wed at ${expectedTimesText}`,
      );
      expect(summary).toContain(`Runs Mon, Wed at ${expectedTimesText}`);
    }
    expect(buildScheduleInput("fixed_time", 60, [""], [])?.times_of_day).toEqual([
      "06:00",
    ]);
    expect(loopPresetLabel("custom-nightly")).toBe(
      "Custom loop (custom-nightly)",
    );
  });

  it("keeps exactly one Pause/Resume control in the whole workspace", () => {
    const html = renderToStaticMarkup(
      <TomteWorkspace {...makeWorkspaceProps()} />,
    );
    const toggles = [...html.matchAll(/data-tomte-pause-toggle/g)];
    expect(toggles).toHaveLength(1);
    expect(html).toContain("Pause");
    // It renders before the collapsed Details tray content: hero actions
    // carry Run then Pause, in that order.
    expect(html.indexOf("data-tomte-run-now")).toBeLessThan(
      html.indexOf("data-tomte-pause-toggle"),
    );
  });

  it("renders the plain-English execution summary above Create Tomte", () => {
    vi.stubGlobal("window", { location: { search: "" } });
    try {
      const html = renderToStaticMarkup(
        <TomteWorkspace
          {...makeWorkspaceProps({ tomtes: [], createOpen: true })}
        />,
      );
      const summaryIdx = html.indexOf("data-tomte-exec-summary");
      const createIdx = html.indexOf("data-tomte-create-submit");
      expect(summaryIdx).toBeGreaterThan(-1);
      expect(createIdx).toBeGreaterThan(summaryIdx);
      // First preset (Nisse) preselects a weekday schedule + chores autonomy.
      expect(html).toContain("Runs Mon, Tue, Wed, Thu, Fri at 06:00");
      expect(html).toContain("Handles small chores autonomously");
    } finally {
      vi.unstubAllGlobals();
    }
  });
});
