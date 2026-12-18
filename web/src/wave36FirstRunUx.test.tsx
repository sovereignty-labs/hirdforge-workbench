// Wave 3.6 — Windows 11 first-run UX fixes:
//   1. First-run model setup nudge stays visible until a usable AI connection
//      exists (0-model / failed endpoints and added projects do not hide it),
//      and "Connect your AI" launches the guided provider wizard directly.
//   2. Empty landing screen offers "Start a chat" right beside "Add project".
//   3. Connected Endpoints rendered above Voice in Settings -> Models & Endpoints,
//      with clear feedback when a probed endpoint returns 0 models.
//   4. Ctrl+K -> New chat switches to Chat mode and creates/opens a new chat.
//
// Vitest runs in Node (no jsdom), so component DOM order and markup checks use
// react-dom/server's renderToStaticMarkup, and click handlers on pure
// components are exercised directly on the returned React element tree.

import { isValidElement, type ReactElement, type ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  FirstRunModelNudge,
  ProjectsEmptyLanding,
  hasReadyAuthenticatedCliHarness,
  hasUsableAiConnection,
  hasUsableInferenceEndpoint,
  needsHarnessesForProjectsLanding,
  shouldShowFirstRunModelNudge,
} from "./components/FirstRunModelNudge";
import {
  CLI_INSTALL_URLS,
  FirstRunWizard,
  classifyWizardHarness,
  filterSelectableChatModels,
  filterWizardHarnesses,
  formatSetupHint,
  getProviderKeyPlaceholder,
  pickPreferredChatModel,
  reconcileTestResponseResult,
  saveAndTestProviderPreset,
  testProviderResponse,
  type ProviderFormState,
} from "./components/FirstRunWizard";
import { ApiError, api } from "./api";
import { pickDefaultHarness } from "./appShared";
import { formatEndpointModelsStatus } from "./SettingsSections";
import { SettingsView } from "./SettingsView";
import { dispatchPaletteAction, type PaletteActionHandlers } from "./toolPairing";
import { modesApi } from "./modesApi";
import type {
  HarnessInfo,
  InferenceEndpoint,
  LlmProviderPreset,
  Project,
} from "./api";
import appSource from "./App.tsx?raw";
import firstRunWizardSource from "./components/FirstRunWizard.tsx?raw";

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

function makeProject(id = "p1"): Project {
  return {
    id,
    name: "demo",
    path: "/srv/demo",
    is_git_repo: true,
    default_model: "",
    created_at: "2026-01-01T00:00:00Z",
    sort_key: 0,
  };
}

function makeEndpoint(
  id = "ep1",
  overrides: Partial<InferenceEndpoint> = {},
): InferenceEndpoint {
  return {
    id,
    name: "ollama",
    base_url: "http://127.0.0.1:11434/v1",
    auth_ref: "none",
    created_at: "2026-01-01T00:00:00Z",
    models: [],
    ...overrides,
  };
}

function makeHarness(
  id: string,
  overrides: Partial<HarnessInfo> = {},
): HarnessInfo {
  return {
    id,
    name: id,
    driver: id === "native" ? "native" : "cli",
    status: "ready",
    ...overrides,
  };
}

/** Walk a ReactElement tree and return the first element matching predicate. */
function findElement(
  node: ReactNode,
  predicate: (el: ReactElement<Record<string, unknown>>) => boolean,
): ReactElement<Record<string, unknown>> | null {
  if (node == null || typeof node === "boolean" || typeof node === "string" || typeof node === "number") {
    return null;
  }
  if (Array.isArray(node)) {
    for (const child of node) {
      const hit = findElement(child, predicate);
      if (hit) return hit;
    }
    return null;
  }
  if (isValidElement(node)) {
    const el = node as ReactElement<Record<string, unknown>>;
    if (predicate(el)) return el;
    return findElement(el.props.children as ReactNode, predicate);
  }
  return null;
}

