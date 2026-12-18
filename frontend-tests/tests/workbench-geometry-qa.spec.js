// Deterministic Playwright UI Geometry & Actionability QA gate.
//
// Runs the real line: live cmd/workbench-server, built web/ shell in headless
// Chromium, and measures REAL getBoundingClientRect() geometry so local agents
// (qwen4-35b and friends) and CI automatically catch tactile/layout bugs that
// unit tests miss:
//
//   1. Zero bounding-box overlap between interactive controls in thread rows
//      (Add to autotile / Archive / Delete) — verifies PR #254. Also proves a
//      geometric-center click on "Add to autotile" does NOT arm "Delete?".
//   2. Zero unreachable negative left-edge overflow in Design Studio: the
//      Desktop 1440 preview frame at a 1280x800 viewport with the stage
//      scrolled to scrollLeft = 0 never clips off the left edge — verifies
//      PR #256.
//   3. Zero horizontal document overflow across Dark & Light themes at
//      1280x800 on Projects, Chat, Design, Tomtes and Settings.
//
// The reusable assertions live in ./geometryHelpers.js (assertNoButtonOverlap
// / assertNoLeftClip) so new surfaces can reuse them.
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const { assertNoButtonOverlap, assertNoLeftClip } = require("./geometryHelpers");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7829;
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

function git(cwd, ...args) {
  execFileSync("git", args, { cwd, stdio: "pipe" });
}

async function startServer(go) {
  let binDir = null;
  let serverBin = process.env.WORKBENCH_BIN;
  if (!serverBin) {
    binDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-geom-bin-"));
    serverBin = path.join(binDir, "workbench-server");
    execFileSync(go, ["build", "-o", serverBin, "./cmd/workbench-server"], {
      cwd: REPO,
      stdio: "pipe",
    });
  }
  const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-geom-data-"));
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
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-geom-repo-"));
  git(dir, "init");
  fs.writeFileSync(path.join(dir, "README.md"), "# geometry qa fixture\n");
  git(dir, "add", "-A");
  git(dir, "-c", "user.email=fixture@example", "-c", "user.name=fixture", "commit", "-m", "fixture");
  return dir;
}

// Minimal sandboxed-artifact HTML for the Design Studio stage (same shape the
// real html_render artifacts render: dark theme by default).
const ARTIFACT_HTML = `<!doctype html>
<html data-theme="dark">
<head><meta charset="utf-8" /></head>
<body style="margin:0;padding:16px;font-family:system-ui,sans-serif;background:#0e1417;color:#e6f1ee;">
<header id="geom-header" style="padding:16px;border:1px solid #273a3b;border-radius:8px;">
<h1>Geometry fixture</h1>
<p>Deterministic QA gate artifact.</p>
</header>
</body>
</html>`;

// Seed one visual artifact for the thread so Design Studio has a mockup on
// stage without going through the agent loop (same SQL the four-modes spec
// uses against the WAL store).
function seedArtifact(dataDir, threadId) {
  const artifactsDir = path.join(dataDir, "artifacts", threadId);
  fs.mkdirSync(artifactsDir, { recursive: true });
  const fileName = "va_7777_geom0001.html";
  fs.writeFileSync(path.join(artifactsDir, fileName), ARTIFACT_HTML, "utf8");
  const dbPath = path.join(dataDir, "state.sqlite");
  execFileSync(
    "python3",
    [
      "-c",
      `import sys, sqlite3
db_path, thread_id, bl = sys.argv[1], sys.argv[2], int(sys.argv[3])
conn = sqlite3.connect(db_path, timeout=10.0)
conn.execute(
    "INSERT INTO visual_artifacts (id, thread_id, turn_id, session_id, title, height, byte_length, file_path, created_at) VALUES (?,?,?,?,?,?,?,?,?)",
    ("va_7777_geom0001", thread_id, None, None, "Geometry fixture mockup", 480, bl, "va_7777_geom0001.html", "2026-12-06T04:00:00Z")
)
conn.commit()
conn.close()`,
      dbPath,
      threadId,
      String(Buffer.byteLength(ARTIFACT_HTML, "utf8")),
    ],
    { stdio: "pipe" },
  );
}

let server;
const createdRepos = [];

function attachConsoleErrors(page) {
  const errors = [];
  page.on("pageerror", (err) => errors.push(String(err)));
  page.on("console", (msg) => {
    if (msg.type() === "error") errors.push(msg.text());
  });
  return errors;
}

function makeTestRepo() {
  const dir = mkRepo();
  createdRepos.push(dir);
  return dir;
}

test.beforeAll(async () => {
  const go = process.env.WORKBENCH_BIN ? null : goBin();
  server = await startServer(go);
});

test.afterEach(() => {
  while (createdRepos.length > 0) {
    const dir = createdRepos.pop();
    try {
      fs.rmSync(dir, { recursive: true, force: true });
    } catch {
      // ignore cleanup failures on temp dirs
    }
  }
});

test.afterAll(async () => {
  const rmrf = (p) => {
    try {
      fs.rmSync(p, { recursive: true, force: true, maxRetries: 10, retryDelay: 100 });
    } catch {
      // ignore cleanup failures on temp dirs
    }
  };
  if (server) {
    const exited = new Promise((resolve) => server.proc.once("exit", resolve));
    server.proc.kill("SIGKILL");
    await Promise.race([exited, new Promise((r) => setTimeout(r, 1000))]);
    // Clean up the temp dirs created in beforeAll (binary + data dirs).
    if (server.binDir) rmrf(server.binDir);
    if (server.dataDir) rmrf(server.dataDir);
  }
});

