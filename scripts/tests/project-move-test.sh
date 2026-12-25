#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (C) 2026 Michel Tomas
set -euo pipefail

# project-move-test.sh — regression test for memoire-project-move.sh
# (liaison:D238 project-identity slice + liaison:D239 identity v2, 2026-07-18). Builds a tiny
# fixture DB from the real schema migrations (through 0010), exercises
# --from-path and --plan in dry-run, asserts the apply double-gate refuses,
# then runs ONE double-gated --apply against a throwaway COPY of the fixture
# to assert the identity-table re-key end-state. Sections 7-9 (Fibery #237)
# apply to copies of a fully migrated store: derive_intents, a target that
# already holds rows, refused scopes. Section 10 (Fibery #3582): an alias that
# is another entry's key. Section 11 (Fibery #3583): observation_usage.
# Section 12 (Fibery #3584): registry paths with trailing slashes. Section 13
# (Fibery #3608): registry paths that are not normalized. Section 14 (Fibery
# #4114): two projects that share a key and sessions that visit. It NEVER touches the
# live store — everything lives under mktemp.

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
SCRIPT="$ROOT/scripts/memoire-project-move.sh"

command -v jq >/dev/null || { echo "SKIP: jq not available"; exit 0; }
command -v sqlite3 >/dev/null || { echo "SKIP: sqlite3 not available"; exit 0; }

fail() { echo "FAIL: $1" >&2; exit 1; }

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP" 2>/dev/null || true' EXIT
DB="$TMP/fixture.db"

for m in 0001_initial 0004_derivation 0005_observation_review_log 0006_derivation_model 0007_governance_v1 \
         0008_review_queue_indexes 0009_derivation_run_created_ns 0010_project_identity; do
  sqlite3 "$DB" < "$ROOT/schema/${m}.sql" >/dev/null || fail "schema $m failed to apply"
done

sqlite3 "$DB" <<'SQL'
INSERT INTO sessions(session_id,project,client,started_at_epoch) VALUES
 ('s_pinf','infra','cc',1000),('s_sinf','infra','cc',1001),
 ('s_pherm','app-one','cc',1002),('s_hermie','app-one-alt','cc',1003),
 ('s_sib','infrastructure','cc',1005);
INSERT INTO events(idempotency_key,session_id,project,source_adapter,event_type,cwd,payload_json,occurred_at_epoch,received_at_epoch) VALUES
 ('e1','s_pinf','infra','cc','x','/home/ops/dev/alpha/infra','{}',1000,1000),
 ('e2','s_pinf','infra','cc','x','/home/ops/dev/alpha/infra/servers/srv-one','{}',1000,1000),
 ('e3','s_sinf','infra','cc','x','/home/ops/dev/client-a/infra','{}',1001,1001),
 ('e4','s_pherm','app-one','cc','x','/home/ops/dev/alpha/app-one','{}',1002,1002),
 ('e5','s_hermie','app-one-alt','cc','x','/home/ops/dev/alpha/app-one','{}',1003,1003),
 ('e7','s_sib','infrastructure','cc','x','/home/ops/dev/alpha/infrastructure','{}',1005,1005);
INSERT INTO observations(event_id,project,session_id,kind,text,occurred_at_epoch,created_at_epoch,content_hash) VALUES
 (1,'infra','s_pinf','typed','a',1000,1000,'sha256:1'),
 (4,'app-one','s_pherm','typed','b',1002,1002,'sha256:2'),
 (5,'app-one-alt','s_hermie','typed','c',1003,1003,'sha256:3');
INSERT INTO derivation_runs(id,project,session_id,provider,data_boundary,derivation_version,input_hash,window_start_epoch,window_end_epoch,status,created_at_epoch) VALUES
 ('dr4','app-one','s_pherm','rules','local','1','h4',1002,1002,'done',1002),
 ('dr5','app-one-alt','s_hermie','rules','local','1','h5',1003,1003,'done',1003);
-- Schema 0010 identity rows for the app-one->personal-app-one move:
-- one root that merges cleanly, one root the target ALREADY knows (PK
-- collision -> old row dropped, not duplicated), one stale alert to drop.
INSERT INTO project_roots(project,root,source,first_seen_epoch,last_seen_epoch) VALUES
 ('app-one','/home/ops/dev/alpha/app-one','basename',1002,1002),
 ('app-one','/home/ops/old/app-one','basename',1002,1002),
 ('personal-app-one','/home/ops/old/app-one','registry',900,900);
INSERT INTO project_identity_alerts(project,root,known_root,source,first_seen_epoch,last_seen_epoch,event_count) VALUES
 ('app-one','/tmp/scratch/app-one','/home/ops/dev/alpha/app-one','basename',1002,1002,3);
SQL

REG="$TMP/reg.json"
cat > "$REG" <<'JSON'
{
  "schema": "liaison-memoire-projects/1",
  "projects": {
    "personal-infra":  { "display": "infra",  "paths": ["/home/ops/dev/alpha/infra"], "aliases": [] },
    "client-a-infra": { "display": "infra",  "paths": ["/home/ops/dev/client-a/infra"], "aliases": [] },
    "personal-app-one": { "display": "app-one", "paths": ["/home/ops/dev/alpha/app-one"], "aliases": ["app-one-alt"] }
  }
}
JSON

snapshot() { sqlite3 "$DB" "SELECT project,count(*) FROM events GROUP BY project ORDER BY project;" | tr '\n' ';'; }
BEFORE="$(snapshot)"

# 1. from-path component boundary: /home/.../infra matches infra + its srv-one
#    descendant (2 events) but NOT the sibling /home/.../infrastructure.
out="$(bash "$SCRIPT" --db "$DB" --from-path /home/ops/dev/alpha/infra --to personal-infra)"
grep -qE '^ +events +: 2$' <<<"$out" || fail "from-path infra: expected 2 boundary-matched events"
grep -qE "^ +from keys +: 'infra' \(2\)$" <<<"$out" || fail "from-path infra: the old key must be named"
grep -q "^UPDATE events SET project = " <<<"$out" || fail "from-path: missing events UPDATE"

# 2. from-path app-one fold: the app-one and app-one-alt sessions, with the run
#    of each.
out="$(bash "$SCRIPT" --db "$DB" --from-path /home/ops/dev/alpha/app-one --to personal-app-one)"
grep -qE '^ +observations +: 2$' <<<"$out" || fail "app-one fold: expected 2 observations"
grep -qE '^ +derivation_runs +: 2$' <<<"$out" || fail "app-one fold: expected the runs of app-one and app-one-alt"

# 3. plan mode: shared display 'infra' is refused across entries; unique alias
#    'app-one-alt' IS re-keyable by value.
out="$(bash "$SCRIPT" --db "$DB" --plan "$REG")"
grep -q 'NOT re-keyable by value: .*infra' <<<"$out" || fail "plan: infra should be flagged cross-entry ambiguous"
grep -qF "INSERT INTO mv_alias VALUES (('app-one'), ('personal-app-one')), (('app-one-alt'), ('personal-app-one'));" <<<"$out" || fail "plan: app-one-alt alias should be re-keyable by value"

