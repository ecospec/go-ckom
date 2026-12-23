package bench_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

const (
	amountText = "12345.6789"
	timeText   = "2025-01-02 03:04:05"
)

type benchmarkRow struct {
	ID        uint64         `ch:"id"`
	Label     string         `ch:"label"`
	Flags     []uint8        `ch:"flags"`
	CreatedAt time.Time      `ch:"created_at"`
	Amount    cktype.Decimal `ch:"amount"`
}

func bindBenchmarkRow(t offlineOrdersTable) *ckexec.RowPlan[benchmarkRow] {
	rp := ckexec.Bind(func(bd *ckexec.Binder[benchmarkRow], row *benchmarkRow) {
		bd.Bind(t.ID, &row.ID)
		bd.Bind(t.Label, &row.Label)
		bd.Bind(t.Flags, &row.Flags)
		bd.Bind(t.CreatedAt, &row.CreatedAt)
		bd.Bind(t.Amount, &row.Amount)
	})
	if err := rp.Err(); err != nil {
		panic(err)
	}
	return rp
}

type benchmarkInputs struct {
	id        []uint64
	label     []string
	flags     [][]uint8
	createdAt []time.Time
	amount    []cktype.Decimal
}

func newInputs(n int) benchmarkInputs {
	input := benchmarkInputs{
		id:        make([]uint64, n),
		label:     make([]string, n),
		flags:     make([][]uint8, n),
		createdAt: make([]time.Time, n),
		amount:    make([]cktype.Decimal, n),
	}
	flags := []uint8{1, 2, 255}
	instant := time.Date(2025, time.January, 2, 3, 4, 5, 0, time.UTC)
	amount := cktype.MustParseDecimal(amountText)
	for i := range n {
		input.id[i] = uint64(i)
		input.label[i] = "bench-" + strconv.Itoa(i)
		input.flags[i] = flags
		input.createdAt[i] = instant
		input.amount[i] = amount
	}
	return input
}

type offlineOrdersTable struct {
	schema.Table[offlineOrdersTable, schema.CapMergeTree]
	ID        schema.Col[uint64]
	Label     schema.Col[string]
	Flags     schema.Col[[]uint8]
	CreatedAt schema.Col[time.Time]
	Amount    schema.Col[cktype.Decimal]
}

type offlineCustomersTable struct {
	schema.Table[offlineCustomersTable, schema.CapPlain]
	ID      schema.Col[uint64]
	Segment schema.Col[string]
}

func newOfflineOrdersTable(name string) offlineOrdersTable {
	return schema.Define(name, func(t *offlineOrdersTable, d *schema.Def[schema.CapMergeTree]) {
		t.ID = d.Col("id", schema.UInt64())
		t.Label = d.Col("label", schema.String())
		t.Flags = d.Col("flags", schema.Array(schema.UInt8()))
		t.CreatedAt = d.Col("created_at", schema.DateTime("UTC"))
		t.Amount = d.Col("amount", schema.Decimal(18, 4))
		d.Engine(schema.MergeTree())
		d.OrderBy(t.ID)
	})
}

func newOfflineCustomersTable(name string) offlineCustomersTable {
	return schema.Define(name, func(t *offlineCustomersTable, d *schema.Def[schema.CapPlain]) {
		t.ID = d.Col("id", schema.UInt64())
		t.Segment = d.Col("segment", schema.String())
		d.Engine(schema.Memory())
	})
}

var (
	decimalSink    cktype.Decimal
	binarySink     []byte
	stringSink     string
	planSink       query.CompiledPlan
	insertSpecSink query.InsertSpec
	int64Sink      int64
)

func BenchmarkOfflineDecimalParse(b *testing.B) {
	left := cktype.MustParseDecimal(amountText)
	right := cktype.MustParseDecimal("-2345.6701")
	spec, err := cktype.NewDecimalSpec(18, 4)
	check(b, err)

	b.Run("Parse", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			value, err := cktype.ParseDecimal(amountText)
			check(b, err)
			decimalSink = value
		}
	})
	b.Run("Add", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			value, err := left.Add(right)
			check(b, err)
			decimalSink = value
		}
	})
	b.Run("AppendBinary", func(b *testing.B) {
		buf := make([]byte, 0, 8)
		b.ReportAllocs()
		for b.Loop() {
			value, err := spec.AppendBinary(buf[:0], left)
			check(b, err)
			binarySink = value
		}
	})
}

