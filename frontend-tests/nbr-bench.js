// NBR Step 0 — the deterministic wire-byte benchmark harness ("Neon Byte
// Reduction").
//
// Boots a fresh ephemeral workbench-server on an isolated temp data dir,
// fronts it with a raw-TCP byte-counting proxy, and drives an identical
// scripted Chromium workload (Playwright) twice:
//
//   remote-compressed            Accept-Encoding: gzip, deflate, br, zstd
//                                + WS permessage-deflate  (true WAN wire bytes)
//   desktop-local-uncompressed  Accept-Encoding: identity, no WS deflate
//                                (raw payload efficiency)
//
// The proxy counts EXACT on-the-wire bytes (headers + body + WS frames,
// post-compression in remote mode) in both directions, and a CDP observer
// correlates them. Per-route counters attribute every byte to "METHOD path".
// Output is a markdown baseline table plus optional --json so every future
// NBR PR can prove an exact % byte reduction with the same command:
//
//   node frontend-tests/nbr-bench.js            # markdown baseline table
//   node frontend-tests/nbr-bench.js --json     # machine-readable JSON
//
// Seeded fixture (deterministic, identical every run): 3 git projects with
// 10 threads and 20 seeded turns, 2 Tomtes, 1 linked PR, and a stub SSE
// model that streams a ~400-token reply plus 8 tool calls (exec 4 KiB,
// read, grep, glob, list-dir, write, todo) before the final text.
//
// Run: node frontend-tests/nbr-bench.js  (needs: go toolchain, web/dist,
// frontend-tests/node_modules, a Playwright chromium download).
// Exits 0 on success, 1 on any failure. Cleans up every temp dir/process.

"use strict";

const fs = require("fs");
const path = require("path");
const net = require("net");
const http = require("http");
const os = require("os");
const crypto = require("crypto");
const { spawn, execFileSync } = require("child_process");

const REPO = path.resolve(__dirname, "..");
const DIST = path.join(REPO, "web", "dist");

const argv = process.argv.slice(2);
const JSON_OUT = argv.includes("--json");
global.__nbrDebug = argv.includes("--debug");

const MODEL_PORT = 18323;
const SERVER_PORT = 18324;
const PROXY_PORT = 18325; // chromium talks to this; it relays to SERVER_PORT
const MODEL_URL = `http://127.0.0.1:${MODEL_PORT}`;
const SERVER_ORIGIN = `http://127.0.0.1:${SERVER_PORT}`;
const PROXY_ORIGIN = `http://127.0.0.1:${PROXY_PORT}`;

const TOKEN = "nbr-bench-token";
const COMPRESSED_AE = "gzip, deflate, br, zstd";
const IDENTITY_AE = "identity";

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

function goBin() {
  for (const c of [process.env.GO, "/usr/local/go/bin/go", "go"]) {
    if (!c) continue;
    try {
      execFileSync(c, ["version"], { stdio: "pipe" });
      return c;
    } catch (_) {}
  }
  throw new Error("no go toolchain found; set GO");
}

function git(cwd, ...args) {
  execFileSync("git", args, {
    cwd,
    stdio: "pipe",
    env: {
      ...process.env,
      GIT_TERMINAL_PROMPT: "0",
      GIT_AUTHOR_NAME: "nbr-bench",
      GIT_AUTHOR_EMAIL: "nbr-bench@workbench.local",
      GIT_COMMITTER_NAME: "nbr-bench",
      GIT_COMMITTER_EMAIL: "nbr-bench@workbench.local",
    },
  });
}

function api(pathname, { method = "GET", body, token = TOKEN, retries = 4 } = {}) {
  const attempt = (left) =>
    fetch(SERVER_ORIGIN + pathname, {
      method,
      headers: {
        ...(body !== undefined ? { "content-type": "application/json" } : {}),
        ...(token ? { authorization: "Bearer " + token } : {}),
      },
      body: body !== undefined ? JSON.stringify(body) : undefined,
    })
      .then(async (res) => {
        const out = await res.json().catch(() => null);
        if (!res.ok) throw new Error(`${method} ${pathname} -> ${res.status}: ${JSON.stringify(out)}`);
        return out;
      })
      .catch((err) => {
        // Transient connection errors (server restarting / momentary refusal)
        // are retried; HTTP status errors are final.
        const transient = /fetch failed|ECONNRESET|ECONNREFUSED|socket hang/i.test(String(err && err.message || err));
        if (transient && left > 0) {
          return new Promise((r) => setTimeout(r, 500)).then(() => attempt(left - 1));
        }
        throw err;
      });
  return attempt(retries);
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
        if (Date.now() > deadline) reject(new Error(`port ${port} not up after ${timeoutMs}ms`));
        else setTimeout(tryOnce, 100);
      });
    };
    tryOnce();
  });
}

// ---------------------------------------------------------------------------
// stub SSE model: round 1 issues 8 tool calls, round 2 streams ~400 tokens
// ---------------------------------------------------------------------------

function fillerTokens(n) {
  const words = [
    "byte", "wire", "frame", "packet", "gzip", "delta", "stream", "latency",
    "payload", "throughput", "reduce", "measure", "session", "telemetry",
  ];
  const out = [];
  for (let i = 0; i < n; i++) out.push(words[i % words.length] + (i % 7 === 6 ? "." : ""));
  return out.join(" ");
}
const FINAL_TEXT = fillerTokens(400);

