// Settings-view DOM pass: the profile form's cancel and the hash-route back
// button.
//
// Runs the real line: a live cmd/workbench-server, the built web/ shell in
// headless chromium. The profile section only renders behind the desktop
// bridge, so the test stubs window.workbenchDesktop with an in-memory
// profile store before the app loads. Asserts, in order: the settings view
// renders at #settings; "edit" fills the form from the profile; "cancel"
// clears every field and flips the label back to "Add profile" (the form
// stays rendered — it is always present, so cancel must reset, not hide);
// "back" clears the hash and unmounts the settings view.
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7841;
const BASE = `http://127.0.0.1:${SERVER_PORT}`;

function goBin() {
  const candidates = [
    process.env.GO,
    path.join(os.homedir(), "sdk", "go", "bin", "go"),
    path.join(os.homedir(), "sdk", "go1.26.0", "bin", "go"),
    "go",
  ].filter(Boolean);
  for (const c of candidates) {
    try {
      execFileSync(c, ["version"], { stdio: "ignore" });
      return c;
    } catch (_) {
      // try next
    }
  }
  test.fail(true, "no go toolchain found; set GO to the go binary");
  return "go";
}

function waitForPort(port, timeoutMs) {
  const deadline = Date.now() + timeoutMs;
  return new Promise((resolve, reject) => {
    const tryOnce = () => {
      const sock = net.connect(port, "127.0.0.1");
      sock.once("connect", () => {
        sock.destroy();
        resolve();
      });
      sock.once("error", () => {
        sock.destroy();
        if (Date.now() > deadline) {
          reject(new Error(`port ${port} not up after ${timeoutMs}ms`));
        } else {
          setTimeout(tryOnce, 100);
        }
      });
    };
    tryOnce();
  });
}

async function startServer(go) {
  let binDir = null;
  let serverBin = process.env.WORKBENCH_BIN;
  if (!serverBin) {
    binDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-settings-bin-"));
    serverBin = path.join(binDir, "workbench-server");
    execFileSync(go, ["build", "-o", serverBin, "./cmd/workbench-server"], {
      cwd: REPO,
      stdio: "pipe",
    });
  }
  const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-settings-data-"));
  const env = {
    ...process.env,
    HIRDFORGE_WORKBENCH_HOST: "127.0.0.1",
    HIRDFORGE_WORKBENCH_PORT: String(SERVER_PORT),
    HIRDFORGE_WORKBENCH_MODELS: "qwen",
    HIRDFORGE_WORKBENCH_MODEL: "qwen",
    HIRDFORGE_WORKBENCH_DATA_DIR: dataDir,
  };
  const proc = spawn(serverBin, [], { env, stdio: "pipe" });
  proc.stdout.on("data", () => {});
  proc.stderr.on("data", () => {});
  await waitForPort(SERVER_PORT, 15000);
  return { proc, dataDir, binDir };
}

// The desktop bridge stub: an in-memory profile store. The renderer only
// ever sees token_ref (never the token), mirroring the real bridge.
const STUB_PROFILE = {
  name: "stub-profile",
  url: "https://stub.example:8443",
  token_ref: "keychain:stub",
  server_id: "stub-server",
  tls_fingerprint: "aa:bb:cc",
  active: false,
};

function bridgeInitScript() {
  return `
    window.workbenchDesktop = {
      version: "stub",
      mode: "local",
      listProfiles: async () => ({
        active: null,
        profiles: [${JSON.stringify(STUB_PROFILE)}],
      }),
      createProfile: async (args) => {
        throw new Error("createProfile must not be called in this test");
      },
      editProfile: async (args) => {
        throw new Error("editProfile must not be called in this test");
      },
      deleteProfile: async () => true,
      setActiveProfile: async () => true,
    };
  `;
}

let server;
const consoleErrors = [];

test.beforeAll(async () => {
  const go = process.env.WORKBENCH_BIN ? null : goBin();
  server = await startServer(go);
});

test.afterAll(async () => {
  if (server) server.proc.kill("SIGKILL");
});

