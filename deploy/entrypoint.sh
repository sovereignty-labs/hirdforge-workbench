#!/bin/sh
# Trust bundle for the server and for git.
#
# Go's SSL_CERT_FILE replaces the default CA file, so this bundle starts
# from the Debian store (which includes any CA from deploy/certs/ installed
# at image build) and appends the CA mounted at /tls/ca.crt, if any.
# git uses GIT_SSL_CAINFO the same way and does not read the system dir.
set -eu
bundle=/tmp/workbench-ca-bundle.crt
cat /etc/ssl/certs/ca-certificates.crt > "$bundle"
if [ -r /tls/ca.crt ]; then
  printf '\n' >> "$bundle"
  cat /tls/ca.crt >> "$bundle"
fi
export SSL_CERT_FILE="$bundle"
export GIT_SSL_CAINFO="$bundle"
export CURL_CA_BUNDLE="$bundle"
# Logins mounted at /etc/workbench-auth (read-only secrets).
# Harness OAuth/API credentials live on the persistent /data PVC under
# $data_dir/harness-state/<harness>/... so in-place OAuth refreshes and
# Settings -> Harnesses re-auth survive pod restarts and upgrades. Mounted
# Secrets only seed the PVC file when no PVC credential exists yet. Contents
# are never printed.
if [ -z "${HOME:-}" ] || [ "$HOME" = "/" ]; then
  HOME=/home/app
  export HOME
fi
data_dir="${HIRDFORGE_WORKBENCH_DATA_DIR:-/data}"
state_root="$data_dir/harness-state"

# D11 bind gate for the container's 0.0.0.0 bind: the server refuses a
# non-loopback bind without BOTH a token and TLS (cmd/workbench-server/
# bind.go), so a fresh volume with no HIRDFORGE_WORKBENCH_TOKEN would fail
# the zero-config `docker compose up`. Mint-once instead: when the host is
# non-loopback and no token is supplied, mint a cryptographically random
# bearer token into $data_dir/.workbench-token (mode 0600, on the persistent
# volume so restarts never rotate it) and export it. A user-supplied
# HIRDFORGE_WORKBENCH_TOKEN always wins and is never overwritten. LAN
# exposure is off by default anyway: docker-compose.yml publishes the port on
# 127.0.0.1 only. The token value itself is NEVER printed to the container
# logs (they persist on the host); only the read-it-here command is.
# bind.go also demands TLS on every non-loopback bind (no self-signed
# default, no autocert in v1), so the TLS block below mints a local
# self-signed cert the same way; operator-supplied TLS_CERT/TLS_KEY always
# win and are never clobbered.
token_file="$data_dir/.workbench-token"
case "${HIRDFORGE_WORKBENCH_HOST:-}" in
  ""|localhost|127.*|::1)
    ;; # loopback bind: the server runs tokenless, D11 unchanged
  *)
    if [ -n "${HIRDFORGE_WORKBENCH_TOKEN:-}" ]; then
      : # operator-supplied token wins; never touch the file
    elif [ -s "$token_file" ]; then
      HIRDFORGE_WORKBENCH_TOKEN=$(cat "$token_file")
      export HIRDFORGE_WORKBENCH_TOKEN
    else
      mkdir -p "$data_dir"
      if tok=$(head -c 32 /dev/urandom | od -A n -v -t x1 | tr -d ' \n') && [ -n "$tok" ]; then
        # Create the file exclusively, write, tighten to 0600, then read it
        # back so the exported token is exactly what a restart will reuse.
        (umask 077; printf '%s' "$tok" > "$token_file") && chmod 600 "$token_file"
        if [ -s "$token_file" ]; then
          HIRDFORGE_WORKBENCH_TOKEN=$(cat "$token_file")
          export HIRDFORGE_WORKBENCH_TOKEN
          echo "workbench: non-loopback bind - minted a bearer token on first start ($token_file, mode 0600). Read it with: docker compose exec workbench cat /data/.workbench-token (the token value is never written to these logs)." >&2
        else
          echo "workbench: could not write $token_file; starting without a token (a non-loopback bind will be refused)" >&2
        fi
      else
        echo "workbench: could not read /dev/urandom; starting without a token" >&2
      fi
    fi

    # D11 also refuses a non-loopback bind without TLS. Mint-once a local
    # self-signed cert into $data_dir/.tls so the persistent volume keeps the
    # same cert across restarts; operator-supplied TLS_CERT/TLS_KEY win and
    # are never generated over.
    tls_dir="$data_dir/.tls"
    tls_cert="$tls_dir/cert.pem"
    tls_key="$tls_dir/key.pem"
    if [ -n "${HIRDFORGE_WORKBENCH_TLS_CERT:-}" ] && [ -n "${HIRDFORGE_WORKBENCH_TLS_KEY:-}" ]; then
      : # operator-supplied cert + key win; never clobber
    elif [ -s "$tls_cert" ] && [ -s "$tls_key" ]; then
      HIRDFORGE_WORKBENCH_TLS_CERT=$tls_cert
      export HIRDFORGE_WORKBENCH_TLS_CERT
      HIRDFORGE_WORKBENCH_TLS_KEY=$tls_key
      export HIRDFORGE_WORKBENCH_TLS_KEY
    elif command -v openssl >/dev/null 2>&1; then
      mkdir -p "$tls_dir"
      if (umask 077; openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
          -days 3650 -subj "/CN=workbench" \
          -addext "subjectAltName=DNS:localhost,DNS:workbench,IP:127.0.0.1" \
          -keyout "$tls_key" -out "$tls_cert") && [ -s "$tls_cert" ] && [ -s "$tls_key" ]; then
        chmod 600 "$tls_key"
        chmod 644 "$tls_cert"
        HIRDFORGE_WORKBENCH_TLS_CERT=$tls_cert
        export HIRDFORGE_WORKBENCH_TLS_CERT
        HIRDFORGE_WORKBENCH_TLS_KEY=$tls_key
        export HIRDFORGE_WORKBENCH_TLS_KEY
        echo "workbench: non-loopback bind — minted a self-signed TLS cert on first start ($tls_dir/); serve https://127.0.0.1:${HIRDFORGE_WORKBENCH_PORT:-7777} and accept the browser warning, or supply real certs via HIRDFORGE_WORKBENCH_TLS_CERT/TLS_KEY." >&2
      else
        echo "workbench: could not generate $tls_dir/cert.pem; a non-loopback bind will be refused (TLS is mandatory)" >&2
      fi
    else
      echo "workbench: openssl not available; a non-loopback bind will be refused (TLS is mandatory)" >&2
    fi
    ;;