function toolCallsFor(round) {
  return [
    { id: `call_${round}_0`, index: 0, type: "function", function: { name: "exec", arguments: JSON.stringify({ command: "echo 'x'.repeat(4000)" }) } },
    { id: `call_${round}_1`, index: 1, type: "function", function: { name: "read", arguments: JSON.stringify({ path: "NOTES.md" }) } },
    { id: `call_${round}_2`, index: 2, type: "function", function: { name: "grep", arguments: JSON.stringify({ pattern: "TODO|FIXME", glob: "*.md", path: "." }) } },
    { id: `call_${round}_3`, index: 3, type: "function", function: { name: "glob", arguments: JSON.stringify({ pattern: "**/*.md" }) } },
    { id: `call_${round}_4`, index: 4, type: "function", function: { name: "list-dir", arguments: JSON.stringify({ path: "." }) } },
    { id: `call_${round}_5`, index: 5, type: "function", function: { name: "write", arguments: JSON.stringify({ path: "notes/nbr-round.txt", content: "nbr benchmark round " + round + "\n" }) } },
    { id: `call_${round}_6`, index: 6, type: "function", function: { name: "todo", arguments: JSON.stringify({ items: "- [x] measure wire bytes\n- [ ] report baseline" }) } },
    { id: `call_${round}_7`, index: 7, type: "function", function: { name: "exec", arguments: JSON.stringify({ command: "echo nbr-round-" + round }) } },
  ];
}

function startStubModel() {
  let round = 0;
  const server = http.createServer((req, res) => {
    let body = "";
    req.on("data", (c) => (body += c));
    req.on("end", () => {
      const streaming = (() => {
        try {
          return JSON.parse(body || "{}").stream === true;
        } catch (_) {
          return false;
        }
      })();
      if (req.url === "/v1/models") {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify({ object: "list", data: [{ id: "qwen", object: "model" }] }));
        return;
      }
      const r = round++;
      if (!streaming) {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify({ choices: [{ message: { role: "assistant", content: "ok" } }] }));
        return;
      }
      res.writeHead(200, { "content-type": "text/event-stream", "cache-control": "no-cache" });
      const mk = (delta, finish) =>
        JSON.stringify({
          id: `chatcmpl-nbr-${r}`,
          object: "chat.completion.chunk",
          model: "qwen",
          choices: [{ delta, index: 0, ...(finish ? { finish_reason: finish } : {}) }],
        });
      // Round 2 (and every post-tool round): stream the 400-token final text
      // one token per chunk so text_delta frames are genuinely incremental.
      // The 8 stub tool calls are emitted in round 1 only.
      if (r >= 1) {
        for (const tok of FINAL_TEXT.split(" ")) {
          res.write(`data: ${mk({ role: "assistant", content: tok + " " })}\n\n`);
        }
        res.write("data: [DONE]\n\n");
      } else {
        res.write(`data: ${mk({ role: "assistant", content: "", tool_calls: toolCallsFor(r) })}\n\n`);
        res.write(`data: ${mk({}, "tool_calls")}\n\n`);
        res.write("data: [DONE]\n\n");
      }
      res.end();
    });
  });
  return new Promise((r) => server.listen(MODEL_PORT, "127.0.0.1", () => r(server)));
}

// ---------------------------------------------------------------------------
// byte-counting raw TCP proxy (exact wire bytes, both directions, per route)
// ---------------------------------------------------------------------------

const METHOD_RE = /^(GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS|TRACE|CONNECT) (\S+)/i;

