#!/bin/sh
# Hirdforge Workbench — one-line installer (Linux / macOS).
#
#   curl -fsSL https://raw.githubusercontent.com/sovereignty-labs/hirdforge-workbench/main/scripts/install.sh | sh
#
# Installs workbench-server into ${INSTALL_DIR:-$HOME/.local/bin} with a
# verified SHA-256 download from the latest GitHub release (or $VERSION).
# Zero dependencies beyond curl/wget, tar, and a sha256 tool. POSIX sh only.

set -eu

REPO="sovereignty-labs/hirdforge-workbench"
BIN="workbench-server"
INSTALL_DIR="${INSTALL_DIR:-$HOME/.local/bin}"
VERSION="${VERSION:-}"

err() { printf 'install: %s\n' "$1" >&2; exit 1; }
info() { printf 'install: %s\n' "$1"; }

# --- platform / arch detection ----------------------------------------------------

case "$(uname -s)" in
  Linux) OS="linux" ;;
  Darwin) OS="darwin" ;;
  *) err "unsupported OS: $(uname -s) (Windows users: see scripts/install.ps1)" ;;
esac

case "$(uname -m)" in
  x86_64|amd64) ARCH="amd64" ;;
  arm64|aarch64) ARCH="arm64" ;;
  *) err "unsupported architecture: $(uname -m)" ;;
esac

# --- fetch a release ----------------------------------------------------------------

fetch() {
  # fetch URL DEST — curl preferred, wget fallback.
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$1" -o "$2"
  elif command -v wget >/dev/null 2>&1; then
    wget -qO "$2" "$1"
  else
    err "need curl or wget"
  fi
}

if [ -z "$VERSION" ]; then
  info "resolving latest release tag for $REPO ..."
  # /releases/latest only returns stable releases and 404s when the newest
  # release is a prerelease (e.g. the v0.1.0-alpha tag), so fall back to the
  # tag list and take the first non-draft release.
  TAG_URL="https://api.github.com/repos/$REPO/releases/latest"
  LIST_URL="https://api.github.com/repos/$REPO/releases?per_page=10"
  get() {
    # get URL: curl preferred, wget fallback, to stdout.
    if command -v curl >/dev/null 2>&1; then
      curl -fsSL "$1"
    elif command -v wget >/dev/null 2>&1; then
      wget -qO- "$1"
    else
      err "need curl or wget"
    fi
  }
  latest="$(get "$TAG_URL" 2>/dev/null || true)"
  VERSION="$(printf '%s\n' "$latest" | sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p' | head -n1 || true)"
  if [ -z "$VERSION" ]; then
    list="$(get "$LIST_URL" 2>/dev/null || true)"
    VERSION="$(printf '%s' "$list" | tr -d '\r\n' | tr '{' '\n' | awk '/"tag_name"/ && /"draft": *false/ {print}' \
      | sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p' | head -n1 || true)"
  fi
  [ -n "$VERSION" ] || err "could not determine latest release (set VERSION=vX.Y.Z manually)"
fi
V="${VERSION#v}"
info "installing $BIN $VERSION ($OS/$ARCH)"

BASE="https://github.com/$REPO/releases/download/$VERSION"
TARBALL="hirdforge-workbench_${V}_${OS}_${ARCH}.tar.gz"

TMPDIR="$(mktemp -d)"
trap 'rm -rf "$TMPDIR"' EXIT

fetch "$BASE/$TARBALL" "$TMPDIR/$TARBALL"

# --- checksum verification ----------------------------------------------------------

fetch "$BASE/checksums.txt" "$TMPDIR/checksums.txt"
EXPECTED="$(awk -v f="$TARBALL" '$2 == f || $2 == "*" f {print $1}' "$TMPDIR/checksums.txt" | head -n1)"
[ -n "$EXPECTED" ] || err "no checksum found for $TARBALL in checksums.txt"

if command -v sha256sum >/dev/null 2>&1; then
  ACTUAL="$(sha256sum "$TMPDIR/$TARBALL" | awk '{print $1}')"
elif command -v shasum >/dev/null 2>&1; then
  ACTUAL="$(shasum -a 256 "$TMPDIR/$TARBALL" | awk '{print $1}')"
else
  err "need sha256sum or shasum (macOS ships shasum)"
fi
[ "$EXPECTED" = "$ACTUAL" ] || err "SHA-256 mismatch: expected $EXPECTED, got $ACTUAL"
info "checksum OK ($ACTUAL)"

# --- install ------------------------------------------------------------------------

tar -xzf "$TMPDIR/$TARBALL" -C "$TMPDIR"
FOUND="$(find "$TMPDIR" -name "$BIN" -type f | head -n1)"
[ -n "$FOUND" ] || err "archive does not contain $BIN"

mkdir -p "$INSTALL_DIR"
install -m 0755 "$FOUND" "$INSTALL_DIR/$BIN" 2>/dev/null || {
  # `install` not guaranteed on every POSIX box (busybox); fall back to cp+chmod.
  cp "$FOUND" "$INSTALL_DIR/$BIN"
  chmod 0755 "$INSTALL_DIR/$BIN"
}

info "installed $INSTALL_DIR/$BIN"
case ":$PATH:" in
  *":$INSTALL_DIR:"*)
    printf '\nRun now:\n\n  %s --open\n\n' "$BIN"
    ;;
  *)
    if [ "$INSTALL_DIR" = "$HOME/.local/bin" ]; then
      LAUNCH_CMD="\"\$HOME/.local/bin/$BIN\" --open"
      PATH_CMD="export PATH=\"\$HOME/.local/bin:\$PATH\""
    else
      LAUNCH_CMD="\"$INSTALL_DIR/$BIN\" --open"
      PATH_CMD="export PATH=\"$INSTALL_DIR:\$PATH\""
    fi
    info "note: $INSTALL_DIR is not on your PATH yet."
    printf '\nRun now (works immediately in this shell):\n\n  %s\n\n' "$LAUNCH_CMD"
    printf 'Add %s to PATH for future shells (append to ~/.bashrc or ~/.zshrc):\n\n  %s\n\n' "$INSTALL_DIR" "$PATH_CMD"
    ;;
esac