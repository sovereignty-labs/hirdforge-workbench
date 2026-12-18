// Unit tests for CustomWidgetHost & widgetsApi (Track U2).
// Verifies strict iframe sandboxing (sandbox="allow-scripts", NEVER
// allow-same-origin), strict CSP injection, inbound postMessage validation,
// read-only subscription bridge scoping, and REST/CSRF/auth behavior.

import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";
import { clearDesktopTokenCache } from "./api";
import {
  buildWidgetTopicPayloads,
  CustomWidgetHost,
  validateWidgetInboundMessage,
  WIDGET_CSP,
  WIDGET_IFRAME_SANDBOX,
  wrapWidgetHtml,
  type WidgetBridgeSnapshot,
} from "./CustomWidgetHost";
import {
  clampWidgetHeight,
  MAX_WIDGET_HEIGHT_PX,
  MIN_WIDGET_HEIGHT_PX,
  parseWidgetImportBundle,
  widgetsApi,
  type RailWidget,
} from "./widgetsApi";

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  clearDesktopTokenCache();
});

function makeWidget(overrides: Partial<RailWidget> = {}): RailWidget {
  return {
    id: "w_demo",
    name: "Fleet Pulse",
    description: "Compact tok/s gauge",
    enabled: true,
    position: 0,
    height_px: 180,
    subscriptions: ["lanes", "active_threads"],
    html: '<div id="out">hello</div><script>window.x=1;</script>',
    ...overrides,
  };
}

describe("CustomWidgetHost security sandbox & CSP", () => {
  it("enforces sandbox='allow-scripts' and NEVER includes allow-same-origin", () => {
    expect(WIDGET_IFRAME_SANDBOX).toBe("allow-scripts");
    expect(WIDGET_IFRAME_SANDBOX).not.toContain("allow-same-origin");

    const widget = makeWidget({ height_px: 9999 });
    const snapshot: WidgetBridgeSnapshot = {
      lanes: null,
      threads: {},
      live: {},
      tomtes: [],
      threadPulls: {},
      scheduledTasks: {},
      selectedThreadId: null,
      voiceStatus: null,
    };

    const html = renderToStaticMarkup(
      <CustomWidgetHost
        widget={widget}
        snapshot={snapshot}
        knownThreadIds={new Set()}
        onNavigateThread={() => {}}
        onEdit={() => {}}
        onDelete={async () => {}}
        onExport={async () => {}}
      />,
    );

    expect(html).toContain('sandbox="allow-scripts"');
    expect(html).not.toContain("allow-same-origin");
    // Bounded height clamped to MAX_WIDGET_HEIGHT_PX (420px).
    expect(html).toContain(`height:${MAX_WIDGET_HEIGHT_PX}px`);
  });

  it("injects strict CSP meta and strips author-supplied CSP meta tags", () => {
    const hostile =
      '<!doctype html><html><head><meta http-equiv="Content-Security-Policy" content="default-src *"></head><body>hi</body></html>';
    const wrapped = wrapWidgetHtml(hostile, "Hostile");
    expect(wrapped).toContain(WIDGET_CSP);
    expect(wrapped).not.toContain("default-src *");

    const frag = wrapWidgetHtml("<div>card</div>", "Card");
    expect(frag).toContain(WIDGET_CSP);
    expect(frag).toContain("<div>card</div>");
  });

  it("validates inbound wb:widget:navigate messages strictly", () => {
    const known = new Set(["t_123", "t_abc-1"]);
    expect(
      validateWidgetInboundMessage(
        { type: "wb:widget:navigate", threadId: "t_123" },
        known,
      ),
    ).toEqual({ type: "wb:widget:navigate", threadId: "t_123" });

    // Unknown thread id rejected
    expect(
      validateWidgetInboundMessage(
        { type: "wb:widget:navigate", threadId: "t_unknown" },
        known,
      ),
    ).toBeNull();

    // Malformed / injection characters rejected
    expect(
      validateWidgetInboundMessage({
        type: "wb:widget:navigate",
        threadId: "t_123<script>",
      }),
    ).toBeNull();

    // Wrong message type or missing threadId rejected
    expect(
      validateWidgetInboundMessage({ type: "wb:widget:eval", threadId: "t_123" }),
    ).toBeNull();
    expect(validateWidgetInboundMessage(null)).toBeNull();
  });

  it("scopes postMessage bridge payloads strictly to declared subscriptions", () => {
    const snapshot: WidgetBridgeSnapshot = {
      lanes: {
        fleet_tok_s: 200,
        total_used: 2,
        total_max: 8,
        updated_at: "2026-12-10T10:00:00Z",
        lanes: [],
      },
      threads: {
        p_1: [
          {
            id: "t_1",
            project_id: "p_1",
            title: "Live task",
            branch: "main",
            base_branch: "main",
            worktree_path: "",
            session: null,
            created_at: "",
          },
        ],
      },
      live: {},
      tomtes: [],
      threadPulls: {},
      scheduledTasks: {},
      selectedThreadId: "t_1",
      voiceStatus: { available: true, stt_loaded: true, tts_loaded: true },
    };

    const packets = buildWidgetTopicPayloads(["lanes", "active_threads"], snapshot);
    expect(packets.map((p) => p.topic)).toEqual(["lanes", "active_threads"]);
    expect(packets.find((p) => p.topic === "prs")).toBeUndefined();
  });
});

describe("widgetsApi validation & REST client", () => {
  it("clamps heights to 80..420 and validates .wb-widget.json bundles", () => {
    expect(clampWidgetHeight(20)).toBe(MIN_WIDGET_HEIGHT_PX);
    expect(clampWidgetHeight(800)).toBe(MAX_WIDGET_HEIGHT_PX);
    expect(clampWidgetHeight(240)).toBe(240);

    const parsed = parseWidgetImportBundle(
      JSON.stringify({
        name: "My Widget",
        description: "Test",
        height_px: 999,
        subscriptions: ["lanes", 123],
        html: "<div>ok</div>",
      }),
    );
    expect(parsed.schema_version).toBe(1);
    expect(parsed.height_px).toBe(420);
    expect(parsed.subscriptions).toEqual(["lanes"]);

    expect(() => parseWidgetImportBundle("{bad json")).toThrow();
    expect(() =>
      parseWidgetImportBundle(JSON.stringify({ name: "", html: "<div></div>" })),
    ).toThrow();
  });

  it("sends X-CSRF-Token on mutating widget calls and Bearer token when bridge exists", async () => {
    vi.stubGlobal("document", { cookie: "wb_mcsrf=csrf-tok" });
    const getToken = vi.fn(async () => "desk-tok");
    vi.stubGlobal("window", { workbenchDesktop: { getToken } });

    const seen: Array<{ url: string; method: string; headers: Record<string, string> }> = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, init?: RequestInit) => {
        seen.push({
          url,
          method: init?.method ?? "GET",
          headers: (init?.headers ?? {}) as Record<string, string>,
        });
        return new Response(JSON.stringify({ widgets: [] }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }),
    );

    await widgetsApi.listWidgets();
    await widgetsApi.createWidget({
      name: "Test",
      description: "",
      height_px: 180,
      subscriptions: ["lanes"],
      html: "<div></div>",
    });

    expect(seen[0]!.method).toBe("GET");
    expect(seen[0]!.headers["X-CSRF-Token"]).toBeUndefined();
    expect(seen[0]!.headers["Authorization"]).toBe("Bearer desk-tok");

    expect(seen[1]!.method).toBe("POST");
    expect(seen[1]!.headers["X-CSRF-Token"]).toBe("csrf-tok");
  });
});
