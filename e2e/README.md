# ClickHouse E2E

Run `make e2e` with Docker Compose, Go 1.27 or later, and curl. It starts ClickHouse 26.3, checks that both published endpoints are reachable, and runs the race-enabled dataset smoke test over HTTP and Native TCP. Then it reuses the seeded data for the full tagged suite. Set `CKOM_E2E_RUN` to a Go test regexp to filter the second pass.

Run `make e2e-proxy` with OpenSSL installed to add HTTPS, Native TLS, and the local Go proxy. The proxy smoke covers verified TLS, client-certificate authentication, rejection of an untrusted client certificate, forward CONNECT, and reverse routing under `/ch`. Set `CKOM_E2E_PROXY_RUN` to filter this suite. The proxy listens on loopback by default and accepts CONNECT targets from its callers.

## Environment manifest

Both runners use the same manifest in [run.sh](run.sh). Compose and the Go tests take their credentials from that manifest.

| Variable | Default |
| --- | --- |
| `CKOM_E2E` | `1` in both runners |
| `CKOM_E2E_PROJECT` | `ckom-e2e` for the base run. The proxy runner sets it from `CKOM_E2E_PROXY_PROJECT` (default `ckom-proxy-e2e`). |
| `CKOM_E2E_CLICKHOUSE_VERSION` | `26.3` |
| `CKOM_E2E_HTTP_PORT`, `CKOM_E2E_NATIVE_PORT` | `18123`, `19000` |
| `CKOM_E2E_HTTP_URL`, `CKOM_E2E_NATIVE_ADDR` | `http://127.0.0.1:18123`, `127.0.0.1:19000`, derived from the ports |
| `CKOM_E2E_DATABASE`, `CKOM_E2E_USER`, `CKOM_E2E_PASSWORD` | `ck_orm_e2e`, `e2e`, `e2e_password` |
| `CKOM_E2E_ROLE_ANALYST`, `CKOM_E2E_ROLE_AUDITOR` | `ck_orm_e2e_role_analyst`, `ck_orm_e2e_role_auditor` |
| `CKOM_E2E_ROLE_USER`, `CKOM_E2E_ROLE_PASSWORD` | `ck_orm_e2e_transport`, `ck_orm_e2e_transport_password` |
| `CKOM_E2E_MTLS_USER` | `ck_orm_e2e_mtls` |
| `CKOM_E2E_HTTPS_PORT`, `CKOM_E2E_NATIVE_TLS_PORT`, `CKOM_E2E_PROXY_PORT` | `18443`, `19440`, `13128` |

The proxy runner exports `CKOM_E2E_HTTPS_URL`, `CKOM_E2E_NATIVE_TLS_ADDR`, `CKOM_E2E_PROXY_URL`, and `CKOM_E2E_PROXY_PREFIX`. It supplies the temporary certificate paths in `CKOM_E2E_TLS_CA_FILE`, `CKOM_E2E_TLS_CERT_FILE`, `CKOM_E2E_TLS_KEY_FILE`, `CKOM_E2E_TLS_UNTRUSTED_CERT_FILE`, and `CKOM_E2E_TLS_UNTRUSTED_KEY_FILE`. The certificates use `CKOM_E2E_TLS_SERVER_NAME=localhost` for server verification. The runners share the default HTTP and Native ports. Override those ports and use distinct project names for concurrent runs.

Each runner removes its Compose project and volumes on exit. Set `KEEP_CKOM_E2E=1` to retain ClickHouse for inspection. The proxy runner generates ephemeral certificates in `e2e/certs/` (or `CKOM_E2E_CERT_DIR`), retains them when `KEEP_CKOM_E2E=1`, and removes them on normal exit. The host proxy, its binary, and its readiness file are removed on exit in either mode. To remove a retained proxy project, run `docker compose -p ckom-proxy-e2e -f e2e/docker-compose.yml -f e2e/docker-compose.proxy.yml down -v --remove-orphans` with any project or port overrides used for the run, then delete `e2e/certs/`.

## Go test helpers

`go test -tags=e2e ./e2e/...` skips live tests when neither `CKOM_E2E=1` nor `CKOM_E2E_HTTP_URL` is present. To use an existing disposable ClickHouse instance, set the HTTP URL, Native address, database, user, and password in the manifest. **Seeding drops and recreates the configured database.** `CKOM_E2E_SKIP_SEED=1` reuses it if `users` has 5,000 rows.

- `TestMain` verifies both connections and records the server version, baseline settings, and feature probes in `e2eCapabilities` before seeding.
- `forEachTransport` runs a test over HTTP and Native. Client constructors accept `ckom.Option` overrides and register cleanup. Plain HTTP tests skip proxy cases through `skipIfNoProxy`.
- The seeded table handles expose a typed `.Table` and bound columns. For example, use `ckom.From(usersTable.Table).Where(ckom.Eq(usersTable.ID, 1))`. `datasetCounts` holds the expected counts for the six bulk fixtures.
- `uniqueTempName` gives mutable cases independent names. `waitQueryLog` polls for a terminal record by query ID. `assertProtectedCanary` checks the shared user count and Alice row.
