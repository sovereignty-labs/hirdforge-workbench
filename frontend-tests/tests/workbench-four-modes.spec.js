// End-to-end Playwright test for the Four-Modes Workbench UI:
// Projects (Mode 1), Chat (Mode 2), Design Studio (Mode 3), Tomte (Mode 4).
//
// Runs the real line: live cmd/workbench-server on port 7849, built web/ shell
// in headless Chromium, real SQLite WAL store, real git repo fixture, zero
// console or page errors.
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7849;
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
    binDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-4m-bin-"));
    serverBin = path.join(binDir, "workbench-server");
    execFileSync(go, ["build", "-o", serverBin, "./cmd/workbench-server"], {
      cwd: REPO,
      stdio: "pipe",
    });
  }
  const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-4m-data-"));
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

async function getJSON(pathname) {
  const res = await fetch(`${BASE}${pathname}`);
  if (res.status >= 300) {
    throw new Error(`GET ${pathname} -> ${res.status}: ${await res.text()}`);
  }
  return res.json();
}

function mkRepo() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-4m-repo-"));
  git(dir, "init");
  fs.writeFileSync(path.join(dir, "README.md"), "# four modes fixture\n");
  git(dir, "add", "-A");
  git(dir, "-c", "user.email=fixture@example", "-c", "user.name=fixture", "commit", "-m", "fixture");
  return dir;
}

// Mirrors cmd/workbench-server/artifacts_html.go's theme-sync + click-to-pin bridge
// so seeded HTML artifacts behave identically to html_render output inside the
// sandbox="allow-scripts" Design Studio iframe.
const ARTIFACT_BRIDGE_SCRIPT = `<script data-workbench-theme-sync>
(function () {
  window.addEventListener("message", function (ev) {
    var d = ev && ev.data;
    if (d && d.type === "workbench:theme" && (d.theme === "dark" || d.theme === "light")) {
      document.documentElement.dataset.theme = d.theme;
    }
  });
  try {
    if (window.__workbenchPinBridge) { return; }
    window.__workbenchPinBridge = true;
    var enabled = false, styleEl = null, overlay = null;
    function esc(v) {
      v = String(v);
      try { if (window.CSS && CSS.escape) { return CSS.escape(v); } } catch (e) {}
      return v.replace(/[^a-zA-Z0-9_\\-]/g, function (c) { return "\\\\" + c; });
    }
    function clamp(n, lo, hi) { return n < lo ? lo : (n > hi ? hi : n); }
    function pct(n, d) { return d > 0 ? Math.round(clamp(n / d * 100, 0, 100) * 100) / 100 : 0; }
    function targetOf(ev) {
      var t = ev.target;
      if (t && t.nodeType !== 1) { t = t.parentElement; }
      return (t && t !== overlay) ? t : null;
    }
    function selectorOf(el) {
      if (el.id) { return "#" + esc(el.id); }
      return el.tagName.toLowerCase();
    }
    function textOf(el) {
      var t = el.innerText || el.textContent || "";
      return t.replace(/\\s+/g, " ").trim().slice(0, 120);
    }
    function hideOverlay() { if (overlay) { overlay.style.display = "none"; } }
    function onMove(ev) {
      var el = targetOf(ev);
      if (!el || !overlay) { hideOverlay(); return; }
      var r = el.getBoundingClientRect();
      overlay.style.display = "block";
      overlay.style.left = r.left + "px"; overlay.style.top = r.top + "px";
      overlay.style.width = r.width + "px"; overlay.style.height = r.height + "px";
    }
    function onClick(ev) {
      var el = targetOf(ev);
      ev.preventDefault();
      ev.stopPropagation();
      if (!el) { return; }
      var de = document.documentElement;
      var r = el.getBoundingClientRect();
      var sw = Math.max(de.scrollWidth, window.innerWidth || 0);
      var sh = Math.max(de.scrollHeight, window.innerHeight || 0);
      var px = (window.pageXOffset || 0) + ev.clientX;
      var py = (window.pageYOffset || 0) + ev.clientY;
      window.parent.postMessage({
        type: "workbench:pin-click",
        selector: selectorOf(el),
        tag: el.tagName.toLowerCase().slice(0, 32),
        text: textOf(el),
        xPct: pct(px, sw), yPct: pct(py, sh),
        vxPct: pct(ev.clientX, window.innerWidth), vyPct: pct(ev.clientY, window.innerHeight),
        rect: { x: Math.round(r.left), y: Math.round(r.top), width: Math.round(r.width), height: Math.round(r.height) }
      }, "*");
    }
    function enable() {
      if (enabled) { return; }
      enabled = true;
      styleEl = document.createElement("style");
      styleEl.setAttribute("data-workbench-pin-style", "");
      styleEl.textContent = "html, html * { cursor: crosshair !important; }";
      overlay = document.createElement("div");
      overlay.setAttribute("data-workbench-pin-overlay", "");
      overlay.style.cssText = "position:fixed;display:none;pointer-events:none;z-index:2147483647;";
      document.documentElement.appendChild(styleEl);
      document.documentElement.appendChild(overlay);
      document.addEventListener("mousemove", onMove, true);
      document.addEventListener("mouseleave", hideOverlay, true);
      document.addEventListener("scroll", hideOverlay, true);
      document.addEventListener("click", onClick, true);
    }
    function disable() {
      if (!enabled) { return; }
      enabled = false;
      document.removeEventListener("mousemove", onMove, true);
      document.removeEventListener("mouseleave", hideOverlay, true);
      document.removeEventListener("scroll", hideOverlay, true);
      document.removeEventListener("click", onClick, true);
      if (styleEl && styleEl.parentNode) { styleEl.parentNode.removeChild(styleEl); }
      if (overlay && overlay.parentNode) { overlay.parentNode.removeChild(overlay); }
      styleEl = null; overlay = null;
    }
    window.addEventListener("message", function (ev) {
      try {
        if (!ev || ev.source !== window.parent) { return; }
        var d = ev.data;
        if (d && d.type === "workbench:pin-mode") {
          if (d.enabled === true) { enable(); } else { disable(); }
        }
      } catch (e) {}
    });
  } catch (e) {}
})();
</script>`;

