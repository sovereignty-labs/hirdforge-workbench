// UI Polish Wave 3B: the Unified Top App Bar + the native-feeling phone
// Bottom Tab Bar. Mode switching lives here (not in the rail): the rail is
// pure context-list content again. Exactly one bar with [data-mode-tab]
// elements is ever in the DOM — each component gates itself on the phone
// media query via useSyncExternalStore, so Playwright locators stay
// unambiguous on both 1440x900 desktop and 390x844 phone.

import {
  useEffect,
  useRef,
  useState,
  useSyncExternalStore,
  type ReactNode,
  type RefObject,
} from "react";
import {
  ChatBubbleIcon,
  DockIcon,
  GearIcon,
  SparkIcon,
  TomteIcon,
} from "./appIcons";
import { FolderIcon, SearchIcon } from "./ui";
import { RAIL_DOCKS, type RailDock } from "./liveState";
import { WORKBENCH_MODES, type WorkbenchMode } from "./modes";
import "./appShell.css";

/** The phone breakpoint: <= 760px shows the bottom tab bar, not top tabs. */
const PHONE_QUERY = "(max-width: 760px)";

function subscribePhone(cb: () => void): () => void {
  if (
    typeof window === "undefined" ||
    typeof window.matchMedia !== "function"
  ) {
    return () => {};
  }
  const mq = window.matchMedia(PHONE_QUERY);
  mq.addEventListener("change", cb);
  return () => mq.removeEventListener("change", cb);
}

function getPhoneSnapshot(): boolean {
  if (
    typeof window === "undefined" ||
    typeof window.matchMedia !== "function"
  ) {
    return false;
  }
  return window.matchMedia(PHONE_QUERY).matches;
}

/** True on phone-width viewports; live-updates when the window resizes. */
export function useIsPhone(): boolean {
  return useSyncExternalStore(subscribePhone, getPhoneSnapshot, () => false);
}

// --- keyboard-open detection (pre-alpha phone declutter) --------------------
// On phones the fixed bottom tab bar eats 52px of the live viewport. While
// the soft keyboard is actually open it slides out and the app body drops
// its bottom clearance, giving the conversation that space back. Detection
// is visualViewport-based: the keyboard "opens" when the visual viewport
// shrinks more than KBD_OPEN_SHRINK_PX below window.innerHeight (the layout
// viewport stays constant), and closes again on resize/blur — no layout is
// touched when the keyboard is closed, so every static E2E assertion holds.

/** A shrink bigger than this (px) counts as the soft keyboard opening. */
export const KBD_OPEN_SHRINK_PX = 140;

const NON_TEXT_INPUT_TYPES = new Set([
  "button",
  "checkbox",
  "color",
  "file",
  "hidden",
  "image",
  "radio",
  "range",
  "reset",
  "submit",
]);

export interface FocusElementLike {
  tagName?: string;
  type?: string;
  isContentEditable?: boolean;
  readOnly?: boolean;
  disabled?: boolean;
}

/** True when focus rests in an editable control that summons a soft keyboard. */
export function isEditableFocusElement(
  el: FocusElementLike | null | undefined,
): boolean {
  if (!el) return false;
  if (el.isContentEditable === true) return true;
  const tag = (el.tagName ?? "").toUpperCase();
  if (tag === "TEXTAREA") return !el.readOnly && !el.disabled;
  if (tag === "INPUT") {
    const type = (el.type ?? "text").toLowerCase();
    return !NON_TEXT_INPUT_TYPES.has(type) && !el.readOnly && !el.disabled;
  }
  return false;
}

export interface PhoneKeyboardCheckOpts {
  scale?: number | null;
  editableFocused?: boolean;
}

/** Pure threshold predicate, exported for unit tests (no DOM). */
export function isPhoneKeyboardOpen(
  innerHeight: number,
  visualViewportHeight: number,
  opts: PhoneKeyboardCheckOpts = {},
): boolean {
  if (opts.editableFocused === false) return false;
  const rawScale = opts.scale ?? 1;
  const scale = Number.isFinite(rawScale) && rawScale > 0 ? rawScale : 1;
  const effectiveHeight = visualViewportHeight * scale;
  return innerHeight - effectiveHeight > KBD_OPEN_SHRINK_PX;
}

export interface KeyboardListenerTarget {
  addEventListener: (type: string, listener: (ev: Event) => void) => void;
  removeEventListener: (type: string, listener: (ev: Event) => void) => void;
}

export interface KeyboardWindowLike extends KeyboardListenerTarget {
  innerWidth?: number;
  innerHeight: number;
  visualViewport?:
    | (KeyboardListenerTarget & {
        height: number;
        scale?: number;
      })
    | null;
}

