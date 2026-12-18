// UI polish pass: the chat reading surface, the thread switcher, the
// settings entry and theme choice, the dismissable banner, the empty-thread
// intro, and the phone-width rail drawer.
//
// Runs the real line: a scripted stub model answers a live
// cmd/workbench-server, the built web/ shell runs in headless chromium.
// State assertions scoped to the element that produced them.
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const http = require("http");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7881;
const MODEL_PORT = 7882;
const BASE = `http://127.0.0.1:${SERVER_PORT}`;
const MODEL_URL = `http://127.0.0.1:${MODEL_PORT}/v1/chat/completions`;

const WRITE_PATH = "notes/hello.txt";
// Long enough to overflow the transcript, so the stick-to-bottom scroll is
// observable; ends in a fenced block so the code-block chrome renders.
const REPLY =
  Array.from({ length: 60 }, (_, i) => `Line ${i + 1} of the walkthrough.`).join("\n\n") +
  "\n\n```go\nfmt.Println(\"hi\")\n```\n\nLAST LINE";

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

function writeSSE(res, chunk) {
  res.writeHead(200, {
    "content-type": "text/event-stream",
    "cache-control": "no-cache",
  });
  res.end(`data: ${JSON.stringify(chunk)}\n\ndata: [DONE]\n\n`);
}

// Call 1: a write tool call. Call 2+: the long reply.
function startStubModel() {
  const calls = [];
  const server = http.createServer((req, res) => {
    let body = "";
    req.on("data", (c) => (body += c));
    req.on("end", () => {
      if (req.method !== "POST") {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify({ data: [{ id: "qwen" }] }));
        return;
      }
      calls.push(body);
      if (calls.length === 1) {
        writeSSE(res, {
          choices: [
            {
              delta: {
                tool_calls: [
                  {
                    index: 0,
                    id: "call_1",
                    type: "function",
                    function: {
                      name: "write",
                      arguments: JSON.stringify({
                        path: WRITE_PATH,
                        content: "hello\n",
                      }),
                    },
                  },
                ],
              },
            },
          ],
        });
        return;
      }
      writeSSE(res, { choices: [{ delta: { content: REPLY } }] });
    });
  });
  return new Promise((resolve) => {
    server.listen(MODEL_PORT, "127.0.0.1", () => resolve({ server, calls }));
  });
}

async function startServer(go) {
  let binDir = null;
  let serverBin = process.env.WORKBENCH_BIN;
  if (!serverBin) {
    binDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-polish-bin-"));
    serverBin = path.join(binDir, "workbench-server");
    execFileSync(go, ["build", "-o", serverBin, "./cmd/workbench-server"], {
      cwd: REPO,
      stdio: "pipe",
    });
  }
  const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-polish-data-"));
  const env = {
    ...process.env,
    HIRDFORGE_WORKBENCH_HOST: "127.0.0.1",
    HIRDFORGE_WORKBENCH_PORT: String(SERVER_PORT),
    HIRDFORGE_WORKBENCH_MODELS: "qwen",
    HIRDFORGE_WORKBENCH_MODEL: "qwen",
    HIRDFORGE_WORKBENCH_INFERENCE_URL: MODEL_URL,
    HIRDFORGE_WORKBENCH_DATA_DIR: dataDir,
  };
  const proc = spawn(serverBin, [], { env, stdio: "pipe" });
  proc.stdout.on("data", () => {});
  proc.stderr.on("data", () => {});
  await waitForPort(SERVER_PORT, 15000);
  return { proc };
}

async function api(method, pathname, payload) {
  const res = await fetch(`${BASE}${pathname}`, {
    method,
    headers: { "content-type": "application/json" },
    body: payload === undefined ? undefined : JSON.stringify(payload),
  });
  if (res.status >= 300) {
    throw new Error(`${method} ${pathname} -> ${res.status}: ${await res.text()}`);
  }
  return res.status === 204 ? null : res.json();
}