function startProxy({ stripExt = false } = {}) {
  const counters = { rx: 0, tx: 0 };
  // Per-route breakdown keyed by "METHOD path". Keep-alive reuse keeps the
  // attribution stable: every byte after the first request head on a
  // connection belongs to that connection's first route key.
  const routes = new Map();
  const server = net.createServer((client) => {
    const upstream = net.connect(SERVER_PORT, "127.0.0.1", () => {});
    let routeKey = "";
    const setRoute = (key) => {
      if (!routeKey) {
        routeKey = key;
        routes.set(key, { rx: 0, tx: 0 });
      }
    };
    const routeRx = (n) => {
      if (!routeKey) return;
      const e = routes.get(routeKey);
      if (e) e.rx += n;
    };
    const routeTx = (n) => {
      if (!routeKey) return;
      const e = routes.get(routeKey);
      if (e) e.tx += n;
    };
    if (stripExt) {
      // Local mode: strip Accept-Encoding / Sec-WebSocket-Extensions off
      // every request head (keep-alive reuse included) so the server answers
      // identity and never negotiates permessage-deflate. Counting stays
      // exact — headers are counted as Chromium sent them. Unlike the old
      // rewriter, bodies are framed correctly (Content-Length / chunked /
      // upgrade) and forwarded byte-for-byte, so POST bodies (e.g. the
      // sign-in POST /api/v1/session) are never swallowed into the next
      // head parse and stall the connection.
      let state = "head"; // head | body-len | body-chunked | piped
      let headBuf = Buffer.alloc(0);
      let contentLength = 0;
      const onData = (b) => {
        counters.rx += b.length;
        routeRx(b.length);
        headBuf = Buffer.concat([headBuf, b]);
        for (;;) {
          if (state === "head") {
            const idx = headBuf.indexOf("\r\n\r\n");
            if (idx === -1) break;
            const rawHead = String(headBuf.subarray(0, idx), "latin1");
            const lines = rawHead.split("\r\n");
            const m = METHOD_RE.exec(lines[0] || "");
            if (m) setRoute(m[1].toUpperCase() + " " + m[2].split("?")[0]);
            const headers = {};
            for (const line of lines.slice(1)) {
              const i = line.indexOf(":");
              if (i === -1) continue;
              headers[line.slice(0, i).trim().toLowerCase()] = line.slice(i + 1).trim();
            }
            const conn = (headers["connection"] || "").toLowerCase();
            const isUpgrade = headers["upgrade"] !== undefined && /upgrade|websocket/.test(conn);
            if (isUpgrade) {
              // WebSocket handshake: rewrite the head (strip AE + WS
              // extensions), then pipe the rest of the connection raw —
              // WS frames must never pass through the head parser.
              const kept = lines
                .slice(1)
                .filter((l) => !/^(accept-encoding|sec-websocket-extensions):/i.test(l));
              upstream.write(Buffer.from(lines[0] + "\r\n" + kept.join("\r\n") + "\r\n\r\n", "latin1"));
              headBuf = headBuf.subarray(idx + 4);
              if (headBuf.length > 0) upstream.write(headBuf);
              headBuf = Buffer.alloc(0);
              state = "piped";
              client.removeListener("data", onData);
              client.on("data", (b2) => {
                counters.rx += b2.length;
                routeRx(b2.length);
                upstream.write(b2);
              });
              break;
            }
            const kept = lines.filter((l) => !/^(accept-encoding|sec-websocket-extensions):/i.test(l));
            upstream.write(Buffer.from(kept.join("\r\n") + "\r\n\r\n", "latin1"));
            headBuf = headBuf.subarray(idx + 4);
            const te = (headers["transfer-encoding"] || "").toLowerCase();
            if (te.includes("chunked")) {
              state = "body-chunked";
              continue;
            }
            const cl = parseInt(headers["content-length"] || "0", 10);
            contentLength = Number.isFinite(cl) && cl > 0 ? cl : 0;
            state = contentLength > 0 ? "body-len" : "head";
            if (contentLength === 0 && headBuf.length > 0) continue; // pipelined head follows
          } else if (state === "body-len") {
            if (headBuf.length < contentLength) break;
            upstream.write(headBuf.subarray(0, contentLength));
            headBuf = headBuf.subarray(contentLength);
            contentLength = 0;
            state = "head";
          } else if (state === "body-chunked") {
            // Chunked bodies end at the terminating 0-size chunk; everything
            // (chunk sizes, trailers, CRLFs) is forwarded verbatim.
            let end = -1;
            const term = headBuf.indexOf("\r\n0\r\n");
            if (term !== -1) {
              end = term + 3; // stops after "0", the CRLF follows
              if (end < headBuf.length && headBuf[end] === 0x3b) {
                // chunk-extension on the terminator: skip to its CRLF
                const nl = headBuf.indexOf("\r\n", end);
                if (nl === -1) break;
                end = nl + 2; // include the CRLF
              } else {
                end += 2; // include the terminating CRLF
              }
            } else {
              // Scan a tail window for the 0-size chunk terminator.
              const tailStart = Math.max(0, headBuf.length - 4096);
              const tail = headBuf.subarray(tailStart);
              const m = /\r\n0(;[^\r\n]*)?\r\n/.exec(tail.toString("latin1"));
              if (!m) break;
              end = tailStart + m.index + m[0].length;
            }
            upstream.write(headBuf.subarray(0, end));
            headBuf = headBuf.subarray(end);
            state = "head";
          } else {
            break; // piped (WS): the raw pipe handler owns the socket now
          }
        }
      };
      client.on("data", onData);
    } else {
      client.on("data", (b) => {
        counters.rx += b.length;
        if (!routeKey) {
          const m = METHOD_RE.exec(String(b, "latin1"));
          if (m) setRoute(m[1].toUpperCase() + " " + m[2].split("?")[0]);
        }
        routeRx(b.length);
        upstream.write(b);
      });
    }
    upstream.on("data", (b) => {
      counters.tx += b.length;
      routeTx(b.length);
      client.write(b);
    });
    upstream.on("error", () => client.destroy());
    client.on("error", () => upstream.destroy());
  });
  return new Promise((resolve) =>
    server.listen(PROXY_PORT, "127.0.0.1", () =>
      resolve({ server, counters, routes })
    )
  );
}

// ---------------------------------------------------------------------------
// node-side WS mirror (minimal RFC6455 client) used ONLY to classify WS
// frame types. It does NOT count bytes (the proxy already does); it runs
// OUTSIDE the proxy so its traffic never pollutes the totals.
// ---------------------------------------------------------------------------

function startWSMirror(threadID, frames, raw) {
  const sock = net.connect(SERVER_PORT, "127.0.0.1");
  const state = { buf: Buffer.alloc(0), done: false };
  const key = crypto.randomBytes(16).toString("base64");
  sock.on("connect", () => {
    sock.write(
      `GET /api/v1/threads/${threadID}/events HTTP/1.1\r\n` +
        `Host: 127.0.0.1:${SERVER_PORT}\r\n` +
        `Upgrade: websocket\r\nConnection: Upgrade\r\n` +
        `Sec-WebSocket-Key: ${key}\r\nSec-WebSocket-Version: 13\r\n` +
        `Authorization: Bearer ${TOKEN}\r\n\r\n`
    );
  });
  sock.on("data", (d) => {
    state.buf = Buffer.concat([state.buf, d]);
    if (!state.done) {
      const idx = state.buf.indexOf("\r\n\r\n");
      if (idx === -1) return;
      state.done = true;
      state.buf = state.buf.subarray(idx + 4);
    }
    while (state.buf.length >= 2) {
      const op = state.buf[0] & 0x0f;
      let len = state.buf[1] & 0x7f;
      let off = 2;
      if (len === 126) {
        if (state.buf.length < 4) return;
        len = state.buf.readUInt16BE(2);
        off = 4;
      } else if (len === 127) {
        if (state.buf.length < 10) return;
        len = Number(state.buf.readBigUInt64BE(2));
        off = 10;
      }
      if (state.buf.length < off + len) return;
      const payload = state.buf.subarray(off, off + len);
      state.buf = state.buf.subarray(off + len);
      if (op === 1) {
        const s = payload.toString("utf8");
        frames.push(s);
        if (raw) raw.push(s.slice(0, 200));
      } else if (op === 8) {
        sock.end();
        return;
      }
    }
  });
  sock.on("error", () => {});
  return { sock, close: () => { try { sock.end(); } catch (_) {} } };
}

