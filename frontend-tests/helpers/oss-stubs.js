// Shared local stubs for the Wave 1–3 OSS Playwright specs (chat/voice,
// multi-user auth/RBAC/pairing, MCP catalog). Everything here is a tiny
// loopback HTTP server or pure helper: no external network, no GPU, no
// credentials. The specs own the server + stub lifecycle in beforeAll and
// tear it down in afterAll, exactly like the existing workbench-*.spec.js
// files (the config has no webServer entry on purpose).

const http = require("http");
const net = require("net");

// --- port waiting (the existing specs' shape) --------------------------------

function waitForPort(port, timeoutMs, host = "127.0.0.1") {
  const deadline = Date.now() + timeoutMs;
  return new Promise((resolve, reject) => {
    const tryOnce = () => {
      const sock = net.connect(port, host);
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

// --- voice stub -----------------------------------------------------------------
//
// A tiny local stand-in for the voice service (Whisper/Kokoro/Speaches shape):
//   GET  /health                  -> 200 JSON (loaded flags)
//   GET  /v1/audio/voices         -> 200 JSON engine-tagged voice list
//   POST /v1/audio/speech         -> 200 tiny valid WAV (RIFF header)
//   POST /v1/audio/transcriptions -> 200 {"text": "..."}
//
// The workbench-server voice proxy forwards /api/v1/voice/* straight to these
// routes, so the real browser drives the production proxy path end to end.

const STUB_VOICES = [
  { id: "af_heart", label: "Heart (Kokoro)" },
  { id: "am_fenrir", label: "Fenrir (Kokoro)" },
];

// A minimal but structurally valid WAV: 44-byte RIFF header + 16 bytes of
// PCM silence (8 kHz mono 16-bit). Header fields are the real ones, so any
// WAV-aware consumer parses it.
function tinyWav() {
  const pcm = Buffer.alloc(16); // silence
  const header = Buffer.alloc(44);
  header.write("RIFF", 0);
  header.writeUInt32LE(36 + pcm.length, 4);
  header.write("WAVE", 8);
  header.write("fmt ", 12);
  header.writeUInt32LE(16, 16); // fmt chunk size
  header.writeUInt16LE(1, 20); // PCM
  header.writeUInt16LE(1, 22); // mono
  header.writeUInt32LE(8000, 24); // sample rate
  header.writeUInt32LE(8000, 28); // byte rate
  header.writeUInt16LE(1, 32); // block align
  header.writeUInt16LE(16, 34); // bits per sample
  header.write("data", 36);
  header.writeUInt32LE(pcm.length, 40);
  return Buffer.concat([header, pcm]);
}

function startVoiceStub(port, opts = {}) {
  const sttText = opts.sttText ?? "stub transcript";
  const state = { speechCalls: [], transcriptionCalls: [] };
  const server = http.createServer((req, res) => {
    const url = (req.url || "").split("?")[0];
    if (req.method === "GET" && url === "/health") {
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
    if (req.method === "GET" && url === "/v1/audio/voices") {
      res.writeHead(200, { "content-type": "application/json" });
      res.end(
        JSON.stringify({
          kokoro: STUB_VOICES,
          orpheus: [{ id: "tara", label: "Tara (Orpheus)" }],
        }),
      );
      return;
    }
    let body = [];
    req.on("data", (c) => body.push(c));
    req.on("end", () => {
      if (req.method === "POST" && url === "/v1/audio/speech") {
        let payload = {};
        try {
          payload = JSON.parse(Buffer.concat(body).toString("utf8") || "{}");
        } catch (_) {
          // unparseable body still gets the canned WAV
        }
        state.speechCalls.push(payload);
        const wav = tinyWav();
        res.writeHead(200, {
          "content-type": "audio/wav",
          "content-length": String(wav.length),
        });
        res.end(wav);
        return;
      }
      if (req.method === "POST" && url === "/v1/audio/transcriptions") {
        state.transcriptionCalls.push({
          content_type: req.headers["content-type"] || "",
          bytes: Buffer.concat(body).length,
        });
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify({ text: sttText }));
        return;
      }
      res.writeHead(404);
      res.end();
    });
  });
  return new Promise((resolve) => {
    server.listen(port, "127.0.0.1", () => resolve({ server, state }));
  });
}

// --- scripted stub inference model ---------------------------------------------
//
// The same OpenAI SSE shape the shell/activity specs use: the first chat call
// answers with plain done content (no tool calls — the chat-voice spec only
// needs a clean completed turn), later calls do the same. The /models probe
// (GET) never advances the script.

function startStubModel(port, opts = {}) {
  const doneText = opts.doneText ?? "Stub reply from the local model.";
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
        calls.push({ unparseable: body.slice(0, 200) });
      }
      // Stream the reply in small chunks over ~2s so the live transcript
      // (and its transient done badge) stay on screen long enough for the
      // UI to render and the spec to observe the full turn lifecycle.
      res.writeHead(200, {
        "content-type": "text/event-stream",
        "cache-control": "no-cache",
      });
      const words = doneText.split(" ");
      let i = 0;
      const timer = setInterval(() => {
        if (i >= words.length) {
          clearInterval(timer);
          res.end("data: [DONE]\n\n");
          return;
        }
        const delta = (i === 0 ? "" : " ") + words[i];
        i += 1;
        res.write(
          `data: ${JSON.stringify({ choices: [{ delta: { content: delta } }] })}\n\n`,
        );
      }, 120);
    });
  });
  return new Promise((resolve) => {
    server.listen(port, "127.0.0.1", () => resolve({ server, calls }));
  });
}

// --- cookie helpers for the API-level assertions -------------------------------

function cookieValue(setCookieHeaders, name) {
  const list = Array.isArray(setCookieHeaders)
    ? setCookieHeaders
    : setCookieHeaders
      ? [setCookieHeaders]
      : [];
  for (const c of list) {
    const first = String(c).split(";")[0];
    const idx = first.indexOf("=");
    if (idx > 0 && first.slice(0, idx) === name) {
      return first.slice(idx + 1);
    }
  }
  return "";
}

module.exports = {
  waitForPort,
  startVoiceStub,
  startStubModel,
  tinyWav,
  STUB_VOICES,
  cookieValue,
};