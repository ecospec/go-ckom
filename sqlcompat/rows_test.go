package sqlcompat

import (
	"context"
	"database/sql"
	"database/sql/driver"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	ckom "github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func TestScalarRepresentations(t *testing.T) {
	loc := must[*time.Location](t)(time.LoadLocation("Asia/Singapore"))
	at := time.Date(2026, 1, 2, 11, 4, 5, 0, loc)
	sub := at.Add(123456789)
	uuid := "a56f1b0c-9e22-4d88-8a11-7a3fdd37409c"
	ip := netip.MustParseAddr("2001:db8::1")
	decimal := "123456789012345678901234567890.123400000"
	wide := "-170141183460469231731687303715884105728"
	uwide := "340282366920938463463374607431768211455"
	wider := "-57896044618658097711785492504343953926634992332820282019728792003956564819968"
	uwider := "115792089237316195423570985008687907853269984665640564039457584007913129639935"
	quote := fmt.Sprintf
	cases := []struct {
		decl, wire   string
		native, want any
	}{
		{"Bool", `true`, true, true},
		{"Bool", `0`, false, false},
		{"Int8", `-128`, int8(-128), int64(-128)},
		{"Int16", `-32768`, int16(-32768), int64(-32768)},
		{"Int32", `-2147483648`, int32(math.MinInt32), int64(math.MinInt32)},
		{"Int64", `"-9223372036854775808"`, int64(math.MinInt64), int64(math.MinInt64)},
		{"UInt8", `255`, uint8(math.MaxUint8), int64(math.MaxUint8)},
		{"UInt16", `65535`, uint16(math.MaxUint16), int64(math.MaxUint16)},
		{"UInt32", `4294967295`, uint32(math.MaxUint32), int64(math.MaxUint32)},
		{"UInt64", `"18446744073709551615"`, uint64(math.MaxUint64), "18446744073709551615"},
		{"UInt64", `"9223372036854775807"`, uint64(math.MaxInt64), int64(math.MaxInt64)},
		{"Int128", wide, cktype.MustParseInt128(wide), wide},
		{"UInt128", quote("%q", uwide), cktype.MustParseUInt128(uwide), uwide},
		{"Int256", quote("%q", wider), cktype.MustParseInt256(wider), wider},
		{"UInt256", uwider, cktype.MustParseUInt256(uwider), uwider},
		{"Decimal(45,9)", quote("%q", decimal), cktype.MustParseDecimal(decimal), decimal},
		{"Decimal32(3)", `"12.34"`, cktype.MustParseDecimal("12.34"), "12.340"},
		{"Decimal64(2)", `123.40`, cktype.MustParseDecimal("123.40"), "123.40"},
		{"Decimal128(3)", `"0.001"`, cktype.MustParseDecimal("0.001"), "0.001"},
		{"Decimal256(9)", quote("%q", decimal), cktype.MustParseDecimal(decimal), decimal},
		{"Float32", `0.1`, float32(0.1), float64(float32(0.1))},
		{"Float64", `1.23456789012345`, 1.23456789012345, 1.23456789012345},
		{"Float64", `"nan"`, math.NaN(), math.NaN()},
		{"Float32", `"inf"`, float32(math.Inf(1)), math.Inf(1)},
		{"Float64", `"-inf"`, math.Inf(-1), math.Inf(-1)},
		{"BFloat16", `1.1`, cktype.BFloat16FromBits(0x3f8d), 1.1015625},
		{"BFloat16", `"-inf"`, cktype.BFloat16FromBits(0xff80), math.Inf(-1)},
		{"BFloat16", `"nan"`, cktype.BFloat16FromBits(0x7fc0), math.NaN()},
		{"String", `"hello"`, "hello", "hello"},
		{"FixedString(3)", `"a\u0000b"`, "a\x00b", "a\x00b"},
		{"Enum8('yes'=1, 'no'=2)", `"yes"`, "yes", "yes"},
		{"Enum16('blue'=256)", `"blue"`, "blue", "blue"},
		{"UUID", quote("%q", strings.ToUpper(uuid)), cktype.MustParseUUID(uuid), uuid},
		{"IPv4", `"192.0.2.10"`, netip.MustParseAddr("192.0.2.10"), "192.0.2.10"},
		{"IPv6", `"2001:0DB8:0000:0000:0000:0000:0000:0001"`, ip, "2001:db8::1"},
		{"Date", `"2026-01-02"`, cktype.MustParseDate("2026-01-02"), time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)},
		{"Date32", `"1901-01-02"`, cktype.MustParseDate32("1901-01-02"), time.Date(1901, 1, 2, 0, 0, 0, 0, time.UTC)},
		{"DateTime('Asia/Singapore')", `"2026-01-02 11:04:05"`, at, at},
		{"DateTime", `"2026-01-02T03:04:05Z"`, at.UTC(), at.UTC()},
		{"DateTime64(9, 'Asia/Singapore')", `"2026-01-02T03:04:05.123456789Z"`, must[cktype.DateTime64](t)(cktype.NewDateTime64(sub, 9, cktype.WithLocation(loc))), sub},
		{"Time", `"01:02:03"`, cktype.MustParseTime("01:02:03"), "01:02:03"},
		{"Time64(9)", `"01:02:03.123456789"`, cktype.MustParseTime64("01:02:03.123456789", 9), "01:02:03.123456789"},
		{"LowCardinality(Nullable(String))", `null`, nil, nil},
		{"Nullable(Int64)", `42`, int64(42), int64(42)},
		{"SimpleAggregateFunction(sum, UInt64)", `"9"`, uint64(9), int64(9)},
		{"Nothing", `null`, nil, nil},
	}

	var native []any
	var cols []ckom.ColumnMeta
	var meta, wire []string
	for i, c := range cases {
		name := fmt.Sprintf("c%d", i)
		cols = append(cols, ckom.ColumnMeta{Name: name, Type: must[ckom.TypeInfo](t)(ckom.ParseTypeInfo(c.decl))})
		native = append(native, c.native)
		meta = append(meta, fmt.Sprintf(`{"name":%q,"type":%q}`, name, c.decl))
		wire = append(wire, fmt.Sprintf("%q:%s", name, c.wire))
	}
	body := fmt.Sprintf(`{"meta":[%s],"data":[{%s}],"rows":1}`, strings.Join(meta, ","), strings.Join(wire, ","))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("HTTP request form: %v", err)
		} else if r.FormValue("param_cksql_p1") != "fixture" || r.FormValue("query") != "SELECT {cksql_p1:String}\nFORMAT JSON" {
			t.Error("HTTP typed SQL or parameter missing")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()

	for _, mode := range []string{"HTTP JSON", "Native"} {
		t.Run(mode, func(t *testing.T) {
			var db *sql.DB
			if mode == "HTTP JSON" {
				db = sql.OpenDB(must[driver.Connector](t)(OpenConnectorDSN(server.URL)))
			} else {
				m := &mockTransport{run: func(_ context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
					if req.Format != "Native" {
						return ckom.TransportResponse{}, fmt.Errorf("expected Native format, got %q", req.Format)
					}
					return ckom.TransportResponse{Columns: cols, Rows: [][]any{native}}, nil
				}}
				client := must[*ckom.Client](t)(ckom.Open(ckom.Config{Protocol: ckom.ProtocolNative, Transport: m}))
				db = must[*sql.DB](t)(OpenDB(client, WithCloseClient(true)))
			}
			defer db.Close()
			dest := make([]any, len(cases))
			for i := range dest {
				dest[i] = new(any)
			}
			check(t, db.QueryRowContext(t.Context(), "SELECT ?", "fixture").Scan(dest...))
			for i, c := range cases {
				got := *dest[i].(*any)
				switch want := c.want.(type) {
				case time.Time:
					actual, ok := got.(time.Time)
					if ok && actual.Equal(want) && actual.Location().String() == want.Location().String() {
						continue
					}
				case float64:
					actual, ok := got.(float64)
					if ok && (actual == want || math.IsNaN(actual) && math.IsNaN(want)) {
						continue
					}
				default:
					if reflect.DeepEqual(got, c.want) {
						continue
					}
				}
				t.Errorf("%s: got %T(%v), want %T(%v)", c.decl, got, got, c.want, c.want)
			}
		})
	}
}

