import { afterEach, describe, expect, it, vi } from "vitest";
import { api } from "./api";

// CSRF double-submit: req() must echo the wb_mcsrf cookie as X-CSRF-Token on
// every state-changing request, and must never attach it to safe methods.
describe("api req CSRF double-submit header", () => {
  const realFetch = globalThis.fetch;
  const realCookie = Object.getOwnPropertyDescriptor(globalThis, "document")
    ?.get;

  afterEach(() => {
    globalThis.fetch = realFetch;
    if (realCookie) {
      Object.defineProperty(globalThis, "document", {
        configurable: true,
        get: realCookie,
      });
    }
    vi.unstubAllGlobals();
  });

  function stubDocument(cookie: string): void {
    Object.defineProperty(globalThis, "document", {
      configurable: true,
      get: () => ({ cookie }),
    });
  }

  it("POST /api/v1/auth/pair/create sends the CSRF header", async () => {
    stubDocument("wb_mcsrf=tok999");
    let seen: Record<string, string> = {};
    globalThis.fetch = ((_path: string, init?: RequestInit) => {
      seen = (init?.headers ?? {}) as Record<string, string>;
      return Promise.resolve(
        new Response(
          JSON.stringify({ device_id: "d", token: "t", link: "l", expires_at: "" }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        ),
      );
    }) as typeof fetch;
    await api.createPhonePairing();
    expect(seen["X-CSRF-Token"]).toBe("tok999");
  });

  it("GET requests do NOT carry the CSRF header", async () => {
    stubDocument("wb_mcsrf=tok999");
    let seen: Record<string, string> = {};
    globalThis.fetch = ((_path: string, init?: RequestInit) => {
      seen = (init?.headers ?? {}) as Record<string, string>;
      return Promise.resolve(
        new Response(JSON.stringify([]), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        }),
      );
    }) as typeof fetch;
    await api.listThreads("p_1_test");
    expect(seen["X-CSRF-Token"]).toBeUndefined();
  });
});