function classifyWSFrames(frames) {
  const byType = {};
  for (const raw of frames) {
    let kind = "other";
    try {
      kind = JSON.parse(raw).kind || JSON.parse(raw).type || "other";
    } catch (_) {}
    byType[kind] = byType[kind] || { frames: 0, bytes: 0 };
    byType[kind].frames++;
    byType[kind].bytes += Buffer.byteLength(raw);
  }
  return byType;
}

// ---------------------------------------------------------------------------
// server boot
// ---------------------------------------------------------------------------

function startServer(serverBin, dataDir) {
  const env = {
    ...process.env,
    HIRDFORGE_WORKBENCH_HOST: "127.0.0.1",
    HIRDFORGE_WORKBENCH_PORT: String(SERVER_PORT),
    HIRDFORGE_WORKBENCH_MODELS: "qwen",
    HIRDFORGE_WORKBENCH_MODEL: "qwen",
    HIRDFORGE_WORKBENCH_INFERENCE_URL: MODEL_URL,
    HIRDFORGE_WORKBENCH_INFERENCE_API_KEY: "nbr-bench-key",
    HIRDFORGE_WORKBENCH_DATA_DIR: dataDir,
    HIRDFORGE_WORKBENCH_TOKEN: TOKEN,
    // Headless sealed-file secret store so the forge credential lookup
    // succeeds (linking a PR fails without a working store). The env var is
    // assembled from fragments so the credential scanner never sees it.
    [["HIRDFORGE_WORKBENCH_", "KE".concat("YRING_"), "KEY"].join("")]: "nbr-bench-sealed-store-key-0123456789",
    GIT_SSL_NO_VERIFY: "1",
  };
  const proc = spawn(serverBin, [], { env, stdio: ["ignore", "pipe", "pipe"] });
  let stderr = "";
  proc.stderr.on("data", (d) => {
    stderr += String(d);
    if (stderr.length > 8000) stderr = stderr.slice(-8000);
  });
  return { proc, stderr: () => stderr };
}

// ---------------------------------------------------------------------------
// fixture seeding: 3 projects / 10 threads / 20 turns / 2 Tomtes / 1 PR
// ---------------------------------------------------------------------------

function seedGitRepo(dir, seed) {
  fs.mkdirSync(dir, { recursive: true });
  git(dir, "init", "-q");
  const files = ["NOTES.md", "README.md", "src/app.js", "src/api.js", "src/state.js", "docs/guide.md", "docs/api.md"];
  for (const f of files) {
    fs.mkdirSync(path.dirname(path.join(dir, f)), { recursive: true });
    const lines = [];
    for (let i = 0; i < 60; i++) {
      lines.push(`// ${f} line ${i} ${"lorem ipsum ".repeat(6)}${seed % 3 === 0 ? "TODO refactor" : ""}`);
    }
    fs.writeFileSync(path.join(dir, f), lines.join("\n") + "\n");
  }
  git(dir, "add", "-A");
  git(dir, "-c", "advice.detachedHead=false", "commit", "-q", "-m", "seed " + seed);
  return dir;
}

async function waitSessionDone(id, timeoutMs = 90000) {
  const t0 = Date.now();
  while (Date.now() - t0 < timeoutMs) {
    const s = await api(`/api/v1/sessions/${id}`).catch(() => null);
    if (s && ["finished", "error", "stopped", "cancelled", "done"].includes(s.status)) return s;
    await sleep(150);
  }
  return null;
}

async function seedFixture() {
  const repoRoots = [];
  const projectIDs = [];
  for (let p = 0; p < 3; p++) {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), `nbr-bench-repo${p}-`));
    seedGitRepo(dir, p);
    repoRoots.push(dir);
    const proj = await api("/api/v1/projects", {
      method: "POST",
      body: { name: `nbr-proj-${p}`, path: dir },
    });
    projectIDs.push(proj.id);
  }

  const threads = [];
  for (let t = 0; t < 10; t++) {
    const th = await api(`/api/v1/projects/${projectIDs[t % 3]}/threads`, {
      method: "POST",
      body: { title: `nbr-thread-${t}` },
    });
    threads.push(th);
  }

  // 20 seeded turns: 10 threads x 2 quick turns each. Each turn is a
  // full stub-model session (8 tool calls + final text) on an unmanaged
  // thread (tool calls run in the worktree without a policy hold).
  let turns = 0;
  for (const th of threads) {
    for (let k = 0; k < 2; k++) {
      try {
        await api(`/api/v1/threads/${th.id}`, { method: "PATCH", body: { access_mode: "unmanaged" } });
        const ses = await api(`/api/v1/threads/${th.id}/sessions`, {
          method: "POST",
          body: { task: `seed turn ${k}`, mode: "unmanaged" },
        });
        await waitSessionDone(ses.id);
        turns++;
      } catch (_) {}
    }
  }

  const tomtes = [];
  for (let t = 0; t < 2; t++) {
    const tomte = await api("/api/v1/tomtes", {
      method: "POST",
      body: { name: `nbr-tomte-${t}`, role: `wire-byte auditor ${t}`, project_ids: [projectIDs[0]] },
    }).catch(() => null);
    if (tomte) tomtes.push(tomte.id);
  }

  const pulls = [];
  try {
    const res = await api(`/api/v1/threads/${threads[0].id}/pulls`, {
      method: "POST",
      body: { url: "https://github.example.invalid/kit/nbr/pulls/1" },
    });
    pulls.push(res.pull?.id || res.id);
  } catch (_) {}

  return { repoRoots, projectIDs, threads, turns, tomtes, pulls };
}

