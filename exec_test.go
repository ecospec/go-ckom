package ckom

import (
	"bytes"
	"context"
	stdjson "encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	"net"
	"net/http"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/httpch"
	"github.com/MunMunMiao/go-ckom/internal/nativeblock"
	"github.com/MunMunMiao/go-ckom/internal/tcp"
)

type runtimeStream struct {
	cols          []ColumnMeta
	rows          [][]any
	i             int
	closed        int
	err, closeErr error
}

func (s *runtimeStream) Columns() []TransportColumn { return s.cols }
func (s *runtimeStream) Next() bool {
	if s.i >= len(s.rows) {
		return false
	}
	s.i++
	return true
}
func (s *runtimeStream) Row() []any   { return s.rows[s.i-1] }
func (s *runtimeStream) Err() error   { return s.err }
func (s *runtimeStream) Close() error { s.closed++; return s.closeErr }

type stalledRuntimeBody struct {
	read, closed chan struct{}
}

func (b *stalledRuntimeBody) Read([]byte) (int, error) {
	close(b.read)
	<-b.closed
	return 0, io.ErrClosedPipe
}

func (b *stalledRuntimeBody) Close() error { close(b.closed); return nil }

type runtimeReadConn struct {
	net.Conn
	notify func()
}

func (c runtimeReadConn) Read(p []byte) (int, error) {
	c.notify()
	return c.Conn.Read(p)
}

func TestRuntimeRawRowsCloseInterruptsNext(t *testing.T) {
	check := func(t *testing.T, rows *RawRows, reading <-chan struct{}) {
		t.Helper()
		defer rows.Close()
		next := make(chan bool, 1)
		go func() { next <- rows.Next() }()
		select {
		case <-reading:
		case <-time.After(time.Second):
			t.Fatal("Next did not start reading")
		}
		runtimeMust(t, rows.Close())
		select {
		case ok := <-next:
			runtimeWant(t, ok, false)
		case <-time.After(time.Second):
			t.Fatal("Close did not interrupt Next")
		}
		runtimeMust(t, rows.Err())
		runtimeWant(t, rows.exhausted.Load(), false)
	}
	t.Run("HTTP", func(t *testing.T) {
		body := &stalledRuntimeBody{make(chan struct{}), make(chan struct{})}
		c := runtimeClient(t, Config{RoundTripper: runtimeRoundTrip(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body}, nil
		})})
		rows, err := c.QueryRaw(t.Context(), "SELECT 1", WithExecFormat("JSONEachRow"))
		runtimeMust(t, err)
		check(t, rows, body.read)
	})
	t.Run("Native", func(t *testing.T) {
		dial := runtimeNativeDial(t, func(peer runtimeTCPPeer) {
			_, _, _ = peer.query(t)
			peer.packet(t, tcp.ServerCodeProgress, 9, 8, 7, 6, 5)
			runtimeWant(t, runtimeRead(t, peer.r.ReadUVarInt), uint64(tcp.ClientCodeCancel))
		})
		var armed atomic.Bool
		var reads atomic.Int32
		reading := make(chan struct{})
		c := runtimeClient(t, Config{Addrs: []string{"native:9000"}, DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			raw, err := dial(ctx, network, address)
			return runtimeReadConn{raw, func() {
				if armed.Load() && reads.Add(1) == 2 {
					close(reading)
				}
			}}, err
		}})
		rows, err := c.QueryRaw(t.Context(), "SELECT 1")
		runtimeMust(t, err)
		armed.Store(true)
		check(t, rows, reading)
		runtimeWant(t, rows.Statistics().RowsRead, uint64(9))
	})
}

func TestRuntimeRawRowsObservationDoesNotAllocatePerRow(t *testing.T) {
	rows := &RawRows{
		ctx: t.Context(), done: func() {}, observation: &observation{},
		res: TransportResponse{Rows: [][]any{{uint64(1)}}},
	}
	allocs := testing.AllocsPerRun(100, func() {
		rows.bufferIndex = 0
		rows.Next()
	})
	runtimeWant(t, allocs, 0.0)
	runtimeWant(t, rows.observedRows.Load() > 0, true)
}

func typedRuntimeClient(t *testing.T, cols []ColumnMeta, rows ...[]any) *Client {
	t.Helper()
	return runtimeClient(t, Config{Transport: runtimeTransportFunc(func(_ context.Context, _ TransportRequest) (TransportResponse, error) {
		return TransportResponse{Columns: cols, Rows: rows}, nil
	})})
}

func TestRuntimeTypedRows(t *testing.T) {
	i := As(Literal(Int32(), 1), "a")
	j := As(Literal(String(), "two"), "b")
	k := As(Literal(Bool(), true), "c")
	l := As(Literal(UInt64(), 4), "d")
	m := As(Literal(Float64(), 5), "e")
	q := Select()
	cols := []ColumnMeta{{"e", Float64().TypeInfo()}, {"c", Bool().TypeInfo()}, {"a", Int32().TypeInfo()}, {"d", UInt64().TypeInfo()}, {"b", String().TypeInfo()}}
	c := typedRuntimeClient(t, cols, []any{5.0, true, int32(1), uint64(4), "two"})
	ctx := t.Context()
	runtimeWant(t, runtimeRead(t, func() (int32, error) { return q.Select1(i).One(ctx, c) }), int32(1))
	runtimeWant(t, runtimeRead(t, func() (Row2[int32, string], error) { return q.Select2(i, j).One(ctx, c) }), Row2[int32, string]{1, "two"})
	runtimeWant(t, runtimeRead(t, func() (Row3[int32, string, bool], error) { return q.Select3(i, j, k).One(ctx, c) }), Row3[int32, string, bool]{1, "two", true})
	runtimeWant(t, runtimeRead(t, func() (Row4[int32, string, bool, uint64], error) { return q.Select4(i, j, k, l).One(ctx, c) }), Row4[int32, string, bool, uint64]{1, "two", true, 4})
	runtimeWant(t, runtimeRead(t, func() (Row5[int32, string, bool, uint64, float64], error) {
		return q.Select5(i, j, k, l, m).One(ctx, c)
	}), Row5[int32, string, bool, uint64, float64]{1, "two", true, 4, 5})

	empty := typedRuntimeClient(t, nil)
	_, err := q.Select1(i).One(ctx, empty)
	runtimeWant(t, errors.Is(err, ErrNoRows), true)
	multiple := typedRuntimeClient(t, cols, []any{5.0, true, int32(3), uint64(4), "two"}, []any{5.0, true, int32(4), uint64(4), "two"})
	_, err = q.Select1(i).One(ctx, multiple)
	runtimeWant(t, errors.Is(err, ErrMultipleRows), true)
	var zero QueryRows[uint8]
	_, err = zero.ToSQL()
	requireKind(t, err, ErrorKindClientValidation)
	_, err = q.Select1(i).All(ctx, nil)
	requireKind(t, err, ErrorKindClientValidation)
	_, err = q.Select1(i).All(ctx, c, WithExecSettings(Settings{"QUERY_ID": 1}))
	requireKind(t, err, ErrorKindClientValidation)
	_, err = q.Select1(i).All(ctx, c, WithExecParams(map[string]any{"orm_param_x": 1}))
	requireKind(t, err, ErrorKindClientValidation)
	_, err = q.Select1(i).All(ctx, c, WithExecParams(map[string]any{"x": 1}))
	runtimeMust(t, err)

	for idx, c := range []*Client{multiple, nil, typedRuntimeClient(t, []ColumnMeta{{"a", Int32().TypeInfo()}}, []any{"bad"})} {
		var n, errs int
		for _, err := range q.Select1(i).Stream(ctx, c) {
			if err != nil {
				errs++
			} else {
				n++
			}
		}
		if idx == 0 {
			runtimeWant(t, n, 2)
			runtimeWant(t, errs, 0)
		} else {
			runtimeWant(t, n, 0)
			runtimeWant(t, errs, 1)
		}
	}
}

func TestRuntimeRowBinder(t *testing.T) {
	type row struct {
		A int32
		B string
		C int32
	}
	a := As(Literal(Int32(), 3), "a")
	b := As(Literal(String(), "b"), "b")
	q := Select()
	c := typedRuntimeClient(t, []ColumnMeta{{"a", Int32().TypeInfo()}, {"b", String().TypeInfo()}}, []any{int32(3), "hello"}, []any{int32(8), "world"})
	rows := q.SelectRow(func(binder *RowBinder, r *row) { binder.Bind(a, &r.A); binder.Bind(b, &r.B) })
	out, err := rows.All(t.Context(), c)
	runtimeMust(t, err)
	runtimeWant(t, reflect.DeepEqual(out, []row{{A: 3, B: "hello"}, {A: 8, B: "world"}}), true)
	var capture int32
	var calls int
	for _, f := range []func(*RowBinder, *row){
		nil,
		func(*RowBinder, *row) {},
		func(b *RowBinder, r *row) { b.Bind[int32](nil, &r.A) },
		func(b *RowBinder, _ *row) { b.Bind(a, nil) },
		func(b *RowBinder, r *row) { b.Bind(a, &r.A); b.Bind(a, &r.A) },
		func(b *RowBinder, _ *row) { b.Bind(a, &capture) },
		func(*RowBinder, *row) { panic("bad mapper") },
		func(b *RowBinder, r *row) {
			calls++
			if calls == 1 {
				b.Bind(a, &r.A)
			} else {
				b.Bind(a, &r.C)
			}
		},
	} {
		_, err := q.SelectRow(f).ToSQL()
		requireKind(t, err, ErrorKindClientValidation)
	}
	calls = 0
	rows = q.SelectRow(func(b *RowBinder, r *row) {
		calls++
		b.Bind(a, &r.A)
		if calls > 2 {
			b.Bind(a, &r.C)
		}
	})
	_, err = rows.All(t.Context(), c)
	requireKind(t, err, ErrorKindClientValidation)
	calls = 0
	rows = q.SelectRow(func(b *RowBinder, r *row) {
		calls++
		if calls > 2 {
			b.Bind(As(Literal(Int32(), 2), "a"), &r.A)
		} else {
			b.Bind(a, &r.A)
		}
	})
	_, err = rows.All(t.Context(), c)
	requireKind(t, err, ErrorKindClientValidation)
}

func TestRowBinderColumnComparison(t *testing.T) {
	a := Column("a", Int32())
	b := Column("b", Int32())
	if !sameBindingExpression(a, a) || sameBindingExpression(a, b) {
		t.Fatal("row binder must distinguish different column references")
	}
}

