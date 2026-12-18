// workbench-desktop — postinstall (Phase 7, Task 7.1).
//
// 1. Fetch the Electron binary. Electron 44 has no postinstall of its own
//    (it downloads lazily on first require); fetching here makes
//    `npm install` complete.
// 2. Configure the SUID sandbox helper (best effort, needs passwordless
//    sudo). If it cannot be configured, the launch wrapper (launch.js)
//    falls back to --no-sandbox at runtime and says so loudly.

"use strict";

const fs = require("fs");
const path = require("path");
const { execFileSync } = require("child_process");

const dist = path.join(__dirname, "..", "node_modules", "electron", "dist");
const helper = path.join(dist, "chrome-sandbox");

execFileSync(
  process.execPath,
  [path.join(__dirname, "..", "node_modules", "electron", "install.js")],
  { stdio: "inherit" }
);

if (process.platform !== "linux") process.exit(0);

function configured() {
  try {
    const st = fs.statSync(helper);
    return st.uid === 0 && (st.mode & 0o7777) === 0o4755;
  } catch (_) {
    return false;
  }
}

if (configured()) process.exit(0);

try {
  execFileSync("sudo", ["-n", "chown", "root:root", helper], { stdio: "pipe" });
  execFileSync("sudo", ["-n", "chmod", "4755", helper], { stdio: "pipe" });
  console.log(
    "workbench-desktop: configured the SUID sandbox helper (chrome-sandbox root:4755)"
  );
} catch (_) {
  console.log(
    "workbench-desktop: could not configure the SUID sandbox helper (needs passwordless sudo); " +
      "the app will fall back to --no-sandbox at launch (loudly). To enable the sandbox:\n" +
      `  sudo chown root:root ${helper} && sudo chmod 4755 ${helper}`
  );
}