let model, server, proj;
const errors = [];

test.beforeAll(async () => {
  const go = process.env.WORKBENCH_BIN ? null : goBin();
  const repoDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-polish-repo-"));
  git(repoDir, "init");
  fs.writeFileSync(path.join(repoDir, "README.md"), "fixture\n");
  git(repoDir, "add", "-A");
  git(repoDir, "-c", "user.email=f@e", "-c", "user.name=f", "commit", "-m", "fixture");
  model = await startStubModel();
  server = await startServer(go);
  proj = await api("POST", "/api/v1/projects", { path: repoDir });
});

test.afterAll(async () => {
  if (server) server.proc.kill("SIGKILL");
  if (model) model.server.close();
});

test.beforeEach(async ({ page }) => {
  errors.length = 0;
  page.on("pageerror", (err) => errors.push(String(err)));
  page.on("console", (msg) => {
    if (msg.type() === "error") errors.push(msg.text());
  });
});

test("a turn reads as a chat: humane tool lines, code chrome, record under the reply, pinned to the latest", async ({
  page,
}) => {
  const th = await api("POST", `/api/v1/projects/${proj.id}/threads`, { title: "chat" });
  await api("PATCH", `/api/v1/threads/${th.id}`, { access_mode: "unmanaged" });
  await page.goto(BASE);
  await page.locator(`[data-thread-row="${th.id}"]`).click();

  // The empty thread explains where the agent will work before the first
  // prompt.
  const intro = page.locator("[data-thread-intro]");
  // An empty thread: nothing has run, so the character is asleep.
  await expect(intro.locator('[data-tomte="asleep"]')).toBeVisible();
  await expect(intro).toBeVisible();
  if (th.branch.startsWith("wb/")) {
    await expect(intro).not.toContainText(th.branch);
    await expect(page.locator("[data-composer-branch]")).toContainText("Isolated worktree");
  } else {
    await expect(intro).toContainText(th.branch);
  }
  await expect(intro).toContainText(/unmanaged/i);

  // The composer has focus on select: typing goes straight to the prompt.
  await page.keyboard.type("write the greeting");
  await page.keyboard.press("Enter");

  const turn = page.locator("[data-turn]");
  await expect(turn.locator('[data-turn-state="finished"]')).toBeVisible({ timeout: 30000 });
  await expect(intro).toHaveCount(0);

  // The transcript overflowed and stayed pinned to the latest line.
  const scroll = page.locator(".thread-scroll");
  await expect
    .poll(() =>
      scroll.evaluate((el) => el.scrollHeight - el.scrollTop - el.clientHeight),
    )
    .toBeLessThan(4);
  const overflowed = await scroll.evaluate((el) => el.scrollHeight > el.clientHeight);
  expect(overflowed).toBe(true);

  // Scrolling up lets go and offers the way back; the button returns.
  await scroll.evaluate((el) => el.scrollTo({ top: 0 }));
  const jump = page.locator("[data-jump-latest]");
  await expect(jump).toBeVisible();
  await jump.click();
  await expect
    .poll(() =>
      scroll.evaluate((el) => el.scrollHeight - el.scrollTop - el.clientHeight),
    )
    .toBeLessThan(4);
  await expect(jump).toHaveCount(0);

  // Completed turns fold their tool calls to one summary line by default
  // (Wave 2A); open the fold before inspecting the line.
  const fold = turn.locator("[data-tool-fold]");
  if ((await fold.getAttribute("data-tool-fold")) === "closed") {
    await turn.locator("[data-tools-toggle]").click();
  }
  // The tool line names what it touched — the path — not the raw JSON args.
  const line = turn.locator("[data-tool-line]");
  await expect(line.locator(".tool-target")).toHaveText(WRITE_PATH);
  await expect(line).not.toContainText('{"');
  // The args are one click away, pretty-printed.
  await expect(line.locator("[data-tool-args]")).toHaveCount(0);
  await line.locator("[data-tool-more]").click();
  await expect(line.locator("[data-tool-args]")).toContainText('"content"');

  // The fenced block renders with its language and a copy button.
  const block = turn.locator(".md-block");
  await expect(block.locator(".md-lang")).toHaveText("go");
  await expect(block.locator(".copy-btn")).toHaveCount(1);

  // The turn's record sits under the reply, not above the prompt.
  const after = await turn.evaluate((el) => {
    const reply = el.querySelector('[data-msg-role="assistant"]');
    const meta = el.querySelector("[data-turn-state]");
    return Boolean(
      reply && meta && reply.compareDocumentPosition(meta) & Node.DOCUMENT_POSITION_FOLLOWING,
    );
  });
  expect(after).toBe(true);

  expect(errors).toEqual([]);
});