func TestRuntimeStructScan(t *testing.T) {
	type Embedded struct {
		Name string `ch:"name"`
		X    int32  `db:"number"`
	}
	type row struct {
		*Embedded
		Number  int64 `db:"number"`
		Ignore  bool  `db:"-"`
		private int
	}
	q := Select()
	a := As(Literal(Int32(), 1), "number")
	b := As(Literal(String(), "name"), "name")
	cols := []ColumnMeta{{"name", String().TypeInfo()}, {"number", Int64().TypeInfo()}}
	c := typedRuntimeClient(t, cols, []any{"Sam", int64(9)})
	v, err := q.ScanStructs[row](a, b).One(t.Context(), c)
	runtimeMust(t, err)
	runtimeWant(t, v.Number, int64(9))
	runtimeWant(t, v.Embedded.Name, "Sam")
	runtimeWant(t, v.Embedded.X, int32(0))
	_, err = q.Select(a, b).ScanStructs[row]().ToSQL()
	runtimeMust(t, err)
	t.Run("invalid layouts and projections", func(t *testing.T) {
		type duplicate struct {
			A int `db:"number"`
			B int `ch:"number"`
		}
		_, err := q.ScanStructs[duplicate](a).ToSQL()
		requireKind(t, err, ErrorKindClientValidation)
		_, err = q.ScanStructs[string](a).ToSQL()
		requireKind(t, err, ErrorKindClientValidation)
		_, err = q.ScanStructs[row](As(Literal(Int32(), 3), "unknown")).ToSQL()
		requireKind(t, err, ErrorKindClientValidation)
		_, err = q.ScanStructs[row](Literal(Int32(), 3)).ToSQL()
		requireKind(t, err, ErrorKindClientValidation)
		_, err = q.ScanStructs[row](a, a).ToSQL()
		requireKind(t, err, ErrorKindClientValidation)
		_, err = q.ScanStructs[row]().ToSQL()
		requireKind(t, err, ErrorKindClientValidation)
	})
}

func TestRuntimeCountAndJoinSettings(t *testing.T) {
	builder := NewTableBuilder("row_count", MergeTree{})
	id := AddColumn(builder, Column("id", UInt64()))
	table := builder.Build(TableOptions{OrderBy: []AnyExpr{id}})
	q := Prewhere(From(table), Gt(id, 0)).Select(id).Where(Lt(id, 20)).OrderBy(Asc(id)).LimitBy(2, id).Limit(3).Offset(1)
	trimmed, err := q.CountRows().ToSQL()
	runtimeMust(t, err)
	for _, match := range []string{"count()", "PREWHERE", "WHERE"} {
		runtimeWant(t, strings.Contains(trimmed.Statement, match), true)
	}
	for _, match := range []string{"ORDER BY", "LIMIT", "OFFSET"} {
		runtimeWant(t, strings.Contains(trimmed.Statement, match), false)
	}
	full, err := q.CountQuery().ToSQL(nil, PrettySQL())
	runtimeMust(t, err)
	for _, match := range []string{"count()", "LIMIT", "OFFSET"} {
		runtimeWant(t, strings.Contains(full.Statement, match), true)
	}
	for _, invalid := range []Query[MergeTree]{q.Distinct(), q.GroupBy(id), q.WithTotals(), q.Having(Gt(id, 2)), q.UnionAll(q)} {
		_, err := invalid.CountRows().ToSQL()
		requireKind(t, err, ErrorKindClientValidation)
	}
	_, err = (Query[Memory]{}).CountQuery().ToSQL(WithCompilerSettings(SettingKV("invalid-key", 1)))
	requireKind(t, err, ErrorKindClientValidation)

	right := table.As("rhs")
	rid := ColFrom(right, id)
	joined, scope := From(table).LeftJoinScoped(right, EqExpr(id, rid), WithMatchMarker("matched"))
	marker := As(scope.MatchMarker(), "present")
	log := NewRecordingTransport(nil)
	c := runtimeClient(t, Config{Transport: log})
	_, err = joined.Select1(marker).All(t.Context(), c, WithExecSettings(Settings{"join_use_nulls": 0}))
	requireKind(t, err, ErrorKindClientValidation)
	runtimeWant(t, len(log.Requests()), 0)
	result := typedRuntimeClient(t, []ColumnMeta{{"present", Nullable(UInt8()).TypeInfo()}}, []any{uint8(1)}, []any{nil})
	values, err := joined.Select1(marker).All(t.Context(), result)
	runtimeMust(t, err)
	runtimeWant(t, reflect.DeepEqual(values, []cktype.Option[uint8]{cktype.Some(uint8(1)), cktype.Null[uint8]()}), true)
}

func TestRuntimeRawRowsAndTotals(t *testing.T) {
	v := func(s string) jsontext.Value { return jsontext.Value(s) }
	server := &httpch.JSONResult{
		Meta: []httpch.JSONMetaColumn{{Name: "i", Type: "UInt64"}, {Name: "s", Type: "Nullable(String)"}},
		Data: []map[string]jsontext.Value{{"i": v(`"19"`), "s": v("null")}, {"i": v("20"), "s": v(`"name"`)}},
		Rows: 2, RowsBeforeLimitAtLeast: new(int64(4)),
		Totals: v(`{"i":"39","s":null}`), Extremes: v(`{"min":{"i":19,"s":null},"max":{"i":20,"s":"name"}}`),
		Statistics: &httpch.JSONStatistics{Elapsed: .1, RowsRead: 4, BytesRead: 400},
	}
	res, err := jsonResponse(server)
	runtimeMust(t, err)
	c := runtimeClient(t, Config{Transport: runtimeTransportFunc(func(context.Context, TransportRequest) (TransportResponse, error) { return res, nil })})
	raw, err := c.RawQuery(t.Context(), "SELECT 1")
	runtimeMust(t, err)
	defer raw.Close()
	runtimeWant(t, raw.Columns()[0].Name, "i")
	runtimeWant(t, errors.Is(raw.ScanRow(), ErrNoRows), true)
	runtimeWant(t, raw.Next(), true)
	var i uint64
	var s *string
	runtimeMust(t, raw.ScanRow(&i, &s))
	runtimeWant(t, i, uint64(19))
	runtimeWant(t, s, nil)
	runtimeWant(t, IsDecodeError(raw.ScanRow(&i)), true)
	runtimeWant(t, IsDecodeError(raw.ScanRow(i, &s)), true)
	runtimeWant[any](t, raw.Row()[0], "19")
	rows, err := Select().Select2(As(Literal(UInt64(), 1), "i"), As(Literal(Nullable(String()), cktype.Null[string]()), "s")).AllWithTotals(t.Context(), c)
	runtimeMust(t, err)
	runtimeWant(t, rows.HasTotals, true)
	runtimeWant(t, rows.Totals.V1, uint64(39))
	runtimeWant(t, rows.Totals.V2.IsNull(), true)
	runtimeWant(t, rows.Statistics.Elapsed, 100*time.Millisecond)
	runtimeWant(t, rows.Statistics.RowsBeforeLimitAtLeast, uint64(4))
	runtimeWant(t, len(rows.Rows), 2)
	extremes, ok := raw.Extremes()
	runtimeWant(t, ok, true)
	runtimeWant(t, fmt.Sprint(extremes[0][0]), "19")
	total, ok := raw.Totals()
	runtimeWant(t, ok, true)
	runtimeWant[any](t, total[0], "39")
	_, ok = (&RawRows{}).Extremes()
	runtimeWant(t, ok, false)
	_, ok = (&RawRows{}).Totals()
	runtimeWant(t, ok, false)
	for _, bad := range []*httpch.JSONResult{
		{Meta: []httpch.JSONMetaColumn{{Name: "a", Type: "broken("}}},
		{Meta: []httpch.JSONMetaColumn{{Name: "a", Type: "String"}, {Name: "a", Type: "Bool"}}},
		{Totals: v("[]")}, {Extremes: v("42")},
	} {
		_, err := jsonResponse(bad)
		runtimeWant(t, IsDecodeError(err), true)
	}
	fallback, err := jsonResponse(&httpch.JSONResult{Data: []map[string]jsontext.Value{{"b": v("[]"), "a": v("{}")}}})
	runtimeMust(t, err)
	runtimeWant(t, fallback.Columns[0].Name, "a")
	runtimeWant(t, reflect.DeepEqual(publicCells([]any{v(`{"array":[1,2]}`), missingColumn{}, []byte("abc")})[2], []byte("abc")), true)
}

func TestRuntimeStreamAndDecodeFailure(t *testing.T) {
	failure := errors.New("stream interrupted")
	for _, tc := range []struct {
		streams  []*runtimeStream
		expected error
	}{
		{[]*runtimeStream{{rows: [][]any{{int32(1)}}, err: failure}}, failure},
		{[]*runtimeStream{{closeErr: failure}}, failure},
		{[]*runtimeStream{{rows: [][]any{{"bad"}}}}, nil},
	} {
		s := tc.streams[0]
		s.cols = []ColumnMeta{{"x", Int32().TypeInfo()}}
		var finishes []QueryEnd
		c := runtimeClient(t, Config{Transport: runtimeTransportFunc(func(context.Context, TransportRequest) (TransportResponse, error) {
			return TransportResponse{Stream: s}, nil
		}),
			Plugins: []QueryPlugin{runtimePlugin(func(context.Context, QueryStart) QueryScope {
				return QueryScope{Finish: func(e QueryEnd) { finishes = append(finishes, e) }}
			})}})
		_, err := Select().Select1(As(Literal(Int32(), 1), "x")).All(t.Context(), c)
		if tc.expected != nil {
			runtimeWant(t, errors.Is(err, tc.expected), true)
		} else {
			runtimeWant(t, IsDecodeError(err), true)
		}
		runtimeWant(t, s.closed, 1)
		runtimeWant(t, len(finishes), 1)
		runtimeWant(t, finishes[0].HasRows, true)
	}
	ctx, cancel := context.WithCancel(t.Context())
	s := &runtimeStream{rows: [][]any{{uint64(1)}}}
	c := runtimeClient(t, Config{Transport: runtimeTransportFunc(func(context.Context, TransportRequest) (TransportResponse, error) {
		return TransportResponse{Stream: s}, nil
	})})
	raw, err := c.QueryRaw(ctx, "SELECT 1")
	runtimeMust(t, err)
	cancel()
	runtimeWant(t, raw.Next(), false)
	requireKind(t, raw.Err(), ErrorKindAborted)
	runtimeMust(t, raw.Close())
	runtimeWant(t, s.closed, 1)
}

