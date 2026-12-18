// Mobile 390x844 (iPhone 12/13/14/15) & PWA verification spec.
//
// Boots a live cmd/workbench-server + stub voice server, loads the built web/
// shell in headless Chromium with a 390x844 touch viewport in both dark and
// light color schemes, and asserts across Projects, Chat, Tomtes Inspector,
// Tomtes Stage, and Settings:
//   - zero horizontal overflow (documentElement.scrollWidth <= innerWidth)
//   - VoiceControls 4-segment bar + picker fit cleanly with >= 40px touch targets
//   - all text inputs / textareas / selects use font-size >= 16px (no iOS zoom)
//   - composer stays visible within the viewport
//   - PWA manifest & icons return HTTP 200 with proper Content-Type
//   - zero console or page errors
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const http = require("http");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7855;
const VOICE_PORT = 7856;
const BASE = `http://127.0.0.1:${SERVER_PORT}`;

function goBin() {
  const candidates = [
    process.env.GO,
    "/usr/local/go/bin/go",
    path.join(os.homedir(), "sdk", "go", "bin", "go"),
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

function startStubVoice() {
  const server = http.createServer((req, res) => {
    if (req.url === "/health") {
      res.writeHead(200, { "content-type": "application/json" });
      res.end(
        JSON.stringify({
          status: "ok",
          stt_loaded: true,
          tts_loaded: true,
          tts_backend: "kokoro",
          tts_default_voice: "af_heart",
        }),
      );
      return;
    }
    if (req.url === "/v1/audio/voices") {
      res.writeHead(200, { "content-type": "application/json" });
      res.end(
        JSON.stringify({
          kokoro: [
            { id: "af_heart", label: "Heart (Kokoro)" },
            { id: "am_fenrir", label: "Fenrir (Kokoro)" },
          ],
          orpheus: [{ id: "tara", label: "Tara (Orpheus)" }],
        }),
      );
      return;
    }
    res.writeHead(404);
    res.end();
  });
  return new Promise((resolve) =>
    server.listen(VOICE_PORT, "127.0.0.1", () => resolve(server)),
  );
}

async function startServer(go) {
  let binDir = null;
  let serverBin = process.env.WORKBENCH_BIN;
  if (!serverBin) {
    binDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-mob-bin-"));
    serverBin = path.join(binDir, "workbench-server");
    execFileSync(go, ["build", "-o", serverBin, "./cmd/workbench-server"], {
      cwd: REPO,
      stdio: "pipe",
    });
  }
  const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-mob-data-"));
  const env = {
    ...process.env,
    HIRDFORGE_WORKBENCH_HOST: "127.0.0.1",
    HIRDFORGE_WORKBENCH_PORT: String(SERVER_PORT),
    HIRDFORGE_WORKBENCH_MODELS: "qwen",
    HIRDFORGE_WORKBENCH_MODEL: "qwen",
    HIRDFORGE_WORKBENCH_DATA_DIR: dataDir,
    HIRDFORGE_WORKBENCH_VOICE_URL: `http://127.0.0.1:${VOICE_PORT}`,
    // The operator host may export TLS_CERT/TLS_KEY; the test server is a
    // loopback plaintext instance, so strip both (a stray cert alone makes
    // it refuse to start; a pair makes it serve HTTPS while BASE is http).
    HIRDFORGE_WORKBENCH_TLS_CERT: "",
    HIRDFORGE_WORKBENCH_TLS_KEY: "",
  };
  const proc = spawn(serverBin, [], { env, stdio: "pipe" });
  proc.stdout.on("data", () => {});
  proc.stderr.on("data", () => {});
  await waitForPort(SERVER_PORT, 15000);
  return { proc, dataDir, binDir };
}

async function post(pathname, payload) {
  const res = await fetch(`${BASE}${pathname}`, {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify(payload),
  });
  if (res.status >= 300) {
    throw new Error(`POST ${pathname} -> ${res.status}: ${await res.text()}`);
  }
  return res.status === 204 ? null : res.json();
}

function mkRepo() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-mob-repo-"));
  execFileSync("git", ["init"], { cwd: dir, stdio: "pipe" });
  fs.writeFileSync(path.join(dir, "README.md"), "# mobile spec\n");
  execFileSync("git", ["add", "-A"], { cwd: dir, stdio: "pipe" });
  execFileSync(
    "git",
    ["-c", "user.email=fixture@example", "-c", "user.name=fixture", "commit", "-m", "fixture"],
    { cwd: dir, stdio: "pipe" },
  );
  return dir;
}

async function assertMobileView(page, label, opts = {}) {
  const metrics = await page.evaluate(async (expectComposer) => {
    const vw = window.innerWidth;
    const vh = window.innerHeight;
    const docSW = document.documentElement.scrollWidth;
    const bodySW = document.body.scrollWidth;

    const isVisible = (el) => {
      const cs = getComputedStyle(el);
      if (cs.display === "none" || cs.visibility === "hidden" || cs.opacity === "0") {
        return false;
      }
      const r = el.getBoundingClientRect();
      return r.width > 0 && r.height > 0;
    };

    const smallInputs = [];
    for (const el of document.querySelectorAll("input, textarea, select")) {
      if (!isVisible(el)) continue;
      if (el.closest(".rail:not(.drawer-open)")) continue;
      const type = (el.getAttribute("type") || "").toLowerCase();
      if (type === "checkbox" || type === "radio" || type === "file") continue;
      const fsPx = parseFloat(getComputedStyle(el).fontSize);
      if (fsPx < 16) {
        smallInputs.push({
          tag: el.tagName.toLowerCase(),
          cls: String(el.className || ""),
          fontSize: fsPx,
        });
      }
    }

    const vcIssues = [];
    for (const vc of document.querySelectorAll(".vc")) {
      if (!isVisible(vc)) continue;
      const bar = vc.querySelector(".vc-bar");
      if (bar) {
        const br = bar.getBoundingClientRect();
        if (br.right > vw + 1) vcIssues.push(`vc-bar right ${br.right} > ${vw}`);
        for (const btn of bar.querySelectorAll(".vc-btn")) {
          const r = btn.getBoundingClientRect();
          if (r.height < 40) vcIssues.push(`vc-btn ${btn.textContent.trim()} height ${r.height} < 40`);
          if (r.right > br.right + 1 || r.right > vw + 1) {
            vcIssues.push(`vc-btn ${btn.textContent.trim()} clipped right=${r.right} barRight=${br.right}`);
          }
        }
      }
      // The voice picker lives inside the Voice settings popover, which is
      // closed by default. Open it (click the ▾ trigger) so the popover and
      // its select are genuinely covered by mobile E2E, then assert them.
      const settingsBtn = vc.querySelector(".vc-settings");
      if (settingsBtn && settingsBtn.getAttribute("aria-expanded") === "false") {
        settingsBtn.click();
        // React re-renders asynchronously; wait a couple of frames so the
        // popover mounts before measuring.
        await new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)));
      }
      const sel = document.querySelector(".vc-pop .vc-select") || vc.querySelector(".vc-select");
      if (sel) {
        if (!isVisible(sel)) {
          vcIssues.push("vc-select hidden after opening Voice settings popover");
        } else {
          const sr = sel.getBoundingClientRect();
          if (sr.height < 40) vcIssues.push(`vc-select height ${sr.height} < 40`);
          if (sr.right > vw + 1) vcIssues.push(`vc-select right ${sr.right} > ${vw}`);
        }
        const font = Number.parseFloat(getComputedStyle(sel).fontSize);
        if (font < 16) vcIssues.push(`vc-select font-size ${font}px < 16`);
      }
      if (settingsBtn) settingsBtn.click(); // close the popover again
    }

    let composerBox = null;
    if (expectComposer) {
      const comp = document.querySelector(
        ".composer, .chat-composer, .tsg-composer, .tomte-talk-composer",
      );
      if (comp) {
        const r = comp.getBoundingClientRect();
        composerBox = { top: r.top, bottom: r.bottom, left: r.left, right: r.right, vh, vw };
      }
    }

    return { vw, vh, docSW, bodySW, smallInputs, vcIssues, composerBox };
  }, Boolean(opts.expectComposer));

  expect(metrics.docSW, `${label}: documentElement.scrollWidth`).toBeLessThanOrEqual(metrics.vw);
  expect(metrics.bodySW, `${label}: body.scrollWidth`).toBeLessThanOrEqual(metrics.vw);
  expect(metrics.smallInputs, `${label}: inputs < 16px`).toEqual([]);
  expect(metrics.vcIssues, `${label}: VoiceControls layout issues`).toEqual([]);
  if (opts.expectComposer) {
    expect(metrics.composerBox, `${label}: composer present`).not.toBeNull();
    expect(metrics.composerBox.bottom, `${label}: composer within viewport`).toBeLessThanOrEqual(
      metrics.composerBox.vh + 1,
    );
  }
}