describe("FirstRunModelNudge (first-run model onboarding)", () => {
  it("stays visible for 0-model or failed endpoints and after a project is added", () => {
    // Brand-new workspace: no projects, no endpoints, only native harness.
    expect(shouldShowFirstRunModelNudge([], [], [])).toBe(true);
    expect(shouldShowFirstRunModelNudge([], [], [makeHarness("native")])).toBe(
      true,
    );

    // Project already added, but still no usable AI connection -> stays visible.
    expect(shouldShowFirstRunModelNudge([makeProject()], [], [])).toBe(true);
    expect(
      shouldShowFirstRunModelNudge(
        [makeProject()],
        [makeEndpoint("ep_empty", { models: [], probed_at: "2026-12-13T00:00:00Z" })],
        [makeHarness("native")],
      ),
    ).toBe(true);

    // Endpoint with 0 models does NOT count as usable.
    const emptyEp = makeEndpoint("ep_empty", { models: [] });
    expect(hasUsableInferenceEndpoint([emptyEp])).toBe(false);
    expect(shouldShowFirstRunModelNudge([], [emptyEp], [])).toBe(true);

    // Endpoint with a probe error does NOT count as usable, even if stale models exist.
    const erroredEp = makeEndpoint("ep_err", {
      models: ["llama3.2"],
      probe_error: "connection refused",
    });
    expect(hasUsableInferenceEndpoint([erroredEp])).toBe(false);
    expect(shouldShowFirstRunModelNudge([], [erroredEp], [])).toBe(true);

    // Archived endpoint does NOT count as usable.
    const archivedEp = makeEndpoint("ep_arch", {
      models: ["llama3.2"],
      archived_at: "2026-12-12T00:00:00Z",
    });
    expect(hasUsableInferenceEndpoint([archivedEp])).toBe(false);
    expect(shouldShowFirstRunModelNudge([], [archivedEp], [])).toBe(true);

    // Realistic server payload: Go omitempty omits auth_configured when false
    // or unprobed (e.g. gemini-cli). Omitted auth_configured must NOT count as
    // authenticated and must keep onboarding visible.
    const unprobedGemini: HarnessInfo = {
      id: "gemini-cli",
      name: "Gemini CLI",
      driver: "oss-cli",
      status: "ready",
    };
    const unauthedCodex: HarnessInfo = {
      id: "codex-cli",
      name: "Codex CLI",
      driver: "oss-cli",
      status: "ready",
      reauth_mode: "cli",
    };
    expect(hasReadyAuthenticatedCliHarness([makeHarness("native"), unprobedGemini])).toBe(false);
    expect(hasReadyAuthenticatedCliHarness([makeHarness("native"), unauthedCodex])).toBe(false);
    expect(
      shouldShowFirstRunModelNudge(
        [],
        [],
        [makeHarness("native"), unprobedGemini, unauthedCodex],
      ),
    ).toBe(true);

    // Installed CLI harness that is explicitly not signed in does not count as ready+authenticated.
    expect(
      shouldShowFirstRunModelNudge(
        [],
        [],
        [
          makeHarness("native"),
          makeHarness("codex-cli", {
            reauth_mode: "oauth",
            auth_configured: false,
          }),
          makeHarness("claude-code", { status: "not_installed" }),
        ],
      ),
    ).toBe(true);

    // Loading states stay hidden so the nudge never flashes transiently.
    expect(shouldShowFirstRunModelNudge(null, [], [])).toBe(false);
    expect(shouldShowFirstRunModelNudge([], null, [])).toBe(false);
    expect(shouldShowFirstRunModelNudge([], [], null)).toBe(false);
  });

  it("fetches harnesses on cold start with existing projects when no usable endpoint exists", () => {
    // 1 existing project, no selected thread, no usable AI -> must fetch harnesses
    // so harnesses transitions from null and the compact nudge can render.
    expect(needsHarnessesForProjectsLanding([makeProject()], [])).toBe(true);
    expect(needsHarnessesForProjectsLanding([makeProject()], null)).toBe(true);
    expect(
      needsHarnessesForProjectsLanding(
        [makeProject()],
        [makeEndpoint("ep_0", { models: [], probed_at: "2026-12-13T00:00:00Z" })],
      ),
    ).toBe(true);
    // Zero-project cold start also fetches harnesses.
    expect(needsHarnessesForProjectsLanding([], [])).toBe(true);
    // Loading projects waits; usable endpoint does not need an extra fetch.
    expect(needsHarnessesForProjectsLanding(null, [])).toBe(false);
    expect(
      needsHarnessesForProjectsLanding(
        [makeProject()],
        [makeEndpoint("ep_ready", { models: ["llama3.2"] })],
      ),
    ).toBe(false);
    // App.tsx wires needsHarnessesForProjectsLanding into needsHarnesses.
    expect(appSource).toContain("needsHarnessesForProjectsLanding(projects, endpoints)");
  });

  it("hides once a usable endpoint model OR an authenticated ready CLI harness exists", () => {
    const usableEp = makeEndpoint("ep_ready", {
      models: ["llama3.2"],
      probed_at: "2026-12-13T00:00:00Z",
    });
    expect(hasUsableInferenceEndpoint([usableEp])).toBe(true);
    expect(hasUsableAiConnection([usableEp], [makeHarness("native")])).toBe(
      true,
    );
    expect(shouldShowFirstRunModelNudge([], [usableEp], [])).toBe(false);
    expect(
      shouldShowFirstRunModelNudge([makeProject()], [usableEp], []),
    ).toBe(false);

    // Ready + affirmatively authenticated external CLI harness hides the nudge.
    expect(
      shouldShowFirstRunModelNudge(
        [],
        [],
        [
          makeHarness("native"),
          makeHarness("claude-code", {
            reauth_mode: "oauth",
            auth_configured: true,
          }),
        ],
      ),
    ).toBe(false);
    expect(
      shouldShowFirstRunModelNudge(
        [makeProject()],
        [],
        [
          makeHarness("native"),
          makeHarness("codex-cli", { auth_configured: true }),
        ],
      ),
    ).toBe(false);
    // Errored harness with auth_configured: true still does NOT count as ready.
    expect(
      hasReadyAuthenticatedCliHarness([
        makeHarness("codex-cli", { status: "error", auth_configured: true }),
      ]),
    ).toBe(false);
  });

  it("classifies FirstRunWizard CLI harnesses honestly (ready, needs_auth, unverified, error, not_installed)", () => {
    expect(
      classifyWizardHarness({
        id: "claude-code",
        name: "Claude Code",
        driver: "acp",
        status: "ready",
        reauth_mode: "oauth",
        auth_configured: true,
      }),
    ).toBe("ready");
    // Explicit auth_configured: false or advertised reauth_mode -> needs_auth ("Sign in required").
    expect(
      classifyWizardHarness({
        id: "codex-cli",
        name: "Codex CLI",
        driver: "oss-cli",
        status: "ready",
        reauth_mode: "cli",
        auth_configured: false,
      }),
    ).toBe("needs_auth");
    expect(
      classifyWizardHarness({
        id: "codex-cli",
        name: "Codex CLI",
        driver: "oss-cli",
        status: "ready",
        reauth_mode: "cli",
      }),
    ).toBe("needs_auth");
    // Omitted auth_configured and no reauth_mode (e.g. gemini-cli) -> unverified ("Auth unverified").
    expect(
      classifyWizardHarness({
        id: "gemini-cli",
        name: "Gemini CLI",
        driver: "oss-cli",
        status: "ready",
      }),
    ).toBe("unverified");
    // Errored harness -> error ("Unavailable"), NOT ready.
    expect(
      classifyWizardHarness({
        id: "codex-cli",
        name: "Codex CLI",
        driver: "oss-cli",
        status: "error",
      }),
    ).toBe("error");
    expect(
      classifyWizardHarness({
        id: "opencode",
        name: "OpenCode",
        driver: "acp",
        status: "not_installed",
      }),
    ).toBe("not_installed");
  });

  it("pickDefaultHarness ignores 0-model or failed endpoints and selects a ready CLI harness", () => {
    const emptyEp = makeEndpoint("ep_0", { models: [] });
    const erroredEp = makeEndpoint("ep_err", {
      models: ["llama3.2"],
      probe_error: "connection refused",
    });
    const usableEp = makeEndpoint("ep_ok", { models: ["llama3.2"] });
    const authedCodex = makeHarness("codex-cli", {
      reauth_mode: "cli",
      auth_configured: true,
    });

    expect(pickDefaultHarness([makeHarness("native"), authedCodex], [emptyEp])).toBe(
      "codex-cli",
    );
    expect(pickDefaultHarness([makeHarness("native"), authedCodex], [erroredEp])).toBe(
      "codex-cli",
    );
    expect(pickDefaultHarness([makeHarness("native"), authedCodex], [usableEp])).toBe(
      "native",
    );
  });

  it("renders 'Connect your AI' opening guided setup directly, plus secondary Settings link and zero em dashes", () => {
    const onConnectAi = vi.fn();
    const onOpenModelSettings = vi.fn();
    const onDismiss = vi.fn();

    const html = renderToStaticMarkup(
      <FirstRunModelNudge
        projects={[]}
        endpoints={[]}
        harnesses={[makeHarness("native")]}
        onConnectAi={onConnectAi}
        onOpenModelSettings={onOpenModelSettings}
      />,
    );
    expect(html).toContain("data-first-run-model-nudge");
    expect(html).toContain("No AI model connected yet.");
    expect(html).toContain("Ollama, llama.cpp, LM Studio, vLLM");
    expect(html).toContain("start chatting");
    expect(html).not.toContain("start running turns");
    expect(html).toContain("Connect your AI");
    expect(html).toContain("data-first-run-model-nudge-connect");
    expect(html).toContain("data-first-run-model-nudge-settings");
    expect(html).not.toContain("—");

    // Exercise the actual click handlers on the rendered React element tree.
    const tree = FirstRunModelNudge({
      projects: [makeProject()],
      endpoints: [makeEndpoint("ep_empty", { models: [] })],
      harnesses: [makeHarness("native")],
      compact: true,
      onConnectAi,
      onOpenModelSettings,
      onDismiss,
    });
    const connectBtn = findElement(
      tree,
      (el) => el.type === "button" && "data-first-run-model-nudge-connect" in el.props,
    );
    expect(connectBtn).not.toBeNull();
    (connectBtn!.props.onClick as () => void)();
    expect(onConnectAi).toHaveBeenCalledTimes(1);
    expect(onOpenModelSettings).not.toHaveBeenCalled();

    const settingsBtn = findElement(
      tree,
      (el) => el.type === "button" && "data-first-run-model-nudge-settings" in el.props,
    );
    expect(settingsBtn).not.toBeNull();
    (settingsBtn!.props.onClick as () => void)();
    expect(onOpenModelSettings).toHaveBeenCalledTimes(1);

    const dismissBtn = findElement(
      tree,
      (el) => el.type === "button" && "data-first-run-model-nudge-dismiss" in el.props,
    );
    expect(dismissBtn).not.toBeNull();
    (dismissBtn!.props.onClick as () => void)();
    expect(onDismiss).toHaveBeenCalledTimes(1);
  });

  it("stays visible for a 0-model endpoint, hides when dismissed or when a usable connection exists", () => {
    const emptyEpHtml = renderToStaticMarkup(
      <FirstRunModelNudge
        projects={[]}
        endpoints={[makeEndpoint("ep_empty", { models: [] })]}
        harnesses={[makeHarness("native")]}
        onConnectAi={() => {}}
      />,
    );
    expect(emptyEpHtml).toContain("data-first-run-model-nudge");
    expect(emptyEpHtml).toContain("0 models ready");
    expect(emptyEpHtml).not.toContain("—");

    expect(
      renderToStaticMarkup(
        <FirstRunModelNudge
          projects={[]}
          endpoints={[]}
          harnesses={[makeHarness("native")]}
          dismissed={true}
          onConnectAi={() => {}}
        />,
      ),
    ).toBe("");

    expect(
      renderToStaticMarkup(
        <FirstRunModelNudge
          projects={[]}
          endpoints={[makeEndpoint("ep_ready", { models: ["llama3.2"] })]}
          harnesses={[makeHarness("native")]}
          onConnectAi={() => {}}
        />,
      ),
    ).toBe("");

    expect(
      renderToStaticMarkup(
        <FirstRunModelNudge
          projects={[]}
          endpoints={[]}
          harnesses={[makeHarness("codex-cli", { auth_configured: true })]}
          onConnectAi={() => {}}
        />,
      ),
    ).toBe("");
  });

  it("is wired into App with guided provider wizard callback and Settings fallback", () => {
    expect(appSource).toContain("<FirstRunModelNudge");
    expect(appSource).toContain("onConnectAi={() => setProviderWizardOpen(true)}");
    expect(appSource).toContain('window.location.hash = "#settings/endpoints"');
    expect(appSource).toContain("projects !== null && projects.length === 0");
  });
});

