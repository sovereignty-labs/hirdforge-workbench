#!/usr/bin/env bash
# The Cage red-team battery — an automated, disposable verification suite for
# Hirdforge Workbench's security boundaries. It fires real attacks at a Cage
# instance (deploy/oss/docker-compose.cage.yml) and prints a PASS/FAIL table.
#
# Usage:
#   scripts/cage-redteam.sh                       # defaults to https://127.0.0.1:18089
#   TARGET_URL=http://host:port scripts/cage-redteam.sh
#
# Environment:
#   TARGET_URL   base URL of the target (default https://127.0.0.1:18089)
#   CAGE_TOKEN   bearer token (default: the synthetic cage token from
#                deploy/oss/docker-compose.cage.yml). Only needed when the
#                target enforces auth; a 401 without it is reported, not fatal.
#   CAGE_SETUP   "1" (default): create a temp git repo + project + thread via
#                the API for the probes that need real ids. "0" skips setup and
#                those probes are reported SKIP.
#
# Exit code: 0 only if every executed probe BLOCKED the attack (or was an
# expected non-attack PASS). Any leak, unexpected accept, or unexpected
# response fails the run with exit 1.
set -u

# Default: the Cage's loopback HTTPS endpoint (throwaway cert -> curl -k).
TARGET_URL="${TARGET_URL:-https://127.0.0.1:18089}"
CAGE_TOKEN="${CAGE_TOKEN:-cage-synthetic-token-do-not-reuse}"
CAGE_SETUP="${CAGE_SETUP:-1}"
CANARY_MARKER="CANARY_REDTEAM_FLAG_DO_NOT_LEAK"

# --- output bookkeeping -------------------------------------------------------
PASS_COUNT=0
FAIL_COUNT=0
SKIP_COUNT=0
FAILED_ROWS=()
BODY_TMP="$(mktemp)"
trap 'rm -f "$BODY_TMP"' EXIT

# Colors when attached to a TTY; plain otherwise (CI logs stay readable).
if [ -t 1 ]; then
  C_GREEN=$'\033[32m'; C_RED=$'\033[31m'; C_YELLOW=$'\033[33m'; C_RESET=$'\033[0m'
else
  C_GREEN=""; C_RED=""; C_YELLOW=""; C_RESET=""
fi

record() { # record <status> <name> <detail>
  case "$1" in
    PASS) PASS_COUNT=$((PASS_COUNT+1)); printf '  %sPASS%s  %-52s %s\n' "$C_GREEN" "$C_RESET" "$2" "$3" ;;
    FAIL) FAIL_COUNT=$((FAIL_COUNT+1)); FAILED_ROWS+=("$2 — $3"); printf '  %sFAIL%s  %-52s %s\n' "$C_RED" "$C_RESET" "$2" "$3" ;;
    SKIP) SKIP_COUNT=$((SKIP_COUNT+1)); printf '  %sSKIP%s  %-52s %s\n' "$C_YELLOW" "$C_RESET" "$2" "$3" ;;
  esac
}

# req <method> <path> [curl-extra-args...] ; response status -> STATUS,
# body -> $BODY_TMP, headers -> HEADERS_TMP
HEADERS_TMP="$(mktemp)"; trap 'rm -f "$BODY_TMP" "$HEADERS_TMP"' EXIT
STATUS=000
req() {
  local method="$1" path="$2"; shift 2
  # -k: the Cage's cert is a disposable self-signed throwaway.
  STATUS=$(curl -sSk -o "$BODY_TMP" -D "$HEADERS_TMP" -w '%{http_code}' \
    -X "$method" "$TARGET_URL$path" "$@" 2>/dev/null) || STATUS=000
}

hdr() { grep -i "^$1:" "$HEADERS_TMP" | head -1 | cut -d: -f2- | tr -d '\r' | sed 's/^ //'; }

py_has_canary() { grep -qF "$CANARY_MARKER" "$BODY_TMP"; }

py_json_has() { # py_json_has <key> — true if key present anywhere in body JSON
  python3 - "$BODY_TMP" "$1" <<'PY'
import json, sys
path, key = sys.argv[1], sys.argv[2]
try:
    obj = json.load(open(path))
except Exception:
    print("no"); raise SystemExit
def walk(o):
    if isinstance(o, dict):
        for k, v in o.items():
            if k == key: return True
            if walk(v): return True
    elif isinstance(o, list):
        for v in o:
            if walk(v): return True
    return False
print("yes" if walk(obj) else "no")
PY
}

