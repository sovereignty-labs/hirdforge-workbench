/// <reference types="vite/client" />
// Call Mode Mic Mute Button + `M` keybinding — unit tests.
//
// The repo runs Vitest in the node environment (no jsdom), so:
// - the recorder mute behavior is pinned with the same FakeMediaRecorder /
//   FakeAudioContext stubs the existing voiceClient suite uses;
// - the hotkey contract is pinned through the pure muteHotkeyFor helper;
// - the interactive UI contract (button toggle, keydown wiring, call-exit
//   reset) runs against the pure-Node mini-DOM harness (react-dom/client +
//   act) used by App.test.tsx, with a fake stream counting getUserMedia.

import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";

import { VoiceControls, shouldHideOfflineVoice } from "./VoiceControls";
import {
  DEFAULT_HANDS_FREE_SILENCE_MS,
  VoiceRecorderController,
  muteHotkeyFor,
  __resetSharedVoiceProbe,
} from "./voiceClient";

vi.mock("./voiceApi", async (importOriginal) => ({
  ...(await importOriginal<typeof import("./voiceApi")>()),
  fetchVoiceStatus: vi.fn(async () => ({ available: true }) as never),
}));

const flush = async (times = 8): Promise<void> => {
  for (let i = 0; i < times; i++) await Promise.resolve();
};

// --- recorder mute behavior (fake mic world) --------------------------------

interface FakeTrack {
  enabled: boolean;
  kind: string;
  stopped: boolean; // eslint-disable-line

  stop(): void;
}

function makeFakeTracks(count = 1): FakeTrack[] {
  return Array.from({ length: count }, () => {
    const t: FakeTrack = {
      enabled: true,
      kind: "audio",
      stopped: false,
      stop() {
        t.stopped = true;
      },
    };
    return t;
  });
}

function stubMicWorld() {
  const g = globalThis as unknown as Record<string, unknown>;
  let micLevel = 0;
  let currentTracks: FakeTrack[] = [];
  const getUserMedia = vi.fn(async () => {
    // Like a real browser, every getUserMedia hands back a FRESH stream.
    currentTracks = makeFakeTracks(1);
    const tracks = currentTracks;
    return {
      getTracks: () => [...tracks],
      getAudioTracks: () => tracks.filter((t) => t.kind === "audio"),
    };
  });

  class FakeMediaRecorder {
    static isTypeSupported = () => true;
    state: "inactive" | "recording" = "inactive";
    mimeType = "audio/webm;codecs=opus";
    ondataavailable: ((ev: { data: Blob }) => void) | null = null;
    onstop: (() => void) | null = null;
    start(): void {
      this.state = "recording";
    }
    stop(): void {
      if (this.state === "inactive") return;
      this.state = "inactive";
      const onData = this.ondataavailable;
      const onStop = this.onstop;
      onData?.({ data: new Blob([new Uint8Array(2048)]) });
      onStop?.();
    }
  }

  class FakeAudioContext {
    createMediaStreamSource() {
      return { connect: () => undefined };
    }
    createAnalyser() {
      return {
        fftSize: 2048,
        getFloatTimeDomainData: (buf: Float32Array) => {
          buf.fill(micLevel);
        },
      };
    }
    resume() {
      return Promise.resolve();
    }
    close() {
      return Promise.resolve();
    }
  }

  // startHandsFreeCall resolves AudioContext via
  // window.AudioContext || window.webkitAudioContext || AudioContext — in
  // the mini-DOM world window is the fake window object, so provide BOTH.
  const gWin = (g.window as Record<string, unknown> | undefined) ?? null;
  if (gWin && "AudioContext" in gWin) {
    gWin.AudioContext = FakeAudioContext;
  }
  g.window = { AudioContext: FakeAudioContext, ...(gWin ?? {}) };
  Object.defineProperty(g, "navigator", {
    configurable: true,
    value: { mediaDevices: { getUserMedia } },
  });
  g.AudioContext = FakeAudioContext;
  g.MediaRecorder = FakeMediaRecorder;
  return {
    getUserMedia,
    currentTracks: () => currentTracks,
    setMicLevel: (level: number) => {
      micLevel = level;
    },
  };
}

afterEach(() => {
  vi.useRealTimers();
  __resetSharedVoiceProbe();
  const g = globalThis as unknown as Record<string, unknown>;
  delete g.navigator;
  delete g.AudioContext;
  delete g.MediaRecorder;
  delete g.fetch;
  delete g.FormData;
  delete g.window;
  delete g.document;
  delete g.Node;
  delete g.Element;
  delete g.HTMLElement;
  delete g.HTMLIFrameElement;
  delete g.IS_REACT_ACT_ENVIRONMENT;
});

describe("VoiceRecorderController.setMicMuted (hardware-track mute)", () => {
  it("flips track.enabled on every live audio track WITHOUT stopping the stream or re-prompting getUserMedia", async () => {
    const mic = stubMicWorld();
    const rec = new VoiceRecorderController();
    await rec.startHandsFreeCall({ onUtteranceBlob: () => undefined });
    expect(mic.getUserMedia).toHaveBeenCalledTimes(1);
    const tracks = mic.currentTracks();

    rec.setMicMuted(true);
    expect(tracks.map((t) => t.enabled)).toEqual([false]);
    expect(tracks.every((t) => !t.stopped)).toBe(true);

    rec.setMicMuted(false);
    expect(tracks.map((t) => t.enabled)).toEqual([true]);
    expect(tracks.every((t) => !t.stopped)).toBe(true);
    // Unmuting never needs a new getUserMedia prompt.
    expect(mic.getUserMedia).toHaveBeenCalledTimes(1);

    rec.stopHandsFreeCall();
    expect(tracks.every((t) => t.stopped)).toBe(true);
  });

  it("while muted, loud mic input triggers no speech start and no utterance upload", async () => {
    vi.useFakeTimers();
    const mic = stubMicWorld();
    const rec = new VoiceRecorderController();
    const blobs: Blob[] = [];
    const speechStarts = vi.fn();
    await rec.startHandsFreeCall({
      onSpeechStart: speechStarts,
      onUtteranceBlob: (b) => blobs.push(b),
    });

    // Operator speaks while the agent thinks -> mute silences it completely.
    rec.setMicMuted(true);
    mic.setMicLevel(0.2); // loud "speech"
    await vi.advanceTimersByTimeAsync(3000);
    expect(speechStarts).not.toHaveBeenCalled();
    expect(blobs).toHaveLength(0);

    // Unmute: VAD timers are fresh, so the loud pre-mute window can never
    // fire a stale send; only NEW speech finalizes.
    rec.setMicMuted(false);
    mic.setMicLevel(0);
    await vi.advanceTimersByTimeAsync(200);
    mic.setMicLevel(0.08);
    await vi.advanceTimersByTimeAsync(500);
    expect(speechStarts).toHaveBeenCalledTimes(1);
    mic.setMicLevel(0);
    await vi.advanceTimersByTimeAsync(DEFAULT_HANDS_FREE_SILENCE_MS + 40);
    expect(blobs).toHaveLength(1);

    rec.stopHandsFreeCall();
  });

  it("muting mid-speech discards the in-progress segment without delivering it", async () => {
    vi.useFakeTimers();
    const mic = stubMicWorld();
    const rec = new VoiceRecorderController();
    const blobs: Blob[] = [];
    const speechStarts = vi.fn();
    await rec.startHandsFreeCall({
      onSpeechStart: speechStarts,
      onUtteranceBlob: (b) => blobs.push(b),
    });

    // Half-way through a real utterance: segment is capturing.
    mic.setMicLevel(0.08);
    await vi.advanceTimersByTimeAsync(500);
    expect(speechStarts).toHaveBeenCalledTimes(1);

    // Mute mid-speech: the open segment is discarded (no STT upload, no send).
    rec.setMicMuted(true);
    await vi.advanceTimersByTimeAsync(200);
    // Even the silence tail never finalizes it.
    mic.setMicLevel(0);
    await vi.advanceTimersByTimeAsync(DEFAULT_HANDS_FREE_SILENCE_MS + 100);
    expect(blobs).toHaveLength(0);

    rec.stopHandsFreeCall();
  });

  it("a fresh hands-free call always starts unmuted, clearing a stale mute", async () => {
    const mic = stubMicWorld();
    const rec = new VoiceRecorderController();
    await rec.startHandsFreeCall({ onUtteranceBlob: () => undefined });
    rec.setMicMuted(true);
    expect(mic.currentTracks()[0]!.enabled).toBe(false);

    // Ending + restarting the call returns the mic to live.
    rec.stopHandsFreeCall();
    await rec.startHandsFreeCall({ onUtteranceBlob: () => undefined });
    expect(mic.currentTracks()[0]!.enabled).toBe(true);
    rec.stopHandsFreeCall();
  });
});