esac

# Headless sealed keychain (cmd/workbench-server/sealed_keychain.go): the
# server selects the sealed-file keychain when
# HIRDFORGE_WORKBENCH_KEYRING_KEY (>= 16 chars) is set; without it a headless
# container falls back to the OS keyring and every secret save fails. So when
# neither the keyring key nor HIRDFORGE_WORKBENCH_SECRET_KEY is supplied,
# mint-once a persistent random key at $data_dir/.keychain-key (mode 0600, on
# the volume, never rotated) and export it. Saving a cloud API key in
# Settings then works out of the box on a fresh Docker volume. Operator-supplied
# keys always win and are never clobbered; the key value is never logged.
if [ -z "${HIRDFORGE_WORKBENCH_KEYRING_KEY:-}" ] && [ -z "${HIRDFORGE_WORKBENCH_SECRET_KEY:-}" ]; then
  kc_file="$data_dir/.keychain-key"
  if [ -s "$kc_file" ]; then
    HIRDFORGE_WORKBENCH_KEYRING_KEY=$(cat "$kc_file")
    export HIRDFORGE_WORKBENCH_KEYRING_KEY
  else
    mkdir -p "$data_dir"
    if kck=$(head -c 32 /dev/urandom | od -A n -v -t x1 | tr -d ' \n') && [ -n "$kck" ]; then
      (umask 077; printf '%s' "$kck" > "$kc_file") && chmod 600 "$kc_file"
      if [ -s "$kc_file" ]; then
        HIRDFORGE_WORKBENCH_KEYRING_KEY=$(cat "$kc_file")
        export HIRDFORGE_WORKBENCH_KEYRING_KEY
        echo "workbench: minted a headless keyring key on first start ($kc_file, mode 0600); saved secrets are sealed to it. Back the volume up: losing it loses stored secrets." >&2
      else
        echo "workbench: could not write $kc_file; starting without a sealed keychain (secret saves may fail in headless mode)" >&2
      fi
    else
      echo "workbench: could not read /dev/urandom; starting without a sealed keychain" >&2
    fi
  fi
fi