func TestColumnTypesReflectiveScan(t *testing.T) {
	decls := []string{"Nullable(FixedString(3))", "LowCardinality(Nullable(Decimal(38,4)))", "Nullable(UInt64)", "Nullable(DateTime)", "Nullable(Bool)", "Nullable(Float64)", "Nullable(UInt32)", ""}
	cols := make([]ckom.ColumnMeta, len(decls))
	for i, decl := range decls {
		cols[i].Name = fmt.Sprintf("c%d", i)
		if decl != "" {
			cols[i].Type = must[ckom.TypeInfo](t)(ckom.ParseTypeInfo(decl))
		}
	}
	at := time.Date(2026, 2, 3, 4, 5, 6, 0, time.FixedZone("example", 3600))
	m := &mockTransport{run: func(context.Context, ckom.TransportRequest) (ckom.TransportResponse, error) {
		return ckom.TransportResponse{Columns: cols, Rows: [][]any{
			{[]byte("abc"), cktype.MustParseDecimal("12345678901234567890.5678"), uint64(math.MaxUint64), at, true, float64(1.25), uint32(3), stdjson.Number("9007199254740993")},
			make([]any, len(cols)),
		}}, nil
	}}
	db := must[*sql.DB](t)(OpenDB(mockClient(t, m)))
	defer db.Close()
	r := must[*sql.Rows](t)(db.QueryContext(t.Context(), "SELECT metadata"))
	defer r.Close()
	ct := must[[]*sql.ColumnType](t)(r.ColumnTypes())
	dest := make([]any, len(ct))
	for i, c := range ct {
		if c.DatabaseTypeName() != cols[i].Type.String() && i < len(ct)-1 {
			t.Fatal(c.DatabaseTypeName())
		}
		n, ok := c.Nullable()
		if i == len(ct)-1 {
			if n || ok || c.ScanType() != reflect.TypeFor[any]() || c.DatabaseTypeName() != "" {
				t.Fatal("unknown metadata reported as known")
			}
		} else if !n || !ok || c.ScanType().Kind() != reflect.Pointer {
			t.Fatalf("column %d not nullable: %v %v %v", i, n, ok, c.ScanType())
		}
		if length, ok := c.Length(); ok != (i == 0) || ok && length != 3 {
			t.Fatal(i, length, ok)
		}
		if precision, scale, ok := c.DecimalSize(); ok != (i == 1) || ok && (precision != 38 || scale != 4) {
			t.Fatal(i, precision, scale, ok)
		}
		dest[i] = reflect.New(c.ScanType()).Interface()
	}
	if !r.Next() {
		t.Fatal(r.Err())
	}
	check(t, r.Scan(dest...))
	expected := []any{
		"abc", "12345678901234567890.5678", uint64(math.MaxUint64), at, true, 1.25, int64(3), "9007199254740993",
	}
	for i, d := range dest {
		value := reflect.ValueOf(d).Elem()
		if value.Kind() == reflect.Pointer {
			value = value.Elem()
		}
		if got := value.Interface(); !reflect.DeepEqual(got, expected[i]) {
			t.Fatalf("column %d: %v (%T), want %v (%T)", i, got, got, expected[i], expected[i])
		}
	}
	if !r.Next() {
		t.Fatal(r.Err())
	}
	check(t, r.Scan(dest...))
	for i, d := range dest {
		if !reflect.ValueOf(d).Elem().IsNil() {
			t.Fatalf("column %d did not scan NULL", i)
		}
	}
	if r.Next() || r.Err() != nil {
		t.Fatal(r.Err())
	}
	var fixed string
	var precise cktype.Decimal
	check(t, db.QueryRowContext(t.Context(), "SELECT metadata").Scan(&fixed, &precise, &dest[2], &dest[3], &dest[4], &dest[5], &dest[6], &dest[7]))
	if fixed != "abc" || precise.String() != expected[1] || precise.Scale() != 4 {
		t.Fatal(fixed, precise)
	}
}