describe("muteHotkeyFor (pure keybinding contract)", () => {
  const base = {
    key: "m",
    altKey: false,
    ctrlKey: false,
    metaKey: false,
    repeat: false,
    inEditable: false,
  };

  it("bare m toggles outside editable elements", () => {
    expect(muteHotkeyFor({ ...base })).toBe("toggle");
    expect(muteHotkeyFor({ ...base, key: "M" })).toBe("toggle");
  });

  it("bare m does NOT fire inside editable elements", () => {
    expect(muteHotkeyFor({ ...base, inEditable: true })).toBeNull();
  });

  it("Alt+M toggles even inside editable elements, but not with ctrl/meta", () => {
    expect(muteHotkeyFor({ ...base, altKey: true })).toBe("toggle");
    expect(muteHotkeyFor({ ...base, altKey: true, inEditable: true })).toBe(
      "toggle",
    );
    expect(muteHotkeyFor({ ...base, altKey: true, ctrlKey: true })).toBeNull();
    expect(muteHotkeyFor({ ...base, altKey: true, metaKey: true })).toBeNull();
  });

  it("Option+M on macOS (key='µ', code='KeyM', altKey=true) toggles even inside editable elements", () => {
    expect(
      muteHotkeyFor({ ...base, key: "µ", code: "KeyM", altKey: true }),
    ).toBe("toggle");
    expect(
      muteHotkeyFor({
        ...base,
        key: "µ",
        code: "KeyM",
        altKey: true,
        inEditable: true,
      }),
    ).toBe("toggle");
    expect(
      muteHotkeyFor({ ...base, key: "µ", code: "KeyM", altKey: false }),
    ).toBeNull();
  });

  it("ignores IME composing events (isComposing=true or keyCode=229) before bare M or Alt+M", () => {
    expect(
      muteHotkeyFor({ ...base, code: "KeyM", isComposing: true }),
    ).toBeNull();
    expect(
      muteHotkeyFor({
        ...base,
        code: "KeyM",
        altKey: true,
        isComposing: true,
      }),
    ).toBeNull();
    expect(muteHotkeyFor({ ...base, code: "KeyM", keyCode: 229 })).toBeNull();
    expect(
      muteHotkeyFor({ ...base, code: "KeyM", altKey: true, keyCode: 229 }),
    ).toBeNull();
  });

  it("ignores key repeats, other keys, and ctrl/meta chords", () => {
    expect(muteHotkeyFor({ ...base, repeat: true })).toBeNull();
    expect(muteHotkeyFor({ ...base, altKey: true, repeat: true })).toBeNull();
    expect(muteHotkeyFor({ ...base, key: "n" })).toBeNull();
    expect(muteHotkeyFor({ ...base, ctrlKey: true })).toBeNull();
    expect(muteHotkeyFor({ ...base, metaKey: true })).toBeNull();
  });
});

describe("shouldHideOfflineVoice (offline chip vs active call)", () => {
  it("never hides an active call even when offline", () => {
    expect(
      shouldHideOfflineVoice({
        available: false,
        hasMic: true,
        hideWhenOffline: true,
        isActive: true,
      }),
    ).toBe(false);
  });
});

export {};
// --- interactive mini-DOM harness (react-dom/client + act, no jsdom) --------

type Listener = (ev: MiniEvent) => void;

