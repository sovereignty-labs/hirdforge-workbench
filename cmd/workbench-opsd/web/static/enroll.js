(function () {
  "use strict";
  var btn = document.getElementById("enroll");
  var statusEl = document.getElementById("status");
  function say(m) { statusEl.textContent = m; }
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
      headers: { "Content-Type": "application/json" }, body: JSON.stringify(body)
    }).then(function (r) {
      return r.json().then(function (j) { if (!r.ok) { throw new Error((j.error && j.error.message) || r.status); } return j; });
    });
  }
  var m = /(?:^|&)t=([^&]+)/.exec(location.hash.slice(1));
  var token = m ? decodeURIComponent(m[1]) : "";
  if (!token) { say("Missing enrollment token in the URL fragment."); btn.disabled = true; return; }
  // Remove the token from the address bar / history.
  history.replaceState(null, "", location.pathname);

  btn.addEventListener("click", function () {
    btn.disabled = true;
    post("/enroll/options", { token: token }).then(function (res) {
      var o = res.publicKey;
      say("Touch your security key…");
      return navigator.credentials.create({ publicKey: {
        rp: o.rp,
        user: { id: b64uToBuf(o.user.id), name: o.user.name, displayName: o.user.displayName },
        challenge: b64uToBuf(o.challenge),
        pubKeyCredParams: o.pubKeyCredParams,
        timeout: o.timeout,
        attestation: o.attestation,
        authenticatorSelection: o.authenticatorSelection,
        excludeCredentials: o.excludeCredentials.map(function (c) { return { type: c.type, id: b64uToBuf(c.id) }; })
      }});
    }).then(function (cred) {
      var r = cred.response;
      return post("/enroll/finish", {
        token: token, rawId: bufToB64u(cred.rawId),
        clientDataJSON: bufToB64u(r.clientDataJSON),
        authenticatorData: bufToB64u(r.getAuthenticatorData()),
        publicKey: bufToB64u(r.getPublicKey()),
        publicKeyAlgorithm: r.getPublicKeyAlgorithm()
      });
    }).then(function () { say("Enrolled. You can close this tab."); })
      .catch(function (e) { say("Enrollment failed: " + e.message); btn.disabled = false; });
  });
})();