export interface KeyboardDocumentLike extends KeyboardListenerTarget {
  activeElement: FocusElementLike | null;
  body: { dataset: Record<string, string | undefined> };
}

/**
 * Lifecycle controller for `data-phone-kbd-open` on <body>.
 * Requires an editable element to have focus AND the scale-compensated
 * visualViewport height to shrink past KBD_OPEN_SHRINK_PX so pinch-zoom
 * never hides the bottom tab bar.
 */
export function attachPhoneKeyboardOpen(
  win: KeyboardWindowLike,
  doc: KeyboardDocumentLike,
): () => void {
  const vv = win.visualViewport;
  if (!vv) {
    delete doc.body.dataset.phoneKbdOpen;
    return () => {
      delete doc.body.dataset.phoneKbdOpen;
    };
  }
  let disposed = false;
  const sync = (focusOverride?: FocusElementLike | null): void => {
    if (disposed) return;
    if (typeof win.innerWidth === "number" && win.innerWidth > 760) {
      delete doc.body.dataset.phoneKbdOpen;
      return;
    }
    const active =
      focusOverride !== undefined ? focusOverride : doc.activeElement;
    const open = isPhoneKeyboardOpen(win.innerHeight, vv.height, {
      scale: vv.scale ?? 1,
      editableFocused: isEditableFocusElement(active),
    });
    if (open) {
      doc.body.dataset.phoneKbdOpen = "true";
    } else {
      delete doc.body.dataset.phoneKbdOpen;
    }
  };
  const onUpdate = (): void => sync();
  const onFocusOut = (ev: Event): void => {
    const related =
      "relatedTarget" in ev
        ? ((ev as { relatedTarget?: FocusElementLike | null }).relatedTarget ??
          null)
        : undefined;
    if (related !== undefined) {
      sync(related);
    } else {
      delete doc.body.dataset.phoneKbdOpen;
    }
    if (typeof queueMicrotask === "function") {
      queueMicrotask(() => sync());
    }
  };
  const onWindowBlur = (): void => {
    delete doc.body.dataset.phoneKbdOpen;
  };
  sync();
  vv.addEventListener("resize", onUpdate);
  win.addEventListener("resize", onUpdate);
  win.addEventListener("blur", onWindowBlur);
  doc.addEventListener("focusin", onUpdate);
  doc.addEventListener("focusout", onFocusOut);
  return () => {
    disposed = true;
    vv.removeEventListener("resize", onUpdate);
    win.removeEventListener("resize", onUpdate);
    win.removeEventListener("blur", onWindowBlur);
    doc.removeEventListener("focusin", onUpdate);
    doc.removeEventListener("focusout", onFocusOut);
    delete doc.body.dataset.phoneKbdOpen;
  };
}

/**
 * Stamps/removes `data-phone-kbd-open="true"` on <body> while the soft
 * keyboard is open on a phone viewport. appShell.css keys the tab-bar slide
 * and the .app-body clearance drop off that attribute, so the resting state
 * is byte-identical to the pre-existing layout.
 */
export function usePhoneKeyboardOpen(isPhone: boolean): void {
  useEffect(() => {
    if (
      !isPhone ||
      typeof window === "undefined" ||
      typeof document === "undefined"
    ) {
      if (typeof document !== "undefined") {
        delete document.body.dataset.phoneKbdOpen;
      }
      return;
    }
    return attachPhoneKeyboardOpen(window, document);
  }, [isPhone]);
}

// The shortcut modifier as the platform names it (same convention as App).
const MOD_K_LABEL =
  typeof navigator !== "undefined" && /Mac|iPhone|iPad/.test(navigator.platform)
    ? "\u2318K"
    : "Ctrl+K";

function MenuGlyph() {
  return (
    <svg viewBox="0 0 16 16" width="16" height="16" aria-hidden="true">
      <path
        d="M2.5 4.5h11M2.5 8h11M2.5 11.5h11"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.4"
        strokeLinecap="round"
      />
    </svg>
  );
}

function UserGlyph() {
  return (
    <svg viewBox="0 0 16 16" width="13" height="13" aria-hidden="true">
      <circle
        cx="8"
        cy="5.2"
        r="2.6"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.4"
      />
      <path
        d="M3 13.5c.6-2.4 2.5-3.6 5-3.6s4.4 1.2 5 3.6"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.4"
        strokeLinecap="round"
      />
    </svg>
  );
}

