import {
  applyThemePack,
  loadActiveThemePackId,
  notifyThemeChange,
} from "./themes/registry";

export * from "./themes/types";
export * from "./themes/registry";

// The operator's skin choice (client chrome, localStorage — not a server
// contract). First run defaults to "dark" (Forge at Night) so fresh installs
// never flash blinding light mode on light-theme OSes; "system" is persisted
// explicitly when chosen and leaves prefers-color-scheme in charge; light/dark
// stamp data-theme on the root, which theme.css lets win over the media query.
export type ThemeChoice = "system" | "light" | "dark";

const THEME_KEY = "wb.theme";

let themeEngineInitialized = false;

export function loadTheme(): ThemeChoice {
  try {
    const v = localStorage.getItem(THEME_KEY);
    if (v === "light" || v === "dark" || v === "system") return v;
  } catch {
    // storage unavailable — default to dark
  }
  return "dark";
}

export function applyTheme(choice: ThemeChoice): void {
  const root = document.documentElement;
  if (choice === "system") {
    delete root.dataset.theme;
  } else {
    root.dataset.theme = choice;
  }
  applyThemePack();
  notifyThemeChange();
}

export function saveTheme(choice: ThemeChoice): void {
  try {
    localStorage.setItem(THEME_KEY, choice);
  } catch {
    // storage unavailable — the choice still applies this session
  }
  applyTheme(choice);
}

// Resolves the currently active skin ("dark" | "light") for live postMessage
// sync with sandboxed P15 visual artifacts (D45 §2).
export function effectiveTheme(): "dark" | "light" {
  const explicit = document.documentElement.dataset.theme;
  if (explicit === "dark" || explicit === "light") return explicit;
  if (typeof window !== "undefined" && typeof window.matchMedia === "function") {
    return window.matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light";
  }
  return "dark";
}

export function initThemeEngine(): void {
  applyTheme(loadTheme());
  applyThemePack(loadActiveThemePackId());

  if (
    !themeEngineInitialized &&
    typeof window !== "undefined" &&
    typeof window.matchMedia === "function"
  ) {
    themeEngineInitialized = true;
    const mq = window.matchMedia("(prefers-color-scheme: dark)");
    const onSchemeChange = () => {
      applyThemePack();
      notifyThemeChange();
    };
    if (typeof mq.addEventListener === "function") {
      mq.addEventListener("change", onSchemeChange);
    } else if (typeof mq.addListener === "function") {
      mq.addListener(onSchemeChange);
    }
  }
}
