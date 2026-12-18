import { afterEach, describe, expect, it, vi } from "vitest";
import {
  applyTheme,
  effectiveTheme,
  loadTheme,
  saveTheme,
  subscribeThemeChange,
  type ThemeChoice,
} from "./theme";
import indexHtml from "../index.html?raw";

function installDomMocks(initialStorage: Record<string, string> = {}) {
  const store = new Map<string, string>(Object.entries(initialStorage));
  const localStorageMock = {
    getItem: (k: string) => (store.has(k) ? store.get(k)! : null),
    setItem: (k: string, v: string) => {
      store.set(k, String(v));
    },
    removeItem: (k: string) => {
      store.delete(k);
    },
  };
  const dataset: Record<string, string | undefined> = {};
  const styleVars = new Map<string, string>();
  const documentElement = {
    dataset,
    style: {
      setProperty: (k: string, v: string) => styleVars.set(k, v),
      removeProperty: (k: string) => styleVars.delete(k),
    },
  };
  vi.stubGlobal("localStorage", localStorageMock);
  vi.stubGlobal("document", { documentElement });
  vi.stubGlobal("window", {
    matchMedia: () => ({
      matches: false, // simulate a light-mode OS (e.g. fresh Windows 11)
      addEventListener: () => {},
      removeEventListener: () => {},
    }),
  });
  return { store, dataset };
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("theme defaults (Dark Mode on first run)", () => {
  it("defaults loadTheme() to 'dark' when wb.theme is unset even on a light-mode OS", () => {
    const { dataset } = installDomMocks();
    expect(loadTheme()).toBe("dark");
    applyTheme(loadTheme());
    expect(dataset.theme).toBe("dark");
    expect(effectiveTheme()).toBe("dark");
  });

  it("persists 'system' explicitly in localStorage so choosing System survives reload", () => {
    const { store, dataset } = installDomMocks();
    saveTheme("system");
    expect(store.get("wb.theme")).toBe("system");
    expect(dataset.theme).toBeUndefined();
    expect(loadTheme()).toBe("system");
    // In system mode on a light-mode OS mock, effectiveTheme follows OS -> light.
    expect(effectiveTheme()).toBe("light");
  });

  it("persists explicit 'light' and 'dark' choices across reloads", () => {
    const { store, dataset } = installDomMocks();
    saveTheme("light");
    expect(store.get("wb.theme")).toBe("light");
    expect(dataset.theme).toBe("light");
    expect(loadTheme()).toBe("light");
    expect(effectiveTheme()).toBe("light");

    saveTheme("dark");
    expect(store.get("wb.theme")).toBe("dark");
    expect(dataset.theme).toBe("dark");
    expect(loadTheme()).toBe("dark");
    expect(effectiveTheme()).toBe("dark");
  });

  it("persists wb.theme BEFORE notifying synchronous theme-change subscribers", () => {
    installDomMocks();
    const seen: ThemeChoice[] = [];
    const unsubscribe = subscribeThemeChange(() => {
      seen.push(loadTheme());
    });
    try {
      saveTheme("system");
      saveTheme("light");
      saveTheme("dark");
    } finally {
      unsubscribe();
    }
    expect(seen).toEqual(["system", "light", "dark"]);
  });

  it("bootstraps pre-paint theme via inline <head> script without flashing dark for light/system users", () => {
    // Must not hardcode data-theme="dark" on <html> unconditionally.
    expect(indexHtml).not.toMatch(/<html[^>]*data-theme=/i);
    const scriptMatch = indexHtml.match(/<head>[\s\S]*?<script>([\s\S]*?)<\/script>/i);
    expect(scriptMatch).not.toBeNull();
    const bootstrapCode = scriptMatch![1];

    // Execute the exact inline bootstrap script for each stored state.
    const runBootstrap = (stored?: string) => {
      const { dataset } = installDomMocks(
        stored !== undefined ? { "wb.theme": stored } : {},
      );
      if (stored === "system") {
        // Verify "system" actively deletes any pre-existing data-theme stamp.
        dataset.theme = "dark";
      }
      new Function(bootstrapCode)();
      return dataset.theme;
    };

    expect(runBootstrap(undefined)).toBe("dark");
    expect(runBootstrap("light")).toBe("light");
    expect(runBootstrap("dark")).toBe("dark");
    expect(runBootstrap("system")).toBeUndefined();
  });
});
