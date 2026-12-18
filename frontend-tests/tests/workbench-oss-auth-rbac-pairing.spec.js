// Wave 1–3 OSS E2E: multi-user auth, RBAC, and phone pairing.
//
// A live cmd/workbench-server in MULTI-USER mode: an isolated temp data dir,
// an empty HIRDFORGE_WORKBENCH_TOKEN, and a SecretKey set (both arm the
// multi-user stack per auth_multiuser.go — with zero users the server reports
// needs_setup and the shell renders the FirstRunWizard). The proofs, in order:
//
//   - the wizard renders at zero users; creating the owner account in the real
//     browser signs the shell in (setup issues the session cookies itself);
//   - logout kills the session; a wrong password is rejected (401) and the
//     right password signs back in;
//   - RBAC: the owner creates a viewer; the viewer's POST /api/v1/users is a
//     403 (requireUserManager) and its session cannot reach user management;
//   - phone pairing: the owner generates a pairing QR in Settings; the inline
//     <svg> carries zero <script> tags; a FRESH browser context opens
//     /pair#token=<raw>, the one-shot token redeems (200), the URL hash is
//     scrubbed, the session cookie works — and replaying the same token fails
//     (401).
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const fs = require("fs");
const os = require("os");
const path = require("path");
const { waitForPort, cookieValue } = require("../helpers/oss-stubs");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7922;
const BASE = `http://127.0.0.1:${SERVER_PORT}`;
const OWNER_USER = "ossowner";
const OWNER_PASS = "owner-pass-123";
const VIEWER_USER = "ossviewer";
const VIEWER_PASS = "viewer-pass-123";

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

async function startServer(go) {
  let binDir = null;
  let serverBin = process.env.WORKBENCH_BIN;
  if (!serverBin) {
    binDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-oss-auth-bin-"));
    serverBin = path.join(binDir, "workbench-server");
    execFileSync(go, ["build", "-o", serverBin, "./cmd/workbench-server"], {
      cwd: REPO,
      stdio: "pipe",
    });
  }
  const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-oss-auth-data-"));
  const env = {
    ...process.env,
    HIRDFORGE_WORKBENCH_HOST: "127.0.0.1",
    HIRDFORGE_WORKBENCH_PORT: String(SERVER_PORT),
    HIRDFORGE_WORKBENCH_MODELS: "qwen",
    HIRDFORGE_WORKBENCH_MODEL: "qwen",
    HIRDFORGE_WORKBENCH_DATA_DIR: dataDir,
    // Multi-user arms from an empty token + a configured SecretKey.
    HIRDFORGE_WORKBENCH_TOKEN: "",
    HIRDFORGE_WORKBENCH_SECRET_KEY: "oss-e2e-secret-key-not-a-real-credential",
    HIRDFORGE_WORKBENCH_TLS_CERT: "",
    HIRDFORGE_WORKBENCH_TLS_KEY: "",
  };
  const proc = spawn(serverBin, [], { env, stdio: "pipe" });
  proc.stdout.on("data", () => {});
  proc.stderr.on("data", () => {});
  await waitForPort(SERVER_PORT, 20000);
  return { proc, dataDir, binDir };
}

