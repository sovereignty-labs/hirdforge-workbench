// workbench-desktop — Electron main process (Phase 7, Tasks 7.1–7.2).
//
// The shell wraps the web/ build: it loads the server's URL (the embedded
// dist/), and never ships a second copy of the UI.
//
// Local mode (7.1): the main process spawns cmd/workbench-server with a
// dedicated data dir under the OS user-data dir, waits for /health, and
// loads it; on quit it stops the spawned server (no orphan).
//
// Remote mode (7.2): the shell loads the active profile's URL (a
// remote-profiled server: non-loopback, TLS, bearer token). The web build
// sends the token as the Authorization header on its /api/ REST calls (via
// the bridge's getToken); the WS upgrade header is injected here (webRequest)
// because a browser WebSocket cannot carry custom headers. The token lives
// in the OS keychain via safeStorage (never localStorage, never a URL,
// never logged).
//
// Single-instance: the second launch focuses the first and exits.
//
// Deep links (7.5): the hirdforge-workbench://thread/<id> scheme (optionally
// ?project=<id>) is registered with the OS. A deep link arriving while the
// app runs (open-url, or a second launch's argv) — or in argv on a cold
// launch — drives the web build to the thread via its #thread/<id> hash
// route. The native menu (File/Edit/View/Workbench) is standard; the
// Workbench submenu names the active profile and opens the settings route.
//
// --set-profile <name> <url> <token>: store the token in safeStorage, write
// the profile file, set it active, and exit (the 7.2 dev-build profile
// setter; 7.3's settings screen replaces it).
//
// Record mode (--record <file>): a test hook that emits a JSON event log and
// exits after the second instance arrives — the Phase 7 acceptance leg
// (frontend-tests/walkthrough-record-phase7.js).

"use strict";

const fs = require("fs");
const path = require("path");
const net = require("net");
const crypto = require("crypto");
const { spawn, spawnSync } = require("child_process");

const pkg = require("./package.json");
const tokenHome = require("./token-home");

// The deep-link scheme (7.5, ratified stop-and-ask #4):
// hirdforge-workbench://thread/<thread_id> (optionally ?project=<id>), plus
// hirdforge-workbench://mode/<projects|chat|design|tomte> (four-modes lane).
const DEEP_LINK_SCHEME = "hirdforge-workbench";

// The four top-level modes (allowlist — a mode name reaches the web build's
// hash route only through this list). The web build owns the #mode/<name>
// route; the shell only drives it.
const MODES = ["projects", "chat", "design", "tomte"];
const MODE_LABELS = {
  projects: "Projects",
  chat: "Chat",
  design: "Design",
  tomte: "Tomte",
};

// An id is a short opaque token (prefix + hex in practice). Anything outside
// this alphabet is not an id — it is rejected, never passed on.
const ID_RE = "[A-Za-z0-9_.:~-]{1,128}";
const SAFE_ID_RE = new RegExp("^" + ID_RE + "$");
const THREAD_LINK_RE = new RegExp(
  "^" + DEEP_LINK_SCHEME + "://thread/(" + ID_RE + ")/?(?:\\?project=(" + ID_RE + "))?$",
  "i"
);
const MODE_LINK_RE = new RegExp(
  "^" + DEEP_LINK_SCHEME + "://mode/(" + MODES.join("|") + ")/?$",
  "i"
);

// Parse a deep link out of an argv entry / open-url payload. Returns
//   {kind:"thread", threadId, projectId|null}, {kind:"mode", mode}, or null
// (not a deep link of either shape).
function parseDeepLink(arg) {
  const s = String(arg);
  const t = s.match(THREAD_LINK_RE);
  if (t) return { kind: "thread", threadId: t[1], projectId: t[2] || null };
  const m = s.match(MODE_LINK_RE);
  if (m) return { kind: "mode", mode: m[1].toLowerCase() };
  return null;
}

// The canonical bare mode hash the web build's router consumes
// (web/src/modes.ts buildModeHash: "#projects", "#chat", ...); null for
// anything outside the allowlist.
function modeHash(mode) {
  return MODES.includes(mode) ? "#" + mode : null;
}

// --- Tray status (IPC payload from the web build) ------------------------------
const TRAY_MOODS = ["asleep", "working", "done", "needs_you", "unwell"];
const TRAY_LABEL_MAX = 80;
const TRAY_COUNT_MAX = 9999;
const APP_TITLE = "Hirdforge Workbench";

// Strip control characters (incl. newlines — the tooltip is one line) and
// bound the length. Never throws; non-strings become "".
function cleanText(v, max) {
  if (typeof v !== "string") return "";
  return v.replace(/[\u0000-\u001f\u007f-\u009f]+/g, " ").trim().slice(0, max);
}

// Validate + sanitize the set-tray-status payload. Returns null when the
// payload is not an object (rejected loudly by the caller); otherwise a
// normalized {needsYouCount, mood, label, warm}. needsYouCount is a
// non-negative integer (garbage -> 0, capped), mood is allowlisted (else
// null), label is bounded plain text. warm = waiting on the operator.
function normalizeTrayStatus(payload) {
  if (!payload || typeof payload !== "object" || Array.isArray(payload)) {
    return null;
  }
  let n = payload.needsYouCount;
  n = typeof n === "number" && Number.isFinite(n) ? Math.floor(n) : 0;
  n = Math.min(Math.max(n, 0), TRAY_COUNT_MAX);
  const mood = TRAY_MOODS.includes(payload.mood) ? payload.mood : null;
  const label = cleanText(payload.label, TRAY_LABEL_MAX);
  return { needsYouCount: n, mood, label, warm: n > 0 || mood === "needs_you" };
}

// The tray tooltip / status line for a normalized status.
function trayTooltip(status) {
  if (!status) return APP_TITLE;
  if (status.needsYouCount > 0) {
    return `${APP_TITLE} — ${status.needsYouCount} waiting on you`;
  }
  if (status.mood === "needs_you") return `${APP_TITLE} — waiting on you`;
  if (status.label) return `${APP_TITLE} — ${status.label}`;
  return APP_TITLE;
}

// --- Notification payload --------------------------------------------------------
const NOTIFY_KINDS = ["held_step", "done", "error", "needs_you"];

// Validate + sanitize a desktop:notify payload; null when invalid (unknown
// kind / not an object). The notification is visible on the desktop — no
// token or secret belongs in it; every field is bounded plain text.
function normalizeNotifyPayload(payload) {
  if (!payload || typeof payload !== "object" || Array.isArray(payload)) {
    return null;
  }
  if (!NOTIFY_KINDS.includes(payload.kind)) return null;
  // threadId is later interpolated into a navigation; an empty id is fine
  // (no thread), but a non-empty one must be a safe id — never sanitized
  // into something else, rejected.
  // Tested raw (before cleanText's truncation/stripping could turn an
  // unsafe or over-long string into a different, valid-looking id).
  const rawId = typeof payload.threadId === "string" ? payload.threadId : "";
  if (rawId !== "" && !SAFE_ID_RE.test(rawId)) return null;
  const threadId = rawId;
  return {
    kind: payload.kind,
    threadId,
    title: cleanText(payload.title, 120),
    detail: cleanText(payload.detail, 300),
  };
}

// Decide whether to show a native OS desktop toast notification.
// Suppresses redundant toasts while the Workbench window is actively focused
// (avoiding popping Windows toasts over the composer Send button), while
// keeping headless --record E2E tests functioning as before.
function shouldShowDesktopNotification(opts) {
  const { supported, focused, recordMode } = opts || {};
  if (!supported) return false;
  if (focused && !recordMode) return false;
  return true;
}

// Explicitly bring a BrowserWindow to the foreground (e.g., when transitioning
// from startup splash to the live app, or when launched from the Windows MSI
// Finish checkbox behind File Explorer). On win32, briefly toggling
// alwaysOnTop inside try/finally nudges z-order cleanly without ever leaving
// alwaysOnTop stuck true.
function bringWindowToFront(win, platform) {
  if (!win || (typeof win.isDestroyed === "function" && win.isDestroyed())) {
    return false;
  }
  const p = platform || process.platform;
  if (typeof win.isMinimized === "function" && win.isMinimized()) {
    if (typeof win.restore === "function") win.restore();
  }
  if (p === "win32" && typeof win.setAlwaysOnTop === "function") {
    let nudged = false;
    try {
      win.setAlwaysOnTop(true);
      nudged = true;
      if (typeof win.show === "function") win.show();
      if (typeof win.focus === "function") win.focus();
    } finally {
      if (nudged) {
        try {
          win.setAlwaysOnTop(false);
        } catch (_) {}
      }
    }
  } else {
    if (typeof win.show === "function") win.show();
    if (typeof win.focus === "function") win.focus();
  }
  return typeof win.isFocused === "function" ? Boolean(win.isFocused()) : true;
}

// --- Right-click context menu (spellcheck + edit roles) --------------------------
// Electron never shows a right-click menu on its own: the web CopyMenu used
// to hijack <textarea> context menus, and since PR #191 stopped that, right
// clicks did nothing. The "context-menu" event handler builds a native Menu
// from a template. buildContextMenuTemplate is pure (params in, template
// out) so the shape is unit-testable without the Electron runtime; the click
// closures arrive via `actions` and are wired to the real webContents in
// main().
const MAX_SPELLCHECK_SUGGESTIONS = 6;

function buildContextMenuTemplate(params, actions) {
  const p = params || {};
  const a = actions || {};
  const editFlags = p.editFlags || {};
  const template = [];

  // Spellcheck: suggestions for a misspelled word in an editable field, then
  // "add to dictionary" — the two items spellcheck gives an editor.
  if (p.isEditable && typeof p.misspelledWord === "string" && p.misspelledWord !== "") {
    const suggestions = Array.isArray(p.dictionarySuggestions)
      ? p.dictionarySuggestions.slice(0, MAX_SPELLCHECK_SUGGESTIONS)
      : [];
    for (const word of suggestions) {
      template.push({
        label: String(word),
        click: () => {
          if (typeof a.replaceMisspelling === "function") a.replaceMisspelling(String(word));
        },
      });
    }
    if (suggestions.length === 0) {
      template.push({ label: "No spelling suggestions", enabled: false });
    }
    template.push({ type: "separator" });
    template.push({
      label: `Add "${p.misspelledWord}" to dictionary`,
      click: () => {
        if (typeof a.addWordToSpellCheckerDictionary === "function") {
          a.addWordToSpellCheckerDictionary(String(p.misspelledWord));
        }
      },
    });
    template.push({ type: "separator" });
  }

  // Standard edit roles for editable content, honoring what Electron says is
  // possible for the focused element (editFlags).
  if (p.isEditable) {
    if (editFlags.canUndo !== false) template.push({ role: "undo" });
    if (editFlags.canRedo !== false) template.push({ role: "redo" });
    template.push({ type: "separator" });
    if (editFlags.canCut !== false) template.push({ role: "cut" });
    if (editFlags.canCopy !== false) template.push({ role: "copy" });
    if (editFlags.canPaste !== false) template.push({ role: "paste" });
    if (editFlags.canPasteAndMatchStyle !== false) template.push({ role: "pasteAndMatchStyle" });
    if (editFlags.canSelectAll !== false) template.push({ role: "selectAll" });
  } else if (typeof p.selectionText === "string" && p.selectionText.trim() !== "") {
    // Non-editable selection: copy is the only sensible action.
    template.push({ role: "copy" });
  }

  return template;
}