func TestCompositeValues(t *testing.T) {
	variant := must[cktype.Variant](t)(cktype.NewVariant("UInt64", uint64(math.MaxUint64)))
	dynamic := must[cktype.Dynamic](t)(cktype.NewDynamic("String", "hello"))
	agg := must[cktype.AggState[uint64]](t)(cktype.NewAggState[uint64]("sum(UInt64)", []byte{0x01, 0x02}))
	for _, tc := range []struct {
		decl  string
		value any
		want  any
	}{
		{"JSON", cktype.MustParseJSONDoc([]byte(`{"amount":9007199254740993}`)), `{"amount":9007199254740993}`},
		{"JSON", `{"a":2}`, `{"a":2}`},
		{"Object('json')", []byte(`{"k":1}`), `{"k":1}`},
		{"Array(Int64)", []any{stdjson.Number("9223372036854775807"), int64(-1)}, `[9223372036854775807,-1]`},
		{"Tuple(String, UInt8)", []any{"x", uint8(7)}, `["x",7]`},
		{"Map(String, UInt8)", []cktype.MapEntry[any, any]{{Key: "a", Value: uint8(1)}, {Key: "a", Value: uint8(2)}}, `[{"Key":"a","Value":1},{"Key":"a","Value":2}]`},
		{"Nested(k String, n UInt8)", []map[string]any{{"k": "p", "n": 11}}, `[{"k":"p","n":11}]`},
		{"Variant(String, UInt64)", variant, `{"type":"UInt64","value":18446744073709551615}`},
		{"Variant(String)", cktype.NullVariant(), nil},
		{"Dynamic", dynamic, `{"type":"String","value":"hello"}`},
		{"Dynamic", cktype.Dynamic{}, nil},
		{"Dynamic", "plain string", `"plain string"`},
		{"QBit(Float32, 2)", []float32{1, 2.5}, `[1,2.5]`},
		{"Point", cktype.Point{1.25, 2.5}, `[1.25,2.5]`},
		{"AggregateFunction(sum, UInt64)", agg, `{"signature":"sum(UInt64)","payload":"AQI="}`},
		{"AggregateFunction(sum, UInt64)", []byte{0xff, 0x01}, "\xff\x01"},
	} {
		t.Run(tc.decl, func(t *testing.T) {
			col := ckom.ColumnMeta{Name: "v", Type: must[ckom.TypeInfo](t)(ckom.ParseTypeInfo(tc.decl))}
			m := &mockTransport{run: func(context.Context, ckom.TransportRequest) (ckom.TransportResponse, error) {
				return ckom.TransportResponse{Columns: []ckom.ColumnMeta{col}, Rows: [][]any{{tc.value}}}, nil
			}}
			db := must[*sql.DB](t)(OpenDB(mockClient(t, m)))
			defer db.Close()
			var got any
			check(t, db.QueryRowContext(t.Context(), "SELECT v").Scan(&got))
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %T(%s), want %T(%s)", got, got, tc.want, tc.want)
			}
		})
	}
}

