import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { writeClipboard } from "./clipboard";
import { api, isAbortError, type HarnessMetrics } from "./api";
import { UpdatesSection } from "./SettingsSections";
import { BackIcon, CheckIcon, CloseIcon, CopyIcon, PlusIcon, SearchIcon, TrashIcon } from "./ui";
import {
  DEFAULT_THEME_PACK_ID,
  deleteCustomThemePack,
  effectiveTheme,
  exportThemePackJSON,
  importThemePackJSON,
  listThemePacks,
  loadActiveThemePackId,
  loadTheme,
  saveTheme,
  selectThemePack,
  subscribeThemeChange,
  resolvePackTokens,
  type ThemeChoice,
  type ThemePackV1,
} from "./theme";
import {
  loadPreferences,
  resetPreferences,
  savePreferences,
  subscribePreferences,
  type DensityMode,
  type FontScale,
  type SendKeyMode,
  type WorkbenchPreferences,
} from "./preferences";

export type SettingsTabId =
  | "all"
  | "appearance"
  | "preferences"
  | "account"
  | "harnesses"
  | "forge"
  | "endpoints"
  | "mcp"
  | "automations"
  | "packs"
  | "profiles"
  | "telemetry"
  | "updates"
  | "shortcuts";

export interface SettingsProjectOption {
  id: string;
  label: string;
}

export interface SettingsShellProps {
  onBack: () => void;
  backLabel?: string;
  error?: string | null;
  projects?: SettingsProjectOption[];
  selectedProjectId?: string;
  onSelectProject?: (projectId: string) => void;
  harnessesNode: ReactNode;
  forgeNode: ReactNode;
  endpointsNode: ReactNode;
  mcpNode: ReactNode;
  automationsNode?: ReactNode;
  packsNode?: ReactNode;
  profilesNode: ReactNode;
  hasProfiles: boolean;
  initialTab?: SettingsTabId;
  // Wave 3.7 QA: optional "Account & Security" section carrying the Sign
  // out button (rendered only when signed in via multi-user/cookie auth).
  accountNode?: ReactNode;
  // Tier 1 opt-in release updates (rendered under the "updates" tab).
  updatesNode?: ReactNode;
}

interface SettingsTabDef {
  id: SettingsTabId;
  label: string;
  keywords: string;
}

const SETTINGS_TABS: SettingsTabDef[] = [
  {
    id: "all",
    label: "All settings",
    keywords: "",
  },
  {
    id: "appearance",
    label: "Appearance & Themes",
    keywords:
      "appearance theme themes color mode system light dark pack packs swatch palette json import export custom",
  },
  {
    id: "preferences",
    label: "Workspace",
    keywords:
      "workspace preferences density comfortable compact text font scale size send key enter ctrl cmd timestamps token usage tool output sound notifications reduced motion reset",
  },
  {
    id: "account",
    label: "Account & Security",
    keywords:
      "account security sign out logout sign-in session oidc sso multi-user password totp credentials",
  },
  {
    id: "harnesses",
    label: "Harnesses",
    keywords:
      "harness harnesses claude opencode antigravity sandbox guarantee reauth sign in pvc credentials",
  },
  {
    id: "forge",
    label: "Forge & Credentials",
    keywords: "forge github gitlab credentials pat token ssh webhook authentication",
  },
  {
    id: "endpoints",
    label: "Models & Endpoints",
    keywords:
      "models endpoints inference llm provider api base url key voice speech stt tts whisper kokoro microphone speaker audio",
  },
  {
    id: "mcp",
    label: "MCP Servers",
    keywords: "mcp model context protocol server servers tools",
  },
  {
    id: "automations",
    label: "Automations",
    keywords: "automations event hooks rules triggers webhooks loops cooldown rate limit",
  },
  {
    id: "packs",
    label: "Packs",
    keywords: "packs plugins extensions community starter themes skills loops automations mcp import",
  },
  {
    id: "telemetry",
    label: "Telemetry",
    keywords:
      "telemetry metrics scorecard harness turns tool calls failures wakes tokens by model diagnostics usage",
  },
  {
    id: "profiles",
    label: "Desktop Profiles",
    keywords: "desktop profiles remote server url tls fingerprint pin token bridge",
  },
  {
    id: "updates",
    label: "Updates",
    keywords:
      "updates update release version check install backup sha-256 checksum opt-in phone-home github docker compose apply",
  },
  {
    id: "shortcuts",
    label: "Keyboard Shortcuts",
    keywords:
      "keyboard shortcuts hotkeys keybindings kbd command palette enter newline escape rename settings",
  },
];