function buildArtifactHTML(heading, bodyText) {
  return `<!doctype html>
<html data-theme="dark">
<head>
<meta charset="utf-8" />
<style>
  body { margin: 0; padding: 16px; font-family: system-ui, sans-serif; background: #0e1417; color: #e6f1ee; }
  header { padding: 16px; border: 1px solid #273a3b; border-radius: 8px; background: #141d20; }
  h1 { margin: 0 0 8px 0; font-size: 18px; }
  p { margin: 0; font-size: 14px; color: #98ada8; }
</style>
${ARTIFACT_BRIDGE_SCRIPT}
</head>
<body>
  <header id="dash-header">
    <h1>${heading}</h1>
    <p>${bodyText}</p>
  </header>
</body>
</html>`;
}

function seedVisualArtifacts(dataDir, threadId, artifacts) {
  const artifactsDir = path.join(dataDir, "artifacts", threadId);
  fs.mkdirSync(artifactsDir, { recursive: true });
  const rows = artifacts.map((art) => {
    const fileName = `${art.id}.html`;
    const filePath = path.join(artifactsDir, fileName);
    fs.writeFileSync(filePath, art.html, "utf8");
    return {
      id: art.id,
      thread_id: threadId,
      title: art.title,
      height: art.height,
      byte_length: Buffer.byteLength(art.html, "utf8"),
      file_path: fileName,
      created_at: art.created_at,
    };
  });
  const dbPath = path.join(dataDir, "state.sqlite");
  const py = `
import json, sqlite3, sys
db_path, payload = sys.argv[1], json.loads(sys.argv[2])
conn = sqlite3.connect(db_path, timeout=10.0)
for r in payload:
    conn.execute(
        "INSERT INTO visual_artifacts (id, thread_id, turn_id, session_id, title, height, byte_length, file_path, created_at) VALUES (?,?,?,?,?,?,?,?,?)",
        (r["id"], r["thread_id"], None, None, r["title"], r["height"], r["byte_length"], r["file_path"], r["created_at"])
    )
conn.commit()
conn.close()
`;
  execFileSync("python3", ["-c", py, dbPath, JSON.stringify(rows)], { stdio: "pipe" });
}

function seedPendingHold(dataDir, threadId) {
  const dbPath = path.join(dataDir, "state.sqlite");
  const py = `
import json, sqlite3, sys
db_path, thread_id = sys.argv[1], sys.argv[2]
conn = sqlite3.connect(db_path, timeout=10.0)
step_json = json.dumps({"tool": "host_exec", "args": {"command": "git push origin main"}})
conn.execute(
    "INSERT INTO approval_records (id, thread_id, session_id, mode, created_at, step_json, tier, rule, reason, status) VALUES (?,?,?,?,?,?,?,?,?,?)",
    ("d_9001_deadbeef", thread_id, "", "standard", "2026-12-06T04:05:00Z", step_json, "held", "git.push", "git push requires operator approval", "pending")
)
conn.commit()
conn.close()
`;
  execFileSync("python3", ["-c", py, dbPath, threadId], { stdio: "pipe" });
}

