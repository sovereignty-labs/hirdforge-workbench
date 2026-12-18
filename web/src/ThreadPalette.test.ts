// Wave 2A (P1-9): the command bar's row model. Pure Node — no jsdom, no
// node:fs (the CLAUDE.md gate). These tests exercise the SAME pure filters the
// component uses: action verbs, project threads (Tomte/chat threads excluded so
// a Tomte is never mislabelled under a project name), chats, and Tomtes
// (including project-less ones).
import { describe, expect, it } from "vitest";
import type { Project, Thread } from "./api";
import { PALETTE_ACTIONS, queryMatches } from "./ThreadPalette";
import {
  paletteRouteHash,
  parsePaletteRoute,
} from "./toolPairing";

// ----------------------------------------------------------------- fixtures ---

const project = (id: string, name: string): Project =>
  ({
    id,
    name,
    path: `/srv/${name}`,
    is_git_repo: true,
    default_model: "",
    created_at: "2026-01-01T00:00:00Z",
    sort_key: 0,
  }) as unknown as Project;

const thread = (
  id: string,
  title: string,
  kind?: Thread["kind"],
): Thread =>
  ({
    id,
    project_id: "p_1",
    title,
    branch: "main",
    base_branch: "main",
    worktree_path: `/wt/${id}`,
    session: null,
    created_at: "2026-01-02T00:00:00Z",
    ...(kind ? { kind } : {}),
  }) as unknown as Thread;

const PROJECTS: Project[] = [project("p_1", "org"), project("p_2", "infra")];

const THREADS: Record<string, Thread[]> = {
  p_1: [
    thread("t_alpha", "alpha notes"),
    thread("t_bravo", "bravo refactor"),
    thread("t_ghost", "Chuck Norse (Tomte)", "tomte"),
    thread("t_chat", "a chat", "chat"),
  ],
  p_2: [thread("t_infra", "infra deploy")],
};

const CHATS = [
  { id: "c_1", title: "quick question" },
  { id: "c_2", title: "bravo plan" },
];

const TOMTES = [
  { id: "tomte_1", name: "Chuck Norse", role: "ops", project_ids: ["p_1"] },
  { id: "tomte_2", name: "Host-a", role: "implementation", project_ids: [] },
];

// --------------------------------------------------------------- the model ---
// Mirrors ThreadPalette's row builder: the same word-filter, the same
// exclusions, the same order. Kept in lockstep by the tests below.

type Row =
  | { kind: "action"; id: string; label: string }
  | { kind: "thread"; id: string; title: string }
  | { kind: "chat"; id: string; title: string }
  | { kind: "tomte"; id: string; name: string };

function paletteRows(query: string): Row[] {
  const rows: Row[] = [];
  for (const a of PALETTE_ACTIONS) {
    if (!queryMatches(query, `${a.label} ${a.keywords}`)) continue;
    rows.push({ kind: "action", id: a.id, label: a.label });
  }
  for (const p of PROJECTS) {
    for (const t of THREADS[p.id] ?? []) {
      if (t.kind === "tomte" || t.kind === "chat") continue;
      if (!queryMatches(query, `${t.title} ${p.name}`)) continue;
      rows.push({ kind: "thread", id: t.id, title: t.title });
    }
  }
  for (const c of CHATS) {
    if (!queryMatches(query, `${c.title} chat`)) continue;
    rows.push({ kind: "chat", id: c.id, title: c.title });
  }
  for (const t of TOMTES) {
    const where =
      t.project_ids && t.project_ids.length > 0
        ? ` · ${t.project_ids
            .map((pid) => PROJECTS.find((p) => p.id === pid)?.name ?? pid)
            .join(", ")}`
        : "";
    if (!queryMatches(query, `${t.name} ${t.role} tomte${where}`)) continue;
    rows.push({ kind: "tomte", id: t.id, name: t.name });
  }
  return rows;
}

