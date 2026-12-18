// UI Polish Wave 3A (Part 1): the shared composer keyboard contract.
// Pure-Node Vitest — no DOM, no React render: shouldSubmitOnKeyDown and
// composerSendHint are the one canonical contract all five composers
// (Projects, Chat, Design, Tomte Talk, Stage dock) share.

import { describe, expect, it } from "vitest";
import {
  composerSendHint,
  shouldSubmitOnKeyDown,
} from "./ComposerShell";
// Vite's ?raw suffix (enabled in vitest.config.ts via css: true) loads
// this module's own source as a string — no DOM and no jsdom needed to
// pin the B1 submit-safety wiring (peer review, PR #155).
import composerShellSource from "./ComposerShell.tsx?raw";

const enter = { key: "Enter" } as const;

describe("shouldSubmitOnKeyDown", () => {
  it("ignores every non-Enter key regardless of modifiers", () => {
    expect(shouldSubmitOnKeyDown({ key: "a" }, "enter")).toBe(false);
    expect(shouldSubmitOnKeyDown({ key: "ArrowDown" }, "enter")).toBe(false);
    expect(shouldSubmitOnKeyDown({ key: "Tab" }, "mod-enter")).toBe(false);
    // Even a Ctrl/Cmd+Enter that looks like submit is just another key
    // when it is not Enter.
    expect(shouldSubmitOnKeyDown({ key: "Enterx", ctrlKey: true }, "enter")).toBe(
      false,
    );
  });

  describe('sendKey "enter"', () => {
    it("submits a plain Shift-free Enter", () => {
      expect(shouldSubmitOnKeyDown(enter, "enter")).toBe(true);
    });

    it("submits Ctrl+Enter and Cmd+Enter (they never meant newline)", () => {
      expect(shouldSubmitOnKeyDown({ ...enter, ctrlKey: true }, "enter")).toBe(
        true,
      );
      expect(shouldSubmitOnKeyDown({ ...enter, metaKey: true }, "enter")).toBe(
        true,
      );
    });

    it("never submits Shift+Enter (newline)", () => {
      expect(shouldSubmitOnKeyDown({ ...enter, shiftKey: true }, "enter")).toBe(
        false,
      );
      // Shift wins even with Ctrl/Cmd held.
      expect(
        shouldSubmitOnKeyDown(
          { ...enter, shiftKey: true, ctrlKey: true },
          "enter",
        ),
      ).toBe(false);
    });

    it("never submits Alt+Enter (the mid-turn steer gesture)", () => {
      expect(shouldSubmitOnKeyDown({ ...enter, altKey: true }, "enter")).toBe(
        false,
      );
      expect(
        shouldSubmitOnKeyDown({ ...enter, altKey: true, ctrlKey: true }, "enter"),
      ).toBe(false);
    });

    it("never submits during IME composition", () => {
      expect(
        shouldSubmitOnKeyDown({ ...enter, isComposing: true }, "enter"),
      ).toBe(false);
      expect(
        shouldSubmitOnKeyDown(
          { ...enter, isComposing: true, ctrlKey: true },
          "enter",
        ),
      ).toBe(false);
    });
  });

  describe('sendKey "mod-enter"', () => {
    it("never submits a plain Enter (newline)", () => {
      expect(shouldSubmitOnKeyDown(enter, "mod-enter")).toBe(false);
    });

    it("submits only Ctrl+Enter or Cmd+Enter", () => {
      expect(
        shouldSubmitOnKeyDown({ ...enter, ctrlKey: true }, "mod-enter"),
      ).toBe(true);
      expect(
        shouldSubmitOnKeyDown({ ...enter, metaKey: true }, "mod-enter"),
      ).toBe(true);
    });

    it("never submits Shift+Enter, Alt+Enter, or IME Enter", () => {
      expect(
        shouldSubmitOnKeyDown({ ...enter, shiftKey: true }, "mod-enter"),
      ).toBe(false);
      expect(
        shouldSubmitOnKeyDown({ ...enter, altKey: true }, "mod-enter"),
      ).toBe(false);
      expect(
        shouldSubmitOnKeyDown({ ...enter, isComposing: true }, "mod-enter"),
      ).toBe(false);
    });

    it("still submits Shift-free Ctrl/Cmd+Enter", () => {
      expect(
        shouldSubmitOnKeyDown(
          { ...enter, ctrlKey: true, shiftKey: false, altKey: false },
          "mod-enter",
        ),
      ).toBe(true);
    });
  });
});

describe("composerSendHint", () => {
  it("describes the plain-Enter contract", () => {
    expect(composerSendHint("enter")).toBe(
      "Enter to send · Shift+Enter for a new line",
    );
  });

  it("describes the mod-Enter contract", () => {
    expect(composerSendHint("mod-enter")).toBe(
      "Ctrl/⌘+Enter to send · Enter for newline",
    );
  });

  it("is stable (pure function of sendKey)", () => {
    expect(composerSendHint("enter")).toBe(composerSendHint("enter"));
    expect(composerSendHint("mod-enter")).toBe(composerSendHint("mod-enter"));
  });
});

describe("B1 submit safety (peer review, PR #155)", () => {
  // A submit inside the shell's <form> without a preventDefault is an
  // implicit browser GET and reloads the whole SPA. The shell's fix is
  // source-level and deterministic: the <form> carries an onSubmit that
  // always preventDefaults BEFORE delegating to formProps?.onSubmit.
  // These assertions pin that wiring so no refactor can drop it.
  it("renders the form with the guarded onSubmit wrapper", () => {
    expect(composerShellSource).toContain(
      "<form className={shellClassName} {...formProps} onSubmit={onSubmit}>",
    );
  });

  it("the guarded wrapper preventDefaults before any adopter onSubmit", () => {
    const wrapper = composerShellSource.slice(
      composerShellSource.indexOf("const onSubmit ="),
      composerShellSource.indexOf("return ("),
    );
    const pd = wrapper.indexOf("ev.preventDefault()");
    const adopter = wrapper.indexOf("formProps?.onSubmit?.(ev)");
    expect(pd).toBeGreaterThanOrEqual(0);
    expect(adopter).toBeGreaterThanOrEqual(0);
    expect(pd).toBeLessThan(adopter);
  });
});