let server;
const repos = [];

test.beforeAll(async () => {
  const go = process.env.WORKBENCH_BIN ? null : goBin();
  server = await startServer(go);
});

test.afterAll(async () => {
  // Temp-dir cleanup must survive the SIGKILL race: the killed server can
  // still be flushing SQLite/git writes into the dir, so retry briefly and
  // swallow any final ENOTEMPTY/EBUSY — a dying child must never fail tests.
  const rmrf = (p) => {
    try {
      fs.rmSync(p, { recursive: true, force: true, maxRetries: 10, retryDelay: 100 });
    } catch {
      // ignore: leftover /tmp dirs are harmless
    }
  };
  if (server) {
    server.proc.kill("SIGKILL");
    if (server.binDir) rmrf(server.binDir);
    if (server.dataDir) rmrf(server.dataDir);
  }
  for (const r of repos) {
    rmrf(r);
  }
});

test("four modes journey: mode switcher, chat->promote, design pin tweak, tomte escalation", async ({
  page,
}) => {
  const consoleErrors = [];
  const pageErrors = [];
  page.on("pageerror", (err) => pageErrors.push(String(err)));
  page.on("console", (msg) => {
    if (msg.type() === "error") consoleErrors.push(msg.text());
  });

  const repoDir = mkRepo();
  repos.push(repoDir);
  const proj = await post("/api/v1/projects", { path: repoDir });

  // ── 1. 4-Mode Switcher & Smooth Rail ────────────────────────────────────────
  await page.goto(BASE);

  // Wave 3B: the 4-mode switcher lives in the unified top app bar — the
  // rail is pure context-list content now.
  const switcher = page
    .locator("[data-app-top-bar] [data-mode-switcher]")
    .first();
  await expect(switcher).toBeVisible();
  for (const id of ["projects", "chat", "design", "tomte"]) {
    await expect(switcher.locator(`[data-mode-tab="${id}"]`)).toBeVisible();
  }
  // Exactly one switcher with mode tabs is in the DOM (no rail duplicate).
  await expect(page.locator("[data-mode-switcher]")).toHaveCount(1);
  await expect(switcher.locator('[data-mode-tab="projects"]')).toHaveAttribute(
    "aria-selected",
    "true",
  );
  // Wave 3B: display labels are plural; the Tomtes tab reads "Tomtes".
  await expect(switcher.locator('[data-mode-tab="tomte"]')).toContainText(
    "Tomtes",
  );

  // Smooth rail: drag-handle does not overlap .node-chev on project row.
  const projRow = page.locator(`[data-project-row="${proj.id}"]`);
  await expect(projRow).toBeVisible();
  const [handleBox, chevBox] = await projRow.evaluate((el) => {
    const h = el.querySelector("[data-drag-handle]")?.getBoundingClientRect();
    const c = el.querySelector(".node-chev")?.getBoundingClientRect();
    return [
      h ? { left: h.left, right: h.right } : null,
      c ? { left: c.left, right: c.right } : null,
    ];
  });
  expect(handleBox).not.toBeNull();
  expect(chevBox).not.toBeNull();
  expect(handleBox.right).toBeLessThanOrEqual(chevBox.left + 2);

  // Keyboard shortcuts Alt+2 -> Chat, Alt+3 -> Design, Alt+4 -> Tomte, Alt+1 -> Projects.
  await page.keyboard.press("Alt+2");
  await expect(switcher.locator('[data-mode-tab="chat"]')).toHaveAttribute("aria-selected", "true");
  await expect.poll(() => page.evaluate(() => window.location.hash)).toMatch(/^#chat/);

  await page.keyboard.press("Alt+3");
  await expect(switcher.locator('[data-mode-tab="design"]')).toHaveAttribute("aria-selected", "true");
  await expect.poll(() => page.evaluate(() => window.location.hash)).toMatch(/^#design/);

  await page.keyboard.press("Alt+4");
  await expect(switcher.locator('[data-mode-tab="tomte"]')).toHaveAttribute("aria-selected", "true");
  await expect.poll(() => page.evaluate(() => window.location.hash)).toMatch(/^#tomte/);

  await page.keyboard.press("Alt+1");
  await expect(switcher.locator('[data-mode-tab="projects"]')).toHaveAttribute("aria-selected", "true");
  await expect.poll(() => page.evaluate(() => window.location.hash)).toBe("#projects");

  // Reload restores saved mode.
  await page.keyboard.press("Alt+2");
  await expect(switcher.locator('[data-mode-tab="chat"]')).toHaveAttribute("aria-selected", "true");
  expect(await page.evaluate(() => localStorage.getItem("wb.mode"))).toBe("chat");
  await page.reload();
  await expect(page.locator('[data-mode-tab="chat"]')).toHaveAttribute("aria-selected", "true");
  await expect(page.locator("[data-chat-sidebar]")).toBeVisible();

  // ── 2. Mode 2 (Chat) -> Promote to Project ──────────────────────────────────
  await page.locator("[data-new-chat]").click();
  const chatWorkspace = page.locator("[data-chat-workspace][data-chat-id]");
  await expect(chatWorkspace).toBeVisible();
  const chatId = await chatWorkspace.getAttribute("data-chat-id");
  expect(chatId).toBeTruthy();

  const chatRow = page.locator(`[data-chat-row="${chatId}"]`);
  await expect(chatRow).toBeVisible();

  // Toggle pin and verify Pinned section (.chat-row-actions reveals on hover).
  await chatRow.hover();
  await chatRow.locator(`[data-chat-pin="${chatId}"]`).click();
  await expect(
    page.locator(`[data-chat-sidebar] [role="group"][aria-label="Pinned"] [data-chat-row="${chatId}"]`),
  ).toBeVisible();

  // Rename chat and verify title.
  await page.locator("[data-chat-rename]").click();
  const titleInput = page.locator("[data-chat-title-input]");
  await expect(titleInput).toBeVisible();
  await titleInput.fill("Four-mode kickoff");
  await titleInput.press("Enter");
  await expect(page.locator("[data-chat-title]")).toHaveText("Four-mode kickoff");

  // Open Promote modal, choose fixture project, enter brief, and submit.
  await page.locator("[data-chat-promote-open]").click();
  const promoteModal = page.locator("[data-promote-modal]");
  await expect(promoteModal).toBeVisible();
  await promoteModal.locator("[data-promote-project-select]").selectOption(proj.id);
  await promoteModal.locator("[data-promote-brief]").fill("Ship 4-mode dashboard");

  const [promoteHttp] = await Promise.all([
    page.waitForResponse(
      (res) => res.url().includes(`/api/v1/threads/${chatId}/promote`) && res.request().method() === "POST",
    ),
    promoteModal.locator("[data-promote-submit]").click(),
  ]);
  expect(promoteHttp.status()).toBe(201);
  const promoted = await promoteHttp.json();
  expect(promoted.source_thread_id).toBe(chatId);
  expect(promoted.target_project_id).toBe(proj.id);
  expect(promoted.target_thread_id).toBeTruthy();

  // Verify transition to Projects mode on the newly created thread with seeded brief.
  await expect(page.locator('[data-mode-tab="projects"]')).toHaveAttribute("aria-selected", "true");
  const view = page.locator("[data-view]");
  await expect(view.locator(".view-title")).toHaveText(promoted.target_title);
  await expect(view).toContainText("Ship 4-mode dashboard");

  // ── 3. Mode 3 (Design Studio) — Tethered Thread, Viewport/Theme/Compare & Pin ──
  seedVisualArtifacts(server.dataDir, promoted.target_thread_id, [
    {
      id: "va_9001_aaaa1111",
      title: "Dashboard Mockup",
      height: 480,
      created_at: "2026-12-06T04:00:00Z",
      html: buildArtifactHTML("Dashboard v1", "Initial layout draft"),
    },
    {
      id: "va_9002_bbbb2222",
      title: "Dashboard Mockup",
      height: 480,
      created_at: "2026-12-06T04:01:00Z",
      html: buildArtifactHTML("Dashboard v2", "Refined header spacing"),
    },
  ]);

  await page.keyboard.press("Alt+3");
  await expect(page.locator('[data-mode-tab="design"]')).toHaveAttribute("aria-selected", "true");
  await expect(page.locator("[data-design-studio]")).toBeVisible();

  // Tethered to the exact promoted project & thread.
  const designSidebar = page.locator("[data-design-sidebar]");
  await expect(designSidebar.locator(".design-rail-thread")).toHaveText(promoted.target_title);
  await expect
    .poll(() => page.evaluate(() => window.location.hash))
    .toContain(encodeURIComponent(promoted.target_thread_id));

  // Both v1 and v2 revisions appear in the Design sidebar stack.
  await expect(designSidebar.locator(".design-rev-pill")).toHaveText(["v1", "v2"]);

  // Sandboxed iframe has sandbox="allow-scripts" (and NO allow-same-origin).
  const primaryIframe = page.locator("iframe.design-iframe").first();
  await expect(primaryIframe).toBeVisible();
  await expect(primaryIframe).toHaveAttribute("sandbox", "allow-scripts");
  const primaryFrame = page.frameLocator("iframe.design-iframe").first();
  await expect(primaryFrame.locator("#dash-header")).toBeVisible();

  // Viewport preset switch: Mobile 390 updates frame width to 390px.
  await page.locator('[data-design-viewport] button', { hasText: "Mobile 390" }).click();
  await expect(page.locator('[data-design-viewport="mobile"]')).toBeVisible();
  await expect(page.locator(".design-frame-shell")).toHaveCSS("width", "390px");

  // Dark / Light preview toggle updates iframe data-theme via postMessage.
  const themeBtn = page.locator("[data-design-theme-toggle]");
  const initialThemePressed = await themeBtn.getAttribute("aria-pressed");
  const expectedNextTheme = initialThemePressed === "true" ? "light" : "dark";
  await themeBtn.click();
  await expect(themeBtn).toHaveAttribute("aria-pressed", expectedNextTheme === "dark" ? "true" : "false");
  await expect(primaryFrame.locator("html")).toHaveAttribute("data-theme", expectedNextTheme);

  // Side-by-Side Compare toggle shows two iframes, then toggles back to one.
  const compareBtn = page.locator("[data-design-compare-toggle]");
  await compareBtn.click();
  await expect(page.locator("iframe.design-iframe")).toHaveCount(2);
  await compareBtn.click();
  await expect(page.locator("iframe.design-iframe")).toHaveCount(1);

  // Click-to-Pin mode: enable, wait for iframe bridge overlay, click #dash-header.
  await page.locator("[data-design-pin-toggle]").click();
  await expect(page.locator("[data-design-pin-toggle]")).toHaveAttribute("aria-pressed", "true");
  await expect(primaryFrame.locator("[data-workbench-pin-overlay]")).toBeAttached();
  await primaryFrame.locator("#dash-header").click();

  const pinsTray = page.locator("[data-design-pins-tray]");
  await expect(pinsTray).toBeVisible();
  await expect(pinsTray.locator(".design-pin-num")).toHaveText("#1");
  await expect(pinsTray.locator(".design-pin-sel")).toContainText("#dash-header");
  await pinsTray.locator('input[aria-label="Note for pin #1"]').fill("Tighten header padding");

  await page.locator("[data-design-inject-pins]").click();
  const designTextarea = page.locator("[data-design-composer] textarea");
  await expect(designTextarea).toHaveValue(/\[#1\]/);
  await expect(designTextarea).toHaveValue(/Tighten header padding/);

  // Back to Projects -> Swarm preserves the thread and displays approved mockup context chip.
  await page.locator("[data-design-back-projects]").click();
  await expect(page.locator('[data-mode-tab="projects"]')).toHaveAttribute("aria-selected", "true");
  await expect(page.locator("[data-view] .view-title")).toHaveText(promoted.target_title);
  await expect(page.locator("[data-approved-design]")).toBeVisible();
  await expect(page.locator("[data-approved-design]")).toContainText("Dashboard Mockup");

  // ── 4. Mode 4 (Tomte) — Create, Mood, Pause/Wake, Needs-You Badge & Escalation ──
  await page.keyboard.press("Alt+4");
  await expect(page.locator('[data-mode-tab="tomte"]')).toHaveAttribute("aria-selected", "true");
  await expect(page.locator("[data-tomte-create]")).toBeVisible();

  await page.locator('[data-tomte-preset="farmhand"]').click();
  await page.locator("[data-tomte-create] .tomte-project-checks input[type='checkbox']").first().check();

  const [createTomteHttp] = await Promise.all([
    page.waitForResponse(
      (res) => res.url().endsWith("/api/v1/tomtes") && res.request().method() === "POST",
    ),
    page.locator("[data-tomte-create-submit]").click(),
  ]);
  expect(createTomteHttp.status()).toBe(201);
  const createdTomte = await createTomteHttp.json();
  expect(createdTomte.id).toBeTruthy();
  expect(createdTomte.thread_id).toBeTruthy();

  const tomteHero = page.locator("[data-tomte-hero]");
  await expect(tomteHero).toBeVisible();
  await expect(tomteHero.locator('span.tomte[data-tomte="asleep"]')).toBeVisible();

  // UX Simplification: the details/controls tray is collapsed by default and
  // holds the model chip, Pause and Escalate — one ⚙ click away.
  await expect(page.locator("[data-tomte-details-tray]")).toHaveCount(0);
  await expect(tomteHero.locator('[data-tomte-details-toggle]')).toHaveAttribute("aria-expanded", "false");
  await tomteHero.locator("[data-tomte-details-toggle]").click();
  const detailsTray = page.locator("[data-tomte-details-tray]");
  await expect(detailsTray).toBeVisible();
  await expect(detailsTray.locator(".tomte-hero-meta .chip").first()).toBeVisible();

  // Pause -> Resume cycle (sentence-case action labels, UI Polish Wave 2B).
  const pauseBtn = page.locator("[data-tomte-pause-toggle]");
  await expect(pauseBtn).toHaveText("Pause");
  await pauseBtn.click();
  await expect(pauseBtn).toHaveText("Resume");
  await expect(tomteHero.locator(".pill-muted")).toHaveText("paused");
  await pauseBtn.click();
  await expect(pauseBtn).toHaveText("Pause");
  await expect(tomteHero.locator(".pill-muted")).toHaveCount(0);

  // Seed a pending approval hold on the Tomte's backing thread, reload to refresh Tomte state.
  seedPendingHold(server.dataDir, createdTomte.thread_id);
  await page.reload();

  // Assert warm --warn dot on Tomte mode tab, mechanical mood=needs_you, Talk-first default with inline Needs banner.
  await expect(page.locator('[data-mode-tab="tomte"] [data-tomte-needs-dot]')).toBeVisible();
  await expect(page.locator("[data-tomte-hero]")).toHaveAttribute("data-tomte-mood", "needs_you");
  await expect(page.locator('[data-tomte-hero] span.tomte[data-tomte="needs"]')).toBeVisible();
  await expect(page.locator('[data-tomte-tab="talk"]')).toHaveAttribute("aria-selected", "true");
  await expect(page.locator("[data-tomte-talk-input]")).toBeVisible();
  const needsBanner = page.locator("[data-tomte-needs-banner]");
  await expect(needsBanner).toBeVisible();
  await expect(needsBanner).toContainText("1 held");
  await needsBanner.click();
  await expect(page.locator('[data-tomte-tab="needs"]')).toHaveAttribute("aria-selected", "true");
  await expect(page.locator('[data-tomte-panel="needs"]')).toContainText("git push origin main");

  // Escalate to Projects -> creates a brand-new kind="project" thread seeded with Tomte evidence.
  // (Tray collapsed again by the reload — reopen it for the Escalate button.)
  await tomteHero.locator("[data-tomte-details-toggle]").click();
  await page.locator("[data-tomte-escalate-open]").click();
  const escModal = page.locator("[data-tomte-escalate-modal]");
  await expect(escModal).toBeVisible();
  await escModal.locator("#tomte-escalate-note").fill("CI vet failed on main");

  const [escHttp] = await Promise.all([
    page.waitForResponse(
      (res) =>
        res.url().includes(`/api/v1/tomtes/${createdTomte.id}/escalate`) &&
        res.request().method() === "POST",
    ),
    escModal.locator('button[type="submit"]').click(),
  ]);
  expect(escHttp.status()).toBe(201);
  const escalated = await escHttp.json();
  expect(escalated.thread.kind).toBe("project");

  // Verify via thread REST endpoint too, and verify UI navigation + seeded evidence.
  const escalatedThread = await getJSON(`/api/v1/threads/${escalated.thread.id}`);
  expect(escalatedThread.kind).toBe("project");

  await expect(page.locator('[data-mode-tab="projects"]')).toHaveAttribute("aria-selected", "true");
  await expect(page.locator("[data-view] .view-title")).toHaveText(escalated.thread.title);
  await expect(page.locator("[data-view]")).toContainText("CI vet failed on main");

  expect(consoleErrors).toEqual([]);
  expect(pageErrors).toEqual([]);
});
