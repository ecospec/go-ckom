#!/usr/bin/env bash
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
cd "$root/e2e/bench"

results=$(mktemp -d "${TMPDIR:-/tmp}/ckom-bench.XXXXXX")
log="$results/bench.txt"
external=${CKOM_E2E_EXTERNAL:-0}
export GOWORK=off

if [[ "$external" != 1 ]]; then
    command -v docker >/dev/null || { echo 'Docker is required (or set CKOM_E2E_EXTERNAL=1).' >&2; exit 1; }
    docker info >/dev/null
    docker compose version >/dev/null

    project="ckom-bench-$(basename "$results" | cut -d. -f2 | tr '[:upper:]' '[:lower:]')-$$"
    compose=(docker compose -p "$project" -f "$root/e2e/docker-compose.yml")
    export CKOM_E2E_CLICKHOUSE_IMAGE=${CKOM_BENCH_CLICKHOUSE_IMAGE:-clickhouse/clickhouse-server:26.3}
    export CKOM_E2E_DATABASE=ck_orm_e2e CKOM_E2E_USER=e2e CKOM_E2E_PASSWORD=e2e_password
    export CKOM_E2E_HTTP_PORT=0 CKOM_E2E_NATIVE_PORT=0
    export CKOM_BENCH_DATABASE=$CKOM_E2E_DATABASE CKOM_BENCH_USER=$CKOM_E2E_USER CKOM_BENCH_PASSWORD=$CKOM_E2E_PASSWORD

    cleanup() {
        local status=$?
        trap - EXIT
        if ! "${compose[@]}" down -v --remove-orphans 2>&1 | tee -a "$log"; then
            status=1
        fi
        echo "Raw benchmark log: $log"
        exit "$status"
    }
    trap cleanup EXIT
else
    export CKOM_BENCH_HTTP_URL=${CKOM_BENCH_HTTP_URL:-${CKOM_E2E_HTTP_URL:-}}
    export CKOM_BENCH_NATIVE_ADDR=${CKOM_BENCH_NATIVE_ADDR:-${CKOM_E2E_NATIVE_ADDR:-}}
    export CKOM_BENCH_DATABASE=${CKOM_BENCH_DATABASE:-${CKOM_E2E_DATABASE:-default}}
    export CKOM_BENCH_USER=${CKOM_BENCH_USER:-${CKOM_E2E_USER:-default}}
    if [[ -z "${CKOM_BENCH_PASSWORD+x}" ]]; then
        export CKOM_BENCH_PASSWORD=${CKOM_E2E_PASSWORD-}
    fi
    if [[ -z "$CKOM_BENCH_HTTP_URL" && -z "$CKOM_BENCH_NATIVE_ADDR" ]]; then
        echo 'CKOM_E2E_EXTERNAL=1 requires CKOM_BENCH_HTTP_URL/CKOM_BENCH_NATIVE_ADDR (or CKOM_E2E_HTTP_URL/CKOM_E2E_NATIVE_ADDR).' >&2
        exit 1
    fi

    cleanup() {
        local status=$?
        trap - EXIT
        echo "Raw benchmark log: $log"
        exit "$status"
    }
    trap cleanup EXIT
fi

trap 'exit 130' INT
trap 'exit 143' TERM

check_tcp() {
    local addr=$1 host port
    if [[ "$addr" =~ ^\[([^\]]+)\]:([0-9]+)$ ]]; then
        host=${BASH_REMATCH[1]}
        port=${BASH_REMATCH[2]}
    elif [[ "$addr" == *:* ]]; then
        host=${addr%:*}
        port=${addr##*:}
    else
        echo "Native address must be host:port, got: $addr" >&2
        return 1
    fi
    if command -v nc >/dev/null 2>&1; then
        nc -z -w 5 "$host" "$port"
    else
        : >"/dev/tcp/$host/$port"
    fi
}

