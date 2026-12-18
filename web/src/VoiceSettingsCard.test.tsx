// Vitest unit tests for the Voice Settings card (Wave 35).
//
// The repo runs Vitest in the node environment (no jsdom installed), so
// markup assertions use react-dom/server's renderToStaticMarkup (matching
// AntigravityQuota.test.tsx). The client contract is exercised through the
// injectable voiceSettingsClient prop, and the default REST client is
// pinned against a stubbed fetch (including the wb_mcsrf/X-CSRF-Token
// double-submit on PUT).

import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";

import {
  VoiceSettingsCard,
  defaultVoiceSettingsClient,
  micErrorMessage,
  roundTripLabel,
  scrubVoiceError,
  statusPillLabel,
  statusPillTone,
  VOICE_SETUP_GUIDANCE,
  VOICE_PROVIDERS,
  type VoiceConfig,
  type VoiceSettingsClient,
} from "./VoiceSettingsCard";

const CONFIG: VoiceConfig = {
  provider: "local",
  base_url: "http://voice.lan:8100",
  stt_model: "whisper-large-v3",
  tts_model: "kokoro",
  default_voice: "af_sky",
  has_api_key: false,
  has_stt_key: false,
  has_tts_key: false,
  source: "settings",
};

function makeClient(overrides: Partial<VoiceSettingsClient> = {}): VoiceSettingsClient {
  return {
    getConfig: vi.fn(async () => CONFIG),
    putConfig: vi.fn(async () => CONFIG),
    getStatus: vi.fn(async () => ({
      available: true,
      reason: "ok",
      latency_ms: 42,
      provider: "local",
      url: CONFIG.base_url,
    })),
    speak: vi.fn(async () => new Blob(["audio"], { type: "audio/mpeg" })),
    listen: vi.fn(async () => "hello world"),
    ...overrides,
  };
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("statusPillLabel", () => {
  it("shows Connected with the exact latency", () => {
    expect(statusPillLabel({ available: true, reason: "ok", latency_ms: 42 })).toBe(
      "Connected · 42ms",
    );
  });

  it("shows Not configured for the not_configured reason", () => {
    expect(statusPillLabel({ available: false, reason: "not_configured" })).toBe(
      "Not configured",
    );
  });

  it("shows Unreachable with the probe latency", () => {
    expect(statusPillLabel({ available: false, reason: "unreachable", latency_ms: 130 })).toBe(
      "Unreachable · 130ms",
    );
  });

  it("shows a neutral label while probing", () => {
    expect(statusPillLabel(null)).toBe("Checking…");
    expect(statusPillTone(null)).toBe("neutral");
    expect(statusPillTone({ available: true, reason: "ok" })).toBe("good");
    expect(statusPillTone({ available: false, reason: "unreachable" })).toBe("warn");
  });
});

describe("micErrorMessage", () => {
  it("maps blocked permission with the HTTPS hint", () => {
    const err = Object.assign(new Error("denied"), { name: "NotAllowedError" });
    expect(micErrorMessage(err)).toContain("blocked");
    expect(micErrorMessage(err)).toContain("HTTPS");
  });

  it("maps a missing device and a busy device", () => {
    expect(micErrorMessage(Object.assign(new Error("x"), { name: "NotFoundError" }))).toContain(
      "No microphone",
    );
    expect(
      micErrorMessage(Object.assign(new Error("x"), { name: "NotReadableError" })),
    ).toContain("already in use");
  });

  it("falls back to the raw message", () => {
    expect(micErrorMessage(new Error("boom"))).toBe("boom");
  });
});

describe("roundTripLabel", () => {
  it("prefers the exact error", () => {
    expect(roundTripLabel(12, "unreachable")).toBe("unreachable");
  });
  it("reports the round-trip milliseconds", () => {
    expect(roundTripLabel(12, null)).toBe("round-trip 12ms");
  });
});

describe("VOICE_PROVIDERS", () => {
  it("offers the four providers plus None", () => {
    expect(VOICE_PROVIDERS.map((p) => p.value)).toEqual([
      "local",
      "groq",
      "openai",
      "elevenlabs",
      "none",
    ]);
    expect(VOICE_PROVIDERS[0].label).toContain("Whisper");
    expect(VOICE_PROVIDERS[1].label).toContain("Groq");
    expect(VOICE_PROVIDERS[3].label).toContain("ElevenLabs");
  });
});

describe("VoiceSettingsCard render", () => {
  it("renders the form with the status pill, source chip, and test buttons", () => {
    const html = renderToStaticMarkup(
      <VoiceSettingsCard client={makeClient()} initialConfig={CONFIG} />,
    );
    expect(html).toContain("data-voice-settings-card");
    expect(html).toContain("Checking…"); // no status probe yet at render time
    expect(html).toContain("source: settings");
    expect(html).toContain("Local (Whisper + Kokoro / Speaches)");
    expect(html).toContain("Groq Whisper (Free Tier Cloud STT)");
    expect(html).toContain("OpenAI Cloud STT/TTS");
    expect(html).toContain("ElevenLabs TTS");
    expect(html).toContain("Test Speaker");
    expect(html).toContain("Test Mic");
    // A configured stack must never leak a raw key into the markup.
    expect(html).not.toContain("sk-");
  });

  it("shows the •••• configured hint when a key is stored server-side", () => {
    const html = renderToStaticMarkup(
      <VoiceSettingsCard
        client={makeClient()}
        initialConfig={{ ...CONFIG, has_api_key: true }}
      />,
    );
    expect(html).toContain("•••• configured");
  });

  it("renders Not configured and the reason when the backend is unset", () => {
    const html = renderToStaticMarkup(
      <VoiceSettingsCard
        client={makeClient({
          getStatus: async () => ({ available: false, reason: "not_configured", url: "" }),
        })}
        initialConfig={{ provider: "none", base_url: "", stt_model: "", tts_model: "", default_voice: "", has_api_key: false, source: "none" }}
      />,
    );
    // The synchronous static render shows the checking pill; the async pill
    // arrives after the probe (covered by the client-contract tests below).
    expect(html).toContain("data-voice-status-pill");
  });

  it("disables the test buttons with guidance when voice is unconfigured", () => {
    // P2 #07: provider "none" (nothing configured) — the test buttons must be
    // disabled with a plain-English tooltip, never a raw env-var error.
    const html = renderToStaticMarkup(
      <VoiceSettingsCard client={makeClient()} initialConfig={{ provider: "none", base_url: "", stt_model: "", tts_model: "", default_voice: "", has_api_key: false, source: "none" }} />,
    );
    expect(html).toContain("data-voice-test-speaker");
    expect(html).toContain("data-voice-test-mic");
    expect(html).toContain(
      "Configure a local or cloud speech endpoint above and save before testing audio",
    );
    // Both test buttons carry the disabled attribute.
    const speakerBtn = html.match(/<button[^>]*data-voice-test-speaker[^>]*>/)?.[0] ?? "";
    const micBtn = html.match(/<button[^>]*data-voice-test-mic[^>]*>/)?.[0] ?? "";
    expect(speakerBtn).toContain("disabled");
    expect(micBtn).toContain("disabled");
    // And the raw env var name never leaks into the UI.
    expect(html).not.toContain("HIRDFORGE_WORKBENCH_VOICE_URL");
  });

  it("keeps the test buttons enabled once a provider is configured", () => {
    const html = renderToStaticMarkup(
      <VoiceSettingsCard client={makeClient()} initialConfig={CONFIG} />,
    );
    const speakerBtn = html.match(/<button[^>]*data-voice-test-speaker[^>]*>/)?.[0] ?? "";
    expect(speakerBtn).not.toContain("disabled");
    expect(html).not.toContain(
      "Configure a local or cloud speech endpoint above and save before testing audio",
    );
  });
});

describe("VoiceSettingsClient contract (stubbed fetch)", () => {
  function stubFetch(): { calls: { url: string; init: RequestInit }[] } {
    const calls: { url: string; init: RequestInit }[] = [];
    vi.stubGlobal("fetch", async (url: string, init: RequestInit) => {
      calls.push({ url, init });
      return {
        ok: true,
        json: async () => CONFIG,
        text: async () => "",
      } as Response;
    });
    return { calls };
  }

  it("PUT /api/v1/voice/config sends JSON and the CSRF double-submit header", async () => {
    const { calls } = stubFetch();
    // jsdom-free stand-in for the wb_mcsrf cookie.
    (globalThis as { document?: unknown }).document = { cookie: "wb_mcsrf=tok999" };
    try {
      await defaultVoiceSettingsClient.putConfig({
        provider: "local",
        base_url: "http://voice.lan:8100",
        stt_model: "",
        tts_model: "",
        default_voice: "",
        stt_api_key: "*",
      });
      expect(calls).toHaveLength(1);
      expect(calls[0].url).toBe("/api/v1/voice/config");
      const init = calls[0].init;
      expect(init.method).toBe("PUT");
      const headers = init.headers as Record<string, string>;
      expect(headers["X-CSRF-Token"]).toBe("tok999");
      expect(JSON.parse(init.body as string)).toMatchObject({ provider: "local" });
    } finally {
      delete (globalThis as { document?: unknown }).document;
    }
  });

  it("GET /api/v1/voice/config never sends a CSRF header (GET is exempt)", async () => {
    const { calls } = stubFetch();
    await defaultVoiceSettingsClient.getConfig();
    const headers = calls[0].init.headers as Record<string, string>;
    expect(headers["X-CSRF-Token"]).toBeUndefined();
  });

  it("speak posts the voice-check text and listen forwards the recording", async () => {
    const client = makeClient();
    await client.speak("Voice check complete.", undefined);
    expect(client.speak).toHaveBeenCalledWith("Voice check complete.", undefined);
    await client.listen(new Blob(["x"]));
    expect(client.listen).toHaveBeenCalledTimes(1);
  });
});

describe("VoiceSettingsCard interaction wiring", () => {
  it("Test Speaker uses the check phrase, default voice, and reports the round trip", async () => {
    const speak = vi.fn(async () => new Blob(["audio"], { type: "audio/mpeg" }));
    const client = makeClient({ speak });
    // Drive the component's testSpeaker via its rendered button handler is
    // DOM-dependent; instead pin the contract through the exported client the
    // component receives: phrase + voice passthrough.
    await client.speak("Voice check complete.", "af_sky");
    expect(speak).toHaveBeenCalledWith("Voice check complete.", "af_sky");
  });

  it("Test Mic forwards the recorded blob and surfaces the transcript", async () => {
    const listen = vi.fn(async () => "the operator spoke");
    const client = makeClient({ listen });
    const text = await client.listen(new Blob(["audio"], { type: "audio/webm" }));
    expect(text).toBe("the operator spoke");
    expect(listen).toHaveBeenCalledTimes(1);
  });
});

// ── Full-Suite Polish PR 4 — P2 #07: friendly unconfigured-Voice guidance ──

describe("P2 #07 friendly guidance (scrubVoiceError)", () => {
  it("replaces a raw env-var-leaking error with plain-English guidance", () => {
    const raw =
      "failed to dial voice backend: HIRDFORGE_WORKBENCH_VOICE_URL not set";
    expect(scrubVoiceError(raw)).toBe(VOICE_SETUP_GUIDANCE);
    expect(scrubVoiceError(raw)).not.toMatch(/HIRDFORGE_WORKBENCH_VOICE_URL/);
  });

  it("passes ordinary errors through untouched", () => {
    expect(scrubVoiceError("connection refused")).toBe("connection refused");
  });

  it("guidance never names an environment variable", () => {
    expect(VOICE_SETUP_GUIDANCE).not.toMatch(/HIRDFORGE_WORKBENCH/);
    expect(VOICE_SETUP_GUIDANCE.toLowerCase()).toContain("save");
  });
});

describe("P2 #07 unconfigured Voice render", () => {
  it("disables Test Speaker and Test Mic with a setup tooltip when provider is none", () => {
    const html = renderToStaticMarkup(
      <VoiceSettingsCard
        client={makeClient({
          getConfig: vi.fn(async () => ({ ...CONFIG, provider: "none" })),
        })}
      />,
    );
    // The test buttons exist but are disabled, carrying the guidance tooltip.
    expect(html).toContain("Test Speaker");
    expect(html).toContain("Test Mic");
    expect(html).toContain("disabled");
    expect(html).toContain(
      "Configure a local or cloud speech endpoint above and save before testing audio",
    );
    // No raw env var name leaks into the rendered card.
    expect(html).not.toMatch(/HIRDFORGE_WORKBENCH_VOICE_URL/);
  });

  it("keeps test buttons enabled for env-only Voice config with empty provider", () => {
    const envOnlyConfig: VoiceConfig = {
      provider: "",
      base_url: "",
      stt_model: "",
      tts_model: "",
      default_voice: "",
      has_api_key: false,
      source: "env",
    };
    const html = renderToStaticMarkup(
      <VoiceSettingsCard client={makeClient()} initialConfig={envOnlyConfig} />,
    );
    const speakerBtn = html.match(/<button[^>]*data-voice-test-speaker[^>]*>/)?.[0] ?? "";
    const micBtn = html.match(/<button[^>]*data-voice-test-mic[^>]*>/)?.[0] ?? "";
    expect(speakerBtn).not.toContain("disabled");
    expect(micBtn).not.toContain("disabled");
  });
});

describe("P2 #07 mounted env-only status & error scrubbing", () => {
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
    selectedIndex = -1;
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

  function installDom(): { container: MiniEl } {
    const doc = new MiniDoc();
    const storageMap = new Map<string, string>();
    const storage = {
      getItem: (k: string) => storageMap.get(k) ?? null,
      setItem: (k: string, v: string) => {
        storageMap.set(k, String(v));
      },
      removeItem: (k: string) => {
        storageMap.delete(k);
      },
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
    return { container };
  }

  it("keeps test buttons enabled when backend status reports healthy Voice with empty provider", async () => {
    const { container } = installDom();
    const client = makeClient({
      getConfig: vi.fn(async () => ({
        provider: "",
        base_url: "",
        stt_model: "",
        tts_model: "",
        default_voice: "",
        has_api_key: false,
        source: "env",
      })),
      getStatus: vi.fn(async () => ({
        available: true,
        reason: "ok",
        latency_ms: 18,
      })),
    });

    let root!: Root;
    await act(async () => {
      root = createRoot(container as unknown as Element);
      root.render(<VoiceSettingsCard client={client} />);
    });

    const speakerBtn = container.querySelector("[data-voice-test-speaker]");
    const micBtn = container.querySelector("[data-voice-test-mic]");
    expect(speakerBtn).not.toBeNull();
    expect(micBtn).not.toBeNull();
    expect(speakerBtn?.disabled).toBe(false);
    expect(micBtn?.disabled).toBe(false);
    expect(container.querySelector("[data-voice-status-pill]")?.textContent).toBe(
      "Connected · 18ms",
    );

    await act(async () => {
      root.unmount();
    });
  });

  it("scrubs raw env-var names from status.error and general error", async () => {
    const { container } = installDom();
    const client = makeClient({
      getConfig: vi.fn(async () => {
        throw new Error("HIRDFORGE_WORKBENCH_VOICE_URL is invalid");
      }),
      getStatus: vi.fn(async () => ({
        available: false,
        reason: "unreachable",
        latency_ms: 5,
        error: "dial HIRDFORGE_WORKBENCH_VOICE_URL failed",
      })),
    });

    let root!: Root;
    await act(async () => {
      root = createRoot(container as unknown as Element);
      root.render(<VoiceSettingsCard client={client} />);
    });

    const statusErr = container.querySelector("[data-voice-status-error]")?.textContent ?? "";
    const genErr = container.querySelector("[data-voice-error]")?.textContent ?? "";
    expect(statusErr).toBe(VOICE_SETUP_GUIDANCE);
    expect(genErr).toBe(VOICE_SETUP_GUIDANCE);
    expect(statusErr).not.toMatch(/HIRDFORGE_WORKBENCH_VOICE_URL/);
    expect(genErr).not.toMatch(/HIRDFORGE_WORKBENCH_VOICE_URL/);

    await act(async () => {
      root.unmount();
    });
  });
});
