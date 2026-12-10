#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

export_manifest() {
    export CKOM_E2E=1 CKOM_E2E_PROJECT="$1"
    export CKOM_E2E_CLICKHOUSE_VERSION="${CKOM_E2E_CLICKHOUSE_VERSION:-latest}"
    export CKOM_E2E_HTTP_PORT="${CKOM_E2E_HTTP_PORT:-18123}"
    export CKOM_E2E_NATIVE_PORT="${CKOM_E2E_NATIVE_PORT:-19000}"
    export CKOM_E2E_DATABASE="${CKOM_E2E_DATABASE:-ck_orm_e2e}"
    export CKOM_E2E_USER="${CKOM_E2E_USER:-e2e}"
    export CKOM_E2E_PASSWORD="${CKOM_E2E_PASSWORD:-e2e_password}"
    export CKOM_E2E_HTTP_URL="http://127.0.0.1:${CKOM_E2E_HTTP_PORT}"
    export CKOM_E2E_NATIVE_ADDR="127.0.0.1:${CKOM_E2E_NATIVE_PORT}"
    export CKOM_E2E_ROLE_ANALYST=ck_orm_e2e_role_analyst CKOM_E2E_ROLE_AUDITOR=ck_orm_e2e_role_auditor
    export CKOM_E2E_ROLE_USER=ck_orm_e2e_transport CKOM_E2E_ROLE_PASSWORD=ck_orm_e2e_transport_password
    export CKOM_E2E_MTLS_USER=ck_orm_e2e_mtls
    if [[ ! "$CKOM_E2E_DATABASE" =~ ^[a-zA-Z_][a-zA-Z0-9_]*$ ||
          ! "$CKOM_E2E_USER" =~ ^[a-zA-Z_][a-zA-Z0-9_]*$ ]]; then
        echo "CKOM_E2E_DATABASE and CKOM_E2E_USER must be simple identifiers" >&2
        return 1
    fi
}

wait_for_clickhouse() {
    local attempt
    for ((attempt = 0; attempt < 30; attempt++)); do
        if [[ "$(curl -fsS --noproxy '*' --max-time 2 "$CKOM_E2E_HTTP_URL/ping" 2>/dev/null)" == "Ok." ]] &&
            (exec 3<>"/dev/tcp/127.0.0.1/$CKOM_E2E_NATIVE_PORT") 2>/dev/null; then
            return 0
        fi
        sleep 1
    done
    echo "ClickHouse host endpoints did not become ready" >&2
    return 1
}

if [[ "${BASH_SOURCE[0]}" != "$0" ]]; then
    return
fi
if [[ "${CKOM_E2E_PROXY:-0}" == 1 ]]; then
    exec bash "$ROOT_DIR/e2e/run-proxy.sh"
fi

cd "$ROOT_DIR"
PROJECT_NAME="${CKOM_E2E_PROJECT:-ckom-e2e}"
COMPOSE_FILE="$ROOT_DIR/e2e/docker-compose.yml"
export_manifest "$PROJECT_NAME"
cleanup() {
    if [[ "${KEEP_CKOM_E2E:-0}" != 1 ]]; then
        docker compose -p "$PROJECT_NAME" -f "$COMPOSE_FILE" down -v --remove-orphans >/dev/null 2>&1 || true
    fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

docker compose -p "$PROJECT_NAME" -f "$COMPOSE_FILE" up -d --wait --wait-timeout 90 clickhouse
wait_for_clickhouse
CKOM_E2E_SKIP_SEED=0 go test -tags=e2e -v -count=1 -race -run "^TestDatasetSmoke$" ./e2e/...
export CKOM_E2E_SKIP_SEED=1
test_args=(./e2e/...)
if [[ "${CKOM_E2E_SKIP_EXAMPLES:-0}" != 1 ]]; then
    test_args+=(./examples/...)
fi
if [[ -n "${CKOM_E2E_RUN:-}" ]]; then
    test_args=(-run "$CKOM_E2E_RUN" "${test_args[@]}")
fi
go test -tags=e2e -v -count=1 -race -timeout "${CKOM_E2E_TIMEOUT:-20m}" "${test_args[@]}"
