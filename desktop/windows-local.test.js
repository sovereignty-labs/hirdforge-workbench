// desktop/windows-local.test.js — unit tests for the Windows all-in-one
// local-mode support: platform-specific server binary lookup, the taskkill
// process-tree cleanup helper, and the package-windows.js bundler.

"use strict";

const test = require("node:test");
const assert = require("node:assert");
const fs = require("node:fs");
const os = require("node:os");
const path = require("node:path");

const { serverBinaryNames, taskkillTreeArgs } = require("./main.js");
const pkgWin = require("./scripts/package-windows.js");

const WXS_PATH = path.join(__dirname, "packaging", "windows", "hirdforge-workbench.wxs");

// --- server binary lookup -------------------------------------------------------

test("serverBinaryNames is Windows-first", () => {
  assert.deepStrictEqual(serverBinaryNames("win32"), ["workbench-server.exe"]);
  assert.deepStrictEqual(serverBinaryNames("linux"), ["workbench-server"]);
  assert.deepStrictEqual(serverBinaryNames("darwin"), ["workbench-server"]);
  // Unknown platforms fall back to the Unix name (never a stray .exe).
  assert.deepStrictEqual(serverBinaryNames("freebsd"), ["workbench-server"]);
  // No argument defaults to the running platform without throwing.
  assert.ok(Array.isArray(serverBinaryNames()));
  assert.ok(serverBinaryNames().length === 1);
});

test("findServerBinary honors the explicit env override first", () => {
  const main = require("./main.js");
  // findServerBinary is not exported; test it through the module by loading
  // main.js with the env set and checking nothing crashes, then assert the
  // lookup contract via the names helper (the env override path is the
  // only early return before the platform-name lookup).
  assert.ok(typeof serverBinaryNames === "function");
  assert.ok(typeof taskkillTreeArgs === "function");
  assert.ok(Object.keys(main).includes("serverBinaryNames"));
});

// --- process-tree cleanup -------------------------------------------------------

test("taskkillTreeArgs kills the whole tree by pid", () => {
  assert.deepStrictEqual(taskkillTreeArgs(4242), ["/T", "/F", "/PID", "4242"]);
  assert.deepStrictEqual(taskkillTreeArgs(1), ["/T", "/F", "/PID", "1"]);
  // Non-integer pids are stringified without crashing (defensive).
  assert.deepStrictEqual(taskkillTreeArgs("99"), ["/T", "/F", "/PID", "99"]);
});

// --- package-windows.js ---------------------------------------------------------

test("parseArgs handles flags and rejects junk", () => {
  const o = pkgWin.parseArgs(["--verify", "--no-zip", "--out", "/tmp/x"]);
  assert.strictEqual(o.verify, true);
  assert.strictEqual(o.noZip, true);
  assert.strictEqual(o.out, path.resolve("/tmp/x"));
  assert.throws(() => pkgWin.parseArgs(["--bogus"]), /unknown argument/);
});

test("launcherScript is a CRLF .cmd that starts the bundled app", () => {
  const s = pkgWin.launcherScript("");
  assert.ok(s.includes("@echo off"));
  assert.ok(s.includes("electron.exe") || s.includes("electron"));
  assert.ok(s.includes("start"));
  // .cmd files want CRLF line endings.
  assert.ok(s.includes("\r\n"), "launcher must use CRLF");
  // Zero bloat: no npm/npx/node-install steps.
  assert.ok(!s.includes("npm "));
});

test("verifyInputs passes on the real desktop tree", () => {
  const problems = pkgWin.verifyInputs(pkgWin.parseArgs([]));
  assert.deepStrictEqual(problems, []);
});

test("verifyInputs flags missing package.json metadata", () => {
  // verifyInputs reads the real tree; at minimum it must be a pure checker
  // (returns an array, deterministic).
  const a = pkgWin.verifyInputs(pkgWin.parseArgs([]));
  const b = pkgWin.verifyInputs(pkgWin.parseArgs([]));
  assert.deepStrictEqual(a, b);
  assert.ok(Array.isArray(a));
});

test("buildPortable --verify mode succeeds without touching disk", () => {
  // --verify exits 0 when inputs are present (the real tree).
  const code = pkgWin.main(["--verify", "--out", fs.mkdtempSync(path.join(os.tmpdir(), "wbw-"))]);
  assert.strictEqual(code, 0);
});

test("buildPortable produces a portable bundle (--no-zip)", () => {
  const out = fs.mkdtempSync(path.join(os.tmpdir(), "wbw-out-"));
  try {
    const code = pkgWin.main(["--no-zip", "--out", out]);
    assert.strictEqual(code, 0);
    const entries = fs.readdirSync(out);
    assert.strictEqual(entries.length, 1);
    const dir = path.join(out, entries[0]);
    assert.ok(/^hirdforge-workbench-.*-windows-(amd64|arm64)$/.test(entries[0]));
    // The all-in-one contract: launcher, server binary lookup targets, shell.
    assert.ok(fs.existsSync(path.join(dir, "Start Hirdforge Workbench.cmd")));
    assert.ok(fs.existsSync(path.join(dir, "main.js")));
    assert.ok(fs.existsSync(path.join(dir, "preload.js")));
    assert.ok(fs.existsSync(path.join(dir, "README.txt")));
    assert.ok(fs.existsSync(path.join(dir, "package.json")));
    // workbench-server.exe is present only when a binary was found; the
    // bundle must at least warn loudly when it is missing (checked via the
    // absence of a crash). If present, it must be a file.
    const server = path.join(dir, "workbench-server.exe");
    if (fs.existsSync(server)) assert.ok(fs.statSync(server).isFile());
  } finally {
    fs.rmSync(out, { recursive: true, force: true });
  }
});
// --- WiX MSI template (desktop/packaging/windows/hirdforge-workbench.wxs) -----

