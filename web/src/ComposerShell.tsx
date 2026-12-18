// UI Polish Wave 3A (Part 1): the shared composer primitive.
//
// One shell, five composers. Projects (Composer.tsx), Chat
// (ChatWorkspace.tsx), Design (DesignStudio.tsx), the Single-Tomte Talk
// tab, and the Tomtes Stage dock all drift in padding, radius, 2-line
// sizing, send-key behavior, voice alignment, and mobile layout because
// each hand-rolls its own box. ComposerShell is the box they all render
// through:
//
//   <ComposerShell
//     formClassName="chat-composer"      // existing class hooks + data-* survive
//     topBanner={<QueuedNotes />}        // banners above the field
//     overlay={slashMenu}                // anchored popover (slash commands)
//     leading={<AttachButton />}         // actions before the hint
//     textarea={<textarea … />}          // the caller keeps its own ref/props
//     selectors={<ThreadBar />}          // model / effort / access words
//     voice={<VoiceControls compact />} // aligned voice slot
//     actions={<SendQueueStop />}        // send / queue / stop buttons
//     hint={composerSendHint(sendKey)}   // the shared keyboard contract
//   />
//
// The keyboard contract lives here too: shouldSubmitOnKeyDown +
// composerSendHint are pure functions, so every composer promises the
// same Enter / Ctrl-Cmd+Enter / Shift+Enter / IME behavior and the same
// hint text. Vitest covers them in plain Node (no DOM).
//
// CSS lives in composerShell.css and is imported by this module: it is
// scoped to .composer-shell*, carries ZERO hardcoded colors (var() and
// color-mix() only), and never uses [data-theme=...] selectors (Vite
// bundles component CSS before theme.css — that order breaks
// frontend-tests/conformance.js).

import { useState, type FormHTMLAttributes, type ReactNode, type SubmitEvent } from "react";
import { SlidersIcon } from "./appIcons";

/** Key state a keydown handler exposes — React or native, both fit. */
export interface ComposerKeyState {
  key: string;
  shiftKey?: boolean;
  altKey?: boolean;
  ctrlKey?: boolean;
  metaKey?: boolean;
  /** True mid-IME composition: Enter confirms the composition, never sends. */
  isComposing?: boolean;
}

/** The user's send-key preference (preferences.ts). */
export type ComposerSendKey = "enter" | "mod-enter";

/**
 * The one canonical keyboard contract for all five composers.
 *
 * Returns true when the keydown must submit the form:
 * - IME composition swallows every Enter (isComposing → false).
 * - "mod-enter": only Ctrl/Cmd+Enter submits; plain Enter is a newline.
 * - "enter": Shift-free Enter submits; Shift+Enter is a newline.
 * - Shift+Enter, Ctrl/Cmd alone, and Alt-modified Enter never submit
 *   (Alt/Ctrl/Cmd+Enter stays the mid-turn steer gesture; the caller's
 *   running-turn logic owns that path via resolveEnterAction).
 */
export function shouldSubmitOnKeyDown(
  ev: ComposerKeyState,
  sendKey: ComposerSendKey,
): boolean {
  if (ev.key !== "Enter") return false;
  if (ev.isComposing === true) return false;
  if (ev.shiftKey) return false;
  if (ev.altKey) return false;
  if (sendKey === "mod-enter") return Boolean(ev.ctrlKey || ev.metaKey);
  return true;
}

/**
 * The hint shown beside the actions, synced to the send-key preference.
 * One string for every composer so the promise never drifts.
 */
export function composerSendHint(sendKey: ComposerSendKey): string {
  return sendKey === "mod-enter"
    ? "Ctrl/⌘+Enter to send · Enter for newline"
    : "Enter to send · Shift+Enter for a new line";
}

