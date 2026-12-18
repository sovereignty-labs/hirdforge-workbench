// Task 9.6 chromium DOM pass: the relocatable rail.
//
// Runs the real line: a live cmd/workbench-server, the built web/ shell in
// headless chromium. Asserts the rail docks LEFT by default, the activity
// pane opens on the RIGHT (opposite), a drag-reorder of two projects changes
// the order and survives a reload (sort_key is durable), and the dock choice
// persists in localStorage. State assertions, not string greps: every locator
// is scoped to the rail/pane and the action that produced it.
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7831;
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
    binDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-rail-bin-"));
    serverBin = path.join(binDir, "workbench-server");
    execFileSync(go, ["build", "-o", serverBin, "./cmd/workbench-server"], {
      cwd: REPO,
      stdio: "pipe",
    });
  }
  const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-rail-data-"));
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

let server;
const consoleErrors = [];

test.beforeAll(async () => {
  const go = process.env.WORKBENCH_BIN ? null : goBin();
  server = await startServer(go);
});

test.afterAll(async () => {
  if (server) server.proc.kill("SIGKILL");
});

// Two fixture repos so the two projects have distinct live paths.
function mkRepo() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-rail-repo-"));
  git(dir, "init");
  fs.writeFileSync(path.join(dir, "README.md"), "fixture\n");
  git(dir, "add", "-A");
  git(dir, "-c", "user.email=fixture@example", "-c", "user.name=fixture", "commit", "-m", "fixture");
  return dir;
}

