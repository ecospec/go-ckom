# ClickHouse E2E

Run `make e2e` with Docker Compose, Go 1.27+, and curl (or set `CKOM_E2E_EXTERNAL=1` with `CKOM_E2E_HTTP_URL` and `CKOM_E2E_NATIVE_ADDR` to target an existing disposable ClickHouse server). Set `CKOM_E2E_RUN` to a Go test regexp to filter tests.

Run `make e2e-proxy` with OpenSSL installed to test HTTPS, Native TLS, mTLS, forward CONNECT, and reverse routing under `/ch`. Set `CKOM_E2E_PROXY_RUN` to filter this suite.

## Environment manifest

Both runners source the manifest in [run.sh](run.sh):

| Variable | Default |
| --- | --- |
| `CKOM_E2E` | `1` |
| `CKOM_E2E_CLICKHOUSE_VERSION` | `latest` |
| `CKOM_E2E_HTTP_PORT`, `CKOM_E2E_NATIVE_PORT` | `18123`, `19000` |
| `CKOM_E2E_HTTP_URL`, `CKOM_E2E_NATIVE_ADDR` | `http://127.0.0.1:18123`, `127.0.0.1:19000` |
| `CKOM_E2E_DATABASE`, `CKOM_E2E_USER`, `CKOM_E2E_PASSWORD` | `ck_orm_e2e`, `e2e`, `e2e_password` |
| `CKOM_E2E_ROLE_ANALYST`, `CKOM_E2E_ROLE_AUDITOR` | `ck_orm_e2e_role_analyst`, `ck_orm_e2e_role_auditor` |
| `CKOM_E2E_ROLE_USER`, `CKOM_E2E_ROLE_PASSWORD` | `ck_orm_e2e_transport`, `ck_orm_e2e_transport_password` |
| `CKOM_E2E_MTLS_USER` | `ck_orm_e2e_mtls` |
| `CKOM_E2E_HTTPS_PORT`, `CKOM_E2E_NATIVE_TLS_PORT`, `CKOM_E2E_PROXY_PORT` | `18443`, `19440`, `13128` |

`go test -tags=e2e ./e2e/...` skips live tests when neither `CKOM_E2E=1` nor `CKOM_E2E_HTTP_URL` is set. Every test creates and drops its own uniquely named tables/databases; set `KEEP_CKOM_E2E=1` to keep Compose resources after exit.
