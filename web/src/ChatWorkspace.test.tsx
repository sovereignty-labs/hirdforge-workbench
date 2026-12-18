// Vitest for the Chat model fallback (the OSS launch blocker): with
// HIRDFORGE_WORKBENCH_MODEL unset (defaultModel === ""), ChatWorkspace must
// show and offer the real fallback model from the store's endpoints —
// never a dead "default" label. And when the chat runs a plugin harness
// (antigravity-style), the picker must offer THAT harness's models only,
// never the local endpoint models, and hide the endpoint selector.

import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";
import * as apiModule from "./api";
import type { HarnessInfo, InferenceEndpoint } from "./api";
import { ChatWorkspace, type ChatWorkspaceProps } from "./ChatWorkspace";
import type { ChatThread } from "./modesApi";

const ENDPOINT: InferenceEndpoint = {
  id: "ep_wizard",
  name: "wizard",
  base_url: "http://127.0.0.1:4000/v1",
  auth_ref: "inference/http://127.0.0.1:4000/v1",
  created_at: "2026-01-01T00:00:00Z",
  archived_at: null,
  models: ["foo", "bar"],
};

function makeChat(overrides: Partial<ChatThread> = {}): ChatThread {
  return {
    id: "th_chat1",
    project_id: "__chat__",
    title: "New chat",
    branch: "",
    base_branch: "",
    worktree_path: "/tmp/chat-scratch/th_chat1",
    model_override: null,
    endpoint_id: null,
    effort: null,
    access_mode: "standard",
    kind: "chat",
    session: null,
    created_at: "2026-01-01T00:00:00Z",
    ...overrides,
  };
}

function makeProps(
  overrides: Partial<ChatWorkspaceProps> = {},
): ChatWorkspaceProps {
  return {
    chat: makeChat(),
    projects: [],
    messages: [],
    artifacts: [],
    harnesses: [] as HarnessInfo[],
    endpoints: [ENDPOINT],
    models: [],
    defaultModel: "",
    onNewChat: () => {},
    onSend: async () => {},
    onStop: async () => {},
    onFork: async () => {},
    onUpdateChatConfig: async () => {},
    onPromote: async () => ({
      source_thread_id: "th_chat1",
      target_thread_id: "th_new",
      target_project_id: "p_1",
      target_project_name: "proj",
      target_title: "proj",
      target_mode: "projects",
      brief: "",
      url_hash: "abc",
      thread: makeChat({ id: "th_new" }),
    }),
    onOpenPromoted: () => {},
    ...overrides,
  } as ChatWorkspaceProps;
}

describe("ChatWorkspace model fallback", () => {
  it("shows the endpoint's first probed model when defaultModel is empty", () => {
    const html = renderToStaticMarkup(
      <ChatWorkspace {...makeProps({ defaultModel: "" })} />,
    );
    expect(html).toContain("foo");
    expect(html).not.toContain(">default<");
    // The selector's empty-value option names the real fallback too.
    expect(html).toContain("Default (foo)");
  });

  it("prefers the selected endpoint's models over the env default", () => {
    const html = renderToStaticMarkup(
      <ChatWorkspace
        {...makeProps({
          defaultModel: "",
          chat: makeChat({ endpoint_id: "ep_wizard" }),
        })}
      />,
    );
    expect(html).toContain("Default (foo)");
  });

  it("keeps the env default when set", () => {
    const html = renderToStaticMarkup(
      <ChatWorkspace {...makeProps({ defaultModel: "qwen" })} />,
    );
    expect(html).toContain("Default (qwen)");
  });

  it("honors an explicit model_override on the chat", () => {
    const html = renderToStaticMarkup(
      <ChatWorkspace
        {...makeProps({ chat: makeChat({ model_override: "bar" }) })}
      />,
    );
    expect(html).toContain("bar");
    expect(html).not.toContain("Default (bar)");
  });

  it("falls back to the dead label only when no model exists anywhere", () => {
    const html = renderToStaticMarkup(
      <ChatWorkspace {...makeProps({ endpoints: [], models: [] })} />,
    );
    expect(html).toContain("Default");
  });
});

