/// <reference types="vite/client" />
// Opus P1-10b Part 1: pure-Node Vitest unit tests for the shared voice
// status context (VoiceContext.tsx). The probe itself (dedup, offline 45s /
// window-focus recovery) is covered by voiceClient.test.ts against the
// module-shared store; these tests pin the CONTEXT contract that
// VoiceControls consumes:
//   - VoiceProvider replays the shared probe's cached status to consumers,
//   - useVoiceStatus() has a safe fallback when rendered OUTSIDE any
//     provider (unit tests, standalone previews): it falls back to the
//     shared probe without crashing,
//   - hook order stays stable (Rules of Hooks).
import { afterEach, describe, expect, it, vi } from "vitest";
import { createElement, useState } from "react";
import { renderToStaticMarkup } from "react-dom/server";

import { __resetSharedVoiceProbe, getSharedVoiceProbe } from "./voiceClient";
import { fetchVoiceStatus } from "./voiceApi";
import { VoiceProvider, useVoiceStatus } from "./VoiceContext";

vi.mock("./voiceApi", () => ({
  fetchVoiceStatus: vi.fn(),
}));
const fetchVoiceStatusMock = vi.mocked(fetchVoiceStatus);

afterEach(() => {
  __resetSharedVoiceProbe();
  fetchVoiceStatusMock.mockReset();
});

/** Render a consumer hook N times server-side and collect its statuses. */
function renderConsumer(): { status: unknown }[] {
  const seen: { status: unknown }[] = [];
  function Consumer() {
    const { status } = useVoiceStatus();
    seen.push({ status });
    return null;
  }
  renderToStaticMarkup(createElement(Consumer));
  return seen;
}

describe("useVoiceStatus safe fallback (no provider)", () => {
  it("renders standalone without a provider and shows a null status", () => {
    fetchVoiceStatusMock.mockRejectedValue(new Error("offline"));
    const seen = renderConsumer();
    // Rendered once outside any provider: must not throw. SSR never resolves
    // a probe, so the initial state (null = unknown) is what shows.
    expect(seen).toHaveLength(1);
    expect(seen[0]).toEqual({ status: null });
  });

  it("replays a cached probe status to a standalone consumer", async () => {
    fetchVoiceStatusMock.mockResolvedValue({ available: true });
    const probe = getSharedVoiceProbe();
    await probe.probe();

    const seen = renderConsumer();
    // The lazy initializer reads the shared store's cache: instant, no refetch.
    expect(seen[0]).toEqual({ status: { available: true } });
  });
});

describe("VoiceProvider", () => {
  it("provides the shared probe's cached status to nested consumers", async () => {
    fetchVoiceStatusMock.mockResolvedValue({ available: false });
    const probe = getSharedVoiceProbe();
    await probe.probe();

    const seen: { status: unknown }[] = [];
    function Consumer() {
      seen.push(useVoiceStatus());
      return null;
    }
    renderToStaticMarkup(
      createElement(VoiceProvider, null, createElement(Consumer)),
    );
    // The provider replays the cached status to its consumer immediately.
    expect(seen[0].status).toEqual({ available: false });
  });

  it("accepts arbitrary ReactNode children", () => {
    expect(() =>
      renderToStaticMarkup(
        createElement(VoiceProvider, null, createElement("div", null, "hi")),
      ),
    ).not.toThrow();
  });
});

describe("Rules of Hooks", () => {
  it("hook order stays stable across renders (standalone fallback)", () => {
    // The standalone fallback must call its hooks unconditionally: a stateful
    // wrapper rendering repeatedly proves there is no conditional-hook throw.
    fetchVoiceStatusMock.mockRejectedValue(new Error("offline"));
    function Wrapper({ n }: { n: number }) {
      const [v] = useState(n);
      const { status } = useVoiceStatus();
      return createElement("span", null, `${v}:${String(status)}`);
    }
    expect(() =>
      renderToStaticMarkup(createElement(Wrapper, { n: 1 })),
    ).not.toThrow();
    expect(() =>
      renderToStaticMarkup(createElement(Wrapper, { n: 2 })),
    ).not.toThrow();
  });

  it("hook order stays stable inside a provider", () => {
    function Wrapper({ n }: { n: number }) {
      const [v] = useState(n);
      const { status } = useVoiceStatus();
      return createElement("span", null, `${v}:${String(status)}`);
    }
    expect(() =>
      renderToStaticMarkup(
        createElement(VoiceProvider, null, createElement(Wrapper, { n: 3 })),
      ),
    ).not.toThrow();
  });
});