export function profileInitials(username?: string | null): string {
  const clean = (username ?? "").trim();
  if (!clean) return "";
  const parts = clean.split(/[\s._-]+/).filter(Boolean);
  if (parts.length >= 2) {
    return `${parts[0][0]}${parts[1][0]}`.toUpperCase();
  }
  return clean[0].toUpperCase();
}

export function formatAuthModeLabel(authMode?: string | null): string | null {
  switch (authMode) {
    case "multi_user":
      return "multi-user";
    case "oidc":
      return "SSO";
    case "token":
      return "token";
    case "loopback":
      return "local";
    default:
      return authMode || null;
  }
}

const MODE_ICONS: Record<WorkbenchMode, ReactNode> = {
  projects: <FolderIcon />,
  chat: <ChatBubbleIcon />,
  design: <SparkIcon />,
  tomte: <TomteIcon />,
};

export interface AppTopBarProps {
  mode: WorkbenchMode;
  onModeChange: (mode: WorkbenchMode) => void;
  /** Phone only: closes the rail drawer alongside a mode switch. */
  onModeChangePhone?: () => void;
  /** Tomtes awaiting the operator — warms the Tomtes tab dot. */
  tomteNeedsCount: number;
  /** Tier 1 update checker: an update is available (subtle chip). */
  updateAvailable?: boolean;
  /** Update chip: jump to the Settings → Updates tab. */
  onUpdateChipClick?: () => void;
  railDock: RailDock;
  dockOpen: boolean;
  dockWrapRef: RefObject<HTMLDivElement | null>;
  onToggleDock: () => void;
  onDockChange: (dock: RailDock) => void;
  onOpenPalette: () => void;
  /** Phone: open the rail drawer. Desktop: collapse/expand the rail. */
  onToggleRail: () => void;
  railCollapsed: boolean;
  /** Non-loopback authenticated session: shows the compact top-right profile dot. */
  accountSignedIn?: boolean;
  accountAuthMode?: string;
  profileUser?: { username?: string; role?: string } | null;
  initialProfileMenuOpen?: boolean;
  onProfileMenuOpen?: () => void;
  onOpenAccountSettings?: () => void;
  onOpenPhonePairing?: () => void;
  onSignOut?: () => void | Promise<void>;
}

/**
 * The unified top app bar (~44px, full width above rail + workspace).
 * Desktop: brand, the 4 mode tabs, palette pill, activity toggle, rail
 * dock picker, and Settings as first-class peers. Phone: a lean bar —
 * rail drawer trigger, the active mode title, palette, activity, Settings.
 */
