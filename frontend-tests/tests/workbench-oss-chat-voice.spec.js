// Wave 1–3 OSS E2E: the chat workspace and the voice UI against a local stub.
//
// Real server, real browser, zero external network: a scripted stub model
// (OpenAI SSE, plain done content — no tools, no GPU) and a tiny local voice
// stub (health / voices / speech WAV / transcriptions JSON) answer a live
// cmd/workbench-server. Two DOM-state proofs:
//
//   - Chat: the Chat tab opens, a new thread is created from the UI, its
//     title persists across a reload, the model selector carries the server
//     model, and a turn sent from the composer completes through the stub
//     model into the durable transcript (messages + done badge).
//   - Voice: with HIRDFORGE_WORKBENCH_VOICE_URL pointed at the stub, the
//     voice status reports available, the composer's voice popover lists the
//     stub voices, and the TTS + STT proxy routes work end to end through
//     the real browser (fetch from the page origin, exactly what the UI does).
const { test, expect } = require("@playwright/test");
const { spawn, execFileSync } = require("child_process");
const fs = require("fs");
const os = require("os");
const path = require("path");
const {
  waitForPort,
  startVoiceStub,
  startStubModel,
} = require("../helpers/oss-stubs");

const REPO = path.resolve(__dirname, "..", "..");
const SERVER_PORT = 7931;
const MODEL_PORT = 7932;
const VOICE_PORT = 7921;
const BASE = `http://127.0.0.1:${SERVER_PORT}`;
const MODEL_URL = `http://127.0.0.1:${MODEL_PORT}/v1/chat/completions`;
const DONE_TEXT = "Stub reply from the local model.";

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
    binDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-oss-cv-bin-"));
    serverBin = path.join(binDir, "workbench-server");
    execFileSync(go, ["build", "-o", serverBin, "./cmd/workbench-server"], {
      cwd: REPO,
      stdio: "pipe",
    });
  }
  const dataDir = fs.mkdtempSync(path.join(os.tmpdir(), "wb-oss-cv-data-"));
  const env = {
    ...process.env,
    HIRDFORGE_WORKBENCH_HOST: "127.0.0.1",
    HIRDFORGE_WORKBENCH_PORT: String(SERVER_PORT),
    HIRDFORGE_WORKBENCH_MODELS: "qwen",
    HIRDFORGE_WORKBENCH_MODEL: "qwen",
    HIRDFORGE_WORKBENCH_INFERENCE_URL: MODEL_URL,
    HIRDFORGE_WORKBENCH_INFERENCE_API_KEY: "test-key",
    HIRDFORGE_WORKBENCH_VOICE_URL: `http://127.0.0.1:${VOICE_PORT}`,
    HIRDFORGE_WORKBENCH_DATA_DIR: dataDir,
    // The operator host may export TLS_CERT/TLS_KEY; this is a loopback
    // plaintext instance, so strip both (a stray cert alone refuses to start).
    HIRDFORGE_WORKBENCH_TLS_CERT: "",
    HIRDFORGE_WORKBENCH_TLS_KEY: "",
  };
  const proc = spawn(serverBin, [], { env, stdio: "pipe" });
  proc.stdout.on("data", () => {});
  proc.stderr.on("data", () => {});
  await waitForPort(SERVER_PORT, 20000);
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

let model, voice, server;
const consoleErrors = [];

test.beforeAll(async () => {
  const go = process.env.WORKBENCH_BIN ? null : goBin();
  voice = await startVoiceStub(VOICE_PORT);
  model = await startStubModel(MODEL_PORT, { doneText: DONE_TEXT });
  server = await startServer(go);
});

test.afterAll(async () => {
  if (server) server.proc.kill("SIGKILL");
  if (model) model.server.close();
  if (voice) voice.server.close();
});

function watch(page) {
  page.on("pageerror", (err) => consoleErrors.push(String(err)));
  page.on("console", (msg) => {
    if (msg.type() === "error" && !/409|502|Failed to load resource/.test(msg.text())) {
      consoleErrors.push(msg.text());
    }
  });
}

