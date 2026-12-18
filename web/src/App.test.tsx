/// <reference types="vite/client" />
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  ScheduledTaskRow,
  ScheduledThreadRow,
  ThreadRow,
  selectAutotileLaunchPair,
} from "./App";
import APP_SOURCE from "./App.tsx?raw";
import STYLES_CSS from "./styles.css?raw";
import THEME_CSS from "./theme.css?raw";
import type { ScheduledTask, Thread } from "./api";

function makeScheduledTask(id: string, overrides: Partial<ScheduledTask> = {}): ScheduledTask {
  return {
    id,
    scheduled_task_id: id,
    project_id: "p_1",
    title: `Cron ${id}`,
    prompt: "do the thing",
    schedule_type: "interval",
    schedule: { type: "interval", everyMs: 3_600_000 },
    enabled: true,
    bind_to_current_thread: false,
    bound_thread_id: null,
    access_mode: "managed",
    harness_id: "native",
    signature_configured: false,
    run_count: 0,
    created_at: "2026-12-14T00:00:00Z",
    updated_at: "2026-12-14T00:00:00Z",
    ...overrides,
  };
}

function makeThread(id: string, overrides: Partial<Thread> = {}): Thread {
  return {
    id,
    project_id: "p_1",
    title: `Thread ${id}`,
    branch: `wb/${id}`,
    base_branch: "main",
    worktree_path: `/tmp/${id}`,
    session: null,
    created_at: "2026-12-14T00:00:00Z",
    archived_at: null,
    ...overrides,
  };
}

// Lightweight Node-only DOM shim for interactive click testing of ThreadRow
// (matches DiffViewer.test.tsx's pure-Node React 19 test harness).
type Listener = (ev: MiniEvent) => void;

class MiniEvent {
  type: string;
  bubbles: boolean;
  cancelable: boolean;
  defaultPrevented = false;
  propagationStopped = false;
  target: MiniNode | null = null;
  currentTarget: MiniNode | null = null;
  constructor(type: string, opts: { bubbles?: boolean; cancelable?: boolean } = {}) {
    this.type = type;
    this.bubbles = opts.bubbles ?? true;
    this.cancelable = opts.cancelable ?? true;
  }
  preventDefault(): void {
    this.defaultPrevented = true;
  }
  stopPropagation(): void {
    this.propagationStopped = true;
  }
  stopImmediatePropagation(): void {
    this.propagationStopped = true;
  }
}

class MiniNode {
  nodeType: number;
  nodeName: string;
  parentNode: MiniNode | null = null;
  childNodes: MiniNode[] = [];
  ownerDocument: MiniDocument;
  private listeners = new Map<string, Set<Listener>>();

  constructor(nodeType: number, nodeName: string, ownerDocument: MiniDocument) {
    this.nodeType = nodeType;
    this.nodeName = nodeName;
    this.ownerDocument = ownerDocument;
  }
  get parentElement(): MiniElement | null {
    return this.parentNode instanceof MiniElement ? this.parentNode : null;
  }
  get firstChild(): MiniNode | null {
    return this.childNodes[0] ?? null;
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
    return this.childNodes.map((c) => c.textContent).join("");
  }
  set textContent(v: string) {
    this.childNodes = [];
    if (v !== "") this.appendChild(new MiniText(v, this.ownerDocument));
  }
  appendChild<T extends MiniNode>(child: T): T {
    if (child.parentNode) child.parentNode.removeChild(child);
    child.parentNode = this;
    this.childNodes.push(child);
    return child;
  }
  insertBefore<T extends MiniNode>(child: T, before: MiniNode | null): T {
    if (child.parentNode) child.parentNode.removeChild(child);
    child.parentNode = this;
    if (!before) {
      this.childNodes.push(child);
      return child;
    }
    const idx = this.childNodes.indexOf(before);
    if (idx < 0) this.childNodes.push(child);
    else this.childNodes.splice(idx, 0, child);
    return child;
  }
  removeChild<T extends MiniNode>(child: T): T {
    const idx = this.childNodes.indexOf(child);
    if (idx >= 0) this.childNodes.splice(idx, 1);
    child.parentNode = null;
    return child;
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
  dispatchEvent(ev: MiniEvent): boolean {
    ev.target = this;
    let cur: MiniNode | null = this;
    while (cur) {
      ev.currentTarget = cur;
      const set = cur.listeners.get(ev.type);
      if (set) {
        for (const fn of [...set]) fn(ev);
      }
      if (!ev.bubbles || ev.propagationStopped) break;
      cur = cur.parentNode;
    }
    return !ev.defaultPrevented;
  }
}

class MiniText extends MiniNode {
  private _text: string;
  constructor(text: string, doc: MiniDocument) {
    super(3, "#text", doc);
    this._text = text;
  }
  get nodeValue(): string {
    return this._text;
  }
  set nodeValue(v: string) {
    this._text = v;
  }
  get data(): string {
    return this._text;
  }
  set data(v: string) {
    this._text = v;
  }
  override get textContent(): string {
    return this._text;
  }
  override set textContent(v: string) {
    this._text = v;
  }
}

class MiniElement extends MiniNode {
  tagName: string;
  namespaceURI = "http://www.w3.org/1999/xhtml";
  style: Record<string, string> = {};
  attrs = new Map<string, string>();
  disabled = false;
  tabIndex = 0;

