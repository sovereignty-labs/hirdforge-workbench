// workbench-desktop — Linux native desktop unit tests (four-modes lane 1B).
//
// Pins, without the Electron runtime (main.js/launch.js guard their entry
// points, so require() is side-effect free):
//   - the generated icon set: PNG magic + IHDR dimensions, byte-identical to
//     what scripts/generate-icons.js regenerates, Forge-at-Night palette only;
//   - the .desktop entry (StartupWMClass, scheme MimeType);
//   - tray status normalization (cool vs warm, sanitization, bounds);
//   - notification payload validation, settings normalization;
//   - deep-link parsing (thread links unchanged; mode links; rejects);
//   - Linux ozone flag injection (launch.js + main.js agree);
//   - the absence-of-side-effect properties: bad input never throws, never
//     reaches a hash route, and the sandbox fallback text is still in launch.js;
//   - package-linux.js builds a valid .deb / AppImage into a temp dir only.
//
// Run: node desktop-linux.test.js   (or: npm test, in desktop/)

"use strict";

const assert = require("assert");
const fs = require("fs");
const os = require("os");
const path = require("path");
const { spawnSync, execFileSync } = require("child_process");

const ROOT = __dirname;
const assets = (f) => path.join(ROOT, "assets", f);

let failures = 0;
const pending = [];
function test(name, fn) {
  pending.push([name, fn]);
}

// --- icons -----------------------------------------------------------------------

const PNG_MAGIC = Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]);
const EXPECTED_PNGS = {
  "icon-512.png": 512,
  "icon-256.png": 256,
  "icon-128.png": 128,
  "icon-64.png": 64,
  "icon-32.png": 32,
  "tray-cool.png": 22,
  "tray-warm.png": 22,
};

test("every PNG icon exists with valid magic and IHDR dimensions", () => {
  for (const [name, size] of Object.entries(EXPECTED_PNGS)) {
    const buf = fs.readFileSync(assets(name));
    assert.ok(buf.subarray(0, 8).equals(PNG_MAGIC), name + ": bad PNG magic");
    assert.strictEqual(buf.subarray(12, 16).toString("ascii"), "IHDR", name);
    assert.strictEqual(buf.readUInt32BE(16), size, name + ": width");
    assert.strictEqual(buf.readUInt32BE(20), size, name + ": height");
  }
});

test("PNG chunk CRCs are valid", () => {
  const { crc32 } = require("./scripts/generate-icons");
  for (const name of Object.keys(EXPECTED_PNGS)) {
    const buf = fs.readFileSync(assets(name));
    let off = 8;
    let sawIend = false;
    while (off < buf.length) {
      const len = buf.readUInt32BE(off);
      const body = buf.subarray(off + 4, off + 8 + len);
      assert.strictEqual(buf.readUInt32BE(off + 8 + len), crc32(body), name + ": CRC");
      if (body.subarray(0, 4).toString("ascii") === "IEND") sawIend = true;
      off += 12 + len;
    }
    assert.ok(sawIend && off === buf.length, name + ": IEND last");
  }
});

