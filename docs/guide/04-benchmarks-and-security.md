# Security Invariants & Benchmarks

## Security Invariants

- **SEC-001 (Single Statement)**: `sqllex.ValidateSingleStatement` rejects multi-statement smuggling, NUL bytes, invalid UTF-8, and unterminated quotes/comments/heredocs before execution.
- **SEC-002 (Parameterized Queries)**: user values are always transmitted as typed query parameters (`{ckp_1:Type}`) or validated FieldDump literals (`ch-go#1198`); `cksql.SQL` enforces compile-time string literal templates (or `cksql.Embed` for `embed.FS`).
- **SEC-005 (Sanitized Errors & Logs)**: `ckexec.Error.Error()` never leaks raw ClickHouse server messages or SQL literals by default (server details remain accessible via `ce.Exception`); `ckexec.RedactDiagnostic` scrubs credentials, bearer tokens, and passwords in plugins.

## Verification & Benchmarks

```bash
make check-deps && make check-dag && make docs-check
make test
make lint

# Offline micro-benchmarks (e2e/bench)
(cd e2e/bench && GOWORK=off go test -run='^$' -bench=BenchmarkOffline -benchmem -benchtime=500ms .)

# Live ClickHouse 26.3 E2E & 100k-row benchmarks (external endpoint)
CKOM_E2E=1 CKOM_E2E_EXTERNAL=1 CKOM_E2E_HTTP_URL=http://host:8123 CKOM_E2E_NATIVE_ADDR=host:9000 make test-e2e
(cd e2e/bench && CKOM_BENCH_HTTP_URL=http://host:8123 CKOM_BENCH_NATIVE_ADDR=host:9000 \
  GOWORK=off go test -run='^$' -bench='BenchmarkLive(Write|Read)100k' -benchmem -benchtime=1x .)
```
