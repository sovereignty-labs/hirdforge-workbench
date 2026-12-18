// Task 2.5 chromium DOM pass (D18 bar), updated for the Phase 9 turn model:
// the composer sends a turn, and the finished turn retires into the durable
// transcript (Task 9.5) — the post-terminal assertions render from exactly
// what a reload renders.
//
// Runs the real line end to end: a scripted stub inference server answers a
// live cmd/workbench-server, the built web/ shell is loaded in headless
// chromium, a turn is sent from the UI, and DOM STATE is asserted as the real
// WS events arrive — the live tail's tool line with its evidence chip, then
// the durable turn's user/assistant messages, tool line, and evidence chips,
// the diff surface's git truth (the turn's new file untracked, staged empty),
// no held cards, zero console errors. This is a state assertion, not a
// string-presence grep: every locator is scoped to the view and to the event
// that produced it.
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const http = require("http");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7811;
const MODEL_PORT = 7812;
const BASE = `http://127.0.0.1:${SERVER_PORT}`;
const MODEL_URL = `http://127.0.0.1:${MODEL_PORT}/v1/chat/completions`;

const DONE_TEXT = "Done: wrote notes/hello.txt.";
const TASK = "Write a short greeting note to notes/hello.txt.";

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

// Scripted stub model: chat call 1 -> write tool call; chat call 2+ -> done
// content, delayed so the live tail stays on screen for the DOM-state
// assertions (Task 9.5 retires a finished turn into the durable transcript
// almost immediately otherwise). The workbench streams tool rounds, so the
// body is OpenAI SSE (delta.tool_calls / delta.content), not a JSON
// completion. The picker's model-list probe (Task 9.4) is a GET answered
// from the model list — it never advances the script.
function writeSSE(res, chunk) {
  res.writeHead(200, {
    "content-type": "text/event-stream",
    "cache-control": "no-cache",
  });
  res.end(`data: ${JSON.stringify(chunk)}\n\ndata: [DONE]\n\n`);
}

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
      try {
        calls.push(JSON.parse(body || "{}"));
      } catch (_) {
        calls.push({ unparseable: body.slice(0, 500) });
      }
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
                        path: "notes/hello.txt",
                        content: "hello from a hosted session\n",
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
      setTimeout(
        () =>
          writeSSE(res, {
            choices: [{ delta: { content: DONE_TEXT } }],
          }),
        2000,
      );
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
    binDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-shell-bin-"));
    serverBin = path.join(binDir, "workbench-server");
    execFileSync(go, ["build", "-o", serverBin, "./cmd/workbench-server"], {
      cwd: REPO,
      stdio: "pipe",
    });
  }
  const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-shell-data-"));
  const env = {
    ...process.env,
    HIRDFORGE_WORKBENCH_HOST: "127.0.0.1",
    HIRDFORGE_WORKBENCH_PORT: String(SERVER_PORT),
    HIRDFORGE_WORKBENCH_MODELS: "qwen",
    HIRDFORGE_WORKBENCH_MODEL: "qwen",
    HIRDFORGE_WORKBENCH_INFERENCE_URL: MODEL_URL,
    HIRDFORGE_WORKBENCH_INFERENCE_API_KEY: "test-key",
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

let model, server, repoDir;
const consoleErrors = [];

test.beforeAll(async () => {
  const go = process.env.WORKBENCH_BIN ? null : goBin();

  // Fixture repo the session's worktree is cut from.
  repoDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-shell-repo-"));
  git(repoDir, "init");
  fs.mkdirSync(path.join(repoDir, "notes"), { recursive: true });
  fs.writeFileSync(path.join(repoDir, "README.md"), "fixture\n");
  git(repoDir, "add", "-A");
  git(
    repoDir,
    "-c", "user.email=fixture@example", "-c", "user.name=fixture",
    "commit", "-m", "fixture"
  );

  model = await startStubModel();
  server = await startServer(go);
});

test.afterAll(async () => {
  if (server) server.proc.kill("SIGKILL");
  if (model) model.server.close();
});

test("the shell streams a session from real WS events", async ({ page }) => {
  page.on("pageerror", (err) => consoleErrors.push(String(err)));
  page.on("console", (msg) => {
    if (msg.type() === "error") consoleErrors.push(msg.text());
  });

  // REST setup: one project (the fixture repo) and one thread.
  const proj = await post("/api/v1/projects", { path: repoDir });
  const th = await post(`/api/v1/projects/${proj.id}/threads`, { title: "greeting" });

  await page.goto(BASE);

  // Rail: the thread row is reachable.
  const row = page.locator("[data-thread-row]");
  await expect(row).toHaveCount(1);
  await row.click();

  // Start the turn from the UI. Task 3.3's session-mode selector (policy
  // contract §6/§7) is the composer's access selector (data-mode-select),
  // which defaults to standard — where an in-worktree write is a held step.
  // This T2.5 flow is the unattended run, so it selects unmanaged explicitly;
  // the approval flow has its own spec (workbench-approval.spec.js). Task 9.5
  // replaced the one-shot session form with the composer: the prompt goes in
  // the composer input and send starts the turn.
  await page.locator("[data-mode-select]").click();
  await page.locator("[data-mode-option='unmanaged']").click();
  await expect(page.locator("[data-mode-select]")).toHaveAttribute(
    "data-value",
    "unmanaged",
  );
  await page.locator("[data-composer-input]").fill(TASK);
  await page.locator("[data-send-btn]").click();

  const view = page.locator("[data-view]");

  // session_started: the live tail (this turn's card) appears. The stub
  // delays the done content by two seconds, so everything below is asserted
  // while the turn is provably still live.
  const stream = view.locator("[data-stream]");
  await expect(stream).toBeVisible({ timeout: 30000 });

  // tool_start: the tool line appears with its name and argument preview.
  const toolLine = stream.locator("[data-tool-line]");
  await expect(toolLine).toBeVisible({ timeout: 30000 });
  await expect(toolLine).toContainText("write");
  await expect(toolLine).toContainText("notes/hello.txt");

  // tool_end: the evidence chip is present and carries ok + duration + the
  // path from evidence_detail.
  await expect(
    toolLine.locator("[data-evidence-chip]")
  ).toBeVisible({ timeout: 30000 });
  await expect(toolLine.locator("[data-evidence-chip]")).toContainText("write ok");
  await expect(toolLine.locator("[data-evidence-detail]")).toContainText(
    "notes/hello.txt"
  );

  // The turn ends and retires into the durable transcript (Task 9.5): from
  // here every assertion renders from the reload source — the same rows a
  // reload would show. The settled turn carries the user prompt, the
  // assistant's done content (markdown), the tool line, and the evidence
  // chips (tool count + duration on the turn header).
  await expect(view.locator('[data-turn-state="finished"]')).toBeVisible({
    timeout: 30000,
  });
  const turn = view.locator(`[data-turn]`);
  await expect(
    turn.locator('[data-msg-role="user"]')
  ).toContainText(TASK);
  await expect(
    turn.locator('[data-msg-role="assistant"]')
  ).toContainText(DONE_TEXT);
  // Completed turns start collapsed to one crisp summary line (Wave 2A):
  // open the fold, then the tool line shows its evidence.
  await turn.locator("[data-tools-toggle]").click();
  await expect(
    turn.locator("[data-tool-line]")
  ).toContainText("write ok", { timeout: 30000 });
  // ToolFold owns tool count + duration; TurnReceipt owns the 1-glance diff
  // & check summary (Wave 3.7 PR 3 deduplication).
  await expect(turn.locator("[data-turn-receipt]")).toBeVisible({ timeout: 30000 });
  await expect(turn.locator("[data-receipt-review]")).toBeVisible();

  // Nothing was held: no held card in the view, no held pill on the row.
  await expect(view.locator("[data-held-card]")).toHaveCount(0);
  await expect(row.locator("[data-held]")).toHaveCount(0);

  // Diff surface (T2.6): git stays behind the header toggle. Opening it
  // mounts the panel, which re-fetches the thread's git truth. The
  // session's new file is untracked — the engine's write-tool auto-stage
  // is inert in a linked worktree, so staged must be empty and untracked
  // must carry the path.
  await view.locator("[data-git-toggle]").click();
  await expect(view.locator("[data-diff-card]")).toBeVisible();
  await expect(view.locator("[data-diff-ahead]")).toBeVisible({
    timeout: 30000,
  });
  await expect(view.locator("[data-diff-untracked]")).toContainText(
    "notes/hello.txt",
    { timeout: 30000 }
  );
  await expect(view.locator("[data-diff-staged]")).toHaveCount(0);

  // The model was driven through the real client: at least two calls
  // (tool round, done round), and no console errors from the shell.
  expect(model.calls.length).toBeGreaterThanOrEqual(2);
  expect(consoleErrors).toEqual([]);
});