// ------------------------------------------------------------------ actions ---

describe("command bar actions", () => {
  it("lists every verb when nothing is typed", () => {
    const actions = paletteRows("").filter((r) => r.kind === "action");
    expect(actions.map((r) => (r as { id: string }).id)).toEqual([
      "mode-projects",
      "mode-chat",
      "mode-design",
      "mode-tomte",
      "new-thread",
      "new-chat",
      "new-tomte",
      "toggle-theme",
      "open-settings",
      "open-git",
      "open-prs",
    ]);
  });

  it("filters verbs by their own words", () => {
    const labels = paletteRows("switch to design")
      .filter((r) => r.kind === "action")
      .map((r) => (r as { label: string }).label);
    expect(labels).toEqual(["Switch to Design"]);
  });

  it("filters verbs by keyword, not just the label", () => {
    const ids = paletteRows("prs")
      .filter((r) => r.kind === "action")
      .map((r) => (r as { id: string }).id);
    expect(ids).toEqual(["open-prs"]);
  });

  it("matches a theme verb on 'dark' and on 'appearance'", () => {
    for (const q of ["dark", "appearance", "toggle theme"]) {
      const ids = paletteRows(q)
        .filter((r) => r.kind === "action")
        .map((r) => (r as { id: string }).id);
      expect(ids).toContain("toggle-theme");
    }
  });

  it("requires every typed word to match (AND, not OR)", () => {
    const ids = paletteRows("settings harnesses preferences")
      .filter((r) => r.kind === "action")
      .map((r) => (r as { id: string }).id);
    expect(ids).toEqual(["open-settings"]);
  });
});

// ----------------------------------------------------------------- threads ---

describe("command bar thread rows", () => {
  it("matches a thread title across projects (the Ctrl+K jump)", () => {
    const titles = paletteRows("brav ref")
      .filter((r) => r.kind === "thread")
      .map((r) => (r as { title: string }).title);
    expect(titles).toEqual(["bravo refactor"]);
  });

  it("matches on the project name too", () => {
    const ids = paletteRows("infra")
      .filter((r) => r.kind === "thread")
      .map((r) => (r as { id: string }).id);
    expect(ids).toEqual(["t_infra"]);
  });

  it("never lists a Tomte's or a chat's thread as a project thread", () => {
    const ids = paletteRows("")
      .filter((r) => r.kind === "thread")
      .map((r) => (r as { id: string }).id);
    expect(ids).toEqual(["t_alpha", "t_bravo", "t_infra"]);
    expect(ids).not.toContain("t_ghost");
    expect(ids).not.toContain("t_chat");
  });

  it("finds a Tomte by name in its own group, not under a project", () => {
    const rows = paletteRows("chuck");
    expect(rows.map((r) => r.kind)).toEqual(["tomte"]);
    expect((rows[0] as { name: string }).name).toBe("Chuck Norse");
  });
});

// -------------------------------------------------------------------- chats ---

describe("command bar chat rows", () => {
  it("lists chats in their own group", () => {
    const rows = paletteRows("").filter((r) => r.kind === "chat");
    expect(rows.map((r) => (r as { id: string }).id)).toEqual(["c_1", "c_2"]);
  });

  it("filters chats by title", () => {
    const ids = paletteRows("quick question")
      .filter((r) => r.kind === "chat")
      .map((r) => (r as { id: string }).id);
    expect(ids).toEqual(["c_1"]);
  });

  it("keeps a chat and a same-named thread apart", () => {
    const rows = paletteRows("bravo");
    expect(
      rows.filter((r) => r.kind === "thread").map((r) => (r as { id: string }).id),
    ).toEqual(["t_bravo"]);
    expect(
      rows.filter((r) => r.kind === "chat").map((r) => (r as { id: string }).id),
    ).toEqual(["c_2"]);
  });
});

// ------------------------------------------------------------------- tomtes ---

