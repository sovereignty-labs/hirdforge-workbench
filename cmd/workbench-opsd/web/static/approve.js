(function () {
  "use strict";
  var id = document.body.getAttribute("data-request-id");
  var statusEl = document.getElementById("status");
  var approve = document.getElementById("approve");
  var reject = document.getElementById("reject");
  if (!approve) { return; }

  function say(msg) { statusEl.textContent = msg; }
  function b64uToBuf(s) {
    s = s.replace(/-/g, "+").replace(/_/g, "/");
    while (s.length % 4) { s += "="; }
    var bin = atob(s), a = new Uint8Array(bin.length);
    for (var i = 0; i < bin.length; i++) { a[i] = bin.charCodeAt(i); }
    return a.buffer;
  }
  function bufToB64u(buf) {
    var a = new Uint8Array(buf), s = "";
    for (var i = 0; i < a.length; i++) { s += String.fromCharCode(a[i]); }
    return btoa(s).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  }
  function post(path, body) {
    return fetch(path, {
      method: "POST", credentials: "omit", cache: "no-store",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body || {})
    }).then(function (r) {
      return r.json().then(function (j) { if (!r.ok) { throw new Error((j.error && j.error.message) || r.status); } return j; });
    });
  }
  function busy(b) { approve.disabled = b; reject.disabled = b; }

  approve.addEventListener("click", function () {
    busy(true);
    say("Requesting challenge…");
    post("/r/" + encodeURIComponent(id) + "/challenge").then(function (opt) {
      say("Touch your security key…");
      return navigator.credentials.get({ publicKey: {
        challenge: b64uToBuf(opt.challenge),
        rpId: opt.rpId,
        timeout: opt.timeout,
        userVerification: opt.userVerification,
        allowCredentials: opt.allowCredentials.map(function (c) { return { type: c.type, id: b64uToBuf(c.id) }; })
      }});
    }).then(function (cred) {
      var r = cred.response;
      return post("/r/" + encodeURIComponent(id) + "/approve", {
        id: cred.id, rawId: bufToB64u(cred.rawId),
        clientDataJSON: bufToB64u(r.clientDataJSON),
        authenticatorData: bufToB64u(r.authenticatorData),
        signature: bufToB64u(r.signature),
        userHandle: r.userHandle ? bufToB64u(r.userHandle) : ""
      });
    }).then(function () {
      say("Confirmed. You can close this tab; Workbench will now run the command.");
    }).catch(function (e) { say("Not confirmed: " + e.message); busy(false); });
  });

  reject.addEventListener("click", function () {
    busy(true);
    post("/r/" + encodeURIComponent(id) + "/reject", { reason: "rejected on ops console" })
      .then(function () { say("Rejected."); })
      .catch(function (e) { say("Reject failed: " + e.message); busy(false); });
  });
})();