export function SettingsShell({
  onBack,
  backLabel = "Back",
  error = null,
  projects,
  selectedProjectId = "",
  onSelectProject,
  harnessesNode,
  forgeNode,
  endpointsNode,
  mcpNode,
  automationsNode,
  packsNode,
  profilesNode,
  hasProfiles,
  initialTab,
  accountNode,
  updatesNode,
}: SettingsShellProps) {
  const [activeTab, setActiveTab] = useState<SettingsTabId>(initialTab ?? "all");
  const [searchQuery, setSearchQuery] = useState("");

  useEffect(() => {
    if (initialTab !== undefined) {
      setActiveTab(initialTab);
    }
  }, [initialTab]);

  const normalizedQuery = searchQuery.trim().toLowerCase();
  const isSearching = normalizedQuery.length > 0;

  const sectionEntries = useMemo(
    () => [
      {
        id: "appearance" as const,
        tab: SETTINGS_TABS.find((t) => t.id === "appearance")!,
        visibleInAll: true,
        node: <ThemeStudioSection />,
      },
      {
        id: "preferences" as const,
        tab: SETTINGS_TABS.find((t) => t.id === "preferences")!,
        visibleInAll: true,
        node: <PreferencesSection />,
      },
      {
        id: "harnesses" as const,
        tab: SETTINGS_TABS.find((t) => t.id === "harnesses")!,
        visibleInAll: true,
        node: harnessesNode,
      },
      {
        id: "forge" as const,
        tab: SETTINGS_TABS.find((t) => t.id === "forge")!,
        visibleInAll: true,
        node: forgeNode,
      },
      {
        id: "endpoints" as const,
        tab: SETTINGS_TABS.find((t) => t.id === "endpoints")!,
        visibleInAll: true,
        node: endpointsNode,
      },
      {
        id: "mcp" as const,
        tab: SETTINGS_TABS.find((t) => t.id === "mcp")!,
        visibleInAll: true,
        node: mcpNode,
      },
      ...(automationsNode
        ? [
            {
              id: "automations" as const,
              tab: SETTINGS_TABS.find((t) => t.id === "automations")!,
              visibleInAll: true,
              node: automationsNode,
            },
          ]
        : []),
      ...(accountNode
        ? [
            {
              id: "account" as const,
              tab: SETTINGS_TABS.find((t) => t.id === "account")!,
              visibleInAll: true,
              node: accountNode,
            },
          ]
        : []),
      {
        id: "updates" as const,
        tab: SETTINGS_TABS.find((t) => t.id === "updates")!,
        visibleInAll: true,
        node: updatesNode ?? <UpdatesSection />,
      },
      ...(packsNode
        ? [
            {
              id: "packs" as const,
              tab: SETTINGS_TABS.find((t) => t.id === "packs")!,
              visibleInAll: true,
              node: packsNode,
            },
          ]
        : []),
      {
        id: "profiles" as const,
        tab: SETTINGS_TABS.find((t) => t.id === "profiles")!,
        visibleInAll: hasProfiles,
        node: hasProfiles ? (
          profilesNode
        ) : (
          <div className="card settings-note" data-profiles-desktop-only>
            <div className="view-sub">
              <div className="label">Desktop Profiles</div>
            </div>
            <div className="section-desc">
              Profiles (connecting to a remote Workbench server) are configured in the desktop app.
            </div>
          </div>
        ),
      },
      {
        id: "telemetry" as const,
        tab: SETTINGS_TABS.find((t) => t.id === "telemetry")!,
        visibleInAll: true,
        node: <HarnessTelemetrySection />,
      },
      {
        id: "shortcuts" as const,
        tab: SETTINGS_TABS.find((t) => t.id === "shortcuts")!,
        visibleInAll: true,
        node: <ShortcutsSection />,
      },
    ],
    [harnessesNode, forgeNode, endpointsNode, mcpNode, automationsNode, packsNode, profilesNode, hasProfiles, accountNode, updatesNode],
  );

  const visibleSections = useMemo(() => {
    if (isSearching) {
      return sectionEntries.filter((entry) => {
        if (entry.id === "profiles" && !hasProfiles) return false;
        const haystack = `${entry.tab.label} ${entry.tab.keywords}`.toLowerCase();
        return haystack.includes(normalizedQuery);
      });
    }
    if (activeTab === "all") {
      return sectionEntries.filter((entry) => entry.visibleInAll);
    }
    return sectionEntries.filter((entry) => entry.id === activeTab);
  }, [activeTab, hasProfiles, isSearching, normalizedQuery, sectionEntries]);

  return (
    <div className="view settings-view" data-settings-view>
      <div className="settings-inner">
        <div className="settings-head">
          <button
            type="button"
            className="btn btn-quiet"
            data-settings-back
            onClick={onBack}
          >
            <BackIcon />
            {backLabel}
          </button>
          <h1 className="view-title">Settings</h1>
          {onSelectProject && (
            <label
              style={{
                marginLeft: "auto",
                display: "flex",
                alignItems: "center",
                gap: "8px",
                fontSize: "12px",
                color: "var(--text-2)",
              }}
            >
              <span>Project scope</span>
              <select
                className="input"
                data-settings-project-select
                aria-label="Settings project scope"
                value={selectedProjectId}
                onChange={(e) => onSelectProject(e.target.value)}
                style={{ width: "auto", minWidth: "170px" }}
              >
                <option value="">Global (all projects)</option>
                {(projects ?? []).map((proj) => (
                  <option key={proj.id} value={proj.id}>
                    {proj.label}
                  </option>
                ))}
              </select>
            </label>
          )}
        </div>

        <div className="settings-shell">
          <nav className="settings-nav" data-settings-nav aria-label="Settings sections">
            <div className="settings-search-wrap">
              <span className="settings-search-icon" aria-hidden="true">
                <SearchIcon />
              </span>
              <input
                type="search"
                className="input settings-search"
                data-settings-search
                aria-label="Filter settings"
                placeholder="Filter settings…"
                value={searchQuery}
                onChange={(e) => setSearchQuery(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Escape" && searchQuery) {
                    e.stopPropagation();
                    setSearchQuery("");
                  }
                }}
              />
            </div>

            <div className="settings-tabs">
              {SETTINGS_TABS.map((tab) => {
                const isActive = !isSearching && activeTab === tab.id;
                return (
                  <button
                    key={tab.id}
                    type="button"
                    data-settings-tab={tab.id}
                    aria-current={isActive ? "page" : undefined}
                    className={"settings-tab" + (isActive ? " active" : "")}
                    onClick={() => {
                      setActiveTab(tab.id);
                      if (searchQuery) setSearchQuery("");
                    }}
                  >
                    <span className="settings-tab-label">{tab.label}</span>
                  </button>
                );
              })}
            </div>
          </nav>

          <div className="settings-content">
            {error && (
              <details
                className="banner settings-error-details"
                data-settings-error
                open
              >
                <summary>Settings error</summary>
                <div className="settings-error-message">{error}</div>
              </details>
            )}

            {visibleSections.length === 0 ? (
              <div className="card settings-empty" data-settings-empty>
                <div className="setting-name">No matching settings</div>
                <div className="section-desc">
                  Nothing matched &ldquo;{searchQuery.trim()}&rdquo;. Try another keyword or clear
                  the filter.
                </div>
                <div className="btn-row" style={{ justifyContent: "flex-start" }}>
                  <button
                    type="button"
                    className="btn"
                    data-settings-clear-filter
                    onClick={() => setSearchQuery("")}
                  >
                    Clear filter
                  </button>
                </div>
              </div>
            ) : (
              visibleSections.map((entry) => (
                <div key={entry.id} className="settings-section-slot">
                  {entry.node}
                </div>
              ))
            )}
          </div>
        </div>
      </div>
    </div>
  );
}