// --- Settings (userData/settings.json) -------------------------------------------
// Default is OFF: a desktop without a tray host (stock GNOME) would hide the
// window with no way back, so closing quits unless the operator opts in.
const DEFAULT_SETTINGS = { minimizeToTray: false };
function normalizeSettings(raw) {
  const out = { ...DEFAULT_SETTINGS };
  if (raw && typeof raw === "object" && typeof raw.minimizeToTray === "boolean") {
    out.minimizeToTray = raw.minimizeToTray;
  }
  return out;
}

// Preserve the legacy workbench-desktop userData directory after setting
// productName / app.setName("Hirdforge Workbench") so existing installations
// keep their server-data, profiles, and settings, unless --user-data-dir was
// explicitly passed on the command line.
function resolveLegacyUserDataDir(appDataDir, argv) {
  if (typeof appDataDir !== "string" || appDataDir === "") return null;
  const args = Array.isArray(argv) ? argv : [];
  for (const arg of args) {
    if (
      typeof arg === "string" &&
      (arg === "--user-data-dir" || arg.startsWith("--user-data-dir="))
    ) {
      return null;
    }
  }
  return path.join(appDataDir, "workbench-desktop");
}

// Linux display server: launch.js normally passes the Ozone flag; when the
// shell is started some other way (`electron .`) main.js asks for the same
// hint. Pure — returns the [name, value] switch to append, or null.
function ozoneSwitch(argv, env, platform) {
  const { ozoneArgs } = require("./launch");
  const flag = ozoneArgs((argv || []).slice(1), env || {}, platform)[0];
  if (!flag) return null;
  const m = flag.match(/^--([^=]+)=(.*)$/);
  return m ? [m[1], m[2]] : null;
}

const APP_USER_MODEL_ID = "com.sovereigntylabs.hirdforge-workbench";
const ICON_PNG_PATH = path.join(__dirname, "assets", "icon-256.png");
const ICON_ICO_PATH = path.join(__dirname, "assets", "icon.ico");
const TRAY_COOL_PATH = path.join(__dirname, "assets", "tray-cool.png");
const TRAY_WARM_PATH = path.join(__dirname, "assets", "tray-warm.png");
const SPLASH_BG = "#141D20";
const STARTUP_RETRY_URL = "https://retry.workbench.invalid/";

const DEFAULT_WINDOW_WIDTH = 1280;
const DEFAULT_WINDOW_HEIGHT = 800;
const SMALL_WORKAREA_MAX_WIDTH = 1366;
const SMALL_WORKAREA_MAX_HEIGHT = 820;

// Prefer the multi-size Windows .ico on win32 so both the titlebar and taskbar
// render the crisp Hirdforge diamond; fall back to the 256px PNG elsewhere.
function resolveAppIconPath(platform, existsFn) {
  const p = platform || process.platform;
  const exists = existsFn || fs.existsSync;
  if (p === "win32" && exists(ICON_ICO_PATH)) return ICON_ICO_PATH;
  return ICON_PNG_PATH;
}

const ICON_PATH = resolveAppIconPath();

// Decide initial BrowserWindow bounds and whether to start maximized.
// Record mode always stays at exact 1280x800 (non-maximized) for deterministic
// E2E screenshots. On compact displays (<= 1366x820 workArea, including 1080p
// at 150% Windows scaling), start maximized so no awkward wallpaper slivers
// frame the window.
function computeWindowBounds(workArea, opts) {
  const isRecord = Boolean(opts && opts.recordMode);
  if (
    isRecord ||
    !workArea ||
    typeof workArea.width !== "number" ||
    typeof workArea.height !== "number"
  ) {
    return {
      width: DEFAULT_WINDOW_WIDTH,
      height: DEFAULT_WINDOW_HEIGHT,
      maximize: false,
    };
  }
  if (
    workArea.width <= SMALL_WORKAREA_MAX_WIDTH ||
    workArea.height <= SMALL_WORKAREA_MAX_HEIGHT
  ) {
    return {
      width: Math.min(DEFAULT_WINDOW_WIDTH, workArea.width),
      height: Math.min(DEFAULT_WINDOW_HEIGHT, workArea.height),
      maximize: true,
    };
  }
  return {
    width: DEFAULT_WINDOW_WIDTH,
    height: DEFAULT_WINDOW_HEIGHT,
    maximize: false,
  };
}

