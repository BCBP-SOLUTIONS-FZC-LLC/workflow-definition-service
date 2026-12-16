#!/usr/bin/env bash
# Runs the services the Definition Service calls from their published images
# (docker-compose.peers.yml), and sets the data the black-box checks and the smoke test need in them.
#
#   peers.sh up [iam]                        start every peer, or the two IAM ones, and wait until ready
#   peers.sh down                            remove them and their data
#   peers.sh seed TENANT                     an active tenant, with the scenario users as approvers
#   peers.sh active TENANT WORKFLOW yes|no   the workflow has a running instance, or none
#
# Org & Membership has no route that creates a tenant without an identity provider and an event, and
# an instance needs a worker, so these rows are written to the peers' throwaway database.
set -euo pipefail

root="$(cd "$(dirname "$0")/../.." && pwd)"
compose=(docker compose -p workflow-definition-peers -f "$root/docker-compose.peers.yml")

sql() {
  local database="$1" file="$2"
  shift 2
  "${compose[@]}" exec -T postgres psql -q -v ON_ERROR_STOP=1 -U postgres -d "$database" "$@" \
    <"$root/test/peers/$file.sql" >/dev/null
}

wait_ready() {
  local service="$1" port="$2"
  for _ in $(seq 1 90); do
    if curl -fsS -o /dev/null "http://localhost:$port/readyz" 2>/dev/null; then return 0; fi
    sleep 1
  done
  echo "$service is not ready on :$port" >&2
  "${compose[@]}" logs --tail 30 "$service" >&2 || true
  return 1
}

up() {
  local services=()
  [ "${1:-}" = iam ] && services=(org-membership catalog-admin)
  if ! "${compose[@]}" up -d ${services[@]+"${services[@]}"}; then
    echo "If an image was denied: docker login ghcr.io with a token that has read:packages." >&2
    return 1
  fi
  wait_ready org-membership 8081
  wait_ready catalog-admin 8084
  [ "${1:-}" = iam ] || wait_ready execution 8083
}

case "${1:-}" in
up) up "${2:-}" ;;
down) "${compose[@]}" down -v ;;
seed) sql org_membership seed -v tenant="$2" ;;
active) sql workflow_execution active -v tenant="$2" -v workflow="$3" -v active="$4" ;;
*)
  sed -n '5,8s/^# *//p' "$0" >&2
  exit 2
  ;;
esac