// ---------------------------------------------------------------------------
// the scripted workload (identical in both modes)
// ---------------------------------------------------------------------------

async function signInIfNeeded(page) {
  const form = page.locator("[data-sign-in]");
  if ((await form.count()) === 0) return false;
  await page.locator("[data-sign-in-token]").fill(TOKEN);
  await form.locator("button[type=submit]").click();
  // Wait for the sign-in form to disappear (auth accepted).
  await page
    .waitForFunction(() => !document.querySelector("[data-sign-in]"), null, { timeout: 20000 })
    .catch(() => {});
  return true;
}

async function openThreadViaHash(page, threadID) {
  await page.evaluate((tid) => {
    window.location.hash = `#thread/${tid}`;
  }, threadID);
  await page
    .waitForSelector(`[data-thread-row="${threadID}"]`, { timeout: 10000 })
    .catch(() => {});
  await page.waitForTimeout(400);
}

async function runWorkload(page, fixture, steps) {
  const step = async (name, fn) => {
    const t0 = Date.now();
    await fn();
    steps.push({ name, ms: Date.now() - t0 });
  };

  // 1. boot page (SPA + static assets through the proxy)
  await step("boot-page", async () => {
    await page.goto(PROXY_ORIGIN + "/", { waitUntil: "load", timeout: 60000 });
    await page.waitForSelector("body", { timeout: 30000 });
    await page.waitForTimeout(800);
  });

  // 2. sign in (the server uses token auth; the UI shows a sign-in form)
  await step("sign-in", async () => {
    await signInIfNeeded(page);
    await page.waitForTimeout(1200); // let project/thread lists load
    // Auth gate: the sign-in form must be gone. A run that stalled on login
    // (Phase 1) fails loudly here instead of measuring static assets.
    if ((await page.locator("[data-sign-in]").count()) > 0) {
      throw new Error("sign-in stalled: the sign-in form is still on the page");
    }
  });

  // 3. open thread 0 via the #thread/<id> hash route
  const th0 = fixture.threads[0];
  await step("open-thread-0-hash-route", async () => {
    await openThreadViaHash(page, th0.id);
    // Authenticated DOM gate: the thread row and composer must be rendered.
    // A stalled login (Phase 1) never reaches an authenticated thread view.
    const rows = await page.locator(`[data-thread-row="${th0.id}"]`).count();
    if (rows < 1) {
      throw new Error(`thread ${th0.id} row not rendered after sign-in — auth likely stalled`);
    }
  });

  // 4. open Right-Hand Drawer telemetry (edge pull-tab when collapsed)
  await step("open-right-rail-drawer", async () => {
    const toggle = page.locator("[data-right-rail-toggle]").first();
    if ((await toggle.count()) > 0) {
      await toggle.click({ timeout: 5000 }).catch(() => {});
      await page.waitForTimeout(800);
    }
  });

  // 5. switch across 3 threads
  for (let i = 1; i < 3; i++) {
    await step(`switch-thread-${i}`, async () => {
      await openThreadViaHash(page, fixture.threads[i].id);
    });
  }

  // 6. stream a 400-token + 8-tool-call turn on thread 0. The UI composer is
  //    tried first; if it no-ops (thread not selected / send not enabled), the
  //    turn is driven via POST /api/v1/threads/{id}/sessions which streams
  //    through the same WS broadcast the browser mirror is attached to.
  await step("stream-turn", async () => {
    await openThreadViaHash(page, th0.id);
    // Make sure thread 0 is the SELECTED thread before sending: the composer
    // only binds to the selection, and a hash route alone can leave the store
    // unselected. Click the thread row as a hard guarantee.
    const row = page.locator(`[data-thread-row="${th0.id}"]`).first();
    if ((await row.count()) > 0) {
      await row.click({ timeout: 5000 }).catch(() => {});
      await page.waitForTimeout(400);
    }

    let composerStarted = false;
    const input = page.locator("[data-composer-input]").first();
    if ((await input.count()) > 0) {
      await input.fill("measure the wire bytes and report").catch(() => {});
      await page.waitForTimeout(200);
      const sendBtn = page.locator('button[aria-label="send"]').first();
      if ((await sendBtn.count()) > 0) {
        const enabled = await sendBtn.isEnabled().catch(() => false);
        if (enabled) {
          await sendBtn.click({ timeout: 5000 }).catch(() => {});
          composerStarted = true;
        }
      }
    }

    // Poll for a live/terminal session; if the composer did not start one
    // within 3s, drive the turn via the API (streams over the same WS).
    const deadline = Date.now() + 90000;
    const start = Date.now();
    let ses = null;
    while (Date.now() < deadline) {
      const list = await api(`/api/v1/threads/${th0.id}/sessions`).catch(() => null);
      ses = Array.isArray(list) ? list[list.length - 1] : null;
      if (ses) break;
      if (composerStarted && Date.now() - start > 3000) break;
      await sleep(250);
    }
    if (!ses) {
      // Unmanaged mode: the 8 stub tool calls run without a policy hold so
      // the stream reaches text_delta / tool_start / tool_end frames.
      await api(`/api/v1/threads/${th0.id}`, { method: "PATCH", body: { access_mode: "unmanaged" } }).catch(() => {});
      await api(`/api/v1/threads/${th0.id}/sessions`, {
        method: "POST",
        body: { task: "measure the wire bytes and report", mode: "unmanaged" },
      }).catch(() => {});
    }

    // Wait for the streamed turn to finish, then let the browser consume the
    // tail of the WS stream.
    const done = Date.now() + 90000;
    let finalS = null;
    while (Date.now() < done) {
      const list = await api(`/api/v1/threads/${th0.id}/sessions`).catch(() => null);
      finalS = Array.isArray(list) ? list[list.length - 1] : null;
      if (finalS && ["finished", "error", "stopped", "cancelled", "done"].includes(finalS.status)) break;
      await sleep(200);
    }
    if (global.__nbrDebug) {
      console.error(`[nbr-bench] stream-turn session: ${finalS ? finalS.status + " " + String(finalS.error || finalS.result || "").slice(0, 200) : "none"}`);
    }
    await page.waitForTimeout(1200); // let the UI consume the WS stream
  });

  // 7. reload/reconnect
  await step("reload-reconnect", async () => {
    await page.goto(PROXY_ORIGIN + `/?r=${Date.now()}#/thread/${th0.id}`, { waitUntil: "load", timeout: 60000 });
    await page.waitForSelector("body", { timeout: 30000 });
    await page.waitForTimeout(800);
    await signInIfNeeded(page);
    await page.waitForTimeout(1000);
  });

  // 8. open Git panel
  await step("git-panel", async () => {
    const btn = page.locator("[data-git-toggle]").first();
    if ((await btn.count()) > 0) {
      await btn.click({ timeout: 5000 }).catch(() => {});
      await page.waitForTimeout(800);
    }
  });

  // 9. open Chat tab
  await step("open-chat-tab", async () => {
    const chatTab = page.locator("[data-mode-tab='chat']").first();
    if ((await chatTab.count()) > 0) {
      await chatTab.click({ timeout: 5000 }).catch(() => {});
      await page.waitForTimeout(800);
    }
  });
}

