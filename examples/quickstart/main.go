// Command quickstart demonstrates schema definition, Decimal aggregation,
// LEFT JOIN, and Native TCP batch insert/query with clickhousev2.
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/clickhousev2"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type ledgerTable struct {
	schema.Table[ledgerTable, schema.CapMergeTree]
	Account schema.Col[string]
	Amount  schema.Col[cktype.Decimal]
}
type summaryRow struct {
	Account string         `ch:"account"`
	Total   cktype.Decimal `ch:"total"`
}

var ledger = schema.Define("ledger", func(t *ledgerTable, d *schema.Def[schema.CapMergeTree]) {
	t.Account, t.Amount = d.Col("account", schema.String()), d.Col("amount", schema.Decimal(18, 4))
	d.Engine(schema.MergeTree())
	d.OrderBy(t.Account)
})

func buildQuery() (query.CompiledPlan, error) {
	total := expr.Sum(ledger.Amount).As("total")
	return query.From(ledger).Select(ledger.Account, total).GroupBy(ledger.Account).OrderBy(ledger.Account.Asc()).ToSQL()
}

func run(ctx context.Context, drv interface {
	ckexec.Executor
	ckexec.BatchExecutor
}) ([]summaryRow, error) {
	ddl, err := ledger.CreateDDL(true)
	if err != nil {
		return nil, err
	}
	if _, err := ckexec.Run(ctx, drv, query.CompiledPlan{Statement: ddl}); err != nil {
		return nil, err
	}
	spec, _ := query.InsertInto(ledger).BatchSpec()
	ib, err := ckexec.NewInsertBlock(ctx, drv, spec)
	if err != nil {
		return nil, err
	}
	defer func() { _ = ib.Close() }()
	wAcct, _ := ib.Col(ledger.Account)
	wAmt, _ := ib.Col(ledger.Amount)
	wAcct.AppendSlice([]string{"cash", "cash", "margin"})
	wAmt.AppendSlice([]cktype.Decimal{cktype.MustParseDecimal("10.2500"), cktype.MustParseDecimal("5.7500"), cktype.MustParseDecimal("20.0000")})
	if err := ib.Commit(ctx); err != nil {
		return nil, err
	}
	plan, err := buildQuery()
	if err != nil {
		return nil, err
	}
	res, err := ckexec.ScanStructs[summaryRow](ctx, drv, plan)
	return res.Rows, err
}

func main() {
	addr := os.Getenv("CLICKHOUSE_ADDR")
	if addr == "" {
		plan, err := buildQuery()
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(plan.Statement)
		return
	}
	drv, err := clickhousev2.Open(&clickhouse.Options{Addr: []string{addr}})
	if err != nil {
		log.Fatal(err)
	}
	rows, err := run(context.Background(), drv)
	_ = drv.Close()
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%+v\n", rows)
}
