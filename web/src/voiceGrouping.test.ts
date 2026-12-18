// Pure-Node unit tests for the voice roster grouping (PR C redesign):
// Fast · Kokoro voices must lead the picker; Expressive · Orpheus follow in
// a second group. No jsdom, no node:fs — plain vitest.
import { describe, expect, it } from "vitest";
import { groupVoicesByEngine } from "./VoiceControls";
import type { VoiceOption } from "./voiceApi";

function v(id: string, engine?: string): VoiceOption {
  return { id, label: id, engine };
}

describe("groupVoicesByEngine", () => {
  it("puts Kokoro (fast) voices in the fast group", () => {
    const g = groupVoicesByEngine([
      v("af_heart", "kokoro"),
      v("am_fenrir", "kokoro"),
      v("bf_emma", "kokoro"),
    ]);
    expect(g.fast.map((x) => x.id)).toEqual(["af_heart", "am_fenrir", "bf_emma"]);
    expect(g.expressive).toEqual([]);
  });

  it("puts Orpheus voices in the expressive group", () => {
    const g = groupVoicesByEngine([
      v("tara", "orpheus"),
      v("dan", "orpheus"),
    ]);
    expect(g.fast).toEqual([]);
    expect(g.expressive.map((x) => x.id)).toEqual(["dan", "tara"]);
  });

  it("splits a mixed roster into both groups, sorted by id", () => {
    const g = groupVoicesByEngine([
      v("tara", "orpheus"),
      v("af_nova", "kokoro"),
      v("am_eric", "kokoro"),
      v("leo", "orpheus"),
    ]);
    expect(g.fast.map((x) => x.id)).toEqual(["af_nova", "am_eric"]);
    expect(g.expressive.map((x) => x.id)).toEqual(["leo", "tara"]);
  });

  it("treats voices with no engine as fast (the snappy group leads)", () => {
    const g = groupVoicesByEngine([v("mystery"), v("af_heart", "kokoro")]);
    expect(g.fast.map((x) => x.id)).toEqual(["af_heart", "mystery"]);
    expect(g.expressive).toEqual([]);
  });

  it("handles an empty roster", () => {
    const g = groupVoicesByEngine([]);
    expect(g.fast).toEqual([]);
    expect(g.expressive).toEqual([]);
  });

  it("classifies orpheus_ prefixed ids as expressive (typo fixed)", () => {
    // The old `orphan_` prefix check never matched real rosters; the engine
    // marker `orpheus_` must place them in the expressive group.
    const g = groupVoicesByEngine([v("orpheus_tara"), v("orpheus_leo")]);
    expect(g.fast).toEqual([]);
    expect(g.expressive.map((x) => x.id)).toEqual(["orpheus_leo", "orpheus_tara"]);
  });

  it("does not mutate the input array", () => {
    const input = [v("tara", "orpheus"), v("af_heart", "kokoro")];
    const snapshot = [...input];
    groupVoicesByEngine(input);
    expect(input).toEqual(snapshot);
  });
});