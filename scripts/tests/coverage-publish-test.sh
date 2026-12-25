#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (C) 2026 Michel Tomas
set -uo pipefail

# coverage-publish-test.sh — who writes this host's capture coverage file, and
# where. ~/.agents is a git checkout that follows its remote, and a local change
# to a tracked file stops it. So scripts/memoire-coverage.py writes only with
# --publish, and never a file git would report. Offline: a fake home whose
# .agents is a git repository, and a stub systemctl.
#
#   tests    what `make test-ops` runs on a fleet host leaves the checkout clean,
#            and so does every run without --publish
#   refuse   --publish leaves alone a file that git tracks or does not ignore
#   publish  an ignored file is written, and the checkout stays clean
#   timer    scripts/coverage-timer.sh: the units, and the command they run,
#            refresh the file without a commit

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
COVERAGE="$ROOT/scripts/memoire-coverage.py"
for tool in python3 git make; do
  command -v "$tool" >/dev/null || { echo "SKIP: $tool not available"; exit 0; }
done

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
fail() { echo "FAIL: $1" >&2; exit 1; }
ok() { echo "ok: $1"; }

A="$WORK/home/.agents" OUT="$WORK/home/.agents/coverage/memoire.json"
mkdir -p "$A/coverage" "$WORK/bin"
cat > "$WORK/bin/systemctl" <<'STUB'
#!/usr/bin/env bash
# answers the producer's questions; records what the installer asks for
case "${2:-}" in is-active) echo inactive; exit 3 ;; show) exit 0 ;; esac
echo "$*" >> "$STUB_LOG"
STUB
chmod +x "$WORK/bin/systemctl"
export STUB_LOG="$WORK/systemctl.log"; : > "$STUB_LOG"

agit() {
  env -u GIT_DIR -u GIT_WORK_TREE -u GIT_INDEX_FILE git -C "$A" -c user.name=t -c user.email=t@example.invalid \
    -c commit.gpgsign=false -c core.hooksPath=/dev/null "$@"
}
fleet() { # fleet <cmd...>: with the defaults of a fleet host, under the fake home
  env -u MAKEFLAGS -u MAKELEVEL -u MFLAGS -u XDG_CONFIG_HOME -u MEMOIRE_SYSTEMCTL -u MEMOIRE_CAPTURE_LANES \
    -u MEMOIRE_HARNESS_INVENTORY -u MEMOIRE_ACPX_REGISTRY -u MEMOIRE_COVERAGE_OUT -u MEMOIRE_REPO_ROOT \
    HOME="$WORK/home" MEMOIRE_HOME="$WORK/home/.memoire" PATH="$WORK/bin:$PATH" "$@" >"$WORK/stdout" 2>"$WORK/stderr"
  RC=$?
}
said() { echo "rc=$RC $(cat "$WORK/stdout" "$WORK/stderr")"; }
state() { agit status --porcelain; }
clean() { [[ -z "$(state)" ]]; }

cat > "$A/harnesses.json" <<'JSON'
{"schema": "liaison-harness-registry/1", "harnesses": {
  "codex": {"status": "active", "added": "2026-05-16", "aliases": [], "acpx_agents": ["codex"], "launch_surfaces": ["codex"], "native_cli": "codex", "config_home": "~/.codex"}}}
JSON
echo '{"schema": "liaison-acpx-registry/1", "agents": {"codex": {"command": "y"}}}' > "$A/acpx.json"
echo '{"committed": "by another host"}' > "$OUT"
{ agit init -q && agit add -A && agit commit -qm init; } || fail "fixture: the checkout"
clean || fail "fixture: the checkout is not clean"

# tests
grep -qE '^test-ops:(.* )?coverage-print( |$)' "$ROOT/Makefile" || fail "tests: test-ops does not run coverage-print"
fleet make -s -C "$ROOT" coverage-print
[[ $RC == 0 ]] && grep -qE 'route\(s\), [0-9]+ gap\(s\)$' "$WORK/stdout" || fail "tests: coverage-print: $(said)"
clean || fail "tests: test-ops changed the followed checkout: $(state)"
for flags in "" --print --no-write "--print --no-write" --strict; do
  read -r -a args <<<"$flags"
  fleet python3 -I "$COVERAGE" "${args[@]}"
  clean || fail "tests: a run with '$flags' changed the followed checkout"
