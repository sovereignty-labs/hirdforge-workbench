// Wave 3.5 Fix PR B — first-run onboarding, Git-URL projects & copy hygiene.
//
// Vitest runs in Node (no jsdom) in this repo, so component assertions use
// react-dom/server's renderToStaticMarkup against NewForms (which pulls in
// only types from ./api, so the import is side-effect free), and the
// pickDefaultHarness contract is exercised directly as a pure helper.

import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import {
  canDismissRailDialog,
  decodeEndpointModelOption,
  discoveredChatModelOptions,
  discoveredChatModels,
  encodeEndpointModelOption,
  harnessDefaultModelLabel,
  harnessUsesEndpoint,
  isDefaultThreadTitle,
  pickDefaultHarness,
  resolveRefreshedSelection,
  runAddProjectFlow,
  SMART_DEFAULT_HARNESS_ORDER,
  threadDisplayTitle,
  type AddProjectFlowDeps,
} from "./appShared";
import { restoreProjectThread } from "./focusState";
import { defaultAutotileState, enterTiledWithPair, exitTiledMode } from "./autotileState";
import appSource from "./App.tsx?raw";
import newFormsSource from "./NewForms.tsx?raw";
import themeCssSource from "./theme.css?raw";
import { ApiError, type HarnessInfo, type InferenceEndpoint, type Project, type Thread } from "./api";
import {
  canBrowserReauth,
  HarnessCompatBadge,
  HarnessRow,
} from "./SettingsSections";
import { HarnessReauthPanel } from "./HarnessReauthPanel";
import { NewProjectForm, NewThreadForm } from "./NewForms";

function harness(
  id: string,
  status = "ready",
  auth_configured: boolean | undefined = id !== "native" && status === "ready"
    ? true
    : undefined,
): HarnessInfo {
  return {
    id,
    name: id,
    driver: "test",
    status,
    ...(auth_configured !== undefined ? { auth_configured } : {}),
  };
}

function endpoint(
  id: string,
  models: string[] = ["worker"],
): InferenceEndpoint {
  return {
    id,
    name: `ep-${id}`,
    base_url: "https://example.invalid/v1",
    auth_ref: "auth_ref",
    created_at: "2026-01-01T00:00:00Z",
    models,
  };
}