func TestRuntimeDecodeDecimalScale(t *testing.T) {
	decimal, err := ParseTypeInfo("Decimal(10, 2)")
	runtimeMust(t, err)
	stringType, err := ParseTypeInfo("String")
	runtimeMust(t, err)
	for _, tc := range []struct {
		name   string
		source any
		typ    TypeInfo
		want   string
		scale  int32
	}{
		{"quoted JSON", jsontext.Value(`"22"`), decimal, "22.00", 2},
		{"negative JSON", jsontext.Value(`"-22.5"`), decimal, "-22.50", 2},
		{"bare JSON", jsontext.Value("22"), decimal, "22.00", 2},
		{"text", "22", decimal, "22.00", 2},
		{"JSON number", stdjson.Number("22.500"), decimal, "22.50", 2},
		{"float", float64(-22.5), decimal, "-22.50", 2},
		{"native value", cktype.MustParseDecimal("22.00"), decimal, "22.00", 2},
		{"decimal with different scale", cktype.MustParseDecimal("22.000"), decimal, "22.00", 2},
		{"String metadata", jsontext.Value(`"12.34"`), stringType, "12.34", 2},
		{"absent metadata", "12.34", TypeInfo{}, "12.34", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out cktype.Decimal
			runtimeMust(t, scanCells([]any{tc.source}, []ColumnMeta{{"v", tc.typ}}, 0, []any{&out}))
			runtimeWant(t, out.String(), tc.want)
			runtimeWant(t, out.Scale(), tc.scale)
		})
	}
	nullable, err := ParseTypeInfo("Nullable(Decimal64(2))")
	runtimeMust(t, err)
	var option cktype.Option[cktype.Decimal]
	var pointer *cktype.Decimal
	cols := []ColumnMeta{{"option", nullable}, {"pointer", nullable}}
	targets := []any{&option, &pointer}
	runtimeMust(t, scanCells([]any{jsontext.Value(`"22"`), jsontext.Value(`"-22.5"`)}, cols, 0, targets))
	out, present := option.Get()
	runtimeWant(t, present, true)
	runtimeWant(t, out.String(), "22.00")
	runtimeWant(t, out.Scale(), int32(2))
	runtimeWant(t, pointer.String(), "-22.50")
	runtimeWant(t, pointer.Scale(), int32(2))
	runtimeMust(t, scanCells([]any{jsontext.Value("null"), jsontext.Value("null")}, cols, 1, targets))
	runtimeWant(t, option.IsNull(), true)
	runtimeWant(t, pointer, nil)

	for _, tc := range []struct {
		source jsontext.Value
		want   error
	}{
		{jsontext.Value(`"22.125"`), cktype.ErrDecimalInexact},
		{jsontext.Value("100000000"), nil},
		{jsontext.Value("1e4096"), cktype.ErrDecimalBudget},
	} {
		t.Run(string(tc.source), func(t *testing.T) {
			out := cktype.MustParseDecimal("7")
			err := scanCells([]any{tc.source}, []ColumnMeta{{"v", decimal}}, 0, []any{&out})
			runtimeWant(t, IsDecodeError(err), true)
			if tc.want != nil {
				runtimeWant(t, errors.Is(err, tc.want), true)
			} else {
				runtimeWant(t, strings.Contains(errors.Unwrap(err).Error(), "coefficient exceeds"), true)
			}
			runtimeWant(t, out.String(), "7")
		})
	}
}

func TestRuntimeHTTPJSONDecimalScale(t *testing.T) {
	for _, tc := range []struct{ format, response string }{
		{"JSON", `{"meta":[{"name":"v","type":"Decimal(38, 2)"}],"data":[{"v":"22"},{"v":-22.5}],"rows":2}`},
		{"JSONEachRow", "{\"v\":\"22\"}\n{\"v\":-22.5}\n"},
	} {
		t.Run(tc.format, func(t *testing.T) {
			rt := runtimeRoundTrip(func(r *http.Request) (*http.Response, error) {
				runtimeWant(t, strings.HasSuffix(readRuntimeBody(t, r.Body), "\nFORMAT "+tc.format), true)
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.response))}, nil
			})
			c := runtimeClient(t, Config{RoundTripper: rt, DefaultHTTPFormat: tc.format})
			expr := As(Literal(Decimal(38, 2), cktype.MustParseDecimal("22.00")), "v")
			rows, err := Select().Select1(expr).All(t.Context(), c)
			runtimeMust(t, err)
			runtimeWant(t, len(rows), 2)
			for i, want := range []string{"22.00", "-22.50"} {
				runtimeWant(t, rows[i].String(), want)
				runtimeWant(t, rows[i].Scale(), int32(2))
			}
		})
	}
}

func TestRuntimeDecodeMatrix(t *testing.T) {
	type color string
	var bfloat cktype.BFloat16
	var f32 float32
	var f64 float64
	var wide cktype.Int256
	var datetime cktype.DateTime64
	var clock cktype.Time
	var clock64 cktype.Time64
	var addr netip.Addr
	var instant time.Time
	var bytesOut []byte
	var uintVal uint8
	var intVal int8
	var boolVal bool
	var enum color
	var doc cktype.JSONDoc
	var dyn cktype.Dynamic
	var variant cktype.Variant
	var dec cktype.Decimal
	var guid cktype.UUID
	var geo cktype.MultiPolygon
	var date cktype.Date
	var date32 cktype.Date32
	var qbit cktype.QBit[float32]
	var aggregate cktype.AggState[uint64]
	var tuple Pair[uint8, string]
	var wideOption cktype.Option[[]int64]
	var stringPtr *string
	var mapSlice []cktype.MapEntry[string, uint64]
	var mapHash map[uint8]string
	var out any
	val := func(s string) jsontext.Value { return jsontext.Value(s) }
	for _, tc := range []struct {
		dest  any
		value any
		typ   string
	}{
		{&bfloat, val(`"nan"`), "BFloat16"}, {&f32, val(`"inf"`), "Float32"}, {&f64, val(`"-inf"`), "Float64"},
		{&wide, val(`"99"`), "Int256"}, {&datetime, val(`"2026-01-04T05:06:07.123Z"`), "DateTime64(3)"},
		{&clock, val(`"02:03:04Z"`), "Time"}, {&clock64, val(`"02:03:04.123Z"`), "Time64(3)"},
		{&addr, val(`"2001:db8::1"`), "IPv6"}, {&instant, val(`"2026-01-04 05:06:07"`), "DateTime('UTC')"},
		{&bytesOut, val(`"a\u0000b"`), "String"}, {&enum, val(`"red"`), "String"},
		{&uintVal, val(`"255"`), "UInt8"}, {&intVal, val("-128"), "Int8"}, {&boolVal, val("true"), "Bool"},
		{&doc, val(`{"value":42}`), "JSON"}, {&dyn, val(`{"type":"UInt64","value":"7"}`), "Dynamic"},
		{&variant, val(`{"type":"String","value":"ok"}`), "Variant(String, UInt64)"},
		{&dec, val(`"12.34"`), "Decimal(10, 2)"}, {&guid, val(`"00112233-4455-6677-8899-aabbccddeeff"`), "UUID"},
		{&geo, val(`[[[[1,2],[3,4],[5,6]]]]`), "MultiPolygon"}, {&date, val(`"2024-02-29"`), "Date"}, {&date32, val(`"1930-02-28"`), "Date32"},
		{&qbit, val("[1,2,3]"), "QBit(Float32,3)"}, {&aggregate, val(`{"signature":"sum(UInt64)","payload":"AQI="}`), "AggregateFunction(sum, UInt64)"},
		{&tuple, val(`{"first":"8","second":"x"}`), "Tuple(first UInt8, second String)"},
		{&wideOption, val(`["-9223372036854775808","3"]`), "Array(Int64)"},
		{&stringPtr, val(`"owned"`), "Nullable(String)"},
		{&mapSlice, val(`{"a":"9","a":10}`), "Map(String, UInt64)"}, {&mapHash, val(`{"1":"x","2":"y"}`), "Map(UInt8, String)"},
		{&out, val(`{"numbers":[1,2]}`), "JSON"},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			meta, err := ParseTypeInfo(tc.typ)
			runtimeMust(t, err)
			runtimeMust(t, scanCells([]any{tc.value}, []ColumnMeta{{"v", meta}}, 0, []any{tc.dest}))
		})
	}
	runtimeWant(t, math.IsNaN(float64(bfloat.Float32())), true)
	runtimeWant(t, math.IsInf(float64(f32), 1), true)
	runtimeWant(t, math.IsInf(f64, -1), true)
	runtimeWant(t, wide.String(), "99")
	runtimeWant(t, datetime.Precision(), uint8(3))
	runtimeWant(t, clock64.Precision(), uint8(3))
	runtimeWant(t, addr.String(), "2001:db8::1")
	runtimeWant(t, instant.Year(), 2026)
	runtimeWant(t, string(bytesOut), "a\x00b")
	runtimeWant(t, enum, color("red"))
	runtimeWant(t, uintVal, uint8(255))
	runtimeWant(t, intVal, int8(-128))
	runtimeWant(t, boolVal, true)
	runtimeWant(t, variant.Type(), "String")
	runtimeWant(t, dyn.Type(), "UInt64")
	runtimeWant(t, tuple, Pair[uint8, string]{8, "x"})
	value, ok := wideOption.Get()
	runtimeWant(t, ok, true)
	runtimeWant(t, slices.Equal(value, []int64{math.MinInt64, 3}), true)
	if stringPtr == nil || *stringPtr != "owned" {
		t.Fatal(stringPtr)
	}
	runtimeWant(t, len(mapSlice), 2)
	runtimeWant(t, mapSlice[0].Value, uint64(9))
	runtimeWant(t, mapSlice[1].Value, uint64(10))
	runtimeWant(t, mapHash[2], "y")
	runtimeWant(t, qbit.Dim(), 3)
	runtimeWant(t, aggregate.Len(), 2)

	original := []byte("abc")
	runtimeMust(t, scanCells([]any{original}, nil, 0, []any{&bytesOut}))
	original[0] = 'z'
	runtimeWant(t, string(bytesOut), "abc")
	for _, test := range []struct{ value, dst any }{
		{missingColumn{}, &stringPtr}, {val("null"), &uintVal}, {val(`"256"`), &uintVal}, {val("128"), &intVal},
		{val("1.5"), &uintVal}, {val(`"wrong"`), &addr}, {[]any{uint8(1)}, &tuple}, {"wrong", &tuple}, {[]uint8{1}, new([2]uint8)},
		{[]any{1}, &mapHash}, {val("true"), &tuple}, {val("[]"), &mapHash}, {struct{}{}, &bfloat},
	} {
		e := scanCells([]any{test.value}, nil, 2, []any{test.dst})
		if !IsDecodeError(e) {
			t.Fatalf("decode %T(%v) into %T: %v", test.value, test.value, test.dst, e)
		}
	}
	runtimeMust(t, scanCells([]any{nil, nil, nil}, nil, 0, []any{&wideOption, &mapHash, &stringPtr}))
	runtimeWant(t, wideOption.IsNull(), true)
	runtimeWant(t, stringPtr, nil)
	runtimeMust(t, scanCells([]any{[]cktype.MapEntry[any, any]{{Key: "a", Value: uint64(7)}}, []any{uint8(4), "a"}, uint8(1)}, nil, 0, []any{&mapSlice, &tuple, &boolVal}))
	runtimeWant(t, mapSlice[0].Value, uint64(7))
	runtimeWant(t, boolVal, true)
	runtimeMust(t, scanCells([]any{map[uint8]string{3: "z"}, datetime, time.Unix(30, 0), []byte("ok")}, nil, 0, []any{&mapHash, &instant, &datetime, new(string)}))
	runtimeWant(t, mapHash[3], "z")
	runtimeWant(t, instant.Year(), 2026)
}

