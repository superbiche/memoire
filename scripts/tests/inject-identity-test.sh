#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (C) 2026 Michel Tomas
set -euo pipefail

# inject-identity-test.sh — regression test for the injector's liaison:D239 identity
# surfaces: ask-on-missing (.memoire-less git repo proposes the file with a
# convention-suggested key) and resolver-keyed attribution. Pure and offline:
# fixture repos and token under a tmp dir, MEMOIRE_ADDR points at a dead
# port so the timeline blocks fail open; only the identity block is asserted.

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
INJECT="$ROOT/scripts/memoire-inject-claude.sh"

command -v jq >/dev/null || { echo "SKIP: jq not available"; exit 0; }
command -v git >/dev/null || { echo "SKIP: git not available"; exit 0; }

fail() { echo "FAIL: $1" >&2; exit 1; }

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

# Walk-up poison pre-check (same guard as resolve-project-test).
d="$TMP"
while [[ "$d" != "/" ]]; do
  d="$(dirname "$d")"
  [[ -f "$d/.memoire" ]] && fail "pre-check: real .memoire file at $d/.memoire poisons this test env"
done

mkdir -p "$TMP/home"
printf 'test-token\n' > "$TMP/home/token"
export MEMOIRE_HOME="$TMP/home"
export MEMOIRE_INJECT=on                 # injection is opt-in; this suite tests its content
export MEMOIRE_ADDR="127.0.0.1:1"        # dead port: timeline blocks fail open
export MEMOIRE_PROJECTS_REGISTRY="$TMP/registry.json"
export MEMOIRE_KEY_PREFIXES="$TMP/dev"
echo '{"schema":"liaison-memoire-projects/1","projects":{}}' > "$TMP/registry.json"
export LIAISON_PROJECTS_REGISTRY="$TMP/none.json" MEMOIRE_PROJECT_DIRS="$TMP/none/project-dirs"
unset MEMOIRE_PROJECT MEMOIRE_CAPTURE CLAUDE_PROJECT_DIR 2>/dev/null || true

run_inject() { # cwd -> stdout
  printf '{"cwd":"%s","hook_event_name":"SessionStart","session_id":"s1"}' "$1" \
    | "$INJECT" 2>/dev/null
}

# 1. Git repo under the prefix, no .memoire: proposes the conventional key.
REPO="$TMP/dev/acme/stack"
mkdir -p "$REPO/sub"
git -C "$REPO" init -q
out="$(run_inject "$REPO")"
grep -q 'no .memoire file' <<<"$out" || fail "repo without .memoire must carry ask block, got: $out"
grep -q 'project: acme-stack' <<<"$out" || fail "suggested key must be acme-stack, got: $out"
grep -q "$REPO/.memoire" <<<"$out" || fail "proposal must name the git root .memoire path, got: $out"

# 2. From a subdir the git root (not the subdir) anchors the suggestion.
out="$(run_inject "$REPO/sub")"
grep -q 'project: acme-stack' <<<"$out" || fail "subdir must suggest the git-root key, got: $out"

# 3. Repo outside the prefixes: proposal without a conventional key.
OUT_REPO="$TMP/elsewhere/proj"
mkdir -p "$OUT_REPO"
git -C "$OUT_REPO" init -q
out="$(run_inject "$OUT_REPO")"
grep -q 'no .memoire file' <<<"$out" || fail "outside-prefix repo must still ask, got: $out"
grep -q 'an explicit `project:` key' <<<"$out" || fail "outside-prefix must not invent a key, got: $out"

# 4. Repo WITH .memoire: no ask block.
printf 'project: keyed-repo\n' > "$REPO/.memoire"
out="$(run_inject "$REPO")"
if grep -q 'no .memoire file' <<<"$out"; then
  fail "repo with .memoire must not ask, got: $out"
fi

# 5. Non-repo dir: no ask block (repos only).
PLAIN="$TMP/dev/plain"
mkdir -p "$PLAIN"
out="$(run_inject "$PLAIN")"
if grep -q 'no .memoire file' <<<"$out"; then
  fail "non-repo dir must not ask, got: $out"