function escapeHtml(text) {
  return String(text ?? "")
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;")
    .replace(/'/g, "&#39;");
}

function startupSplashHtml() {
  return (
    "<!doctype html><html><head><meta charset='utf-8'>" +
    "<title>Hirdforge Workbench</title>" +
    "<style>" +
    `html,body{margin:0;height:100%;background:${SPLASH_BG};color:#E6EFEF;` +
    "font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,sans-serif;" +
    "display:flex;align-items:center;justify-content:center;user-select:none;}" +
    ".wrap{display:flex;flex-direction:column;align-items:center;gap:12px;text-align:center;padding:24px;}" +
    ".mark{font-size:36px;line-height:1;color:#31E0A3;animation:pulse 1.8s ease-in-out infinite;}" +
    "@keyframes pulse{0%,100%{opacity:1;transform:scale(1);}50%{opacity:0.65;transform:scale(0.95);}}" +
    ".title{font-size:18px;font-weight:600;letter-spacing:-0.01em;}" +
    ".sub{font-size:13px;color:#8CA1A6;max-width:360px;line-height:1.45;}" +
    "</style></head><body><div class='wrap'>" +
    "<div class='mark' aria-hidden='true'>&#9670;</div>" +
    "<div class='title'>Starting Hirdforge Workbench\u2026</div>" +
    "<div id='sub' class='sub'>Starting local server\u2026</div>" +
    "</div><script>" +
    "setTimeout(function(){" +
    "var el=document.getElementById('sub');" +
    "if(el){el.textContent='Still starting the local server\\u2026 (first launch can take a moment)';}" +
    "},5000);" +
    "</script></body></html>"
  );
}

function startupSplashDataUrl() {
  return (
    "data:text/html;charset=utf-8," + encodeURIComponent(startupSplashHtml())
  );
}

function startupErrorHtml(errText) {
  const safeErr = escapeHtml(errText || "Unknown startup error");
  return (
    "<!doctype html><html><head><meta charset='utf-8'>" +
    "<title>Hirdforge Workbench — Startup Error</title>" +
    "<style>" +
    `html,body{margin:0;height:100%;background:${SPLASH_BG};color:#E6EFEF;` +
    "font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,sans-serif;" +
    "display:flex;align-items:center;justify-content:center;}" +
    ".card{max-width:560px;width:calc(100% - 48px);background:#1B272B;border:1px solid #273A3B;" +
    "border-radius:12px;padding:24px;box-sizing:border-box;display:flex;flex-direction:column;gap:14px;}" +
    ".head{display:flex;align-items:center;gap:10px;}" +
    ".mark{font-size:22px;line-height:1;color:#FF8B5A;}" +
    ".title{margin:0;font-size:17px;font-weight:600;color:#E6EFEF;}" +
    ".hint{margin:0;font-size:13px;color:#8CA1A6;line-height:1.45;}" +
    "pre{margin:0;padding:12px;border-radius:8px;background:#0E1417;border:1px solid #273A3B;" +
    "color:#FF8B5A;font-family:ui-monospace,SFMono-Regular,Consolas,monospace;font-size:12px;" +
    "white-space:pre-wrap;word-break:break-word;max-height:220px;overflow:auto;}" +
    ".actions{display:flex;gap:10px;justify-content:flex-end;margin-top:4px;}" +
    "button{font:inherit;font-size:13px;font-weight:500;padding:8px 14px;border-radius:8px;" +
    "cursor:pointer;border:1px solid #273A3B;background:#141D20;color:#E6EFEF;}" +
    "button:hover{border-color:#3A5557;}" +
    "button.primary{background:#31E0A3;border-color:#31E0A3;color:#0E1417;font-weight:600;}" +
    "button.primary:hover{background:#5BEFBE;border-color:#5BEFBE;}" +
    "</style></head><body><div class='card'>" +
    "<div class='head'><div class='mark' aria-hidden='true'>&#9670;</div>" +
    "<h1 class='title'>Could not start Hirdforge Workbench</h1></div>" +
    "<p class='hint'>The desktop shell could not connect to the Workbench server. You can retry or copy the diagnostic details below.</p>" +
    `<pre id='err-detail'>${safeErr}</pre>` +
    "<div class='actions'>" +
    "<button id='copy-btn' type='button'>Copy error</button>" +
    "<button id='retry-btn' class='primary' type='button'>Retry</button>" +
    "</div></div><script>" +
    "document.getElementById('retry-btn').addEventListener('click',function(){" +
    `window.location.href=${JSON.stringify(STARTUP_RETRY_URL)};` +
    "});" +
    "document.getElementById('copy-btn').addEventListener('click',function(){" +
    "var btn=this;var txt=document.getElementById('err-detail').textContent||'';" +
    "function done(){btn.textContent='Copied';setTimeout(function(){btn.textContent='Copy error';},2000);}" +
    "function fallback(){var ta=document.createElement('textarea');ta.value=txt;ta.style.position='fixed';ta.style.opacity='0';document.body.appendChild(ta);ta.select();try{document.execCommand('copy');done();}catch(_){}document.body.removeChild(ta);}" +
    "if(navigator.clipboard&&navigator.clipboard.writeText){navigator.clipboard.writeText(txt).then(done,fallback);}else{fallback();}" +
    "});" +
    "</script></body></html>"
  );
}

function startupErrorDataUrl(errText) {
  return (
    "data:text/html;charset=utf-8," + encodeURIComponent(startupErrorHtml(errText))
  );
}

// Stop a spawned server ChildProcess with bounded completion.
// Resolves immediately if the process is missing or already exited
// (exitCode/signalCode set). Sends SIGTERM, escalates to SIGKILL (plus
// taskkill /T on win32), and ALWAYS settles within killTimeoutMs +
// settleGraceMs even if the child never emits "exit" (e.g. spawn ENOENT error
// or wedged handle) so will-quit can never hang.
function stopServerProcess(proc, opts) {
  if (!proc) return Promise.resolve(null);
  if (proc.exitCode !== null || proc.signalCode !== null) {
    return Promise.resolve({
      code: proc.exitCode ?? null,
      signal: proc.signalCode ?? null,
      alreadyExited: true,
    });
  }
  const killTimeoutMs =
    opts && typeof opts.killTimeoutMs === "number" ? opts.killTimeoutMs : 5000;
  const settleGraceMs =
    opts && typeof opts.settleGraceMs === "number" ? opts.settleGraceMs : 1000;
  const winTreeKillMs =
    opts && typeof opts.winTreeKillMs === "number" ? opts.winTreeKillMs : 2000;
  const taskkillTimeoutMs =
    opts && typeof opts.taskkillTimeoutMs === "number"
      ? opts.taskkillTimeoutMs
      : 1500;
  const platform = (opts && opts.platform) || process.platform;
  const runTaskkill =
    (opts && opts.runTaskkill) ||
    ((pid) => {
      try {
        const tk = spawn("taskkill", taskkillTreeArgs(pid), {
          stdio: "ignore",
          windowsHide: true,
        });
        const tkTimer = setTimeout(() => {
          try {
            tk.kill("SIGKILL");
          } catch (_) {}
        }, taskkillTimeoutMs);
        if (tkTimer.unref) tkTimer.unref();
        const done = () => clearTimeout(tkTimer);
        tk.once("exit", done);
        tk.once("error", done);
        if (typeof tk.unref === "function") tk.unref();
        return tk;
      } catch (_) {
        return null;
      }
    });

  return new Promise((resolve) => {
    let settled = false;
    let killTimer = null;
    let settleTimer = null;
    let winTimer = null;

    const cleanup = () => {
      if (killTimer) clearTimeout(killTimer);
      if (settleTimer) clearTimeout(settleTimer);
      if (winTimer) clearTimeout(winTimer);
      if (typeof proc.removeListener === "function") {
        proc.removeListener("exit", onExit);
        proc.removeListener("error", onError);
      }
    };
    const finish = (res) => {
      if (settled) return;
      settled = true;
      cleanup();
      resolve(res);
    };
    const onExit = (code, signal) =>
      finish({ code: code ?? null, signal: signal ?? null });
    const onError = () =>
      finish({
        code: proc.exitCode ?? null,
        signal: proc.signalCode ?? null,
        spawnError: true,
      });

    proc.once("exit", onExit);
    proc.once("error", onError);

    try {
      proc.kill("SIGTERM");
    } catch (_) {
      finish({
        code: proc.exitCode ?? null,
        signal: proc.signalCode ?? null,
        alreadyExited: true,
      });
      return;
    }

    if (platform === "win32" && proc.pid) {
      winTimer = setTimeout(() => {
        runTaskkill(proc.pid);
      }, winTreeKillMs);
    }

    killTimer = setTimeout(() => {
      try {
        proc.kill("SIGKILL");
      } catch (_) {}
      settleTimer = setTimeout(() => {
        finish({
          code: proc.exitCode ?? null,
          signal: proc.signalCode ?? "SIGKILL",
          timedOut: true,
        });
      }, settleGraceMs);
    }, killTimeoutMs);
  });
}

// The sandbox decision (SUID helper vs --no-sandbox) is made by launch.js,
// which runs before Electron's C++ initialization — the SUID check happens
// there, before any JS can run.

// Verify an IPC invoke/send originates from the live main window's top-level
// document on the same origin as the window's loaded URL (never an embedded
// iframe, preview frame, or cross-origin page).
function isTrustedIpcSender(event, mainWindow) {
  if (!event || !mainWindow) return false;
  if (typeof mainWindow.isDestroyed === "function" && mainWindow.isDestroyed()) {
    return false;
  }
  const wc = mainWindow.webContents;
  if (!wc || event.sender !== wc) return false;
  if (event.senderFrame) {
    if (wc.mainFrame && event.senderFrame !== wc.mainFrame) {
      return false;
    }
    const frameUrl = typeof event.senderFrame.url === "string" ? event.senderFrame.url : "";
    const winUrl = typeof wc.getURL === "function" ? wc.getURL() : "";
    if (frameUrl && winUrl) {
      try {
        if (new URL(frameUrl).origin !== new URL(winUrl).origin) {
          return false;
        }
      } catch (_) {
        return false;
      }
    }
  }
  return true;
}

// Narrow native directory picker handler (Wave 3.7 PR 3).
// Local-mode-only: refuses remote profiles and untrusted senders, and only
// allows selecting a single directory (`properties: ["openDirectory"]`).
function createChooseDirectoryHandler({ getMainWindow, getActiveProfile, showOpenDialog }) {
  return async (event) => {
    const win = typeof getMainWindow === "function" ? getMainWindow() : null;
    if (!isTrustedIpcSender(event, win)) {
      return null;
    }
    if (typeof getActiveProfile === "function" && getActiveProfile()) {
      return null;
    }
    if (typeof showOpenDialog !== "function") {
      return null;
    }
    const result = await showOpenDialog(win, {
      properties: ["openDirectory"],
    });
    if (!result || result.canceled || !Array.isArray(result.filePaths) || result.filePaths.length === 0) {
      return null;
    }
    const picked = result.filePaths[0];
    return typeof picked === "string" && picked.trim() !== "" ? picked : null;
  };
}

module.exports = {
  MODES,
  parseDeepLink,
  SAFE_ID_RE,
  modeHash,
  normalizeTrayStatus,
  trayTooltip,
  normalizeNotifyPayload,
  shouldShowDesktopNotification,
  bringWindowToFront,
  buildContextMenuTemplate,
  MAX_SPELLCHECK_SUGGESTIONS,
  normalizeSettings,
  resolveLegacyUserDataDir,
  ozoneSwitch,
  serverBinaryNames,
  taskkillTreeArgs,
  APP_USER_MODEL_ID,
  ICON_ICO_PATH,
  ICON_PNG_PATH,
  resolveAppIconPath,
  computeWindowBounds,
  SPLASH_BG,
  STARTUP_RETRY_URL,
  startupSplashHtml,
  startupSplashDataUrl,
  startupErrorHtml,
  startupErrorDataUrl,
  stopServerProcess,
  isTrustedIpcSender,
  createChooseDirectoryHandler,
};

// `electron .` loads this file as the app entry (require.main === module);
// a plain-Node `require("./main.js")` (the unit tests) must not start the app.
if (require.main === module || process.versions.electron) main();

function main() {
  const {
    app,
    BrowserWindow,
    dialog,
    session,
    ipcMain,
    safeStorage,
    Notification,
    Menu,
    Tray,
    nativeImage,
    screen,
  } = require("electron");

  // Ensure Electron reports our branded app name (never stock "Electron") and
  // bind Windows taskbar icon, Start Menu shortcut, and notifications to our
  // AppUserModelID so Windows 11 shows Hirdforge Workbench instead of Electron.
  if (typeof app.setName === "function") {
    app.setName("Hirdforge Workbench");
  }
  if (typeof app.getPath === "function" && typeof app.setPath === "function") {
    const legacyDir = resolveLegacyUserDataDir(app.getPath("appData"), process.argv);
    if (legacyDir) {
      app.setPath("userData", legacyDir);
    }
  }
  if (process.platform === "win32" && typeof app.setAppUserModelId === "function") {
    app.setAppUserModelId(APP_USER_MODEL_ID);
  }

  // Linux Wayland/X11 (launch.js normally passed this already; this covers
  // `electron .`). Best effort — Ozone initializes early, so launch.js and the
  // packaged /usr/bin launcher are the effective paths.
  const oz = ozoneSwitch(process.argv, process.env, process.platform);
  if (oz) app.commandLine.appendSwitch(oz[0], oz[1]);

  const recordFile = parseRecordFlag();
  if (recordFile) {
    // Headless record mode: software compositing only. The RADV GPU process
    // on this host stalls intermittently ("radv is not a conformant Vulkan
    // implementation") and a stalled GPU process wedges frame commits —
    // loadURL never finishes. The real app keeps GPU acceleration.
    const { app: appForGpu } = require("electron");
    appForGpu.disableHardwareAcceleration();
  }
  const events = [];
  const t0 = Date.now();
  function record(event, extra) {
    const e = { t: Date.now() - t0, event };
    if (extra) Object.assign(e, extra);
    events.push(e);
    process.stderr.write(
      `[workbench-desktop] ${event} ${JSON.stringify(extra ?? {})}\n`
    );
  }

  // --- --set-profile <name> <url> <token> (one-shot, before the lock) ------
  const setProfileArgs = parseSetProfile();
  if (setProfileArgs) {
    app.whenReady().then(async () => {
      try {
        await setProfile(setProfileArgs);
        record("profile_set", { name: setProfileArgs.name, url: setProfileArgs.url });
        app.exit(0);
      } catch (err) {
        record("profile_set_failed", {
          error: String(err && err.message ? err.message : err),
        });
        app.exit(1);
      }
    });
    return;
  }





  let mainWindow = null;
  let serverProc = null;
  let serverPid = null;
  let serverExited = false;
  let serverUrl = null;
  let serverLoaded = false;
  let pendingNav = null;
  let mode = "local";
  function hasLiveWindow() {
    return Boolean(mainWindow && !mainWindow.isDestroyed());
  }
  // 7.5: the thread a record leg seeded — the deep link the second instance
  // will carry (written to the .deeplink sidecar for the recorder).
  let recordSeededThread = null;
  let stopping = false;
  // True once any quit path (tray Quit, File>Quit, before-quit, a signal) has
  // begun: the window close handler then lets the window close instead of
  // hiding it to the tray.
  let isQuitting = false;
  let tray = null;
  let trayStatus = null; // the last normalized set-tray-status payload

  // --- Single instance -----------------------------------------------------
  if (!app.requestSingleInstanceLock()) {
    // The first instance owns the window; it focuses on second-instance.
    app.quit();
    return;
  }

  app.on("second-instance", (_e, argv) => {
    if (hasLiveWindow()) {
      if (mainWindow.isMinimized()) mainWindow.restore();
      mainWindow.show(); // it may be hidden in the tray
      mainWindow.focus();
    }
    record("second_instance", { focused: hasLiveWindow() });
    // 7.5: a deep link in the second launch's argv (the external-process
    // path) lands on the thread before the record-mode quit.
    const dl = (argv || []).map(parseDeepLink).find(Boolean) || null;
    if (dl) {
      record("deep_link", {
        source: "second-instance",
        ...dlFields(dl),
      });
      void landDeepLink(dl).then(() => {
        if (recordFile) app.quit();
      });
      return;
    }
    if (recordFile) setTimeout(() => app.quit(), 500);
  });

  // 7.5: the OS routes the scheme to the running app (Linux/macOS).
  app.on("open-url", (url) => {
    const dl = parseDeepLink(url);
    if (!dl) {
      process.stderr.write(
        `workbench-desktop: unhandled deep link: ${url}\n`
      );
      return;
    }
    record("deep_link", {
      source: "open-url",
      ...dlFields(dl),
    });
    void landDeepLink(dl);
  });

  function createMainWindow() {
    let workArea = null;
    try {
      if (!recordFile && screen && typeof screen.getPrimaryDisplay === "function") {
        workArea = screen.getPrimaryDisplay().workArea;
      }
    } catch (_) {}
    const bounds = computeWindowBounds(workArea, {
      recordMode: Boolean(recordFile),
    });
    mainWindow = new BrowserWindow({
      width: bounds.width,
      height: bounds.height,
      show: true,
      title: "Hirdforge Workbench",
      backgroundColor: SPLASH_BG,
      icon: ICON_PATH,
      autoHideMenuBar: process.platform === "win32",
      webPreferences: {
        preload: path.join(__dirname, "preload.js"),
        contextIsolation: true,
        nodeIntegration: false,
        sandbox: true,
        spellcheck: true,
      },
    });
    if (bounds.maximize) {
      mainWindow.maximize();
    }
    wireMainWindow();
    if (!recordFile && !tray) setupTray();
    return mainWindow;
  }

  let booting = false;
  let retryNavCleanup = null;
  function clearRetryNavListener() {
    if (retryNavCleanup) {
      retryNavCleanup();
      retryNavCleanup = null;
    }
  }
  async function bootApp() {
    if (booting || isQuitting) return;
    booting = true;
    clearRetryNavListener();
    try {
      serverExited = false;
      serverLoaded = false;
      const ap = activeProfile();
      if (ap) {
        // Remote mode: load the active profile's URL.
        mode = "remote";
        serverUrl = ap.url;
        record("remote_mode", { profile: ap.name, url: ap.url });
        installCertTrust(ap);
        const health = await waitForHealth(serverUrl, 30000, ap.ca);
        // Pin check/recording (7.3): the first connect records the server's
        // server_id + tls_fingerprint as the pin; a later mismatch refuses
        // loudly (never a silent re-pin).
        const pin = checkOrRecordPin(ap, health);
        record("health_ok", { server_id: health.server_id, pin });
        installWsAuth();
      } else {
        // Local mode: create, show, and finish loading the Forge-at-Night splash
        // BEFORE spawning workbench-server.exe so the splash paints immediately
        // instead of stalling on a blank window during initial server/AV I/O.
        mode = "local";
        if (!recordFile) {
          if (!hasLiveWindow()) createMainWindow();
          await mainWindow.loadURL(startupSplashDataUrl()).catch(() => {});
        }
        if (isQuitting || (mainWindow && mainWindow.isDestroyed())) return;
        const port = await pickFreePort();
        const dataDir = path.join(app.getPath("userData"), "server-data");
        const bin = findServerBinary();
        serverProc = spawn(bin, [], {
          env: {
            ...process.env,
            HIRDFORGE_WORKBENCH_HOST: "127.0.0.1",
            HIRDFORGE_WORKBENCH_PORT: String(port),
            HIRDFORGE_WORKBENCH_DATA_DIR: dataDir,
          },
          stdio: ["ignore", "pipe", "pipe"],
          windowsHide: true,
        });
        serverPid = serverProc.pid;
        serverUrl = `http://127.0.0.1:${port}`;
        record("server_spawned", { bin, port, data_dir: dataDir, pid: serverPid });
        serverProc.stdout.on("data", (d) =>
          process.stdout.write("[workbench-server] " + d)
        );
        serverProc.stderr.on("data", (d) =>
          process.stderr.write("[workbench-server] " + d)
        );
        serverProc.on("error", (err) => {
          serverExited = true;
          serverProc = null;
          process.stderr.write(
            `[workbench-desktop] spawned server failed to start: ${err}\n`
          );
        });
        serverProc.on("exit", (code, signal) => {
          serverExited = true;
          serverProc = null;
          if (!stopping) {
            process.stderr.write(
              `[workbench-desktop] spawned server exited unexpectedly (code=${code} signal=${signal})\n`
            );
          }
        });
        const health = await waitForHealth(serverUrl, 30000);
        record("health_ok", { server_id: health.server_id });
      }

      if (isQuitting || (mainWindow && mainWindow.isDestroyed())) return;
      if (!mainWindow) {
        createMainWindow();
      }

      record("loading_url", { url: serverUrl });
      clearRetryNavListener();
      await mainWindow.loadURL(serverUrl);
      if (isQuitting || !hasLiveWindow()) return;
      serverLoaded = true;
      if (!recordFile) {
        bringWindowToFront(mainWindow, process.platform);
      }
      record("window_loaded", { url: serverUrl, title: mainWindow.getTitle() });

      // 7.5: a deep link in argv (cold launch — the OS routed the scheme to
      // a fresh boot) lands once the window is up.
      const coldDeepLink =
        process.argv.slice(1).map(parseDeepLink).find(Boolean) || null;
      if (coldDeepLink) {
        record("deep_link", {
          source: "argv",
          ...dlFields(coldDeepLink),
        });
        await landDeepLink(coldDeepLink);
      }

      // Apply any tray mode switch, settings open, or deep link that arrived
      // while the startup splash screen was visible.
      if (pendingNav && hasLiveWindow()) {
        const nav = pendingNav;
        pendingNav = null;
        if (nav.kind === "mode") {
          await navigateMode(nav.mode);
        } else if (nav.kind === "deep_link") {
          await landDeepLink(nav.dl);
        } else if (nav.kind === "settings") {
          openSettingsView();
        }
      }

      if (recordFile) await recordLegs();
    } catch (err) {
      const errText = String(err && err.message ? err.message : err);
      record("fatal", { error: errText });
      if (isQuitting) return;
      // Loud in the window too: the operator must see why startup failed and
      // have one-click Retry / Copy error actions. Reuse createMainWindow()
      // so retrying after an early remote startup failure keeps preload.js,
      // window wiring, icon, and autoHideMenuBar intact.
      const w = hasLiveWindow() ? mainWindow : createMainWindow();
      clearRetryNavListener();
      const onRetryNav = (ev, url) => {
        if (url !== STARTUP_RETRY_URL) return;
        ev.preventDefault();
        clearRetryNavListener();
        void (async () => {
          await stopServer();
          await bootApp();
        })();
      };
      w.webContents.on("will-navigate", onRetryNav);
      retryNavCleanup = () => {
        if (!w.isDestroyed()) {
          w.webContents.removeListener("will-navigate", onRetryNav);
        }
      };
      await w.loadURL(startupErrorDataUrl(errText));
    } finally {
      booting = false;
    }
  }

  app.whenReady().then(async () => {
    // 7.5: register the deep-link scheme with the OS (a .desktop entry on
    // Linux) and build the native menu (the Workbench submenu names the
    // active profile; it is rebuilt after every profile mutation).
    const schemeOk = app.setAsDefaultProtocolClient(DEEP_LINK_SCHEME);
    record("scheme_registered", { scheme: DEEP_LINK_SCHEME, ok: schemeOk });
    buildMenu();
    await bootApp();
  });

  // --- Profile store (7.2) -------------------------------------------------
  // Profile = {name, url, token_ref, ca?}; the profile file is plain JSON in
  // the user-data dir (no secret in it). The token's home is token-home.js:
  // safeStorage (the OS keychain) when available, else RAM-only via the
  // WB_DESKTOP_TOKEN env (token_ref "env") — never plaintext-on-disk.

  function profilesPath() {
    return path.join(app.getPath("userData"), "profiles.json");
  }
  function readProfiles() {
    try {
      return JSON.parse(fs.readFileSync(profilesPath(), "utf8"));
    } catch (_) {
      return { active: null, profiles: [] };
    }
  }
  function writeProfiles(p) {
    fs.mkdirSync(path.dirname(profilesPath()), { recursive: true });
    fs.writeFileSync(profilesPath(), JSON.stringify(p, null, 2));
  }
  function activeProfile() {
    const p = readProfiles();
    if (!p.active) return null;
    return p.profiles.find((x) => x.name === p.active) || null;
  }
  let warnedNoKeychain = false;
  function activeToken() {
    const ap = activeProfile();
    const tok = tokenHome.readToken({
      safeStorage,
      userData: app.getPath("userData"),
      profile: ap,
      env: process.env,
    });
    // Loud, once: the RAM-only home means the token is not persisted.
    if (tok && ap && ap.token_ref === tokenHome.ENV_TOKEN_REF && !warnedNoKeychain) {
      warnedNoKeychain = true;
      process.stderr.write(
        "workbench-desktop: WARNING — no OS keychain (safeStorage unavailable); " +
          "the active profile's token is RAM-only (env " +
          tokenHome.ENV_TOKEN_VAR +
          ") for this session and is NOT persisted. On a keychain-bearing OS " +
          "it persists via safeStorage.\n"
      );
    }
    return tok;
  }
  async function setProfile({ name, url, token, ca }) {
    const { entry, persisted } = tokenHome.storeToken({
      safeStorage,
      userData: app.getPath("userData"),
      name,
      url,
      token,
      ca,
    });
    const p = readProfiles();
    p.profiles = p.profiles.filter((x) => x.name !== name);
    p.profiles.push(entry);
    p.active = name;
    writeProfiles(p);
    if (!persisted) {
      // Loud, not silent: no OS keychain means the token is not persisted.
      process.stderr.write(
        "workbench-desktop: WARNING — no OS keychain (safeStorage unavailable); " +
          "the token is NOT persisted. It is read from " +
          tokenHome.ENV_TOKEN_VAR +
          " at launch (RAM-only). On a keychain-bearing OS it persists via " +
          "safeStorage.\n"
      );
    }
  }

  // The token home, for the record: which home the active profile's token
  // lives in (safeStorage vs RAM-only env vs none in local mode).
  function tokenHomeLabel() {
    const ap = activeProfile();
    if (!ap) return "none (local mode)";
    if (ap.token_ref === tokenHome.ENV_TOKEN_REF) {
      return "env (RAM-only; no OS keychain — safeStorage unavailable)";
    }
    return "safeStorage (OS keychain)";
  }

  // --- The pin (7.3) -------------------------------------------------------
  // First connect records the server's server_id + tls_fingerprint as the
  // pin; a later connect whose /health no longer matches the pin is a loud
  // refusal (the pin is broken — never a silent re-pin). The pin is not a
  // secret (it is a fingerprint), so it lives in the profile file.
  function checkOrRecordPin(profile, health) {
    const p = readProfiles();
    const entry = p.profiles.find((x) => x.name === profile.name);
    if (!entry) throw new Error("profile not found: " + profile.name);
    const hasPin = !!(entry.server_id && entry.tls_fingerprint);
    if (hasPin) {
      if (
        entry.server_id !== health.server_id ||
        entry.tls_fingerprint !== health.tls_fingerprint
      ) {
        throw new Error(
          `fingerprint mismatch for profile "${profile.name}": the recorded pin ` +
            `(server_id ${entry.server_id}, fingerprint ${entry.tls_fingerprint}) does not ` +
            `match the server's /health (server_id ${health.server_id}, fingerprint ` +
            `${health.tls_fingerprint}). The pin is broken — refusing to connect ` +
            `(never a silent re-pin). Delete the profile and reconnect to re-pin.`
        );
      }
      return "matched";
    }
    // First connect: record the pin.
    entry.server_id = health.server_id;
    entry.tls_fingerprint = health.tls_fingerprint;
    writeProfiles(p);
    return "recorded";
  }

  // --- Profile CRUD (7.3) --------------------------------------------------
  // The settings screen talks to these via the bridge. The token is never
  // returned to the renderer — only the token_ref and the pin.
  function publicProfile(entry, activeName) {
    return {
      name: entry.name,
      url: entry.url,
      token_ref: entry.token_ref,
      server_id: entry.server_id || null,
      tls_fingerprint: entry.tls_fingerprint || null,
      active: entry.name === activeName,
    };
  }
  function listProfiles() {
    const p = readProfiles();
    return {
      active: p.active,
      profiles: p.profiles.map((e) => publicProfile(e, p.active)),
    };
  }
  function createProfile({ name, url, token, ca }) {
    if (!name || !url || !token)
      throw new Error("name, url, and token are required");
    const p = readProfiles();
    if (p.profiles.some((x) => x.name === name))
      throw new Error("profile already exists: " + name);
    const { entry, persisted } = tokenHome.storeToken({
      safeStorage,
      userData: app.getPath("userData"),
      name,
      url,
      token,
      ca,
    });
    p.profiles.push(entry);
    writeProfiles(p);
    if (!persisted) {
      process.stderr.write(
        "workbench-desktop: WARNING — no OS keychain (safeStorage unavailable); " +
          `the token for "${name}" is NOT persisted. It is read from ` +
          tokenHome.ENV_TOKEN_VAR +         " at launch (RAM-only).\n"
      );
    }
    buildMenu(); // 7.5: the Workbench submenu reflects the store
    return publicProfile(entry, p.active);
  }
  function editProfile({ name, newName, url, token, ca }) {
    const p = readProfiles();
    const entry = p.profiles.find((x) => x.name === name);
    if (!entry) throw new Error("profile not found: " + name);
    if (newName && newName !== name) {
      if (p.profiles.some((x) => x.name === newName))
        throw new Error("profile already exists: " + newName);
      if (p.active === name) p.active = newName;
      entry.name = newName;
    }
    if (url) entry.url = url;
    if (ca !== undefined) entry.ca = ca;
    if (token) {
      // Re-store the token (a new token_ref); remove the old blob.
      tokenHome.deleteToken({
        userData: app.getPath("userData"),
        profile: entry,
      });
      const { entry: newEntry, persisted } = tokenHome.storeToken({
        safeStorage,
        userData: app.getPath("userData"),
        name: entry.name,
        url: entry.url,
        token,
        ca: entry.ca,
      });
      entry.token_ref = newEntry.token_ref;
      if (!persisted) {
        process.stderr.write(
          "workbench-desktop: WARNING — no OS keychain (safeStorage unavailable); " +
            `the token for "${entry.name}" is NOT persisted.\n`
        );
      }
    }
    writeProfiles(p);
    buildMenu(); // 7.5: the Workbench submenu reflects the store
    return publicProfile(entry, p.active);
  }
  function deleteProfile(name) {
    const p = readProfiles();
    const entry = p.profiles.find((x) => x.name === name);
    if (!entry) throw new Error("profile not found: " + name);
    tokenHome.deleteToken({
      userData: app.getPath("userData"),
      profile: entry,
    });
    p.profiles = p.profiles.filter((x) => x.name !== name);
    if (p.active === name) p.active = null;
    writeProfiles(p);
    buildMenu(); // 7.5: the Workbench submenu reflects the store
    return true;
  }
  function setActiveProfile(name) {
    const p = readProfiles();
    if (!p.profiles.some((x) => x.name === name))
      throw new Error("profile not found: " + name);
    p.active = name;
    writeProfiles(p);
    buildMenu(); // 7.5: the Workbench submenu reflects the store
    return true;
  }

  // --- IPC: the token hand-off (7.2) + the profile store (7.3) ------------
  // The renderer asks for the active profile's token; it sends it as the
  // Authorization header on /api/ REST calls. Null in local mode. The profile
  // CRUD is the settings screen's surface (the token is never returned).
  ipcMain.handle("desktop:get-token", () => activeToken());
  ipcMain.handle("desktop:list-profiles", () => listProfiles());
  ipcMain.handle("desktop:create-profile", (_e, args) => createProfile(args));
  ipcMain.handle("desktop:edit-profile", (_e, args) => editProfile(args));
  ipcMain.handle("desktop:delete-profile", (_e, name) => deleteProfile(name));
  ipcMain.handle(
    "desktop:set-active-profile",
    (_e, name) => setActiveProfile(name)
  );

  // --- Open folder (Task 9.7) ------------------------------------------------
  // The git panel's "open folder" acts on the worktree path on THIS machine,
  // so it is local-mode-only: a remote server's paths are meaningless here
  // (and opening a same-named local directory would be a lie). Answers "" on
  // success or the OS error string — the renderer surfaces it loud.
  ipcMain.handle("desktop:open-path", async (_e, target) => {
    if (typeof target !== "string" || target === "") return "open-path needs a path";
    if (activeProfile()) {
      return "this window is connected to a remote server — the worktree lives there, not on this machine";
    }
    const { shell } = require("electron");
    try {
      return (await shell.openPath(target)) || "";
    } catch (err) {
      return String((err && err.message) || err);
    }
  });

  // --- Choose local directory (Wave 3.7 PR 3) --------------------------------
  // Narrow native folder picker for "Add project" in local desktop mode only.
  // Verifies trusted sender (main window + main frame + matching origin),
  // refuses remote profiles, and opens a directory-only dialog.
  ipcMain.handle(
    "desktop:chooseDirectory",
    createChooseDirectoryHandler({
      getMainWindow: () => mainWindow,
      getActiveProfile: () => activeProfile(),
      showOpenDialog: (win, opts) => dialog.showOpenDialog(win, opts),
    })
  );

  // --- Native notifications (7.4) ------------------------------------------
  // The web build calls the bridge on a held_step frame and on
  // session_stopped (finished/error); the main process raises the OS
  // notification (the renderer cannot) and the click focuses the window on
  // the thread. Every attempt lands in the acceptance record. When the OS
  // has no Notifications service (isSupported() false), that is LOUD in the
  // record and stderr — never a silent skip.
  function showWindow() {
    if (!hasLiveWindow()) return false;
    if (mainWindow.isMinimized()) mainWindow.restore();
    mainWindow.show();
    mainWindow.focus();
    return mainWindow.isFocused();
  }
  async function onNotifyClicked(threadId) {
    const focused = showWindow();
    // 7.5: the click lands on the thread (the deep-link navigation).
    // landDeepLink runs executeJavaScript; a destroyed/crashed renderer
    // rejects — report it loudly instead of an unhandled rejection.
    let landed = true;
    if (threadId) {
      try {
        await landDeepLink({ kind: "thread", threadId, projectId: null });
      } catch (err) {
        landed = false;
        process.stderr.write(
          `workbench-desktop: notification click could not open thread ${threadId}: ${err}\n`
        );
      }
    }
    record("notify_click", { thread: threadId, focused, landed });
  }
  function showNotification({ kind, threadId, title, detail }) {
    const name = title || threadId || "a thread";
    const headline =
      kind === "held_step"
        ? `Held step — ${name}`
        : kind === "needs_you"
          ? `Needs you — ${name}`
          : `Session ${kind} — ${name}`;
    const body =
      detail ||
      (kind === "held_step" ? "an effect is waiting for your decision" : "");
    const focused = hasLiveWindow() && mainWindow.isFocused();
    const recordMode = Boolean(recordFile);
    // Check focus / recordMode BEFORE calling Notification.isSupported(): on
    // Windows, Notification.isSupported() initializes Chromium's Win32 toast
    // bridge, which can read stock electron.exe PE metadata and create a
    // stray Start Menu\Programs\Electron.lnk shortcut even when foreground
    // toasts are suppressed.
    if (focused && !recordMode) {
      return false;
    }
    const supported = Notification.isSupported();
    if (!supported) {
      process.stderr.write(
        `workbench-desktop: NOTIFICATION NOT SHOWN — "${headline}": the OS ` +
          "has no Notifications service (Notification.isSupported() is " +
          "false); the event is recorded, the popup cannot render here\n"
      );
      return false;
    }
    if (
      !shouldShowDesktopNotification({
        supported,
        focused,
        recordMode,
      })
    ) {
      return false;
    }
    const n = new Notification({ title: headline, body, icon: ICON_PATH });
    n.on("click", () => {
      void onNotifyClicked(threadId);
    });
    n.on("failed", (_e, msg) =>
      process.stderr.write(`workbench-desktop: notification failed: ${msg}\n`)
    );
    n.show();
    return true;
  }
  ipcMain.on("desktop:notify", (e, payload) => {
    if (
      !mainWindow ||
      mainWindow.isDestroyed() ||
      e.sender !== mainWindow.webContents
    ) {
      process.stderr.write(
        "workbench-desktop: desktop:notify ignored — not from the main window\n"
      );
      return;
    }
    const clean = normalizeNotifyPayload(payload);
    if (!clean) {
      process.stderr.write(
        "workbench-desktop: desktop:notify rejected — payload is not " +
          `{kind: ${NOTIFY_KINDS.join("|")}, threadId: safe id or empty, ...}\n`
      );
      record("notify", { kind: null, thread: null, shown: false, rejected: true });
      return;
    }
    const shown = showNotification(clean);
    record("notify", {
      kind: clean.kind,
      thread: clean.title || clean.threadId || null,
      shown,
    });
  });

  // --- Settings (settings.json in userData) ----------------------------------
  function settingsPath() {
    return path.join(app.getPath("userData"), "settings.json");
  }
  function readSettings() {
    try {
      return normalizeSettings(JSON.parse(fs.readFileSync(settingsPath(), "utf8")));
    } catch (err) {
      if (!(err && err.code === "ENOENT")) {
        process.stderr.write(
          `workbench-desktop: settings.json unreadable (${err}); using defaults\n`
        );
      }
      return normalizeSettings(null);
    }
  }
  function writeSettings(next) {
    try {
      fs.mkdirSync(path.dirname(settingsPath()), { recursive: true });
      fs.writeFileSync(settingsPath(), JSON.stringify(next, null, 2));
      return true;
    } catch (err) {
      process.stderr.write(
        `workbench-desktop: could not persist settings.json: ${err}\n`
      );
      return false;
    }
  }
  let settings = null; // loaded lazily (userData is only valid after ready)
  function getSettings() {
    if (!settings) settings = readSettings();
    return settings;
  }

  // --- Tray + minimize-to-tray (Linux desktop) ---------------------------------
  // The tray icon is cool phosphor by default and warm ember while something
  // is waiting on the operator (web build -> setTrayStatus IPC). Closing the
  // window hides it to the tray only when the operator opted in AND a tray
  // actually exists; every quit path sets isQuitting first so the window
  // closes and will-quit stops the spawned server (no orphan).
  function wireMainWindow() {
    mainWindow.on("close", (e) => {
      if (isQuitting || recordFile) return;
      if (!getSettings().minimizeToTray) return;
      if (!tray) {
        process.stderr.write(
          "workbench-desktop: minimize-to-tray is on but there is no tray " +
            "icon; closing the window quits instead\n"
        );
        return;
      }
      e.preventDefault();
      mainWindow.hide();
      record("window_hidden_to_tray");
    });
    mainWindow.on("show", refreshTrayMenu);
    mainWindow.on("hide", refreshTrayMenu);
    mainWindow.on("closed", () => {
      clearRetryNavListener();
      mainWindow = null;
      serverLoaded = false;
    });

    // Right-click context menu. Electron shows nothing without this handler
    // (the web CopyMenu used to hijack <textarea> context menus; since PR #191
    // stopped that, right clicks did nothing at all).
    mainWindow.webContents.on("context-menu", (_ev, params) => {
      const template = buildContextMenuTemplate(params, {
        replaceMisspelling: (word) => {
          mainWindow.webContents.replaceMisspelling(word);
        },
        addWordToSpellCheckerDictionary: (word) => {
          mainWindow.webContents.session.addWordToSpellCheckerDictionary(word);
        },
      });
      if (template.length > 0) {
        Menu.buildFromTemplate(template).popup({ window: mainWindow });
      }
    });
  }

  function quitApp() {
    isQuitting = true;
    app.quit();
  }

  function navigateMode(m) {
    const hash = modeHash(m);
    if (!hash) {
      record("mode_switch", { mode: String(m).slice(0, 20), ok: false, why: "not an allowed mode" });
      return Promise.resolve(false);
    }
    showWindow();
    if (!hasLiveWindow()) return Promise.resolve(false);
    if (!serverLoaded) {
      pendingNav = { kind: "mode", mode: m };
      return Promise.resolve(true);
    }
    return mainWindow.webContents
      .executeJavaScript("location.hash = " + JSON.stringify(hash))
      .then(
        () => {
          record("mode_switch", { mode: m, ok: true });
          return true;
        },
        (err) => {
          record("mode_switch", { mode: m, ok: false, why: String(err) });
          return false;
        }
      );
  }

  function trayImage(warm) {
    const img = nativeImage.createFromPath(warm ? TRAY_WARM_PATH : TRAY_COOL_PATH);
    if (img.isEmpty()) {
      throw new Error("tray icon missing or unreadable: " + (warm ? TRAY_WARM_PATH : TRAY_COOL_PATH));
    }
    return img;
  }

  function refreshTrayMenu() {
    if (!tray) return;
    const visible = hasLiveWindow() && mainWindow.isVisible();
    tray.setContextMenu(
      Menu.buildFromTemplate([
        {
          label: visible ? "Hide Window" : "Show Window",
          click: () => {
            if (hasLiveWindow() && mainWindow.isVisible()) mainWindow.hide();
            else showWindow();
          },
        },
        {
          label: "Switch Mode",
          submenu: MODES.map((m) => ({
            label: MODE_LABELS[m],
            click: () => void navigateMode(m),
          })),
        },
        { type: "separator" },
        { label: trayTooltip(trayStatus), enabled: false },
        { type: "separator" },
        {
          label: "Minimize to Tray",
          type: "checkbox",
          checked: getSettings().minimizeToTray,
          click: (item) => {
            settings = { ...getSettings(), minimizeToTray: !!item.checked };
            writeSettings(settings);
            record("settings", { minimizeToTray: settings.minimizeToTray });
            refreshTrayMenu();
          },
        },
        { type: "separator" },
        { label: "Quit", click: quitApp },
      ])
    );
  }

  function applyTrayStatus(status) {
    trayStatus = status;
    if (!tray) return;
    try {
      tray.setImage(trayImage(!!(status && status.warm)));
      tray.setToolTip(trayTooltip(status));
      refreshTrayMenu();
    } catch (err) {
      process.stderr.write(`workbench-desktop: tray update failed: ${err}\n`);
    }
  }

  function setupTray() {
    // Headless CI / desktops without a tray host: Tray creation can throw or
    // the icon can be missing. Loud on stderr, never a crash.
    try {
      tray = new Tray(trayImage(false));
      tray.setToolTip(APP_TITLE);
      tray.on("click", () => {
        showWindow();
      });
      refreshTrayMenu();
      record("tray_ready");
    } catch (err) {
      tray = null;
      process.stderr.write(
        `workbench-desktop: TRAY UNAVAILABLE — ${err}; running without a ` +
          "system tray (minimize-to-tray is disabled)\n"
      );
    }
  }

  // The web build reports "what is waiting on the operator" here. Only the
  // main window may drive the tray, and the payload is validated + bounded.
  ipcMain.on("desktop:set-tray-status", (e, payload) => {
    if (!hasLiveWindow() || e.sender !== mainWindow.webContents) {
      process.stderr.write(
        "workbench-desktop: desktop:set-tray-status ignored — not from the main window\n"
      );
      return;
    }
    const clean = normalizeTrayStatus(payload);
    if (!clean) {
      process.stderr.write(
        "workbench-desktop: desktop:set-tray-status rejected — payload is not an object\n"
      );
      return;
    }
    applyTrayStatus(clean);
    record("tray_status", {
      needsYouCount: clean.needsYouCount,
      mood: clean.mood,
      warm: clean.warm,
    });
  });

  // --- TLS trust (7.2) -----------------------------------------------------
  // The remote server's cert is verified against the profile's CA (the
  // operator's LAN/Tailscale-style CA, or the test fixture CA). Scoped to
  // the profile's hostname; every other hostname uses Chromium's default
  // result (never a blanket accept).
  //
  // The callback MUST be an integer (0 accept / -2 reject / -3 use Chromium).
  // Passing `request.verificationResult` (a string like "CERT_AUTHORITY_INVALID")
  // is undefined behaviour in BoringSSL's verify slot: Chromium waits for a
  // result that never arrives, loadURL never settles, and the main process
  // event loop sits on that wait. That is the HTTPS-only hang (HTTP has no
  // verify proc). Always call callback, even on throw.
  function installCertTrust(profile) {
    if (!profile.ca) return; // no CA recorded: default verification stands
    const caCert = new crypto.X509Certificate(profile.ca);
    const host = new URL(profile.url).hostname;
    function trustLeaf(data) {
      const leaf = new crypto.X509Certificate(data);
      return leaf.verify(caCert.publicKey) === true;
    }
    session.defaultSession.setCertificateVerifyProc((request, callback) => {
      let code = -3;
      try {
        if (request.hostname === host) {
          const ok = trustLeaf(request.certificate.data);
          if (!ok) {
            process.stderr.write(
              `workbench-desktop: TLS verification failed for ${host} (cert does not verify against the profile's CA); refusing to connect\n`
            );
          }
          code = ok ? 0 : -2;
        }
      } catch (err) {
        process.stderr.write(
          `workbench-desktop: TLS verification threw for ${request && request.hostname}: ${err}\n`
        );
        code = -2;
      }
      callback(code);
    });
    // Navigations (loadURL) also fire certificate-error. Without preventDefault
    // Chromium can sit on the interstitial instead of failing the promise —
    // another HTTPS-only stall. Same CA check as the verify proc.
    app.on("certificate-error", (event, _wc, url, _error, certificate, cb) => {
      try {
        if (new URL(url).hostname === host && trustLeaf(certificate.data)) {
          event.preventDefault();
          cb(true);
          return;
        }
      } catch (_) {}
      cb(false);
    });
  }

  // --- Bearer injection (7.2) ---------------------------------------------
  // The shell is the authority on the active profile's token. It injects the
  // Authorization header on the WS upgrade to the profile's host (a browser
  // WebSocket cannot carry custom headers, so the shell adds it there).
  // Scoped to wss/ws on the profile's host:port so the token never leaves for
  // another origin. REST goes through the web build's api.ts (getToken IPC —
  // the ratified contract); record-mode fetches use the same getToken path.
  // Remote mode only (the local same-origin /api/ needs no token — D11
  // loopback).
  function installWsAuth() {
    const token = activeToken();
    if (!token) return;
    const ap = activeProfile();
    if (!ap) return;
    const host = new URL(ap.url).host;
    // Intercept ONLY the WebSocket upgrade. A browser WebSocket cannot set
    // Authorization; REST goes through api.ts (getToken IPC) instead.
    //
    // A filter-less onBeforeSendHeaders runs on every navigation, including
    // loadURL of `/`. Chromium's network service then waits on the UI thread
    // for this JS callback while main is blocked inside loadURL /
    // executeJavaScript — HTTPS-only deadlock (HTTP local mode never installs
    // this hook). Restricting the filter to wss/ws keeps loadURL and REST
    // fetch off that path.
    session.defaultSession.webRequest.onBeforeSendHeaders(
      { urls: [`wss://${host}/*`, `ws://${host}/*`] },
      (details, callback) => {
        const headers = { ...details.requestHeaders };
        headers["Authorization"] = "Bearer " + token;
        callback({ requestHeaders: headers });
      }
    );
  }

  // --- Deep links (7.5) ----------------------------------------------------
  // Drive the web build to a thread via its #thread/<id> hash route (the
  // route the web build exposes for the shell), then wait for the DOM to
  // show the thread selected — the hash is the contract, the DOM is the
  // ground truth for "landed".
  // The recorded fields of a deep link (thread links keep their original
  // {thread, project} shape; mode links record {mode}).
  function dlFields(dl) {
    return dl.kind === "mode"
      ? { mode: dl.mode }
      : { thread: dl.threadId, project: dl.projectId };
  }
  async function landDeepLink(dl) {
    if (!hasLiveWindow()) {
      record("deep_link_landed", { ok: false, why: "no window" });
      return;
    }
    if (!serverLoaded) {
      pendingNav = { kind: "deep_link", dl };
      return;
    }
    if (dl.kind === "mode") {
      const ok = await navigateMode(dl.mode);
      record("deep_link_landed", { mode: dl.mode, ok });
      return;
    }
    const hash =
      "#thread/" +
      encodeURIComponent(dl.threadId) +
      (dl.projectId
        ? "?project=" + encodeURIComponent(dl.projectId)
        : "");
    try {
      await mainWindow.webContents.executeJavaScript(
        "location.hash = " + JSON.stringify(hash)
      );
    } catch (err) {
      record("deep_link_landed", { ok: false, why: String(err) });
      return;
    }
    const dom = await mainWindow.webContents.executeJavaScript(
      `(async () => {
        const sel = '[data-thread-row="' + ${JSON.stringify(dl.threadId)} + '"].selected';
        const deadline = Date.now() + 10000;
        for (;;) {
          if (document.querySelector(sel)) return { selected: true };
          if (Date.now() > deadline) return { selected: false, hash: location.hash };
          await new Promise((r) => setTimeout(r, 100));
        }
      })()`
    );
    record("deep_link_landed", { thread: dl.threadId, ...dom });
  }

  // --- The native menu (7.5) ----------------------------------------------
  // Standard, not bespoke: File (Quit), Edit (the standard items), View
  // (reload / devtools / zoom), and a Workbench submenu (the active profile,
  // open settings). Rebuilt after every profile mutation so the submenu
  // reflects the store.
  function buildMenu() {
    const ap = activeProfile();
    const template = [
      { label: "File", submenu: [{ role: "quit" }] },
      {
        label: "Edit",
        submenu: [
          { role: "undo" },
          { role: "redo" },
          { type: "separator" },
          { role: "cut" },
          { role: "copy" },
          { role: "paste" },
          { role: "selectAll" },
        ],
      },
      {
        label: "View",
        submenu: [
          { role: "reload" },
          { role: "forceReload" },
          { role: "toggleDevTools" },
          { type: "separator" },
          { role: "resetZoom" },
          { role: "zoomIn" },
          { role: "zoomOut" },
        ],
      },
      {
        label: "Workbench",
        submenu: [
          {
            label: "Profile: " + (ap ? ap.name : "(local mode)"),
            enabled: false,
          },
          { type: "separator" },
          { label: "Open settings", click: () => openSettingsView() },
        ],
      },
    ];
    Menu.setApplicationMenu(Menu.buildFromTemplate(template));
  }
  function openSettingsView() {
    if (!hasLiveWindow()) return;
    if (!serverLoaded) {
      pendingNav = { kind: "settings" };
      return;
    }
    void mainWindow.webContents.executeJavaScript(
      "location.hash = '#settings'"
    );
  }

  // --- Record mode: the acceptance legs -----------------------------------
  async function recordLegs() {
    // The bridge: the preload exposes window.workbenchDesktop.
    const bridge = await mainWindow.webContents.executeJavaScript(
      "window.workbenchDesktop ? { version: window.workbenchDesktop.version, mode: window.workbenchDesktop.mode } : null"
    );
    if (!bridge) throw new Error("the preload bridge is absent in the renderer");
    record("bridge_present", bridge);

    if (mode === "remote") {
      await recordRemoteLegs();
    } else {
      await recordLocalLegs();
    }
    if (process.env.WB_RECORD_PROFILE_OPS === "1") {
      await recordProfileOps();
    }
    if (process.env.WB_RECORD_PIN_OPS === "1") {
      await recordPinOps();
    }
    await recordMenuLeg();

    // 7.5: the deep link the second instance will carry (the seeded thread,
    // if a leg seeded one). The recorder reads this and hands the URL to the
    // second launch (the external-process deep-link path).
    if (recordSeededThread) {
      fs.writeFileSync(
        recordFile + ".deeplink",
        DEEP_LINK_SCHEME + "://thread/" + recordSeededThread
      );
    }

    // Ready: the recorder launches the second instance now.
    fs.writeFileSync(recordFile + ".ready", String(Date.now()));
    record("ready");
    // Safety: if the second instance never arrives, do not sit forever.
    setTimeout(() => app.quit(), 60000);
  }

  // Menu leg (7.5): the application menu exists with the standard shape, the
  // Workbench submenu names the active profile, and "Open settings" drives
  // the web build to the settings route (the real menu path, not a parallel
  // one).
  async function recordMenuLeg() {
    const menu = Menu.getApplicationMenu();
    if (!menu) throw new Error("no application menu was built");
    const structure = menu.items.map((it) => ({
      label: it.label,
      items: it.submenu ? it.submenu.items.map((s) => s.label) : null,
    }));
    record("menu", { structure });
    const wb = menu.items.find((it) => it.label === "Workbench");
    const openSettings =
      wb && wb.submenu
        ? wb.submenu.items.find((it) => it.label === "Open settings")
        : null;
    if (!openSettings)
      throw new Error("the Workbench submenu has no 'Open settings' item");
    openSettings.click({});
    const dom = await mainWindow.webContents.executeJavaScript(
      `(async () => {
        const deadline = Date.now() + 10000;
        for (;;) {
          if (document.querySelector('[data-settings-view]')) return { settings: true };
          if (Date.now() > deadline) return { settings: false, hash: location.hash };
          await new Promise((r) => setTimeout(r, 100));
        }
      })()`
    );
    record("menu_settings_opened", dom);
    if (!dom.settings)
      throw new Error(
        "the 'Open settings' menu item did not open the settings view"
      );
  }

  // Profile-ops leg (7.3): the settings screen's exact surface — the CRUD
  // calls run through the real window.workbenchDesktop bridge from the page,
  // so the record proves the bridge surface itself (what the settings screen
  // uses), not a parallel CLI path. The token appears in no renderer-visible
  // result, and in no renderer storage (checked here, asserted in the record).
  async function recordProfileOps() {
    const aUrl = process.env.WB_RECORD_URL_A;
    // The CA PEM crosses env base64-encoded (PEM has newlines; env values
    // should stay single-line-safe across platforms).
    const aCa = process.env.WB_RECORD_CA_A_B64
      ? Buffer.from(process.env.WB_RECORD_CA_A_B64, "base64").toString("utf8")
      : undefined;
    const aTok = process.env[tokenHome.ENV_TOKEN_VAR];
    if (!aUrl || !aTok)
      throw new Error("profile-ops leg: WB_RECORD_URL_A/" + tokenHome.ENV_TOKEN_VAR + " missing");
    const args = { name: "walk-profile", url: aUrl, token: aTok, ca: aCa || undefined };
    const res = await mainWindow.webContents.executeJavaScript(
      `(async () => {
        const b = window.workbenchDesktop;
        if (!b || !b.createProfile) throw new Error("the bridge profile surface is absent");
        const A = ${JSON.stringify(args)};
        const out = {};
        out.created = await b.createProfile({ name: A.name, url: A.url, token: A.token, ...(A.ca ? { ca: A.ca } : {}) });
        out.listed = await b.listProfiles();
        await b.editProfile({ name: A.name, newName: "walk-profile-renamed" });
        out.renamed = (await b.listProfiles()).profiles.map((p) => p.name);
        await b.setActiveProfile("walk-profile-renamed");
        const act = await b.listProfiles();
        out.activated = { active: act.active, flags: act.profiles.map((p) => p.active) };
        await b.deleteProfile("walk-profile-renamed");
        const del = await b.listProfiles();
        out.deleted = { count: del.profiles.length, active: del.active };
        await b.createProfile({ name: "walk-profile", url: A.url, token: A.token, ...(A.ca ? { ca: A.ca } : {}) });
        await b.setActiveProfile("walk-profile");
        const rec = await b.listProfiles();
        out.recreated = { names: rec.profiles.map((p) => p.name), active: rec.active, pins: rec.profiles.map((p) => [p.server_id, p.tls_fingerprint]) };
        const ls = [];
        for (let i = 0; i < localStorage.length; i++) ls.push(localStorage.key(i) + "=" + localStorage.getItem(localStorage.key(i)));
        out.token_absent = !(JSON.stringify(out) + ls.join("|")).includes(A.token);
        return out;
      })()`
    );
    record("profile_ops", {
      created: res.created,
      created_has_token_field: "token" in (res.created || {}),
      created_token_ref_present: !!(res.created && res.created.token_ref),
      listed_count: (res.listed && res.listed.profiles.length) || 0,
      renamed: res.renamed,
      activated: res.activated,
      deleted: res.deleted,
      recreated: res.recreated,
      token_absent_from_renderer: res.token_absent,
    });
    if (!res.token_absent)
      throw new Error("the profile-ops leg found the token in a renderer result or storage");
  }

  // Pin-ops leg (7.3): the pin lifecycle against two live servers, run
  // IN-PROCESS (the same functions the connect path uses — no extra Electron
  // boots; the headless environment wedges repeated Chromium startups and
  // the record app is already booted). First connect records the pin, a
  // second matches it, and pointing the pinned profile at a different
  // server (different server_id + fingerprint) must refuse loudly.
  async function recordPinOps() {
    const dec = (k) =>
      process.env[k] ? Buffer.from(process.env[k], "base64").toString("utf8") : undefined;
    const urlA = process.env.WB_RECORD_URL_A;
    const urlB = process.env.WB_RECORD_URL_B;
    const caA = dec("WB_RECORD_CA_A_B64");
    const caB = dec("WB_RECORD_CA_B_B64");
    if (!urlA || !urlB) throw new Error("pin-ops leg: WB_RECORD_URL_A/B missing");
    const out = {};
    const ap = activeProfile();
    if (!ap) throw new Error("pin-ops leg: no active profile (the profile-ops leg runs first)");
    const hA = await waitForHealth(urlA, 30000, caA);
    out.pin_first = checkOrRecordPin(ap, hA); // "recorded"
    const hA2 = await waitForHealth(urlA, 30000, caA);
    out.pin_second = checkOrRecordPin(activeProfile(), hA2); // "matched"
    const stored = readProfiles().profiles.find((x) => x.name === ap.name);
    out.stored = {
      server_id: stored.server_id,
      tls_fingerprint: stored.tls_fingerprint,
      matches_health:
        stored.server_id === hA.server_id && stored.tls_fingerprint === hA.tls_fingerprint,
    };
    // Point the pinned profile at server B (a different server_id + cert).
    editProfile({ name: ap.name, url: urlB, ca: caB });
    let refusal;
    try {
      const hB = await waitForHealth(urlB, 30000, caB);
      const pin = checkOrRecordPin(activeProfile(), hB);
      refusal = { threw: false, pin };
    } catch (err) {
      refusal = {
        threw: true,
        error: String(err && err.message ? err.message : err),
      };
    }
    out.refusal = refusal;
    record("pin_ops", out);
    if (!refusal.threw || !/fingerprint mismatch/i.test(refusal.error))
      throw new Error(
        "the connect to the other server must refuse loudly with a fingerprint mismatch"
      );
    if (out.pin_first !== "recorded" || out.pin_second !== "matched" || !out.stored.matches_health)
      throw new Error("the pin lifecycle (recorded → matched) failed");
  }

  // Local-mode legs (7.1): API responds; a seeded project + thread are
  // visible in the DOM.
  async function recordLocalLegs() {
    const api = await mainWindow.webContents.executeJavaScript(
      'fetch("/api/v1/projects").then((r) => r.json().then((j) => ({ status: r.status, projects: Array.isArray(j) ? j.length : null })))'
    );
    record("api_responded", api);

    const repo = process.env.WB_RECORD_REPO;
    if (repo) {
      const proj = await mainWindow.webContents.executeJavaScript(
        `fetch("/api/v1/projects", { method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify({ path: ${JSON.stringify(repo)} }) }).then((r) => r.json())`
      );
      const th = await mainWindow.webContents.executeJavaScript(
        `fetch("/api/v1/projects/${proj.id}/threads", { method: "POST", headers: { "content-type": "application/json" }, body: JSON.stringify({ title: "record" }) }).then((r) => r.json())`
      );
      record("seeded", { project: proj.id, thread: th.id });
      recordSeededThread = th.id;
      await mainWindow.loadURL(serverUrl);
      const dom = await mainWindow.webContents.executeJavaScript(
        `(async () => {
          const deadline = Date.now() + 15000;
          for (;;) {
            const project = !!document.querySelector('[data-project-row="${proj.id}"]');
            const thread = !!document.querySelector('[data-thread-row="${th.id}"]');
            if (project && thread) return { project, thread };
            if (Date.now() > deadline) return { project, thread };
            await new Promise((r) => setTimeout(r, 100));
          }
        })()`
      );
      record("dom_visible", dom);
      if (!dom.project || !dom.thread) {
        throw new Error("the seeded project/thread is not visible in the DOM");
      }
    }
  }

  // Remote-mode legs (7.2): the web build authenticates (an unauthenticated
  // /api/ would be 401 — the record shows an authenticated 200), and a
  // session runs to completion with a held step approved. The token must
  // appear in no web-build storage, no log line, no URL (the recorder runs
  // the planted-sentinel scan against the captured state).
  async function recordRemoteLegs() {
    // The web build's REST call carries the token (bridge-gated). An
    // unauthenticated request would be 401; an authenticated one is 200.
    // Token comes from the bridge (IPC), not from the WS-only webRequest hook.
    const api = await mainWindow.webContents.executeJavaScript(
      `(async () => {
        const t = window.workbenchDesktop && window.workbenchDesktop.getToken
          ? await window.workbenchDesktop.getToken() : null;
        const headers = t ? { Authorization: "Bearer " + t } : {};
        const r = await fetch("/api/v1/projects", { headers });
        const j = await r.json();
        return { status: r.status, projects: Array.isArray(j) ? j.length : null };
      })()`
    );
    record("api_responded", api);
    if (api.status !== 200) {
      throw new Error(
        `the web build's authenticated /api/ call must be 200, got ${api.status}`
      );
    }

    // A session runs to completion with a held step approved. The recorder
    // supplies a fresh git repo (WB_RECORD_REPO) and the task (WB_RECORD_TASK).
    const repo = process.env.WB_RECORD_REPO;
    const task = process.env.WB_RECORD_TASK;
    const withAuth =
      "async function withAuth(url, init) {" +
      "  const t = window.workbenchDesktop && window.workbenchDesktop.getToken" +
      "    ? await window.workbenchDesktop.getToken() : null;" +
      "  const headers = Object.assign({ 'content-type': 'application/json' }, (init && init.headers) || {}, t ? { Authorization: 'Bearer ' + t } : {});" +
      "  return fetch(url, Object.assign({}, init || {}, { headers }));" +
      "}";
    if (repo && task) {
      const proj = await mainWindow.webContents.executeJavaScript(
        `(async () => { ${withAuth}; return (await withAuth("/api/v1/projects", { method: "POST", body: JSON.stringify({ path: ${JSON.stringify(repo)} }) })).json(); })()`
      );
      const th = await mainWindow.webContents.executeJavaScript(
        `(async () => { ${withAuth}; return (await withAuth("/api/v1/projects/${proj.id}/threads", { method: "POST", body: JSON.stringify({ title: "record" }) })).json(); })()`
      );
      record("seeded", { project: proj.id, thread: th.id });
      recordSeededThread = th.id;

      // Open the thread IN THE UI (7.4): the web build streams only the
      // selected thread, and its notification hook lives in that stream's
      // frame handling — so the project and thread rows are clicked (real
      // DOM paths), the app's own WS attaches, and the held_step/done
      // notifications fire from the web build itself, not a script socket.
      await mainWindow.loadURL(serverUrl);
      const nav = await mainWindow.webContents.executeJavaScript(
        `(async () => {
          const deadline = Date.now() + 15000;
          const wait = (sel) => new Promise((res) => {
            const t = setInterval(() => {
              const el = document.querySelector(sel);
              if (el) { clearInterval(t); res(el); }
              else if (Date.now() > deadline) { clearInterval(t); res(null); }
            }, 100);
          });
          const prow = await wait('[data-project-row="${proj.id}"]');
          if (!prow) return { project: false, thread: false };
          prow.click();
          const trow = await wait('[data-thread-row="${th.id}"]');
          if (!trow) return { project: true, thread: false };
          trow.click();
          return { project: true, thread: true };
        })()`
      );
      record("ui_thread_opened", nav);
      if (!nav.project || !nav.thread) {
        throw new Error("the seeded thread did not open in the UI");
      }
      // Let the app's stream attach (the WS upgrade) before the session starts.
      await new Promise((r) => setTimeout(r, 750));

      // Open the per-thread WS (the shell injects the Authorization header
      // on the upgrade) and watch for the held step + session stop.
      const wsResult = await mainWindow.webContents.executeJavaScript(
        `(async () => {
          const threadId = ${JSON.stringify(th.id)};
          const task = ${JSON.stringify(task)};
          const envs = [];
          const ws = new WebSocket('wss://' + location.host + '/api/v1/threads/' + threadId + '/events');
          await new Promise((res, rej) => {
            ws.onopen = () => res();
            ws.onerror = () => rej(new Error('ws error'));
          });
          const t = window.workbenchDesktop && window.workbenchDesktop.getToken
            ? await window.workbenchDesktop.getToken() : null;
          const auth = t ? { Authorization: 'Bearer ' + t, 'content-type': 'application/json' } : { 'content-type': 'application/json' };
          const ses = await fetch('/api/v1/threads/' + threadId + '/sessions', {
            method: 'POST',
            headers: auth,
            body: JSON.stringify({ task: task, mode: 'standard' }),
          }).then((r) => r.json());
          const deadline = Date.now() + 90000;
          let held = null;
          let stopped = null;
          ws.onmessage = (ev) => {
            const env = JSON.parse(ev.data);
            envs.push(env.kind);
            if (env.kind === 'held_step' && !held) held = env.payload;
            if (env.kind === 'session_stopped' && env.payload.session_id === ses.id) stopped = env.payload;
          };
          while (!stopped && Date.now() < deadline) {
            if (held && !stopped) {
              await fetch('/api/v1/threads/' + threadId + '/held/' + held.decision_id + '/decision', {
                method: 'POST',
                headers: auth,
                body: JSON.stringify({ verdict: 'approve' }),
              });
              held = null; // allow a second hold if any
            }
            await new Promise((r) => setTimeout(r, 100));
          }
          ws.close();
          return { session: ses.id, kinds: envs, stopped: !!stopped, stop_reason: stopped && stopped.reason };
        })()`
      );
      record("session", wsResult);
      if (!wsResult.stopped) {
        throw new Error("the remote session did not stop (held step not resolved?)");
      }

      // The notification click path (7.4): an OS click on the live
      // Notification runs the same handler; here the OS popup has no daemon
      // to deliver one, so record mode invokes the handler directly (the
      // notify/notify_click events tell the two apart honestly). The handler
      // lands on the thread (7.5) — awaited so the landing is in the record.
      await onNotifyClicked(th.id);
    }

    // The token must not be in the renderer's storage or the page URL. The
    // recorder runs the full planted-sentinel scan (it knows the token);
    // this records the renderer-side state for it.
    const storage = await mainWindow.webContents.executeJavaScript(
      `(() => {
        const ls = {};
        for (let i = 0; i < localStorage.length; i++) {
          const k = localStorage.key(i);
          ls[k] = localStorage.getItem(k);
        }
        return { localStorage: ls, url: location.href };
      })()`
    );
    record("renderer_state", storage);
  }

  app.on("window-all-closed", () => {
    app.quit();
  });

  // Every quit path (tray Quit, File>Quit, OS session end, a signal) lands
  // here first: the window must close rather than hide to the tray.
  app.on("before-quit", () => {
    isQuitting = true;
  });
  for (const sig of ["SIGINT", "SIGTERM", "SIGHUP"]) {
    process.on(sig, () => quitApp());
  }
  // Last resort: never leave the spawned server behind if the process exits
  // without passing through will-quit.
  // SIGTERM first so the server can checkpoint SQLite's WAL and close
  // cleanly; SIGKILL only if it is still alive after a short bounded wait
  // (an "exit" handler cannot await, so the wait is synchronous).
  process.on("exit", () => {
    const p = serverProc;
    if (!p || serverExited) return;
    serverProc = null;
    // Windows first: kill the whole process tree (taskkill /T) so no
    // harness CLI the server spawned survives the shell.
    if (process.platform === "win32") {
      try {
        spawnSync("taskkill", taskkillTreeArgs(p.pid), {
          stdio: "ignore",
          timeout: 2000,
          windowsHide: true,
        });
      } catch (_) {}
    }
    const alive = () => {
      try {
        process.kill(p.pid, 0);
      } catch (_) {
        return false;
      }
      try {
        // An unreaped child (the event loop is gone) shows as a zombie.
        const st = fs.readFileSync(`/proc/${p.pid}/stat`, "utf8");
        if (st.slice(st.lastIndexOf(")") + 2, st.lastIndexOf(")") + 3) === "Z") {
          return false;
        }
      } catch (_) {}
      return true;
    };
    try {
      p.kill("SIGTERM");
    } catch (_) {}
    const deadline = Date.now() + 3000;
    const nap = new Int32Array(new SharedArrayBuffer(4));
    while (alive() && Date.now() < deadline) Atomics.wait(nap, 0, 0, 50);
    if (alive()) {
      process.stderr.write(
        "workbench-desktop: server ignored SIGTERM at exit; sending SIGKILL\n"
      );
      try {
        p.kill("SIGKILL");
      } catch (_) {}
    }
  });

  app.on("will-quit", (e) => {
    if (tray) {
      tray.destroy();
      tray = null;
    }
    if (stopping) return;
    stopping = true;
    e.preventDefault();
    (async () => {
      await stopServer();
      record("quit");
      if (recordFile) {
        fs.writeFileSync(
          recordFile,
          JSON.stringify(
            {
              app: pkg.name,
              version: pkg.version,
              electron: process.versions.electron,
              mode,
              token_home: tokenHomeLabel(),
              events,
            },
            null,
            2
          )
        );
      }
      app.exit(0);
    })();
  });

  async function stopServer() {
    if (!serverProc || serverExited) {
      serverProc = null;
      return;
    }
    const p = serverProc;
    serverProc = null;
    const res = await stopServerProcess(p);
    if (res) {
      record("server_stopped", {
        pid: serverPid,
        exit: res.code,
        signal: res.signal ?? null,
      });
    }
  }

  function parseRecordFlag() {
    const i = process.argv.indexOf("--record");
    return i !== -1 ? process.argv[i + 1] : null;
  }

  function parseSetProfile() {
    const i = process.argv.indexOf("--set-profile");
    if (i === -1) return null;
    const name = process.argv[i + 1];
    const url = process.argv[i + 2];
    const token = process.argv[i + 3];
    if (!name || !url || !token) {
      process.stderr.write(
        "workbench-desktop: --set-profile requires <name> <url> <token> [--ca <file>]\n"
      );
      app.exit(2);
    }
    // Optional --ca <file>: the CA cert PEM the server's chain verifies
    // against (the operator's LAN/Tailscale-style CA, or the test fixture CA).
    let ca = null;
    const cai = process.argv.indexOf("--ca");
    if (cai !== -1) {
      const caFile = process.argv[cai + 1];
      if (!caFile) {
        process.stderr.write("workbench-desktop: --ca requires a file path\n");
        app.exit(2);
      }
      ca = fs.readFileSync(caFile, "utf8");
    }
    return { name, url, token, ca };
  }



}

// --- helpers ----------------------------------------------------------------

// The server binary: an explicit env override wins, then a binary beside the
// app (desktop/workbench-server / process.resourcesPath), then PATH.
// Windows-first: on win32 the local all-in-one bundle ships
// workbench-server.exe next to the Electron shell (or inside
// process.resourcesPath for a packaged install); on Unix the plain
// workbench-server binary is looked for in the same places.
function serverBinaryNames(platform) {
  const p = platform || process.platform;
  return p === "win32" ? ["workbench-server.exe"] : ["workbench-server"];
}

function findServerBinary(platform) {
  if (process.env.HIRDFORGE_WORKBENCH_SERVER_BIN) {
    return process.env.HIRDFORGE_WORKBENCH_SERVER_BIN;
  }
  const searchDirs = [__dirname];
  // Packaged Electron on Windows/macOS: the app's unpacked resources sit in
  // process.resourcesPath (and its parent holds the shell itself).
  if (process.resourcesPath) {
    searchDirs.push(process.resourcesPath, path.dirname(process.resourcesPath));
  }
  for (const name of serverBinaryNames(platform)) {
    for (const dir of searchDirs) {
      const cand = path.join(dir, name);
      try {
        if (fs.existsSync(cand) && fs.statSync(cand).isFile()) return cand;
      } catch (_) {}
    }
  }
  // PATH fallback: bare name (Windows resolves it through PATHEXT).
  return serverBinaryNames(platform)[0];
}

// On win32 the spawned server can itself spawn child processes (harness
// CLIs); a plain p.kill() leaves those behind. taskkill /T kills the whole
// tree; /F forces it when the process ignores the polite signal.
function taskkillTreeArgs(pid) {
  return ["/T", "/F", "/PID", String(pid)];
}

function pickFreePort() {
  return new Promise((resolve, reject) => {
    const srv = net.createServer();
    srv.once("error", reject);
    srv.listen(0, "127.0.0.1", () => {
      const port = srv.address().port;
      srv.close(() => resolve(port));
    });
  });
}

async function waitForHealth(url, timeoutMs, caPem) {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    try {
      const body = await healthGet(url + "/health", caPem);
      if (body) return body;
    } catch (_) {}
    if (Date.now() > deadline) {
      throw new Error(
        `the server did not become healthy at ${url} within ${timeoutMs}ms`
      );
    }
    await new Promise((r) => setTimeout(r, 200));
  }
}

// GET a URL's JSON body. When caPem is given (remote mode), the TLS chain is
// verified against it (the operator's CA / test fixture CA); otherwise the
// default trust store is used (local loopback is plaintext).
function healthGet(url, caPem) {
  return new Promise((resolve, reject) => {
    const doFetch = async () => {
      const res = await fetch(url);
      if (res.status !== 200) return null;
      return res.json();
    };
    if (!caPem) {
      doFetch().then(resolve, reject);
      return;
    }
    const https = require("https");
    const req = https.get(
      url,
      { ca: caPem, rejectUnauthorized: true, servername: new URL(url).hostname },
      (res) => {
        let data = "";
        res.on("data", (c) => (data += c));
        res.on("end", () => {
          if (res.statusCode !== 200) return resolve(null);
          try {
            resolve(JSON.parse(data));
          } catch (_) {
            resolve(null);
          }
        });
      }
    );
    req.on("error", reject);
  });
}