func BenchmarkOfflineSQLCompile(b *testing.B) {
	orders := newOfflineOrdersTable("orders")
	customers := newOfflineCustomersTable("customers")
	zero := cktype.MustParseDecimal("0.0000")
	amount := cktype.MustParseDecimal(amountText)
	instant := time.Date(2025, time.January, 2, 3, 4, 5, 0, time.UTC)
	flags := []uint8{1, 2, 255}

	b.Run("SchemaDefine", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			tbl := newOfflineOrdersTable("orders")
			ddl, err := tbl.CreateDDL()
			check(b, err)
			stringSink = ddl
		}
		if !strings.Contains(stringSink, "ENGINE = MergeTree") {
			b.Fatalf("unexpected DDL: %s", stringSink)
		}
	})

	b.Run("SelectCTEJoin", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			net := expr.Sum(orders.Amount).As("net")
			recent := query.CTE("recent_orders", query.From(orders).
				Select(orders.ID, net).
				Where(orders.Amount.Gt(zero)).
				GroupBy(orders.ID))
			id := recent.Col(orders.ID)
			group := expr.Nullable(customers.Segment).As("segment")
			total := expr.Sum(recent.Col(net))
			compiled, err := query.FromCTE(recent).
				LeftJoin(customers, id.EqExpr(customers.ID)).
				Select(group, total.As("total")).
				GroupBy(group).
				Having(total.Gt(zero)).
				OrderBy(total.Desc()).
				ToSQL()
			check(b, err)
			planSink = compiled
		}
		if !strings.Contains(planSink.Statement, "LEFT JOIN") || !strings.HasPrefix(planSink.Statement, "WITH ") {
			b.Fatalf("unexpected compiled query: %s", planSink.Statement)
		}
	})

	b.Run("InsertValues", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			compiled, err := query.InsertInto(orders).
				Columns(orders.ID, orders.Label, orders.Flags, orders.CreatedAt, orders.Amount).
				Row(
					orders.ID.Set(42),
					orders.Label.Set("bench-42"),
					orders.Flags.Set(flags),
					orders.CreatedAt.Set(instant),
					orders.Amount.Set(amount),
				).
				ToSQL()
			check(b, err)
			planSink = compiled
		}
		if !strings.HasPrefix(planSink.Statement, "INSERT INTO ") {
			b.Fatalf("unexpected insert query: %s", planSink.Statement)
		}
	})

	b.Run("InsertBatchSpec", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			spec, err := query.InsertInto(orders).
				Columns(orders.ID, orders.Label, orders.Flags, orders.CreatedAt, orders.Amount).
				BatchSpec()
			check(b, err)
			insertSpecSink = spec
		}
		if !strings.HasSuffix(insertSpecSink.Statement, "FORMAT Native") {
			b.Fatalf("unexpected BatchSpec: %s", insertSpecSink.Statement)
		}
	})

	b.Run("CKSQL", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			compiled, err := cksql.SQL(
				"SELECT ?, sum(?) FROM ? WHERE ? > ? GROUP BY ?",
				orders.ID, orders.Amount, orders, orders.Amount, cksql.Param(schema.Decimal(18, 4), zero), orders.ID,
			).ToSQL()
			check(b, err)
			planSink = compiled
		}
		if !strings.Contains(planSink.Statement, "FROM `orders`") {
			b.Fatalf("unexpected cksql query: %s", planSink.Statement)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func openOfflineHTTPClient(b *testing.B, defaultFormat string, body string) *ckhttp.Client {
	b.Helper()
	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints:     []string{"http://offline.invalid"},
		DefaultFormat: defaultFormat,
		DisableProxy:  true,
		RoundTripper: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/ping" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("Ok.\n")),
					Request:    req,
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		}),
	})
	check(b, err)
	b.Cleanup(func() { check(b, client.Close()) })
	return client
}

