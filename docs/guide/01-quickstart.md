# Quickstart: Schemas, Queries, Inserts & Reads

Install the module (requires Go 1.27+):

```bash
go get github.com/ecospec/go-ckom
```

## Schema, DDL, Joins, Reusable Columnar Insert, and 5-Tier Read

- Define tables with `schema.Define` or `schema.DefineIn(db, table, ...)` and `schema.Table[T, Cap]` (`CapPlain`, `CapMergeTree`, or `CapFinalizable`), then execute DDL directly via `ckadmin.CreateTable(tbl, true)`.
- Build queries immutably via `query.From`, `query.CTE` (auto-hoisted when referenced in `From` or `Join`), `LeftJoin` (forces `join_use_nulls = 1`), `Pipe`/`PipeWhen`, `GroupBy`, `Having`, `OrderBy`, `Limit`, and `ToSQL`.
  - Use `.EqExpr(...)` for column-to-column predicates (`a.UserID.EqExpr(b.UserID)`), whereas `.Eq(val)` binds a query parameter.
  - When self-joining or joining two tables that share the same table name across different databases (`db1.events` and `db2.events`), disambiguate at least one relation with `.As("alias")`.
  - Because `LeftJoin` forces `join_use_nulls = 1`, unmatched right-hand columns return SQL `NULL`; bind them into `cktype.Nullable[T]` or `*T` pointers (decoding `NULL` into a non-nullable scalar returns `*ckexec.DecodeError`).
- Insert with `query.InsertInto(t).BatchSpec()` + `ckexec.NewInsertBlock` or `ckexec.InsertStructs`.
  - Default `BatchSpec()` includes all writable columns and automatically skips `MATERIALIZED`, `ALIAS`, and `EPHEMERAL` columns (call `.Columns(...)` explicitly when feeding `EPHEMERAL` inputs).
  - Reuse an `InsertBlock` across batches via `ib.Commit(ctx)` followed by `ib.Reset()`.
- Read with `Scalar`, `ScanStructs` (`res.Rows`), `QueryMapped`, `ReadInto` (slice reuse), `StreamMapped` (`iter.Seq2`), `ReadBlocks` (columnar slices), or `QueryDynamic`.

```go
package guide

import (
	"context"
	"time"

	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type tradeTable struct {
	schema.Table[tradeTable, schema.CapFinalizable]
	Symbol  schema.Col[string]
	Amount  schema.Col[cktype.Decimal]
	TradeAt schema.Col[time.Time]
}

type tradeRow struct {
	Symbol  string                  `ch:"symbol"`
	Amount  cktype.Decimal          `ch:"amount"`
	TradeAt time.Time               `ch:"trade_at"`
	PrevAmt cktype.Nullable[string] `ch:"prev_amt"`
}

func DemoCRUD(ctx context.Context, drv interface {
	ckexec.Executor
	ckexec.BatchExecutor
}) ([]tradeRow, error) {
	trades := schema.DefineIn("analytics", "trades", func(t *tradeTable, d *schema.Def[schema.CapFinalizable]) {
		t.Symbol = d.Col("symbol", schema.String())
		t.Amount = d.Col("amount", schema.Decimal(20, 4))
		t.TradeAt = d.Col("trade_at", schema.DateTime64(6, "UTC"))
		d.Engine(schema.ReplacingMergeTree(t.TradeAt))
		d.OrderBy(t.Symbol, t.TradeAt)
	})
	if _, err := ckexec.Run(ctx, drv, ckadmin.CreateTable(trades, true)); err != nil {
		return nil, err
	}

	spec, err := query.InsertInto(trades).BatchSpec()
	if err != nil {
		return nil, err
	}
	ib, err := ckexec.NewInsertBlock(ctx, drv, spec)
	if err != nil {
		return nil, err
	}
	defer func() { _ = ib.Close() }()
	wSym, _ := ib.Col(trades.Symbol)
	wAmt, _ := ib.Col(trades.Amount)
	wAt, _ := ib.Col(trades.TradeAt)

	for _, sym := range []string{"BTC-USD", "ETH-USD"} {
		ib.Reset()
		wSym.AppendSlice([]string{sym})
		wAmt.AppendSlice([]cktype.Decimal{cktype.MustParseDecimal("100.5000")})
		wAt.AppendSlice([]time.Time{time.Now().UTC()})
		if err := ib.Commit(ctx); err != nil {
			return nil, err
		}
	}

	prev := trades.As("prev")
	q := query.From(schema.Final(trades)).
		LeftJoin(prev, trades.Symbol.EqExpr(prev.Symbol)).
		Select(trades.Symbol, trades.Amount, trades.TradeAt, prev.Symbol.As("prev_amt")).
		Where(trades.Amount.Gt(cktype.MustParseDecimal("0"))).
		PipeWhen(true, func(q query.Query[schema.CapFinalizable]) query.Query[schema.CapFinalizable] {
			return q.OrderBy(trades.TradeAt.Desc()).Limit(100)
		})

	res, err := ckexec.ScanStructs[tradeRow](ctx, drv, q)
	return res.Rows, err
}
```