export function AppTopBar({
  mode,
  onModeChange,
  onModeChangePhone,
  tomteNeedsCount,
  updateAvailable = false,
  onUpdateChipClick,
  railDock,
  dockOpen,
  dockWrapRef,
  onToggleDock,
  onDockChange,
  onOpenPalette,
  onToggleRail,
  railCollapsed,
  accountSignedIn = false,
  accountAuthMode,
  profileUser = null,
  initialProfileMenuOpen = false,
  onProfileMenuOpen,
  onOpenAccountSettings,
  onOpenPhonePairing,
  onSignOut,
}: AppTopBarProps) {
  const isPhone = useIsPhone();
  // Pre-alpha phone declutter: slides the bottom tab bar out (and drops the
  // .app-body clearance) ONLY while the soft keyboard is actually open.
  usePhoneKeyboardOpen(isPhone);
  const active = WORKBENCH_MODES.find((m) => m.id === mode);
  const [profileOpen, setProfileOpen] = useState(initialProfileMenuOpen);
  const [signOutBusy, setSignOutBusy] = useState(false);
  const profileWrapRef = useRef<HTMLDivElement | null>(null);

  useEffect(() => {
    if (!accountSignedIn) {
      setProfileOpen(false);
    }
  }, [accountSignedIn]);

  useEffect(() => {
    if (!profileOpen) return;
    const onMouseDown = (ev: MouseEvent): void => {
      const wrap = profileWrapRef.current;
      if (wrap && ev.target instanceof Node && !wrap.contains(ev.target)) {
        setProfileOpen(false);
      }
    };
    const onKeyDown = (ev: KeyboardEvent): void => {
      if (ev.key === "Escape") {
        setProfileOpen(false);
      }
    };
    document.addEventListener("mousedown", onMouseDown);
    document.addEventListener("keydown", onKeyDown);
    return () => {
      document.removeEventListener("mousedown", onMouseDown);
      document.removeEventListener("keydown", onKeyDown);
    };
  }, [profileOpen]);

  const initials = profileInitials(profileUser?.username);
  const modeChip =
    profileUser?.role?.trim() || formatAuthModeLabel(accountAuthMode);
  const userLabel =
    profileUser?.username?.trim() ||
    (accountAuthMode ? "Signed in" : "Account");

  const handleToggleProfile = (): void => {
    setProfileOpen((prev) => {
      const next = !prev;
      if (next) {
        onProfileMenuOpen?.();
      }
      return next;
    });
  };

  const handleAccountClick = (): void => {
    setProfileOpen(false);
    if (onOpenAccountSettings) {
      onOpenAccountSettings();
    } else if (typeof window !== "undefined") {
      window.location.hash = "#settings/account";
    }
  };

  const handlePhonePairingClick = (): void => {
    setProfileOpen(false);
    if (onOpenPhonePairing) {
      onOpenPhonePairing();
    } else if (typeof window !== "undefined") {
      // Wave 3.9 (Track D1): Phone Pairing lives in Account & Security.
      window.location.hash = "#settings/account";
    }
  };

  const handleSignOutClick = async (): Promise<void> => {
    if (signOutBusy) return;
    setSignOutBusy(true);
    try {
      await onSignOut?.();
    } finally {
      setSignOutBusy(false);
      setProfileOpen(false);
    }
  };

  return (
    <header className="app-top-bar" data-app-top-bar>
      <div className="app-top-group app-top-left">
        <button
          type="button"
          className="icon-btn app-top-rail-toggle"
          data-rail-toggle
          aria-label={isPhone ? "open projects rail" : "toggle rail"}
          aria-pressed={!isPhone && railCollapsed}
          title={isPhone ? "open projects rail" : "toggle rail"}
          onClick={onToggleRail}
        >
          <MenuGlyph />
        </button>
        <span className="app-top-brand">
          <span className="app-top-mark" aria-hidden>
            &#9670;
          </span>
          <span className="app-top-brand-name">Workbench</span>
        </span>
        {updateAvailable && (
          <button
            type="button"
            className="app-update-chip"
            data-update-chip
            title="Update available — open Settings → Updates"
            aria-label="Update available — open Settings, Updates"
            onClick={() => {
              if (onUpdateChipClick) onUpdateChipClick();
              else window.location.hash = "#settings/updates";
            }}
          >
            <span className="app-update-chip-dot" aria-hidden />
            Update available
          </button>
        )}
        {isPhone ? (
          <span className="app-top-phone-title" data-app-phone-title>
            {active?.label ?? "Workbench"}
          </span>
        ) : (
          <div
            className="mode-switcher app-top-tabs"
            data-mode-switcher
            role="tablist"
            aria-label="Workbench modes"
          >
            {WORKBENCH_MODES.map((m) => {
              const isActive = mode === m.id;
              return (
                <button
                  key={m.id}
                  type="button"
                  role="tab"
                  className={"app-mode-tab" + (isActive ? " active" : "")}
                  data-mode-tab={m.id}
                  aria-selected={isActive}
                  aria-current={isActive ? "page" : undefined}
                  title={`${m.label} (${m.shortcut})`}
                  onClick={() => {
                    // Closing the rail drawer with the mode switch keeps
                    // the bar's targets free of the drawer backdrop.
                    onModeChangePhone?.();
                    onModeChange(m.id);
                  }}
                >
                  <span className="app-mode-tab-icon">{MODE_ICONS[m.id]}</span>
                  <span>{m.label}</span>
                  {m.id === "tomte" && tomteNeedsCount > 0 && (
                    <span
                      className="mode-tab-dot"
                      data-tomte-needs-dot
                      aria-label={`${tomteNeedsCount} awaiting you`}
                    />
                  )}
                </button>
              );
            })}
          </div>
        )}
      </div>

      <div className="app-top-group app-top-right">
        <button
          type="button"
          className="app-palette-pill"
          data-open-palette
          aria-label={`command bar (${MOD_K_LABEL})`}
          title={`command bar (${MOD_K_LABEL})`}
          onClick={onOpenPalette}
        >
          <SearchIcon />
          <span className="app-palette-pill-label">Search</span>
          <kbd className="app-palette-pill-kbd">{MOD_K_LABEL}</kbd>
        </button>
        <div className="rail-dock-wrap" ref={dockWrapRef}>
          <button
            type="button"
            className="icon-btn"
            data-rail-dock-toggle
            aria-label="rail dock position"
            aria-expanded={dockOpen}
            title={`Rail position (${railDock})`}
            onClick={onToggleDock}
          >
            <DockIcon />
          </button>
          {dockOpen && (
            <div
              className="rail-dock-pop app-top-dock-pop"
              role="dialog"
              aria-label="Dock position"
            >
              <span className="rail-dock-label">Rail position</span>
              <select
                className="rail-dock-select"
                data-rail-dock-select
                value={railDock}
                aria-label="rail dock"
                onChange={(e) => onDockChange(e.target.value as RailDock)}
              >
                {RAIL_DOCKS.map((d) => (
                  <option key={d} value={d}>
                    {d}
                  </option>
                ))}
              </select>
            </div>
          )}
        </div>
        <a
          className="icon-btn"
          href="#settings"
          data-open-settings
          aria-label="settings"
          title="settings"
        >
          <GearIcon />
        </a>
        {accountSignedIn && (
          <div className="profile-menu-wrap" ref={profileWrapRef}>
            <button
              type="button"
              className="profile-dot-btn"
              data-profile-menu-btn
              aria-label="Account menu"
              aria-haspopup="menu"
              aria-expanded={profileOpen}
              title={
                profileUser?.username?.trim()
                  ? `${profileUser.username.trim()} · Account`
                  : "Account"
              }
              onClick={handleToggleProfile}
            >
              {initials ? initials : <UserGlyph />}
            </button>
            {profileOpen && (
              <div
                className="profile-menu-pop"
                role="menu"
                aria-label="Account menu"
                data-profile-menu-popover
              >
                <div className="profile-menu-head">
                  <span className="profile-menu-user" data-profile-menu-user>
                    {userLabel}
                  </span>
                  {modeChip && (
                    <span className="profile-menu-chip" data-profile-menu-chip>
                      {modeChip}
                    </span>
                  )}
                </div>
                <div className="profile-menu-sep" role="separator" />
                <button
                  type="button"
                  role="menuitem"
                  className="profile-menu-item"
                  data-profile-account-btn
                  onClick={handleAccountClick}
                >
                  Account &amp; Security
                </button>
                <button
                  type="button"
                  role="menuitem"
                  className="profile-menu-item"
                  data-profile-phone-pairing-btn
                  onClick={handlePhonePairingClick}
                >
                  Phone Pairing
                </button>
                <div className="profile-menu-sep" role="separator" />
                <button
                  type="button"
                  role="menuitem"
                  className="profile-menu-item profile-menu-item-danger"
                  data-profile-sign-out-btn
                  disabled={signOutBusy}
                  onClick={() => void handleSignOutClick()}
                >
                  {signOutBusy ? "Signing out…" : "Sign out"}
                </button>
              </div>
            )}
          </div>
        )}
      </div>
    </header>
  );
}

