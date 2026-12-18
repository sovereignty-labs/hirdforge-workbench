// End-to-end Playwright test for the Tomtes autotile: Projects 1-for-1
// full-bleed drag-to-tile, reload persistence, and clean collapse.
//
// Runs the real line: live cmd/workbench-server on port 7850, built web/
// shell in headless Chromium, real SQLite WAL store, two seeded Tomtes, zero
// console or page errors.
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7850;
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
    binDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-tat-bin-"));
    serverBin = path.join(binDir, "workbench-server");
    execFileSync(go, ["build", "-o", serverBin, "./cmd/workbench-server"], {
      cwd: REPO,
      stdio: "pipe",
    });
  }
  const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-tat-data-"));
  const env = {
    ...process.env,
    HIRDFORGE_WORKBENCH_HOST: "127.0.0.1",
    HIRDFORGE_WORKBENCH_PORT: String(SERVER_PORT),
    HIRDFORGE_WORKBENCH_MODELS: "qwen",
    HIRDFORGE_WORKBENCH_MODEL: "qwen",
    HIRDFORGE_WORKBENCH_DATA_DIR: dataDir,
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

let server;

test.beforeAll(async () => {
  const go = process.env.WORKBENCH_BIN ? null : goBin();
  server = await startServer(go);
});

test.afterAll(async () => {
  // Temp-dir cleanup must survive the SIGKILL race: the killed server can
  // still be flushing SQLite writes into the dir, so retry briefly and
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
});

function seedTomteTranscript(dataDir, threadId) {
  const dbPath = path.join(dataDir, "state.sqlite");
  const py = `
import sqlite3, sys
db_path, thread_id = sys.argv[1], sys.argv[2]
conn = sqlite3.connect(db_path, timeout=10.0)
conn.execute(
    "INSERT INTO sessions (id, thread_id, status, task, model, mode, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?)",
    ("s_round_1", thread_id, "finished", "", "qwen", "standard", "2026-12-06T01:00:00Z", "2026-12-06T01:00:10Z")
)
conn.execute(
    "INSERT INTO turns (id, thread_id, session_id, endpoint_id, model, access_mode, state, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?)",
    ("u_round_1", thread_id, "s_round_1", "default", "qwen", "standard", "finished", "2026-12-06T01:00:00Z", "2026-12-06T01:00:10Z")
)
conn.execute(
    "INSERT INTO messages (id, thread_id, turn_id, role, text, created_at) VALUES (?,?,?,?,?,?)",
    ("m_round_u", thread_id, "u_round_1", "user", "Begin your round. Audit read-only.", "2026-12-06T01:00:00Z")
)
conn.execute(
    "INSERT INTO messages (id, thread_id, turn_id, role, text, created_at) VALUES (?,?,?,?,?,?)",
    ("m_round_a", thread_id, "u_round_1", "assistant", "Patrol report: zero anomalies found.", "2026-12-06T01:00:09Z")
)
conn.execute(
    "INSERT INTO sessions (id, thread_id, status, task, model, mode, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?)",
    ("s_chat_1", thread_id, "finished", "", "qwen", "standard", "2026-12-06T02:00:00Z", "2026-12-06T02:00:05Z")
)
conn.execute(
    "INSERT INTO turns (id, thread_id, session_id, endpoint_id, model, access_mode, state, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?)",
    ("u_chat_1", thread_id, "s_chat_1", "default", "qwen", "standard", "finished", "2026-12-06T02:00:00Z", "2026-12-06T02:00:05Z")
)
conn.execute(
    "INSERT INTO messages (id, thread_id, turn_id, role, text, created_at) VALUES (?,?,?,?,?,?)",
    ("m_chat_u", thread_id, "u_chat_1", "user", "Hey Chuck, status check?", "2026-12-06T02:00:00Z")
)
conn.execute(
    "INSERT INTO messages (id, thread_id, turn_id, role, text, created_at) VALUES (?,?,?,?,?,?)",
    ("m_chat_a", thread_id, "u_chat_1", "assistant", "All quiet on my watch.", "2026-12-06T02:00:04Z")
)
conn.commit()
conn.close()
`;
  execFileSync("python3", ["-c", py, dbPath, threadId], { stdio: "pipe" });
}

function seedTomteLongTalk(dataDir, threadId) {
  const dbPath = path.join(dataDir, "state.sqlite");
  const py = `
import sqlite3, sys
db_path, thread_id = sys.argv[1], sys.argv[2]
conn = sqlite3.connect(db_path, timeout=10.0)
conn.execute(
    "INSERT INTO sessions (id, thread_id, status, task, model, mode, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?)",
    ("s_long_1", thread_id, "finished", "", "qwen", "standard", "2026-12-06T03:00:00Z", "2026-12-06T03:00:10Z")
)
conn.execute(
    "INSERT INTO turns (id, thread_id, session_id, endpoint_id, model, access_mode, state, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?)",
    ("u_long_1", thread_id, "s_long_1", "default", "qwen", "standard", "finished", "2026-12-06T03:00:00Z", "2026-12-06T03:00:10Z")
)
conn.execute(
    "INSERT INTO messages (id, thread_id, turn_id, role, text, created_at) VALUES (?,?,?,?,?,?)",
    (
        "m_long_u",
        thread_id,
        "u_long_1",
        "user",
        "Inspect /home/user/.hirdforge-workbench/worktrees/p_1_766ceee6/very-long-unbroken-segment-test and report whether the layout wraps cleanly.",
        "2026-12-06T03:00:00Z",
    )
)
conn.execute(
    "INSERT INTO messages (id, thread_id, turn_id, role, text, created_at) VALUES (?,?,?,?,?,?)",
    (
        "m_long_a",
        thread_id,
        "u_long_1",
        "assistant",
        "Checked /home/user/.hirdforge-workbench/worktrees/p_1_766ceee6/very-long-unbroken-segment-test and verified https://git.example.test/org/workbench/pulls/141/files#very-long-unbroken-anchor-segment. Multi-sentence prose should wrap cleanly across multiple lines inside the scrollable tile body without clipping or overflowing horizontally off the right edge of the window.",
        "2026-12-06T03:00:08Z",
    )
)
conn.commit()
conn.close()
`;
  execFileSync("python3", ["-c", py, dbPath, threadId], { stdio: "pipe" });
}

test("tomte autotile: drag-to-tile, geometry, zoom, shortcuts, composer, reload & collapse", async ({
  page,
}) => {
  await page.setViewportSize({ width: 1440, height: 900 });
  const consoleErrors = [];
  const pageErrors = [];
  page.on("pageerror", (err) => pageErrors.push(String(err)));
  page.on("console", (msg) => {
    if (msg.type() === "error") consoleErrors.push(msg.text());
  });

  // Seed two Tomtes, with realistic long Talk prose + unbroken path/URL on A.
  const tomteA = await post("/api/v1/tomtes", {
    name: "Autotile A",
    role: "lane a /home/user/.hirdforge-workbench/worktrees/p_1_766ceee6/very-long-unbroken-segment-test",
  });
  const tomteB = await post("/api/v1/tomtes", { name: "Autotile B", role: "lane b" });
  expect(tomteA.id).toBeTruthy();
  expect(tomteB.id).toBeTruthy();
  seedTomteLongTalk(server.dataDir, tomteA.thread_id);

  await page.goto(`${BASE}#tomte`);

  // Tomte A is auto-selected: the single-stream inspector shows its hero.
  await expect(page.locator(`[data-tomte-row="${tomteA.id}"]`)).toBeVisible();
  await expect(page.locator("[data-tomte-hero]")).toBeVisible();
  await expect(page.locator("[data-tomte-stage-view]")).toHaveCount(0);

  // ── 1. Drag Tomte B from the rail onto <main> while viewing Tomte A ──────
  // The rail docks LEFT by default, so the drag starts at the left edge and
  // moves rightward into <main> (the rail is 288px wide — +200 would still
  // be inside the row — so target <main>'s own center).
  const rowB = page.locator(`[data-tomte-row="${tomteB.id}"]`);
  const mainView = page.locator("[data-view]");
  const rowBox = await rowB.boundingBox();
  const mainBox = await mainView.boundingBox();
  expect(rowBox).not.toBeNull();
  expect(mainBox).not.toBeNull();
  await rowB.hover();
  await page.mouse.down();
  // Move in steps so Chromium registers the drag (dragstart fires past the
  // 4px threshold) and the <main> dragover overlay lights up.
  const targetX = mainBox.x + mainBox.width / 2;
  const targetY = rowBox.y + rowBox.height / 2;
  for (let i = 1; i <= 8; i += 1) {
    await page.mouse.move(rowBox.x + ((targetX - rowBox.x) * i) / 8, targetY);
    await page.waitForTimeout(20);
  }
  // The drop banner names the active Tomte while over <main>.
  await expect(mainView.locator("[data-tomte-main-drop]")).toHaveAttribute(
    "data-tomte-main-drop",
    "true",
  );
  await page.mouse.up();

  // ── 2. Full-bleed 2-tile grid + geometry & zero overlap at 1440px ───────
  const stageView = page.locator("[data-tomte-stage-view]");
  await expect(stageView).toBeVisible();
  await expect(page.locator("[data-tomte-hero]")).toHaveCount(0);
  const tileA = stageView.locator(`[data-tomte-id="${tomteA.id}"]`);
  const tileB = stageView.locator(`[data-tomte-id="${tomteB.id}"]`);
  await expect(tileA).toBeVisible();
  await expect(tileB).toBeVisible();
  await expect(stageView.locator(".tsg-tile")).toHaveCount(2);
  await expect(page.locator(".tomte-workspace.is-tiled")).toBeVisible();
  await expect(page.locator(".tomte-workspace-inner")).toHaveCount(0);
  await expect(stageView.locator("[data-tomte-stage-exit]")).toBeVisible();

  // Both tiles fill >= 80% of .tsg-grid height (never shrunk at top) and do not overlap.
  const gridBox = await stageView.locator(".tsg-grid").boundingBox();
  const boxA = await tileA.boundingBox();
  const boxB = await tileB.boundingBox();
  expect(gridBox).not.toBeNull();
  expect(boxA).not.toBeNull();
  expect(boxB).not.toBeNull();
  expect(boxA.height).toBeGreaterThanOrEqual(gridBox.height * 0.8);
  expect(boxB.height).toBeGreaterThanOrEqual(gridBox.height * 0.8);
  const hitChecks1440 = await page.evaluate(({ idA, idB }) => {
    const check = (id) => {
      const el = document.querySelector(`[data-tomte-id="${id}"]`);
      const r = el.getBoundingClientRect();
      const hit = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2);
      return Boolean(hit && el.contains(hit));
    };
    return { a: check(idA), b: check(idB) };
  }, { idA: tomteA.id, idB: tomteB.id });
  expect(hitChecks1440).toEqual({ a: true, b: true });

  // Seeded long message & path/URL must render inside tile A with >= 13px font and zero horizontal overflow.
  await expect(tileA.locator(".tsg-line").first()).toBeVisible();
  await expect(tileA).toContainText("/home/user/.hirdforge-workbench/worktrees/p_1_766ceee6/very-long-unbroken-segment-test");

  const assertTileWrapAndTypography = async () => {
    const report = await page.evaluate(({ idA, idB }) => {
      const problems = [];
      let checkedLines = 0;
      for (const id of [idA, idB]) {
        const tile = document.querySelector(`[data-tomte-id="${id}"]`);
        if (!tile) {
          problems.push(`missing tile ${id}`);
          continue;
        }
        const tileRect = tile.getBoundingClientRect();
        if (tile.scrollWidth > tile.clientWidth + 1) {
          problems.push(`tile ${id} scrollWidth ${tile.scrollWidth} > clientWidth ${tile.clientWidth}`);
        }
        const nodes = tile.querySelectorAll(
          ".tsg-line, .tsg-line-text, .tsg-body, .tsg-evidence, .tsg-hold, .tsg-hold-row, .tsg-hold-text, .tsg-blurb",
        );
        for (const el of nodes) {
          const r = el.getBoundingClientRect();
          if (r.right > tileRect.right + 1) {
            problems.push(`${id} ${el.className} right ${r.right} > tile.right ${tileRect.right}`);
          }
          if (el.scrollWidth > el.clientWidth + 1) {
            problems.push(`${id} ${el.className} scrollWidth ${el.scrollWidth} > clientWidth ${el.clientWidth}`);
          }
        }
        for (const line of tile.querySelectorAll(".tsg-line")) {
          checkedLines += 1;
          const fs = parseFloat(getComputedStyle(line).fontSize);
          if (!(fs >= 13)) {
            problems.push(`${id} .tsg-line fontSize ${fs} < 13`);
          }
        }
      }
      return { problems, checkedLines };
    }, { idA: tomteA.id, idB: tomteB.id });
    expect(report.checkedLines).toBeGreaterThanOrEqual(2);
    expect(report.problems).toEqual([]);
  };

  await assertTileWrapAndTypography();

  // ── 3. Narrow viewport (700px): stacked tiles keep safe height & zero overlap ──
  await page.setViewportSize({ width: 700, height: 800 });
  const narrowBoxA = await tileA.boundingBox();
  const narrowBoxB = await tileB.boundingBox();
  expect(narrowBoxA.height).toBeGreaterThanOrEqual(160);
  expect(narrowBoxB.height).toBeGreaterThanOrEqual(160);
  expect(narrowBoxA.y + narrowBoxA.height).toBeLessThanOrEqual(narrowBoxB.y + 1);
  const hitChecks700 = await page.evaluate(({ idA, idB }) => {
    const check = (id) => {
      const el = document.querySelector(`[data-tomte-id="${id}"]`);
      const r = el.getBoundingClientRect();
      const hit = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2);
      return Boolean(hit && el.contains(hit));
    };
    return { a: check(idA), b: check(idB) };
  }, { idA: tomteA.id, idB: tomteB.id });
  expect(hitChecks700).toEqual({ a: true, b: true });
  await assertTileWrapAndTypography();
  await page.setViewportSize({ width: 1440, height: 900 });

  // ── 4. Alt+1 / Alt+2 focus tiles without switching workspace modes ──────
  await page.keyboard.press("Alt+1");
  await expect(page.locator('[data-mode-tab="tomte"]')).toHaveAttribute("aria-selected", "true");
  await expect(tileA).toHaveAttribute("data-tomte-focused", "true");
  await expect(stageView.locator("[data-tomte-stage-composer-head]")).toContainText("Autotile A");

  await page.keyboard.press("Alt+2");
  await expect(page.locator('[data-mode-tab="tomte"]')).toHaveAttribute("aria-selected", "true");
  await expect(tileB).toHaveAttribute("data-tomte-focused", "true");
  await expect(stageView.locator("[data-tomte-stage-composer-head]")).toContainText("Autotile B");

  // ── 5. Docked Talk composer works in tiled mode ─────────────────────────
  const stageTalkInput = stageView.locator("[data-tomte-stage-talk-input]");
  await expect(stageTalkInput).toBeVisible();
  await stageTalkInput.fill("Quick status ping from stage");
  await expect(stageView.locator("[data-tomte-stage-talk-send]")).toBeEnabled();
  await stageTalkInput.fill("");

  // ── 6. Zoom mode renders ONLY the zoomed tile full-height; Esc restores ─
  await tileA.locator(`[data-tomte-zoom-btn="${tomteA.id}"]`).click();
  await expect(stageView.locator(".tsg-tile")).toHaveCount(1);
  await expect(tileA).toBeVisible();
  await expect(stageView.locator("[data-tomte-stage-zoom-chip]")).toBeVisible();
  const zoomedGridBox = await stageView.locator(".tsg-grid").boundingBox();
  const zoomedTileBox = await tileA.boundingBox();
  expect(zoomedTileBox.height).toBeGreaterThanOrEqual(zoomedGridBox.height * 0.8);
  expect(zoomedTileBox.width).toBeGreaterThanOrEqual(zoomedGridBox.width * 0.8);

  await page.keyboard.press("Escape");
  await expect(stageView.locator(".tsg-tile")).toHaveCount(2);

  // ── 7. Reload: BOTH tiles persist (pruneMissingTomtes no longer wipes) ──
  await page.reload();
  await expect(page.locator('[data-mode-tab="tomte"]')).toHaveAttribute(
    "aria-selected",
    "true",
  );
  await expect(stageView).toBeVisible();
  await expect(stageView.locator(`[data-tomte-id="${tomteA.id}"]`)).toBeVisible();
  await expect(stageView.locator(`[data-tomte-id="${tomteB.id}"]`)).toBeVisible();
  await expect(page.locator("[data-tomte-hero]")).toHaveCount(0);

  // ── 8. × on tile B collapses cleanly back to single-Tomte view ──────────
  await tileB.locator(".tsg-close").click();
  // One tile is single-stream: the stage empties and the survivor's full
  // inspector takes over — no stuck 1-tile phantom, no hero-less grid.
  await expect(stageView).toHaveCount(0);
  await expect(page.locator("[data-tomte-hero]")).toBeVisible();
  await expect(page.locator(".tomte-workspace-inner")).toBeVisible();

  expect(consoleErrors).toEqual([]);
  expect(pageErrors).toEqual([]);
});

