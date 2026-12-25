#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (C) 2026 Michel Tomas
set -euo pipefail

# capture-project-wiring-test.sh — proves the LIVE capture adapters route
# project attribution through the shared resolver (liaison:D238 project-identity
# slice, 2026-07-18). Covers memoire-capture-text.sh, the codex live
# wrapper that execs it, and the CC hook adapter memoire-capture-claude.sh.
#
# Pure and offline: a stub queue bin captures the -project argument, a fixture
# registry drives resolution, nothing writes to Memoire or the live registry.
# The rollout backfill's wiring is covered by turn-ingest-adapter-test.sh;
# the native opencode adapter by tests/foreign/opencode-capture.sh; the
# resolver core by resolve-project-test.sh.

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
TEXT_SCRIPT="$ROOT/scripts/memoire-capture-text.sh"
CODEX_SCRIPT="$ROOT/scripts/memoire-capture-codex.sh"
CLAUDE_SCRIPT="$ROOT/scripts/memoire-capture-claude.sh"

command -v jq >/dev/null || { echo "SKIP: jq not available"; exit 0; }

fail() { echo "FAIL: $1" >&2; exit 1; }

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

# Stub queue bin: echo the -project value the adapter resolved, and record the
# call. The CC hook keeps the writer's stdout out of the hook's stdout (it is
# model context there), so its cases read the record instead.
STUB="$TMP/memoire-queue"
STUB_CALLS="$TMP/stub-calls"
export STUB_CALLS
cat > "$STUB" <<'STUBEOF'
#!/usr/bin/env bash
while [[ $# -gt 0 ]]; do
  if [[ "$1" == "-project" ]]; then
    printf 'PROJECT=%s\n' "${2:-}"
    printf 'PROJECT=%s\n' "${2:-}" >> "$STUB_CALLS"
  fi
  shift
done
exit 0
STUBEOF
chmod +x "$STUB"

REG="$TMP/registry.json"
cat > "$REG" <<'JSON'
{
  "schema": "liaison-memoire-projects/1",
  "projects": {
    "client-projfoo": { "display": "projfoo", "paths": ["/home/user/projfoo"] }
  }
}
JSON

export MEMOIRE_QUEUE_BIN="$STUB"
export MEMOIRE_PROJECTS_REGISTRY="$REG"
export LIAISON_PROJECTS_REGISTRY="$TMP/none.json" MEMOIRE_PROJECT_DIRS="$TMP/none/project-dirs"
unset MEMOIRE_PROJECT CLAUDE_PROJECT_DIR

proj_of() { sed -n 's/^PROJECT=//p' <<<"$1" | head -1; }

# CC hook cases: run the hook on a payload, return what the stub recorded and
# fail if the hook printed anything.
claude_calls() {
  local payload="$1" out
  : > "$STUB_CALLS"
  out="$(printf '%s' "$payload" | "$CLAUDE_SCRIPT" 2>/dev/null)"
  [[ -z "$out" ]] || fail "claude: hook stdout must stay empty, got '$out'"
  cat "$STUB_CALLS"
}

# --- memoire-capture-text.sh --------------------------------------------------
# Registry hit: CWD_VALUE (=MEMOIRE_CWD) resolves through the registry.
out="$(MEMOIRE_CWD=/home/user/projfoo "$TEXT_SCRIPT" --text hi 2>/dev/null)"
[[ "$(proj_of "$out")" == "client-projfoo" ]] \
  || fail "text: registry hit expected client-projfoo, got '$(proj_of "$out")'"

# An unmapped dir never names a project (Fibery #569): one key for all of them.
out="$(MEMOIRE_CWD=/home/user/otherproj "$TEXT_SCRIPT" --text hi 2>/dev/null)"
[[ "$(proj_of "$out")" == "scratch" ]] \
  || fail "text: unmapped dir must give scratch, got '$(proj_of "$out")'"

# MEMOIRE_PROJECT env override wins and is not double-applied.
out="$(MEMOIRE_PROJECT=forced MEMOIRE_CWD=/home/user/projfoo "$TEXT_SCRIPT" --text hi 2>/dev/null)"
[[ "$(proj_of "$out")" == "forced" ]] \
  || fail "text: MEMOIRE_PROJECT override must win, got '$(proj_of "$out")'"

# --- codex live wrapper (execs memoire-capture-text.sh) -----------------------
# The wrapper must NOT pre-set MEMOIRE_PROJECT to basename (that would defeat
# the registry). MEMOIRE_CWD is the launch/session dir here.
out="$(MEMOIRE_CWD=/home/user/projfoo "$CODEX_SCRIPT" --text hi 2>/dev/null)"
[[ "$(proj_of "$out")" == "client-projfoo" ]] \
  || fail "codex wrapper: registry hit expected client-projfoo, got '$(proj_of "$out")'"

# --- memoire-capture-claude.sh (CC hook) --------------------------------------
# The hook resolves from the payload .cwd (session home).
out="$(claude_calls '{"cwd":"/home/user/projfoo","hook_event_name":"PostToolUse","session_id":"s1"}')"
[[ "$(proj_of "$out")" == "client-projfoo" ]] \
  || fail "claude: registry hit expected client-projfoo, got '$(proj_of "$out")'"

out="$(claude_calls '{"cwd":"/home/user/otherproj","hook_event_name":"PostToolUse","session_id":"s1"}')"
[[ "$(proj_of "$out")" == "scratch" ]] \
  || fail "claude: unmapped dir must give scratch, got '$(proj_of "$out")'"

# The payload .cwd follows every `cd`; the session keeps its home (liaison:D238).
out="$(CLAUDE_PROJECT_DIR=/home/user/projfoo claude_calls '{"cwd":"/home/user/otherproj","hook_event_name":"PostToolUse","session_id":"s1"}')"
[[ "$(proj_of "$out")" == "client-projfoo" ]] \
  || fail "claude: a session that moved must keep its project, got '$(proj_of "$out")'"

out="$(MEMOIRE_PROJECT=forced claude_calls '{"cwd":"/home/user/projfoo","hook_event_name":"PostToolUse","session_id":"s1"}')"
[[ "$(proj_of "$out")" == "forced" ]] \
  || fail "claude: MEMOIRE_PROJECT override must win, got '$(proj_of "$out")'"

# Fail-open when the resolver script is missing: the capture is kept, no
# directory name becomes a project.
out="$(MEMOIRE_RESOLVE_PROJECT=/no/such/resolver.sh MEMOIRE_CWD=/home/user/projfoo \
  "$TEXT_SCRIPT" --text hi 2>/dev/null)"
[[ "$(proj_of "$out")" == "scratch" ]] \
  || fail "text: missing resolver must give scratch, got '$(proj_of "$out")'"
# The same in every reader that carries its own copy of the wiring.
for f in capture-claude capture-text capture-claude-transcripts attribute-claude capture-acpx capture-opencode capture-codex-rollout; do
  got="$(RESOLVER=/no/such/resolver.sh RESOLVED="$TMP/resolved" bash -c '
    await() { wait "$1"; }
    eval "$(sed -n "/^memoire_resolve_v() {/,/^}/p" "$1")"
    memoire_resolve_v /home/user/projfoo; printf "%s|%s|%s" "$MRP_KEY" "$MRP_ROOT" "$MRP_SOURCE"
  ' _ "$ROOT/scripts/memoire-$f.sh" 2>/dev/null)"
  [[ "$got" == "scratch||" ]] || fail "$f: missing resolver must give scratch, got '$got'"
done

# --- liaison:D239 kill switches -------------------------------------------------------
# Session-level env gates the whole adapter run — even with a broken resolver
# (the env check is adapter-local by design).
out="$(MEMOIRE_CAPTURE=off MEMOIRE_CWD=/home/user/projfoo "$TEXT_SCRIPT" --text hi 2>/dev/null)"
[[ -z "$out" ]] || fail "text: MEMOIRE_CAPTURE=off must capture nothing, got '$out'"
out="$(MEMOIRE_CAPTURE=off MEMOIRE_RESOLVE_PROJECT=/no/such/resolver.sh \
  MEMOIRE_CWD=/home/user/projfoo "$TEXT_SCRIPT" --text hi 2>/dev/null)"
[[ -z "$out" ]] || fail "text: MEMOIRE_CAPTURE=off must gate even without resolver, got '$out'"
out="$(MEMOIRE_CAPTURE=off MEMOIRE_CLAUDE_HOOK_LOG="$TMP/hook.log" \
  claude_calls '{"cwd":"/home/user/projfoo","hook_event_name":"PostToolUse","session_id":"s1"}')"
[[ -z "$out" ]] || fail "claude: MEMOIRE_CAPTURE=off must capture nothing, got '$out'"

# Repo-level: capture: false in the nearest .memoire gates via the resolver,
# and MEMOIRE_PROJECT does not bypass it (override and toggle are orthogonal).
KOFF="$TMP/killrepo"
mkdir -p "$KOFF/sub"
printf 'project: killrepo-key\ncapture: false\n' > "$KOFF/.memoire"
out="$(MEMOIRE_CWD="$KOFF" "$TEXT_SCRIPT" --text hi 2>/dev/null)"
[[ -z "$out" ]] || fail "text: .memoire capture:false must capture nothing, got '$out'"
out="$(MEMOIRE_CWD="$KOFF/sub" "$TEXT_SCRIPT" --text hi 2>/dev/null)"
[[ -z "$out" ]] || fail "text: .memoire capture:false must gate from subdir, got '$out'"
out="$(MEMOIRE_PROJECT=forced MEMOIRE_CWD="$KOFF" "$TEXT_SCRIPT" --text hi 2>/dev/null)"
[[ -z "$out" ]] || fail "text: MEMOIRE_PROJECT must not bypass capture:false, got '$out'"
out="$(MEMOIRE_CLAUDE_HOOK_LOG="$TMP/hook.log" \
  claude_calls "$(printf '{"cwd":"%s","hook_event_name":"PostToolUse","session_id":"s1"}' "$KOFF")")"
[[ -z "$out" ]] || fail "claude: .memoire capture:false must capture nothing, got '$out'"

# Either directory turns capture off: where the event happened, and the home.
for pair in "$KOFF /home/user/projfoo" "/home/user/projfoo $KOFF"; do
  read -r at home <<<"$pair"
  out="$(CLAUDE_PROJECT_DIR="$home" MEMOIRE_CLAUDE_HOOK_LOG="$TMP/hook.log" \
    claude_calls "$(printf '{"cwd":"%s","hook_event_name":"PostToolUse","session_id":"s1"}' "$at")")"
  [[ -z "$out" ]] || fail "claude: capture:false must gate at $at, home $home, got '$out'"
done

# A .memoire WITHOUT capture: false must not gate — and its project: key wins.
MON="$TMP/memrepo"
mkdir -p "$MON"
printf 'project: memrepo-key\n' > "$MON/.memoire"
out="$(MEMOIRE_CWD="$MON" "$TEXT_SCRIPT" --text hi 2>/dev/null)"
[[ "$(proj_of "$out")" == "memrepo-key" ]] \
  || fail "text: .memoire project key must win, got '$(proj_of "$out")'"

# --- Memoire's own reads carry a mark (Fibery #3097) --------------------------
cat > "$TMP/payload-queue" <<'STUBEOF'
#!/usr/bin/env bash
while [[ $# -gt 0 ]]; do [[ "$1" == "-payload-file" ]] && cat "$2" > "$STUB_CALLS"; shift; done
STUBEOF
chmod +x "$TMP/payload-queue"
for pair in "mcp__memoire__memoire_search memoire" "mcp__other__search null" "Bash null"; do
  read -r tool want <<<"$pair"
  out="$(MEMOIRE_QUEUE_BIN="$TMP/payload-queue" claude_calls "$(jq -nc --arg t "$tool" \
    '{cwd: "/home/user/projfoo", hook_event_name: "PostToolUse", session_id: "s1", tool_name: $t, tool_use_id: "u1", tool_response: "mcp__memoire__"}')")"
  [[ "$(jq -r '[.source_tool, .tool_name, .tool_response] | map(tostring) | join(" ")' <<<"$out")" == "$want $tool mcp__memoire__" ]] \
    || fail "claude: source_tool of $tool must be $want and the payload whole, got '$out'"
done

echo "capture-project-wiring-test: OK"