describe("pickDefaultHarness", () => {
  it("returns native when at least one usable inference endpoint is configured", () => {
    expect(pickDefaultHarness([harness("claude-code")], [endpoint("ep1")])).toBe(
      "native",
    );
    // A 0-model endpoint does not count as usable; fall through to the ready CLI.
    expect(
      pickDefaultHarness([harness("claude-code")], [endpoint("ep_empty", [])]),
    ).toBe("claude-code");
  });

  it("returns native when endpoints is null even with a ready CLI harness", () => {
    expect(pickDefaultHarness([harness("claude-code")], null)).toBe(
      "claude-code",
    );
    // sanity: null endpoints + zero harnesses still native
    expect(pickDefaultHarness(null, null)).toBe("native");
  });

  it("picks the first ready non-native CLI harness when no endpoints exist", () => {
    const list = [
      harness("native"),
      harness("claude-code", "missing_auth"),
      harness("antigravity"),
      harness("opencode"),
    ];
    expect(pickDefaultHarness(list, [])).toBe("antigravity");
  });

  it("skips native, endpoint-dependent harnesses (via uses_endpoint or opencode fallback), and not-ready harnesses", () => {
    const list = [harness("native"), harness("opencode", "error")];
    expect(pickDefaultHarness(list, [])).toBe("native");
    // Even when opencode is ready + authenticated, it routes through Workbench's
    // inference endpoint and must never be chosen when zero endpoints exist.
    expect(pickDefaultHarness([harness("native"), harness("opencode", "ready", true)], [])).toBe(
      "native",
    );

    // Custom ACP harness with server-stamped uses_endpoint: true must NEVER be
    // selected without an inference endpoint, even though its id is not hardcoded.
    const customEndpointAcp: HarnessInfo = {
      ...harness("custom-acp", "ready", true),
      driver: "acp",
      uses_endpoint: true,
    };
    const customProviderAcp: HarnessInfo = {
      ...harness("custom-provider", "ready", true),
      driver: "acp",
      uses_endpoint: false,
    };
    expect(harnessUsesEndpoint(customEndpointAcp)).toBe(true);
    expect(harnessUsesEndpoint("custom-acp", [customEndpointAcp])).toBe(true);
    expect(harnessUsesEndpoint(customProviderAcp)).toBe(false);
    expect(harnessUsesEndpoint("custom-provider", [customProviderAcp])).toBe(false);
    // Server-stamped uses_endpoint: false overrides legacy hardcoded fallback.
    expect(
      harnessUsesEndpoint("opencode", [
        { ...harness("opencode", "ready", true), uses_endpoint: false },
      ]),
    ).toBe(false);

    expect(pickDefaultHarness([harness("native"), customEndpointAcp], [])).toBe(
      "native",
    );
    expect(
      pickDefaultHarness(
        [harness("native"), customEndpointAcp, customProviderAcp],
        [],
      ),
    ).toBe("custom-provider");
  });

  it("falls back to native when harnesses are null or empty", () => {
    expect(pickDefaultHarness([], [])).toBe("native");
    expect(pickDefaultHarness(undefined, undefined)).toBe("native");
  });

  it("skips ready CLI harnesses that advertise sign-in without credentials", () => {
    // ci / e2e regression: on a host where agy/opencode are installed but
    // not signed in, auto-defaulting a bare thread to them landed the UI on
    // a harness whose model catalog probe 400s ("Antigravity authenticate
    // (oauth-personal): No browser is available"). reauth_mode without
    // auth_configured must never be auto-selected.
    const signedOut: HarnessInfo = {
      ...harness("antigravity"),
      reauth_mode: "oauth",
      auth_configured: false,
    };
    expect(pickDefaultHarness([harness("native"), signedOut], [])).toBe("native");
    // ...but a signed-in CLI harness, or one with no advertised sign-in
    // flow, stays eligible (real first-run detection must keep working).
    const signedIn: HarnessInfo = {
      ...harness("claude-code"),
      reauth_mode: "oauth",
      auth_configured: true,
    };
    expect(pickDefaultHarness([harness("native"), signedIn], [])).toBe("claude-code");
    expect(pickDefaultHarness([harness("native"), harness("codex-cli")], [])).toBe("codex-cli");

    // Realistic Go omitempty payload: an unauthenticated / unprobed CLI such as
    // gemini-cli omits auth_configured and reauth_mode completely. It must NEVER
    // be auto-selected or beat an affirmatively authenticated claude-code.
    const unprobedGemini: HarnessInfo = {
      id: "gemini-cli",
      name: "Gemini CLI",
      driver: "oss-cli",
      status: "ready",
    };
    expect(
      pickDefaultHarness(
        [harness("native"), unprobedGemini, signedIn],
        [],
      ),
    ).toBe("claude-code");
    expect(
      pickDefaultHarness([harness("native"), unprobedGemini], []),
    ).toBe("native");
  });

  // Wave 3.6 P1-7: the preference order must match the server's
  // smartDefaultHarnessOrder (cmd/workbench-server/threads.go), not list
  // order / alphabetical order from /api/v1/harnesses.
  it("mirrors the server preference order regardless of input order", () => {
    expect(SMART_DEFAULT_HARNESS_ORDER).toEqual([
      "codex-cli",
      "gemini-cli",
      "claude-code",
      "antigravity",
      "opencode",
    ]);
    expect(
      pickDefaultHarness(
        [harness("antigravity"), harness("codex-cli")],
        [],
      ),
    ).toBe("codex-cli");
    expect(
      pickDefaultHarness(
        [harness("opencode"), harness("claude-code")],
        [],
      ),
    ).toBe("claude-code");
    expect(
      pickDefaultHarness(
        [harness("gemini-cli"), harness("claude-code"), harness("codex-cli")],
        [],
      ),
    ).toBe("codex-cli");
  });

  it("still skips signed-out harnesses while walking the preference order", () => {
    const signedOutCodex: HarnessInfo = {
      ...harness("codex-cli"),
      reauth_mode: "oauth",
      auth_configured: false,
    };
    // codex-cli is signed out, so the preference falls through to
    // claude-code — not to the first list entry.
    expect(
      pickDefaultHarness(
        [signedOutCodex, harness("claude-code"), harness("antigravity")],
        [],
      ),
    ).toBe("claude-code");
  });

  it("falls back to an unranked ready non-native harness, then native", () => {
    expect(
      pickDefaultHarness(
        [harness("native"), harness("mystery-cli")],
        [],
      ),
    ).toBe("mystery-cli");
    expect(pickDefaultHarness([harness("native")], [])).toBe("native");
  });
});

