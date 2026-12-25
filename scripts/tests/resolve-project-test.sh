#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (C) 2026 Michel Tomas
set -euo pipefail

# resolve-project-test.sh — regression test for memoire-resolve-project.sh
# (liaison:D238 registry slice + liaison:D239 `.memoire` v2 slice). Pure and offline: builds
# fixture registry, repos, and `.memoire` files under a tmp dir and exercises
# the resolver over collision families, walk-up precedence, kill switches,
# and fail-open paths. Never reads the live registry or DB.
#
# Hermeticity: every queried path lives under $TMP so the `.memoire` walk-up
# only ever sees fixture files (v1 used real-looking /home paths; the v2
# walk-up made that filesystem-sensitive).

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
SCRIPT="$ROOT/scripts/memoire-resolve-project.sh"

command -v jq >/dev/null || { echo "SKIP: jq not available"; exit 0; }

fail() { echo "FAIL: $1" >&2; exit 1; }

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

# The fixtures' Git config is the test's own. A host that signs commits asks for
# a key at each fixture commit, and its hooks or URL rewrites change what the
# resolver reads.
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1

# The walk-up climbs to /; a stray .memoire FILE above $TMP would poison
# expectations. Fail loudly rather than mysteriously.
d="$TMP"
while [[ "$d" != "/" ]]; do
  d="$(dirname "$d")"
  [[ -f "$d/.memoire" ]] && fail "pre-check: real .memoire file at $d/.memoire poisons this test env"
done

DEV="$TMP/dev"
REG="$TMP/registry.json"

cat > "$REG" <<JSON
{
  "schema": "liaison-memoire-projects/1",
  "projects": {
    "personal-infra":  { "display": "infra", "paths": ["$DEV/personal/infra"] },
    "otherorg-infra": { "display": "infra", "paths": ["$DEV/otherorg/infra"] },
    "vps9-apps":     { "display": "apps",  "paths": ["$DEV/personal/infra/servers/vps9/apps"] },
    "vps9":          { "display": "vps9","paths": ["$DEV/personal/infra/servers/vps9"] },
    "cctime":          { "display": "cctime","paths": ["$DEV/personal/cctime", "$TMP/tools/cctime"] },
    "scratch-workspace": { "display": "workspace", "paths": ["$DEV/agentrh/results/workspace"], "scratch": true }
  }
}
JSON

mkdir -p "$DEV/personal/infra/servers/vps9/apps" \
         "$DEV/personal/infra/servers/vps9/monitoring" \
         "$DEV/otherorg/infra" "$DEV/personal/infrastructure" \
         "$DEV/personal/cctime" "$TMP/tools/cctime" \
         "$DEV/agentrh/results/workspace/sub" "$DEV/personal/someproj"

export MEMOIRE_PROJECTS_REGISTRY="$REG"
# The project registry and the notes on directories: fixtures, never the live ones.
export LIAISON_PROJECTS_REGISTRY="$TMP/none.json"
export MEMOIRE_PROJECT_DIRS="$TMP/home/project-dirs"
mkdir -p "$TMP/home"
unset MEMOIRE_PROJECT MEMOIRE_CAPTURE 2>/dev/null || true

expect() {
  local got want desc
  desc="$1"; want="$2"; shift 2
  got="$("$SCRIPT" "$@")"
  [[ "$got" == "$want" ]] || fail "$desc: expected '$want', got '$got'"
  echo "ok: $desc -> $got"
}

## ---- liaison:D238 registry behavior (rebased under $TMP, semantics unchanged) ----

expect "personal infra"        personal-infra  "$DEV/personal/infra"
expect "otherorg infra"       otherorg-infra "$DEV/otherorg/infra"
expect "vps9 apps (nested)"  vps9-apps     "$DEV/personal/infra/servers/vps9/apps"
expect "vps9 host"           vps9          "$DEV/personal/infra/servers/vps9"
expect "vps9 descendant"     vps9          "$DEV/personal/infra/servers/vps9/monitoring"
expect "no false prefix"       scratch  "$DEV/personal/infrastructure"
expect "cctime dev home"       cctime          "$DEV/personal/cctime"
expect "cctime tool home"      cctime          "$TMP/tools/cctime"
expect "trailing slash"        personal-infra  "$DEV/personal/infra/"
expect "session-home preferred" otherorg-infra "$DEV/personal/infra" "$DEV/otherorg/infra"
expect "empty arg2 -> arg1"     personal-infra  "$DEV/personal/infra" ""