describe("Empty landing screen (Add project + Start a chat)", () => {
  it("renders both 'Add project' and 'Start a chat' buttons and invokes their callbacks", () => {
    const onAddProject = vi.fn();
    const onStartChat = vi.fn();

    const html = renderToStaticMarkup(
      <ProjectsEmptyLanding
        onAddProject={onAddProject}
        onStartChat={onStartChat}
      />,
    );
    expect(html).toContain("What would you like to work on?");
    expect(html).toContain("Start a standalone chat right away");
    expect(html).not.toContain("Add a project to get started");
    expect(html).not.toContain("—");
    expect(html).toContain("Add project");
    expect(html).toContain("Start a chat");
    expect(html).toContain("data-empty-add-project");
    expect(html).toContain("data-empty-start-chat");

    const tree = ProjectsEmptyLanding({ onAddProject, onStartChat });
    const addBtn = findElement(
      tree,
      (el) => el.type === "button" && "data-empty-add-project" in el.props,
    );
    const chatBtn = findElement(
      tree,
      (el) => el.type === "button" && "data-empty-start-chat" in el.props,
    );
    expect(addBtn).not.toBeNull();
    expect(chatBtn).not.toBeNull();

    (addBtn!.props.onClick as () => void)();
    (chatBtn!.props.onClick as () => void)();
    expect(onAddProject).toHaveBeenCalledTimes(1);
    expect(onStartChat).toHaveBeenCalledTimes(1);
  });

  it("wires ProjectsEmptyLanding into App's zero-projects state using handleNewChat", () => {
    expect(appSource).toContain("<ProjectsEmptyLanding");
    expect(appSource).toContain("onStartChat={() => void handleNewChat()}");
  });
});

