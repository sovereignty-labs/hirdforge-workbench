# Self-hosting Workbench

A practical operator guide. Workbench is a single Go binary plus a SQLite
database — you can run it on a laptop, a VPS, a home server, or a GPU box.
Pick whichever installation path fits, then wire up models, auth, and phone
access.

All environment variables are prefixed `HIRDFORGE_WORKBENCH_`. The server
binds `127.0.0.1:7777` by default, which requires no configuration at all.
A non-loopback bind is refused at startup unless both a bearer token and a
TLS certificate are configured.

## Environment variables (reference)

| Variable | Meaning |
|---|---|
| `HIRDFORGE_WORKBENCH_HOST` | Interface to bind. Default `127.0.0.1`. |
| `HIRDFORGE_WORKBENCH_PORT` | Port. Default `7777`. |
| `HIRDFORGE_WORKBENCH_DATA_DIR` | State directory (SQLite DB, worktrees, sealed secrets). Must be absolute; default `~/.hirdforge-workbench`. |
| `HIRDFORGE_WORKBENCH_TOKEN` | Bearer token for the API and UI sign-in. Required for any non-loopback bind. |
| `HIRDFORGE_WORKBENCH_TLS_CERT` | TLS certificate file. Both cert and key or neither. |
| `HIRDFORGE_WORKBENCH_TLS_KEY` | TLS private key file. |
| `HIRDFORGE_WORKBENCH_PUBLIC_URL` | Public base URL of this instance (webhook links), e.g. `https://workbench.example.com`, no trailing slash. |
| `HIRDFORGE_WORKBENCH_INFERENCE_URL` | OpenAI-compatible `/v1/chat/completions` base URL (Ollama, vLLM, llama.cpp server, or a hosted provider). |
| `HIRDFORGE_WORKBENCH_INFERENCE_API_KEY` | API key for that endpoint. Leave empty for keyless local endpoints. |
| `HIRDFORGE_WORKBENCH_MODELS` | Comma-separated allowlist of model names sessions may choose. |
| `HIRDFORGE_WORKBENCH_MODEL` | Default model name (must be in `MODELS`). |
| `HIRDFORGE_WORKBENCH_GITEA_HOST` | The one forge host your token is for (GitHub, Gitea, Forgejo, GitLab). |
| `HIRDFORGE_WORKBENCH_GITEA_TOKEN` | Forge token. Only ever sent to the host you name; a token without a host is refused at startup. |
| `HIRDFORGE_WORKBENCH_KEYRING_KEY` | Master key for the AES-256-GCM sealed file keychain (`<data-dir>/secrets.sealed`), for hosts with no OS keychain daemon. Generate with `openssl rand -hex 32`. |
| `HIRDFORGE_WORKBENCH_VOICE_URL` | Local voice proxy (Whisper STT / Kokoro-Speaches TTS). |
| `HIRDFORGE_WORKBENCH_VOICE_STT_API_KEY` | Cloud STT API key (e.g. OpenAI or Groq Whisper). |
| `HIRDFORGE_WORKBENCH_VOICE_STT_MODEL` | Cloud STT model name. |
| `HIRDFORGE_WORKBENCH_VOICE_TTS_API_KEY` | Cloud TTS API key (e.g. OpenAI TTS or ElevenLabs). |
| `HIRDFORGE_WORKBENCH_VOICE_TTS_MODEL` | Cloud TTS model name. |
| `HIRDFORGE_WORKBENCH_VOICE_TTS_PROVIDER` | `openai` (default; also covers Kokoro/Speaches-shaped proxies) or `elevenlabs`. |
| `HIRDFORGE_WORKBENCH_MAX_TOOL_ROUNDS` | Per-turn tool round cap (1–500). |
| `HIRDFORGE_WORKBENCH_SANDBOX_EXTRA_PORTS` | Extra TCP ports sandboxed harnesses may connect to. |
| `HIRDFORGE_WORKBENCH_ALLOW_PRIVATE_NETWORK` | Set to `1` to opt out of the SSRF private-network guards (sessions that legitimately need local/private endpoints). |
| `HIRDFORGE_WORKBENCH_ENV_BANNER` | Optional banner text (e.g. `STAGING`) rendered in the web shell. |

---

## Option 1: Docker Compose

The `deploy/oss/` directory ships a zero-config compose stack (one container,
one named volume `workbench-data` mounted at `/data`, running as uid 1000).
From a fresh machine:

1. Clone the repository:

   ```sh
   git clone https://github.com/sovereignty-labs/hirdforge-workbench.git && cd hirdforge-workbench
   ```

