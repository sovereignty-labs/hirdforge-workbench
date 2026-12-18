// Vitest unit tests for the standalone Tomte Skills Panel (Lane 4).
//
// The repo runs Vitest in the node environment (no jsdom installed), so
// markup assertions use react-dom/server's renderToStaticMarkup with the
// test-friendly initialSkills prop (matching AntigravityQuota.test.tsx), and
// the live REST client contract is exercised against a stubbed fetch.

import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  SKILL_BODY_MAX_BYTES,
  TomteSkillsPanel,
  defaultTomteSkillsClient,
  skillAppliesToTomte,
  skillBodyBytes,
  skillScopeLabel,
  type TomteSkill,
} from "./TomteSkillsPanel";

const ACTIVE = { id: "t_active", name: "Host-a" };
const OTHER = { id: "t_other", name: "Host-b" };
const ALL_TOMTES = [ACTIVE, OTHER];

function makeSkill(overrides: Partial<TomteSkill> = {}): TomteSkill {
  return {
    id: "skl_1",
    name: "Deploy runbook",
    description: "Careful deploy checklist",
    body_md: "# Deploy\n1. Check CI",
    tomte_ids: [],
    enabled: true,
    created_at: "2026-12-01T00:00:00Z",
    updated_at: "2026-12-01T00:00:00Z",
    ...overrides,
  };
}