type mockStream struct {
	columns  []ckom.ColumnMeta
	rows     [][]any
	i        int
	err      error
	closeErr error
	closed   int
}

func (s *mockStream) Columns() []ckom.TransportColumn {
	if s.i == 0 {
		return nil
	}
	return s.columns
}
func (s *mockStream) Next() bool {
	if s.i == len(s.rows) {
		return false
	}
	s.i++
	return true
}
func (s *mockStream) Row() []any { return s.rows[s.i-1] }
func (s *mockStream) Err() error { return s.err }
func (s *mockStream) Close() error {
	s.closed++
	return s.closeErr
}

func TestStreamFailuresAreNeverRetried(t *testing.T) {
	for _, tc := range []struct {
		name      string
		data      [][]any
		streamErr error
		closeErr  error
	}{
		{"first block", nil, io.ErrUnexpectedEOF, nil},
		{"mid stream", [][]any{{uint64(1)}}, io.ErrUnexpectedEOF, nil},
		{"bogus not-sent state", nil, &ckom.Error{Kind: ckom.ErrorKindRequestFailed, ExecutionState: ckom.ExecutionStateNotSent, Cause: driver.ErrBadConn}, nil},
		{"on close", [][]any{{uint64(1)}}, nil, io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts := 0
			s := &mockStream{rows: tc.data, err: tc.streamErr, closeErr: tc.closeErr,
				columns: []ckom.ColumnMeta{{Name: "n", Type: ckom.UInt64().TypeInfo()}}}
			m := &mockTransport{run: func(context.Context, ckom.TransportRequest) (ckom.TransportResponse, error) {
				attempts++
				return ckom.TransportResponse{Stream: s}, nil
			}}
			db := must[*sql.DB](t)(OpenDB(mockClient(t, m)))
			defer db.Close()
			r, err := db.QueryContext(t.Context(), "SELECT n")
			if tc.data != nil {
				check(t, err)
				if !r.Next() {
					t.Fatal(r.Err())
				}
				var n uint64
				check(t, r.Scan(&n))
				if n != 1 {
					t.Fatal(n)
				}
				if tc.closeErr != nil {
					err = r.Close()
				} else {
					if r.Next() {
						t.Fatal("unexpected second row")
					}
					err = r.Err()
				}
			}
			if err == nil || errors.Is(err, driver.ErrBadConn) || attempts != 1 || s.closed != 1 || db.Stats().OpenConnections != 0 {
				t.Fatalf("%v, attempts %d, stream closes %d, stats %+v", err, attempts, s.closed, db.Stats())
			}
			expected := ckom.ExecutionStateUnknown
			if tc.name == "bogus not-sent state" {
				expected = ckom.ExecutionStateNotSent
			}
			if e, ok := ckom.AsClickHouseError(err); !ok || e.ExecutionState != expected {
				t.Fatal(err)
			}
		})
	}
}

