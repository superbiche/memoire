#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (C) 2026 Michel Tomas
set -euo pipefail

# coverage-timer.sh — install/manage the memoire-coverage systemd user timer: it
# keeps this host's capture coverage file (~/.agents/coverage/memoire.json) fresh
# for Liaison's harness.parity row, without a commit.
#
# Usage:
#   scripts/coverage-timer.sh install     # write + enable the service/timer
#   scripts/coverage-timer.sh start|stop|status|run-once|uninstall
#
# The service runs `memoire-coverage.py --publish`: no network, no credential. The
# file is generated on each host, so a git checkout that holds it must ignore it;
# where git would report the change the producer writes nothing and the service
# fails, which `status` and the journal show.
#
# Cadence: hourly. Liaison refuses a file older than seven days, and also one
# computed against another harness inventory: after the inventory changes, the
# next run brings the two back together. Persistent=true runs a missed one on
# resume.

# The installed unit persists an absolute ExecStart path. Default to the
# script's own checkout but let MEMOIRE_REPO_ROOT override, and warn loudly
# when installing from anything that is not the canonical main checkout
# (e.g. a review worktree that will be deleted).
ROOT="${MEMOIRE_REPO_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
# The canonical root is the main worktree of the repository this script lives in;
# without git, a linked worktree's .git file still names it (see
# capture-health-timer.sh). A bare archive is its own canonical root.
CANONICAL_ROOT="$(git -C "$ROOT" worktree list --porcelain 2>/dev/null | awk 'NR==1{print $2}' || true)"
if [[ -z "$CANONICAL_ROOT" && -f "$ROOT/.git" ]]; then
  gitdir="$(sed -n 's/^gitdir:[[:space:]]*//p' "$ROOT/.git" 2>/dev/null | head -n 1 || true)"
  [[ -n "$gitdir" && "$gitdir" == /* ]] && CANONICAL_ROOT="$(cd "$(dirname "$(dirname "$(dirname "$gitdir")")")" 2>/dev/null && pwd || true)"
fi
[[ -n "$CANONICAL_ROOT" ]] || CANONICAL_ROOT="$ROOT"
UNIT_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
SERVICE=memoire-coverage.service
TIMER=memoire-coverage.timer

cmd="${1:-}"
case "$cmd" in
install)
  if [[ "$ROOT" != "$CANONICAL_ROOT" ]]; then
    echo "WARNING: persisting ExecStart under $ROOT (not $CANONICAL_ROOT)." >&2
    echo "         If this is a temporary worktree, set MEMOIRE_REPO_ROOT or reinstall from the main checkout." >&2
  fi
  echo "unit will run: $ROOT/scripts/memoire-coverage.py --publish"
  mkdir -p "$UNIT_DIR"
  cat > "$UNIT_DIR/$SERVICE" <<EOF
[Unit]
Description=Memoire capture coverage of this host, for Liaison's harness.parity

[Service]
Type=oneshot
ExecStart=$ROOT/scripts/memoire-coverage.py --publish
TimeoutStartSec=2m
Nice=10
EOF
  cat > "$UNIT_DIR/$TIMER" <<EOF
[Unit]
Description=Hourly Memoire capture coverage of this host

[Timer]
OnCalendar=hourly
RandomizedDelaySec=300
Persistent=true

[Install]
WantedBy=timers.target
EOF
  systemctl --user daemon-reload
  systemctl --user enable --now "$TIMER"
  echo "installed + enabled $TIMER"
  ;;
start) systemctl --user start "$TIMER" ;;
stop) systemctl --user disable --now "$TIMER" ;;
status)
  systemctl --user status "$TIMER" "$SERVICE" --no-pager || true
  systemctl --user list-timers "$TIMER" --no-pager || true
  ;;
run-once) systemctl --user start "$SERVICE" ;;
uninstall)
  systemctl --user disable --now "$TIMER" || true
  rm -f "$UNIT_DIR/$TIMER" "$UNIT_DIR/$SERVICE"
  systemctl --user daemon-reload
  echo "removed $TIMER and $SERVICE"
  ;;
*)
  echo "usage: $0 install|start|stop|status|run-once|uninstall" >&2
  exit 1
  ;;
esac