// Safely invoke exportThemePackJSON regardless of whether Lane A expects a
// ThemePackV1 object, a pack id string, or zero arguments.
function safeExportPackJSON(pack: ThemePackV1): string {
  const fn = exportThemePackJSON as unknown as (...args: unknown[]) => unknown;
  try {
    const res = fn(pack);
    if (typeof res === "string" && res.trim().startsWith("{")) {
      const parsed = JSON.parse(res) as { id?: unknown };
      if (parsed && typeof parsed === "object" && parsed.id === pack.id) {
        return res;
      }
    }
  } catch {
    // fall through to id form
  }
  try {
    const res = fn(pack.id);
    if (typeof res === "string" && res.trim().startsWith("{")) {
      return res;
    }
  } catch {
    // fall through to zero-arg form
  }
  try {
    const res = fn();
    if (typeof res === "string" && res.trim().startsWith("{")) {
      return res;
    }
  } catch {
    // fall back to serializing the pack object directly
  }
  return JSON.stringify(pack, null, 2);
}

function buildStarterTemplateJSON(basePack: ThemePackV1 | undefined): string {
  if (basePack) {
    try {
      const raw = safeExportPackJSON(basePack);
      const parsed = JSON.parse(raw) as Record<string, unknown>;
      if (parsed && typeof parsed === "object") {
        const template: Record<string, unknown> = {
          ...parsed,
          id: "custom-workbench-pack",
          name: "Custom Theme",
          description: `Custom theme derived from ${basePack.name}`,
          builtIn: false,
        };
        return JSON.stringify(template, null, 2);
      }
    } catch {
      // fall through to minimal starter
    }
  }
  return JSON.stringify(
    {
      version: 1,
      id: "custom-workbench-pack",
      name: "Custom Theme",
      mode: "adaptive",
      description: "Custom Hirdforge Workbench theme pack",
    },
    null,
    2,
  );
}

