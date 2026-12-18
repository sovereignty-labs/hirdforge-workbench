# Security Policy

This document describes Workbench's security architecture and how to report
security issues responsibly.

## Reporting a vulnerability

Email **security@sovereignty-labs.com** with a description, reproduction
steps, and impact assessment. Please do not open a public issue for anything
that could put user deployments at risk. We aim to acknowledge reports within
a few business days and will coordinate disclosure timing with the reporter.

## Authentication

- **Passwords** are hashed with **Argon2id** (`m=65536, t=3, p=2`, unique
  16-byte salt per account) in `pkg/auth`.
- **TOTP** two-factor authentication and **OIDC** single sign-on are supported
  alongside local accounts. Session cookies are `HttpOnly` + `Secure`, state
  changes are CSRF-protected with per-session tokens, and WebSocket handshakes
  are origin-gated (default-deny unless the origin matches the Host header or
  an explicit allowlist).

## Secrets at rest

Secrets the operator supplies (API keys, tokens, secret env values for tools)
are encrypted with **AES-256-GCM** before being written to the SQLite store
(`pkg/auth/secrets.go`). The encryption key lives outside the database file.
Secret values are redacted from logs, tool transcripts, and API responses; a
request references a secret only by an opaque reference ID, never by value.

## Tool execution sandbox

- The default **`host` ExecRunner** executes tool commands as the dedicated
  service user with a fixed environment (no inherited credentials), bounded
  output, per-call timeouts, and a denylist of unsafe working directories and
  destructive commands.
- The **`docker` ExecRunner** executes tool commands inside a throwaway
  container: no host mounts beyond the thread worktree, no network by default,
  resource limits, and a read-only root filesystem where feasible.
- Elevated host commands (outside the sandbox) are never auto-approved: they
  require an explicit operator confirmation on a separate ops console with its
  own WebAuthn/passkey identity, hold a short-lived request ID, and every
  elevation is audited.

## Design iframe CSP

The Design panel renders AI-generated HTML in an iframe with
`sandbox="allow-scripts"` and a strict content-security-policy that blocks
network access, form submission, top-level navigation, and popups. The iframe
origin is isolated from the main app; the host page and the iframe share no
cookies or storage. Generated HTML is treated as untrusted input throughout.

## Telemetry

**Zero telemetry.** Workbench makes no outbound analytics, crash-reporting, or
phone-home calls. The only outbound network activity is what the operator
explicitly configures (inference endpoints, git remotes, OIDC providers,
voice endpoints).

## Threat model: single host vs containers

Honest scoping matters:

- **Single-host deployment** (the default): the server process and the
  operators' tool sessions share one Linux host. The `host` ExecRunner is a
  convenience/denylist layer, **not** a security boundary — anyone with
  access to a session can run arbitrary code as the service user. Protect the
  host itself (disk encryption, firewalling, no public binds).
- **Container deployment** (`deploy/oss/`): when Workbench runs as its own
  container with the `docker` ExecRunner, tool commands are isolated from the
  server process and the host by the container runtime. This is the supported
  hardened posture for untrusted or multi-user deployments.

In both postures, the trust boundary is the authenticated session: an attacker
who steals a session token, an unencrypted secret-ref, or an ops-console
passkey can act as the operator. Treat database backups and the encryption key
with the same care as credentials.

## The Cage — Live Red-Team Verification Scorecard

Workbench ships an automated, disposable red-team harness (**The Cage**) plus
permanent `-race`-safe adversarial test suites so security boundaries are
verified continuously rather than once on paper:

- **Live Docker Cage** (`deploy/oss/docker-compose.cage.yml` +
  `scripts/cage-redteam.sh`): boots a disposable container bound only to
  loopback HTTPS (`127.0.0.1:18089`) with a synthetic read-only canary mounted
  outside `/data` and every workspace, fires real HTTP/WebSocket probes against
  the running binary, and tears down cleanly (**10 PASS / 0 FAIL / 0 SKIP**).