// Wave 3.6 — honest model pill for external CLI harnesses.
describe("harnessDefaultModelLabel", () => {
  const list: HarnessInfo[] = [
    { id: "native", name: "native", driver: "native", status: "ready" },
    { id: "codex-cli", name: "Codex CLI", driver: "codex", status: "ready" },
    { id: "claude-code", name: "Claude Code", driver: "acp", status: "ready" },
  ];

  it("names the harness instead of the native server's default model", () => {
    expect(harnessDefaultModelLabel("codex-cli", list)).toBe("Codex CLI default");
    expect(harnessDefaultModelLabel("claude-code", list)).toBe("Claude Code default");
  });

  it("falls back to 'CLI default' when the harness has no display name", () => {
    expect(harnessDefaultModelLabel("mystery-cli", list)).toBe("CLI default");
    expect(harnessDefaultModelLabel("mystery-cli", null)).toBe("CLI default");
  });

  it("keeps 'server default' for native / empty harness ids", () => {
    expect(harnessDefaultModelLabel("native", list)).toBe("server default");
    expect(harnessDefaultModelLabel("", list)).toBe("server default");
    expect(harnessDefaultModelLabel(null, list)).toBe("server default");
  });
});

// Wave 3.6 P1-8 — honest capability badges in Settings -> Harnesses.
describe("HarnessCompatBadge", () => {
  it("shows the CLI compatibility chip for a zero-tool non-native harness", () => {
    const h: HarnessInfo = {
      id: "codex-cli",
      name: "Codex CLI",
      driver: "codex",
      status: "ready",
      builtin_mcp_tools: 0,
    };
    const markup = renderToStaticMarkup(<HarnessCompatBadge h={h} />);
    expect(markup).toContain("CLI compatibility");
    expect(markup).toContain('data-harness-cli-compat="codex-cli"');
    expect(markup).toContain("No per-turn Workbench MCP bridge");
  });

  it("treats a missing tool count as zero and shows the CLI compatibility chip", () => {
    // (h.builtin_mcp_tools ?? 0) === 0: an unreported count counts as no
    // bridge, exactly like an explicit zero.
    const h: HarnessInfo = {
      id: "some-cli",
      name: "Some CLI",
      driver: "cli",
      status: "ready",
    };
    const markup = renderToStaticMarkup(<HarnessCompatBadge h={h} />);
    expect(markup).toContain("CLI compatibility");
    expect(markup).toContain('data-harness-cli-compat="some-cli"');
  });

  it("keeps the workbench MCP chip for ACP harnesses with bridged tools", () => {
    const h: HarnessInfo = {
      id: "antigravity",
      name: "Antigravity",
      driver: "acp",
      status: "ready",
      builtin_mcp_tools: 12,
    };
    const markup = renderToStaticMarkup(<HarnessCompatBadge h={h} />);
    expect(markup).toContain("workbench MCP · 12 tools");
    expect(markup).not.toContain("CLI compatibility");
  });

  it("keeps the built-in chip for native and renders nothing for not-installed harnesses", () => {
    const native: HarnessInfo = {
      id: "native",
      name: "native",
      driver: "native",
      status: "ready",
      builtin_mcp_tools: 30,
    };
    expect(renderToStaticMarkup(<HarnessCompatBadge h={native} />)).toContain(
      "built-in · 30 tools",
    );
    const missing: HarnessInfo = {
      id: "codex-cli",
      name: "Codex CLI",
      driver: "codex",
      status: "not_installed",
      builtin_mcp_tools: 0,
    };
    expect(renderToStaticMarkup(<HarnessCompatBadge h={missing} />)).toBe("");
  });
});