{
    echo "UTC: $(date -u +%FT%TZ)"
    echo "Git HEAD: $(git rev-parse HEAD)"
    echo "External mode: $external"
    if [[ "$external" != 1 ]]; then
        echo "Compose project: $project"
    fi
    go version
    echo "GOMAXPROCS: ${GOMAXPROCS:-auto}"
    uname -srm
    if [[ $(uname -s) == Darwin ]]; then
        sw_vers
        echo "Host CPU: $(sysctl -n machdep.cpu.brand_string)"
        echo "Host logical CPUs: $(sysctl -n hw.logicalcpu)"
        echo "Host memory bytes: $(sysctl -n hw.memsize)"
    elif [[ $(uname -s) == Linux ]]; then
        lscpu
        awk '/^MemTotal:/ {print}' /proc/meminfo
    fi
    if [[ "$external" != 1 ]]; then
        docker info --format 'Docker server: {{.ServerVersion}} {{.OperatingSystem}} {{.Architecture}} CPUs={{.NCPU}} MemoryBytes={{.MemTotal}}'
        docker compose version
    fi
    go list -m github.com/ecospec/go-ckom github.com/ClickHouse/ch-go github.com/ClickHouse/clickhouse-go/v2 github.com/uptrace/go-clickhouse gorm.io/driver/clickhouse gorm.io/gorm

    if [[ "$external" != 1 ]]; then
        if ! "${compose[@]}" up -d --wait --wait-timeout 120 clickhouse; then
            "${compose[@]}" logs clickhouse
            exit 1
        fi
        container=$("${compose[@]}" ps -q clickhouse)
        docker inspect --format 'ClickHouse image: {{.Config.Image}} ({{.Image}})' "$container"
        docker image inspect --format 'ClickHouse image digests: {{join .RepoDigests ", "}}' "$(docker inspect --format '{{.Image}}' "$container")"
        CKOM_BENCH_HTTP_URL="http://$("${compose[@]}" port clickhouse 8123)"
        CKOM_BENCH_NATIVE_ADDR=$("${compose[@]}" port clickhouse 9000)
        export CKOM_BENCH_HTTP_URL CKOM_BENCH_NATIVE_ADDR
        echo "Published endpoints: HTTP $CKOM_BENCH_HTTP_URL, Native $CKOM_BENCH_NATIVE_ADDR"
        metadata='SELECT version(), revision(), timezone()'
        native=$("${compose[@]}" exec -T clickhouse clickhouse-client --user "$CKOM_BENCH_USER" --password "$CKOM_BENCH_PASSWORD" --database "$CKOM_BENCH_DATABASE" --query "$metadata")
        check_tcp "$CKOM_BENCH_NATIVE_ADDR"
        http=$(curl --noproxy '*' -fsS --max-time 10 --user "$CKOM_BENCH_USER:$CKOM_BENCH_PASSWORD" \
            "$CKOM_BENCH_HTTP_URL/?database=$CKOM_BENCH_DATABASE" --data-binary "$metadata")
        [[ "$native" == 26.3.* && "$http" == "$native" ]] || {
            echo "Expected the same ClickHouse 26.3 metadata, got Native [$native] and HTTP [$http]." >&2
            exit 1
        }
        printf 'ClickHouse (version, revision, timezone): %s\n' "$native"
    else
        echo "External endpoints: HTTP=${CKOM_BENCH_HTTP_URL:-<unset>}, Native=${CKOM_BENCH_NATIVE_ADDR:-<unset>}, Database=$CKOM_BENCH_DATABASE"
        if [[ -n "$CKOM_BENCH_NATIVE_ADDR" ]]; then
            check_tcp "$CKOM_BENCH_NATIVE_ADDR"
        fi
        if [[ -n "$CKOM_BENCH_HTTP_URL" ]]; then
            metadata='SELECT version(), revision(), timezone()'
            http=$(curl --noproxy '*' -fsS --max-time 10 --user "$CKOM_BENCH_USER:$CKOM_BENCH_PASSWORD" \
                "${CKOM_BENCH_HTTP_URL%/}/?database=$CKOM_BENCH_DATABASE" --data-binary "$metadata")
            printf 'ClickHouse (version, revision, timezone): %s\n' "$http"
        fi
    fi

    echo 'Offline: -benchtime=100ms -count=5 -benchmem'
    go test -run='^$' -bench='^BenchmarkOffline' -benchtime=100ms -count=5 -benchmem ./...
    echo 'Live: -benchtime=3x -count=3 -benchmem'
    go test -run='^$' -bench='^BenchmarkLive(Write|Read)100k$' -benchtime=3x -count=3 -benchmem -timeout=15m ./...
} 2>&1 | tee "$log"

awk '
    /^BenchmarkOffline/ && $2 ~ /^[0-9]+$/ { offline++ }
    /^BenchmarkLiveWrite100k/ && $2 == 3 { writes++ }
    /^BenchmarkLiveRead100k/ && $2 == 3 { reads++ }
    END {
        printf "\nSamples recorded: %d offline, %d writes, %d reads.\n", offline, writes, reads
        if (!offline || !writes || !reads) exit 1
    }
' "$log" | tee -a "$log"
