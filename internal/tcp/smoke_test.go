package tcp

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chframe"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/nativeblock"
)

func TestSmokeClickHouse26_3(t *testing.T) {
	addr := os.Getenv("CKOM_SMOKE_TCP_ADDR")
	if addr == "" {
		t.Skip("CKOM_SMOKE_TCP_ADDR not set")
	}
	for _, method := range []chframe.Method{chframe.MethodNone, chframe.MethodLZ4} {
		t.Run(method.String(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			c, err := New(Config{Addrs: []string{addr}, Compression: method, MaxOpenConns: 1, MaxIdleConns: 1,
				Username: os.Getenv("CKOM_SMOKE_TCP_USER"), Password: os.Getenv("CKOM_SMOKE_TCP_PASSWORD")})
			mustOK(t, err)
			t.Cleanup(func() { mustOK(t, c.Close()) })
			mustOK(t, c.Ping(ctx))
			lease, err := c.pool.Acquire(ctx)
			mustOK(t, err)
			server := lease.Conn().(*Conn).ServerInfo()
			lease.Release()
			versions := smokeSelect(t, ctx, c, QueryRequest{SQL: "SELECT version()"})
			version := versions[0][0].(string)
			if !strings.HasPrefix(version, "26.3.") {
				t.Fatalf("expected ClickHouse 26.3, got %s", version)
			}
			if server.EffectiveRevision != ClientRevision {
				t.Fatalf("negotiated revision %d, expected %d", server.EffectiveRevision, ClientRevision)
			}
			t.Logf("ClickHouse %s, advertised revision %d, negotiated revision %d", version, server.Revision, server.EffectiveRevision)
			smokePackets(t, ctx, c)
			smokeParams(t, ctx, c)
			smokeBatch(t, ctx, c)

			err = c.Exec(ctx, QueryRequest{SQL: "SELECT * FROM ckom_smoke_missing_" + uuid.NewV4().String()[0:8]})
			if ex, ok := errors.AsType[*Exception](err); !ok || ex.Code != 60 {
				t.Fatalf("expected ClickHouse UNKNOWN_TABLE 60, got %v", err)
			}
			stream, err := c.QueryRows(ctx, QueryRequest{
				SQL: "SELECT number, sleepEachRow(0.03) FROM numbers(1000) SETTINGS max_block_size=1",
			})
			mustOK(t, err)
			readCtx, stop := context.WithCancel(ctx)
			defer stop()
			if !stream.Next(readCtx) {
				t.Fatalf("read stream header: %v", stream.Err())
			}
			stop()
			if stream.Next(readCtx) || !errors.Is(stream.Err(), context.Canceled) {
				t.Fatalf("cancelled stream: %v", stream.Err())
			}
			mustOK(t, c.Ping(ctx))
		})
	}
}

func smokePackets(t *testing.T, ctx context.Context, c *Client) {
	t.Helper()
	var progress, profile, events, logs int
	req := QueryRequest{
		SQL: "SELECT number % 3 AS k, count() AS n FROM numbers(32) GROUP BY k WITH TOTALS ORDER BY k LIMIT 3",
		Settings: []Setting{{Name: "extremes", Value: "1"}, {Name: "send_logs_level", Value: "trace"},
			{Name: "log_profile_events", Value: "1"}},
		Handlers: Handlers{
			OnProgress:      func(Progress) { progress++ },
			OnProfileInfo:   func(ProfileInfo) { profile++ },
			OnProfileEvents: func(b *nativeblock.Block) { events += b.Rows },
			OnLogs:          func(b *nativeblock.Block) { logs += b.Rows },
		},
	}
	rows, err := c.QueryRows(ctx, req)
	mustOK(t, err)
	defer rows.Close()
	n := 0
	for rows.Next(ctx) {
		n += rows.Block().Rows
	}
	mustOK(t, rows.Err())
	if n != 3 || rows.Totals() == nil || rows.Totals().Rows != 1 ||
		rows.Totals().Columns[1].Column.RowAny(0) != uint64(32) ||
		rows.Extremes() == nil || rows.Extremes().Rows != 2 ||
		progress == 0 || profile == 0 || events == 0 || logs == 0 {
		t.Fatalf("result rows=%d totals=%v extremes=%v progress=%d profile=%d events=%d logs=%d",
			n, rows.Totals(), rows.Extremes(), progress, profile, events, logs)
	}
	t.Logf("side packets: totals, extremes, %d progress, %d profile info, %d profile events and %d log rows", progress, profile, events, logs)
}