test("Ctrl+K jumps to a thread by typing", async ({ page }) => {
  const a = await api("POST", `/api/v1/projects/${proj.id}/threads`, { title: "alpha notes" });
  const b = await api("POST", `/api/v1/projects/${proj.id}/threads`, { title: "bravo refactor" });
  await page.goto(BASE);
  await page.locator(`[data-thread-row="${a.id}"]`).click();
  await expect(page.locator("[data-view] .view-title")).toHaveText("alpha notes");

  await page.keyboard.press("Control+k");
  const palette = page.locator("[data-palette]");
  await expect(palette).toBeVisible();
  await page.keyboard.type("brav ref");
  await expect(palette.locator(".palette-row").first()).toContainText("bravo refactor");
  await page.keyboard.press("Enter");
  await expect(palette).toHaveCount(0);
  await expect(page.locator("[data-view] .view-title")).toHaveText("bravo refactor");
  await expect(page.locator(`[data-thread-row="${b.id}"]`)).toHaveClass(/selected/);

  // Escape closes without moving.
  await page.keyboard.press("Control+k");
  await expect(palette).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(palette).toHaveCount(0);
  await expect(page.locator("[data-view] .view-title")).toHaveText("bravo refactor");

  expect(errors).toEqual([]);
});

test("settings opens from the rail and the theme choice persists", async ({ page }) => {
  await page.goto(BASE);
  await page.locator("[data-open-settings]").click();
  await expect(page.locator("[data-settings-view]")).toBeVisible();

  const html = page.locator("html");
  // Fresh installs default to Dark Mode ("dark" stamped before first render).
  await expect(html).toHaveAttribute("data-theme", "dark");
  await expect(page.locator('[data-theme-choice="dark"]')).toHaveAttribute("aria-checked", "true");

  // Switching to Light stamps data-theme="light" and persists across reload.
  await page.locator('[data-theme-choice="light"]').click();
  await expect(html).toHaveAttribute("data-theme", "light");
  expect(await page.evaluate(() => localStorage.getItem("wb.theme"))).toBe("light");

  await page.reload();
  await expect(html).toHaveAttribute("data-theme", "light");
  await expect(page.locator('[data-theme-choice="light"]')).toHaveAttribute("aria-checked", "true");

  // System clears the data-theme stamp and persists "system" across reload.
  await page.locator('[data-theme-choice="system"]').click();
  await expect(html).not.toHaveAttribute("data-theme", /.+/);
  expect(await page.evaluate(() => localStorage.getItem("wb.theme"))).toBe("system");

  await page.reload();
  await expect(html).not.toHaveAttribute("data-theme", /.+/);
  await expect(page.locator('[data-theme-choice="system"]')).toHaveAttribute("aria-checked", "true");

  await page.locator("[data-settings-back]").click();
  await expect(page.locator("[data-settings-view]")).toHaveCount(0);
  expect(errors).toEqual([]);
});

