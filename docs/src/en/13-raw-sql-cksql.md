# Raw SQL with cksql

Use `cksql` for a ClickHouse statement or expression that is clearer in SQL or needs syntax outside the typed builder. A `ckom.Fragment` keeps trusted SQL text, checked identifiers, and parameter values in separate parts so the compiler can compose them with typed expressions and SELECT plans.

## Start with a constant template

`cksql.SQL(template, args...)` is the default way to write raw SQL. The template must be an untyped string constant. A string variable, a concatenation with one, or a `fmt.Sprintf` result does not compile, so run-time text cannot reach the template by accident. Each `?` consumes one argument, and a plain string argument is bound as a value. Pass the fragment to `ExecFragment` or `RawQueryFragment`.

## Compose SQL with `Build` and `Format`

Use these helpers when trusted SQL is assembled at run time. `cksql.Build(parts...)` concatenates its parts without inserting spaces. A plain `string` part is trusted SQL text. Use `Param(ckom.String(), value)` when a string in `Build` is data. `cksql.Format(template, args...)` takes any trusted string as its template. Like `SQL`, it treats `?` in SQL code as an interpolation slot and `??` as one literal question mark. A plain string passed to a slot is bound as a ClickHouse `String` value. Use `Raw` for trusted syntax in a slot.

Question marks inside quoted text, backticks, heredocs, and comments are copied as written. Each `?` in SQL code consumes one argument. Missing or extra arguments and unterminated tokens produce a fragment validation error when you compile or execute it.

`SQL` and `Format` can interpolate fragments, typed expressions, subqueries, and table references as structured SQL. Other supported Go values become bound parameters with inferred types. Use a typed `Param` where you need control of the ClickHouse type, such as for an ambiguous NULL or the element type of a composite value.

```go id="ch13-bound-fragment" kind="package"
package rawsql

import (
	"context"

	"github.com/ecospec/go-ckom"
	"github.com/ecospec/go-ckom/cksql"
)

func countReadings(ctx context.Context, runner ckom.Runner, database, site string) (count uint64, err error) {
	query := cksql.SQL("SELECT count() AS n FROM ? WHERE ? = ?",
		cksql.QualifiedIdentifier(database, "readings"), cksql.Identifier("site"), site)
	rows, err := runner.RawQueryFragment(ctx, query)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, err
		}
		return 0, ckom.ErrNoRows
	}
	if err := rows.ScanRow(&count); err != nil {
		return 0, err
	}
	if rows.Next() {
		return 0, ckom.ErrMultipleRows
	}
	return count, rows.Err()
}
```

## Choose an interpolation helper

| `cksql` helper | Use |
| --- | --- |
| `SQL(template, args...)` | Bind arguments into a constant template. |
| `Raw(sql)` | Embed trusted SQL verbatim. Keep external values in parameters. |
| `Identifier(name)` | Validate and quote a single identifier. |
| `QualifiedIdentifier(parts...)` | Validate and quote each segment of a path, such as `database`, `table`. |
| `Param(typ, value)` | Bind a value against a `ckom.DataType[T]`. |
| `Decimal(value, precision, scale)` | Bind a `cktype.Decimal` with a specific `Decimal(P, S)` type. Precision and scale are `uint8`. |
| `Join(sep, items...)` | Join fragments with a separator made of whitespace, commas, or parentheses. Use `Raw` for keyword tokens. |
| `Expr(fragment, typ)` | Give a fragment a typed result for a SELECT projection or expression. |
| `Bool(fragment)` | Give a fragment a Boolean result for a predicate such as `Where`. |
| `ValidateSingleStatement(stmt)` | Check the statement boundary and return normalized SQL or an error. |