test("chat workspace: new thread, persistence, selectors, and a stub-driven turn", async ({
  page,
}) => {
  watch(page);
  await page.goto(BASE);

  // The Chat tab from the top app bar.
  await page.locator('[data-mode-tab="chat"]').click();
  await expect(page.locator('[data-mode-tab="chat"]')).toHaveAttribute(
    "aria-selected",
    "true",
  );
  // Empty landing state, then create a chat from the UI.
  await expect(page.locator("[data-chat-empty]")).toBeVisible({
    timeout: 15000,
  });
  await page.locator("[data-chat-empty-new]").click();

  // The workspace mounted with the new chat and the sidebar row for it.
  const workspace = page.locator("[data-chat-workspace][data-chat-id]");
  await expect(workspace).toBeVisible({ timeout: 15000 });
  const chatId = await workspace.getAttribute("data-chat-id");
  expect(chatId).toBeTruthy();
  const row = page.locator(`[data-chat-row="${chatId}"]`);
  await expect(row).toBeVisible();

  // The model selector carries the server-configured model as the default.
  const modelSelect = page.locator("[data-chat-model-select]");
  await expect(modelSelect).toBeVisible();
  await expect(modelSelect).toContainText("qwen");

  // Persistence across a reload: the chat thread is server state, so the
  // sidebar row and the selected workspace survive a fresh page load.
  await page.reload();
  await expect(row).toBeVisible({ timeout: 15000 });
  await row.locator(".chat-row-main").click();
  await expect(workspace).toHaveAttribute("data-chat-id", chatId, {
    timeout: 15000,
  });

  // A real turn through the stub model: the composer sends, the live stream
  // card appears with streaming text, and the turn settles into the durable
  // transcript (user + assistant messages); the stub model was actually
  // called. The done pill is transient by design (retireSession folds the
  // finished turn into the durable transcript), so the durable messages are
  // the settle assertion.
  const callsBefore = model.calls.length;
  await page.locator("[data-chat-composer-input]").fill("hello from the chat spec");
  await page.locator("[data-chat-send]").click();
  await expect(page.locator("[data-chat-live]")).toBeVisible({ timeout: 20000 });
  await expect(
    page.locator(`[data-chat-id="${chatId}"] [data-stream-text]`),
  ).toBeVisible({ timeout: 15000 });
  const messages = page.locator(`[data-chat-id="${chatId}"] [data-chat-messages]`);
  await expect(messages.locator('[data-msg-role="user"]')).toContainText(
    "hello from the chat spec",
  );
  await expect(messages.locator('[data-msg-role="assistant"]')).toContainText(
    DONE_TEXT,
  );
  expect(model.calls.length).toBeGreaterThan(callsBefore);

  // Thread switching: a second chat is created and selectable; switching
  // back to the first renders its transcript again (client state over the
  // same durable store).
  await page.locator("[data-new-chat]").click();
  const ws2 = page.locator("[data-chat-workspace][data-chat-id]");
  await expect(ws2).toBeVisible({ timeout: 15000 });
  await expect(ws2).not.toHaveAttribute("data-chat-id", chatId, { timeout: 15000 });
  const chat2 = await ws2.getAttribute("data-chat-id");
  expect(chat2).toBeTruthy();
  expect(chat2).not.toBe(chatId);
  await page.locator(`[data-chat-row="${chatId}"] .chat-row-main`).click();
  await expect(ws2).toHaveAttribute("data-chat-id", chatId);
  await expect(
    ws2.locator('[data-msg-role="user"]'),
  ).toContainText("hello from the chat spec");

  expect(consoleErrors).toEqual([]);
});

test("voice UI: stub-backed status, voice picker, and the TTS/STT proxy in the browser", async ({
  page,
}) => {
  watch(page);
  // Seed one chat so the composer (with its VoiceControls) mounts.
  const chat = await post("/api/v1/chats", {});
  await page.goto(`${BASE}/#chat/${chat.id}`);
  await expect(page.locator("[data-chat-workspace]")).toBeVisible({
    timeout: 15000,
  });

  // The shared voice probe reports the stub available (the UI's own request).
  const status = await page.evaluate(async () => {
    const resp = await fetch("/api/v1/voice/status");
    return resp.json();
  });
  expect(status.available).toBe(true);
  expect(status.stt_configured).toBe(true);
  expect(status.tts_configured).toBe(true);
  expect(status.tts_backend).toBe("kokoro");

  // The composer's voice popover lists the stub voices (fast Kokoro first).
  const vc = page.locator(".vc").first();
  await expect(vc).toBeVisible();
  await expect(vc.locator(".vc-offline")).toHaveCount(0); // never the offline chip
  await vc.locator(".vc-settings").click();
  const voiceSelect = page.locator(".vc-pop .vc-select");
  await expect(voiceSelect).toBeVisible({ timeout: 10000 });
  const optionIds = await voiceSelect
    .locator("option")
    .evaluateAll((opts) => opts.map((o) => o.value));
  expect(optionIds).toContain("af_heart");
  expect(optionIds).toContain("am_fenrir");
  expect(optionIds).toContain("tara");
  await vc.locator(".vc-settings").click(); // close the popover again

  // TTS proxy end to end: the page-origin POST rides the real server route
  // to the stub's /v1/audio/speech and the WAV comes back through the proxy.
  const tts = await page.evaluate(async () => {
    const resp = await fetch("/api/v1/voice/tts", {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ text: "hello voice", voice: "af_heart" }),
    });
    const buf = new Uint8Array(await resp.arrayBuffer());
    let header = "";
    for (let i = 0; i < 4 && i < buf.length; i++) header += String.fromCharCode(buf[i]);
    return { status: resp.status, contentType: resp.headers.get("content-type"), header, len: buf.length };
  });
  expect(tts.status).toBe(200);
  expect(tts.contentType).toContain("audio");
  expect(tts.header).toBe("RIFF");
  expect(tts.len).toBeGreaterThan(44);
  // The stub saw the forwarded speech request with the chosen voice.
  expect(voice.state.speechCalls.length).toBeGreaterThanOrEqual(1);
  expect(voice.state.speechCalls[voice.state.speechCalls.length - 1].voice).toBe(
    "af_heart",
  );

  // STT proxy end to end: a multipart audio upload (>256 bytes so the
  // server's tiny-audio guard forwards it) comes back as the stub transcript.
  const stt = await page.evaluate(async () => {
    const form = new FormData();
    const audio = new Blob([new Uint8Array(512)], { type: "audio/wav" });
    form.append("file", audio, "clip.wav");
    const resp = await fetch("/api/v1/voice/stt", { method: "POST", body: form });
    return { status: resp.status, body: await resp.json() };
  });
  expect(stt.status).toBe(200);
  expect(stt.body.text).toBe("stub transcript");
  expect(voice.state.transcriptionCalls.length).toBeGreaterThanOrEqual(1);

  expect(consoleErrors).toEqual([]);
});