describe("NewProjectForm git-URL support, smart model picker, and inline errors", () => {
  it("renders sentence-case fields, repository URL support, and Auto (server default) when no endpoints exist", () => {
    const onCreate = vi.fn();
    const markup = renderToStaticMarkup(
      <NewProjectForm onCreate={onCreate} onCancel={() => {}} />,
    );
    expect(markup).toContain('id="np-repo-url"');
    expect(markup).toContain("Repository URL (optional)");
    expect(markup).toContain('id="np-path"');
    expect(markup).toContain("Local folder (absolute path)");
    expect(markup).toContain("Default model (optional)");
    expect(markup).toContain("Auto (server default)");
    expect(markup).toContain("Custom model…");
    expect(markup).toContain(">Add project<");
    expect(markup).toContain(">Cancel<");
  });

  it("renders smart chat-model select filtering out non-chat models, tagging multi-endpoint models, and keeping Auto label honest", () => {
    const onCreate = vi.fn();
    const eps: InferenceEndpoint[] = [
      {
        ...endpoint("ep_a", [
          "nomic-embed-text:latest",
          "bge-reranker-large",
          "model-a",
        ]),
        name: "default",
      },
      {
        ...endpoint("ep_b", ["model-b"]),
        name: "secondary",
      },
      {
        ...endpoint("ep_err", ["whisper-large-v3", "broken-model"]),
        probe_error: "connection refused",
      },
    ];
    const markup = renderToStaticMarkup(
      <NewProjectForm endpoints={eps} onCreate={onCreate} onCancel={() => {}} />,
    );
    // Honest default label: never claims a guessed model that could disagree with server DefaultModel.
    expect(markup).toContain(">Auto (server default)<");
    expect(markup).not.toContain("Auto —");
    expect(markup).toContain(">model-a (default)<");
    expect(markup).toContain(">model-b (secondary)<");
    expect(markup).toContain("Custom model…");
    expect(markup).not.toContain("nomic-embed-text");
    expect(markup).not.toContain("bge-reranker-large");
    expect(markup).not.toContain("whisper-large-v3");
    expect(markup).not.toContain("broken-model");
    expect(onCreate).not.toHaveBeenCalled();

    // Option value encoding round-trips endpointId + model unambiguously (even with colons/slashes).
    const encoded = encodeEndpointModelOption("ep_b", "qwen4:35b/iq4xs");
    expect(decodeEndpointModelOption(encoded)).toEqual({
      endpointId: "ep_b",
      model: "qwen4:35b/iq4xs",
    });
    expect(discoveredChatModelOptions(eps)).toEqual([
      { model: "model-a", endpointId: "ep_a", endpointName: "default" },
      { model: "model-b", endpointId: "ep_b", endpointName: "secondary" },
    ]);
  });

  it("wires inline error alert, submitting lock, blocked dismissal, wrapped helper text, and runAddProjectFlow", () => {
    // NewProjectForm displays inline errors inside the dialog and guards double submit.
    expect(newFormsSource).toContain('role="alert"');
    expect(newFormsSource).toContain("data-dialog-error");
    expect(newFormsSource).toContain('submitting ? "Adding…" : "Add project"');
    expect(newFormsSource).toContain("submittingRef.current");
    expect(newFormsSource).toContain("onSubmittingChange?.(true)");

    // Helper text inside .dialog-form wraps cleanly instead of truncating mid-word.
    expect(themeCssSource).toMatch(
      /\.dialog-form\s+\.meta\s*\{[^}]*white-space:\s*normal;[^}]*overflow:\s*visible;[^}]*text-overflow:\s*clip;/s,
    );

    // App.tsx passes endpoints + onSubmittingChange into NewProjectForm, uses runAddProjectFlow,
    // and blocks Escape/backdrop dismissal while submitting in either Add Project or Git Init dialogs.
    expect(appSource).toContain("endpoints={endpoints}");
    expect(appSource).toContain("onSubmittingChange={setProjectSubmitting}");
    expect(appSource).toContain("runAddProjectFlow(");
    expect(appSource).toContain(
      "canDismissRailDialog({ projectSubmitting, gitChoiceSubmitting })",
    );

    expect(
      canDismissRailDialog({ projectSubmitting: true, gitChoiceSubmitting: false }),
    ).toBe(false);
    expect(
      canDismissRailDialog({ projectSubmitting: false, gitChoiceSubmitting: true }),
    ).toBe(false);
    expect(
      canDismissRailDialog({ projectSubmitting: false, gitChoiceSubmitting: false }),
    ).toBe(true);
  });
});

