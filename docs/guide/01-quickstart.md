# Quickstart: Schemas, Queries, Inserts & Reads

Install the module (requires Go 1.27+):

```bash
go get github.com/ecospec/go-ckom
```

## Schema, Query, Columnar Insert, and 5-Tier Read

- Define tables with `schema.Define` and `schema.Table[T, Cap]` (`CapPlain`, `CapMergeTree`, or `CapFinalizable`).
- Build queries immutably via `query.From`, `CTE`, `LeftJoin` (automatically forces `join_use_nulls = 1`), `Pipe`/`PipeWhen`, `GroupBy`, `Having`, `OrderBy`, `Limit`, and `ToSQL`.
- Insert with `query.InsertInto(t).BatchSpec()` + `ckexec.NewInsertBlock` (zero-copy single-slice `AppendSlice` fast path) or `ckexec.InsertStructs`.
- Read with `Scalar`, `ScanStructs`, `QueryMapped`, `ReadInto` (buffer reuse), `StreamMapped` (Go `iter.Seq2`), `ReadBlocks` (columnar slices), or `QueryDynamic`.

```go
package guide

import (
	"context"
	"time"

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
	Symbol  string         `ch:"symbol"`
	Amount  cktype.Decimal `ch:"amount"`
	TradeAt time.Time      `ch:"trade_at"`
}

func DemoCRUD(ctx context.Context, drv interface {
	ckexec.Executor
	ckexec.BatchExecutor
}) ([]tradeRow, error) {
	trades := schema.Define("trades", func(t *tradeTable, d *schema.Def[schema.CapFinalizable]) {
		t.Symbol = d.Col("symbol", schema.String())
		t.Amount = d.Col("amount", schema.Decimal(20, 4))
		t.TradeAt = d.Col("trade_at", schema.DateTime64(6, "UTC"))
		d.Engine(schema.ReplacingMergeTree(t.TradeAt))
		d.OrderBy(t.Symbol, t.TradeAt)
	})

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
	wSym.AppendSlice([]string{"BTC-USD"})
	wAmt.AppendSlice([]cktype.Decimal{cktype.MustParseDecimal("100.5000")})
	wAt.AppendSlice([]time.Time{time.Now().UTC()})
	if err := ib.Commit(ctx); err != nil {
		return nil, err
	}

	q := query.From(schema.Final(trades)).
		Select(trades.Symbol, trades.Amount, trades.TradeAt).
		Where(trades.Amount.Gt(cktype.MustParseDecimal("0"))).
		PipeWhen(true, func(q query.Query[schema.CapFinalizable]) query.Query[schema.CapFinalizable] {
			return q.OrderBy(trades.TradeAt.Desc()).Limit(100)
		})

	rp := ckexec.Bind(func(b *ckexec.Binder[tradeRow], r *tradeRow) {
		b.Bind(trades.Symbol, &r.Symbol)
		b.Bind(trades.Amount, &r.Amount)
		b.Bind(trades.TradeAt, &r.TradeAt)
	})
	var dst []tradeRow
	_, err = ckexec.ReadInto(ctx, drv, q, rp, &dst)
	return dst, err
}
```
