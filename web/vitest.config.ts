import { defineConfig } from "vitest/config";

// css: true makes vitest's module runner honor Vite's `?raw` suffix, which
// lets tests load fixture files (CSS/TS/TSX) as plain strings without a
// @types/node / node:fs dependency (CI runs without @types/node installed).
export default defineConfig({
  test: {
    css: true,
  },
});