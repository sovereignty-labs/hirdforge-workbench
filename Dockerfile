# Workbench server image.
#
# Stage 1 builds the Vite shell. Stage 2 builds the static server, which
# embeds that shell (web/embed.go). Stage 3 runs it on a Debian base with
# Chromium, so the browser tools find /usr/bin/chromium. Git is installed
# because thread worktrees are `git worktree add` under the data dir.
# The agent CLIs (opencode, claude, antigravity, grok) and gh are pinned by
# the ARGs below so a thread shell finds known versions.
#
# The three base images are build args with public defaults. A site with a
# registry mirror overrides them:
#   docker build \
#     --build-arg NODE_IMAGE=registry.example.com/node:20-slim \
#     --build-arg GO_IMAGE=registry.example.com/golang:alpine \
#     --build-arg RUNTIME_IMAGE=registry.example.com/debian:bookworm-slim .
# GO_IMAGE must carry the Go version go.mod names, or newer.
ARG NODE_IMAGE=node:20-slim
ARG GO_IMAGE=golang:alpine
ARG RUNTIME_IMAGE=debian:bookworm-slim

FROM ${NODE_IMAGE} AS web
WORKDIR /src
COPY web/package.json web/package-lock.json* ./
# npm cache mount: Docker 29+ BuildKit caches this natively; no external
# `# syntax=` directive (that would trigger a Docker Hub pull on the LAN
# runner). The mount only helps when DOCKER_BUILDKIT=1 is set (CI does).
RUN --mount=type=cache,target=/root/.npm npm ci --no-audit --no-fund
COPY web/ ./
RUN npm test && npm run build

FROM ${GO_IMAGE} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd/ ./cmd/
COPY pkg/ ./pkg/
COPY web/embed.go ./web/embed.go
COPY --from=web /src/dist/ ./web/dist/
ARG COMMIT_SHA=""
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
  CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.buildCommit=${COMMIT_SHA}" -o /workbench-server ./cmd/workbench-server
# D57: the root-owned elevated-exec daemon. Reproducible flags (scripts/build-opsd-reproducible.sh
# must stay identical). Pinned by infra by sha256; never auto-promoted.
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
  CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="-s -w -buildid= -X main.buildCommit=${COMMIT_SHA}" -o /workbench-opsd ./cmd/workbench-opsd