done
fleet python3 -I "$COVERAGE"
[[ $RC == 0 ]] && grep -q -- '--publish writes' "$WORK/stdout" || fail "tests: a run that writes nothing must say so: $(said)"
ok "a run without --publish, test-ops included, leaves the followed checkout clean"

# refuse
refused() { [[ $RC == 2 ]] && grep -q "not written: $1" "$WORK/stderr"; }
fleet python3 -I "$COVERAGE" --publish
refused "git tracks it" && clean || fail "refuse: tracked file: $(said) $(state)"
echo '/coverage/' > "$A/.gitignore"; agit add .gitignore; agit commit -qm ignore
fleet python3 -I "$COVERAGE" --publish
refused "git tracks it" && clean || fail "refuse: ignored, but still tracked: $(said) $(state)"
agit rm -q --cached coverage/memoire.json; : > "$A/.gitignore"; agit add .gitignore; agit commit -qm untrack
fleet python3 -I "$COVERAGE" --publish
refused "git does not ignore it" && grep -q 'by another host' "$OUT" || fail "refuse: neither tracked nor ignored: $(said)"
ok "--publish leaves alone a file git would report"

# publish
echo '/coverage/' > "$A/.gitignore"; agit add .gitignore; agit commit -qm ignore-again
fleet env GIT_DIR="$WORK/nowhere" python3 -I "$COVERAGE" --publish
[[ $RC == 0 ]] && grep -q '"liaison-coverage/1"' "$OUT" && clean || fail "publish: ignored file: $(said) $(state)"
fleet env MEMOIRE_COVERAGE_OUT="$WORK/plain/memoire.json" python3 -I "$COVERAGE" --publish
[[ $RC == 0 && -s "$WORK/plain/memoire.json" ]] || fail "publish: outside any repository: $(said)"
ok "--publish writes an ignored file, and the checkout stays clean"

# timer
SVC="$WORK/home/.config/systemd/user/memoire-coverage.service" TIM="${WORK}/home/.config/systemd/user/memoire-coverage.timer"
timer() { : > "$STUB_LOG"; fleet bash "$ROOT/scripts/coverage-timer.sh" "$1"; }
asked() { [[ "$(cat "$STUB_LOG")" == "$1" ]] || fail "timer: systemctl was asked: $(cat "$STUB_LOG")"; }
timer install
[[ $RC == 0 && -f "$SVC" && -f "$TIM" ]] || fail "timer: install: $(said)"
asked "--user daemon-reload"$'\n'"--user enable --now memoire-coverage.timer"
grep -qx 'OnCalendar=hourly' "$TIM" && grep -qx 'Persistent=true' "$TIM" && grep -qx 'WantedBy=timers.target' "$TIM" ||
  fail "timer: the timer unit: $(cat "$TIM")"
read -r -a exec_start <<<"$(sed -n 's/^ExecStart=//p' "$SVC")"
[[ "${exec_start[*]}" == "$ROOT/scripts/memoire-coverage.py --publish" ]] || fail "timer: ExecStart=${exec_start[*]}"
python3 -I - "$OUT" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
d["generated_at"] = "2026-01-01T00:00:00+00:00"
json.dump(d, open(sys.argv[1], "w"))
PY
head="$(agit rev-parse HEAD)"
fleet "${exec_start[@]}"
[[ $RC == 0 ]] || fail "timer: the command of the service: $(said)"
python3 -I - "$OUT" "$A/harnesses.json" <<'PY' || fail "timer: the published file is not fresh"
import datetime as dt, hashlib, json, sys
d = json.load(open(sys.argv[1]))
age = dt.datetime.now(dt.timezone.utc) - dt.datetime.fromisoformat(d["generated_at"])
assert dt.timedelta(0) <= age < dt.timedelta(days=1), age
assert d["inventory_sha256"] == hashlib.sha256(open(sys.argv[2], "rb").read()).hexdigest()
PY
clean && [[ "$(agit rev-parse HEAD)" == "$head" ]] || fail "timer: the followed checkout changed: $(state)"
timer run-once; asked "--user start memoire-coverage.service"
timer uninstall; asked "--user disable --now memoire-coverage.timer"$'\n'"--user daemon-reload"
[[ ! -e "$SVC" && ! -e "$TIM" ]] || fail "timer: uninstall left the units"
ok "the timer refreshes the file every hour, without a commit"

echo "coverage-publish-test: all ok"
