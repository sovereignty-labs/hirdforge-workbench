// Vitest for sendMode.ts — pins the voice-utterance send-mode contract that
// fixes Kit's live double-input bug (2026-06): a hands-free voice utterance
// during a running turn must ALWAYS ride an explicit mode, so the optimistic
// queue chip and the server never disagree (modeless sends used to land as
// BOTH a normal queued input AND a steered mid-turn steer).

import { describe, expect, it } from "vitest";

import { resolveRunningSendMode, resolveVoiceSendMode } from "./sendMode";

describe("resolveRunningSendMode (keyboard path)", () => {
  it("plain primary action queues", () => {
    expect(resolveRunningSendMode(undefined)).toBe("queue");
    expect(resolveRunningSendMode("queue")).toBe("queue");
  });

  it("only an explicit steer intent steers", () => {
    expect(resolveRunningSendMode("steer")).toBe("steer");
  });
});

describe("resolveVoiceSendMode (voice-utterance path)", () => {
  it("a running-turn voice utterance steers — never modeless", () => {
    // The regression: this used to be able to ride modeless, where the
    // server's empty-mode default silently steered while the optimistic UI
    // drew a plain queue chip — one text, two surfaces.
    expect(
      resolveVoiceSendMode({ intent: undefined, running: true }),
    ).toBe("steer");
  });

  it("an idle voice utterance rides modeless so it starts a fresh turn", () => {
    expect(resolveVoiceSendMode({ intent: undefined, running: false })).toBe(
      undefined,
    );
  });

  it("an explicit steer intent always wins", () => {
    expect(
      resolveVoiceSendMode({ intent: "steer", running: true }),
    ).toBe("steer");
    expect(
      resolveVoiceSendMode({ intent: "steer", running: false }),
    ).toBe("steer");
  });
});