The root package exposes the same primitives as `RawFragment`, `IdentifierFragment`, `QualifiedIdentifierFragment`, `TypedParamFragment`, and `JoinFragments`. `ParamFragment` infers the type of a Go value. `ExprFragment` embeds a structured `AnyExpr`. `SubqueryFragment` embeds an `AnyQuery` as a parenthesized SELECT. `RawExpr[T](fragment, typ...)` gives a fragment a Go result type and accepts at most one `DataType[T]` for SQL metadata. `RawExprWithTypeInfo[T](fragment, info)` supplies metadata from a `TypeInfo`, for example one obtained from `ParseTypeInfo`. Declaring the type helps binding and decoding. Use an explicit SQL cast if ClickHouse needs a conversion. [Expressions and functions](07-expressions-and-functions.md)

Compile the whole query after composing it. Fragments, nested SELECTs, and CTEs share one collector that assigns `{orm_paramN:Type}` placeholders to automatic parameters. The collected values and types appear in `CompiledQuery.Params`, `ParamTypes`, and `HTTPParams`. Leave the `orm_param` prefix to the compiler. Binding a value or quoting an identifier keeps it out of the trusted SQL text. [Errors and security](18-errors-and-security.md)

## Check the statement boundary

The single-statement lexer scans SQL code for semicolon terminators. It skips semicolons inside single or double quotes, backticks, `--` and `#` line comments, nested `/* ... */` block comments, and `$tag$...$tag$` or `$$...$$` heredocs. Quotes can contain backslash escapes and doubled delimiters. Heredoc closing delimiters must match exactly.

Trailing semicolons are removed and outer whitespace is trimmed. After the first code-level semicolon, only whitespace, comments, and more terminators are allowed. Empty or comment-only input, unterminated quotes, block comments or heredocs, and multiple statements return errors. Boundary validation leaves SQL grammar and permissions to ClickHouse.

## Execute with the format and parameters you need

`Client` and `Session` expose `ExecFragment` for commands and `RawQueryFragment` for rows. The methods that take a string, `Exec`, `ExecRaw`, `QueryRaw`, and `QueryColumnMetadata`, send it as trusted SQL. Never build that string from request data. Use `ExecRaw` with a string when you need the `ExecResult`, including the raw response body on HTTP. `QueryRaw` takes a string and returns `*RawRows` for structured decoding. `Command`, `CommandFragment`, and `RawQuery` are deprecated aliases for `Exec`, `ExecFragment`, and `QueryRaw`.

| API | Format behavior |
| --- | --- |
| `QueryRaw` or `RawQueryFragment` over HTTP | Accepts `JSON`, `JSONEachRow`, and `Native` through `WithExecFormat`. The client's initial default is `JSON`. The other two formats stream records or blocks. |
| Query over Native TCP | Uses `Native`. An explicit incompatible format fails validation. |
| `ExecRaw` over HTTP | Returns `ExecResult.Body` as bytes. Set a ClickHouse output format such as `CSV` with `WithExecFormat("CSV")` for a query you want to read as raw bytes. |

Use `WithExecParams(map[string]any{...})` with authored placeholders like `{site:String}` and unprefixed keys such as `site`. The client infers parameter types for encoding. Use `WithTypedExecParam(name, typeInfo, value)` to encode against an explicit type and keep it aligned with the placeholder's declaration. For a `time.Time` bound to an authored `DateTime` or `DateTime64` placeholder, use a UTC type to preserve the intended instant. [Scanning and streaming](10-scanning-and-streaming.md)

```go id="ch13-export-csv" kind="package"
package exports

import (
	"context"

	"github.com/ecospec/go-ckom"
)

func exportSite(ctx context.Context, httpClient *ckom.Client, site string, minID uint64) ([]byte, error) {
	result, err := httpClient.ExecRaw(ctx,
		"SELECT id, site FROM readings WHERE site = {site:String} AND id >= {min_id:UInt64} ORDER BY id",
		ckom.WithExecFormat("CSV"),
		ckom.WithExecParams(map[string]any{"site": site}),
		ckom.WithTypedExecParam("min_id", ckom.UInt64().TypeInfo(), minID),
	)
	if err != nil {
		return nil, err
	}
	return result.Body, nil
}
```