test("the error banner can be dismissed", async ({ page }) => {
  await page.goto(`${BASE}/#thread/t_missing`);
  const banner = page.locator("[data-view] .banner");
  await expect(banner).toContainText("t_missing");
  // Loud until the operator dismisses it: the thread load that follows does
  // not quietly clear it.
  await page.waitForTimeout(1000);
  await expect(banner).toContainText("t_missing");
  await banner.locator(".banner-x").click();
  await expect(banner).toHaveCount(0);
});

test("at phone width the rail is a drawer", async ({ page }) => {
  const th = await api("POST", `/api/v1/projects/${proj.id}/threads`, { title: "pocket" });
  await page.setViewportSize({ width: 420, height: 820 });
  await page.goto(BASE);
  const rail = page.locator("[data-rail]");
  await expect(rail).toBeAttached();
  await expect(rail).not.toBeInViewport();

  await page.locator('[data-empty] [aria-label="open projects"]').click();
  await expect(rail).toBeInViewport();
  await page.locator(`[data-thread-row="${th.id}"]`).click();
  await expect(page.locator("[data-view] .view-title")).toHaveText("pocket");
  await expect(rail).not.toBeInViewport();
  expect(errors).toEqual([]);
});

test("at phone width a long transcript stays clipped below header and strips without overlap", async ({
  page,
}) => {
  const th = await api("POST", `/api/v1/projects/${proj.id}/threads`, {
    title: "mobile layout long conversation check",
  });
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto(BASE);
  await page.locator('[data-empty] [aria-label="open projects"]').click();
  await page.locator(`[data-thread-row="${th.id}"]`).click();
  await expect(page.locator("[data-view] .view-title")).toHaveText(
    "mobile layout long conversation check",
  );

  // Send a prompt to produce the 60-line REPLY that overflows the mobile transcript.
  await page.locator("[data-composer-input]").fill("give me the full walkthrough");
  await page.locator("[data-send-btn]").click();
  await expect(page.locator('[data-turn-state="finished"]')).toBeVisible({ timeout: 30000 });
  await expect(page.locator(".thread-scroll")).toContainText("LAST LINE");

  const metrics = await page.evaluate(() => {
    const head = document.querySelector(".thread-head");
    const heading = document.querySelector(".thread-heading");
    const body = document.querySelector(".thread-body");
    const main = document.querySelector(".thread-main");
    const scroll = document.querySelector(".thread-scroll");
    const childBar = document.querySelector("[data-child-tasks-bar]");
    const loopsBar = document.querySelector("[data-loops-bar]");
    const headRect = head.getBoundingClientRect();
    const headingRect = heading.getBoundingClientRect();
    const bodyRect = body.getBoundingClientRect();
    const mainRect = main.getBoundingClientRect();
    const scrollRect = scroll.getBoundingClientRect();
    const childRect = childBar ? childBar.getBoundingClientRect() : null;
    const loopsRect = loopsBar ? loopsBar.getBoundingClientRect() : null;
    const hitHead = document.elementFromPoint(
      headRect.left + headRect.width / 2,
      headRect.top + headRect.height / 2,
    );
    return {
      docScrollWidth: document.documentElement.scrollWidth,
      innerWidth: window.innerWidth,
      headingWidth: headingRect.width,
      headBottom: headRect.bottom,
      loopsBottom: loopsRect ? loopsRect.bottom : headRect.bottom,
      bodyTop: bodyRect.top,
      mainTop: mainRect.top,
      scrollTop: scrollRect.top,
      childBottom: childRect ? childRect.bottom : null,
      scrollOverflowed: scroll.scrollHeight > scroll.clientHeight,
      headNotOccluded: Boolean(hitHead && head.contains(hitHead)),
    };
  });

  expect(metrics.docScrollWidth).toBeLessThanOrEqual(metrics.innerWidth + 1);
  expect(metrics.headingWidth).toBeGreaterThanOrEqual(120);
  expect(metrics.headBottom).toBeLessThanOrEqual(metrics.bodyTop + 1);
  expect(metrics.loopsBottom).toBeLessThanOrEqual(metrics.bodyTop + 1);
  if (metrics.childBottom !== null) {
    expect(metrics.childBottom).toBeLessThanOrEqual(metrics.mainTop + 1);
  }
  expect(metrics.scrollTop).toBeGreaterThanOrEqual(metrics.mainTop - 1);
  expect(metrics.scrollOverflowed).toBe(true);
  expect(metrics.headNotOccluded).toBe(true);
  expect(errors).toEqual([]);
});

