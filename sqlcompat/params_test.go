package sqlcompat

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	ckom "github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

type valuer struct {
	value driver.Value
	err   error
}

func (v *valuer) Value() (driver.Value, error) { return v.value, v.err }

type namedInt int16
type namedBytes []byte

func TestTypedParameterInference(t *testing.T) {
	instant := time.Date(2026, 1, 2, 3, 4, 5, 123000, time.UTC)
	decimal := cktype.MustParseDecimal("12.3400")
	id := cktype.MustParseUUID("a56f1b0c-9e22-4d88-8a11-7a3fdd37409c")
	dt64 := cktype.MustParseDateTime64("2026-01-02 03:04:05.123", 3)
	clock := cktype.MustParseTime("01:02:03")
	clock64 := cktype.MustParseTime64("01:02:03.456", 3)
	bf := cktype.BFloat16FromFloat32(1.5)
	for _, tc := range []struct {
		input, normalized any
		chType            string
	}{
		{nil, nil, "Nullable(String)"},
		{true, true, "Bool"},
		{int(5), int(5), "Int64"},
		{int8(-1), int8(-1), "Int8"},
		{int16(-2), int16(-2), "Int16"},
		{int32(-3), int32(-3), "Int32"},
		{int64(-4), int64(-4), "Int64"},
		{uint(5), uint(5), "UInt64"},
		{uint8(6), uint8(6), "UInt8"},
		{uint16(7), uint16(7), "UInt16"},
		{uint32(8), uint32(8), "UInt32"},
		{uint64(math.MaxUint64), uint64(math.MaxUint64), "UInt64"},
		{uintptr(9), uint64(9), "UInt64"},
		{float32(1.5), float32(1.5), "Float32"},
		{float64(-1.5), float64(-1.5), "Float64"},
		{[]byte("raw"), []byte("raw"), "String"},
		{namedBytes("raw"), []byte("raw"), "String"},
		{"verbatim ' ?;", "verbatim ' ?;", "String"},
		{namedInt(-5), namedInt(-5), "Int16"},
		{instant, instant, "DateTime64(9, 'UTC')"},
		{netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.1"), "IPv4"},
		{netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("2001:db8::1"), "IPv6"},
		{decimal, decimal, "Decimal(76,4)"},
		{id, id, "UUID"},
		{cktype.Date(900), cktype.Date(900), "Date"},
		{cktype.Date32(-900), cktype.Date32(-900), "Date32"},
		{dt64, dt64, "DateTime64(3, 'UTC')"},
		{clock, clock, "Time"},
		{clock64, clock64, "Time64(3)"},
		{cktype.Int128FromInt64(-128), cktype.Int128FromInt64(-128), "Int128"},
		{cktype.UInt128FromUint64(128), cktype.UInt128FromUint64(128), "UInt128"},
		{cktype.Int256FromInt64(-256), cktype.Int256FromInt64(-256), "Int256"},
		{cktype.UInt256FromUint64(256), cktype.UInt256FromUint64(256), "UInt256"},
		{bf, bf, "BFloat16"},
		{new(&decimal), decimal, "Decimal(76,4)"},
		{cktype.Some(cktype.Some(&decimal)), decimal, "Decimal(76,4)"},
		{cktype.Null[int](), nil, "Nullable(String)"},
		{(*int)(nil), nil, "Nullable(String)"},
		{(*valuer)(nil), nil, "Nullable(String)"},
		{&valuer{value: "from Valuer"}, "from Valuer", "String"},
		{sql.NullInt64{Int64: 42, Valid: true}, int64(42), "Int64"},
	} {
		t.Run(fmt.Sprintf("%T", tc.input), func(t *testing.T) {
			expected := must[ckom.TypeInfo](t)(ckom.ParseTypeInfo(tc.chType))
			m := &mockTransport{run: func(_ context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
				if req.SQL != "SELECT {v:"+expected.String()+"}" || !req.ParamTypes["v"].Equal(expected) || !reflect.DeepEqual(req.Params["v"], tc.normalized) {
					t.Fatalf("%T: SQL %q, type %s, value %#v", tc.input, req.SQL, req.ParamTypes["v"], req.Params["v"])
				}
				return ckom.TransportResponse{}, nil
			}}
			db := must[*sql.DB](t)(OpenDB(mockClient(t, m)))
			defer db.Close()
			_, err := db.ExecContext(t.Context(), "SELECT @v", sql.Named("v", tc.input))
			check(t, err)
		})
	}
}

func TestUnsupportedArguments(t *testing.T) {
	var cycle any
	cycle = &cycle
	cause := errors.New("valuer failed")
	m := &mockTransport{run: func(context.Context, ckom.TransportRequest) (ckom.TransportResponse, error) {
		t.Fatal("invalid argument reached transport")
		return ckom.TransportResponse{}, nil
	}}
	db := must[*sql.DB](t)(OpenDB(mockClient(t, m)))
	defer db.Close()
	for _, input := range []any{
		struct{}{}, []int{1}, map[string]int{}, (chan int)(nil), func() {}, sql.Out{Dest: new(int)},
		cktype.None[int](), &valuer{value: uint64(1)}, &valuer{value: cktype.MustParseDecimal("1.2")},
		&valuer{err: cause}, &valuer{err: driver.ErrBadConn}, cycle, cktype.MustParseDecimal("1e-77"),
	} {
		_, err := db.ExecContext(t.Context(), "SELECT ?", input)
		if !errors.Is(err, ErrUnsupportedValue) || errors.Is(err, driver.ErrSkip) || errors.Is(err, driver.ErrBadConn) {
			t.Fatalf("%T: %v", input, err)
		}
		if v, ok := input.(*valuer); ok && v.err == cause && !errors.Is(err, cause) {
			t.Fatal("valuer cause was lost")
		}
	}
}

func TestBindPlaceholderStyles(t *testing.T) {
	quoted := "SELECT '?''?', 'escape\\' ?', \"@foo\", \"quoted\"\"$1\", `{x:Int64}`, `double``?`, $tag$${bad:?};? $1$tag$, $$@foo;$$, col$1, /* ? /* @bad */ $7 */ ?, ? # @skip\n-- $3"
	for _, tc := range []struct {
		name, query, rewritten string
		args                   []any
		params                 map[string]any
	}{
		{"opaque tokens", quoted, strings.Replace(quoted, "*/ ?, ?", "*/ {cksql_p1:Int64}, {cksql_p2:String}", 1),
			[]any{int64(7), "x'; DROP TABLE sink; --"}, map[string]any{"cksql_p1": int64(7), "cksql_p2": "x'; DROP TABLE sink; --"}},
		{"numbered", "SELECT $2, $1, $2;", "SELECT {cksql_p2:String}, {cksql_p1:UInt8}, {cksql_p2:String}",
			[]any{uint8(5), "s"}, map[string]any{"cksql_p1": uint8(5), "cksql_p2": "s"}},
		{"typed and named", "SELECT { v : Nullable(Decimal(38, 4)) }, @v, @label, @label",
			"SELECT { v : Nullable(Decimal(38, 4)) }, {v:Nullable(Decimal(38, 4))}, {label:String}, {label:String}",
			[]any{sql.Named("label", "north"), sql.Named("v", cktype.Null[cktype.Decimal]())},
			map[string]any{"v": nil, "label": "north"}},
		{"quoted type syntax", "SELECT {label:Enum8('x}?:@q' = 1)}, {label:Enum8('x}?:@q'=1)}",
			"SELECT {label:Enum8('x}?:@q' = 1)}, {label:Enum8('x}?:@q'=1)}",
			[]any{sql.Named("label", "x}?:@q")}, map[string]any{"label": "x}?:@q"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &mockTransport{run: func(_ context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
				if req.SQL != tc.rewritten || !reflect.DeepEqual(req.Params, tc.params) || len(req.ParamTypes) != len(tc.params) {
					t.Fatalf("SQL %q, params %#v, types %#v", req.SQL, req.Params, req.ParamTypes)
				}
				return ckom.TransportResponse{}, nil
			}}
			db := must[*sql.DB](t)(OpenDB(mockClient(t, m)))
			defer db.Close()
			stmt := must[*sql.Stmt](t)(db.PrepareContext(t.Context(), tc.query))
			defer stmt.Close()
			_, err := stmt.ExecContext(t.Context(), tc.args...)
			check(t, err)
		})
	}
}

func TestInvalidSQLAndBindings(t *testing.T) {
	m := &mockTransport{run: func(context.Context, ckom.TransportRequest) (ckom.TransportResponse, error) {
		t.Error("invalid statement reached transport")
		return ckom.TransportResponse{}, errors.New("unexpected transport request")
	}}
	db := must[*sql.DB](t)(OpenDB(mockClient(t, m)))
	defer db.Close()
	for _, query := range []string{
		"SELECT ?; DROP TABLE t", "SELECT @v, ?", "SELECT $0", "SELECT $01", "SELECT $99999999999999999999",
		"SELECT $", "SELECT @", "SELECT @123", "SELECT @" + strings.Repeat("b", 101), "SELECT @ORM_PARAM_x",
		"SELECT {orm_paramX:Int64}", "SELECT {x:Int64}, {x:UInt64}", "SELECT {x:Unknown}",
		"SELECT {x:Nullable(Int64}", "SELECT {x:UInt64", "SELECT {x}", "SELECT {:Int64}",
		"SELECT 'unterminated", "SELECT /* unterminated", "SELECT $x$unterminated", "SELECT \x00",
		"SELECT \xff", "-- only a comment\n",
	} {
		if _, err := db.PrepareContext(t.Context(), query); err == nil {
			t.Errorf("prepared invalid statement %q", query)
		}
	}
	for _, tc := range []struct {
		query   string
		args    []any
		errText string
	}{
		{"SELECT ?", nil, "missing positional"},
		{"SELECT @name", []any{1}, "missing argument"},
		{"SELECT @name", []any{sql.Named("name", 1), sql.Named("name", 2)}, "duplicate"},
		{"SELECT ?", []any{1, 2}, "unused positional"},
		{"SELECT $2", []any{1, 2}, "unused positional"},
		{"SELECT @name", []any{sql.Named("name", 1), sql.Named("unused", 2)}, "unused argument"},
		{"SELECT ?", []any{sql.Named("name", 1)}, "missing positional"},
		{"SELECT 1", []any{sql.Named("bad-name", 1)}, "invalid parameter name"},
		{"SELECT 1", []any{sql.Named("orm_param1", 1)}, "reserved"},
		{"SELECT {x:Int8}", []any{sql.Named("x", 128)}, "parameter x"},
	} {
		_, err := db.ExecContext(t.Context(), tc.query, tc.args...)
		if err == nil || !strings.Contains(err.Error(), tc.errText) || errors.Is(err, driver.ErrBadConn) {
			t.Errorf("%q: %v", tc.query, err)
		}
	}
	if _, err := db.QueryContext(t.Context(), "SELECT ?; SELECT 2"); err == nil {
		t.Fatal("accepted stacked query")
	}
	if _, err := db.QueryContext(t.Context(), "SELECT @missing"); err == nil {
		t.Fatal("queried with a missing binding")
	}
}
