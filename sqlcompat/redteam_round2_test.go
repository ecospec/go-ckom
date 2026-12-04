package sqlcompat

import (
	"context"
	"database/sql"
	"errors"
	"net/netip"
	"reflect"
	"testing"
	"time"

	ckom "github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func TestRedTeamRound2InBinding(t *testing.T) {
	const special = "comma, close) quote' question? slash\\ nl\n tab\t nul\x00"
	u1 := cktype.MustParseUUID("11111111-1111-1111-1111-111111111111")
	u2 := cktype.MustParseUUID("22222222-2222-2222-2222-222222222222")
	t1 := time.Date(2026, 1, 2, 3, 4, 5, 123000000, time.UTC)
	t2 := time.Date(2026, 1, 2, 3, 4, 6, 456000000, time.UTC)
	ip1 := netip.MustParseAddr("127.0.0.1")
	ip2 := netip.MustParseAddr("10.0.0.1")
	var typedNil *int64

	for _, tc := range []struct {
		name, query, wantSQL string
		args                 []any
		wantParams           map[string]any
	}{
		{"int and float", "SELECT x IN (?, ?)", "SELECT x IN ({cksql_p1:Int64}, {cksql_p2:Float64})",
			[]any{int64(2), 2.5}, map[string]any{"cksql_p1": int64(2), "cksql_p2": 2.5}},
		{"int64 and uint64", "SELECT x IN (?, ?)", "SELECT x IN ({cksql_p1:Int64}, {cksql_p2:UInt64})",
			[]any{int64(2), uint64(3)}, map[string]any{"cksql_p1": int64(2), "cksql_p2": uint64(3)}},
		{"int32 and int64", "SELECT x IN (?, ?)", "SELECT x IN ({cksql_p1:Int32}, {cksql_p2:Int64})",
			[]any{int32(2), int64(3)}, map[string]any{"cksql_p1": int32(2), "cksql_p2": int64(3)}},
		{"int and string", "SELECT x IN (?, ?)", "SELECT x IN ({cksql_p1:Int64}, {cksql_p2:String})",
			[]any{int64(2), "2"}, map[string]any{"cksql_p1": int64(2), "cksql_p2": "2"}},
		{"bytes and string", "SELECT x IN (?, ?)", "SELECT x IN {cksql_in0:Array(String)}",
			[]any{[]byte(special), "plain"}, map[string]any{"cksql_in0": []any{[]byte(special), "plain"}}},
		{"nil byte slice", "SELECT x IN (?, ?)", "SELECT x IN ({cksql_p1:String}, {cksql_p2:String})",
			[]any{[]byte(nil), "plain"}, map[string]any{"cksql_p1": []byte(nil), "cksql_p2": "plain"}},
		{"untyped nil arg", "SELECT x IN (?, ?, ?)", "SELECT x IN ({cksql_p1:String}, {cksql_p2:Nullable(String)}, {cksql_p3:String})",
			[]any{"a", nil, "b"}, map[string]any{"cksql_p1": "a", "cksql_p2": nil, "cksql_p3": "b"}},
		{"typed nil pointer arg", "SELECT x IN (?, ?, ?)", "SELECT x IN ({cksql_p1:Int64}, {cksql_p2:Nullable(String)}, {cksql_p3:Int64})",
			[]any{int64(1), typedNil, int64(3)}, map[string]any{"cksql_p1": int64(1), "cksql_p2": nil, "cksql_p3": int64(3)}},
		{"string syntax", "SELECT x IN (?, ?)", "SELECT x IN {cksql_in0:Array(String)}",
			[]any{"plain", special}, map[string]any{"cksql_in0": []any{"plain", special}}},
		{"uuid homogeneous", "SELECT x IN (?, ?)", "SELECT x IN {cksql_in0:Array(UUID)}",
			[]any{u1, u2}, map[string]any{"cksql_in0": []any{u1, u2}}},
		{"time homogeneous", "SELECT x IN (?, ?)", "SELECT x IN {cksql_in0:Array(DateTime64(3, 'UTC'))}",
			[]any{t1, t2}, map[string]any{"cksql_in0": []any{t1, t2}}},
		{"time mixed precision", "SELECT x IN (?, ?)", "SELECT x IN ({cksql_p1:DateTime64(3, 'UTC')}, {cksql_p2:DateTime64(9, 'UTC')})",
			[]any{t1, time.Date(2026, 1, 2, 3, 4, 6, 456, time.UTC)},
			map[string]any{"cksql_p1": t1, "cksql_p2": time.Date(2026, 1, 2, 3, 4, 6, 456, time.UTC)}},
		{"ipv4 homogeneous", "SELECT x IN (?, ?)", "SELECT x IN {cksql_in0:Array(IPv4)}",
			[]any{ip1, ip2}, map[string]any{"cksql_in0": []any{ip1, ip2}}},
		{"single", "SELECT x IN (?)", "SELECT x IN ({cksql_p1:Int64})",
			[]any{int64(2)}, map[string]any{"cksql_p1": int64(2)}},
		{"null literal", "SELECT x IN (?, NULL, ?)", "SELECT x IN ({cksql_p1:Int64}, NULL, {cksql_p2:Int64})",
			[]any{int64(2), int64(3)}, map[string]any{"cksql_p1": int64(2), "cksql_p2": int64(3)}},
		{"expression", "SELECT x IN (?, ? + 1)", "SELECT x IN ({cksql_p1:Int64}, {cksql_p2:Int64} + 1)",
			[]any{int64(2), int64(3)}, map[string]any{"cksql_p1": int64(2), "cksql_p2": int64(3)}},
		{"union", "SELECT x IN (SELECT ? UNION ALL SELECT ?)", "SELECT x IN (SELECT {cksql_p1:Int64} UNION ALL SELECT {cksql_p2:Int64})",
			[]any{int64(2), int64(3)}, map[string]any{"cksql_p1": int64(2), "cksql_p2": int64(3)}},
		{"explicit collision", "SELECT {cksql_in0:Int64}, x IN (@a, @b)", "SELECT {cksql_in0:Int64}, x IN {cksql_in1:Array(Int64)}",
			[]any{sql.Named("cksql_in0", int64(9)), sql.Named("a", int64(2)), sql.Named("b", int64(3))},
			map[string]any{"cksql_in0": int64(9), "cksql_in1": []any{int64(2), int64(3)}}},
		{"named collision after in", "SELECT x IN (@a, @b), @cksql_in0", "SELECT x IN {cksql_in1:Array(Int64)}, {cksql_in0:Int64}",
			[]any{sql.Named("a", int64(2)), sql.Named("b", int64(3)), sql.Named("cksql_in0", int64(9))},
			map[string]any{"cksql_in1": []any{int64(2), int64(3)}, "cksql_in0": int64(9)}},
		{"reused named inside and outside", "SELECT x IN (@a, @b) AND y = @a", "SELECT x IN {cksql_in0:Array(Int64)} AND y = {a:Int64}",
			[]any{sql.Named("a", int64(2)), sql.Named("b", int64(3))},
			map[string]any{"cksql_in0": []any{int64(2), int64(3)}, "a": int64(2)}},
		{"explicit inside in", "SELECT x IN ({a:Int64}, @b)", "SELECT x IN ({a:Int64}, {b:Int64})",
			[]any{sql.Named("a", int64(2)), sql.Named("b", int64(3))},
			map[string]any{"a": int64(2), "b": int64(3)}},
		{"numbered reversed and duplicate", "SELECT x IN ($2, $1), y IN ($1, $1)",
			"SELECT x IN {cksql_in0:Array(Int64)}, y IN {cksql_in1:Array(Int64)}",
			[]any{int64(10), int64(20)},
			map[string]any{"cksql_in0": []any{int64(20), int64(10)}, "cksql_in1": []any{int64(10), int64(10)}}},
		{"not global and global not", "SELECT x NOT IN (?, ?), x GLOBAL IN (?, ?), x GLOBAL NOT IN (?, ?)",
			"SELECT x NOT IN {cksql_in0:Array(Int64)}, x GLOBAL IN {cksql_in1:Array(Int64)}, x GLOBAL NOT IN {cksql_in2:Array(Int64)}",
			[]any{int64(1), int64(2), int64(3), int64(4), int64(5), int64(6)}, map[string]any{
				"cksql_in0": []any{int64(1), int64(2)},
				"cksql_in1": []any{int64(3), int64(4)},
				"cksql_in2": []any{int64(5), int64(6)},
			}},
		{"dot qualified in not collapsed", "SELECT tbl.in (?, ?)", "SELECT tbl.in ({cksql_p1:Int64}, {cksql_p2:Int64})",
			[]any{int64(1), int64(2)}, map[string]any{"cksql_p1": int64(1), "cksql_p2": int64(2)}},
		{"function in not collapsed", "SELECT in(?, ?)", "SELECT in({cksql_p1:Int64}, {cksql_p2:Int64})",
			[]any{int64(1), int64(2)}, map[string]any{"cksql_p1": int64(1), "cksql_p2": int64(2)}},
		{"comment and trailing param", "SELECT x IN/*c*/(?, ?) AND y = ?", "SELECT x IN/*c*/{cksql_in0:Array(Int64)} AND y = {cksql_p3:Int64}",
			[]any{int64(1), int64(2), int64(3)}, map[string]any{"cksql_in0": []any{int64(1), int64(2)}, "cksql_p3": int64(3)}},
		{"distinct on and top", "SELECT DISTINCT ON (a) TOP 5 a FROM t WHERE a IN (?, ?)",
			"SELECT DISTINCT ON (a) TOP 5 a FROM t WHERE a IN {cksql_in0:Array(Int64)}",
			[]any{int64(1), int64(2)}, map[string]any{"cksql_in0": []any{int64(1), int64(2)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			tr := &mockTransport{run: func(_ context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
				calls++
				if req.SQL != tc.wantSQL || !reflect.DeepEqual(req.Params, tc.wantParams) {
					t.Errorf("SQL = %q, params = %#v; want %q, %#v", req.SQL, req.Params, tc.wantSQL, tc.wantParams)
				}
				return ckom.TransportResponse{}, nil
			}}
			db := must[*sql.DB](t)(OpenDB(mockClient(t, tr)))
			t.Cleanup(func() { check(t, db.Close()) })
			_, err := db.ExecContext(t.Context(), tc.query, tc.args...)
			check(t, err)
			if calls != 1 {
				t.Errorf("transport calls = %d, want 1", calls)
			}
		})
	}
}

func TestRedTeamRound2InArrayArguments(t *testing.T) {
	tr := &mockTransport{run: func(context.Context, ckom.TransportRequest) (ckom.TransportResponse, error) {
		t.Error("invalid arguments reached transport")
		return ckom.TransportResponse{}, nil
	}}
	db := must[*sql.DB](t)(OpenDB(mockClient(t, tr)))
	t.Cleanup(func() { check(t, db.Close()) })
	for _, tc := range []struct {
		name, sql string
		args      []any
		want      error
	}{
		{"explicit array slice", "SELECT 2 IN {ids:Array(Int64)}", []any{sql.Named("ids", []int64{2, 3})}, ErrUnsupportedValue},
		{"array inside list", "SELECT 2 IN (?, ?)", []any{int64(2), []int64{3}}, ErrUnsupportedValue},
		{"missing list element", "SELECT 2 IN (?, ?)", []any{int64(2)}, nil},
		{"unused list element", "SELECT 2 IN (?, ?)", []any{int64(2), int64(3), int64(4)}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := db.ExecContext(t.Context(), tc.sql, tc.args...)
			if err == nil || tc.want != nil && !errors.Is(err, tc.want) {
				t.Errorf("bind error = %v, want rejection (class %v)", err, tc.want)
			}
		})
	}
}