GOT="$(MEMOIRE_PROJECT=forced "$SCRIPT" "$DEV/personal/infra")"
[[ "$GOT" == "forced" ]] || fail "env override: got '$GOT'"
echo "ok: env override -> $GOT"

expect "a directory nothing identifies" scratch "$DEV/personal/someproj"
GOT="$("$SCRIPT" --verbose "$DEV/personal/someproj")"
[[ "$GOT" == "scratch"$'\t'"$DEV/personal/someproj"$'\t'"scratch" ]] \
  || fail "the unidentified directory must stay in the output: got '$GOT'"
expect "scratch entry resolves to id" scratch-workspace "$DEV/agentrh/results/workspace"
expect "scratch descendant resolves to id" scratch-workspace "$DEV/agentrh/results/workspace/sub"

GOT="$(MEMOIRE_PROJECTS_REGISTRY=/no/such/file.json "$SCRIPT" "$DEV/personal/infra")"
[[ "$GOT" == "scratch" ]] || fail "missing registry fail-open: got '$GOT'"
echo "ok: missing registry -> $GOT"

echo 'not json{' > "$TMP/bad.json"
GOT="$(MEMOIRE_PROJECTS_REGISTRY="$TMP/bad.json" "$SCRIPT" "$DEV/otherorg/infra")"
[[ "$GOT" == "scratch" ]] || fail "invalid registry fail-open: got '$GOT'"
echo "ok: invalid registry -> $GOT"

echo '{"projects":[]}' > "$TMP/wrongshape.json"
GOT="$(MEMOIRE_PROJECTS_REGISTRY="$TMP/wrongshape.json" "$SCRIPT" "$DEV/otherorg/infra")"
[[ "$GOT" == "scratch" ]] || fail "wrong-shape fail-open: got '$GOT'"
echo "ok: wrong-shape registry -> $GOT"

GOT="$(bash -c 'source "$1"; memoire_resolve_project "$2"' _ "$SCRIPT" "$DEV/personal/cctime")"
[[ "$GOT" == "cctime" ]] || fail "sourceable: got '$GOT'"
echo "ok: sourceable -> $GOT"

## ---- trailing slashes in registry paths (Fibery #3669) ----
# Fixture paths that exist nowhere: the resolver compares text, and the walk-up
# meets no .memoire file above them.

SLASH="$TMP/slash.json"
slash_expect() { # <desc> <key> <root> <source> <dir>
  local got
  got="$(MEMOIRE_PROJECTS_REGISTRY="$SLASH" "$SCRIPT" --verbose "$5")"
  [[ "$got" == "$2"$'\t'"$3"$'\t'"$4" ]] || fail "$1: expected '$2 $3 $4' for $5, got '$got'"
  echo "ok: $1 -> $got"
}
for form in /srv/foo /srv/foo/ /srv/foo// /srv/foo///; do
  printf '{"projects":{"foo-key":{"paths":["%s"]}}}\n' "$form" > "$SLASH"
  # The root is the trimmed path: the server compares (project, root) pairs.
  slash_expect "registry $form, the directory"      foo-key /srv/foo registry /srv/foo
  slash_expect "registry $form, a slash in the cwd" foo-key /srv/foo registry /srv/foo/
  slash_expect "registry $form, a descendant"       foo-key /srv/foo registry /srv/foo/deep/er
  slash_expect "registry $form, a sibling"          scratch /srv/foobar scratch /srv/foobar
  slash_expect "registry $form, under a sibling"    scratch /srv/foobar/x scratch /srv/foobar/x
  slash_expect "registry $form, the parent"         scratch /srv scratch /srv
done

# The root stays the root: it matches itself and is not a catch-all.
for form in / // ///; do
  printf '{"projects":{"root-key":{"paths":["%s"]}}}\n' "$form" > "$SLASH"
  slash_expect "registry $form, the root"          root-key / registry /
  slash_expect "registry $form, another directory" scratch /srv/foo scratch /srv/foo