# 3b. plan mode longest-prefix-wins (review FIX 1 regression): with a nested
#     prefix whose entry id sorts alphabetically BEFORE the broad entry
#     (aa-srv-one-apps < zz-personal-infra), the specific prefix must get its rows
#     instead of being clobbered by the broad one.
NESTREG="$TMP/nested-registry.json"
cat > "$NESTREG" <<'JSON'
{
  "schema": "liaison-memoire-projects/1",
  "projects": {
    "aa-srv-one-apps": { "display": "apps", "paths": ["/home/ops/dev/alpha/infra/servers/srv-one"] },
    "zz-personal-infra": { "display": "infra", "paths": ["/home/ops/dev/alpha/infra"] }
  }
}
JSON
cp "$DB" "$TMP/nested.db"
MEMOIRE_PROJECT_MOVE_APPLY=yes bash "$SCRIPT" --db "$TMP/nested.db" --plan "$NESTREG" --apply >/dev/null || fail "nested plan: apply failed"
got="$(sqlite3 "$TMP/nested.db" "SELECT idempotency_key||'|'||project FROM events WHERE idempotency_key IN ('e1','e2','e3') ORDER BY 1;" | tr '\n' ';')"
[[ "$got" == "e1|zz-personal-infra;e2|aa-srv-one-apps;e3|infra;" ]] || fail "nested plan: the longest prefix must win: $got"

# 4. apply double-gate: --apply without the env var must refuse, exit non-zero,
#    and write nothing.
if bash "$SCRIPT" --db "$DB" --from-path /home/ops/dev/alpha/infra --to personal-infra --apply 2>/dev/null; then
  fail "apply without MEMOIRE_PROJECT_MOVE_APPLY=yes should have failed"
fi

# 5. dry-runs must not have mutated the DB.
[[ "$(snapshot)" == "$BEFORE" ]] || fail "dry-runs mutated the DB (must be read-only)"

# 6. Schema 0010 identity tables (review 2026-07-18): the app-one fold must
#    preview them...
out="$(bash "$SCRIPT" --db "$DB" --from-path /home/ops/dev/alpha/app-one --to personal-app-one)"
grep -qE '^ +project_roots +: 1 \(0 dropped' <<<"$out" || fail "identity plan: expected project_roots merge preview"
grep -qE '^ +project_identity_alerts +: 1 \(dropped\)$' <<<"$out" \
  || fail "identity plan: expected stale alert deletion preview"

#    ...and a gated apply on a throwaway copy must move the root of the path,
#    leave the root of another place under its key, and drop the alert that has
#    the path on one side.
APPLY_DB="$TMP/apply.db"
cp "$DB" "$APPLY_DB"
MEMOIRE_PROJECT_MOVE_APPLY=yes bash "$SCRIPT" --db "$APPLY_DB" \
  --from-path /home/ops/dev/alpha/app-one --to personal-app-one --apply >/dev/null \
  || fail "gated apply failed"
roots="$(sqlite3 "$APPLY_DB" "SELECT project||'|'||root FROM project_roots ORDER BY root, project;" | tr '\n' ';')"
[[ "$roots" == "personal-app-one|/home/ops/dev/alpha/app-one;app-one|/home/ops/old/app-one;personal-app-one|/home/ops/old/app-one;" ]] \
  || fail "identity apply: roots wrong after move: $roots"
n_alerts="$(sqlite3 "$APPLY_DB" "SELECT count(*) FROM project_identity_alerts;")"
[[ "$n_alerts" == "0" ]] || fail "identity apply: stale alerts must be dropped, got $n_alerts"

# --- Fibery #237 -----------------------------------------------------------

q() { sqlite3 "$1" "$2" | tr '\n' ';'; }
check() { # <label> <want> <got>
  [[ "$3" == "$2" ]] || fail "$1:
  want $2
  got  $3"
}
move() { # <db> <args...>: a gated apply
  local db="$1"; shift
  MEMOIRE_PROJECT_MOVE_APPLY=yes bash "$SCRIPT" --db "$db" "$@" --apply
}

# The fixture above stops at schema 0010: no derive_intents, nothing emitted.
out="$(bash "$SCRIPT" --db "$DB" --from-path /home/ops/dev/alpha/app-one --to personal-app-one)"
grep -q 'derive_intents : no such table' <<<"$out" || fail "pre-0013 store: the skipped step must be reported"
if grep -qE '(INTO|FROM|UPDATE) derive_intents' <<<"$out"; then fail "pre-0013 store: derive_intents SQL emitted"; fi

# The same rows in a fully migrated store (a migration without a
# schema_version seed is a sketch the service never applies).
FULL="$TMP/full.db"
cp "$DB" "$FULL"
for m in "$ROOT"/schema/00{11..99}_*.sql; do
  [[ -f "$m" ]] || continue
  grep -q 'INTO schema_version' "$m" || continue
  sqlite3 "$FULL" < "$m" >/dev/null || fail "schema ${m##*/} failed to apply"
done

# 7. derive_intents follow their session, target wins.
INTENTS="$TMP/intents.db"
cp "$FULL" "$INTENTS"
sqlite3 "$INTENTS" <<'SQL'
INSERT INTO derive_intents(project,session_id,first_notified_epoch,last_notified_epoch,notify_count,completed_at_epoch,completed_run_id,latency_seconds) VALUES
 -- moves as is, NULL completion included
 ('app-one','s_pherm',10,11,2,NULL,NULL,NULL),
 -- the target already has this session: its row wins, unchanged
 ('app-one-alt','s_hermie',20,99,9,NULL,NULL,NULL),
 ('personal-app-one','s_hermie',21,22,1,23,'run-target',2),
 -- two old keys for one session, no target row: the latest notify is kept
 ('aaa-old','s_two',30,31,1,NULL,NULL,NULL),
 ('app-one','s_two',30,35,5,36,'run-latest',6),
 -- same old key, but a session with no event under the path: stays
 ('app-one','s_elsewhere',40,41,1,NULL,NULL,NULL),
 -- sibling project: stays
 ('infrastructure','s_sib',50,51,1,NULL,NULL,NULL);
INSERT INTO events(idempotency_key,session_id,project,source_adapter,event_type,cwd,payload_json,occurred_at_epoch,received_at_epoch) VALUES
 ('e_two','s_two','app-one','cc','x','/home/ops/dev/alpha/app-one/sub','{}',1006,1006);
