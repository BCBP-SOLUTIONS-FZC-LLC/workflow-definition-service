#!/usr/bin/env bash
# PreToolUse guard (Edit|Write|MultiEdit): blocks edits that CI would reject later.
# Exit 2 = block; stderr is fed back to Claude as the reason.
#   1. .env             local secrets and config; edit .env.example instead.
#   2. Generated code   the sqlc output and the mocks are regenerated, never edited (make generate, make mock).
#   3. Migrations       a migration already on origin/main is immutable; add a new NNNNNN_<name>.{up,down}.sql.
#   4. Tenant GUC       a session-level `SET app.tenant_id` leaks the tenant across PgBouncer backends.
#   5. check-database-access.sh    another driver, direct pool construction, a pgcommon.Config{} literal.
#   6. check-forbidden-events-bypass.sh   the AWS SNS/SQS SDK, a hand-built events.Envelope.
#   7. No outbox or inbox  this service publishes no event: no platform-events outbox or inbox package,
#                          no SQL on outbox_events, outbox_dead_letters or processed_events.
#   8. Platform libraries   log, log/slog, zap, otel sdk/exporters, prometheus/client_golang (outside internal/observability).
#   9. .go-arch-lint.yml    internal/core importing an adapter.
# Only the text being written is checked (Write content, Edit new_string).
# Fails closed: any unexpected error (missing jq, bad JSON) blocks the edit.
# Best-effort only: file changes made through Bash are not seen; CI and `make platform-guards` are the gate.
set -euo pipefail
trap 'echo "guard-invariants.sh failed unexpectedly (line $LINENO); edit blocked. Install jq or fix the hook." >&2; exit 2' ERR

command -v jq >/dev/null || { echo "guard-invariants.sh needs jq (brew install jq); edit blocked." >&2; exit 2; }

input=$(cat)
file=$(jq -r '.tool_input.file_path // empty' <<<"$input")
[ -z "$file" ] && exit 0

case "$file" in /*) ;; *) file="${CLAUDE_PROJECT_DIR:-$PWD}/$file" ;; esac
dir=$(dirname "$file")
while [ ! -d "$dir" ]; do dir=$(dirname "$dir"); done
file="$(cd "$dir" && pwd -P)${file#"$dir"}"
path="/${file#/}"
base=$(basename "$path")

content=$(jq -r '[.tool_input.content, .tool_input.new_string, (.tool_input.edits // [] | .[].new_string)] | map(select(. != null)) | join("\n")' <<<"$input")
code=$(grep -v '^[[:space:]]*//' <<<"$content" || true)

block() { echo "Blocked ($1): $2" >&2; exit 2; }

[[ "$base" == ".env" ]] && block ".env" ".env holds local config and secrets and is not edited by Claude. Edit .env.example instead, or ask the user to change .env."

