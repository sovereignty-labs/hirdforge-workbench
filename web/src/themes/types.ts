export type ThemeTokenKey =
  | "ground"
  | "surface"
  | "surface-2"
  | "line"
  | "line-soft"
  | "text"
  | "text-2"
  | "text-3"
  | "accent"
  | "accent-2"
  | "accent-ink"
  | "good"
  | "warn"
  | "crit";

export const THEME_TOKEN_KEYS: readonly ThemeTokenKey[] = [
  "ground",
  "surface",
  "surface-2",
  "line",
  "line-soft",
  "text",
  "text-2",
  "text-3",
  "accent",
  "accent-2",
  "accent-ink",
  "good",
  "warn",
  "crit",
] as const;

export type ThemeTokenMap = Record<ThemeTokenKey, string>;

export interface ThemePackV1 {
  schemaVersion: 1;
  id: string;
  name: string;
  author: string;
  description: string;
  mode: "dark" | "light" | "adaptive";
  builtIn?: boolean;
  tokens?: ThemeTokenMap;
  darkTokens?: ThemeTokenMap;
  lightTokens?: ThemeTokenMap;
  radiusScale?: "sharp" | "default" | "soft";
  fontMono?: string;
}