SQL
INTENT_ROWS="SELECT project,session_id,first_notified_epoch,last_notified_epoch,notify_count,ifnull(completed_at_epoch,'NULL'),ifnull(completed_run_id,'NULL'),ifnull(latency_seconds,'NULL') FROM derive_intents ORDER BY session_id,project;"
intents_before="$(q "$INTENTS" "$INTENT_ROWS")"
out="$(bash "$SCRIPT" --db "$INTENTS" --from-path /home/ops/dev/alpha/app-one --to personal-app-one)"
grep -qE '^ +derive_intents +: 4 \(2 dropped' <<<"$out" || fail "intents dry-run: expected 4 rows, 2 dropped"
check "intents dry-run must not write" "$intents_before" "$(q "$INTENTS" "$INTENT_ROWS")"
out="$(move "$INTENTS" --from-path /home/ops/dev/alpha/app-one --to personal-app-one)" || fail "intents apply failed (PK conflict?)"
check "intents after the fold" \
  "app-one|s_elsewhere|40|41|1|NULL|NULL|NULL;personal-app-one|s_hermie|21|22|1|23|run-target|2;personal-app-one|s_pherm|10|11|2|NULL|NULL|NULL;infrastructure|s_sib|50|51|1|NULL|NULL|NULL;personal-app-one|s_two|30|35|5|36|run-latest|6;" \
  "$(q "$INTENTS" "$INTENT_ROWS")"
settled() { grep -qF 'rows the same command would still move: 0 (expect 0' <<<"$2" || fail "$1: re-check missing or not 0"; }
settled "intents apply" "$out"

# 8. The target id among the matched rows: its own roots and alerts survive,
#    the old key's are merged and dropped as before.
HELD="$TMP/held.db"
cp "$FULL" "$HELD"
sqlite3 "$HELD" <<'SQL'
UPDATE events SET project='personal-app-one' WHERE idempotency_key='e4';
INSERT INTO events(idempotency_key,session_id,project,source_adapter,event_type,cwd,payload_json,occurred_at_epoch,received_at_epoch) VALUES
 ('e6','s_pherm','app-one','cc','x','/home/ops/dev/alpha/app-one/sub','{}',1004,1004);
INSERT INTO project_roots(project,root,source,first_seen_epoch,last_seen_epoch) VALUES
 ('personal-app-one','/home/ops/target/only','registry',800,801);
INSERT INTO project_identity_alerts(project,root,known_root,source,first_seen_epoch,last_seen_epoch,event_count) VALUES
 ('personal-app-one','/home/ops/target/unknown','/home/ops/target/only','basename',810,811,7);
SQL
ROOT_ROWS="SELECT project,root,source,first_seen_epoch,last_seen_epoch FROM project_roots ORDER BY root,project;"
ALERT_ROWS="SELECT project,root,known_root,source,first_seen_epoch,last_seen_epoch,event_count FROM project_identity_alerts ORDER BY project,root;"
WANT_ROOTS="personal-app-one|/home/ops/dev/alpha/app-one|basename|1002|1002;personal-app-one|/home/ops/old/app-one|registry|900|900;personal-app-one|/home/ops/target/only|registry|800|801;"
# --from-path leaves the root of another place under the old key; a plan that
# lists the old key as an alias merges it, and the target's own row wins.
WANT_PATH_ROOTS="${WANT_ROOTS/personal-app-one|\/home\/ops\/old/app-one|\/home\/ops\/old\/app-one|basename|1002|1002;personal-app-one|\/home\/ops\/old}"
WANT_ALERTS="personal-app-one|/home/ops/target/unknown|/home/ops/target/only|basename|810|811|7;"
cp "$HELD" "$TMP/held-path.db"
check "fixture: the target must be among the matched rows" "app-one;app-one-alt;personal-app-one;" \
  "$(q "$HELD" "SELECT DISTINCT project FROM events WHERE cwd LIKE '/home/ops/dev/alpha/app-one%' ORDER BY project;")"
out="$(move "$TMP/held-path.db" --from-path /home/ops/dev/alpha/app-one --to personal-app-one)" || fail "held target apply failed"
check "held target: roots" "$WANT_PATH_ROOTS" "$(q "$TMP/held-path.db" "$ROOT_ROWS")"
check "held target: alerts" "$WANT_ALERTS" "$(q "$TMP/held-path.db" "$ALERT_ROWS")"
check "held target: derivation runs" "dr4|personal-app-one;dr5|personal-app-one;" \
  "$(q "$TMP/held-path.db" "SELECT id,project FROM derivation_runs ORDER BY id;")"
settled "held target" "$out"

#    A second run of the same fold finds only the target: nothing to change.
out="$(move "$TMP/held-path.db" --from-path /home/ops/dev/alpha/app-one --to personal-app-one)" || fail "repeated fold failed"
check "repeated fold: roots" "$WANT_PATH_ROOTS" "$(q "$TMP/held-path.db" "$ROOT_ROWS")"
check "repeated fold: alerts" "$WANT_ALERTS" "$(q "$TMP/held-path.db" "$ALERT_ROWS")"

#    Plan mode: an entry without `display` lists its own key as a value.
KEYREG="$TMP/key-registry.json"
cat > "$KEYREG" <<'JSON'
{
  "schema": "liaison-memoire-projects/1",
  "projects": {
    "personal-app-one": { "paths": ["/home/ops/dev/alpha/app-one"], "aliases": ["app-one", "app-one-alt"] }
  }
}
JSON
cp "$HELD" "$TMP/held-plan.db"
move "$TMP/held-plan.db" --plan "$KEYREG" >/dev/null || fail "held target plan apply failed"
check "held target plan: roots" "$WANT_ROOTS" "$(q "$TMP/held-plan.db" "$ROOT_ROWS")"
check "held target plan: alerts" "$WANT_ALERTS" "$(q "$TMP/held-plan.db" "$ALERT_ROWS")"

# 9. Scopes that are not a project directory are refused before any SQL, in
#    dry-run and in apply. The events under /home are what a fold of `/` or
#    /home would touch.
REFUSED="$TMP/refused.db"
cp "$FULL" "$REFUSED"
refused_before="$(sqlite3 "$REFUSED" .dump | sha256sum)"
for scope in / // /home /home/ /home// //home /home/. /home/.. /home/ops//dev /home/ops/../ops; do
  for gate in dry-run apply; do
    if [[ "$gate" == apply ]]; then
      out="$(move "$REFUSED" --from-path "$scope" --to personal-app-one 2>&1)" && rc=0 || rc=$?
    else
      out="$(bash "$SCRIPT" --db "$REFUSED" --from-path "$scope" --to personal-app-one 2>&1)" && rc=0 || rc=$?
    fi
    [[ "$rc" == 2 ]] || fail "scope '$scope' ($gate): want exit 2, got $rc"
    grep -q -- '--from-path .* refused: ' <<<"$out" || fail "scope '$scope' ($gate): no refusal message: $out"
    if grep -q 'UPDATE events' <<<"$out"; then fail "scope '$scope' ($gate): SQL emitted"; fi
  done
done
[[ "$(sqlite3 "$REFUSED" .dump | sha256sum)" == "$refused_before" ]] || fail "a refused scope wrote to the store"

#    Two components are enough, and trailing slashes do not count.
for scope in /home/ops /home/ops/ /home/ops//; do
  out="$(bash "$SCRIPT" --db "$REFUSED" --from-path "$scope" --to personal-app-one)" || fail "scope '$scope' must be accepted"
  grep -qE '^ +events +: 6$' <<<"$out" || fail "scope '$scope': expected the 6 fixture events"
