#!/usr/bin/env bash
# install-opencode.sh — put a pinned OpenCode binary on PATH for the image build.
#
# Why this exists: OpenCode 1 and OpenCode 2 are distributed differently, and the
# installer at https://opencode.ai/install refuses 2.x by design. CI run 285 died
# at "Build image" with "OpenCode 2.0.30 is not an OpenCode 1 release, so this
# installer can't install it." Read from the live sources on 2026-10-23:
#
#   1.x  https://opencode.ai/install, which fetches per-platform binaries from
#        the GitHub releases (github.com/anomalyco/opencode, e.g.
#        opencode-linux-x64.tar.gz) and writes them to $HOME/.opencode/bin.
#   2.x  no GitHub Release exists: releases/tags/v2.0.30 answers "Not Found" and
#        releases/download/v2.0.30/opencode-linux-x64.tar.gz answers 404. 2.x
#        ships as one npm tarball per platform — @opencode/cli-<target>, with
#        @opencode-ai/cli-<target> for the early 2.0.x — and the registry
#        publishes a checksum for each tarball in its package metadata:
#        dist.integrity (SHA-512) and dist.shasum (SHA-1).
#
# So 2.x is fetched as the release binary for this platform and installed only
# after its bytes hash to both published checksums and the extracted binary
# reports the pinned version. A missing package, missing or unsupported
# checksum, hash mismatch, or version mismatch exits non-zero: the build fails
# rather than installing something unpinned. No install script, no apt, no snap.
#
# Needs curl, tar, and python3 (stdlib only) on the build host.
#
#   scripts/install-opencode.sh --version 2.0.30 [--out /usr/local/bin/opencode]
#                               [--target linux-x64]
#
# --target defaults to what this host can run: linux-<arch>, plus -baseline when
# the CPU reports no AVX2 (Bun ships a baseline build for those) and -musl on
# musl libc. Pass --target explicitly to build for a different machine class.
set -euo pipefail

version=""
target=""
out="/usr/local/bin/opencode"

die() { echo "install-opencode: $*" >&2; exit 1; }

while [ $# -gt 0 ]; do
  case "$1" in
    --version) version="${2:-}"; shift 2 ;;
    --target)  target="${2:-}"; shift 2 ;;
    --out)     out="${2:-}"; shift 2 ;;
    -h|--help) sed -n '2,30p' "$0"; exit 0 ;;
    *) die "unknown argument: $1" ;;
  esac
done

[ -n "$version" ] || die "--version is required"
version="${version#v}"
major="${version%%.*}"
case "$major" in ''|*[!0-9]*) die "not a version: $version" ;; esac

# The default target is this host's, the same detection the upstream installers
# do. /proc/cpuinfo is absent on some containers; no AVX2 evidence means baseline,
# which runs on every x86_64.
detect_target() {
  [ "$(uname -s)" = Linux ] || die "unsupported build host: $(uname -s)"
  arch=$(uname -m)
  case "$arch" in
    x86_64) arch=x64 ;;
    aarch64|arm64) arch=arm64 ;;
    *) die "unsupported build arch: $arch" ;;
  esac
  suffix=""
  if ! ([ -r /proc/cpuinfo ] && grep -q avx2 /proc/cpuinfo); then
    suffix="-baseline"
  fi
  if ldd --version 2>&1 | grep -qi musl; then
    suffix="$suffix-musl"
  fi
  printf 'linux-%s%s' "$arch" "$suffix"
}

# Installs the binary the upstream 1.x installer already fetches from the GitHub
# release, then copies it out of $HOME like the Dockerfile used to.
install_1x() {
  curl -fsSL https://opencode.ai/install | bash -s -- --version "$version" --no-modify-path
  src="$HOME/.opencode/bin/opencode"
  [ -f "$src" ] || die "1.x installer did not leave $src"
  install -m 755 "$src" "$out"
  rm -rf "$HOME/.opencode"
}

# Fetches the platform tarball and installs it only if it hashes to what the
# registry published for it.
install_2x() {
  [ -n "$target" ] || target="$(detect_target)"
  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT

  scope=""
  http=""
  for candidate in '@opencode%2fcli' '@opencode-ai%2fcli'; do
    http=$(curl -s -o "$tmp/meta.json" -w '%{http_code}' -m 60 \
      "https://registry.npmjs.org/$candidate-$target/$version" || true)
    if [ "$http" = 200 ]; then scope="$candidate"; break; fi
    if [ "$http" != 404 ]; then
      die "registry lookup for cli-$target $version returned HTTP $http"
    fi
  done
  [ "$http" = 200 ] || die "no @opencode/cli-$target package for $version (and no @opencode-ai fallback)"

  tarball=$(python3 - "$tmp/meta.json" "@opencode/cli-$target" "$version" <<'PY'
import json, sys
meta = json.load(open(sys.argv[1]))
name, want = sys.argv[2], sys.argv[3]
# Guard against metadata for some other package or version being served.
if meta.get("name") != name or meta.get("version") != want:
    sys.exit(f"metadata is for {meta.get('name')} {meta.get('version')}, not {name} {want}")
dist = meta.get("dist") or {}
if not dist.get("tarball") or not dist.get("integrity"):
    sys.exit(f"no published tarball/integrity for {name} {want}")
print(dist["tarball"])
PY
) || die "registry metadata for cli-$target $version rejected"

  echo "install-opencode: fetching $tarball" >&2
  curl -fsSL -m 600 -o "$tmp/cli.tgz" "$tarball" || die "download failed: $tarball"

  python3 - "$tmp/cli.tgz" "$tmp/meta.json" <<'PY'
import base64, hashlib, json, sys
data = open(sys.argv[1], "rb").read()
dist = json.load(open(sys.argv[2]))["dist"]
integrity = dist["integrity"]
if not integrity.startswith("sha512-"):
    sys.exit(f"unsupported published checksum: {integrity[:16]}...")
if hashlib.sha512(data).digest() != base64.b64decode(integrity[len("sha512-"):]):
    sys.exit("SHA-512 does not match the published integrity")
if dist.get("shasum") and hashlib.sha1(data).hexdigest() != dist["shasum"]:
    sys.exit("SHA-1 does not match the published shasum")
print(f"install-opencode: checksums match ({len(data)} bytes, sha256 {hashlib.sha256(data).hexdigest()})",
      file=sys.stderr)
PY

  tar -xzf "$tmp/cli.tgz" -C "$tmp"
  bin="$tmp/package/bin/opencode"
  [ -f "$bin" ] || die "tarball has no package/bin/opencode"
  install -m 755 "$bin" "$out"
}

verify_version() {
  got=$("$out" --version </dev/null 2>&1 | awk 'END{print $NF}')
  got="${got#v}"
  [ "$got" = "$version" ] || die "$out reports $got, expected $version"
  echo "install-opencode: $out is OpenCode $got" >&2
}

if [ "$major" -lt 2 ]; then
  install_1x
else
  install_2x
fi
verify_version