describe("runAddProjectFlow regressions (PR #245 findings 2–5)", () => {
  const sampleProject: Project = {
    id: "p_new",
    name: "demo",
    path: "/srv/demo",
    is_git_repo: true,
    default_model: "model-b",
    created_at: "2026-01-01T00:00:00Z",
    sort_key: 0,
  };
  const sampleThread: Thread = {
    id: "t_new",
    project_id: "p_new",
    title: "thread t_new",
    branch: "wb/p_new/t_new",
    base_branch: "main",
    worktree_path: "/data/worktrees/p_new/t_new",
    created_at: "2026-01-01T00:00:00Z",
    archived_at: null,
    session: null,
  };

  function makeHarness(overrides?: Partial<AddProjectFlowDeps>) {
    const events: string[] = [];
    let projects: Project[] = [];
    let threads: Record<string, Thread[]> = {};
    let autotile = enterTiledWithPair(defaultAutotileState(), "t_old_1", "t_old_2").state;
    let selectedProject: string | null = "p_old";
    let selectedThread: string | null = "t_old_1";
    let banner: string | null = null;
    let pinned: { projectId: string; threadId: string | null } | null = null;

    const createProject = vi.fn(async () => sampleProject);
    const createThread = vi.fn(async () => sampleThread);
    const refreshAll = vi.fn(async () => {
      events.push("refreshAll");
    });

    const deps: AddProjectFlowDeps = {
      createProject,
      createThread,
      upsertProject: (p) => {
        events.push(`upsertProject:${p.id}`);
        projects = [...projects.filter((x) => x.id !== p.id), p];
      },
      upsertThread: (pid, th) => {
        events.push(`upsertThread:${pid}:${th.id}`);
        threads = { ...threads, [pid]: [th, ...(threads[pid] ?? [])] };
      },
      exitTiledModeIfActive: () => {
        events.push("exitTiledMode");
        if (autotile.tileIds.length >= 2) {
          autotile = exitTiledMode(autotile);
        }
      },
      pinThreadSelection: (pid, tid) => {
        events.push(`pin:${pid}:${tid ?? "null"}`);
        pinned = { projectId: pid, threadId: tid };
      },
      selectProject: (pid) => {
        events.push(`selectProject:${pid}`);
        selectedProject = pid;
      },
      selectThread: (tid) => {
        events.push(`selectThread:${tid ?? "null"}`);
        selectedThread = tid;
      },
      switchToProjectsMode: (tid) => {
        events.push(`switchMode:${tid ?? "none"}`);
      },
      closeModal: () => {
        events.push("closeModal");
      },
      openGitChoice: (p, m, epId) => {
        events.push(`openGitChoice:${p}:${m}:${epId ?? ""}`);
      },
      setBanner: (msg) => {
        banner = msg;
      },
      refreshAll,
      ...overrides,
    };

    return {
      deps,
      createProject,
      createThread,
      refreshAll,
      getState: () => ({
        events,
        projects,
        threads,
        autotile,
        selectedProject,
        selectedThread,
        banner,
        pinned,
      }),
    };
  }

  it("passes selected secondary endpointId + model into initial thread creation across disjoint multi-endpoint catalogs", async () => {
    const h = makeHarness();
    const err = await runAddProjectFlow(h.deps, {
      path: "/srv/demo",
      model: "model-b",
      endpointId: "ep_b",
    });
    expect(err).toBeNull();
    expect(h.createProject).toHaveBeenCalledWith("/srv/demo", {
      default_model: "model-b",
    });
    expect(h.createThread).toHaveBeenCalledWith(
      "p_new",
      "",
      "model-b",
      undefined,
      undefined,
      "ep_b",
    );
  });

  it("exits multi-tile mode BEFORE selecting the new thread so the tiled-selection effect cannot clobber it", async () => {
    const h = makeHarness();
    expect(h.getState().autotile.tileIds.length).toBe(2);

    const err = await runAddProjectFlow(h.deps, {
      path: "/srv/demo",
      model: "",
    });
    expect(err).toBeNull();

    const st = h.getState();
    expect(st.autotile.tileIds).toEqual([]);
    expect(st.selectedProject).toBe("p_new");
    expect(st.selectedThread).toBe("t_new");
    expect(st.events.indexOf("exitTiledMode")).toBeLessThan(
      st.events.indexOf("selectThread:t_new"),
    );
  });

  it("upserts created project and thread locally so they stay visible and selected even when refreshAll fails", async () => {
    const h = makeHarness({
      refreshAll: vi.fn(async () => {
        throw new Error("transient network error");
      }),
    });
    const err = await runAddProjectFlow(h.deps, {
      path: "/srv/demo",
      model: "",
    });
    expect(err).toBeNull();

    const st = h.getState();
    expect(st.projects.map((p) => p.id)).toContain("p_new");
    expect(st.threads["p_new"]?.map((t) => t.id)).toContain("t_new");
    expect(st.selectedProject).toBe("p_new");
    expect(st.selectedThread).toBe("t_new");
  });

  it("preserves the newly created thread and selection on partial refreshAll failure (listProjects succeeds, listThreads fails for new project)", async () => {
    const oldProject: Project = {
      id: "p_old",
      name: "legacy",
      path: "/srv/legacy",
      is_git_repo: true,
      default_model: "model-a",
      created_at: "2026-01-01T00:00:00Z",
      sort_key: 0,
    };
    const oldThread: Thread = {
      id: "t_old_1",
      project_id: "p_old",
      title: "Older thread",
      branch: "wb/p_old/t_old_1",
      base_branch: "main",
      worktree_path: "/data/worktrees/p_old/t_old_1",
      created_at: "2026-01-01T00:00:00Z",
      archived_at: null,
      session: null,
    };

    let partialRefreshResolved: ReturnType<typeof resolveRefreshedSelection> | null = null;
    const h = makeHarness({
      refreshAll: vi.fn(async () => {
        // Simulate listProjects succeeding ([oldProject, sampleProject]) while
        // listThreads("p_old") succeeds and listThreads("p_new") rejects!
        const st = h.getState();
        partialRefreshResolved = resolveRefreshedSelection({
          projects: [oldProject, sampleProject],
          previousThreads: st.threads,
          fetchedThreads: { p_old: [oldThread] },
          failedProjectIds: new Set(["p_new"]),
          pinned: st.pinned,
          persistedProjectId: "p_old",
          persistedThreadId: "t_old_1",
          restoreFn: restoreProjectThread,
        });
        h.deps.selectProject(partialRefreshResolved.selectedProject!);
        h.deps.selectThread(partialRefreshResolved.selectedThread);
      }),
    });

    const err = await runAddProjectFlow(h.deps, {
      path: "/srv/demo",
      model: "",
    });
    expect(err).toBeNull();
    expect(partialRefreshResolved).not.toBeNull();
    expect(partialRefreshResolved!.usedPin).toBe(true);
    expect(partialRefreshResolved!.selectedProject).toBe("p_new");
    expect(partialRefreshResolved!.selectedThread).toBe("t_new");
    expect(partialRefreshResolved!.mergedThreads["p_new"]?.map((t) => t.id)).toContain(
      "t_new",
    );
    expect(h.getState().selectedProject).toBe("p_new");
    expect(h.getState().selectedThread).toBe("t_new");
  });

  it("uses root workspace strategy for freshly git-init'd (unborn HEAD) repos and falls back to root on unborn HEAD errors", async () => {
    // Case 1: git_init_confirmed passes { type: "root" } immediately and preserves endpointId.
    const h1 = makeHarness();
    const err1 = await runAddProjectFlow(h1.deps, {
      path: "/srv/fresh",
      model: "model-b",
      endpointId: "ep_b",
      git_init_confirmed: true,
    });
    expect(err1).toBeNull();
    expect(h1.createThread).toHaveBeenCalledWith(
      "p_new",
      "",
      "model-b",
      { type: "root" },
      undefined,
      "ep_b",
    );

    // Case 2: existing 0-commit repo where default worktree fails with unborn HEAD retries with { type: "root" }.
    const createThreadFallback = vi
      .fn()
      .mockRejectedValueOnce(new Error("repo has no HEAD (empty repo?)"))
      .mockResolvedValueOnce(sampleThread);
    const h2 = makeHarness({ createThread: createThreadFallback });
    const err2 = await runAddProjectFlow(h2.deps, {
      path: "/srv/empty-git",
      model: "",
    });
    expect(err2).toBeNull();
    expect(createThreadFallback).toHaveBeenCalledTimes(2);
    expect(createThreadFallback).toHaveBeenNthCalledWith(
      2,
      "p_new",
      "",
      undefined,
      { type: "root" },
      undefined,
      undefined,
    );
    expect(h2.getState().selectedThread).toBe("t_new");

    // Case 3: non-unborn thread creation error surfaces banner notice while preserving created project.
    const h3 = makeHarness({
      createThread: vi.fn(async () => {
        throw new Error("disk full");
      }),
    });
    const err3 = await runAddProjectFlow(h3.deps, {
      path: "/srv/demo",
      model: "",
    });
    expect(err3).toBeNull();
    expect(h3.getState().projects.map((p) => p.id)).toContain("p_new");
    expect(h3.getState().selectedProject).toBe("p_new");
    expect(h3.getState().selectedThread).toBeNull();
    expect(h3.getState().banner).toContain("disk full");

    // Case 4: non-git 409 conflict hands off to gitChoice preserving model and endpointId.
    const h4 = makeHarness({
      createProject: vi.fn(async () => {
        throw new ApiError("conflict", "path /srv/plain is not a git repository", 409);
      }),
    });
    const err4 = await runAddProjectFlow(h4.deps, {
      path: "/srv/plain",
      model: "model-b",
      endpointId: "ep_b",
    });
    expect(err4).toBeNull();
    expect(h4.getState().events).toContain("openGitChoice:/srv/plain:model-b:ep_b");
  });
});