2. Build and start the container in the background:

   ```sh
   docker compose -f deploy/oss/docker-compose.yml up -d --build
   ```

   The first build compiles the image from source (Vite web shell, static Go
   server with the shell embedded, and the runtime image with git and
   Chromium) and takes a few minutes. Running detached (`-d`) keeps your
   terminal free for the next step.

3. Read the generated login token (minted once into `/data/.workbench-token`
   on a fresh volume and never written to container logs):

   ```sh
   docker compose -f deploy/oss/docker-compose.yml exec workbench cat /data/.workbench-token
   ```

4. Open <https://127.0.0.1:7777>, accept the local self-signed certificate
   warning, and paste the token to sign in.

**Platform note:** the published image is built for `linux/amd64` only for
the alpha (`linux/arm64` awaits multi-arch CLI binaries in the Dockerfile).
On Apple Silicon or other ARM64 hosts, use the native `linux/arm64` binary
(`scripts/install.sh`) instead, or force emulation with
`docker pull --platform linux/amd64 ghcr.io/sovereignty-labs/hirdforge-workbench:latest`.

Three security defaults worth knowing (none need manual configuration):

- **The port is published on loopback only** (`127.0.0.1:7777`), so the app
  port is never exposed to your LAN. For LAN/phone access use the Caddy
  overlay below, which terminates real Let's Encrypt TLS.
- **A bearer token and a self-signed TLS certificate are minted once** when
  the container binds a non-loopback interface (the server's D11 gate refuses
  a non-loopback bind without both auth and TLS). On a fresh volume the
  entrypoint stores the token at `/data/.workbench-token` (mode 0600) and the
  cert at `/data/.tls/cert.pem` + `key.pem` (key mode 0600), and reuses both
  on every restart, never re-minted. The token value is never written to the
  container logs. Read the token at any time with
  `docker compose -f deploy/oss/docker-compose.yml exec workbench cat /data/.workbench-token`
  and sign in with it.
- **Saved secrets work out of the box.** A headless container has no OS
  keychain, so when neither `HIRDFORGE_WORKBENCH_KEYRING_KEY` nor
  `HIRDFORGE_WORKBENCH_SECRET_KEY` is supplied, the entrypoint mints a
  persistent random keyring key at `/data/.keychain-key` (mode 0600, on the
  volume, never rotated). Saving a cloud API key in Settings then just works.
  Back the volume up: losing the key loses the stored secrets. A
  user-supplied key always wins.

Every variable in the reference table can be passed through a `.env` file
next to the compose files — with no `.env` at all the server uses its
defaults.

### Automatic HTTPS with Caddy (for phone/PWA access)

Microphone access and PWA install require HTTPS. The overlay below adds
Caddy, which obtains and renews Let's Encrypt certificates automatically:

```sh
cd deploy/oss
cp .env.example .env    # set WORKBENCH_DOMAIN + ACME_EMAIL
docker compose -f docker-compose.yml -f docker-compose.caddy.yml up -d
```

Point a DNS A/AAAA record for your domain at this host before the first
start, and make sure ports 80/443 are reachable. With the default
(`localhost`) Caddy serves plain HTTP with its internal CA — fine for a LAN
test, not for phones.

### Linking a host Ollama

The compose stack already maps `host.docker.internal` to the Docker host
gateway. To use an Ollama installed on the host:

```yaml
environment:
  HIRDFORGE_WORKBENCH_INFERENCE_URL: "http://host.docker.internal:11434/v1"
  HIRDFORGE_WORKBENCH_MODEL: "qwen3"
```

---

## Option 2: Single binary + systemd

Requires Go 1.24+ (the toolchain version in `go.mod`) and git. Build and run:

```sh
go build -o workbench-server ./cmd/workbench-server
./workbench-server
```

For a machine service, `packaging/systemd/hirdforge-workbench.service` is a
user unit that runs the binary from `/usr/bin` and keeps all data in the
user's home (`~/.hirdforge-workbench`):

```sh
install -Dm755 workbench-server /usr/bin/workbench-server
install -Dm644 packaging/systemd/hirdforge-workbench.service \
  ~/.config/systemd/user/hirdforge-workbench.service
systemctl --user daemon-reload
systemctl --user enable --now hirdforge-workbench
```

Add optional `Environment=` lines to the unit (or a drop-in) for any
variable from the reference table — commonly
`HIRDFORGE_WORKBENCH_INFERENCE_URL` and `HIRDFORGE_WORKBENCH_MODEL` for a
local endpoint.

---

## Option 3: Arch Linux / Omarchy AUR

The AUR package (`hirdforge-workbench-bin`) is being reworked for the next
release: the alpha (`v0.1.0-alpha`) ships without it so the GoReleaser config
stays verified. Until it returns, install the same binary with the one-line
installer and a user systemd unit (Option 2 below):

