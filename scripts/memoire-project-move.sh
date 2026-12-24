#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (C) 2026 Michel Tomas
set -uo pipefail

# memoire-project-move.sh — the standing project re-key tool for the Memoire
# store (liaison:D238 ruling 4: registry maps paths -> project ids; `memoire project-move`
# is the standing re-key). Re-keys the `project` column of historical rows so a
# collision-family basename (infra, apps, app-one, vacation, ...) splits into its
# disambiguated ids, and old-home paths fold into their current project.
#
# MODES
#   --from-path <abs-prefix> --to <id>
#       Re-key every row attributed to <abs-prefix> (component-boundary cwd
#       match on events; sessions/observations/derive_intents via session
#       join; observation_usage via its event) to <id>. <abs-prefix> needs two
#       path components or more: `/` and `/home` are not project directories.
#   --plan <registry.json>
#       Compute the full re-key for EVERY entry of a projects registry
#       (schema liaison-memoire-projects/1) against the current DB. A registry
#       path that is not absolute and normalized (`~/foo`, `/a//b`, `/a/./b`,
#       `/a/../b`) refuses the whole plan, as --from-path refuses it.
#
# DEFAULT IS DRY-RUN. Dry-run opens the DB READ-ONLY (file:...?mode=ro, plus the
# sqlite3 -readonly flag), prints per-table counts and the EXACT SQL it WOULD run.
# It never writes, never touches the WAL.
#
# APPLY IS DOUBLE-GATED AND OPERATOR-ONLY. `--apply` alone is not enough: the
# env var MEMOIRE_PROJECT_MOVE_APPLY=yes must ALSO be set. Apply runs all UPDATEs
# in a single BEGIN IMMEDIATE transaction and re-checks counts afterward. This is
# a deliberate morning-ruling operation — never run it from an autonomous session.
#
# ---------------------------------------------------------------------------
# SCHEMA FACTS THIS TOOL RELIES ON (verified against schema/ in this branch):
#
# * FTS follows automatically. observations_fts mirrors observations.project via
#   the AFTER UPDATE trigger `observations_au` (schema/0001_initial.sql:139-144):
#   it deletes the old fts row and re-inserts new.project. So re-keying
#   observations.project keeps the FTS `project` column in sync with NO extra
#   work here. (events and sessions have no FTS mirror.)
#
# * No UNIQUE index can collide on a project re-key. The only index over
#   content_hash is `idx_observations_project_kind_content_hash`
#   (schema/0004_derivation.sql:43-45) and it is NON-UNIQUE. No other UNIQUE
#   index references `project`+`content_hash`. The UNIQUE indexes that exist —
#   events.idempotency_key, idx_obs_event_kind(event_id,kind),
#   derivation_runs idempotency (provider,model,version,project,session,window,
#   input_hash) — either omit project or keep it disambiguating within a single
#   target, so a project UPDATE cannot raise a UNIQUE constraint violation.
#   (derivation_runs idempotency DOES include project: two runs that differ ONLY
#   by project and become identical after re-key WOULD collide — the plan mode
#   detects and refuses ambiguous derivation_runs re-keys, see below.)
#
# * derive_intents (schema/0013_derive_intents.sql) is keyed (project,
#   session_id), so a session whose target intent already exists would collide.
#   Intents follow their session, like sessions/observations, by INSERT OR
#   IGNORE + DELETE: the target's own intent wins. Stores older than 0013 have
#   no such table and skip the step.
#
# * observation_usage (schema/0019_observation_usage.sql) holds the verdicts
#   projected from `memory_usage` events, under the key of the event. A verdict
#   follows its EVENT, not its session: `memoire purge` deletes by event and by
#   project, so an event and its verdict under two keys would lose the verdict
#   with the wrong project. Its UNIQUE index is (observation_id, event_id): no
#   collision on a re-key. Stores older than 0019 skip the step.
#
# * SQLite only. A Postgres hub is folded with the recipe of the shared skill
#   `my-memoire-rekey`, which has to cover the same tables as this tool.
#
# * The target id is never one of the project VALUES to re-key. A path often
#   already holds rows under the target (a partial earlier move, a new .memoire
#   file), and a registry entry without `display` lists its own key; the
#   value-keyed DELETEs would then drop the target's own roots and alerts.
#
# * The governance trigger does not fire destructively. `governance_
#   observations_can_instruct_update` (schema/0007_governance_v1.sql:24) re-runs
#   on every UPDATE but only RAISE(ABORT)s when can_instruct=1 with a provenance
#   not in (user_confirmed,imported). A row that already carries can_instruct=1
#   passed that gate at insert, so a project-only UPDATE leaves it valid and the
#   trigger stays quiet.
#
# * CONTENT-HASH / FUTURE-DEDUPE CAVEAT. CanonicalContentHash includes `project`
#   (services/api/internal/derive/rules.go:287 hashes {project,kind,
#   normalized_text}). This tool re-keys the `project` COLUMN only; it does NOT
#   recompute or rewrite any stored content_hash. Consequences:
#     - Existing rows keep their stored hash, computed under the OLD project id.
#     - FUTURE derivations under the NEW id compute a DIFFERENT hash for the same
#       text, so they will NOT dedupe against these moved rows — a re-derivation
#       of identical content can create a second observation. This is the price
#       of re-keying and is a MORNING RULING input, surfaced in the caveats block.
#     - Because content_hash embeds the old project, two rows that came from
#       DIFFERENT old projects keep DIFFERENT hashes even after landing in the
#       same target, so the move itself does not manufacture a (project,kind,
#       content_hash) collision. Dry-run still runs a duplicate probe per target
#       (informational; the index is non-unique so a hit does not block apply).
#
# * ALIASES ARE NEVER WRITTEN TO THE DB. An old basename key (e.g. `hermie`) stays
#   retrievable because it lives in the registry entry's `aliases`, which the
#   READ path consults. This tool re-keys stored rows; it does not write aliases
#   into any table. Alias values are used ONLY as extra current-project values to
#   match derivation_runs and the 0010 identity tables (whose rows carry no cwd
#   to disambiguate). In plan mode a value that is also another entry's key,
#   display or alias is refused and reported: it may name that entry's rows.
# ---------------------------------------------------------------------------
#
# ENV
#   MEMOIRE_DB                  DB path (default ~/.memoire/memoire.db)
#   MEMOIRE_PROJECT_MOVE_APPLY  must equal "yes" (with --apply) to actually write
#
# EXIT: 0 on a clean dry-run/apply; non-zero on bad args or an apply gate failure.