test.describe("UI geometry & actionability QA gate", () => {
  test("thread-row controls never overlap and a center click on Add-to-autotile cannot arm Delete?", async ({
    page,
  }) => {
    const consoleErrors = attachConsoleErrors(page);

    await page.setViewportSize({ width: 1280, height: 800 });
    const proj = await post("/api/v1/projects", { path: makeTestRepo() });
    const thA = await post(`/api/v1/projects/${proj.id}/threads`, {
      title: "geometry row alpha",
    });
    const thB = await post(`/api/v1/projects/${proj.id}/threads`, {
      title: "geometry row beta",
    });
    await page.goto(BASE);

    // The freshly created project is auto-selected and its thread list
    // auto-expands (selectedProject drives expandedProjects), so both rows
    // render live without any extra click.
    const rowA = page.locator(`[data-thread-row="${thA.id}"]`);
    const rowB = page.locator(`[data-thread-row="${thB.id}"]`);
    await expect(rowA).toBeVisible();
    await expect(rowB).toBeVisible();

    // The autotile add button renders only in Projects mode with the row
    // untiled and under MAX_AUTOTILE_PANES — both true here.
    const addA = rowA.locator(`[data-thread-tile-add="${thA.id}"]`);
    const archiveA = rowA.locator(`[data-archive-thread="${thA.id}"]`);
    const deleteA = rowA.locator(`[data-delete-thread="${thA.id}"]`);
    await expect(addA).toHaveCount(1);
    await expect(archiveA).toHaveCount(1);
    await expect(deleteA).toHaveCount(1);

    // ── 1a. Zero pairwise bounding-box intersection on hover (PR #254) ──
    // Covers the whole row container: every visible control inside it — the
    // Add-to-autotile button, Archive, Delete — must have zero intersection
    // area AND pass geometric-center hit-testing.
    await assertNoButtonOverlap(page, `[data-thread-row="${thA.id}"]`);
    await assertNoButtonOverlap(page, `[data-thread-row="${thB.id}"]`);

    // ── 1b. Center-click actionability: Add to autotile must not arm Delete ──
    await rowA.hover();
    await expect(rowA.locator(".row-actions")).toBeVisible();
    const addBox = await addA.boundingBox();
    expect(addBox).not.toBeNull();
    await page.mouse.click(
      addBox.x + addBox.width / 2,
      addBox.y + addBox.height / 2,
    );
    // The click landed on Add-to-autotile, NOT the two-step delete: no
    // "Delete?" confirm button anywhere in the row. (The armed Delete
    // confirm button carries data-delete-confirm and the text "Delete?".)
    await expect(rowA.locator("[data-delete-confirm]")).toHaveCount(0);
    await expect(rowA.locator('button:has-text("Delete?")')).toHaveCount(0);

    // handleAddTile is selection-first: with no thread selected, the first
    // click only selects the row (a lone tile would be a phantom #1 badge
    // with no grid to show). The SECOND center click arms the tile — and
    // still must not arm Delete?. Re-measure after the re-render and keep
    // the row hovered so .row-actions keeps pointer-events: auto.
    await rowA.hover();
    await expect(addA).toBeVisible();
    const addBox2 = await addA.boundingBox();
    expect(addBox2).not.toBeNull();
    await page.mouse.click(
      addBox2.x + addBox2.width / 2,
      addBox2.y + addBox2.height / 2,
    );
    await rowA.hover();
    await expect(rowA.locator("[data-delete-confirm]")).toHaveCount(0);
    await expect(rowA.locator('button:has-text("Delete?")')).toHaveCount(0);

    // The row was added to the autotile grid: the slot badge attribute
    // appears on the row itself (and the add button disappears once tiled).
    await expect(rowA).toHaveAttribute("data-thread-tile-badge", "1");
    await expect(rowA.locator(`[data-thread-tile-add="${thA.id}"]`)).toHaveCount(0);

    // The sibling row stayed untouched: still untiled, delete still disarmed.
    await expect(rowB).not.toHaveAttribute("data-thread-tile-badge");
    await expect(rowB.locator("[data-delete-confirm]")).toHaveCount(0);

    expect(consoleErrors).toEqual([]);
  });

  test("Design Studio Desktop 1440 frame never clips off the left edge at 1280x800", async ({
    page,
  }) => {
    const consoleErrors = attachConsoleErrors(page);

    await page.setViewportSize({ width: 1280, height: 800 });
    const proj = await post("/api/v1/projects", { path: makeTestRepo() });
    const th = await post(`/api/v1/projects/${proj.id}/threads`, {
      title: "geometry design tether",
    });
    seedArtifact(server.dataDir, th.id);

    // Deep-link straight into Design Studio with the seeded mockup selected
    // (same route shape parseModeHash accepts).
    await page.goto(`${BASE}/#design/thread/${encodeURIComponent(th.id)}/artifact/va_7777_geom0001`);
    await expect(page.locator("[data-design-studio]")).toBeVisible();
    const shell = page.locator(".design-frame-shell");
    await expect(shell).toBeVisible();

    // Switch to the Desktop 1440 preset at the 1280x800 viewport: the frame
    // is now WIDER than its scroll container, so scrollLeft = 0 is the
    // dangerous position (PR #256: nothing may sit at a negative left edge
    // under the rail).
    await page.locator('[data-design-viewport] button', { hasText: "Desktop 1440" }).click();
    await expect(page.locator('[data-design-viewport="desktop"]')).toBeVisible();
    await expect(shell).toHaveCSS("width", "1440px");

    // The stage scroll container is wide-scrollable; drive scrollLeft to 0
    // explicitly through the reusable helper.
    const scrollable = await page.evaluate(() => {
      const sc = document.querySelector(".design-stage-scroll");
      return sc ? sc.scrollWidth > sc.clientWidth : false;
    });
    expect(scrollable).toBe(true);
    await assertNoLeftClip(page, ".design-stage-scroll", ".design-frame-shell");

    // Belt and braces: the frame's left edge is never a negative unreachable
    // coordinate — at scrollLeft 0 it must sit at or right of the container's
    // own left edge.
    const edges = await page.evaluate(() => {
      const sc = document.querySelector(".design-stage-scroll");
      const child = sc.querySelector(".design-frame-shell");
      const cs = sc.getBoundingClientRect();
      const cr = child.getBoundingClientRect();
      return { scrollLeft: sc.scrollLeft, containerLeft: cs.left, childLeft: cr.left };
    });
    expect(edges.scrollLeft).toBe(0);
    expect(edges.childLeft).toBeGreaterThanOrEqual(edges.containerLeft - 1);

    expect(consoleErrors).toEqual([]);
  });

  test("zero horizontal document overflow across dark & light themes at 1280x800", async ({
    page,
  }) => {
    const consoleErrors = attachConsoleErrors(page);

    await page.setViewportSize({ width: 1280, height: 800 });
    const proj = await post("/api/v1/projects", { path: makeTestRepo() });
    const th = await post(`/api/v1/projects/${proj.id}/threads`, {
      title: "overflow sweep thread",
    });

    const routes = [
      { label: "Projects", hash: `#projects/thread/${encodeURIComponent(th.id)}` },
      { label: "Chat", hash: "#chat" },
      { label: "Design", hash: "#design" },
      { label: "Tomtes", hash: "#tomte" },
      { label: "Settings", hash: "#settings" },
    ];

    for (const theme of ["dark", "light"]) {
      // Stamp the theme through the client's own storage key (wb.theme) on a
      // loaded page, then FULLY reload: theme.ts initializes the theme engine
      // once per document (initThemeEngine), so a hash-only navigation would
      // keep the previous document's data-theme and the "light" pass would
      // silently run in dark. The reload re-runs boot and re-stamps the root.
      await page.goto(BASE + routes[0].hash);
      await page.waitForLoadState("domcontentloaded");
      await page.evaluate((t) => {
        window.localStorage.setItem("wb.theme", t);
      }, theme);
      await page.reload({ waitUntil: "domcontentloaded" });
      for (const route of routes) {
        await page.goto(BASE + route.hash);
        await expect(page.locator("[data-view], [data-settings-view]").first()).toBeVisible({
          timeout: 10000,
        });
        const overflow = await page.evaluate(() => ({
          scrollWidth: document.documentElement.scrollWidth,
          innerWidth: window.innerWidth,
          theme: document.documentElement.dataset.theme ?? "(none)",
        }));
        // Hard guard: a silent theme mismatch (stale engine, wrong stamp) can
        // never pass this sweep.
        expect(overflow.theme, `${route.label}: expected ${theme} theme, got ${overflow.theme}`).toBe(theme);
        expect(
          overflow.scrollWidth,
          `${route.label} (${theme}): scrollWidth ${overflow.scrollWidth} exceeds innerWidth ${overflow.innerWidth}`,
        ).toBeLessThanOrEqual(overflow.innerWidth + 1);
      }
    }

    expect(consoleErrors).toEqual([]);
  });
});
// ── Pre-alpha mobile declutter geometry (feat/mobile-thread-declutter) ─────
// Phone (<= 760px): the lean single-row .thread-head (<= 52px), the compact
// single-row composer bar (<= 120px) with inline VoiceControls, the allocated
// .thread-scroll conversation viewport occupying >= 68% of viewport height,
// zero horizontal overflow, zero overlapping interactive buttons, >= 40px
// coarse-pointer touch targets, and bounded crowded 3-pill headers — measured
// at BOTH 390x844 (iPhone 14) and 360x800 (Android Pixel). Desktop 1280x800 &
// 1440x900 stay 100% unchanged.
async function mockOnlineVoice(page) {
  await page.route("**/api/v1/voice/status", (route) =>
    route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        available: true,
        stt_loaded: true,
        tts_loaded: true,
        tts_backend: "kokoro",
        tts_default_voice: "af_heart",
      }),
    }),
  );
  await page.route("**/api/v1/voice/voices", (route) =>
    route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        available: true,
        default_voice: "af_heart",
        voices: [
          { id: "af_heart", label: "Heart (Kokoro)", engine: "kokoro" },
          { id: "tara", label: "Tara (Orpheus)", engine: "orpheus" },
        ],
      }),
    }),
  );
}

