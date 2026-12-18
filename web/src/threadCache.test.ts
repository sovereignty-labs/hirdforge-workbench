// Vitest unit tests for the bounded SWR/LRU cache (Wave 2B PR 2).

import { describe, expect, it, vi } from "vitest";
import {
  LRUCache,
  artifactHtmlCache,
  branchesCache,
  gitDiffCache,
  harnessModelsCache,
  loopsCache,
  surfaceCache,
} from "./threadCache";

describe("LRUCache basics", () => {
  it("gets and sets values", () => {
    const c = new LRUCache<string, number>({ max: 4 });
    c.set("a", 1);
    expect(c.get("a")).toBe(1);
    expect(c.get("missing")).toBeUndefined();
    expect(c.size).toBe(1);
  });

  it("has() reflects membership", () => {
    const c = new LRUCache<string, number>({ max: 4 });
    expect(c.has("x")).toBe(false);
    c.set("x", 1);
    expect(c.has("x")).toBe(true);
  });

  it("delete removes an entry", () => {
    const c = new LRUCache<string, number>({ max: 4 });
    c.set("a", 1);
    expect(c.delete("a")).toBe(true);
    expect(c.delete("a")).toBe(false);
    expect(c.get("a")).toBeUndefined();
    expect(c.size).toBe(0);
  });

  it("clear empties the cache", () => {
    const c = new LRUCache<string, number>({ max: 4 });
    c.set("a", 1);
    c.set("b", 2);
    c.clear();
    expect(c.size).toBe(0);
    expect(c.get("a")).toBeUndefined();
  });

  it("overwriting a key updates the value without growing", () => {
    const c = new LRUCache<string, number>({ max: 4 });
    c.set("a", 1);
    c.set("a", 2);
    expect(c.size).toBe(1);
    expect(c.get("a")).toBe(2);
  });
});

describe("LRUCache eviction", () => {
  it("evicts the least-recently-used entry when over capacity", () => {
    const c = new LRUCache<string, number>({ max: 3 });
    c.set("a", 1);
    c.set("b", 2);
    c.set("c", 3);
    c.set("d", 4); // evicts "a"
    expect(c.has("a")).toBe(false);
    expect(c.has("b")).toBe(true);
    expect(c.size).toBe(3);
  });

  it("get() touches recency so the touched key survives", () => {
    const c = new LRUCache<string, number>({ max: 3 });
    c.set("a", 1);
    c.set("b", 2);
    c.set("c", 3);
    expect(c.get("a")).toBe(1); // "a" is now most-recently-used
    c.set("d", 4); // evicts "b", the true LRU
    expect(c.has("a")).toBe(true);
    expect(c.has("b")).toBe(false);
    expect(c.has("c")).toBe(true);
    expect(c.has("d")).toBe(true);
  });

  it("set() on an existing key touches recency", () => {
    const c = new LRUCache<string, number>({ max: 3 });
    c.set("a", 1);
    c.set("b", 2);
    c.set("c", 3);
    c.set("a", 10); // re-set moves "a" to most-recent
    c.set("d", 4); // evicts "b"
    expect(c.has("a")).toBe(true);
    expect(c.get("a")).toBe(10);
    expect(c.has("b")).toBe(false);
  });

  it("evicts down to capacity on repeated over-capacity sets", () => {
    const c = new LRUCache<number, number>({ max: 2 });
    for (let i = 0; i < 10; i++) c.set(i, i);
    expect(c.size).toBe(2);
    expect(c.has(8)).toBe(true);
    expect(c.has(9)).toBe(true);
    expect(c.has(0)).toBe(false);
  });

  it("max is clamped to at least 1", () => {
    const c = new LRUCache<string, number>({ max: 0 });
    c.set("a", 1);
    c.set("b", 2);
    expect(c.size).toBe(1);
    expect(c.has("b")).toBe(true);
  });
});