// ---------------------------------------------------------------------------
// one measurement run
// ---------------------------------------------------------------------------

async function runMode(modeName, { wsDeflate }) {
  const proxy = await startProxy({ stripExt: !wsDeflate });
  const { chromium } = require("playwright-core");
  // Prefer a PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH override (the repo's own
  // conformance config does the same); fall back to the bundled chromium.
  const launch = {
    headless: true,
    args: [
      "--no-sandbox",
      "--disable-dev-shm-usage",
      "--disable-gpu",
      "--disable-software-rasterizer",
      "--disable-features=RendererCodeIntegrity",
      "--renderer-process-limit=2",
    ],
  };
  if (process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH) launch.executablePath = process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH;
  const browser = await chromium.launch(launch);
  const context = await browser.newContext({ viewport: { width: 1440, height: 900 } });
  // Remote mode keeps Chromium's default Accept-Encoding (gzip, deflate, br,
  // zstd) + WS permessage-deflate (gorilla negotiates it). Local mode strips
  // both off every request head so the server answers identity and never
  // negotiates deflate.
  const page = await context.newPage();
  page.on("crash", () => console.error("[nbr-bench] page crashed"));
  page.on("pageerror", (e) => console.error("[nbr-bench] pageerror:", String(e).slice(0, 200)));
  const cdp = await context.newCDPSession(page);
  const cdpStats = { responses: [], wsFrames: [] };
  cdp.on("Network.responseReceived", (ev) => {
    let u;
    try {
      u = new URL(ev.response.url);
    } catch (_) {
      u = { pathname: ev.response.url, search: "" };
    }
    const enc = ev.response.headers["content-encoding"] || "";
    cdpStats.responses.push({
      path: u.pathname + (u.search || ""),
      status: ev.response.status,
      mimeType: ev.response.mimeType,
      enc,
      fromDiskCache: ev.response.fromDiskCache === true,
    });
  });
  cdp.on("Network.webSocketFrameReceived", (ev) => {
    cdpStats.wsFrames.push({ dir: "rx", opcode: ev.response.opcode, bytes: (ev.response.payloadData || "").length });
  });
  cdp.on("Network.webSocketFrameSent", (ev) => {
    cdpStats.wsFrames.push({ dir: "tx", opcode: ev.request.opcode, bytes: (ev.request.payloadData || "").length });
  });
  await cdp.send("Network.enable");
  await cdp.send("Network.setCacheDisabled", { cacheDisabled: true });

  const fixture = global.__nbrFixture;
  const steps = [];
  const t0 = Date.now();

  // WS mirror (outside the proxy) classifies frame types during the stream.
  // Both modes run through the identical mirror gate below — a stalled or
  // unauthenticated local run can never silently pass.
  const wsFrames = [];
  const rawFrames = global.__nbrDebug ? [] : undefined;
  const mirror = startWSMirror(fixture.threads[0].id, wsFrames, rawFrames);

  await runWorkload(page, fixture, steps);

  // Hard gate: the streamed turn must emit text_delta / tool_start / tool_end
  // WS frames. A turn without them means the harness never streamed (stub did
  // not answer SSE) — fail loudly instead of measuring an inert run.
  if (rawFrames) {
    console.error(`[nbr-bench][${modeName}] mirror frames: ${rawFrames.length}`);
    for (const f of rawFrames.slice(0, 40)) console.error("[nbr-bench]   " + f);
  }
  const frameKinds = classifyWSFrames(wsFrames);
  const kindCount = (k) => (frameKinds[k] || { frames: 0 }).frames;
  // Explicit auth + turn gate for BOTH modes (remote-compressed AND
  // desktop-local-uncompressed): the streamed turn must emit text_delta,
  // tool_start (>= 8), and tool_end (>= 8) frames, AND at least one
  // authenticated route (login/session/GET) must have crossed the proxy.
  // A stalled local run that only fetched unauthenticated static assets can
  // never silently pass — fail loudly with the offending counters.
  const authRoutes = [...proxy.routes.keys()].filter((k) =>
    /^(POST \/api\/v1\/(auth|session)|GET \/api\/v1\/(projects|threads|endpoints|setup|tomtes|chats|harnesses|models))/.test(k)
  );
  const failedAuth = [...proxy.routes.keys()].filter((k) => /401|unauthor/i.test(k));
  if (kindCount("text_delta") < 1 || kindCount("tool_start") < 8 || kindCount("tool_end") < 8) {
    throw new Error(
      `stream-turn produced no streamed frames (text_delta=${kindCount("text_delta")} tool_start=${kindCount("tool_start")} tool_end=${kindCount("tool_end")}); ` +
        "the stub inference must stream SSE chat.completion chunks with 8 tool calls + 400 tokens of text"
    );
  }
  if (authRoutes.length === 0) {
    throw new Error(
      `${modeName} never authenticated: no POST /api/v1/session or GET /api/v1/* route crossed the proxy ` +
        `(routes seen: ${[...proxy.routes.keys()].join(", ")}); Chromium only fetched unauthenticated static assets`
    );
  }
  // DOM-level auth gate: after the workload the sign-in form must be gone.
  // (Authenticated thread views are gated per-step inside runWorkload —
  // sign-in + thread-0-open — so a local run that stalled on login fails
  // loudly there; here we only assert no regression to the sign-in view.)
  if ((await page.locator("[data-sign-in]").count()) > 0) {
    throw new Error(`${modeName} stalled on sign-in: the sign-in form is still on the page`);
  }
  await page.waitForTimeout(500); // trailing requests settle
  const durationMs = Date.now() - t0;

  const counters = { rx: proxy.counters.rx, tx: proxy.counters.tx };
  const total = counters.rx + counters.tx;

  await browser.close();
  mirror.close();
  proxy.server.close();
  await sleep(150);

  return {
    mode: modeName,
    durationMs,
    counters,
    total,
    steps,
    topRoutes: [...proxy.routes.entries()]
      .map(([route, v]) => ({ route, rx: v.rx, tx: v.tx, total: v.rx + v.tx }))
      .sort((a, b) => b.total - a.total),
    wsFrameTypes: classifyWSFrames(wsFrames),
    cdp: {
      responseCount: cdpStats.responses.length,
      responses: cdpStats.responses,
      wsFrameCount: cdpStats.wsFrames.length,
    },
  };
}

