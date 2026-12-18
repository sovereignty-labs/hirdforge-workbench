// workbench-desktop — the token home (Phase 7, Task 7.2).
//
// The token's only two destinations are RAM and the OS keychain (Electron
// safeStorage) — never plaintext-on-disk. This is the house pattern, carried
// over from the server's bearer issuance (Phase 6 stop-and-ask #1: "env-only-
// forever and plaintext-secret-file both refused"; the TASK4_4 donor §3c:
// "keychain-unavailable REFUSES — never plaintext-on-disk"; the server's
// resolveToken: "the token's only two destinations are RAM and the OS
// keychain — there is no plaintext-on-disk path").
//
// When safeStorage is available (a keychain-bearing OS), the token persists in
// safeStorage and the profile's token_ref is the keychain account (a hex id).
// When safeStorage is unavailable (no OS keychain — this sandbox), the token is
// RAM-only via the WB_DESKTOP_TOKEN env var and the profile's token_ref is the
// sentinel "env"; it is never written to disk. The Phase 6 walkthrough used
// exactly this env path for the server's token in this same sandbox, pinning
// the keychain path with a unit test instead of demonstrating it live.
//
// safeStorage and the env are injected so the two paths are unit-testable
// without the Electron runtime (the sandbox has no OS keychain, so the real
// safeStorage is unavailable here).

"use strict";

const fs = require("fs");
const path = require("path");
const crypto = require("crypto");

// The sentinel token_ref for the RAM-only (env) home.
const ENV_TOKEN_REF = "env";
// The env var that carries the RAM-only token (read at launch, never persisted).
const ENV_TOKEN_VAR = "WB_DESKTOP_TOKEN";

function tokenPath(userData, tokenRef) {
  return path.join(userData, "tokens", tokenRef);
}

// Store the token for a profile. Returns { entry, persisted }:
//   entry     — the profile entry ({name, url, token_ref, ca?}) to record.
//   persisted — true when the token went to safeStorage; false when it is
//               RAM-only via env (no OS keychain). The token is never written
//               to disk in the false case.
// safeStorage: the Electron safeStorage (or a fake in tests).
function storeToken({ safeStorage, userData, name, url, token, ca }) {
  if (safeStorage.isEncryptionAvailable()) {
    const tokenRef = crypto.randomBytes(16).toString("hex");
    const enc = safeStorage.encryptString(token);
    fs.mkdirSync(path.join(userData, "tokens"), { recursive: true });
    fs.writeFileSync(tokenPath(userData, tokenRef), enc, { mode: 0o600 });
    const entry = { name, url, token_ref: tokenRef };
    if (ca) entry.ca = ca;
    return { entry, persisted: true };
  }
  // No OS keychain: never plaintext-on-disk. RAM-only via env.
  const entry = { name, url, token_ref: ENV_TOKEN_REF };
  if (ca) entry.ca = ca;
  return { entry, persisted: false };
}

// Delete the token for a profile (deleteProfile / editProfile re-store). The
// env home has nothing on disk to delete; the safeStorage home removes the
// encrypted blob. Never throws (a missing blob is already gone).
function deleteToken({ userData, profile }) {
  if (!profile) return;
  if (profile.token_ref === ENV_TOKEN_REF) return; // RAM-only: nothing on disk
  try {
    fs.unlinkSync(tokenPath(userData, profile.token_ref));
  } catch (_) {}
}

// Read the active profile's token. Returns the token string, or null.
// safeStorage: the Electron safeStorage (or a fake in tests).
// env: the process env (or a fake in tests) — the RAM-only home.
function readToken({ safeStorage, userData, profile, env }) {
  if (!profile) return null;
  if (profile.token_ref === ENV_TOKEN_REF) {
    return (env && env[ENV_TOKEN_VAR]) || null;
  }
  try {
    const buf = fs.readFileSync(tokenPath(userData, profile.token_ref));
    return safeStorage.decryptString(buf).toString();
  } catch (_) {
    return null;
  }
}

module.exports = {
  storeToken,
  readToken,
  deleteToken,
  ENV_TOKEN_REF,
  ENV_TOKEN_VAR,
};
