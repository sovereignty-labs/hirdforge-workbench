import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import appSource from "./App.tsx?raw";
import appTopBarSource from "./AppTopBar.tsx?raw";
import {
  AppTopBar,
  formatAuthModeLabel,
  profileInitials,
} from "./AppTopBar";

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

describe("AppTopBar user profile dot & popover", () => {
  it("hides the profile dot on loopback-only solo setups (accountSignedIn=false)", () => {
    const html = renderToStaticMarkup(
      <AppTopBar {...baseTopBarProps} accountSignedIn={false} accountAuthMode="loopback" />,
    );
    expect(html).not.toContain("data-profile-menu-btn");
    expect(html).not.toContain("data-profile-menu-popover");
  });

  it("renders a compact profile dot with initials when signed in", () => {
    const html = renderToStaticMarkup(
      <AppTopBar
        {...baseTopBarProps}
        accountSignedIn={true}
        accountAuthMode="multi_user"
        profileUser={{ username: "kit", role: "owner" }}
      />,
    );
    expect(html).toContain("data-profile-menu-btn");
    expect(html).toContain(">K<");
    expect(html).not.toContain("data-profile-menu-popover");
  });

  it("renders SVG user fallback when username is not yet known", () => {
    const html = renderToStaticMarkup(
      <AppTopBar
        {...baseTopBarProps}
        accountSignedIn={true}
        accountAuthMode="token"
        profileUser={null}
      />,
    );
    expect(html).toContain("data-profile-menu-btn");
    expect(html).toContain("<svg");
  });

  it("renders the popover with user label, role/mode chip, Account & Security, Phone Pairing, and Sign out", () => {
    const htmlWithUser = renderToStaticMarkup(
      <AppTopBar
        {...baseTopBarProps}
        accountSignedIn={true}
        accountAuthMode="multi_user"
        profileUser={{ username: "kit", role: "owner" }}
        initialProfileMenuOpen={true}
      />,
    );
    expect(htmlWithUser).toContain("data-profile-menu-popover");
    expect(htmlWithUser).toContain("data-profile-menu-user");
    expect(htmlWithUser).toContain(">kit<");
    expect(htmlWithUser).toContain("data-profile-menu-chip");
    expect(htmlWithUser).toContain(">owner<");
    expect(htmlWithUser).toContain("data-profile-account-btn");
    expect(htmlWithUser).toContain("Account &amp; Security");
    expect(htmlWithUser).toContain("data-profile-phone-pairing-btn");
    expect(htmlWithUser).toContain("Phone Pairing");
    expect(htmlWithUser).toContain("data-profile-sign-out-btn");
    expect(htmlWithUser).toContain("Sign out");

    const htmlDegraded = renderToStaticMarkup(
      <AppTopBar
        {...baseTopBarProps}
        accountSignedIn={true}
        accountAuthMode="oidc"
        profileUser={null}
        initialProfileMenuOpen={true}
      />,
    );
    expect(htmlDegraded).toContain(">Signed in<");
    expect(htmlDegraded).toContain(">SSO<");

    const htmlNoMode = renderToStaticMarkup(
      <AppTopBar
        {...baseTopBarProps}
        accountSignedIn={true}
        profileUser={null}
        initialProfileMenuOpen={true}
      />,
    );
    expect(htmlNoMode).toContain(">Account<");
  });

  it("computes initials and auth-mode labels cleanly", () => {
    expect(profileInitials("kit")).toBe("K");
    expect(profileInitials("alice_dev")).toBe("AD");
    expect(profileInitials("  ")).toBe("");
    expect(formatAuthModeLabel("multi_user")).toBe("multi-user");
    expect(formatAuthModeLabel("oidc")).toBe("SSO");
    expect(formatAuthModeLabel("token")).toBe("token");
    expect(formatAuthModeLabel("loopback")).toBe("local");
    expect(formatAuthModeLabel(undefined)).toBeNull();
  });

  it("wires Escape/outside-click close, #settings/account routing, sign-out, and setupStatus refresh", () => {
    expect(appTopBarSource).toContain('ev.key === "Escape"');
    expect(appTopBarSource).toContain("profileWrapRef.current");
    expect(appTopBarSource).toContain('"#settings/account"');
    // Wave 3.9 (Track D1): Phone Pairing routes to Account & Security, NOT
    // the MCP section — no #settings/mcp fallback remains in the top bar.
    expect(appTopBarSource).not.toContain('"#settings/mcp"');
    expect(appSource).toContain('"account"');
    expect(appSource).toContain("handleTopBarSignOut");
    expect(appSource).toContain("api.logout()");
    expect(appSource).toContain("handleAccountSignedOut()");
    expect(appSource).toContain("onAccountCreated=");
    expect(appSource).toContain('auth_mode: "multi_user"');
    expect(appSource).toMatch(/api\s*\.\s*authMe\(\)/);
  });
});
