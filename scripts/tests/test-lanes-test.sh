#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (C) 2026 Michel Tomas
set -euo pipefail

# test-lanes-test.sh — the L0011 test split. Every test lane runs in exactly one
# place: the public `make test` (Makefile) or the ledger's `make test`
# (Makefile.ledger, present only in the private ledger). No lane is dropped
# silently, and no public lane depends on a ledger-only marker file.

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT"
fail() { echo "FAIL: $1" >&2; exit 1; }

# A lane is invoked on a recipe line: "<tab>[...]bash|python3 [...]<path>".
invocations() { # <makefile> <path>
  [[ -f "$1" ]] || { echo 0; return; }
  grep -cE "^	.*(bash|python3) ([^ ]+ )*${2//./\\.}( |$)" "$1" || true
}

# 1. The public Makefile carries no home/ledger marker split.
grep -q 'HOME_TREE' Makefile && fail "Makefile still switches lanes on a ledger marker (HOME_TREE)"
grep -qE '^test-home:' Makefile && fail "Makefile still has a test-home target"

# 2. Every lane runs exactly once, in one of the two Makefiles.
shopt -s nullglob
lanes=(scripts/tests/*-test.sh scripts/tests/*-test.py bench/derive/tests/*-test.sh)
for lane in "${lanes[@]}"; do
  # A python helper driven by its same-named shell lane is not a lane.
  [[ "$lane" == *.py && -f "${lane%.py}.sh" ]] && continue
  pub="$(invocations Makefile "$lane")"
  led="$(invocations Makefile.ledger "$lane")"
  total=$((pub + led))
  [[ "$total" -eq 1 ]] || fail "$lane runs $pub time(s) in Makefile and $led in Makefile.ledger; exactly one is required"
done

# 3. The ledger Makefile lists exactly the ledger lanes, and they are the
# lanes whose subject is private (deployment, fleet registry,
# cutover tooling). The public Makefile runs none of them.
ledger_lanes=(
  scripts/tests/memoire-projects-lint-test.sh
  scripts/tests/cdk8s-manifest-contract-test.sh
  scripts/tests/deploy-parity-test.sh
  scripts/tests/export-manifest-test.sh
)
if [[ -f Makefile.ledger ]]; then
  for lane in "${ledger_lanes[@]}"; do
    [[ "$(invocations Makefile.ledger "$lane")" -eq 1 ]] || fail "$lane must run in Makefile.ledger"
  done
fi
for lane in "${ledger_lanes[@]}"; do
  [[ "$(invocations Makefile "$lane")" -eq 0 ]] || fail "$lane is a ledger lane but runs in the public Makefile"
done

# 4. The public `make test` reaches every public lane: they sit on the recipe
# of `test` or of a target `test` depends on (test-core, test-ops).
deps="$(awk -F: '/^test:/{print $2; exit}' Makefile)"
for t in test-core test-ops; do
  [[ " $deps " == *" $t "* ]] || fail "make test does not depend on $t"
done

# 5. The PostgreSQL lane runs every Go test of the API: one `go test` over the
# whole tree, without a flag that leaves tests out. A Go file that reads
# MEMOIRE_TEST_PG_URL anywhere else would never see a server.
pg_recipe="$(sed -n '/^test-pg:/,/^$/p' Makefile)"
[[ "$(grep -c 'go test' <<<"$pg_recipe")" -eq 1 ]] || fail "test-pg must be a single go test"
grep -qE 'MEMOIRE_TEST_PG_URL=.* go test .*\./services/api/\.\.\.( |$)' <<<"$pg_recipe" ||
  fail "test-pg does not run all of ./services/api/... with MEMOIRE_TEST_PG_URL"
grep -qE -- ' --?(test\.)?(run|skip|short|list)\b' <<<"$pg_recipe" &&
  fail "test-pg leaves tests out (-run, -skip, -short or -list)"
outside="$(grep -rl --include='*.go' --exclude-dir=node_modules --exclude-dir=tmp MEMOIRE_TEST_PG_URL . |
  grep -v '^\./services/api/' || true)"
[[ -z "$outside" ]] || fail "PostgreSQL tests outside services/api, which test-pg does not reach: $outside"
# Inside that tree, a test still runs nowhere when it waits for another variable
# or when the lane's build context excludes its file; the job stays green.
pg_tags="$(sed -n "s/^GO_TAGS := //p" Makefile)"
grep -qF -- "-tags '\$(GO_TAGS)'" <<<"$pg_recipe" || fail "test-pg does not build with GO_TAGS"
# The two commands below take their server from a variable of their own.
left_out="$(GOWORK=off go run ./scripts/tests/pg-test-gates/main.go -tags "$pg_tags" -var MEMOIRE_TEST_PG_URL \
  -allow services/api/cmd/pgshadow/main.go:MEMOIRE_PG_URL \
  -allow services/api/cmd/searchcompare/main.go:MEMOIRE_PG_URL services/api)" ||
  fail "test-pg leaves tests out, or pg-test-gates could not judge: $left_out"

# CI runs the lane on every event, and its failure fails the workflow. Only the
# keys of the job and of the step that runs the lane count: another job or step
# may have conditions of its own.
pg_job="$(awk '/^  [A-Za-z0-9_-]+:/{on = ($1 == "test-pg:")} on' .github/workflows/ci.yml)"
run_line='^ +(- +)?run: +make test-pg *( #.*)?$'
grep -qE "$run_line" <<<"$pg_job" || fail "the CI job test-pg does not run make test-pg"
pg_keys="$(awk -v run_line="$run_line" '
  function flush() { if (step ~ /./ && lane) printf "%s", step; step = ""; lane = 0 }
  /^    steps:/ { steps = 1; next }
  /^    [^ #-]/ { flush(); steps = 0 }
  !steps { print; next }
  match($0, /^ +- /) { if (!dash) dash = RLENGTH; if (RLENGTH == dash) flush() }
  { step = step $0 "\n"; if ($0 ~ run_line) lane = 1 }
  END { flush() }
' <<<"$pg_job")"
key() { printf '^ +(- +)?["'\'']?%s["'\'']?[[:space:]]*:' "$1"; }
grep -qE "$(key if)" <<<"$pg_keys" && fail "the CI job test-pg, or its lane step, is conditional (if)"
may_fail="$(grep -E "$(key continue-on-error)" <<<"$pg_keys" |
  grep -vE ':[[:space:]]*(false|False|FALSE)[[:space:]]*([[:space:]]#.*)?$' || true)"
[[ -z "$may_fail" ]] || fail "a failure of the CI job test-pg does not fail the workflow (continue-on-error)"

# 6. `make test` shows this host's capture coverage and never publishes it: the
# published file belongs to the coverage timer.
plan="$(env -u MAKEFLAGS -u MAKELEVEL -u MFLAGS make -n test 2>/dev/null)" || fail "make -n test failed"
grep -qE 'memoire-coverage\.py --print *(;|$)' <<<"$plan" || fail "make test does not show the capture coverage"
grep -E 'memoire-coverage\.py|coverage-timer\.sh' <<<"$plan" | grep -qE -- '--publish|install|run-once' &&
  fail "make test publishes this host's capture coverage"

echo "test-lanes-test: OK"
