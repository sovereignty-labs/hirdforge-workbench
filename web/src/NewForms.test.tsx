import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import type { Project, Thread } from "./api";
import { worktreeBranchLabel } from "./appShared";
import { Composer } from "./Composer";
import {
  canPickSuggestionOnEnter,
  createPathSuggestController,
  NewProjectForm,
  resolveLocalDesktopBrowse,
  splitPathMatch,
  type PathSuggestState,
} from "./NewForms";

describe("NewForms — local folder autocomplete & Browse gating", () => {
  it("resolveLocalDesktopBrowse only allows local desktop profiles", async () => {
    expect(await resolveLocalDesktopBrowse(undefined)).toBe(false);
    expect(
      await resolveLocalDesktopBrowse({ version: "0.2.0", mode: "local" }),
    ).toBe(false);
    expect(
      await resolveLocalDesktopBrowse({
        version: "0.2.0",
        mode: "remote",
        chooseDirectory: async () => "/tmp",
      }),
    ).toBe(false);
    expect(
      await resolveLocalDesktopBrowse({
        version: "0.2.0",
        mode: "local",
        chooseDirectory: async () => "/tmp",
        listProfiles: async () => ({
          active: "remote-prod",
          profiles: [],
        }),
      }),
    ).toBe(false);
    expect(
      await resolveLocalDesktopBrowse({
        version: "0.2.0",
        mode: "local",
        chooseDirectory: async () => "/tmp",
        getToken: async () => "remote-bearer-token",
      }),
    ).toBe(false);
    expect(
      await resolveLocalDesktopBrowse({
        version: "0.2.0",
        mode: "local",
        chooseDirectory: async () => "/tmp",
        listProfiles: async () => ({ active: null, profiles: [] }),
        getToken: async () => null,
      }),
    ).toBe(true);
  });

  it("splitPathMatch highlights matched segment case-insensitively", () => {
    expect(splitPathMatch("workbench", "/home/dev/Work")).toEqual([
      "",
      "work",
      "bench",
    ]);
    expect(splitPathMatch("my-Workbench-app", "bench")).toEqual([
      "my-Work",
      "bench",
      "-app",
    ]);
    expect(splitPathMatch("alpha", "")).toEqual(["alpha", "", ""]);
    expect(splitPathMatch("alpha", "zzz")).toEqual(["alpha", "", ""]);
  });

  it("NewProjectForm renders accessible combobox input and hides Browse in plain browser", () => {
    const html = renderToStaticMarkup(
      <NewProjectForm onCreate={() => {}} onCancel={() => {}} />,
    );
    expect(html).toContain('id="np-path"');
    expect(html).toContain('role="combobox"');
    expect(html).toContain('aria-autocomplete="list"');
    expect(html).toContain('aria-expanded="false"');
    expect(html).not.toContain("data-path-browse");
  });

  it("B8: canPickSuggestionOnEnter refuses stale suggestions after input edits", () => {
    const suggestions = [
      { path: "/home/dev/workbench", name: "workbench", is_git_repo: true, recent: false },
    ];
    // Matching query: Enter picks active suggestion.
    expect(
      canPickSuggestionOnEnter({
        suggestOpen: true,
        suggestions,
        activeIdx: 0,
        currentPath: "/home/dev/work",
        suggestionsQuery: "/home/dev/work",
      }),
    ).toBe(true);

    // Edited input before debounced fetch settles: Enter MUST NOT pick stale suggestion!
    expect(
      canPickSuggestionOnEnter({
        suggestOpen: true,
        suggestions,
        activeIdx: 0,
        currentPath: "/home/dev/other-repo",
        suggestionsQuery: "/home/dev/work",
      }),
    ).toBe(false);

    // Dismissed (Escape): Enter submits form instead of picking suggestion.
    expect(
      canPickSuggestionOnEnter({
        suggestOpen: false,
        suggestions,
        activeIdx: 0,
        currentPath: "/home/dev/work",
        suggestionsQuery: "/home/dev/work",
      }),
    ).toBe(false);
  });

  it("B8: dismiss cancels pending debounce timer and aborts in-flight fetch so Escape never reopens dropdown", async () => {
    let calls = 0;
    let lastSignal: AbortSignal | undefined;
    const resolvers: Array<
      (v: {
        suggestions: Array<{
          path: string;
          name: string;
          is_git_repo: boolean;
          recent: boolean;
        }>;
      }) => void
    > = [];
    const states: PathSuggestState[] = [];

    const ctrl = createPathSuggestController({
      debounceMs: 10,
      suggestPaths: (_prefix, reqOpts) => {
        calls += 1;
        lastSignal = reqOpts?.signal;
        return new Promise((resolve) => {
          resolvers.push(resolve);
        });
      },
      onState: (next) => states.push(next),
    });

    // 1. Escape while debounce timer is pending cancels timer before fetch runs.
    ctrl.schedule("/home/dev/a");
    expect(ctrl.hasPending()).toBe(true);
    ctrl.dismiss();
    expect(ctrl.hasPending()).toBe(false);
    await new Promise((r) => setTimeout(r, 25));
    expect(calls).toBe(0);
    expect(states[states.length - 1]?.open).toBe(false);

    // 2. Escape while request is in-flight aborts signal and ignores late resolution.
    ctrl.schedule("/home/dev/work");
    await new Promise((r) => setTimeout(r, 25));
    expect(calls).toBe(1);
    expect(lastSignal?.aborted).toBe(false);
    expect(ctrl.hasPending()).toBe(true);

    ctrl.dismiss();
    expect(lastSignal?.aborted).toBe(true);
    expect(ctrl.hasPending()).toBe(false);

    // Even if a stubborn transport still resolves after abort, state stays closed.
    resolvers[0]?.({
      suggestions: [
        { path: "/home/dev/workbench", name: "workbench", is_git_repo: true, recent: false },
      ],
    });
    await Promise.resolve();
    await Promise.resolve();
    expect(states[states.length - 1]).toEqual({
      suggestions: [],
      suggestionsQuery: null,
      open: false,
      activeIdx: -1,
    });
  });

  it("B8: editing input invalidates previous suggestions immediately before new response arrives", async () => {
    const pending = new Map<string, (v: { suggestions: Array<{ path: string; name: string; is_git_repo: boolean; recent: boolean }> }) => void>();
    let latest: PathSuggestState = {
      suggestions: [],
      suggestionsQuery: null,
      open: false,
      activeIdx: -1,
    };

    const ctrl = createPathSuggestController({
      debounceMs: 5,
      suggestPaths: (prefix) =>
        new Promise((resolve) => {
          pending.set(prefix, resolve);
        }),
      onState: (next) => {
        latest = next;
      },
    });

    ctrl.schedule("/home/dev/work");
    await new Promise((r) => setTimeout(r, 15));
    pending.get("/home/dev/work")?.({
      suggestions: [
        { path: "/home/dev/workbench", name: "workbench", is_git_repo: true, recent: false },
      ],
    });
    await Promise.resolve();
    expect(latest.open).toBe(true);
    expect(latest.suggestionsQuery).toBe("/home/dev/work");

    // User types a new path -> dismiss() + schedule(next) immediately clears suggestions.
    ctrl.dismiss();
    ctrl.schedule("/home/dev/other");
    expect(latest.open).toBe(false);
    expect(latest.suggestions).toEqual([]);
    expect(
      canPickSuggestionOnEnter({
        suggestOpen: latest.open,
        suggestions: latest.suggestions,
        activeIdx: latest.activeIdx,
        currentPath: "/home/dev/other",
        suggestionsQuery: latest.suggestionsQuery,
      }),
    ).toBe(false);
    ctrl.dismiss();
  });

  it("B8: clicking outside mid-debounce or mid-flight cancels timer and aborts fetch so dropdown never reopens", async () => {
    let calls = 0;
    let lastSignal: AbortSignal | undefined;
    const resolvers: Array<
      (v: {
        suggestions: Array<{
          path: string;
          name: string;
          is_git_repo: boolean;
          recent: boolean;
        }>;
      }) => void
    > = [];
    let latest: PathSuggestState = {
      suggestions: [],
      suggestionsQuery: null,
      open: false,
      activeIdx: -1,
    };

    const ctrl = createPathSuggestController({
      debounceMs: 12,
      suggestPaths: (_prefix, reqOpts) => {
        calls += 1;
        lastSignal = reqOpts?.signal;
        return new Promise((resolve) => {
          resolvers.push(resolve);
        });
      },
      onState: (next) => {
        latest = next;
      },
    });

    // Mid-debounce (dropdown not open yet): outside click must cancel timer.
    ctrl.schedule("/home/dev/foo");
    expect(latest.open).toBe(false);
    expect(ctrl.hasPending()).toBe(true);
    expect(ctrl.dismissIfOutside(true)).toBe(false); // inside click keeps pending
    expect(ctrl.hasPending()).toBe(true);
    expect(ctrl.dismissIfOutside(false)).toBe(true); // outside click cancels timer
    expect(ctrl.hasPending()).toBe(false);
    await new Promise((r) => setTimeout(r, 25));
    expect(calls).toBe(0);
    expect(latest.open).toBe(false);

    // Mid-flight (debounce fired, response still pending): outside click aborts fetch.
    ctrl.schedule("/home/dev/bar");
    await new Promise((r) => setTimeout(r, 25));
    expect(calls).toBe(1);
    expect(lastSignal?.aborted).toBe(false);
    expect(ctrl.dismissIfOutside(false)).toBe(true);
    expect(lastSignal?.aborted).toBe(true);
    resolvers[0]?.({
      suggestions: [
        { path: "/home/dev/bar-repo", name: "bar-repo", is_git_repo: true, recent: false },
      ],
    });
    await Promise.resolve();
    await Promise.resolve();
    expect(latest.open).toBe(false);
    expect(latest.suggestions).toEqual([]);
  });
});

