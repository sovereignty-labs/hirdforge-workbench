// workbench-desktop — Windows portable packaging unit tests.
//
// Pins the critical Windows portable launcher and staging invariants in
// scripts/package-windows.js:
//   - launcherScript("") and launcherScript("app\\") strip any trailing
//     backslash from APP_DIR (so Windows CommandLineToArgvW never sees `\"`
//     at the end of "%APP_DIR%"), use consistent CRLF (\r\n) line endings
//     across the whole .cmd file, and invoke "%ELECTRON%" "%APP_DIR%" %*;
//   - CLI staging (--no-zip --out <tmp> --server-bin <fake> --version v0.1.0-alpha)
//     stages assets/icon-256.png, tray PNGs, workbench-server.exe, package.json
//     with the stripped semver version, and the fixed launcher .cmd;
//   - CLI --verify exits 0 on the real desktop tree.
//
// Run: node package-windows.test.js   (or: npm test, in desktop/)

"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const fs = require("node:fs");
const os = require("node:os");
const path = require("node:path");
const { spawnSync } = require("node:child_process");

const ROOT = __dirname;
const SCRIPT = path.join(ROOT, "scripts", "package-windows.js");
const { launcherScript } = require(SCRIPT);

const SETLOCAL_LINE = "setlocal DisableDelayedExpansion";
const STRIP_LINE = 'if "%APP_DIR:~-1%"=="\\" set "APP_DIR=%APP_DIR:~0,-1%"';
const ELECTRON_LINE = 'set "ELECTRON=%APP_DIR%\\electron\\electron.exe"';
const DRIVE_ROOT_LINE = 'if "%APP_DIR:~-1%"==":" set "APP_DIR=%APP_DIR%\\."';
const START_LINE = 'start "" "%ELECTRON%" "%APP_DIR%" %*';

function assertConsistentCrlf(text, label) {
  assert.ok(text.includes("\r\n"), `${label}: must use CRLF line endings`);
  assert.ok(text.endsWith("\r\n"), `${label}: must end with CRLF`);
  const stripped = text.replace(/\r\n/g, "");
  assert.ok(!stripped.includes("\n"), `${label}: must not contain bare LF`);
  assert.ok(!stripped.includes("\r"), `${label}: must not contain bare CR`);
}

// Simulate Windows cmd.exe variable evaluation for the generated launcher
// lines (with DisableDelayedExpansion active so "!" stays literal).
function simulateLauncher(script, dp0) {
  const env = Object.create(null);
  let delayedExpansionDisabled = false;
  let launched = null;

  const expand = (s) =>
    s
      .replace(/%~dp0/g, dp0)
      .replace(/%([A-Z_]+):~(-?\d+)(?:,(-?\d+))?%/g, (_m, name, startStr, endStr) => {
        const val = env[name] ?? "";
        const start = Number(startStr);
        return endStr === undefined ? val.slice(start) : val.slice(start, Number(endStr));
      })
      .replace(/%([A-Z_]+)%/g, (_m, name) => env[name] ?? "");

  for (const raw of script.split("\r\n")) {
    const line = raw.trim();
    if (!line || line === "@echo off" || line.startsWith("rem ") || line === "endlocal") continue;
    if (line === SETLOCAL_LINE) {
      delayedExpansionDisabled = true;
      continue;
    }
    const setMatch = line.match(/^set "([A-Z_]+)=(.*)"$/);
    if (setMatch) {
      env[setMatch[1]] = expand(setMatch[2]);
      continue;
    }
    const ifSetMatch = line.match(/^if "([^"]*)"=="([^"]*)" set "([A-Z_]+)=(.*)"$/);
    if (ifSetMatch) {
      if (expand(ifSetMatch[1]) === expand(ifSetMatch[2])) {
        env[ifSetMatch[3]] = expand(ifSetMatch[4]);
      }
      continue;
    }
    if (line === 'if not exist "%ELECTRON%" set "ELECTRON=electron"') continue;
    const startMatch = line.match(/^start "" "([^"]*)" "([^"]*)" %\*$/);
    if (startMatch) {
      launched = { electron: expand(startMatch[1]), appDir: expand(startMatch[2]) };
      continue;
    }
    assert.fail(`unexpected launcher batch line: ${line}`);
  }

  assert.ok(delayedExpansionDisabled, "launcher must set DisableDelayedExpansion");
  assert.ok(launched, "launcher must invoke start");
  return launched;
}