export interface ComposerShellProps {
  /** Extra nodes rendered inside the form, after the bar: hidden file
   * inputs, the resize grip, the drop hint. */
  children?: ReactNode;
  /** "default": Projects/Chat/Design/Tomte Talk. "compact": tight Stage tiles. */
  variant?: "default" | "compact";
  /** Class hook for the <form> (e.g. the caller's existing composer class). */
  formClassName?: string;
  /** Extra <form> props: onSubmit, drag/drop handlers, data-* attributes. */
  formProps?: FormHTMLAttributes<HTMLFormElement>;
  /** Above the field: queued prompts, attachment chips, status banners. */
  topBanner?: ReactNode;
  /** Anchored popover: slash-command menu or similar (position: absolute). */
  overlay?: ReactNode;
  /** Leading actions before the hint: attach button and friends. */
  leading?: ReactNode;
  /** The textarea itself — the caller keeps ref, rows, auto-grow, events. */
  textarea: ReactNode;
  /** Model / effort / access / persona selectors (the words row). */
  selectors?: ReactNode;
  /** Collapse the selectors behind a toggle on phones (max transcript room). */
  collapsibleSelectorsOnMobile?: boolean;
  /** Label for the mobile selectors toggle (no emoji, plain words). */
  selectorsToggleLabel?: string;
  /** The aligned <VoiceControls /> slot. */
  voice?: ReactNode;
  /** Send / Queue / Stop buttons. */
  actions?: ReactNode;
  /** Dynamic keyboard hint, usually composerSendHint(sendKey). */
  hint?: ReactNode;
}

/**
 * The shared composer box. Pure layout: no state, no effects, no
 * keyboard handling of its own — the caller's textarea and buttons keep
 * their exact behavior; the shell only guarantees the geometry (one box,
 * one radius, one 2-line floor, aligned voice slot, phone layout).
 */
export function ComposerShell({
  children,
  variant = "default",
  formClassName,
  formProps,
  topBanner,
  overlay,
  leading,
  textarea,
  selectors,
  collapsibleSelectorsOnMobile = false,
  selectorsToggleLabel = "options",
  voice,
  actions,
  hint,
}: ComposerShellProps) {
  const shellClassName =
    "composer-shell" +
    (variant === "compact" ? " composer-shell-compact" : "") +
    (formClassName !== undefined && formClassName !== ""
      ? ` ${formClassName}`
      : "");
  const [selectorsOpen, setSelectorsOpen] = useState(false);
  const showSelectors =
    selectors !== undefined &&
    selectors !== null &&
    (!collapsibleSelectorsOnMobile || selectorsOpen);
  // B1 (peer review, PR #155): a submit inside this <form> without a
  // preventDefault is an implicit browser GET that reloads the whole SPA.
  // The shell owns the submit event: preventDefault ALWAYS happens here,
  // before the adopter's own onSubmit (if any) runs. That makes every
  // composer immune to accidental page reloads, now and after Part 2.
  const onSubmit = (ev: SubmitEvent<HTMLFormElement>) => {
    ev.preventDefault();
    formProps?.onSubmit?.(ev);
  };
  return (
    <form className={shellClassName} {...formProps} onSubmit={onSubmit}>
      {showSelectors ? (
        <div
          className="composer-shell-selectors"
          data-composer-shell-selectors
        >
          {selectors}
        </div>
      ) : null}
      {topBanner !== undefined && topBanner !== null ? (
        <div className="composer-shell-banner" data-composer-shell-banner>
          {topBanner}
        </div>
      ) : null}
      <div className="composer-shell-input">
        {overlay !== undefined && overlay !== null ? overlay : null}
        {textarea}
      </div>
      <div className="composer-shell-bar">
        {collapsibleSelectorsOnMobile &&
        selectors !== undefined &&
        selectors !== null ? (
          <button
            type="button"
            className={
              "icon-btn composer-shell-selectors-toggle" +
              (selectorsOpen ? " active" : "")
            }
            data-composer-selectors-toggle
            aria-expanded={selectorsOpen}
            aria-label={selectorsToggleLabel}
            title={selectorsToggleLabel}
            onClick={() => setSelectorsOpen((o) => !o)}
          >
            <SlidersIcon />
          </button>
        ) : null}
        {leading !== undefined && leading !== null ? leading : null}
        {voice !== undefined && voice !== null ? voice : null}
        {hint !== undefined && hint !== null ? (
          <span className="composer-shell-hint">{hint}</span>
        ) : null}
        {actions !== undefined && actions !== null ? (
          <span className="composer-shell-actions">{actions}</span>
        ) : null}
      </div>
      {children}
    </form>
  );
}