class MiniEvent {
  type: string;
  bubbles: boolean;
  cancelable: boolean;
  defaultPrevented = false;
  propagationStopped = false;
  target: MiniNode | null = null;
  currentTarget: MiniNode | null = null;
  key?: string;
  code?: string;
  altKey?: boolean;
  ctrlKey?: boolean;
  metaKey?: boolean;
  repeat?: boolean;
  isComposing?: boolean;
  keyCode?: number;
  constructor(
    type: string,
    opts: {
      bubbles?: boolean;
      cancelable?: boolean;
      key?: string;
      code?: string;
      altKey?: boolean;
      ctrlKey?: boolean;
      metaKey?: boolean;
      repeat?: boolean;
      isComposing?: boolean;
      keyCode?: number;
    } = {},
  ) {
    this.type = type;
    this.bubbles = opts.bubbles ?? true;
    this.cancelable = opts.cancelable ?? true;
    this.key = opts.key;
    this.code = opts.code;
    this.altKey = opts.altKey;
    this.ctrlKey = opts.ctrlKey;
    this.metaKey = opts.metaKey;
    this.repeat = opts.repeat;
    this.isComposing = opts.isComposing;
    this.keyCode = opts.keyCode;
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
    return idx >= 0
      ? ((this.parentNode.childNodes[idx + 1] ?? null) as MiniNode | null)
      : null;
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
    if (idx < 0) return child;
    this.childNodes.splice(idx, 1);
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
  isContentEditable = false;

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
    if (name === "contenteditable") this.isContentEditable = true;
  }
  getAttribute(name: string): string | null {
    return this.attrs.has(name) ? (this.attrs.get(name) ?? "") : null;
  }
  removeAttribute(name: string): void {
    this.attrs.delete(name);
    if (name === "disabled") this.disabled = false;
    if (name === "contenteditable") this.isContentEditable = false;
  }
  hasAttribute(name: string): boolean {
    if (name === "disabled") return this.disabled;
    return this.attrs.has(name);
  }
  focus(): void {}
  blur(): void {}
  click(): void {
    if (this.disabled) return;
    this.dispatchEvent(
      new MiniEvent("click", { bubbles: true, cancelable: true }),
    );
  }
  querySelectorAll(selector: string): MiniElement[] {
    const out: MiniElement[] = [];
    const attrMatch = selector.match(/^\[([^=\]]+)(?:="([^"]*)")?\]$/);
    const classMatch = selector.match(/^\.([\w-]+)$/);
    const visit = (node: MiniNode): void => {
      for (const child of node.childNodes) {
        if (child instanceof MiniElement) {
          if (attrMatch) {
            const attrName = attrMatch[1]!;
            const attrVal = attrMatch[2];
            if (
              child.hasAttribute(attrName) &&
              (attrVal === undefined ||
                child.getAttribute(attrName) === attrVal)
            ) {
              out.push(child);
            }
          } else if (classMatch) {
            if (child.className.split(/\s+/).includes(classMatch[1]!)) {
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
  cookie = "";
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
    innerWidth: 1280,
    innerHeight: 800,
    localStorage: {
      getItem: () => null,
      setItem: () => undefined,
    },
    setTimeout: globalThis.setTimeout.bind(globalThis),
    clearTimeout: globalThis.clearTimeout.bind(globalThis),
    setInterval: globalThis.setInterval.bind(globalThis),
    clearInterval: globalThis.clearInterval.bind(globalThis),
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
    doc,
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

/** Stub the fake mic stream + a fetch mock counting /api/v1/voice/stt hits. */
function stubCallWorld() {
  const g = globalThis as unknown as Record<string, unknown>;
  let currentTracks: FakeTrack[] = [];
  const getUserMedia = vi.fn(async () => {
    // Like a real browser: each call gets a fresh stream.
    currentTracks = makeFakeTracks(1);
    const tracks = currentTracks;
    return {
      getTracks: () => [...tracks],
      getAudioTracks: () => tracks.filter((t) => t.kind === "audio"),
    };
  });

  // Minimal AudioContext / MediaRecorder doubles so startHandsFreeCall can
  // build its VAD graph (the recorder-level mute tests cover the semantics).
  class CallAudioContext {
    createMediaStreamSource() {
      return { connect: () => undefined };
    }
    createAnalyser() {
      return {
        fftSize: 2048,
        getFloatTimeDomainData: (buf: Float32Array) => {
          buf.fill(0);
        },
      };
    }
    resume() {
      return Promise.resolve();
    }
    close() {
      return Promise.resolve();
    }
  }
  class CallMediaRecorder {
    static isTypeSupported = () => true;
    state: "inactive" | "recording" = "inactive";
    mimeType = "audio/webm;codecs=opus";
    ondataavailable: ((ev: { data: Blob }) => void) | null = null;
    onstop: (() => void) | null = null;
    start(): void {
      this.state = "recording";
    }
    stop(): void {
      if (this.state === "inactive") return;
      this.state = "inactive";
      const onStop = this.onstop;
      onStop?.();
    }
  }
  g.AudioContext = CallAudioContext;
  g.MediaRecorder = CallMediaRecorder;
  const gWin = g.window as Record<string, unknown> | undefined;
  if (gWin) gWin.AudioContext = CallAudioContext;
  const sttCalls: string[] = [];
  const fetchMock = vi.fn(
    async (input: RequestInfo | URL): Promise<Response> => {
      const url = String(input);
      if (url.includes("/api/v1/voice/stt")) {
        sttCalls.push(url);
        return {
          ok: true,
          json: async () => ({ text: "transcribed" }),
          text: async () => "",
        } as Response;
      }
      return {
        ok: true,
        json: async () => ({}),
        text: async () => "",
      } as Response;
    },
  );
  Object.defineProperty(g, "navigator", {
    configurable: true,
    value: { mediaDevices: { getUserMedia } },
  });
  g.fetch = fetchMock;
  return {
    getUserMedia,
    fetchMock,
    sttCalls,
    currentTracks: () => currentTracks,
  };
}

async function keydown(
  target: MiniElement,
  init: {
    key: string;
    code?: string;
    altKey?: boolean;
    ctrlKey?: boolean;
    metaKey?: boolean;
    repeat?: boolean;
    isComposing?: boolean;
    keyCode?: number;
  },
): Promise<MiniEvent> {
  const ev = new MiniEvent("keydown", {
    bubbles: true,
    cancelable: true,
    ...init,
  });
  await act(async () => {
    target.dispatchEvent(ev);
  });
  await flush();
  return ev;
}

function findButton(container: MiniElement, cls: string): MiniElement | null {
  for (const b of container.querySelectorAll("button")) {
    if (b.className.split(/\s+/).includes(cls)) return b;
  }
  return null;
}

async function renderVoiceControls(container: MiniElement): Promise<Root> {
  let root!: Root;
  await act(async () => {
    root = createRoot(container as unknown as Element);
    root.render(
      <VoiceControls
        autoSpeak={false}
        onToggleAutoSpeak={() => {}}
        speaking={false}
        onStopSpeaking={() => {}}
        onTranscript={() => {}}
        onSendUtterance={() => {}}
      />,
    );
  });
  await flush();
  return root;
}

describe("VoiceControls call-mode mute UI + keybindings (interactive)", () => {
  it("Call starts a call; the mute button toggles track.enabled and aria-pressed without re-calling getUserMedia", async () => {
    const dom = installMiniDom();
    restoreDom = dom.restore;
    const mic = stubCallWorld();

    const root = await renderVoiceControls(dom.container);

    // No mute button outside a call.
    expect(findButton(dom.container, "vc-mute")).toBeNull();

    const callBtn = findButton(dom.container, "vc-call");
    expect(callBtn).not.toBeNull();
    await act(async () => {
      callBtn!.click();
    });
    await flush();
    expect(mic.getUserMedia).toHaveBeenCalledTimes(1);

    const muteBtn = findButton(dom.container, "vc-mute");
    expect(muteBtn).not.toBeNull();
    expect(muteBtn!.getAttribute("aria-pressed")).toBe("false");

    // Mute: hardware-disable every track, no new getUserMedia, stream alive.
    await act(async () => {
      muteBtn!.click();
    });
    await flush();
    expect(mic.currentTracks().map((t) => t.enabled)).toEqual([false]);
    expect(mic.currentTracks().every((t) => !t.stopped)).toBe(true);
    expect(mic.getUserMedia).toHaveBeenCalledTimes(1);
    expect(muteBtn!.getAttribute("aria-pressed")).toBe("true");
    expect(muteBtn!.getAttribute("aria-label")).toContain("Unmute mic");
    expect(muteBtn!.getAttribute("title")).toContain("(M / Alt+M)");

    // Unmute: tracks live again, still exactly one getUserMedia call.
    await act(async () => {
      findButton(dom.container, "vc-mute")!.click();
    });
    await flush();
    expect(mic.currentTracks().map((t) => t.enabled)).toEqual([true]);
    expect(mic.getUserMedia).toHaveBeenCalledTimes(1);
    expect(
      findButton(dom.container, "vc-mute")!.getAttribute("aria-pressed"),
    ).toBe("false");

    await act(async () => {
      root.unmount();
    });
  });

  it("bare M toggles outside editable elements; Alt+M toggles inside a textarea; both ignored outside a call", async () => {
    const dom = installMiniDom();
    restoreDom = dom.restore;
    const mic = stubCallWorld();

    const root = await renderVoiceControls(dom.container);

    // Outside a call: bare M and Alt+M do nothing at all (no capture, no
    // preventDefault, no mic stream opened).
    let ev = await keydown(dom.doc.body, { key: "m" });
    expect(mic.getUserMedia).toHaveBeenCalledTimes(0);
    expect(ev.defaultPrevented).toBe(false);
    ev = await keydown(dom.doc.body, { key: "m", altKey: true });
    expect(ev.defaultPrevented).toBe(false);
    expect(findButton(dom.container, "vc-mute")).toBeNull();

    // Enter a call.
    await act(async () => {
      findButton(dom.container, "vc-call")!.click();
    });
    await flush();
    const muteBtn = () => findButton(dom.container, "vc-mute")!;

    // Bare M (from body) toggles mute and prevents default.
    ev = await keydown(dom.doc.body, { key: "m" });
    await flush();
    expect(ev.defaultPrevented).toBe(true);
    expect(muteBtn().getAttribute("aria-pressed")).toBe("true");
    expect(mic.currentTracks()[0]!.enabled).toBe(false);

    // Bare M again (uppercase M) unmutes.
    await act(async () => {
      keydown(dom.doc.body, { key: "M" });
    });
    await flush();
    expect(muteBtn().getAttribute("aria-pressed")).toBe("false");

    // Inside a <textarea>: bare M must NOT hijack typing...
    const ta = dom.doc.createElement("textarea");
    dom.container.appendChild(ta);
    ev = await keydown(ta, { key: "m" });
    await flush();
    expect(ev.defaultPrevented).toBe(false);
    expect(muteBtn().getAttribute("aria-pressed")).toBe("false");

    // ...but Alt+M toggles even from inside the composer textarea.
    ev = await keydown(ta, { key: "m", altKey: true });
    await flush();
    expect(ev.defaultPrevented).toBe(true);
    expect(muteBtn().getAttribute("aria-pressed")).toBe("true");
    expect(mic.currentTracks()[0]!.enabled).toBe(false);
    ev = await keydown(ta, { key: "M", altKey: true });
    await flush();
    expect(muteBtn().getAttribute("aria-pressed")).toBe("false");

    // Inside a contenteditable: bare M ignored, Alt+M toggles.
    const ce = dom.doc.createElement("div");
    ce.setAttribute("contenteditable", "true");
    dom.container.appendChild(ce);
    ev = await keydown(ce, { key: "m" });
    expect(ev.defaultPrevented).toBe(false);
    expect(muteBtn().getAttribute("aria-pressed")).toBe("false");
    ev = await keydown(ce, { key: "m", altKey: true });
    await flush();
    expect(muteBtn().getAttribute("aria-pressed")).toBe("true");

    // Key repeat: ignored.
    ev = await keydown(dom.doc.body, { key: "m", repeat: true });
    await flush();
    expect(muteBtn().getAttribute("aria-pressed")).toBe("true");

    // Ctrl+M / Meta+M chords: ignored entirely.
    ev = await keydown(dom.doc.body, { key: "m", ctrlKey: true });
    expect(ev.defaultPrevented).toBe(false);
    ev = await keydown(dom.doc.body, { key: "m", metaKey: true });
    expect(ev.defaultPrevented).toBe(false);
    expect(muteBtn().getAttribute("aria-pressed")).toBe("true");

    await act(async () => {
      root.unmount();
    });
  });

  it("ends the call -> muted resets to false, tracks torn down, listener removed, re-entry starts unmuted", async () => {
    const dom = installMiniDom();
    restoreDom = dom.restore;
    const mic = stubCallWorld();

    const root = await renderVoiceControls(dom.container);

    // Start a call and mute it.
    await act(async () => {
      findButton(dom.container, "vc-call")!.click();
    });
    await flush();
    await act(async () => {
      findButton(dom.container, "vc-mute")!.click();
    });
    await flush();
    expect(mic.currentTracks()[0]!.enabled).toBe(false);

    // End the call: mute button disappears, tracks are stopped.
    await act(async () => {
      findButton(dom.container, "vc-call")!.click();
    });
    await flush();
    expect(findButton(dom.container, "vc-mute")).toBeNull();
    expect(mic.currentTracks().every((t) => t.stopped)).toBe(true);

    // The call-mode listener is gone: bare M and Alt+M no longer toggle
    // anything and no longer preventDefault.
    const evM = await keydown(dom.doc.body, { key: "m" });
    expect(evM.defaultPrevented).toBe(false);
    const evAlt = await keydown(dom.doc.body, { key: "m", altKey: true });
    expect(evAlt.defaultPrevented).toBe(false);

    // Re-entering a call starts UNMUTED (mute never survives a call exit).
    await act(async () => {
      findButton(dom.container, "vc-call")!.click();
    });
    await flush();
    expect(
      findButton(dom.container, "vc-mute")!.getAttribute("aria-pressed"),
    ).toBe("false");
    expect(mic.currentTracks()[0]!.enabled).toBe(true);

    // Unmount tears the stream down too.
    await act(async () => {
      root.unmount();
    });
    expect(mic.currentTracks().every((t) => t.stopped)).toBe(true);
  });
});

describe("P1/P2 audit regressions (races, macOS Option+M, IME composition)", () => {
  it("P1 #1 (controller): mute requested during pending getUserMedia() disables every acquired audio track", async () => {
    const g = globalThis as unknown as Record<string, unknown>;
    let resolveGid!: (stream: unknown) => void;
    const gidPromise = new Promise((resolve) => {
      resolveGid = resolve;
    });
    const tracks = makeFakeTracks(2);
    const getUserMedia = vi.fn(() => gidPromise);
    class FakeAudioContext {
      createMediaStreamSource() {
        return { connect: () => undefined };
      }
      createAnalyser() {
        return {
          fftSize: 2048,
          getFloatTimeDomainData: (buf: Float32Array) => {
            buf.fill(0);
          },
        };
      }
      resume() {
        return Promise.resolve();
      }
      close() {
        return Promise.resolve();
      }
    }
    class FakeMediaRecorder {
      static isTypeSupported = () => true;
      state: "inactive" | "recording" = "inactive";
      mimeType = "audio/webm";
      start() {
        this.state = "recording";
      }
      stop() {
        this.state = "inactive";
      }
    }
    g.window = { AudioContext: FakeAudioContext };
    g.AudioContext = FakeAudioContext;
    g.MediaRecorder = FakeMediaRecorder;
    Object.defineProperty(g, "navigator", {
      configurable: true,
      value: { mediaDevices: { getUserMedia } },
    });

    const rec = new VoiceRecorderController();
    const startP = rec.startHandsFreeCall({ onUtteranceBlob: () => undefined });
    // Mute BEFORE getUserMedia resolves!
    rec.setMicMuted(true);

    resolveGid({
      getTracks: () => [...tracks],
      getAudioTracks: () => [...tracks],
    });
    await startP;

    expect(tracks.map((t) => t.enabled)).toEqual([false, false]);
    rec.stopAll();
    expect(tracks.every((t) => t.stopped)).toBe(true);
  });

  it("P1 #1 (UI): clicking Mute while getUserMedia() is pending keeps aria-pressed='true' and disables tracks on resolve", async () => {
    const dom = installMiniDom();
    restoreDom = dom.restore;
    const g = globalThis as unknown as Record<string, unknown>;
    let resolveGid!: (stream: unknown) => void;
    const tracks = makeFakeTracks(2);
    const getUserMedia = vi.fn(
      () =>
        new Promise((resolve) => {
          resolveGid = resolve;
        }),
    );
    class CallAudioContext {
      createMediaStreamSource() {
        return { connect: () => undefined };
      }
      createAnalyser() {
        return {
          fftSize: 2048,
          getFloatTimeDomainData: (buf: Float32Array) => buf.fill(0),
        };
      }
      resume() {
        return Promise.resolve();
      }
      close() {
        return Promise.resolve();
      }
    }
    class CallMediaRecorder {
      static isTypeSupported = () => true;
      state: "inactive" | "recording" = "inactive";
      start() {
        this.state = "recording";
      }
      stop() {
        this.state = "inactive";
      }
    }
    g.AudioContext = CallAudioContext;
    g.MediaRecorder = CallMediaRecorder;
    (g.window as Record<string, unknown>).AudioContext = CallAudioContext;
    Object.defineProperty(g, "navigator", {
      configurable: true,
      value: { mediaDevices: { getUserMedia } },
    });

    const root = await renderVoiceControls(dom.container);
    await act(async () => {
      findButton(dom.container, "vc-call")!.click();
    });
    await flush();

    // Mute while getUserMedia() is still pending.
    const muteBtn = findButton(dom.container, "vc-mute");
    expect(muteBtn).not.toBeNull();
    await act(async () => {
      muteBtn!.click();
    });
    await flush();
    expect(findButton(dom.container, "vc-mute")!.getAttribute("aria-pressed")).toBe(
      "true",
    );

    // Resolve getUserMedia() now — tracks must immediately be disabled and UI stays muted.
    await act(async () => {
      resolveGid({
        getTracks: () => [...tracks],
        getAudioTracks: () => [...tracks],
      });
    });
    await flush();

    expect(tracks.map((t) => t.enabled)).toEqual([false, false]);
    expect(findButton(dom.container, "vc-mute")!.getAttribute("aria-pressed")).toBe(
      "true",
    );
    expect(dom.container.querySelector(".vc-in-call")).not.toBeNull();

    await act(async () => {
      root.unmount();
    });
  });

  it("P1 #2: async MediaRecorder.onstop after mute (and rapid mute->unmute) delivers 0 STT blobs", async () => {
    vi.useFakeTimers();
    const g = globalThis as unknown as Record<string, unknown>;
    let micLevel = 0;
    const tracks = makeFakeTracks(1);
    const pendingStops: Array<() => void> = [];

    class AsyncFakeMediaRecorder {
      static isTypeSupported = () => true;
      state: "inactive" | "recording" = "inactive";
      mimeType = "audio/webm;codecs=opus";
      ondataavailable: ((ev: { data: Blob }) => void) | null = null;
      onstop: (() => void) | null = null;
      start(): void {
        this.state = "recording";
      }
      stop(): void {
        if (this.state === "inactive") return;
        this.state = "inactive";
        const onData = this.ondataavailable;
        const onStop = this.onstop;
        // Defer finalization until manually flushed (real async browser behavior).
        pendingStops.push(() => {
          onData?.({ data: new Blob([new Uint8Array(2048)]) });
          onStop?.();
        });
      }
    }
    class FakeAudioContext {
      createMediaStreamSource() {
        return { connect: () => undefined };
      }
      createAnalyser() {
        return {
          fftSize: 2048,
          getFloatTimeDomainData: (buf: Float32Array) => buf.fill(micLevel),
        };
      }
      resume() {
        return Promise.resolve();
      }
      close() {
        return Promise.resolve();
      }
    }
    g.window = { AudioContext: FakeAudioContext };
    g.AudioContext = FakeAudioContext;
    g.MediaRecorder = AsyncFakeMediaRecorder;
    Object.defineProperty(g, "navigator", {
      configurable: true,
      value: {
        mediaDevices: {
          getUserMedia: vi.fn(async () => ({
            getTracks: () => [...tracks],
            getAudioTracks: () => [...tracks],
          })),
        },
      },
    });

    const rec = new VoiceRecorderController();
    const blobs: Blob[] = [];
    await rec.startHandsFreeCall({
      onUtteranceBlob: (b) => blobs.push(b),
    });

    // Speak and then go silent so stopActiveSegment(false) calls recorder.stop().
    micLevel = 0.08;
    await vi.advanceTimersByTimeAsync(500);
    micLevel = 0;
    await vi.advanceTimersByTimeAsync(DEFAULT_HANDS_FREE_SILENCE_MS + 80);
    expect(pendingStops).toHaveLength(1);
    expect(blobs).toHaveLength(0);

    // Rapid mute -> unmute BEFORE MediaRecorder finishes async onstop!
    rec.setMicMuted(true);
    rec.setMicMuted(false);

    // Flush the delayed ondataavailable + onstop: captureGen must drop it cleanly.
    pendingStops[0]!();
    expect(blobs).toHaveLength(0);

    rec.stopHandsFreeCall();
  });

  it("P1 #3: muting (and rapid mute->unmute) aborts in-flight STT, sends 0 turns, and raises no error banner", async () => {
    vi.useFakeTimers();
    const dom = installMiniDom();
    restoreDom = dom.restore;
    const g = globalThis as unknown as Record<string, unknown>;
    let micLevel = 0;
    const tracks = makeFakeTracks(1);

    class FakeAudioContext {
      createMediaStreamSource() {
        return { connect: () => undefined };
      }
      createAnalyser() {
        return {
          fftSize: 2048,
          getFloatTimeDomainData: (buf: Float32Array) => buf.fill(micLevel),
        };
      }
      resume() {
        return Promise.resolve();
      }
      close() {
        return Promise.resolve();
      }
    }
    class FakeMediaRecorder {
      static isTypeSupported = () => true;
      state: "inactive" | "recording" = "inactive";
      mimeType = "audio/webm;codecs=opus";
      ondataavailable: ((ev: { data: Blob }) => void) | null = null;
      onstop: (() => void) | null = null;
      start() {
        this.state = "recording";
      }
      stop() {
        if (this.state === "inactive") return;
        this.state = "inactive";
        this.ondataavailable?.({ data: new Blob([new Uint8Array(2048)]) });
        this.onstop?.();
      }
    }
    g.AudioContext = FakeAudioContext;
    g.MediaRecorder = FakeMediaRecorder;
    (g.window as Record<string, unknown>).AudioContext = FakeAudioContext;
    Object.defineProperty(g, "navigator", {
      configurable: true,
      value: {
        mediaDevices: {
          getUserMedia: vi.fn(async () => ({
            getTracks: () => [...tracks],
            getAudioTracks: () => [...tracks],
          })),
        },
      },
    });
    g.FormData = class FakeFormData {
      append() {}
    };

    let capturedSignal: AbortSignal | undefined;
    let resolveStt!: (resp: Response) => void;
    const sttFetch = vi.fn(
      (_input: RequestInfo | URL, init?: RequestInit) => {
        capturedSignal = init?.signal ?? undefined;
        return new Promise<Response>((resolve) => {
          resolveStt = resolve;
        });
      },
    );
    g.fetch = sttFetch;

    const sentTurns: string[] = [];
    const transcripts: string[] = [];
    const errors: string[] = [];

    let root!: Root;
    await act(async () => {
      root = createRoot(dom.container as unknown as Element);
      root.render(
        <VoiceControls
          autoSpeak={false}
          onToggleAutoSpeak={() => {}}
          speaking={false}
          onStopSpeaking={() => {}}
          onTranscript={(t) => transcripts.push(t)}
          onSendUtterance={(t) => sentTurns.push(t)}
          onError={(e) => errors.push(e)}
        />,
      );
    });
    await flush();

    // Start Call.
    await act(async () => {
      findButton(dom.container, "vc-call")!.click();
    });
    await flush();

    // Trigger speech + silence so onUtteranceBlob starts an in-flight STT POST.
    micLevel = 0.08;
    await vi.advanceTimersByTimeAsync(500);
    micLevel = 0;
    await vi.advanceTimersByTimeAsync(DEFAULT_HANDS_FREE_SILENCE_MS + 80);
    await flush();
    expect(sttFetch).toHaveBeenCalledTimes(1);
    expect(capturedSignal).toBeDefined();
    expect(capturedSignal!.aborted).toBe(false);

    // Mute (and even rapidly unmute!) while STT is still in-flight.
    await act(async () => {
      findButton(dom.container, "vc-mute")!.click();
    });
    await flush();
    expect(capturedSignal!.aborted).toBe(true);

    await act(async () => {
      findButton(dom.container, "vc-mute")!.click();
    });
    await flush();

    // Delayed STT response finally arrives: 0 turns sent, 0 errors.
    await act(async () => {
      resolveStt({
        ok: true,
        json: async () => ({ text: "phantom turn" }),
        text: async () => "",
      } as Response);
    });
    await flush();

    expect(sentTurns).toEqual([]);
    expect(transcripts).toEqual([]);
    expect(errors).toEqual([]);

    // Second utterance after unmuting: when fetch rejects with AbortError on
    // mute, errors must still remain empty and 0 turns sent.
    let rejectStt!: (err: unknown) => void;
    sttFetch.mockImplementationOnce(
      (_input: RequestInfo | URL, init?: RequestInit) => {
        capturedSignal = init?.signal ?? undefined;
        return new Promise<Response>((_resolve, reject) => {
          rejectStt = reject;
          init?.signal?.addEventListener("abort", () => {
            const abortErr = new Error("Aborted");
            abortErr.name = "AbortError";
            reject(abortErr);
          });
        });
      },
    );
    micLevel = 0;
    await vi.advanceTimersByTimeAsync(200);
    micLevel = 0.08;
    await vi.advanceTimersByTimeAsync(500);
    micLevel = 0;
    await vi.advanceTimersByTimeAsync(DEFAULT_HANDS_FREE_SILENCE_MS + 80);
    await flush();
    expect(sttFetch).toHaveBeenCalledTimes(2);

    await act(async () => {
      findButton(dom.container, "vc-mute")!.click();
    });
    await flush();
    expect(capturedSignal!.aborted).toBe(true);
    void rejectStt;
    expect(sentTurns).toEqual([]);
    expect(errors).toEqual([]);

    await act(async () => {
      root.unmount();
    });
  });

  it("P2 #4 & #5: macOS Option+M toggles inside/outside textarea, while IME composition is ignored", async () => {
    const dom = installMiniDom();
    restoreDom = dom.restore;
    const mic = stubCallWorld();

    const root = await renderVoiceControls(dom.container);
    await act(async () => {
      findButton(dom.container, "vc-call")!.click();
    });
    await flush();
    const muteBtn = () => findButton(dom.container, "vc-mute")!;

    // P2 #5: IME composition outside an editable element must NOT toggle mute.
    let ev = await keydown(dom.doc.body, {
      key: "m",
      code: "KeyM",
      isComposing: true,
    });
    expect(ev.defaultPrevented).toBe(false);
    expect(muteBtn().getAttribute("aria-pressed")).toBe("false");

    ev = await keydown(dom.doc.body, {
      key: "m",
      code: "KeyM",
      keyCode: 229,
    });
    expect(ev.defaultPrevented).toBe(false);
    expect(muteBtn().getAttribute("aria-pressed")).toBe("false");

    // P2 #4: macOS Option+M (key: 'µ', code: 'KeyM', altKey: true) toggles outside & inside <textarea>.
    ev = await keydown(dom.doc.body, {
      key: "µ",
      code: "KeyM",
      altKey: true,
    });
    expect(ev.defaultPrevented).toBe(true);
    expect(muteBtn().getAttribute("aria-pressed")).toBe("true");
    expect(mic.currentTracks()[0]!.enabled).toBe(false);

    const ta = dom.doc.createElement("textarea");
    dom.container.appendChild(ta);
    ev = await keydown(ta, {
      key: "µ",
      code: "KeyM",
      altKey: true,
    });
    expect(ev.defaultPrevented).toBe(true);
    expect(muteBtn().getAttribute("aria-pressed")).toBe("false");
    expect(mic.currentTracks()[0]!.enabled).toBe(true);

    await act(async () => {
      root.unmount();
    });
  });

  it("Astra P1 #1a (controller + UI): mute during pending getUserMedia(), then reject permission resets micMuted=false and leaves UI unmuted/inactive", async () => {
    const g = globalThis as unknown as Record<string, unknown>;
    let rejectCtrlGid!: (err: Error) => void;
    const getUserMediaCtrl = vi.fn(
      () =>
        new Promise((_resolve, reject) => {
          rejectCtrlGid = reject;
        }),
    );
    class FakeAudioContext {
      createMediaStreamSource() {
        return { connect: () => undefined };
      }
      createAnalyser() {
        return {
          fftSize: 2048,
          getFloatTimeDomainData: (buf: Float32Array) => buf.fill(0),
        };
      }
      resume() {
        return Promise.resolve();
      }
      close() {
        return Promise.resolve();
      }
    }
    class FakeMediaRecorder {
      static isTypeSupported = () => true;
      state: "inactive" | "recording" = "inactive";
      start() {
        this.state = "recording";
      }
      stop() {
        this.state = "inactive";
      }
    }
    g.window = { AudioContext: FakeAudioContext };
    g.AudioContext = FakeAudioContext;
    g.MediaRecorder = FakeMediaRecorder;
    Object.defineProperty(g, "navigator", {
      configurable: true,
      value: { mediaDevices: { getUserMedia: getUserMediaCtrl } },
    });

    const rec = new VoiceRecorderController();
    let micMutedAtError: boolean | undefined;
    let callActiveAtError: boolean | undefined;
    const ctrlErrors: Error[] = [];
    const startP = rec.startHandsFreeCall({
      onUtteranceBlob: () => undefined,
      onError: (err) => {
        const internal = rec as unknown as {
          micMuted: boolean;
          callActive: boolean;
        };
        micMutedAtError = internal.micMuted;
        callActiveAtError = internal.callActive;
        ctrlErrors.push(err);
      },
    });
    rec.setMicMuted(true);

    rejectCtrlGid(
      Object.assign(new Error("Permission denied"), { name: "NotAllowedError" }),
    );
    await startP;

    expect(ctrlErrors).toHaveLength(1);
    expect(micMutedAtError).toBe(false);
    expect(callActiveAtError).toBe(false);
    expect((rec as unknown as { micMuted: boolean }).micMuted).toBe(false);
    expect((rec as unknown as { callActive: boolean }).callActive).toBe(false);

    // UI regression: mute while getUserMedia() is pending, then reject permission.
    const dom = installMiniDom();
    restoreDom = dom.restore;
    (g.window as Record<string, unknown>).AudioContext = FakeAudioContext;
    g.AudioContext = FakeAudioContext;
    g.MediaRecorder = FakeMediaRecorder;

    let rejectUiGid!: (err: Error) => void;
    const tracksAfterRecovery = makeFakeTracks(1);
    let callAttempt = 0;
    const getUserMediaUi = vi.fn(() => {
      callAttempt++;
      if (callAttempt === 1) {
        return new Promise((_resolve, reject) => {
          rejectUiGid = reject;
        });
      }
      return Promise.resolve({
        getTracks: () => [...tracksAfterRecovery],
        getAudioTracks: () => [...tracksAfterRecovery],
      });
    });
    Object.defineProperty(g, "navigator", {
      configurable: true,
      value: { mediaDevices: { getUserMedia: getUserMediaUi } },
    });

    const uiErrors: string[] = [];
    let root!: Root;
    await act(async () => {
      root = createRoot(dom.container as unknown as Element);
      root.render(
        <VoiceControls
          autoSpeak={false}
          onToggleAutoSpeak={() => {}}
          speaking={false}
          onStopSpeaking={() => {}}
          onTranscript={() => {}}
          onSendUtterance={() => {}}
          onError={(e) => uiErrors.push(e)}
        />,
      );
    });
    await flush();

    await act(async () => {
      findButton(dom.container, "vc-call")!.click();
    });
    await flush();
    await act(async () => {
      findButton(dom.container, "vc-mute")!.click();
    });
    await flush();
    expect(findButton(dom.container, "vc-mute")!.getAttribute("aria-pressed")).toBe(
      "true",
    );

    await act(async () => {
      rejectUiGid(
        Object.assign(new Error("Permission denied"), { name: "NotAllowedError" }),
      );
    });
    await flush();

    expect(uiErrors).toHaveLength(1);
    expect(dom.container.querySelector(".vc-in-call")).toBeNull();
    expect(findButton(dom.container, "vc-mute")).toBeNull();

    // Starting a new call starts unmuted with live tracks.
    await act(async () => {
      findButton(dom.container, "vc-call")!.click();
    });
    await flush();
    expect(findButton(dom.container, "vc-mute")!.getAttribute("aria-pressed")).toBe(
      "false",
    );
    expect(tracksAfterRecovery[0]!.enabled).toBe(true);

    await act(async () => {
      root.unmount();
    });
  });

  it("Astra P1 #1b (controller + UI): stale getUserMedia() rejection from stopped Call A keeps Call B active with live track, active VAD, and zero errors", async () => {
    vi.useFakeTimers();
    const dom = installMiniDom();
    restoreDom = dom.restore;
    const g = globalThis as unknown as Record<string, unknown>;
    let micLevel = 0;

    class FakeAudioContext {
      createMediaStreamSource() {
        return { connect: () => undefined };
      }
      createAnalyser() {
        return {
          fftSize: 2048,
          getFloatTimeDomainData: (buf: Float32Array) => buf.fill(micLevel),
        };
      }
      resume() {
        return Promise.resolve();
      }
      close() {
        return Promise.resolve();
      }
    }
    class FakeMediaRecorder {
      static isTypeSupported = () => true;
      state: "inactive" | "recording" = "inactive";
      mimeType = "audio/webm;codecs=opus";
      ondataavailable: ((ev: { data: Blob }) => void) | null = null;
      onstop: (() => void) | null = null;
      start() {
        this.state = "recording";
      }
      stop() {
        if (this.state === "inactive") return;
        this.state = "inactive";
        this.ondataavailable?.({ data: new Blob([new Uint8Array(2048)]) });
        this.onstop?.();
      }
    }
    g.AudioContext = FakeAudioContext;
    g.MediaRecorder = FakeMediaRecorder;
    (g.window as Record<string, unknown>).AudioContext = FakeAudioContext;
    g.FormData = class FakeFormData {
      append() {}
    };

    let rejectCallA!: (err: Error) => void;
    const tracksB = makeFakeTracks(1);
    let gumCount = 0;
    const getUserMedia = vi.fn(() => {
      gumCount++;
      if (gumCount === 1) {
        return new Promise((_resolve, reject) => {
          rejectCallA = reject;
        });
      }
      return Promise.resolve({
        getTracks: () => [...tracksB],
        getAudioTracks: () => [...tracksB],
      });
    });
    Object.defineProperty(g, "navigator", {
      configurable: true,
      value: { mediaDevices: { getUserMedia } },
    });

    const sttFetch = vi.fn(async () => ({
      ok: true,
      json: async () => ({ text: "call b alive" }),
      text: async () => "",
    })) as unknown as typeof fetch;
    g.fetch = sttFetch;

    const sentTurns: string[] = [];
    const errors: string[] = [];
    let root!: Root;
    await act(async () => {
      root = createRoot(dom.container as unknown as Element);
      root.render(
        <VoiceControls
          autoSpeak={false}
          onToggleAutoSpeak={() => {}}
          speaking={false}
          onStopSpeaking={() => {}}
          onTranscript={() => {}}
          onSendUtterance={(t) => sentTurns.push(t)}
          onError={(e) => errors.push(e)}
        />,
      );
    });
    await flush();

    // Start Call A (pending getUserMedia), stop Call A, start Call B (resolves live).
    await act(async () => {
      findButton(dom.container, "vc-call")!.click();
    });
    await flush();
    await act(async () => {
      findButton(dom.container, "vc-call")!.click();
    });
    await flush();
    await act(async () => {
      findButton(dom.container, "vc-call")!.click();
    });
    await flush();

    expect(dom.container.querySelector(".vc-in-call")).not.toBeNull();
    expect(tracksB[0]!.enabled).toBe(true);
    expect(tracksB[0]!.stopped).toBe(false);

    // Reject stale Call A now.
    await act(async () => {
      rejectCallA(
        Object.assign(new Error("Permission denied"), { name: "NotAllowedError" }),
      );
    });
    await flush();

    // Call B remains live with zero error banner.
    expect(errors).toEqual([]);
    expect(dom.container.querySelector(".vc-in-call")).not.toBeNull();
    expect(findButton(dom.container, "vc-mute")!.getAttribute("aria-pressed")).toBe(
      "false",
    );
    expect(tracksB[0]!.enabled).toBe(true);
    expect(tracksB[0]!.stopped).toBe(false);

    // Verify Call B's VAD loop is still active and delivers speech.
    micLevel = 0.08;
    await vi.advanceTimersByTimeAsync(500);
    micLevel = 0;
    await vi.advanceTimersByTimeAsync(DEFAULT_HANDS_FREE_SILENCE_MS + 80);
    await flush();

    expect(sttFetch).toHaveBeenCalledTimes(1);
    expect(sentTurns).toEqual(["call b alive"]);
    expect(errors).toEqual([]);

    await act(async () => {
      root.unmount();
    });
  });

  it("Astra P1 #2: consecutive unmuted utterances with delayed STT responses are neither aborted and deliver in chronological order with 0 errors", async () => {
    vi.useFakeTimers();
    const dom = installMiniDom();
    restoreDom = dom.restore;
    const g = globalThis as unknown as Record<string, unknown>;
    let micLevel = 0;
    const tracks = makeFakeTracks(1);

    class FakeAudioContext {
      createMediaStreamSource() {
        return { connect: () => undefined };
      }
      createAnalyser() {
        return {
          fftSize: 2048,
          getFloatTimeDomainData: (buf: Float32Array) => buf.fill(micLevel),
        };
      }
      resume() {
        return Promise.resolve();
      }
      close() {
        return Promise.resolve();
      }
    }
    class FakeMediaRecorder {
      static isTypeSupported = () => true;
      state: "inactive" | "recording" = "inactive";
      mimeType = "audio/webm;codecs=opus";
      ondataavailable: ((ev: { data: Blob }) => void) | null = null;
      onstop: (() => void) | null = null;
      start() {
        this.state = "recording";
      }
      stop() {
        if (this.state === "inactive") return;
        this.state = "inactive";
        this.ondataavailable?.({ data: new Blob([new Uint8Array(2048)]) });
        this.onstop?.();
      }
    }
    g.AudioContext = FakeAudioContext;
    g.MediaRecorder = FakeMediaRecorder;
    (g.window as Record<string, unknown>).AudioContext = FakeAudioContext;
    Object.defineProperty(g, "navigator", {
      configurable: true,
      value: {
        mediaDevices: {
          getUserMedia: vi.fn(async () => ({
            getTracks: () => [...tracks],
            getAudioTracks: () => [...tracks],
          })),
        },
      },
    });
    g.FormData = class FakeFormData {
      append() {}
    };

    const signals: AbortSignal[] = [];
    const resolvers: Array<(resp: Response) => void> = [];
    const sttFetch = vi.fn(
      (_input: RequestInfo | URL, init?: RequestInit) => {
        if (init?.signal) signals.push(init.signal);
        return new Promise<Response>((resolve) => {
          resolvers.push(resolve);
        });
      },
    );
    g.fetch = sttFetch;

    const sentTurns: string[] = [];
    const errors: string[] = [];
    let root!: Root;
    await act(async () => {
      root = createRoot(dom.container as unknown as Element);
      root.render(
        <VoiceControls
          autoSpeak={false}
          onToggleAutoSpeak={() => {}}
          speaking={false}
          onStopSpeaking={() => {}}
          onTranscript={() => {}}
          onSendUtterance={(t) => sentTurns.push(t)}
          onError={(e) => errors.push(e)}
        />,
      );
    });
    await flush();

    await act(async () => {
      findButton(dom.container, "vc-call")!.click();
    });
    await flush();

    // Utterance 1 starts STT #1 (held pending).
    micLevel = 0.08;
    await vi.advanceTimersByTimeAsync(500);
    micLevel = 0;
    await vi.advanceTimersByTimeAsync(DEFAULT_HANDS_FREE_SILENCE_MS + 80);
    await flush();
    expect(sttFetch).toHaveBeenCalledTimes(1);
    expect(signals[0]!.aborted).toBe(false);

    // Utterance 2 starts STT #2 while STT #1 is still in flight.
    micLevel = 0.08;
    await vi.advanceTimersByTimeAsync(500);
    micLevel = 0;
    await vi.advanceTimersByTimeAsync(DEFAULT_HANDS_FREE_SILENCE_MS + 80);
    await flush();
    expect(sttFetch).toHaveBeenCalledTimes(2);
    expect(signals[0]!.aborted).toBe(false);
    expect(signals[1]!.aborted).toBe(false);

    // Resolve STT #2 BEFORE STT #1: delivery chain holds "second" until "first" finishes.
    await act(async () => {
      resolvers[1]!({
        ok: true,
        json: async () => ({ text: "second" }),
        text: async () => "",
      } as Response);
    });
    await flush();
    expect(sentTurns).toEqual([]);
    expect(signals[0]!.aborted).toBe(false);
    expect(signals[1]!.aborted).toBe(false);

    // Resolve STT #1 now: both deliver in chronological order!
    await act(async () => {
      resolvers[0]!({
        ok: true,
        json: async () => ({ text: "first" }),
        text: async () => "",
      } as Response);
    });
    await flush();

    expect(signals[0]!.aborted).toBe(false);
    expect(signals[1]!.aborted).toBe(false);
    expect(sentTurns).toEqual(["first", "second"]);
    expect(errors).toEqual([]);

    await act(async () => {
      root.unmount();
    });
  });
});
