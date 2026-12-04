package ckom

import (
	"context"
	stdjson "encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"reflect"
	"slices"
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