// API-level request helpers carrying the session cookie (+ the CSRF echo the
// server demands on every state-changing cookie-authed request).
async function apiRequest(method, pathname, { cookies = "", csrf = "", body } = {}) {
  const headers = { "content-type": "application/json" };
  if (cookies) headers.cookie = cookies;
  if (csrf) headers["x-csrf-token"] = csrf;
  const res = await fetch(`${BASE}${pathname}`, {
    method,
    headers,
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const text = await res.text();
  let json = null;
  try {
    json = text ? JSON.parse(text) : null;
  } catch (_) {
    json = text;
  }
  return { status: res.status, json, headers: res.headers };
}

function sessionCookies(setCookie) {
  const user = cookieValue(setCookie, "wb_muser");
  const csrf = cookieValue(setCookie, "wb_mcsrf");
  return { user, csrf, cookie: `wb_muser=${user}; wb_mcsrf=${csrf}` };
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

test("first-run wizard creates the owner; logout/login; viewer RBAC; pairing QR lifecycle", async ({
  browser,
}) => {
  // Zero users: the setup probe reports needs_setup and the shell renders
  // the FirstRunWizard.
  const statusRes = await apiRequest("GET", "/api/v1/setup/status");
  expect(statusRes.status).toBe(200);
  expect(statusRes.json.needs_setup).toBe(true);

  const page = await browser.newPage();
  page.on("pageerror", (err) => consoleErrors.push(String(err)));
  page.on("console", (msg) => {
    if (msg.type() === "error" && !/409|502|Failed to load resource/.test(msg.text())) {
      consoleErrors.push(msg.text());
    }
  });
  await page.goto(BASE);

  // The wizard renders at zero users.
  const wizard = page.locator("[data-first-run-wizard]");
  await expect(wizard).toBeVisible({ timeout: 15000 });
  await expect(page.locator("[data-frw-step='account']")).toHaveAttribute(
    "aria-current",
    "step",
  );

  // Create the initial owner account in the real browser. Setup signs the
  // owner straight in (session + CSRF cookies), so the shell is authenticated
  // right after.
  await page.locator("[data-frw-username]").fill(OWNER_USER);
  await page.locator("[data-frw-password]").fill(OWNER_PASS);
  await page.locator("[data-frw-create-account]").click();

  // The wizard advances to the provider step (setup succeeded), and the
  // session cookie is live: /api/v1/auth/me answers the owner.
  await expect(page.locator("[data-frw-provider-step]")).toBeVisible({
    timeout: 15000,
  });
  const meRes = await apiRequest("GET", "/api/v1/auth/me", {
    cookies: await cookieJar(page),
  });
  expect(meRes.status).toBe(200);
  expect(meRes.json.authenticated).toBe(true);
  expect(meRes.json.username).toBe(OWNER_USER);
  expect(meRes.json.role).toBe("owner");

  // Finish the wizard so the shell is fully dismissed for the pairing card.
  await page.locator("[data-frw-provider-next]").click();
  await expect(page.locator("[data-frw-phone-step]")).toBeVisible();
  await page.locator("[data-frw-done]").click();
  await expect(page.locator("[data-first-run-wizard]")).toHaveCount(0);

  // Logout: the session row dies and both cookies clear.
  const ownerCookies = await cookieJar(page);
  const ownerCsrf = cookieFrom(ownerCookies, "wb_mcsrf");
  const logoutRes = await apiRequest("POST", "/api/v1/auth/logout", {
    cookies: ownerCookies,
    csrf: ownerCsrf,
  });
  expect(logoutRes.status).toBe(200);
  const afterLogout = await apiRequest("GET", "/api/v1/auth/me", {
    cookies: ownerCookies,
  });
  expect(afterLogout.status).toBe(401);

  // Wrong password rejected, right password accepted (Argon2id verify).
  const badLogin = await apiRequest("POST", "/api/v1/auth/login", {
    body: { username: OWNER_USER, password: "definitely-wrong" },
  });
  expect(badLogin.status).toBe(401);
  const goodLogin = await apiRequest("POST", "/api/v1/auth/login", {
    body: { username: OWNER_USER, password: OWNER_PASS },
  });
  expect(goodLogin.status).toBe(200);
  const owner = sessionCookies(goodLogin.headers.getSetCookie());
  expect(owner.user).toBeTruthy();

  // RBAC: the owner creates a viewer account.
  const createUser = await apiRequest("POST", "/api/v1/users", {
    cookies: owner.cookie,
    csrf: owner.csrf,
    body: { username: VIEWER_USER, password: VIEWER_PASS, role: "viewer" },
  });
  expect(createUser.status).toBe(201);
  expect(createUser.json.role).toBe("viewer");

  // The viewer logs in and is refused user management (403 at the
  // requireUserManager gate — both the create and the list surface).
  const viewerLogin = await apiRequest("POST", "/api/v1/auth/login", {
    body: { username: VIEWER_USER, password: VIEWER_PASS },
  });
  expect(viewerLogin.status).toBe(200);
  const viewer = sessionCookies(viewerLogin.headers.getSetCookie());
  expect(viewer.user).toBeTruthy();
  const viewerCreate = await apiRequest("POST", "/api/v1/users", {
    cookies: viewer.cookie,
    csrf: viewer.csrf,
    body: { username: "nope", password: "another-pass-1", role: "viewer" },
  });
  expect(viewerCreate.status).toBe(403);
  const viewerList = await apiRequest("GET", "/api/v1/users", {
    cookies: viewer.cookie,
  });
  expect(viewerList.status).toBe(403);

  // Phone pairing: the owner's browser session signs back in (the shell's
  // cookies were cleared by the logout above), then the pairing QR is
  // generated from Settings.
  await page.evaluate(
    async ([user, pass]) => {
      const resp = await fetch("/api/v1/auth/login", {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({ username: user, password: pass }),
      });
      if (!resp.ok) throw new Error(`login failed: ${resp.status}`);
    },
    [OWNER_USER, OWNER_PASS],
  );
  await page.goto(`${BASE}/#settings/account`);
  const pairCard = page.locator("[data-phone-pairing-card]");
  await expect(pairCard).toBeVisible({ timeout: 15000 });
  await pairCard.locator("[data-pair-generate]").click();
  await expect(pairCard.locator("[data-pair-active]")).toBeVisible({
    timeout: 15000,
  });

  // The QR is a structured inline <svg> with zero <script> tags — the
  // server-rendered qr_svg is never injected as HTML.
  const qr = pairCard.locator("[data-pair-qr]");
  await expect(qr).toBeVisible();
  await expect(qr).toHaveAttribute("aria-label", "phone pairing QR code");
  const scriptCount = await qr.locator("script").count();
  expect(scriptCount).toBe(0);

  // Mint a fresh pairing challenge through the owner's session and take the
  // RAW token (the QR encodes the same link; the API response carries it).
  const pairRes = await apiRequest("POST", "/api/v1/auth/pair/create", {
    cookies: owner.cookie,
    csrf: owner.csrf,
    body: {},
  });
  expect(pairRes.status).toBe(200);
  const rawToken = pairRes.json.token;
  expect(rawToken).toBeTruthy();
  expect(pairRes.json.pairing_url).toContain(`/pair#token=${rawToken}`);

  // A FRESH browser context (no cookies) opens the pairing deep link: the
  // SPA scrubs the hash, redeems the one-shot token, and lands signed in.
  const phone = await browser.newContext();
  const phonePage = await phone.newPage();
  await phonePage.goto(`${BASE}/pair#token=${rawToken}`);
  // The SPA scrubs the hash with history.replaceState (the token never
  // survives in the bar) and then navigates to "/" once the one-shot token
  // redeems. waitForURL rides the CDP channel, so the navigation that
  // destroys the page execution context cannot break the wait.
  await phonePage.waitForURL(`${BASE}/`, { timeout: 20000 });
  // The session cookie works: it appears from the redeem, and the cookie
  // list rides the CDP channel so navigation cannot break the poll.
  await expect
    .poll(
      async () => {
        const cookies = await phonePage.context().cookies();
        return cookies.some((c) => c.name === "wb_muser");
      },
      { timeout: 20000 },
    )
    .toBe(true);
  // The URL hash is scrubbed to "" (the token never survives in the bar).
  // page.url() rides the CDP channel, so the SPA's post-login re-navigation
  // (which briefly destroys the page execution context) cannot break the wait.
  await expect
    .poll(async () => !phonePage.url().includes("#token="), {
      timeout: 10000,
    })
    .toBe(true);
  const phoneCookies = (await phonePage.context().cookies()).map(
    (c) => `${c.name}=${c.value}`,
  );
  const phoneMe = await apiRequest("GET", "/api/v1/auth/me", {
    cookies: phoneCookies.join("; "),
  });
  expect(phoneMe.status).toBe(200);
  expect(phoneMe.json.username).toBe(OWNER_USER);
  await phone.close();

  // Replay: the same token is consumed — a second redeem is a clean 401.
  const replay = await apiRequest("POST", "/api/v1/auth/pair/redeem", {
    body: { token: rawToken },
  });
  expect(replay.status).toBe(401);

  expect(consoleErrors).toEqual([]);
  await page.close();
});

// The browser's cookie jar for one origin, as a Cookie header string.
async function cookieJar(page) {
  const cookies = await page.context().cookies();
  return cookies.map((c) => `${c.name}=${c.value}`).join("; ");
}

function cookieFrom(jarString, name) {
  for (const part of jarString.split(";")) {
    const [k, ...v] = part.trim().split("=");
    if (k === name) return v.join("=");
  }
  return "";
}