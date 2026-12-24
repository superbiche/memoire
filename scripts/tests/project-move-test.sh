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
# (Fibery #3608): registry paths that are not normalized. It NEVER touches the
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
grep -q 'events        (cwd component-boundary match) : 2' <<<"$out" \
  || fail "from-path infra: expected 2 boundary-matched events"
grep -q "SET project='personal-infra'" <<<"$out" || fail "from-path: missing events UPDATE"
# infra derivation value is ambiguous (also under client-a) -> refused
grep -q "value 'infra' .* REFUSED" <<<"$out" || fail "from-path: infra derivation should be refused as ambiguous"

# 2. from-path app-one fold: app-one + app-one-alt sessions, both derivation values
#    unambiguous here -> re-keyed together.
out="$(bash "$SCRIPT" --db "$DB" --from-path /home/ops/dev/alpha/app-one --to personal-app-one)"
grep -q 'observations  (via session_id join)          : 2' <<<"$out" || fail "app-one fold: expected 2 observations"
grep -q "UPDATE derivation_runs SET project='personal-app-one' WHERE project IN ('app-one','app-one-alt')" <<<"$out" \
  || fail "app-one fold: expected app-one+app-one-alt derivation re-key"

# 3. plan mode: shared display 'infra' is refused across entries; unique alias
#    'app-one-alt' IS re-keyable by value.
out="$(bash "$SCRIPT" --db "$DB" --plan "$REG")"
grep -q 'NOT re-keyable by value: .*infra' <<<"$out" || fail "plan: infra should be flagged cross-entry ambiguous"
grep -qE "derivation_runs \(by project value[^)]*'app-one-alt'" <<<"$out" || fail "plan: app-one-alt alias should be re-keyable by value"

# 3b. plan mode longest-prefix-wins (review FIX 1 regression): with a nested
#     prefix whose entry id sorts alphabetically BEFORE the broad entry
#     (aa-srv-one-apps < zz-personal-infra), the emitted SQL must still order the
#     broad UPDATE first and the nested UPDATE last, so the specific prefix
#     re-claims its rows instead of being clobbered by the broad one.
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
out="$(bash "$SCRIPT" --db "$DB" --plan "$NESTREG")"
broad_line="$(grep -n "UPDATE events SET project='zz-personal-infra'" <<<"$out" | head -1 | cut -d: -f1)"
nested_line="$(grep -n "UPDATE events SET project='aa-srv-one-apps'" <<<"$out" | head -1 | cut -d: -f1)"
[[ -n "$broad_line" && -n "$nested_line" ]] || fail "nested plan: expected both UPDATE previews"
[[ "$broad_line" -lt "$nested_line" ]] \
  || fail "nested plan: broad prefix UPDATE must precede nested prefix UPDATE (longest prefix wins)"

# 4. apply double-gate: --apply without the env var must refuse, exit non-zero,
#    and write nothing.
if bash "$SCRIPT" --db "$DB" --from-path /home/ops/dev/alpha/infra --to personal-infra --apply 2>/dev/null; then
  fail "apply without MEMOIRE_PROJECT_MOVE_APPLY=yes should have failed"
fi

# 5. dry-runs must not have mutated the DB.
[[ "$(snapshot)" == "$BEFORE" ]] || fail "dry-runs mutated the DB (must be read-only)"

# 6. Schema 0010 identity tables ride the value re-key (review 2026-07-18):
#    the app-one fold plan must preview the identity SQL...
out="$(bash "$SCRIPT" --db "$DB" --from-path /home/ops/dev/alpha/app-one --to personal-app-one)"
grep -q "UPDATE OR IGNORE project_roots SET project='personal-app-one'" <<<"$out" \
  || fail "identity plan: expected project_roots merge preview"
grep -q "DELETE FROM project_identity_alerts WHERE project IN" <<<"$out" \
  || fail "identity plan: expected stale alert deletion preview"

#    ...and a gated apply on a throwaway copy must merge roots (PK collision
#    dropped, not duplicated) and drop the old key's alerts.
APPLY_DB="$TMP/apply.db"
cp "$DB" "$APPLY_DB"
MEMOIRE_PROJECT_MOVE_APPLY=yes bash "$SCRIPT" --db "$APPLY_DB" \
  --from-path /home/ops/dev/alpha/app-one --to personal-app-one --apply >/dev/null \
  || fail "gated apply failed"
roots="$(sqlite3 "$APPLY_DB" "SELECT project||'|'||root FROM project_roots ORDER BY root;" | tr '\n' ';')"
[[ "$roots" == "personal-app-one|/home/ops/dev/alpha/app-one;personal-app-one|/home/ops/old/app-one;" ]] \
  || fail "identity apply: roots wrong after move: $roots"