describe("0-model probe feedback (FirstRunWizard & Settings -> Endpoints)", () => {
  it("does not celebrate 0 models as connected in saveAndTestProviderPreset", async () => {
    const ollama: LlmProviderPreset = {
      id: "ollama",
      name: "Ollama",
      category: "local",
      default_base_url: "http://localhost:11434/v1",
      requires_key: false,
    };
    const openai: LlmProviderPreset = {
      id: "openai",
      name: "OpenAI",
      category: "cloud",
      default_base_url: "https://api.openai.com/v1",
      requires_key: true,
    };

    vi.stubGlobal("window", {});
    vi.stubGlobal("fetch", (url: string, init?: RequestInit) => {
      if (url === "/api/v1/endpoints" && init?.method === "POST") {
        const body = JSON.parse(String(init.body ?? "{}")) as { name: string };
        const id = body.name === "Ollama" ? "ep_ollama_0" : "ep_openai_0";
        return Promise.resolve(
          new Response(
            JSON.stringify({
              id,
              name: body.name,
              base_url: "http://example.invalid/v1",
              auth_ref: "none",
              created_at: "2026-12-13T00:00:00Z",
              models: [],
            }),
            { status: 201, headers: { "content-type": "application/json" } },
          ),
        );
      }
      if (url.endsWith("/models")) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              endpoint_id: "ep",
              models: [],
              probed_at: "2026-12-13T00:00:01Z",
            }),
            { status: 200, headers: { "content-type": "application/json" } },
          ),
        );
      }
      return Promise.resolve(new Response("not found", { status: 404 }));
    });

    const localRes = await saveAndTestProviderPreset(ollama, {
      baseUrl: "http://localhost:11434/v1",
      apiKey: "",
    });
    expect(localRes.status).toBe("connected_empty");
    expect(localRes.modelsCount).toBe(0);
    expect(localRes.hint).toContain("0 models found");
    expect(localRes.hint).toContain("ollama pull");
    expect(localRes.hint).not.toContain("—");

    const cloudRes = await saveAndTestProviderPreset(openai, {
      baseUrl: "https://api.openai.com/v1",
      apiKey: "sk-test",
    });
    expect(cloudRes.status).toBe("connected_empty");
    expect(cloudRes.modelsCount).toBe(0);
    expect(cloudRes.hint).toContain("0 models found");
    expect(cloudRes.hint).toContain("API key permissions");
    expect(cloudRes.hint).not.toContain("—");

    // FirstRunWizard renders a warning pill for connected_empty instead of green "0 models ready".
    expect(firstRunWizardSource).toContain('form.status === "connected_empty"');
    expect(firstRunWizardSource).toContain("Connected · 0 models found");
  });

  it("shows actionable 0-model hint in Settings without em dashes when an endpoint was probed with 0 models", () => {
    const probedEmpty = formatEndpointModelsStatus(
      makeEndpoint("ep_0", {
        models: [],
        probed_at: "2026-12-13T00:00:00Z",
      }),
    );
    expect(probedEmpty.emptyProbed).toBe(true);
    expect(probedEmpty.text).toContain("Connected, but 0 models found");
    expect(probedEmpty.text).toContain("ollama pull");
    expect(probedEmpty.text).not.toContain("—");

    const unprobed = formatEndpointModelsStatus(
      makeEndpoint("ep_unprobed", { models: [], probed_at: null }),
    );
    expect(unprobed.emptyProbed).toBe(false);
    expect(unprobed.text).toBe("models not probed");

    const populated = formatEndpointModelsStatus(
      makeEndpoint("ep_ok", {
        models: ["llama3.2", "qwen2.5-coder"],
        probed_at: "2026-12-13T00:00:00Z",
      }),
    );
    expect(populated.emptyProbed).toBe(false);
    expect(populated.text).toBe("llama3.2, qwen2.5-coder");
  });
});

