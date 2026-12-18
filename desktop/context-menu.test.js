// workbench-desktop — right-click context menu unit tests (wave 38).
//
// Pins buildContextMenuTemplate (pure, no Electron runtime required):
//   - misspelled editable field: spelling suggestions (each replacing the
//     word), an "Add ... to dictionary" item, separators, and the standard
//     edit roles honoring editFlags;
//   - zero suggestions: a disabled "No spelling suggestions" placeholder;
//   - editable field without a misspelled word: edit roles only, respecting
//     editFlags;
//   - non-editable selection: copy only;
//   - blank non-editable click: empty template (no menu pops up).
//
// Run: node --test desktop/*.test.js

"use strict";

const { test } = require("node:test");
const assert = require("assert");
const { buildContextMenuTemplate, MAX_SPELLCHECK_SUGGESTIONS } = require("./main.js");

const FULL_EDIT_FLAGS = {
  canUndo: true,
  canRedo: true,
  canCut: true,
  canCopy: true,
  canPaste: true,
  canPasteAndMatchStyle: true,
  canSelectAll: true,
};

test("misspelled editable field: suggestions + add-to-dictionary + edit roles", () => {
  const replaced = [];
  const added = [];
  const template = buildContextMenuTemplate(
    {
      isEditable: true,
      misspelledWord: "teh",
      dictionarySuggestions: ["the", "tech", "te"],
      editFlags: FULL_EDIT_FLAGS,
    },
    {
      replaceMisspelling: (w) => replaced.push(w),
      addWordToSpellCheckerDictionary: (w) => added.push(w),
    }
  );

  // First three items: the suggestions.
  assert.deepStrictEqual(
    template.slice(0, 3).map((i) => i.label),
    ["the", "tech", "te"]
  );
  assert.strictEqual(template[0].type, undefined, "suggestions are clickable items");
  template[0].click();
  template[1].click();
  assert.deepStrictEqual(replaced, ["the", "tech"], "suggestion clicks replace the word");

  // Separator, then Add-to-dictionary, then separator.
  assert.strictEqual(template[3].type, "separator");
  assert.strictEqual(template[4].label, 'Add "teh" to dictionary');
  template[4].click();
  assert.deepStrictEqual(added, ["teh"]);
  assert.strictEqual(template[5].type, "separator");

  // Then the standard edit roles in order (the separator before "cut" is the
  // edit section's own; the spellcheck section ended at index 5).
  assert.deepStrictEqual(
    template.slice(6).map((i) => i.role ?? i.type),
    ["undo", "redo", "separator", "cut", "copy", "paste", "pasteAndMatchStyle", "selectAll"],
    "edit roles follow the spellcheck section"
  );
});

test("misspelled word with zero suggestions shows a disabled placeholder", () => {
  const template = buildContextMenuTemplate(
    {
      isEditable: true,
      misspelledWord: "qz",
      dictionarySuggestions: [],
      editFlags: FULL_EDIT_FLAGS,
    },
    {}
  );
  assert.deepStrictEqual(
    template.slice(0, 2),
    [
      { label: "No spelling suggestions", enabled: false },
      { type: "separator" },
    ]
  );
});

test("missing dictionarySuggestions array behaves like zero suggestions", () => {
  const template = buildContextMenuTemplate(
    { isEditable: true, misspelledWord: "xk", editFlags: FULL_EDIT_FLAGS },
    {}
  );
  assert.strictEqual(template[0].label, "No spelling suggestions");
  assert.strictEqual(template[0].enabled, false);
});

test("suggestions are capped at MAX_SPELLCHECK_SUGGESTIONS", () => {
  const words = Array.from({ length: 12 }, (_, i) => "w" + i);
  const template = buildContextMenuTemplate(
    {
      isEditable: true,
      misspelledWord: "teh",
      dictionarySuggestions: words,
      editFlags: FULL_EDIT_FLAGS,
    },
    {}
  );
  const suggestions = template.filter((i) => typeof i.click === "function" && i.label && !i.label.startsWith("Add"));
  assert.strictEqual(suggestions.length, MAX_SPELLCHECK_SUGGESTIONS);
});

test("editable field without misspelled word: edit roles only", () => {
  const template = buildContextMenuTemplate(
    { isEditable: true, editFlags: FULL_EDIT_FLAGS },
    {}
  );
  assert.deepStrictEqual(
    template.map((i) => i.role ?? i.type),
    ["undo", "redo", "separator", "cut", "copy", "paste", "pasteAndMatchStyle", "selectAll"]
  );
});

test("editable field respects editFlags (disabled actions omitted)", () => {
  const template = buildContextMenuTemplate(
    {
      isEditable: true,
      editFlags: {
        canUndo: false,
        canRedo: false,
        canCut: false,
        canCopy: true,
        canPaste: false,
        canPasteAndMatchStyle: false,
        canSelectAll: true,
      },
    },
    {}
  );
  assert.deepStrictEqual(
    template.map((i) => i.role ?? i.type),
    ["separator", "copy", "selectAll"]
  );
});

test("non-editable selection: copy only", () => {
  const template = buildContextMenuTemplate(
    { isEditable: false, selectionText: "hello world" },
    {}
  );
  assert.deepStrictEqual(template, [{ role: "copy" }]);
});

test("blank non-editable click: empty template (no menu)", () => {
  assert.deepStrictEqual(buildContextMenuTemplate({ isEditable: false }, {}), []);
  assert.deepStrictEqual(
    buildContextMenuTemplate({ isEditable: false, selectionText: "   " }, {}),
    []
  );
  assert.deepStrictEqual(buildContextMenuTemplate({}, {}), []);
  assert.deepStrictEqual(buildContextMenuTemplate(null, null), []);
});

test("non-editable misspelled-looking text gets no spellcheck section", () => {
  // Spellcheck items only apply to editable content.
  const template = buildContextMenuTemplate(
    { isEditable: false, selectionText: "teh", misspelledWord: "teh", dictionarySuggestions: ["the"] },
    {}
  );
  assert.deepStrictEqual(template, [{ role: "copy" }]);
});

test("empty misspelledWord is ignored even when editable", () => {
  const template = buildContextMenuTemplate(
    { isEditable: true, misspelledWord: "", dictionarySuggestions: ["the"], editFlags: FULL_EDIT_FLAGS },
    {}
  );
  assert.ok(!template.some((i) => i.label && i.label.startsWith("Add")));
  assert.ok(!template.some((i) => i.label === "the"));
});