func smokeParams(t *testing.T, ctx context.Context, c *Client) {
	t.Helper()
	u := cktype.MustParseUUID("00112233-4455-6677-8899-aabbccddeeff")
	dt := cktype.MustParseDateTime64("2025-03-09 12:30:40.123", 3)
	s := "quote ' newline\n literal \\N and \\n"
	req := QueryRequest{
		SQL: "SELECT {s:String}, {i:Int64}, {f:Float64}, {u:UUID}, {d:DateTime64(3, 'UTC')}, {a:Array(String)}, {m:Map(String, UInt8)}, {n:Nullable(String)}",
		Params: map[string]Param{
			"s": {chtype.MustParse("String"), s},
			"i": {chtype.MustParse("Int64"), int64(-9223372036854775807)},
			"f": {chtype.MustParse("Float64"), -1.0000000000000002},
			"u": {chtype.MustParse("UUID"), u},
			"d": {chtype.MustParse("DateTime64(3, 'UTC')"), dt},
			"a": {chtype.MustParse("Array(String)"), []string{"a'b", "c\nd"}},
			"m": {chtype.MustParse("Map(String, UInt8)"), map[string]uint8{"k": 9}},
			"n": {chtype.MustParse("Nullable(String)"), nil},
		},
	}
	got := smokeSelect(t, ctx, c, req)
	want := []any{s, int64(-9223372036854775807), -1.0000000000000002, u, dt,
		[]any{"a'b", "c\nd"}, []cktype.MapEntry[any, any]{{Key: "k", Value: uint8(9)}}, nil}
	checkSmokeRow(t, got[0], want)
}

type smokeColumn struct {
	name  string
	typ   string
	input any
	want  any // Defaults to input.
}