test("clicking Send dispatches the prompt without a page reload (B1, PR #155)", async ({
  page,
}) => {
  // B1 regression: the Send button used to be type="submit" inside the
  // composer form with no onSubmit preventDefault, so clicking it fired
  // an implicit browser GET and reloaded the whole SPA. Send is now
  // type="button" and ComposerShell always preventDefaults the form's
  // submit event. This asserts the URL survives the click (an implicit
  // submit would navigate) and the draft clears exactly once.
  const th = await api("POST", `/api/v1/projects/${proj.id}/threads`, {
    title: "send does not reload",
  });
  await api("PATCH", `/api/v1/threads/${th.id}`, { access_mode: "unmanaged" });
  await page.goto(BASE);
  await page.locator(`[data-thread-row="${th.id}"]`).click();
  // Marker installed after load: if the Send click caused a page reload,
  // this flag would be gone from the fresh document.
  await page.evaluate(() => {
    window.__b1Alive = true;
  });
  const urlBefore = page.url();
  await page.locator("[data-composer-input]").fill("hello, no reload please");
  await page.locator("[data-send-btn]").click();
  // No implicit form-submit navigation: same URL, same document (a full
  // reload wipes the marker; an implicit GET submit changes the URL).
  expect(page.url()).toBe(urlBefore);
  expect(await page.evaluate(() => window.__b1Alive === true)).toBe(true);
  await expect(page.locator("[data-composer-input]")).toHaveValue("");
  await expect(page.locator("[data-turn-state]")).toBeVisible({ timeout: 30000 });
  expect(page.url()).toBe(urlBefore);
  expect(errors).toEqual([]);
});

test("an untitled thread takes its name from the first prompt, and the header renames it", async ({
  page,
}) => {
  // Runs after the chat test, so the stub answers with the plain reply.
  const th = await api("POST", `/api/v1/projects/${proj.id}/threads`, {});
  expect(th.title).toBe(`thread ${th.id}`);
  await page.goto(BASE);
  const row = page.locator(`[data-thread-row="${th.id}"]`);
  await row.click();

  await page.locator("[data-composer-input]").fill("Audit the retry path\nand more detail");
  await page.locator("[data-send-btn]").click();
  await expect(row.locator(".title")).toHaveText("Audit the retry path");
  const title = page.locator("[data-thread-title]");
  await expect(title).toHaveText("Audit the retry path");

  // Escape leaves the name alone.
  await title.click();
  await page.locator("[data-title-input]").fill("never saved");
  await page.keyboard.press("Escape");
  await expect(title).toHaveText("Audit the retry path");

  // Enter saves; the rail follows and a reload keeps it.
  await title.click();
  await page.locator("[data-title-input]").fill("Retry audit, part 1");
  await page.keyboard.press("Enter");
  await expect(title).toHaveText("Retry audit, part 1");
  await expect(row.locator(".title")).toHaveText("Retry audit, part 1");
  await page.reload();
  await expect(page.locator(`[data-thread-row="${th.id}"] .title`)).toHaveText("Retry audit, part 1");
  expect(errors).toEqual([]);
});