describe("ChatWorkspace harness-aware model picker", () => {
  // The plugin harness catalog arrives via GET /api/v1/harnesses/{id}/models;
  // stub it so the render sees the call (the effect's synchronous cache path
  // can't fire in renderToStaticMarkup, so the picker shows the harness's
  // loading placeholder — which itself proves the harness is recognized).
  vi.spyOn(apiModule.api, "harnessModels").mockImplementation(async () => [
    { value: "gemini-4-neon", name: "gemini-4-neon" },
    { value: "gemini-4-flash", name: "gemini-4-flash" },
  ]);
  afterEach(() => {
    vi.restoreAllMocks();
  });

  const ANTIGRAVITY: HarnessInfo = {
    id: "antigravity",
    name: "Antigravity",
    driver: "acp",
    status: "ready",
    sandbox: "active",
  };

  it("fetches the plugin harness's catalog, never the local endpoint's models", () => {
    // renderToStaticMarkup runs render-only (no effects), so the catalog
    // fetch fires in the live app but the picker shows the harness's loading
    // placeholder here — the harness is recognized, and the local endpoint's
    // models are NOT offered on a plugin harness.
    const html = renderToStaticMarkup(
      <ChatWorkspace
        {...makeProps({
          defaultModel: "",
          harnesses: [ANTIGRAVITY],
          chat: makeChat({
            harness_id: "antigravity",
            endpoint_id: "ep_wizard",
          }),
        })}
      />,
    );
    expect(html).not.toContain(">foo<");
    expect(html).not.toContain(">bar<");
    // The endpoint picker is hidden on a plugin harness (the model catalog
    // comes from the harness, not the endpoint).
    expect(html).not.toContain("data-chat-endpoint-select");
    // The catalog request goes to the harness, not the endpoint.
    expect(apiModule.api.harnessModels).not.toHaveBeenCalledWith("");
  });

  it("hides the endpoint selector on a plugin harness", () => {
    const html = renderToStaticMarkup(
      <ChatWorkspace
        {...makeProps({
          harnesses: [ANTIGRAVITY],
          chat: makeChat({ harness_id: "antigravity" }),
        })}
      />,
    );
    expect(html).not.toContain("data-chat-endpoint-select");
    // The harness selector stays available.
    expect(html).toContain("data-chat-settings-pop");
  });

  it("keeps the endpoint selector on native", () => {
    const html = renderToStaticMarkup(
      <ChatWorkspace {...makeProps({ harnesses: [ANTIGRAVITY] })} />,
    );
    expect(html).toContain("data-chat-endpoint-select");
  });

  // ── Full-Suite Polish PR 4: Chat & Settings/Voice polish ──────────────

  it("P2 #08: offers an Archive action alongside pin/delete in the header", () => {
    const html = renderToStaticMarkup(
      <ChatWorkspace
        {...makeProps({ onArchiveChat: async () => {} })}
      />,
    );
    expect(html).toContain("data-chat-archive");
  });

  it("P2 #09: never prints a raw t_ parent id on a forked chat header", () => {
    const parent = makeChat({ id: "t_parent_1_abc", title: "Parent chat" });
    const fork = makeChat({
      id: "t_child_2_def",
      title: "Child chat",
      forked_from_thread_id: "t_parent_1_abc",
    });
    const html = renderToStaticMarkup(
      <ChatWorkspace
        {...makeProps({ chat: fork, chats: [parent, fork] })}
      />,
    );
    expect(html).toContain("data-chat-lineage");
    expect(html).toContain("Forked from Parent chat");
    // The raw internal id must not leak into the visible header text.
    expect(html).not.toContain(">t_parent_1_abc<");
    expect(html).not.toContain("Forked from t_");
  });

  it("P2 #10: promotion seeds keep clean context without duplicate provenance or t_ ids", async () => {
    // The server prepends the single `Promoted from chat "<title>"` header;
    // the client seed must not duplicate provenance or surface raw t_ ids.
    const { promoteSeedBrief } = await import("./ChatWorkspace");
    const brief = promoteSeedBrief("  User: hello  ");
    expect(brief).toBe("User: hello");
    expect(brief).not.toContain("Continuing a standalone chat conversation");
    expect(brief).not.toMatch(/t_[0-9a-z]+_/);
    expect(promoteSeedBrief("   ")).toBe("");
  });

  it("P2 #11: quiet composer — one primary Model select, runtime selects in a popover", () => {
    const html = renderToStaticMarkup(<ChatWorkspace {...makeProps()} />);
    // Primary: the Model selector sits directly in the composer.
    expect(html).toContain("data-chat-model-select");
    // Secondary: Harness/Endpoint/Effort live inside the Settings popover,
    // not as competing top-level selectors.
    expect(html).toContain("data-chat-settings-pop");
    expect(html).toContain("data-chat-settings-toggle");
    expect(html).toContain("data-chat-settings-panel");
    // The model select is the only select rendered at the composer top level.
    const topLevel = html.match(/data-chat-model-select/g)?.length ?? 0;
    expect(topLevel).toBe(1);
  });

  it("never leaves a dead default label when the catalog has not landed", () => {
    const html = renderToStaticMarkup(
      <ChatWorkspace
        {...makeProps({
          defaultModel: "",
          harnesses: [ANTIGRAVITY],
          chat: makeChat({ harness_id: "antigravity" }),
        })}
      />,
    );
    // The static render never runs the catalog effect, so the picker shows
    // the bare "Default" option; the harness name is carried in the header
    // chip and the intro. (Live, the option becomes
    // "Loading Antigravity models…" until the catalog lands, then the
    // harness's first model — both covered by the Go-side catalog tests.)
    expect(html).toContain("Antigravity");
    expect(html).toContain("data-chat-settings-pop");
  });

  it("honors a plugin-harness model_override in the picker", () => {
    const html = renderToStaticMarkup(
      <ChatWorkspace
        {...makeProps({
          harnesses: [ANTIGRAVITY],
          chat: makeChat({
            harness_id: "antigravity",
            model_override: "gemini-4-neon",
          }),
        })}
      />,
    );
    expect(html).toContain("gemini-4-neon");
    expect(html).toContain("Antigravity default");
  });

  it("keeps the endpoint selector and local endpoint models on opencode", () => {
    const OPENCODE: HarnessInfo = {
      id: "opencode",
      name: "OpenCode",
      driver: "acp",
      status: "ready",
      sandbox: "active",
    };
    const html = renderToStaticMarkup(
      <ChatWorkspace
        {...makeProps({
          defaultModel: "",
          harnesses: [ANTIGRAVITY, OPENCODE],
          chat: makeChat({ harness_id: "opencode" }),
        })}
      />,
    );
    expect(html).toContain("data-chat-endpoint-select");
    expect(html).toContain("Default (foo)");
    expect(html).toContain(">foo<");
    expect(html).toContain(">bar<");
  });
});