func TestRuntimeBlockSchemaMismatch(t *testing.T) {
	first, err := nativeblock.NewBlock(nativeblock.NamedColumn{Name: "a", Column: &nativeblock.ColUInt8{}})
	runtimeMust(t, err)
	second, err := nativeblock.NewBlock(nativeblock.NamedColumn{Name: "a", Column: &nativeblock.ColUInt8{}}, nativeblock.NamedColumn{Name: "b", Column: &nativeblock.ColUInt8{}})
	runtimeMust(t, err)
	i := -1
	blocks := []*nativeblock.Block{first, second}
	stream := blockRows{next: func() bool { i++; return i < len(blocks) }, block: func() *nativeblock.Block { return blocks[i] }, err: func() error { return nil }}
	runtimeWant(t, stream.Next(), false)
	runtimeWant(t, IsDecodeError(stream.Err()), true)
}

func TestRuntimeOuterJoinProjectionNames(t *testing.T) {
	left := NewTableBuilder("join_left", Memory{})
	leftID := AddColumn(left, Column("id", Int32()))
	right := NewTableBuilder("join_right", Memory{})
	rightID := AddColumn(right, Column("id", Int32()))
	label := AddColumn(right, Column("label", String()))
	query, scope := From(left.Build()).LeftJoinScoped(right.Build(), EqExpr(leftID, rightID))
	computed := JoinedNullable(scope, TypedFuncExpr[int64]("plus", Int64().TypeInfo(), rightID, Literal(Int32(), 1)))
	selectRows := query.Select4(leftID, As(JoinedNullable(scope, rightID), "right_id"), JoinedPtr(scope, label), As(computed, "computed"))

	cols := []ColumnMeta{
		{"computed", Nullable(Int64()).TypeInfo()},
		{"join_left.id", Int32().TypeInfo()},
		{"right_id", Nullable(Int32()).TypeInfo()},
		{"join_right.label", Nullable(String()).TypeInfo()},
	}
	for _, tc := range []struct {
		name string
		rows [][]any
	}{
		{"http", [][]any{
			{jsontext.Value("3"), jsontext.Value("2"), jsontext.Value("2"), jsontext.Value(`"matched"`)},
			{jsontext.Value("null"), jsontext.Value("4"), jsontext.Value("null"), jsontext.Value("null")},
		}},
		{"native", [][]any{{int64(3), int32(2), int32(2), "matched"}, {nil, int32(4), nil, nil}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := typedRuntimeClient(t, cols, tc.rows...)
			rows, err := selectRows.All(t.Context(), client)
			runtimeMust(t, err)
			if len(rows) != 2 || rows[0].V1 != 2 || rows[0].V2 != cktype.Some(int32(2)) ||
				rows[0].V3 == nil || *rows[0].V3 != "matched" || rows[0].V4 != cktype.Some(int64(3)) ||
				rows[1].V1 != 4 || !rows[1].V2.IsNull() || rows[1].V3 != nil || !rows[1].V4.IsNull() {
				t.Fatalf("outer join rows = %+v", rows)
			}

			// ClickHouse also qualifies a joined column when the left column is not projected.
			client = typedRuntimeClient(t, []ColumnMeta{{"join_right.id", Nullable(Int32()).TypeInfo()}},
				[]any{tc.rows[0][2]}, []any{tc.rows[1][2]})
			ids, err := query.Select1(JoinedNullable(scope, rightID)).All(t.Context(), client)
			runtimeMust(t, err)
			if want := []cktype.Option[int32]{cktype.Some(int32(2)), cktype.Null[int32]()}; !slices.Equal(ids, want) {
				t.Fatalf("joined IDs = %v, want %v", ids, want)
			}
		})
	}
}

func TestRuntimeJSONDocumentTargets(t *testing.T) {
	type payload struct {
		ID  uint64 `json:"id"`
		Tag string `json:"tag"`
	}
	const document = `{"id":9007199254740993,"tag":"123"}`
	const quoted = `{"id":"9007199254740993","tag":"123"}`
	const emptyDocument = "{\n\t}"
	typ := JSON(JSONHintPath("id", UInt64())).TypeInfo()
	for _, tc := range []struct {
		name, raw    string
		value, empty any
		id           any
	}{
		{"http", quoted, jsontext.Value(quoted), jsontext.Value(emptyDocument), "9007199254740993"},
		{"native", document, cktype.MustParseJSONDoc([]byte(document)), cktype.JSONDoc{}, stdjson.Number("9007199254740993")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, dst := range []any{new(cktype.JSONDoc), new(map[string]any), new(stdjson.RawMessage), new(payload)} {
				runtimeMust(t, scanCells([]any{tc.value}, []ColumnMeta{{"payload", typ}}, 0, []any{dst}))
				switch p := dst.(type) {
				case *cktype.JSONDoc:
					runtimeWant(t, p.String(), tc.raw)
				case *map[string]any:
					runtimeWant(t, (*p)["id"], tc.id)
				case *stdjson.RawMessage:
					runtimeWant(t, string(*p), tc.raw)
				case *payload:
					runtimeWant(t, *p, payload{ID: 9007199254740993, Tag: "123"})
				}
			}
			var empty cktype.JSONDoc
			runtimeMust(t, scanCells([]any{tc.empty}, []ColumnMeta{{"payload", typ}}, 0, []any{&empty}))
			runtimeWant(t, empty.String(), "{}")
		})
	}
}

func TestRuntimeHTTPFloat32Boundary(t *testing.T) {
	rt := runtimeRoundTrip(func(r *http.Request) (*http.Response, error) {
		const response = `{"meta":[{"name":"f","type":"Float32"}],"data":[{"f":-3.4028235e38}],"rows":1}`
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(response))}, nil
	})
	client := runtimeClient(t, Config{RoundTripper: rt})
	got, err := Select().Select1(As(Literal(Float32(), 0), "f")).One(t.Context(), client)
	runtimeMust(t, err)
	runtimeWant(t, math.Float32bits(got), math.Float32bits(-math.MaxFloat32))
}

func TestRuntimeHTTPQuotedSpecialFloats(t *testing.T) {
	type jsonPayload struct {
		F float64 `json:"f"`
	}
	cols := []ColumnMeta{
		{"f32", Float32().TypeInfo()},
		{"f64", Float64().TypeInfo()},
		{"bf", BFloat16().TypeInfo()},
		{"doc", JSON(JSONHintPath("f", Float64())).TypeInfo()},
	}
	for _, token := range []string{"-nan", "+nan", "nan", "-inf", "+inf"} {
		cells := []any{jsontext.Value(`"` + token + `"`), jsontext.Value(`"` + token + `"`), jsontext.Value(`"` + token + `"`), jsontext.Value(`{"f":"` + token + `"}`)}
		var f32 float32
		var f64 float64
		var bf cktype.BFloat16
		var doc jsonPayload
		runtimeMust(t, scanCells(cells, cols, 0, []any{&f32, &f64, &bf, &doc}))
		wantNaN := strings.Contains(strings.ToLower(token), "nan")
		if wantNaN {
			if !math.IsNaN(float64(f32)) || !math.IsNaN(f64) || !math.IsNaN(float64(bf.Float32())) || !math.IsNaN(doc.F) {
				t.Fatalf("%s decoded non-NaN: %v %v %v %v", token, f32, f64, bf.Float32(), doc.F)
			}
			continue
		}
		wantInf := 1
		if strings.HasPrefix(token, "-") {
			wantInf = -1
		}
		if !math.IsInf(float64(f32), wantInf) || !math.IsInf(f64, wantInf) || !math.IsInf(float64(bf.Float32()), wantInf) || !math.IsInf(doc.F, wantInf) {
			t.Fatalf("%s decoded wrong Inf: %v %v %v %v", token, f32, f64, bf.Float32(), doc.F)
		}
	}
}

