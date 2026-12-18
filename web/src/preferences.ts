export type DensityMode = "comfortable" | "compact";
export type FontScale = "sm" | "md" | "lg";
export type SendKeyMode = "enter" | "mod-enter";

export interface WorkbenchPreferences {
  density: DensityMode;
  fontScale: FontScale;
  sendKey: SendKeyMode;
  showTimestamps: boolean;
  showTokenUsage: boolean;
  autoExpandToolOutput: boolean;
  soundNotifications: boolean;
  reducedMotion: boolean;
}

export const DEFAULT_PREFERENCES: WorkbenchPreferences = {
  density: "comfortable",
  fontScale: "md",
  sendKey: "enter",
  showTimestamps: true,
  showTokenUsage: true,
  autoExpandToolOutput: false,
  soundNotifications: false,
  reducedMotion: false,
};

const PREFS_KEY = "wb.prefs";

const prefSubscribers = new Set<(prefs: WorkbenchPreferences) => void>();

function notifyPrefSubscribers(prefs: WorkbenchPreferences): void {
  for (const cb of prefSubscribers) {
    try {
      cb(prefs);
    } catch {
      // ignore subscriber errors
    }
  }
}

function sanitizePreferences(raw: unknown): WorkbenchPreferences {
  if (typeof raw !== "object" || raw === null || Array.isArray(raw)) {
    return { ...DEFAULT_PREFERENCES };
  }
  const obj = raw as Record<string, unknown>;
  return {
    density:
      obj.density === "comfortable" || obj.density === "compact"
        ? obj.density
        : DEFAULT_PREFERENCES.density,
    fontScale:
      obj.fontScale === "sm" || obj.fontScale === "md" || obj.fontScale === "lg"
        ? obj.fontScale
        : DEFAULT_PREFERENCES.fontScale,
    sendKey:
      obj.sendKey === "enter" || obj.sendKey === "mod-enter"
        ? obj.sendKey
        : DEFAULT_PREFERENCES.sendKey,
    showTimestamps:
      typeof obj.showTimestamps === "boolean"
        ? obj.showTimestamps
        : DEFAULT_PREFERENCES.showTimestamps,
    showTokenUsage:
      typeof obj.showTokenUsage === "boolean"
        ? obj.showTokenUsage
        : DEFAULT_PREFERENCES.showTokenUsage,
    autoExpandToolOutput:
      typeof obj.autoExpandToolOutput === "boolean"
        ? obj.autoExpandToolOutput
        : DEFAULT_PREFERENCES.autoExpandToolOutput,
    soundNotifications:
      typeof obj.soundNotifications === "boolean"
        ? obj.soundNotifications
        : DEFAULT_PREFERENCES.soundNotifications,
    reducedMotion:
      typeof obj.reducedMotion === "boolean"
        ? obj.reducedMotion
        : DEFAULT_PREFERENCES.reducedMotion,
  };
}

export function loadPreferences(): WorkbenchPreferences {
  try {
    const raw = localStorage.getItem(PREFS_KEY);
    if (!raw) return { ...DEFAULT_PREFERENCES };
    return sanitizePreferences(JSON.parse(raw));
  } catch {
    return { ...DEFAULT_PREFERENCES };
  }
}

export function applyPreferences(prefs: WorkbenchPreferences): void {
  if (typeof document === "undefined") return;
  const root = document.documentElement;

  if (prefs.density === DEFAULT_PREFERENCES.density) {
    delete root.dataset.density;
  } else {
    root.dataset.density = prefs.density;
  }

  if (prefs.fontScale === DEFAULT_PREFERENCES.fontScale) {
    delete root.dataset.fontScale;
  } else {
    root.dataset.fontScale = prefs.fontScale;
  }

  if (prefs.reducedMotion === DEFAULT_PREFERENCES.reducedMotion) {
    delete root.dataset.reducedMotion;
  } else {
    root.dataset.reducedMotion = "true";
  }
}

export function savePreferences(
  patch: Partial<WorkbenchPreferences>,
): WorkbenchPreferences {
  const current = loadPreferences();
  const next = sanitizePreferences({ ...current, ...patch });
  try {
    localStorage.setItem(PREFS_KEY, JSON.stringify(next));
  } catch {
    // storage unavailable — still apply for this session
  }
  applyPreferences(next);
  notifyPrefSubscribers(next);
  return next;
}

export function resetPreferences(): WorkbenchPreferences {
  try {
    localStorage.removeItem(PREFS_KEY);
  } catch {
    // storage unavailable
  }
  const next = { ...DEFAULT_PREFERENCES };
  applyPreferences(next);
  notifyPrefSubscribers(next);
  return next;
}

export function subscribePreferences(
  cb: (prefs: WorkbenchPreferences) => void,
): () => void {
  prefSubscribers.add(cb);
  return () => {
    prefSubscribers.delete(cb);
  };
}