func TestInvalidRows(t *testing.T) {
	for _, tc := range []struct {
		decl string
		row  []any
		want string
	}{
		{"Int64", nil, "expected 1 cells"},
		{"Int8", []any{"128"}, "value out of range"},
		{"UInt16", []any{"-1"}, "invalid syntax"},
		{"String", []any{true}, "unsupported value"},
		{"Decimal(4, 2)", []any{float64(1.25)}, "cannot scan"},
		{"Decimal(4, 2)", []any{"1.234"}, "inexact"},
		{"Decimal(4, 2)", []any{"123.45"}, "precision"},
		{"IPv4", []any{"not an IP"}, "ParseAddr"},
		{"IPv6", []any{"1.2.3.4"}, "invalid IPv6"},
		{"DateTime('Invalid/Zone')", []any{"2026-01-02T00:00:00Z"}, "unknown time zone"},
		{"Nothing", []any{int64(1)}, "unsupported value"},
		{"Array(Int64)", []any{make(chan int)}, "unsupported value"},
	} {
		t.Run(tc.decl, func(t *testing.T) {
			col := ckom.ColumnMeta{Name: "v", Type: must[ckom.TypeInfo](t)(ckom.ParseTypeInfo(tc.decl))}
			m := &mockTransport{run: func(context.Context, ckom.TransportRequest) (ckom.TransportResponse, error) {
				return ckom.TransportResponse{Columns: []ckom.ColumnMeta{col}, Rows: [][]any{tc.row}}, nil
			}}
			db := must[*sql.DB](t)(OpenDB(mockClient(t, m)))
			defer db.Close()
			var value any
			err := db.QueryRowContext(t.Context(), "SELECT v").Scan(&value)
			if err == nil || !strings.Contains(err.Error(), tc.want) || errors.Is(err, driver.ErrBadConn) {
				t.Fatal(err)
			}
		})
	}
}