func TestRuntimeTypedJSONBindings(t *testing.T) {
	const envelope = `{"meta":[{"name":"id","type":"UInt64"},{"name":"flags","type":"Array(UInt8)"}],"data":[{"flags":[255, 2],"\u0069d":"1"},{"id":2,"flags":["3"]}],"rows":2}`
	client := runtimeClient(t, Config{RoundTripper: runtimeRoundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(envelope)), Request: r}, nil
	})})
	table := NewTableBuilder("binder_test", NewNullEngine())
	id := AddColumn(table, Column("id", UInt64()))
	flags := AddColumn(table, Column("flags", Array(UInt8())))
	type row struct {
		ID    uint64 `ch:"id"`
		Flags []byte `ch:"flags"`
		Calls int
	}
	q := From(table.Build())
	calls := 0
	query := q.SelectRow(func(b *RowBinder, out *row) {
		calls++
		out.Calls = calls
		b.Bind(id, &out.ID)
		b.Bind(flags, &out.Flags)
	})
	got, err := query.All(t.Context(), client)
	runtimeMust(t, err)
	runtimeWant(t, reflect.DeepEqual(got, []row{{1, []byte{255, 2}, 3}, {2, []byte{3}, 4}}), true)

	calls = 0
	dynamic := q.SelectRow(func(b *RowBinder, out *row) {
		calls++
		b.Bind(id, &out.ID)
		if calls <= 2 {
			b.Bind(flags, &out.Flags)
		}
	})
	_, err = dynamic.All(t.Context(), client)
	requireKind(t, err, ErrorKindClientValidation)

	got, err = q.ScanStructs[row](id, flags).All(t.Context(), client)
	runtimeMust(t, err)
	runtimeWant(t, reflect.DeepEqual(got, []row{{1, []byte{255, 2}, 0}, {2, []byte{3}, 0}}), true)
}

func TestCountRowsExtendedClausesAndFormatContract(t *testing.T) {
	tb := NewTableBuilder("items", Memory{})
	id := AddColumn(tb, Column("id", UInt64()))
	grp := AddColumn(tb, Column("grp", String()))
	tbl := tb.Build()
	base := From(tbl).Select(id, grp)

	// Rejects DistinctOn, GroupByAll, GroupByRollup/Cube/GroupingSets, WithRollup, WithCube, Qualify, Except, Intersect, Format
	for _, bad := range []Query[Memory]{
		base.DistinctOn(grp),
		base.GroupByAll(),
		base.GroupByRollup(grp),
		base.GroupByCube(grp),
		base.GroupByGroupingSets([]AnyExpr{grp}),
		base.GroupBy(grp).WithRollup(),
		base.GroupBy(grp).WithCube(),
		base.Qualify(Gt(WindowOver(FuncWindowExpr[uint64]("row_number"), WindowSpec{OrderBy: []Order{Asc(id)}}), uint64(0))),
		base.Except(base),
		base.Intersect(base),
		base.Format("JSON"),
	} {
		_, err := bad.CountRows().ToSQL()
		requireKind(t, err, ErrorKindClientValidation)
	}

	// Clears OrderByAll, Interpolate, Fetch, LimitWithTies
	cleared := base.OrderByAll().Interpolate().FetchFirst(5, FetchWithTies())
	q, err := cleared.CountRows().ToSQL()
	runtimeMust(t, err)
	runtimeWant(t, q.Statement, "SELECT count() AS `count` FROM `items`")

	cleared2 := base.LimitWithTies(5)
	q2, err := cleared2.CountRows().ToSQL()
	runtimeMust(t, err)
	runtimeWant(t, q2.Statement, "SELECT count() AS `count` FROM `items`")

	// QueryRows Format Contract on ProtocolNative
	recNative := NewRecordingTransport(nil)
	nativeClient := runtimeClient(t, Config{
		Protocol:  ProtocolNative,
		Transport: recNative,
	})
	_, err = From(tbl).Select(id).Format("Native").Select1(id).All(t.Context(), nativeClient)
	runtimeMust(t, err)
	runtimeWant(t, strings.HasSuffix(recNative.Requests()[0].SQL, "FORMAT Native"), true)
	for _, badFmt := range []string{"JSON", "JSONEachRow", "CSV"} {
		_, err = From(tbl).Select(id).Format(badFmt).Select1(id).All(t.Context(), nativeClient)
		requireKind(t, err, ErrorKindClientValidation)
		_, err = From(tbl).Select(id).Format(badFmt).Select1(id).One(t.Context(), nativeClient)
		requireKind(t, err, ErrorKindClientValidation)
		for _, err := range From(tbl).Select(id).Format(badFmt).Select1(id).Stream(t.Context(), nativeClient) {
			requireKind(t, err, ErrorKindClientValidation)
		}
	}

	// QueryRows Format Contract on ProtocolHTTP:
	// JSON, JSONEachRow, and Native route to matching readers across All, One, and Stream,
	// regardless of DefaultHTTPFormat; CSV and conflicting WithExecFormat are rejected.
	for _, tc := range []struct {
		queryFmt   string
		defaultFmt string
	}{
		{"JSON", "JSONEachRow"},
		{"JSONEachRow", "JSON"},
		{"Native", "JSON"},
	} {
		t.Run("HTTP_"+tc.queryFmt, func(t *testing.T) {
			httpClient := runtimeClient(t, Config{
				Protocol:          ProtocolHTTP,
				DefaultHTTPFormat: tc.defaultFmt,
				RoundTripper: runtimeRoundTrip(func(r *http.Request) (*http.Response, error) {
					bodySQL := readRuntimeBody(t, r.Body)
					if !strings.HasSuffix(bodySQL, "FORMAT "+tc.queryFmt) {
						t.Errorf("expected single trailing FORMAT %s, got %q", tc.queryFmt, bodySQL)
					}
					if strings.Count(bodySQL, "FORMAT ") != 1 {
						t.Errorf("expected exactly one FORMAT clause, got %q", bodySQL)
					}
					var b bytes.Buffer
					switch tc.queryFmt {
					case "JSON":
						b.WriteString(`{"meta":[{"name":"id","type":"UInt64"}],"data":[{"id":"1"}],"rows":1}`)
					case "JSONEachRow":
						b.WriteString(`{"id":"1"}` + "\n")
					case "Native":
						col := &nativeblock.ColUInt64{}
						col.Data = []uint64{1}
						blk, err := nativeblock.NewBlock(nativeblock.NamedColumn{Name: "id", Column: col})
						runtimeMust(t, err)
						runtimeMust(t, blk.EncodeTo(&b, nativeblock.RevisionTCP))
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(&b),
						Request:    r,
					}, nil
				}),
			})
			qRows := From(tbl).Select(id).Format(tc.queryFmt).Select1(id)

			rows, err := qRows.All(t.Context(), httpClient)
			runtimeMust(t, err)
			runtimeWant(t, len(rows), 1)
			runtimeWant(t, rows[0], uint64(1))

			one, err := qRows.One(t.Context(), httpClient)
			runtimeMust(t, err)
			runtimeWant(t, one, uint64(1))

			var streamed []uint64
			for v, err := range qRows.Stream(t.Context(), httpClient) {
				runtimeMust(t, err)
				streamed = append(streamed, v)
			}
			runtimeWant(t, len(streamed), 1)
			runtimeWant(t, streamed[0], uint64(1))

			// Conflicting explicit WithExecFormat must fail.
			conflict := "JSON"
			if tc.queryFmt == "JSON" {
				conflict = "JSONEachRow"
			}
			_, err = qRows.All(t.Context(), httpClient, WithExecFormat(conflict))
			requireKind(t, err, ErrorKindClientValidation)
		})
	}

	// Non-row format (CSV) rejected on QueryRows All/One/Stream for HTTP.
	httpCSVRejectClient := runtimeClient(t, Config{
		Protocol: ProtocolHTTP,
		RoundTripper: runtimeRoundTrip(func(r *http.Request) (*http.Response, error) {
			t.Fatal("unexpected HTTP call for invalid CSV QueryRows format")
			return nil, nil
		}),
	})
	_, err = From(tbl).Select(id).Format("CSV").Select1(id).All(t.Context(), httpCSVRejectClient)
	requireKind(t, err, ErrorKindClientValidation)
	_, err = From(tbl).Select(id).Format("CSV").Select1(id).One(t.Context(), httpCSVRejectClient)
	requireKind(t, err, ErrorKindClientValidation)
	for _, err := range From(tbl).Select(id).Format("CSV").Select1(id).Stream(t.Context(), httpCSVRejectClient) {
		requireKind(t, err, ErrorKindClientValidation)
	}

	// ExecCompiled & Query.ExecRaw with parameterized Query.Format("CSV")
	var lastSQL, lastParam string
	csvClient := runtimeClient(t, Config{
		Protocol: ProtocolHTTP,
		RoundTripper: runtimeRoundTrip(func(r *http.Request) (*http.Response, error) {
			lastSQL = r.URL.Query().Get("query")
			if lastSQL == "" {
				body := readRuntimeBody(t, r.Body)
				// multipart or plain body
				lastSQL = body
			}
			lastParam = r.URL.Query().Get("param_orm_param1")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("42\n")),
				Request:    r,
			}, nil
		}),
	})
	paramQuery := From(tbl).Select(id).Where(Eq(id, uint64(42))).Format("CSV")
	compiledCSV, err := paramQuery.ToSQL()
	runtimeMust(t, err)
	res, err := csvClient.ExecCompiled(t.Context(), compiledCSV)
	runtimeMust(t, err)
	runtimeWant(t, string(res.Body), "42\n")
	if !strings.Contains(lastSQL, "FORMAT CSV") || (!strings.Contains(lastSQL, "orm_param1") && lastParam == "") {
		t.Fatalf("expected FORMAT CSV and orm_param1 in request, got %q", lastSQL)
	}

	res2, err := paramQuery.ExecRaw(t.Context(), csvClient, WithExecFormat("CSV"))
	runtimeMust(t, err)
	runtimeWant(t, string(res2.Body), "42\n")

	// Conflicting WithExecFormat on ExecCompiled fails via statementSQL
	_, err = csvClient.ExecCompiled(t.Context(), compiledCSV, WithExecFormat("TSV"))
	requireKind(t, err, ErrorKindClientValidation)

	// Client.ExecRaw with user-supplied orm_param* MUST remain rejected
	_, err = csvClient.ExecRaw(t.Context(), compiledCSV.Statement, WithExecParams(compiledCSV.Params))
	requireKind(t, err, ErrorKindClientValidation)

	// Empty CompiledQuery rejected
	_, err = csvClient.ExecCompiled(t.Context(), CompiledQuery{})
	requireKind(t, err, ErrorKindClientValidation)
}