func smokeBatch(t *testing.T, ctx context.Context, c *Client) {
	t.Helper()
	u := cktype.MustParseUUID("00112233-4455-6677-8899-aabbccddeeff")
	variant, err := cktype.NewVariant("String", "variant")
	mustOK(t, err)
	dynamic, err := cktype.NewDynamic("UInt64", uint64(1<<63+99))
	mustOK(t, err)
	jsonValue, err := cktype.ParseJSONDoc([]byte(`{"hint":-42,"overflow":102,"text":"a'b"}`))
	mustOK(t, err)
	const payload = "native block payload"
	large := strings.Repeat(payload, (2<<20)/len(payload)+1)
	q32 := []float32{1, -2, 3.25, 4, 5, -6, 7, 8, 9}
	q64 := []float64{math.Nextafter(1, 2), -2, 3.25, 4, 5, -6, 7, 8, 9}
	qbf := []cktype.BFloat16{cktype.BFloat16FromBits(0x3f81), 0x8000, 0x4000, 0, 0x4040, 0, 0, 0, 0x40a3}
	cols := []smokeColumn{
		{typ: "Int8", input: int8(-128)}, {typ: "Int16", input: int16(-32768)},
		{typ: "Int32", input: int32(-2147483648)}, {typ: "Int64", input: int64(-1 << 63)},
		{typ: "Int128", input: cktype.MustParseInt128("-170141183460469231731687303715884105728")},
		{typ: "Int256", input: cktype.MustParseInt256("-57896044618658097711785492504343953926634992332820282019728792003956564819968")},
		{typ: "UInt8", input: uint8(255)}, {typ: "UInt16", input: uint16(65535)},
		{typ: "UInt32", input: uint32(1<<32 - 1)}, {typ: "UInt64", input: uint64(1<<64 - 1)},
		{typ: "UInt128", input: cktype.MustParseUInt128("340282366920938463463374607431768211455")},
		{typ: "UInt256", input: cktype.MustParseUInt256("115792089237316195423570985008687907853269984665640564039457584007913129639935")},
		{typ: "Float32", input: float32(-1.25)}, {typ: "Float64", input: math.Nextafter(1, 2)},
		{typ: "BFloat16", input: cktype.BFloat16FromBits(0x3f81)}, {typ: "Bool", input: true},
		{typ: "String", input: large}, {typ: "FixedString(6)", input: "a\x00b", want: "a\x00b\x00\x00\x00"},
		{typ: "Enum8('lo'=-123, 'hi'=7)", input: "lo"}, {typ: "Enum16('lo'=-12345, 'hi'=321)", input: "lo"},
		{typ: "Decimal32(2)", input: cktype.MustParseDecimal("-1234567.89")},
		{typ: "Decimal64(3)", input: cktype.MustParseDecimal("-123456789012345.678")},
		{typ: "Decimal128(9)", input: cktype.MustParseDecimal("-12345678901234567890123456.123456789")},
		{typ: "Decimal256(18)", input: cktype.MustParseDecimal("-12345678901234567890123456789012345678901234567890.123456789012345678")},
		{name: "uuid_value", typ: "UUID", input: u},
		{typ: "IPv4", input: netip.MustParseAddr("1.2.3.4")}, {typ: "IPv6", input: netip.MustParseAddr("2001:db8:1234::abcd")},
		{typ: "Date", input: cktype.MustParseDate("2024-02-29")},
		{typ: "Date32", input: cktype.MustParseDate32("1940-02-29")},
		{typ: "DateTime('UTC')", input: time.Unix(1234567890, 0).UTC()},
		{typ: "DateTime64(9, 'UTC')", input: cktype.MustParseDateTime64("1965-02-03 04:05:06.789123456", 9)},
		{typ: "Time", input: cktype.MustParseTime("-12:34:56")},
		{typ: "Time64(6)", input: cktype.MustParseTime64("-12:34:56.123456", 6)},
		{typ: "Array(Int32)", input: []int32{-3, 41}, want: []any{int32(-3), int32(41)}},
		{typ: "Map(String, UInt16)", input: []cktype.MapEntry[any, any]{{Key: "x", Value: uint16(7)}, {Key: "x", Value: uint16(9)}}},
		{typ: "Tuple(i Int32, s String)", input: []any{int32(-3), "tuple"}},
		{typ: "LowCardinality(String)", input: "dictionary"},
		{name: "nullable_dict", typ: "LowCardinality(Nullable(String))", input: "nullable dictionary"},
		{name: "nullable_value", typ: "Nullable(Int32)", input: int32(-17)},
		{name: "json_value", typ: "JSON(max_dynamic_paths=1, hint Int64)", input: jsonValue},
		{typ: "Variant(String, UInt64)", input: variant},
		{typ: "Dynamic", input: dynamic},
		{typ: "QBit(Float32, 9)", input: q32},
		{typ: "QBit(Float64, 9)", input: q64},
		{typ: "QBit(BFloat16, 9)", input: qbf},
	}
	name := "ckom_smoke_" + uuid.NewV4().String()[:8]
	var ddl []string
	input := []any{uint8(0)}
	want := []any{uint8(0)}
	positions := make(map[string]int)
	for i, col := range cols {
		if col.name == "" {
			col.name = fmt.Sprintf("c%d", i)
		}
		ddl = append(ddl, col.name+" "+col.typ)
		positions[col.name] = len(input)
		input = append(input, col.input)
		if col.want == nil {
			col.want = col.input
		}
		want = append(want, col.want)
	}
	mustOK(t, c.Exec(ctx, QueryRequest{SQL: "CREATE TABLE " + name + " (id UInt8," + strings.Join(ddl, ",") + ") ENGINE=Memory",
		Settings: []Setting{{Name: "allow_experimental_qbit_type", Value: "1"}, {Name: "allow_suspicious_variant_types", Value: "1"}}}))
	t.Cleanup(func() {
		dropCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		mustOK(t, c.Exec(dropCtx, QueryRequest{SQL: "DROP TABLE IF EXISTS " + name}))
	})
	req := QueryRequest{SQL: "INSERT INTO " + name + " VALUES"}
	b, err := c.PrepareBatch(ctx, req)
	mustOK(t, err)
	defer b.Abort()
	if len(b.Columns()) != len(input) {
		t.Fatalf("sample columns: got %d, want %d", len(b.Columns()), len(input))
	}
	jsonIndex := positions["json_value"]
	nullableDict, nullableValue := positions["nullable_dict"], positions["nullable_value"]
	for i := range 3 {
		input[0] = uint8(i)
		if i == 1 {
			input[nullableDict], input[nullableValue] = nil, nil
			b.Column(jsonIndex).(*nativeblock.ColJSON).Mode = nativeblock.JSONFlattened
		}
		mustOK(t, b.AppendRow(input...))
		if i < 2 {
			mustOK(t, b.Flush(ctx))
		}
	}
	mustOK(t, b.Send(ctx))

	for _, stringMode := range []string{"0", "1"} {
		r := QueryRequest{
			SQL: "SELECT *, toString(uuid_value) FROM " + name + " ORDER BY id",
			Settings: []Setting{
				{Name: "output_format_native_use_flattened_dynamic_and_json_serialization", Value: "1"},
				{Name: "output_format_native_write_json_as_string", Value: stringMode},
			},
		}
		hits := 0
		mustOK(t, c.Query(ctx, r, func(block *nativeblock.Block) error {
			for i := range block.Rows {
				if hits >= 3 {
					t.Fatalf("unexpected row %d", hits)
				}
				got := blockRow(block, i)
				expected := append([]any(nil), want...)
				expected[0] = uint8(hits)
				if hits != 0 {
					expected[nullableDict], expected[nullableValue] = nil, nil
				}
				expected = append(expected, u.String())
				checkSmokeRow(t, got, expected)
				wantMode := uint64(nativeblock.JSONFlattened)
				if stringMode == "1" {
					wantMode = nativeblock.JSONString
				}
				if mode := block.Columns[jsonIndex].Column.(*nativeblock.ColJSON).Mode; mode != wantMode {
					t.Fatalf("JSON mode got %d, want %d", mode, wantMode)
				}
				hits++
			}
			return nil
		}))
		if hits != 3 {
			t.Fatalf("read back %d rows, want 3", hits)
		}
	}
	t.Logf("verified %d types across 3 INSERT blocks with a %d-byte String per block", len(cols), len(large))

	aborted, err := c.PrepareBatch(ctx, req)
	mustOK(t, err)
	mustOK(t, aborted.AppendRow(input...))
	mustOK(t, aborted.Abort())
	mustOK(t, aborted.Abort())
	count := smokeSelect(t, ctx, c, QueryRequest{SQL: "SELECT count() FROM " + name})
	if count[0][0] != uint64(3) {
		t.Fatalf("Abort wrote buffered rows: %v", count)
	}
}

