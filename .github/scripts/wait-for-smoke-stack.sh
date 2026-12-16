#!/usr/bin/env bash
# Starts the real peers from their published images (peers.sh) and the server in the
# background, then blocks until the server reports healthy (60s deadline).
set -euo pipefail

"$(dirname "$0")/peers.sh" up
go run ./cmd/server &

wait_until() {
  local desc="$1" deadline=$((SECONDS + 60))
  shift
  until "$@" &>/dev/null; do
    if [ "$SECONDS" -ge "$deadline" ]; then
      echo "Timed out waiting for $desc"
      exit 1
    fi
    sleep 1
  done
}

wait_until "server" curl -sf http://localhost:8080/healthz