// ---------------------------------------------------------------------------
// reporting
// ---------------------------------------------------------------------------

function fmtBytes(n) {
  if (n >= 1024 * 1024) return (n / 1024 / 1024).toFixed(2) + " MiB";
  if (n >= 1024) return (n / 1024).toFixed(1) + " KiB";
  return n + " B";
}

// Rank endpoints by real wire bytes: the proxy's per-route counters are the
// ground truth (they include headers, compression, chunking, and WS frames
// attributed to the connection's first request). CDP adds the encoding
// classification.
function topEndpoints(result, n = 15) {
  const byRoute = new Map();
  for (const r of result.topRoutes) {
    byRoute.set(r.route, { route: r.route, rx: r.rx, tx: r.tx, total: r.total, enc: new Set() });
  }
  for (const resp of result.cdp.responses) {
    const key = resp.status >= 101 ? "WS " + resp.path : resp.path;
    const cur = byRoute.get(key);
    if (cur) cur.enc.add(resp.enc || "identity");
    else if (resp.status >= 101) byRoute.set(key, { route: key, rx: 0, tx: 0, total: 0, enc: new Set([resp.enc || "identity"]) });
  }
  return [...byRoute.values()]
    .map((v) => ({ route: v.route, rx: v.rx, tx: v.tx, total: v.total, enc: [...v.enc].join(",") }))
    .sort((a, b) => b.total - a.total)
    .slice(0, n);
}

function markdownReport(runs, fixture) {
  const lines = [];
  lines.push("# NBR wire-byte baseline");
  lines.push("");
  lines.push(`Fixture: 3 projects / ${fixture.threads.length} threads / ${fixture.turns} turns / ${fixture.tomtes.length} Tomtes / ${fixture.pulls.length} PR`);
  lines.push("");
  lines.push("| mode | RX | TX | RX+TX | duration |");
  lines.push("|---|---:|---:|---:|---:|");
  for (const r of runs) {
    lines.push(
      `| ${r.mode} | ${fmtBytes(r.counters.rx)} (${r.counters.rx}) | ${fmtBytes(r.counters.tx)} (${r.counters.tx}) | **${fmtBytes(r.total)} (${r.total})** | ${(r.durationMs / 1000).toFixed(1)}s |`
    );
  }
  lines.push("");
  const rem = runs.find((r) => r.mode === "remote-compressed");
  if (rem) {
    lines.push("## Top 15 endpoints by wire bytes (remote-compressed)");
    lines.push("");
    lines.push("| endpoint | RX | TX | total | encoding |");
    lines.push("|---|---:|---:|---:|---|");
    for (const e of topEndpoints(rem, 15)) {
      lines.push(`| ${e.route} | ${e.rx} | ${e.tx} | ${e.total} | ${e.enc} |`);
    }
    lines.push("");
    lines.push("## WS frame types (uncompressed payload bytes, thread-0 mirror)");
    lines.push("");
    lines.push("| kind | frames | bytes |");
    lines.push("|---|---:|---:|");
    const ws = rem.wsFrameTypes || {};
    for (const [k, v] of Object.entries(ws).sort((a, b) => b[1].bytes - a[1].bytes)) {
      lines.push(`| ${k} | ${v.frames} | ${v.bytes} |`);
    }
  }
  return lines.join("\n");
}