describe("Settings -> Models & Endpoints card order", () => {
  it("renders Connected Endpoints above Voice in DOM order", () => {
    const html = renderToStaticMarkup(
      <SettingsView initialTab="endpoints" />,
    );
    const endpointsSectionIdx = html.indexOf("data-endpoint-section");
    const voiceCardIdx = html.indexOf("data-voice-settings-card");
    expect(endpointsSectionIdx).toBeGreaterThan(-1);
    expect(voiceCardIdx).toBeGreaterThan(-1);
    expect(endpointsSectionIdx).toBeLessThan(voiceCardIdx);

    const endpointsLabelIdx = html.indexOf("Connected endpoints");
    const voiceLabelIdx = html.indexOf('<div class="label">Voice</div>');
    expect(endpointsLabelIdx).toBeGreaterThan(-1);
    expect(voiceLabelIdx).toBeGreaterThan(-1);
    expect(endpointsLabelIdx).toBeLessThan(voiceLabelIdx);
  });
});

describe("Command Palette Ctrl+K -> New chat", () => {
  function makeHandlers(): {
    calls: string[];
    handlers: PaletteActionHandlers;
  } {
    const calls: string[] = [];
    const handlers: PaletteActionHandlers = {
      switchMode: (mode, opts) => {
        calls.push(
          opts?.threadId
            ? `switchMode:${mode}:${opts.threadId}`
            : `switchMode:${mode}`,
        );
      },
      openNewThread: () => calls.push("openNewThread"),
      createNewChat: () => calls.push("createNewChat"),
      openNewTomte: () => calls.push("openNewTomte"),
      toggleTheme: () => calls.push("toggleTheme"),
      openSettings: () => calls.push("openSettings"),
      openGit: () => calls.push("openGit"),
      openPrs: () => calls.push("openPrs"),
    };
    return { calls, handlers };
  }

  it("switches to Chat mode and immediately invokes createNewChat", () => {
    const { calls, handlers } = makeHandlers();
    dispatchPaletteAction("new-chat", handlers);
    expect(calls).toEqual(["switchMode:chat", "createNewChat"]);
  });

  it("keeps Switch to Chat separate (switches without creating a new chat)", () => {
    const { calls, handlers } = makeHandlers();
    dispatchPaletteAction("mode-chat", handlers);
    expect(calls).toEqual(["switchMode:chat"]);
  });

  it("creates and opens a fresh chat when wired to modesApi.createChat", async () => {
    const createdChat = {
      id: "chat_fresh_1",
      title: "New chat",
      kind: "chat" as const,
      created_at: "2026-12-13T00:00:00Z",
    };
    const fetchCalls: string[] = [];
    vi.stubGlobal("window", {});
    vi.stubGlobal("fetch", (url: string, init?: RequestInit) => {
      fetchCalls.push(`${init?.method ?? "GET"} ${url}`);
      return Promise.resolve(
        new Response(JSON.stringify(createdChat), {
          status: 201,
          headers: { "content-type": "application/json" },
        }),
      );
    });

    const opened: string[] = [];
    let pending: Promise<void> | null = null;
    const { calls, handlers } = makeHandlers();
    handlers.createNewChat = () => {
      calls.push("createNewChat");
      pending = (async () => {
        const created = await modesApi.createChat({});
        opened.push(created.id);
        handlers.switchMode("chat", { threadId: created.id });
      })();
    };

    dispatchPaletteAction("new-chat", handlers);
    expect(pending).not.toBeNull();
    await pending;

    expect(fetchCalls).toEqual(["POST /api/v1/chats"]);
    expect(opened).toEqual(["chat_fresh_1"]);
    expect(calls).toEqual([
      "switchMode:chat",
      "createNewChat",
      "switchMode:chat:chat_fresh_1",
    ]);
  });

  it("wires App's command palette new-chat action to the shared handleNewChat handler", () => {
    expect(appSource).toContain("dispatchPaletteAction(actionId,");
    expect(appSource).toContain("void handleNewChatRef.current()");
    expect(appSource).toContain("handleNewChatRef.current = handleNewChat");
  });
});

