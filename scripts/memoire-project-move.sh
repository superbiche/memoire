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
#   --from-path <abs-prefix> --to <id> [--from-key <old>]...
#       Re-key what the project of <abs-prefix> recorded (next section) to <id>.
#       <abs-prefix> needs two path components or more: `/` and `/home` are not
#       project directories. --from-key limits the move to that old key, and can
#       be repeated; without it the tool takes the keys that are at home there.
#   --plan <registry.json>
#       Compute the full re-key for EVERY entry of a projects registry
#       (schema liaison-memoire-projects/1) against the current DB. A registry
#       path that is not absolute and normalized (`~/foo`, `/a//b`, `/a/./b`,
#       `/a/../b`) refuses the whole plan, as --from-path refuses it.
#
# WHAT BELONGS TO THE MOVED PROJECT (Fibery #4114; the rule of the PostgreSQL
# recipe in the shared skill `my-memoire-rekey`). A session that only visited
# the path is another project's, and none of its rows move.
#   * An event belongs where it was attributed from. Its payload records the root
#     that gave it its key (memoire_project_root): a root that is the path or
#     below it belongs, a root elsewhere does not, even when the session had
#     moved into the path with `cd`. Without a recorded root (older adapters), or
#     with one above the path, the `cwd` decides. Of several registry paths, the
#     longest wins.
#   * A session belongs, under one key, where its first event under that key
#     does. Its row, its derived observations, runs and intents go with it. Raw
#     observations and usage verdicts go with their event.
#   * A key is at home in the path when one of its sessions belongs there. The
#     other keys seen there are listed and left. So is a key that only comes from
#     `.memoire` files further down: those directories are their own projects.
#     Name such a key with --from-key to move it.
#   * A derived observation or a run without a session names no directory. It
#     moves only when no event stays under its key: every event of the key moves,
#     or an earlier move or a purge left none.
#   * project_roots: the roots that are the path or below it.
#     project_identity_alerts: deleted when either side of the conflict is; after
#     the move the key has one home less, and capture alerts again if a conflict
#     is left.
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
#   by project and become identical after the re-key collide; the apply then
#   aborts and writes nothing.)
#
# * derive_intents (schema/0013_derive_intents.sql) and project_roots
#   (schema/0010_project_identity.sql) have the project in their primary key, so
#   a row whose target exists already is dropped: the target's own row wins. Of
#   two old keys for one session, the latest notify is kept. Stores older than
#   the schema of a table have no such table and skip it.
#
# * observation_usage (schema/0019_observation_usage.sql) holds the verdicts
#   projected from `memory_usage` events, under the key of the event. A verdict
#   follows its EVENT, not its session: `memoire purge` deletes by event and by
#   project, so an event and its verdict under two keys would lose the verdict
#   with the wrong project.
#
# * SQLite only (3.33 or later). A Postgres hub is folded with the recipe of the
#   shared skill `my-memoire-rekey`, which has the same rule and has to cover the
#   same tables as this tool.
#
# * Rows that are under the target id already are never touched.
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
#   into any table. In plan mode an alias (or `display`) says that an old key is
#   this entry's: the runs, roots and alerts of that key that no path placed go to
#   the entry, once no event is left under the key. A value that is also another
#   entry's key, display or alias is refused and reported: it may name that
#   entry's rows.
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
declare -a FROM_KEYS=()

# ---- helpers --------------------------------------------------------------

die() { printf 'memoire-project-move: %s\n' "$1" >&2; exit 2; }

usage() {
  sed -n '4,/^# -----/{/^# -----/!s/^# \{0,1\}//p}' "$0"
  exit "${1:-0}"
}