describe("command bar tomte rows", () => {
  it("lists every Tomte, project-less ones included", () => {
    const rows = paletteRows("").filter((r) => r.kind === "tomte");
    expect(rows.map((r) => (r as { id: string }).id)).toEqual(["tomte_1", "tomte_2"]);
  });

  it("finds a project-less Tomte with no project keyword", () => {
    const ids = paletteRows("host-a")
      .filter((r) => r.kind === "tomte")
      .map((r) => (r as { id: string }).id);
    expect(ids).toEqual(["tomte_2"]);
  });

  it("matches a Tomte on its role, not on a project name alone", () => {
    expect(
      paletteRows("ops").filter((r) => r.kind === "tomte").map((r) => (r as { id: string }).id),
    ).toEqual(["tomte_1"]);
    // The Tomte row is scoped to the Tomte group: a project name matches the
    // Tomte that belongs to it, alongside that project's own threads.
    const rows = paletteRows("org");
    expect(
      rows.filter((r) => r.kind === "tomte").map((r) => (r as { id: string }).id),
    ).toEqual(["tomte_1"]);
    expect(
      rows.some((r) => r.kind === "thread" && (r as { id: string }).id === "t_ghost"),
    ).toBe(false);
  });
});

// ------------------------------------------------------- action dispatch (PR #156) ---
// The real router App's handlePaletteAction uses for the id-bearing rows:
// `open-chat:<id>` and `open-tomte:<id>` must navigate to that exact chat /
// Tomte — they used to fall through to a no-op.

describe("command bar action dispatch router", () => {
  it("parses open-chat:<id> into a chat route for that exact chat", () => {
    expect(parsePaletteRoute("open-chat:c_1")).toEqual({
      mode: "chat",
      threadId: "c_1",
    });
    expect(paletteRouteHash(parsePaletteRoute("open-chat:c_1")!)).toBe(
      "#chat/c_1",
    );
  });

  it("parses open-tomte:<id> into a tomte route for that exact Tomte", () => {
    expect(parsePaletteRoute("open-tomte:tomte_2")).toEqual({
      mode: "tomte",
      tomteId: "tomte_2",
    });
    expect(paletteRouteHash(parsePaletteRoute("open-tomte:tomte_2")!)).toBe(
      "#tomte/tomte_2",
    );
  });

  it("routes ids with url-hostile characters through the hash encoder", () => {
    const route = parsePaletteRoute("open-chat:chat/42?x=1");
    expect(route).toEqual({ mode: "chat", threadId: "chat/42?x=1" });
    expect(paletteRouteHash(route!)).toBe("#chat/chat%2F42%3Fx%3D1");
    const tomte = parsePaletteRoute("open-tomte:a b");
    expect(paletteRouteHash(tomte!)).toBe("#tomte/a%20b");
  });

  it("ignores empty ids instead of navigating nowhere", () => {
    expect(parsePaletteRoute("open-chat:")).toBeNull();
    expect(parsePaletteRoute("open-chat:   ")).toBeNull();
    expect(parsePaletteRoute("open-tomte:")).toBeNull();
  });

  it("parses the mode-switch verbs through the same router", () => {
    expect(parsePaletteRoute("mode-chat")).toEqual({ mode: "chat" });
    expect(parsePaletteRoute("mode-tomte")).toEqual({ mode: "tomte" });
    expect(paletteRouteHash(parsePaletteRoute("mode-chat")!)).toBe("#chat");
    expect(paletteRouteHash(parsePaletteRoute("mode-tomte")!)).toBe("#tomte");
    expect(parsePaletteRoute("mode-nonsense")).toBeNull();
  });

  it("returns null for plain shell verbs the App handles itself", () => {
    for (const id of ["new-thread", "toggle-theme", "open-git", "open-prs", "open-settings"]) {
      expect(parsePaletteRoute(id)).toBeNull();
    }
  });
});
