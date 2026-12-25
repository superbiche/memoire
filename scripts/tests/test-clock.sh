# shellcheck shell=bash
# SPDX-License-Identifier: MIT
# Copyright (C) 2026 Michel Tomas

# test-clock.sh — sourced by the tests of the hooks that wait inline. The time a
# hook takes depends on the load of the host; what it waits for and what it
# computes do not. This file measures those two:
#
#   vt <cmd>      runs a hook on a clock of the test's own: what it waits for is exact
#   cpu_ms <cmd>  the CPU time of a command and of the processes it waited for, in ms
#
# and the bound that a hook gives another program: `timeout_install` puts a stand-in for
# timeout(1) in a directory for the front of PATH. It logs its arguments, and its time
# runs out on an event instead of after a number of seconds of this host.
#
# The clock is a number (ms) in $VT/now. The hooks read the time with sa_now_ms
# (here `date +%s%N`, once EPOCHREALTIME is unset) and wait with `sleep`; under
# vt both are replaced. A sleep moves the clock by what was asked and returns at
# once; the work between two sleeps takes no time on it. $VT/naps has one line per
# sleep, "hook <ms>" or "run <ms>" (a detached run, started with --run). The world
# changes at the end of a sleep, at the clock's pace:
#
#   VT_EACH          a file appended to $VT_FILE after every sleep (a transcript that keeps growing)
#   VT_ONCE, VT_AT   a file appended to $VT_FILE once, when the clock has moved VT_AT ms
#   VT_JOIN          the sleep lasts until the sleeper's other child processes have ended
#   VT_JQ_MS         with $VT_JQ first in PATH: what one jq call costs on the clock
#   VT_EPOCH         `date +%s` reads the clock too (a script that counts in seconds)
#
# clock_install <dir> writes the stand-ins once; clock_new <dir> starts a clock
# (VT) at VT_T0 and clears the settings above.

REAL_SLEEP="$(type -P sleep)" REAL_DATE="$(type -P date)" REAL_JQ="$(type -P jq)" VT_T0=1790000000000
export REAL_SLEEP REAL_DATE REAL_JQ VT_T0

clock_install() {
  VT_BIN="$1/clock" VT_JQ="$1/clock-jq"; export VT_BIN
  mkdir -p "$VT_BIN" "$VT_JQ"
  echo 'unset EPOCHREALTIME' > "$VT_BIN/env.sh"
  cat > "$VT_BIN/tick" <<'STUB'
#!/usr/bin/env bash
now=$(( $(< "$VT/now") + $1 )); echo "$now" > "$VT/now.$$" && mv -f "$VT/now.$$" "$VT/now"
echo "$now"
STUB
  cat > "$VT_BIN/date" <<'STUB'
#!/usr/bin/env bash
[[ "$*" == "+%s%N" ]] && { echo "$(< "$VT/now")000000"; exit 0; }
[[ -n "${VT_EPOCH:-}" && "$*" == "+%s" ]] && { echo "$(( $(< "$VT/now") / 1000 ))"; exit 0; }
exec "$REAL_DATE" "$@"
STUB
  cat > "$VT_BIN/sleep" <<'STUB'
#!/usr/bin/env bash
[[ $# -eq 1 && "$1" =~ ^([0-9]+)(\.([0-9]+))?$ ]] || { echo "test clock: unexpected sleep arguments: $*" >&2; exit 1; }
frac="${BASH_REMATCH[3]}000"; ms=$(( 10#${BASH_REMATCH[1]} * 1000 + 10#${frac:0:3} ))
who=hook; grep -qzx -- --run "/proc/$PPID/cmdline" 2>/dev/null && who=run
echo "$who $ms" >> "$VT/naps"
now="$("$VT_BIN/tick" "$ms")"
[[ -n "${VT_EACH:-}" ]] && cat "$VT_EACH" >> "$VT_FILE"
if [[ -n "${VT_ONCE:-}" && ! -e "$VT/once" ]] && (( now - VT_T0 >= ${VT_AT:-0} )); then cat "$VT_ONCE" >> "$VT_FILE"; : > "$VT/once"; fi
if [[ -n "${VT_JOIN:-}" ]]; then
  for ((i = 0; i < 6000; i++)); do
    [[ -z "$(ps -o pid=,stat= --ppid "$PPID" | awk -v me="$$" '$1 != me && $2 !~ /^Z/')" ]] && break
    "$REAL_SLEEP" 0.02
  done
fi
exit 0
STUB
  cat > "$VT_JQ/jq" <<'STUB'
#!/usr/bin/env bash
"$VT_BIN/tick" "$VT_JQ_MS" >/dev/null
exec "$REAL_JQ" "$@"
STUB
  chmod +x "$VT_BIN/tick" "$VT_BIN/date" "$VT_BIN/sleep" "$VT_JQ/jq"
}
clock_new() {
  export VT="$1"; mkdir -p "$VT"; echo "$VT_T0" > "$VT/now"; : > "$VT/naps"
  unset VT_FILE VT_EACH VT_ONCE VT_AT VT_JOIN VT_JQ_MS VT_EPOCH
}
vt() { env BASH_ENV="$VT_BIN/env.sh" PATH="$VT_BIN:$PATH" "$@"; }
waited() { awk -v who="$1" '$1 == who { n += $2 } END { print n + 0 }' "$VT/naps"; }   # hook|run: ms asked of sleep

cpu_ms() {
  local TIMEFORMAT='%U %S' t
  t="$( { time "$@" >/dev/null 2>&1; } 2>&1 )"
  # the locale may write a comma; no measure at all must not pass a limit
  LC_ALL=C awk '{ gsub(",", "."); ms = ($1 + $2) * 1000; printf "%d", (ms >= 1 ? ms : 999999999) }' <<<"$t"
}

# timeout_install <dir> <match> [ready]: writes <dir>/timeout, for the front of PATH. Each call adds its
# arguments to <dir>/timeout.args. For a call `[-k <kill>] <bound> <cmd...>` whose arguments hold <match>, the
# bound is over as soon as the file <ready> exists (its own timer would send the same SIGALRM), never before;
# without <ready> it is never over. Every other call goes to timeout(1) unchanged.
timeout_install() {
  local real; real="$(type -P timeout)" || return 1
  [[ "$real" != "$1/timeout" ]] || real="$(PATH="${PATH//"$1:"/}" type -P timeout)"
  mkdir -p "$1"; : > "$1/timeout.args"
  { echo '#!/usr/bin/env bash'
    printf 'real=%q match=%q ready=%q log=%q\n' "$real" "$2" "${3:-}" "$1/timeout.args"
    cat <<'STUB'
printf '%s\n' "$*" >> "$log"
[[ "$*" == *"$match"* ]] || exec "$real" "$@"
if [[ "$1" == -k ]]; then set -- "$1" "$2" 600 "${@:4}"; else set -- 600 "${@:2}"; fi
[[ -z "$ready" ]] || ( while [[ ! -e "$ready" ]]; do kill -0 $$ 2>/dev/null || exit; sleep 0.02; done; kill -ALRM $$ ) </dev/null >/dev/null 2>&1 &
exec "$real" "$@"
STUB
  } > "$1/timeout"
  chmod +x "$1/timeout"
}
