# Documentation style and maintenance

English is the source for the README and reference. Keep the Simplified Chinese (`zh-hans`) translation current with it. Use this guide when editing either language.

## Layout

| Path from the repository root | Role |
| --- | --- |
| `README.md`, `README.zh-CN.md` | English and Simplified Chinese entry points with installation, runnable v2 quickstarts, and navigation |
| `docs/architecture.md` | v2 layered architecture decisions, dependency boundaries, and verification evidence |
| `docs/src/en/01-*.md` through `20-*.md` | Canonical English chapters in numeric order |
| `docs/src/zh-hans/01-*.md` through `20-*.md` | Simplified Chinese chapters with matching filenames and order |
| `docs/reference.md`, `docs/zh-hans/reference.md` | Generated full English and Simplified Chinese references |
| `docs/reference/01-*.md` through `20-*.md` | Generated English chapter pages |
| `docs/api.md` | Generated v2 public API reference across all layers and `contrib/` submodules (preserving Go 1.27 generic method type parameters) |
| `docs/examples/index.md` | Generated catalog and captured SQL from `examples/<dir>/` |
| `docs/llms.txt`, `docs/llms-full.txt` | Generated English index and full bundle for coding agents |

Edit the source README, architecture record, chapter, or runnable example that owns the material. Regenerate derived files with `cmd/docgen`.

## Voice and accuracy

- Write as one developer talking to another. Start with the operation or decision. Use short sentences, concrete verbs, and realistic examples. Omit promotional copy, filler, and emoji.
- State caveats where they affect the operation. Name the transport, server release, settings, or format when support depends on them. Distinguish the compatibility contract, the versions exercised by live tests, and the conditions of a benchmark.
- Check API names, signatures, option types, and errors with `go doc -all` and the current source. Compile examples against the local checkout. Verify CLI flags in the command source or `--help`.
- Explicitly spell out method type parameters when documenting Go 1.27 concrete generic methods (for example, `Query[C].Pipe[A any]`, `Expr[T].Cast[U any]`, `(*Def[C]).Col[T any]`, `(*InsertBlock).Col[T any]`, and `(*Binder[R]).Bind[T any]`) so readers see that they are compile-time type-checked with zero `any` boxing.
- Use exact identifiers and paths in backticks. Prefer captured statements from runnable examples when documenting SQL, parameter values, or settings.

## Go fences

Every top-level `go` fence in authored documentation carries a double-quoted `id` and `kind`. Use `kind="program"` for a complete `package main` with `func main()` and `kind="package"` for a self-contained package with a name other than `main`.

Use stable, unique IDs in canonical English content. Prefix chapter IDs with `chNN-`, such as `ch01-verify`, README IDs with `readme-`, and architecture IDs with `arch-`. The corresponding translation uses the same IDs.

````markdown
```go id="ch01-hello" kind="program"
package main

import "fmt"

func main() {
	fmt.Println("ClickHouse")
}
```
````

Each fence builds on its own in a temporary module with `GOWORK=off`, using a `replace` for the go-ckom root module. Import only the Go standard library and public packages in the root module (`cktype`, `expr`, `schema`, `query`, `cksql`, `ckadmin`, `ckexec`, `ckexec/native`, `ckexec/ckhttp`, `ckexec/stdsql`, `ckexec/ckotel`). Keep `internal/` imports, `contrib/*` submodules, and all other external module imports out of `go` fences. Use `text` for pseudocode, diagrams, or code that uses a separate dependency-bearing submodule (`contrib/otel`, `contrib/clickhousev2`, `contrib/chgo`), `sh` for commands, and `sql` for ClickHouse SQL. Show fence syntax inside an outer fence of four backticks with the `markdown` language tag.

## Captured examples

Put this marker on its own line outside any fence. Use the exact directory basename from `examples/`.

```markdown
<!-- docgen:example name="decimal-sum" -->
```