test("tomte selection stays pinned (no URL hash snap-back) and separates Talk vs Autonomous Log", async ({
  page,
}) => {
  const consoleErrors = [];
  const pageErrors = [];
  page.on("pageerror", (err) => pageErrors.push(String(err)));
  page.on("console", (msg) => {
    if (msg.type() === "error") consoleErrors.push(msg.text());
  });

  const danny = await post("/api/v1/tomtes", { name: "Danny", role: "watchdog" });
  const chuck = await post("/api/v1/tomtes", { name: "Chuck", role: "night patrol" });
  seedTomteTranscript(server.dataDir, chuck.thread_id);

  // Open deep-linked directly to Danny.
  await page.goto(`${BASE}#tomte/${danny.id}`);
  await expect(page.locator(`[data-tomte-row="${danny.id}"]`)).toHaveAttribute(
    "aria-current",
    "page",
  );
  await expect(page.locator(".tomte-hero-name")).toHaveText("Danny");

  // Click Chuck in the rail -> selection and URL hash move to Chuck.
  await page.locator(`[data-tomte-row="${chuck.id}"]`).click();
  await expect(page.locator(`[data-tomte-row="${chuck.id}"]`)).toHaveAttribute(
    "aria-current",
    "page",
  );
  await expect(page.locator(".tomte-hero-name")).toHaveText("Chuck");
  await expect.poll(() => page.evaluate(() => window.location.hash)).toBe(`#tomte/${chuck.id}`);

  // Trigger a live background state update (pause + wake Danny via API and refresh)
  // — selection must NEVER snap back to Danny.
  await post(`/api/v1/tomtes/${danny.id}/pause`, {});
  await post(`/api/v1/tomtes/${danny.id}/wake`, {});
  await page.waitForTimeout(300);
  await expect(page.locator(`[data-tomte-row="${chuck.id}"]`)).toHaveAttribute(
    "aria-current",
    "page",
  );
  await expect(page.locator(".tomte-hero-name")).toHaveText("Chuck");

  // Talk-first separation: Talk shows direct chat only (never "Begin your round.").
  await expect(page.locator('[data-tomte-tab="talk"]')).toHaveAttribute("aria-selected", "true");
  const talkPanel = page.locator('[data-tomte-panel="talk"]');
  await expect(talkPanel).toContainText("Hey Chuck, status check?");
  await expect(talkPanel).toContainText("All quiet on my watch.");
  await expect(talkPanel).not.toContainText("Begin your round.");

  // Autonomous Log shows patrol rounds and hides direct operator turns.
  await page.locator('[data-tomte-tab="log"]').click();
  const logPanel = page.locator('[data-tomte-panel="log"]');
  await expect(logPanel).toBeVisible();
  await expect(logPanel).toContainText("Begin your round.");
  await expect(logPanel).toContainText("Patrol report: zero anomalies found.");
  await expect(logPanel).not.toContainText("Hey Chuck, status check?");

  expect(consoleErrors).toEqual([]);
  expect(pageErrors).toEqual([]);
});

