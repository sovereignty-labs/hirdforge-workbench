import { afterEach, describe, expect, it } from "vitest";
import { api } from "./api";

// Wave 2B: postMessage carries voice_call ONLY when the caller flags an
// active voice-call utterance; typed sends stay byte-identical.
describe("api.postMessage voice_call flag", () => {
  const realFetch = globalThis.fetch;

  afterEach(() => {
    globalThis.fetch = realFetch;
  });

  function stubFetch(): { body: () => Record<string, unknown> } {
    let sent: Record<string, unknown> = {};
    globalThis.fetch = ((_path: string, init?: RequestInit) => {
      sent = JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>;
      return Promise.resolve(
        new Response(JSON.stringify({ id: "s_1", status: "running" }), {
          status: 202,
          headers: { "Content-Type": "application/json" },
        }),
      );
    }) as typeof fetch;
    return { body: () => sent };
  }

  it("includes voice_call: true when requested", async () => {
    const spy = stubFetch();
    await api.postMessage("t_1", "hello there", [], undefined, true);
    expect(spy.body()).toMatchObject({ text: "hello there", voice_call: true });
  });

  it("omits voice_call when not requested (typed send)", async () => {
    const spy = stubFetch();
    await api.postMessage("t_1", "hello there");
    expect("voice_call" in spy.body()).toBe(false);
  });

  it("omits voice_call when explicitly false", async () => {
    const spy = stubFetch();
    await api.postMessage("t_1", "hello there", [], "queue", false);
    const body = spy.body();
    expect(body).toMatchObject({ text: "hello there", mode: "queue" });
    expect("voice_call" in body).toBe(false);
  });
});