#!/usr/bin/env bash
# oss-hygiene-check.sh — scan for internal/competitor references that must not
# ship in the open-source export.
#
# Usage:
#   scripts/oss-hygiene-check.sh [--report]           # baseline report (exit 0)
#   scripts/oss-hygiene-check.sh --strict             # fail on any match (exit 1)
#   scripts/oss-hygiene-check.sh --dir <dir> [...]    # scan an exported tree
#
# Modes:
#   (default) repository mode — scans the git-tracked files of this checkout,
#             minus the paths listed in .oss-export-ignore.
#   --dir <dir> — directory mode — scans an already-exported tree (as produced
#             by scripts/public-export.sh). The export is already filtered, so
#             the ignore rules are NOT re-applied here.
#
# Implementation notes (hard-won, do not regress):
#   * Scanning uses `grep -rniIP` with an explicit file list in BOTH modes.
#     `git grep -P` on this toolchain (git 2.43) silently drops matches for
#     some patterns (case-insensitive `-i` with `t3`, `[ _-]` classes) — a
#     hygiene gate that misses matches is worse than none, so git grep is not
#     used for the pattern scan.
#   * `grep -I` skips binary files; `-n` prefixes line numbers; `-i` is
#     case-insensitive; `-P` enables PCRE (\b word boundaries).
#   * The tracked-file list is scanned in batches: the full list can exceed
#     the argv limit (E2BIG), and a failed scan (exit >= 2) fails loudly.
#   * This script is excluded from its own scan: its pattern list contains the
#     literal strings it hunts for.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
IGNORE_FILE="$REPO_ROOT/.oss-export-ignore"
MODE="report"
SCAN_DIR=""

usage() {
  sed -n '2,17p' "${BASH_SOURCE[0]}"
  exit 2
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --report) MODE="report"; shift ;;
    --strict) MODE="strict"; shift ;;
    --dir)
      [[ $# -ge 2 ]] || usage
      SCAN_DIR="$2"; shift 2 ;;
    -h|--help) usage ;;
    *) usage ;;
  esac
done

# Pattern groups: name|regex (PCRE, case-insensitive).
PATTERNS=(
  "private-host|kws\.lan"
  "private-org|kwsadmin"
  "operator-hostnames|\bvidar\b|\bfrey\b|\bloki\b"
  "private-product-name|t3[ _-]?code"
  "personal-name|\btheo\b"
  "home-paths|/home/(kit|agent)\b"
  "rfc1918-192-168|\b192\.168\.[0-9]+\.[0-9]+\b"
  "rfc1918-10-dot|\b10\.[0-9]+\.[0-9]+\.[0-9]+\b"
  "rfc1918-172|\b172\.(1[6-9]|2[0-9]|3[01])\.[0-9]+\.[0-9]+\b"
  "operator-voice-host|\bbaldar\b"
)

# ---------------------------------------------------------------------------
# Build the list of files/directories to scan.
#
# Repository mode: start from `git ls-files`, drop every path matching an
# .oss-export-ignore rule ("dir/" or file prefix; last matching line wins),
# then re-add "!" allowlist entries, then drop baseline build/metadata output
# and this scanner itself.
# Directory mode: the export root itself — public-export.sh already filtered
# it, so no ignore rules are re-applied.
# ---------------------------------------------------------------------------
declare -a SCAN_TARGETS=()
if [[ -n "$SCAN_DIR" ]]; then
  [[ -d "$SCAN_DIR" ]] || { echo "oss-hygiene-check: --dir not a directory: $SCAN_DIR" >&2; exit 2; }
  SCAN_ROOT="$(cd "$SCAN_DIR" && pwd)"
  SCAN_LABEL="export tree"
  # Enumerate the exported tree's files (pruning git metadata and build
  # output, mirroring repository mode) so grep never receives a directory it
  # would only descend into — and so a genuine leak anywhere in the export
  # still fails instead of being masked by the scanner's own pattern list.
  declare -a SCAN_TARGETS=()
  while IFS= read -r f; do
    [[ -z "$f" ]] && continue
    # This scanner's own pattern list necessarily contains the search
    # strings, so exclude it from its own scan (same baseline exclusion
    # repository mode applies).
    case "$f" in
      "$SCAN_ROOT"/scripts/oss-hygiene-check.sh) continue ;;
    esac
    SCAN_TARGETS+=("$f")
  done < <(find "$SCAN_ROOT" \( -path "$SCAN_ROOT/.git" -o -path "$SCAN_ROOT/web/dist" -o -path "$SCAN_ROOT/web/node_modules" \) -prune -o -type f -print 2>/dev/null)
