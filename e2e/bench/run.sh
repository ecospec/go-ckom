#!/usr/bin/env bash
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
cd "$root/e2e/bench"
command -v docker >/dev/null || { echo 'Docker is required.' >&2; exit 1; }
docker info >/dev/null
docker compose version >/dev/null

results=$(mktemp -d "${TMPDIR:-/tmp}/ckom-bench.XXXXXX")
log="$results/bench.txt"
project="ckom-bench-$(basename "$results" | cut -d. -f2 | tr '[:upper:]' '[:lower:]')-$$"
compose=(docker compose -p "$project" -f "$root/e2e/docker-compose.yml")
export CKOM_E2E_CLICKHOUSE_IMAGE=${CKOM_BENCH_CLICKHOUSE_IMAGE:-clickhouse/clickhouse-server:26.3}
export CKOM_E2E_DATABASE=ck_orm_e2e CKOM_E2E_USER=e2e CKOM_E2E_PASSWORD=e2e_password
export CKOM_E2E_HTTP_PORT=0 CKOM_E2E_NATIVE_PORT=0
export CKOM_BENCH_DATABASE=$CKOM_E2E_DATABASE CKOM_BENCH_USER=$CKOM_E2E_USER CKOM_BENCH_PASSWORD=$CKOM_E2E_PASSWORD
export GOWORK=off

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
trap 'exit 130' INT
trap 'exit 143' TERM

{
    echo "UTC: $(date -u +%FT%TZ)"
    echo "Git HEAD: $(git rev-parse HEAD)"
    echo "Compose project: $project"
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
    docker info --format 'Docker server: {{.ServerVersion}} {{.OperatingSystem}} {{.Architecture}} CPUs={{.NCPU}} MemoryBytes={{.MemTotal}}'
    docker compose version
    go list -m github.com/MunMunMiao/go-ckom github.com/ClickHouse/ch-go github.com/ClickHouse/clickhouse-go/v2 github.com/uptrace/go-clickhouse gorm.io/driver/clickhouse gorm.io/gorm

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
    : >"/dev/tcp/${CKOM_BENCH_NATIVE_ADDR%:*}/${CKOM_BENCH_NATIVE_ADDR##*:}"
    http=$(curl --noproxy '*' -fsS --max-time 10 --user "$CKOM_BENCH_USER:$CKOM_BENCH_PASSWORD" \
        "$CKOM_BENCH_HTTP_URL/?database=$CKOM_BENCH_DATABASE" --data-binary "$metadata")
    [[ "$native" == 26.3.* && "$http" == "$native" ]] || {
        echo "Expected the same ClickHouse 26.3 metadata, got Native [$native] and HTTP [$http]." >&2
        exit 1
    }
    printf 'ClickHouse (version, revision, timezone): %s\n' "$native"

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