done

# The longest path wins by its trimmed length, not by the slashes it carries.
echo '{"projects":{"nested":{"paths":["/srv/foo/bar"]},"broad":{"paths":["/srv/foo////////////"]}}}' > "$SLASH"
slash_expect "nested entry beats a longer spelling of the broad one" nested /srv/foo/bar registry /srv/foo/bar/x
slash_expect "broad entry keeps the rest"                            broad  /srv/foo registry /srv/foo/baz

# Two entries for one directory: the one that matched before still does.
for order in '"plain":{"paths":["/srv/foo"]},"slashed":{"paths":["/srv/foo/"]}' '"slashed":{"paths":["/srv/foo/"]},"plain":{"paths":["/srv/foo"]}'; do
  echo "{\"projects\":{$order}}" > "$SLASH"
  slash_expect "duplicate directory, ${order%%:*} first" plain /srv/foo registry /srv/foo/x
done

# A path that is not a string is skipped: the other entries still resolve.
echo '{"projects":{"odd":{"paths":[null,7]},"foo-key":{"paths":["/srv/foo/"]}}}' > "$SLASH"
slash_expect "non-string path skipped"          foo-key /srv/foo registry /srv/foo
slash_expect "non-string path is no catch-all"  scratch /srv/other scratch /srv/other

# A symlink is not followed on either side: the text as given decides.
mkdir -p "$TMP/real/proj"; ln -s "$TMP/real/proj" "$TMP/link"
printf '{"projects":{"link-key":{"paths":["%s/link/"]}}}\n' "$TMP" > "$SLASH"
slash_expect "symlink spelled as in the registry" link-key "$TMP/link" registry "$TMP/link/"
slash_expect "target of the symlink"              scratch "$TMP/real/proj" scratch "$TMP/real/proj"

## ---- liaison:D239 `.memoire` walk-up ----

# Repo with a .memoire whose key differs from both registry and basename.
MREPO="$DEV/personal/infra"                 # registry says personal-infra
printf 'project: dotfile-wins\n' > "$MREPO/.memoire"
expect ".memoire beats registry"      dotfile-wins "$MREPO"
expect ".memoire from nested subdir"  dotfile-wins "$MREPO/servers/vps9/monitoring"

# Wait — nested subdir under a DEEPER registry entry: .memoire still wins
# (walk-up precedence is absolute over registry, per liaison:D239 precedence order).
expect ".memoire beats deeper registry entry" dotfile-wins "$MREPO/servers/vps9/apps"

# Env override still beats .memoire.
GOT="$(MEMOIRE_PROJECT=forced "$SCRIPT" "$MREPO")"
[[ "$GOT" == "forced" ]] || fail "env beats .memoire: got '$GOT'"
echo "ok: env beats .memoire -> $GOT"

# Session-home attribution: walk-up runs from the home dir (arg2), not the
# roaming event cwd (arg1).
expect ".memoire via session-home" dotfile-wins "$DEV/otherorg/infra" "$MREPO"

# Whitespace-tolerant parsing.
printf '  project:   spaced-key  \n' > "$DEV/personal/someproj/.memoire"
expect ".memoire whitespace tolerated" spaced-key "$DEV/personal/someproj"

# .memoire without a project: line falls through (registry, then the later steps).
printf 'capture: false\n' > "$DEV/otherorg/infra/.memoire"
expect ".memoire without project: falls through to registry" otherorg-infra "$DEV/otherorg/infra"

# Garbled .memoire falls through, never errors.
printf '\x00\x01garbage' > "$DEV/personal/cctime/.memoire"
expect "garbled .memoire falls through" cctime "$DEV/personal/cctime"
rm -f "$DEV/personal/cctime/.memoire"

# A DIRECTORY named .memoire (like the live service home ~/.memoire) must
# not match the walk-up.
mkdir -p "$DEV/agentrh/results/workspace/.memoire"
expect "dir named .memoire ignored" scratch-workspace "$DEV/agentrh/results/workspace"