test("rail docks left by default; drag-reorder persists; custom bar toggles right", async ({
  page,
}) => {
  page.on("pageerror", (err) => consoleErrors.push(String(err)));
  page.on("console", (msg) => {
    if (msg.type() === "error") consoleErrors.push(msg.text());
  });

  // REST setup: two projects (creation order A then B).
  const projA = await post("/api/v1/projects", { path: mkRepo() });
  const projB = await post("/api/v1/projects", { path: mkRepo() });

  await page.goto(BASE);

  // Default dock is left: the rail carries data-rail-dock="left" and sits
  // before the view in the shell (the first flex child).
  const rail = page.locator("[data-rail]");
  await expect(rail).toHaveAttribute("data-rail-dock", "left");
  const shell = page.locator(".shell");
  await expect(shell).toHaveClass(/shell-v/);
  // The rail is the first child of the shell (left side).
  const railIndex = await shell
    .evaluate((el) => [...el.children].indexOf(el.querySelector("[data-rail]")));
  expect(railIndex).toBe(0); // [rail, view] — custom bar closed

  // The dock selector lives in the quiet dock popover and reads "left".
  await page.locator("[data-rail-dock-toggle]").click();
  await expect(page.locator("[data-rail-dock-select]")).toHaveValue("left");
  await page.locator("[data-rail-dock-toggle]").click();

  // Project rows, in creation order (A then B).
  const rowA = page.locator(`[data-project-row="${projA.id}"]`);
  const rowB = page.locator(`[data-project-row="${projB.id}"]`);
  await expect(rowA).toBeVisible();
  await expect(rowB).toBeVisible();

  // Smooth rail: [data-drag-handle] sits cleanly before .node-chev without overlapping it.
  const [handleBox, chevBox] = await rowA.evaluate((el) => {
    const h = el.querySelector("[data-drag-handle]")?.getBoundingClientRect();
    const c = el.querySelector(".node-chev")?.getBoundingClientRect();
    return [
      h ? { left: h.left, right: h.right, width: h.width } : null,
      c ? { left: c.left, right: c.right, width: c.width } : null,
    ];
  });
  expect(handleBox).not.toBeNull();
  expect(chevBox).not.toBeNull();
  expect(handleBox.right).toBeLessThanOrEqual(chevBox.left + 2);

  const orderBefore = await page
    .locator("[data-project-row]")
    .evaluateAll((rows) => rows.map((r) => r.getAttribute("data-project-row")));
  expect(orderBefore).toEqual([projA.id, projB.id]);

  // Drag A's handle onto B: the new order is [B, A]. The drag handle is the
  // draggable element; the node-wrap is the drop target. Headless chromium
  // does not run the native drag gesture from mouse events, so the test
  // dispatches the HTML5 drag sequence directly (dragstart → dragover →
  // drop → dragend) — the same events the browser would raise.
  await page.evaluate(
    ([srcSel, dstSel]) => {
      const src = document.querySelector(srcSel);
      const dst = document.querySelector(dstSel);
      const dt = new DataTransfer();
      const s = src.getBoundingClientRect();
      const d = dst.getBoundingClientRect();
      const mk = (type, x, y) =>
        new DragEvent(type, {
          bubbles: true,
          cancelable: true,
          clientX: x,
          clientY: y,
          dataTransfer: dt,
        });
      src.dispatchEvent(mk("dragstart", s.left + s.width / 2, s.top + s.height / 2));
      dst.dispatchEvent(mk("dragenter", d.left + d.width / 2, d.top + d.height / 2));
      dst.dispatchEvent(mk("dragover", d.left + d.width / 2, d.top + d.height / 2));
      dst.dispatchEvent(mk("drop", d.left + d.width / 2, d.top + d.height / 2));
      src.dispatchEvent(mk("dragend", s.left + s.width / 2, s.top + s.height / 2));
    },
    [`[data-drag-handle="${projA.id}"]`, `[data-node-wrap="${projB.id}"]`],
  );

  // The reorder POST is async; wait for the UI to settle into [B, A] (the
  // first row becomes B), then assert the full order.
  await expect(
    page.locator("[data-project-row]").first()
  ).toHaveAttribute("data-project-row", projB.id, { timeout: 5000 });
  const orderAfter = await page
    .locator("[data-project-row]")
    .evaluateAll((rows) => rows.map((r) => r.getAttribute("data-project-row")));
  expect(orderAfter).toEqual([projB.id, projA.id]);

  // The server's sort_key carries the order (the durable half of the drag).
  const listRes = await fetch(`${BASE}/api/v1/projects`);
  const list = await listRes.json();
  expect(list.map((p) => p.id)).toEqual([projB.id, projA.id]);
  expect(list[0].sort_key).toBe(0);
  expect(list[1].sort_key).toBe(1);

  // Reload: the order holds (sort_key is durable, not a client-only state).
  await page.reload();
  await expect(
    page.locator("[data-project-row]").first()
  ).toHaveAttribute("data-project-row", projB.id, { timeout: 5000 });
  const orderReload = await page
    .locator("[data-project-row]")
    .evaluateAll((rows) => rows.map((r) => r.getAttribute("data-project-row")));
  expect(orderReload).toEqual([projB.id, projA.id]);

  // Custom Bar: the single right-hand drawer (the activity sidebar is
  // retired; its capabilities live here). The pull-tab opens it; the
  // drawer's own close button ("Close Custom Bar") closes it.
  const bar = page.locator("[data-right-rail-toggle]");
  await bar.click();
  const drawer = page.locator("[data-right-rail-open]");
  await expect(drawer).toHaveAttribute("data-right-rail-open", "true");
  await expect(drawer).toHaveAttribute("aria-label", "Custom Bar");
  await page.locator("[data-right-rail-close]").click();
  await expect(page.locator("[data-right-rail-open]")).toHaveCount(0);

  // The dock choice persists in localStorage (client chrome).
  await page.locator("[data-rail-dock-toggle]").click();
  await page.locator("[data-rail-dock-select]").selectOption("right");
  await expect(rail).toHaveAttribute("data-rail-dock", "right");
  const stored = await page.evaluate(() =>
    localStorage.getItem("wb.railDock"),
  );
  expect(stored).toBe("right");
  // A right rail puts the rail last (right side).
  const railIndexRight = await shell.evaluate(
    (el) => [...el.children].indexOf(el.querySelector("[data-rail]")),
  );
  expect(railIndexRight).toBe(1);

  expect(consoleErrors).toEqual([]);
});

