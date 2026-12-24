#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (C) 2026 Michel Tomas
set -uo pipefail

# memoire-inject-envelope.sh — SessionStart hook wrapper for harnesses that
# require the Claude-compatible JSON envelope on hook stdout (qwen-code:
# plain stdout is NOT injected into model context; the envelope is —
# measured live 2026-07-12, qwen-code 0.19.9; see
# inbox/2026-07-12-liaison-qwen-inject-needs-envelope.md).
#
# No logic fork: runs the real inject script (stdin passed through so it can
# read the hook JSON) and wraps its stdout as
#   {"hookSpecificOutput": {"hookEventName": "SessionStart", "additionalContext": "..."}}
# Empty inject output emits nothing — which is the default: the inject script
# prints nothing unless MEMOIRE_INJECT is on, and no-output is how qwen-code
# is told there is no additional context. Fail-open: any error exits 0 so session
# start is never blocked.
#
# The payload travels to jq via the printf builtin on stdin, never as exec
# argv — a single argv entry caps at ~128 KiB on Linux (MAX_ARG_STRLEN) and
# would silently drop large valid contexts, besides exposing the context in
# /proc/*/cmdline. printf '%s\n' restores the one trailing newline that
# command substitution strips, keeping the wrapped payload byte-identical to
# the inner script's plain stdout.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" 2>/dev/null && pwd)" || exit 0
INJECT="$SCRIPT_DIR/memoire-inject-claude.sh"

command -v jq >/dev/null 2>&1 || exit 0
[[ -x "$INJECT" ]] || exit 0

# Bound the inner script so a hang (blocked stdin/token read, stuck curl)
# cannot stall session start; the inner curl timeouts are 2s each, so 10s is
# generous. TERM then KILL (-k): a TERM-ignoring inner process must still
# die. The deadline must be a POSITIVE integer — GNU timeout treats 0 as "no
# timeout" — so junk or 0 falls back to the default (same discipline as the
# sweep's CAPTURE_TIMEOUT). Without coreutils timeout the wrapper suppresses
# injection entirely (fail-open) rather than run unbounded.
DEADLINE_S="${MEMOIRE_INJECT_WRAPPER_TIMEOUT:-10}"
[[ "$DEADLINE_S" =~ ^[1-9][0-9]*$ ]] || DEADLINE_S=10
command -v timeout >/dev/null 2>&1 || exit 0

# The command substitution below returns when the LAST holder of its pipe
# closes it, not when the inner script dies, so the deadline must reach every
# descendant. `timeout` alone does not guarantee that: uutils timeout (Ubuntu
# 26) sends the -k KILL to its direct child only, and no timeout touches a
# background child that outlives an inner script which exited by itself. So
# timeout runs as the leader of its own process group (`set -m` gives one to
# each background job) and the whole group is killed once timeout returns.
# `<&0` keeps the hook JSON on the inner script's stdin.
run_bounded() {
  exec 2>/dev/null
  set -m
  timeout -k 2 "$DEADLINE_S" "$INJECT" <&0 &
  local group=$! rc=0
  wait "$group" || rc=$?
  kill -KILL -- "-$group"
  exit "$rc"
}

CONTEXT="$(run_bounded)" || CONTEXT=""
[[ -n "$CONTEXT" ]] || exit 0

printf '%s\n' "$CONTEXT" | jq -Rsc \
  '{hookSpecificOutput: {hookEventName: "SessionStart", additionalContext: .}}' 2>/dev/null
exit 0
