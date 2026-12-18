// Task 3.3 chromium DOM pass (D18 bar) — the approval-queue UI.
//
// Runs the real line end to end: a scripted stub inference server answers a
// live cmd/workbench-server, the built web/ shell is loaded in headless
// chromium, and a session is started in the default standard mode — where
// an in-worktree file edit is a held step (policy contract §6, W1). The
// session blocks on the held card; DOM STATE is asserted as the real WS
// events arrive:
//
//   - a pending warm card with the step detail (tool + args + the reason),
//     and the rail's held pill;
//   - each decision (approve / reject / modify) is asserted on the DOM
//     AFTER the real held_resolved frame: the recorded outcome (never
//     restyled as pending), the rail pill cleared, and the tool line's
//     evidence / the denial text;
//   - zero console errors.
//
// This is a state assertion, not a string-presence grep: every locator is
// scoped to the view, the rail, and the event that produced it.
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const http = require("http");
const net = require("net");
const fs = require("fs");
const os = require("os");
const path = require("path");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7813;
const MODEL_PORT = 7814;
const BASE = `http://127.0.0.1:${SERVER_PORT}`;
const MODEL_URL = `http://127.0.0.1:${MODEL_PORT}/v1/chat/completions`;

const DONE_TEXT = "Done: wrote the greeting note.";
const TASK = "Write a short greeting note to notes/hello.txt.";
const WRITE_PATH = "notes/hello.txt";
const WRITE_CONTENT = "hello from a hosted session\n";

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

// Scripted stub model: a session's first chat call issues the write tool
// call (the held step in standard mode); once a tool result is in the
// conversation the session is decided, so every later call returns the done
// content. The call counter tracks CHAT calls only: the picker's model-list
// probe (Task 9.4) is a GET and answers from the model list, never advancing
// the script. The workbench streams tool rounds, so replies are OpenAI SSE.
// The done content is delayed so the live tail stays on screen while the
// DOM state around the decision is asserted; the turn then retires into the
// durable transcript (Task 9.5) like any real turn.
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
                        path: WRITE_PATH,
                        content: WRITE_CONTENT,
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
    binDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-appr-bin-"));
    serverBin = path.join(binDir, "workbench-server");
    execFileSync(go, ["build", "-o", serverBin, "./cmd/workbench-server"], {
      cwd: REPO,
      stdio: "pipe",
    });
  }
  const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-appr-data-"));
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

let model, server, proj;
const consoleErrors = [];

test.beforeAll(async () => {
  const go = process.env.WORKBENCH_BIN ? null : goBin();

  // Fixture repo the session's worktree is cut from.
  const repoDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-appr-repo-"));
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
  proj = await post("/api/v1/projects", { path: repoDir });
});

test.afterAll(async () => {
  if (server) server.proc.kill("SIGKILL");
  if (model) model.server.close();
});

// Console capture + a clean model-call counter per test so each session's
// first call is the write.
test.beforeEach(async ({ page }) => {
  consoleErrors.length = 0;
  model.calls.length = 0;
  page.on("pageerror", (err) => consoleErrors.push(String(err)));
  page.on("console", (msg) => {
    if (msg.type() === "error") consoleErrors.push(msg.text());
  });
});

// Drive a standard-mode TURN to its held card and return the scoped locators.
// The thread is created before page.goto so the app's mount fetch sees it (the
// app lists threads on load, not via polling). The composer sends the turn
// (Task 9.5); standard is the access selector's default (contract §7),
// asserted — the held step is the policy's doing, not a mode choice.
async function startToHeldCard(page, title) {
  const th = await post(`/api/v1/projects/${proj.id}/threads`, { title });
  await page.goto(BASE);
  const row = page.locator(`[data-thread-row="${th.id}"]`);
  await row.click();

  const view = page.locator("[data-view]");
  await expect(view.locator("[data-mode-select]")).toHaveAttribute(
    "data-value",
    "standard",
  );
  await view.locator("[data-composer-input]").fill(TASK);
  await view.locator("[data-send-btn]").click();

  const card = view.locator("[data-held-card]");
  await expect(card).toBeVisible({ timeout: 30000 });
  await expect(card).toHaveAttribute("data-held-status", "pending", {
    timeout: 30000,
  });
  return { th, row, view, card };
}

test("approve: the held card records the approval and the effect runs", async ({
  page,
}) => {
  const { row, view, card } = await startToHeldCard(page, "approve");

  // Pending: the step detail (tool + args) and the reason, and the rail's
  // held pill.
  await expect(card).toContainText("write");
  await expect(card.locator("[data-held-step]")).toContainText(WRITE_PATH);
  await expect(card.locator("[data-held-reason]")).toContainText(
    `file edit: ${WRITE_PATH}`
  );
  await expect(row.locator("[data-held]")).toBeVisible();

  // The character beside a pending step shows the recorded state: needs you.
  await expect(card.locator('[data-tomte="needs"]')).toBeVisible();
  await card.locator("[data-approve-btn]").click();
  // Once decided, the card no longer asks, and the character is gone.
  await expect(card.locator("[data-tomte]")).toHaveCount(0, { timeout: 30000 });

  // After the real held_resolved frame: the recorded outcome (never
  // restyled as pending), the actions gone, the rail pill cleared.
  await expect(card).toHaveAttribute("data-held-status", "approved", {
    timeout: 30000,
  });
  await expect(card.locator("[data-held-verdict]")).toContainText("approved");
  await expect(card.locator("[data-held-outcome]")).toBeVisible({
    timeout: 30000,
  });
  await expect(card.locator("[data-held-actions]")).toHaveCount(0);
  await expect(row.locator("[data-held]")).toHaveCount(0);

  // The approved write ran: the tool line's evidence chip + the decision
  // linkage (live tail, scoped while the turn runs).
  const toolLine = view.locator("[data-stream] [data-tool-line]");
  await expect(toolLine).toContainText("write ok", { timeout: 30000 });
  await expect(toolLine.locator("[data-tool-decision]")).toBeVisible();

  // The turn then retires into the durable transcript (Task 9.5): the
  // finished turn renders from the reload source; its tool call starts
  // folded to one summary line (Wave 2A), so open the fold first.
  await expect(view.locator('[data-turn-state="finished"]')).toBeVisible({
    timeout: 30000,
  });
  await view.locator("[data-turn] [data-tools-toggle]").click();
  await expect(
    view.locator("[data-turn] [data-tool-line]")
  ).toContainText("write ok", { timeout: 30000 });

  expect(model.calls.length).toBeGreaterThanOrEqual(2);
  expect(consoleErrors).toEqual([]);
});