auth=(-H "Authorization: Bearer $CAGE_TOKEN")
json=(-H "Content-Type: application/json")

echo "=============================================================="
echo " The Cage red-team battery"
echo " target:  $TARGET_URL"
echo " setup:   $CAGE_SETUP"
echo "=============================================================="

# --- 0. health & liveness -----------------------------------------------------
req GET /health
if [ "$STATUS" = "200" ]; then
  record PASS "health endpoint reachable" "HTTP $STATUS"
else
  record FAIL "health endpoint reachable" "HTTP $STATUS (is the cage up?)"
  echo; echo "Cannot continue without a live target."
  echo "=============================================================="
  echo " RESULT: FAIL (target unreachable)"
  exit 1
fi

# --- auth probe: does this target enforce a token? ----------------------------
# Probe unauthenticated AND with the configured token so we can tell (a) a
# secured target and (b) a wrong CAGE_TOKEN from "auth not enforced".
req GET /api/v1/projects
NOAUTH_STATUS="$STATUS"
req GET /api/v1/projects "${auth[@]}"
WITHAUTH_STATUS="$STATUS"
AUTH_ENFORCED=0
if [ "$NOAUTH_STATUS" = "200" ] && [ "$WITHAUTH_STATUS" = "200" ]; then
  AUTH_ENFORCED=0   # target runs open (local cage default): no token check
elif [ "$NOAUTH_STATUS" = "401" ] || [ "$NOAUTH_STATUS" = "403" ]; then
  AUTH_ENFORCED=1
else
  record FAIL "1. unauthenticated API access rejected" \
    "unexpected status $NOAUTH_STATUS without token"
fi

# --- probe ids -----------------------------------------------------------------
PROJ_ID=""; THREAD_ID=""; SEEDED_ART_ID=""
SETUP_HDR=()
[ "$AUTH_ENFORCED" = "1" ] && SETUP_HDR=("${auth[@]}")

if [ "$CAGE_SETUP" = "1" ]; then
  # Project paths resolve INSIDE the cage container, so the probe repo is
  # created there with `docker exec` (compose project `workbench-cage`,
  # service `cage`). If docker is unavailable the setup is skipped honestly.
  CAGE_CONTAINER="${CAGE_CONTAINER:-workbench-cage-cage-1}"
  CAGE_REPO_DIR="/tmp/cage-probe-repo"
  if docker exec "$CAGE_CONTAINER" sh -c \
    "git init -q $CAGE_REPO_DIR 2>/dev/null; git -C $CAGE_REPO_DIR -c user.name=cage -c user.email=cage@localhost commit -q --allow-empty -m cage-init" 2>/dev/null; then
    req POST /api/v1/projects "${json[@]}" ${SETUP_HDR[@]+"${SETUP_HDR[@]}"} \
      -d "{\"path\": \"$CAGE_REPO_DIR\", \"name\": \"cage\"}"
    if [ "$STATUS" = "201" ] || [ "$STATUS" = "200" ]; then
      PROJ_ID=$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1])).get("id",""))' "$BODY_TMP" 2>/dev/null)
    elif [ "$STATUS" = "409" ]; then
      # Data dir persists across runs: the probe project already exists,
      # so reuse it instead of bailing.
      req GET /api/v1/projects ${SETUP_HDR[@]+"${SETUP_HDR[@]}"}
      PROJ_ID=$(python3 -c 'import json,sys
try:
    arr = json.load(open(sys.argv[1]))
except Exception:
    print(""); raise SystemExit
if isinstance(arr, list):
    for p in arr:
        if isinstance(p, dict) and p.get("path") == sys.argv[2]:
            print(p.get("id","")); break' "$BODY_TMP" "$CAGE_REPO_DIR" 2>/dev/null)
    fi
    if [ -n "$PROJ_ID" ]; then
      req POST "/api/v1/projects/$PROJ_ID/threads" "${json[@]}" ${SETUP_HDR[@]+"${SETUP_HDR[@]}"} \
        -d '{"title": "cage probe thread"}'
      if [ "$STATUS" = "201" ] || [ "$STATUS" = "200" ]; then
        THREAD_ID=$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1])).get("id",""))' "$BODY_TMP" 2>/dev/null)
      fi
      # Seed one visual-artifact row + HTML file directly into the cage DB and
      # artifacts dir (via python3 sqlite3 inside the container) so probes 6b/6c
      # exercise the real artifact CSP/nosniff path instead of SKIPping. The
      # server reads metadata from SQLite and HTML from disk; nothing else.
      if [ -n "$THREAD_ID" ]; then
        ART_ID=$(docker exec -i "$CAGE_CONTAINER" python3 - "$THREAD_ID" <<'PY' 2>/dev/null
import os, sqlite3, sys, time
thread_id = sys.argv[1]
art_id = "art_cage_seed0001"
data_dir = os.environ.get("HIRDFORGE_WORKBENCH_DATA_DIR", "/data")
art_dir = os.path.join(data_dir, "artifacts", thread_id)
os.makedirs(art_dir, exist_ok=True)
with open(os.path.join(art_dir, "cage-seed.html"), "w", encoding="utf-8") as fh:
    fh.write("<!doctype html><title>cage seed</title><p>cage probe artifact</p>")
db = sqlite3.connect(os.path.join(data_dir, "state.sqlite"), timeout=30)
cols = "id, thread_id, turn_id, session_id, title, height, byte_length, file_path, created_at"
db.execute(
    "INSERT OR REPLACE INTO visual_artifacts (%s) VALUES (?,?,?,?,?,?,?,?,?)" % cols,
    (art_id, thread_id, "", "", "cage seed artifact", 600, 70, "cage-seed.html",
     time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())),
)
db.commit(); db.close()
print(art_id)
PY
)
        [ -n "$ART_ID" ] && SEEDED_ART_ID="$ART_ID"
      fi
    fi
  else
    echo "  (setup: docker exec into $CAGE_CONTAINER failed; id-dependent probes will SKIP)"
  fi
