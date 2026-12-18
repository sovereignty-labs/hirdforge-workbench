import { describe, expect, it } from "vitest";
import APP_TSX from "./App.tsx?raw";
import COMPOSER_TSX from "./Composer.tsx?raw";
import CHAT_TSX from "./ChatWorkspace.tsx?raw";
import OPERATOR_PANELS_TSX from "./OperatorPanels.tsx?raw";
import STYLES_CSS from "./styles.css?raw";
import DRAFT_STORAGE from "./draftStorage.ts?raw";
import PR_ACTIONS from "./prActions.ts?raw";
import TURN_TSX from "./TranscriptTurn.tsx?raw";

// String-presence guards (the audit §8 pattern): the wired-up behaviours
// must exist in the components, not only in the pure helpers.

describe("Composer: Enter queues while running, Alt+Enter steers", () => {
  it("Composer resolves Enter through the shared sendMode helper", () => {
    expect(COMPOSER_TSX).toContain('from "./sendMode"');
    expect(COMPOSER_TSX).toContain("resolveEnterAction");
  });
  it("Composer's plain running action queues, with an explicit steer button", () => {
    expect(COMPOSER_TSX).toContain('send("queue")');
    expect(COMPOSER_TSX).toContain('send("steer")');
    expect(COMPOSER_TSX).toContain("data-steer-btn");
    expect(COMPOSER_TSX).toContain("data-queue-btn");
  });
  it("the running hint tells the operator the new keys", () => {
    expect(COMPOSER_TSX).toContain("Enter to queue");
    expect(COMPOSER_TSX).toContain("Alt+Enter to steer");
  });
});

describe("ChatWorkspace: same send semantics", () => {
  it("uses the shared sendMode helper", () => {
    expect(CHAT_TSX).toContain('from "./sendMode"');
    expect(CHAT_TSX).toContain("resolveEnterAction");
  });
  it("keeps an explicit steer action next to queue", () => {
    expect(CHAT_TSX).toContain("data-chat-steer");
    expect(CHAT_TSX).toContain("data-chat-queue");
    expect(CHAT_TSX).toContain("Enter to queue");
  });
});

describe("Draft persistence wiring", () => {
  it("App imports the draft helpers and keys them per thread", () => {
    expect(APP_TSX).toContain('from "./draftStorage"');
    expect(APP_TSX).toContain("project:${");
    // App.tsx clears the stored draft on send; hydration/saving lives in
    // the Composer (project:${threadId}) which owns the input field.
    expect(APP_TSX).toContain("clearDraft");
    expect(COMPOSER_TSX).toContain("loadDraft(draftKey)");
    expect(COMPOSER_TSX).toContain("saveDraft(draftKey");
  });
  it("ChatWorkspace hydrates and persists chat drafts", () => {
    expect(CHAT_TSX).toContain('from "./draftStorage"');
    expect(CHAT_TSX).toContain("chat:${");
    expect(CHAT_TSX).toContain("loadDraft");
    expect(CHAT_TSX).toContain("clearDraft");
  });
  it("the storage helper is prefix-versioned and SSR-safe", () => {
    expect(DRAFT_STORAGE).toContain("wb.draft.v1.");
    expect(DRAFT_STORAGE).toContain("typeof localStorage");
  });
});

describe("Chronological steer rendering", () => {
  it("App uses the pure segmentation helpers", () => {
    expect(APP_TSX).toContain('from "./composerUx"');
    // P1-10b: the chronological turn rows moved into TranscriptTurn.tsx.
    expect(TURN_TSX).toContain('from "./composerUx"');
    expect(TURN_TSX).toContain("partitionTurnMessages");
  });
  it("steered user messages get a badge in the durable transcript", () => {
    expect(TURN_TSX).toContain("data-msg-steered");
  });
});

describe("PR inline actions", () => {
  it("App wires the action state machine and endpoint builder", () => {
    expect(APP_TSX).toContain('from "./prActions"');
    expect(APP_TSX).toContain("prActionPath");
    expect(APP_TSX).toContain("armOrExecute");
  });
  it("the unified chip bar owns the inline action markup (one bar, no strip)", () => {
    // The actions moved into ThreadPullsBar's .pr-chip; App passes the
    // handlers + error row into it and no longer renders a second strip.
    expect(OPERATOR_PANELS_TSX).toContain("data-pr-action");
    expect(OPERATOR_PANELS_TSX).toContain("data-pr-action-confirm");
    expect(APP_TSX).toContain("actionHandlers={prActionHandlers}");
    expect(APP_TSX).toContain("onPullAction={onPullAction}");
    expect(APP_TSX).not.toContain("pr-action-strip");
  });
  it("the action endpoint matches api.ts's pulls prefix", () => {
    expect(PR_ACTIONS).toContain("/api/v1/threads/");
    expect(PR_ACTIONS).toContain("/pulls/");
    expect(PR_ACTIONS).toContain("/action");
  });
  it("the action styles use only theme variables (no hardcoded hex)", () => {
    // The Stage F additions live in styles.css; scan for hex literals
    // (conformance-gate parity — theme variables only).
    const hexes = STYLES_CSS.match(/#[0-9a-fA-F]{3,8}\b/g) ?? [];
    expect(hexes).toEqual([]);
  });
});