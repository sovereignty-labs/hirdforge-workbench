// Wave 3.9 (Track D1) — Phone Pairing → Account & Security move, live
// Tailscale wiring, and CLI install links.
//
// The repo runs Vitest in the node environment (no jsdom), so markup
// assertions use react-dom/server's renderToStaticMarkup and placement /
// routing contracts are checked against the component sources (?raw import),
// matching the ossOnboarding.test.tsx / signOut.test.tsx pattern.

import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  AccountSecuritySection,
} from "./SettingsSections";
import settingsSectionsSource from "./SettingsSections.tsx?raw";
import settingsViewSource from "./SettingsView.tsx?raw";
import appTopBarSource from "./AppTopBar.tsx?raw";
import appSource from "./App.tsx?raw";
import {
  fallbackTailscaleServeCommand,
  PhonePairingCard,
  tailscaleServeCommand,
} from "./components/PhonePairingCard";
import {
  CLI_INSTALL_URLS,
  FirstRunWizard,
} from "./components/FirstRunWizard";
import type { SetupStatus, SetupTailscale } from "./api";

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

const SETUP_DONE: SetupStatus = {
  needs_setup: false,
  multi_user_enabled: true,
  auth_mode: "multi_user",
};

const TS_SERVING: SetupTailscale = {
  installed: true,
  running: true,
  dnsName: "workbox.tailnet-1234.ts.net",
  serveActive: true,
  httpsUrl: "https://workbox.tailnet-1234.ts.net",
  setupCommand: "tailscale serve --bg https://127.0.0.1:7778",
};

// ------------------------------------------- Phone Pairing card placement

describe("PhonePairingCard placement (Wave 3.9 Track D1)", () => {
  it("renders the pairing card inside AccountSecuritySection", () => {
    const html = renderToStaticMarkup(
      <AccountSecuritySection
        signedIn={false}
        authMode="loopback"
        onSignedOut={() => {}}
      />,
    );
    expect(html).toContain("data-account-security-section");
    expect(html).toContain("data-account-pairing-embed");
    expect(html).toContain("data-phone-pairing-card");
  });

  it("keeps the pairing card out of McpServersSection", () => {
    expect(settingsSectionsSource).not.toMatch(
      /<McpCatalogCard\s*\/>\s*<PhonePairingCard/,
    );
    // The only JSX mount of the card is the account-section embed.
    const mounts = settingsSectionsSource.match(/<PhonePairingCard/g) ?? [];
    expect(mounts.length).toBe(1);
    // ...and it sits inside AccountSecuritySection, not McpServersSection.
    const acctIdx = settingsSectionsSource.indexOf(
      "export function AccountSecuritySection",
    );
    const mcpIdx = settingsSectionsSource.indexOf(
      "export function McpServersSection",
    );
    const cardIdx = settingsSectionsSource.indexOf("<PhonePairingCard");
    expect(acctIdx).toBeGreaterThan(-1);
    expect(mcpIdx).toBeGreaterThan(-1);
    expect(cardIdx).toBeGreaterThan(acctIdx);
    expect(cardIdx).toBeLessThan(mcpIdx);
  });

  it("renders the section even for loopback users (sign-out stays gated)", () => {
    // SettingsView always passes an accountNode, so the tab shows for
    // loopback users who need Phone Pairing.
    expect(settingsViewSource).not.toContain(
      "onAccountSignedOut ? (",
    );
    const html = renderToStaticMarkup(
      <AccountSecuritySection
        signedIn={false}
        authMode="loopback"
        onSignedOut={() => {}}
      />,
    );
    expect(html).toContain("data-phone-pairing-card");
    // Sign out remains gated on signedIn — a signed-out loopback visitor
    // sees no sign-out button.
    expect(html).not.toContain("data-sign-out-btn");
    const signedInHtml = renderToStaticMarkup(
      <AccountSecuritySection
        signedIn={true}
        authMode="multi_user"
        onSignedOut={() => {}}
      />,
    );
    expect(signedInHtml).toContain("data-sign-out-btn");
  });
});

// --------------------------------------------------- popover routing

describe("profile popover Phone Pairing routing (Wave 3.9 Track D1)", () => {
  it("AppTopBar falls back to #settings/account, never #settings/mcp", () => {
    expect(appTopBarSource).toContain('"#settings/account"');
    expect(appTopBarSource).not.toContain('"#settings/mcp"');
  });

  it("App routes onOpenPhonePairing to #settings/account", () => {
    const idx = appSource.indexOf("onOpenPhonePairing=");
    expect(idx).toBeGreaterThan(-1);
    const snippet = appSource.slice(idx, idx + 220);
    expect(snippet).toContain('"#settings/account"');
    expect(snippet).not.toContain('"#settings/mcp"');
  });
});

// -------------------------------------------------- dynamic tailscale wiring