test('launcherScript("") disables delayed expansion, strips trailing backslash, normalizes drive root, and uses CRLF', () => {
  const script = launcherScript("");
  assertConsistentCrlf(script, 'launcherScript("")');

  const lines = script.split("\r\n");
  const setlocalIdx = lines.indexOf(SETLOCAL_LINE);
  const setIdx = lines.indexOf('set "APP_DIR=%~dp0"');
  const stripIdx = lines.indexOf(STRIP_LINE);
  const electronIdx = lines.indexOf(ELECTRON_LINE);
  const driveRootIdx = lines.indexOf(DRIVE_ROOT_LINE);
  const startIdx = lines.indexOf(START_LINE);

  assert.notStrictEqual(setlocalIdx, -1, "must use setlocal DisableDelayedExpansion");
  assert.ok(setIdx > setlocalIdx, 'must set APP_DIR=%~dp0 after setlocal DisableDelayedExpansion');
  assert.strictEqual(stripIdx, setIdx + 1, "must strip trailing backslash immediately after setting APP_DIR");
  assert.ok(electronIdx > stripIdx, "ELECTRON path must be derived after stripping trailing backslash");
  assert.ok(
    driveRootIdx > electronIdx && driveRootIdx < startIdx,
    "drive-root normalization must run after ELECTRON and before start"
  );
  assert.ok(startIdx > driveRootIdx, "must invoke Electron with APP_DIR and %*");
});

test('launcherScript("app\\\\") disables delayed expansion, strips trailing backslash, normalizes drive root, and uses CRLF', () => {
  const script = launcherScript("app\\");
  assertConsistentCrlf(script, 'launcherScript("app\\\\")');

  const lines = script.split("\r\n");
  const setlocalIdx = lines.indexOf(SETLOCAL_LINE);
  const setIdx = lines.indexOf('set "APP_DIR=%~dp0app\\"');
  const stripIdx = lines.indexOf(STRIP_LINE);
  const electronIdx = lines.indexOf(ELECTRON_LINE);
  const driveRootIdx = lines.indexOf(DRIVE_ROOT_LINE);
  const startIdx = lines.indexOf(START_LINE);

  assert.notStrictEqual(setlocalIdx, -1, "must use setlocal DisableDelayedExpansion");
  assert.ok(setIdx > setlocalIdx, 'must set APP_DIR=%~dp0app\\ after setlocal DisableDelayedExpansion');
  assert.strictEqual(stripIdx, setIdx + 1, "must strip trailing backslash immediately after setting APP_DIR");
  assert.ok(
    driveRootIdx > electronIdx && driveRootIdx < startIdx,
    "drive-root normalization must run after ELECTRON and before start"
  );
});

test("launcher batch variable evaluation handles normal dirs, bang paths, subdirs, and drive roots", () => {
  const cases = [
    {
      name: "standard directory",
      dp0: "C:\\Workbench\\",
      appDirExpr: "",
      expectedAppDir: "C:\\Workbench",
      expectedElectron: "C:\\Workbench\\electron\\electron.exe",
    },
    {
      name: "directory with spaces and exclamation mark",
      dp0: "C:\\Program Files\\Workbench!\\",
      appDirExpr: "",
      expectedAppDir: "C:\\Program Files\\Workbench!",
      expectedElectron: "C:\\Program Files\\Workbench!\\electron\\electron.exe",
    },
    {
      name: "subdirectory app\\",
      dp0: "C:\\Workbench\\",
      appDirExpr: "app\\",
      expectedAppDir: "C:\\Workbench\\app",
      expectedElectron: "C:\\Workbench\\app\\electron\\electron.exe",
    },
    {
      name: "drive root C:\\",
      dp0: "C:\\",
      appDirExpr: "",
      expectedAppDir: "C:\\.",
      expectedElectron: "C:\\electron\\electron.exe",
    },
  ];

  for (const tc of cases) {
    const res = simulateLauncher(launcherScript(tc.appDirExpr), tc.dp0);
    assert.strictEqual(res.appDir, tc.expectedAppDir, `${tc.name}: APP_DIR`);
    assert.strictEqual(res.electron, tc.expectedElectron, `${tc.name}: ELECTRON`);
    assert.ok(!res.appDir.endsWith("\\"), `${tc.name}: APP_DIR must not end with backslash`);
    assert.ok(!res.appDir.endsWith(":"), `${tc.name}: APP_DIR must not be drive-relative`);
    assert.ok(!res.electron.includes("\\\\"), `${tc.name}: ELECTRON must not contain doubled backslash`);
  }
});

