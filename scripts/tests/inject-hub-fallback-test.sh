#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (C) 2026 Michel Tomas
set -uo pipefail

# inject-hub-fallback-test.sh — which server the session-start hook reads when
# the environment names none (docs/INJECTION-AND-SEARCH.md, "Base-URL
# resolution"). The loopback default refused: the hub of forward-status.json,
# with the forwarder's token. Any answer, a timeout, or an address set by the
# operator: no fallback. A curl on PATH records each URL and token and stands
# for both servers, so nothing here opens a connection.

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
command -v jq >/dev/null || { echo "SKIP: jq not available"; exit 0; }
T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT
FAILS=0
LOCAL=http://127.0.0.1:37778 HUB=https://hub.test:8443

mkdir -p "$T/bin" "$T/project"
printf 'project: fallback-proj\n' > "$T/project/.memoire"
cat > "$T/bin/curl" <<'SH'
#!/usr/bin/env bash
# STUB_RC is what a call to the loopback default exits with.
url="" token=none
while (( $# )); do
  case "$1" in http*) url="$1" ;; "Authorization: Bearer "*) token="${1##* }" ;; esac
  shift
done
echo "$url $token" >> "$CALLS"
[[ "$url" == http://127.0.0.1:37778/* && "$STUB_RC" != 0 ]] && exit "$STUB_RC"
case "$url" in */timeline) echo '{"hits":[{"id":7,"kind":"fact","review_state":"accepted","captured_at_epoch":1785312000,"snippet":"sentinel-body"}]}' ;; *) echo '{}' ;; esac
SH
chmod +x "$T/bin/curl"

home() { # <name> <forward_url or ""> <forward token or "">: a fresh MEMOIRE_HOME
  H="$T/$1"; mkdir -p "$H"
  echo local-token > "$H/token"
  [[ -z "$2" ]] || printf '{"forward_url":"%s","last_success_epoch":1}\n' "$2" > "$H/forward-status.json"
  [[ -z "$3" ]] || echo "$3" > "$H/forward-token"
}
inject() { # <exit code of the loopback default> [VAR=value...]
  local rc="$1"; shift
  : > "$T/calls"
  OUT="$(printf '{"cwd":"%s","hook_event_name":"SessionStart","session_id":"s1"}' "$T/project" \
    | env -i PATH="$T/bin:$PATH" HOME="$T/nohome" MEMOIRE_HOME="$H" MEMOIRE_INJECT=on CALLS="$T/calls" STUB_RC="$rc" "$@" \
      bash "$ROOT/scripts/memoire-inject-claude.sh" 2>/dev/null)"
}
# The reads that carry a token, as "<server> <token>", without repeats.
reads() { grep -v ' none$' "$T/calls" | sed -E 's#^(https?://[^/]+)/[^ ]* #\1 #' | sort -u; }
check() { # <case> <wanted reads> <wanted context: yes|no>
  local got; got="$(reads)"
  local ctx=no; grep -q sentinel-body <<< "$OUT" && ctx=yes
  if [[ "$got" == "$2" && "$ctx" == "$3" ]]; then echo "ok: $1"; else
    echo "FAIL: $1: reads '$got' (want '$2'), context $ctx (want $3); calls: $(tr '\n' ';' < "$T/calls")"; FAILS=$((FAILS + 1))
  fi
}

for url in "$HUB/v1" "$HUB/v1/" "$HUB"; do
  home "refused-${url//[^a-z0-9]/-}" "$url" hub-token
  inject 7; check "refused, forward_url $url: the hub, with its token" "$HUB hub-token" yes
done
home nolocal "$HUB/v1" hub-token; rm "$H/token"
inject 7; check "refused, no local token on this machine: the hub" "$HUB hub-token" yes
home envtoken "$HUB/v1" ""; echo other-token > "$T/other"
inject 7 MEMOIRE_FORWARD_TOKEN_FILE="$T/other"; check "refused: MEMOIRE_FORWARD_TOKEN_FILE names the token" "$HUB other-token" yes
home nohubtoken "$HUB/v1" ""
inject 7; check "refused, no token for the hub: nothing is sent" "" no
inject 7 MEMOIRE_TOKEN_FILE="$H/token"; check "refused: MEMOIRE_TOKEN_FILE is the local token, not the hub's" "" no

home answers "$HUB/v1" hub-token
inject 0; check "the local server answers: it keeps the reads" "$LOCAL local-token" yes
inject 22; check "the local server answers with an error: no fallback" "$LOCAL local-token" no
inject 28; check "the local server is slow: no fallback" "$LOCAL local-token" no
inject 7 MEMOIRE_BASE_URL="$LOCAL"; check "MEMOIRE_BASE_URL is set: no fallback" "$LOCAL local-token" no
inject 7 MEMOIRE_ADDR=127.0.0.1:37778; check "MEMOIRE_ADDR is set: no fallback" "$LOCAL local-token" no

home none "" hub-token
inject 7; check "no forwarder on this machine: no fallback" "$LOCAL local-token" no
home badurl "hub.test:8443/v1" hub-token
inject 7; check "a forward_url that is no http address: no fallback" "$LOCAL local-token" no

(( FAILS == 0 )) || exit 1
echo "inject-hub-fallback-test: OK"
