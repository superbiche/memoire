#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Copyright (C) 2026 Michel Tomas
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# MEMOIRE_BASE_URL is the one knob of the read path, without the /v1 suffix
# (docs/INJECTION-AND-SEARCH.md, "Base-URL resolution"). MEMOIRE_BASE, the older
# name with the suffix, counts only when MEMOIRE_BASE_URL is unset or empty.
BASE="${MEMOIRE_BASE_URL:+${MEMOIRE_BASE_URL%/}/v1}"
BASE="${BASE:-${MEMOIRE_BASE:-http://${MEMOIRE_ADDR:-127.0.0.1:37778}/v1}}"
HOME_DIR="${MEMOIRE_HOME:-$ROOT/tmp/foreign-smoke-home}"
TOKEN_FILE="${MEMOIRE_TOKEN_FILE:-$HOME_DIR/token}"
PROJECT="${MEMOIRE_FOREIGN_PROJECT:-memoire-foreign-smoke}"
NEEDLE_PREFIX="${MEMOIRE_FOREIGN_NEEDLE_PREFIX:-foreign-read}"
SESSION_ID="foreign-read-smoke-$(date +%s)"
NEEDLE="$NEEDLE_PREFIX-$(date +%s)"

if [[ ! -r "$TOKEN_FILE" ]]; then
  echo "token file not readable: $TOKEN_FILE" >&2
  exit 1
fi

TOKEN="$(tr -d '\r\n' < "$TOKEN_FILE")"

curl -fsS \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -X POST "$BASE/events" \
  -d "{
    \"schema_version\":1,
    \"project\":\"$PROJECT\",
    \"session_id\":\"$SESSION_ID\",
    \"source_adapter\":\"foreign-smoke-seed\",
    \"source_event_id\":\"$NEEDLE\",
    \"event_type\":\"note\",
    \"occurred_at_epoch\":$(date +%s),
    \"payload\":{\"message\":\"$NEEDLE\"},
    \"text\":\"$NEEDLE\"
  }" >/dev/null

cat <<OUT
Seeded Memoire foreign read smoke.
BASE=$BASE
TOKEN_FILE=$TOKEN_FILE
PROJECT=$PROJECT
NEEDLE=$NEEDLE
OUT
