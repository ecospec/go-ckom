package bench_test

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

const amountText = "12345.6789"

type (
	benchmarkRow struct {
		ID        uint64         `ch:"id"`
		Label     string         `ch:"label"`
		Flags     []uint8        `ch:"flags"`
		CreatedAt time.Time      `ch:"created_at"`
		Amount    cktype.Decimal `ch:"amount"`
	}
	benchmarkInputs struct {
		id        []uint64
		label     []string
		flags     [][]uint8
		createdAt []time.Time
		amount    []cktype.Decimal
	}
	offlineOrdersTable struct {
		schema.Table[offlineOrdersTable, schema.CapMergeTree]
		ID        schema.Col[uint64]
		Label     schema.Col[string]
		Flags     schema.Col[[]uint8]
		CreatedAt schema.Col[time.Time]
		Amount    schema.Col[cktype.Decimal]
	}
	offlineCustomersTable struct {
		schema.Table[offlineCustomersTable, schema.CapPlain]
		ID      schema.Col[uint64]
		Segment schema.Col[string]
	}
	memDriver struct {
		blk  *ckexec.MemBlock
		sent bool
	}
)

var (
	decimalSink    cktype.Decimal
	binarySink     []byte
	stringSink     string
	planSink       query.CompiledPlan
	insertSpecSink query.InsertSpec
	int64Sink      int64
)

func newInputs(n int) benchmarkInputs {
	in := benchmarkInputs{make([]uint64, n), make([]string, n), make([][]uint8, n), make([]time.Time, n), make([]cktype.Decimal, n)}
	flags, ts, amt := []uint8{1, 2, 255}, time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC), cktype.MustParseDecimal(amountText)
	for i := range n {
		in.id[i], in.label[i], in.flags[i], in.createdAt[i], in.amount[i] = uint64(i), "bench-"+strconv.Itoa(i), flags, ts, amt
	}
	return in
}
func newOfflineOrdersTable(name string) offlineOrdersTable {
	return schema.Define(name, func(t *offlineOrdersTable, d *schema.Def[schema.CapMergeTree]) {
		t.ID, t.Label, t.Flags, t.CreatedAt, t.Amount = d.Col("id", schema.UInt64()), d.Col("label", schema.String()), d.Col("flags", schema.Array(schema.UInt8())), d.Col("created_at", schema.DateTime("UTC")), d.Col("amount", schema.Decimal(18, 4))
		d.Engine(schema.MergeTree())
		d.OrderBy(t.ID)
	})
}

func (d *memDriver) NextBlock(context.Context) (ckexec.ColumnBlock, error) {
	if d.sent {
		return nil, io.EOF
	}
	d.sent = true
	return d.blk, nil
}
func (*memDriver) Totals() (ckexec.ColumnBlock, bool) { return nil, false }
func (d *memDriver) Stats() ckexec.QueryStats {
	return ckexec.QueryStats{Rows: uint64(d.blk.Rows()), BlocksRead: 1}
}
func (*memDriver) Close() error { return nil }
func (*memDriver) Capabilities() ckexec.DriverCap {
	return ckexec.CapStreaming | ckexec.CapColumnarBatch
}
func (*memDriver) CompileTarget() query.CompileTarget { return query.DefaultTarget() }
func (d *memDriver) QueryBlocks(context.Context, query.CompiledPlan, ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	d.sent = false
	return d, nil
}
func (*memDriver) ExecPlan(context.Context, query.CompiledPlan, ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	return ckexec.ExecSummary{}, nil
}
func (d *memDriver) OpenInsert(context.Context, query.InsertSpec, ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	return d, nil
}
func (*memDriver) AppendColumnSlice(int, any) error { return nil }
func (*memDriver) Flush(context.Context) error      { return nil }
func (*memDriver) Reset()                           {}
func (*memDriver) Commit(context.Context) error     { return nil }
func (*memDriver) Abort(context.Context) error      { return nil }
func errOnly[T any](_ T, err error) error           { return err }