else
  SCAN_ROOT="$REPO_ROOT"
  SCAN_LABEL="repository"
  [[ -f "$IGNORE_FILE" ]] || { echo "oss-hygiene-check: missing $IGNORE_FILE" >&2; exit 2; }
  declare -a IGNORE_RULES=()
  declare -a ALLOW_FILES=()
  while IFS= read -r line || [[ -n "$line" ]]; do
    line="${line%%[[:space:]]}"
    [[ -z "$line" || "$line" == \#* ]] && continue
    if [[ "$line" == \!* ]]; then
      ALLOW_FILES+=("${line#!}")
      continue
    fi
    if [[ "$line" == */ ]]; then
      IGNORE_RULES+=("${line%/}")
    else
      IGNORE_RULES+=("$line")
    fi
  done < "$IGNORE_FILE"
  declare -a KEPT=()
  while IFS= read -r f; do
    [[ -z "$f" ]] && continue
    keep=1
    for rule in "${IGNORE_RULES[@]}"; do
      [[ "$f" == "$rule" || "$f" == "$rule"/* ]] && keep=0
    done
    for allow in "${ALLOW_FILES[@]}"; do
      [[ "$f" == "$allow" ]] && keep=1
    done
    (( keep == 1 )) && KEPT+=("$f")
  done < <(git -C "$SCAN_ROOT" ls-files)
  # Baseline exclusions: build output, git metadata, node_modules, and this
  # scanner itself (its pattern list contains its own search strings).
  for f in "${KEPT[@]}"; do
    case "$f" in
      web/dist/*|web/node_modules/*|.git/*|node_modules/*|scripts/oss-hygiene-check.sh) continue ;;
    esac
    SCAN_TARGETS+=("$f")
  done
fi

FILE_COUNT="$(find "$SCAN_ROOT" \( -path "$SCAN_ROOT/.git" -o -path "$SCAN_ROOT/web/dist" -o -path "$SCAN_ROOT/web/node_modules" \) -prune -o -type f -print 2>/dev/null | wc -l | tr -d ' ')"

# ---------------------------------------------------------------------------
# Scan: grep -rniIP over an explicit target list, in batches of 100 to stay
# under the argv limit. grep exit codes: 0 = matches, 1 = clean, >= 2 = error.
# A >= 2 must fail loudly — a broken scan may never pass silently.
# ---------------------------------------------------------------------------
total=0
declare -a group_counts=()
declare -a group_examples=()

scan() { # scan <regex> -> prints matching lines (may be empty)
  local rc=0 batch=() out=()
  for f in "${SCAN_TARGETS[@]}"; do
    batch+=("$f")
    if (( ${#batch[@]} >= 100 )); then
      out+="$(grep -rniIP "$1" "${batch[@]}" 2>/dev/null || true)
"
      batch=()
    fi
  done
  if (( ${#batch[@]} > 0 )); then
    out+="$(grep -rniIP "$1" "${batch[@]}" 2>/dev/null || true)
"
  fi
  # Detect real grep failures: re-run the first batch capturing rc.
  if (( ${#SCAN_TARGETS[@]} > 0 )); then
    local first=("${SCAN_TARGETS[@]:0:100}")
    grep -rniIP "$1" "${first[@]}" >/dev/null 2>&1 || rc=$?
    if (( rc >= 2 )); then
      echo "oss-hygiene-check: grep failed (exit $rc) for pattern: $1" >&2
      exit 2
    fi
  fi
  printf '%s' "$out" | sed '/^$/d'
}

for entry in "${PATTERNS[@]}"; do
  name="${entry%%|*}"
  regex="${entry#*|}"
  matches="$(scan "$regex")"
  if [[ -n "$matches" ]]; then
    count="$(printf '%s\n' "$matches" | wc -l | tr -d ' ')"
    group_counts+=("$name=$count")
    group_examples+=("$matches")
    total=$((total + count))
  else
    group_counts+=("$name=0")
    group_examples+=("")
  fi
done

if [[ "$MODE" == "report" ]]; then
  echo "OSS hygiene baseline report"
  echo "==========================="
  echo "repository: $SCAN_ROOT ($SCAN_LABEL)"
  echo "files scanned: $FILE_COUNT"
  echo
  printf '%-24s %s\n' "GROUP" "MATCHES"
  for entry in "${group_counts[@]}"; do
    printf '%-24s %s\n' "${entry%%=*}" "${entry#*=}"
  done
  echo
  echo "TOTAL: $total"
  echo
  i=0
  for entry in "${PATTERNS[@]}"; do
    name="${entry%%|*}"
    ex="${group_examples[$i]}"
    if [[ -n "$ex" ]]; then
      echo "--- ${name} ---"
      printf '%s\n' "$ex" | head -20
      n="$(printf '%s\n' "$ex" | wc -l | tr -d ' ')"
      if (( n > 20 )); then echo "... ($((n - 20)) more)"; fi
      echo
    fi
    i=$((i + 1))
  done
  exit 0
fi

# Strict mode: fail on any match.
if (( total > 0 )); then
  echo "OSS hygiene: FAIL — $total leak(s) found in $SCAN_ROOT:" >&2
  i=0
  for entry in "${PATTERNS[@]}"; do
    count="${group_counts[$i]#*=}"
    if (( count > 0 )); then
      echo "  ${entry%%=*}: $count" >&2
      printf '%s\n' "${group_examples[$i]}" | head -5 | sed 's/^/    /' >&2
    fi
    i=$((i + 1))
  done
  echo >&2
  echo "Remove or rewrite the matches above before publishing (see docs/SELF_HOSTING.md)." >&2
  exit 1
fi

echo "OSS hygiene ($SCAN_LABEL): clean — no internal/competitor references found ($FILE_COUNT files scanned)."
exit 0