  constructor(tag: string, doc: MiniDocument) {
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
    this.attrs.set(name, String(val));
    if (name === "disabled") this.disabled = true;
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
  click(): void {
    if (this.disabled) return;
    this.dispatchEvent(new MiniEvent("click", { bubbles: true, cancelable: true }));
  }
  querySelectorAll(selector: string): MiniElement[] {
    const out: MiniElement[] = [];
    const attrMatch = selector.match(/^\[([^=\]]+)(?:="([^"]*)")?\]$/);
    const visit = (node: MiniNode): void => {
      for (const child of node.childNodes) {
        if (child instanceof MiniElement) {
          if (attrMatch) {
            const attrName = attrMatch[1]!;
            const attrVal = attrMatch[2];
            if (
              child.hasAttribute(attrName) &&
              (attrVal === undefined || child.getAttribute(attrName) === attrVal)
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
  querySelector(selector: string): MiniElement | null {
    return this.querySelectorAll(selector)[0] ?? null;
  }
}

class MiniDocument extends MiniNode {
  documentElement: MiniElement;
  body: MiniElement;
  activeElement: MiniElement | null = null;
  defaultView: unknown = null;

  constructor() {
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    super(9, "#document", null as any);
    this.ownerDocument = this;
    this.documentElement = new MiniElement("html", this);
    this.body = new MiniElement("body", this);
    this.appendChild(this.documentElement);
    this.documentElement.appendChild(this.body);
  }
  createElement(tag: string): MiniElement {
    return new MiniElement(tag, this);
  }
  createElementNS(_ns: string, tag: string): MiniElement {
    return new MiniElement(tag, this);
  }
  createTextNode(text: string): MiniText {
    return new MiniText(text, this);
  }
}

function installMiniDom() {
  const doc = new MiniDocument();
  const container = doc.createElement("div");
  doc.body.appendChild(container);
  const g = globalThis as Record<string, unknown>;
  const prevWindow = g.window;
  const prevDocument = g.document;
  const prevElement = g.Element;
  const prevHTMLElement = g.HTMLElement;
  const prevHTMLIFrameElement = g.HTMLIFrameElement;
  const prevNode = g.Node;
  const prevActEnv = g.IS_REACT_ACT_ENVIRONMENT;

  const fakeWin = {
    document: doc,
    setTimeout: globalThis.setTimeout.bind(globalThis),
    clearTimeout: globalThis.clearTimeout.bind(globalThis),
    addEventListener: () => {},
    removeEventListener: () => {},
    Node: MiniNode,
    Element: MiniElement,
    HTMLElement: MiniElement,
    HTMLIFrameElement: class MiniIFrame extends MiniElement {},
  };
  doc.defaultView = fakeWin;
  g.window = fakeWin;
  g.document = doc;
  g.Node = MiniNode;
  g.Element = MiniElement;
  g.HTMLElement = MiniElement;
  g.HTMLIFrameElement = fakeWin.HTMLIFrameElement;
  g.IS_REACT_ACT_ENVIRONMENT = true;

  return {
    container,
    restore: () => {
      g.window = prevWindow;
      g.document = prevDocument;
      g.Element = prevElement;
      g.HTMLElement = prevHTMLElement;
      g.HTMLIFrameElement = prevHTMLIFrameElement;
      g.Node = prevNode;
      g.IS_REACT_ACT_ENVIRONMENT = prevActEnv;
    },
  };
}

let restoreDom: (() => void) | null = null;
afterEach(() => {
  restoreDom?.();
  restoreDom = null;
});

describe("P1 #01 — ThreadRow non-overlapping action group", () => {
  it("renders Add to autotile, Archive, and Delete inside one single flex .row-actions container", () => {
    const html = renderToStaticMarkup(
      <ThreadRow
        thread={makeThread("t_overlap")}
        selected={false}
        held={false}
        liveSession={null}
        autotileSlot={null}
        autotileAddHidden={false}
        onAutotileAdd={() => {}}
        onSelect={() => {}}
        onArchive={() => {}}
        onDelete={() => {}}
      />,
    );

    // Exactly one .row-actions container holds all three buttons side-by-side.
    const actionsMatch = /<span class="row-actions" data-thread-row-actions="true">([\s\S]*?)<\/span>/.exec(
      html,
    );
    expect(actionsMatch).not.toBeNull();
    const actionsInner = actionsMatch![1]!;
    expect(actionsInner).toContain('data-thread-tile-add="t_overlap"');
    expect(actionsInner).toContain('data-archive-thread="t_overlap"');
    expect(actionsInner).toContain('data-delete-thread="t_overlap"');

    // No stray Add to autotile button rendered outside .row-actions.
    const withoutActions = html.replace(actionsMatch![0], "");
    expect(withoutActions).not.toContain("data-thread-tile-add");

    // Order inside the single flex group: Add to autotile -> Archive -> Delete.
    const addIdx = actionsInner.indexOf('data-thread-tile-add="t_overlap"');
    const archiveIdx = actionsInner.indexOf('data-archive-thread="t_overlap"');
    const deleteIdx = actionsInner.indexOf('data-delete-thread="t_overlap"');
    expect(addIdx).toBeGreaterThanOrEqual(0);
    expect(archiveIdx).toBeGreaterThan(addIdx);
    expect(deleteIdx).toBeGreaterThan(archiveIdx);

    // CSS contract: single inline-flex group with gap and non-shrinking .row-act buttons.
    const rowActionsRule = /\.row-actions\s*\{([^}]*)\}/.exec(THEME_CSS);
    expect(rowActionsRule).not.toBeNull();
    expect(rowActionsRule![1]).toContain("display: inline-flex");
    expect(rowActionsRule![1]).toMatch(/gap:\s*[2-9]px/);
    const rowActRule = /\.row-act\s*\{([^}]*)\}/.exec(THEME_CSS);
    expect(rowActRule).not.toBeNull();
    expect(rowActRule![1]).toContain("flex: none");
  });

  it("clicking Add to autotile invokes onAutotileAdd and never arms Delete?", async () => {
    const dom = installMiniDom();
    restoreDom = dom.restore;
    const onAutotileAdd = vi.fn();
    const onArchive = vi.fn();
    const onDelete = vi.fn();
    const onSelect = vi.fn();

    let root!: Root;
    await act(async () => {
      root = createRoot(dom.container as unknown as Element);
      root.render(
        <ThreadRow
          thread={makeThread("t_click")}
          selected={false}
          held={false}
          liveSession={null}
          autotileSlot={null}
          autotileAddHidden={false}
          onAutotileAdd={onAutotileAdd}
          onSelect={onSelect}
          onArchive={onArchive}
          onDelete={onDelete}
        />,
      );
    });

    const actionsGroup = dom.container.querySelector("[data-thread-row-actions]");
    expect(actionsGroup).not.toBeNull();
    const buttons = actionsGroup!.querySelectorAll("button");
    expect(buttons.length).toBe(3);

    const addBtn = dom.container.querySelector('[data-thread-tile-add="t_click"]');
    const deleteBtn = dom.container.querySelector('[data-delete-thread="t_click"]');
    expect(addBtn).not.toBeNull();
    expect(deleteBtn).not.toBeNull();
    expect(addBtn!.parentElement).toBe(actionsGroup);
    expect(deleteBtn!.parentElement).toBe(actionsGroup);

    // Clicking Add to autotile calls onAutotileAdd, never arms Delete? or selects row.
    await act(async () => {
      addBtn!.click();
    });
    expect(onAutotileAdd).toHaveBeenCalledTimes(1);
    expect(onAutotileAdd).toHaveBeenCalledWith("t_click");
    expect(onDelete).not.toHaveBeenCalled();
    expect(onSelect).not.toHaveBeenCalled();
    expect(dom.container.querySelector("[data-delete-confirm]")).toBeNull();

    // Clicking Delete arms Delete? without triggering onAutotileAdd.
    await act(async () => {
      deleteBtn!.click();
    });
    expect(onAutotileAdd).toHaveBeenCalledTimes(1);
    const confirmBtn = dom.container.querySelector("[data-delete-confirm]");
    expect(confirmBtn).not.toBeNull();
    expect(confirmBtn!.textContent).toBe("Delete?");

    await act(async () => {
      root.unmount();
    });
  });
});

describe("P2 #18 — Autotile persistent launcher", () => {
  it("selects the active thread plus a sibling in the same project, with cross-project fallback", () => {
    const p1a = makeThread("t_p1_a", { project_id: "p_1" });
    const p1b = makeThread("t_p1_b", { project_id: "p_1" });
    const p2a = makeThread("t_p2_a", { project_id: "p_2" });

    // Fewer than 2 threads cannot form a multi-pane pair.
    expect(selectAutotileLaunchPair([], null)).toBeNull();
    expect(selectAutotileLaunchPair([p1a], "t_p1_a")).toBeNull();

    // Prefers active thread + another thread from the same project.
    expect(selectAutotileLaunchPair([p1a, p2a, p1b], "t_p1_a", "p_1")).toEqual([
      "t_p1_a",
      "t_p1_b",
    ]);

    // Falls back to another project's thread when the active project only has one thread.
    expect(selectAutotileLaunchPair([p1a, p2a], "t_p2_a", "p_2")).toEqual([
      "t_p2_a",
      "t_p1_a",
    ]);

    // When no thread is selected, starts from the selected project's thread if present.
    expect(selectAutotileLaunchPair([p1a, p2a, p1b], null, "p_2")).toEqual([
      "t_p2_a",
      "t_p1_a",
    ]);
  });

  it("wires persistent autotile grid launchers in both the Projects rail header and ThreadView header", () => {
    expect(APP_SOURCE).toContain("data-autotile-rail-toggle");
    expect(APP_SOURCE).toContain("data-autotile-toggle");
    expect(APP_SOURCE).toContain("onClick={handleToggleAutotile}");
    expect(APP_SOURCE).toContain("onClick={onToggleAutotile}");
  });
});

describe("Scheduled sidebar — task row Delete + paused badge", () => {
  it("Delete arms 'Delete?' on first click and deletes via API on second click", async () => {
    const dom = installMiniDom();
    restoreDom = dom.restore;
    const onDelete = vi.fn();

    let root!: Root;
    await act(async () => {
      root = createRoot(dom.container as unknown as Element);
      root.render(
        <ScheduledTaskRow
          task={makeScheduledTask("st_1")}
          projectLabel="workbench"
          summary="every 1h"
          onDelete={onDelete}
        />,
      );
    });

    const actions = dom.container.querySelector("[data-scheduled-task-actions]");
    expect(actions).not.toBeNull();
    const delBtn = dom.container.querySelector('[data-delete-scheduled-task="st_1"]');
    expect(delBtn).not.toBeNull();
    expect(delBtn!.parentElement).toBe(actions);

    // First click only arms the 2-step confirm; nothing is deleted.
    await act(async () => {
      delBtn!.click();
    });
    expect(onDelete).not.toHaveBeenCalled();
    const confirm = dom.container.querySelector("[data-delete-confirm]");
    expect(confirm).not.toBeNull();
    expect(confirm!.textContent).toBe("Delete?");
    expect(confirm!.getAttribute("title")).toBe("deletes this scheduled task");

    // Second click runs the delete.
    await act(async () => {
      confirm!.click();
    });
    expect(onDelete).toHaveBeenCalledTimes(1);
    expect(dom.container.querySelector("[data-delete-confirm]")).toBeNull();

    await act(async () => {
      root.unmount();
    });
  });

  it("disabled scheduled tasks render a clear paused badge", () => {
    const pausedHtml = renderToStaticMarkup(
      <ScheduledTaskRow
        task={makeScheduledTask("st_paused", { enabled: false })}
        projectLabel="workbench"
        summary="every 1h"
        onDelete={() => {}}
      />,
    );
    expect(pausedHtml).toContain('data-scheduled-task-paused="st_paused"');
    expect(pausedHtml).toContain(">paused<");

    const liveHtml = renderToStaticMarkup(
      <ScheduledTaskRow
        task={makeScheduledTask("st_live")}
        projectLabel="workbench"
        summary="every 1h"
        onDelete={() => {}}
      />,
    );
    expect(liveHtml).not.toContain("paused");
  });

  it("CSS contract: paused badge matches .meta .row-paused and never unconditionally hides > .meta", () => {
    // ScheduledTaskRow puts .row-paused inside .meta (not .scheduled-row-meta),
    // so styles.css must style .meta .row-paused (or .row-paused) with --warn.
    expect(STYLES_CSS).toMatch(/\.meta\s+\.row-paused\s*\{[^}]*--warn/s);
    expect(STYLES_CSS).not.toContain(".scheduled-row-meta .row-paused");
    // Never unconditionally hide > .meta at rest on every row with actions.
    expect(STYLES_CSS).not.toContain(".thread-row:has(.row-actions .row-act) > .meta");
    // Scoped strictly to hover / focus-within / armed confirm (matching theme.css).
    expect(STYLES_CSS).toContain(".thread-row:hover > .meta");
    expect(STYLES_CSS).toContain(".thread-row:focus-within > .meta");
    expect(STYLES_CSS).toContain(".thread-row:has(.row-act-confirm) > .meta");
    // .scheduled-row-meta lives inside .grow (not a direct child of .thread-row).
    expect(STYLES_CSS).not.toContain("> .scheduled-row-meta");
    // .row-actions fade-in is scoped to .thread-row hover/focus-within too,
    // so scheduled rows (which carry .thread-row) get the same behavior.
    expect(THEME_CSS).toContain(".thread-row:hover > .row-actions");
    expect(THEME_CSS).toContain(".thread-row:focus-within > .row-actions");
  });
});

describe("Scheduled sidebar — kind='scheduled' thread rows", () => {
  it("expose non-overlapping inline Archive and 2-step Delete actions", async () => {
    const dom = installMiniDom();
    restoreDom = dom.restore;
    const onArchive = vi.fn();
    const onDelete = vi.fn();
    const onSelect = vi.fn();

    let root!: Root;
    await act(async () => {
      root = createRoot(dom.container as unknown as Element);
      root.render(
        <ScheduledThreadRow
          thread={makeThread("sch_thread", { kind: "scheduled" })}
          status="idle"
          onSelect={onSelect}
          onArchive={onArchive}
          onDelete={onDelete}
        />,
      );
    });

    const actions = dom.container.querySelector("[data-scheduled-thread-actions]");
    expect(actions).not.toBeNull();
    const archiveBtn = dom.container.querySelector('[data-archive-scheduled-thread="sch_thread"]');
    const deleteBtn = dom.container.querySelector('[data-delete-scheduled-thread="sch_thread"]');
    expect(archiveBtn).not.toBeNull();
    expect(deleteBtn).not.toBeNull();
    // Both actions live inside the single .row-actions flex group (no overlap).
    expect(archiveBtn!.parentElement).toBe(actions);
    expect(deleteBtn!.parentElement).toBe(actions);

    // 2-step delete on the thread row as well.
    await act(async () => {
      deleteBtn!.click();
    });
    expect(onDelete).not.toHaveBeenCalled();
    expect(onArchive).not.toHaveBeenCalled();
    const confirm = dom.container.querySelector("[data-delete-confirm]");
    expect(confirm).not.toBeNull();
    expect(confirm!.textContent).toBe("Delete?");
    expect(confirm!.getAttribute("title")).toBe(
      "deletes the thread, its transcript and its worktree; the branch is kept",
    );
    await act(async () => {
      confirm!.click();
    });
    expect(onDelete).toHaveBeenCalledTimes(1);

    await act(async () => {
      root.unmount();
    });
  });

  it("wired into App: scheduled thread rows and task rows render the exported row components", () => {
    expect(APP_SOURCE).toContain("<ScheduledThreadRow");
    expect(APP_SOURCE).toContain("<ScheduledTaskRow");
    expect(APP_SOURCE).toContain("data-scheduled-thread-actions");
    expect(APP_SOURCE).toContain("data-archive-scheduled-thread");
    expect(APP_SOURCE).toContain("data-delete-scheduled-thread");
    expect(APP_SOURCE).toContain("data-scheduled-task-actions");
    expect(APP_SOURCE).toContain("data-delete-scheduled-task");
    expect(APP_SOURCE).toContain("deleteScheduledTaskRow");
    // deleteScheduledTaskRow must guard against null selectedProject instead of calling refreshThreads("").
    expect(APP_SOURCE).not.toContain('refreshThreads(selectedProject ?? "")');
  });
});