if [[ "$path" == */internal/adapter/outbound/postgres/db/* ]]; then
  block "generated" "the sqlc output is regenerated, not edited. Change db/queries/*.sql or the migrations and run make generate."
fi
if [[ "$path" == */internal/core/port/mocks/* ]]; then
  block "generated" "the mocks are regenerated, not edited. Change the port interface and run make mock."
fi

if [[ "$path" == */db/migrations/*.sql ]]; then
  if top=$(git -C "$dir" rev-parse --show-toplevel 2>/dev/null); then
    top=$(cd "$top" && pwd -P)
    rel="${file#"$top"/}"
    if git -C "$top" cat-file -e "origin/main:$rel" 2>/dev/null; then
      block "migration" "$base is already on main; migrations are forward-only. Add a new NNNNNN_<name>.{up,down}.sql (the next number after the highest in db/migrations) instead of changing it."
    fi
  fi
fi

is_prod_go=false
if [[ "$path" == *.go && "$path" != *_test.go && ( "$path" == */cmd/* || "$path" == */internal/* ) && "$path" != */test/* ]]; then
  is_prod_go=true
fi

if [[ ( "$path" == *.go || "$path" == *.sql ) && ( "$path" == */cmd/* || "$path" == */internal/* || "$path" == */db/* ) ]] \
  && grep -E '\bSET[[:space:]]+("?app\.tenant_id"?)[[:space:]]*=' <<<"$content" | grep -v 'SET LOCAL' | grep -qv 'set_config'; then
  block "tenant-guc" "a session-level SET app.tenant_id leaks the tenant across PgBouncer backends. Bind the GUC on the context with pgcommon and run inside RunInTx (transaction-local)."
fi

if [[ ( "$path" == *.go && "$is_prod_go" == true ) || "$path" == */db/queries/*.sql || "$path" == */db/migrations/*.sql ]] \
  && grep -Eiq '\b(insert[[:space:]]+into|update|delete[[:space:]]+from|truncate([[:space:]]+table)?|from|join)[[:space:]]+(public\.)?(outbox_events|outbox_dead_letters|processed_events)\b' <<<"$content"; then
  block "no-outbox" "the Definition Service publishes no event and keeps no outbox or dedup ledger. A future outbound event designs its contract, names a consumer, and brings its outbox through platform-events in the same change."
fi

if $is_prod_go; then
  if grep -Eq '"(database/sql|github\.com/lib/pq|github\.com/jmoiron/sqlx|github\.com/jackc/pgx/v5/stdlib)"' <<<"$code"; then
    block "check-database-access" "database access goes through platform-pgcommon and pgx only: no database/sql, lib/pq, sqlx or pgx/stdlib."
  fi
  if grep -Eq '\bpgxpool\.(New|NewWithConfig|Connect|ParseConfig)[[:space:]]*\(|\bpgx\.(Connect|ConnectConfig|ParseConfig)[[:space:]]*\(' <<<"$code"; then
    block "check-database-access" "construct pools only with pgcommon.NewPool, from a config that starts at pgcommon.ConfigFromEnv."
  fi
  if grep -Eq '\bpgcommon\.Config\{' <<<"$code"; then
    block "check-database-access" "no pgcommon.Config literal: start every pool's config from pgcommon.ConfigFromEnv."
  fi
  if grep -Eq '"github\.com/aws/aws-sdk-go-v2/service/(sns|sqs)(/[a-z0-9]+)*"' <<<"$code"; then
    block "events-bypass" "this service imports no SNS or SQS SDK; inbound events arrive over the internal event route."
  fi
  if grep -Eq '\bevents\.Envelope(\[[^]]*\])?\{[[:space:]]*[^}[:space:]]' <<<"$code"; then
    block "events-bypass" "build an envelope with events.NewEnvelope; an empty zero value for decoding is the only literal allowed."
  fi
  if grep -Eq '"github\.com/BCBP-SOLUTIONS-FZC-LLC/platform-events/v2/pkg/(outbox|inbox)"' <<<"$code"; then
    block "no-outbox" "the Definition Service publishes no event and keeps no outbox or inbox; only the platform-events envelope package is used."
  fi
  if grep -Eq '"(log|log/slog|go\.uber\.org/zap)"' <<<"$code"; then
    block "platform-libraries" "logs go through platform-gincommon's logger (port.Logger) only."
  fi
  if grep -Eq '"go\.opentelemetry\.io/otel/(sdk|exporters)[^"]*"' <<<"$code"; then
    block "platform-libraries" "the tracing pipeline is initialised by platform-gincommon only."
  fi
  if [[ "$path" != */internal/observability/* ]] && grep -Eq '"github\.com/prometheus/client_golang[^"]*"' <<<"$code"; then
    block "platform-libraries" "collectors are built in internal/observability with platform-gincommon constructors."
  fi
  if [[ "$path" == */internal/core/* ]]; then
    hits=$(grep -Eo '"github\.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service/internal/adapter[^"]*"' <<<"$code" || true)
    if [ -n "$hits" ]; then
      block "arch-lint" "internal/core must not import an adapter ($(tr '\n' ' ' <<<"$hits")). Add a port interface in internal/core/port and implement it in the adapter."
    fi
  fi
fi

exit 0