install_auth() {
  src=$1
  dest=$2
  if [ -f "$src" ]; then
    mkdir -p "$(dirname "$dest")"
    if cp "$src" "$dest"; then
      chmod 600 "$dest"
    else
      echo "workbench: could not install $(basename "$dest")" >&2
    fi
  fi
}

# seed_pvc_auth seeds $pvc_dest from $src only when $pvc_dest does not yet
# exist (or is empty), and links $home_link -> $pvc_dest when present so
# unconfined CLI invocations share the same PVC-persisted credential file.
seed_pvc_auth() {
  src=$1
  pvc_dest=$2
  home_link=$3
  mkdir -p "$(dirname "$pvc_dest")"
  chmod 700 "$(dirname "$pvc_dest")" 2>/dev/null || true
  # Legacy pods created symlinks inside /data/harness-state pointing back to
  # ephemeral $HOME. Materialize a valid symlink or remove a dangling one
  # before seeding so `cp` never fails on ENOENT or writes into $HOME and
  # creates a circular symlink when $home_link -> $pvc_dest is linked below.
  if [ -L "$pvc_dest" ]; then
    if [ -s "$pvc_dest" ]; then
      tmp_auth="${pvc_dest}.migrate.$$"
      if cp -L "$pvc_dest" "$tmp_auth" && chmod 600 "$tmp_auth"; then
        mv -f "$tmp_auth" "$pvc_dest"
      else
        rm -f "$tmp_auth" "$pvc_dest"
      fi
    else
      rm -f "$pvc_dest"
    fi
  fi
  if [ ! -s "$pvc_dest" ] && [ -f "$src" ]; then
    if cp -L "$src" "$pvc_dest"; then
      chmod 600 "$pvc_dest"
    else
      echo "workbench: could not seed $(basename "$pvc_dest")" >&2
    fi
  fi
  if [ -s "$pvc_dest" ] && [ -n "$home_link" ]; then
    mkdir -p "$(dirname "$home_link")"
    rm -f "$home_link"
    ln -sf "$pvc_dest" "$home_link"
  fi
}

seed_pvc_auth \
  /etc/workbench-auth/opencode/auth.json \
  "$state_root/opencode/data/opencode/auth.json" \
  "$HOME/.local/share/opencode/auth.json"

# OpenCode 2.x stores provider credentials in SQLite (opencode.db) rather than
# reading auth.json directly. Seed the mounted v2 export into the PVC harness
# state DB once (when .auth-v2-seeded is absent) so Settings -> Harnesses
# imports are never clobbered on pod restart. Contents are never printed.
oc_state="$state_root/opencode"
mkdir -p "$oc_state/data/opencode" "$oc_state/config" "$oc_state/state" "$oc_state/cache"
if [ ! -f "$oc_state/.auth-v2-seeded" ] && [ -f /etc/workbench-auth/opencode/auth-v2.json ] && command -v opencode >/dev/null 2>&1; then
  if HOME="$oc_state" \
     XDG_DATA_HOME="$oc_state/data" \
     XDG_CONFIG_HOME="$oc_state/config" \
     XDG_STATE_HOME="$oc_state/state" \
     XDG_CACHE_HOME="$oc_state/cache" \
     opencode auth import --standalone /etc/workbench-auth/opencode/auth-v2.json >/dev/null 2>&1; then
    : > "$oc_state/.auth-v2-seeded"
    chmod 600 "$oc_state/.auth-v2-seeded"
  else
    echo "workbench: could not seed opencode v2 auth" >&2
  fi
fi

seed_pvc_auth \
  /etc/workbench-auth/claude/credentials.json \
  "$state_root/claude-code/.claude/.credentials.json" \
  "$HOME/.claude/.credentials.json"

# Antigravity is never seeded from a mounted secret: its sign-in is done in
# the app (Settings -> Harnesses runs `agy acp --login`), so the token is
# only ever written by the Antigravity CLI itself. The empty source keeps
# the rest of the helper: a token already in the state volume is linked
# into $HOME.
seed_pvc_auth \
  "" \
  "$state_root/antigravity/.gemini/antigravity-cli/antigravity-oauth-token" \
  "$HOME/.gemini/antigravity-cli/antigravity-oauth-token"

install_auth /etc/workbench-auth/grok/auth.json "$HOME/.grok/auth.json"
install_auth /etc/workbench-auth/gh/hosts.yml "$HOME/.config/gh/hosts.yml"
install_auth /etc/workbench-auth/gh/config.yml "$HOME/.config/gh/config.yml"
exec /usr/local/bin/workbench-server "$@"