function seedTomteOverflowTalk(dataDir, threadId, turnCount = 10) {
  const dbPath = path.join(dataDir, "state.sqlite");
  const py = `
import sqlite3, sys
db_path, thread_id, count = sys.argv[1], sys.argv[2], int(sys.argv[3])
conn = sqlite3.connect(db_path, timeout=10.0)
for i in range(1, count + 1):
    sid = f"s_scroll_{i}"
    tid = f"u_scroll_{i}"
    ts_u = f"2026-12-06T04:{i:02d}:00Z"
    ts_a = f"2026-12-06T04:{i:02d}:05Z"
    conn.execute(
        "INSERT INTO sessions (id, thread_id, status, task, model, mode, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?)",
        (sid, thread_id, "finished", "", "qwen", "standard", ts_u, ts_a),
    )
    conn.execute(
        "INSERT INTO turns (id, thread_id, session_id, endpoint_id, model, access_mode, state, started_at, finished_at) VALUES (?,?,?,?,?,?,?,?,?)",
        (tid, thread_id, sid, "default", "qwen", "standard", "finished", ts_u, ts_a),
    )
    conn.execute(
        "INSERT INTO messages (id, thread_id, turn_id, role, text, created_at) VALUES (?,?,?,?,?,?)",
        (f"m_scroll_u_{i}", thread_id, tid, "user", f"Kit prompt #{i}: check status of lane {i}.", ts_u),
    )
    conn.execute(
        "INSERT INTO messages (id, thread_id, turn_id, role, text, created_at) VALUES (?,?,?,?,?,?)",
        (
            f"m_scroll_a_{i}",
            thread_id,
            tid,
            "assistant",
            f"Seeded Val reply #{i}:\\n\\n- Verified worker {i} health and queue state.\\n- All checks green on lane {i} with detailed diagnostic summary line for overflow.",
            ts_a,
        ),
    )
conn.commit()
conn.close()
`;
  execFileSync("python3", ["-c", py, dbPath, threadId, String(turnCount)], { stdio: "pipe" });
}