export interface MobileBottomTabsProps {
  mode: WorkbenchMode;
  onModeChange: (mode: WorkbenchMode) => void;
  /** Closes the rail drawer alongside a mode switch. */
  onModeChangePhone?: () => void;
  /** Tomtes awaiting the operator — warms the Tomtes tab dot. */
  tomteNeedsCount: number;
}

/**
 * The phone-only bottom tab bar (52px + safe-area inset), pinned at the
 * bottom of the 100dvh viewport under the unified top bar. Renders nothing
 * on desktop and nothing outside phone widths, so [data-mode-tab] never
 * duplicates in the DOM.
 */
export function MobileBottomTabs({
  mode,
  onModeChange,
  onModeChangePhone,
  tomteNeedsCount,
}: MobileBottomTabsProps) {
  const isPhone = useIsPhone();
  if (!isPhone) return null;

  return (
    <nav
      className="mobile-bottom-tabs"
      data-mobile-bottom-tabs
      role="tablist"
      aria-label="Workbench modes"
    >
      {WORKBENCH_MODES.map((m) => {
        const isActive = mode === m.id;
        return (
          <button
            key={m.id}
            type="button"
            role="tab"
            className={"app-mtab" + (isActive ? " active" : "")}
            data-mode-tab={m.id}
            aria-selected={isActive}
            aria-current={isActive ? "page" : undefined}
            onClick={() => {
              // The drawer backdrop overlays the tab bar; closing the
              // drawer first keeps every tap landing on its target.
              onModeChangePhone?.();
              onModeChange(m.id);
            }}
          >
            <span className="app-mtab-icon">{MODE_ICONS[m.id]}</span>
            <span className="app-mtab-label">{m.label}</span>
            {m.id === "tomte" && tomteNeedsCount > 0 && (
              <span
                className="mode-tab-dot"
                data-tomte-needs-dot
                aria-label={`${tomteNeedsCount} awaiting you`}
              />
            )}
          </button>
        );
      })}
    </nav>
  );
}
