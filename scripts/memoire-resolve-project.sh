#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (C) 2026 Michel Tomas
set -uo pipefail

# memoire-resolve-project.sh — resolve a Memoire project id from a directory
# (liaison:D238 ruling 4, liaison:D239, Fibery #569). A directory that nothing
# identifies resolves to the one `scratch` key, never to its own name: scratch
# directories, review clones and worktrees used to create one key each.
#
# Sourceable AND executable:
#   - executed:  memoire-resolve-project.sh <dir> [session-home-dir]  -> prints id
#   - executed:  memoire-resolve-project.sh --capture-enabled <dir> [session-home-dir]
#                -> prints on|off, exit 0 when capture is enabled, 1 when disabled
#   - executed:  memoire-resolve-project.sh --inject-content-enabled <dir> [session-home-dir]
#                -> prints on|off, exit 0 when content injection is enabled
#   - executed:  memoire-resolve-project.sh --verbose <dir> [session-home-dir] [origin-url]
#                -> prints id<TAB>root<TAB>source. origin-url is the remote a session
#                record kept: it speaks only for a directory that is gone.
#   - sourced:   memoire_resolve_project <dir> [session-home-dir]     -> echoes id
#   - sourced:   memoire_capture_enabled <dir> [session-home-dir]     -> 0/1
#   - sourced:   memoire_inject_content_enabled <dir> [session-home-dir] -> 0/1
#
# Resolution precedence (liaison:D239, refining liaison:D238):
#   1. MEMOIRE_PROJECT env  (hard override, unchanged from the adapters)
#   2. nearest `.memoire` FILE walking UP from the attribution dir — its
#      `project:` value wins. Presence is what counts at resolve time; being
#      committed to the repo is the usage convention (worktrees inherit it),
#      not a runtime git check — a freshly created, not-yet-committed
#      `.memoire` must take effect immediately (the ask-flow depends on it).
#   3. longest real path-prefix match over every entry's `paths` (registry,
#      demoted by liaison:D239 to history + scratch patterns). Trailing slashes
#      of a registry path do not count (`/srv/foo///` is `/srv/foo`); `/` stays
#      `/` and matches the root directory alone, never every path.
#      A `scratch: true` entry yields to step 5 for a repository checked out
#      inside it (a clone under /tmp of a registered project is that project).
#   4. longest path-prefix match over `path` in the project registry
#      ($LIAISON_PROJECTS_REGISTRY): the directory is that project's. Its key is
#      the basename of the registered path, so a subdirectory has no key of its own.
#      A clone of another registered project inside it goes to step 5.
#   5. git `origin`: the registered project with the same `remote`, resolved as
#      if the session ran in its checkout; an origin that is a local checkout is
#      resolved as that checkout; any other origin gives the repository's name,
#      one key for all its clones.
#   6. `scratch`. The directory itself is not lost: the event keeps its cwd and,
#      in the payload, the attribution directory (source `scratch`).
#
# A directory that is gone (a removed worktree read by a catch-up lane) cannot
# answer for itself. While it exists, the resolver notes what a linked worktree
# or an identified checkout belongs to, one small file each, under
# $MEMOIRE_PROJECT_DIRS; once it is gone, that note answers. Notes older than 30
# days are dropped when a new one is written, and a live directory writes its
# note again. No note, or no place to write one: the steps above apply.
#
# `.memoire` file format (small, hand-editable, YAML-shaped lines):
#   project: <key>
#   capture: false        # optional repo-level kill switch
#   inject_content: false # optional: SessionStart injects state headers only
#                         # (pull mode — the session searches on demand)
#
# Capture kill switches (liaison:D239 item 6) — memoire_capture_enabled:
#   - MEMOIRE_CAPTURE=off|0|false  (session-level, e.g. bench runs)
#   - `capture: false` in the nearest `.memoire`  (repo-level)
#   MEMOIRE_PROJECT does NOT bypass capture-off: project override and capture
#   toggle are orthogonal. Fail-open: an unreadable/garbled `.memoire` never
#   disables capture and never breaks resolution.
#
# Session-home attribution (liaison:D238): the caller may pass the session LAUNCH dir
# as arg 2; when present it is PREFERRED over the per-event cwd (arg 1) so a
# session that roams across repos still attributes to its home project. The
# per-event cwd stays stored on the event; secondary attribution is derivable
# at read time — no schema change here.
#
# Registry: $MEMOIRE_PROJECTS_REGISTRY (default ~/.agents/memoire-projects.json).
# Fail-open: a missing/invalid registry, or a missing jq, skips the steps that
# need it — resolution never errors out and never blocks a capture. jq is the
# house JSON dependency (same as the capture/inject adapters); there is no
# pure-bash JSON parser here by design.

