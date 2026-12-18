// T2.5 DOM pass for the new web/ shell served by cmd/workbench-server.
// The spec manages its own server + stub model lifecycle, so there is no
// webServer entry here.
const { defineConfig } = require("@playwright/test");

const executablePath = process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH || undefined;

module.exports = defineConfig({
  testDir: "./tests",
  testMatch: [
    "workbench-shell.spec.js",
    "workbench-approval.spec.js",
    "workbench-rail.spec.js",
    "workbench-gitpanel.spec.js",
    "workbench-activity.spec.js",
    "workbench-settings.spec.js",
    "workbench-polish.spec.js",
    "workbench-harness.spec.js",
    "workbench-optimistic.spec.js",
    "workbench-companions.spec.js",
    "workbench-themes-settings.spec.js",
    "workbench-loops-automations.spec.js",
    "workbench-packs.spec.js",
    "workbench-phase5-swarm.spec.js",
    "workbench-phase6-composer-presets.spec.js",
    "workbench-phase7-squad-handoff.spec.js",
    "workbench-phase8-apply-and-delegate.spec.js",
    "workbench-phase9-diff-apply-all.spec.js",
    "workbench-host-exec.spec.js",
    "workbench-four-modes.spec.js",
    "workbench-tomte-autotile.spec.js",
    "workbench-mobile.spec.js",
    "workbench-oss-chat-voice.spec.js",
    "workbench-oss-auth-rbac-pairing.spec.js",
    "workbench-oss-catalog-onboarding.spec.js",
    "workbench-geometry-qa.spec.js",
  ],
  timeout: 90000,
  // fullyParallel stays false so tests within one spec file still share that
  // file's beforeAll server sequentially; different spec files run
  // concurrently across workers (each spec owns unique ports + temp dirs, so
  // there is no cross-file state to race on).
  fullyParallel: false,
  workers: process.env.PLAYWRIGHT_WORKERS
    ? Number(process.env.PLAYWRIGHT_WORKERS)
    : process.env.CI
      ? 4
      : 2,
  retries: 0,
  reporter: "list",
  use: executablePath
    ? { launchOptions: { executablePath, args: ["--no-sandbox"] } }
    : {},
});
