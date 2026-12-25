#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (C) 2026 Michel Tomas
set -uo pipefail

# quadlet-db-env-test.sh — quadlet.sh installs, starts and rebuilds nothing when
# ~/.memoire/db.env does not say which store the service opens. systemctl and
# podman are stubs that record their calls; no unit, no image, no service.

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
T="$(mktemp -d)"
trap 'rm -rf "${T:?}"' EXIT
mkdir -p "$T/bin"
cat > "$T/bin/stub" <<'SH'
#!/bin/sh
echo "${0##*/} $*" >> "$CALLS"
[ "${0##*/}" != curl ] || echo '{"status":"ready","queue_depth":0}'
SH
for tool in systemctl podman journalctl curl; do ln -s stub "$T/bin/$tool"; done
chmod +x "$T/bin/stub"
FAILS=0
ok() { echo "ok: $1"; }
bad() { echo "FAIL: $1"; FAILS=$((FAILS + 1)); }

run() { # <command> <content of db.env, or - for no file>
  rm -rf "${T:?}/home" "${T:?}/config"; mkdir -p "$T/home/.memoire"; : > "$T/calls"
  echo test-token > "$T/home/.memoire/token"
  [[ "$2" == - ]] || printf '%b' "$2" > "$T/home/.memoire/db.env"
  OUT="$(env -i PATH="$T/bin:$PATH" HOME="$T/home" XDG_CONFIG_HOME="$T/config" CALLS="$T/calls" \
    MEMOIRE_HOME="$T/home/.memoire" MEMOIRE_MAX_DISK_PERCENT=100 bash "$ROOT/scripts/quadlet.sh" "$1" 2>&1)"; RC=$?
}
UNIT="$T/config/containers/systemd/memoire.container"

for cmd in install start rebuild; do
  while IFS='|' read -r label content; do
    run "$cmd" "$content"
    if (( RC != 0 )) && [[ "$OUT" == *"$T/home/.memoire/db.env"*MEMOIRE_DB* && ! -e "$UNIT" && ! -s "$T/calls" ]]; then
      ok "$cmd refuses with $label, and touches nothing"
    else
      bad "$cmd with $label: rc=$RC unit=$(ls "$UNIT" 2>/dev/null) calls=$(tr '\n' ';' < "$T/calls") out=$OUT"
    fi
  done <<'CASES'
no db.env|-
an empty db.env|
no MEMOIRE_DB in it|OTHER=1\n
an empty value|MEMOIRE_DB=\n
a quoted empty value|MEMOIRE_DB=""\n
only a comment|# MEMOIRE_DB=/data/memoire.db\n
a value that a later line empties|MEMOIRE_DB=/data/memoire.db\nMEMOIRE_DB=\n
CASES
  run "$cmd" 'MEMOIRE_DB=postgres://u:s3cret-pw@db.test/memoire\n'
  if (( RC == 0 )) && [[ -s "$T/calls" && "$OUT" != *s3cret-pw* ]] && ! grep -q s3cret-pw "$T/calls"; then
    ok "$cmd runs with a value, and never prints it"
  else
    bad "$cmd with a value: rc=$RC out=$OUT"
  fi
done

# Taking the service down or looking at it needs no store.
for cmd in stop status uninstall; do
  run "$cmd" -
  if (( RC == 0 )); then ok "$cmd needs no db.env"; else bad "$cmd without db.env: rc=$RC out=$OUT"; fi
done

(( FAILS == 0 )) || exit 1
echo "quadlet-db-env-test: OK"