test("package-windows.js --no-zip stages icon.ico, icon-256.png, tray PNGs, server binary, native launcher, manifest, and fallback .cmd", () => {
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "wb-pkg-win-test-"));
  const outDir = path.join(tmp, "out");
  const fakeServer = path.join(tmp, "fake-workbench-server.exe");
  const fakePayload = Buffer.from("fake-workbench-server-binary\n");
  fs.writeFileSync(fakeServer, fakePayload);
  const fakeLauncher = path.join(tmp, "fake-launcher.exe");
  const fakeLauncherPayload = Buffer.from("MZ-fake-windowsgui-launcher\n");
  fs.writeFileSync(fakeLauncher, fakeLauncherPayload);

  try {
    const res = spawnSync(
      process.execPath,
      [
        SCRIPT,
        "--no-zip",
        "--out",
        outDir,
        "--server-bin",
        fakeServer,
        "--launcher-bin",
        fakeLauncher,
        "--version",
        "v0.1.0-alpha",
      ],
      { encoding: "utf8" }
    );
    assert.strictEqual(
      res.status,
      0,
      `package-windows.js --no-zip failed (status=${res.status}):\nstdout: ${res.stdout}\nstderr: ${res.stderr}`
    );

    const entries = fs.readdirSync(outDir);
    assert.strictEqual(entries.length, 1, "expected exactly one staged portable directory");
    assert.match(entries[0], /^hirdforge-workbench-0\.1\.0-alpha-windows-(amd64|arm64)$/);

    const stagedDir = path.join(outDir, entries[0]);

    // Required assets (including multi-size icon.ico, icon-256.png, and tray icons).
    for (const rel of ["assets/icon.ico", "assets/icon-256.png", "assets/tray-cool.png", "assets/tray-warm.png"]) {
      const stagedPath = path.join(stagedDir, rel);
      assert.ok(fs.existsSync(stagedPath), `staged bundle must include ${rel}`);
      assert.ok(
        fs.readFileSync(stagedPath).equals(fs.readFileSync(path.join(ROOT, rel))),
        `${rel} must match source asset byte-for-byte`
      );
    }

    // Bundled server binary + native zero-console GUI launcher.
    const stagedServer = path.join(stagedDir, "workbench-server.exe");
    assert.ok(fs.existsSync(stagedServer), "staged bundle must include workbench-server.exe");
    assert.ok(fs.readFileSync(stagedServer).equals(fakePayload));

    const stagedGuiLauncher = path.join(stagedDir, "Hirdforge Workbench.exe");
    assert.ok(fs.existsSync(stagedGuiLauncher), "staged bundle must include Hirdforge Workbench.exe");
    assert.ok(fs.readFileSync(stagedGuiLauncher).equals(fakeLauncherPayload));

    // Embedded package.json carries the requested version without leading "v" and productName.
    const manifest = JSON.parse(fs.readFileSync(path.join(stagedDir, "package.json"), "utf8"));
    assert.strictEqual(manifest.name, "workbench-desktop");
    assert.strictEqual(manifest.productName, "Hirdforge Workbench");
    assert.strictEqual(manifest.version, "0.1.0-alpha");
    assert.strictEqual(manifest.main, "main.js");

    // Portable fallback .cmd launcher has CRLF endings, disables delayed
    // expansion, strips trailing backslash, and normalizes drive roots.
    const launcherPath = path.join(stagedDir, "Start Hirdforge Workbench.cmd");
    assert.ok(fs.existsSync(launcherPath), "staged bundle must include Start Hirdforge Workbench.cmd");
    const launcher = fs.readFileSync(launcherPath, "utf8");
    assertConsistentCrlf(launcher, "Start Hirdforge Workbench.cmd");
    assert.ok(launcher.includes(SETLOCAL_LINE), "launcher must set DisableDelayedExpansion");
    assert.ok(launcher.includes(STRIP_LINE), "launcher must strip trailing backslash from APP_DIR");
    assert.ok(launcher.includes(DRIVE_ROOT_LINE), "launcher must normalize drive-root APP_DIR to <drive>:\\.");
    assert.ok(launcher.includes(START_LINE), 'launcher must invoke "%ELECTRON%" "%APP_DIR%" %*');
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});

