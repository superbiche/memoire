#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (C) 2026 Michel Tomas
set -uo pipefail

# base-url-test.sh — which server the operator scripts talk to. MEMOIRE_BASE_URL
# is the one knob of the read path; the older MEMOIRE_BASE (with the /v1 suffix)
# is a fallback; then MEMOIRE_ADDR, then the loopback default
# (docs/INJECTION-AND-SEARCH.md, "Base-URL resolution"). Every script runs to its
# end against a curl that records each URL and answers from a fixture, with
# systemctl, podman and journalctl stubbed, in an environment that holds nothing
# but what the case sets. No network, no service, no operator setting.

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT
mkdir -p "$T/bin" "$T/home/.memoire"
echo test-token > "$T/home/.memoire/token"
echo MEMOIRE_DB=/data/memoire.db > "$T/home/.memoire/db.env" # quadlet.sh refuses without it
FAILS=0

cat > "$T/bin/curl" <<'SH'
#!/usr/bin/env bash
url=""; body=""
while (( $# )); do
  case "$1" in http*) url="$1" ;; -d) body="$2"; shift ;; esac
  shift
done
echo "$url" >> "$URLS"
case "$url" in
  */health) echo '{"queue_depth":0}' ;;
  */readiness) echo '{"status":"ready"}' ;;
  */events) sed -nE 's/.*"text": *"([^"]+)".*/\1/p' <<< "$body" | tail -1 > "$URLS.needle"; echo '{"queued":true,"queue_id":"q1"}' ;;
  */sessions/*) echo '{"observation_count":1}' ;;
  *) cat "$URLS.needle" 2>/dev/null ;;
esac
exit 0
SH
for tool in systemctl podman journalctl; do printf '#!/bin/sh\nexit 0\n' > "$T/bin/$tool"; done
chmod +x "$T/bin"/*

# The scripts under test, and the arguments that make each one use its base URL.
SCRIPTS=(scripts/check-health.sh scripts/smoke.sh scripts/quadlet.sh tests/foreign/seed-read-smoke.sh)
declare -A ARGS=([scripts/quadlet.sh]=rebuild)

expect() { # <case> <base wanted, with /v1> [VAR=value...]
  local name="$1" want="$2" script out rc other; shift 2
  for script in "${SCRIPTS[@]}"; do
    : > "$T/urls"; rm -f "$T/urls.needle"
    out="$(env -i PATH="$T/bin:$PATH" HOME="$T/home" XDG_CONFIG_HOME="$T/config" URLS="$T/urls" \
      MEMOIRE_HOME="$T/home/.memoire" MEMOIRE_MAX_DISK_PERCENT=100 "$@" \
      bash "$ROOT/$script" ${ARGS[$script]:+"${ARGS[$script]}"} 2>&1)"; rc=$?
    other="$(grep -vF "$want/" "$T/urls")"
    if (( rc == 0 )) && [[ -s "$T/urls" && -z "$other" ]] && ! grep -qvE '^https?://[^/]+/v1/[a-z]' "$T/urls"; then
      echo "ok: $name: $script"
    else
      echo "FAIL: $name: $script (rc=$rc): want every request under $want, got: $(sort -u "$T/urls" | head -3 | tr '\n' ' ')${out:+; output: $(tail -1 <<< "$out")}"
      FAILS=$((FAILS + 1))
    fi
  done
}

U=MEMOIRE_BASE_URL=http://new.test:1
B=MEMOIRE_BASE=http://old.test:2/v1
A=MEMOIRE_ADDR=addr.test:3
expect "nothing set: the loopback default"              http://127.0.0.1:37778/v1
expect "MEMOIRE_ADDR alone"                             http://addr.test:3/v1 "$A"
expect "MEMOIRE_BASE alone still works"                 http://old.test:2/v1 "$B"
expect "MEMOIRE_BASE goes before MEMOIRE_ADDR"          http://old.test:2/v1 "$B" "$A"
expect "MEMOIRE_BASE_URL alone"                         http://new.test:1/v1 "$U"
expect "MEMOIRE_BASE_URL with a slash at the end"       http://new.test:1/v1 "$U/"
expect "MEMOIRE_BASE_URL wins over MEMOIRE_BASE"        http://new.test:1/v1 "$U" "$B"
expect "MEMOIRE_BASE_URL wins over both"                http://new.test:1/v1 "$U" "$B" "$A"
expect "an empty MEMOIRE_BASE_URL counts as unset"      http://old.test:2/v1 MEMOIRE_BASE_URL= "$B"

# No script outside the list above reads the older name.
while IFS= read -r f; do
  f="${f#"$ROOT/"}"
  [[ " ${SCRIPTS[*]} scripts/tests/base-url-test.sh " == *" $f "* ]] && continue
  echo "FAIL: $f reads MEMOIRE_BASE: use MEMOIRE_BASE_URL (or add the script to this test)"; FAILS=$((FAILS + 1))
done < <(grep -rlE '\bMEMOIRE_BASE\b' "$ROOT/scripts" "$ROOT/tests" --include='*.sh' --include='*.py' --include='*.mjs' --include='*.js')

(( FAILS == 0 )) || exit 1
echo "base-url-test: OK"
