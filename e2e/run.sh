#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

export CKOM_E2E=1
export CKOM_E2E_PROJECT="${CKOM_E2E_PROJECT:-ckom-e2e}"
export CKOM_E2E_EXTERNAL="${CKOM_E2E_EXTERNAL:-0}"
export CKOM_E2E_CLICKHOUSE_VERSION="${CKOM_E2E_CLICKHOUSE_VERSION:-26.3}"
export CKOM_E2E_HTTP_PORT="${CKOM_E2E_HTTP_PORT:-18123}"
export CKOM_E2E_NATIVE_PORT="${CKOM_E2E_NATIVE_PORT:-19000}"
export CKOM_E2E_DATABASE="${CKOM_E2E_DATABASE:-ck_orm_e2e}"
export CKOM_E2E_USER="${CKOM_E2E_USER:-e2e}"
export CKOM_E2E_PASSWORD="${CKOM_E2E_PASSWORD-e2e_password}"
export CKOM_E2E_HTTP_URL="${CKOM_E2E_HTTP_URL:-http://127.0.0.1:${CKOM_E2E_HTTP_PORT}}"
export CKOM_E2E_NATIVE_ADDR="${CKOM_E2E_NATIVE_ADDR:-127.0.0.1:${CKOM_E2E_NATIVE_PORT}}"

COMPOSE_FILE="$ROOT_DIR/e2e/docker-compose.yml"
cleanup() {
    if [[ "$CKOM_E2E_EXTERNAL" != 1 && "${KEEP_CKOM_E2E:-0}" != 1 ]]; then
        docker compose -p "$CKOM_E2E_PROJECT" -f "$COMPOSE_FILE" down -v --remove-orphans >/dev/null 2>&1 || true
    fi
}
trap cleanup EXIT
if [[ "$CKOM_E2E_EXTERNAL" != 1 ]]; then
    docker compose -p "$CKOM_E2E_PROJECT" -f "$COMPOSE_FILE" up -d --wait --wait-timeout 90 clickhouse
fi
test_args=(./e2e/... ./examples/...)
[[ -n "${CKOM_E2E_RUN:-}" ]] && test_args=(-run "$CKOM_E2E_RUN" "${test_args[@]}")
GOWORK=off go test -tags=e2e -v -count=1 -race -timeout "${CKOM_E2E_TIMEOUT:-20m}" "${test_args[@]}"