n_old="$(sqlite3 "$APPLY_DB" "SELECT count(*) FROM project_roots WHERE project='app-one';")"
[[ "$n_old" == "0" ]] || fail "identity apply: old-key roots must be gone, got $n_old"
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
if grep -qE '(INTO|FROM) derive_intents' <<<"$out"; then fail "pre-0013 store: derive_intents SQL emitted"; fi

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
grep -qF 'derive_intents (via session_id join)         : 4 (2 dropped' <<<"$out" || fail "intents dry-run: expected 4 rows, 2 dropped"
check "intents dry-run must not write" "$intents_before" "$(q "$INTENTS" "$INTENT_ROWS")"
out="$(move "$INTENTS" --from-path /home/ops/dev/alpha/app-one --to personal-app-one)" || fail "intents apply failed (PK conflict?)"
check "intents after the fold" \
  "app-one|s_elsewhere|40|41|1|NULL|NULL|NULL;personal-app-one|s_hermie|21|22|1|23|run-target|2;personal-app-one|s_pherm|10|11|2|NULL|NULL|NULL;infrastructure|s_sib|50|51|1|NULL|NULL|NULL;personal-app-one|s_two|30|35|5|36|run-latest|6;" \
  "$(q "$INTENTS" "$INTENT_ROWS")"
grep -qF 'residual mis-keyed derive_intents of its sessions: 0 (expect 0)' <<<"$out" || fail "intents apply: residual check missing or not 0"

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
ROOT_ROWS="SELECT project,root,source,first_seen_epoch,last_seen_epoch FROM project_roots ORDER BY root;"
ALERT_ROWS="SELECT project,root,known_root,source,first_seen_epoch,last_seen_epoch,event_count FROM project_identity_alerts ORDER BY project,root;"
WANT_ROOTS="personal-app-one|/home/ops/dev/alpha/app-one|basename|1002|1002;personal-app-one|/home/ops/old/app-one|registry|900|900;personal-app-one|/home/ops/target/only|registry|800|801;"
WANT_ALERTS="personal-app-one|/home/ops/target/unknown|/home/ops/target/only|basename|810|811|7;"
cp "$HELD" "$TMP/held-path.db"
check "fixture: the target must be among the matched rows" "app-one;app-one-alt;personal-app-one;" \
  "$(q "$HELD" "SELECT DISTINCT project FROM events WHERE cwd LIKE '/home/ops/dev/alpha/app-one%' ORDER BY project;")"
out="$(move "$TMP/held-path.db" --from-path /home/ops/dev/alpha/app-one --to personal-app-one)" || fail "held target apply failed"
if grep -E '^DELETE FROM project_|^UPDATE OR IGNORE' <<<"$out" | grep -qE "IN \([^)]*'personal-app-one'"; then
  fail "held target: the target id is in a value list"
fi
check "held target: roots" "$WANT_ROOTS" "$(q "$TMP/held-path.db" "$ROOT_ROWS")"
check "held target: alerts" "$WANT_ALERTS" "$(q "$TMP/held-path.db" "$ALERT_ROWS")"
check "held target: derivation runs" "dr4|personal-app-one;dr5|personal-app-one;" \
  "$(q "$TMP/held-path.db" "SELECT id,project FROM derivation_runs ORDER BY id;")"

#    A second run of the same fold finds only the target: nothing to change.
out="$(move "$TMP/held-path.db" --from-path /home/ops/dev/alpha/app-one --to personal-app-one)" || fail "repeated fold failed"
check "repeated fold: roots" "$WANT_ROOTS" "$(q "$TMP/held-path.db" "$ROOT_ROWS")"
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
  grep -q 'events        (cwd component-boundary match) : 6' <<<"$out" || fail "scope '$scope': expected the 6 fixture events"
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
  if grep -E "^(UPDATE|DELETE)" <<<"$out" | grep -qE "project IN \([^)]*'beta'"; then
    fail "$label: 'beta' is in a value list"
  fi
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
grep -q "^UPDATE observation_usage SET project='personal-app-one'" <<<"$out" || fail "usage dry-run: missing SQL preview"
check "usage dry-run must not write" "$usage_before" "$(q "$USAGE" "$USAGE_ROWS")"
cp "$USAGE" "$TMP/usage-path.db"
out="$(move "$TMP/usage-path.db" --from-path /home/ops/dev/alpha/app-one --to personal-app-one)" || fail "usage apply failed"
check "usage after the fold" "$WANT_USAGE" "$(q "$TMP/usage-path.db" "$USAGE_ROWS")"
grep -qF 'residual mis-keyed observation_usage of its events: 0 (expect 0)' <<<"$out" || fail "usage apply: residual check missing or not 0"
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
  if grep -qE '(UPDATE|FROM) observation_usage|Error|residual mis-keyed observation_usage' <<<"$out"; then fail "${old##*/}: observation_usage was queried"; fi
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

echo "PASS: memoire-project-move dry-run, fold, plan-ambiguity, apply-gate, read-only invariant, identity re-key, derive_intents re-key, held target, refused scopes, alias/key collisions, observation_usage re-key, trailing slashes, non-normalized registry paths, control characters in paths"
