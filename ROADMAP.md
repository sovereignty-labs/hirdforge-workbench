# Hirdforge Roadmap

One engine. Every surface. You own the machine it runs on.

The Hirdforge Engine is a single-binary Go service with an embedded SQLite
store that carries the whole platform: authentication (OIDC + RBAC), the
Sandbox/Cage isolation layer, tool policy, voice (STT/TTS), Tomtes
(standing role-based agents), schedules, shareable sandboxed widgets, and
the HTTP/WebSocket API. Every Hirdforge surface — desktop, mobile, TUI, and
Edition Packs — is a client of that one engine. We never fork the codebase;
we grow the engine and point new surfaces at it.

## v0.1 – v0.2 — Hirdforge Workbench (now)

The self-hosted agentic workbench: threads, sessions, and a web console that
run your coding agents on your own hardware.

- **Frictionless multi-provider onboarding.** Point Workbench at any
  OpenAI-compatible endpoint, a local model lane, or a hosted provider —
  guided setup, no YAML archaeology.
- **Desktop + mobile voice.** Talk to your sessions; STT/TTS run locally when
  you want them to.
- **NBR wire-byte optimization.** Leaner protocol framing for slower links and
  metered connections.
- **Native binaries for Linux, macOS, and Windows.** GoReleaser ships
  `linux/amd64`, `linux/arm64`, `darwin/universal-arm64`, and
  `windows/amd64` (`workbench-server.exe` in a zip), plus the Electron-based
  desktop shell for Windows installers. A CI cross-compile gate keeps Windows
  from ever regressing.
- **Universal forges + Docker Cage.** GitHub, Gitea, and friends, with agents
  running inside the cage — least privilege, no surprises.

## v0.3 — Hirdforge Core & Mobile

The engine gets its own front doors.

- **Importable `pkg/engine/`.** The auth, sandbox, policy, voice, Tomte, and
  schedule packages formalize into an importable engine module with a versioned
  Edition Pack manifest — build your own surface on Hirdforge without vendoring
  our server.
- **Hirdforge Core.** A lightweight Go Bubble Tea TUI client: voice chat, live
  GPU sub-lane telemetry, and your Tomtes — runs anywhere Go runs, including a
  headless box over SSH.
- **Native Android client (Tauri 2 APK).** The full workbench on your phone.
  iOS follows community demand.

## v0.4 — Edition Packs on the Same Engine

Product verticals built as Edition Packs — manifests over the one engine, no
forks, one upgrade path.

### Hirdforge Purple — security operations & research

A scope-caged red/blue teaming and research harness:

- **Explicit target-scope manifests** enforced at the sandbox layer — the
  engine refuses to run anything outside the declared scope, not on trust.
- **Hash-chained evidence and replay logs.** Every action lands in a
  tamper-evident chain you can replay.
- **Paired VulnHunter & blue-team detection Tomtes** that work the same scope
  from opposite sides.
- **First-class local uncensored model lanes** for research workloads that
  hosted providers won't serve.

### Hirdforge Office — sovereign knowledge work

A local-first + cloud-capable knowledge-work suite:

- **Zero-git document workspaces.** Markdown, PDF, DOCX, and spreadsheets in
  first-class editing surfaces — no repo ceremony for a document.
- **Voice-first briefings & Tomtes.** Your morning briefing, dictated and
  assembled by standing agents.
- **Cited-RAG / grounded knowledge integration (Groundly).** Answers come back
  with verifiable source citations, grounded in documents you control.

## How we sequence

We ship in the open: each version above lands as tagged releases with
checksums, container images, and installer artifacts. Items may move as
community demand dictates — the engine boundary (`pkg/engine/` in v0.3) is the
commitment that matters, because it is what keeps every surface honest to one
codebase.