function renderPanel(skills: TomteSkill[] | null): string {
  return renderToStaticMarkup(
    <TomteSkillsPanel
      activeTomte={ACTIVE}
      allTomtes={ALL_TOMTES}
      initialSkills={skills}
    />,
  );
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("skillBodyBytes", () => {
  it("counts UTF-8 bytes, not JS string length", () => {
    expect(skillBodyBytes("")).toBe(0);
    expect(skillBodyBytes("abc")).toBe(3);
    // "é" is 2 bytes in UTF-8 but length 1 in JS.
    expect(skillBodyBytes("é")).toBe(2);
    expect(skillBodyBytes("🎄")).toBe(4);
  });

  it("exposes a 32 KiB cap", () => {
    expect(SKILL_BODY_MAX_BYTES).toBe(32 * 1024);
  });
});

describe("skillAppliesToTomte", () => {
  it("shared skills (empty tomte_ids) apply to every Tomte", () => {
    const shared = makeSkill({ tomte_ids: [] });
    expect(skillAppliesToTomte(shared, "t_any")).toBe(true);
    expect(skillAppliesToTomte(shared, ACTIVE.id)).toBe(true);
  });

  it("scoped skills only apply to listed Tomtes", () => {
    const scoped = makeSkill({ tomte_ids: [ACTIVE.id] });
    expect(skillAppliesToTomte(scoped, ACTIVE.id)).toBe(true);
    expect(skillAppliesToTomte(scoped, OTHER.id)).toBe(false);
  });
});

describe("skillScopeLabel", () => {
  it("marks empty tomte_ids as 'All Tomtes'", () => {
    expect(skillScopeLabel(makeSkill({ tomte_ids: [] }), ALL_TOMTES)).toBe(
      "All Tomtes",
    );
  });

  it("resolves scoped skill to Tomte names", () => {
    const scoped = makeSkill({ tomte_ids: [ACTIVE.id, OTHER.id] });
    expect(skillScopeLabel(scoped, ALL_TOMTES)).toBe("Host-a, Host-b");
  });

  it("falls back to the raw id for unknown Tomtes", () => {
    const scoped = makeSkill({ tomte_ids: ["t_ghost"] });
    expect(skillScopeLabel(scoped, ALL_TOMTES)).toBe("t_ghost");
  });
});

describe("TomteSkillsPanel rendering (SSR, initialSkills)", () => {
  it("shows the loading state when no initial skills are provided", () => {
    const html = renderPanel(null);
    expect(html).toContain("data-tsp-loading");
    expect(html).toContain("Loading playbooks…");
  });

  it("shows the calm empty state", () => {
    const html = renderPanel([]);
    expect(html).toContain("data-tsp-empty");
    expect(html).toContain(
      "No Tomte playbooks yet — add a playbook or checklist for your Tomtes.",
    );
    expect(html).not.toContain("data-tsp-card");
  });

  it("renders a shared skill card with the 'All Tomtes' scope pill and Active switch", () => {
    const html = renderPanel([makeSkill()]);
    expect(html).toContain('data-tsp-scope');
    expect(html).toContain("All Tomtes");
    expect(html).toContain("Deploy runbook");
    expect(html).toContain("Careful deploy checklist");
    expect(html).toContain(`data-tsp-toggle="skl_1"`);
    expect(html).toContain('aria-checked="true"');
    expect(html).toContain("Active");
    expect(html).not.toContain("tsp-scope-pill-scoped");
  });

  it("renders a paused skill scoped to a Tomte not among the active view's defaults", () => {
    // Scoped to Host-b (not the active Host-a) but shared with Host-a too, so it
    // is still visible in the default active-Tomte filter.
    const html = renderPanel([
      makeSkill({
        id: "skl_2",
        name: "Host-b chores",
        description: "",
        tomte_ids: [OTHER.id, ACTIVE.id],
        enabled: false,
      }),
    ]);
    expect(html).toContain("tsp-scope-pill-scoped");
    expect(html).toContain("Host-b");
    expect(html).toContain('aria-checked="false"');
    expect(html).toContain("Paused");
    expect(html).toContain("tsp-card-paused");
  });

  it("always offers the New Playbook button and the all/active filter toggle", () => {
    const html = renderPanel([]);
    expect(html).toContain("data-tsp-new");
    expect(html).toContain("+ New Playbook");
    expect(html).toContain("data-tsp-filter");
    expect(html).toContain('aria-pressed="false"');
  });

  it("renders the guarded Delete button un-armed by default", () => {
    const html = renderPanel([makeSkill()]);
    expect(html).toContain('data-tsp-delete="skl_1"');
    expect(html).toContain(">Delete<");
    expect(html).not.toContain("Confirm delete");
  });

  it("renders the Edit button per card", () => {
    const html = renderPanel([makeSkill()]);
    expect(html).toContain('data-tsp-edit="skl_1"');
    expect(html).toContain(">Edit<");
  });
});

describe("defaultTomteSkillsClient (REST contract)", () => {
  function stubFetch(response: {
    ok: boolean;
    status: number;
    body: string;
  }): ReturnType<typeof vi.fn> {
    const fn = vi.fn(async () => ({
      ok: response.ok,
      status: response.status,
      text: async () => response.body,
    }));
    vi.stubGlobal("fetch", fn);
    return fn;
  }

  it("list() unwraps { skills } and tolerates a missing wrapper", async () => {
    stubFetch({
      ok: true,
      status: 200,
      body: JSON.stringify({ skills: [makeSkill()] }),
    });
    const skills = await defaultTomteSkillsClient.list();
    expect(skills).toHaveLength(1);
    expect(skills[0].id).toBe("skl_1");

    stubFetch({ ok: true, status: 200, body: JSON.stringify([]) });
    expect(await defaultTomteSkillsClient.list()).toEqual([]);
  });

  it("list() normalizes missing tomte_ids to []", async () => {
    stubFetch({
      ok: true,
      status: 200,
      body: JSON.stringify({ skills: [{ id: "skl_9", name: "x" }] }),
    });
    const skills = await defaultTomteSkillsClient.list();
    expect(skills[0].tomte_ids).toEqual([]);
  });

  it("create() POSTs JSON to /api/v1/tomte-skills and returns the skill", async () => {
    const created = makeSkill({ id: "skl_new", tomte_ids: ["t_active"] });
    const fetchMock = stubFetch({
      ok: true,
      status: 201,
      body: JSON.stringify(created),
    });
    const result = await defaultTomteSkillsClient.create({
      name: "New",
      body_md: "playbook",
      tomte_ids: ["t_active"],
    });
    expect(result.id).toBe("skl_new");
    const [url, init] = fetchMock.mock.calls[0] as unknown as [
      string,
      RequestInit,
    ];
    expect(url).toBe("/api/v1/tomte-skills");
    expect(init.method).toBe("POST");
    expect(JSON.parse(String(init.body))).toEqual({
      name: "New",
      body_md: "playbook",
      tomte_ids: ["t_active"],
    });
  });

  it("update() PATCHes /api/v1/tomte-skills/{id} with the partial body", async () => {
    const fetchMock = stubFetch({
      ok: true,
      status: 200,
      body: JSON.stringify(makeSkill({ enabled: false })),
    });
    const result = await defaultTomteSkillsClient.update("skl_1", {
      enabled: false,
    });
    expect(result.enabled).toBe(false);
    const [url, init] = fetchMock.mock.calls[0] as unknown as [
      string,
      RequestInit,
    ];
    expect(url).toBe("/api/v1/tomte-skills/skl_1");
    expect(init.method).toBe("PATCH");
    expect(JSON.parse(String(init.body))).toEqual({ enabled: false });
  });

  it("remove() DELETEs /api/v1/tomte-skills/{id} and resolves on 204", async () => {
    const fetchMock = stubFetch({ ok: true, status: 204, body: "" });
    const result = await defaultTomteSkillsClient.remove("skl_1");
    expect(result == null).toBe(true); // resolves void on 204 No Content
    const [url, init] = fetchMock.mock.calls[0] as unknown as [
      string,
      RequestInit,
    ];
    expect(url).toBe("/api/v1/tomte-skills/skl_1");
    expect(init.method).toBe("DELETE");
  });

  it("throws an Error carrying the server message on failure", async () => {
    stubFetch({
      ok: false,
      status: 400,
      body: JSON.stringify({ error: "name is required", code: "bad_request" }),
    });
    await expect(defaultTomteSkillsClient.list()).rejects.toThrow(
      "name is required",
    );
  });

  it("throws a status fallback for non-JSON error bodies", async () => {
    stubFetch({ ok: false, status: 502, body: "gateway gone" });
    await expect(defaultTomteSkillsClient.list()).rejects.toThrow("HTTP 502");
  });
});