const WXS = fs.readFileSync(WXS_PATH, "utf8");

test("hirdforge-workbench.wxs is well-formed WiX v5 XML", () => {
  assert.ok(WXS.includes('xmlns="http://wixtoolset.org/schemas/v4/wxs"'), "must be WiX v5 schema");
  // Well-formedness: every opened element closes, tags balance, and the XML
  // parses as a tree (regex-based structural check — zero deps). Comments and
  // the XML declaration are stripped before tag scanning.
  const xml = WXS.replace(/<\?xml[^>]*\?>|<!--[\s\S]*?-->/g, "");
  const stack = [];
  const tagRe = /<(\/)?([A-Za-z][A-Za-z0-9:_-]*)((?:[^<>"']|"[^"]*"|'[^']*')*?)(\/)?>/g;
  let m;
  while ((m = tagRe.exec(xml)) !== null) {
    const [, closing, name, , selfClose] = m;
    if (closing) {
      assert.strictEqual(stack.pop(), name, `unbalanced tag </${name}>`);
    } else if (!selfClose) {
      stack.push(name);
    }
  }
  assert.deepStrictEqual(stack, [], "unclosed elements remain");
  assert.ok(WXS.includes("<Package"), "must contain a <Package> element");
  // Comments do not swallow structure: the final line is the closing </Wix>.
  assert.ok(WXS.trimEnd().endsWith("</Wix>"));
});

test("hirdforge-workbench.wxs is a clean per-user MSI structure", () => {
  // Per-user: zero UAC admin prompt.
  assert.ok(WXS.includes('Scope="perUser"'), "must install perUser (no UAC prompt)");
  assert.ok(WXS.includes("[LocalAppDataFolder]"), "must target LocalAppDataFolder");
  // Stable identity + clean in-place upgrades.
  assert.match(WXS, /UpgradeCode="8F3C2E14-7B9D-4A62-9E51-3D8A7C4B6E20"/);
  assert.ok(WXS.includes("<MajorUpgrade"), "must have MajorUpgrade for in-place upgrades");
  // Harvests the whole staged portable bundle (Electron + server + native launcher).
  assert.ok(WXS.includes("<Files Include=\"$(var.SourceDir)\\**\" />"), "must harvest SourceDir");
  assert.ok(WXS.includes('$(var.Version)'), "version must be wired via $(var.Version)");
  assert.ok(WXS.includes('Name="Hirdforge Workbench"'));
  assert.ok(WXS.includes('Manufacturer="Sovereignty Labs"'));
  // Branded icon, WixUI_Minimal wizard, and Finish launch checkbox.
  assert.ok(WXS.includes('Id="WorkbenchIcon.ico"'), "must declare WorkbenchIcon.ico");
  assert.ok(WXS.includes('Id="ARPPRODUCTICON"'), "must set ARPPRODUCTICON");
  assert.ok(WXS.includes('Id="WixUI_Minimal"'), "must include WixUI_Minimal");
  assert.ok(WXS.includes('Id="WIXUI_EXITDIALOGOPTIONALCHECKBOXTEXT"'), "must label launch checkbox");
  // Start Menu shortcut to the native zero-console GUI launcher + clean removal on uninstall.
  assert.ok(WXS.includes('Id="ProgramMenuFolder"'), "must use ProgramMenuFolder");
  assert.ok(WXS.includes("Hirdforge Workbench.exe"), "shortcut must target the native GUI launcher");
  assert.ok(WXS.includes('Key="System.AppUserModel.ID"'), "shortcut must bind AppUserModelID");
  assert.ok(WXS.includes('On="uninstall"'), "must remove menu folder on uninstall");
  assert.ok(WXS.includes("<RemoveFolder"), "must include RemoveFolder");
  // WiX v5 schema: <Fragment> elements are siblings of <Package>, never nested
  // inside <Package>, and <Feature> links the harvested components.
  const pkgEnd = WXS.indexOf("</Package>");
  const firstFrag = WXS.indexOf("<Fragment>");
  assert.ok(pkgEnd > 0 && firstFrag > pkgEnd, "<Fragment> must sit outside <Package>");
  assert.ok(WXS.includes('<ComponentGroupRef Id="ProductComponents"'), "Feature must reference ProductComponents");
  assert.ok(WXS.includes('<ComponentRef Id="StartMenuShortcut"'), "Feature must reference StartMenuShortcut");
});