describe("threadDisplayTitle & discoveredChatModels", () => {
  it("replaces blank titles and raw generated 'thread <id>' placeholders with 'New thread'", () => {
    expect(isDefaultThreadTitle("", "t_1_b7f4706c")).toBe(true);
    expect(isDefaultThreadTitle("   ", "t_1_b7f4706c")).toBe(true);
    expect(isDefaultThreadTitle("thread t_1_b7f4706c", "t_1_b7f4706c")).toBe(true);
    expect(isDefaultThreadTitle("Fix login redirect", "t_1_b7f4706c")).toBe(false);

    expect(threadDisplayTitle({ id: "t_1_b7f4706c", title: "" })).toBe("New thread");
    expect(
      threadDisplayTitle({ id: "t_1_b7f4706c", title: "thread t_1_b7f4706c" }),
    ).toBe("New thread");
    expect(
      threadDisplayTitle({ id: "t_1_b7f4706c", title: "  Refactor auth flow  " }),
    ).toBe("Refactor auth flow");
    expect(
      threadDisplayTitle({ id: "t_1_b7f4706c", title: "thread t_other" }),
    ).toBe("thread t_other");
  });

  it("discovers deduplicated chat-capable models preferring healthy default endpoint first", () => {
    const eps: InferenceEndpoint[] = [
      {
        ...endpoint("a", ["nomic-embed-text", "qwen-coder"]),
        name: "secondary",
      },
      {
        ...endpoint("b", ["text-embedding-3-small", "gpt-4o", "qwen-coder"]),
        name: "default",
      },
      {
        ...endpoint("c", ["archived-model"]),
        archived_at: "2026-01-02T00:00:00Z",
      },
      {
        ...endpoint("d", ["errored-model"]),
        probe_error: "dial tcp: refused",
      },
    ];
    expect(discoveredChatModels(eps)).toEqual(["gpt-4o", "qwen-coder"]);
  });
});