describe("Wave 3.6 UX polish: FirstRunWizard provider-only mode, keyless placeholder, model picker & harness dedupe", () => {
  const LLAMA_CPP_PRESET: LlmProviderPreset = {
    id: "llama-cpp",
    name: "llama.cpp Server",
    category: "local",
    default_base_url: "http://localhost:8080/v1",
    requires_key: false,
    setup_hint:
      "Run `llama-server -m <model>.gguf --port 8080`; add an API key only if you pass `--api-key`.",
  };

  const OPENAI_PRESET: LlmProviderPreset = {
    id: "openai",
    name: "OpenAI",
    category: "cloud",
    default_base_url: "https://api.openai.com/v1",
    requires_key: true,
    auth_env_var: "OPENAI_API_KEY",
    setup_hint:
      "Create an API key at platform.openai.com/api-keys and paste it here.",
  };

  it("keeps optional placeholder for keyless local providers after save (never claims Key saved)", () => {
    expect(
      getProviderKeyPlaceholder(LLAMA_CPP_PRESET, { hasSavedKey: false }),
    ).toBe("Optional (leave blank if no key required)");
    expect(
      getProviderKeyPlaceholder(LLAMA_CPP_PRESET, { hasSavedKey: undefined }),
    ).toBe("Optional (leave blank if no key required)");
    expect(
      getProviderKeyPlaceholder(LLAMA_CPP_PRESET, { hasSavedKey: true }),
    ).toBe("Key saved (enter a new key to replace)");
    expect(
      getProviderKeyPlaceholder(OPENAI_PRESET, { hasSavedKey: false }),
    ).toBe("OPENAI_API_KEY");

    const html = renderToStaticMarkup(
      <FirstRunWizard
        status={{ needs_setup: false }}
        initialStep="provider"
        initialProviders={[LLAMA_CPP_PRESET, OPENAI_PRESET]}
        initialSelectedProviders={{ "llama-cpp": true }}
        initialProviderForms={{
          "llama-cpp": {
            baseUrl: "http://localhost:8080/v1",
            apiKey: "",
            saving: false,
            savedEndpointId: "ep_llama",
            hasSavedKey: false,
            status: "connected",
            modelsCount: 1,
            models: ["qwen2.5-coder-7b"],
            selectedModel: "qwen2.5-coder-7b",
          },
        }}
      />,
    );
    expect(html).toContain('placeholder="Optional (leave blank if no key required)"');
    expect(html).not.toContain("Key saved");
    // Setup hint uses styled <pre><code> without raw backticks or <textarea>.
    expect(html).toContain("frw-setup-hint-code");
    expect(html).not.toContain("<textarea");
    expect(html).not.toContain("`llama-server");
  });

  it("strips markdown backticks and extracts clean command in formatSetupHint", () => {
    const formatted = formatSetupHint(LLAMA_CPP_PRESET.setup_hint ?? "");
    expect(formatted.display).not.toContain("`");
    expect(formatted.display).toContain(
      "Run llama-server -m <model>.gguf --port 8080",
    );
    expect(formatted.copyText).toBe("llama-server -m <model>.gguf --port 8080");
  });

  it("hides duplicate codex when codex-cli is present and codex is not_installed, and includes public install URLs", () => {
    const rawHarnesses: HarnessInfo[] = [
      makeHarness("native"),
      {
        id: "codex",
        name: "Codex",
        driver: "acp",
        status: "not_installed",
      },
      {
        id: "codex-cli",
        name: "Codex CLI",
        driver: "oss-cli",
        status: "ready",
        reauth_mode: "cli",
        auth_configured: false,
      },
      {
        id: "gemini-cli",
        name: "Gemini CLI",
        driver: "oss-cli",
        status: "ready",
      },
      {
        id: "claude-code",
        name: "Claude Code",
        driver: "acp",
        status: "not_installed",
      },
    ];

    const filtered = filterWizardHarnesses(rawHarnesses);
    expect(filtered.map((h) => h.id)).toEqual([
      "codex-cli",
      "gemini-cli",
      "claude-code",
    ]);

    expect(CLI_INSTALL_URLS["codex-cli"]).toBe("https://github.com/openai/codex");
    expect(CLI_INSTALL_URLS["gemini-cli"]).toBe(
      "https://github.com/google-gemini/gemini-cli",
    );

    const html = renderToStaticMarkup(
      <FirstRunWizard
        status={{ needs_setup: false }}
        initialStep="provider"
        initialProviders={[LLAMA_CPP_PRESET]}
        initialHarnesses={rawHarnesses}
      />,
    );
    expect(html).toContain('data-frw-harness="codex-cli"');
    expect(html).not.toContain('data-frw-harness="codex"');
    expect(html).toContain("Sign in required");
    expect(html).toContain("Auth unverified");
  });

  it("renders provider-only wizard with sticky footer, close button, tabs, discovered models, non-embedding chat model select, and Start a chat CTA without Step 3 Phone Pairing", () => {
    expect(
      pickPreferredChatModel([
        "nomic-embed-text:latest",
        "text-embedding-3-small",
        "qwen2.5-coder:7b",
        "llama3.2:latest",
      ]),
    ).toBe("qwen2.5-coder:7b");
    expect(
      filterSelectableChatModels([
        "nomic-embed-text:latest",
        "whisper-large-v3",
        "qwen2.5-coder:7b",
        "llama3.2:latest",
      ]),
    ).toEqual(["qwen2.5-coder:7b", "llama3.2:latest"]);

    // Parity with backend nonChatModelSubstrings (cmd/workbench-server/endpoints.go):
    const nonChatModels = [
      "gpt-image-1",
      "gpt-4o-realtime-preview",
      "gpt-4o-audio-preview",
      "gpt-audio",
      "gpt-realtime",
      "bge-large-en",
      "e5-large-v2",
      "mxbai-embed-large",
      "imagen-3.0-generate",
      "text-similarity-ada-001",
      "code-search-babbage-code-001",
      "speech-01",
    ];
    expect(filterSelectableChatModels([...nonChatModels, "gpt-4o"])).toEqual([
      "gpt-4o",
    ]);
    expect(pickPreferredChatModel([...nonChatModels, "gpt-4o"])).toBe("gpt-4o");
    expect(pickPreferredChatModel(nonChatModels)).toBeUndefined();

    const html = renderToStaticMarkup(
      <FirstRunWizard
        status={{ needs_setup: false }}
        initialStep="provider"
        initialProviders={[LLAMA_CPP_PRESET, OPENAI_PRESET]}
        initialProviderForms={{
          "llama-cpp": {
            baseUrl: "http://localhost:8080/v1",
            apiKey: "",
            saving: false,
            savedEndpointId: "ep_llama",
            hasSavedKey: false,
            status: "connected",
            modelsCount: 3,
            models: ["nomic-embed-text", "qwen2.5-coder:7b", "llama3.2:latest"],
            selectedModel: "qwen2.5-coder:7b",
          },
        }}
      />,
    );
    // Single-view header with close button and NO 3-step stepper or phone step.
    expect(html).toContain("data-frw-close");
    expect(html).not.toContain("data-frw-steps");
    expect(html).not.toContain("3 · Phone &amp; Launch");
    expect(html).not.toContain("data-frw-phone-step");
    // Filter tabs & sticky footer.
    expect(html).toContain('data-frw-provider-tab="all"');
    expect(html).toContain('data-frw-provider-tab="local"');
    expect(html).toContain('data-frw-provider-tab="cloud"');
    expect(html).toContain("data-frw-sticky-footer");
    expect(html).toContain("frw-footer-summary");
    // Discovered models, Chat model select (excluding embedding model), Test a response, and Start a chat CTA.
    expect(html).toContain('data-frw-provider-models="llama-cpp"');
    expect(html).toContain("qwen2.5-coder:7b");
    expect(html).toContain('data-frw-model-select="llama-cpp"');
    const selectMatch = html.match(/<select[^>]*data-frw-model-select="llama-cpp"[^>]*>[\s\S]*?<\/select>/);
    expect(selectMatch).not.toBeNull();
    expect(selectMatch![0]).toContain('value="qwen2.5-coder:7b"');
    expect(selectMatch![0]).toContain('value="llama3.2:latest"');
    expect(selectMatch![0]).not.toContain("nomic-embed-text");
    expect(html).toContain('data-frw-test-response="llama-cpp"');
    expect(html).toContain("Test a response");
    expect(html).toContain("data-frw-start-chat");
    expect(html).toContain("Start a chat");
    expect(html).toContain("Done");
  });

  it("treats embedding-only endpoints as informational only and blocks selecting or launching them into chat", () => {
    expect(filterSelectableChatModels(["nomic-embed-text"])).toEqual([]);
    expect(pickPreferredChatModel(["nomic-embed-text"])).toBeUndefined();

    const html = renderToStaticMarkup(
      <FirstRunWizard
        status={{ needs_setup: false }}
        initialStep="provider"
        initialProviders={[LLAMA_CPP_PRESET]}
        initialProviderForms={{
          "llama-cpp": {
            baseUrl: "http://localhost:8080/v1",
            apiKey: "",
            saving: false,
            savedEndpointId: "ep_embed_only",
            hasSavedKey: false,
            status: "connected",
            modelsCount: 1,
            models: ["nomic-embed-text"],
          },
        }}
      />,
    );
    // Embedding model stays visible as an informational chip with warning copy.
    expect(html).toContain('data-frw-provider-models="llama-cpp"');
    expect(html).toContain("nomic-embed-text");
    expect(html).toContain('data-frw-embedding-only="llama-cpp"');
    expect(html).toContain("Only embedding models detected");
    // No chat model <select>, Test a response is disabled, and Start a chat is replaced by Done.
    expect(html).not.toContain('data-frw-model-select="llama-cpp"');
    expect(html).toMatch(/<button[^>]*data-frw-test-response="llama-cpp"[^>]*disabled=""/);
    expect(html).not.toContain("data-frw-start-chat");
    expect(html).toContain("data-frw-done");
  });

  it("preserves HTTP status on ApiError, detects real Go 404/405 without code, and requires ok===true on 200", async () => {
    vi.stubGlobal("window", {});
    vi.stubGlobal("fetch", (url: string) => {
      if (url === "/api/v1/endpoints/ep_ok/test") {
        return Promise.resolve(
          new Response(
            JSON.stringify({ ok: true, model: "qwen2.5-coder:7b", reply: "hello", latency_ms: 42 }),
            { status: 200, headers: { "content-type": "application/json" } },
          ),
        );
      }
      if (url === "/api/v1/endpoints/ep_go_404/test") {
        // Exact Go backend 404 payload (no "code" field, no "404" in error text).
        return Promise.resolve(
          new Response(
            JSON.stringify({
              error:
                "no such endpoint; /api/v1 routes land with the approved server API contract",
            }),
            { status: 404, headers: { "content-type": "application/json" } },
          ),
        );
      }
      if (url === "/api/v1/endpoints/ep_405/test") {
        return Promise.resolve(
          new Response(JSON.stringify({ error: "method not allowed" }), {
            status: 405,
            headers: { "content-type": "application/json" },
          }),
        );
      }
      if (url === "/api/v1/endpoints/ep_malformed/test") {
        // 200 OK without ok === true must never be treated as a passing test.
        return Promise.resolve(
          new Response(JSON.stringify({ reply: "unexpected payload" }), {
            status: 200,
            headers: { "content-type": "application/json" },
          }),
        );
      }
      return Promise.resolve(
        new Response(JSON.stringify({ error: "upstream connection refused" }), {
          status: 502,
          headers: { "content-type": "application/json" },
        }),
      );
    });

    // ApiError preserves numeric HTTP status even when JSON omits `code`.
    await expect(api.testEndpoint("ep_go_404", "qwen2.5-coder:7b")).rejects.toMatchObject({
      name: "ApiError",
      code: "internal",
      status: 404,
    });
    try {
      await api.testEndpoint("ep_go_404", "qwen2.5-coder:7b");
    } catch (e) {
      expect(e).toBeInstanceOf(ApiError);
      expect((e as ApiError).status).toBe(404);
    }

    const okRes = await testProviderResponse("ep_ok", "qwen2.5-coder:7b");
    expect(okRes.ok).toBe(true);
    expect(okRes.message).toContain("Response OK");
    expect(okRes.message).toContain("hello");

    const go404Res = await testProviderResponse("ep_go_404", "qwen2.5-coder:7b");
    expect(go404Res.ok).toBe(false);
    expect(go404Res.message).toContain(
      "Live response test is not enabled on this server yet",
    );

    const err405Res = await testProviderResponse("ep_405", "qwen2.5-coder:7b");
    expect(err405Res.ok).toBe(false);
    expect(err405Res.message).toContain(
      "Live response test is not enabled on this server yet",
    );

    const malformedRes = await testProviderResponse(
      "ep_malformed",
      "qwen2.5-coder:7b",
    );
    expect(malformedRes.ok).toBe(false);
    expect(malformedRes.message).toContain("valid response");
  });

  it("guards stale Test a response results against model switches and disables select while testing", () => {
    const testingHtml = renderToStaticMarkup(
      <FirstRunWizard
        status={{ needs_setup: false }}
        initialStep="provider"
        initialProviders={[LLAMA_CPP_PRESET]}
        initialProviderForms={{
          "llama-cpp": {
            baseUrl: "http://localhost:8080/v1",
            apiKey: "",
            saving: false,
            savedEndpointId: "ep_llama",
            hasSavedKey: false,
            status: "connected",
            modelsCount: 2,
            models: ["model-a", "model-b"],
            selectedModel: "model-a",
            testingResponse: true,
          },
        }}
      />,
    );
    expect(testingHtml).toMatch(
      /<select[^>]*data-frw-model-select="llama-cpp"[^>]*disabled=""/,
    );
    expect(testingHtml).toMatch(
      /<button[^>]*data-frw-test-response="llama-cpp"[^>]*disabled=""/,
    );

    // Slow response for model-a arrives after user switched to model-b (or request was superseded):
    // state must remain untouched.
    const switchedState: ProviderFormState = {
      baseUrl: "http://localhost:8080/v1",
      apiKey: "",
      saving: false,
      savedEndpointId: "ep_llama",
      hasSavedKey: false,
      status: "connected",
      modelsCount: 2,
      models: ["model-a", "model-b"],
      selectedModel: "model-b",
      testingResponse: false,
      testResponse: undefined,
    };
    const afterStaleModel = reconcileTestResponseResult(
      switchedState,
      {
        requestId: 1,
        endpointId: "ep_llama",
        model: "model-a",
        result: { ok: true, message: 'Response OK (model-a): "stale"' },
      },
      1,
    );
    expect(afterStaleModel).toBe(switchedState);
    expect(afterStaleModel?.testResponse).toBeUndefined();

    const afterSupersededReq = reconcileTestResponseResult(
      { ...switchedState, selectedModel: "model-a", testingResponse: true },
      {
        requestId: 1,
        endpointId: "ep_llama",
        model: "model-a",
        result: { ok: true, message: 'Response OK (model-a): "old req"' },
      },
      2,
    );
    expect(afterSupersededReq?.testResponse).toBeUndefined();

    // Matching requestId + endpointId + model applies cleanly.
    const matchingState: ProviderFormState = {
      ...switchedState,
      selectedModel: "model-b",
      testingResponse: true,
    };
    const afterFresh = reconcileTestResponseResult(
      matchingState,
      {
        requestId: 2,
        endpointId: "ep_llama",
        model: "model-b",
        result: { ok: true, message: 'Response OK (model-b): "fresh"' },
      },
      2,
    );
    expect(afterFresh?.testingResponse).toBe(false);
    expect(afterFresh?.testResponse).toEqual({
      ok: true,
      message: 'Response OK (model-b): "fresh"',
    });

    // While Save & Test is in flight (saving: true), both the model selector and
    // Test a response button must be disabled, and post-save state must clear
    // testingResponse and discard any stale test completion.
    const savingHtml = renderToStaticMarkup(
      <FirstRunWizard
        status={{ needs_setup: false }}
        initialStep="provider"
        initialProviders={[LLAMA_CPP_PRESET]}
        initialProviderForms={{
          "llama-cpp": {
            baseUrl: "http://localhost:8080/v1",
            apiKey: "",
            saving: true,
            savedEndpointId: "ep_llama",
            hasSavedKey: false,
            status: "connected",
            modelsCount: 2,
            models: ["model-a", "model-b"],
            selectedModel: "model-a",
            testingResponse: false,
          },
        }}
      />,
    );
    expect(savingHtml).toMatch(
      /<select[^>]*data-frw-model-select="llama-cpp"[^>]*disabled=""/,
    );
    expect(savingHtml).toMatch(
      /<button[^>]*data-frw-test-response="llama-cpp"[^>]*disabled=""/,
    );

    // Belt-and-suspenders: handleTestResponse guards cur.saving and
    // handleSaveAndTest bumps testReqSeqRef + clears testingResponse: false
    // after await so stale test completions never leave testingResponse stuck.
    const postSaveState: ProviderFormState = {
      ...switchedState,
      saving: false,
      testingResponse: false,
      selectedModel: "model-b",
    };
    const afterStalePostSave = reconcileTestResponseResult(
      postSaveState,
      {
        requestId: 1,
        endpointId: "ep_llama",
        model: "model-a",
        result: { ok: true, message: 'Response OK (model-a): "stale"' },
      },
      2,
    );
    expect(afterStalePostSave).toBe(postSaveState);
    expect(afterStalePostSave?.testingResponse).toBe(false);
    expect(firstRunWizardSource).toContain("cur.saving");
  });

  it("wires onStartChat on FirstRunWizard in App.tsx passing endpointId and model into handleNewChat", () => {
    expect(appSource).toContain("onStartChat={(selection) =>");
    expect(appSource).toContain("void handleNewChat(selection)");
    expect(appSource).toContain("reqBody.endpoint_id = selection.endpointId");
    expect(appSource).toContain("reqBody.model_override = selection.model");
  });
});