describe("Composer — decluttered bar & plain isolation status", () => {
  const project: Project = {
    id: "p_1",
    name: "workbench",
    path: "/home/dev/src/workbench",
    is_git_repo: true,
    default_model: "qwen4-35b",
    created_at: "2026-12-13T00:00:00Z",
    sort_key: 0,
  };

  const isolatedThread: Thread = {
    id: "t_1",
    project_id: "p_1",
    title: "PR 3",
    branch: "wb/p_1/t_1",
    base_branch: "main",
    worktree_path: "/tmp/wt",
    access_mode: "standard",
    session: null,
    created_at: "2026-12-13T00:00:00Z",
    workspace_ownership: "owned",
  };

  it("formats internal wb/* branches in plain English without cryptic arrows", () => {
    expect(worktreeBranchLabel("wb/p_1/t_1", "main")).toBe(
      "Isolated worktree · based on main",
    );
    expect(worktreeBranchLabel("wb/p_1/t_1", "main")).not.toContain("←");
    expect(worktreeBranchLabel("wb/p_1/t_1", "main")).not.toContain("→");
    expect(worktreeBranchLabel("feat/custom", "main")).toBe("feat/custom");
  });

  it("keeps Model, Access mode, and Settings toggle inline while tucking Endpoint/Harness/Effort behind Settings", () => {
    const html = renderToStaticMarkup(
      <Composer
        thread={isolatedThread}
        project={project}
        endpoints={[
          {
            id: "e_1",
            name: "local",
            base_url: "http://127.0.0.1:4000/v1",
            auth_ref: "none",
            models: ["qwen4-35b"],
            created_at: "2026-12-13T00:00:00Z",
          },
          {
            id: "e_2",
            name: "cloud",
            base_url: "https://api.example/v1",
            auth_ref: "key",
            models: ["gpt-x"],
            created_at: "2026-12-13T00:00:00Z",
          },
        ]}
        harnesses={[
          { id: "native", name: "Native", driver: "native", status: "ready" },
          { id: "opencode", name: "OpenCode", driver: "acp", status: "ready" },
        ]}
        harnessLocked={false}
        running={false}
        queued={[]}
        onEditQueue={async () => {}}
        onCancelQueue={async () => {}}
        onReorderQueue={async () => {}}
        onPromoteQueue={async () => {}}
        onSend={async () => true}
        onPatch={() => {}}
        onRefreshProbe={() => {}}
        onConnect={async () => {}}
        onError={() => {}}
        onStop={() => {}}
      />,
    );

    // Model + Access mode + Settings button visible inline.
    expect(html).toContain("data-model-select");
    expect(html).toContain("data-access-select");
    expect(html).toContain("data-composer-settings-toggle");
    expect(html).toContain("Settings");
    // Endpoint / Harness / Effort are tucked inside the closed Settings popover.
    expect(html).not.toContain("data-composer-settings-popover");
    expect(html).not.toContain("data-endpoint-select");
    expect(html).not.toContain("data-effort-input");
    expect(html).not.toContain("data-harness-select");
    // Plain English isolation status.
    expect(html).toContain("Isolated worktree · based on");
    expect(html).toContain("main");
    expect(html).not.toContain("← worktree");
  });

  it("keeps unmanaged-mode and shared-workspace warnings conspicuous inline", () => {
    const html = renderToStaticMarkup(
      <Composer
        thread={{
          ...isolatedThread,
          access_mode: "unmanaged",
          workspace_ownership: "root",
          shared_workspace_threads: 2,
        }}
        project={project}
        endpoints={[]}
        harnesses={[]}
        harnessLocked={false}
        running={false}
        queued={[]}
        onEditQueue={async () => {}}
        onCancelQueue={async () => {}}
        onReorderQueue={async () => {}}
        onPromoteQueue={async () => {}}
        onSend={async () => true}
        onPatch={() => {}}
        onRefreshProbe={() => {}}
        onConnect={async () => {}}
        onError={() => {}}
        onStop={() => {}}
      />,
    );
    expect(html).toContain("data-unmanaged-warning");
    expect(html).toContain("unmanaged · unattended");
    expect(html).toContain("data-shared-workspace-warning");
    expect(html).toContain("Shared project root");
  });
});