func BenchmarkOfflineDecimalParse(b *testing.B) {
	left, right, spec := cktype.MustParseDecimal(amountText), cktype.MustParseDecimal("-2345.6701"), mustB(cktype.NewDecimalSpec(18, 4))(b)
	b.Run("Parse", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			decimalSink = mustB(cktype.ParseDecimal(amountText))(b)
		}
	})
	b.Run("Add", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			decimalSink = mustB(left.Add(right))(b)
		}
	})
	b.Run("AppendBinary", func(b *testing.B) {
		buf := make([]byte, 0, 8)
		b.ReportAllocs()
		for b.Loop() {
			binarySink = mustB(spec.AppendBinary(buf[:0], left))(b)
		}
	})
}

func BenchmarkOfflineSQLCompile(b *testing.B) {
	orders := newOfflineOrdersTable("orders")
	customers := schema.Define("customers", func(t *offlineCustomersTable, d *schema.Def[schema.CapPlain]) {
		t.ID, t.Segment = d.Col("id", schema.UInt64()), d.Col("segment", schema.String())
		d.Engine(schema.Memory())
	})
	zero, amount, ts, flags := cktype.MustParseDecimal("0.0000"), cktype.MustParseDecimal(amountText), time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC), []uint8{1, 2, 255}
	b.Run("SchemaDefine", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			stringSink = mustB(newOfflineOrdersTable("orders").CreateDDL())(b)
		}
	})
	b.Run("SelectCTEJoin", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			net := expr.Sum(orders.Amount).As("net")
			recent := query.CTE("recent_orders", query.From(orders).Select(orders.ID, net).Where(orders.Amount.Gt(zero)).GroupBy(orders.ID))
			group, total := expr.Nullable(customers.Segment).As("segment"), expr.Sum(recent.Col(net))
			planSink = mustB(query.FromCTE(recent).LeftJoin(customers, recent.Col(orders.ID).EqExpr(customers.ID)).Select(group, total.As("total")).GroupBy(group).Having(total.Gt(zero)).OrderBy(total.Desc()).ToSQL())(b)
		}
	})
	b.Run("InsertValues", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			planSink = mustB(query.InsertInto(orders).Columns(orders.ID, orders.Label, orders.Flags, orders.CreatedAt, orders.Amount).Row(
				orders.ID.Set(42), orders.Label.Set("bench-42"), orders.Flags.Set(flags), orders.CreatedAt.Set(ts), orders.Amount.Set(amount),
			).ToSQL())(b)
		}
	})
	b.Run("InsertBatchSpec", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			insertSpecSink = mustB(query.InsertInto(orders).Columns(orders.ID, orders.Label, orders.Flags, orders.CreatedAt, orders.Amount).BatchSpec())(b)
		}
	})
	b.Run("CKSQL", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			planSink = mustB(cksql.SQL("SELECT ?, sum(?) FROM ? WHERE ? > ? GROUP BY ?", orders.ID, orders.Amount, orders, orders.Amount, cksql.Param(schema.Decimal(18, 4), zero), orders.ID).ToSQL())(b)
		}
	})
}

