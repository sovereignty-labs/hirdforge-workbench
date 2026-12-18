// Tier 1 release-checker UI tests: the api.ts client surface, the top-bar
// "Update available" chip, and the Settings → Updates section contract.
//
// The repo runs Vitest in the node environment (no jsdom installed), so the
// section's async state machine is exercised by invoking the function
// component directly with a stubbed useState/useEffect (matching
// wakeFold.test.tsx's "call the function component directly" pattern), with
// renderToStaticMarkup for the initial markup contract.
import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";
import appSource from "./App.tsx?raw";
import sectionsSource from "./SettingsSections.tsx?raw";
import { AppTopBar } from "./AppTopBar";
import {
  apiUpdates,
  applyUpdate,
  checkForUpdates,
  getUpdateStatus,
  setUpdatePrefs,
} from "./api";
import { UpdatesSection, type UpdatesClient } from "./SettingsSections";
import type { UpdateStatus } from "./api";

// ---------------------------------------------------------------------------
// api.ts client surface
// ---------------------------------------------------------------------------

interface FetchCall {
  url: string;
  method: string;
  body: unknown;
}

function stubFetch(responses: Record<string, unknown>): FetchCall[] {
  const calls: FetchCall[] = [];
  vi.stubGlobal("fetch", async (url: string, init?: RequestInit) => {
    calls.push({
      url,
      method: (init?.method ?? "GET").toUpperCase(),
      body: init?.body ?? null,
    });
    const key = `${(init?.method ?? "GET").toUpperCase()} ${url}`;
    const payload = responses[key] ?? {};
    return new Response(JSON.stringify(payload), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    });
  });
  return calls;
}

const baseStatus: UpdateStatus = {
  current_version: "1.2.3",
  platform: "linux",
  arch: "amd64",
  in_docker: false,
  opt_in: false,
  checking: false,
  last_checked_at: "",
  latest_version: "",
  update_available: false,
  release_url: "",
  release_notes: "",
  asset_name: "",
  checksum_asset: "",
  can_apply: false,
  docker_command: "",
  last_backup_path: "",
};

describe("apiUpdates client (Tier 1)", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("GET /api/updates/status via getUpdateStatus and apiUpdates.getStatus", async () => {
    const calls = stubFetch({ "GET /api/updates/status": baseStatus });
    expect(await getUpdateStatus()).toEqual(baseStatus);
    expect(await apiUpdates.getStatus()).toEqual(baseStatus);
    expect(calls.map((c) => `${c.method} ${c.url}`)).toEqual([
      "GET /api/updates/status",
      "GET /api/updates/status",
    ]);
  });

  it("PUT /api/updates/prefs via setUpdatePrefs with the opt_in body", async () => {
    const calls = stubFetch({
      "PUT /api/updates/prefs": { ok: true, opt_in: true },
    });
    expect(await setUpdatePrefs(true)).toEqual({ ok: true, opt_in: true });
    expect(calls).toHaveLength(1);
    expect(calls[0].method).toBe("PUT");
    expect(JSON.parse(String(calls[0].body))).toEqual({ opt_in: true });
  });

  it("POST /api/updates/check via checkForUpdates", async () => {
    const calls = stubFetch({ "POST /api/updates/check": baseStatus });
    expect(await checkForUpdates()).toEqual(baseStatus);
    expect(calls).toHaveLength(1);
    expect(calls[0].method).toBe("POST");
  });

  it("POST /api/updates/apply via applyUpdate", async () => {
    const calls = stubFetch({
      "POST /api/updates/apply": { ok: true, reexec_scheduled: true },
    });
    expect(await applyUpdate()).toEqual({ ok: true, reexec_scheduled: true });
    expect(calls).toHaveLength(1);
    expect(calls[0].method).toBe("POST");
  });
});

// ---------------------------------------------------------------------------
// Top-bar update chip
// ---------------------------------------------------------------------------

const baseTopBarProps = {
  mode: "projects" as const,
  onModeChange: () => {},
  tomteNeedsCount: 0,
  railDock: "left" as const,
  dockOpen: false,
  dockWrapRef: { current: null },
  onToggleDock: () => {},
  onDockChange: () => {},
  onOpenPalette: () => {},
  onToggleRail: () => {},
  railCollapsed: false,
};