describe("NewThreadForm harness picker visibility", () => {
  const projects: Project[] = [
    {
      id: "p1",
      name: "demo",
      path: "/srv/demo",
      is_git_repo: true,
      default_model: "",
      created_at: "2026-01-01T00:00:00Z",
      sort_key: 0,
    },
  ];

  it("shows the harness picker when exactly one non-native CLI harness is ready", () => {
    const markup = renderToStaticMarkup(
      <NewThreadForm
        projects={projects}
        endpoints={null}
        harnesses={[harness("native"), harness("claude-code")]}
        selectedProject="p1"
        onCreate={() => {}}
        onCancel={() => {}}
      />,
    );
    expect(markup).toContain('data-thread-harness-group');
    // The single ready CLI harness is the smart default and is pre-selected.
    expect(markup).toContain('role="radio" aria-checked="true" data-thread-harness="claude-code"');
    expect(markup).not.toContain('aria-checked="true" data-thread-harness="native"');
  });

  // Wave 3.6 PR #228 follow-up: codex-cli/gemini-cli answer the model
  // catalog probe with [] (not null); the form must still render the honest
  // "<Harness> default" placeholder and never fall back to the native
  // server's default model ("worker") once the fetch settles.
  it("never prefills the native 'worker' model when a CLI harness is the smart default", () => {
    // With no inference endpoints the smart default is codex-cli: the form
    // must select the harness's honest default and offer no native models.
    const codex: HarnessInfo = {
      id: "codex-cli",
      name: "Codex CLI",
      driver: "codex",
      status: "ready",
      auth_configured: true,
    };
    const onCreate = vi.fn();
    const markup = renderToStaticMarkup(
      <NewThreadForm
        projects={projects}
        endpoints={null}
        harnesses={[harness("native"), codex]}
        selectedProject="p1"
        onCreate={onCreate}
        onCancel={() => {}}
      />,
    );
    expect(markup).toContain(
      'aria-checked="true" data-thread-harness="codex-cli"',
    );
    expect(markup).toContain("Codex CLI default");
    // A "worker" option would be rendered as value="worker"; assert it is
    // absent so the form can never submit or display the native model for a
    // CLI-default thread.
    expect(markup).not.toContain('value="worker"');
    expect(markup).not.toContain("server default");
    expect(onCreate).not.toHaveBeenCalled();
  });

  it("renders the honest CLI default select once a CLI harness's empty catalog settles", () => {
    // codex-cli answers GET /harnesses/codex-cli/models with [] (not null);
    // the settled empty catalog must keep the placeholder selected and never
    // fall back to the native server's default model.
    const markup = renderToStaticMarkup(
      <NewThreadForm
        projects={projects}
        endpoints={null}
        harnesses={[harness("native"), harness("codex-cli")]}
        selectedProject="p1"
        onCreate={() => {}}
        onCancel={() => {}}
      />,
    );
    expect(markup).toMatch(
      /<select[^>]*id="nt-model"[^>]*><option value="" selected="">[^<]*default/,
    );
    expect(markup).not.toContain('value="worker"');
  });

  it("hides the picker when only native is ready", () => {
    const markup = renderToStaticMarkup(
      <NewThreadForm
        projects={projects}
        endpoints={null}
        harnesses={[harness("native"), harness("claude-code", "missing_auth")]}
        selectedProject="p1"
        onCreate={() => {}}
        onCancel={() => {}}
      />,
    );
    expect(markup).not.toContain("data-thread-harness-group");
  });
});