func verifyRows(b *testing.B, rows []benchmarkRow, input benchmarkInputs) {
	b.Helper()
	checkCount(b, len(rows), len(input.id))
	for i, row := range rows {
		if row.ID != input.id[i] || row.Label != input.label[i] ||
			!slices.Equal(row.Flags, input.flags[i]) || !row.CreatedAt.Equal(input.createdAt[i]) ||
			!row.Amount.Equal(input.amount[i]) || row.Amount.Scale() != 4 {
			b.Fatalf("unexpected row %d: %+v", i, row)
		}
	}
}

func BenchmarkOfflineHTTPDecode(b *testing.B) {
	table := newOfflineOrdersTable("offline_rows")
	input := newInputs(1024)
	fullQuery := query.From(table).Select(table.ID, table.Label, table.Flags, table.CreatedAt, table.Amount)
	scalarQuery := query.From(table).Select(table.ID, table.Label, table.CreatedAt, table.Amount)
	rowPlan := bindBenchmarkRow(table)

	payloads := []struct {
		format string
		body   string
	}{
		{"JSON", jsonFixture(input)},
		{"Native", nativeFixture(b, input, true)},
	}

	for _, payload := range payloads {
		b.Run("ReadInto/"+payload.format, func(b *testing.B) {
			client := openOfflineHTTPClient(b, payload.format, payload.body)
			ctx := b.Context()
			dst := make([]benchmarkRow, 0, len(input.id))
			b.SetBytes(int64(len(payload.body)))
			b.ReportAllocs()
			for b.Loop() {
				_, err := ckexec.ReadInto(ctx, client, fullQuery, rowPlan, &dst)
				check(b, err)
				checkCount(b, len(dst), len(input.id))
			}
			reportRows(b, len(input.id))
			verifyRows(b, dst, input)
		})

		b.Run("ScanStructs/"+payload.format, func(b *testing.B) {
			client := openOfflineHTTPClient(b, payload.format, payload.body)
			ctx := b.Context()
			var res ckexec.Result[benchmarkRow]
			b.SetBytes(int64(len(payload.body)))
			b.ReportAllocs()
			for b.Loop() {
				var err error
				res, err = ckexec.ScanStructs[benchmarkRow](ctx, client, fullQuery)
				check(b, err)
				checkCount(b, len(res.Rows), len(input.id))
			}
			reportRows(b, len(input.id))
			verifyRows(b, res.Rows, input)
		})
	}

	scalarBody := nativeFixture(b, input, false)
	b.Run("ReadBlocks/Native", func(b *testing.B) {
		client := openOfflineHTTPClient(b, "Native", scalarBody)
		ctx := b.Context()
		b.SetBytes(int64(len(scalarBody)))
		b.ReportAllocs()
		for b.Loop() {
			var sum uint64
			_, err := ckexec.ReadBlocks(ctx, client, scalarQuery, func(blk ckexec.ColumnBlock) error {
				ids, ok1 := ckexec.ColSlice(blk, table.ID)
				labels, ok2 := ckexec.ColSlice(blk, table.Label)
				createdAt, ok3 := ckexec.ColSlice(blk, table.CreatedAt)
				amounts, ok4 := ckexec.ColSlice(blk, table.Amount)
				if !ok1 || !ok2 || !ok3 || !ok4 {
					return fmt.Errorf("missing expected ColSlice (%v,%v,%v,%v)", ok1, ok2, ok3, ok4)
				}
				if len(labels) != blk.Rows() || len(createdAt) != blk.Rows() || len(amounts) != blk.Rows() {
					return fmt.Errorf("unexpected column lengths")
				}
				for _, id := range ids {
					sum += id
				}
				return nil
			})
			check(b, err)
			int64Sink = int64(sum)
		}
		reportRows(b, len(input.id))
	})
}

type memStream struct {
	blk  ckexec.ColumnBlock
	sent bool
}