test("tomte chat autoscroll: single-Tomte Talk and tiled Stage body stick to bottom", async ({
  page,
}) => {
  await page.setViewportSize({ width: 1440, height: 900 });
  const consoleErrors = [];
  const pageErrors = [];
  page.on("pageerror", (err) => pageErrors.push(String(err)));
  page.on("console", (msg) => {
    if (msg.type() === "error") consoleErrors.push(msg.text());
  });

  const val = await post("/api/v1/tomtes", {
    name: "Val Kyrie",
    role: "chat autoscroll patrol",
  });
  const partner = await post("/api/v1/tomtes", {
    name: "Scroll Partner",
    role: "stage companion",
  });
  expect(val.id).toBeTruthy();
  expect(partner.id).toBeTruthy();

  seedTomteOverflowTalk(server.dataDir, val.thread_id, 10);

  // Augment GET/POST messages for Val Kyrie so sending a Talk message yields
  // an immediate multi-paragraph assistant reply without external inference.
  const extraTurns = [];
  const extraMessages = [];
  let replySeq = 0;

  await page.route(`**/api/v1/threads/${val.thread_id}/messages`, async (route) => {
    const req = route.request();
    if (req.method() === "POST") {
      const body = req.postDataJSON();
      replySeq += 1;
      const turnId = `u_live_${replySeq}`;
      const sessionId = `s_live_${replySeq}`;
      const tsUser = `2026-12-06T05:${String(replySeq).padStart(2, "0")}:00Z`;
      const tsAssistant = `2026-12-06T05:${String(replySeq).padStart(2, "0")}:04Z`;
      extraTurns.push({
        id: turnId,
        session_id: sessionId,
        endpoint_id: "default",
        model: "qwen",
        effort: null,
        access_mode: "standard",
        state: "finished",
        started_at: tsUser,
        finished_at: tsAssistant,
        tool_lines: [],
      });
      extraMessages.push(
        {
          id: `m_live_u_${replySeq}`,
          thread_id: val.thread_id,
          turn_id: turnId,
          role: "user",
          text: body.text,
          created_at: tsUser,
        },
        {
          id: `m_live_a_${replySeq}`,
          thread_id: val.thread_id,
          turn_id: turnId,
          role: "assistant",
          text: [
            `Val Kyrie reply #${replySeq}: received "${body.text}".`,
            "",
            "1. Confirmed the transcript viewport stays pinned to the bottom.",
            "2. Multi-paragraph markdown response should remain fully visible without leaving the tail below the fold.",
            "3. Final diagnostic confirmation line at the very end of the reply.",
          ].join("\n"),
          created_at: tsAssistant,
        },
      );
      await route.fulfill({
        status: 201,
        contentType: "application/json",
        body: JSON.stringify({
          id: sessionId,
          thread_id: val.thread_id,
          status: "finished",
          task: "",
          model: "qwen",
          mode: "standard",
          started_at: tsUser,
          finished_at: tsAssistant,
        }),
      });
      return;
    }

    const res = await route.fetch();
    const json = await res.json();
    await route.fulfill({
      status: res.status(),
      contentType: "application/json",
      body: JSON.stringify({
        ...json,
        turns: [...(json.turns || []), ...extraTurns],
        messages: [...(json.messages || []), ...extraMessages],
      }),
    });
  });

  // Wire a lightweight WebSocket route for Val's thread so we can also stream
  // live text_delta frames into TomteTalkStream and verify autoscroll.
  const valThreadRes = await fetch(`${BASE}/api/v1/threads/${val.thread_id}`);
  const valThread = await valThreadRes.json();
  let wsClient = null;
  let wsSeq = 1;
  await page.routeWebSocket(`**/api/v1/threads/${val.thread_id}/events*`, (ws) => {
    wsClient = ws;
    ws.send(
      JSON.stringify({
        ts: "2026-12-06T05:00:00Z",
        thread_id: val.thread_id,
        session_id: null,
        seq: wsSeq++,
        kind: "snapshot",
        payload: { thread: valThread, session: null },
      }),
    );
  });

  const scrollMetrics = async (locator) =>
    locator.evaluate((el) => ({
      scrollTop: el.scrollTop,
      scrollHeight: el.scrollHeight,
      clientHeight: el.clientHeight,
      distFromBottom: el.scrollHeight - el.scrollTop - el.clientHeight,
    }));

  // ── 1. Single-Tomte Talk initial load autoscrolls to bottom ─────────────
  await page.goto(`${BASE}#tomte/${val.id}`);
  const talkScroll = page.locator(".tomte-talk-scroll");
  await expect(talkScroll).toBeVisible();
  await expect(talkScroll).toContainText("Seeded Val reply #10");

  await expect
    .poll(async () => {
      const m = await scrollMetrics(talkScroll);
      return m.scrollHeight > m.clientHeight + 50 && m.distFromBottom <= 4;
    })
    .toBe(true);

  // ── 2. Switching away and back to "talk" re-pins & scrolls to bottom ────
  await talkScroll.evaluate((el) => {
    el.scrollTop = 0;
  });
  await expect
    .poll(async () => (await scrollMetrics(talkScroll)).scrollTop)
    .toBe(0);

  await page.locator('[data-tomte-tab="log"]').click();
  await expect(page.locator('[data-tomte-panel="log"]')).toBeVisible();
  await page.locator('[data-tomte-tab="talk"]').click();
  await expect(talkScroll).toBeVisible();
  await expect
    .poll(async () => (await scrollMetrics(talkScroll)).distFromBottom <= 4)
    .toBe(true);

  // ── 3. Sending a Talk message snaps back & scrolls reply to bottom ──────
  await talkScroll.evaluate((el) => {
    el.scrollTop = 0;
  });
  await expect
    .poll(async () => (await scrollMetrics(talkScroll)).scrollTop)
    .toBe(0);

  const talkInput = page.locator("[data-tomte-talk-input]");
  await talkInput.fill("Hey Val, check scroll!");
  await page.locator("[data-tomte-talk-send]").click();
  await expect(talkScroll).toContainText("Val Kyrie reply #1");
  await expect
    .poll(async () => (await scrollMetrics(talkScroll)).distFromBottom <= 4)
    .toBe(true);

  // ── 4. Live streaming text_delta grows .tomte-talk-scroll & keeps pinned ──
  expect(wsClient).not.toBeNull();
  wsClient.send(
    JSON.stringify({
      ts: "2026-12-06T05:10:00Z",
      thread_id: val.thread_id,
      session_id: "s_stream_1",
      seq: wsSeq++,
      kind: "session_started",
      payload: { session_id: "s_stream_1", model: "qwen" },
    }),
  );
  wsClient.send(
    JSON.stringify({
      ts: "2026-12-06T05:10:01Z",
      thread_id: val.thread_id,
      session_id: "s_stream_1",
      seq: wsSeq++,
      kind: "text_delta",
      payload: {
        delta:
          "Streaming Val chunk:\n\n- Line A\n- Line B\n- Line C\n- Line D\n- Line E\n- Line F at the bottom",
      },
    }),
  );
  await expect(talkScroll).toContainText("Line F at the bottom");
  await expect
    .poll(async () => (await scrollMetrics(talkScroll)).distFromBottom <= 4)
    .toBe(true);

  // Manual scroll-up while streaming must NOT be yanked back down.
  await talkScroll.evaluate((el) => {
    el.scrollTop = 0;
  });
  await expect
    .poll(async () => (await scrollMetrics(talkScroll)).scrollTop)
    .toBe(0);
  wsClient.send(
    JSON.stringify({
      ts: "2026-12-06T05:10:02Z",
      thread_id: val.thread_id,
      session_id: "s_stream_1",
      seq: wsSeq++,
      kind: "text_delta",
      payload: { delta: "\n- Line G appended while scrolled up" },
    }),
  );
  await expect(talkScroll).toContainText("Line G appended while scrolled up");
  await page.waitForTimeout(100);
  expect((await scrollMetrics(talkScroll)).scrollTop).toBe(0);

  // Finish the mocked streaming session cleanly before entering tiled mode.
  wsClient.send(
    JSON.stringify({
      ts: "2026-12-06T05:10:03Z",
      thread_id: val.thread_id,
      session_id: "s_stream_1",
      seq: wsSeq++,
      kind: "done",
      payload: {
        ok: true,
        content: "",
        evidence: { diff_ref: "", tool_calls: 0, duration_ms: 300 },
      },
    }),
  );

  // ── 5. Tiled Stage Mode (.tsg-body) autoscrolls & respects manual scroll ─
  // The rail docks LEFT by default: drag rightward from the row into <main>
  // (target <main>'s center — the rail is 288px wide, so a short offset stays
  // inside the row).
  const rowPartner = page.locator(`[data-tomte-row="${partner.id}"]`);
  const mainView = page.locator("[data-view]");
  const partnerBox = await rowPartner.boundingBox();
  const mainBox = await mainView.boundingBox();
  expect(partnerBox).not.toBeNull();
  expect(mainBox).not.toBeNull();
  await rowPartner.hover();
  await page.mouse.down();
  const dropTargetX = mainBox.x + mainBox.width / 2;
  const dropTargetY = partnerBox.y + partnerBox.height / 2;
  for (let i = 1; i <= 8; i += 1) {
    await page.mouse.move(
      partnerBox.x + ((dropTargetX - partnerBox.x) * i) / 8,
      dropTargetY,
    );
    await page.waitForTimeout(20);
  }
  await page.mouse.up();

  const stageView = page.locator("[data-tomte-stage-view]");
  await expect(stageView).toBeVisible();
  const tileVal = stageView.locator(`[data-tomte-id="${val.id}"]`);
  const tileValBody = tileVal.locator(".tsg-body");
  await expect(tileValBody).toBeVisible();
  await expect(tileValBody).toContainText("Val Kyrie reply #1");

  await expect
    .poll(async () => {
      const m = await scrollMetrics(tileValBody);
      return m.scrollHeight > m.clientHeight + 20 && m.distFromBottom <= 4;
    })
    .toBe(true);

  // Scroll up inside .tsg-body, then send a new message to focused tile Val ->
  // .tsg-body snaps to bottom and shows the newly appended response.
  await page.keyboard.press("Alt+1");
  await expect(tileVal).toHaveAttribute("data-tomte-focused", "true");
  await tileValBody.evaluate((el) => {
    el.scrollTop = 0;
  });
  await expect
    .poll(async () => (await scrollMetrics(tileValBody)).scrollTop)
    .toBe(0);

  await stageView.locator("[data-tomte-stage-talk-input]").fill("Tiled ping to Val");
  await stageView.locator("[data-tomte-stage-talk-send]").click();
  await expect(tileValBody).toContainText("Val Kyrie reply #2");
  await expect
    .poll(async () => (await scrollMetrics(tileValBody)).distFromBottom <= 4)
    .toBe(true);

  expect(consoleErrors).toEqual([]);
  expect(pageErrors).toEqual([]);
});