test("package-windows.js --verify exits 0", () => {
  const res = spawnSync(process.execPath, [SCRIPT, "--verify"], { encoding: "utf8" });
  assert.strictEqual(
    res.status,
    0,
    `package-windows.js --verify failed (status=${res.status}):\nstdout: ${res.stdout}\nstderr: ${res.stderr}`
  );
  assert.ok(res.stdout.includes("package-windows: inputs OK"), "expected inputs OK confirmation");
});

test("WiX MSI definition embeds cabinets, uses branded WixUI_Minimal with Finish launch checkbox, icon, and native GUI shortcut", () => {
  const wxsPath = path.join(ROOT, "packaging", "windows", "hirdforge-workbench.wxs");
  const rawWxs = fs.readFileSync(wxsPath, "utf8");
  const wxs = rawWxs.replace(/<!--[\s\S]*?-->/g, "");

  assert.ok(
    wxs.includes('xmlns:ui="http://wixtoolset.org/schemas/v4/wxs/ui"'),
    "hirdforge-workbench.wxs must declare the WiX UI extension namespace"
  );

  const packageMatch = wxs.match(/<Package\b[^>]*>[\s\S]*?<\/Package>/);
  assert.ok(packageMatch, "hirdforge-workbench.wxs must declare a <Package> element");
  const packageBlock = packageMatch[0];

  assert.match(
    packageBlock,
    /<MediaTemplate\b[^>]*\bEmbedCab="yes"[^>]*\/?>/,
    'hirdforge-workbench.wxs must declare <MediaTemplate EmbedCab="yes" /> inside <Package> so WiX v5 embeds cabinets into a single self-contained .msi'
  );
  assert.match(
    packageBlock,
    /<Package\b[^>]*\bScope="perUser"[^>]*>/,
    'hirdforge-workbench.wxs must keep Scope="perUser" on <Package>'
  );
  assert.match(
    packageBlock,
    /<Icon\b[^>]*\bId="WorkbenchIcon\.ico"[^>]*SourceFile="\$\(var\.SourceDir\)\\assets\\icon\.ico"[^>]*\/?>/,
    "hirdforge-workbench.wxs must declare WorkbenchIcon.ico from assets\\icon.ico"
  );
  assert.match(
    packageBlock,
    /<Property\b[^>]*\bId="ARPPRODUCTICON"[^>]*\bValue="WorkbenchIcon\.ico"[^>]*\/?>/,
    "hirdforge-workbench.wxs must bind ARPPRODUCTICON to WorkbenchIcon.ico"
  );
  assert.match(
    packageBlock,
    /<ui:WixUI\b[^>]*\bId="WixUI_Minimal"[^>]*\/?>/,
    "hirdforge-workbench.wxs must use WixUI_Minimal"
  );
  assert.match(
    packageBlock,
    /<WixVariable\b[^>]*\bId="WixUILicenseRtf"[^>]*license\.rtf"[^>]*\/?>/,
    "hirdforge-workbench.wxs must wire WixUILicenseRtf to license.rtf"
  );
  assert.match(
    packageBlock,
    /<Property\b[^>]*\bId="WIXUI_EXITDIALOGOPTIONALCHECKBOXTEXT"[^>]*\bValue="Launch Hirdforge Workbench"[^>]*\/?>/,
    "ExitDialog checkbox label must read Launch Hirdforge Workbench"
  );
  assert.match(
    packageBlock,
    /<Property\b[^>]*\bId="WIXUI_EXITDIALOGOPTIONALCHECKBOX"[^>]*\bValue="1"[^>]*\/?>/,
    "ExitDialog launch checkbox must be checked by default"
  );
  assert.match(
    packageBlock,
    /<CustomAction\b[^>]*\bId="LaunchApplication"[^>]*Hirdforge Workbench\.exe[^>]*\bReturn="asyncNoWait"[^>]*\/?>/,
    "LaunchApplication CustomAction must launch Hirdforge Workbench.exe asynchronously"
  );
  assert.match(
    packageBlock,
    /<Publish\b[^>]*\bDialog="ExitDialog"[^>]*\bControl="Finish"[^>]*\bEvent="DoAction"[^>]*\bValue="LaunchApplication"[^>]*\bCondition="WIXUI_EXITDIALOGOPTIONALCHECKBOX = 1 and NOT Installed"[^>]*\/?>/,
    "ExitDialog Finish button must publish LaunchApplication when checkbox is checked"
  );

  // Start Menu shortcut must target native zero-console GUI exe with icon + AppUserModelID.
  assert.match(
    wxs,
    /<Shortcut\b[^>]*\bTarget="\[WORKBENCHFOLDER\]Hirdforge Workbench\.exe"[^>]*\bIcon="WorkbenchIcon\.ico"[^>]*>/,
    "Start Menu shortcut must target [WORKBENCHFOLDER]Hirdforge Workbench.exe with Icon=WorkbenchIcon.ico"
  );
  assert.match(
    wxs,
    /<ShortcutProperty\b[^>]*\bKey="System\.AppUserModel\.ID"[^>]*\bValue="com\.sovereigntylabs\.hirdforge-workbench"[^>]*\/?>/,
    "Start Menu shortcut must set System.AppUserModel.ID"
  );

  // Per-user Windows 10/11 AppUserModelId toast registration prevents stock electron.exe
  // from hijacking Start Menu with Electron.lnk and ensures branded toast identity.
  const aumidKeyMatch = wxs.match(
    /<RegistryKey\b[^>]*\bRoot="HKCU"[^>]*\bKey="Software\\Classes\\AppUserModelId\\com\.sovereigntylabs\.hirdforge-workbench"[^>]*>([\s\S]*?)<\/RegistryKey>/
  );
  assert.ok(
    aumidKeyMatch,
    "hirdforge-workbench.wxs must register HKCU\\Software\\Classes\\AppUserModelId\\com.sovereigntylabs.hirdforge-workbench"
  );
  const aumidBody = aumidKeyMatch[1];
  assert.match(
    aumidBody,
    /<RegistryValue\b[^>]*\bName="DisplayName"[^>]*\bType="string"[^>]*\bValue="Hirdforge Workbench"[^>]*\/?>/,
    "AppUserModelId key must set DisplayName=Hirdforge Workbench"
  );
  assert.match(
    aumidBody,
    /<RegistryValue\b[^>]*\bName="IconUri"[^>]*\bType="string"[^>]*\bValue="\[WORKBENCHFOLDER\]assets\\icon\.ico"[^>]*\/?>/,
    "AppUserModelId key must set IconUri=[WORKBENCHFOLDER]assets\\icon.ico"
  );
  assert.match(
    aumidBody,
    /<RegistryValue\b[^>]*\bName="IconBackgroundColor"[^>]*\bType="string"[^>]*\bValue="FF141D20"[^>]*\/?>/,
    "AppUserModelId key must set IconBackgroundColor=FF141D20"
  );

  // license.rtf must exist beside hirdforge-workbench.wxs and start with valid RTF header.
  const licensePath = path.join(ROOT, "packaging", "windows", "license.rtf");
  const rtf = fs.readFileSync(licensePath, "utf8");
  assert.ok(rtf.startsWith("{\\rtf1"), "license.rtf must be a valid RTF document");
  assert.ok(rtf.includes("Apache License"), "license.rtf must carry the repo's Apache License 2.0");
});