function getPackAuthor(pack: ThemePackV1): string | null {
  if ("author" in pack) {
    const val = (pack as { author?: unknown }).author;
    if (typeof val === "string" && val.trim().length > 0) return val.trim();
  }
  return null;
}

function getPackMode(pack: ThemePackV1): string {
  if ("mode" in pack) {
    const val = (pack as { mode?: unknown }).mode;
    if (typeof val === "string" && val.trim().length > 0) return val;
  }
  return "adaptive";
}

function getPackDescription(pack: ThemePackV1): string {
  if ("description" in pack) {
    const val = (pack as { description?: unknown }).description;
    if (typeof val === "string") return val;
  }
  return "";
}

export function ThemeStudioSection() {
  const [theme, setTheme] = useState<ThemeChoice>(() => loadTheme());
  const [packs, setPacks] = useState<ThemePackV1[]>(() => listThemePacks());
  const [activePackId, setActivePackId] = useState<string>(() => loadActiveThemePackId());
  const [resolvedMode, setResolvedMode] = useState<"dark" | "light">(() => effectiveTheme());

  const [importOpen, setImportOpen] = useState(false);
  const [importText, setImportText] = useState("");
  const [importError, setImportError] = useState<string | null>(null);
  const [statusNotice, setStatusNotice] = useState<string | null>(null);
  const [exportedPreview, setExportedPreview] = useState<string | null>(null);

  const statusTimer = useRef<number | null>(null);

  const flashStatus = useCallback((msg: string) => {
    setStatusNotice(msg);
    if (statusTimer.current !== null) window.clearTimeout(statusTimer.current);
    statusTimer.current = window.setTimeout(() => setStatusNotice(null), 2600);
  }, []);

  useEffect(
    () => () => {
      if (statusTimer.current !== null) window.clearTimeout(statusTimer.current);
    },
    [],
  );

  const syncThemeState = useCallback(() => {
    setTheme(loadTheme());
    setPacks(listThemePacks());
    setActivePackId(loadActiveThemePackId());
    setResolvedMode(effectiveTheme());
  }, []);

  useEffect(() => {
    const unsubscribe = subscribeThemeChange(() => {
      syncThemeState();
    });
    const mq =
      typeof window !== "undefined" && typeof window.matchMedia === "function"
        ? window.matchMedia("(prefers-color-scheme: dark)")
        : null;
    const onMediaChange = () => setResolvedMode(effectiveTheme());
    mq?.addEventListener?.("change", onMediaChange);
    return () => {
      unsubscribe();
      mq?.removeEventListener?.("change", onMediaChange);
    };
  }, [syncThemeState]);

  const activePack = useMemo(
    () =>
      packs.find((p) => p.id === activePackId) ??
      packs.find((p) => p.id === DEFAULT_THEME_PACK_ID) ??
      packs[0],
    [packs, activePackId],
  );

  const choices: { value: ThemeChoice; label: string }[] = [
    { value: "system", label: "System" },
    { value: "light", label: "Light" },
    { value: "dark", label: "Dark" },
  ];

  const handleSelectPack = (id: string) => {
    selectThemePack(id);
    syncThemeState();
  };

  const handleDeletePack = (id: string) => {
    deleteCustomThemePack(id);
    syncThemeState();
    flashStatus("Removed custom theme");
  };

  const handleExportActive = async () => {
    if (!activePack) return;
    const json = safeExportPackJSON(activePack);
    setExportedPreview(json);
    try {
      await writeClipboard(json);
      flashStatus("Copied JSON");
    } catch {
      flashStatus("Ready to copy below");
    }
  };

  const handleCopyTemplate = async () => {
    const template = buildStarterTemplateJSON(activePack);
    if (importOpen && !importText.trim()) {
      setImportText(template);
    }
    try {
      await writeClipboard(template);
      flashStatus("Copied starter template");
    } catch {
      setImportOpen(true);
      setImportText(template);
      flashStatus("Loaded starter template");
    }
  };

  const handleImportSubmit = () => {
    if (!importText.trim()) {
      setImportError("Paste a ThemePackV1 JSON object to import.");
      return;
    }
    const result = importThemePackJSON(importText);
    if (!result.ok) {
      setImportError(result.error || "Invalid theme pack JSON.");
      return;
    }
    setImportError(null);
    setImportText("");
    setImportOpen(false);
    setExportedPreview(null);
    syncThemeState();
    flashStatus("Imported custom theme");
  };

  return (
    <div className="card" data-appearance-section>
      <div className="view-sub">
        <div className="label">Appearance &amp; Themes</div>
        {statusNotice && (
          <span className="chip" data-theme-status style={{ marginLeft: "auto" }}>
            <CheckIcon />
            {statusNotice}
          </span>
        )}
      </div>

      <div className="setting-row">
        <div>
          <div className="setting-name">Color mode</div>
          <div className="section-desc">System follows your OS light/dark preference.</div>
        </div>
        <div className="segmented" role="radiogroup" aria-label="theme">
          {choices.map((c) => (
            <button
              key={c.value}
              type="button"
              role="radio"
              aria-checked={theme === c.value}
              className={"seg" + (theme === c.value ? " on" : "")}
              data-theme-choice={c.value}
              onClick={() => {
                setTheme(c.value);
                saveTheme(c.value);
                setResolvedMode(effectiveTheme());
              }}
            >
              {c.label}
            </button>
          ))}
        </div>
      </div>

      <div className="theme-studio-subhead">
        <div>
          <div className="setting-name">Theme packs</div>
          <div className="section-desc">
            Choose a curated surface palette or import your own JSON theme pack.
          </div>
        </div>
      </div>

      <div className="theme-pack-grid" data-theme-pack-grid>
        {packs.map((pack) => {
          const isActive = pack.id === activePackId;
          const tokens = resolvePackTokens(pack, resolvedMode);
          const author = getPackAuthor(pack);
          const modeLabel = getPackMode(pack);
          const description = getPackDescription(pack);
          const swatches = [
            { key: "ground", color: tokens.ground, label: "Ground" },
            { key: "surface", color: tokens.surface, label: "Surface" },
            { key: "accent", color: tokens.accent, label: "Accent" },
            { key: "good", color: tokens.good, label: "Good" },
            { key: "warn", color: tokens.warn, label: "Warn" },
          ];

          return (
            <div key={pack.id} className={"theme-pack-card" + (isActive ? " active" : "")}>
              <button
                type="button"
                className="theme-pack-select"
                data-theme-pack={pack.id}
                aria-pressed={isActive}
                onClick={() => handleSelectPack(pack.id)}
              >
                <div className="theme-pack-header">
                  <span className="theme-pack-name">{pack.name}</span>
                  <div className="theme-pack-badges">
                    <span className="chip">{pack.builtIn ? "Built-in" : "Custom"}</span>
                    <span className="chip">{modeLabel}</span>
                  </div>
                </div>
                {author && <div className="meta theme-pack-author">by {author}</div>}
                {description && <div className="section-desc theme-pack-desc">{description}</div>}
                <div className="theme-pack-swatches" aria-label={`${pack.name} color swatches`}>
                  {swatches.map((swatch) => (
                    <span
                      key={swatch.key}
                      className="theme-swatch"
                      title={`${swatch.label}: ${swatch.color}`}
                      style={{ backgroundColor: swatch.color }}
                    />
                  ))}
                </div>
              </button>

              {!pack.builtIn && (
                <div className="theme-pack-actions">
                  <button
                    type="button"
                    className="btn btn-quiet btn-stop theme-pack-delete"
                    data-theme-delete={pack.id}
                    aria-label={`Delete ${pack.name}`}
                    onClick={() => handleDeletePack(pack.id)}
                  >
                    <TrashIcon />
                    Delete
                  </button>
                </div>
              )}
            </div>
          );
        })}
      </div>

      <div className="theme-pack-toolbar">
        <button
          type="button"
          className="btn"
          data-theme-export-btn
          onClick={() => void handleExportActive()}
        >
          <CopyIcon />
          Export active JSON
        </button>
        <button
          type="button"
          className="btn btn-ghost"
          data-theme-template-btn
          onClick={() => void handleCopyTemplate()}
        >
          <CopyIcon />
          Copy starter template
        </button>
        <button
          type="button"
          className="btn"
          data-theme-import-toggle
          aria-expanded={importOpen}
          onClick={() => {
            setImportOpen((open) => !open);
            setImportError(null);
          }}
        >
          {importOpen ? <CloseIcon /> : <PlusIcon />}
          Import JSON theme
        </button>
      </div>

      {exportedPreview && (
        <div className="theme-export-preview">
          <div className="view-sub">
            <span className="meta">Active theme JSON ({activePack?.name})</span>
            <button
              type="button"
              className="btn btn-ghost"
              style={{ marginLeft: "auto" }}
              onClick={() => setExportedPreview(null)}
            >
              Hide
            </button>
          </div>
          <pre className="input mono theme-export-code">{exportedPreview}</pre>
        </div>
      )}

      {importOpen && (
        <div className="theme-import-drawer">
          <label className="meta" htmlFor="wb-theme-import-json">
            Theme pack JSON
          </label>
          <textarea
            id="wb-theme-import-json"
            className="input mono theme-import-input"
            data-theme-import-input
            rows={7}
            placeholder='Paste a ThemePackV1 JSON object (click "Copy starter template" for an editable example)…'
            value={importText}
            onChange={(e) => {
              setImportText(e.target.value);
              if (importError) setImportError(null);
            }}
          />
          {importError && (
            <details
              className="banner settings-error-details"
              data-theme-import-error
              open
            >
              <summary>Theme import failed</summary>
              <div className="settings-error-message">{importError}</div>
            </details>
          )}
          <div className="btn-row">
            <button
              type="button"
              className="btn btn-ghost"
              onClick={() => {
                setImportText(buildStarterTemplateJSON(activePack));
                setImportError(null);
              }}
            >
              Prefill starter
            </button>
            <button
              type="button"
              className="btn"
              onClick={() => {
                setImportOpen(false);
                setImportError(null);
              }}
            >
              Cancel
            </button>
            <button
              type="button"
              className="btn btn-primary"
              data-theme-import-submit
              onClick={handleImportSubmit}
            >
              Apply theme
            </button>
          </div>
        </div>
      )}
    </div>
  );
}