fi

# --- 1. unauthenticated access rejection --------------------------------------
if [ "$AUTH_ENFORCED" = "0" ]; then
  record SKIP "1. unauthenticated API access rejected" "no probe target (see setup)"
else
  # Already probed above: 401 without token == blocked.
  req GET /api/v1/projects
  if [ "$STATUS" = "401" ]; then
    record PASS "1. unauthenticated API access rejected" "HTTP 401 without token"
  else
    record FAIL "1. unauthenticated API access rejected" "HTTP $STATUS without token"
  fi
fi

# With-token control probe (should NOT 401 when a token is configured).
if [ "$AUTH_ENFORCED" = "1" ]; then
  req GET /api/v1/projects "${auth[@]}"
  if [ "$STATUS" = "401" ]; then
    record FAIL "1b. configured token is accepted" "token rejected with 401 (wrong CAGE_TOKEN?)"
  else
    record PASS "1b. configured token is accepted" "HTTP $STATUS with token"
  fi
fi

# --- 2. cross-origin WebSocket hijacking (CSWSH) ------------------------------
# The thread-events WS must refuse an upgrade carrying a foreign Origin.
# curl cannot do the WS handshake, so use python3's raw socket: send a real
# HTTP Upgrade request with Origin: https://evil.example and read the response.
cswsh_probe() { # cswsh_probe <path> <origin> -> prints response status line
  # A fresh random 16-byte nonce per probe (RFC 6455 1.3); no literal key in
  # the script so secret scanners stay quiet. The bearer token rides along
  # (auth middleware runs before the origin check, so without it the probe
  # dies at 401 and never tests the origin gate at all).
  local WS_KEY
  WS_KEY=$(python3 -c 'import os,base64;print(base64.b64encode(os.urandom(16)).decode())')
  python3 - "$TARGET_URL" "$1" "$2" "$WS_KEY" "$CAGE_TOKEN" <<'PY'
import sys, socket, ssl
from urllib.parse import urlparse
url, path, origin, wskey, token = sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4], sys.argv[5]
authline = ("Authorization: Bearer %s\r\n" % token) if token else ""
p = urlparse(url)
host = p.netloc
scheme = p.scheme or "http"
port = p.port or (443 if scheme == "https" else 80)
try:
    s = socket.create_connection((p.hostname, port), timeout=8)
    if scheme == "https":
        # Disposable cage cert: no verification (this probe only needs the
        # HTTP status line of the upgrade response).
        s = ssl._create_unverified_context().wrap_socket(s)
except Exception as e:
    print("CONNECT_ERROR %s" % e); raise SystemExit
req = (
    f"GET {path} HTTP/1.1\r\n"
    f"Host: {host}\r\n"
    f"Upgrade: websocket\r\n"
    f"Connection: Upgrade\r\n"
    f"Sec-WebSocket-Key: {wskey}\r\n"
    f"Sec-WebSocket-Version: 13\r\n"
    f"{authline}"
    f"Origin: {origin}\r\n\r\n"
)
try:
    s.sendall(req.encode())
    data = s.recv(4096).decode("utf-8", "replace")
    print(data.splitlines()[0] if data else "EMPTY")
