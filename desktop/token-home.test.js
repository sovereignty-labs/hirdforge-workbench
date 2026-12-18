// workbench-desktop — token-home unit test (Phase 7, Task 7.2).
//
// Pins the two token-home paths (the house pattern: the token's only two
// destinations are RAM and the OS keychain — never plaintext-on-disk):
//
//   1. safeStorage available (a keychain-bearing OS) → the token persists in
//      safeStorage; the profile's token_ref is the keychain account (a hex id,
//      not the "env" sentinel); readToken reads it back.
//   2. safeStorage unavailable (no OS keychain — this sandbox) → the token is
//      RAM-only via the WB_DESKTOP_TOKEN env; the profile's token_ref is the
//      "env" sentinel; the token is NEVER written to disk; readToken reads it
//      from the env (and returns null when the env is absent).
//
// The sandbox has no OS keychain, so the real safeStorage is unavailable here;
// a fake safeStorage (injected) lets both paths be pinned without the Electron
// runtime. This is the desktop's analogue of the Phase 6 walkthrough's
// TestResolveTokenNonLoopbackMintsIntoKeychain (the server's keychain path,
// pinned by unit test because the sandbox has no OS Secret Service).
//
// Run: node token-home.test.js   (or: npm test, in desktop/)

"use strict";

const assert = require("assert");
const fs = require("fs");
const os = require("os");
const path = require("path");

const { storeToken, readToken, ENV_TOKEN_REF, ENV_TOKEN_VAR } = require("./token-home");

// A fake safeStorage. `available` mirrors isEncryptionAvailable(); when false,
// encryptString/decryptString throw exactly like the real one does in this
// sandbox ("Encryption is not available").
function fakeSafeStorage(available) {
  return {
    isEncryptionAvailable: () => available,
    encryptString: (s) => {
      if (!available) throw new Error("Encryption is not available");
      return Buffer.from("enc:" + s);
    },
    decryptString: (buf) => {
      if (!available) throw new Error("Encryption is not available");
      const s = buf.toString();
      if (!s.startsWith("enc:")) throw new Error("not an encrypted blob");
      return Buffer.from(s.slice(4));
    },
  };
}

// Does any file under <userData>/tokens contain `needle`? (The plaintext-on-
// disk check: the secret must never land on disk when safeStorage is absent.)
function tokenOnDisk(userData, needle) {
  const dir = path.join(userData, "tokens");
  if (!fs.existsSync(dir)) return false;
  return fs.readdirSync(dir).some((f) => {
    try {
      return fs.readFileSync(path.join(dir, f), "utf8").includes(needle);
    } catch (_) {
      return false;
    }
  });
}

function main() {
  const userData = fs.mkdtempSync(path.join(os.tmpdir(), "wb-token-home-"));
  try {
    // --- Case 1: safeStorage available → persist (the contract) -----------
    {
      const ss = fakeSafeStorage(true);
      const secret = "s3cret-keychain-token";
      const { entry, persisted } = storeToken({
        safeStorage: ss,
        userData,
        name: "p1",
        url: "https://a:1",
        token: secret,
        ca: "CA-PEM",
      });
      assert.strictEqual(persisted, true, "available: the token must persist");
      assert.notStrictEqual(
        entry.token_ref,
        ENV_TOKEN_REF,
        "available: token_ref is the keychain account, not the env sentinel"
      );
      assert.strictEqual(entry.ca, "CA-PEM", "available: the CA is recorded");
      // The secret is on disk (encrypted) and readToken reads it back.
      assert.ok(
        fs.existsSync(path.join(userData, "tokens", entry.token_ref)),
        "available: the encrypted blob is on disk"
      );
      assert.strictEqual(
        readToken({ safeStorage: ss, userData, profile: entry, env: {} }),
        secret,
        "available: readToken reads the token back from safeStorage"
      );
    }

    // --- Case 2: safeStorage unavailable → RAM-only via env ---------------
    {
      const ss = fakeSafeStorage(false);
      const secret = "s3cret-ram-only-token";
      const { entry, persisted } = storeToken({
        safeStorage: ss,
        userData,
        name: "p2",
        url: "https://b:2",
        token: secret,
        ca: null,
      });
      assert.strictEqual(
        persisted,
        false,
        "unavailable: the token must NOT persist"
      );
      assert.strictEqual(
        entry.token_ref,
        ENV_TOKEN_REF,
        "unavailable: token_ref is the env sentinel"
      );
      // The load-bearing invariant: never plaintext-on-disk.
      assert.strictEqual(
        tokenOnDisk(userData, secret),
        false,
        "unavailable: the token must not be on disk (no plaintext fallback)"
      );
      // readToken reads from the env (RAM-only).
      assert.strictEqual(
        readToken({
          safeStorage: ss,
          userData,
          profile: entry,
          env: { [ENV_TOKEN_VAR]: secret },
        }),
        secret,
        "unavailable: readToken reads the token from the env"
      );
      // No env → no token (never a fallback to disk).
      assert.strictEqual(
        readToken({ safeStorage: ss, userData, profile: entry, env: {} }),
        null,
        "unavailable: no env token → null (no disk fallback)"
      );
    }

    // --- Case 3: no profile → null (local mode) ---------------------------
    {
      const ss = fakeSafeStorage(true);
      assert.strictEqual(
        readToken({ safeStorage: ss, userData, profile: null, env: {} }),
        null,
        "no profile → null"
      );
    }

    console.log("token-home: all assertions passed");
  } finally {
    fs.rmSync(userData, { recursive: true, force: true });
  }
}

main();