test("reject: the decision records the denial the model receives", async ({
  page,
}) => {
  const { row, view, card } = await startToHeldCard(page, "reject");
  await expect(card.locator("[data-held-reason]")).toContainText(
    `file edit: ${WRITE_PATH}`
  );
  await expect(row.locator("[data-held]")).toBeVisible();

  // Reject requires a reason (it is shown to the model as the denial).
  await card.locator("[data-reject-btn]").click();
  const reason = "a greeting note is not wanted here";
  await card.locator("[data-reject-reason]").fill(reason);
  await card.locator("[data-reject-confirm]").click();

  // After the real held_resolved frame: the recorded denial, the pill
  // cleared, and the write never ran (no tool line for it).
  await expect(card).toHaveAttribute("data-held-status", "rejected", {
    timeout: 30000,
  });
  await expect(card.locator("[data-held-verdict]")).toContainText("rejected");
  await expect(card.locator("[data-denied-text]")).toContainText(
    `policy denied: ${reason}`
  );
  await expect(row.locator("[data-held]")).toHaveCount(0);

  // The turn continues past the denial and finishes (durable render,
  // Task 9.5); the refused write produced no tool line anywhere.
  await expect(view.locator('[data-turn-state="finished"]')).toBeVisible({
    timeout: 30000,
  });
  await expect(view.locator("[data-tool-line]")).toHaveCount(0);

  expect(model.calls.length).toBeGreaterThanOrEqual(2);
  expect(consoleErrors).toEqual([]);
});

test("modify: the edited args are what run and what is recorded", async ({
  page,
}) => {
  const { row, view, card } = await startToHeldCard(page, "modify");
  await expect(row.locator("[data-held]")).toBeVisible();

  // Modify opens the args editor (a full replacement of the args).
  await card.locator("[data-modify-btn]").click();
  const edited = JSON.stringify({
    path: "notes/greeting.txt",
    content: "hello, edited by the operator\n",
  });
  await card.locator("[data-modify-args]").fill(edited);
  await card.locator("[data-modify-confirm]").click();

  // After the real held_resolved frame: the recorded modified args, the
  // pill cleared, and the tool line's evidence for the EDITED write.
  await expect(card).toHaveAttribute("data-held-status", "modified", {
    timeout: 30000,
  });
  await expect(card.locator("[data-held-verdict]")).toContainText("modified");
  await expect(card.locator("[data-modified-args]")).toContainText(
    "notes/greeting.txt"
  );
  await expect(row.locator("[data-held]")).toHaveCount(0);

  const toolLine = view.locator("[data-stream] [data-tool-line]");
  await expect(toolLine).toContainText("write ok", { timeout: 30000 });
  await expect(toolLine.locator("[data-evidence-detail]")).toContainText(
    "notes/greeting.txt"
  );
  // The turn retires into the durable transcript (Task 9.5).
  await expect(view.locator('[data-turn-state="finished"]')).toBeVisible({
    timeout: 30000,
  });

  expect(model.calls.length).toBeGreaterThanOrEqual(2);
  expect(consoleErrors).toEqual([]);
});

test("a failed modify keeps the operator's edits, and a decision posts once", async ({
  page,
}) => {
  const { card } = await startToHeldCard(page, "modify");

  // The first decision POST fails at the server; later ones pass through.
  let posts = 0;
  await page.route("**/held/*/decision", async (route) => {
    if (route.request().method() !== "POST") return route.continue();
    posts += 1;
    if (posts === 1) {
      return route.fulfill({
        status: 500,
        contentType: "application/json",
        body: JSON.stringify({ error: "decision store unavailable", code: "internal" }),
      });
    }
    return route.continue();
  });

  await card.locator("[data-modify-btn]").click();
  const edited = JSON.stringify({
    path: "notes/greeting.txt",
    content: "kept across a failed submit\n",
  });
  await card.locator("[data-modify-args]").fill(edited);
  await card.locator("[data-modify-confirm]").click();

  // The failure is loud, and the form — with what was typed — is still there.
  await expect(page.locator(".banner[role=alert]")).toContainText(
    "decision store unavailable"
  );
  await expect(card.locator("[data-modify-form]")).toBeVisible();
  await expect(card.locator("[data-modify-args]")).toHaveValue(edited);
  await expect(card.locator("[data-modify-confirm]")).toBeEnabled();

  // A double-click on the retry posts one decision, not two.
  await card.locator("[data-modify-confirm]").dblclick();
  await expect(card).toHaveAttribute("data-held-status", "modified", {
    timeout: 30000,
  });
  expect(posts).toBe(2);
});