func (s *memStream) NextBlock(_ context.Context) (ckexec.ColumnBlock, error) {
	if s.sent {
		return nil, io.EOF
	}
	s.sent = true
	return s.blk, nil
}
func (s *memStream) Totals() (ckexec.ColumnBlock, bool)   { return nil, false }
func (s *memStream) Extremes() (ckexec.ColumnBlock, bool) { return nil, false }
func (s *memStream) Stats() ckexec.QueryStats             { return ckexec.QueryStats{Rows: uint64(s.blk.Rows()), BlocksRead: 1} }
func (s *memStream) Close() error                         { return nil }

type memDriver struct {
	blk    *ckexec.MemBlock
	stream memStream
	sink   noopSliceSink
}

func (d *memDriver) Capabilities() ckexec.DriverCap {
	return ckexec.CapStreaming | ckexec.CapColumnarBatch
}
func (d *memDriver) CompileTarget() query.CompileTarget { return query.DefaultTarget() }
func (d *memDriver) QueryBlocks(_ context.Context, _ query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	d.stream.blk = d.blk
	d.stream.sent = false
	return &d.stream, nil
}
func (d *memDriver) ExecPlan(_ context.Context, _ query.CompiledPlan, _ ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	return ckexec.ExecSummary{}, nil
}
func (d *memDriver) OpenInsert(_ context.Context, _ query.InsertSpec, _ ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	return &d.sink, nil
}

type noopSliceSink struct{}

func (noopSliceSink) AppendColumnSlice(int, any) error             { return nil }
func (noopSliceSink) AppendColumnTicks(int, []int64) error         { return nil }
func (noopSliceSink) AppendColumnBytes(int, []byte, []uint32) error { return nil }
func (noopSliceSink) Flush(context.Context) error                  { return nil }
func (noopSliceSink) Reset()                                       {}
func (noopSliceSink) Commit(context.Context) error                 { return nil }
func (noopSliceSink) Abort(context.Context) error                  { return nil }
func (noopSliceSink) Close() error                                 { return nil }

func BenchmarkOfflineMemBlockDecode(b *testing.B) {
	table := newOfflineOrdersTable("offline_mem")
	input := newInputs(1024)
	blk := &ckexec.MemBlock{
		RowCount: len(input.id),
		Cols: []*ckexec.MemColumn{
			{ColInfo: ckexec.ColumnInfo{Name: "id", Type: "UInt64"}, Slice: input.id},
			ckexec.NewStringColumn("label", input.label),
			{ColInfo: ckexec.ColumnInfo{Name: "flags", Type: "Array(UInt8)"}, Slice: input.flags},
			{ColInfo: ckexec.ColumnInfo{Name: "created_at", Type: "DateTime('UTC')"}, Slice: input.createdAt},
			{ColInfo: ckexec.ColumnInfo{Name: "amount", Type: "Decimal(18, 4)"}, Slice: input.amount},
		},
	}
	drv := &memDriver{blk: blk}
	plan, err := query.From(table).Select(table.ID, table.Label, table.Flags, table.CreatedAt, table.Amount).ToSQL()
	check(b, err)
	rowPlan := bindBenchmarkRow(table)

	b.Run("ReadInto", func(b *testing.B) {
		ctx := b.Context()
		dst := make([]benchmarkRow, 0, len(input.id))
		b.ReportAllocs()
		for b.Loop() {
			_, err := ckexec.ReadPlanInto(ctx, drv, plan, rowPlan, &dst)
			check(b, err)
			checkCount(b, len(dst), len(input.id))
		}
		reportRows(b, len(input.id))
		verifyRows(b, dst, input)
	})

	b.Run("ScanStructs", func(b *testing.B) {
		ctx := b.Context()
		var res ckexec.Result[benchmarkRow]
		b.ReportAllocs()
		for b.Loop() {
			res, err = ckexec.ScanPlanStructs[benchmarkRow](ctx, drv, plan)
			check(b, err)
			checkCount(b, len(res.Rows), len(input.id))
		}
		reportRows(b, len(input.id))
		verifyRows(b, res.Rows, input)
	})

	b.Run("ReadBlocks", func(b *testing.B) {
		ctx := b.Context()
		b.ReportAllocs()
		for b.Loop() {
			var sum uint64
			_, err := ckexec.ReadPlanBlocks(ctx, drv, plan, func(b ckexec.ColumnBlock) error {
				ids, ok1 := ckexec.ColSlice(b, table.ID)
				labels, ok2 := ckexec.ColSlice(b, table.Label)
				flags, ok3 := ckexec.ColSlice(b, table.Flags)
				createdAt, ok4 := ckexec.ColSlice(b, table.CreatedAt)
				amounts, ok5 := ckexec.ColSlice(b, table.Amount)
				if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
					return fmt.Errorf("missing MemBlock ColSlice (%v,%v,%v,%v,%v)", ok1, ok2, ok3, ok4, ok5)
				}
				if len(labels) != len(ids) || len(flags) != len(ids) || len(createdAt) != len(ids) || len(amounts) != len(ids) {
					return fmt.Errorf("column slice length mismatch")
				}
				for _, id := range ids {
					sum += id
				}
				return nil
			})
			check(b, err)
			int64Sink = int64(sum)
		}
		reportRows(b, len(input.id))
	})
}