describe("PhonePairingCard live Tailscale wiring (Wave 3.9 Track D1)", () => {
  it("uses the server's setupCommand when present", () => {
    expect(tailscaleServeCommand(TS_SERVING)).toBe(
      "tailscale serve --bg https://127.0.0.1:7778",
    );
  });

  it("derives the fallback command from the origin, never a hardcoded port", () => {
    // Node: no window, so the degraded path defaults to http: + 7778.
    expect(tailscaleServeCommand(null)).toBe(
      "tailscale serve --bg http://127.0.0.1:7778",
    );
    expect(tailscaleServeCommand(undefined)).toBe(
      "tailscale serve --bg http://127.0.0.1:7778",
    );
    expect(tailscaleServeCommand({ installed: true, running: false })).toBe(
      "tailscale serve --bg http://127.0.0.1:7778",
    );
    expect(fallbackTailscaleServeCommand("https:", "")).toBe(
      "tailscale serve --bg https+insecure://127.0.0.1:443",
    );
    expect(fallbackTailscaleServeCommand("http:", "9000")).toBe(
      "tailscale serve --bg http://127.0.0.1:9000",
    );
  });

  it("shows dns_name + serve-active URL and never hardcodes :8090", () => {
    const html = renderToStaticMarkup(<PhonePairingCard tailscale={TS_SERVING} />);
    expect(html).toContain("data-pair-tailscale-status");
    expect(html).toContain("Tailscale: workbox.tailnet-1234.ts.net");
    expect(html).toContain("Serve active ✓");
    expect(html).toContain("https://workbox.tailnet-1234.ts.net");
    // The hardcoded legacy serve string is gone from the component entirely.
    expect(html).not.toContain("127.0.0.1:8090");
    const cardSource = settingsSectionsSource; // sanity: sections import, no literal either
    expect(cardSource).not.toContain("8090");
  });

  it("shows the serve-inactive hint (copyable command) when serve is off", () => {
    const html = renderToStaticMarkup(
      <PhonePairingCard
        tailscale={{
          installed: true,
          running: true,
          dnsName: "workbox.tailnet-1234.ts.net",
          serveActive: false,
          setupCommand: "tailscale serve --bg https://127.0.0.1:7778",
        }}
      />,
    );
    expect(html).toContain("data-pair-tailscale-serve-inactive");
    expect(html).toContain("tailscale serve --bg https://127.0.0.1:7778");
    expect(html).not.toContain("Serve active ✓");
  });

  it("degrades gracefully when tailscale is omitted", () => {
    const html = renderToStaticMarkup(<PhonePairingCard />);
    expect(html).toContain("data-phone-pairing-card");
    expect(html).not.toContain("data-pair-tailscale-status");
    // HTTP tip still shows the (origin-derived) serve command.
    expect(html).toContain("tailscale serve --bg");
  });
});

// ------------------------------------------------ FirstRunWizard tailscale

describe("FirstRunWizard live Tailscale wiring (Wave 3.9 Track D1)", () => {
  it("step 3 uses the server serve command and shows the tailscale chip", () => {
    const html = renderToStaticMarkup(
      <FirstRunWizard status={SETUP_DONE} tailscale={TS_SERVING} initialStep="phone" />,
    );
    expect(html).toContain("data-frw-phone-tailscale");
    expect(html).toContain("data-frw-phone-tailscale-dns");
    expect(html).toContain("Tailscale: workbox.tailnet-1234.ts.net");
    expect(html).toContain("data-frw-phone-tailscale-serve-active");
    expect(html).toContain("Serve active ✓");
    expect(html).toContain("tailscale serve --bg https://127.0.0.1:7778");
    expect(html).not.toContain("127.0.0.1:8090");
  });

  it("degrades to the origin-derived command when tailscale is omitted", () => {
    const html = renderToStaticMarkup(
      <FirstRunWizard status={SETUP_DONE} initialStep="phone" />,
    );
    expect(html).toContain("data-frw-phone-tailscale");
    expect(html).toContain("tailscale serve --bg http://127.0.0.1:7778");
    expect(html).not.toContain("127.0.0.1:8090");
  });
});

// ------------------------------------------------------- CLI install links

describe("CLI agent install links (Wave 3.9 Track D1)", () => {
  it("maps installed agents to clean public docs URLs only", () => {
    expect(CLI_INSTALL_URLS["claude-code"]).toBe(
      "https://docs.anthropic.com/en/docs/claude-code/overview",
    );
    expect(CLI_INSTALL_URLS["codex"]).toBe("https://github.com/openai/codex");
    expect(CLI_INSTALL_URLS["opencode"]).toBe("https://opencode.ai");
    expect(CLI_INSTALL_URLS["antigravity"]).toBe("https://antigravity.google");
    for (const url of Object.values(CLI_INSTALL_URLS)) {
      expect(url).toMatch(/^https:\/\//);
    }
  });

  it("App passes the live tailscale posture into both wizard mounts", () => {
    const mounts = appSource.match(/<FirstRunWizard\b[\s\S]{0,2000}?\/>/g) ?? [];
    expect(mounts.length).toBeGreaterThanOrEqual(1);
    for (const mount of mounts) {
      expect(mount).toContain("tailscale={setupStatus?.tailscale}");
    }
  });
});