done

# --- Fibery #3582 ----------------------------------------------------------

# 10. An alias (or a display) that is another entry's KEY is ambiguous, whether
#     or not that entry has a `display`: the value-keyed statements would hand
#     that entry's roots, runs and alerts to the entry that lists the alias.
ALIASED="$TMP/aliased.db"
cp "$FULL" "$ALIASED"
sqlite3 "$ALIASED" <<'SQL'
DELETE FROM project_roots;
DELETE FROM project_identity_alerts;
INSERT INTO project_roots(project,root,source,first_seen_epoch,last_seen_epoch) VALUES
 ('beta','/home/ops/dev/beta','registry',700,701),
 ('alpha-old','/home/ops/old/alpha','basename',702,703);
INSERT INTO project_identity_alerts(project,root,known_root,source,first_seen_epoch,last_seen_epoch,event_count) VALUES
 ('beta','/home/ops/else/beta','/home/ops/dev/beta','basename',710,711,3);
INSERT INTO derivation_runs(id,project,session_id,provider,data_boundary,derivation_version,input_hash,window_start_epoch,window_end_epoch,status,created_at_epoch) VALUES
 ('dr_beta','beta','s_beta','rules','local','1','hb',720,720,'done',720),
 ('dr_alpha','alpha-old','s_alpha','rules','local','1','ha',721,721,'done',721);
SQL
alias_registry() { # <file> <alpha fields> <beta fields>
  printf '{"schema":"liaison-memoire-projects/1","projects":{"alpha":{%s"paths":["/home/ops/dev/alpha-home"]},"beta":{%s"paths":["/home/ops/dev/beta"]}}}\n' \
    "$2" "$3" > "$1"
}
RUN_ROWS="SELECT id,project FROM derivation_runs WHERE id IN ('dr_alpha','dr_beta') ORDER BY id;"
alias_case() { # <label> <alpha fields> <beta fields>
  local label="$1" reg="$TMP/alias-registry.json" db="$TMP/alias-case.db" out
  alias_registry "$reg" "$2" "$3"
  cp "$ALIASED" "$db"
  out="$(bash "$SCRIPT" --db "$db" --plan "$reg")" || fail "$label: dry-run failed"
  grep -qE 'NOT re-keyable by value: beta$' <<<"$out" || fail "$label: 'beta' must be reported as ambiguous"
  grep -q "value 'beta' -> 'alpha' REFUSED" <<<"$out" || fail "$label: the refusal must name the alias and its entry"
  if grep -q '^WARNINGS: none' <<<"$out"; then fail "$label: plan reports no warning"; fi
  grep -q "^INSERT INTO mv_alias VALUES .*'alpha-old'" <<<"$out" || fail "$label: 'alpha-old' must be re-keyed by value"
  if grep "^INSERT INTO mv_alias" <<<"$out" | grep -qF "('beta'), "; then fail "$label: 'beta' is re-keyed by value"; fi
  move "$db" --plan "$reg" >/dev/null || fail "$label: apply failed"
  # beta keeps its own rows; the unambiguous alias of alpha still moves.
  check "$label: roots" "beta|/home/ops/dev/beta|registry|700|701;alpha|/home/ops/old/alpha|basename|702|703;" "$(q "$db" "$ROOT_ROWS")"
  check "$label: alerts" "beta|/home/ops/else/beta|/home/ops/dev/beta|basename|710|711|3;" "$(q "$db" "$ALERT_ROWS")"
  check "$label: runs" "dr_alpha|alpha;dr_beta|beta;" "$(q "$db" "$RUN_ROWS")"
}
alias_case "alias = key, no display"      '"aliases":["beta","alpha-old"],' ''
alias_case "alias = key, null display"    '"aliases":["beta","alpha-old"],' '"display":null,'
alias_case "alias = key, other display"   '"aliases":["beta","alpha-old"],' '"display":"b",'
alias_case "alias = key, same display"    '"aliases":["beta","alpha-old"],' '"display":"beta",'
alias_case "display = key, no display"    '"display":"beta","aliases":["alpha-old"],' ''

#     An entry that repeats its own key is not a collision.
alias_registry "$TMP/own-key.json" '"display":"alpha","aliases":["alpha","alpha-old"],' '"aliases":["beta"],'
out="$(bash "$SCRIPT" --db "$ALIASED" --plan "$TMP/own-key.json")" || fail "own key: dry-run failed"
grep -q '^WARNINGS: none' <<<"$out" || fail "own key: an entry must not collide with itself"

# --- Fibery #3583 ----------------------------------------------------------

# 11. observation_usage: a verdict goes where its memory_usage event goes, so a
#     purge of the old key takes both or neither (the purge itself runs in
#     services/api/internal/purge/project_move_test.go).
USAGE="$TMP/usage.db"
cp "$FULL" "$USAGE"
sqlite3 "$USAGE" <<'SQL'
INSERT INTO events(id,idempotency_key,session_id,project,source_adapter,event_type,cwd,payload_json,occurred_at_epoch,received_at_epoch) VALUES
 (101,'u1','s_pherm','app-one','cc','memory_usage','/home/ops/dev/alpha/app-one','{}',1010,1010),
 (102,'u2','s_hermie','app-one-alt','cc','memory_usage','/home/ops/dev/alpha/app-one/sub','{}',1011,1011),
 -- same session and key as u1, but the turn ended outside the path
 (103,'u3','s_pherm','app-one','cc','memory_usage','/home/ops/dev/elsewhere','{}',1012,1012),
 -- moved by an earlier version of the tool, which left the verdict behind
 (104,'u4','s_pherm','personal-app-one','cc','memory_usage','/home/ops/dev/alpha/app-one','{}',1013,1013),
 (105,'u5','s_sib','infrastructure','cc','memory_usage','/home/ops/dev/alpha/infrastructure','{}',1014,1014);
INSERT INTO observation_usage(id,observation_id,event_id,session_id,project,verdict,reason,occurred_at_epoch) VALUES
 (1,2,101,'s_pherm','app-one','used','it''s why',1010),
 (2,1,101,'s_pherm','app-one','unused',NULL,1010),
 (3,2,102,'s_hermie','app-one-alt','misapplied','r3',1011),
 (4,2,103,'s_pherm','app-one','used','r4',1012),
 (5,2,104,'s_pherm','app-one','used','r5',1013),
 (6,1,105,'s_sib','infrastructure','used','r6',1014);
