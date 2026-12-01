package bench_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	ckom "github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

const (
	amountText = "12345.6789"
	timeText   = "2025-01-02 03:04:05"
)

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
	measureRows(b, len(input.id), func() { sendTypedBatch(b, client, table, input) })
}