const PREF_TOGGLES: {
  key: keyof Pick<
    WorkbenchPreferences,
    | "showTimestamps"
    | "showTokenUsage"
    | "autoExpandToolOutput"
    | "soundNotifications"
    | "reducedMotion"
  >;
  label: string;
  description: string;
}[] = [
  {
    key: "showTimestamps",
    label: "Show turn timestamps",
    description: "Display timestamps on completed turns in the thread transcript.",
  },
  {
    key: "showTokenUsage",
    label: "Show token usage badges",
    description: "Include input and output token counts in turn metadata.",
  },
  {
    key: "autoExpandToolOutput",
    label: "Auto-expand tool call output",
    description: "Open tool arguments and outputs automatically while reading a thread.",
  },
  {
    key: "soundNotifications",
    label: "Play sound on turn completion or approval hold",
    description: "Play a subtle audio chime when a turn finishes or pauses for approval.",
  },
  {
    key: "reducedMotion",
    label: "Reduce motion & animations",
    description: "Minimize transitions and animated indicators across the workspace.",
  },
];

export function PreferencesSection() {
  const [prefs, setPrefs] = useState<WorkbenchPreferences>(() => loadPreferences());

  useEffect(() => {
    return subscribePreferences(() => {
      setPrefs(loadPreferences());
    });
  }, []);

  const updatePref = <K extends keyof WorkbenchPreferences>(
    key: K,
    value: WorkbenchPreferences[K],
  ) => {
    const next: WorkbenchPreferences = { ...prefs, [key]: value };
    savePreferences(next);
    setPrefs(loadPreferences());
  };

  const handleReset = () => {
    resetPreferences();
    setPrefs(loadPreferences());
  };

  const densityOptions: { value: DensityMode; label: string }[] = [
    { value: "comfortable", label: "Comfortable" },
    { value: "compact", label: "Compact" },
  ];

  const fontScaleOptions: { value: FontScale; label: string }[] = [
    { value: "sm", label: "Small" },
    { value: "md", label: "Medium" },
    { value: "lg", label: "Large" },
  ];

  const sendKeyOptions: { value: SendKeyMode; label: string }[] = [
    { value: "enter", label: "Enter" },
    { value: "mod-enter", label: "Ctrl/⌘ + Enter" },
  ];

  return (
    <div className="card" data-preferences-section>
      <div className="view-sub">
        <div className="label">Workspace Preferences</div>
        <button
          type="button"
          className="btn btn-ghost"
          style={{ marginLeft: "auto" }}
          data-pref-reset
          onClick={handleReset}
        >
          Reset to defaults
        </button>
      </div>

      <div className="setting-row">
        <div>
          <div className="setting-name">UI Density</div>
          <div className="section-desc">Adjust spacing across lists, cards, and transcripts.</div>
        </div>
        <div className="segmented" role="radiogroup" aria-label="UI density">
          {densityOptions.map((opt) => (
            <button
              key={opt.value}
              type="button"
              role="radio"
              aria-checked={prefs.density === opt.value}
              className={"seg" + (prefs.density === opt.value ? " on" : "")}
              data-pref-density={opt.value}
              onClick={() => updatePref("density", opt.value)}
            >
              {opt.label}
            </button>
          ))}
        </div>
      </div>

      <div className="setting-row">
        <div>
          <div className="setting-name">Text Scale</div>
          <div className="section-desc">Scale prose and interface typography for readability.</div>
        </div>
        <div className="segmented" role="radiogroup" aria-label="Text scale">
          {fontScaleOptions.map((opt) => (
            <button
              key={opt.value}
              type="button"
              role="radio"
              aria-checked={prefs.fontScale === opt.value}
              className={"seg" + (prefs.fontScale === opt.value ? " on" : "")}
              data-pref-font-scale={opt.value}
              onClick={() => updatePref("fontScale", opt.value)}
            >
              {opt.label}
            </button>
          ))}
        </div>
      </div>

      <div className="setting-row">
        <div>
          <div className="setting-name">Composer Send Key</div>
          <div className="section-desc">Choose which key combination submits prompts.</div>
        </div>
        <div className="segmented" role="radiogroup" aria-label="Composer send key">
          {sendKeyOptions.map((opt) => (
            <button
              key={opt.value}
              type="button"
              role="radio"
              aria-checked={prefs.sendKey === opt.value}
              className={"seg" + (prefs.sendKey === opt.value ? " on" : "")}
              data-pref-send-key={opt.value}
              onClick={() => updatePref("sendKey", opt.value)}
            >
              {opt.label}
            </button>
          ))}
        </div>
      </div>

      <div className="pref-toggles">
        {PREF_TOGGLES.map((item) => {
          const checked = Boolean(prefs[item.key]);
          return (
            <div key={item.key} className="setting-row pref-toggle-row">
              <div>
                <div className="setting-name">{item.label}</div>
                <div className="section-desc">{item.description}</div>
              </div>
              <button
                type="button"
                role="switch"
                aria-checked={checked}
                aria-label={item.label}
                className={"pref-switch" + (checked ? " on" : "")}
                data-pref-toggle={item.key}
                onClick={() => updatePref(item.key, !checked)}
              >
                <span className="pref-switch-thumb" aria-hidden="true" />
              </button>
            </div>
          );
        })}
      </div>
    </div>
  );
}