The example must have a runnable `main.go` and support `-capture-json`. `cmd/docgen` runs it in capture mode and expands the marker into a source link and the recorded SQL, parameters, settings, and format. Keep the marker identical in both languages. Update the runnable example to change the captured statements. [Decimal sum example](../../examples/decimal-sum/README.md)

## Links and rebasing

Write each relative link from the directory containing the source file. For the architecture record, use `docs/architecture.md` from the root README, `architecture.md` from `docs/reference.md`, and `../../architecture.md` from a chapter in `docs/src/en/` or `docs/src/zh-hans/`.

Link to adjacent source chapters by filename. `cmd/docgen` maps English chapter targets to their generated pages and rebases other relative paths from the output directory. Keep fragments and query strings on the original target. Use `#anchor` for a heading in the same file. Write chapter links and anchors against actual source targets and verify the generated links from each output location. HTTP(S) URLs and links in code fences retain their literal form.

## Simplified Chinese parity

Translate prose, headings, link labels, and explanatory table cells into natural Simplified Chinese. Keep heading levels and order, list order, and table columns aligned with English. Carry over the same constraints and caveats. Keep code fences byte-identical, including fence attributes, whitespace, and comments. Preserve inline code, example markers, link targets, anchor fragments, and paths byte for byte. The root language switch uses the reciprocal README link.

Place one `<!-- src:<en-relpath>:<sha8> -->` marker before the first H2 in each Chinese source, including `README.zh-CN.md`. `<en-relpath>` is the repo-relative English path, such as `README.md` or `docs/src/en/01-installation.md`. `<sha8>` is the first eight lowercase hexadecimal digits of the SHA-256 of the entire English file after converting CRLF to LF and trimming leading and trailing whitespace. Refresh the hash after updating the translation. `--check-i18n` reports the expected hash for stale files and checks the ordered Go IDs and example markers.

| Keep this spelling | Use this term when explaining it in Chinese |
| --- | --- |
| `go-ckom` | Go 的 ClickHouse SQL 构建器与模块化执行工具库 |
| `cktype` | ClickHouse 精确 Go 值类型 |
| `expr` | 类型化表达式、函数与聚合 |
| `schema` | 表模式、引擎能力与类型描述符 |
| `query` | 不可变查询构建器与编译计划 |
| `cksql` | 常量与嵌入 SQL 模板 |
| `ckadmin` | 纯编译运维与变更语句 |
| `ckexec` | 开放执行契约与读写栈 |
| `ckexec/native` | 内置零依赖 Native TCP 驱动 |
| `ckexec/ckhttp` | 内置零依赖 HTTP(S) 驱动 |
| `ckexec/stdsql` | `database/sql` 双向适配层 |
| `ckexec/ckotel` | 零依赖 W3C 追踪与 OTel 语义契约 |
| `contrib/otel` | OpenTelemetry Go SDK 独立桥接模块 |
| `contrib/clickhousev2` | `clickhouse-go/v2` 独立驱动桥接模块 |
| `contrib/chgo` | `ch-go` 独立驱动桥接模块 |
| `ckgen` | 可选模式代码生成器 |
| `docgen` | 文档与 API 参考生成工具 |

Keep ClickHouse type names, Go API identifiers, settings, errors, and file names in their original spelling. Translate ordinary terms consistently, for example query as 查询, session as 会话, transaction as 事务, and temporary table as 临时表.

## Verify changes

Run these commands from the repository root with `GOWORK=off`. `--write` regenerates the artifacts. `--check` detects generated output drift, `--check-i18n` checks translation parity, and `go test ./docs/...` runs the documentation tests. `make docs-check` runs all three read-only checks.

```sh
GOWORK=off go run ./cmd/docgen --write
GOWORK=off go run ./cmd/docgen --check
GOWORK=off go run ./cmd/docgen --check-i18n
GOWORK=off go test -count=1 -race ./cmd/docgen/... ./docs/...
make docs-check
```
