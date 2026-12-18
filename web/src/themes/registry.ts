import { effectiveTheme } from "../theme";
import { BUILTIN_THEME_PACKS, DEFAULT_THEME_PACK_ID } from "./presets";
import {
  THEME_TOKEN_KEYS,
  type ThemePackV1,
  type ThemeTokenKey,
  type ThemeTokenMap,
} from "./types";

export { DEFAULT_THEME_PACK_ID };

const THEME_PACK_KEY = "wb.themePack";
const CUSTOM_THEMES_KEY = "wb.customThemes";

const PACK_ID_RE = /^[a-z0-9][a-z0-9-_]{1,47}$/;
const HEX_COLOR_RE = /^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{6})$/;

const themeSubscribers = new Set<() => void>();

export function notifyThemeChange(): void {
  for (const cb of themeSubscribers) {
    try {
      cb();
    } catch {
      // ignore subscriber errors
    }
  }
}

export function subscribeThemeChange(cb: () => void): () => void {
  themeSubscribers.add(cb);
  return () => {
    themeSubscribers.delete(cb);
  };
}

export function getBuiltInThemePacks(): ThemePackV1[] {
  return [...BUILTIN_THEME_PACKS];
}

function isPlainObject(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

function validateTokenMap(
  raw: unknown,
  label: string,
): { ok: true; tokens: ThemeTokenMap } | { ok: false; error: string } {
  if (!isPlainObject(raw)) {
    return { ok: false, error: `Missing or invalid ${label} object` };
  }
  const out = {} as Record<ThemeTokenKey, string>;
  for (const key of THEME_TOKEN_KEYS) {
    const val = raw[key];
    if (typeof val !== "string" || !HEX_COLOR_RE.test(val.trim())) {
      return {
        ok: false,
        error: `Invalid hex color for ${label}.${key} (expected #RGB or #RRGGBB)`,
      };
    }
    out[key] = val.trim();
  }
  return { ok: true, tokens: out };
}

export function validateThemePack(
  raw: unknown,
): { ok: true; pack: ThemePackV1 } | { ok: false; error: string } {
  if (!isPlainObject(raw)) {
    return { ok: false, error: "Theme pack must be a JSON object" };
  }

  if (raw.schemaVersion !== 1) {
    return { ok: false, error: "Unsupported schemaVersion (expected 1)" };
  }

  if (typeof raw.id !== "string" || !PACK_ID_RE.test(raw.id)) {
    return {
      ok: false,
      error: "Invalid theme id (must match /^[a-z0-9][a-z0-9-_]{1,47}$/)",
    };
  }

  if (BUILTIN_THEME_PACKS.some((p) => p.id === raw.id)) {
    return {
      ok: false,
      error: `Theme id "${raw.id}" collides with a built-in theme pack`,
    };
  }

  if (typeof raw.name !== "string" || raw.name.trim().length === 0) {
    return { ok: false, error: "Theme name must be a non-empty string" };
  }

  if (raw.author !== undefined && typeof raw.author !== "string") {
    return { ok: false, error: "Theme author must be a string" };
  }

  if (raw.description !== undefined && typeof raw.description !== "string") {
    return { ok: false, error: "Theme description must be a string" };
  }

  const mode = raw.mode;
  if (mode !== "dark" && mode !== "light" && mode !== "adaptive") {
    return {
      ok: false,
      error: 'Theme mode must be "dark", "light", or "adaptive"',
    };
  }

  if (
    raw.radiusScale !== undefined &&
    raw.radiusScale !== "sharp" &&
    raw.radiusScale !== "default" &&
    raw.radiusScale !== "soft"
  ) {
    return {
      ok: false,
      error: 'radiusScale must be "sharp", "default", or "soft"',
    };
  }

  if (raw.fontMono !== undefined && typeof raw.fontMono !== "string") {
    return { ok: false, error: "fontMono must be a string" };
  }

  const pack: ThemePackV1 = {
    schemaVersion: 1,
    id: raw.id,
    name: raw.name.trim(),
    author: typeof raw.author === "string" ? raw.author : "",
    description: typeof raw.description === "string" ? raw.description : "",
    mode,
    builtIn: false,
  };

  if (raw.radiusScale !== undefined) {
    pack.radiusScale = raw.radiusScale;
  }
  if (typeof raw.fontMono === "string" && raw.fontMono.trim().length > 0) {
    pack.fontMono = raw.fontMono.trim();
  }

  if (mode === "adaptive") {
    const darkRes = validateTokenMap(raw.darkTokens, "darkTokens");
    if (!darkRes.ok) return darkRes;
    const lightRes = validateTokenMap(raw.lightTokens, "lightTokens");
    if (!lightRes.ok) return lightRes;
    pack.darkTokens = darkRes.tokens;
    pack.lightTokens = lightRes.tokens;
  } else {
    const tokensRes = validateTokenMap(raw.tokens, "tokens");
    if (!tokensRes.ok) return tokensRes;
    pack.tokens = tokensRes.tokens;
  }

  return { ok: true, pack };
}

export function loadCustomThemePacks(): ThemePackV1[] {
  try {
    const raw = localStorage.getItem(CUSTOM_THEMES_KEY);
    if (!raw) return [];
    const parsed = JSON.parse(raw);
    if (!Array.isArray(parsed)) return [];
    const valid: ThemePackV1[] = [];
    for (const item of parsed) {
      const res = validateThemePack(item);
      if (res.ok) {
        valid.push(res.pack);
      }
    }
    return valid;
  } catch {
    return [];
  }
}

function saveCustomThemePacks(packs: ThemePackV1[]): void {
  localStorage.setItem(CUSTOM_THEMES_KEY, JSON.stringify(packs));
}

export function listThemePacks(): ThemePackV1[] {
  return [...BUILTIN_THEME_PACKS, ...loadCustomThemePacks()];
}

export function loadActiveThemePackId(): string {
  try {
    const id = localStorage.getItem(THEME_PACK_KEY);
    if (id && listThemePacks().some((p) => p.id === id)) {
      return id;
    }
  } catch {
    // storage unavailable
  }
  return DEFAULT_THEME_PACK_ID;
}

export function getActiveThemePack(): ThemePackV1 {
  const id = loadActiveThemePackId();
  return (
    listThemePacks().find((p) => p.id === id) ??
    BUILTIN_THEME_PACKS[0]
  );
}

export function resolvePackTokens(
  pack: ThemePackV1,
  mode: "dark" | "light",
): ThemeTokenMap {
  if (pack.mode === "adaptive") {
    const adaptiveTokens =
      mode === "dark"
        ? (pack.darkTokens ?? pack.lightTokens)
        : (pack.lightTokens ?? pack.darkTokens);
    if (adaptiveTokens) return adaptiveTokens;
  }
  if (pack.tokens) return pack.tokens;
  if (mode === "dark" && pack.darkTokens) return pack.darkTokens;
  if (mode === "light" && pack.lightTokens) return pack.lightTokens;
  const fallback = BUILTIN_THEME_PACKS[0];
  return mode === "dark" ? fallback.darkTokens! : fallback.lightTokens!;
}

function hexToRgba(hex: string, alpha: number): string {
  const clean = hex.trim().replace(/^#/, "");
  let r = 0;
  let g = 0;
  let b = 0;
  if (clean.length === 3) {
    r = parseInt(clean[0] + clean[0], 16);
    g = parseInt(clean[1] + clean[1], 16);
    b = parseInt(clean[2] + clean[2], 16);
  } else if (clean.length === 6) {
    r = parseInt(clean.slice(0, 2), 16);
    g = parseInt(clean.slice(2, 4), 16);
    b = parseInt(clean.slice(4, 6), 16);
  }
  return `rgba(${r}, ${g}, ${b}, ${alpha})`;
}

function clearPackInlineProperties(root: HTMLElement): void {
  for (const key of THEME_TOKEN_KEYS) {
    root.style.removeProperty(`--${key}`);
  }
  root.style.removeProperty("--good-bg");
  root.style.removeProperty("--warn-bg");
  root.style.removeProperty("--crit-bg");
  root.style.removeProperty("--r-sm");
  root.style.removeProperty("--r-md");
  root.style.removeProperty("--r-lg");
  root.style.removeProperty("--font-mono");
  root.style.removeProperty("color-scheme");
}

export function applyThemePack(packId?: string): void {
  if (typeof document === "undefined") return;
  const root = document.documentElement;
  const targetId = packId ?? loadActiveThemePackId();
  const pack =
    listThemePacks().find((p) => p.id === targetId) ??
    BUILTIN_THEME_PACKS[0];

  if (pack.id === DEFAULT_THEME_PACK_ID) {
    delete root.dataset.themePack;
    clearPackInlineProperties(root);
    return;
  }

  root.dataset.themePack = pack.id;
  const resolvedMode =
    pack.mode === "adaptive" ? effectiveTheme() : pack.mode;
  const tokens = resolvePackTokens(pack, resolvedMode);

  root.style.colorScheme = resolvedMode;
  for (const key of THEME_TOKEN_KEYS) {
    root.style.setProperty(`--${key}`, tokens[key]);
  }
  root.style.setProperty("--good-bg", hexToRgba(tokens.good, 0.14));
  root.style.setProperty("--warn-bg", hexToRgba(tokens.warn, 0.14));
  root.style.setProperty("--crit-bg", hexToRgba(tokens.crit, 0.14));

  if (pack.radiusScale === "sharp") {
    root.style.setProperty("--r-sm", "3px");
    root.style.setProperty("--r-md", "5px");
    root.style.setProperty("--r-lg", "8px");
  } else if (pack.radiusScale === "soft") {
    root.style.setProperty("--r-sm", "10px");
    root.style.setProperty("--r-md", "14px");
    root.style.setProperty("--r-lg", "20px");
  } else {
    root.style.removeProperty("--r-sm");
    root.style.removeProperty("--r-md");
    root.style.removeProperty("--r-lg");
  }

  if (pack.fontMono) {
    root.style.setProperty("--font-mono", pack.fontMono);
  } else {
    root.style.removeProperty("--font-mono");
  }
}

export function selectThemePack(packId: string): void {
  const exists = listThemePacks().some((p) => p.id === packId);
  const targetId = exists ? packId : DEFAULT_THEME_PACK_ID;
  try {
    if (targetId === DEFAULT_THEME_PACK_ID) {
      localStorage.removeItem(THEME_PACK_KEY);
    } else {
      localStorage.setItem(THEME_PACK_KEY, targetId);
    }
  } catch {
    // storage unavailable — still apply in memory for this session
  }
  applyThemePack(targetId);
  notifyThemeChange();
}

export function importThemePackJSON(
  jsonText: string,
): { ok: true; pack: ThemePackV1 } | { ok: false; error: string } {
  let parsed: unknown;
  try {
    parsed = JSON.parse(jsonText);
  } catch (err) {
    return {
      ok: false,
      error: `Invalid JSON: ${err instanceof Error ? err.message : String(err)}`,
    };
  }

  const validated = validateThemePack(parsed);
  if (!validated.ok) {
    return validated;
  }

  const custom = loadCustomThemePacks().filter((p) => p.id !== validated.pack.id);
  custom.push(validated.pack);
  try {
    saveCustomThemePacks(custom);
  } catch {
    return { ok: false, error: "Unable to persist custom theme pack to localStorage" };
  }

  selectThemePack(validated.pack.id);
  return { ok: true, pack: validated.pack };
}

export function deleteCustomThemePack(id: string): boolean {
  const custom = loadCustomThemePacks();
  const next = custom.filter((p) => p.id !== id);
  if (next.length === custom.length) {
    return false;
  }

  try {
    saveCustomThemePacks(next);
  } catch {
    return false;
  }

  let wasActive = false;
  try {
    wasActive = localStorage.getItem(THEME_PACK_KEY) === id;
    if (wasActive) {
      localStorage.removeItem(THEME_PACK_KEY);
    }
  } catch {
    // storage unavailable
  }

  if (wasActive) {
    applyThemePack(DEFAULT_THEME_PACK_ID);
  }
  notifyThemeChange();
  return true;
}

export function exportThemePackJSON(pack: ThemePackV1): string {
  const { builtIn: _builtIn, ...rest } = pack;
  return JSON.stringify(rest, null, 2);
}