test("committed PNGs and icon.ico are byte-identical to what generate-icons regenerates", () => {
  const { buildAll } = require("./scripts/generate-icons");
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "wb-icons-"));
  try {
    const names = buildAll(tmp);
    const expected = [...Object.keys(EXPECTED_PNGS), "icon.ico"].sort();
    assert.deepStrictEqual(names.sort(), expected);
    for (const n of names) {
      assert.ok(
        fs.readFileSync(path.join(tmp, n)).equals(fs.readFileSync(assets(n))),
        n + " is stale — run `npm run icons`"
      );
    }
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test("committed icon.ico is a valid multi-size Vista+ PNG-in-ICO (32/64/128/256)", () => {
  const { ICO_SIZES } = require("./scripts/generate-icons");
  assert.deepStrictEqual(ICO_SIZES, [32, 64, 128, 256]);
  const buf = fs.readFileSync(assets("icon.ico"));
  // ICONDIR header: reserved=0, type=1 (ICO), count=4
  assert.strictEqual(buf.readUInt16LE(0), 0, "ICO reserved must be 0");
  assert.strictEqual(buf.readUInt16LE(2), 1, "ICO type must be 1");
  assert.strictEqual(buf.readUInt16LE(4), ICO_SIZES.length, "ICO frame count");

  for (let i = 0; i < ICO_SIZES.length; i++) {
    const size = ICO_SIZES[i];
    const base = 6 + i * 16;
    const expectedDim = size >= 256 ? 0 : size;
    assert.strictEqual(buf[base], expectedDim, `frame ${size}: width`);
    assert.strictEqual(buf[base + 1], expectedDim, `frame ${size}: height`);
    assert.strictEqual(buf[base + 2], 0, `frame ${size}: colorCount`);
    assert.strictEqual(buf[base + 3], 0, `frame ${size}: reserved`);
    assert.strictEqual(buf.readUInt16LE(base + 4), 1, `frame ${size}: planes`);
    assert.strictEqual(buf.readUInt16LE(base + 6), 32, `frame ${size}: bitCount`);
    const bytesInRes = buf.readUInt32LE(base + 8);
    const imgOffset = buf.readUInt32LE(base + 12);
    const payload = buf.subarray(imgOffset, imgOffset + bytesInRes);
    assert.ok(payload.subarray(0, 8).equals(PNG_MAGIC), `frame ${size}: embedded PNG magic`);
    assert.strictEqual(payload.readUInt32BE(16), size, `frame ${size}: IHDR width`);
    assert.strictEqual(payload.readUInt32BE(20), size, `frame ${size}: IHDR height`);
    assert.ok(
      payload.equals(fs.readFileSync(assets(`icon-${size}.png`))),
      `frame ${size}: must match committed icon-${size}.png byte-for-byte`
    );
  }
});

test("tray icons differ: cool phosphor vs warm ember core pixel", () => {
  const { render, OUTPUTS } = require("./scripts/generate-icons");
  const px = (name) => {
    const [, scene, size] = OUTPUTS.find((o) => o[0] === name);
    const rgba = render(scene, size);
    const o = (11 * size + 2) * 4; // left edge of the ring on the centre row
    return [...rgba.subarray(o, o + 4)];
  };
  const cool = px("tray-cool.png");
  const warm = px("tray-warm.png");
  assert.notDeepStrictEqual(cool, warm);
  assert.strictEqual(cool[3], 255);
  assert.deepStrictEqual(cool.slice(0, 3), [0x31, 0xe0, 0xa3]);
  assert.deepStrictEqual(warm.slice(0, 3), [0xff, 0x8b, 0x5a]);
});

const RETIRED = [
  "#B25E36", "#D08453", "#F1F1F4", "#141319", "#FBFBFC",
  "#1B1A21", "#EAEAEF", "#232128", "#DEDCE4", "#332F3B",
];
const FORGE = ["#0E1417", "#141D20", "#273A3B", "#31E0A3", "#5BEFBE", "#FF8B5A", "#FF6B6B"];

test("SVG icons carry zero retired-palette hex codes and only Forge-at-Night hexes", () => {
  for (const f of ["icon.svg", "tray-cool.svg", "tray-warm.svg"]) {
    const svg = fs.readFileSync(assets(f), "utf8");
    const hexes = (svg.match(/#[0-9A-Fa-f]{3,8}\b/g) || []).map((h) => h.toUpperCase());
    assert.ok(hexes.length > 0, f + ": no colors");
    for (const h of hexes) {
      assert.ok(!RETIRED.includes(h), f + ": retired hex " + h);
      assert.ok(FORGE.includes(h), f + ": hex outside the Forge-at-Night palette: " + h);
    }
  }
  assert.ok(fs.readFileSync(assets("tray-cool.svg"), "utf8").includes("#31E0A3"));
  assert.ok(fs.readFileSync(assets("tray-warm.svg"), "utf8").includes("#FF8B5A"));
});

// --- .desktop entry ----------------------------------------------------------------

test(".desktop entry has the WM class, scheme handler, and the Ozone Exec", () => {
  const d = fs.readFileSync(path.join(ROOT, "packaging", "hirdforge-workbench.desktop"), "utf8");
  for (const line of [
    "[Desktop Entry]",
    "Name=Hirdforge Workbench",
    "Exec=/usr/bin/hirdforge-workbench --ozone-platform-hint=auto %U",
    "Icon=hirdforge-workbench",
    "StartupWMClass=workbench-desktop",
    "MimeType=x-scheme-handler/hirdforge-workbench;",
    "Categories=Development;IDE;",
  ]) {
    assert.ok(d.split("\n").includes(line), "missing line: " + line);
  }
  // StartupWMClass must match the Electron app name (package.json name).
  assert.strictEqual(require("./package.json").name, "workbench-desktop");
});

test("package.json scripts wire the new tooling", () => {
  const s = require("./package.json").scripts;
  assert.strictEqual(s.icons, "node scripts/generate-icons.js");
  assert.strictEqual(s["package:linux"], "node scripts/package-linux.js");
  assert.strictEqual(s["package:deb"], "node scripts/package-linux.js --target deb");
  assert.strictEqual(s["package:appimage"], "node scripts/package-linux.js --target appimage");
  assert.strictEqual(s["package:windows"], "node scripts/package-windows.js");
});

// --- tray status -------------------------------------------------------------------

const main = require("./main.js"); // must NOT start Electron

test("requiring main.js does not run main() (no side effects in plain Node)", () => {
  assert.strictEqual(typeof main.parseDeepLink, "function");
  assert.strictEqual(process.versions.electron, undefined);
});

test("tray status: cool by default, warm on count > 0 or mood needs_you", () => {
  const n = main.normalizeTrayStatus;
  assert.strictEqual(n({ needsYouCount: 0 }).warm, false);
  assert.strictEqual(n({ needsYouCount: 0, mood: "working" }).warm, false);
  assert.strictEqual(n({ needsYouCount: 3 }).warm, true);
  assert.strictEqual(n({ needsYouCount: 0, mood: "needs_you" }).warm, true);
  assert.strictEqual(
    main.trayTooltip(n({ needsYouCount: 3 })),
    "Hirdforge Workbench — 3 waiting on you"
  );
  assert.strictEqual(main.trayTooltip(n({ needsYouCount: 0 })), "Hirdforge Workbench");
  assert.strictEqual(
    main.trayTooltip(n({ needsYouCount: 0, mood: "needs_you" })),
    "Hirdforge Workbench — waiting on you"
  );
  assert.strictEqual(
    main.trayTooltip(n({ needsYouCount: 0, label: "2 sessions running" })),
    "Hirdforge Workbench — 2 sessions running"
  );
});

test("tray status: invalid payloads are rejected or sanitized, never thrown on", () => {
  const n = main.normalizeTrayStatus;
  for (const bad of [null, undefined, 5, "x", true, [], [1, 2]]) {
    assert.strictEqual(n(bad), null, "non-object: " + JSON.stringify(bad));
  }
  // count: non-negative integer, garbage -> 0, capped
  assert.strictEqual(n({ needsYouCount: -4 }).needsYouCount, 0);
  assert.strictEqual(n({ needsYouCount: NaN }).needsYouCount, 0);
  assert.strictEqual(n({ needsYouCount: Infinity }).needsYouCount, 0);
  assert.strictEqual(n({ needsYouCount: "7" }).needsYouCount, 0);
  assert.strictEqual(n({ needsYouCount: 2.9 }).needsYouCount, 2);
  assert.strictEqual(n({ needsYouCount: 1e12 }).needsYouCount, 9999);
  assert.strictEqual(n({}).needsYouCount, 0);
  // mood: allowlist only
  assert.strictEqual(n({ needsYouCount: 0, mood: "angry" }).mood, null);
  assert.strictEqual(n({ needsYouCount: 0, mood: { x: 1 } }).mood, null);
  assert.strictEqual(n({ needsYouCount: 0, mood: "unwell" }).mood, "unwell");
  // label: bounded, one line, no control characters, non-strings dropped
  const big = n({ needsYouCount: 0, label: "A".repeat(10000) });
  assert.strictEqual(big.label.length, 80);
  const ctl = n({ needsYouCount: 0, label: "a\nb\u0000c\u0007d\u009be" });
  assert.ok(!/[\u0000-\u001f\u007f-\u009f]/.test(ctl.label), JSON.stringify(ctl.label));
  assert.strictEqual(n({ needsYouCount: 0, label: { toString() { return "x"; } } }).label, "");
  // an oversized tooltip stays bounded
  assert.ok(main.trayTooltip(big).length <= "Hirdforge Workbench — ".length + 80);
  // unknown extra fields are dropped (nothing else flows through)
  assert.deepStrictEqual(
    Object.keys(n({ needsYouCount: 1, token: "sekret", url: "x" })).sort(),
    ["label", "mood", "needsYouCount", "warm"]
  );
});

// --- notifications + settings ----------------------------------------------------

test("notify payload: allowlisted kinds (incl. needs_you), bounded text, rejects the rest", () => {
  const n = main.normalizeNotifyPayload;
  for (const kind of ["held_step", "done", "error", "needs_you"]) {
    assert.strictEqual(n({ kind, threadId: "th_1", title: "t", detail: "d" }).kind, kind);
  }
  for (const bad of [null, "x", [], {}, { kind: "boom" }, { kind: "__proto__" }, { kind: 1 }]) {
    assert.strictEqual(n(bad), null, JSON.stringify(bad));
  }
  const clean = n({ kind: "done", title: "T".repeat(999), detail: "D\n".repeat(999), threadId: 42 });
  assert.strictEqual(clean.title.length, 120);
  assert.ok(clean.detail.length <= 300 && !clean.detail.includes("\n"));
  assert.strictEqual(clean.threadId, ""); // non-string dropped
});

test("main.js: app.setName precedes setAppUserModelId and shouldShowDesktopNotification suppresses foreground toasts", () => {
  // Pure helper behavior:
  assert.strictEqual(
    main.shouldShowDesktopNotification({ supported: false, focused: false, recordMode: false }),
    false
  );
  assert.strictEqual(
    main.shouldShowDesktopNotification({ supported: false, focused: false, recordMode: true }),
    false
  );
  assert.strictEqual(
    main.shouldShowDesktopNotification({ supported: false, focused: true, recordMode: true }),
    false
  );
  assert.strictEqual(
    main.shouldShowDesktopNotification({ supported: true, focused: true, recordMode: false }),
    false
  );
  assert.strictEqual(
    main.shouldShowDesktopNotification({ supported: true, focused: true, recordMode: true }),
    true
  );
  assert.strictEqual(
    main.shouldShowDesktopNotification({ supported: true, focused: false, recordMode: false }),
    true
  );
  assert.strictEqual(
    main.shouldShowDesktopNotification({ supported: true, focused: false, recordMode: true }),
    true
  );
  assert.strictEqual(main.shouldShowDesktopNotification(null), false);

  // Source wiring: app.setName("Hirdforge Workbench") runs right before app.setAppUserModelId(APP_USER_MODEL_ID),
  // and showNotification uses shouldShowDesktopNotification with focused + recordMode.
  const src = fs.readFileSync(path.join(ROOT, "main.js"), "utf8");
  const setNameIdx = src.indexOf('app.setName("Hirdforge Workbench")');
  const setAumidIdx = src.indexOf("app.setAppUserModelId(APP_USER_MODEL_ID)");
  assert.ok(setNameIdx !== -1, 'main.js must call app.setName("Hirdforge Workbench")');
  assert.ok(setAumidIdx !== -1, "main.js must call app.setAppUserModelId(APP_USER_MODEL_ID)");
  assert.ok(
    setNameIdx < setAumidIdx,
    'app.setName("Hirdforge Workbench") must precede app.setAppUserModelId(APP_USER_MODEL_ID)'
  );

  const showNotifStart = src.indexOf("function showNotification(");
  const showNotifEnd = src.indexOf('ipcMain.on("desktop:notify"', showNotifStart);
  assert.ok(showNotifStart !== -1 && showNotifEnd > showNotifStart, "showNotification found");
  const showNotifSrc = src.slice(showNotifStart, showNotifEnd);
  assert.ok(
    showNotifSrc.includes("shouldShowDesktopNotification("),
    "showNotification must consult shouldShowDesktopNotification"
  );
  assert.ok(
    showNotifSrc.includes("mainWindow.isFocused()"),
    "showNotification must check mainWindow.isFocused()"
  );
  assert.ok(
    showNotifSrc.includes("Boolean(recordFile)"),
    "showNotification must compute recordMode from Boolean(recordFile)"
  );
  const showNotifCode = showNotifSrc.replace(/\/\/[^\n]*/g, "");
  const focusedIdx = showNotifCode.indexOf("mainWindow.isFocused()");
  const recordModeIdx = showNotifCode.indexOf("Boolean(recordFile)");
  const earlySuppressIdx = showNotifCode.indexOf("if (focused && !recordMode)");
  const isSupportedIdx = showNotifCode.indexOf("Notification.isSupported()");
  assert.ok(
    focusedIdx !== -1 &&
      recordModeIdx !== -1 &&
      earlySuppressIdx !== -1 &&
      isSupportedIdx !== -1,
    "showNotification must check focused, recordMode, early suppression, and Notification.isSupported()"
  );
  assert.ok(
    focusedIdx < isSupportedIdx &&
      recordModeIdx < isSupportedIdx &&
      earlySuppressIdx < isSupportedIdx,
    "showNotification must check focused/recordMode and suppress BEFORE calling Notification.isSupported() so Windows never creates Electron.lnk"
  );

  const pkgJson = require("./package.json");
  assert.strictEqual(pkgJson.name, "workbench-desktop");
  assert.strictEqual(pkgJson.productName, "Hirdforge Workbench");
});

test("main.js: bringWindowToFront raises window cleanly on Linux and nudges z-order safely on win32", () => {
  const raise = main.bringWindowToFront;
  assert.strictEqual(typeof raise, "function");

  // Null or destroyed windows are safe no-ops.
  assert.strictEqual(raise(null, "win32"), false);
  assert.strictEqual(raise({ isDestroyed: () => true }, "win32"), false);

  // Non-win32: restores if minimized, then show -> focus without touching alwaysOnTop.
  const linuxCalls = [];
  const linuxWin = {
    isDestroyed: () => false,
    isMinimized: () => true,
    restore: () => linuxCalls.push("restore"),
    setAlwaysOnTop: (v) => linuxCalls.push(`top:${v}`),
    show: () => linuxCalls.push("show"),
    focus: () => linuxCalls.push("focus"),
    isFocused: () => true,
  };
  assert.strictEqual(raise(linuxWin, "linux"), true);
  assert.deepStrictEqual(linuxCalls, ["restore", "show", "focus"]);

  // win32: setAlwaysOnTop(true) -> show -> focus -> setAlwaysOnTop(false).
  const winCalls = [];
  const win32Win = {
    isDestroyed: () => false,
    isMinimized: () => false,
    restore: () => winCalls.push("restore"),
    setAlwaysOnTop: (v) => winCalls.push(`top:${v}`),
    show: () => winCalls.push("show"),
    focus: () => winCalls.push("focus"),
    isFocused: () => true,
  };
  assert.strictEqual(raise(win32Win, "win32"), true);
  assert.deepStrictEqual(winCalls, ["top:true", "show", "focus", "top:false"]);

  // win32 exception safety: alwaysOnTop is ALWAYS cleared in finally if focus throws.
  const errCalls = [];
  const throwingWin = {
    isDestroyed: () => false,
    isMinimized: () => false,
    setAlwaysOnTop: (v) => errCalls.push(`top:${v}`),
    show: () => errCalls.push("show"),
    focus: () => {
      errCalls.push("focus-throw");
      throw new Error("boom");
    },
    isFocused: () => false,
  };
  assert.throws(() => raise(throwingWin, "win32"), /boom/);
  assert.deepStrictEqual(errCalls, ["top:true", "show", "focus-throw", "top:false"]);

  // Source wiring: bootApp calls bringWindowToFront after loadURL(serverUrl) when !recordFile.
  const src = fs.readFileSync(path.join(ROOT, "main.js"), "utf8");
  const loadUrlIdx = src.indexOf("await mainWindow.loadURL(serverUrl);");
  const bringIdx = src.indexOf("bringWindowToFront(mainWindow, process.platform);", loadUrlIdx);
  const loadedRecIdx = src.indexOf('record("window_loaded"', loadUrlIdx);
  assert.ok(
    loadUrlIdx !== -1 && bringIdx > loadUrlIdx && bringIdx < loadedRecIdx,
    "bootApp must call bringWindowToFront after loadURL(serverUrl) and before window_loaded"
  );
});

test("main.js: resolveLegacyUserDataDir preserves workbench-desktop userData unless --user-data-dir is passed", () => {
  const r = main.resolveLegacyUserDataDir;
  assert.strictEqual(
    r("/home/alice/.config", ["electron", "."]),
    path.join("/home/alice/.config", "workbench-desktop")
  );
  assert.strictEqual(
    r("/home/alice/.config", ["electron", ".", "--record", "/tmp/rec.json"]),
    path.join("/home/alice/.config", "workbench-desktop")
  );
  assert.strictEqual(
    r("/home/alice/.config", ["electron", ".", "--user-data-dir", "/tmp/custom"]),
    null
  );
  assert.strictEqual(
    r("/home/alice/.config", ["electron", ".", "--user-data-dir=/tmp/custom"]),
    null
  );
  assert.strictEqual(r("", ["electron", "."]), null);
  assert.strictEqual(r(null, ["electron", "."]), null);

  // Source wiring: app.setPath("userData", ...) runs after app.setName(...)
  // and before app.requestSingleInstanceLock() / app.whenReady().
  const src = fs.readFileSync(path.join(ROOT, "main.js"), "utf8");
  const setNameIdx = src.indexOf('app.setName("Hirdforge Workbench")');
  const setPathIdx = src.indexOf('app.setPath("userData",');
  const lockIdx = src.indexOf("app.requestSingleInstanceLock()");
  const readyIdx = src.indexOf("app.whenReady()");
  assert.ok(setNameIdx !== -1 && setPathIdx !== -1 && lockIdx !== -1 && readyIdx !== -1);
  assert.ok(
    setNameIdx < setPathIdx && setPathIdx < lockIdx && setPathIdx < readyIdx,
    'app.setPath("userData", ...) must run after app.setName(...) and before requestSingleInstanceLock()/whenReady()'
  );
});

test("settings: minimizeToTray defaults off and only accepts a boolean", () => {
  const s = main.normalizeSettings;
  assert.deepStrictEqual(s(null), { minimizeToTray: false });
  assert.deepStrictEqual(s({ minimizeToTray: "yes" }), { minimizeToTray: false });
  assert.deepStrictEqual(s({ minimizeToTray: true, evil: 1 }), { minimizeToTray: true });
});

// --- deep links ----------------------------------------------------------------------

test("deep links: thread links keep their shape", () => {
  const p = main.parseDeepLink;
  assert.deepStrictEqual(p("hirdforge-workbench://thread/th_abc123"), {
    kind: "thread",
    threadId: "th_abc123",
    projectId: null,
  });
  assert.deepStrictEqual(p("hirdforge-workbench://thread/th_abc123?project=p_9"), {
    kind: "thread",
    threadId: "th_abc123",
    projectId: "p_9",
  });
});

test("deep links: mode links accept only the four modes", () => {
  const p = main.parseDeepLink;
  for (const m of ["projects", "chat", "design", "tomte"]) {
    assert.deepStrictEqual(p("hirdforge-workbench://mode/" + m), { kind: "mode", mode: m });
  }
  assert.strictEqual(p("hirdforge-workbench://mode/Tomte").mode, "tomte");
  for (const bad of ["settings", "", "tomte/../x", "chat?x=1", "projects;alert(1)", "../thread/a"]) {
    assert.strictEqual(p("hirdforge-workbench://mode/" + bad), null, bad);
  }
  for (const m of ["projects", "chat", "design", "tomte"]) {
    assert.strictEqual(main.modeHash(m), "#" + m);
  }
  assert.strictEqual(main.modeHash("tomte'; alert(1); '"), null);
  assert.strictEqual(main.modeHash("__proto__"), null);
});

test("every BrowserWindow sets sandbox + contextIsolation, no nodeIntegration", () => {
  const src = fs.readFileSync(path.join(ROOT, "main.js"), "utf8");
  const windows = src.split("new BrowserWindow(").slice(1);
  assert.strictEqual(windows.length, 1, "single unified BrowserWindow created via createMainWindow()");
  for (const w of windows) {
    const prefs = w.match(/webPreferences:\s*\{[^}]*\}/);
    assert.ok(prefs, "BrowserWindow without webPreferences");
    assert.ok(/preload:\s*path\.join\(__dirname,\s*"preload\.js"\)/.test(prefs[0]), "preload.js attached");
    assert.ok(/sandbox:\s*true/.test(prefs[0]), "sandbox: true");
    assert.ok(/contextIsolation:\s*true/.test(prefs[0]), "contextIsolation: true");
    assert.ok(/nodeIntegration:\s*false/.test(prefs[0]), "nodeIntegration: false");
  }
});

test("deep links: invalid / XSS-shaped input is rejected (absence of navigation)", () => {
  const p = main.parseDeepLink;
  for (const bad of [
    "javascript:alert(1)",
    "data:text/html,<script>alert(1)</script>",
    "https://evil.example/thread/th_1",
    "hirdforge-workbench://thread/",
    "hirdforge-workbench://thread/<script>alert(1)</script>",
    "hirdforge-workbench://thread/th_1\"; alert(1); \"",
    "hirdforge-workbench://thread/th_1/extra",
    "hirdforge-workbench://thread/th_1?project=<img>",
    "hirdforge-workbench://thread/th_1?project=p&x=1",
    "hirdforge-workbench://thread/" + "a".repeat(500),
    "hirdforge-workbench://other/th_1",
    "--no-sandbox",
    "",
    undefined,
    null,
  ]) {
    assert.strictEqual(p(bad), null, String(bad));
  }
});

// --- ozone ---------------------------------------------------------------------------

test("ozone: hint injected on Linux unless the caller chose", () => {
  const { ozoneArgs } = require("./launch.js"); // must NOT spawn Electron
  const AUTO = ["--ozone-platform-hint=auto"];
  assert.deepStrictEqual(ozoneArgs([], {}, "linux"), AUTO);
  assert.deepStrictEqual(ozoneArgs(["."], {}, "linux"), AUTO);
  assert.deepStrictEqual(ozoneArgs([], {}, "darwin"), []);
  assert.deepStrictEqual(ozoneArgs([], {}, "win32"), []);
  assert.deepStrictEqual(ozoneArgs(["--ozone-platform=x11"], {}, "linux"), []);
  assert.deepStrictEqual(ozoneArgs(["--ozone-platform", "wayland"], {}, "linux"), []);
  assert.deepStrictEqual(ozoneArgs(["--ozone-platform-hint=wayland"], {}, "linux"), []);
  assert.deepStrictEqual(ozoneArgs([], { WB_OZONE_PLATFORM: "wayland" }, "linux"), [
    "--ozone-platform=wayland",
  ]);
  assert.deepStrictEqual(ozoneArgs([], { WB_OZONE_PLATFORM: "x11" }, "linux"), [
    "--ozone-platform=x11",
  ]);
  // a bad override is loud, then ignored
  const warns = [];
  assert.deepStrictEqual(
    ozoneArgs([], { WB_OZONE_PLATFORM: "$(evil)" }, "linux", (m) => warns.push(m)),
    AUTO
  );
  assert.strictEqual(warns.length, 1);
  assert.ok(/WB_OZONE_PLATFORM/.test(warns[0]));
});

test("ozone: main.js appends the same switch only when launch.js did not", () => {
  const sw = main.ozoneSwitch;
  assert.deepStrictEqual(sw(["electron", "."], {}, "linux"), ["ozone-platform-hint", "auto"]);
  assert.strictEqual(sw(["electron", ".", "--ozone-platform-hint=auto"], {}, "linux"), null);
  assert.strictEqual(sw(["electron", "."], {}, "darwin"), null);
  assert.deepStrictEqual(sw(["electron", "."], { WB_OZONE_PLATFORM: "x11" }, "linux"), [
    "ozone-platform",
    "x11",
  ]);
});

test("launch.js keeps the sandbox check and the loud --no-sandbox fallback", () => {
  const src = fs.readFileSync(path.join(ROOT, "launch.js"), "utf8");
  for (const needle of [
    "chrome-sandbox",
    "(st.mode & 0o7777) === 0o4755",
    "launching with --no-sandbox",
    "WB_NO_SANDBOX",
  ]) {
    assert.ok(src.includes(needle), "launch.js lost: " + needle);
  }
  assert.ok(/--no-sandbox/.test(src));
});

test("main.js wiring: tray, close-to-tray, quit path, icon, preload", () => {
  const src = fs.readFileSync(path.join(ROOT, "main.js"), "utf8");
  for (const needle of [
    'ipcMain.on("desktop:set-tray-status"',
    "isQuitting",
    'app.on("before-quit"',
    'icon: ICON_PATH',
    "TRAY UNAVAILABLE",
    "settings.json",
    "if (require.main === module",
  ]) {
    assert.ok(src.includes(needle), "main.js lost: " + needle);
  }
  const pre = fs.readFileSync(path.join(ROOT, "preload.js"), "utf8");
  assert.ok(
    pre.includes('setTrayStatus: (status) => ipcRenderer.send("desktop:set-tray-status", status)')
  );
  // The token must never ride the tray/notify channels.
  assert.ok(!/getToken[^\n]*set-tray-status/.test(pre));
});

// --- packaging -------------------------------------------------------------------------

test("View menu offers forceReload right under reload (Ctrl/Cmd+Shift+R bypasses the HTTP cache)", () => {
  const src = fs.readFileSync(path.join(ROOT, "main.js"), "utf8");
  const viewAt = src.indexOf('label: "View"');
  assert.ok(viewAt !== -1, "main.js lost the View menu");
  const viewSrc = src.slice(viewAt, src.indexOf("label: \"Workbench\"", viewAt));
  const reloadAt = viewSrc.indexOf('{ role: "reload" }');
  const forceAt = viewSrc.indexOf('{ role: "forceReload" }');
  assert.ok(reloadAt !== -1, "View menu lost reload");
  assert.ok(forceAt !== -1, "View menu lost forceReload");
  assert.ok(
    forceAt > reloadAt,
    "forceReload must sit directly under reload so the accelerators stay adjacent"
  );
});

// --- packaging -------------------------------------------------------------------------

function have(cmd) {
  return spawnSync("sh", ["-c", `command -v ${cmd}`]).status === 0;
}

test("package-linux --verify validates inputs without writing anything", () => {
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "wb-verify-"));
  try {
    const r = spawnSync(process.execPath, [path.join(ROOT, "scripts", "package-linux.js"), "--verify", "--out", tmp], {
      encoding: "utf8",
    });
    assert.strictEqual(r.status, 0, r.stderr);
    assert.ok(/inputs OK/.test(r.stdout));
    assert.deepStrictEqual(fs.readdirSync(tmp), []); // absence of side effects
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test("generated launcher is valid POSIX sh and carries the Ozone/sandbox logic", () => {
  const { launcherScript } = require("./scripts/package-linux.js");
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "wb-sh-"));
  try {
    for (const [name, script] of [
      ["deb.sh", launcherScript("/usr/lib/hirdforge-workbench")],
      ["apprun.sh", launcherScript("$HERE/usr/lib/hirdforge-workbench", 'HERE="$(dirname "$(readlink -f "$0")")"\n')],
    ]) {
      const f = path.join(tmp, name);
      fs.writeFileSync(f, script);
      assert.strictEqual(spawnSync("sh", ["-n", f]).status, 0, name + " has a syntax error");
      assert.ok(script.includes("--ozone-platform-hint=auto"));
      assert.ok(script.includes("--no-sandbox") && script.includes("0 4755"));
    }
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test("package-linux --target deb builds a valid, reproducible .deb (temp dir only)", () => {
  if (!have("dpkg-deb")) {
    process.stderr.write("SKIP: dpkg-deb not installed\n");
    return;
  }
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "wb-deb-test-"));
  try {
    const script = path.join(ROOT, "scripts", "package-linux.js");
    const run = (out) =>
      spawnSync(process.execPath, [script, "--target", "deb", "--out", out], { encoding: "utf8" });
    const a = path.join(tmp, "a");
    const r = run(a);
    assert.strictEqual(r.status, 0, r.stderr + r.stdout);
    const ver = require("./package.json").version;
    const debs = fs.readdirSync(a).filter((f) => f.endsWith(".deb"));
    assert.strictEqual(debs.length, 1, String(debs));
    assert.ok(debs[0].startsWith(`hirdforge-workbench_${ver}_`), debs[0]);
    const deb = path.join(a, debs[0]);
    const info = execFileSync("dpkg-deb", ["--info", deb], { encoding: "utf8" });
    assert.ok(/Package: hirdforge-workbench/.test(info));
    assert.ok(new RegExp("Version: " + ver.replace(/\./g, "\\.")).test(info));
    const contents = execFileSync("dpkg-deb", ["--contents", deb], { encoding: "utf8" });
    for (const p of [
      "./usr/bin/hirdforge-workbench",
      "./usr/share/applications/hirdforge-workbench.desktop",
      "./usr/share/icons/hicolor/512x512/apps/hirdforge-workbench.png",
      "./usr/share/icons/hicolor/scalable/apps/hirdforge-workbench.svg",
      "./usr/lib/hirdforge-workbench/main.js",
      "./usr/lib/hirdforge-workbench/assets/tray-warm.png",
    ]) {
      assert.ok(contents.includes(p), "deb lacks " + p);
    }
    assert.ok(/root\/root/.test(contents));
    // reproducible: a second build is byte-identical
    const b = path.join(tmp, "b");
    assert.strictEqual(run(b).status, 0);
    assert.ok(fs.readFileSync(deb).equals(fs.readFileSync(path.join(b, debs[0]))));
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test("package-linux --target appimage builds a self-extracting AppImage whose payload is a squashfs", () => {
  if (!have("mksquashfs")) {
    process.stderr.write("SKIP: mksquashfs not installed\n");
    return;
  }
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "wb-ai-test-"));
  try {
    const env = { ...process.env };
    delete env.APPIMAGE_RUNTIME;
    const r = spawnSync(
      process.execPath,
      [path.join(ROOT, "scripts", "package-linux.js"), "--target", "appimage", "--out", tmp],
      { encoding: "utf8", env }
    );
    assert.strictEqual(r.status, 0, r.stderr + r.stdout);
    const f = fs.readdirSync(tmp).find((n) => n.endsWith(".AppImage"));
    assert.ok(f, "no AppImage produced");
    const file = path.join(tmp, f);
    assert.ok((fs.statSync(file).mode & 0o111) !== 0, "AppImage is not executable");
    const buf = fs.readFileSync(file);
    assert.ok(buf.subarray(0, 2).toString() === "#!");
    if (/self-extracting/.test(r.stdout)) {
      const off = Number(buf.toString("latin1", 0, 2000).match(/^OFFSET=(\d+)$/m)[1]);
      assert.strictEqual(buf.subarray(off, off + 4).toString("latin1"), "hsqs");
    }
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

// --- wave 4 audit hardening (4A-P2-6..9) ---------------------------------------------

test("desktop:notify: unsafe threadId is rejected (never sanitized into a selector)", () => {
  const n = main.normalizeNotifyPayload;
  assert.ok(main.SAFE_ID_RE.test("th_abc-1.2:3~4"));
  for (const bad of ['foo"][bar', "a b", "a/b", "a'b", "x".repeat(129), "../x", "a\\b"]) {
    assert.strictEqual(n({ kind: "done", threadId: bad }), null, JSON.stringify(bad));
  }
  assert.strictEqual(n({ kind: "done", threadId: "th_ok" }).threadId, "th_ok");
  assert.strictEqual(n({ kind: "done" }).threadId, ""); // no thread is fine
});

test("main.js: desktop:notify checks sender + destroyed window; notify click guards executeJavaScript", () => {
  const src = fs.readFileSync(path.join(ROOT, "main.js"), "utf8");
  const h = src.slice(src.indexOf('ipcMain.on("desktop:notify"'));
  const handler = h.slice(0, h.indexOf("normalizeNotifyPayload(payload)"));
  assert.ok(/mainWindow\.isDestroyed\(\)/.test(handler), "no isDestroyed check");
  assert.ok(/e\.sender !== mainWindow\.webContents/.test(handler), "no sender check");
  assert.ok(handler.includes("ignored"), "sender rejection is silent");
  const c = src.slice(src.indexOf("async function onNotifyClicked"));
  const clicked = c.slice(0, c.indexOf("function showNotification"));
  assert.ok(/try\s*{[\s\S]*landDeepLink[\s\S]*}\s*catch/.test(clicked), "landDeepLink not in try/catch");
  assert.ok(clicked.includes("process.stderr.write"), "click failure is silent");
});

test("main.js: exit handler sends SIGTERM before SIGKILL", () => {
  const src = fs.readFileSync(path.join(ROOT, "main.js"), "utf8");
  const e = src.slice(src.indexOf('process.on("exit"'));
  const body = e.slice(0, e.indexOf("app.on(\"will-quit\""));
  const term = body.indexOf('"SIGTERM"');
  const kill = body.indexOf('"SIGKILL"');
  assert.ok(term !== -1 && kill !== -1 && term < kill, "SIGTERM must precede SIGKILL");
});

test("launcher checks chrome-sandbox for PATH/WB_ELECTRON Electron too", () => {
  const { launcherScript } = require("./scripts/package-linux.js");
  const script = launcherScript("/usr/lib/hirdforge-workbench");
  assert.ok(script.includes('$(dirname "$ELECTRON")/chrome-sandbox'));
  // The 0 4755 check must not be nested under `if [ "$BUNDLED" = 1 ]`.
  const check = script.indexOf('!= "0 4755"');
  const bundledIf = script.indexOf('if [ "$BUNDLED" = 1 ]');
  const bundledFi = script.indexOf("fi\n", bundledIf);
  assert.ok(check > bundledFi, "sandbox check is still gated on BUNDLED");
  assert.ok(script.includes("--no-sandbox"));
});

test("AppImage stub unmounts FUSE inside cleanup() before rm -rf", () => {
  const { selfExtractStub } = require("./scripts/package-linux.js");
  const stub = selfExtractStub(0);
  const start = stub.indexOf("cleanup() {");
  const body = stub.slice(start, stub.indexOf("\n}\n", start));
  const um = body.indexOf('fusermount -u "$TMP/root" 2>/dev/null || umount "$TMP/root" 2>/dev/null || true');
  const rm = body.indexOf('rm -rf "$TMP"');
  assert.ok(um !== -1 && rm !== -1 && um < rm, "fusermount -u must precede rm -rf in cleanup()");
  const f = path.join(os.tmpdir(), "wb-stub-" + process.pid + ".sh");
  try {
    fs.writeFileSync(f, stub);
    assert.strictEqual(spawnSync("sh", ["-n", f]).status, 0, "stub has a syntax error");
  } finally {
    fs.rmSync(f, { force: true });
  }
});

test("main.js: immediate local startup splash uses Forge-at-Night dark slate before spawn and waitForHealth (non-record mode)", () => {
  assert.strictEqual(main.SPLASH_BG, "#141D20");
  const html = main.startupSplashHtml();
  assert.ok(html.includes("#141D20"), "splash must use Forge-at-Night background");
  assert.ok(html.includes("Starting Hirdforge Workbench"), "splash title");
  assert.ok(html.includes("Starting local server"), "splash status line");
  assert.ok(html.includes("&#9670;"), "brand diamond mark");
  assert.ok(
    html.includes("Still starting the local server") && html.includes("5000"),
    "splash must include 5-second slow-start subtitle timer"
  );
  const url = main.startupSplashDataUrl();
  assert.ok(url.startsWith("data:text/html;charset=utf-8,"), "inline data URL");

  const src = fs.readFileSync(path.join(ROOT, "main.js"), "utf8");
  const localIdx = src.indexOf('mode = "local";');
  const splashIdx = src.indexOf("startupSplashDataUrl()", localIdx);
  const spawnIdx = src.indexOf("serverProc = spawn(bin", localIdx);
  const waitIdx = src.indexOf("waitForHealth(serverUrl, 30000)", localIdx);
  assert.ok(localIdx !== -1 && splashIdx !== -1 && spawnIdx !== -1 && waitIdx !== -1, "local startup splash wiring");
  assert.ok(
    splashIdx < spawnIdx && spawnIdx < waitIdx,
    "local mode must await splash load BEFORE spawning workbench-server and awaiting waitForHealth"
  );
  const splashLine = src.slice(src.lastIndexOf("\n", splashIdx), src.indexOf("\n", splashIdx));
  assert.ok(splashLine.includes("await"), "splash loadURL must be awaited before server spawn");
  // Record mode must skip the splash so E2E record behavior stays unchanged.
  const betweenLocalAndSplash = src.slice(localIdx, splashIdx);
  assert.ok(
    betweenLocalAndSplash.includes("if (!recordFile)"),
    "splash must be gated on !recordFile"
  );
  assert.ok(src.includes("backgroundColor: SPLASH_BG"), "BrowserWindow sets dark backgroundColor");
  const spawnBlock = src.slice(spawnIdx, src.indexOf("});", spawnIdx) + 3);
  assert.ok(spawnBlock.includes("windowsHide: true"), "server spawn must set windowsHide: true on Windows");
});

test("main.js: Windows icon resolution, AppUserModelID, autoHideMenuBar, smart window sizing, and error screen", () => {
  // Icon resolution: win32 prefers icon.ico when present, falls back to icon-256.png.
  assert.strictEqual(main.APP_USER_MODEL_ID, "com.sovereigntylabs.hirdforge-workbench");
  assert.strictEqual(main.resolveAppIconPath("win32", () => true), main.ICON_ICO_PATH);
  assert.strictEqual(main.resolveAppIconPath("win32", () => false), main.ICON_PNG_PATH);
  assert.strictEqual(main.resolveAppIconPath("linux", () => true), main.ICON_PNG_PATH);
  assert.strictEqual(main.resolveAppIconPath("darwin", () => true), main.ICON_PNG_PATH);

  // Smart default window sizing: maximize on compact screens (<= 1366x820),
  // keep 1280x800 on spacious displays and always in --record mode.
  assert.deepStrictEqual(
    main.computeWindowBounds({ width: 1280, height: 752 }, { recordMode: false }),
    { width: 1280, height: 752, maximize: true }
  );
  assert.deepStrictEqual(
    main.computeWindowBounds({ width: 1366, height: 728 }, { recordMode: false }),
    { width: 1280, height: 728, maximize: true }
  );
  assert.deepStrictEqual(
    main.computeWindowBounds({ width: 1920, height: 1032 }, { recordMode: false }),
    { width: 1280, height: 800, maximize: false }
  );
  assert.deepStrictEqual(
    main.computeWindowBounds({ width: 1280, height: 720 }, { recordMode: true }),
    { width: 1280, height: 800, maximize: false }
  );

  // Forge-at-Night startup error HTML escapes input and offers Retry + Copy error.
  const errHtml = main.startupErrorHtml("boom <script>alert(1)</script>");
  assert.ok(errHtml.includes("#141D20"), "error page uses Forge-at-Night background");
  assert.ok(errHtml.includes("&lt;script&gt;alert(1)&lt;/script&gt;"), "error text is HTML-escaped");
  assert.ok(!errHtml.includes("<script>alert(1)</script>"), "raw script tag must not appear");
  assert.ok(errHtml.includes(">Retry<"), "error page offers Retry button");
  assert.ok(errHtml.includes(">Copy error<"), "error page offers Copy error button");
  assert.ok(main.startupErrorDataUrl("err").startsWith("data:text/html;charset=utf-8,"));

  // Source wiring checks.
  const src = fs.readFileSync(path.join(ROOT, "main.js"), "utf8");
  assert.ok(
    src.includes("app.setAppUserModelId(APP_USER_MODEL_ID)"),
    "main.js must call app.setAppUserModelId on Windows"
  );
  assert.ok(
    src.includes('autoHideMenuBar: process.platform === "win32"'),
    "BrowserWindow must enable autoHideMenuBar on Windows"
  );
  assert.ok(
    src.includes("mainWindow.maximize()"),
    "createMainWindow must maximize when computeWindowBounds requests it"
  );
});

test("main.js: bootApp error fallback reuses createMainWindow() (keeps preload.js) and cleans up retry listener", () => {
  const src = fs.readFileSync(path.join(ROOT, "main.js"), "utf8");
  const bootStart = src.indexOf("async function bootApp()");
  const bootEnd = src.indexOf("app.whenReady().then(", bootStart);
  assert.ok(bootStart !== -1 && bootEnd > bootStart, "bootApp() found");
  const bootSrc = src.slice(bootStart, bootEnd);
  const catchIdx = bootSrc.indexOf("} catch (err) {");
  assert.ok(catchIdx !== -1, "bootApp() catch block found");
  const catchSrc = bootSrc.slice(catchIdx);

  // Must reuse createMainWindow() so retrying after a remote startup failure
  // never creates a preload-less mainWindow.
  assert.ok(
    catchSrc.includes("hasLiveWindow() ? mainWindow : createMainWindow()"),
    "bootApp catch must reuse createMainWindow() when no live window exists"
  );
  assert.ok(
    !catchSrc.includes("new BrowserWindow("),
    "bootApp catch must not construct a bare preload-less BrowserWindow"
  );

  // Retry listener must be cleared independently on bootApp() entry, before
  // loading serverUrl, inside mainWindow.on("closed"), before re-attaching in
  // catch, and inside onRetryNav.
  const tryIdx = bootSrc.indexOf("try {");
  assert.ok(tryIdx !== -1, "bootApp() try block found");
  const bootEntrySrc = bootSrc.slice(0, tryIdx);
  assert.ok(
    bootEntrySrc.includes("clearRetryNavListener();"),
    "bootApp must clear retry listener on entry (before try)"
  );
  assert.ok(
    /clearRetryNavListener\(\);\s*await mainWindow\.loadURL\(serverUrl\);/.test(
      bootSrc.slice(tryIdx, catchIdx)
    ),
    "bootApp must clear retry listener immediately before await mainWindow.loadURL(serverUrl)"
  );
  const closedStart = src.indexOf('mainWindow.on("closed"');
  assert.ok(closedStart !== -1, "mainWindow closed handler found");
  const closedBlock = src.slice(closedStart, src.indexOf("});", closedStart) + 3);
  assert.ok(
    closedBlock.includes("clearRetryNavListener();"),
    'mainWindow.on("closed") must clear retry listener'
  );
  assert.ok(
    catchSrc.indexOf("clearRetryNavListener();") < catchSrc.indexOf('w.webContents.on("will-navigate", onRetryNav)'),
    "catch clears any prior retry listener before attaching a new one"
  );
  const retryBlock = catchSrc.slice(
    catchSrc.indexOf("const onRetryNav ="),
    catchSrc.indexOf('w.webContents.on("will-navigate", onRetryNav)')
  );
  assert.ok(retryBlock.includes("ev.preventDefault();"), "retry intercepts navigation");
  assert.ok(retryBlock.includes("clearRetryNavListener();"), "retry removes its own listener");
  assert.ok(retryBlock.includes("await stopServer();"), "retry stops any lingering server");
  assert.ok(retryBlock.includes("await bootApp();"), "retry invokes bootApp()");
  const cleanupStart = catchSrc.indexOf("retryNavCleanup = () => {");
  assert.ok(cleanupStart !== -1, "retryNavCleanup assignment found");
  const cleanupBlock = catchSrc.slice(cleanupStart, catchSrc.indexOf("};", cleanupStart) + 2);
  assert.ok(
    cleanupBlock.includes('w.webContents.removeListener("will-navigate", onRetryNav)'),
    "retryNavCleanup must remove will-navigate listener for onRetryNav"
  );

  // createMainWindow() must guard tray setup against duplicate tray creation on retry.
  const createStart = src.indexOf("function createMainWindow()");
  assert.ok(createStart !== -1, "createMainWindow() found");
  const createBlock = src.slice(createStart, src.indexOf("return mainWindow;", createStart));
  assert.ok(
    createBlock.includes("if (!recordFile && !tray) setupTray();"),
    "createMainWindow must guard setupTray() with !tray"
  );
});

test("main.js: closed handler, serverExited tracking, and splash navigation guard are wired", () => {
  const src = fs.readFileSync(path.join(ROOT, "main.js"), "utf8");
  assert.ok(
    src.includes('mainWindow.on("closed"'),
    "mainWindow must clear reference on closed"
  );
  assert.ok(src.includes("let serverExited = false;"), "serverExited tracking");
  assert.ok(src.includes("let serverLoaded = false;"), "serverLoaded guard");
  assert.ok(src.includes("let pendingNav = null;"), "pendingNav deferral");
  assert.ok(src.includes("if (!serverLoaded)"), "navigation gated on serverLoaded");
  assert.ok(
    src.indexOf("await mainWindow.loadURL(serverUrl);") <
      src.indexOf("serverLoaded = true;"),
    "serverLoaded becomes true only after loadURL(serverUrl)"
  );
});

test("stopServerProcess: resolves immediately on null or already-exited child", async () => {
  const { EventEmitter } = require("events");
  assert.strictEqual(await main.stopServerProcess(null), null);

  const exitedProc = Object.assign(new EventEmitter(), {
    pid: 12345,
    exitCode: 1,
    signalCode: null,
    kill() {
      throw new Error("kill must not be called on an already-exited child");
    },
  });
  const res = await main.stopServerProcess(exitedProc, {
    killTimeoutMs: 50,
    settleGraceMs: 20,
  });
  assert.strictEqual(res.alreadyExited, true);
  assert.strictEqual(res.code, 1);
});

test("stopServerProcess: resolves cleanly when child exits on SIGTERM or emits spawn error", async () => {
  const { EventEmitter } = require("events");

  const signals = [];
  const normalProc = Object.assign(new EventEmitter(), {
    pid: 22222,
    exitCode: null,
    signalCode: null,
    kill(sig) {
      signals.push(sig);
      process.nextTick(() => normalProc.emit("exit", 0, null));
    },
  });
  const normalRes = await main.stopServerProcess(normalProc, {
    killTimeoutMs: 200,
    settleGraceMs: 50,
  });
  assert.deepStrictEqual(signals, ["SIGTERM"]);
  assert.strictEqual(normalRes.code, 0);

  const errProc = Object.assign(new EventEmitter(), {
    pid: undefined,
    exitCode: null,
    signalCode: null,
    kill() {
      process.nextTick(() => errProc.emit("error", new Error("ENOENT")));
    },
  });
  const errRes = await main.stopServerProcess(errProc, {
    killTimeoutMs: 200,
    settleGraceMs: 50,
  });
  assert.strictEqual(errRes.spawnError, true);
});

test("stopServerProcess: escalates to SIGKILL and resolves within bounded timeout when child never exits", async () => {
  const { EventEmitter } = require("events");
  const signals = [];
  const hungProc = Object.assign(new EventEmitter(), {
    pid: 33333,
    exitCode: null,
    signalCode: null,
    kill(sig) {
      signals.push(sig);
      // Deliberately never emit "exit"
    },
  });
  const t0 = Date.now();
  const res = await main.stopServerProcess(hungProc, {
    killTimeoutMs: 30,
    settleGraceMs: 20,
    platform: "linux",
  });
  const elapsed = Date.now() - t0;
  assert.deepStrictEqual(signals, ["SIGTERM", "SIGKILL"]);
  assert.strictEqual(res.timedOut, true);
  assert.ok(elapsed < 1000, "stopServerProcess must resolve within bounded time");
});

test("stopServerProcess: Windows async taskkill never blocks bounded shutdown even if taskkill stalls", async () => {
  const { EventEmitter } = require("events");
  const signals = [];
  const taskkillPids = [];
  const hungProc = Object.assign(new EventEmitter(), {
    pid: 44444,
    exitCode: null,
    signalCode: null,
    kill(sig) {
      signals.push(sig);
    },
  });
  const t0 = Date.now();
  const res = await main.stopServerProcess(hungProc, {
    platform: "win32",
    winTreeKillMs: 10,
    killTimeoutMs: 40,
    settleGraceMs: 20,
    runTaskkill(pid) {
      taskkillPids.push(pid);
      // Simulate a stalled async taskkill that never resolves.
      return new Promise(() => {});
    },
  });
  const elapsed = Date.now() - t0;
  assert.deepStrictEqual(taskkillPids, [44444]);
  assert.deepStrictEqual(signals, ["SIGTERM", "SIGKILL"]);
  assert.strictEqual(res.timedOut, true);
  assert.ok(elapsed < 1000, "stalled Windows taskkill must not delay bounded resolution");

  // Source wiring checks: stopServerProcess uses async spawn("taskkill", ...),
  // and process.on("exit") bounds its synchronous fallback with timeout: 2000.
  const src = fs.readFileSync(path.join(ROOT, "main.js"), "utf8");
  const stopFn = src.slice(
    src.indexOf("function stopServerProcess("),
    src.indexOf("module.exports =")
  );
  assert.ok(stopFn.includes('spawn("taskkill", taskkillTreeArgs(pid)'), "stopServerProcess uses async spawn");
  assert.ok(!stopFn.includes('spawnSync("taskkill"'), "stopServerProcess must not block with spawnSync");
  const exitHandler = src.slice(
    src.indexOf('process.on("exit"'),
    src.indexOf('app.on("will-quit"')
  );
  assert.ok(
    /spawnSync\("taskkill"[\s\S]*timeout:\s*2000/.test(exitHandler),
    "process.on('exit') must bound synchronous taskkill with timeout: 2000"
  );
});

test("desktop:chooseDirectory checks trusted sender, blocks remote profiles, and allows openDirectory only", async () => {
  assert.strictEqual(typeof main.isTrustedIpcSender, "function");
  assert.strictEqual(typeof main.createChooseDirectoryHandler, "function");

  const mainFrame = { url: "http://127.0.0.1:7777/" };
  const webContents = {
    mainFrame,
    getURL: () => "http://127.0.0.1:7777/#projects",
  };
  const win = {
    isDestroyed: () => false,
    webContents,
  };

  let dialogCalls = [];
  let remoteActive = null;
  const handler = main.createChooseDirectoryHandler({
    getMainWindow: () => win,
    getActiveProfile: () => remoteActive,
    showOpenDialog: async (w, opts) => {
      dialogCalls.push({ win: w, opts });
      return { canceled: false, filePaths: ["/home/dev/src/workbench"] };
    },
  });

  // Trusted sender in local mode succeeds and passes ONLY properties: ["openDirectory"].
  const picked = await handler({ sender: webContents, senderFrame: mainFrame });
  assert.strictEqual(picked, "/home/dev/src/workbench");
  assert.strictEqual(dialogCalls.length, 1);
  assert.strictEqual(dialogCalls[0].win, win);
  assert.deepStrictEqual(dialogCalls[0].opts, { properties: ["openDirectory"] });

  // Untrusted sender (wrong webContents) is rejected without opening dialog.
  dialogCalls = [];
  const badSender = await handler({ sender: {}, senderFrame: mainFrame });
  assert.strictEqual(badSender, null);
  assert.strictEqual(dialogCalls.length, 0);

  // Untrusted frame (child/iframe or cross-origin senderFrame) is rejected.
  const badFrame = await handler({
    sender: webContents,
    senderFrame: { url: "https://evil.example/" },
  });
  assert.strictEqual(badFrame, null);
  assert.strictEqual(dialogCalls.length, 0);

  // Remote profile active: refused without opening dialog.
  remoteActive = { name: "remote-box", url: "https://remote.example" };
  const remoteRes = await handler({ sender: webContents, senderFrame: mainFrame });
  assert.strictEqual(remoteRes, null);
  assert.strictEqual(dialogCalls.length, 0);

  // Canceled dialog returns null.
  remoteActive = null;
  const cancelHandler = main.createChooseDirectoryHandler({
    getMainWindow: () => win,
    getActiveProfile: () => null,
    showOpenDialog: async () => ({ canceled: true, filePaths: [] }),
  });
  assert.strictEqual(await cancelHandler({ sender: webContents, senderFrame: mainFrame }), null);

  // Source wiring verification in main.js and preload.js.
  const mainSrc = fs.readFileSync(path.join(ROOT, "main.js"), "utf8");
  const preloadSrc = fs.readFileSync(path.join(ROOT, "preload.js"), "utf8");
  assert.ok(
    mainSrc.includes('ipcMain.handle(\n    "desktop:chooseDirectory"') ||
      mainSrc.includes('ipcMain.handle("desktop:chooseDirectory"'),
    "main.js must register desktop:chooseDirectory IPC handler"
  );
  assert.ok(
    preloadSrc.includes('chooseDirectory: () => ipcRenderer.invoke("desktop:chooseDirectory")'),
    "preload.js must expose narrow chooseDirectory bridge method"
  );
});

// --- runner ----------------------------------------------------------------------------

(async () => {
  for (const [name, fn] of pending) {
    try {
      await fn();
      process.stdout.write("ok   " + name + "\n");
    } catch (err) {
      failures++;
      process.stdout.write("FAIL " + name + "\n  " + (err && err.stack ? err.stack : err) + "\n");
    }
  }
  process.stdout.write(failures ? `\n${failures} failed\n` : `\ndesktop-linux: all ${pending.length} passed\n`);
  process.exit(failures ? 1 : 0);
})();
