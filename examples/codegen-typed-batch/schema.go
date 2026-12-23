package main

import (
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/schema"
)

type ordersTable struct {
	schema.Table[ordersTable, schema.CapMergeTree]
	ID           schema.Col[uint64]
	Quantity     schema.Col[uint32]
	Amount       schema.Col[cktype.Decimal]
	CreatedAt    schema.Col[time.Time]
	Channel      schema.Col[string]
	ChannelUpper schema.ComputedCol[string]
}

var orders = schema.Define("ckom_example_codegen_orders", func(t *ordersTable, d *schema.Def[schema.CapMergeTree]) {
	d.Engine(schema.MergeTree())
	t.ID = d.Col("id", schema.UInt64())
	t.Quantity = d.Col("quantity", schema.UInt32(), schema.Default(expr.Lit(schema.UInt32(), uint32(2))))
	t.Amount = d.Col("amount", schema.Decimal(18, 2))
	t.CreatedAt = d.Col("created_at", schema.DateTime64(3, "UTC"))
	t.Channel = d.Col("channel", schema.LowCardinality(schema.String()))
	t.ChannelUpper = d.Materialized("channel_upper", schema.String(), expr.Upper(t.Channel))
	d.OrderBy(t.ID)
})