SQL
USAGE_ROWS="SELECT id,observation_id,event_id,session_id,project,verdict,ifnull(reason,'NULL'),occurred_at_epoch FROM observation_usage ORDER BY id;"
WANT_USAGE="1|2|101|s_pherm|personal-app-one|used|it's why|1010;2|1|101|s_pherm|personal-app-one|unused|NULL|1010;3|2|102|s_hermie|personal-app-one|misapplied|r3|1011;4|2|103|s_pherm|app-one|used|r4|1012;5|2|104|s_pherm|personal-app-one|used|r5|1013;6|1|105|s_sib|infrastructure|used|r6|1014;"
usage_before="$(q "$USAGE" "$USAGE_ROWS")"
out="$(bash "$SCRIPT" --db "$USAGE" --from-path /home/ops/dev/alpha/app-one --to personal-app-one)"
grep -qE '^ +observation_usage .*: 4$' <<<"$out" || fail "usage dry-run: expected 4 verdicts to move"
grep -q "^UPDATE observation_usage SET project = " <<<"$out" || fail "usage dry-run: missing SQL preview"
check "usage dry-run must not write" "$usage_before" "$(q "$USAGE" "$USAGE_ROWS")"
cp "$USAGE" "$TMP/usage-path.db"
out="$(move "$TMP/usage-path.db" --from-path /home/ops/dev/alpha/app-one --to personal-app-one)" || fail "usage apply failed"
check "usage after the fold" "$WANT_USAGE" "$(q "$TMP/usage-path.db" "$USAGE_ROWS")"
settled "usage apply" "$out"
out="$(move "$TMP/usage-path.db" --from-path /home/ops/dev/alpha/app-one --to personal-app-one)" || fail "repeated usage fold failed"
grep -qE '^ +observation_usage .*: 0$' <<<"$out" || fail "repeated usage fold: nothing should be left to move"
check "repeated usage fold" "$WANT_USAGE" "$(q "$TMP/usage-path.db" "$USAGE_ROWS")"

#     Plan mode with nested prefixes: the session roams over both, each verdict
#     ends under the key of its own event.
cat > "$TMP/usage-registry.json" <<'JSON'
{
  "schema": "liaison-memoire-projects/1",
  "projects": {
    "aa-sub": { "display": "sub", "paths": ["/home/ops/dev/alpha/app-one/sub"] },
    "personal-app-one": { "display": "app-one", "paths": ["/home/ops/dev/alpha/app-one"], "aliases": ["app-one-alt"] }
  }
}
JSON
cp "$USAGE" "$TMP/usage-plan.db"
sqlite3 "$TMP/usage-plan.db" "UPDATE events SET session_id='s_pherm' WHERE id=102; UPDATE observation_usage SET session_id='s_pherm' WHERE event_id=102;"
move "$TMP/usage-plan.db" --plan "$TMP/usage-registry.json" >/dev/null || fail "usage plan apply failed"
check "usage plan: keys" "1|personal-app-one;2|personal-app-one;3|aa-sub;4|app-one;5|personal-app-one;6|infrastructure;" \
  "$(q "$TMP/usage-plan.db" "SELECT id,project FROM observation_usage ORDER BY id;")"
check "usage plan: every verdict has the key of its event" "0;" \
  "$(q "$TMP/usage-plan.db" "SELECT count(*) FROM observation_usage u JOIN events e ON e.id=u.event_id WHERE u.project<>e.project;")"

#     Stores older than schema 0019 have no such table: reported, no SQL, and
#     the fold still applies.
cp "$DB" "$TMP/pre-usage-10.db"
cp "$FULL" "$TMP/pre-usage-18.db"
sqlite3 "$TMP/pre-usage-18.db" "DROP TABLE observation_usage;"
for old in "$TMP/pre-usage-10.db" "$TMP/pre-usage-18.db"; do
  out="$(move "$old" --from-path /home/ops/dev/alpha/app-one --to personal-app-one 2>&1)" || fail "${old##*/}: fold failed: $out"
  grep -q 'observation_usage : no such table' <<<"$out" || fail "${old##*/}: the skipped step must be reported"
  if grep -qE '(UPDATE|FROM) observation_usage|Error' <<<"$out"; then fail "${old##*/}: observation_usage was queried"; fi
  check "${old##*/}: events" "2;" "$(q "$old" "SELECT count(*) FROM events WHERE project='personal-app-one';")"
done

# --- Fibery #3584 ----------------------------------------------------------

# 12. A registry path may end with slashes, like --from-path and the resolver
#     accept. Same plan and same end state as the bare path.
slash_registry() { # <file> <broad path> <nested path>
  printf '{"schema":"liaison-memoire-projects/1","projects":{"personal-infra":{"display":"infra-x","paths":["%s"]},"aa-srv-one":{"display":"srv-x","paths":["%s"]}}}\n' "$2" "$3" > "$1"
}
KEYED="SELECT idempotency_key,project FROM events ORDER BY idempotency_key;"
WANT_KEYED="e1|personal-infra;e2|aa-srv-one;e3|infra;e4|app-one;e5|app-one-alt;e7|infrastructure;"
BROAD=/home/ops/dev/alpha/infra
NESTED=/home/ops/dev/alpha/infra/servers/srv-one
slash_registry "$TMP/bare.json" "$BROAD" "$NESTED"
cp "$FULL" "$TMP/slash-bare.db"
bare_plan="$(bash "$SCRIPT" --db "$FULL" --plan "$TMP/bare.json" | grep -v '^registry: ')"
grep -qF -- "-- path $BROAD  ->  personal-infra" <<<"$bare_plan" || fail "bare path: missing from the plan"
move "$TMP/slash-bare.db" --plan "$TMP/bare.json" >/dev/null || fail "bare path: apply failed"
check "bare path: events" "$WANT_KEYED" "$(q "$TMP/slash-bare.db" "$KEYED")"
#     The last form makes the broad path longer than the nested one as written:
#     the broad -> specific order must be that of the trimmed paths.
for form in "$BROAD/ $NESTED/" "$BROAD// $NESTED" "$BROAD $NESTED///" "$BROAD////////////////////////// $NESTED"; do
  slash_registry "$TMP/slash.json" "${form% *}" "${form#* }"
  plan="$(bash "$SCRIPT" --db "$FULL" --plan "$TMP/slash.json" | grep -v '^registry: ')"
  diff <(printf '%s\n' "$bare_plan") <(printf '%s\n' "$plan") >&2 || fail "trailing slash ($form): the plan differs from the bare path's"
  cp "$FULL" "$TMP/slash.db"
  move "$TMP/slash.db" --plan "$TMP/slash.json" >/dev/null || fail "trailing slash ($form): apply failed"
  check "trailing slash ($form): events" "$WANT_KEYED" "$(q "$TMP/slash.db" "$KEYED")"
  check "trailing slash ($form): sessions" "$(q "$TMP/slash-bare.db" "SELECT session_id,project FROM sessions ORDER BY 1;")" \
    "$(q "$TMP/slash.db" "SELECT session_id,project FROM sessions ORDER BY 1;")"
done

#     A one-component registry path is legitimate (a scratch entry for /tmp),
#     and `/` stays `/`: it matches the root itself, not every path.
SHORT="$TMP/short.db"
cp "$FULL" "$SHORT"
sqlite3 "$SHORT" <<'SQL'
INSERT INTO events(idempotency_key,session_id,project,source_adapter,event_type,cwd,payload_json,occurred_at_epoch,received_at_epoch) VALUES
 ('t1','s_tmp','tmp','cc','x','/tmp','{}',1020,1020),
 ('t2','s_tmp','work','cc','x','/tmp/work','{}',1021,1021),
 ('t3','s_tmpx','tmpx','cc','x','/tmpx','{}',1022,1022),
 ('t4','s_root','root','cc','x','/','{}',1023,1023);
