// Persistent composer drafts (Stage F): the prompt text survives thread,
// chat, and mode switches. Keyed per conversation with a versioned prefix;
// SSR-safe and storage-safe — every entry point no-ops when localStorage is
// unavailable or throws (privacy mode, quota, sandboxed frames).
//
// The rules:
//   - saveDraft on every keystroke (cheap; localStorage is synchronous but
//     small strings at typing speed never jank),
//   - loadDraft when switching threads/chats/modes to hydrate the input,
//   - clearDraft ONLY on a successful submit or when the user deletes all
//     text. Clicking away NEVER clears.

const DRAFT_PREFIX = "wb.draft.v1.";

function storage(): Storage | null {
  try {
    if (typeof localStorage === "undefined" || localStorage === null) return null;
    // Touching a property is the cheapest availability probe; some browsers
    // throw on access itself (sandboxed frames, disabled storage).
    void localStorage.length;
    return localStorage;
  } catch {
    return null;
  }
}

/** Read a draft. Returns "" when there is none or storage is unavailable. */
export function loadDraft(key: string): string {
  const s = storage();
  if (s === null) return "";
  try {
    return s.getItem(DRAFT_PREFIX + key) ?? "";
  } catch {
    return "";
  }
}

/**
 * Persist a draft. An empty value removes the key (the draft is gone, not
 * stored as ""); any storage failure no-ops silently.
 */
export function saveDraft(key: string, value: string): void {
  const s = storage();
  if (s === null) return;
  try {
    if (value === "") {
      s.removeItem(DRAFT_PREFIX + key);
      return;
    }
    s.setItem(DRAFT_PREFIX + key, value);
  } catch {
    // Quota or disabled storage: the draft is simply not persisted.
  }
}

/** Delete one draft (successful submit or explicit clear). */
export function clearDraft(key: string): void {
  const s = storage();
  if (s === null) return;
  try {
    s.removeItem(DRAFT_PREFIX + key);
  } catch {
    // Nothing to do; the draft is already gone or storage is unusable.
  }
}

// Test hook: the prefix the keys land under (kept private otherwise).
export const DRAFT_KEY_PREFIX = DRAFT_PREFIX;