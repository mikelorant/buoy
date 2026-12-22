#!/usr/bin/env bash
set -euo pipefail

SANDBOX_HOST="${SANDBOX_HOST:-tcp://127.0.0.1:8888}"
SANDBOX_CONTAINER="${SANDBOX_CONTAINER:-buoy-podman}"
SANDBOX_SNAPSHOT="${SANDBOX_SNAPSHOT:-buoy-podman-seeded:latest}"

seed() {
  for ref in \
    alpine:latest \
    bash:latest \
    restic/restic:latest \
    caddy:latest \
    nats:latest \
    ghcr.io/jqlang/jq:latest \
    public.ecr.aws/amazonlinux/amazonlinux:2023-minimal \
    alpine:3.19 \
    nats:2.10 \
    ghcr.io/jqlang/jq:1.7 \
    duckdb/duckdb:2.0.0 \
    duckdb/duckdb:1.4.5 \
    registry.k8s.io/kubectl:v1.31.0 \
    curlimages/curl:8.6.0
  do
    docker exec "$SANDBOX_CONTAINER" podman pull "$ref"
  done

  for pair in \
    "ghcr.io/wait4x/wait4x:3.7.3 ghcr.io/wait4x/wait4x:latest" \
    "redis:7.2 redis:latest" \
    "nginx:1.25-alpine nginx:alpine" \
    "ghcr.io/astral-sh/uv:0.5 ghcr.io/astral-sh/uv:latest" \
    "python:3.12-slim python:3-slim" \
    "debian:12-slim debian:latest"
  do
    read -r src dst <<< "$pair"
    docker exec "$SANDBOX_CONTAINER" podman pull "$src"
    docker exec "$SANDBOX_CONTAINER" podman tag "$src" "$dst"
  done

  for pair in \
    "busybox:1.36 busybox:latest" \
    "mikefarah/yq:4.44.1 mikefarah/yq:latest"
  do
    read -r src dst <<< "$pair"
    docker exec "$SANDBOX_CONTAINER" podman pull "$src"
    docker exec "$SANDBOX_CONTAINER" podman tag "$src" "$dst"
    docker exec "$SANDBOX_CONTAINER" podman rmi "$src"
  done

  CONTAINER_HOST="$SANDBOX_HOST" podman build -t buoy:latest .
}

snapshot() {
  docker commit "$SANDBOX_CONTAINER" "$SANDBOX_SNAPSHOT"
}

reset() {
  if docker image inspect "$SANDBOX_SNAPSHOT" >/dev/null 2>&1; then
    SANDBOX_IMAGE="$SANDBOX_SNAPSHOT" docker compose up -d --force-recreate podman
    local i=0
    until CONTAINER_HOST="$SANDBOX_HOST" podman info >/dev/null 2>&1; do
      i=$((i + 1))
      if (( i >= 30 )); then
        echo "podman sandbox did not become ready in time" >&2
        exit 1
      fi
      sleep 0.5
    done
  else
    task sandbox:down
    task sandbox:up
    seed
  fi
}

action="${1:-}"
case "$action" in
  seed)
    seed
    ;;
  snapshot)
    snapshot
    ;;
  reset)
    reset
    ;;
  *)
    echo "Usage: scripts/sandbox.sh <seed|snapshot|reset>" >&2
    exit 1
    ;;
esac