SQL
for form in /tmp /tmp/ /tmp//; do
  for rootform in / //; do
    printf '{"schema":"liaison-memoire-projects/1","projects":{"scratch":{"display":"scratch","scratch":true,"paths":["%s"]},"rootfs":{"paths":["%s"]}}}\n' "$form" "$rootform" > "$TMP/short.json"
    cp "$SHORT" "$TMP/short-run.db"
    out="$(move "$TMP/short-run.db" --plan "$TMP/short.json")" || fail "short paths ($form $rootform): apply failed"
    grep -qF -- '-- path /tmp  ->  scratch' <<<"$out" || fail "short paths ($form $rootform): /tmp missing from the plan"
    grep -qF -- '-- path /  ->  rootfs' <<<"$out" || fail "short paths ($form $rootform): / missing from the plan"
    check "short paths ($form $rootform)" \
      "e1|infra;e2|infra;e3|infra;e4|app-one;e5|app-one-alt;e7|infrastructure;t1|scratch;t2|scratch;t3|tmpx;t4|rootfs;" \
      "$(q "$TMP/short-run.db" "$KEYED")"
  done
done

# --- Fibery #3608 ----------------------------------------------------------

# 13. A registry path that is not absolute and normalized matches no stored cwd.
#     --plan refuses it before any SQL, as --from-path does, instead of a plan
#     with 0 events and "WARNINGS: none".
NORM="$TMP/norm.db"
cp "$FULL" "$NORM"
sqlite3 "$NORM" <<'SQL'
INSERT INTO events(idempotency_key,session_id,project,source_adapter,event_type,cwd,payload_json,occurred_at_epoch,received_at_epoch) VALUES
 ('n1','s_norm','bar','cc','x','/srv/foo/bar','{}',1030,1030),
 ('n2','s_norm','bar','cc','x','/srv/bar','{}',1031,1031),
 ('n3','s_norm','foo','cc','x','/home/ops/foo','{}',1032,1032);