func BenchmarkOfflineMemBlockDecode(b *testing.B) {
	t, in := newOfflineOrdersTable("offline_mem"), newInputs(1024)
	drv := &memDriver{blk: &ckexec.MemBlock{RowCount: len(in.id), Cols: []*ckexec.MemColumn{
		{ColInfo: ckexec.ColumnInfo{Name: "id", Type: "UInt64"}, Slice: in.id},
		{ColInfo: ckexec.ColumnInfo{Name: "label", Type: "String"}, Slice: in.label},
		{ColInfo: ckexec.ColumnInfo{Name: "flags", Type: "Array(UInt8)"}, Slice: in.flags},
		{ColInfo: ckexec.ColumnInfo{Name: "created_at", Type: "DateTime('UTC')"}, Slice: in.createdAt},
		{ColInfo: ckexec.ColumnInfo{Name: "amount", Type: "Decimal(18, 4)"}, Slice: in.amount},
	}}}
	plan := mustB(query.From(t).Select(t.ID, t.Label, t.Flags, t.CreatedAt, t.Amount).ToSQL())(b)
	rp := ckexec.Bind(func(bd *ckexec.Binder[benchmarkRow], r *benchmarkRow) {
		bd.Bind(t.ID, &r.ID)
		bd.Bind(t.Label, &r.Label)
		bd.Bind(t.Flags, &r.Flags)
		bd.Bind(t.CreatedAt, &r.CreatedAt)
		bd.Bind(t.Amount, &r.Amount)
	})
	check(b, rp.Err())
	verify := func(b *testing.B, rows []benchmarkRow) {
		checkCount(b, len(rows), len(in.id))
		for i, r := range rows {
			if r.ID != in.id[i] || r.Label != in.label[i] || !slices.Equal(r.Flags, in.flags[i]) || !r.CreatedAt.Equal(in.createdAt[i]) || !r.Amount.Equal(in.amount[i]) {
				b.Fatalf("row %d mismatch: %+v", i, r)
			}
		}
	}
	b.Run("ReadInto", func(b *testing.B) {
		ctx, dst := b.Context(), make([]benchmarkRow, 0, len(in.id))
		b.ReportAllocs()
		for b.Loop() {
			check(b, errOnly(ckexec.ReadInto(ctx, drv, plan, rp, &dst)))
			checkCount(b, len(dst), len(in.id))
		}
		reportRows(b, len(in.id))
		verify(b, dst)
	})
	b.Run("ScanStructs", func(b *testing.B) {
		ctx := b.Context()
		var res ckexec.Result[benchmarkRow]
		b.ReportAllocs()
		for b.Loop() {
			res = mustB(ckexec.ScanStructs[benchmarkRow](ctx, drv, plan))(b)
			checkCount(b, len(res.Rows), len(in.id))
		}
		reportRows(b, len(in.id))
		verify(b, res.Rows)
	})
	b.Run("ReadBlocks", func(b *testing.B) {
		ctx := b.Context()
		b.ReportAllocs()
		for b.Loop() {
			var sum uint64
			check(b, errOnly(ckexec.ReadBlocks(ctx, drv, plan, func(blk ckexec.ColumnBlock) error {
				ids, ok1 := ckexec.ColSlice(blk, t.ID)
				if !ok1 || !colOK(blk, t.Label) || !colOK(blk, t.Flags) || !colOK(blk, t.CreatedAt) || !colOK(blk, t.Amount) {
					return fmt.Errorf("missing slice")
				}
				for _, id := range ids {
					sum += id
				}
				return nil
			})))
			int64Sink = int64(sum)
		}
		reportRows(b, len(in.id))
	})
}

func BenchmarkOfflineInsertBlockReuse(b *testing.B) {
	in, t := newInputs(10_000), newOfflineOrdersTable("offline_batch")
	spec := mustB(query.InsertInto(t).Columns(t.ID, t.Label, t.Flags, t.CreatedAt, t.Amount).BatchSpec())(b)
	b.Run("SliceReuse", func(b *testing.B) {
		ctx, ib := b.Context(), mustB(ckexec.NewInsertBlock(b.Context(), &memDriver{}, spec))(b)
		defer func() { check(b, ib.Close()) }()
		w1, w2, w3, w4, w5 := mustB(ib.Col(t.ID))(b), mustB(ib.Col(t.Label))(b), mustB(ib.Col(t.Flags))(b), mustB(ib.Col(t.CreatedAt))(b), mustB(ib.Col(t.Amount))(b)
		op := func() {
			w1.AppendSlice(in.id)
			w2.AppendSlice(in.label)
			w3.AppendSlice(in.flags)
			w4.AppendSlice(in.createdAt)
			w5.AppendSlice(in.amount)
			checkCount(b, ib.Rows(), len(in.id))
			check(b, ib.Flush(ctx))
		}
		op()
		measureRows(b, len(in.id), op)
	})
}