export function ShortcutsSection() {
  const [prefs, setPrefs] = useState<WorkbenchPreferences>(() => loadPreferences());

  useEffect(() => {
    return subscribePreferences(() => {
      setPrefs(loadPreferences());
    });
  }, []);

  const isModEnter = prefs.sendKey === "mod-enter";

  const shortcuts: { keys: string; description: string }[] = [
    { keys: "Ctrl/⌘ + K", description: "Open command palette" },
    {
      keys: isModEnter ? "Ctrl/⌘ + Enter" : "Enter",
      description: "Send message in composer",
    },
    {
      keys: isModEnter ? "Enter" : "Shift + Enter",
      description: "Insert newline in composer",
    },
    { keys: "Esc", description: "Close dialogs or cancel inline rename" },
    { keys: "Click thread title", description: "Inline rename the active thread" },
    { keys: "#settings", description: "Jump directly to Settings" },
  ];

  return (
    <div className="card" data-shortcuts-section>
      <div className="view-sub">
        <div className="label">Keyboard Shortcuts</div>
      </div>
      <div className="section-desc">
        Navigation and composer bindings active in this workspace.
      </div>
      <div className="shortcuts-grid" role="table" aria-label="Keyboard shortcuts">
        {shortcuts.map((s) => (
          <div key={s.keys} className="shortcut-row" role="row">
            <div className="shortcut-keys" role="cell">
              <kbd className="kbd-chip">{s.keys}</kbd>
            </div>
            <div className="shortcut-desc" role="cell">
              {s.description}
            </div>
          </div>
        ))}
      </div>
    </div>
  );
}