MEMOIRE_PROJECTS_REGISTRY="${MEMOIRE_PROJECTS_REGISTRY:-$HOME/.agents/memoire-projects.json}"
LIAISON_PROJECTS_REGISTRY="${LIAISON_PROJECTS_REGISTRY:-$HOME/.agents/projects.json}"
MEMOIRE_PROJECT_DIRS="${MEMOIRE_PROJECT_DIRS:-${MEMOIRE_HOME:-$HOME/.memoire}/project-dirs}"
MRP_SCRATCH_KEY="scratch"

# Strip trailing slashes from a path (keep a lone "/").
_mrp_trim_slashes() {
  local p="$1"
  while [[ "$p" == */ && "$p" != "/" ]]; do p="${p%/}"; done
  printf '%s' "$p"
}

# The note file of a directory: its path as one file name. Sets MRP_NOTE, or
# fails for a path too long to be a name.
_mrp_note_file() {
  local n="${1//%/%25}"
  n="${n//\//%2F}"
  (( ${#n} <= 200 )) || return 1
  MRP_NOTE="$MEMOIRE_PROJECT_DIRS/$n"
}

# Note what directory $1 belongs to ($2: `dir<TAB>main checkout` or
# `key<TAB>key<TAB>root<TAB>source`). Written once per directory, best effort;
# the parent of the notes directory must exist (never creates a Memoire home).
_mrp_note_put() {
  local MRP_NOTE tmp
  _mrp_note_file "$1" || return 0
  [[ -e "$MRP_NOTE" || ! -d "${MEMOIRE_PROJECT_DIRS%/*}" ]] && return 0
  {
    { [[ -d "$MEMOIRE_PROJECT_DIRS" ]] || mkdir -m 700 "$MEMOIRE_PROJECT_DIRS"; } \
      && tmp="$(mktemp "$MEMOIRE_PROJECT_DIRS/.note.XXXXXX")" \
      && printf '%s\n' "$2" > "$tmp" && mv -f "$tmp" "$MRP_NOTE" \
      && find "$MEMOIRE_PROJECT_DIRS" -maxdepth 1 -type f -name '%2F*' -mtime +30 -delete
  } 2>/dev/null || true
}

# The note of the nearest ancestor of $1 (itself included) that is gone and has
# one. Stops at the first directory that exists: that one answers for itself.
# Sets MRP_NOTE_DIR and MRP_NOTE_TEXT.
_mrp_note_get() {
  local d="$1" MRP_NOTE
  MRP_NOTE_DIR="" MRP_NOTE_TEXT=""
  while [[ "$d" == /?* && ! -d "$d" ]]; do
    if _mrp_note_file "$d" && [[ -r "$MRP_NOTE" ]]; then
      IFS= read -r MRP_NOTE_TEXT < "$MRP_NOTE" || true
      MRP_NOTE_DIR="$d"
      [[ -n "$MRP_NOTE_TEXT" ]]
      return
    fi
    d="${d%/*}"
  done
  return 1
}

# Linked-worktree canonicalization (memoire:D164, operator ruling (a),
# 2026-07-22): a session in a git worktree attributes AS IF it ran in the
# main checkout — the worktree-toplevel prefix is rewritten to the main
# toplevel before resolution, so key and root fold into the parent project
# and no identity conflict is raised. MEMOIRE_PROJECT stays the escape
# hatch for a worktree that wants its own identity (step 1 precedes any
# dir logic). Fail-open: missing git, non-repo dirs, bare/odd layouts, or
# a dir outside the reported toplevel all keep the dir unchanged.
_mrp_canonical_dir() {
  local dir="$1" MRP_NOTE_DIR MRP_NOTE_TEXT
  if [[ ! -d "$dir" ]]; then
    # A worktree that is gone: the main checkout it was noted under.
    if _mrp_note_get "$dir" && [[ "$MRP_NOTE_TEXT" == dir$'\t'/* ]]; then
      printf '%s' "${MRP_NOTE_TEXT#*$'\t'}${dir#"$MRP_NOTE_DIR"}"
    else
      printf '%s' "$dir"
    fi
    return 0
  fi
  command -v git >/dev/null 2>&1 || { printf '%s' "$dir"; return 0; }
  local lines gitdir common wt_top
  lines="$(env -u GIT_DIR -u GIT_WORK_TREE -u GIT_COMMON_DIR \
    git -C "$dir" rev-parse --path-format=absolute \
      --git-dir --git-common-dir --show-toplevel 2>/dev/null)" \
    || { printf '%s' "$dir"; return 0; }
  { read -r gitdir; read -r common; read -r wt_top; } <<<"$lines"
  # A linked worktree is the ONLY shape rewritten: its --git-dir differs
  # from --git-common-dir and the common dir is a main checkout's .git.
  # Main checkouts (gitdir == common) and submodules (common == gitdir,
  # under .git/modules/) fall through untouched.
  if [[ -z "$gitdir" || -z "$common" || -z "$wt_top" \
        || "$gitdir" == "$common" || "$common" != */.git ]]; then
    printf '%s' "$dir"
    return 0
  fi
  # Compare the caller's dir PHYSICALLY: git reports canonical absolute
  # paths, while the caller may spell the same dir relative, through a
  # symlink, or with ./.. components (round-1 MED-1 — a string-prefix
  # miss would silently keep the worktree identity the policy folds).
  local phys
  phys="$(unset CDPATH; cd -- "$dir" 2>/dev/null && pwd -P)" || phys=""
  if [[ -z "$phys" ]]; then
    printf '%s' "$dir"
    return 0
  fi
  local main="${common%/.git}"
  _mrp_note_put "$wt_top" "dir"$'\t'"$main"
  if [[ "$phys" == "$wt_top" ]]; then
    printf '%s' "$main"
  elif [[ "$phys" == "$wt_top"/* ]]; then
    printf '%s' "$main${phys#"$wt_top"}"
  else
    printf '%s' "$dir"
  fi
}

# Attribution dir shared by resolution and the capture gate: session launch
# dir when provided, else the per-event cwd, else $PWD (liaison:D238 session-home
# attribution — a session that roams across repos keeps its home project).
# Worktree dirs canonicalize to their main checkout (policy (a) above).
_mrp_attribution_dir() {
  local dir="${2:-}"
  [[ -n "$dir" ]] || dir="${1:-}"
  [[ -n "$dir" ]] || dir="$PWD"
  _mrp_canonical_dir "$(_mrp_trim_slashes "$dir")"
}

# Nearest `.memoire` FILE walking up from $1 to /. Prints its path, or
# nothing. -f guards against directories named .memoire (notably the
# service home ~/.memoire, which is a directory and must never match).
_mrp_find_memoire_file() {
  local d="$1"
  [[ "$d" == /* ]] || return 0
  while :; do
    if [[ -f "$d/.memoire" ]]; then
      printf '%s' "$d/.memoire"
      return 0
    fi
    [[ "$d" == "/" ]] && return 0
    local parent="${d%/*}"
    [[ -n "$parent" ]] || parent="/"
    d="$parent"
  done
}

# First `<key>:` line's trimmed value from a .memoire file; empty on any
# problem (fail-open).
_mrp_memoire_get() {
  local file="$1" key="$2" line
  [[ -r "$file" ]] || return 0
  line="$(grep -m1 -E "^[[:space:]]*${key}[[:space:]]*:" "$file" 2>/dev/null)" || return 0
  line="${line#*:}"
  line="${line#"${line%%[![:space:]]*}"}"
  line="${line%"${line##*[![:space:]]}"}"
  printf '%s' "$line"
}

# Capture gate (liaison:D239 kill switches). 0 = capture enabled, 1 = disabled.
memoire_capture_enabled() {
  case "${MEMOIRE_CAPTURE:-}" in
    off|0|false) return 1 ;;
  esac
  local dir memoire_file
  dir="$(_mrp_attribution_dir "${1:-}" "${2:-}")"
  memoire_file="$(_mrp_find_memoire_file "$dir")"
  if [[ -n "$memoire_file" ]]; then
    [[ "$(_mrp_memoire_get "$memoire_file" capture)" == "false" ]] && return 1
  fi
  return 0
}

# Content-injection gate (pull-based retrieval v0). 0 = content injection
# enabled (default), 1 = disabled: the SessionStart inject emits state
# headers only and the session searches once the work subject is clear.
# Switches mirror the capture gate:
#   - MEMOIRE_INJECT_CONTENT=off|0|false  (session-level)
#   - `inject_content: false` in the nearest `.memoire`  (repo-level)
# Fail-open toward current behavior: an unreadable/garbled `.memoire`
# never disables injection.
memoire_inject_content_enabled() {
  case "${MEMOIRE_INJECT_CONTENT:-}" in
    off|0|false) return 1 ;;
  esac
  local dir memoire_file
  dir="$(_mrp_attribution_dir "${1:-}" "${2:-}")"
  memoire_file="$(_mrp_find_memoire_file "$dir")"
  if [[ -n "$memoire_file" ]]; then
    [[ "$(_mrp_memoire_get "$memoire_file" inject_content)" == "false" ]] && return 1
  fi
  return 0
}

# What the project registry says of a directory, as three lines: the longest
# registered path that holds $1, the path of the project whose `remote` is $2,
# and the repository name $2 ends with. Remotes compare as host/path: scheme,
# user, port and `.git` do not count. A line is empty when there is no answer.
_mrp_registered() {
  local registry="$LIAISON_PROJECTS_REGISTRY"
  jq -e '.projects | type == "object"' "$registry" >/dev/null 2>&1 || registry=/dev/null
  jq -rn --arg d "$1" --arg origin "$2" --arg home "$HOME" '
    def trim_slashes: if endswith("/") and . != "/" then .[:-1] | trim_slashes else . end;
    def remote:
      trim_slashes | rtrimstr(".git")
      | if test("^[A-Za-z][A-Za-z0-9+.-]*://")
        then capture("^[^:]+://([^@/]*@)?(?<h>[^/:]+)(:[0-9]*)?/+(?<p>.+)$")
        else capture("^([^@/:]*@)?(?<h>[^/:]+):/*(?<p>.+)$") end
      | (.h | ascii_downcase) + "/" + .p;
    ([inputs] | .[0].projects // {} | [ to_entries[].value | objects
      | select(.path | type == "string")
      | {path: (.path | if startswith("~/") then $home + .[1:] else . end | trim_slashes),
         remote: ([.remote | strings | remote] | first)} ]) as $all
    | ([$origin | remote] | first) as $o
    | ([$all[].path | . as $p | select($d == $p or ($d | startswith($p + "/")))]
       | max_by(length)) // "",
      ([$all[] | select($o != null and .remote == $o) | .path] | min_by(length)) // "",
      (if $o != null then $o elif ($origin | startswith("/")) then $origin | trim_slashes | rtrimstr(".git") else "" end
       | split("/") | last // "")
  ' "$registry" 2>/dev/null
}

# Core resolution: sets MRP_KEY, MRP_ROOT, MRP_SOURCE.
#   MRP_SOURCE: env | memoire-file | registry | basename | origin | scratch
#     basename: the name of a registered directory, or of a checkout known by it
#   MRP_ROOT:   the dir the key is anchored at — the .memoire file's dir, the
#               matched registry prefix, the registered or main checkout, the
#               attribution dir for scratch, or "" for env (an override has no
#               root) and for a clone under another name than its repository's.
#               Conflict detection (liaison:D239 item 4, mechanic ratified
#               2026-07-18: adapters pass the resolved root) keys on it
#               server-side; it ignores the source `scratch`.
_mrp_resolve_core() {
  MRP_KEY="" MRP_ROOT="" MRP_SOURCE=""

  # 1. Hard env override — matches every capture/inject adapter.
  if [[ -n "${MEMOIRE_PROJECT:-}" ]]; then
    MRP_KEY="$MEMOIRE_PROJECT" MRP_SOURCE="env"
    return 0
  fi
  _mrp_resolve_dir "$(_mrp_attribution_dir "${1:-}" "${2:-}")" "${3:-}" 0
}

# Steps 2-6 for one canonical directory: dir, origin hint, recursion depth.
_mrp_resolve_dir() {
  local dir="$1" hint="$2" depth="$3"
  local MRP_NOTE_DIR MRP_NOTE_TEXT

  # A checkout that is gone, noted while it existed.
  if [[ ! -d "$dir" ]] && _mrp_note_get "$dir" && [[ "$MRP_NOTE_TEXT" == key$'\t'?* ]]; then
    IFS=$'\t' read -r _ MRP_KEY MRP_ROOT MRP_SOURCE <<<"$MRP_NOTE_TEXT"
    return 0
  fi

  # 2. Nearest `.memoire` file wins (liaison:D239). Empty/absent project: line falls
  # through — fail-open, never an error.
  local memoire_file mproj
  memoire_file="$(_mrp_find_memoire_file "$dir")"
  if [[ -n "$memoire_file" ]]; then
    mproj="$(_mrp_memoire_get "$memoire_file" project)"
    if [[ -n "$mproj" ]]; then
      MRP_KEY="$mproj" MRP_ROOT="${memoire_file%/.memoire}" MRP_SOURCE="memoire-file"
      _mrp_note_put "$MRP_ROOT" "key"$'\t'"$MRP_KEY"$'\t'"$MRP_ROOT"$'\t'"$MRP_SOURCE"
      return 0
    fi
  fi

  # 3. Registry longest-prefix match (fail-open on any problem).
  local have_jq=0 scratch_key="" scratch_root=""
  command -v jq >/dev/null 2>&1 && have_jq=1
  if (( have_jq )) \
     && [[ -f "$MEMOIRE_PROJECTS_REGISTRY" ]] \
     && jq -e '.projects | type == "object"' "$MEMOIRE_PROJECTS_REGISTRY" >/dev/null 2>&1
  then
    local hit
    hit="$(jq -r --arg d "$dir" '
      # The registry side of _mrp_trim_slashes: $dir has no trailing slash, so a
      # path that kept one would match nothing.
      def trim_slashes: if endswith("/") and . != "/" then .[:-1] | trim_slashes else . end;
      [ .projects | to_entries[] as $e
        | ($e.value.paths // [])[] | strings as $written
        | ($written | trim_slashes) as $p
        # real path-prefix: exact dir, or a component-boundary descendant.
        # "/home/a/b" matches "/home/a/b" and "/home/a/b/c", never "/home/a/bc".
        | select($d == $p or ($d | startswith($p + "/")))
        | {id: $e.key, p: $p, plen: ($p | length), exact: ($p == $written), scratch: ($e.value.scratch == true)} ]
      # Two entries for one directory: the one written without a slash wins.
      | if length > 0 then (max_by([.plen, .exact]) | "\(.id)\t\(.p)\t\(.scratch)") else empty end
    ' "$MEMOIRE_PROJECTS_REGISTRY" 2>/dev/null)" || hit=""
    if [[ -n "$hit" ]]; then
      local id root scratch
      IFS=$'\t' read -r id root scratch <<<"$hit"
      if [[ "$scratch" != "true" ]]; then
        MRP_KEY="$id" MRP_ROOT="$root" MRP_SOURCE="registry"
        return 0
      fi
      scratch_key="$id" scratch_root="$root"
    fi
  fi

  # What git knows: the checkout's top directory and its origin. A directory that
  # is gone has only the origin its session record kept.
  local top="" origin=""
  if [[ ! -d "$dir" ]]; then
    origin="$hint"
  elif command -v git >/dev/null 2>&1; then
    top="$(env -u GIT_DIR -u GIT_WORK_TREE -u GIT_COMMON_DIR git -C "$dir" rev-parse --show-toplevel 2>/dev/null)" || top=""
    if [[ -n "$top" ]]; then
      origin="$(env -u GIT_DIR -u GIT_WORK_TREE -u GIT_COMMON_DIR git -C "$dir" config --get remote.origin.url 2>/dev/null)" || origin=""
    fi
  fi
  # A repository that holds the scratch directory says nothing of what is in it.
  if [[ -n "$scratch_key" && -n "$top" && "$top" != "$scratch_root"/* ]]; then
    origin=""
  fi

  # 5a. A clone of a local checkout is that checkout, also when it is gone and
  # was noted. Only a bare repository is an origin with a name of its own.
  origin="${origin#file://}"
  [[ -z "$top" || -z "$origin" || "$origin" == /* || "$origin" == *:* ]] || origin="$top/$origin"
  if [[ "$origin" == /* && ! ( -f "$origin/HEAD" && -d "$origin/objects" ) ]]; then
    local MRP_FROM
    MRP_FROM="$(_mrp_canonical_dir "$(_mrp_trim_slashes "$origin")")"
    MRP_KEY="" MRP_SOURCE="scratch"
    (( depth >= 4 )) || _mrp_resolve_dir "$MRP_FROM" "" "$((depth + 1))"
    if [[ "$MRP_SOURCE" != "scratch" ]]; then
      [[ -z "$top" ]] || _mrp_note_put "$top" "key"$'\t'"$MRP_KEY"$'\t'"$MRP_ROOT"$'\t'"$MRP_SOURCE"
      return 0
    fi
    origin=""
  fi

  local by_path="" by_origin="" name=""
  if (( have_jq )); then
    { read -r by_path; read -r by_origin; read -r name; } <<<"$(_mrp_registered "$dir" "$origin")"
  fi
  [[ -z "$scratch_key" ]] || by_path="" name=""

  # 5b. The origin of a registered project, unless the directory is that of a
  # registered project itself (a repository checked out inside one is its own).
  if [[ -n "$by_origin" && "$by_origin" != "$by_path" ]] && (( depth < 4 )) \
     && [[ -z "$by_path" || -z "$top" || "$top" == "$by_path"/* ]]; then
    _mrp_resolve_dir "$by_origin" "" 4
    [[ -z "$top" ]] || _mrp_note_put "$top" "key"$'\t'"$MRP_KEY"$'\t'"$MRP_ROOT"$'\t'"$MRP_SOURCE"
    return 0
  fi

  # 4. A registered directory: its key is its name.
  if [[ -n "$by_path" ]]; then
    MRP_KEY="${by_path##*/}" MRP_ROOT="$by_path" MRP_SOURCE="basename"
    return 0
  fi

  # 5c. Any other origin: the repository's name.
  if [[ -n "$name" ]]; then
    MRP_KEY="$name" MRP_SOURCE="origin"
    [[ "${top##*/}" != "$name" ]] || MRP_ROOT="$top"
    [[ -z "$top" ]] || _mrp_note_put "$top" "key"$'\t'"$MRP_KEY"
    return 0
  fi

  # 6. Nothing identifies this directory.
  if [[ -n "$scratch_key" ]]; then
    MRP_KEY="$scratch_key" MRP_ROOT="$scratch_root" MRP_SOURCE="registry"
  else
    MRP_KEY="$MRP_SCRATCH_KEY" MRP_ROOT="$dir" MRP_SOURCE="scratch"
  fi
  return 0
}

memoire_resolve_project() {
  _mrp_resolve_core "$@"
  printf '%s\n' "$MRP_KEY"
  return 0
}

# Verbose form for capture adapters: `key<TAB>root<TAB>source` on one line.
# The adapters forward root+source in the event payload; the server's ingest
# chokepoint uses them for identity-conflict detection (liaison:D239 item 4).
memoire_resolve_project_verbose() {
  _mrp_resolve_core "$@"
  # No root, no source: a reader that splits on tabs would take one for the other.
  [[ -n "$MRP_ROOT" || "$MRP_SOURCE" == "env" ]] || MRP_SOURCE=""
  printf '%s\t%s\t%s\n' "$MRP_KEY" "$MRP_ROOT" "$MRP_SOURCE"
  return 0
}

# Executed (not sourced): resolve from argv and print, or gate capture with
# --capture-enabled. Guard is set -u safe and only fires under bash-run
# execution; when sourced (BASH_SOURCE != $0, or unset under a non-bash
# shell) it stays quiet and just exports the functions.
if [[ "${BASH_SOURCE[0]:-}" == "${0}" ]]; then
  if [[ "${1:-}" == "--capture-enabled" ]]; then
    if memoire_capture_enabled "${2:-}" "${3:-}"; then
      echo on
      exit 0
    fi
    echo off
    exit 1
  fi
  if [[ "${1:-}" == "--inject-content-enabled" ]]; then
    if memoire_inject_content_enabled "${2:-}" "${3:-}"; then
      echo on
      exit 0
    fi
    echo off
    exit 1
  fi
  if [[ "${1:-}" == "--verbose" ]]; then
    memoire_resolve_project_verbose "${2:-}" "${3:-}" "${4:-}"
    exit 0
  fi
  memoire_resolve_project "${1:-}" "${2:-}"
fi