func jsonFixture(input benchmarkInputs) string {
	var data strings.Builder
	data.WriteString(`{"meta":[{"name":"id","type":"UInt64"},{"name":"label","type":"String"},{"name":"flags","type":"Array(UInt8)"},{"name":"created_at","type":"DateTime('UTC')"},{"name":"amount","type":"Decimal(18,4)"}],"data":[`)
	for i, id := range input.id {
		if i != 0 {
			data.WriteByte(',')
		}
		fmt.Fprintf(&data, `{"id":"%d","label":%q,"flags":[1,2,255],"created_at":%q,"amount":%q}`, id, input.label[i], timeText, amountText)
	}
	fmt.Fprintf(&data, `],"rows":%d}`, len(input.id))
	return data.String()
}

func nativeFixture(b *testing.B, input benchmarkInputs, includeFlags bool) string {
	b.Helper()
	cols := uint64(4)
	if includeFlags {
		cols = 5
	}
	// The HTTP Native response uses revision 54460, with BlockInfo and a serialization flag per column.
	data := binary.AppendUvarint([]byte{0}, cols)
	data = binary.AppendUvarint(data, uint64(len(input.id)))
	header := func(name, typ string) {
		data = appendNativeString(data, name)
		data = append(appendNativeString(data, typ), 0)
	}
	header("id", "UInt64")
	for _, id := range input.id {
		data = binary.LittleEndian.AppendUint64(data, id)
	}
	header("label", "String")
	for _, label := range input.label {
		data = appendNativeString(data, label)
	}
	if includeFlags {
		header("flags", "Array(UInt8)")
		var offset uint64
		for _, flags := range input.flags {
			offset += uint64(len(flags))
			data = binary.LittleEndian.AppendUint64(data, offset)
		}
		for _, flags := range input.flags {
			data = append(data, flags...)
		}
	}
	header("created_at", "DateTime('UTC')")
	for _, instant := range input.createdAt {
		data = binary.LittleEndian.AppendUint32(data, uint32(instant.Unix()))
	}
	header("amount", "Decimal(18, 4)")
	spec, err := cktype.NewDecimalSpec(18, 4)
	check(b, err)
	for _, amount := range input.amount {
		data, err = spec.AppendBinary(data, amount)
		check(b, err)
	}
	return string(data)
}

func appendNativeString(data []byte, value string) []byte {
	return append(binary.AppendUvarint(data, uint64(len(value))), value...)
}