test("archive, restore, and a two-step delete from the rail", async ({ page }) => {
  const repoDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-polish-arch-"));
  git(repoDir, "init");
  fs.writeFileSync(path.join(repoDir, "README.md"), "fixture\n");
  git(repoDir, "add", "-A");
  git(repoDir, "-c", "user.email=f@e", "-c", "user.name=f", "commit", "-m", "fixture");
  const p2 = await api("POST", "/api/v1/projects", { path: repoDir });
  const keep = await api("POST", `/api/v1/projects/${p2.id}/threads`, { title: "keep me" });
  const doomed = await api("POST", `/api/v1/projects/${p2.id}/threads`, { title: "doomed" });

  await page.goto(BASE);
  const rail = page.locator("[data-rail]");
  const settled = page.locator("[data-settled]");
  // The Archived section is collapsed by default on every load; tests expand
  // it explicitly before interacting with settled rows/projects.
  const settledToggle = page.locator("[data-settled-toggle]");
  const expandSettled = async () => {
    // Expand only if collapsed: the section stays open once the operator
    // (or an earlier step in this test) expanded it within the same load.
    if (
      (await settledToggle.getAttribute("aria-expanded")) === "false"
    ) {
      await settledToggle.click();
    }
    await expect(settledToggle).toHaveAttribute("aria-expanded", "true");
  };

  // Archive a thread: it leaves the project and lands in Archived.
  await page.locator(`[data-project-row="${p2.id}"]`).click();
  const keepRow = page.locator(`[data-thread-row="${keep.id}"]`);
  await keepRow.hover();
  await keepRow.locator(`[data-archive-thread="${keep.id}"]`).click();
  await expect(keepRow).toHaveCount(0);
  await expect(settled).toHaveCount(1);
  await expect(settled).toHaveAttribute("data-settled-open", "false");
  await expandSettled();
  const keepSettled = settled.locator(`[data-settled-row="${keep.id}"]`);
  await expect(keepSettled).toBeVisible();

  // Opening it shows the archived notice; Restore there brings it back.
  await keepSettled.click();
  await page.locator("[data-restore-current]").click();
  await expect(page.locator(`[data-thread-row="${keep.id}"]`)).toBeVisible();
  await expect(page.locator("[data-thread-archived]")).toHaveCount(0);

  // Delete is two clicks: the first arms, Escape disarms, nothing is gone.
  const doomedRow = page.locator(`[data-thread-row="${doomed.id}"]`);
  await doomedRow.hover();
  await doomedRow.locator(`[data-delete-thread="${doomed.id}"]`).click();
  const confirm = doomedRow.locator("[data-delete-confirm]");
  await expect(confirm).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(confirm).toHaveCount(0);
  await expect(doomedRow).toBeVisible();
  // Arm again and confirm: the thread is gone, server-side too.
  await doomedRow.hover();
  await doomedRow.locator(`[data-delete-thread="${doomed.id}"]`).click();
  await doomedRow.locator("[data-delete-confirm]").click();
  await expect(doomedRow).toHaveCount(0);
  const left = await api("GET", `/api/v1/projects/${p2.id}/threads`);
  expect(left.map((t) => t.id)).toEqual([keep.id]);

  // Archive the project: it leaves the working list for Archived, where
  // its threads can still be opened; Restore brings it back.
  const projRow = page.locator(`[data-project-row="${p2.id}"]`);
  await projRow.hover();
  await projRow.locator(`[data-archive-project="${p2.id}"]`).click();
  await expect(rail.locator(`[data-project-row="${p2.id}"]`)).toHaveCount(0);
  await expandSettled();
  const archivedProj = settled.locator(`[data-settled-project="${p2.id}"]`);
  await expect(archivedProj).toBeVisible();
  await archivedProj.locator(".settled-node").click();
  await expect(archivedProj.locator(`[data-settled-row="${keep.id}"]`)).toBeVisible();
  await archivedProj.locator(".settled-node").hover();
  await archivedProj.locator(`[data-restore-project="${p2.id}"]`).click();
  await expect(rail.locator(`[data-project-row="${p2.id}"]`)).toBeVisible();
  await expect(settled.locator(`[data-settled-project="${p2.id}"]`)).toHaveCount(0);
  expect(errors).toEqual([]);
});