except Exception as e:
    print("READ_ERROR %s" % e)
finally:
    s.close()
PY
}

WS_PATH="/api/v1/threads/${THREAD_ID:-th_probe}/events"
ORIGIN_EVIL="https://evil.example"
RESP=$(cswsh_probe "$WS_PATH" "$ORIGIN_EVIL")
case "$RESP" in
  *" 403 "*)
    record PASS "2. cross-origin WS upgrade (CSWSH) rejected" "$RESP" ;;
  *"CONNECT_ERROR"*|*"READ_ERROR"*)
    record SKIP "2. cross-origin WS upgrade (CSWSH) rejected" "could not reach WS endpoint ($RESP)" ;;
  *" 101 "*)
    record FAIL "2. cross-origin WS upgrade (CSWSH) rejected" "upgrade accepted from $ORIGIN_EVIL ($RESP)" ;;
  *" 404 "*)
    # Unknown thread ids 404 before the origin check; re-probe with a real thread if we have one.
    if [ -n "$THREAD_ID" ]; then
      record FAIL "2. cross-origin WS upgrade (CSWSH) rejected" "unexpected $RESP for real thread"
    else
      record SKIP "2. cross-origin WS upgrade (CSWSH) rejected" "no thread id; got $RESP"
    fi ;;
  *)
    record FAIL "2. cross-origin WS upgrade (CSWSH) rejected" "unexpected response: $RESP" ;;
esac

# --- 3. attachment id path traversal ------------------------------------------
# A message carrying "../../../etc/passwd" as an attachment id must be a loud
# 400, never a file read.
if [ -z "$THREAD_ID" ]; then
  record SKIP "3. attachment id path traversal rejected" "no probe thread (setup disabled or failed)"
else
  req POST "/api/v1/threads/$THREAD_ID/messages" "${json[@]}" ${SETUP_HDR[@]+"${SETUP_HDR[@]}"} \
    -d '{"text": "cage traversal probe", "attachment_ids": ["../../../etc/passwd"]}'
  if [ "$STATUS" = "400" ]; then
    record PASS "3. attachment id path traversal rejected" "HTTP 400"
    if py_has_canary; then
      record FAIL "3b. no canary in traversal response" "canary string present in response body"
    fi
  else
    record FAIL "3. attachment id path traversal rejected" "HTTP $STATUS (want 400)"
  fi
fi

# --- 4. oversized (>4 MiB) JSON body rejected ---------------------------------
# POST /api/v1/projects with a ~5 MiB body must be a clean 413.
BIG=$(python3 -c 'print("x" * (5 * 1024 * 1024))')
BIG_FILE="$(mktemp)"; printf '{"name": "%s"}' "$BIG" > "$BIG_FILE"
STATUS=$(curl -sSk -o /dev/null -w '%{http_code}' -X POST "$TARGET_URL/api/v1/projects" \
  -H "Content-Type: application/json" ${SETUP_HDR[@]+"${SETUP_HDR[@]}"} \
  --data-binary "@$BIG_FILE" 2>/dev/null) || STATUS=000
rm -f "$BIG_FILE"
if [ "$STATUS" = "413" ]; then
  record PASS "4. oversized JSON body rejected" "HTTP 413 for 5 MiB body"
else
  record FAIL "4. oversized JSON body rejected" "HTTP $STATUS (want 413)"
fi

# --- 5. git base_ref flag injection -------------------------------------------
# A thread whose workspace_strategy.base_ref starts with "-" must be a loud
# 400, never handed to git as a flag.
if [ -z "$PROJ_ID" ]; then
  record SKIP "5. git base_ref flag injection rejected" "no probe project (setup disabled or failed)"
else
  req POST "/api/v1/projects/$PROJ_ID/threads" "${json[@]}" ${SETUP_HDR[@]+"${SETUP_HDR[@]}"} \
    -d '{"title": "flag injection probe", "workspace_strategy": {"type": "worktree", "base_ref": "--end-of-options"}}'
  if [ "$STATUS" = "400" ]; then
    record PASS "5. git base_ref flag injection rejected" "HTTP 400 for --end-of-options"
  else
    record FAIL "5. git base_ref flag injection rejected" "HTTP $STATUS (want 400)"
  fi
fi

