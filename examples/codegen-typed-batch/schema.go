package main

import (
	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/fn"
)

//go:generate go run ../../cmd/ckgen -out generated_schema_gen.go -tags ckgen

var (
	ordersBuilder = ckom.NewTableBuilder("ckom_example_codegen_orders", ckom.NewMergeTree())
	orderID       = ckom.AddColumn(ordersBuilder, ckom.Column("id", ckom.UInt64()).Key("ID").RequiredOnInsert())
	quantity      = ckom.AddColumn(ordersBuilder, ckom.Column("quantity", ckom.UInt32()).Default(2))
	amount        = ckom.AddColumn(ordersBuilder, ckom.Column("amount", ckom.Decimal(18, 2)))
	createdAt     = ckom.AddColumn(ordersBuilder, ckom.Column("created_at", ckom.DateTime64(3, "UTC")))
	channel       = ckom.AddColumn(ordersBuilder, ckom.Column("channel", ckom.LowCardinality(ckom.String())))
	channelUpper  = ckom.AddColumn(ordersBuilder, ckom.Column("channel_upper", ckom.String()).Materialized(fn.Upper(channel)))
	orders        = ordersBuilder.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{orderID}})
)