test("new thread is a dialog, and the thread is the conversation", async ({ page }) => {
  const errors = [];
  page.on("pageerror", (err) => errors.push(String(err)));
  const proj = await post("/api/v1/projects", { path: mkRepo() });
  await page.goto(BASE);

  const rail = page.locator("[data-rail]");
  await expect(rail.locator("#np-path")).toHaveCount(0);
  await expect(rail.locator("#nt-title")).toHaveCount(0);

  await page.locator("[data-new-thread]").click();
  const dialog = page.locator("[role=dialog]");
  await expect(dialog.locator("[data-thread-project]")).toBeVisible();
  await expect(dialog.locator("[data-thread-model]")).toBeVisible();
  await dialog.locator("[data-thread-project]").selectOption(proj.id);
  await dialog.locator("#nt-title").fill("quiet");
  await dialog.locator("button[type=submit]").click();

  const view = page.locator("[data-view]");
  await expect(view.locator(".view-title")).toHaveText("quiet");
  await expect(view.locator("[data-git-panel]")).toHaveCount(0);
  await expect(view.locator("[data-composer-input]")).toHaveAttribute(
    "placeholder",
    "Talk to the agent",
  );
  await expect(view.locator(".composer [data-selectors-row]")).toBeVisible();
  await expect(view.locator(".thread-scroll [data-mode-select]")).toHaveCount(0);
  await expect(view.locator(".composer [data-lane-select]")).toBeVisible();
  const aboveField = await view.locator("[data-composer]").evaluate((el) => {
    const bar = el.querySelector("[data-selectors-row]");
    const field = el.querySelector("[data-composer-input]");
    if (!bar || !field) return false;
    return bar.getBoundingClientRect().bottom <= field.getBoundingClientRect().top + 1;
  });
  expect(aboveField).toBe(true);
  await expect(view.locator("[data-composer-settings-toggle]")).toBeVisible();
  await view.locator("[data-composer-settings-toggle]").click();
  await expect(view.locator("[data-composer-settings-popover]")).toBeVisible();
  await expect(view.locator("[data-effort-input]")).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(view.locator("[data-composer-settings-popover]")).toHaveCount(0);
  await expect(view.locator("[data-mode-select]")).toBeVisible();
  await expect(view.locator("[data-composer-repo]")).toBeVisible();
  await expect(view.locator("[data-composer-branch]")).toBeVisible();
  await expect(view.locator("[data-base-branch]")).toBeVisible();

  await view.locator("[data-git-toggle]").click();
  await expect(view.locator("[data-git-panel]")).toBeVisible();
  expect(errors).toEqual([]);
});

test("archived threads settle at the bottom and restore under the project", async ({
  page,
}) => {
  const errors = [];
  page.on("pageerror", (err) => errors.push(String(err)));
  const proj = await post("/api/v1/projects", { path: mkRepo() });
  const th = await post(`/api/v1/projects/${proj.id}/threads`, {
    title: "settle me",
  });
  await page.goto(BASE);

  await page.locator(`[data-project-row="${proj.id}"]`).click();
  const row = page.locator(`[data-thread-row="${th.id}"]`);
  await expect(row).toBeVisible();
  await expect(page.locator("[data-settled]")).toHaveCount(0);

  await row.hover();
  await row.locator(`[data-archive-thread="${th.id}"]`).click();
  await expect(page.locator(`[data-node-wrap="${proj.id}"] [data-thread-row="${th.id}"]`)).toHaveCount(0);
  // The Archived section is collapsed by default on every load: the toggle
  // appears (counted, not hidden), collapsed, and must be expanded first.
  const toggle = page.locator("[data-settled-toggle]");
  await expect(toggle).toContainText("Archived");
  await expect(toggle).toHaveAttribute("aria-expanded", "false");
  await expect(page.locator("[data-settled]")).toHaveAttribute("data-settled-open", "false");
  await expect(page.locator(`[data-settled-row="${th.id}"]`)).toHaveCount(0);
  await toggle.click();
  await expect(toggle).toHaveAttribute("aria-expanded", "true");
  const settled = page.locator(`[data-settled-row="${th.id}"]`);
  await expect(settled).toBeVisible();

  await settled.locator(".title").click();
  await expect(page.locator("[data-view] .view-title")).toHaveText("settle me");
  await expect(page.locator("[data-composer-input]")).toHaveCount(0);
  await expect(page.locator("[data-thread-archived]")).toBeVisible();

  await settled.hover();
  await settled.locator(`[data-restore-thread="${th.id}"]`).click();
  await expect(page.locator("[data-settled]")).toHaveCount(0);
  await expect(page.locator(`[data-thread-row="${th.id}"]`)).toBeVisible();
  await expect(page.locator("[data-composer-input]")).toBeVisible();
  expect(errors).toEqual([]);
});