```sh
curl -fsSL https://raw.githubusercontent.com/sovereignty-labs/hirdforge-workbench/main/scripts/install.sh | sh
```

The package installs the binary to `/usr/bin/workbench-server` and a user
systemd unit. Optional dependencies: `chromium` (browser tools) and
`nodejs`/`npm` (building the embedded web shell from source).

---

## Zero-local-GPU setup (cloud models)

No GPU? Point Workbench at any hosted OpenAI-compatible endpoint. Examples:

- **OpenAI-compatible gateway / OpenAI**:
  `HIRDFORGE_WORKBENCH_INFERENCE_URL=https://api.openai.com/v1` with
  `HIRDFORGE_WORKBENCH_INFERENCE_API_KEY=sk-...`
- **Anthropic, Gemini, OpenRouter**: run them behind any OpenAI-compatible
  proxy (e.g. LiteLLM) and point `INFERENCE_URL` at that proxy, or use your
  provider's OpenAI-compatible surface where available.

Set `HIRDFORGE_WORKBENCH_MODELS` to the model names sessions may use and
`HIRDFORGE_WORKBENCH_MODEL` to the default. Endpoints and keys can also be
added from the Settings UI after first start; per-host keys are stored in
the OS keychain (or the sealed file keychain), never in SQLite.

### Cloud voice (STT/TTS)

```sh
# Speech-to-text (OpenAI Whisper):
HIRDFORGE_WORKBENCH_VOICE_STT_API_KEY=sk-...
HIRDFORGE_WORKBENCH_VOICE_STT_MODEL=whisper-1

# Text-to-speech (OpenAI or ElevenLabs):
HIRDFORGE_WORKBENCH_VOICE_TTS_API_KEY=sk-...
HIRDFORGE_WORKBENCH_VOICE_TTS_MODEL=tts-1
HIRDFORGE_WORKBENCH_VOICE_TTS_PROVIDER=openai   # or elevenlabs
```

Groq also works for Whisper transcription via an OpenAI-shaped endpoint.

---

## Local-GPU setup (Ollama, llama.cpp, vLLM, LM Studio)

Any server that speaks the OpenAI `/v1/chat/completions` API works:

| Server | Typical base URL |
|---|---|
| Ollama | `http://127.0.0.1:11434/v1` |
| llama.cpp (`llama-server`) | `http://127.0.0.1:8080/v1` |
| vLLM | `http://127.0.0.1:8000/v1` |
| LM Studio | `http://127.0.0.1:1234/v1` |

```sh
HIRDFORGE_WORKBENCH_INFERENCE_URL=http://127.0.0.1:11434/v1
HIRDFORGE_WORKBENCH_MODEL=qwen3
HIRDFORGE_WORKBENCH_MODELS=qwen3,llama3.3
```

Local endpoints are keyless: leave `HIRDFORGE_WORKBENCH_INFERENCE_API_KEY`
empty. When the voice URL is unset, the voice proxy uses the local
Whisper/Kokoro/Speaches endpoint at `HIRDFORGE_WORKBENCH_VOICE_URL`.

---

## Multi-user auth, OIDC/SSO & the Docker sandbox

- **First-run owner setup.** On first start the server creates the owner
  account; subsequent users are created by an admin and receive a role.
- **Passwords and 2FA.** Passwords are hashed with Argon2id; TOTP (RFC 6238)
  two-factor authentication is supported per user.
- **OIDC / SSO.** GitHub, Google, Authentik, Authelia, and Keycloak are
  supported out of the box via OpenID Connect discovery
  (`/.well-known/openid-configuration`), using Authorization Code + PKCE.
  Record your provider's issuer, client ID, and client secret in your
  deployment `.env` so one file documents the whole deployment.
- **RBAC.** Four roles — `owner`, `admin`, `member`, `viewer` — with
  default-deny on anything unknown.
- **Sealed secrets.** User secrets are encrypted at rest with AES-256-GCM
  (a `SecretBox`); the master key comes from the environment or a keyfile,
  never the database. On hosts with no OS keychain daemon, set
  `HIRDFORGE_WORKBENCH_KEYRING_KEY` (`openssl rand -hex 32`).
- **Docker sandbox.** Command execution runs through a pluggable ExecRunner
  with two modes: `host` (Landlock confinement on Linux) and `docker` — a
  hardened, per-user, short-lived container with memory/CPU/PID limits,
  read-only system mounts, and scrubbed environment. Use `docker` mode on
  shared machines so agent commands never touch the host directly.

---

## Phone access

Browsers only grant microphone access and PWA install over HTTPS. The
full guide — Tailscale, Caddy, Cloudflare Tunnel, and QR pairing for the
phone — lives in [MOBILE_SETUP.md](MOBILE_SETUP.md).
