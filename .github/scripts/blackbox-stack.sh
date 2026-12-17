#!/usr/bin/env bash
# Starts or stops the stack the black-box checks (make hurl, make fuzz-api) run against: Postgres and
# Valkey from the compose file, the real peers from their published images (peers.sh: Org & Membership,
# Catalog Admin, Execution) and the Definition Service. The checks write data, so use a throwaway
# database (the compose one is). SCENARIO_TENANT names the tenant seeded in Org & Membership.
#
#   .github/scripts/blackbox-stack.sh up     build and start everything, wait until it answers
#   .github/scripts/blackbox-stack.sh down   stop everything
#
# Ports (the .env.example defaults): 8080 API, 9091 metrics, 8081 Org & Membership, 8083 Execution
# Service, 8084 Catalog Admin. Logs and binaries go to .coverage/blackbox.
set -euo pipefail

root="$(cd "$(dirname "$0")/../.." && pwd)"
work="$root/.coverage/blackbox"
pids="$work/pids"

wait_ok() {
  local name="$1" url="$2" log="$3"
  for _ in $(seq 1 90); do
    if curl -fsS -o /dev/null "$url" 2>/dev/null; then return 0; fi
    sleep 1
  done
  echo "$name did not answer 200 on $url" >&2
  tail -n 30 "$log" >&2 || true
  return 1
}

start() {
  local name="$1"
  shift
  "$@" >"$work/$name.log" 2>&1 &
  echo $! >>"$pids"
}

up() {
  mkdir -p "$work/bin"
  : >"$pids"
  [ -f "$root/.env" ] || cp "$root/.env.example" "$root/.env"

  (cd "$root" && docker compose -p definition_service up -d --wait --wait-timeout 180 postgres valkey)
  (cd "$root" && go run ./cmd/server migrate >"$work/migrate.log" 2>&1)

  (cd "$root" && go build -o "$work/bin/server" ./cmd/server)

  "$root/.github/scripts/peers.sh" up
  "$root/.github/scripts/peers.sh" seed "${SCENARIO_TENANT:-11111111-1111-4111-8111-111111111111}"
  start server "$work/bin/server"

  wait_ok "Definition Service" http://localhost:8080/readyz "$work/server.log"
  echo "black-box stack is up"
}

down() {
  if [ -f "$pids" ]; then
    while read -r pid; do kill "$pid" 2>/dev/null || true; done <"$pids"
    : >"$pids"
  fi
  "$root/.github/scripts/peers.sh" down >/dev/null 2>&1 || true
  (cd "$root" && docker compose -p definition_service stop >/dev/null 2>&1) || true
}

case "${1:-}" in
up) up ;;
down) down ;;
*)
  echo "usage: $0 up|down" >&2
  exit 2
  ;;
esac