describe("LRUCache TTL", () => {
  it("getFresh is true inside the TTL and false after", () => {
    vi.useFakeTimers();
    try {
      const c = new LRUCache<string, number>({ max: 4, ttlMs: 1000 });
      c.set("a", 1);
      expect(c.getFresh("a")).toBe(true);
      vi.advanceTimersByTime(1001);
      expect(c.getFresh("a")).toBe(false);
      expect(c.has("a")).toBe(false); // expiry drops the entry
    } finally {
      vi.useRealTimers();
    }
  });

  it("get() returns undefined once the TTL lapsed", () => {
    vi.useFakeTimers();
    try {
      const c = new LRUCache<string, number>({ max: 4, ttlMs: 500 });
      c.set("a", 1);
      expect(c.get("a")).toBe(1);
      vi.advanceTimersByTime(501);
      expect(c.get("a")).toBeUndefined();
    } finally {
      vi.useRealTimers();
    }
  });

  it("getFresh accepts a per-call TTL override", () => {
    vi.useFakeTimers();
    try {
      const c = new LRUCache<string, number>({ max: 4 });
      c.set("a", 1);
      expect(c.getFresh("a", 100)).toBe(true);
      vi.advanceTimersByTime(101);
      // The tight override expires the entry (expiry drops it lazily)...
      expect(c.getFresh("a", 100)).toBe(false);
      expect(c.has("a")).toBe(false);
      // ...but a generous override on a live entry still works.
      c.set("a", 1);
      expect(c.getFresh("a", 5000)).toBe(true);
      vi.advanceTimersByTime(4000);
      expect(c.getFresh("a", 5000)).toBe(true);
    } finally {
      vi.useRealTimers();
    }
  });

  it("no TTL means entries never expire on their own", () => {
    vi.useFakeTimers();
    try {
      const c = new LRUCache<string, number>({ max: 4 });
      c.set("a", 1);
      vi.advanceTimersByTime(10 * 60_000);
      expect(c.get("a")).toBe(1);
      expect(c.getFresh("a")).toBe(true);
    } finally {
      vi.useRealTimers();
    }
  });

  it("getFresh on a missing key is false", () => {
    const c = new LRUCache<string, number>({ max: 4, ttlMs: 1000 });
    expect(c.getFresh("nope")).toBe(false);
  });
});

describe("pre-configured caches", () => {
  it("harnessModelsCache is bounded at 16 with a 5 minute TTL", () => {
    expect(harnessModelsCache).toBeInstanceOf(LRUCache);
    vi.useFakeTimers();
    try {
      for (let i = 0; i < 20; i++) harnessModelsCache.set(`h${i}`, [i]);
      expect(harnessModelsCache.size).toBe(16);
      expect(harnessModelsCache.has("h0")).toBe(false);
      expect(harnessModelsCache.has("h19")).toBe(true);
      harnessModelsCache.set("fresh", ["x"]);
      expect(harnessModelsCache.getFresh("fresh")).toBe(true);
      vi.advanceTimersByTime(5 * 60_000 + 1);
      expect(harnessModelsCache.getFresh("fresh")).toBe(false);
    } finally {
      vi.useRealTimers();
      harnessModelsCache.clear();
    }
  });

  it("branchesCache is keyed by project and bounded at 32", () => {
    expect(branchesCache).toBeInstanceOf(LRUCache);
    for (let i = 0; i < 40; i++) {
      branchesCache.set(`p${i}`, {
        branch: "b",
        base_branch: "main",
        branches: [],
      });
    }
    expect(branchesCache.size).toBe(32);
    expect(branchesCache.has("p0")).toBe(false);
    expect(branchesCache.has("p39")).toBe(true);
    branchesCache.clear();
  });

  it("surfaceCache and loopsCache are thread-keyed and bounded at 30", () => {
    expect(surfaceCache).toBeInstanceOf(LRUCache);
    expect(loopsCache).toBeInstanceOf(LRUCache);
    for (let i = 0; i < 35; i++) {
      surfaceCache.set(`t${i}`, { skills: [] });
      loopsCache.set(`t${i}`, { loops: [] });
    }
    expect(surfaceCache.size).toBe(30);
    expect(loopsCache.size).toBe(30);
    surfaceCache.clear();
    loopsCache.clear();
  });

  it("artifactHtmlCache is keyed by artifact and bounded at 50", () => {
    expect(artifactHtmlCache).toBeInstanceOf(LRUCache);
    for (let i = 0; i < 55; i++)
      artifactHtmlCache.set(`a${i}`, `<html>${i}</html>`);
    expect(artifactHtmlCache.size).toBe(50);
    expect(artifactHtmlCache.has("a0")).toBe(false);
    expect(artifactHtmlCache.get("a54")).toBe("<html>54</html>");
    artifactHtmlCache.clear();
  });

  it("gitDiffCache is keyed by thread:nonce and bounded at 20", () => {
    expect(gitDiffCache).toBeInstanceOf(LRUCache);
    for (let i = 0; i < 25; i++) gitDiffCache.set(`t:${i}`, { diff: "d" });
    expect(gitDiffCache.size).toBe(20);
    expect(gitDiffCache.has("t:0")).toBe(false);
    expect(gitDiffCache.has("t:24")).toBe(true);
    gitDiffCache.clear();
  });
});