async function measurePhoneGeometry(page, label) {
  await page.waitForSelector(".thread-head");
  await page.waitForSelector(".composer-shell");
  await page.waitForSelector(".thread-scroll");
  const m = await page.evaluate(() => {
    const head = document.querySelector(".thread-head");
    const composer = document.querySelector(".composer-shell");
    const scroll = document.querySelector(".thread-scroll");
    const vh = window.innerHeight;
    const visible = (el) => {
      if (!el) return false;
      const cs = getComputedStyle(el);
      const r = el.getBoundingClientRect();
      return (
        cs.display !== "none" &&
        cs.visibility !== "hidden" &&
        r.width > 0 &&
        r.height > 0
      );
    };
    const btns = [...document.querySelectorAll("button")].filter(visible);
    const overlaps = [];
    for (let i = 0; i < btns.length; i += 1) {
      for (let j = i + 1; j < btns.length; j += 1) {
        const a = btns[i].getBoundingClientRect();
        const b = btns[j].getBoundingClientRect();
        const x = Math.min(a.right, b.right) - Math.max(a.left, b.left);
        const y = Math.min(a.bottom, b.bottom) - Math.max(a.top, b.top);
        if (x > 2 && y > 2) {
          overlaps.push(
            `${btns[i].textContent.trim().slice(0, 18) || btns[i].getAttribute("aria-label") || "?"} vs ${btns[j].textContent.trim().slice(0, 18) || btns[j].getAttribute("aria-label") || "?"} (${Math.round(x)}x${Math.round(y)}px)`,
          );
        }
      }
    }
    const box = (sel) => {
      const el = document.querySelector(sel);
      if (!el || !visible(el)) return null;
      const r = el.getBoundingClientRect();
      return { left: r.left, right: r.right, top: r.top, bottom: r.bottom, width: r.width, height: r.height };
    };
    const scrollHeight = scroll ? scroll.getBoundingClientRect().height : 0;
    return {
      head: head.getBoundingClientRect().height,
      composer: composer ? composer.getBoundingClientRect().height : 0,
      scrollHeight,
      vh,
      pct: scrollHeight > 0 ? (scrollHeight / vh) * 100 : 0,
      scrollWidth: document.documentElement.scrollWidth,
      innerWidth: window.innerWidth,
      overlaps: overlaps.slice(0, 6),
      targets: {
        menu: box(".thread-head > .icon-btn.mobile-only"),
        git: box("[data-git-toggle]"),
        more: box("[data-more-toggle]"),
        options: box("[data-composer-selectors-toggle]"),
        attach: box("[data-attach-btn]"),
        send: box("[data-send-btn]"),
        vcBar: box(".composer-shell-bar .vc-bar"),
        vcDictate: box(".composer-shell-bar .vc-dictate"),
        vcCall: box(".composer-shell-bar .vc-call"),
        vcSettings: box(".composer-shell-bar .vc-settings"),
      },
    };
  });
  console.log(
    `[geometry ${label}] head=${m.head}px composer=${m.composer}px scroll=${m.scrollHeight}px/${m.vh}px (${m.pct.toFixed(1)}%) scrollWidth=${m.scrollWidth}/${m.innerWidth}px overlaps=${m.overlaps.length}`,
  );
  return m;
}

