// workbench-desktop — preload bridge (Phase 7, Task 7.2).
//
// window.workbenchDesktop is the only surface the web build uses to talk to
// the shell. The web build sends the active profile's token as the
// Authorization header on its /api/ REST calls (getToken); the WS upgrade
// header is injected by the shell (main process webRequest) because a
// browser WebSocket cannot carry custom headers. No bridge (plain browser)
// means no token and no header — byte-identical to the local same-origin
// behavior. The token is never written to localStorage, never placed in a
// URL, never logged.

"use strict";

const { contextBridge, ipcRenderer } = require("electron");

contextBridge.exposeInMainWorld("workbenchDesktop", {
  version: "0.2.0",
  mode: "local",
  // The active profile's bearer token, or null (no active profile / local
  // mode). The web build sends it as the Authorization header on /api/ REST
  // calls only when non-null.
  getToken: () => ipcRenderer.invoke("desktop:get-token"),
  // The profile store (7.3): the settings screen's surface. The token is
  // never returned to the renderer — only the token_ref and the pin
  // (server_id + tls_fingerprint).
  listProfiles: () => ipcRenderer.invoke("desktop:list-profiles"),
  createProfile: (args) => ipcRenderer.invoke("desktop:create-profile", args),
  editProfile: (args) => ipcRenderer.invoke("desktop:edit-profile", args),
  deleteProfile: (name) => ipcRenderer.invoke("desktop:delete-profile", name),
  setActiveProfile: (name) =>
    ipcRenderer.invoke("desktop:set-active-profile", name),
  // Native notifications (7.4): fire-and-forget to the main process, which
  // owns the OS notification (the renderer cannot raise one). Payload is
  // {kind: "held_step"|"done"|"error"|"needs_you", threadId, title, detail} — no token,
  // no secrets (the notification is visible on the desktop).
  notify: (payload) => ipcRenderer.send("desktop:notify", payload),
  // Tray status (Linux desktop): the web build reports what is waiting on the
  // operator; the main process owns the tray icon (cool phosphor by default,
  // warm ember while needsYouCount > 0 or mood === "needs_you"). Payload is
  // {needsYouCount: number, mood?: "asleep"|"working"|"done"|"needs_you"|
  // "unwell", label?: string} — validated and bounded in the main process; no
  // token, no secrets (the tooltip is visible on the desktop).
  setTrayStatus: (status) => ipcRenderer.send("desktop:set-tray-status", status),
  // Open folder (Task 9.7): the git panel's worktree-folder request. The
  // main process owns the OS call (and the local-mode gate); the renderer
  // gets "" or the error string back.
  openPath: (target) => ipcRenderer.invoke("desktop:open-path", target),
  // Choose local directory (Wave 3.7 PR 3): narrow native folder picker for
  // local desktop mode only. Returns selected directory path or null.
  chooseDirectory: () => ipcRenderer.invoke("desktop:chooseDirectory"),
});