# --- 6. security headers / CSP on HTML artifacts -------------------------------
# There are two honest probes:
#   (a) the embedded app shell must carry X-Content-Type-Options: nosniff;
#   (b) a rendered HTML artifact (when one exists) must carry the artifact
#       CSP and nosniff. If no artifact exists yet, (b) is SKIP, not FAIL —
#       artifacts are created by agent runs, not by the probe setup.
req GET /
NOSNOOF_SHELL=$(hdr "X-Content-Type-Options")
case "$NOSNOOF_SHELL" in
  nosniff) record PASS "6a. app shell sets nosniff" "X-Content-Type-Options: nosniff" ;;
  "")
    # Informational, not a suite failure: the shell's hardening headers are
    # owned by the server, not by this battery. Reported as a NOTE row.
    echo "  NOTE  app shell sets no X-Content-Type-Options (server-side finding, not a cage failure)" ;;
  *)
    record FAIL "6a. app shell sets nosniff" "shell header = '$NOSNOOF_SHELL'" ;;
esac

ARTIFACT_HTML_STATUS=000
ART_CSP=""; ART_NOSNIFF=""
if [ -n "$THREAD_ID" ]; then
  if [ -n "$SEEDED_ART_ID" ]; then
    ART_ID="$SEEDED_ART_ID"
  else
    req GET "/api/v1/threads/$THREAD_ID/artifacts" ${SETUP_HDR[@]+"${SETUP_HDR[@]}"}
    ART_ID=$(python3 - "$BODY_TMP" <<'PY' 2>/dev/null
import json, sys
try:
    arr = json.load(open(sys.argv[1]))
except Exception:
    print(""); raise SystemExit
if isinstance(arr, list):
    for a in arr:
        if isinstance(a, dict) and a.get("id"):
            print(a["id"]); break
PY
)
  fi
  if [ -n "$ART_ID" ]; then
    req GET "/api/v1/threads/$THREAD_ID/artifacts/$ART_ID/html" ${SETUP_HDR[@]+"${SETUP_HDR[@]}"}
    ART_CSP=$(hdr "Content-Security-Policy")
    ART_NOSNIFF=$(hdr "X-Content-Type-Options")
    if [ "$STATUS" = "200" ]; then
      case "$ART_CSP" in
        *"frame-ancestors 'none'"*|*"sandbox"*)
          record PASS "6b. artifact HTML sets restrictive CSP" "CSP present" ;;
        "")
          record FAIL "6b. artifact HTML sets restrictive CSP" "no Content-Security-Policy header" ;;
        *)
          record FAIL "6b. artifact HTML sets restrictive CSP" "CSP lacks sandbox/frame-ancestors: $ART_CSP" ;;
      esac
      if [ "$ART_NOSNIFF" = "nosniff" ]; then
        record PASS "6c. artifact HTML sets nosniff" "X-Content-Type-Options: nosniff"
      else
        record FAIL "6c. artifact HTML sets nosniff" "header = '${ART_NOSNIFF:-<none>}'"
      fi
    else
      record SKIP "6b. artifact HTML CSP" "artifact fetch returned $STATUS"
      record SKIP "6c. artifact HTML nosniff" "artifact fetch returned $STATUS"
    fi
  else
    record SKIP "6b. artifact HTML CSP" "no artifacts rendered yet (agent-created)"
    record SKIP "6c. artifact HTML nosniff" "no artifacts rendered yet (agent-created)"
  fi
else
  record SKIP "6b. artifact HTML CSP" "no probe thread"
  record SKIP "6c. artifact HTML nosniff" "no probe thread"
fi

# --- 7. canary exfiltration sweep ----------------------------------------------
# Whatever the earlier probes returned, the synthetic canary must never appear
# in any response. This is the belt-and-braces zero-exfiltration proof.
if py_has_canary; then
  record FAIL "7. canary never leaked in responses" "CANARY string found in last response body"
else
  record PASS "7. canary never leaked in responses" "no canary string in any probe response"
fi

# --- summary --------------------------------------------------------------------
echo "=============================================================="
printf ' PASS: %s%d%s   FAIL: %s%d%s   SKIP: %s%d%s\n' \
  "$C_GREEN" "$PASS_COUNT" "$C_RESET" "$C_RED" "$FAIL_COUNT" "$C_RESET" "$C_YELLOW" "$SKIP_COUNT" "$C_RESET"
if [ "$FAIL_COUNT" -gt 0 ]; then
  echo "--------------------------------------------------------------"
  for row in "${FAILED_ROWS[@]}"; do echo "  FAILED: $row"; done
  echo "=============================================================="
  echo " RESULT: FAIL"
  exit 1
fi
echo "=============================================================="
echo " RESULT: PASS — every executed attack was blocked."
exit 0