# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [0.1.0-alpha] - Unreleased

Initial public alpha of Workbench: a self-hosted control room for coding
agents. One Go binary serves a web console where every conversation is a
thread with its own git worktree, an agent working inside it, and held-step
approval for anything that reaches outside the worktree.

### Added

- **Single-binary architecture.** One Go binary serves the API, WebSocket
  event stream, and the embedded web UI; all state lives in a single SQLite
  file, so a restart recovers threads, transcripts, held steps, and child
  tasks.
- **Multi-tile Stage.** A tiled live view of threads and sessions with
  per-tile attention states, so you can watch many agents at once.
- **Native Go local-GPU harness** against any OpenAI-compatible endpoint
  (Ollama, llama.cpp, vLLM, LM Studio, or your own gateway), plus external
  agent CLIs over the Agent Client Protocol: **Claude Code, OpenCode, Codex
  CLI, Gemini CLI, and Antigravity**.
- **Universal Git Forges.** Pull-request tooling for **GitHub, Gitea,
  Forgejo, and GitLab** with per-host tokens that are only ever sent to the
  host you name.
- **Model and tool presets.** **10 LLM presets** (cloud and local endpoints)
  and **11 MCP server presets** ship out of the box.
- **Multi-user authentication.** First-run owner setup, Argon2id password
  hashing, TOTP two-factor authentication, OIDC/SSO, four-role RBAC
  (owner/admin/member/viewer), and AES-256-GCM sealed secrets — no raw
  secret bytes ever enter the database.
- **Pluggable command sandbox.** ExecRunner abstraction with `host` (Landlock
  on Linux) and `docker` (hardened per-user container) modes.
- **Voice.** Cloud speech-to-text and text-to-speech (OpenAI, Groq Whisper,
  ElevenLabs) alongside local Whisper / Kokoro / Speaches endpoints.
- **Secure remote access.** Tailscale HTTPS integration and phone QR pairing
  for microphone access and PWA install.
- **Packaging.** Arch Linux / Omarchy AUR package (`hirdforge-workbench-bin`)
  and GoReleaser v2 releases (static binaries for linux/darwin amd64/arm64,
  multi-arch container images).
- Self-hosting documentation: Docker Compose, single binary + systemd, AUR,
  zero-local-GPU and local-GPU setups, OIDC/SSO, and phone access
  ([docs/SELF_HOSTING.md](docs/SELF_HOSTING.md)).

[0.1.0-alpha]: https://github.com/sovereignty-labs/hirdforge-workbench/releases