MEMOIRE_DB="${MEMOIRE_DB:-$HOME/.memoire/memoire.db}"

DB="$MEMOIRE_DB"
MODE=""
FROM_PATH=""
TO_ID=""
PLAN_FILE=""
WANT_APPLY=0

# ---- helpers --------------------------------------------------------------

die() { printf 'memoire-project-move: %s\n' "$1" >&2; exit 2; }

usage() {
  sed -n '3,44p' "$0" | sed 's/^# \{0,1\}//'
  exit "${1:-0}"
}

# Escape a value for a single-quoted SQL string literal.
sqlit() { local s=${1//\'/\'\'}; printf '%s' "$s"; }

# Strip trailing slashes from the path in a variable (keep a lone "/"), as the
# resolver does: stored cwds carry none, so a path that keeps one matches
# nothing. In place: $(...) would also strip a trailing newline, and the path
# of another directory would come out.
trim_slashes() { # <variable name>
  local -n _path="$1"
  while [[ "$_path" == */ && "$_path" != "/" ]]; do _path="${_path%/}"; done
}

# True when a path without trailing slashes has an empty, '.' or '..' component.
# Stored cwds are normalized, so such a path matches nothing.
not_normalized() {
  [[ "$1" != "/" ]] || return 1
  case "$1/" in *//*|*/./*|*/../*) return 0 ;; esac
  return 1
}

# Component-boundary cwd predicate for an already-chosen path.
# Matches the exact dir or a descendant across a "/" boundary; never a sibling
# like /home/a/bc for prefix /home/a/b. Uses SQL length()/substr so char counts
# stay consistent with the stored text.
events_where() {
  # A newline is spelled char(10): the statement stays on one line, and the
  # sqlite3 shell drops a carriage return at the end of an input line.
  local p=${1//\'/\'\'}; p=${p//$'\n'/"'||char(10)||'"}
  printf "cwd IS NOT NULL AND (cwd = '%s' OR substr(cwd,1,length('%s')+1) = '%s' || '/')" "$p" "$p" "$p"
}

# Read-only query (dry-run + verification reads).
ro() { sqlite3 -readonly -batch -noheader "file:${DB}?mode=ro" "$@"; }

# Read the registry paths once, for the checks and for the plan: REG_KEYS[i] and
# REG_PATHS[i], in key order. NUL is the only character a path cannot hold: tabs
# and newlines can be part of one, so they cannot separate the fields.
declare -a REG_KEYS=() REG_PATHS=()
load_registry_paths() {
  local key p
  while IFS= read -r -d '' key && IFS= read -r -d '' p; do
    trim_slashes p
    REG_KEYS+=("$key"); REG_PATHS+=("$p")
  done < <(jq -j '
    def field: tostring | if any(explode[]; . == 0) then error("NUL character in a key or path") else "\(.)\u0000" end;
    .projects as $all | $all | keys[] as $k | $all[$k].paths[]? // empty | ($k | field), field' "$PLAN_FILE")
  wait "$!" || die "cannot read the paths of every entry: $PLAN_FILE"
}

has_table() {
  [[ "$(ro "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='$1';")" == "1" ]]
}

# ---- arg parsing ----------------------------------------------------------

[[ $# -eq 0 ]] && usage 0
while [[ $# -gt 0 ]]; do
  case "$1" in
    --from-path) FROM_PATH="${2:-}"; shift 2 || die "--from-path needs a value" ;;
    --to)        TO_ID="${2:-}"; shift 2 || die "--to needs a value" ;;
    --plan)      PLAN_FILE="${2:-}"; shift 2 || die "--plan needs a file" ;;
    --db)        DB="${2:-}"; shift 2 || die "--db needs a path" ;;
    --apply)     WANT_APPLY=1; shift ;;
    -h|--help)   usage 0 ;;
    *)           die "unknown argument: $1" ;;
  esac
done

if [[ -n "$FROM_PATH" || -n "$TO_ID" ]]; then
  MODE="from-path"
  [[ -n "$FROM_PATH" && -n "$TO_ID" ]] || die "--from-path requires --to"
  [[ -n "$PLAN_FILE" ]] && die "--from-path and --plan are mutually exclusive"
  [[ "$FROM_PATH" == /* ]] || die "--from-path must be an absolute path"
  trim_slashes FROM_PATH
  # `/` makes the descendant predicate compare against '//', which no cwd
  # matches: the run moves nothing and its residual check still reads 0. A
  # one-component path is a system directory, not a project.
  [[ "$FROM_PATH" == /*/* ]] \
    || die "--from-path ${FROM_PATH} refused: a project directory needs at least two path components (like /foo/bar)"
  # These match nothing either, and they would carry a one-component path past
  # the check above (//home, /home/.).
  not_normalized "$FROM_PATH" \
    && die "--from-path ${FROM_PATH} refused: not a normalized path (empty, '.' or '..' component)"
elif [[ -n "$PLAN_FILE" ]]; then
  MODE="plan"
  [[ -f "$PLAN_FILE" ]] || die "registry not found: $PLAN_FILE"
  command -v jq >/dev/null 2>&1 || die "jq required for --plan"
  jq -e '.projects | type == "object"' "$PLAN_FILE" >/dev/null 2>&1 \
    || die "registry has no .projects object: $PLAN_FILE"
  # Same rule as --from-path: such a path would match no event, and the plan
  # would say nothing about it. The resolver compares registry paths as they are
  # written (trailing slashes apart, trimmed there as here), so the entry is dead
  # for new captures too: fix the registry rather than guess what the path meant.
  load_registry_paths
  bad_paths=""
  for i in "${!REG_PATHS[@]}"; do
    p="${REG_PATHS[i]}"
    if [[ "$p" != /* ]]; then why="not an absolute path"
    elif not_normalized "$p"; then why="not a normalized path (empty, '.' or '..' component)"
    else continue; fi
    # @Q: quoted, and a control character shows as $'\t'.
    bad_paths+=$'\n'"  ${REG_KEYS[i]}: ${p@Q}: ${why}"
  done
  [[ -z "$bad_paths" ]] || die "--plan ${PLAN_FILE} refused: registry path(s) that match no stored cwd:${bad_paths}"
else
  die "need --from-path <p> --to <id>, or --plan <registry.json>"
fi

[[ -f "$DB" ]] || die "database not found: $DB (set MEMOIRE_DB or --db)"

# Apply double-gate.
APPLY=0
if [[ "$WANT_APPLY" -eq 1 ]]; then
  if [[ "${MEMOIRE_PROJECT_MOVE_APPLY:-}" == "yes" ]]; then
    APPLY=1
  else
    die "--apply refused: set MEMOIRE_PROJECT_MOVE_APPLY=yes to actually write (operator-only). Refusing."
  fi
fi

# ---- accumulators ---------------------------------------------------------

APPLY_SQL=""            # newline-joined UPDATE statements (printed in dry-run, run on apply)
declare -a WARNINGS=()  # ambiguity / caveat lines to surface at the end

emit_sql() { APPLY_SQL+="$1"$'\n'; }
warn()     { WARNINGS+=("$1"); }

banner() {
  printf '======================================================================\n'
  printf 'memoire-project-move  (%s)\n' "$1"
  printf '  db:   %s\n' "$DB"
  printf '  mode: %s%s\n' "$MODE" "$([[ $APPLY -eq 1 ]] && echo '  [APPLY]' || echo '  [DRY-RUN]')"
  printf '======================================================================\n'
}

# Re-key one path prefix -> id. Prints counts + SQL for events, sessions,
# observations, derive_intents and observation_usage.
process_path() {
  local path="$1" id="$2"
  local w; w="$(events_where "$path")"
  local idl; idl="$(sqlit "$id")"
  local sset="SELECT DISTINCT session_id FROM events WHERE ${w}"

  # counts (single read-only session; TEMP table is allowed on a readonly main DB
  # because temp objects live outside the main file).
  local counts
  counts="$(ro <<SQL
CREATE TEMP TABLE _mp AS ${sset};
SELECT (SELECT count(*) FROM events WHERE ${w});
SELECT (SELECT count(*) FROM sessions WHERE session_id IN (SELECT session_id FROM _mp));
SELECT (SELECT count(*) FROM observations WHERE session_id IN (SELECT session_id FROM _mp));
SQL
)"
  local n_ev n_se n_ob
  n_ev="$(sed -n '1p' <<<"$counts")"
  n_se="$(sed -n '2p' <<<"$counts")"
  n_ob="$(sed -n '3p' <<<"$counts")"

  local shown="$path"; [[ "$path" != *[[:cntrl:]]* ]] || shown="${path@Q}"
  printf '\n-- path %s  ->  %s\n' "$shown" "$id"
  printf '   events        (cwd component-boundary match) : %s\n' "${n_ev:-0}"
  printf '   sessions      (via session_id join)          : %s\n' "${n_se:-0}"
  printf '   observations  (via session_id join)          : %s\n' "${n_ob:-0}"

  emit_sql "UPDATE events SET project='${idl}' WHERE ${w};"
  emit_sql "UPDATE sessions SET project='${idl}' WHERE session_id IN (${sset});"
  emit_sql "UPDATE observations SET project='${idl}' WHERE session_id IN (${sset});"

  if [[ "$HAS_DERIVE_INTENTS" -eq 1 ]]; then
    local di_where="project<>'${idl}' AND session_id IN (${sset})"
    local di_cols="first_notified_epoch,last_notified_epoch,notify_count,completed_at_epoch,completed_run_id,latency_seconds"
    local n_di n_di_kept
    n_di="$(ro "SELECT count(*) FROM derive_intents WHERE ${di_where};")"
    n_di_kept="$(ro "SELECT count(DISTINCT session_id) FROM derive_intents WHERE ${di_where} AND session_id NOT IN (SELECT session_id FROM derive_intents WHERE project='${idl}');")"
    printf '   derive_intents (via session_id join)         : %s (%s dropped: one intent per session, target wins)\n' \
      "${n_di:-0}" "$(( ${n_di:-0} - ${n_di_kept:-0} ))"
    # Two old keys can hold the same session: the latest notify is kept.
    emit_sql "INSERT OR IGNORE INTO derive_intents(project,session_id,${di_cols}) SELECT '${idl}',session_id,${di_cols} FROM derive_intents WHERE ${di_where} ORDER BY last_notified_epoch DESC, project;"
    emit_sql "DELETE FROM derive_intents WHERE ${di_where};"
  else
    printf '   derive_intents : no such table (store older than schema 0013), skipped\n'
  fi

  if [[ "$HAS_OBSERVATION_USAGE" -eq 1 ]]; then
    local us_where="project<>'${idl}' AND event_id IN (SELECT id FROM events WHERE ${w})"
    local n_us
    n_us="$(ro "SELECT count(*) FROM observation_usage WHERE ${us_where};")"
    printf '   observation_usage (via event_id join)        : %s\n' "${n_us:-0}"
    emit_sql "UPDATE observation_usage SET project='${idl}' WHERE ${us_where};"
  else
    printf '   observation_usage : no such table (store older than schema 0019), skipped\n'
  fi

  # Duplicate probe: would any (kind,content_hash) group hold >1 row under the
  # target after the move? Informational only (index is non-unique).
  local dup
  dup="$(ro <<SQL
WITH moved AS (
  SELECT kind, content_hash FROM observations
  WHERE content_hash IS NOT NULL
    AND ( project='${idl}' OR session_id IN (${sset}) )
)
SELECT count(*) FROM (SELECT 1 FROM moved GROUP BY kind, content_hash HAVING count(*)>1);
SQL
)"
  if [[ "${dup:-0}" -gt 0 ]]; then
    warn "target '${id}': ${dup} (kind,content_hash) group(s) would hold >1 observation after move (informational; index is non-unique — morning review)."
  fi
}

# Re-key derivation_runs by project VALUE (task-specified). `values` are the
# current project strings for this target. Ambiguous values (that map to more
# than one target across the plan, or that also tag events OUTSIDE this prefix in
# from-path mode) are REFUSED here and surfaced as warnings, because
# derivation_runs carries no cwd to split by path.
process_derivation() {
  local id="$1"; shift
  local idl; idl="$(sqlit "$id")"
  local -a vals=("$@")
  [[ ${#vals[@]} -gt 0 ]] || return 0

  local safe=() unsafe=()
  local v
  for v in "${vals[@]}"; do
    [[ -n "$v" ]] || continue
    # The target's own rows are already in place, and the DELETEs below must
    # not see them (header, "The target id is never...").
    [[ "$v" != "$id" ]] || continue
    if [[ " ${AMBIGUOUS_VALUES[*]-} " == *" ${v} "* ]]; then
      unsafe+=("$v")
    else
      safe+=("$v")
    fi
  done

  # count of derivation_runs matching the SAFE values
  local n_dr=0
  if [[ ${#safe[@]} -gt 0 ]]; then
    local inlist="" first=1 vv
    for vv in "${safe[@]}"; do
      [[ $first -eq 1 ]] || inlist+=","
      inlist+="'$(sqlit "$vv")'"; first=0
    done
    n_dr="$(ro "SELECT count(*) FROM derivation_runs WHERE project IN (${inlist});")"
    printf '   derivation_runs (by project value %s) : %s\n' "${inlist}" "${n_dr:-0}"
    emit_sql "UPDATE derivation_runs SET project='${idl}' WHERE project IN (${inlist});"

    # Schema 0010 identity tables (also keyed by project VALUE, no cwd).
    # Roots merge into the target (UPDATE OR IGNORE skips (project,root) PK
    # collisions with roots the target already knows; leftovers are dropped);
    # alerts for the old key are deleted outright — their known_root context
    # is stale after a re-key, and live events under the new key re-learn or
    # re-alert honestly. Guarded on table existence so the tool still runs
    # against pre-0010 stores.
    if has_table project_roots; then
      local n_pr n_al
      n_pr="$(ro "SELECT count(*) FROM project_roots WHERE project IN (${inlist});")"
      n_al="$(ro "SELECT count(*) FROM project_identity_alerts WHERE project IN (${inlist});")"
      printf '   project_roots  (merge to target)             : %s\n' "${n_pr:-0}"
      printf '   identity_alerts (dropped, stale after move)  : %s\n' "${n_al:-0}"
      emit_sql "UPDATE OR IGNORE project_roots SET project='${idl}' WHERE project IN (${inlist});"
      emit_sql "DELETE FROM project_roots WHERE project IN (${inlist});"
      emit_sql "DELETE FROM project_identity_alerts WHERE project IN (${inlist});"
    fi
  fi
  if [[ ${#unsafe[@]} -gt 0 ]]; then
    local u; for u in "${unsafe[@]}"; do
      local n; n="$(ro "SELECT count(*) FROM derivation_runs WHERE project='$(sqlit "$u")';")"
      warn "derivation_runs value '${u}' -> '${id}' REFUSED: value is ambiguous (maps to multiple targets / spans other paths). ${n} run(s) left untouched, and any project_roots / project_identity_alerts of that value — these tables have no cwd to split by; needs session-level re-key or a morning ruling."
    done
  fi
}

# ---- main -----------------------------------------------------------------

declare -a AMBIGUOUS_VALUES=()
HAS_DERIVE_INTENTS=0
has_table derive_intents && HAS_DERIVE_INTENTS=1
HAS_OBSERVATION_USAGE=0
has_table observation_usage && HAS_OBSERVATION_USAGE=1

if [[ "$MODE" == "from-path" ]]; then
  banner "$MODE"
  process_path "$FROM_PATH" "$TO_ID"

  # derivation values = distinct current project of matched events. A value is
  # ambiguous if events with that project ALSO exist outside this prefix.
  local_w="$(events_where "$FROM_PATH")"
  mapfile -t dvals < <(ro "SELECT DISTINCT project FROM events WHERE ${local_w};")
  AMBIGUOUS_VALUES=()
  for v in "${dvals[@]}"; do
    [[ -n "$v" ]] || continue
    outside="$(ro "SELECT count(*) FROM events WHERE project='$(sqlit "$v")' AND NOT (${local_w});")"
    [[ "${outside:-0}" -gt 0 ]] && AMBIGUOUS_VALUES+=("$v")
  done
  process_derivation "$TO_ID" "${dvals[@]}"

elif [[ "$MODE" == "plan" ]]; then
  banner "$MODE"
  printf 'registry: %s\n' "$PLAN_FILE"

  # Cross-entry value-collision map: any (key|display|alias) value that appears
  # in more than one entry cannot be re-keyed by value alone. The key counts for
  # every entry, `display` or not: rows stored under it are that entry's own.
  mapfile -t AMBIGUOUS_VALUES < <(
    jq -r '.projects | to_entries[] | .key as $k
           | ([$k, .value.display] + (.value.aliases // []))[] | select(. != null) | "\(.)\t\($k)"' "$PLAN_FILE" \
    | awk -F'\t' '{ if (!seen[$1 SUBSEP $2]++) cnt[$1]++ } END { for (v in cnt) if (cnt[v]>1) print v }'
  )
  if [[ ${#AMBIGUOUS_VALUES[@]} -gt 0 ]]; then
    warn "derivation_runs, project_roots, project_identity_alerts: value(s) shared by multiple entries and NOT re-keyable by value: ${AMBIGUOUS_VALUES[*]}"
  fi

  mapfile -t KEYS < <(jq -r '.projects | keys[]' "$PLAN_FILE")

  # Longest-prefix-wins (review FIX 1): emit path updates ordered by prefix
  # length ASCENDING, so a broader prefix runs first and a more-specific nested
  # prefix runs later and re-claims its rows. Alphabetical entry order would let
  # a later broad entry clobber an earlier nested one (e.g. srv-one-apps under
  # personal-infra). Per-path counts are computed pre-apply, so a nested row is
  # counted under BOTH its broad and specific entries; final attribution is the
  # most specific prefix.
  printf '\n[plan] path updates ordered broad -> specific (longest prefix wins)\n'
  # Only numbers are sorted: a path never crosses a line-based tool.
  while read -r _len i; do
    process_path "${REG_PATHS[i]}" "${REG_KEYS[i]}"
  done < <(for i in "${!REG_PATHS[@]}"; do printf '%s %s\n' "${#REG_PATHS[i]}" "$i"; done | sort -n -k1,1 -k2,2)

  for key in "${KEYS[@]}"; do
    display="$(jq -r --arg k "$key" '.projects[$k].display // $k' "$PLAN_FILE")"
    mapfile -t aliases < <(jq -r --arg k "$key" '.projects[$k].aliases[]? // empty' "$PLAN_FILE")
    printf '\n### entry: %s\n' "$key"
    process_derivation "$key" "$display" "${aliases[@]}"
  done
fi

# ---- SQL preview / apply --------------------------------------------------

printf '\n----------------------------------------------------------------------\n'
printf 'SQL that WOULD run (%s statements):\n' "$(grep -c ';' <<<"$APPLY_SQL")"
printf '%s\n' '----------------------------------------------------------------------'
printf '%s' "$APPLY_SQL"

# Caveats block — always printed so the morning ruling sees it.
printf '\n----------------------------------------------------------------------\n'
printf 'CAVEATS (morning-ruling input):\n'
printf '  * content_hash embeds project (rules.go:287). Stored hashes are NOT\n'
printf '    recomputed; moved rows keep old-project hashes. FUTURE derivations\n'
printf '    under the new id hash differently and will NOT dedupe against these\n'
printf '    moved rows — re-derivation can create a second observation.\n'
printf '  * idx_observations_project_kind_content_hash is NON-UNIQUE, so a\n'
printf '    project UPDATE cannot raise a UNIQUE violation on observations.\n'
printf '  * derivation_runs idempotency index DOES include project; ambiguous\n'
printf '    values were refused above rather than risk a merge collision.\n'
printf '  * FTS observations_fts.project follows via the observations_au trigger.\n'
printf '  * A roaming session that touched multiple prefixes is counted under\n'
printf '    each — session-home is the primary attribution; per-event cwd stays.\n'
if [[ ${#WARNINGS[@]} -gt 0 ]]; then
  printf '\nWARNINGS:\n'
  for w in "${WARNINGS[@]}"; do printf '  ! %s\n' "$w"; done
else
  printf '\nWARNINGS: none\n'
fi

if [[ "$APPLY" -eq 0 ]]; then
  printf '\n[DRY-RUN] no rows written. To apply: --apply AND MEMOIRE_PROJECT_MOVE_APPLY=yes.\n'
  exit 0
fi

# APPLY: single immediate transaction, then re-check.
printf '\n[APPLY] writing in one immediate transaction...\n'
{
  printf 'BEGIN IMMEDIATE;\n'
  printf '%s' "$APPLY_SQL"
  printf 'COMMIT;\n'
} | sqlite3 -bail "$DB" || die "apply transaction failed mid-statement; -bail stopped before COMMIT, so no partial write was committed — inspect the DB before retrying"

printf '[APPLY] transaction committed. Re-checking...\n'
if [[ "$MODE" == "from-path" ]]; then
  w="$(events_where "$FROM_PATH")"
  residual="$(sqlite3 -readonly "file:${DB}?mode=ro" "SELECT count(*) FROM events WHERE ${w} AND project<>'$(sqlit "$TO_ID")';")"
  printf '  residual mis-keyed events under prefix: %s (expect 0)\n' "${residual:-?}"
  if [[ "$HAS_DERIVE_INTENTS" -eq 1 ]]; then
    residual="$(ro "SELECT count(*) FROM derive_intents WHERE project<>'$(sqlit "$TO_ID")' AND session_id IN (SELECT session_id FROM events WHERE ${w});")"
    printf '  residual mis-keyed derive_intents of its sessions: %s (expect 0)\n' "${residual:-?}"
  fi
  if [[ "$HAS_OBSERVATION_USAGE" -eq 1 ]]; then
    residual="$(ro "SELECT count(*) FROM observation_usage WHERE project<>'$(sqlit "$TO_ID")' AND event_id IN (SELECT id FROM events WHERE ${w});")"
    printf '  residual mis-keyed observation_usage of its events: %s (expect 0)\n' "${residual:-?}"
  fi
fi
printf '[APPLY] done.\n'
exit 0