func TestRuntimeDecodeIntervalMultiPointGeometry(t *testing.T) {
	// HTTP JSON decoding
	ivType, _ := ParseTypeInfo("IntervalDay")
	mpType, _ := ParseTypeInfo("MultiPoint")
	geomType, _ := ParseTypeInfo("Geometry")

	var iv cktype.Interval
	var ivInt int64
	var mp cktype.MultiPoint
	var geomRaw, geomTagged, geomNull cktype.Geometry

	runtimeMust(t, scanCells(
		[]any{jsontext.Value(`"5"`), jsontext.Value(`"5"`), jsontext.Value(`[[1,2],[3,4]]`), jsontext.Value(`[7,8]`), jsontext.Value(`{"type":"LineString","value":[[1,1],[2,2]]}`), jsontext.Value(`null`)},
		[]ColumnMeta{{"a", ivType}, {"b", ivType}, {"c", mpType}, {"d", geomType}, {"e", geomType}, {"f", geomType}},
		0,
		[]any{&iv, &ivInt, &mp, &geomRaw, &geomTagged, &geomNull},
	))
	runtimeWant(t, iv, cktype.MustNewInterval(5, cktype.Day))
	runtimeWant(t, ivInt, int64(5))
	runtimeWant(t, len(mp), 2)
	runtimeWant(t, geomRaw.Type(), "Point")
	runtimeWant(t, geomTagged.Type(), "LineString")
	runtimeWant(t, geomNull.IsNull(), true)

	// Native block decoding (including fast nativeAssignment path for SelectRow)
	colIv := &nativeblock.ColInterval{Unit: cktype.Hour}
	runtimeMust(t, colIv.AppendAny(cktype.MustNewInterval(12, cktype.Hour)))
	colMP := &nativeblock.ColMultiPoint{}
	runtimeMust(t, colMP.AppendAny(cktype.MultiPoint{{1, 2}, {3, 4}}))
	colGeom := &nativeblock.ColGeometry{}
	pGeom, _ := cktype.NewGeometry(cktype.Point{9, 10})
	runtimeMust(t, colGeom.AppendAny(pGeom))
	runtimeMust(t, colGeom.AppendAny(cktype.NullGeometry()))

	colIv2 := &nativeblock.ColInterval{Unit: cktype.Hour}
	runtimeMust(t, colIv2.AppendAny(cktype.MustNewInterval(12, cktype.Hour)))
	runtimeMust(t, colIv2.AppendAny(cktype.MustNewInterval(-3, cktype.Hour)))
	colMP2 := &nativeblock.ColMultiPoint{}
	runtimeMust(t, colMP2.AppendAny(cktype.MultiPoint{{1, 2}, {3, 4}}))
	runtimeMust(t, colMP2.AppendAny(cktype.MultiPoint{}))

	blk := &nativeblock.Block{
		Rows: 2,
		Columns: []nativeblock.NamedColumn{
			{Name: "iv", Column: colIv2},
			{Name: "mp", Column: colMP2},
			{Name: "g", Column: colGeom},
		},
	}
	br := &blockRows{
		next:  func() bool { return true },
		block: func() *nativeblock.Block { return blk },
		close: func() error { return nil },
		err:   func() error { return nil },
	}
	// First row via SelectRow fast path + decodeCell
	type nativeRow struct {
		Iv cktype.Interval
		MP cktype.MultiPoint
		G  cktype.Geometry
	}
	tb := NewTableBuilder("geo_iv", Memory{})
	cIv := AddColumn(tb, Column("iv", IntervalHour()))
	cMP := AddColumn(tb, Column("mp", MultiPoint()))
	cG := AddColumn(tb, Column("g", Geometry()))
	q := From(tb.Build())
	qr := q.SelectRow(func(b *RowBinder, r *nativeRow) {
		b.Bind(cIv, &r.Iv)
		b.Bind(cMP, &r.MP)
		b.Bind(cG, &r.G)
	})
	idx := 0
	br.next = func() bool { idx++; return idx == 1 }
	rawRows := &RawRows{
		ctx:      t.Context(),
		res:      TransportResponse{Stream: br},
		done:     func() {},
		rowIndex: -1,
		typed:    true,
	}
	proj := []ProjectionInfo{
		{Key: "iv", Type: IntervalHour().TypeInfo()},
		{Key: "mp", Type: MultiPoint().TypeInfo()},
		{Key: "g", Type: Geometry().TypeInfo()},
	}
	rowsOut, err := qr.binding.read(rawRows, proj)
	runtimeMust(t, err)
	runtimeWant(t, len(rowsOut), 2)
	runtimeWant(t, rowsOut[0].Iv, cktype.MustNewInterval(12, cktype.Hour))
	runtimeWant(t, len(rowsOut[0].MP), 2)
	runtimeWant(t, rowsOut[0].G.Type(), "Point")
	runtimeWant(t, rowsOut[1].Iv, cktype.MustNewInterval(-3, cktype.Hour))
	runtimeWant(t, len(rowsOut[1].MP), 0)
	runtimeWant(t, rowsOut[1].G.IsNull(), true)

	// Native RowAny -> *int64 and *any for Interval
	var ivAsInt int64
	var ivAsAny any
	runtimeMust(t, scanCells(
		[]any{colIv2.RowAny(0), colIv2.RowAny(1)},
		[]ColumnMeta{{"iv1", IntervalHour().TypeInfo()}, {"iv2", IntervalHour().TypeInfo()}},
		0,
		[]any{&ivAsInt, &ivAsAny},
	))
	runtimeWant(t, ivAsInt, int64(12))
	runtimeWant[any](t, ivAsAny, cktype.MustNewInterval(-3, cktype.Hour))
}