func blockRow(b *nativeblock.Block, i int) []any {
	row := make([]any, len(b.Columns))
	for j, c := range b.Columns {
		row[j] = c.Column.RowAny(i)
	}
	return row
}

func smokeSelect(t *testing.T, ctx context.Context, c *Client, r QueryRequest) [][]any {
	t.Helper()
	var out [][]any
	mustOK(t, c.Query(ctx, r, func(b *nativeblock.Block) error {
		for i := range b.Rows {
			out = append(out, blockRow(b, i))
		}
		return nil
	}))
	if len(out) == 0 {
		t.Fatal("query produced no rows")
	}
	return out
}

func checkSmokeRow(t *testing.T, got, want []any) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("row length got %d, want %d", len(got), len(want))
	}
	for i, w := range want {
		g := got[i]
		equal := reflect.DeepEqual(g, w)
		switch x := w.(type) {
		case cktype.Decimal:
			y, ok := g.(cktype.Decimal)
			equal = ok && x.String() == y.String()
		case cktype.DateTime64:
			y, ok := g.(cktype.DateTime64)
			equal = ok && x.Ticks() == y.Ticks() && x.Precision() == y.Precision()
		case cktype.JSONDoc:
			if y, ok := g.(cktype.JSONDoc); ok {
				var xDoc, yDoc any
				mustOK(t, json.Unmarshal(x.Bytes(), &xDoc))
				mustOK(t, json.Unmarshal(y.Bytes(), &yDoc))
				equal = reflect.DeepEqual(xDoc, yDoc)
			}
		}
		if !equal {
			t.Errorf("column %d got %T %.160v, want %T %.160v", i, g, g, w, w)
		}
	}
}

func mustOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
