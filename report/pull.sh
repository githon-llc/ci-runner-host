#!/usr/bin/env bash
# Copy the ghr-collect JSONL files from each host into report/data/<alias>/.
# Usage: report/pull.sh <ssh-alias>...
# The alias is whatever `ssh <alias>` accepts. Nothing is written on the host.
set -euo pipefail

if [ "$#" -eq 0 ]; then
  echo "usage: $0 <ssh-alias>..." >&2
  exit 2
fi

here=$(cd "$(dirname "$0")" && pwd)
data="$here/data"
mkdir -p "$data"

# Runs on the host. tar exit 1 = "file changed as we read it" (the collector
# appends while we read); a half-written last line is skipped by join.py.
remote='d="${XDG_STATE_HOME:-$HOME/.local/state}/ghr-collect"; cd "$d" || exit 2; tar cf - -- *.jsonl; rc=$?; [ "$rc" -le 1 ] || exit "$rc"'

# Also runs on the host: its clock and whether the collector is running now.
# join.py uses it to end a window that has no collector_stop.
meta='printf "%s %s\n" "$(date -u +%FT%TZ)" "$(systemctl --user is-active ghr-collect 2>/dev/null || true)"'

fail=0
for alias in "$@"; do
  case "$alias" in
    -* | */* | "")
      echo "pull: bad alias: $alias" >&2
      fail=1
      continue
      ;;
  esac
  tmp=$(mktemp -d "$data/.tmp.XXXXXX")
  copied=0
  if ssh -o BatchMode=yes -- "$alias" "$remote" | tar xf - -C "$tmp"; then
    copied=$(find "$tmp" -maxdepth 1 -name '*.jsonl' | wc -l | tr -d ' ')
  fi
  if [ "$copied" -eq 0 ]; then
    echo "pull: $alias: FAILED (0 files copied)" >&2
    fail=1
  else
    mkdir -p "$data/$alias"
    rm -f "$data/$alias/_pulled.json"
    mv -f "$tmp"/*.jsonl "$data/$alias/"
    if read -r at state < <(ssh -o BatchMode=yes -- "$alias" "$meta") &&
       [[ "$at" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$ ]]; then
      state=$(printf '%s' "${state:-unknown}" | tr -c 'a-z-' '?')
      printf '{"pulled_at":"%s","collector":"%s"}\n' "$at" "$state" > "$data/$alias/_pulled.json"
      echo "pull: $alias: $copied file(s) copied, collector $state at $at"
    else
      echo "pull: $alias: $copied file(s) copied, WARNING no host clock/state (_pulled.json not written)" >&2
    fi
  fi
  rm -f "$tmp"/*.jsonl 2>/dev/null || true
  rmdir "$tmp" 2>/dev/null || true
done
exit "$fail"