test("release.yml brands staged electron.exe PE metadata with pinned rcedit before wix build", () => {
  const workflowPath = path.join(ROOT, "..", ".github", "workflows", "release.yml");
  const yml = fs.readFileSync(workflowPath, "utf8");

  const stageIdx = yml.indexOf("node desktop/scripts/package-windows.js");
  const brandIdx = yml.indexOf("rcedit@4.0.1");
  const wixIdx = yml.indexOf("wix build desktop/packaging/windows/hirdforge-workbench.wxs");

  assert.ok(stageIdx !== -1, "release.yml must run package-windows.js");
  assert.ok(brandIdx !== -1, "release.yml must pin rcedit@4.0.1 to brand electron.exe");
  assert.ok(wixIdx !== -1, "release.yml must run wix build");
  assert.ok(
    stageIdx < brandIdx && brandIdx < wixIdx,
    "electron.exe PE branding must run AFTER package-windows.js stages electron.exe and BEFORE wix build"
  );

  const brandBlock = yml.slice(brandIdx, wixIdx);
  for (const flag of [
    "rcedit-x64.exe",
    "--set-icon",
    '--set-version-string ProductName "Hirdforge Workbench"',
    '--set-version-string FileDescription "Hirdforge Workbench"',
    '--set-version-string CompanyName "Sovereignty Labs"',
    '--set-version-string InternalName "Hirdforge Workbench"',
    '--set-version-string OriginalFilename "Hirdforge Workbench.exe"',
  ]) {
    assert.ok(
      brandBlock.includes(flag),
      `release.yml electron.exe branding block must include ${flag}`
    );
  }
});