SQL
norm_before="$(sqlite3 "$NORM" .dump | sha256sum)"
path_registry() { # <file> <path>...: entry p1, p2, ... per path
  local file="$1"; shift
  jq -n '{schema: "liaison-memoire-projects/1", projects: ([$ARGS.positional | to_entries[] | {key: "p\(.key + 1)", value: {paths: [.value]}}] | from_entries)}' \
    --args -- "$@" > "$file"
}
plan_refused() { # <label> <registry>: exit 2, a refusal, no plan; sets out
  local gate rc
  for gate in dry-run apply; do
    if [[ "$gate" == apply ]]; then
      out="$(move "$NORM" --plan "$2" 2>&1)" && rc=0 || rc=$?
    else
      out="$(bash "$SCRIPT" --db "$NORM" --plan "$2" 2>&1)" && rc=0 || rc=$?
    fi
    [[ "$rc" == 2 ]] || fail "$1 ($gate): want exit 2, got $rc: $out"
    grep -q -- '--plan .* refused: ' <<<"$out" || fail "$1 ($gate): no refusal message: $out"
    if grep -qE 'UPDATE |WARNINGS: none|-- path ' <<<"$out"; then fail "$1 ($gate): a plan was printed"; fi
  done
}
# shellcheck disable=SC2088 # the registry holds a literal ~
for bad in /srv//foo/bar /srv/./foo/bar '~/foo' /srv/foo/../bar //srv/foo/bar /srv/foo/. /srv/foo/bar/.. /srv//foo/bar/ '~' srv/foo/bar ./foo ''; do
  path_registry "$TMP/norm.json" "$bad"
  plan_refused "registry path '$bad'" "$TMP/norm.json"
  want="not a normalized path"; [[ "$bad" == /* ]] || want="not an absolute path"
  grep -qF "p1: '${bad%/}': $want" <<<"$out" || fail "registry path '$bad': the refusal must name the entry, the path and the reason: $out"
done
#     One bad path refuses the plan of the sound entries too, and every bad path
#     is named in one run.
# shellcheck disable=SC2088 # the registry holds a literal ~
path_registry "$TMP/norm.json" /srv/foo/bar /srv//foo/bar /home/ops/foo '~/foo'
plan_refused "mixed registry" "$TMP/norm.json"
check "mixed registry: entries named" "p2;p4;" "$(sed -n "s/^  \(p[0-9]*\): .*/\1/p" <<<"$out" | tr '\n' ';')"
#     A tab or a newline is part of the path: a leading one is not stripped, and
#     one path is one line of the refusal. The refusal comes before the store is
#     opened.
no_store_refused() { # <registry> <want after "registry path(s) that match no stored cwd:">
  local rc
  out="$(bash "$SCRIPT" --db "$TMP/no-such.db" --plan "$1" 2>&1)" && rc=0 || rc=$?
  check "$2: exit" 2 "$rc"
  check "$2: refusal" "$2" "$(sed 1d <<<"$out")"
  grep -q 'refused: registry path(s) that match no stored cwd:$' <<<"$out" || fail "$2: no refusal: $out"
}
path_registry "$TMP/norm.json" $'\t/srv/foo'
plan_refused "leading tab" "$TMP/norm.json"
no_store_refused "$TMP/norm.json" "  p1: \$'\\t/srv/foo': not an absolute path"
path_registry "$TMP/norm.json" $'\n/srv/foo'
no_store_refused "$TMP/norm.json" "  p1: \$'\\n/srv/foo': not an absolute path"
path_registry "$TMP/norm.json" /srv/foo $'/srv//foo\nbar' $'/srv/foo\nbar'
no_store_refused "$TMP/norm.json" "  p2: \$'/srv//foo\\nbar': not a normalized path (empty, '.' or '..' component)"
#     An entry that cannot be read refuses the plan of the others too.
for broken in '{"projects":{"p1":"x","p2":{"paths":["/srv/foo/bar"]}}}' '{"projects":{"p1":{"paths":["/srv/foo\u0000/x","/srv/foo/bar"]}}}'; do
  printf '%s' "$broken" > "$TMP/norm.json"
  out="$(bash "$SCRIPT" --db "$NORM" --plan "$TMP/norm.json" 2>&1)" && rc=0 || rc=$?
  check "unreadable entry: exit" 2 "$rc"
  grep -q 'cannot read the paths of every entry' <<<"$out" || fail "unreadable entry: no refusal: $out"
done
[[ "$(sqlite3 "$NORM" .dump | sha256sum)" == "$norm_before" ]] || fail "a refused plan wrote to the store"
#     Dots inside a component are ordinary characters.
path_registry "$TMP/norm.json" /srv/foo/bar /srv/.foo /srv/foo..bar /srv/... '/srv/~foo'
out="$(bash "$SCRIPT" --db "$NORM" --plan "$TMP/norm.json")" || fail "normalized paths: dry-run failed"
grep -A1 -F -- '-- path /srv/foo/bar  ->  p1' <<<"$out" | grep -q ': 1$' || fail "normalized paths: /srv/foo/bar must match its event"
#     A normalized path that holds a tab or a newline takes its own events and
#     those of its directory, never the events of the path before the newline.
sqlite3 "$NORM" <<'SQL'
INSERT INTO events(idempotency_key,session_id,project,source_adapter,event_type,cwd,payload_json,occurred_at_epoch,received_at_epoch) VALUES
 ('c0','s_c0','old','cc','x','/srv/foo','{}',1040,1040),
 ('c1','s_c1','old','cc','x','/srv/foo'||char(10)||'bar','{}',1041,1041),
 ('c2','s_c2','old','cc','x','/srv/foo'||char(10)||'bar/sub','{}',1042,1042),
 ('c3','s_c3','old','cc','x','/srv/foo'||char(9)||'bar','{}',1043,1043),
 ('c4','s_c4','old','cc','x','/srv/foo'||char(10),'{}',1044,1044),
 ('c5','s_c5','old','cc','x','/srv/foo'||char(13,10)||'bar','{}',1045,1045),
 ('c6','s_c6','old','cc','x','bar','{}',1046,1046);
SQL
C_KEYED="SELECT idempotency_key, project FROM events WHERE idempotency_key GLOB 'c[0-9]' ORDER BY 1;"
path_registry "$TMP/norm.json" $'/srv/foo\nbar' $'/srv/foo\tbar' $'/srv/foo\n' $'/srv/foo\r\nbar/'
cp "$NORM" "$TMP/ctl-plan.db"
out="$(move "$TMP/ctl-plan.db" --plan "$TMP/norm.json")" || fail "control characters: apply failed: $out"
check "control characters: one path block per registry path" \
  "\$'/srv/foo\\n' -> p3;\$'/srv/foo\\nbar' -> p1;\$'/srv/foo\\tbar' -> p2;\$'/srv/foo\\r\\nbar' -> p4;" \
  "$(sed -n 's/^-- path \(.*\)  ->  \(.*\)/\1 -> \2/p' <<<"$out" | tr '\n' ';')"
check "control characters: each path takes its own events only" \
  "c0|old;c1|p1;c2|p1;c3|p2;c4|p3;c5|p4;c6|old;" "$(q "$TMP/ctl-plan.db" "$C_KEYED")"
cp "$NORM" "$TMP/ctl-path.db"
move "$TMP/ctl-path.db" --from-path $'/srv/foo\n' --to moved >/dev/null || fail "trailing newline: --from-path failed"
check "trailing newline: --from-path takes its own events only" \
  "c0|old;c1|old;c2|old;c3|old;c4|moved;c5|old;c6|old;" "$(q "$TMP/ctl-path.db" "$C_KEYED")"

# --- Fibery #4114 ----------------------------------------------------------

# 14. A move takes the rows of the moved project only. Two projects have the key
#     `app` (OLD and OTHER), and sessions of OTHER and of `third` visit OLD.
OLD=/srv/w/old/app OTHER=/srv/w/client/app THIRD=/srv/w/third
SHARED="$TMP/shared.db"
cp "$FULL" "$SHARED"
for t in events sessions observations derivation_runs project_roots project_identity_alerts; do
  sqlite3 "$SHARED" "DELETE FROM $t;"
done
ev() { # <id> <session> <key> <cwd> <recorded root, or -> [<source>]: an event, its session, raw observation and verdict
  local payload='{}'
  [[ "$5" == - ]] || payload="$(printf '{"memoire_project_root":"%s","memoire_project_source":"%s"}' "$5" "${6:-basename}")"
  cat <<SQL
INSERT OR IGNORE INTO sessions(session_id,project,client,started_at_epoch) VALUES ('$2','$3','cc',1);
INSERT INTO events(id,idempotency_key,session_id,project,source_adapter,event_type,cwd,payload_json,occurred_at_epoch,received_at_epoch) VALUES ($1,'w$1','$2','$3','cc','x','$4','$payload',1,1);
INSERT INTO observations(id,event_id,project,session_id,kind,text,occurred_at_epoch,created_at_epoch) VALUES ($1,$1,'$3','$2','raw','$1',1,1);
INSERT INTO observation_usage(observation_id,event_id,session_id,project,verdict,occurred_at_epoch) VALUES ($1,$1,'$2','$3','used',1);
SQL
}
derived() { # <key> <session, or -> : a fact, a run and an intent
  local s="'$2'"; [[ "$2" != - ]] || s=NULL
  cat <<SQL
INSERT INTO observations(project,session_id,kind,text,occurred_at_epoch,created_at_epoch) VALUES ('$1',$s,'fact','$1/$2',1,1);
INSERT INTO derivation_runs(id,project,session_id,provider,data_boundary,derivation_version,input_hash,window_start_epoch,window_end_epoch,status,created_at_epoch) VALUES ('$1/$2','$1',$s,'rules','local','1','$1/$2',1,1,'done',1);
SQL
  [[ "$2" == - ]] || echo "INSERT INTO derive_intents(project,session_id,first_notified_epoch,last_notified_epoch) VALUES ('$1','$2',1,1);"
}
{
  ev 1 s-old app $OLD $OLD
  ev 2 s-old app /tmp/elsewhere $OLD              # roamed out of OLD: still OLD's
  ev 3 s-other app $OTHER $OTHER
  ev 4 s-other app $OLD/src $OTHER                # the same key, but only visits OLD
  ev 5 s-third third $THIRD $THIRD
  ev 6 s-third third $OLD $THIRD                  # another key that only visits OLD
  ev 7 s-plain third $THIRD -
  ev 8 s-plain third $OLD -                       # the same from an older adapter
  ev 9 s-both third $THIRD $THIRD
  ev 10 s-both app $OLD $OLD                      # one session, a part for each project
  ev 11 s-sub sub $OLD/sub $OLD/sub memoire-file  # a project of its own inside OLD
  ev 12 s-lib app $OLD/lib $OLD/lib memoire-file  # the key of OLD again, further down
  for pair in "app s-old" "app s-other" "third s-third" "third s-plain" "third s-both" "app s-both" "sub s-sub" "app s-lib" "app -"; do
    derived "${pair% *}" "${pair#* }"
  done
  cat <<SQL
INSERT INTO project_roots VALUES ('app','$OLD','basename',1,1), ('app','$OTHER','basename',1,1), ('third','$THIRD','basename',1,1), ('sub','$OLD/sub','memoire-file',1,1);
INSERT INTO project_identity_alerts VALUES ('app','$OTHER','$OLD','basename',1,1,1), ('third','/srv/w/copy','$THIRD','basename',1,1,1), ('sub','$OLD/sub','/srv/w/sub','memoire-file',1,1,1);
SQL
} | sqlite3 -bail "$SHARED" || fail "shared store: fixture"

keyed_rows() { # <db>: "<table> <row> <key>", one row per line
  sqlite3 -separator ' ' "$1" "SELECT 'event', id, project FROM events
    UNION ALL SELECT kind, text, project FROM observations UNION ALL SELECT 'verdict', event_id, project FROM observation_usage
    UNION ALL SELECT 'session', session_id, project FROM sessions UNION ALL SELECT 'run', id, project FROM derivation_runs
    UNION ALL SELECT 'intent', session_id || '/' || (first_notified_epoch), project FROM derive_intents
    UNION ALL SELECT 'root', root, project FROM project_roots UNION ALL SELECT 'alert', root, project FROM project_identity_alerts" | LC_ALL=C sort
}
moves() { # <label> <want: rows as they are after the move> <rows dropped> <args...>; sets out
  local label="$1" want="$2" dropped="$3" db="$TMP/shared-run.db" left; shift 3
  cp "$SHARED" "$db"
  out="$(move "$db" "$@")" || fail "$label: apply failed: $out"
  diff <(sed '/^$/d; s/^ *//' <<<"$want" | LC_ALL=C sort) <(LC_ALL=C comm -13 <(keyed_rows "$SHARED") <(keyed_rows "$db")) >&2 \
    || fail "$label: other rows moved (< wanted, > got)"
  left=$(( $(keyed_rows "$SHARED" | wc -l) - $(keyed_rows "$db" | wc -l) ))
  [[ "$left" -eq "$dropped" ]] || fail "$label: $left row(s) dropped, want $dropped"
  settled "$label" "$out"
}
says() { grep -qE -- "$2" <<<"$out" || fail "$1: the report must say: $2"; }
follow() { # <key> <event>...: an event with its raw observation and verdict
  local key="$1" id; shift
  for id in "$@"; do printf 'event %s %s\nraw %s %s\nverdict %s %s\n' "$id" "$key" "$id" "$key" "$id" "$key"; done
}
OF_OLD="$(follow new-app 1 2 10 12)
  session s-old new-app
  session s-lib new-app
  fact app/s-old new-app
  fact app/s-both new-app
  fact app/s-lib new-app
  run app/s-old new-app
  run app/s-both new-app
  run app/s-lib new-app
  intent s-old/1 new-app
  intent s-both/1 new-app
  intent s-lib/1 new-app
  root $OLD new-app"
moves "shared store" "$OF_OLD" 1 --from-path $OLD --to new-app
says "shared store" "^ +from keys +: 'app' \(4\)$"
says "shared store" "^ +left +: key 'third', 2 event\(s\): no session of it began here$"
says "shared store" "^ +left +: key 'sub', 1 event\(s\): its own .memoire is further down$"
says "shared store" "key 'app': 2 derived observation\(s\) or run\(s\) without a session stay"
moves "shared store, --from-key app" "$OF_OLD" 1 --from-path $OLD --to new-app --from-key app

#     A key that is named moves although it is not at home: a nested project, and
#     the visit that has no recorded root. Its sessions stay where they began.
moves "--from-key sub" "$(follow new-sub 11)
  session s-sub new-sub
  fact sub/s-sub new-sub
  run sub/s-sub new-sub
  intent s-sub/1 new-sub
  root $OLD/sub new-sub" 1 --from-path $OLD --to new-sub --from-key sub
moves "--from-key third" "$(follow new-app 8)" 0 --from-path $OLD --to new-app --from-key third
for args in "--from-key new-app" "--from-key"; do
  # shellcheck disable=SC2086 # two words
  bash "$SCRIPT" --db "$SHARED" --from-path $OLD --to new-app $args >/dev/null 2>&1 && fail "$args must be refused"
done
bash "$SCRIPT" --db "$SHARED" --plan "$REG" --from-key app >/dev/null 2>&1 && fail "--plan with --from-key must be refused"

#     A registry splits the shared key. The scratch entry does not take the event
#     that roamed into /tmp, and rows without a session stay: they name no place.
cat > "$TMP/shared-registry.json" <<JSON
{"schema":"liaison-memoire-projects/1","projects":{
  "new-app":{"display":"app","paths":["$OLD"]}, "client-app":{"display":"app","paths":["$OTHER"]}, "tmp":{"scratch":true,"paths":["/tmp"]}}}
JSON
moves "shared store, plan" "$OF_OLD
$(follow client-app 3 4)
  session s-other client-app
  fact app/s-other client-app
  run app/s-other client-app
  intent s-other/1 client-app
  root $OTHER client-app" 1 --plan "$TMP/shared-registry.json"

#     Once no other event has the key, the rows without a session follow.
sqlite3 "$SHARED" "DELETE FROM observation_usage WHERE event_id IN (3,4); DELETE FROM observations WHERE event_id IN (3,4); DELETE FROM events WHERE id IN (3,4);"
moves "last place of the key" "$OF_OLD
  fact app/- new-app
  run app/- new-app" 1 --from-path $OLD --to new-app

#     So do those of a key that has no event left at all, as in the PostgreSQL
#     recipe: a key that is named, twice or not, or one that still has a session
#     here. A key that nothing ties to the path stays.
{ derived gone -; derived late -; derived late s-old; derived other -; } | sqlite3 -bail "$SHARED" || fail "keys without events: fixture"
GONE_ROWS="fact gone/- new-app
  run gone/- new-app"
moves "named key without events" "$GONE_ROWS" 0 --from-path $OLD --to new-app --from-key gone
moves "the same key named twice" "$GONE_ROWS" 0 --from-path $OLD --to new-app --from-key gone --from-key gone
moves "key without events at home" "$OF_OLD
  fact app/- new-app
  run app/- new-app
  fact late/- new-app
  run late/- new-app
  fact late/s-old new-app
  run late/s-old new-app" 2 --from-path $OLD --to new-app

#     A registry target without events keeps its rows, inside another entry's path
#     too, and rows that two targets could take stay.
cat > "$TMP/nested-registry.json" <<JSON
{"schema":"liaison-memoire-projects/1","projects":{"new-app":{"paths":["$OLD"]}, "gone":{"paths":["$OLD/sub"]}}}
JSON
cp "$SHARED" "$TMP/nested.db"
out="$(move "$TMP/nested.db" --plan "$TMP/nested-registry.json")" || fail "target without events: apply failed: $out"
settled "target without events" "$out"
keyed_rows "$TMP/nested.db" > "$TMP/nested.rows"
[[ "$(grep -c 'gone/- gone$' "$TMP/nested.rows")" -eq 2 ]] || fail "target without events: its rows moved"
[[ "$(grep -c 'late/s-old new-app$' "$TMP/nested.rows")" -eq 2 && "$(grep -c 'late/- late$' "$TMP/nested.rows")" -eq 2 ]] \
  || fail "two targets: only the rows with a session have a place"

echo "PASS: memoire-project-move dry-run, fold, plan-ambiguity, apply-gate, read-only invariant, identity re-key, derive_intents re-key, held target, refused scopes, alias/key collisions, observation_usage re-key, trailing slashes, non-normalized registry paths, control characters in paths, shared keys and visiting sessions"