func BenchmarkOfflineInsertBlockReuse(b *testing.B) {
	input := newInputs(10_000)
	table := newOfflineOrdersTable("offline_batch")
	spec, err := query.InsertInto(table).
		Columns(table.ID, table.Label, table.Flags, table.CreatedAt, table.Amount).
		BatchSpec()
	check(b, err)

	b.Run("SliceReuse", func(b *testing.B) {
		ctx := b.Context()
		drv := &memDriver{}
		ib, err := ckexec.NewInsertBlock(ctx, drv, spec)
		check(b, err)
		defer func() { check(b, ib.Close()) }()

		idW, err := ib.Col(table.ID)
		check(b, err)
		labelW, err := ib.Col(table.Label)
		check(b, err)
		flagsW, err := ib.Col(table.Flags)
		check(b, err)
		createdAtW, err := ib.Col(table.CreatedAt)
		check(b, err)
		amountW, err := ib.Col(table.Amount)
		check(b, err)

		appendAndFlush := func() {
			idW.AppendSlice(input.id)
			labelW.AppendSlice(input.label)
			flagsW.AppendSlice(input.flags)
			createdAtW.AppendSlice(input.createdAt)
			amountW.AppendSlice(input.amount)
			checkCount(b, ib.Rows(), len(input.id))
			check(b, ib.Flush(ctx))
		}
		appendAndFlush()
		measureRows(b, len(input.id), appendAndFlush)
	})

	b.Run("HTTPNativeSerialize", func(b *testing.B) {
		client, err := ckhttp.Open(ckhttp.Config{
			Endpoints:    []string{"http://offline.invalid"},
			DisableProxy: true,
			RoundTripper: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				body, readErr := io.ReadAll(req.Body)
				closeErr := req.Body.Close()
				if readErr != nil {
					return nil, readErr
				}
				if closeErr != nil {
					return nil, closeErr
				}
				if len(body) == 0 {
					return nil, fmt.Errorf("expected non-empty serialized Native batch")
				}
				binarySink = body
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("Ok.\n")),
					Request:    req,
				}, nil
			}),
		})
		check(b, err)
		b.Cleanup(func() { check(b, client.Close()) })

		ctx := b.Context()
		measureRows(b, len(input.id), func() {
			ib, err := ckexec.NewInsertBlock(ctx, client, spec)
			check(b, err)
			defer func() { check(b, ib.Close()) }()

			idW, err := ib.Col(table.ID)
			check(b, err)
			labelW, err := ib.Col(table.Label)
			check(b, err)
			flagsW, err := ib.Col(table.Flags)
			check(b, err)
			createdAtW, err := ib.Col(table.CreatedAt)
			check(b, err)
			amountW, err := ib.Col(table.Amount)
			check(b, err)

			idW.AppendSlice(input.id)
			labelW.AppendSlice(input.label)
			flagsW.AppendSlice(input.flags)
			createdAtW.AppendSlice(input.createdAt)
			amountW.AppendSlice(input.amount)
			checkCount(b, ib.Rows(), len(input.id))
			check(b, ib.Commit(ctx))
		})
	})
}

func BenchmarkOfflineLZ4CityHash(b *testing.B) {
	payload := "SELECT /* " + strings.Repeat("2025-01-02T03:04:05Z bench-event user=12345 latency=1.25\n", 4_096) + " */ 1"
	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints:          []string{"http://offline.invalid"},
		DisableProxy:       true,
		Compression:        ckhttp.CompressionLZ4,
		RequestCompression: ckhttp.CompressionLZ4,
		RoundTripper: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			frame, readErr := io.ReadAll(req.Body)
			closeErr := req.Body.Close()
			if readErr != nil {
				return nil, readErr
			}
			if closeErr != nil {
				return nil, closeErr
			}
			// The first byte after the 16-byte CityHash128 is the method (0x82 for LZ4).
			if len(frame) <= 16 || frame[16] != 0x82 || len(frame) >= len(payload) {
				return nil, fmt.Errorf("expected a compressed LZ4 frame, got %d bytes", len(frame))
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(bytes.NewReader(frame)),
				Request:    req,
			}, nil
		}),
	})
	check(b, err)
	b.Cleanup(func() { check(b, client.Close()) })

	plan := query.CompiledPlan{Statement: payload}
	ctx := b.Context()
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	for b.Loop() {
		_, err := ckexec.Run(ctx, client, plan)
		check(b, err)
	}
}