func TestHTTPRawDateTimeSettingNegotiation(t *testing.T) {
	liveHeader := func() http.Header {
		h := make(http.Header)
		h.Set("X-ClickHouse-Summary", `{"read_rows":"1"}`)
		return h
	}
	tb := NewTableBuilder("t", Memory{})
	colA := AddColumn(tb, Column("a", UInt64()))
	tbl := tb.Build()
	singleRow := func(v uint64) iter.Seq2[map[string]any, error] {
		return func(yield func(map[string]any, error) bool) {
			yield(map[string]any{"a": v}, nil)
		}
	}

	t.Run("mock_server_without_summary_untouched", func(t *testing.T) {
		var requests []string
		rt := runtimeRoundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.Query().Has(rawDateTimeSetting) {
				t.Errorf("unexpected %s query param on mock server: %v", rawDateTimeSetting, r.URL.Query())
			}
			body := readRuntimeBody(t, r.Body)
			requests = append(requests, body)
			if strings.Contains(body, "system.settings") {
				t.Fatalf("unexpected system.settings probe on mock server: %s", body)
			}
			if r.URL.Path == "/ping" {
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("Ok.\n"))}, nil
			}
			if strings.HasPrefix(body, "SELECT") {
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"meta":[{"name":"v","type":"UInt8"}],"data":[{"v":1}]}`))}, nil
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
		})
		c := runtimeClient(t, Config{RoundTripper: rt})
		runtimeMust(t, c.Ping(t.Context()))
		_, err := Select().Select1(As(Literal(UInt8(), uint8(1)), "v")).All(t.Context(), c)
		runtimeMust(t, err)
		runtimeMust(t, Insert(tbl).Values(Value(colA, uint64(1))).Exec(t.Context(), c))
		runtimeMust(t, InsertJSONEachRowStream(t.Context(), c, tbl, singleRow(2)))
		runtimeWant(t, len(requests), 4)
	})

	t.Run("live_server_buffered_insert_and_explicit_override", func(t *testing.T) {
		var sawInsertSetting []string
		rt := runtimeRoundTrip(func(r *http.Request) (*http.Response, error) {
			body := readRuntimeBody(t, r.Body)
			if r.URL.Path == "/ping" {
				return &http.Response{StatusCode: 200, Header: liveHeader(), Body: io.NopCloser(strings.NewReader("Ok.\n"))}, nil
			}
			sawInsertSetting = append(sawInsertSetting, r.URL.Query().Get(rawDateTimeSetting))
			if !strings.Contains(r.URL.Query().Get("query"), "INSERT INTO") || body == "" {
				t.Fatalf("unexpected insert request: query=%q body=%q", r.URL.Query().Get("query"), body)
			}
			return &http.Response{StatusCode: 200, Header: liveHeader(), Body: io.NopCloser(strings.NewReader(""))}, nil
		})
		c := runtimeClient(t, Config{RoundTripper: rt})
		runtimeMust(t, c.Ping(t.Context()))

		userSettings := Settings{"max_threads": 2}
		runtimeMust(t, Insert(tbl).Values(Value(colA, uint64(1))).Exec(t.Context(), c, WithExecSettings(userSettings)))
		if _, leaked := userSettings[rawDateTimeSetting]; leaked {
			t.Fatalf("caller Settings map mutated: %v", userSettings)
		}

		// Explicit caller value is preserved verbatim.
		runtimeMust(t, Insert(tbl).Values(Value(colA, uint64(2))).Exec(t.Context(), c, WithExecSettings(Settings{rawDateTimeSetting: "0"})))
		runtimeWant(t, reflect.DeepEqual(sawInsertSetting, []string{"1", "0"}), true)
	})

	t.Run("code_115_unknown_setting_retries_and_caches_unsupported", func(t *testing.T) {
		var attempts []string
		rt := runtimeRoundTrip(func(r *http.Request) (*http.Response, error) {
			body := readRuntimeBody(t, r.Body)
			if strings.HasPrefix(body, "SELECT") {
				return &http.Response{
					StatusCode: 200,
					Header:     liveHeader(),
					Body:       io.NopCloser(strings.NewReader(`{"v":1}` + "\n")),
				}, nil
			}
			attempts = append(attempts, r.URL.Query().Get(rawDateTimeSetting)+"|"+body)
			if r.URL.Query().Get(rawDateTimeSetting) == "1" {
				h := liveHeader()
				h.Set("X-ClickHouse-Exception-Code", "115")
				return &http.Response{
					StatusCode: 400,
					Header:     h,
					Body:       io.NopCloser(strings.NewReader("Code: 115. DB::Exception: Unknown setting input_format_read_datetime_number_as_raw_value. (UNKNOWN_SETTING)")),
				}, nil
			}
			return &http.Response{StatusCode: 200, Header: liveHeader(), Body: io.NopCloser(strings.NewReader(""))}, nil
		})
		// Multi-endpoint config + session-pinned request also tests shared atomic state across pin().
		c := runtimeClient(t, Config{
			Endpoints:         []string{"http://node1.example:8123", "http://node2.example:8123"},
			RoundTripper:      rt,
			DefaultHTTPFormat: "JSONEachRow",
		})
		// Observe X-ClickHouse-Summary via QueryJSONEachRow stream Meta().
		_, err := Select().Select1(As(Literal(UInt8(), uint8(1)), "v")).All(t.Context(), c)
		runtimeMust(t, err)

		// First insert tries with =1, gets Code 115, retries once without setting and succeeds.
		runtimeMust(t, Insert(tbl).Values(Value(colA, uint64(1))).Exec(t.Context(), c))
		// Second insert via pinned endpoint (SessionID triggers t.pin) uses cached -1 and omits the setting.
		runtimeMust(t, Insert(tbl).Values(Value(colA, uint64(2))).Exec(t.Context(), c, WithExecSessionID("pin_session_1")))

		runtimeWant(t, len(attempts), 3)
		for i, wantPrefix := range []string{"1|", "|", "|"} {
			if !strings.HasPrefix(attempts[i], wantPrefix) {
				t.Fatalf("attempt %d = %q, want prefix %q", i, attempts[i], wantPrefix)
			}
		}
		if attempts[0][2:] != attempts[1][1:] {
			t.Fatalf("retry body mismatch: %q vs %q", attempts[0], attempts[1])
		}
	})

	t.Run("streaming_insert_probes_once_supported_and_unsupported", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			probeResp   string
			wantSetting string
		}{
			{
				name:        "supported",
				probeResp:   `{"meta":[{"name":"value","type":"String"}],"data":[{"value":"0"}]}`,
				wantSetting: "1",
			},
			{
				name:        "unsupported",
				probeResp:   `{"meta":[{"name":"value","type":"String"}],"data":[]}`,
				wantSetting: "",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var probeCount int
				var insertSettings []string
				rt := runtimeRoundTrip(func(r *http.Request) (*http.Response, error) {
					body := readRuntimeBody(t, r.Body)
					if r.URL.Path == "/ping" {
						return &http.Response{StatusCode: 200, Header: liveHeader(), Body: io.NopCloser(strings.NewReader("Ok.\n"))}, nil
					}
					if strings.Contains(body, "system.settings") {
						probeCount++
						return &http.Response{StatusCode: 200, Header: liveHeader(), Body: io.NopCloser(strings.NewReader(tc.probeResp))}, nil
					}
					insertSettings = append(insertSettings, r.URL.Query().Get(rawDateTimeSetting)+"|"+body)
					return &http.Response{StatusCode: 200, Header: liveHeader(), Body: io.NopCloser(strings.NewReader(""))}, nil
				})
				c := runtimeClient(t, Config{RoundTripper: rt})
				runtimeMust(t, c.Ping(t.Context()))

				runtimeMust(t, InsertJSONEachRowStream(t.Context(), c, tbl, singleRow(1)))
				runtimeMust(t, InsertJSONEachRowStream(t.Context(), c, tbl, singleRow(2)))

				runtimeWant(t, probeCount, 1)
				runtimeWant(t, len(insertSettings), 2)
				runtimeWant(t, strings.HasPrefix(insertSettings[0], tc.wantSetting+"|") && strings.Contains(insertSettings[0], `"a":1`), true)
				runtimeWant(t, strings.HasPrefix(insertSettings[1], tc.wantSetting+"|") && strings.Contains(insertSettings[1], `"a":2`), true)
			})
		}
	})
}

func TestScanStructsRejectsImplicitJoinProjection(t *testing.T) {
	ob := NewTableBuilder("orders", Memory{})
	orderID := AddColumn(ob, Column("id", UInt64()))
	orders := ob.Build()
	ub := NewTableBuilder("users", Memory{})
	userID := AddColumn(ub, Column("id", UInt64()))
	userName := AddColumn(ub, Column("name", String()))
	users := ub.Build()
	type row struct {
		ID   uint64 `db:"id"`
		Name string `db:"name"`
	}
	on := EqExpr(orderID, userID)
	for _, q := range []Query[Memory]{
		From(orders).InnerJoin(users, on), From(orders).LeftJoin(users, on), From(orders).CrossJoin(users),
		From(orders).InnerJoin(users, on, Any()), From(orders).LeftSemiJoin(users, on), From(orders).LeftAntiJoin(users, on),
	} {
		_, err := q.ScanStructs[row]().ToSQL()
		requireValidation(t, err, `field "name" is not in the root table`)
		// A struct that only describes the root table stays unambiguous.
		_, err = q.ScanStructs[struct {
			ID uint64 `db:"id"`
		}]().ToSQL()
		runtimeMust(t, err)
	}
	for _, rows := range []QueryRows[row]{
		From(orders).ScanStructs[row](),
		From(orders).InnerJoin(users, on).ScanStructs[row](orderID, userName),
		From(orders).InnerJoin(users, on).Select(orderID, userName).ScanStructs[row](),
	} {
		_, err := rows.ToSQL()
		runtimeMust(t, err)
	}
	// Counting and existence checks do not read the projection.
	_, err := From(orders).InnerJoin(users, on).CountQuery().ToSQL()
	runtimeMust(t, err)
}

func TestDecodeRejectsInexactFloats(t *testing.T) {
	info := func(decl string) TypeInfo {
		typ, err := ParseTypeInfo(decl)
		runtimeMust(t, err)
		return typ
	}
	for _, tc := range []struct {
		decl, text string
		bits       int
		ok         bool
	}{
		{"UInt64", "9007199254740992", 64, true}, {"UInt64", "9007199254740993", 64, false},
		{"Int64", "-9007199254740993", 64, false}, {"UInt64", "1152921504606846976", 64, true},
		{"Nullable(UInt64)", "9007199254740993", 64, false}, {"LowCardinality(UInt64)", "9007199254740993", 64, false},
		{"UInt256", "115792089237316195423570985008687907853269984665640564039457584007913129639935", 64, false},
		{"Int32", "16777217", 32, false}, {"Int32", "16777216", 32, true}, {"Int32", "16777217", 64, true},
		{"Decimal(18, 2)", "12.34", 64, true}, {"Decimal(18, 2)", "12.30", 64, true}, {"Decimal(38, 30)", "0.100000000000000000000000000000", 64, true},
		{"Decimal(20, 5)", "123456789012345.12345", 64, false}, {"Decimal(18, 2)", "-0.01", 32, true},
		{"Decimal(18, 0)", "120", 64, true}, {"Decimal(18, 0)", "900719925474099300", 64, false}, {"Decimal(20, 0)", "9007199254740993", 64, false},
		{"IntervalSecond", "9007199254740993", 64, false}, {"IntervalSecond", "5", 64, true},
		{"Float64", "0.1", 64, true}, {"Float64", "9007199254740993", 64, true}, {"Float64", "nan", 64, true},
	} {
		t.Run(fmt.Sprintf("%s/%s/float%d", tc.decl, tc.text, tc.bits), func(t *testing.T) {
			typ := info(tc.decl)
			raw := jsontext.Value(strconv.Quote(tc.text))
			decode := map[string]func(any) error{
				"json cell": func(dst any) error { return (&jsonEnvelopeRows{}).assign(dst, raw, typ) },
				"generic":   func(dst any) error { return decodeCell(reflect.ValueOf(dst).Elem(), any(raw), typ) },
			}
			if col, err := nativeblock.InferColumnDesc(typ.desc); err == nil {
				var value any = new(any)
				runtimeMust(t, decodeCell(reflect.ValueOf(value).Elem(), nativeCell(t, col, typ, tc.text), typ))
				decode["native"] = func(dst any) error { return decodeCell(reflect.ValueOf(dst).Elem(), *value.(*any), typ) }
			}
			for name, run := range decode {
				var dst any = new(float64)
				if tc.bits == 32 {
					dst = new(float32)
				}
				if err := run(dst); (err == nil) != tc.ok {
					t.Fatalf("%s: err=%v value=%v", name, err, reflect.ValueOf(dst).Elem())
				}
			}
		})
	}
	// The decoded value stays zero so a caller cannot use a rounded result.
	var got float64
	if err := (&jsonEnvelopeRows{}).assign(&got, jsontext.Value(`"9007199254740993"`), info("UInt64")); err == nil || got != 0 {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestDecodeNestedRecords(t *testing.T) {
	const decl = "Nested(sku String, qty UInt64, price Decimal(18, 2), at DateTime64(3, 'UTC'), tags Array(String), " +
		"note Nullable(String), scores Array(Nullable(Int32)), pair Tuple(x UInt8, y Int64), attrs Map(String, UInt64), kind Enum8('a' = 1), addr IPv4)"
	typ, err := ParseTypeInfo(decl)
	runtimeMust(t, err)
	want := []map[string]any{{
		"sku": "s", "qty": uint64(math.MaxUint64), "price": cktype.MustParseDecimal("12.34"),
		"at": cktype.MustParseDateTime64("2026-01-02T03:04:05.123Z", 3), "tags": []string{"x", "y"}, "note": nil,
		"scores": []any{int32(1), nil}, "pair": map[string]any{"x": uint8(1), "y": int64(math.MinInt64)},
		"attrs": []cktype.MapEntry[any, any]{{Key: "k", Value: uint64(math.MaxUint64)}}, "kind": "a", "addr": netip.MustParseAddr("127.0.0.1"),
	}}
	native := []any{[]any{
		"s", uint64(math.MaxUint64), cktype.MustParseDecimal("12.34"), cktype.MustParseDateTime64("2026-01-02T03:04:05.123Z", 3),
		[]any{"x", "y"}, nil, []any{int32(1), nil}, []any{uint8(1), int64(math.MinInt64)},
		[]cktype.MapEntry[any, any]{{Key: "k", Value: uint64(math.MaxUint64)}}, "a", netip.MustParseAddr("127.0.0.1"),
	}}
	object := jsontext.Value(`[{"sku":"s","qty":"18446744073709551615","price":12.34,"at":"2026-01-02 03:04:05.123","tags":["x","y"],"note":null,` +
		`"scores":[1,null],"pair":{"x":1,"y":"-9223372036854775808"},"attrs":{"k":"18446744073709551615"},"kind":"a","addr":"127.0.0.1"}]`)
	array := jsontext.Value(`[["s","18446744073709551615","12.34","2026-01-02 03:04:05.123",["x","y"],null,[1,null],[1,"-9223372036854775808"],{"k":"18446744073709551615"},"a","127.0.0.1"]]`)
	stored, err := ParseTypeInfo("Array(Tuple" + strings.TrimPrefix(decl, "Nested") + ")")
	runtimeMust(t, err)
	for name, source := range map[string]any{"json object": object, "json array": array, "native": native} {
		for _, typ := range []TypeInfo{typ, stored} {
			t.Run(name+"/"+typ.Kind(), func(t *testing.T) {
				var got []map[string]any
				runtimeMust(t, decodeCell(reflect.ValueOf(&got).Elem(), source, typ))
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("got  %#v\nwant %#v", got, want)
				}
			})
		}
	}

	var empty []map[string]any
	runtimeMust(t, decodeCell(reflect.ValueOf(&empty).Elem(), jsontext.Value(`[]`), typ))
	runtimeWant(t, len(empty), 0)
	small, err := ParseTypeInfo("Nested(sku String, qty UInt8)")
	runtimeMust(t, err)
	for _, source := range []any{
		jsontext.Value(`[{"sku":"s"}]`), jsontext.Value(`[{"sku":"s","qty":256}]`), jsontext.Value(`[["s"]]`), jsontext.Value(`{"sku":"s","qty":1}`), []any{[]any{"s"}},
	} {
		if err := decodeCell(reflect.ValueOf(new([]map[string]any)).Elem(), source, small); err == nil {
			t.Fatalf("decoded %v", source)
		}
	}
	type item struct {
		SKU string `json:"sku"`
		Qty uint8  `json:"qty"`
	}
	var structs []item
	runtimeMust(t, decodeCell(reflect.ValueOf(&structs).Elem(), jsontext.Value(`[{"sku":"s","qty":7}]`), small))
	runtimeWant(t, structs[0], item{"s", 7})
	for name, source := range map[string]any{"json": jsontext.Value(`[{"sku":"s","qty":7}]`), "native": []any{[]any{"s", uint8(7)}}} {
		var pairs []Pair[string, uint8]
		runtimeMust(t, decodeCell(reflect.ValueOf(&pairs).Elem(), source, small))
		if pairs[0] != (Pair[string, uint8]{V1: "s", V2: 7}) {
			t.Fatalf("%s: %+v", name, pairs)
		}
	}
}

func TestNestedValuesRoundTrip(t *testing.T) {
	tb := NewTableBuilder("orders", Memory{})
	items := AddColumn(tb, Column("items", Nested(
		Field("sku", String()), Field("qty", UInt64()), Field("price", Decimal(18, 2)), Field("at", DateTime64(3, "UTC")),
		Field("note", Nullable(String())), Field("tags", Array(String())), Field("pair", Tuple2(UInt8(), Int64())),
	)))
	table := tb.Build()
	insert := func(value []map[string]any) string {
		q, err := Insert(table).Values(Value(items, value)).ToSQL()
		runtimeMust(t, err)
		return q.Body
	}
	written := []map[string]any{{
		"sku": "s", "qty": uint64(math.MaxUint64), "price": cktype.MustParseDecimal("12.34"),
		"at": cktype.MustParseDateTime64("2026-01-02T03:04:05.123Z", 3), "note": cktype.Null[string](), "tags": []string{"x"}, "pair": []any{uint8(1), int64(-2)},
	}}
	var read []map[string]any
	runtimeMust(t, decodeCell(reflect.ValueOf(&read).Elem(), jsontext.Value(
		`[{"sku":"s","qty":"18446744073709551615","price":12.34,"at":"2026-01-02 03:04:05.123","note":null,"tags":["x"],"pair":[1,"-2"]}]`), items.TypeInfo()))
	runtimeWant(t, insert(read), insert(written))
}

func TestCanonicalGoTypes(t *testing.T) {
	// The mapping must agree with the constructors that declare the fields.
	for _, tc := range []struct {
		typ  AnyDataType
		want reflect.Type
	}{
		{Bool(), typeOf(Bool())}, {Int8(), typeOf(Int8())}, {Int16(), typeOf(Int16())}, {Int32(), typeOf(Int32())}, {Int64(), typeOf(Int64())},
		{Int128(), typeOf(Int128())}, {Int256(), typeOf(Int256())}, {UInt8(), typeOf(UInt8())}, {UInt16(), typeOf(UInt16())},
		{UInt32(), typeOf(UInt32())}, {UInt64(), typeOf(UInt64())}, {UInt128(), typeOf(UInt128())}, {UInt256(), typeOf(UInt256())},
		{Float32(), typeOf(Float32())}, {Float64(), typeOf(Float64())}, {BFloat16(), typeOf(BFloat16())}, {String(), typeOf(String())},
		{FixedString(4), typeOf(FixedString(4))}, {UUID(), typeOf(UUID())}, {IPv4(), typeOf(IPv4())}, {IPv6(), typeOf(IPv6())},
		{Date(), typeOf(Date())}, {Date32(), typeOf(Date32())}, {DateTime(), typeOf(DateTime())}, {DateTime32(), typeOf(DateTime32())},
		{DateTime64(3), typeOf(DateTime64(3))}, {Time(), typeOf(Time())}, {Time64(3), typeOf(Time64(3))}, {Decimal(18, 2), typeOf(Decimal(18, 2))},
		{Enum8(EnumMember{"a", 1}), typeOf(String())}, {Enum16(EnumMember{"a", 1}), typeOf(String())},
		{IntervalNanosecond(), typeOf(IntervalNanosecond())}, {IntervalYear(), typeOf(IntervalYear())},
		{JSON(), typeOf(JSON())},
		{Point(), typeOf(Point())}, {Ring(), typeOf(Ring())}, {LineString(), typeOf(LineString())}, {MultiPoint(), typeOf(MultiPoint())},
		{MultiLineString(), typeOf(MultiLineString())}, {Polygon(), typeOf(Polygon())}, {MultiPolygon(), typeOf(MultiPolygon())}, {Geometry(), typeOf(Geometry())},
		{Array(String()), typeOf(Array(String()))}, {Array(Array(UInt64())), typeOf(Array(Array(UInt64())))},
		{LowCardinality(String()), typeOf(LowCardinality(String()))}, {Nested(Field("a", String())), typeOf(Nested(Field("a", String())))},
		// Reflection cannot build Option, MapEntry, or tuple types, and JSON has no
		// type tag for Dynamic and Variant.
		{Dynamic(), nil}, {Variant(String(), UInt64()), nil},
		{Array(Nullable(String())), nil}, {Map(String(), String()), nil}, {Tuple2(String(), String()), nil}, {Array(Map(String(), String())), nil},
	} {
		runtimeMust(t, tc.typ.typeError())
		if got := canonicalGoType(tc.typ.irType()); got != tc.want {
			t.Fatalf("%s: got %v, want %v", tc.typ.TypeInfo(), got, tc.want)
		}
	}
}

func typeOf[T any](DataType[T]) reflect.Type { return reflect.TypeFor[T]() }

func nativeCell(t *testing.T, col nativeblock.Column, typ TypeInfo, text string) any {
	t.Helper()
	goType := canonicalGoType(typ.UnwrapValue().desc)
	value := reflect.New(goType).Elem()
	runtimeMust(t, decodeCell(value, jsontext.Value(strconv.Quote(text)), typ.UnwrapValue()))
	runtimeMust(t, col.AppendAny(value.Interface()))
	return col.RowAny(0)
}

func TestDecodeNestedEdgeCases(t *testing.T) {
	info := func(decl string) TypeInfo {
		typ, err := ParseTypeInfo(decl)
		runtimeMust(t, err)
		return typ
	}
	decode := func(dst, source any, typ TypeInfo) error {
		return decodeCell(reflect.ValueOf(dst).Elem(), source, typ)
	}

	// A server with flatten_nested = 1 reports the inner Nested as named tuples.
	want := []map[string]any{{"id": uint64(1), "inner": []map[string]any{{"z": uint64(2), "s": "x"}}}}
	for _, decl := range []string{"Nested(id UInt64, inner Nested(z UInt64, s String))", "Array(Tuple(id UInt64, inner Array(Tuple(z UInt64, s String))))"} {
		for name, source := range map[string]any{
			"json":   jsontext.Value(`[{"id":"1","inner":[{"z":"2","s":"x"}]}]`),
			"native": []any{[]any{uint64(1), []any{[]any{uint64(2), "x"}}}},
		} {
			var got []map[string]any
			runtimeMust(t, decode(&got, source, info(decl)))
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s %s: got %#v", decl, name, got)
			}
		}
	}

	// JSON carries no tag for Dynamic and Variant, so their plain value is kept.
	for _, decl := range []string{"Nested(d Dynamic, l Array(Dynamic))", "Nested(d Variant(String, UInt64), l Array(Variant(String, UInt64)))"} {
		var got []map[string]any
		runtimeMust(t, decode(&got, jsontext.Value(`[{"d":"x","l":["y",null]},{"d":null,"l":[]}]`), info(decl)))
		if !reflect.DeepEqual(got, []map[string]any{{"d": "x", "l": []any{"y", nil}}, {"d": nil, "l": []any{}}}) {
			t.Fatalf("%s: got %#v", decl, got)
		}
	}
	tagged, err := cktype.NewDynamic("String", "x")
	runtimeMust(t, err)
	var dynamic []map[string]any
	runtimeMust(t, decode(&dynamic, []any{[]any{tagged}}, info("Nested(d Dynamic)")))
	runtimeWant[any](t, dynamic[0]["d"], tagged)

	// Re-encoding an optional record must not round its integers.
	var option cktype.Option[[]map[string]any]
	runtimeMust(t, decode(&option, jsontext.Value(`[{"a":"18446744073709551615"}]`), info("Nested(a UInt64)")))
	rows, _ := option.Get()
	runtimeWant[any](t, rows[0]["a"], uint64(math.MaxUint64))

	record := info("Tuple(a UInt32, b String)")
	object := jsontext.Value(`{"a":1,"b":"x"}`)
	var anyKeys map[any]any
	runtimeMust(t, decode(&anyKeys, object, record))
	if !reflect.DeepEqual(anyKeys, map[any]any{"a": uint32(1), "b": "x"}) {
		t.Fatalf("got %#v", anyKeys)
	}
	type line struct{ A, B string }
	for name, dst := range map[string]any{
		"interface with methods": new(map[string]fmt.Stringer), "wrong value type": new(map[string]uint8),
		"non-string key": new(map[int]any), "struct": new(line),
	} {
		for _, source := range []any{object, []any{uint32(1), "x"}} {
			if err := decode(dst, source, record); err == nil {
				t.Fatalf("%s: decoded %T into %v", name, source, reflect.ValueOf(dst).Elem())
			}
		}
	}
	if err := decode(new(map[string]any), []any{tagged}, info("Array(Dynamic)")); err == nil {
		t.Fatal("decoded an array into a map")
	}
}