fi

# 6. MEMOIRE_PROJECT env: no ask block (explicit override, nothing missing).
out="$(MEMOIRE_PROJECT=forced run_inject "$OUT_REPO")"
if grep -q 'no .memoire file' <<<"$out"; then
  fail "env override must not ask, got: $out"
fi

# 7. The `scratch` key is shared by every directory nothing identifies: a session
# in one of them gets nothing that another left there (Fibery #569). A curl on
# PATH answers for the hub and records what is asked of it.
mkdir -p "$TMP/bin"
cat > "$TMP/bin/curl" <<CURL
#!/usr/bin/env bash
printf '%s\n' "\$*" >> "$TMP/asked"
case "\$*" in *"/v1/health"*) echo '{"clock_skew_future_events":0}' ;;
  *) echo '{"hits":[{"id":7,"kind":"fact","review_state":"accepted","captured_at_epoch":1,"text":"another session wrote this"}]}' ;; esac
CURL
chmod +x "$TMP/bin/curl"
asks() { # cwd [env...] -> the injector's output; $TMP/asked holds the requests
  : > "$TMP/asked"
  printf '{"cwd":"%s","hook_event_name":"SessionStart","session_id":"s1"}' "$1" \
    | env PATH="$TMP/bin:$PATH" "${@:2}" "$INJECT" 2>/dev/null
}
out="$(asks "$REPO")"
grep -q 'another session wrote this' <<<"$out" || fail "an identified project must get its context, got: $out"
grep -q 'project=keyed-repo' "$TMP/asked" || fail "the read must be of the project"
for resolver in "$ROOT/scripts/memoire-resolve-project.sh" /no/such/resolver.sh; do
  out="$(asks "$PLAIN" MEMOIRE_RESOLVE_PROJECT="$resolver")"
  if grep -q 'another session wrote this' <<<"$out"; then fail "a scratch session got another session's content, got: $out"; fi
  if grep -q 'project=' "$TMP/asked"; then fail "nothing may be read by the shared key, asked: $(cat "$TMP/asked")"; fi
done

# 8. The home of the session decides, not where it moved to before a resume.
out="$(asks "$PLAIN" CLAUDE_PROJECT_DIR="$REPO")"
grep -q 'project=keyed-repo' "$TMP/asked" || fail "the session home must decide the project, asked: $(cat "$TMP/asked")"

# 9. A key can hold one identity conflict per copy of a repository: the newest
# three ride, counted, and the context keeps its place (Fibery #4258).
jq -n '{hits: [{id: 7, kind: "fact", review_state: "accepted", captured_at_epoch: 1, text: "the context"}],
  identity_alerts: [range(120) | "conflict-\(.) " + ("x" * 2000)]}' > "$TMP/flood.json"
cat > "$TMP/bin/curl" <<CURL
#!/usr/bin/env bash
case "\$*" in *"/v1/health"*) echo '{"clock_skew_future_events":0}' ;;
  *) cat "$TMP/flood.json" ;; esac
CURL
out="$(asks "$REPO" MEMOIRE_INJECT_NOTES=0)"
[[ "$(grep -c '^! conflict-' <<<"$out")" == 3 ]] || fail "only the newest three conflicts ride, got $(grep -c '^! conflict-' <<<"$out")"
grep -q '^! conflict-2 ' <<<"$out" || fail "the three must be the first of the list, the newest"
grep -q 'IDENTITY ALERT.*(120 active, the newest 3 here' <<<"$out" || fail "the block must count the conflicts"
grep -q '/v1/timeline?project=keyed-repo&limit=1' <<<"$out" || fail "the block must say where the rest is"
grep -q 'the context' <<<"$out" || fail "the context must still print"
(( ${#out} < 5000 )) || fail "120 long conflicts printed ${#out} characters"

echo "inject-identity-test: OK"