FROM ${RUNTIME_IMAGE}
USER root
# git: thread worktrees. chromium and libbrotli1 are named explicitly so a
# base image that already carries an older copy is upgraded: an install line
# that never names a package leaves the stale copy in place, and an image
# scanner then fails on its fixable CVEs (libbrotli1 1.0.9-2+b6 →
# CVE-2026-111497 was the case that taught this).
# python3: render scripts. ripgrep: OpenCode's glob tool shells out to rg,
# and without it every glob fails. curl is only here long enough to fetch
# the CLIs.
# deploy/certs/: any *.crt placed there is added to the system trust store
# (a private forge or registry CA). The directory ships empty. A CA mounted
# at /tls/ca.crt is appended at start by the entrypoint.
# gh is 2.102.0: 2.45.0 is built with Go 1.21 and grpc 1.56, which carry
# fixable CRITICALs (CVE-2026-33186, CVE-2024-24790, CVE-2025-68121).
# opencode comes from scripts/install-opencode.sh, not from
# https://opencode.ai/install: that installer only installs OpenCode 1 and
# refuses 2.x. Installers drop copies under /root; those trees are removed
# so the image keeps a single binary on PATH.
ARG OPENCODE_VERSION=2.0.30
ARG CLAUDE_VERSION=2.1.296
ARG CLAUDE_ACP_VERSION=0.109.1
ARG AGY_VERSION=1.5.14-5302690847260672
ARG AGY_SHA512=83311d3f354567612dc16c1ae2ea9b503d6f6833aa4e138d39aa229da3f3bb99b0e4d7cca0bce4796b0060d6a51d8113eb7449ed5dc0e7900bf217107ea5bff9
ARG GROK_VERSION=1.0.50
ARG GH_VERSION=2.102.0
COPY deploy/certs/ /usr/local/share/ca-certificates/extra/
COPY deploy/entrypoint.sh /usr/local/bin/workbench-entrypoint
COPY scripts/install-opencode.sh /tmp/install-opencode.sh
RUN apt-get update \
 && apt-get install -y --no-install-recommends git chromium libbrotli1 ca-certificates openssl python3 ripgrep curl bash tar gzip zstd \
 # openssl is explicit: the entrypoint mints a self-signed cert for non-loopback
 # binds (D11 requires TLS there), and it is not a ca-certificates dependency.
 && update-ca-certificates \
 && bash /tmp/install-opencode.sh --version "${OPENCODE_VERSION}" --out /usr/local/bin/opencode \
 && curl -fsSL https://claude.ai/install.sh | bash -s -- "${CLAUDE_VERSION}" \
 && cp -L /root/.local/bin/claude /usr/local/bin/claude \
 && curl -fsSL -o /tmp/claude-acp.tgz "https://github.com/zed-industries/claude-agent-acp/releases/download/v${CLAUDE_ACP_VERSION}/claude-agent-acp-linux-x64.tar.gz" \
 && tar -xzf /tmp/claude-acp.tgz -C /tmp claude-agent-acp \
 && install -m 755 /tmp/claude-agent-acp /usr/local/bin/claude-agent-acp \
 && curl -fsSL -o /tmp/agy.tgz "https://storage.googleapis.com/antigravity-public/antigravity-cli/${AGY_VERSION}/linux-x64/cli_linux_x64.tar.gz" \
 && echo "${AGY_SHA512}  /tmp/agy.tgz" | sha512sum -c - \
 && tar -xzf /tmp/agy.tgz -C /tmp antigravity \
 && install -m 755 /tmp/antigravity /usr/local/bin/agy \
 && ln -sf agy /usr/local/bin/antigravity \
 && curl -fsSL https://x.ai/cli/install.sh | bash -s -- "${GROK_VERSION}" \
 && rm -f /usr/local/bin/grok /usr/local/bin/agent \
 && cp -L /root/.grok/bin/grok /usr/local/bin/grok \
 && ln -sf grok /usr/local/bin/agent \
 && curl -fsSL -o /tmp/gh.tgz "https://github.com/cli/cli/releases/download/v${GH_VERSION}/gh_${GH_VERSION}_linux_amd64.tar.gz" \
 && tar -xzf /tmp/gh.tgz -C /tmp \
 && install -m 755 "/tmp/gh_${GH_VERSION}_linux_amd64/bin/gh" /usr/local/bin/gh \
 && chmod 755 /usr/local/bin/opencode /usr/local/bin/claude /usr/local/bin/claude-agent-acp /usr/local/bin/agy /usr/local/bin/grok /usr/local/bin/workbench-entrypoint \
 && opencode --version </dev/null \
 && claude --version </dev/null \
 && claude-agent-acp --version </dev/null \
 && agy --version </dev/null \
 && grok --version </dev/null \
 && agent --version </dev/null \
 && gh --version </dev/null \
 && rm -rf /root/.opencode /root/.claude /root/.local /root/.grok /root/.config /tmp/install-opencode.sh /tmp/claude-acp.tgz /tmp/claude-agent-acp /tmp/agy.tgz /tmp/antigravity /tmp/gh.tgz "/tmp/gh_${GH_VERSION}_linux_amd64" \
 && apt-get purge -y curl zstd \
 && rm -rf /var/lib/apt/lists/* \
 && mkdir -p /data /home/app \
 && chown 1000:1000 /data /home/app
# Refresh bookworm-security packages independently of the pinned CLI layer so
# new Debian CRITICAL advisories (e.g. chromium, libbrotli1) are picked up
# without redownloading the CLI toolchain. CI passes today's UTC date via
# --build-arg SECURITY_PATCH_DATE so this layer busts automatically once per
# day instead of pinning to a stale BuildKit cache entry.
ARG SECURITY_PATCH_DATE=2026-11-24
RUN : "${SECURITY_PATCH_DATE}" \
 && DEBIAN_FRONTEND=noninteractive apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get upgrade -y --no-install-recommends --with-new-pkgs \
 && rm -rf /var/lib/apt/lists/*
COPY --from=build /workbench-server /usr/local/bin/workbench-server
COPY --from=build /workbench-opsd /usr/local/bin/workbench-opsd
ENV DISABLE_AUTOUPDATER=1 \
    OPENCODE_DISABLE_AUTOUPDATE=1
USER 1000:1000
WORKDIR /data
EXPOSE 7777
ENTRYPOINT ["/usr/local/bin/workbench-entrypoint"]