test.describe("mobile thread declutter geometry", () => {
  for (const vp of [
    { width: 390, height: 844, label: "iPhone 390x844" },
    { width: 360, height: 800, label: "Pixel 360x800" },
  ]) {
    test(`phone ${vp.label}: touch targets >=40px, inline voice, single-row head, compact composer, >=68% .thread-scroll`, async ({
      browser,
    }) => {
      const context = await browser.newContext({
        viewport: { width: vp.width, height: vp.height },
        hasTouch: true,
        isMobile: true,
      });
      const page = await context.newPage();
      const consoleErrors = attachConsoleErrors(page);
      try {
        await mockOnlineVoice(page);
        const proj = await post("/api/v1/projects", { path: makeTestRepo() });
        const th = await post(`/api/v1/projects/${proj.id}/threads`, {
          title: `declutter geometry ${vp.width}`,
        });
        await page.goto(`${BASE}/#projects/thread/${encodeURIComponent(th.id)}`);
        await expect(page.locator(".composer-shell-bar .vc-bar")).toBeVisible();
        const m = await measurePhoneGeometry(page, vp.label);

        expect(m.head, `${vp.label}: .thread-head height`).toBeLessThanOrEqual(52);
        expect(m.composer, `${vp.label}: .composer-shell height`).toBeLessThanOrEqual(120);
        expect(m.composer, `${vp.label}: composer must render`).toBeGreaterThan(0);
        expect(
          m.pct,
          `${vp.label}: .thread-scroll ${m.scrollHeight}/${m.vh}px = ${m.pct.toFixed(1)}%`,
        ).toBeGreaterThanOrEqual(68);
        expect(m.scrollWidth, `${vp.label}: horizontal overflow`).toBeLessThanOrEqual(m.innerWidth + 1);
        expect(m.overlaps, `${vp.label}: overlapping buttons`).toEqual([]);

        // Finding 1: VoiceControls stays inline on the single composer bar row.
        expect(m.targets.vcBar).not.toBeNull();
        expect(m.targets.attach).not.toBeNull();
        expect(m.targets.send).not.toBeNull();
        expect(
          Math.abs(m.targets.vcBar.top - m.targets.send.top),
          `${vp.label}: .vc-bar must sit inline with Send`,
        ).toBeLessThan(20);
        expect(m.targets.vcBar.right, `${vp.label}: .vc-bar within viewport`).toBeLessThanOrEqual(vp.width + 1);

        // Finding 7: coarse-pointer touch targets >= 40x40px on all primary
        // controls (Menu, Git, More, Options, Attach, Send, Dictate, Call, Settings).
        for (const [name, rect] of Object.entries({
          menu: m.targets.menu,
          git: m.targets.git,
          more: m.targets.more,
          options: m.targets.options,
          attach: m.targets.attach,
          send: m.targets.send,
          vcDictate: m.targets.vcDictate,
          vcCall: m.targets.vcCall,
          vcSettings: m.targets.vcSettings,
        })) {
          expect(rect, `${vp.label}: ${name} visible`).not.toBeNull();
          expect(rect.height, `${vp.label}: ${name} height >= 40`).toBeGreaterThanOrEqual(40);
          expect(rect.width, `${vp.label}: ${name} width >= 40`).toBeGreaterThanOrEqual(40);
          expect(rect.right, `${vp.label}: ${name} within viewport`).toBeLessThanOrEqual(vp.width + 1);
        }

        // Voice settings popover opens cleanly within the viewport.
        await page.locator(".composer-shell-bar .vc-settings").click();
        const pop = page.locator(".vc-pop");
        await expect(pop).toBeVisible();
        const popBox = await pop.boundingBox();
        expect(popBox).not.toBeNull();
        expect(popBox.x).toBeGreaterThanOrEqual(0);
        expect(popBox.x + popBox.width).toBeLessThanOrEqual(vp.width + 1);
        await page.keyboard.press("Escape");

        // Inline composer options toggle expands cleanly and fits within viewport.
        await page.locator("[data-composer-selectors-toggle]").click();
        await expect(page.locator("[data-composer-shell-selectors]")).toBeVisible();
        const selSw = await page.evaluate(() => document.documentElement.scrollWidth);
        expect(selSw).toBeLessThanOrEqual(vp.width + 1);
        await page.locator("[data-composer-selectors-toggle]").click();

        expect(consoleErrors).toEqual([]);
      } finally {
        await context.close();
      }
    });

    test(`phone ${vp.label}: composer bar stays strictly single-row <=120px in Idle, Recording, Speaking, and Running`, async ({
      browser,
    }) => {
      const context = await browser.newContext({
        viewport: { width: vp.width, height: vp.height },
        hasTouch: true,
        isMobile: true,
      });
      await context.addInitScript(() => {
        const fakeTrack = { kind: "audio", enabled: true, stop: () => {} };
        const fakeStream = {
          getTracks: () => [fakeTrack],
          getAudioTracks: () => [fakeTrack],
        };
        Object.defineProperty(navigator, "mediaDevices", {
          configurable: true,
          value: { getUserMedia: async () => fakeStream },
        });
        class FakeAudioContext {
          createMediaStreamSource() {
            return { connect: () => {} };
          }
          createAnalyser() {
            return {
              fftSize: 2048,
              getFloatTimeDomainData: (buf) => buf.fill(0),
            };
          }
          resume() {
            return Promise.resolve();
          }
          close() {
            return Promise.resolve();
          }
        }
        window.AudioContext = FakeAudioContext;
        window.webkitAudioContext = FakeAudioContext;
        window.MediaRecorder = class FakeMediaRecorder {
          constructor() {
            this.state = "inactive";
            this.mimeType = "audio/webm";
            this.ondataavailable = null;
            this.onstop = null;
          }
          start() {
            this.state = "recording";
          }
          stop() {
            this.state = "inactive";
            if (this.ondataavailable) {
              this.ondataavailable({ data: new Blob([], { type: "audio/webm" }) });
            }
            if (this.onstop) this.onstop();
          }
        };
        window.MediaRecorder.isTypeSupported = () => true;
      });
      const page = await context.newPage();
      const consoleErrors = attachConsoleErrors(page);
      let releaseTts = null;
      try {
        await mockOnlineVoice(page);
        await page.route("**/api/v1/voice/tts", async (route) => {
          await new Promise((resolve) => {
            releaseTts = resolve;
          });
          await route.abort();
        });

        const proj = await post("/api/v1/projects", { path: makeTestRepo() });
        const th = await post(`/api/v1/projects/${proj.id}/threads`, {
          title: `composer states ${vp.width}`,
        });

        let msgPhase = "initial";
        await page.route(`**/api/v1/threads/${th.id}/messages`, (route) => {
          if (msgPhase === "initial") {
            return route.fulfill({
              status: 200,
              contentType: "application/json",
              body: JSON.stringify({ turns: [], messages: [], worktree_head: "" }),
            });
          }
          const suffix = msgPhase === "speaking-call" ? "2" : "1";
          return route.fulfill({
            status: 200,
            contentType: "application/json",
            body: JSON.stringify({
              turns: [
                {
                  id: `turn_speak_${suffix}`,
                  session_id: `sess_speak_${suffix}`,
                  endpoint_id: "default",
                  model: "qwen",
                  effort: null,
                  access_mode: "standard",
                  state: "finished",
                  started_at: "2026-12-16T00:00:00Z",
                  finished_at: "2026-12-16T00:00:01Z",
                  tool_lines: [],
                },
              ],
              messages: [
                {
                  id: `msg_speak_${suffix}`,
                  thread_id: th.id,
                  turn_id: `turn_speak_${suffix}`,
                  role: "assistant",
                  text: `Mobile speaking geometry verification ${suffix}.`,
                  created_at: "2026-12-16T00:00:01Z",
                },
              ],
              worktree_head: "",
            }),
          });
        });

        let activeWs = null;
        let seq = 1;
        await page.routeWebSocket(`**/api/v1/threads/${th.id}/events*`, (ws) => {
          activeWs = ws;
          ws.send(
            JSON.stringify({
              ts: "2026-12-16T00:00:00Z",
              thread_id: th.id,
              session_id: null,
              seq: seq++,
              kind: "snapshot",
              payload: { thread: th, session: null },
            }),
          );
        });

        const assertSingleRowState = async (stateName) => {
          const m = await page.evaluate(() => {
            const composer = document.querySelector(".composer-shell");
            const bar = document.querySelector(".composer-shell-bar");
            const visible = (el) => {
              const cs = getComputedStyle(el);
              const r = el.getBoundingClientRect();
              return (
                cs.display !== "none" &&
                cs.visibility !== "hidden" &&
                r.width > 0 &&
                r.height > 0
              );
            };
            const barBtns = [...bar.querySelectorAll("button")].filter(visible);
            const vcEl = bar.querySelector(".vc");
            const vcRect = vcEl ? vcEl.getBoundingClientRect() : null;
            const vcBtns = vcEl ? [...vcEl.querySelectorAll("button")].filter(visible) : [];
            const tops = barBtns.map((b) => b.getBoundingClientRect().top);
            const bottoms = barBtns.map((b) => b.getBoundingClientRect().bottom);
            const overlaps = [];
            for (let i = 0; i < barBtns.length; i += 1) {
              for (let j = i + 1; j < barBtns.length; j += 1) {
                const a = barBtns[i].getBoundingClientRect();
                const b = barBtns[j].getBoundingClientRect();
                const x = Math.min(a.right, b.right) - Math.max(a.left, b.left);
                const y = Math.min(a.bottom, b.bottom) - Math.max(a.top, b.top);
                if (x > 2 && y > 2) overlaps.push(`${i}vs${j}`);
              }
            }
            return {
              composerHeight: composer.getBoundingClientRect().height,
              barBtnCount: barBtns.length,
              minWidth: Math.min(...barBtns.map((b) => b.getBoundingClientRect().width)),
              minHeight: Math.min(...barBtns.map((b) => b.getBoundingClientRect().height)),
              minLeft: Math.min(...barBtns.map((b) => b.getBoundingClientRect().left)),
              maxRight: Math.max(...barBtns.map((b) => b.getBoundingClientRect().right)),
              vcRight: vcRect ? vcRect.right : 0,
              vcMaxRight: vcBtns.length > 0 ? Math.max(...vcBtns.map((b) => b.getBoundingClientRect().right)) : 0,
              rowSpreadTop: Math.max(...tops) - Math.min(...tops),
              rowSpreadBottom: Math.max(...bottoms) - Math.min(...bottoms),
              scrollWidth: document.documentElement.scrollWidth,
              innerWidth: window.innerWidth,
              overlaps,
            };
          });
          console.log(
            `[composer-state ${vp.label} ${stateName}] composer=${m.composerHeight}px btns=${m.barBtnCount} spreadTop=${m.rowSpreadTop.toFixed(1)}px minW=${m.minWidth.toFixed(1)}px minH=${m.minHeight.toFixed(1)}px maxRight=${m.maxRight.toFixed(1)}/${m.innerWidth}px vcMaxRight=${m.vcMaxRight.toFixed(1)}/${m.vcRight.toFixed(1)}px`,
          );
          expect(m.composerHeight, `${vp.label} ${stateName}: composer <= 120px`).toBeLessThanOrEqual(120);
          expect(m.rowSpreadTop, `${vp.label} ${stateName}: single bar row`).toBeLessThanOrEqual(8);
          expect(m.rowSpreadBottom, `${vp.label} ${stateName}: single bar row bottom`).toBeLessThanOrEqual(8);
          expect(m.minWidth, `${vp.label} ${stateName}: touch width >= 40px`).toBeGreaterThanOrEqual(40);
          expect(m.minHeight, `${vp.label} ${stateName}: touch height >= 40px`).toBeGreaterThanOrEqual(40);
          expect(m.minLeft, `${vp.label} ${stateName}: no negative left`).toBeGreaterThanOrEqual(0);
          expect(m.maxRight, `${vp.label} ${stateName}: no right clip`).toBeLessThanOrEqual(vp.width + 1);
          expect(m.vcMaxRight, `${vp.label} ${stateName}: no .vc button clip`).toBeLessThanOrEqual(m.vcRight + 1);
          expect(m.scrollWidth, `${vp.label} ${stateName}: no overflow`).toBeLessThanOrEqual(m.innerWidth + 1);
          expect(m.overlaps, `${vp.label} ${stateName}: no overlaps`).toEqual([]);
        };

        await page.goto(`${BASE}/#projects/thread/${encodeURIComponent(th.id)}`);
        await page.waitForSelector(".composer-shell-bar .vc-bar");

        // 1. Idle
        await assertSingleRowState("Idle");

        // 2. Recording
        await page.locator(".composer-shell-bar .vc-dictate").click();
        await expect(page.locator(".composer-shell-bar .vc-dictate.vc-recording")).toBeVisible();
        await assertSingleRowState("Recording");
        await page.locator(".composer-shell-bar .vc-dictate.vc-recording").click();
        await expect(page.locator(".composer-shell-bar .vc-dictate.vc-recording")).toHaveCount(0);

        // 3. Speaking
        await page.locator(".composer-shell-bar .vc-settings").click();
        await page.locator(".vc-pop .vc-autospeak").click();
        await page.keyboard.press("Escape");
        msgPhase = "speaking";
        expect(activeWs).not.toBeNull();
        activeWs.send(
          JSON.stringify({
            ts: "2026-12-16T00:00:01Z",
            thread_id: th.id,
            session_id: null,
            seq: seq++,
            kind: "thread.inter_message",
            payload: {},
          }),
        );
        await expect(page.locator(".composer-shell-bar .vc-speaking")).toBeVisible();
        await assertSingleRowState("Speaking");
        await page.locator(".composer-shell-bar .vc-speaking").click();
        await expect(page.locator(".composer-shell-bar .vc-speaking")).toHaveCount(0);

        // 4. Running (Stop + Queue + Steer)
        activeWs.send(
          JSON.stringify({
            ts: "2026-12-16T00:00:02Z",
            thread_id: th.id,
            session_id: "sess_run_1",
            seq: seq++,
            kind: "session_started",
            payload: { session_id: "sess_run_1", model: "qwen" },
          }),
        );
        await expect(page.locator("[data-stop-btn]")).toBeVisible();
        await expect(page.locator("[data-queue-btn]")).toBeVisible();
        await expect(page.locator("[data-steer-btn]")).toBeVisible();
        await assertSingleRowState("Running");

        // 5. Call + Running (Dictate + Settings hidden on mobile, Call + Mute >= 40x40px)
        await page.locator(".composer-shell-bar .vc-call").click();
        await expect(page.locator(".composer-shell-bar .vc.vc-in-call")).toBeVisible();
        await expect(page.locator(".composer-shell-bar .vc-mute")).toBeVisible();
        await expect(page.locator(".composer-shell-bar .vc-dictate")).toBeHidden();
        await expect(page.locator(".composer-shell-bar .vc-settings")).toBeHidden();
        await assertSingleRowState("Call+Running");

        // 6. Call + Running + Speaking (Call + Mute + Stop Speaking >= 40x40px, 0 clipped)
        msgPhase = "speaking-call";
        activeWs.send(
          JSON.stringify({
            ts: "2026-12-16T00:00:03Z",
            thread_id: th.id,
            session_id: null,
            seq: seq++,
            kind: "thread.inter_message",
            payload: {},
          }),
        );
        await expect(page.locator(".composer-shell-bar .vc-speaking")).toBeVisible();
        await assertSingleRowState("Call+Running+Speaking");

        await page.locator(".composer-shell-bar .vc-speaking").click();
        await page.locator(".composer-shell-bar .vc-call").click();

        expect(consoleErrors).toEqual([]);
      } finally {
        if (releaseTts) releaseTts();
        await context.close();
      }
    });
  }

  test("Pixel 360x800 crowded 3-pill header + long title keeps title >=72px, More/Git inside viewport, and Thread Info reachable", async ({
    browser,
  }) => {
    const context = await browser.newContext({
      viewport: { width: 360, height: 800 },
      hasTouch: true,
      isMobile: true,
    });
    const page = await context.newPage();
    const consoleErrors = attachConsoleErrors(page);
    try {
      await mockOnlineVoice(page);
      const proj = await post("/api/v1/projects", { path: makeTestRepo() });
      const longTitle =
        "Long mobile thread title verifying that crowded attention badges never crush the title to zero pixels on narrow 360px phones";
      const th = await post(`/api/v1/projects/${proj.id}/threads`, {
        title: longTitle,
      });
      await post(`/api/v1/projects/${proj.id}/threads`, {
        title: "Second thread enabling autotile eligibility",
      });

      await page.route(`**/api/v1/threads/${th.id}/held`, (route) =>
        route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({
            decisions: [
              {
                id: "dec_qa_1",
                thread_id: th.id,
                session_id: "sess_qa",
                mode: "standard",
                created_at: "2026-12-16T00:00:00Z",
                tool: "Bash",
                args: { command: "echo hi" },
                tier: "hold",
                rule: "bash",
                reason: "Needs operator approval",
                status: "pending",
                decided_at: null,
                verdict: null,
                decided_reason: null,
                modified_args: null,
                outcome: null,
              },
            ],
          }),
        }),
      );
      await page.route(`**/api/v1/threads/${th.id}/secret-requests`, (route) =>
        route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({
            secret_requests: [
              {
                id: "sr_qa_1",
                thread_id: th.id,
                label: "API_TOKEN",
                reason: "Deploy verification",
                placeholder: "sk-...",
                status: "pending",
                expires_at: "2026-12-16T01:00:00Z",
                created_at: "2026-12-16T00:00:00Z",
              },
            ],
          }),
        }),
      );
      await page.route(`**/api/v1/threads/${th.id}/questions`, (route) =>
        route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({
            questions: [
              {
                id: "q_qa_1",
                thread_id: th.id,
                status: "pending",
                expires_at: "2026-12-16T01:00:00Z",
                created_at: "2026-12-16T00:00:00Z",
                questions: [
                  {
                    id: "choice",
                    header: "Target",
                    question: "Which target?",
                    options: [{ label: "staging", description: "Staging env" }],
                  },
                ],
              },
            ],
          }),
        }),
      );

      await page.goto(`${BASE}/#projects/thread/${encodeURIComponent(th.id)}`);
      await page.waitForSelector(".thread-head");
      await page.waitForSelector(".composer-shell");
      await expect(page.locator("[data-head-alerts]")).toBeVisible();
      await expect(page.locator("[data-head-alerts]")).toContainText("3 alerts");
      await expect(page.locator("[data-autotile-toggle]")).toBeHidden();

      const headerGeom = await page.evaluate(() => {
        const head = document.querySelector(".thread-head").getBoundingClientRect();
        const title = document.querySelector(".thread-heading .view-title").getBoundingClientRect();
        const git = document.querySelector("[data-git-toggle]").getBoundingClientRect();
        const moreBtn = document.querySelector("[data-more-toggle]");
        const more = moreBtn.getBoundingClientRect();
        const moreSvg = moreBtn.querySelector("svg")?.getBoundingClientRect() ?? null;
        return {
          headHeight: head.height,
          titleWidth: title.width,
          gitLeft: git.left,
          gitRight: git.right,
          moreLeft: more.left,
          moreRight: more.right,
          moreWidth: more.width,
          moreHeight: more.height,
          moreSvgWidth: moreSvg ? moreSvg.width : 0,
          scrollWidth: document.documentElement.scrollWidth,
        };
      });

      expect(headerGeom.headHeight).toBeLessThanOrEqual(52);
      expect(headerGeom.titleWidth).toBeGreaterThanOrEqual(72);
      expect(headerGeom.gitLeft).toBeGreaterThanOrEqual(0);
      expect(headerGeom.gitRight).toBeLessThanOrEqual(360);
      expect(headerGeom.moreLeft).toBeGreaterThanOrEqual(0);
      expect(headerGeom.moreRight).toBeLessThanOrEqual(360);
      expect(headerGeom.moreWidth).toBeGreaterThanOrEqual(40);
      expect(headerGeom.moreHeight).toBeGreaterThanOrEqual(40);
      expect(headerGeom.moreSvgWidth).toBeGreaterThan(0);
      expect(headerGeom.scrollWidth).toBeLessThanOrEqual(360);

      // Consolidated alert popover opens cleanly within [0, 360].
      await page.locator("[data-head-alerts]").click();
      const alertPop = page.locator("[data-head-alerts-pop]");
      await expect(alertPop).toBeVisible();
      const alertPopBox = await alertPop.boundingBox();
      expect(alertPopBox.x).toBeGreaterThanOrEqual(0);
      expect(alertPopBox.x + alertPopBox.width).toBeLessThanOrEqual(360);
      await page.keyboard.press("Escape");

      // Finding 4: More ⋯ menu stays in [0, 360], PRs zero-link works, Thread Info opens cleanly.
      await page.locator("[data-more-toggle]").click();
      const moreMenu = page.locator("[data-more-menu]");
      await expect(moreMenu).toBeVisible();
      const moreMenuBox = await moreMenu.boundingBox();
      expect(moreMenuBox.x).toBeGreaterThanOrEqual(0);
      expect(moreMenuBox.x + moreMenuBox.width).toBeLessThanOrEqual(360);

      await expect(page.locator("[data-more-pr-link-toggle]")).toBeVisible();
      await page.locator("[data-more-pr-link-toggle]").click();
      await expect(page.locator("[data-pr-link-form]")).toBeVisible();

      await page.locator("[data-more-toggle]").click();
      await expect(page.locator("[data-more-thread-info-toggle]")).toBeVisible();
      await page.locator("[data-more-thread-info-toggle]").click();
      const infoPop = page.locator("[data-session-surface]");
      await expect(infoPop).toBeVisible();
      const infoPopBox = await infoPop.boundingBox();
      expect(infoPopBox.x).toBeGreaterThanOrEqual(0);
      expect(infoPopBox.x + infoPopBox.width).toBeLessThanOrEqual(360);

      expect(consoleErrors).toEqual([]);
    } finally {
      await context.close();
    }
  });

  for (const vp of [
    { width: 1280, height: 800 },
    { width: 1440, height: 900 },
  ]) {
    test(`desktop ${vp.width}x${vp.height}: head, voice labels, More menu, and composer unchanged`, async ({
      page,
    }) => {
      const consoleErrors = attachConsoleErrors(page);
      await mockOnlineVoice(page);
      await page.setViewportSize(vp);
      const proj = await post("/api/v1/projects", { path: makeTestRepo() });
      const th = await post(`/api/v1/projects/${proj.id}/threads`, {
        title: `desktop invariant ${vp.width}`,
      });
      await page.goto(`${BASE}/#projects/thread/${encodeURIComponent(th.id)}`);
      await page.waitForSelector(".thread-head");
      await page.waitForSelector(".composer-shell");
      await expect(page.locator(".composer-shell-bar .vc-dictate .vc-label")).toBeVisible();
      await expect(page.locator(".composer-shell-bar .vc-call .vc-label")).toBeVisible();
      await expect(page.locator("[data-composer-selectors-toggle]")).toHaveCount(0);
      await expect(page.locator("[data-composer-shell-selectors]")).toBeVisible();
      await expect(page.locator("[data-pr-link-toggle]")).toBeVisible();

      const m = await page.evaluate(() => {
        const head = document.querySelector(".thread-head");
        const composer = document.querySelector(".composer-shell");
        const ta = document.querySelector("textarea.composer-input");
        return {
          head: head.getBoundingClientRect().height,
          composer: composer ? composer.getBoundingClientRect().height : 0,
          taHeight: ta ? ta.getBoundingClientRect().height : 0,
          scrollWidth: document.documentElement.scrollWidth,
          innerWidth: window.innerWidth,
          wrap: getComputedStyle(head).flexWrap,
        };
      });
      expect(m.wrap).not.toBe("wrap");
      expect(m.head).toBeGreaterThan(52);
      expect(m.head).toBeLessThanOrEqual(120);
      expect(m.composer).toBeGreaterThan(0);
      expect(m.taHeight).toBeGreaterThanOrEqual(54);
      expect(m.scrollWidth).toBeLessThanOrEqual(m.innerWidth + 1);

      // Desktop More ▾ menu must NOT show the phone-only zero-PR or Thread info duplicates.
      await page.locator("[data-more-toggle]").click();
      await expect(page.locator("[data-more-menu]")).toBeVisible();
      await expect(page.locator("[data-more-pr-link-toggle]")).toHaveCount(0);
      await expect(page.locator("[data-more-thread-info-toggle]")).toHaveCount(0);
      await page.keyboard.press("Escape");

      expect(consoleErrors).toEqual([]);
    });
  }

  test("desktop 1280x800 touch screen keeps compact .vc-settings narrow (unwidened by phone coarse rules)", async ({
    browser,
  }) => {
    const context = await browser.newContext({
      viewport: { width: 1280, height: 800 },
      hasTouch: true,
      isMobile: false,
    });
    const page = await context.newPage();
    const consoleErrors = attachConsoleErrors(page);
    try {
      await mockOnlineVoice(page);
      const proj = await post("/api/v1/projects", { path: makeTestRepo() });
      const th = await post(`/api/v1/projects/${proj.id}/threads`, {
        title: "desktop touch invariant",
      });
      await page.goto(`${BASE}/#projects/thread/${encodeURIComponent(th.id)}`);
      await expect(page.locator(".composer-shell-bar .vc-settings")).toBeVisible();
      const settingsBox = await page.locator(".composer-shell-bar .vc-settings").boundingBox();
      expect(settingsBox).not.toBeNull();
      expect(settingsBox.width).toBeLessThan(36);
      expect(consoleErrors).toEqual([]);
    } finally {
      await context.close();
    }
  });
});