## ---- liaison:D239 capture kill switches ----

# Default: enabled.
GOT="$("$SCRIPT" --capture-enabled "$DEV/personal/cctime")"
[[ "$GOT" == "on" ]] || fail "capture default on: got '$GOT'"
echo "ok: capture default -> $GOT"

# Repo-level: capture: false in nearest .memoire (otherorg/infra fixture).
if "$SCRIPT" --capture-enabled "$DEV/otherorg/infra" >/dev/null; then
  fail "capture: false must gate (exit 1)"
fi
echo "ok: .memoire capture:false -> off"

# ...including from a subdir via walk-up.
mkdir -p "$DEV/otherorg/infra/deep"
if "$SCRIPT" --capture-enabled "$DEV/otherorg/infra/deep" >/dev/null; then
  fail "capture: false must gate from subdir"
fi
echo "ok: .memoire capture:false from subdir -> off"

# Session-level env, all accepted spellings.
for v in off 0 false; do
  if MEMOIRE_CAPTURE="$v" "$SCRIPT" --capture-enabled "$DEV/personal/cctime" >/dev/null; then
    fail "MEMOIRE_CAPTURE=$v must gate"
  fi
done
echo "ok: MEMOIRE_CAPTURE=off|0|false -> off"

# MEMOIRE_PROJECT does NOT bypass capture-off (orthogonal switches).
if MEMOIRE_PROJECT=forced "$SCRIPT" --capture-enabled "$DEV/otherorg/infra" >/dev/null; then
  fail "MEMOIRE_PROJECT must not bypass capture: false"
fi
echo "ok: MEMOIRE_PROJECT does not bypass capture-off"

# A .memoire with project but no capture line: enabled.
GOT="$("$SCRIPT" --capture-enabled "$MREPO")"
[[ "$GOT" == "on" ]] || fail "project-only .memoire capture on: got '$GOT'"
echo "ok: project-only .memoire -> capture on"

# Sourceable gate.
if ! bash -c 'source "$1"; memoire_capture_enabled "$2"' _ "$SCRIPT" "$DEV/personal/cctime"; then
  fail "sourceable memoire_capture_enabled must return 0 when enabled"
fi
echo "ok: sourceable capture gate"

## ---- pull-based retrieval v0: inject_content gate ----

# Default: content injection enabled.
GOT="$("$SCRIPT" --inject-content-enabled "$DEV/personal/cctime")"
[[ "$GOT" == "on" ]] || fail "inject-content default on: got '$GOT'"
echo "ok: inject-content default -> $GOT"

# Repo-level flag, including walk-up from a subdir.
PULLREPO="$DEV/personal/someproj"
printf 'project: pulled\ninject_content: false\n' > "$PULLREPO/.memoire"
mkdir -p "$PULLREPO/deep"
if "$SCRIPT" --inject-content-enabled "$PULLREPO" >/dev/null; then
  fail "inject_content: false must gate (exit 1)"
fi
if "$SCRIPT" --inject-content-enabled "$PULLREPO/deep" >/dev/null; then
  fail "inject_content: false must gate from subdir"
fi
echo "ok: .memoire inject_content:false -> off (root and subdir)"

# Session-level env, all accepted spellings.
for v in off 0 false; do
  if MEMOIRE_INJECT_CONTENT="$v" "$SCRIPT" --inject-content-enabled "$DEV/personal/cctime" >/dev/null; then
    fail "MEMOIRE_INJECT_CONTENT=$v must gate"
  fi
done
echo "ok: MEMOIRE_INJECT_CONTENT=off|0|false -> off"

# Orthogonality: inject_content does not touch capture, and capture: false
# does not touch content injection (otherorg/infra fixture has capture:
# false only).
GOT="$("$SCRIPT" --capture-enabled "$PULLREPO")"
[[ "$GOT" == "on" ]] || fail "inject_content flag must not disable capture: got '$GOT'"
GOT="$("$SCRIPT" --inject-content-enabled "$DEV/otherorg/infra")"
[[ "$GOT" == "on" ]] || fail "capture: false must not disable content injection: got '$GOT'"
echo "ok: capture and inject_content gates are orthogonal"