test("profile form: edit fills, cancel clears, back unmounts", async ({
  page,
}) => {
  page.on("pageerror", (err) => consoleErrors.push(String(err)));
  page.on("console", (msg) => {
    if (msg.type() === "error") consoleErrors.push(msg.text());
  });
  await page.addInitScript(bridgeInitScript());

  // The hash route drives the settings view (the shell early-returns it).
  await page.goto(`${BASE}/#settings`);
  const view = page.locator("[data-settings-view]");
  await expect(view).toBeVisible();

  // The profile list renders from the bridge; the form is always present.
  const row = page.locator(`[data-profile-row="${STUB_PROFILE.name}"]`);
  await expect(row).toBeVisible();
  const form = page.locator("[data-profile-form]");
  await expect(form).toBeVisible();
  const label = form.locator(".label");
  await expect(label).toHaveText("Add profile");

  // Edit: the form fills from the profile and the label names it.
  await row.locator("button", { hasText: "edit" }).click();
  await expect(label).toHaveText(`Edit "${STUB_PROFILE.name}"`);
  await expect(page.locator("[data-profile-name]")).toHaveValue(STUB_PROFILE.name);
  await expect(page.locator("[data-profile-url]")).toHaveValue(STUB_PROFILE.url);

  // Cancel: the form stays rendered (always-present by design) but every
  // field resets and the label flips back to "Add profile".
  await page.locator("[data-profile-cancel]").click();
  await expect(form).toBeVisible();
  await expect(label).toHaveText("Add profile");
  await expect(page.locator("[data-profile-name]")).toHaveValue("");
  await expect(page.locator("[data-profile-url]")).toHaveValue("");
  await expect(page.locator("[data-profile-token]")).toHaveValue("");
  await expect(page.locator("[data-profile-ca]")).toHaveValue("");

  // Back: the hash clears and the settings view unmounts (the main shell
  // renders again).
  await page.locator("[data-settings-back]").click();
  await expect(view).toHaveCount(0);
  await expect(page.locator("[data-rail]")).toBeVisible();
  expect(await page.evaluate(() => window.location.hash)).toBe("");

  expect(consoleErrors).toEqual([]);
});