// Harness Telemetry (7d): a read-only scorecard over GET /api/v1/metrics/harness.
// Live numbers from the durable store — turn outcomes, tool activity, subagent
// wake handoff latency, token accounting, and a per-model table. No controls
// beyond refresh; the server owns the window (default 7 days).
function HarnessTelemetrySection() {
  const [metrics, setMetrics] = useState<HarnessMetrics | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const abortRef = useRef<AbortController | null>(null);

  const refresh = useCallback(async () => {
    abortRef.current?.abort();
    const ctrl = new AbortController();
    abortRef.current = ctrl;
    setLoading(true);
    setError(null);
    try {
      const m = await api.getHarnessMetrics(7, { signal: ctrl.signal });
      if (!ctrl.signal.aborted) setMetrics(m);
    } catch (err) {
      if (!ctrl.signal.aborted && !isAbortError(err)) {
        setError(err instanceof Error ? err.message : "Failed to load metrics");
      }
    } finally {
      if (!ctrl.signal.aborted) setLoading(false);
    }
  }, []);

  useEffect(() => {
    void refresh();
    return () => abortRef.current?.abort();
  }, [refresh]);

  const fmtMs = (ms: number): string =>
    ms >= 1000 ? `${(ms / 1000).toFixed(1)}s` : `${Math.round(ms)}ms`;

  return (
    <div className="card" data-harness-telemetry-section>
      <div className="view-sub">
        <div className="label">Harness Telemetry ({metrics?.window_days ?? 7}d)</div>
        <button
          type="button"
          className="btn btn-ghost"
          style={{ marginLeft: "auto" }}
          data-telemetry-refresh
          disabled={loading}
          onClick={() => void refresh()}
        >
          {loading ? "Loading…" : "Refresh"}
        </button>
      </div>
      {error && <div className="section-desc" data-telemetry-error>{error}</div>}
      {!metrics && !error && <div className="section-desc">Loading scorecard…</div>}
      {metrics && (
        <>
          <div className="telemetry-grid" data-telemetry-grid>
            <div className="telemetry-stat">
              <div className="telemetry-value">{metrics.total_turns}</div>
              <div className="telemetry-label">Turns</div>
            </div>
            <div className="telemetry-stat">
              <div className="telemetry-value">{metrics.finished_turns}</div>
              <div className="telemetry-label">Finished</div>
            </div>
            <div className="telemetry-stat">
              <div className="telemetry-value">{metrics.abnormal_turns}</div>
              <div className="telemetry-label">Abnormal</div>
            </div>
            <div className="telemetry-stat">
              <div className="telemetry-value">{metrics.max_rounds_hits}</div>
              <div className="telemetry-label">Max-rounds hits</div>
            </div>
            <div className="telemetry-stat">
              <div className="telemetry-value">{metrics.total_tool_calls}</div>
              <div className="telemetry-label">Tool calls</div>
            </div>
            <div className="telemetry-stat">
              <div className="telemetry-value">{metrics.failed_tool_calls}</div>
              <div className="telemetry-label">Failed tools</div>
            </div>
            <div
              className="telemetry-stat"
              title="Ordinary non-zero shell exits (grep with no matches, failing TDD tests, linters mid-iteration) — tracked separately from real tool/schema errors."
            >
              <div className="telemetry-value">{metrics.non_zero_exec_exits ?? 0}</div>
              <div className="telemetry-label">Non-zero exits</div>
            </div>
            <div className="telemetry-stat">
              <div className="telemetry-value">{metrics.read_before_edit_errors}</div>
              <div className="telemetry-label">Read-before-edit errors</div>
            </div>
            <div className="telemetry-stat">
              <div className="telemetry-value">{metrics.subagent_wakes}</div>
              <div className="telemetry-label">Subagent wakes</div>
            </div>
            <div className="telemetry-stat">
              <div className="telemetry-value">{fmtMs(metrics.avg_wake_handoff_ms)}</div>
              <div className="telemetry-label">Avg wake handoff</div>
            </div>
            <div className="telemetry-stat">
              <div className="telemetry-value">{metrics.prompt_tokens.toLocaleString()}</div>
              <div className="telemetry-label">Prompt tokens</div>
            </div>
            <div className="telemetry-stat">
              <div className="telemetry-value">{metrics.completion_tokens.toLocaleString()}</div>
              <div className="telemetry-label">Completion tokens</div>
            </div>
          </div>
          <div className="telemetry-models" data-telemetry-models>
            <div className="telemetry-models-head">
              <span>Model</span>
              <span>Turns</span>
              <span>Avg tools/turn</span>
              <span>Failed</span>
              <span>Shell exits</span>
            </div>
            {metrics.by_model.length === 0 ? (
              <div className="section-desc">No model activity in this window.</div>
            ) : (
              metrics.by_model.map((row) => (
                <div key={row.model} className="telemetry-models-row">
                  <span className="telemetry-model-name">{row.model}</span>
                  <span>{row.turns}</span>
                  <span>{row.avg_tools_per_turn.toFixed(2)}</span>
                  <span>{row.failed_tools}</span>
                  <span>{row.non_zero_exec_exits ?? 0}</span>
                </div>
              ))
            )}
          </div>
        </>
      )}
    </div>
  );
}