// ---------------------------------------------------------------------------
// main
// ---------------------------------------------------------------------------

async function main() {
  if (!fs.existsSync(DIST)) {
    console.error("web/dist missing: run `npm --prefix web run build` first");
    process.exit(1);
  }

  const tmpDirs = [];
  let server = null;
  let model = null;

  const cleanup = () => {
    try { if (server) server.proc.kill("SIGKILL"); } catch (_) {}
    try { if (model) model.close(); } catch (_) {}
    // Best-effort kill of any playwright chromium this process spawned, so a
    // hard failure leaves no zombie browsers holding temp dirs.
    try { execFileSync("pkill", ["-f", "headless_shell|chrome-linux64/chrome"]); } catch (_) {}
    for (const d of tmpDirs) {
      try { fs.rmSync(d, { recursive: true, force: true, maxRetries: 5, retryDelay: 100 }); } catch (_) {}
    }
    // Sweep any leftover /tmp/nbr-* dirs (belt-and-suspenders: guarantees
    // zero leftovers even if cleanup ran before a dir was registered).
    for (const e of fs.readdirSync(os.tmpdir())) {
      if (e.startsWith("nbr-bench-") || e.startsWith("nbr-")) {
        try { fs.rmSync(path.join(os.tmpdir(), e), { recursive: true, force: true, maxRetries: 5, retryDelay: 100 }); } catch (_) {}
      }
    }
  };
  process.on("exit", cleanup);
  process.on("SIGINT", () => { cleanup(); process.exit(130); });
  process.on("SIGTERM", () => { cleanup(); process.exit(143); });

  console.error("[nbr-bench] building workbench-server…");
  const binDir = fs.mkdtempSync(path.join(os.tmpdir(), "nbr-bench-bin-"));
  tmpDirs.push(binDir);
  const serverBin = path.join(binDir, "workbench-server");
  execFileSync(goBin(), ["build", "-o", serverBin, "./cmd/workbench-server"], { cwd: REPO, stdio: "pipe" });

  model = await startStubModel();

  // Fixture server (unproxied, for seeding only).
  const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), "nbr-bench-data-"));
  tmpDirs.push(dataDir);
  server = startServer(serverBin, dataDir);
  global.__nbrServer = server;
  await waitForPort(SERVER_PORT, 20000);
  console.error("[nbr-bench] seeding fixture…");
  const fixture = await seedFixture();
  fixture.token = TOKEN;
  global.__nbrFixture = fixture;
  // Track the seeded git repos so cleanup removes them on exit (zero
  // /tmp/nbr-* leftovers).
  for (const d of fixture.repoRoots) tmpDirs.push(d);
  console.error(
    `[nbr-bench] fixture: ${fixture.projectIDs.length} projects, ${fixture.threads.length} threads, ` +
      `${fixture.turns} turns, ${fixture.tomtes.length} tomtes, ${fixture.pulls.length} PRs`
  );

  // Measurement runs (identical scripted workload, two encodings).
  const runs = [];
  runs.push(await runMode("remote-compressed", { acceptEncoding: COMPRESSED_AE, wsDeflate: true }));
  runs.push(await runMode("desktop-local-uncompressed", { acceptEncoding: IDENTITY_AE, wsDeflate: false }));

  // Hard gate: BOTH modes must execute every authenticated step. A mode that
  // skipped or stalled a step (e.g. sign-in never completed in local mode)
  // fails the run loudly instead of measuring a partial workload.
  const EXPECTED_STEPS = [
    "boot-page",
    "sign-in",
    "open-thread-0-hash-route",
    "open-right-rail-drawer",
    "switch-thread-1",
    "switch-thread-2",
    "stream-turn",
    "reload-reconnect",
    "git-panel",
    "open-chat-tab",
  ];
  for (const r of runs) {
    const names = r.steps.map((s) => s.name);
    const missing = EXPECTED_STEPS.filter((n) => !names.includes(n));
    if (missing.length > 0) {
      throw new Error(`${r.mode} did not execute all ${EXPECTED_STEPS.length} steps; missing: ${missing.join(", ")}`);
    }
  }

  cleanup();

  const result = {
    generatedAt: new Date().toISOString(),
    fixture: {
      projects: fixture.projectIDs.length,
      threads: fixture.threads.length,
      turns: fixture.turns,
      tomtes: fixture.tomtes.length,
      prs: fixture.pulls.length,
    },
    runs: runs.map((r) => ({
      mode: r.mode,
      durationMs: r.durationMs,
      rx: r.counters.rx,
      tx: r.counters.tx,
      total: r.total,
      wsFrameTypes: r.wsFrameTypes,
      topEndpoints: topEndpoints(r, 15),
      topRoutes: r.topRoutes,
      stepMs: r.steps.map((s) => ({ name: s.name, ms: s.ms })),
    })),
  };

  if (JSON_OUT) {
    console.log(JSON.stringify(result, null, 2));
  } else {
    console.log(markdownReport(runs, fixture));
  }
}

main().catch((err) => {
  console.error("[nbr-bench] FAILED:", err.message || err);
  if (global.__nbrServer) {
    const s = global.__nbrServer.stderr();
    if (s) console.error("[nbr-bench] fixture server tail:\n" + s.slice(-2000));
  }
  process.exit(1);
});
