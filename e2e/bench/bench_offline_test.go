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

	ckom "github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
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

func bindRow(id ckom.Expr[uint64], label ckom.Expr[string], flags ckom.Expr[[]uint8],
	createdAt ckom.Expr[time.Time], amount ckom.Expr[cktype.Decimal]) func(*ckom.RowBinder, *benchmarkRow) {
	return func(bind *ckom.RowBinder, row *benchmarkRow) {
		bind.Bind(id, &row.ID)
		bind.Bind(label, &row.Label)
		bind.Bind(flags, &row.Flags)
		bind.Bind(createdAt, &row.CreatedAt)
		bind.Bind(amount, &row.Amount)
	}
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
		id: make([]uint64, n), label: make([]string, n), flags: make([][]uint8, n),
		createdAt: make([]time.Time, n), amount: make([]cktype.Decimal, n),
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

type benchmarkTable struct {
	table     ckom.Table[ckom.NullEngine]
	id        ckom.WritableCol[uint64]
	label     ckom.WritableCol[string]
	flags     ckom.WritableCol[[]uint8]
	createdAt ckom.WritableCol[time.Time]
	amount    ckom.WritableCol[cktype.Decimal]
}

func newBenchmarkTable(name string) benchmarkTable {
	builder := ckom.NewTableBuilder(name, ckom.NewNullEngine())
	id := ckom.AddColumn(builder, ckom.Column("id", ckom.UInt64()))
	label := ckom.AddColumn(builder, ckom.Column("label", ckom.String()))
	flags := ckom.AddColumn(builder, ckom.Column("flags", ckom.Array(ckom.UInt8())))
	createdAt := ckom.AddColumn(builder, ckom.Column("created_at", ckom.DateTime("UTC")))
	amount := ckom.AddColumn(builder, ckom.Column("amount", ckom.Decimal(18, 4)))
	return benchmarkTable{builder.Build(), id, label, flags, createdAt, amount}
}

var (
	decimalSink cktype.Decimal
	binarySink  []byte
	querySink   ckom.CompiledQuery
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

func BenchmarkOfflineIRCompile(b *testing.B) {
	orders := newBenchmarkTable("orders")
	customer := ckom.NewTableBuilder("customers", ckom.NewNullEngine())
	customerID := ckom.AddColumn(customer, ckom.Column("id", ckom.UInt64()))
	segment := ckom.AddColumn(customer, ckom.Column("segment", ckom.String()))
	customers := customer.Build()
	zero := cktype.MustParseDecimal("0.0000")

	b.ReportAllocs()
	for b.Loop() {
		net := ckom.As(fn.SumDecimal(orders.amount), "net")
		recent := ckom.NewCTE("recent_orders", ckom.From(orders.table).
			Select(orders.id, net).Where(ckom.Gt(orders.amount, zero)).GroupBy(orders.id))
		id := ckom.DerivedCol(recent, orders.id)
		q, scope := ckom.FromCTE(recent).With(recent).
			LeftJoinScoped(customers, ckom.EqExpr(id, customerID))
		group := ckom.JoinedNullable(scope, segment)
		total := fn.SumDecimal(ckom.DerivedCol(recent, net))
		compiled, err := q.Select(group, ckom.As(total, "total")).
			GroupBy(group).Having(ckom.Gt(total, zero)).OrderBy(ckom.Desc(total)).ToSQL()
		check(b, err)
		querySink = compiled
	}
	if !strings.Contains(querySink.Statement, "LEFT JOIN") || !strings.HasPrefix(querySink.Statement, "WITH ") {
		b.Fatalf("unexpected compiled query %s", querySink.Statement)
	}
}

type transportFunc func(context.Context, ckom.TransportRequest) (ckom.TransportResponse, error)

func (f transportFunc) Execute(ctx context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
	return f(ctx, req)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func BenchmarkOfflineRowBinderDecode(b *testing.B) {
	table := newBenchmarkTable("offline_rows")
	input := newInputs(1024)
	query := ckom.From(table.table).SelectRow(bindRow(table.id, table.label, table.flags, table.createdAt, table.amount))
	payloads := []struct {
		format string
		body   string
	}{
		{"JSON", jsonFixture(input)},
		{"Native", nativeFixture(b, input)},
	}
	for _, payload := range payloads {
		b.Run(payload.format, func(b *testing.B) {
			cfg := ckom.Config{
				Protocol: ckom.ProtocolHTTP, Endpoints: []string{"http://offline.invalid"},
				DefaultHTTPFormat: payload.format,
			}
			ckom.WithRoundTripper(roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK, Header: make(http.Header),
					Body: io.NopCloser(strings.NewReader(payload.body)), Request: req,
				}, nil
			}))(&cfg)
			transport, err := ckom.NewHTTPTransport(cfg)
			check(b, err)
			ckom.WithTransport(transport)(&cfg)
			client := openClient(b, cfg)
			ctx := b.Context()
			var rows []benchmarkRow
			b.SetBytes(int64(len(payload.body)))
			b.ReportAllocs()
			for b.Loop() {
				rows, err = query.All(ctx, client)
				check(b, err)
				checkCount(b, len(rows), len(input.id))
			}
			reportRows(b, len(input.id))
			for i, row := range rows {
				if row.ID != input.id[i] || row.Label != input.label[i] ||
					!slices.Equal(row.Flags, input.flags[i]) || !row.CreatedAt.Equal(input.createdAt[i]) ||
					!row.Amount.Equal(input.amount[i]) || row.Amount.Scale() != 4 {
					b.Fatalf("unexpected row %d: %+v", i, row)
				}
			}
		})
	}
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

func nativeFixture(b *testing.B, input benchmarkInputs) string {
	// The HTTP Native response uses revision 54460, with BlockInfo and a serialization flag per column.
	data := binary.AppendUvarint([]byte{0, 5}, uint64(len(input.id)))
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
	header("flags", "Array(UInt8)")
	var offset uint64
	for _, flags := range input.flags {
		offset += uint64(len(flags))
		data = binary.LittleEndian.AppendUint64(data, offset)
	}
	for _, flags := range input.flags {
		data = append(data, flags...)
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

func BenchmarkOfflineTypedBatchBuild(b *testing.B) {
	input := newInputs(10_000)
	table := newBenchmarkTable("offline_batch")
	cfg := ckom.Config{Protocol: ckom.ProtocolNative, Addrs: []string{"127.0.0.1:9000"}}
	ckom.WithTransport(transportFunc(func(_ context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
		if req.Format != "Native" || req.Body == "" {
			return ckom.TransportResponse{}, fmt.Errorf("expected a serialized Native batch")
		}
		return ckom.TransportResponse{}, nil
	}))(&cfg)
	client := openClient(b, cfg)
	measureRows(b, len(input.id), func() { sendOfflineTypedBatch(b, client, table, input) })
}

func sendOfflineTypedBatch(b *testing.B, client *ckom.Client, table benchmarkTable, input benchmarkInputs) {
	ctx := b.Context()
	batch, err := ckom.NewTypedBatch(ctx, client, table.table)
	check(b, err)
	defer func() { check(b, batch.Abort(ctx)) }()
	appendTyped(b, batch, table.id, input.id)
	appendTyped(b, batch, table.label, input.label)
	appendTyped(b, batch, table.flags, input.flags)
	appendTyped(b, batch, table.createdAt, input.createdAt)
	appendTyped(b, batch, table.amount, input.amount)
	checkCount(b, batch.Rows(), len(input.id))
	check(b, batch.Send(ctx))
}

func appendTyped[T any](b *testing.B, batch *ckom.TypedBatch, col ckom.WritableCol[T], values []T) {
	bound, err := ckom.BindBatchColumn(batch, col)
	check(b, err)
	check(b, bound.AppendSlice(values))
}

func BenchmarkOfflineLZ4CityHash(b *testing.B) {
	payload := strings.Repeat("2025-01-02T03:04:05Z bench-event user=12345 latency=1.25\n", 4_096)
	cfg := ckom.Config{
		Protocol: ckom.ProtocolHTTP, Endpoints: []string{"http://offline.invalid"},
		Compression: ckom.CompressionLZ4, RequestCompression: ckom.CompressionLZ4,
		RoundTripper: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			frame, err := io.ReadAll(req.Body)
			closeErr := req.Body.Close()
			if err != nil {
				return nil, err
			}
			if closeErr != nil {
				return nil, closeErr
			}
			// The first byte after the 16-byte CityHash128 is the method (0x82 for LZ4).
			if len(frame) <= 16 || frame[16] != 0x82 || len(frame) >= len(payload) {
				return nil, fmt.Errorf("expected a compressed LZ4 frame, got %d bytes", len(frame))
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(frame)), Request: req}, nil
		}),
	}
	transport, err := ckom.NewHTTPTransport(cfg)
	check(b, err)
	b.Cleanup(func() { check(b, transport.(io.Closer).Close()) })
	request := ckom.TransportRequest{SQL: "INSERT INTO offline_frames", Format: "Native", Body: payload}
	ctx := b.Context()
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	for b.Loop() {
		response, err := transport.Execute(ctx, request)
		check(b, err)
		binarySink = response.Body
	}
	if !bytes.Equal(binarySink, []byte(payload)) {
		b.Fatal("LZ4 frame roundtrip changed the payload")
	}
}
