#!/usr/bin/env bash
set -euo pipefail

SANDBOX_HOST="${SANDBOX_HOST:-tcp://127.0.0.1:8888}"
SANDBOX_CONTAINER="${SANDBOX_CONTAINER:-buoy-podman}"
SANDBOX_SNAPSHOT="${SANDBOX_SNAPSHOT:-buoy-podman-seeded:latest}"

wait_ready() {
  local i=0
  until CONTAINER_HOST="$SANDBOX_HOST" podman info >/dev/null 2>&1; do
    i=$((i + 1))
    if (( i >= 30 )); then
      echo "podman sandbox did not become ready in time" >&2
      exit 1
    fi
    sleep 0.5
  done
}

up() {
  docker compose up -d podman
  wait_ready
}

seed() {
  for ref in \
    docker.io/library/alpine:latest \
    docker.io/library/bash:latest \
    docker.io/restic/restic:latest \
    docker.io/library/caddy:latest \
    docker.io/library/redis:latest \
    docker.io/library/debian:latest \
    docker.io/hairyhenderson/gomplate:latest \
    public.ecr.aws/amazonlinux/amazonlinux:2023-minimal \
    docker.io/library/alpine:3.19 \
    docker.io/library/nats:2.10 \
    ghcr.io/jqlang/jq:1.7.1 \
    docker.io/library/redis:7.2 \
    docker.io/library/debian:12-slim \
    docker.io/duckdb/duckdb:2.0.0 \
    docker.io/duckdb/duckdb:1.4.5 \
    registry.k8s.io/kubectl:v1.31.0 \
    docker.io/coredns/coredns:1.15.0 \
    docker.io/ngrok/ngrok:3-alpine \
    docker.io/curlimages/curl:8.6.0
  do
    docker exec "$SANDBOX_CONTAINER" podman pull "$ref"
  done

  for pair in \
    "ghcr.io/wait4x/wait4x:3.7.3 ghcr.io/wait4x/wait4x:latest" \
    "docker.io/library/nginx:1.25-alpine docker.io/library/nginx:alpine" \
    "ghcr.io/astral-sh/uv:0.5 ghcr.io/astral-sh/uv:latest" \
    "docker.io/library/python:3.12-slim docker.io/library/python:3-slim"
  do
    read -r src dst <<< "$pair"
    docker exec "$SANDBOX_CONTAINER" podman pull "$src"
    docker exec "$SANDBOX_CONTAINER" podman tag "$src" "$dst"
  done

  for pair in \
    "docker.io/library/busybox:1.36 docker.io/library/busybox:latest" \
    "docker.io/mikefarah/yq:4.44.1 docker.io/mikefarah/yq:latest"
  do
    read -r src dst <<< "$pair"
    docker exec "$SANDBOX_CONTAINER" podman pull "$src"
    docker exec "$SANDBOX_CONTAINER" podman tag "$src" "$dst"
    docker exec "$SANDBOX_CONTAINER" podman rmi "$src"
  done

  CONTAINER_HOST="$SANDBOX_HOST" podman build -t buoy:latest .

  for name in committed shellshot uppy; do
    printf 'FROM scratch\nLABEL org.buoy.app=%s\n' "$name" | docker exec -i "$SANDBOX_CONTAINER" podman build -t "${name}:latest" -
  done
}

reset() {
  if docker image inspect "$SANDBOX_SNAPSHOT" >/dev/null 2>&1; then
    SANDBOX_IMAGE="$SANDBOX_SNAPSHOT" docker compose up -d --force-recreate podman
    wait_ready
  else
    task sandbox:down
    up
    seed
  fi
}

action="${1:-}"
case "$action" in
  up)
    up
    ;;
  seed)
    seed
    ;;
  reset)
    reset
    ;;
  *)
    echo "Usage: scripts/sandbox.sh <up|seed|reset>" >&2
    exit 1
    ;;
esac