# MEMOIRE_PROJECT does NOT bypass the gate (same contract as capture).
if MEMOIRE_PROJECT=forced "$SCRIPT" --inject-content-enabled "$PULLREPO" >/dev/null; then
  fail "MEMOIRE_PROJECT must not bypass inject_content: false"
fi
echo "ok: MEMOIRE_PROJECT does not bypass inject-content-off"

# Sourceable gate.
if ! bash -c 'source "$1"; memoire_inject_content_enabled "$2"' _ "$SCRIPT" "$DEV/personal/cctime"; then
  fail "sourceable memoire_inject_content_enabled must return 0 when enabled"
fi
echo "ok: sourceable inject-content gate"

# Restore the fixture for downstream sections.
printf '  project:   spaced-key  \n' > "$PULLREPO/.memoire"

## ---- D164 worktree canonicalization (operator ruling (a), 2026-07-22) ----
# A session in a linked git worktree attributes as if it ran in the main
# checkout: key AND root fold into the parent project, so the server's
# (project, root) conflict detection never fires for worktrees.

if command -v git >/dev/null 2>&1; then
  WT="$TMP/wt"
  mkdir -p "$WT"
  gq() { git -C "$1" -c user.email=t@t -c user.name=t "${@:2}" >/dev/null 2>&1; }

  # Repo with a committed .memoire; worktree checkout carries it too.
  MAIN="$WT/mainproj"
  mkdir -p "$MAIN"
  gq "$MAIN" init
  printf 'project: wt-main-key\n' > "$MAIN/.memoire"
  gq "$MAIN" add .memoire
  gq "$MAIN" commit -m fixture
  gq "$MAIN" worktree add "$WT/mainproj-topic" -b topic
  mkdir -p "$WT/mainproj-topic/services/x"

  expect "worktree inherits .memoire key" wt-main-key "$WT/mainproj-topic"
  GOT="$("$SCRIPT" --verbose "$WT/mainproj-topic")"
  [[ "$GOT" == "$(printf 'wt-main-key\t%s\tmemoire-file' "$MAIN")" ]] \
    || fail "worktree root must be the MAIN checkout: got '$GOT'"
  echo "ok: worktree root canonicalizes to main -> $GOT"
  expect "worktree subdir inherits key" wt-main-key "$WT/mainproj-topic/services/x"
  expect "worktree as session-home canonicalizes" wt-main-key "$TMP" "$WT/mainproj-topic"

  # Plain repo (no .memoire, no registry entry, no origin): nothing identifies
  # it. Its worktree resolves the same way, with the main checkout as the root.
  PLAIN="$WT/plainproj"
  mkdir -p "$PLAIN"
  gq "$PLAIN" init
  touch "$PLAIN/f"
  gq "$PLAIN" add f
  gq "$PLAIN" commit -m fixture
  gq "$PLAIN" worktree add "$WT/plainproj-drift" -b drift
  expect "plain worktree -> scratch" scratch "$WT/plainproj-drift"
  GOT="$("$SCRIPT" --verbose "$WT/plainproj-drift")"
  [[ "$GOT" == "$(printf 'scratch\t%s\tscratch' "$PLAIN")" ]] \
    || fail "plain worktree verbose: got '$GOT'"
  echo "ok: plain worktree verbose -> $GOT"

  # Round-1 MED-1: the caller's spelling must not defeat canonicalization —
  # git reports canonical absolute paths; relative, symlinked, and
  # dot-component spellings of the same worktree dir must still fold, with
  # the ROOT pinned to main (the server conflicts key on root).
  GOT="$(cd "$WT" && "$SCRIPT" --verbose ./mainproj-topic)"
  [[ "$GOT" == "$(printf 'wt-main-key\t%s\tmemoire-file' "$MAIN")" ]] \
    || fail "relative worktree path must canonicalize: got '$GOT'"
  echo "ok: relative worktree path -> $GOT"
  ln -s "$WT/mainproj-topic" "$WT/topic-alias"
  GOT="$("$SCRIPT" --verbose "$WT/topic-alias")"
  [[ "$GOT" == "$(printf 'wt-main-key\t%s\tmemoire-file' "$MAIN")" ]] \
    || fail "symlinked worktree path must canonicalize: got '$GOT'"
  echo "ok: symlinked worktree path -> $GOT"
  GOT="$("$SCRIPT" --verbose "$WT/mainproj-topic/services/../services/x")"
  [[ "$GOT" == "$(printf 'wt-main-key\t%s\tmemoire-file' "$MAIN")" ]] \
    || fail "dot-component worktree path must canonicalize: got '$GOT'"
  echo "ok: dot-component worktree path -> $GOT"

  # Main checkout itself is untouched by canonicalization.
  expect "main checkout unchanged" wt-main-key "$MAIN"

  # Env override still beats worktree inheritance (the (a) escape hatch).
  GOT="$(MEMOIRE_PROJECT=forced "$SCRIPT" "$WT/mainproj-topic")"
  [[ "$GOT" == "forced" ]] || fail "env beats worktree inheritance: got '$GOT'"
  echo "ok: env override from worktree -> $GOT"

  # capture: false committed in main gates worktree sessions too.
  CAPOFF="$WT/capoff"
  mkdir -p "$CAPOFF"
  gq "$CAPOFF" init
  printf 'project: capoff\ncapture: false\n' > "$CAPOFF/.memoire"
  gq "$CAPOFF" add .memoire
  gq "$CAPOFF" commit -m fixture
  gq "$CAPOFF" worktree add "$WT/capoff-topic" -b topic
  if "$SCRIPT" --capture-enabled "$WT/capoff-topic" >/dev/null; then
    fail "capture: false must gate worktree sessions"
  fi
  echo "ok: capture:false gates worktree -> off"
  ## ---- a directory never names a project (Fibery #569) ----
  # Origin, project registry, one scratch key, and directories that are gone.

  ID="$TMP/id"; NOTES="$MEMOIRE_PROJECT_DIRS"
  mkdir -p "$ID/dev" "$ID/worktrees/widget" "$ID/tmp"
  export LIAISON_PROJECTS_REGISTRY="$ID/projects.json"
  cat > "$LIAISON_PROJECTS_REGISTRY" <<JSON
{"projects":{
  "widget":      {"path":"$ID/dev/widget","remote":"ssh://git@git.example.org:2222/acme/widget.git"},
  "keyed":       {"path":"$ID/dev/keyed","remote":"git@git.example.org:acme/keyed.git"},
  "away":        {"path":"$ID/dev/away","remote":"https://git.example.org/acme/away"},
  "workspace":   {"path":"$ID/dev/workspace"},
  "legacy":      "$ID/dev/legacy"
}}
JSON
  repo() { # dir origin
    mkdir -p "$1"; gq "$1" init; touch "$1/f"; gq "$1" add f; gq "$1" commit -m fixture
    [[ -z "${2:-}" ]] || gq "$1" remote add origin "$2"
  }
  is() { # desc key root source args...
    local got want
    want="$2"$'\t'"$3"$'\t'"$4"
    got="$("$SCRIPT" --verbose "${@:5}")"
    [[ "$got" == "$want" ]] || fail "$1: expected '$want', got '$got'"
    echo "ok: $1 -> $got"
  }
  repo "$ID/dev/widget" ssh://git@git.example.org:2222/acme/widget.git
  repo "$ID/dev/keyed" git@git.example.org:acme/keyed.git
  printf 'project: acme-keyed\n' > "$ID/dev/keyed/.memoire"
  mkdir -p "$ID/dev/widget/docs/deep" "$ID/dev/workspace/notes"

  is "a registered directory keeps its name" widget "$ID/dev/widget" basename "$ID/dev/widget"
  is "a subdirectory is its project"         widget "$ID/dev/widget" basename "$ID/dev/widget/docs/deep"
  is "a registered directory without git"    workspace "$ID/dev/workspace" basename "$ID/dev/workspace/notes"

  # A T3 worktree: named after the thread, outside the project.
  gq "$ID/dev/widget" worktree add "$ID/worktrees/widget/t3-0a1b2c3d" -b t3/topic
  mkdir -p "$ID/worktrees/widget/t3-0a1b2c3d/docs"
  is "a T3 worktree is its project"          widget "$ID/dev/widget" basename "$ID/worktrees/widget/t3-0a1b2c3d"
  is "so is a directory in it"               widget "$ID/dev/widget" basename "$ID/worktrees/widget/t3-0a1b2c3d/docs"

  # Clones made with mktemp, whatever spelling of the remote they carry.
  for url in ssh://git@git.example.org:2222/acme/widget.git git@git.example.org:acme/widget.git \
             https://user:pw@GIT.example.org/acme/widget git://git.example.org/acme/widget.git/; do
    clone="$(mktemp -d "$ID/tmp/review.XXXXXX")"; repo "$clone" "$url"
    is "clone with origin ${url%%:*}"        widget "$ID/dev/widget" basename "$clone"
  done
  clone="$(mktemp -d "$ID/tmp/review.XXXXXX")"; repo "$clone" https://git.example.org/acme/keyed.git
  is "a clone takes the key of the project's .memoire" acme-keyed "$ID/dev/keyed" memoire-file "$clone"
  clone="$(mktemp -d "$ID/tmp/review.XXXXXX")"; repo "$clone" https://git.example.org/acme/away.git
  is "a project with no checkout here"       away "$ID/dev/away" basename "$clone"
  clone="$ID/tmp/local-clone"; git clone -q "$ID/dev/widget" "$clone"
  is "a clone of a local checkout"           widget "$ID/dev/widget" basename "$clone"
  clone="$ID/tmp/wt-clone"; git clone -q "$ID/worktrees/widget/t3-0a1b2c3d" "$clone"
  is "a clone of a worktree"                 widget "$ID/dev/widget" basename "$clone"
  repo "$ID/dev/workspace/tmp/widget-review" https://git.example.org/acme/widget.git
  is "a clone inside another project"        widget "$ID/dev/widget" basename "$ID/dev/workspace/tmp/widget-review"
  repo "$ID/dev/workspace/inner" https://git.example.org/acme/inner.git
  is "an unregistered repository inside a project" workspace "$ID/dev/workspace" basename "$ID/dev/workspace/inner"

  # An origin nobody registered: the repository's name, one key for its copies.
  # A copy under another name carries no root: it would read as a conflict.
  repo "$ID/dev/gadget" https://git.example.org/acme/gadget.git
  is "an unregistered repository"            gadget "$ID/dev/gadget" origin "$ID/dev/gadget"
  repo "$ID/tmp/gadget-review-7" git@git.example.org:acme/gadget.git
  is "its clone under another name"          gadget "" "" "$ID/tmp/gadget-review-7"

  git init -q --bare "$ID/tmp/store.git"; repo "$ID/tmp/from-bare" "$ID/tmp/store.git"
  is "a clone of a bare repository"          store "" "" "$ID/tmp/from-bare"
  repo "$ID/tmp/no-path" "https://user:pw@git.example.org"
  is "an origin that names no repository"    scratch "$ID/tmp/no-path" scratch "$ID/tmp/no-path"
  repo "$ID/tmp/from-gone" "$ID/tmp/gone-checkout"
  is "a clone of a checkout that is gone"    scratch "$ID/tmp/from-gone" scratch "$ID/tmp/from-gone"

  # Nothing identifies these: one key for all, the directory kept.
  mkdir -p "$ID/scratch/2026-01-02-some-task-0a1b2c3d" "$ID/acpx/t2-review"; repo "$ID/tmp/fresh"
  is "a thread scratch directory"            scratch "$ID/scratch/2026-01-02-some-task-0a1b2c3d" scratch "$ID/scratch/2026-01-02-some-task-0a1b2c3d"
  is "an acpx scratch directory"             scratch "$ID/acpx/t2-review" scratch "$ID/acpx/t2-review"
  is "a repository with no origin"           scratch "$ID/tmp/fresh" scratch "$ID/tmp/fresh"

  # A scratch entry of the registry yields to a registered project checked out
  # inside it, and to nothing else; a repository that HOLDS it does not count.
  printf '{"projects":{"scratch-tmp":{"paths":["%s"],"scratch":true},"scratch-bench":{"paths":["%s"],"scratch":true}}}\n' \
    "$ID/tmp" "$ID/dev/widget/bench" > "$ID/scratch.json"
  mkdir -p "$ID/dev/widget/bench/run-1"
  export MEMOIRE_PROJECTS_REGISTRY="$ID/scratch.json"
  is "a registered clone in a scratch entry" widget "$ID/dev/widget" basename "$ID/tmp/local-clone"
  is "an unregistered clone stays scratch"   scratch-tmp "$ID/tmp" registry "$ID/tmp/gadget-review-7"
  is "a bare directory stays scratch"        scratch-tmp "$ID/tmp" registry "$ID/tmp"
  is "a bench inside its own repository"     scratch-bench "$ID/dev/widget/bench" registry "$ID/dev/widget/bench/run-1"
  export MEMOIRE_PROJECTS_REGISTRY="$REG"

  # Directories that are gone: what was noted while they existed answers.
  keyed_clone="$(mktemp -d "$ID/tmp/review.XXXXXX")"; repo "$keyed_clone" ""; printf 'project: carried\n' > "$keyed_clone/.memoire"
  is "a copy with its own .memoire"          carried "$keyed_clone" memoire-file "$keyed_clone"
  gone="$ID/tmp/local-clone"
  rm -rf "$ID/worktrees/widget" "$gone" "$ID/tmp/gadget-review-7" "$keyed_clone"
  is "a removed worktree"                    widget "$ID/dev/widget" basename "$ID/worktrees/widget/t3-0a1b2c3d"
  is "a directory of a removed worktree"     widget "$ID/dev/widget" basename "$ID/worktrees/widget/t3-0a1b2c3d/docs"
  is "a removed clone"                       widget "$ID/dev/widget" basename "$gone"
  is "a removed clone of no project"         gadget "" "" "$ID/tmp/gadget-review-7"
  is "a removed copy with its .memoire"      carried "$keyed_clone" memoire-file "$keyed_clone"
  is "a removed directory never seen"        scratch "$ID/worktrees/widget/t3-unseen" scratch "$ID/worktrees/widget/t3-unseen"
  is "never seen, but its record has the origin" widget "$ID/dev/widget" basename \
    "$ID/worktrees/widget/t3-unseen" "" https://git.example.org/acme/widget.git
  is "the origin of the record never overrides a directory" workspace "$ID/dev/workspace" basename \
    "$ID/dev/workspace" "" https://git.example.org/acme/widget.git
  # A note never outlives the directory's return, and never holds a credential.
  mkdir -p "$gone"
  is "a directory that came back answers for itself" scratch "$gone" scratch "$gone"
  if grep -rq 'user:pw' "$NOTES"; then fail "a note holds a credential"; fi
  [[ "$(stat -c %a "$NOTES")" == 700 ]] || fail "the notes directory must be private"
  # Old notes go when a new one is written; files that are not notes stay.
  touch -d '40 days ago' "$NOTES/%2Fold" "$NOTES/other"
  repo "$ID/tmp/newer" https://git.example.org/acme/widget.git; "$SCRIPT" "$ID/tmp/newer" >/dev/null
  [[ ! -e "$NOTES/%2Fold" && -e "$NOTES/other" ]] || fail "note expiry"
  # No Memoire home, no note, same answer while the directory exists.
  MEMOIRE_PROJECT_DIRS="$TMP/absent/project-dirs" "$SCRIPT" "$ID/tmp/newer" >/dev/null
  [[ ! -e "$TMP/absent" ]] || fail "the resolver must not create a Memoire home"
  # Without jq the registries are out of reach; the directory still names nothing.
  mkdir -p "$TMP/nojq"; for t in bash env git grep basename mktemp mkdir mv find dirname; do ln -sf "$(command -v "$t")" "$TMP/nojq/$t"; done
  GOT="$(PATH="$TMP/nojq" "$SCRIPT" "$ID/dev/workspace")"
  [[ "$GOT" == scratch ]] || fail "no jq: got '$GOT'"
  echo "ok: directories never name a project"
else
  echo "skip: git not available, worktree canonicalization cases skipped"
fi

echo "PASS: all resolve-project cases"
