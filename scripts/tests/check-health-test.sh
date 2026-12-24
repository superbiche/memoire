#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (C) 2026 Michel Tomas
# check-health.sh, two thresholds. Write-stall: a null last_write_epoch (hub seed
# not landed) is skipped, a stale one fails, a fresh one passes. Disk-pressure:
# the limit itself passes, one percent more fails. curl and df are fixtures: no
# network, and the disk of the host that runs the test does not count.
set -uo pipefail
root="$(cd "$(dirname "$0")/../.." && pwd)"
T="$(mktemp -d)"; trap 'rm -rf "$T"' EXIT
cat > "$T/curl" <<'SH'
#!/bin/bash
case "$*" in *readiness*) echo '{"status":"ready"}' ;; *) cat "$HEALTH_FIXTURE" ;; esac
SH
cat > "$T/df" <<'SH'
#!/bin/bash
[[ "$*" == "-P $MEMOIRE_HOME" ]] || { echo "df fixture: unexpected arguments: $*" >&2; exit 2; }
echo "Filesystem 1024-blocks Used Available Capacity Mounted on"
echo "fixture 100 $DF_USED $((100 - DF_USED)) $DF_USED% /"
SH
chmod +x "$T/curl" "$T/df"
now="$(date +%s)"; fails=0
DISK=50
run() { # <body> <want-rc> <name> [text the output must carry]
  printf '%s\n' "$1" > "$T/h.json"
  local out rc
  out="$(HEALTH_FIXTURE="$T/h.json" DF_USED="$DISK" PATH="$T:$PATH" MEMOIRE_HOME="$T" \
    MEMOIRE_MAX_LAST_WRITE_AGE_SECONDS=300 MEMOIRE_MAX_DISK_PERCENT=85 \
    bash "$root/scripts/check-health.sh" 2>&1)"
  rc=$?
  if [[ $rc == "$2" && "$out" == *"${4:-}"* ]]; then echo "ok: $3"
  else echo "FAIL: $3 (rc=$rc, want $2): $out"; fails=$((fails + 1)); fi
}
fresh="{\"last_write_epoch\":$now,\"queue_depth\":0}"
run '{"last_write_epoch":null,"queue_depth":0}' 0 "write-stall: null last write is skipped, not a stall"
run "{\"last_write_epoch\":$((now - 3600)),\"queue_depth\":0}" 1 "write-stall: a stale last write fails" "write-stall:"
run "$fresh" 0 "write-stall: a fresh last write passes"
DISK=85; run "$fresh" 0 "disk-pressure: the limit itself passes"
DISK=86; run "$fresh" 1 "disk-pressure: one percent above the limit fails" "disk-pressure: used_percent=86 threshold=85"
exit $(( fails > 0 ))