let voiceServer;
let server;
const repos = [];

test.beforeAll(async () => {
  voiceServer = await startStubVoice();
  const go = process.env.WORKBENCH_BIN ? null : goBin();
  server = await startServer(go);
});

test.afterAll(async () => {
  const rmrf = (p) => {
    try {
      fs.rmSync(p, { recursive: true, force: true, maxRetries: 10, retryDelay: 100 });
    } catch {
      // ignore
    }
  };
  if (server) {
    server.proc.kill("SIGKILL");
    if (server.binDir) rmrf(server.binDir);
    if (server.dataDir) rmrf(server.dataDir);
  }
  if (voiceServer) voiceServer.close();
  for (const r of repos) rmrf(r);
});

test("PWA manifest and touch icons return HTTP 200 with proper Content-Type", async () => {
  const manifestRes = await fetch(`${BASE}/manifest.webmanifest`);
  expect(manifestRes.status).toBe(200);
  expect(manifestRes.headers.get("content-type")).toContain("application/manifest+json");
  const manifest = await manifestRes.json();
  expect(manifest.display).toBe("standalone");
  expect(manifest.short_name).toBe("Workbench");

  for (const iconPath of ["/apple-touch-icon.png", "/icon-192.png", "/icon-512.png"]) {
    const res = await fetch(`${BASE}${iconPath}`);
    expect(res.status, iconPath).toBe(200);
    expect(res.headers.get("content-type"), iconPath).toContain("image/png");
  }
});