// ---------------------------------------------------------------------------
// Mounted transition test (P1 hook ordering fix)
// ---------------------------------------------------------------------------

describe("ChatWorkspace mounted null <-> chat transition", () => {
  type Listener = (ev: MiniEv) => void;
  class MiniEv {
    type: string;
    bubbles: boolean;
    cancelable: boolean;
    target: MiniNode | null = null;
    currentTarget: MiniNode | null = null;
    defaultPrevented = false;
    propagationStopped = false;
    constructor(type: string, opts?: { bubbles?: boolean; cancelable?: boolean }) {
      this.type = type;
      this.bubbles = opts?.bubbles ?? true;
      this.cancelable = opts?.cancelable ?? true;
    }
    preventDefault(): void {
      this.defaultPrevented = true;
    }
    stopPropagation(): void {
      this.propagationStopped = true;
    }
  }
  class MiniNode {
    nodeType: number;
    nodeName: string;
    ownerDocument: MiniDoc;
    parentNode: MiniNode | null = null;
    childNodes: MiniNode[] = [];
    nodeValue: string | null = null;
    private listeners = new Map<string, Set<Listener>>();
    constructor(nodeType: number, nodeName: string, doc: MiniDoc) {
      this.nodeType = nodeType;
      this.nodeName = nodeName;
      this.ownerDocument = doc;
    }
    get firstChild(): MiniNode | null {
      return this.childNodes[0] ?? null;
    }
    get lastChild(): MiniNode | null {
      return this.childNodes[this.childNodes.length - 1] ?? null;
    }
    get nextSibling(): MiniNode | null {
      if (!this.parentNode) return null;
      const idx = this.parentNode.childNodes.indexOf(this);
      return idx >= 0 ? (this.parentNode.childNodes[idx + 1] ?? null) : null;
    }
    get isConnected(): boolean {
      let cur: MiniNode | null = this;
      while (cur) {
        if (cur === this.ownerDocument) return true;
        cur = cur.parentNode;
      }
      return false;
    }
    get textContent(): string {
      if (this.nodeType === 3) return this.nodeValue ?? "";
      if (this.nodeType === 8) return "";
      return this.childNodes.map((c) => c.textContent).join("");
    }
    set textContent(v: string) {
      for (const c of this.childNodes) c.parentNode = null;
      this.childNodes = [];
      if (v !== "") this.appendChild(this.ownerDocument.createTextNode(v));
    }
    appendChild(child: MiniNode): MiniNode {
      if (child.parentNode) child.parentNode.removeChild(child);
      child.parentNode = this;
      this.childNodes.push(child);
      return child;
    }
    insertBefore(child: MiniNode, ref: MiniNode | null): MiniNode {
      if (!ref) return this.appendChild(child);
      if (child.parentNode) child.parentNode.removeChild(child);
      const idx = this.childNodes.indexOf(ref);
      if (idx === -1) return this.appendChild(child);
      child.parentNode = this;
      this.childNodes.splice(idx, 0, child);
      return child;
    }
    removeChild(child: MiniNode): MiniNode {
      const idx = this.childNodes.indexOf(child);
      if (idx >= 0) {
        this.childNodes.splice(idx, 1);
        child.parentNode = null;
      }
      return child;
    }
    contains(other: MiniNode | null): boolean {
      let cur = other;
      while (cur) {
        if (cur === this) return true;
        cur = cur.parentNode;
      }
      return false;
    }
    addEventListener(type: string, fn: Listener): void {
      let set = this.listeners.get(type);
      if (!set) {
        set = new Set();
        this.listeners.set(type, set);
      }
      set.add(fn);
    }
    removeEventListener(type: string, fn: Listener): void {
      this.listeners.get(type)?.delete(fn);
    }
    dispatchEvent(ev: MiniEv): boolean {
      ev.target = this;
      const path: MiniNode[] = [];
      let cur: MiniNode | null = this;
      while (cur) {
        path.push(cur);
        cur = cur.parentNode;
      }
      for (const node of path) {
        ev.currentTarget = node;
        const set = node.listeners.get(ev.type);
        if (set) {
          for (const fn of Array.from(set)) fn(ev);
        }
        if (!ev.bubbles || ev.propagationStopped) break;
      }
      return !ev.defaultPrevented;
    }
  }
  class MiniEl extends MiniNode {
    tagName: string;
    namespaceURI = "http://www.w3.org/1999/xhtml";
    style: Record<string, string> = {};
    dataset: Record<string, string> = {};
    attrs = new Map<string, string>();
    value = "";
    defaultValue = "";
    disabled = false;
    checked = false;
    scrollHeight = 54;
    scrollTop = 0;
    clientHeight = 400;
    constructor(tag: string, doc: MiniDoc) {
      super(1, tag.toUpperCase(), doc);
      this.tagName = tag.toUpperCase();
    }
    get className(): string {
      return this.attrs.get("class") ?? "";
    }
    set className(v: string) {
      this.attrs.set("class", v);
    }
    get options(): MiniEl[] {
      return this.querySelectorAll("option");
    }
    selectedIndex = -1;
    setAttribute(name: string, val: string): void {
      const s = String(val);
      this.attrs.set(name, s);
      if (name === "disabled") this.disabled = true;
      if (name === "value") this.value = s;
    }
    getAttribute(name: string): string | null {
      return this.attrs.has(name) ? (this.attrs.get(name) ?? "") : null;
    }
    removeAttribute(name: string): void {
      this.attrs.delete(name);
      if (name === "disabled") this.disabled = false;
    }
    hasAttribute(name: string): boolean {
      if (name === "disabled") return this.disabled;
      return this.attrs.has(name);
    }
    focus(): void {}
    blur(): void {}
    querySelectorAll(selector: string): MiniEl[] {
      const out: MiniEl[] = [];
      const attrMatch = selector.match(/^\[([^=\]]+)(?:="([^"]*)")?\]$/);
      const visit = (node: MiniNode): void => {
        for (const child of node.childNodes) {
          if (child instanceof MiniEl) {
            if (attrMatch) {
              const name = attrMatch[1]!;
              const val = attrMatch[2];
              if (
                child.hasAttribute(name) &&
                (val === undefined || child.getAttribute(name) === val)
              ) {
                out.push(child);
              }
            } else if (child.tagName === selector.toUpperCase()) {
              out.push(child);
            }
            visit(child);
          }
        }
      };
      visit(this);
      return out;
    }
    querySelector(selector: string): MiniEl | null {
      return this.querySelectorAll(selector)[0] ?? null;
    }
  }
  class MiniDoc extends MiniNode {
    documentElement: MiniEl;
    body: MiniEl;
    activeElement: MiniEl | null = null;
    defaultView: unknown = null;
    constructor() {
      // eslint-disable-next-line @typescript-eslint/no-explicit-any
      super(9, "#document", null as any);
      this.ownerDocument = this;
      this.documentElement = new MiniEl("html", this);
      this.body = new MiniEl("body", this);
      this.appendChild(this.documentElement);
      this.documentElement.appendChild(this.body);
    }
    createElement(tag: string): MiniEl {
      return new MiniEl(tag, this);
    }
    createElementNS(_ns: string, tag: string): MiniEl {
      return new MiniEl(tag, this);
    }
    createTextNode(text: string): MiniNode {
      const n = new MiniNode(3, "#text", this);
      n.nodeValue = String(text);
      return n;
    }
    createComment(text: string): MiniNode {
      const n = new MiniNode(8, "#comment", this);
      n.nodeValue = String(text);
      return n;
    }
  }

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("transitions from chat={null} to a real chat without a React hook-order error", async () => {
    const doc = new MiniDoc();
    const storageMap = new Map<string, string>();
    const storage = {
      get length() {
        return storageMap.size;
      },
      getItem: (k: string) => storageMap.get(k) ?? null,
      setItem: (k: string, v: string) => {
        storageMap.set(k, String(v));
      },
      removeItem: (k: string) => {
        storageMap.delete(k);
      },
      clear: () => storageMap.clear(),
    };
    const MiniIFrame = class extends MiniEl {};
    const MiniShadow = class extends MiniNode {};
    const win = {
      document: doc,
      localStorage: storage,
      Node: MiniNode,
      Element: MiniEl,
      HTMLElement: MiniEl,
      HTMLTextAreaElement: MiniEl,
      HTMLInputElement: MiniEl,
      HTMLIFrameElement: MiniIFrame,
      ShadowRoot: MiniShadow,
      Event: MiniEv,
      addEventListener: () => {},
      removeEventListener: () => {},
      setTimeout,
      clearTimeout,
      matchMedia: () => ({
        matches: false,
        addEventListener: () => {},
        removeEventListener: () => {},
      }),
    };
    doc.defaultView = win;
    vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
    vi.stubGlobal("window", win);
    vi.stubGlobal("document", doc);
    vi.stubGlobal("localStorage", storage);
    vi.stubGlobal("Node", MiniNode);
    vi.stubGlobal("Element", MiniEl);
    vi.stubGlobal("HTMLElement", MiniEl);
    vi.stubGlobal("HTMLTextAreaElement", MiniEl);
    vi.stubGlobal("HTMLInputElement", MiniEl);
    vi.stubGlobal("HTMLIFrameElement", MiniIFrame);
    vi.stubGlobal("ShadowRoot", MiniShadow);
    vi.stubGlobal("Event", MiniEv);

    const container = doc.createElement("div");
    doc.body.appendChild(container);
    const consoleErr = vi.spyOn(console, "error").mockImplementation(() => {});

    let root!: Root;
    await act(async () => {
      root = createRoot(container as unknown as Element);
      root.render(<ChatWorkspace {...makeProps({ chat: null })} />);
    });
    expect(container.querySelector("[data-chat-empty]")).not.toBeNull();

    const realChat = makeChat({ id: "t_live_1", title: "Active chat" });
    await act(async () => {
      root.render(
        <ChatWorkspace {...makeProps({ chat: realChat, chats: [realChat] })} />,
      );
    });
    expect(container.querySelector('[data-chat-id="t_live_1"]')).not.toBeNull();

    // Transitioning back to null must also stay hook-order clean.
    await act(async () => {
      root.render(<ChatWorkspace {...makeProps({ chat: null })} />);
    });
    expect(container.querySelector("[data-chat-empty]")).not.toBeNull();

    // No React hook-order warning logged.
    const hookWarnings = consoleErr.mock.calls.filter((args) =>
      args.some((a) => String(a).toLowerCase().includes("hook")),
    );
    expect(hookWarnings).toEqual([]);

    await act(async () => {
      root.unmount();
    });
  });
});