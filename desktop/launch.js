// workbench-desktop — dev-build launcher (Phase 7, Task 7.1).
//
// Runs before Electron's C++ initialization: the SUID sandbox check
// (chrome-sandbox must be root:4755) happens there, before any JS in
// main.js can run. If the helper is not configured, launch with
// --no-sandbox and say so loudly (a silent sandbox-less run is not
// allowed). Configure the helper to restore the sandbox:
//   sudo chown root:root node_modules/electron/dist/chrome-sandbox
//   sudo chmod 4755 node_modules/electron/dist/chrome-sandbox

"use strict";

const fs = require("fs");
const path = require("path");
const { spawn } = require("child_process");

// Linux display-server selection. Electron picks X11 vs Wayland through
// Chromium's Ozone layer; `--ozone-platform-hint=auto` lets it use Wayland
// when WAYLAND_DISPLAY is present and X11 otherwise. A caller who already
// chose (an --ozone-platform / --ozone-platform-hint argument, or
// WB_OZONE_PLATFORM=x11|wayland) is never overridden.
const OZONE_PLATFORMS = ["x11", "wayland"];

// Returns the extra Electron args for the display-server choice ([] when the
// caller decided, or off Linux). `warn` receives loud notes (a bad
// WB_OZONE_PLATFORM value is reported, then ignored in favor of the hint).
function ozoneArgs(args, env, platform, warn) {
  if (platform !== "linux") return [];
  if (args.some((a) => /^--ozone-platform(-hint)?(=|$)/.test(a))) return [];
  const forced = env.WB_OZONE_PLATFORM;
  if (forced) {
    if (OZONE_PLATFORMS.includes(forced)) return ["--ozone-platform=" + forced];
    if (warn) {
      warn(
        `workbench-desktop: ignoring WB_OZONE_PLATFORM=${JSON.stringify(forced)} ` +
          `(expected one of ${OZONE_PLATFORMS.join(", ")}); using --ozone-platform-hint=auto\n`
      );
    }
  }
  return ["--ozone-platform-hint=auto"];
}

module.exports = { ozoneArgs };

function run() {
  const electron = require("electron"); // the binary path (plain Node)
  const helper = path.join(path.dirname(electron), "chrome-sandbox");

  let configured = true;
  if (process.platform === "linux") {
    try {
      const st = fs.statSync(helper);
      configured = st.uid === 0 && (st.mode & 0o7777) === 0o4755;
    } catch (_) {
      configured = false;
    }
  }

  // Explicit opt-out for the CLI one-shots (--set-profile, --connect, ...):
  // commands with no window and no untrusted content render nothing for the
  // sandbox to guard, and the sandbox broker adds a startup failure mode
  // (observed: a one-shot wedged in the chrome-sandbox handshake under load,
  // before the command callback ever ran). The flag is loud, never silent,
  // and the real app (which renders remote content) never sets it.
  const forceNoSandbox = process.env.WB_NO_SANDBOX === "1";

  const args = process.argv.slice(2);
  const ozone = ozoneArgs(args, process.env, process.platform, (m) =>
    process.stderr.write(m)
  );
  const flagArgs = configured && !forceNoSandbox ? args : ["--no-sandbox", ...args];

  if (!configured) {
    process.stderr.write(
      "workbench-desktop: chrome-sandbox helper not configured (needs root:4755); " +
        "launching with --no-sandbox (dev-build fallback — configure the helper to restore the sandbox)\n"
    );
  } else if (forceNoSandbox) {
    process.stderr.write(
      "workbench-desktop: WB_NO_SANDBOX=1 — launching with --no-sandbox " +
        "(CLI one-shot: no window, no untrusted content; the sandbox would " +
        "guard nothing)\n"
    );
  }

  const child = spawn(electron, [...ozone, ...flagArgs], { stdio: "inherit" });
  child.on("exit", (code, signal) => {
    if (signal) process.kill(process.pid, signal);
    else process.exit(code == null ? 1 : code);
  });
  for (const sig of ["SIGINT", "SIGTERM", "SIGHUP"]) {
    process.on(sig, () => {
      try {
        child.kill(sig);
      } catch (_) {}
    });
  }
}

if (require.main === module) run();