test("390x844 mobile viewport: zero overflow, 16px inputs, and responsive VoiceControls in dark & light", async ({
  browser,
}) => {
  const repoDir = mkRepo();
  repos.push(repoDir);
  const proj = await post("/api/v1/projects", { path: repoDir });
  const thread = await post(`/api/v1/projects/${proj.id}/threads`, {
    title: "Mobile Spec Thread",
    model: "qwen",
  });
  await post("/api/v1/chats", { title: "Mobile Spec Chat", model: "qwen" });
  await post("/api/v1/tomtes", {
    name: "Chuck",
    role: "Night Watchman",
    model: "qwen",
    autonomy_level: "ask_first",
  });
  await post("/api/v1/tomtes", {
    name: "Nisse",
    role: "Build Tender",
    model: "qwen",
    autonomy_level: "ask_first",
  });

  for (const scheme of ["dark", "light"]) {
    const context = await browser.newContext({
      viewport: { width: 390, height: 844 },
      hasTouch: true,
      isMobile: true,
      colorScheme: scheme,
    });
    const page = await context.newPage();
    const consoleErrors = [];
    const pageErrors = [];
    page.on("console", (m) => {
      if (m.type() === "error") consoleErrors.push(m.text());
    });
    page.on("pageerror", (e) => pageErrors.push(String(e)));

    const closeDrawer = async () => {
      const backdrop = page.locator(".drawer-backdrop");
      if (await backdrop.isVisible().catch(() => false)) {
        await backdrop.click({ position: { x: 20, y: 20 } });
        await expect(backdrop).toBeHidden();
      }
    };

    // 1. Projects empty -> open drawer -> select thread -> thread view
    await page.goto(BASE, { waitUntil: "networkidle" });

    // Wave 3B: the native-feeling phone bottom tab bar. Exactly one bar
    // with mode tabs exists in the DOM (the desktop top-bar tabs are not
    // rendered at phone width), 4 tabs of >= 44px touch targets, active
    // tab marked aria-current=page, pinned to the viewport bottom.
    const tabs = page.locator("[data-mobile-bottom-tabs] [data-mode-tab]");
    await expect(tabs).toHaveCount(4);
    for (const id of ["projects", "chat", "design", "tomte"]) {
      const box = await page
        .locator(`[data-mobile-bottom-tabs] [data-mode-tab="${id}"]`)
        .boundingBox();
      expect(box.height, `${id} tab height`).toBeGreaterThanOrEqual(44);
      expect(box.width, `${id} tab width`).toBeGreaterThanOrEqual(44);
    }
    await expect(
      page.locator('[data-mobile-bottom-tabs] [data-mode-tab="projects"]'),
    ).toHaveAttribute("aria-current", "page");
    const barBox = await page
      .locator("[data-mobile-bottom-tabs]")
      .boundingBox();
    expect(barBox.y + barBox.height).toBeLessThanOrEqual(844);
    expect(barBox.y).toBeGreaterThanOrEqual(844 - 60);
    // The desktop inline tabs are absent at phone width: the top bar shows
    // a phone title instead, so strict locators stay unambiguous.
    await expect(page.locator("[data-app-top-bar] [data-mode-switcher]")).toHaveCount(0);
    await expect(page.locator("[data-app-phone-title]")).toContainText(
      "Projects",
    );

    await page.locator(".empty-menu").click();
    await expect(page.locator(`[data-thread-row="${thread.id}"]`)).toBeVisible();
    await assertMobileView(page, `${scheme}:projects-drawer`);

    await page.locator(`[data-thread-row="${thread.id}"]`).click();
    await closeDrawer();
    await expect(page.locator("textarea.composer-input")).toBeVisible();
    await expect(page.locator(".vc-bar")).toBeVisible();
    await assertMobileView(page, `${scheme}:projects-thread`, { expectComposer: true });

    // 2. Chat mode — Wave 3B: phone mode switching is the bottom tab bar.
    await page.locator(".thread-head .mobile-only").first().click();
    await page.locator('[data-mobile-bottom-tabs] [data-mode-tab="chat"]').click();
    await closeDrawer();
    await expect(page.locator("textarea.chat-composer-input")).toBeVisible();
    await expect(page.locator(".vc-bar")).toBeVisible();
    await assertMobileView(page, `${scheme}:chat`, { expectComposer: true });

    // 3. Tomtes Inspector (Talk & Soul tabs)
    await page.locator("[data-chat-mobile-menu]").click();
    await page.locator('[data-mobile-bottom-tabs] [data-mode-tab="tomte"]').click();
    await closeDrawer();
    await expect(page.locator("textarea.tomte-talk-input")).toBeVisible();
    await expect(page.locator(".vc-bar")).toBeVisible();
    await assertMobileView(page, `${scheme}:tomte-talk`, { expectComposer: true });

    await page.locator('.tomte-tab:has-text("Soul")').click();
    await expect(page.locator("textarea.tomte-soul-textarea")).toBeVisible();
    await assertMobileView(page, `${scheme}:tomte-soul`);

    // 4. Tomtes Stage (stage 2 Tomtes + verify stage mobile menu & docked composer)
    await page.locator("[data-tomte-hero] [data-tomte-mobile-menu]").click();
    const stageBtns = page.locator(".tomte-stage-add");
    await stageBtns.nth(0).click();
    await stageBtns.nth(1).click();
    await closeDrawer();
    await expect(page.locator("[data-tomte-stage-view]")).toBeVisible();
    await expect(page.locator("[data-tomte-stage-mobile-menu]")).toBeVisible();
    await expect(page.locator("[data-tomte-stage-talk-input]")).toBeVisible();
    await assertMobileView(page, `${scheme}:tomte-stage`, { expectComposer: true });

    // 5. Settings
    await page.goto(`${BASE}/#settings`, { waitUntil: "networkidle" });
    await expect(page.locator(".settings-view")).toBeVisible();
    await assertMobileView(page, `${scheme}:settings`);

    // 6. Back on Projects: the phone title tracks the active mode tab.
    await page.locator("[data-settings-back]").click();
    await page.locator('[data-mobile-bottom-tabs] [data-mode-tab="design"]').click();
    await expect(page.locator("[data-app-phone-title]")).toHaveText("Design");
    await expect(
      page.locator('[data-mobile-bottom-tabs] [data-mode-tab="design"]'),
    ).toHaveAttribute("aria-current", "page");
    await page.locator('[data-mobile-bottom-tabs] [data-mode-tab="projects"]').click();
    await expect(page.locator("[data-app-phone-title]")).toHaveText("Projects");

    expect(consoleErrors, `${scheme}: console errors`).toEqual([]);
    expect(pageErrors, `${scheme}: page errors`).toEqual([]);
    await context.close();
  }
});
