#!/usr/bin/env bash
set -euo pipefail

source "$(dirname "${BASH_SOURCE[0]}")/run.sh"
cd "$ROOT_DIR"
PROJECT_NAME="${CKOM_E2E_PROXY_PROJECT:-ckom-proxy-e2e}"
export_manifest "$PROJECT_NAME"
export CKOM_E2E_HTTPS_PORT="${CKOM_E2E_HTTPS_PORT:-18443}"
export CKOM_E2E_NATIVE_TLS_PORT="${CKOM_E2E_NATIVE_TLS_PORT:-19440}"
export CKOM_E2E_PROXY_PORT="${CKOM_E2E_PROXY_PORT:-13128}"
compose=(docker compose -p "$PROJECT_NAME" -f e2e/docker-compose.yml -f e2e/docker-compose.proxy.yml)
TMP_DIR=
CERT_DIR=
PROXY_PID=
compose_started=0

cleanup() {
    if [[ -n "$PROXY_PID" ]]; then
        kill "$PROXY_PID" 2>/dev/null || true
        wait "$PROXY_PID" 2>/dev/null || true
    fi
    if [[ "${KEEP_CKOM_E2E:-0}" != 1 ]]; then
        if ((compose_started)); then
            "${compose[@]}" down -v --remove-orphans >/dev/null 2>&1 || true
        fi
        if [[ -n "$CERT_DIR" ]]; then
            rm -f -- "$CERT_DIR"/{ca,server,client,untrusted}.{crt,key,csr,cnf,srl} "$CERT_DIR/untrusted-ca."{crt,key,srl}
            rmdir -- "$CERT_DIR" 2>/dev/null || true
        fi
    elif [[ -n "$CERT_DIR" ]]; then
        printf 'Retained Compose project %s and certificates in %s\n' "$PROJECT_NAME" "$CERT_DIR"
    fi
    if [[ -n "$TMP_DIR" ]]; then
        rm -rf -- "$TMP_DIR"
    fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

TMP_DIR="$(mktemp -d)"
CERT_DIR="${CKOM_E2E_CERT_DIR:-$ROOT_DIR/e2e/certs}"
mkdir -p "$CERT_DIR"
chmod 700 "$CERT_DIR"
export CKOM_E2E_CERT_DIR="$CERT_DIR"
READY_FILE="$TMP_DIR/ready"
umask 077

openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj '/CN=CKOM E2E CA' \
    -keyout "$CERT_DIR/ca.key" -out "$CERT_DIR/ca.crt" >"$TMP_DIR/openssl.log" 2>&1 ||
    { cat "$TMP_DIR/openssl.log" >&2; exit 1; }

issue_leaf() {
    local name="$1" cn="$2" ca="$3" extensions="$4"
    printf '%s\n' "$extensions" >"$CERT_DIR/$name.cnf"
    openssl req -new -newkey rsa:2048 -nodes -subj "/CN=$cn" \
        -keyout "$CERT_DIR/$name.key" -out "$CERT_DIR/$name.csr" &&
    openssl x509 -req -days 2 -in "$CERT_DIR/$name.csr" \
        -CA "$CERT_DIR/$ca.crt" -CAkey "$CERT_DIR/$ca.key" -CAcreateserial \
        -extfile "$CERT_DIR/$name.cnf" -out "$CERT_DIR/$name.crt"
}

{
    issue_leaf server localhost ca $'extendedKeyUsage=serverAuth\nsubjectAltName=DNS:localhost,DNS:clickhouse,IP:127.0.0.1' &&
    issue_leaf client "$CKOM_E2E_MTLS_USER" ca 'extendedKeyUsage=clientAuth' &&
    openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj '/CN=CKOM Untrusted CA' \
        -keyout "$CERT_DIR/untrusted-ca.key" -out "$CERT_DIR/untrusted-ca.crt" &&
    issue_leaf untrusted "$CKOM_E2E_MTLS_USER" untrusted-ca 'extendedKeyUsage=clientAuth'
} >>"$TMP_DIR/openssl.log" 2>&1 || { cat "$TMP_DIR/openssl.log" >&2; exit 1; }
chmod 644 "$CERT_DIR"/{ca.crt,server.crt,server.key}
# Docker's ClickHouse user reads only the mounted CA and server credentials.

compose_started=1
"${compose[@]}" up -d --wait --wait-timeout 90 clickhouse
wait_for_clickhouse

export CKOM_E2E_HTTPS_URL="https://127.0.0.1:${CKOM_E2E_HTTPS_PORT}"
export CKOM_E2E_NATIVE_TLS_ADDR="127.0.0.1:${CKOM_E2E_NATIVE_TLS_PORT}"
export CKOM_E2E_PROXY_PREFIX=/ch CKOM_E2E_TLS_SERVER_NAME=localhost
export CKOM_E2E_TLS_CA_FILE="$CERT_DIR/ca.crt"
export CKOM_E2E_TLS_CERT_FILE="$CERT_DIR/client.crt" CKOM_E2E_TLS_KEY_FILE="$CERT_DIR/client.key"
export CKOM_E2E_TLS_UNTRUSTED_CERT_FILE="$CERT_DIR/untrusted.crt" CKOM_E2E_TLS_UNTRUSTED_KEY_FILE="$CERT_DIR/untrusted.key"

GOWORK=off CGO_ENABLED=0 go build -o "$TMP_DIR/proxy" ./e2e/proxy
"$TMP_DIR/proxy" -upstream "$CKOM_E2E_HTTPS_URL" -ca-file "$CKOM_E2E_TLS_CA_FILE" \
    -upstream-sni "$CKOM_E2E_TLS_SERVER_NAME" -prefix "$CKOM_E2E_PROXY_PREFIX" \
    -listen "127.0.0.1:${CKOM_E2E_PROXY_PORT}" -ready-file "$READY_FILE" &
PROXY_PID=$!
for ((attempt = 0; attempt < 100; attempt++)); do
    [[ -s "$READY_FILE" ]] && break
    kill -0 "$PROXY_PID" 2>/dev/null || break
    sleep 0.1
done
if [[ ! -s "$READY_FILE" ]]; then
    echo "E2E proxy did not become ready" >&2
    exit 1
fi
export CKOM_E2E_PROXY_URL="http://$(cat "$READY_FILE")"

go test -tags=e2e -v -count=1 -race -run "${CKOM_E2E_PROXY_RUN:-TestProxyAndTLS}" ./e2e/...