# A value as an SQL string. A newline is spelled char(10): the statement stays on
# one line, and the sqlite3 shell drops a carriage return at the end of a line.
lit() { local v=${1//\'/\'\'}; printf "('%s')" "${v//$'\n'/"'||char(10)||'"}"; }

# SQL: the path $1 is the directory $2 or below it (two SQL expressions). It ends
# at a component boundary: /home/a/bc is not inside /home/a/b.
inside() { printf "(%s = %s OR substr(%s, 1, length(%s) + 1) = %s || '/')" "$1" "$2" "$1" "$2" "$2"; }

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
    --from-key)  [[ -n "${2:-}" ]] || die "--from-key needs a value"; FROM_KEYS+=("$2"); shift 2 ;;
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
  for key in "${FROM_KEYS[@]}"; do
    [[ "$key" != "$TO_ID" ]] || die "--from-key ${key} is the target of --to"
  done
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
  [[ ${#FROM_KEYS[@]} -eq 0 ]] || die "--from-key goes with --from-path"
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

# ---- selection ------------------------------------------------------------

# What moves is computed once, into the temporary table mv_move, by the same SQL
# in the dry-run (read-only) and in the apply (inside its transaction).

declare -a PATHS=() IDS=() WARNINGS=()
warn() { WARNINGS+=("$1"); }

HAS_INTENTS=0;  has_table derive_intents && HAS_INTENTS=1
HAS_USAGE=0;    has_table observation_usage && HAS_USAGE=1
HAS_IDENTITY=0; has_table project_roots && HAS_IDENTITY=1

# Plan mode: "<value><TAB><entry>" for every display and alias that names one
# entry only, and the values that name several.
declare -a ALIASES=() AMBIGUOUS=()

select_sql() {
  local i key given="" mine="" rows="" sessions belongs t at_home="project, tree FROM mv_home WHERE NOT nested"

  if [[ ${#FROM_KEYS[@]} -gt 0 ]]; then
    for key in "${FROM_KEYS[@]}"; do given+="${given:+, }$(lit "$key")"; done
    mine="AND k.project IN (${given})"
    at_home="column1, tree FROM (VALUES ${given}), mv_path"
  fi

  for i in "${!PATHS[@]}"; do rows+="${rows:+, }($i, $(lit "${PATHS[i]}"), $(lit "${IDS[i]}"))"; done
  cat <<SQL
CREATE TEMP TABLE mv_path(i INTEGER PRIMARY KEY, dir TEXT NOT NULL, new TEXT NOT NULL, tree INTEGER);
SQL
  [[ -z "$rows" ]] || printf 'INSERT INTO mv_path(i, dir, new) VALUES %s;\n' "$rows"

  belongs="CASE WHEN l.root = '' OR (l.root <> p.dir AND $(inside p.dir l.root)) THEN $(inside l.cwd p.dir) ELSE $(inside l.root p.dir) END"
  cat <<SQL
-- tree: the outermost path that holds this one.
UPDATE mv_path SET tree = (SELECT o.i FROM mv_path o WHERE $(inside mv_path.dir o.dir) ORDER BY length(o.dir), o.i DESC LIMIT 1);

-- Where each event was attributed from. own: the key comes from a .memoire file.
CREATE TEMP TABLE mv_event AS
  SELECT id, session_id, project, coalesce(cwd, '') AS cwd, coalesce(trim(root), '') AS root, coalesce(source = 'memoire-file', 0) AS own
  FROM (SELECT id, session_id, project, cwd,
          CASE WHEN json_valid(payload_json) THEN json_extract(payload_json, '\$.memoire_project_root') END AS root,
          CASE WHEN json_valid(payload_json) THEN json_extract(payload_json, '\$.memoire_project_source') END AS source
        FROM events);
CREATE TEMP TABLE mv_loc AS
  SELECT l.cwd, l.root, l.own,
    (SELECT p.i FROM mv_path p WHERE ${belongs} ORDER BY length(p.dir) DESC, p.i DESC LIMIT 1) AS at,
    (SELECT p.i FROM mv_path p WHERE $(inside l.cwd p.dir) ORDER BY length(p.dir) DESC, p.i DESC LIMIT 1) AS visit
  FROM (SELECT DISTINCT cwd, root, own FROM mv_event) l;
CREATE UNIQUE INDEX temp.mv_loc_key ON mv_loc(cwd, root, own);
-- nested: from a .memoire file further down, which is a project of its own.
CREATE TEMP TABLE mv_at(id INTEGER PRIMARY KEY, session_id TEXT, project TEXT, at INTEGER, visit INTEGER, nested INTEGER);
INSERT INTO mv_at
  SELECT e.id, e.session_id, e.project, l.at, l.visit, coalesce(e.own AND e.root <> p.dir AND $(inside e.root p.dir), 0)
  FROM mv_event e JOIN mv_loc l ON l.cwd = e.cwd AND l.root = e.root AND l.own = e.own LEFT JOIN mv_path p ON p.i = l.at;
CREATE INDEX temp.mv_at_session ON mv_at(session_id, project, id);
DROP TABLE mv_event;

SQL
  sessions="SELECT project, session_id FROM events UNION SELECT project, session_id FROM sessions
          UNION SELECT project, session_id FROM observations UNION SELECT project, session_id FROM derivation_runs"
  [[ "$HAS_INTENTS" -eq 0 ]] || sessions+=" UNION SELECT project, session_id FROM derive_intents"
  cat <<SQL
-- Where each session belongs under each of its keys: its first event under that
-- key; when an earlier move took them all, its first under a target, then its first.
CREATE TEMP TABLE mv_home AS
  SELECT s.project, s.session_id, a.at, a.nested, p.new, p.tree
  FROM (SELECT k.project, k.session_id,
          coalesce((SELECT min(f.id) FROM mv_at f WHERE f.session_id = k.session_id AND f.project = k.project),
                   (SELECT min(f.id) FROM mv_at f WHERE f.session_id = k.session_id AND f.project IN (SELECT new FROM mv_path)),
                   (SELECT min(f.id) FROM mv_at f WHERE f.session_id = k.session_id${given:+ AND f.project IN (${given})})) AS first
        FROM (${sessions}) k
        WHERE k.session_id IN (SELECT session_id FROM mv_at WHERE at IS NOT NULL) ${mine}) s
  JOIN mv_at a ON a.id = s.first JOIN mv_path p ON p.i = a.at;
-- The keys at home in each tree of paths. An id is at home where its path is.
CREATE TEMP TABLE mv_key(project TEXT, tree INTEGER, PRIMARY KEY (project, tree));
INSERT OR IGNORE INTO mv_key SELECT new, tree FROM mv_path;
INSERT OR IGNORE INTO mv_key SELECT ${at_home};
DELETE FROM mv_home WHERE project = new OR (project, tree) NOT IN (SELECT project, tree FROM mv_key);
CREATE UNIQUE INDEX temp.mv_home_key ON mv_home(project, session_id);

-- One line per row that moves, or that goes (gone).
CREATE TEMP TABLE mv_move(tab TEXT, id INTEGER, at INTEGER, new TEXT, gone INTEGER NOT NULL DEFAULT 0, PRIMARY KEY (tab, id));
INSERT INTO mv_move(tab, id, at, new)
  SELECT 'events', a.id, a.at, p.new FROM mv_at a JOIN mv_path p ON p.i = a.at JOIN mv_key k ON k.project = a.project AND k.tree = p.tree
  WHERE a.project <> p.new;
-- The events that are under their target once these have moved, and the keys that
-- lose every event to one target.
CREATE TEMP TABLE mv_placed(id INTEGER PRIMARY KEY, at INTEGER, new TEXT);
INSERT INTO mv_placed SELECT id, at, new FROM mv_move
  UNION SELECT a.id, a.at, p.new FROM mv_at a JOIN mv_path p ON p.i = a.at WHERE a.project = p.new;
CREATE TEMP TABLE mv_whole AS
  SELECT a.project, min(m.new) AS new, min(m.at) AS at FROM mv_at a LEFT JOIN mv_move m ON m.tab = 'events' AND m.id = a.id
  GROUP BY a.project HAVING count(m.id) = count(*) AND count(DISTINCT m.new) = 1;
-- A key that has no event left has none that stays either, when one target only can take it.
INSERT INTO mv_whole
  SELECT k.project, min(p.new), min(p.i) FROM mv_key k JOIN mv_path p ON p.tree = k.tree
  WHERE k.project NOT IN (SELECT project FROM mv_at) AND k.project NOT IN (SELECT new FROM mv_path)
  GROUP BY k.project HAVING count(DISTINCT p.new) = 1;

INSERT INTO mv_move(tab, id, at, new)
  SELECT 'observations', k.id, e.at, e.new FROM observations k JOIN mv_placed e ON e.id = k.event_id WHERE k.project <> e.new ${mine};
INSERT INTO mv_move(tab, id, at, new)
  SELECT 'observations', o.id, h.at, h.new FROM observations o JOIN mv_home h ON h.project = o.project AND h.session_id = o.session_id
  WHERE o.event_id IS NULL;
INSERT INTO mv_move(tab, id, at, new)
  SELECT 'observations', o.id, w.at, w.new FROM observations o JOIN mv_whole w ON w.project = o.project
  WHERE o.event_id IS NULL AND o.session_id IS NULL;
INSERT INTO mv_move(tab, id, at, new)
  SELECT 'derivation_runs', r.rowid, w.at, w.new FROM derivation_runs r JOIN mv_whole w ON w.project = r.project WHERE r.session_id IS NULL;
SQL
  [[ "$HAS_USAGE" -eq 0 ]] || cat <<SQL
INSERT INTO mv_move(tab, id, at, new)
  SELECT 'observation_usage', k.id, e.at, e.new FROM observation_usage k JOIN mv_placed e ON e.id = k.event_id WHERE k.project <> e.new ${mine};
SQL
  for t in sessions derivation_runs $([[ "$HAS_INTENTS" -eq 0 ]] || echo derive_intents); do
    cat <<SQL
INSERT INTO mv_move(tab, id, at, new)
  SELECT '${t}', t.rowid, h.at, h.new FROM ${t} t JOIN mv_home h ON h.project = t.project AND h.session_id = t.session_id;
SQL
  done
  [[ "$HAS_IDENTITY" -eq 0 ]] || cat <<SQL
INSERT INTO mv_move(tab, id, at, new)
  SELECT 'project_roots', r.id, p.i, p.new
  FROM (SELECT rowid AS id, project, (SELECT p.i FROM mv_path p WHERE $(inside project_roots.root p.dir) ORDER BY length(p.dir) DESC, p.i DESC LIMIT 1) AS at
        FROM project_roots) r
  JOIN mv_path p ON p.i = r.at JOIN mv_key k ON k.project = r.project AND k.tree = p.tree WHERE r.project <> p.new;
INSERT OR IGNORE INTO mv_move(tab, id, at, new, gone)
  SELECT 'project_identity_alerts', a.rowid, p.i, p.new, 1 FROM project_identity_alerts a
  JOIN mv_path p ON $(inside a.root p.dir) OR $(inside a.known_root p.dir)
  JOIN mv_key k ON k.project = a.project AND k.tree = p.tree WHERE a.project <> p.new ORDER BY length(p.dir) DESC, p.i DESC;
SQL

  if [[ ${#ALIASES[@]} -gt 0 ]]; then
    rows=""
    for key in "${ALIASES[@]}"; do rows+="${rows:+, }($(lit "${key%%$'\t'*}"), $(lit "${key#*$'\t'}"))"; done
    cat <<SQL
-- What no path placed goes by the entry that lists its key, once no event is left under it.
CREATE TEMP TABLE mv_alias(project TEXT PRIMARY KEY, new TEXT NOT NULL);
INSERT INTO mv_alias VALUES ${rows};
CREATE TEMP TABLE mv_stay AS
  SELECT project, count(*) AS n FROM mv_at WHERE id NOT IN (SELECT id FROM mv_move WHERE tab = 'events') GROUP BY project;
SQL
    for t in derivation_runs $([[ "$HAS_IDENTITY" -eq 0 ]] || echo project_roots project_identity_alerts); do
      cat <<SQL
INSERT OR IGNORE INTO mv_move(tab, id, new, gone)
  SELECT '${t}', t.rowid, a.new, $([[ "$t" == project_identity_alerts ]] && echo 1 || echo 0) FROM ${t} t JOIN mv_alias a ON a.project = t.project
  WHERE t.project NOT IN (SELECT project FROM mv_stay);
SQL
    done
  fi

  # The project is in the primary key of these two: the target's own row wins.
  [[ "$HAS_INTENTS" -eq 0 ]] || gone_sql derive_intents session_id "last_notified_epoch DESC"
  [[ "$HAS_IDENTITY" -eq 0 ]] || gone_sql project_roots root first_seen_epoch
}

gone_sql() { # <table> <rest of its primary key> <which of two old rows comes first>
  cat <<SQL
UPDATE mv_move SET gone = 1 WHERE tab = '$1' AND id IN (
  SELECT id FROM (
    SELECT m.id, row_number() OVER (PARTITION BY m.new, t.$2 ORDER BY t.$3, t.project) AS n,
      EXISTS (SELECT 1 FROM $1 o WHERE o.project = m.new AND o.$2 = t.$2) AS held
    FROM mv_move m JOIN $1 t ON t.rowid = m.id WHERE m.tab = '$1')
  WHERE n > 1 OR held);
SQL
}

# The tables the move writes, in the order of the report.
TABLES=(events sessions observations derivation_runs)
[[ "$HAS_INTENTS" -eq 0 ]] || TABLES+=(derive_intents)
[[ "$HAS_USAGE" -eq 0 ]] || TABLES+=(observation_usage)
[[ "$HAS_IDENTITY" -eq 0 ]] || TABLES+=(project_roots project_identity_alerts)

write_sql() {
  local t
  for t in "${TABLES[@]}"; do
    case "$t" in
      derive_intents|project_roots|project_identity_alerts)
        printf "DELETE FROM %s WHERE rowid IN (SELECT id FROM mv_move WHERE tab = '%s' AND gone);\n" "$t" "$t" ;;
    esac
    [[ "$t" == project_identity_alerts ]] \
      || printf "UPDATE %s SET project = m.new FROM mv_move m WHERE m.tab = '%s' AND m.id = %s.rowid AND NOT m.gone;\n" "$t" "$t" "$t"
  done
}

# Tab-separated facts about mv_move. A key is the last field, quoted by SQLite.
report_sql() {
  cat <<SQL
.separator "\t"
SELECT 'count', coalesce(at, 'alias'), tab, count(*), sum(gone) FROM mv_move GROUP BY at, tab;
SELECT 'from', m.at, count(*), quote(a.project) FROM mv_move m JOIN mv_at a ON a.id = m.id WHERE m.tab = 'events' GROUP BY m.at, a.project ORDER BY m.at, a.project;
SELECT 'left', p.i, count(*), max(a.nested AND a.at = p.i), quote(a.project) FROM mv_at a JOIN mv_path p ON p.i = coalesce(a.at, a.visit)
  WHERE a.project <> p.new AND a.id NOT IN (SELECT id FROM mv_move WHERE tab = 'events') GROUP BY p.i, a.project ORDER BY p.i, a.project;
SELECT 'homeless', count(*), quote(project) FROM (
    SELECT project FROM observations WHERE event_id IS NULL AND session_id IS NULL UNION ALL SELECT project FROM derivation_runs WHERE session_id IS NULL)
  WHERE project IN (SELECT a.project FROM mv_move m JOIN mv_at a ON a.id = m.id WHERE m.tab = 'events') AND project NOT IN (SELECT project FROM mv_whole)
  GROUP BY project ORDER BY project;
SELECT 'twins', count(*), quote(new) FROM (
    SELECT coalesce(m.new, o.project) AS new FROM observations o LEFT JOIN mv_move m ON m.tab = 'observations' AND m.id = o.id
    WHERE o.content_hash IS NOT NULL GROUP BY 1, o.kind, o.content_hash HAVING count(*) > 1 AND count(m.id) > 0)
  GROUP BY new ORDER BY new;
SQL
  [[ ${#ALIASES[@]} -eq 0 ]] || printf "SELECT 'held', s.n, quote(s.project), quote(a.new) FROM mv_stay s JOIN mv_alias a USING (project) ORDER BY s.project;\n"
}

# Runs the selection on the read-only store and fills N, FROM, LEFT and TOTAL.
declare -A N=() GONE=() FROM=() LEFT=()
TOTAL=0
select_moves() {
  local facts kind a b c d
  facts="$({ select_sql; report_sql; } | ro -bail)" || die "the selection failed: the store was not changed"
  N=(); GONE=(); FROM=(); LEFT=(); TOTAL=0
  while IFS=$'\t' read -r kind a b c d; do
    case "$kind" in
      count)    N["$a $b"]="$c"; GONE["$a $b"]="$d"; TOTAL=$((TOTAL + c)) ;;
      from)     FROM["$a"]+="${FROM["$a"]:+, }$c ($b)" ;;
      left)     if [[ "$c" == 1 ]]; then c="its own .memoire is further down"; else c="no session of it began here"; fi
                LEFT["$a"]+="   left          : key $d, $b event(s): $c"$'\n' ;;
      homeless) warn "key $b: $a derived observation(s) or run(s) without a session stay, because the key keeps events from elsewhere." ;;
      twins)    warn "target $b: $a (kind,content_hash) group(s) would hold >1 observation after move (informational; index is non-unique — morning review)." ;;
      held)     warn "value $b -> $c left as it is: $a event(s) from elsewhere keep this key, and so do its runs, roots and alerts that no path placed." ;;
    esac
  done <<<"$facts"
}

print_counts() { # <path number, or alias>
  local t note
  for t in "${TABLES[@]}"; do
    [[ "$1" != alias || -n "${N["$1 $t"]:-}" ]] || continue
    note=""
    case "$t" in
      derive_intents|project_roots) note=" (${GONE["$1 $t"]:-0} dropped: the target has its own)" ;;
      project_identity_alerts) note=" (dropped)" ;;
    esac
    printf '   %-24s: %s%s\n' "$t" "${N["$1 $t"]:-0}" "$note"
  done
}

# ---- main -----------------------------------------------------------------

printf '======================================================================\n'
printf 'memoire-project-move  (%s)\n' "$MODE"
printf '  db:   %s\n' "$DB"
printf '  mode: %s%s\n' "$MODE" "$([[ $APPLY -eq 1 ]] && echo '  [APPLY]' || echo '  [DRY-RUN]')"
printf '======================================================================\n'

if [[ "$MODE" == "from-path" ]]; then
  PATHS=("$FROM_PATH") IDS=("$TO_ID")
else
  printf 'registry: %s\n' "$PLAN_FILE"
  # Broad paths first, for the reader: each row goes to its longest path. Only
  # numbers are sorted: a path never crosses a line-based tool.
  while read -r _len i; do
    PATHS+=("${REG_PATHS[i]}"); IDS+=("${REG_KEYS[i]}")
  done < <(for i in "${!REG_PATHS[@]}"; do printf '%s %s\n' "${#REG_PATHS[i]}" "$i"; done | sort -n -k1,1 -k2,2)

  # A value (key, display or alias) of more than one entry says nothing about
  # whose rows it names. The key counts for every entry, `display` or not: rows
  # stored under it are that entry's own.
  values="$(jq -r '.projects | to_entries[] | .key as $k
    | ([$k, .value.display] + (.value.aliases // []) | map(select(. != null and . != "")) | unique)[] | "\(.)\t\($k)"' "$PLAN_FILE")" \
    || die "cannot read the display and aliases of every entry: $PLAN_FILE"
  declare -A OWNERS=()
  while IFS=$'\t' read -r v key; do [[ -z "$v" ]] || OWNERS["$v"]=$(( ${OWNERS["$v"]:-0} + 1 )); done <<<"$values"
  while IFS=$'\t' read -r v key; do
    [[ -n "$v" && "$v" != "$key" ]] || continue
    if [[ "${OWNERS["$v"]}" -eq 1 ]]; then ALIASES+=("$v"$'\t'"$key")
    else
      warn "value '${v}' -> '${key}' REFUSED: more than one entry has it as key, display or alias. Its runs, roots and alerts that no path placed stay."
    fi
  done <<<"$values"
  mapfile -t AMBIGUOUS < <(for v in "${!OWNERS[@]}"; do [[ "${OWNERS["$v"]}" -eq 1 ]] || printf '%s\n' "$v"; done | sort)
  [[ ${#AMBIGUOUS[@]} -eq 0 ]] || warn "value(s) shared by multiple entries and NOT re-keyable by value: ${AMBIGUOUS[*]}"
fi

select_moves
for i in "${!PATHS[@]}"; do
  shown="${PATHS[i]}"; [[ "$shown" != *[[:cntrl:]]* ]] || shown="${shown@Q}"
  printf '\n-- path %s  ->  %s\n' "$shown" "${IDS[i]}"
  print_counts "$i"
  printf '   from keys     : %s\n' "${FROM["$i"]:-none}"
  printf '%s' "${LEFT["$i"]:-}"
done
if [[ "$MODE" == "plan" ]]; then
  printf '\n-- by display or alias, for rows that no path placed\n'
  print_counts alias
fi
for t in derive_intents:0013:$HAS_INTENTS observation_usage:0019:$HAS_USAGE project_roots:0010:$HAS_IDENTITY; do
  [[ "${t##*:}" -eq 1 ]] || printf '   %s : no such table (store older than schema %s), skipped\n' "${t%%:*}" "$(cut -d: -f2 <<<"$t")"
done
printf '\nrows to move or drop: %s\n' "$TOTAL"

# ---- SQL preview / apply --------------------------------------------------

printf '\n----------------------------------------------------------------------\n'
printf 'SQL that WOULD run, in one transaction:\n'
printf '%s\n' '----------------------------------------------------------------------'
select_sql
write_sql

# Caveats block — always printed so the morning ruling sees it.
printf '\n----------------------------------------------------------------------\n'
printf 'CAVEATS (morning-ruling input):\n'
printf '  * content_hash embeds project (rules.go:287). Stored hashes are NOT\n'
printf '    recomputed; moved rows keep old-project hashes. FUTURE derivations\n'
printf '    under the new id hash differently and will NOT dedupe against these\n'
printf '    moved rows — re-derivation can create a second observation.\n'
printf '  * idx_observations_project_kind_content_hash is NON-UNIQUE, so a\n'
printf '    project UPDATE cannot raise a UNIQUE violation on observations.\n'
printf '  * derivation_runs idempotency index DOES include project; a merge\n'
printf '    collision aborts the apply, which then writes nothing.\n'
printf '  * FTS observations_fts.project follows via the observations_au trigger.\n'
printf '  * A session belongs where its first event under its key was attributed\n'
printf '    from. The keys "left" above only visited; --from-key <old> takes one.\n'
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
  select_sql
  write_sql
  printf 'COMMIT;\n'
} | sqlite3 -bail "$DB" || die "apply transaction failed mid-statement; -bail stopped before COMMIT, so no partial write was committed — inspect the DB before retrying"

printf '[APPLY] transaction committed. Re-checking...\n'
select_moves
printf '  rows the same command would still move: %s (expect 0; captured meanwhile otherwise: run it again)\n' "$TOTAL"
printf '[APPLY] done.\n'
exit 0
