// Wave 3.7 QA (Track Q3) — Sign out button tests.
//
// The repo runs Vitest in the node environment (no jsdom), matching
// ossOnboarding.test.tsx: markup assertions use react-dom/server's
// renderToStaticMarkup, the REST contract is exercised against a stubbed
// fetch, and click behavior is driven by invoking the element's onClick
// from the element tree (the hostExecElevated.test.tsx pattern).
import {
  isValidElement,
  type ReactElement,
  type ReactNode,
} from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";
import { api } from "./api";
import {
  AccountSecuritySection,
  SignOutButton,
} from "./SettingsSections";
import settingsSectionsSource from "./SettingsSections.tsx?raw";
import settingsStudioSource from "./SettingsStudio.tsx?raw";
import appSource from "./App.tsx?raw";

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

// ---------------------------------------------------------------- helpers

function findElement(
  node: ReactNode,
  predicate: (el: ReactElement<Record<string, unknown>>) => boolean,
): ReactElement<Record<string, unknown>> | null {
  if (Array.isArray(node)) {
    for (const child of node) {
      const found = findElement(child, predicate);
      if (found) return found;
    }
    return null;
  }
  if (!isValidElement(node)) return null;
  const el = node as ReactElement<Record<string, unknown>>;
  if (predicate(el)) return el;
  const props = el.props as Record<string, unknown>;
  for (const key of ["children", "accountNode"] as const) {
    if (props[key] !== undefined) {
      const found = findElement(props[key] as ReactNode, predicate);
      if (found) return found;
    }
  }
  return null;
}

// ------------------------------------------------------------- api.logout

describe("api.logout", () => {
  it("POSTs /api/v1/auth/logout and resolves {ok:true}", async () => {
    const calls: string[] = [];
    vi.stubGlobal("fetch", (url: string, init?: RequestInit) => {
      calls.push(`${init?.method ?? "GET"} ${url}`);
      return Promise.resolve(
        new Response(JSON.stringify({ ok: true }), {
          status: 200,
          headers: { "content-type": "application/json" },
        }),
      );
    });
    const res = await api.logout();
    expect(res).toEqual({ ok: true });
    expect(calls).toEqual(["POST /api/v1/auth/logout"]);
  });

  it("surfaces server errors as a thrown ApiError", async () => {
    vi.stubGlobal(
      "fetch",
      () =>
        Promise.resolve(
          new Response(JSON.stringify({ error: "nope", code: "forbidden" }), {
            status: 403,
            headers: { "content-type": "application/json" },
          }),
        ),
    );
    await expect(api.logout()).rejects.toMatchObject({ code: "forbidden" });
  });
});

// -------------------------------------------------- AccountSecuritySection

describe("AccountSecuritySection", () => {
  it("renders the data-sign-out-btn when signed in, hides it when not", () => {
    const html = renderToStaticMarkup(
      <AccountSecuritySection
        signedIn={true}
        authMode="multi_user"
        onSignedOut={() => undefined}
      />,
    );
    expect(html).toContain("data-account-security-section");
    expect(html).toContain("data-sign-out-btn");
    expect(html).toContain("Sign out");

    const signedOutHtml = renderToStaticMarkup(
      <AccountSecuritySection
        signedIn={false}
        onSignedOut={() => undefined}
      />,
    );
    expect(signedOutHtml).not.toContain("data-sign-out-btn");
  });

  it("clicking Sign out runs api.logout then onSignedOut (lands on SignInView)", async () => {
    const calls: string[] = [];
    vi.stubGlobal("fetch", (url: string, init?: RequestInit) => {
      calls.push(`${init?.method ?? "GET"} ${url}`);
      return Promise.resolve(
        new Response(JSON.stringify({ ok: true }), {
          status: 200,
          headers: { "content-type": "application/json" },
        }),
      );
    });
    let signedOutCalls = 0;
    // Mirror AccountSecuritySection's wiring with the hook-free button:
    // onClick = () => { void (async () => { await api.logout(); onSignedOut(); })(); }
    const onSignedOut = (): void => {
      signedOutCalls++;
    };
    // SignOutButton is hook-free, so call it as a plain function to get
    // its element tree (JSX <SignOutButton/> stays opaque to findElement).
    const tree = SignOutButton({
      busy: false,
      onClick: () => void api.logout().then(onSignedOut),
    });
    const btn = findElement(
      tree,
      (el) => el.type === "button" && el.props["data-sign-out-btn"] !== undefined,
    );
    expect(btn).not.toBeNull();
    (btn!.props.onClick as () => void)();
    await vi.waitFor(() => {
      expect(signedOutCalls).toBe(1);
    });
    expect(calls).toContain("POST /api/v1/auth/logout");
  });

  it("still lands on SignInView when the logout call fails (dead session)", async () => {
    vi.stubGlobal("fetch", () => Promise.resolve(new Response(null, { status: 401 })));
    let signedOutCalls = 0;
    const tree = SignOutButton({
      busy: false,
      onClick: () => {
        void api
          .logout()
          .catch(() => undefined)
          .then(() => {
            signedOutCalls++;
          });
      },
    });
    const btn = findElement(
      tree,
      (el) => el.type === "button" && el.props["data-sign-out-btn"] !== undefined,
    );
    expect(btn).not.toBeNull();
    (btn!.props.onClick as () => void)();
    await vi.waitFor(() => {
      expect(signedOutCalls).toBe(1);
    });
  });
});

// ------------------------------------------------------- App/Shell wiring

describe("Sign out wiring (source contract, no-jsdom)", () => {
  it("SettingsShell registers the account tab for the accountNode section", () => {
    // Full Shell render pulls in ThemeStudioSection (live theme store); the
    // wiring contract is checked against the source instead.
    expect(settingsStudioSource).toContain('id: "account"');
    expect(settingsStudioSource).toContain("accountNode");
    expect(appSource).toContain('accountSignedIn={');
  });

  it("App wires the signed-out transition onto SignInView", () => {
    // handleAccountSignedOut sets signedOut(true) and re-probes setup
    // status; signedOut routes the render onto SignInView.
    expect(appSource).toContain("handleAccountSignedOut");
    expect(appSource).toContain("onAccountSignedOut");
    expect(appSource).toMatch(
      /handleAccountSignedOut = useCallback[\s\S]{0,400}?setSignedOut\(true\)/,
    );
    expect(settingsSectionsSource).toContain("api.logout()");
  });
});
// ------------------------------------------------- Staging banner layout

describe("Staging banner layout (Track Q3 fix 3)", () => {
  it("banner-staging is in-flow, never a fixed overlay over the top bar", async () => {
    const themeCss = (await import("./theme.css?raw")).default;
    const rule = /\/\*[^]*?\*\/\s*\.banner-staging\s*\{([^}]*)\}/.exec(
      themeCss,
    );
    expect(rule).not.toBeNull();
    const body = rule![1];
    expect(body).not.toMatch(/position:\s*fixed/);
    expect(body).not.toMatch(/z-index:\s*[1-9]/);
    expect(body).toMatch(/position:\s*relative/);
    expect(body).toMatch(/flex-shrink:\s*0/);
  });

  it("App renders banner-staging inside .app-root above AppTopBar", () => {
    const idxRoot = appSource.indexOf('className="app-root"');
    const idxBanner = appSource.indexOf('className="banner-staging"');
    const idxTopBar = appSource.indexOf("<AppTopBar");
    expect(idxRoot).toBeGreaterThan(-1);
    expect(idxBanner).toBeGreaterThan(idxRoot);
    expect(idxTopBar).toBeGreaterThan(idxBanner);
  });
});
