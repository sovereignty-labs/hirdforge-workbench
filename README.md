# Hirdforge Workbench

> **Run your AI coding agents side by side. Give each its own workspace.
> Watch them work, take over when needed, and put recurring work on autopilot.**
> *Your models. Your machine. Your workflow.*

Hirdforge Workbench is a zero-telemetry, single-binary Go + SQLite self-hosted
control plane for coding agents. Every conversation is a thread with its own
git worktree and branch; the Stage tiles live threads side-by-side so you can
watch, steer, and take over in real time. Persistent scheduled agents
(**Tomtes**) handle recurring chores, and everything — state, secrets, git
history — lives on hardware you own.

[![Hirdforge Workbench — tiled parallel coding agent worktrees](https://sovereignty-labs.com/videos/workbench.jpg)](https://sovereignty-labs.com/workbench/)

*Watch the [90-second walkthrough and local voice demo](https://sovereignty-labs.com/workbench/) (no login required).*

> Status: alpha — used daily internally at Sovereignty Labs, released under Apache-2.0.
> You may hit rough edges or bugs we haven't seen yet — please report them, and read
> [SECURITY.md](SECURITY.md) before exposing it to a network.

## What you get

- **Multi-tile Stage with human takeover.** Every thread runs in its own git
  worktree; tile the Stage, watch several agents at once, click in and take
  over the keyboard whenever you want.
- **Native local-model harness.** A Go agent loop tuned for local GPUs:
  batched edits, KV-prefix-stable prompts, `todo` checklists, pre-PR
  `.workbench/verify.yaml` gates, read-only `review` worktrees, and a harness
  Telemetry Scorecard. No API wrapper, no cloud required.
- **External agent CLIs over ACP.** First-class drivers for Codex CLI, Claude
  Code (via `claude-agent-acp`), OpenCode, and Antigravity, over the Agent
  Client Protocol — using your own installs, logins, and API keys.
- **Tomtes: recurring work on autopilot.** Named, role-based agents with
  schedules, autonomy levels, and inspectable soul instructions. See
  [docs/TOMTE_RECIPES.md](docs/TOMTE_RECIPES.md) for five ready-to-use recipes.
- **Universal git forges + 1-click MCP catalog.** Works with GitHub,
  Gitea/Forgejo, and GitLab, and ships ready-to-wire MCP server presets you
  can enable from Settings in one click.
- **Multi-user security.** Argon2id password hashing, TOTP, and OIDC/SSO;
  AES-256-GCM at-rest secrets in an OS-keychain-backed store; and a pluggable
  per-user ExecRunner — `host` for trusted setups, a hardened `docker`
  sandbox for everyone else.
- **Zero-GPU and mobile friendly.** Runs entirely against cloud inference
  when you have no local model, with cloud STT/TTS or local Whisper/Kokoro
  voice, and phone pairing over a QR code. See
  [docs/MOBILE_SETUP.md](docs/MOBILE_SETUP.md).

## Providers & subscriptions (2026 compatibility)

Workbench is a control plane, not a reseller: **it adds no quota and does not
bypass any provider limit.** Whatever plan, subscription, or API key you
already have is the quota you get; requests are subject to your provider's
terms and rate limits exactly as if you used the CLI directly.

| Provider / backend | How you connect | Notes |
|---|---|---|
| **Local OpenAI-compatible** (`llama.cpp`, vLLM, Ollama, LM Studio) | Built-in native harness, any OpenAI-compatible base URL | Zero cloud required; the native Go agent talks to your local server directly |
| **Codex CLI** (`codex-cli`) | ChatGPT plan sign-in or `OPENAI_API_KEY` | Run under the ACP driver with your existing login/key |
| **Antigravity** (`antigravity`) | Google AI plan / Antigravity CLI (ACP) | Google moved consumer Gemini CLI account access to the Antigravity CLI; Workbench drives Antigravity over ACP (`agy`) |
| **Claude Code** (`claude-code`) | Official Claude Code CLI / Anthropic API | Via `claude-agent-acp`; you bring your own unmodified CLI and key, subject to Anthropic's terms |
| **OpenCode** (`opencode`) | Multi-provider CLI adapter | Configure providers inside OpenCode; Workbench drives the CLI |

No table row promises extra quota, shared subscriptions, or workarounds of
provider limits — that is not something any control plane can honestly offer.

## Platform & isolation boundaries (honestly)

Every thread gets its own git worktree and branch. What that means for
isolation depends on the platform, and Workbench says so plainly:

- **Linux (kernel 5.13+):** OS-level containment. External agent harnesses run
  under a **Landlock** filesystem sandbox inside their worktree, on top of the
  policy layer.
- **Windows & macOS:** isolated git worktrees organize and protect your main
  branch — agents never touch your checked-out tree — but this is **not** a
  kernel security sandbox. For containment there, run the `docker` ExecRunner.
- **All platforms:** every tool call is classified free / held / denied by
  policy, and held steps wait for your explicit approval.

**Zero telemetry ≠ zero network.** Workbench sends zero analytics, crash
reports, or phone-home calls of its own. But any external model provider you
choose communicates with that provider — an API call to a cloud model, or an
ACP harness using your cloud login, leaves your machine by design. Local
models on local endpoints are the fully-offline path.

## Free Forever

Workbench is and stays **free forever**, backed by the repository license:

- Desktop app and web UI, core orchestration, local **and** external
  providers — all included, no paid tier.
- Unlimited personal projects, threads, and sessions.
- The multi-tile Stage, Tomtes, and self-hosting.
- Commercial use permitted.
- Full data export: your state is one SQLite file plus git worktrees you can
  copy, back up, or walk away with at any time.

See [LICENSE](LICENSE). Nothing is gated behind money.

## Install

### Windows — desktop app (`.msi` or portable ZIP)

Grab the latest release from
[GitHub Releases](https://github.com/sovereignty-labs/hirdforge-workbench/releases):

- **Installer (recommended):** `Hirdforge-Workbench-vX.Y.Z-alpha-x64.msi` —
  per-user install, no admin prompt, Start Menu shortcut.
- **Portable ZIP:** `hirdforge-workbench-X.Y.Z-alpha-windows-amd64.zip` —
  unzip and double-click `Hirdforge Workbench.exe`.
- **Server-only one-liner:** install just `workbench-server.exe` (no desktop
  app) from PowerShell 5.1+/7+:

  ```powershell
  # Version-pinned (drop the VERSION line to track the latest release):
  $env:VERSION = "v0.1.0-alpha"
  irm https://raw.githubusercontent.com/sovereignty-labs/hirdforge-workbench/main/scripts/install.ps1 | iex
  ```

The desktop app spawns a local `workbench-server` automatically and connects
to your installed `claude`, `codex`, `opencode`, and `agy` CLIs, or to any API
key / local OpenAI-compatible endpoint you add in Settings.

### Ubuntu / Linux — one-line installer

```sh
# Version-pinned (drop the VERSION line to track the latest release):
VERSION=v0.1.0-alpha \
  curl -fsSL https://raw.githubusercontent.com/sovereignty-labs/hirdforge-workbench/main/scripts/install.sh | sh
"$HOME/.local/bin/workbench-server" --open
```

macOS uses the same script. Add `~/.local/bin` to your `PATH` if you want the
bare command: `export PATH="$HOME/.local/bin:$PATH"`.

### Docker

```sh
git clone https://github.com/sovereignty-labs/hirdforge-workbench.git && cd hirdforge-workbench
docker compose -f deploy/oss/docker-compose.yml up -d --build
docker compose -f deploy/oss/docker-compose.yml exec workbench cat /data/.workbench-token
```

Open <https://127.0.0.1:7777>, accept the self-signed certificate warning,
and paste the token. The image is built for **linux/amd64** only for now; on
Apple Silicon use the one-line installer or `--platform linux/amd64`.
Self-hosting details (HTTPS, reverse proxy, phone pairing):
[docs/SELF_HOSTING.md](docs/SELF_HOSTING.md).

### Unsigned alpha builds — verify the download

Alpha builds are **unsigned**, so Windows SmartScreen may show "Windows
protected your PC" (More info → Run anyway) and macOS may quarantine the
binary. Every release ships SHA-256 checksums: `checksums-windows-desktop.txt`
for the Windows `.msi` and portable `.zip` from the Windows desktop job, and
`checksums.txt` for the server archives from GoReleaser; verify before you run
anything:

```sh
sha256sum -c checksums.txt --ignore-missing        # Linux server archives
shasum -a 256 -c checksums-windows-desktop.txt     # Windows .msi / portable .zip
```

## First 2 minutes

1. **Connect a model.** Run the server (`workbench-server --open`), click
   **Connect your AI** on the home screen, and add what you have: a cloud API
   key, a signed-in CLI Workbench detects automatically, or a local
   OpenAI-compatible endpoint (Ollama, llama.cpp, vLLM, LM Studio) under
   **Local / Self-Hosted**.
2. **Add a repo.** Create a project, point it at a git repository, and pick a
   base branch. Each thread gets its own worktree off it.
3. **Complete your first task.** Start a chat (or a thread in the project),
   give it a small real task — "fix the typo in this README" works well — and
   watch the agent edit, run its checks, and commit in its own worktree.
4. **Inspect the receipt.** Open the thread's `TurnReceipt` to see exactly
   what the agent did — commands, edits, and the diff — and review the diff
   before you merge anything back.

## Upgrading & backup

- **Hotfixes use numeric patch versions** (e.g. `v0.1.1-alpha` on top of
  `v0.1.0-alpha`), so the Windows MSI in-place upgrade path works cleanly:
  run the new installer over the old one, same `UpgradeCode`.
- **Back up before upgrading.** Workbench state is one SQLite file. Stop the
  server (or use SQLite's backup tooling) and copy it — e.g.
  `sqlite3 state.sqlite ".backup backup-$(date +%F).db"` — plus your secrets
  store key. Everything else is git history you already have.
- **Rolling back** is swapping the binary back: keep the previous release
  archive around and restore the database snapshot if schemas changed.

## What frustrated you?

Alpha means rough edges, and we would rather hear about them loudly:

- **Bugs & rough edges:** [GitHub Issues](https://github.com/sovereignty-labs/hirdforge-workbench/issues)
- **Ideas & show-and-tell:** [GitHub Discussions](https://github.com/sovereignty-labs/hirdforge-workbench/discussions)
- **Anonymous 5-question feedback** (zero telemetry, no login):
  <https://sovereignty-labs.com/feedback>
- **Security issues:** privately, per [SECURITY.md](SECURITY.md) — never a
  public issue.

## Security, in one paragraph

A loopback bind with no token serves the API unauthenticated — fine on a
single-user machine. A non-loopback bind is refused unless both a token and a
TLS certificate are configured. Every tool call is classified free / held /
denied by policy; external agent CLIs run inside their worktree (Landlock
sandbox on Linux); secrets are entered through a private prompt, held in the
keychain, and redacted from command output. `unmanaged` mode is consent, not
containment — use it only for work you would let run unattended in your own
shell. See [SECURITY.md](SECURITY.md) for the full model.

## Try the red-team battery

A disposable sandbox and an automated attack suite ship in the box, so you
can verify the security claims instead of trusting them:

```sh
docker compose -f deploy/oss/docker-compose.cage.yml up -d --build
scripts/cage-redteam.sh            # defaults to https://127.0.0.1:18089
```

The Cage container publishes nothing but loopback, mounts a synthetic canary
file outside every workspace, and exits with a PASS/FAIL table: unauthenticated
API access, cross-origin WebSocket hijacking, attachment path traversal,
oversized bodies, git flag injection, artifact CSP, and canary-leak probes.

## Development

```sh
go build -o workbench-server ./cmd/workbench-server
./workbench-server                # http://127.0.0.1:7777
```

Requires Go (the version in `go.mod` or newer) and git. The built web UI is
committed and embedded, so Node is only needed to change it.

## License & support

Apache-2.0 — see [LICENSE](LICENSE). Copyright Sovereignty Labs.

Questions, ideas, and show-and-tell live in
[GitHub Discussions](https://github.com/sovereignty-labs/hirdforge-workbench/discussions).
If Workbench saves you time — or you need hosting, tuning, or integration
help — reach out about consulting through the repository page or at
<https://sovereignty-labs.com>.