- **Permanent CI red-team suites** (run under `go test -race`):
  - `pkg/sandbox/cage_redteam_test.go` — Docker ExecRunner mount denylist,
    symlink/dangling/loop mount smuggling, hardening flags (`--cap-drop=ALL`,
    `no-new-privileges`, `--read-only`, `--network none`, non-root), env
    scrubbing, and ephemeral container canary isolation.
  - `pkg/tools/cage_redteam_test.go` — traversal and symlink-escape attacks
    across `read`, `write`, `edit`, `grep`, and `glob`, HTTP/browser SSRF &
    scheme allow-listing, `git-clone` flag/destination injection, and child-env
    secret scrubbing.
  - `cmd/workbench-server/cage_redteam_test.go` — 12 end-to-end HTTP/WebSocket
    adversarial vectors against the full server middleware stack.

| Surface | Vectors verified | Result |
| --- | --- | --- |
| Auth, setup & RBAC | Unauthenticated `/api/v1/*` & `/events` WS (401), concurrent setup race & re-run (1×201 / 409), viewer/member `/users` denial (403), admin owner-create/delete denial (403), last-active-owner lockout & mutual-delete race, disabled-user cookie instant revocation (401) | Blocked |
| CSRF & CSWSH | Cookie-authed `POST` without valid `X-CSRF-Token` on `/projects`, `/users`, `/auth/pair/create`, `/auth/logout`, `/auth/totp/enroll` (403 single JSON object); cross-origin WS `/events` upgrade (403) | Blocked |
| TOTP, OIDC & phone pairing | TOTP strip without password or current OTP (403); OIDC local-username collision (409) & tampered `nonce` (403); `/pair` HTML + script-free QR `<svg>` + single-use `#token=` redeem (`HttpOnly; SameSite=Strict`) + replay (401) | Blocked |
| Sandbox & tool containment | Docker `ValidateMountPath` & hardening flags; symlink-aware containment on `read`, `write`, `edit`, `grep`, `glob`; browser `file:`/`javascript:`/`data:` scheme rejection; `ChildEnv` secret scrubbing | Blocked |
| SSRF, webhooks & input bounds | HTTP & voice dial-time cloud-metadata (`169.254.169.254`) block + cross-host redirect refusal (>1.5 KiB 200 OK STT transcript preserved intact); webhook HMAC replay-window bypass with stale signed body + fresh unsigned header (401); attachment traversal (`../../../etc/passwd` → 400), git `base_ref` flag injection (`--upload-pack=id` → 400), >4 MiB JSON body (413); design artifact HTML CSP + `nosniff` | Blocked |

### Real finding caught and fixed during The Cage audit

- **`pkg/tools` `read` symlink-escape containment**: On the initial Cage run,
  `write`, `edit`, `grep`, and `glob` all refused an in-worktree symlink
  pointing to a sibling canary outside the workspace
  (`ws-link -> ../canary/host-secret.txt`), while `read` relied on lexical
  containment only and followed the link, returning the canary bytes. `read`
  was hardened to enforce symlink-aware containment (`resolvePathInRoots` /
  `filepath.EvalSymlinks`) matching all other workspace file tools — blocking
  escaping symlinks while preserving legitimate in-worktree symlinks and
  explicitly allowed extra roots — and pinned in
  `pkg/tools/cage_redteam_test.go`.

### VulnHunter Adversarial Audit & RBAC Scope Note

- **VulnHunter forward taint audit**: Following The Cage verification, a full
  attacker-first **VulnHunter** forward taint review across Injection,
  Navigation/SSRF, and Auth/RBAC/OIDC/CSRF/WebSocket/Concurrency classes
  completed with **0 confirmed exploitable findings**. Sliding-window rate
  limiting (`20` attempts / `60s` per remote IP + username → `429 Too Many
  Requests`) was added on `POST /api/v1/auth/login` and
  `POST /api/v1/auth/totp/verify` as defense-in-depth against online guessing.
- **Multi-user RBAC scope**: Multi-user RBAC currently enforces
  **workspace-level roles** (`owner`, `admin`, `member`, `viewer`) across
  shared projects and server settings. Fine-grained per-project ACL isolation
  is on the post-alpha roadmap.
