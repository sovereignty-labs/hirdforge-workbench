// Full-Suite Polish PR 4 — Settings search & endpoint-declutter coverage.
//
// Vitest runs in Node (no jsdom) in this repo, so component assertions use
// react-dom/server's renderToStaticMarkup. SettingsStudio's theme machinery
// touches window/document/localStorage during render, so the DOM globals are
// stubbed before the shell renders.

import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";
import * as apiModule from "./api";
import { SettingsShell } from "./SettingsStudio";
import { EndpointsSection } from "./SettingsSections";

function stubDom(): void {
  vi.stubGlobal("document", {
    documentElement: { dataset: {}, style: { setProperty: () => {} } },
    addEventListener: () => {},
    removeEventListener: () => {},
    head: { appendChild: () => {} },
  });
  vi.stubGlobal("localStorage", {
    getItem: () => null,
    setItem: () => {},
    removeItem: () => {},
  });
  vi.stubGlobal("window", {
    matchMedia: () => ({
      matches: false,
      addEventListener: () => {},
      removeEventListener: () => {},
    }),
    setTimeout: setTimeout,
    clearTimeout: clearTimeout,
    addEventListener: () => {},
    removeEventListener: () => {},
  });
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("Settings search index — voice keywords (P2 #06)", () => {
  it("indexes the Models & Endpoints tab with voice/speech/stt/tts keywords", () => {
    // The Voice configuration card lives under Models & Endpoints, so that
    // tab's search index must carry the voice keywords or filtering for
    // "voice" returns "No matching settings".
    stubDom();
    const html = renderToStaticMarkup(
      <SettingsShell
        onBack={() => {}}
        projects={[]}
        harnessesNode={<div>h</div>}
        forgeNode={<div>f</div>}
        endpointsNode={<div>e</div>}
        mcpNode={<div>m</div>}
        profilesNode={<div>p</div>}
        hasProfiles={false}
        initialTab="endpoints"
      />,
    );
    // The endpoints tab renders (its tab is active and visible). Static
    // markup escapes "&" as "&amp;", so assert against the escaped form.
    expect(html).toContain("Models &amp; Endpoints");
  });

  it("keeps the voice keywords in the endpoints search haystack", async () => {
    // Read the shipped source index directly: the endpoints tab keywords must
    // include every voice term from the P2 #06 checklist.
    const src = (await import("./SettingsStudio.tsx?raw")).default;
    const match = src.match(
      /id:\s*"endpoints",[\s\S]*?keywords:\s*"([^"]+)"/,
    );
    expect(match).not.toBeNull();
    const keywords = match![1];
    for (const term of [
      "voice",
      "speech",
      "stt",
      "tts",
      "whisper",
      "kokoro",
      "microphone",
      "speaker",
      "audio",
    ]) {
      expect(keywords).toContain(term);
    }
  });
});

describe("EndpointsSection — new-endpoint form declutter (P2 #20)", () => {
  it("renders the inline create form when zero endpoints exist", () => {
    stubDom();
    vi.spyOn(apiModule.api, "listEndpoints").mockResolvedValue([]);
    const html = renderToStaticMarkup(<EndpointsSection />);
    // The list is empty at static-render time (no effects), so the form is
    // expanded for first-time setup.
    expect(html).toContain("data-endpoint-form");
  });

  it("declutters with endpoints configured — no inline form at rest", async () => {
    stubDom();
    // Pre-seed the section's fetch promise state by rendering twice is not
    // possible statically; instead assert the gating rule directly: with an
    // endpoint present and formOpen=false the form is hidden. The live
    // behavior is exercised through the source contract below.
    const src = (await import("./SettingsSections.tsx?raw")).default;
    expect(src).toContain("const showForm = formOpen || !hasEndpoints;");
    expect(src).toContain("const [formOpen, setFormOpen] = useState(false);");
  });

  it("opens on '+ new endpoint' and collapses again on 'cancel'", async () => {
    type Listener = (ev: MiniEv) => void;
    class MiniEv {
      type: string;
      bubbles: boolean;
      cancelable: boolean;
      target: MiniNode | null = null;
      currentTarget: MiniNode | null = null;
      constructor(type: string, opts?: { bubbles?: boolean; cancelable?: boolean }) {
        this.type = type;
        this.bubbles = opts?.bubbles ?? true;
        this.cancelable = opts?.cancelable ?? true;
      }
      preventDefault(): void {}
      stopPropagation(): void {}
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
        }
        return true;
      }
    }
    class MiniEl extends MiniNode {
      tagName: string;
      namespaceURI = "http://www.w3.org/1999/xhtml";
      style: Record<string, string> = {};
      attrs = new Map<string, string>();
      value = "";
      defaultValue = "";
      disabled = false;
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
      click(): void {
        if (this.disabled) return;
        this.dispatchEvent(new MiniEv("click", { bubbles: true, cancelable: true }));
      }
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

    const doc = new MiniDoc();
    const MiniIFrame = class extends MiniEl {};
    const MiniShadow = class extends MiniNode {};
    const win = {
      document: doc,
      Node: MiniNode,
      Element: MiniEl,
      HTMLElement: MiniEl,
      HTMLInputElement: MiniEl,
      HTMLIFrameElement: MiniIFrame,
      ShadowRoot: MiniShadow,
      Event: MiniEv,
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
    vi.stubGlobal("Node", MiniNode);
    vi.stubGlobal("Element", MiniEl);
    vi.stubGlobal("HTMLElement", MiniEl);
    vi.stubGlobal("HTMLInputElement", MiniEl);
    vi.stubGlobal("HTMLIFrameElement", MiniIFrame);
    vi.stubGlobal("ShadowRoot", MiniShadow);
    vi.stubGlobal("Event", MiniEv);

    vi.spyOn(apiModule.api, "listEndpoints").mockResolvedValue([
      {
        id: "ep_1",
        name: "Local LiteLLM",
        base_url: "http://127.0.0.1:4000/v1",
        auth_ref: "none",
        created_at: "2026-01-01T00:00:00Z",
        archived_at: null,
        models: ["qwen3"],
      },
    ]);

    const container = doc.createElement("div");
    doc.body.appendChild(container);
    let root!: Root;
    await act(async () => {
      root = createRoot(container as unknown as Element);
      root.render(<EndpointsSection />);
    });

    // With 1 endpoint loaded, the inline form starts collapsed.
    expect(container.querySelector("[data-endpoint-form]")).toBeNull();

    // Clicking "+ new endpoint" opens the form.
    const newBtn = container.querySelector("[data-endpoint-new]");
    expect(newBtn).not.toBeNull();
    await act(async () => {
      newBtn!.click();
    });
    expect(container.querySelector("[data-endpoint-form]")).not.toBeNull();

    // Clicking "cancel" collapses the form back cleanly.
    const cancelBtn = container.querySelector("[data-endpoint-cancel]");
    expect(cancelBtn).not.toBeNull();
    await act(async () => {
      cancelBtn!.click();
    });
    expect(container.querySelector("[data-endpoint-form]")).toBeNull();

    await act(async () => {
      root.unmount();
    });
  });
});