// Wave 3.6 P1-6 — CLI-authenticated harness (reauth_mode: "cli", e.g. codex-cli):
//   - pickDefaultHarness skips signed-out codex-cli and selects it when signed in.
//   - Settings renders the honest signed-in/not-signed-in badge and auth_hint
//     without a broken browser Sign in / Re-auth button or "click Sign in" tooltip.
//   - HarnessReauthPanel guards "cli" safely if ever opened directly.
describe("CLI reauth_mode handling (codex-cli P1-6)", () => {
  const signedOutCodex: HarnessInfo = {
    id: "codex-cli",
    name: "Codex CLI",
    driver: "oss-cli",
    status: "ready",
    reauth_mode: "cli",
    auth_configured: false,
    auth_hint:
      "Run `codex login` for a ChatGPT-plan sign-in, or export OPENAI_API_KEY.",
  };

  const signedInCodex: HarnessInfo = {
    ...signedOutCodex,
    auth_configured: true,
  };

  it("pickDefaultHarness skips signed-out reauth_mode=cli and selects it when signed in", () => {
    expect(
      pickDefaultHarness([harness("native"), signedOutCodex], []),
    ).toBe("native");
    expect(
      pickDefaultHarness(
        [harness("native"), signedOutCodex, harness("claude-code")],
        [],
      ),
    ).toBe("claude-code");
    expect(
      pickDefaultHarness([harness("native"), signedInCodex], []),
    ).toBe("codex-cli");
  });

  it("canBrowserReauth is false for reauth_mode=cli and true for oauth/api_key", () => {
    expect(canBrowserReauth(signedOutCodex)).toBe(false);
    expect(canBrowserReauth(signedInCodex)).toBe(false);
    expect(
      canBrowserReauth({
        ...harness("claude-code"),
        reauth_mode: "oauth",
        auth_configured: false,
      }),
    ).toBe(true);
    expect(
      canBrowserReauth({
        ...harness("opencode"),
        reauth_mode: "api_key",
        auth_configured: true,
      }),
    ).toBe(true);
  });

  it("Settings HarnessRow omits Sign in/Re-auth button and click-Sign-in tooltip for reauth_mode=cli while showing auth_hint", () => {
    const outMarkup = renderToStaticMarkup(
      <HarnessRow
        h={signedOutCodex}
        isReauthOpen={true}
        onToggleReauth={() => {}}
        onReauthCompleted={() => {}}
        onCloseReauth={() => {}}
      />,
    );
    expect(outMarkup).toContain('data-harness-auth-status="missing"');
    expect(outMarkup).toContain("not signed in");
    expect(outMarkup).toContain("Run `codex login`");
    expect(outMarkup).not.toContain("data-harness-reauth-btn");
    expect(outMarkup).not.toContain("click Sign in");
    expect(outMarkup).not.toContain("data-harness-reauth-panel");

    const inMarkup = renderToStaticMarkup(
      <HarnessRow
        h={signedInCodex}
        isReauthOpen={false}
        onToggleReauth={() => {}}
        onReauthCompleted={() => {}}
        onCloseReauth={() => {}}
      />,
    );
    expect(inMarkup).toContain('data-harness-auth-status="configured"');
    expect(inMarkup).toContain("signed in");
    expect(inMarkup).toContain("Run `codex login`");
    expect(inMarkup).not.toContain("data-harness-reauth-btn");
    expect(inMarkup).not.toContain("Re-auth");
    expect(inMarkup).not.toContain("click Sign in");
  });

  it("HarnessReauthPanel renders CLI instructions instead of OAuth flow if opened directly for reauth_mode=cli", () => {
    const markup = renderToStaticMarkup(
      <HarnessReauthPanel
        harness={signedOutCodex}
        onCompleted={() => {}}
        onClose={() => {}}
      />,
    );
    expect(markup).toContain('data-harness-reauth-cli="codex-cli"');
    expect(markup).toContain("Run `codex login`");
    expect(markup).not.toContain("Starting Codex CLI sign-in flow");
  });
});