test("reauth round-trip: returns to chat, clears stale auth banner, and hardens token inputs against autofill", async ({
  page,
}) => {
  const errs = [];
  page.on("pageerror", (err) => errs.push(String(err)));
  page.on("console", (msg) => {
    if (msg.type() === "error") errs.push(msg.text());
  });

  // Create a real project & thread on the live server so sidebar/thread routing
  // is completely authentic; stub only the Antigravity harness + messages view
  // + OAuth auth flow so the test runs offline without real Google credentials.
  const projDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-reauth-proj-"));
  execFileSync("git", ["init"], { cwd: projDir, stdio: "ignore" });
  fs.writeFileSync(path.join(projDir, "README.md"), "reauth fixture\n");
  execFileSync("git", ["add", "-A"], { cwd: projDir, stdio: "ignore" });
  execFileSync("git", ["-c", "user.email=fixture@example", "-c", "user.name=fixture", "commit", "-m", "fixture"], { cwd: projDir, stdio: "ignore" });
  const projRes = await page.request.post(`${BASE}/api/v1/projects`, {
    data: { path: projDir },
  });
  expect(projRes.ok()).toBeTruthy();
  const proj = await projRes.json();

  const thrRes = await page.request.post(`${BASE}/api/v1/projects/${proj.id}/threads`, {
    data: { title: "Reauth UX thread" },
  });
  expect(thrRes.ok()).toBeTruthy();
  const thr = await thrRes.json();

  let reauthed = false;
  await page.route("**/api/v1/harnesses", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify([
        {
          id: "native",
          name: "Workbench (native)",
          driver: "native",
          available: true,
        },
        {
          id: "antigravity",
          name: "Antigravity",
          driver: "acp",
          available: true,
          reauth_mode: "oauth",
          auth_configured: reauthed,
          auth_storage: "harness-state/antigravity/.gemini/antigravity-cli/antigravity-oauth-token",
        },
      ]),
    });
  });

  await page.route(`**/api/v1/threads/${thr.id}/messages`, async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        thread_id: thr.id,
        messages: [
          {
            id: "m_user_1",
            turn_id: "turn_auth_1",
            role: "user",
            text: "hello antigravity",
            created_at: "2026-11-27T11:00:00Z",
          },
        ],
        turns: [
          {
            id: "turn_auth_1",
            session_id: "s_auth_1",
            endpoint_id: "ep_1",
            model: "gemini-4",
            effort: null,
            access_mode: "unmanaged",
            state: "error",
            started_at: "2026-11-27T11:00:00Z",
            finished_at: "2026-11-27T11:00:02Z",
            tool_lines: [],
            harness_id: "antigravity",
            harness_version: "1.0.0",
            error: "Antigravity authenticate (oauth-personal): invalid_grant: Token has been expired or revoked",
            auth_expired: !reauthed,
          },
        ],
      }),
    });
  });

  await page.route("**/api/v1/harnesses/antigravity/auth/start", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        session_id: "hauth_test_123",
        harness_id: "antigravity",
        status: "awaiting_callback",
        auth_url: "https://accounts.google.com/o/oauth2/v2/auth?client_id=test",
        hint: "Paste the callback URL or authorization code below.",
        started_at: "2026-11-27T11:01:00Z",
      }),
    });
  });

  await page.route("**/api/v1/harnesses/antigravity/auth/complete", async (route) => {
    reauthed = true;
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        session_id: "hauth_test_123",
        harness_id: "antigravity",
        status: "completed",
        started_at: "2026-11-27T11:01:00Z",
      }),
    });
  });

  await page.goto(`${BASE}/#thread/${encodeURIComponent(thr.id)}`);
  const banner = page.locator('[data-turn-auth-expired="antigravity"]');
  await expect(banner).toBeVisible();

  // Clicking the re-auth CTA opens Settings directly on the Harnesses tab with
  // the origin thread preserved and the Back-to-chat button visible.
  await page.locator('[data-turn-reauth-link="antigravity"]').click();
  await expect(page.locator("[data-settings-view]")).toBeVisible();
  const hash = await page.evaluate(() => window.location.hash);
  expect(hash).toContain("#settings/harnesses?");
  expect(hash).toContain("reauth=antigravity");
  expect(hash).toContain(`thread=${encodeURIComponent(thr.id)}`);

  const backBtn = page.locator("[data-settings-back]");
  await expect(backBtn).toBeVisible();
  await expect(backBtn).toContainText("Back to chat");

  // OAuth callback input must avoid type="password" (which triggers Chrome
  // password-manager autofill) and instead mask via CSS class .secret-masked.
  const input = page.locator('[data-harness-reauth-input="antigravity"]');
  await expect(input).toBeVisible();
  await expect(input).toHaveAttribute("type", "text");
  await expect(input).toHaveClass(/secret-masked/);
  await expect(input).toHaveAttribute("autocomplete", "off");
  await expect(input).toHaveAttribute("data-1p-ignore", "true");
  await expect(input).toHaveAttribute("data-lpignore", "true");
  await expect(input).toHaveAttribute("data-bwignore", "true");
  await expect(input).toHaveAttribute("data-form-type", "other");
  expect(await input.getAttribute("name")).toBe("wb-opaque-hauth_test_123");

  // Show/Hide toggles visual masking while keeping type="text".
  const panel = page.locator('[data-harness-reauth-panel="antigravity"]');
  await panel.getByRole("button", { name: "show" }).click();
  await expect(input).not.toHaveClass(/secret-masked/);
  await panel.getByRole("button", { name: "hide" }).click();
  await expect(input).toHaveClass(/secret-masked/);

  // Complete sign-in and use the prominent Return to chat CTA.
  await input.fill("4/0A-fake-auth-code");
  await page.locator('[data-harness-reauth-submit="antigravity"]').click();

  const returnBtn = page.locator('[data-harness-reauth-return="antigravity"]');
  await expect(returnBtn).toBeVisible();
  await returnBtn.click();

  // Back in chat: Settings unmounted, hash cleared, stale auth banner gone,
  // historical error preserved.
  await expect(page.locator("[data-settings-view]")).toHaveCount(0);
  await expect(page.locator("[data-turn-error]")).toBeVisible();
  await expect(banner).toHaveCount(0);
  expect(await page.evaluate(() => window.location.hash)).toBe("");

  expect(errs).toEqual([]);
});

// Settings is mounted outside the shell, so nothing bounded its height: on a
// screen shorter than its content it grew past the viewport, and since the
// page itself never scrolls the lower sections (harness re-auth among them)
// could not be reached on a phone.
test("settings scrolls inside the viewport on a phone-sized screen", async ({ browser }) => {
  const context = await browser.newContext({
    viewport: { width: 390, height: 780 },
    isMobile: true,
    hasTouch: true,
  });
  const page = await context.newPage();
  try {
    await page.goto(`${BASE}/#settings`);
    const view = page.locator("[data-settings-view]");
    await expect(view).toBeVisible();

    const before = await view.evaluate((el) => ({
      client: el.clientHeight,
      scroll: el.scrollHeight,
      viewport: window.innerHeight,
    }));
    // The view is no taller than the screen, and its content overflows it.
    expect(before.client).toBeLessThanOrEqual(before.viewport);
    expect(before.scroll).toBeGreaterThan(before.client);

    // The last section starts below the fold and can be scrolled into view.
    const last = page.locator("[data-settings-view] .card").last();
    const lastBottom = async () => (await last.boundingBox()).y + (await last.boundingBox()).height;
    expect(await lastBottom()).toBeGreaterThan(before.viewport);
    await view.evaluate((el) => el.scrollTo(0, el.scrollHeight));
    await expect.poll(lastBottom).toBeLessThanOrEqual(before.viewport);
  } finally {
    await context.close();
  }
});