describe("AppTopBar update chip", () => {
  it("renders no chip when update_available is false/absent", () => {
    const html = renderToStaticMarkup(
      <AppTopBar {...baseTopBarProps} updateAvailable={false} />,
    );
    expect(html).not.toContain("data-update-chip");
    expect(html).not.toContain("Update available");
  });

  it("renders a chip when an update exists", () => {
    const html = renderToStaticMarkup(
      <AppTopBar
        {...baseTopBarProps}
        updateAvailable={true}
        onUpdateChipClick={() => {}}
      />,
    );
    expect(html).toContain("data-update-chip");
    expect(html).toContain("Update available");
  });

  it("App.tsx wires the chip to the #settings/updates hash", () => {
    expect(appSource).toContain('window.location.hash = "#settings/updates"');
    expect(appSource).toContain("onUpdateChipClick");
  });
});

// ---------------------------------------------------------------------------
// Settings → Updates section — direct-invocation harness (node env, no jsdom)
// ---------------------------------------------------------------------------

function makeClient(over: Partial<UpdateStatus>): {
  client: UpdatesClient;
  calls: string[];
} {
  const calls: string[] = [];
  const status = { ...baseStatus, ...over };
  const client: UpdatesClient = {
    getStatus: async () => {
      calls.push("getStatus");
      return status;
    },
    setPrefs: async (optIn) => {
      calls.push(`setPrefs:${optIn}`);
      return { ok: true, opt_in: optIn };
    },
    check: async () => {
      calls.push("check");
      return status;
    },
    apply: async () => {
      calls.push("apply");
      return { ok: true };
    },
  };
  return { client, calls };
}

describe("UpdatesSection — initial render contract", () => {
  it("shows the privacy explainer and a loading placeholder before any status arrives", () => {
    const { client } = makeClient({});
    const html = renderToStaticMarkup(
      <UpdatesSection client={client} onAvailableChange={() => {}} />,
    );
    expect(html).toContain("data-updates-section");
    expect(html).toContain("data-updates-privacy");
    expect(html).toContain("Off by default");
    expect(html).toContain("Checking local update status");
    // No opt-in toggle or apply button before the status has loaded.
    expect(html).not.toContain("data-updates-optin");
    expect(html).not.toContain("data-updates-apply");
  });
});

describe("UpdatesSection — affordance contract (source-level)", () => {
  // node env, no jsdom: assert the section wires every affordance the UI
  // promises so a refactor cannot silently drop one.
  const src = sectionsSource;
  const sectionBody = src.slice(src.indexOf("export function UpdatesSection"));

  it("exposes opt-in toggle, explicit check, and 409-aware apply errors", () => {
    for (const needle of [
      "data-updates-optin",
      "data-updates-check",
      "toggleOptIn",
      "checkNow",
      "status409",
      "Server is busy",
    ]) {
      expect(sectionBody).toContain(needle);
    }
  });

  it("guards apply behind a confirm/cancel pair", () => {
    expect(sectionBody).toContain("data-updates-apply-confirm");
    expect(sectionBody).toContain("data-updates-apply-cancel");
    expect(sectionBody).toContain("setConfirming(false)");
  });

  it("shows the Docker compose command instead of applying inside Docker", () => {
    const dockerIdx = sectionBody.indexOf("data-updates-docker");
    const applyIdx = sectionBody.indexOf("data-updates-apply\n");
    expect(dockerIdx).toBeGreaterThan(-1);
    expect(applyIdx).toBeGreaterThan(dockerIdx);
    expect(sectionBody.slice(dockerIdx, applyIdx)).toContain(
      "status.docker_command",
    );
    expect(sectionBody).toContain("status.in_docker ?");
  });

  it("reports up-to-date and apply-result readouts, including Windows MSI handoff", () => {
    expect(sectionBody).toContain("data-updates-up-to-date");
    expect(sectionBody).toContain("data-updates-apply-result");
    expect(sectionBody).toContain("applyResult.staged_msi");
    expect(sectionBody).toContain("applyResult.msiexec_command");
  });

  it("flips update_available through onAvailableChange only once status loads", () => {
    expect(sectionBody).toContain("if (status) {");
    expect(sectionBody).toContain(
      "onAvailableChange?.(Boolean(status.update_available));",
    );
  });
});
