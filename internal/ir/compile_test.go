package ir

import (
	"fmt"
	"maps"
	"math"
	"math/big"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

var (
	compiler Compiler
	intType  = chtype.MustParse("Int64")
	one      = Literal{Value: 1}
	two      = Literal{Value: 2}
	column   = ColumnRef{Name: "value", Type: intType}
)

func TestForcedJoinUseNullsSettingValues(t *testing.T) {
	t.Parallel()
	type namedString string
	type namedUint uint8
	for _, tc := range []struct {
		value any
		valid bool
	}{
		{1, true}, {uint8(1), true}, {int64(1), true}, {uint64(1), true}, {uintptr(1), true},
		{true, true}, {float32(1), true}, {float64(1), true}, {namedUint(1), true},
		{"1", true}, {"true", true}, {namedString("TrUe"), true},
		{0, false}, {false, false}, {"0", false}, {"false", false}, {1.5, false},
		{"1.0", false}, {"invalid", false}, {nil, false},
	} {
		t.Run(fmt.Sprintf("%T/%v", tc.value, tc.value), func(t *testing.T) {
			setting := Setting{Key: "join_use_nulls", Value: tc.value}
			c := NewCompiler(CompilerConfig{CallerSettings: []Setting{setting}})
			q, err := c.CompileSelect(outerPlan(JoinLeft))
			if !tc.valid {
				requireError(t, err, "join_use_nulls conflicts")
				return
			}
			if requireQuery(t, q, err).ForcedSettings[setting.Key] != 1 {
				t.Fatal(q.ForcedSettings)
			}
		})
	}
	plan := outerPlan(JoinLeft)
	plan.Settings = []Setting{{Key: "join_use_nulls", Expr: Literal{Value: "1"}}}
	q, err := compiler.CompileSelect(plan)
	requireSQL(t, requireQuery(t, q, err).Statement, "SETTINGS join_use_nulls = '1'")
}

func selectOf(e ExprNode) *SelectPlan { return &SelectPlan{Projections: []Projection{{Expr: e}}} }

func requireQuery(t *testing.T, q CompiledQuery, err error) CompiledQuery {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func requireError(t *testing.T, err error, contains string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), contains) {
		t.Fatalf("error %v, want %q", err, contains)
	}
}

func requireSQL(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(got, s) {
			t.Errorf("SQL %q does not contain %q", got, s)
		}
	}
}

func TestExpressions(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		expr ExprNode
		want string
	}{
		{ColumnRef{SourceAlias: "a", Name: "parent.child"}, "`a`.`parent.child`"},
		{ColumnRef{SourceName: "original", Name: "a"}, "`original`.`a`"},
		{Alias{Expr: one, Alias: "val"}, "1 AS `val`"},
		{Literal{Type: intType, Value: "3"}, "3"},
		{Literal{IsNull: true}, "NULL"},
		{Unary{Op: UnaryNegate, Expr: one}, "-(1)"},
		{Unary{Op: UnaryPlus, Expr: one}, "+(1)"},
		{Unary{Op: UnaryBitNot, Expr: one}, "~(1)"},
		{Binary{Op: BinaryNullSafeEq, Left: one, Right: two}, "(1 <=> 2)"},
		{Binary{Op: BinaryConcat, Left: one, Right: two}, "(1 || 2)"},
		{FuncCall{Name: "count", Distinct: true, Args: []ExprNode{column}}, "count(DISTINCT `value`)"},
		{ParametricFuncCall{Name: "quantile", Params: []ExprNode{Literal{Value: 0.95}}, Args: []ExprNode{column}}, "quantile(0.95)(`value`)"},
		{Cast{Expr: one, TargetType: stringType}, "CAST(1 AS String)"},
		{RawFragment{Parts: []FragmentPart{RawIdent("a", "b"), RawText(" + "), RawExpr(one)}}, "`a`.`b` + 1"},
		{TupleExpr{}, "tuple()"},
		{TupleExpr{Elements: []ExprNode{one}}, "tuple(1)"},
		{TupleExpr{Elements: []ExprNode{one, two}}, "(1, 2)"},
		{SubqueryExpr{Query: selectOf(one)}, "(SELECT 1)"},
		{JSONPath{Column: column, Path: "a.b"}, "`value`.a.b"},
		{JSONPath{Column: &column, Path: "a.b", Mode: JSONPathMerged}, "`value`.@a.b"},
		{JSONPath{Column: column, Path: "a.b", Mode: JSONPathArray}, "`value`.a.b[]"},
		{JSONHintCast{Column: column, Path: "a.b", TargetType: stringType}, "CAST(`value`.a.b AS String)"},
		{JSONDynamicCast{Column: column, Path: "a.b", TargetType: stringType}, "`value`.a.b.:String"},
		{JSONSubobject{Column: column, Path: "a.b"}, "`value`.^a.b"},
		{InSubquery{Left: one, Query: selectOf(two)}, "1 IN (SELECT 2)"},
		{NotInSubquery{Left: one, Query: selectOf(two)}, "1 NOT IN (SELECT 2)"},
		{Between{Expr: column, Low: one, High: two}, "(`value` BETWEEN 1 AND 2)"},
		{Like{Expr: column, Pattern: "%x"}, "`value` LIKE {orm_param1:String}"},
		{ILike{Expr: column, PatternExpr: Literal{Value: "%x"}}, "`value` ILIKE '%x'"},
		{NotLike{Expr: column, Pattern: "%x"}, "`value` NOT LIKE {orm_param1:String}"},
		{NotILike{Expr: column, Pattern: "%x"}, "`value` NOT ILIKE {orm_param1:String}"},
		{IsNull{Expr: one}, "(1 IS NULL)"},
		{IsNotNull{Expr: one}, "(1 IS NOT NULL)"},
		{Not{Expr: one}, "NOT (1)"},
		{ArrayHas{Array: one, Value: two}, "has(1, 2)"},
		{ArrayHasAll{Array: one, Value: two}, "hasAll(1, 2)"},
		{ArrayHasAny{Array: one, Value: two}, "hasAny(1, 2)"},
		{ArrayHasSubstr{Array: one, Value: two}, "hasSubstr(1, 2)"},
		{Exists{Query: selectOf(one)}, "EXISTS (SELECT 1)"},
		{NotExists{Query: selectOf(one)}, "NOT EXISTS (SELECT 1)"},
		{InValues{Left: column}, "0 = 1"},
		{NotInValues{Left: column}, "1 = 1"},
		{InValues{Left: column, Values: []any{1, 2}}, "`value` IN {orm_param1:Array(Int64)}"},
		{InValues{Left: Literal{IsNull: true}, Values: []any{1, "x"}}, "NULL IN ({orm_param1:Int64}, {orm_param2:String})"},
		{InValues{Left: one, Values: []any{1}}, "1 IN {orm_param1:Array(Int64)}"},
		{NotInValues{Left: column, Exprs: []ExprNode{one, two}}, "`value` NOT IN (1, 2)"},
	} {
		t.Run(fmt.Sprintf("%T/%s", test.expr, test.want), func(t *testing.T) {
			q, err := compiler.CompileSelect(selectOf(test.expr))
			requireSQL(t, requireQuery(t, q, err).Statement, test.want)
		})
	}
}

func TestExpressionFailures(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		expr ExprNode
		err  string
	}{
		{(*ColumnRef)(nil), "invalid expression"},
		{nil, "invalid expression"},
		{ColumnRef{Name: "parent..broken"}, "invalid SQL identifier"},
		{Unary{Op: "- --", Expr: one}, "invalid unary"},
		{Binary{Op: "UNION", Left: one, Right: two}, "invalid binary"},
		{FuncCall{Name: "count()", Args: []ExprNode{column}}, "invalid function"},
		{FuncCall{Name: "count", Distinct: true}, "DISTINCT"},
		{Cast{Expr: one}, "missing ClickHouse type"},
		{RawFragment{Parts: []FragmentPart{{}}}, "invalid fragment part"},
		{RawFragment{Parts: []FragmentPart{RawText(" ")}}, "empty SQL fragment"},
		{RawFragment{Parts: []FragmentPart{RawIdent()}}, "qualified name"},
		{JSONPath{Column: column, Mode: 99}, "invalid JSON path mode"},
		{JSONSubobject{Column: column, Path: "a.-b"}, "invalid SQL identifier"},
		{OmittedSentinel{}, "missing or omitted"},
		{Literal{Type: intType, Value: "not-int"}, "invalid syntax"},
		{Literal{Value: struct{}{}}, "cannot infer"},
		{Param{Type: intType, Value: "not-int"}, "invalid syntax"},
		{Param{Value: nil}, "non-null"},
		{InValues{Left: column, Values: []any{1}, Exprs: []ExprNode{one}}, "either values or expressions"},
		{InValues{Left: column, Values: []any{nil}}, "does not accept NULL"},
		{InValues{Left: one, Values: []any{nil}}, "non-null"},
		{InValues{Left: one, Values: []any{1, nil}}, "non-null"},
		{InValues{Left: column, ElemType: chtype.MustParse("Array(Int64)"), Values: []any{1}}, "invalid Array"},
	} {
		_, err := compiler.CompileSelect(selectOf(test.expr))
		requireError(t, err, test.err)
	}
}

func TestLikePatterns(t *testing.T) {
	t.Parallel()
	const raw = "a\\b%c_d"
	for _, tc := range []struct {
		expr        ExprNode
		pattern, op string
	}{
		{Contains{column, raw}, `%a\\b\%c\_d%`, "LIKE"},
		{ContainsIgnoreCase{column, raw}, `%a\\b\%c\_d%`, "ILIKE"},
		{StartsWith{column, raw}, `a\\b\%c\_d%`, "LIKE"},
		{StartsWithIgnoreCase{column, raw}, `a\\b\%c\_d%`, "ILIKE"},
		{EndsWith{column, raw}, `%a\\b\%c\_d`, "LIKE"},
		{EndsWithIgnoreCase{column, raw}, `%a\\b\%c\_d`, "ILIKE"},
	} {
		q, err := compiler.CompileSelect(selectOf(tc.expr))
		q = requireQuery(t, q, err)
		requireSQL(t, q.Statement, " "+tc.op+" ")
		if q.Params["orm_param1"] != tc.pattern || q.HTTPParams["orm_param1"] != sqllex.EscapeHTTPEscapedText(tc.pattern) {
			t.Fatal(q.Params, q.HTTPParams)
		}
	}
}

func TestInUTF16Chunks(t *testing.T) {
	t.Parallel()
	almost := strings.Repeat("😀", 19998)
	oversized := strings.Repeat("😀", 21000)
	for _, test := range []struct {
		values []any
		chunks int
	}{
		{[]any{almost, ""}, 2}, {[]any{almost}, 1}, {[]any{oversized}, 1},
		{[]any{oversized, "next", oversized}, 3},
		{[]any{strings.Repeat("x", 39996)}, 1}, {[]any{"short", "list"}, 1},
	} {
		p := selectOf(NotInValues{Left: ColumnRef{Name: "s"}, ElemType: stringType, Values: test.values})
		q, err := compiler.CompileSelect(p)
		q = requireQuery(t, q, err)
		if len(q.Params) != test.chunks {
			t.Fatalf("got %d chunks, want %d", len(q.Params), test.chunks)
		}
		var joined []any
		for i := range test.chunks {
			name := fmt.Sprintf("orm_param%d", i+1)
			joined = append(joined, q.Params[name].([]any)...)
			requireSQL(t, q.Statement, "{"+name+":Array(String)}")
		}
		if !slices.Equal(test.values, joined) || strings.Contains(q.Statement, "arrayConcat") != (test.chunks > 1) {
			t.Fatal("incorrect ordering or chunk form")
		}
	}
}

func TestWindow(t *testing.T) {
	t.Parallel()
	fn := FuncCall{Name: "sum", Args: []ExprNode{Param{Value: 3}}}
	frame := WindowFrame{Mode: FrameRows, Start: WindowBound{Kind: BoundPreceding, Offset: 2}, End: &WindowBound{Kind: BoundFollowing, Offset: 1}}
	expr := WindowCall{Call: Cast{Expr: fn, TargetType: intType}, Spec: WindowSpec{
		PartitionBy: []ExprNode{column}, OrderBy: []OrderExpr{{Expr: one, Direction: OrderDesc}}, Frame: &frame,
	}}
	q, err := compiler.CompileSelect(selectOf(expr))
	requireSQL(t, requireQuery(t, q, err).Statement,
		"CAST(sum({orm_param1:Int64}) OVER (PARTITION BY `value` ORDER BY 1 DESC ROWS BETWEEN 2 PRECEDING AND 1 FOLLOWING) AS Int64)")
	frame = WindowFrame{Mode: FrameRange, Start: WindowBound{Kind: BoundUnboundedPreceding}}
	expr.Spec = WindowSpec{Frame: &frame}
	q, err = compiler.CompileSelect(selectOf(expr))
	requireSQL(t, requireQuery(t, q, err).Statement, "OVER (RANGE UNBOUNDED PRECEDING)")
	frame.Start.Kind, frame.End = BoundCurrentRow, &WindowBound{Kind: BoundUnboundedFollowing}
	q, err = compiler.CompileSelect(selectOf(expr))
	requireSQL(t, requireQuery(t, q, err).Statement, "RANGE BETWEEN CURRENT ROW AND UNBOUNDED FOLLOWING")
	for _, f := range []WindowFrame{
		{Mode: 99}, {Mode: FrameRows, Start: WindowBound{}},
		{Mode: FrameRows, Start: WindowBound{Kind: BoundCurrentRow, Offset: 1}},
		{Mode: FrameRows, Start: WindowBound{Kind: BoundFollowing}},
		{Mode: FrameRows, Start: WindowBound{Kind: BoundPreceding, Offset: 1}, End: &WindowBound{Kind: BoundPreceding, Offset: 2}},
		{Mode: FrameRows, Start: WindowBound{Kind: BoundFollowing, Offset: 2}, End: &WindowBound{Kind: BoundFollowing, Offset: 1}},
	} {
		expr.Spec.Frame = &f
		_, err := compiler.CompileSelect(selectOf(expr))
		requireError(t, err, "window")
	}
	expr.Call = one
	_, err = compiler.CompileSelect(selectOf(expr))
	requireError(t, err, "OVER requires")
}

func TestRebinding(t *testing.T) {
	t.Parallel()
	instant := time.Date(2024, 1, 2, 9, 4, 5, 0, time.FixedZone("offset", 8*3600))
	fraction := instant.Add(125 * time.Millisecond)
	for _, test := range []struct {
		typ, bound, wire string
		value            any
	}{
		{"DateTime('Asia/Singapore')", "DateTime('UTC')", "2024-01-02 01:04:05", instant},
		{"DateTime", "DateTime64(3, 'UTC')", "2024-01-02 01:04:05.125", fraction},
		{"Array(DateTime('Asia/Singapore'))", "Array(DateTime('UTC'))", "['2024-01-02 01:04:05']", []time.Time{instant}},
		{"LowCardinality(Nullable(DateTime('Asia/Singapore')))", "Nullable(DateTime64(3, 'UTC'))", "2024-01-02 01:04:05.125", fraction},
		{"SimpleAggregateFunction(any, UInt64)", "UInt64", "42", "42"},
		{"SimpleAggregateFunction(any, DateTime)", "DateTime('UTC')", "2024-01-02 01:04:05", instant},
		{"Array(Tuple(a DateTime, b DateTime))", "Array(Tuple(a DateTime('UTC'), b DateTime64(3, 'UTC')))", "[('2024-01-02 01:04:05','2024-01-02 01:04:05.125')]", [][]time.Time{{instant, fraction}}},
		{"Map(String, DateTime)", "Map(String, DateTime('UTC'))", "{'x':'2024-01-02 01:04:05'}", map[string]any{"x": instant}},
	} {
		q, err := compiler.CompileSelect(selectOf(Param{Type: chtype.MustParse(test.typ), Value: test.value}))
		q = requireQuery(t, q, err)
		if q.ParamTypes["orm_param1"].String() != test.bound || q.HTTPParams["orm_param1"] != test.wire {
			t.Fatalf("got %s %q, want %s %q", q.ParamTypes["orm_param1"], q.HTTPParams["orm_param1"], test.bound, test.wire)
		}
	}
	for _, e := range []ExprNode{
		Param{Type: chtype.MustParse("Array(DateTime)"), Value: []any{instant, "2024-01-02 09:04:05"}},
		Param{Type: chtype.MustParse("Map(String, DateTime)"), Value: map[string]any{"a": instant, "b": "now"}},
		InValues{Left: column, ElemType: chtype.MustParse("DateTime"), Values: []any{instant, "now"}},
	} {
		_, err := compiler.CompileSelect(selectOf(e))
		requireError(t, err, "mixes datetime")
	}
	q, err := compiler.CompileSelect(selectOf(InValues{Left: column, ElemType: chtype.MustParse("DateTime"), Values: []any{instant, instant}}))
	requireSQL(t, requireQuery(t, q, err).Statement, "Array(DateTime('UTC'))")
}

func TestInference(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		value any
		want  string
	}{
		{true, "Bool"}, {uint(3), "UInt64"}, {uint8(3), "UInt8"}, {int16(3), "Int16"},
		{float32(3), "Float32"}, {[]byte("bytes"), "String"}, {[]int{}, "Array(String)"},
		{[]any{1, "x", 3}, "Array(String)"}, {[]int32{1, 2}, "Array(Int32)"},
		{map[string]int{"a": 1}, "Map(String, Int64)"}, {map[string]any{}, "Map(String, String)"},
		{cktype.BFloat16FromBits(0), "BFloat16"},
		{cktype.Int128{}, "Int128"}, {cktype.UInt128{}, "UInt128"},
		{cktype.Int256{}, "Int256"}, {cktype.UInt256{}, "UInt256"},
		{big.NewInt(3), "Int64"}, {new(big.Int).Lsh(big.NewInt(1), 64), "Int128"},
		{cktype.Decimal{}, "Decimal(76, 0)"}, {cktype.UUID{}, "UUID"},
		{netip.MustParseAddr("127.0.0.1"), "IPv4"}, {netip.MustParseAddr("::1"), "IPv6"},
		{cktype.Date(1), "Date"}, {cktype.Date32(2), "Date32"}, {cktype.Time(1), "Time"},
		{cktype.Time64{}, "Time64(0)"}, {cktype.DateTime64{}, "DateTime64(0, 'UTC')"},
		{time.Unix(0, 0), "DateTime64(3, 'UTC')"}, {time.Unix(0, 1), "DateTime64(9, 'UTC')"},
		{cktype.JSONDoc{}, "JSON"}, {cktype.Point{}, "Point"},
		{cktype.Some("a"), "String"},
	} {
		d, err := InferType(test.value)
		if err != nil || d.String() != test.want {
			t.Fatalf("%T inferred %s (%v), want %s", test.value, d, err, test.want)
		}
	}
	cyclic := make([]any, 1)
	cyclic[0] = cyclic
	var loop any
	loop = &loop
	for _, value := range []any{
		nil, cktype.None[string](), cktype.Some((*string)(nil)), cktype.Null[string](),
		cyclic, loop, struct{}{}, map[int]int{1: 1}, []any{nil}, map[string]any{"x": nil},
		new(big.Int).Lsh(big.NewInt(1), 300),
	} {
		_, err := InferType(value)
		requireError(t, err, "ir:")
	}
	q, err := compiler.CompileSelect(selectOf(Param{Value: *big.NewInt(71)}))
	if requireQuery(t, q, err).HTTPParams["orm_param1"] != "71" {
		t.Fatal(q.HTTPParams)
	}
}

func TestRawAndLimits(t *testing.T) {
	t.Parallel()
	q, err := compiler.CompileRaw(" SELECT ';{orm_param1:Int64}', `{orm_param1:Int64}`, {user:Int32}; -- end", map[string]any{"user": RawParam{Type: chtype.MustParse("Int32"), Value: 2}, "nil": nil})
	q = requireQuery(t, q, err)
	if q.Mode != ModeQuery || !maps.Equal(q.HTTPParams, map[string]string{"user": "2", "nil": `\N`}) || strings.Contains(q.Statement, "};") {
		t.Fatal(q)
	}
	for _, tc := range []struct {
		sql  string
		mode QueryMode
	}{
		{"INSERT INTO x VALUES (1)", ModeInsert}, {"CREATE TABLE x (a Int64)", ModeCommand}, {"/* comment */ SET x = 1", ModeCommand},
	} {
		q, err := compiler.CompileRaw(tc.sql)
		if requireQuery(t, q, err).Mode != tc.mode {
			t.Fatal(q.Mode)
		}
	}
	for _, test := range []struct {
		sql    any
		params []map[string]any
		err    string
	}{
		{"SELECT 1; DROP TABLE t", nil, "multiple statements"},
		{"SELECT 'unterminated", nil, "unterminated"},
		{"SELECT \x00", nil, "NUL"},
		{"", nil, "empty"},
		{"SELECT 1", []map[string]any{{"ORM_PARAM3": 1}}, "reserved"},
		{"SELECT {orm_param1:UInt64}", nil, "reserved"},
		{"SELECT {/* comment */ OrM_pArAm1 /* type */ :UInt64}", nil, "reserved"},
		{"SELECT 1", []map[string]any{{"x-y": 1}}, "invalid query parameter"},
		{"SELECT 1", []map[string]any{{"x": 1}, {"x": 2}}, "duplicate"},
		{"SELECT {x:Int64}", []map[string]any{{"x": RawParam{Type: intType, Value: "a"}}}, "parameter x"},
		{1, nil, "unsupported raw"},
		{RawFragment{Parts: []FragmentPart{RawText("SELECT "), RawExpr(Param{Value: 1}), RawText(", {orm_"), RawText("param1:Int64}")}}, nil, "colliding"},
		{RawFragment{Parts: []FragmentPart{RawText("SELECT 1 -- "), RawExpr(Param{Value: 1}), RawText("\n, {orm_param1:String}")}}, nil, "colliding"},
		{RawFragment{Parts: []FragmentPart{RawText("SELECT 1 -- "), RawExpr(Param{Value: 1})}}, nil, "outside"},
	} {
		_, err := compiler.CompileRaw(test.sql, test.params...)
		requireError(t, err, test.err)
	}
	q, err = compiler.CompileRaw(RawFragment{Parts: []FragmentPart{
		RawText("SELECT '{orm_param1:Int64}', `{orm_param1:Int64}`, $$ {orm_param1:Int64} $$, "),
		RawExpr(Param{Value: 1}),
	}})
	if q = requireQuery(t, q, err); len(q.Params) != 1 {
		t.Fatal(q)
	}
	for _, test := range []struct {
		cfg CompilerConfig
		e   ExprNode
		err string
	}{
		{CompilerConfig{MaxASTDepth: 2}, Not{Expr: Not{Expr: one}}, "AST depth"},
		{CompilerConfig{MaxParams: 1}, TupleExpr{[]ExprNode{Param{Value: 1}, Param{Value: 2}}}, "parameter count"},
		{CompilerConfig{MaxParamBytes: 3}, Param{Value: "\n\n"}, "serialized parameter bytes"},
	} {
		_, err := NewCompiler(test.cfg).CompileSelect(selectOf(test.e))
		requireError(t, err, test.err)
	}
	cycle := &Cast{TargetType: intType}
	cycle.Expr = cycle
	_, err = NewCompiler(CompilerConfig{MaxASTDepth: 4}).CompileSelect(selectOf(WindowCall{Call: cycle}))
	requireError(t, err, "AST depth")
	p := selectOf(one)
	p.From = &TableSource{Subquery: p}
	_, err = NewCompiler(CompilerConfig{MaxASTDepth: 3}).CompileSelect(p)
	requireError(t, err, "AST depth")
}

func TestSettingsAndParameterCollectorErrors(t *testing.T) {
	t.Parallel()
	r := compiler.renderer()
	r.force("x", 0)
	r.force("x", 1)
	requireError(t, r.err, "conflicting forced")
	r = compiler.renderer()
	r.persisted = true
	w := borrowSQL()
	defer w.release()
	r.writeReboundParam(w, intType, 1)
	requireError(t, r.err, "forbidden")
	for _, s := range []Setting{{Key: "invalid key", Value: 1}, {Key: "setting", Value: math.NaN()}, {Key: "setting", Value: struct{}{}}} {
		p := selectOf(one)
		p.Settings = []Setting{s}
		_, err := compiler.CompileSelect(p)
		requireError(t, err, "setting")
	}
	p := selectOf(one)
	p.Settings = []Setting{{Key: "x", Value: 1}, {Key: "x", Value: 2}}
	_, err := compiler.CompileSelect(p)
	requireError(t, err, "duplicate setting")
}

func TestExtendedExpressionsAndInference(t *testing.T) {
	t.Parallel()
	strType := chtype.MustParse("String")
	strCol := ColumnRef{Name: "s", Type: strType}
	sub := &SelectPlan{
		From:        &TableSource{TableRef: TableRef{Name: "other"}},
		Projections: []Projection{{Expr: column}},
	}
	exprs := []struct {
		name string
		expr ExprNode
		want []string
	}{
		{"TryCast", TryCast{Expr: strCol, TargetType: intType}, []string{"accurateCastOrNull(", "'Int64')"}},
		{"CaseSearched", CaseExpr{Whens: []CaseWhen{{When: Binary{Op: BinaryGt, Left: column, Right: one}, Then: two}}, Else: one}, []string{"CASE WHEN", "THEN", "ELSE", "END"}},
		{"CaseSimple", CaseExpr{Target: column, Whens: []CaseWhen{{When: one, Then: two}}}, []string{"CASE ", "WHEN 1 THEN 2 END"}},
		{"IntervalExpr", IntervalExpr{Value: Literal{Value: 7}, Unit: cktype.Day}, []string{"INTERVAL (7) DAY"}},
		{"ExtractExpr", ExtractExpr{Part: "YEAR", Expr: ColumnRef{Name: "ts"}}, []string{"EXTRACT(YEAR FROM `ts`)"}},
		{"NotBetween", NotBetween{Expr: column, Low: one, High: two}, []string{"NOT BETWEEN 1 AND 2"}},
		{"GlobalIn", InValues{Left: column, ElemType: intType, Values: []any{1, 2}, Global: true}, []string{"GLOBAL IN {orm_param1:Array(Int64)}"}},
		{"GlobalNotIn", NotInValues{Left: column, ElemType: intType, Values: []any{1}, Global: true}, []string{"GLOBAL NOT IN {orm_param1:Array(Int64)}"}},
		{"GlobalInSubquery", InSubquery{Left: column, Query: sub, Global: true}, []string{"GLOBAL IN (SELECT"}},
		{"GlobalNotInSubquery", NotInSubquery{Left: column, Query: sub, Global: true}, []string{"GLOBAL NOT IN (SELECT"}},
		{"IsDistinctFrom", Binary{Op: BinaryIsDistinctFrom, Left: column, Right: one}, []string{"IS DISTINCT FROM 1"}},
		{"IsNotDistinctFrom", Binary{Op: BinaryIsNotDistinctFrom, Left: column, Right: one}, []string{"IS NOT DISTINCT FROM 1"}},
		{"IsTrue", IsTrue{Expr: column}, []string{"IS TRUE"}},
		{"IsFalse", IsFalse{Expr: column}, []string{"IS FALSE"}},
		{"IsUnknown", IsUnknown{Expr: column}, []string{"IS UNKNOWN"}},
		{"IsNotTrue", IsNotTrue{Expr: column}, []string{"IS NOT TRUE"}},
		{"IsNotFalse", IsNotFalse{Expr: column}, []string{"IS NOT FALSE"}},
		{"IsNotUnknown", IsNotUnknown{Expr: column}, []string{"IS NOT UNKNOWN"}},
		{"Regexp", Binary{Op: BinaryRegexp, Left: strCol, Right: Literal{Value: "^a"}}, []string{"REGEXP '^a'"}},
		{"NotRegexp", Binary{Op: BinaryNotRegexp, Left: strCol, Right: Literal{Value: "^a"}}, []string{"NOT (", "REGEXP '^a')"}},
		{"SimilarTo", Binary{Op: BinarySimilarTo, Left: strCol, Right: Literal{Value: "a%"}}, []string{"SIMILAR TO 'a%'"}},
		{"NotSimilarTo", Binary{Op: BinaryNotSimilarTo, Left: strCol, Right: Literal{Value: "a%"}}, []string{"NOT SIMILAR TO 'a%'"}},
		{"QuantifiedAny", SubqueryQuantified{Left: column, Op: BinaryEq, Quantifier: QuantifierAny, Query: sub}, []string{"= ANY (SELECT"}},
		{"QuantifiedAll", SubqueryQuantified{Left: column, Op: BinaryGt, Quantifier: QuantifierAll, Query: sub}, []string{"> ALL (SELECT"}},
		{"IntDiv", Binary{Op: BinaryIntDiv, Left: column, Right: two}, []string{"DIV 2"}},
		{"ModKW", Binary{Op: BinaryModKW, Left: column, Right: two}, []string{"MOD 2"}},
		{"IndexExpr", IndexExpr{Target: ColumnRef{Name: "arr"}, Index: one}, []string{"`arr`[1]"}},
		{"ArrayLiteral", ArrayLiteral{Elements: []ExprNode{one, two}}, []string{"[1, 2]"}},
		{"Lambda", Lambda{Params: []string{"x"}, Body: Binary{Op: BinaryAdd, Left: ColumnRef{Name: "x"}, Right: one}}, []string{"(x) -> (`x` + 1)"}},
		{"LambdaMulti", Lambda{Params: []string{"x", "y"}, Body: Binary{Op: BinaryAdd, Left: ColumnRef{Name: "x"}, Right: ColumnRef{Name: "y"}}}, []string{"(x, y) -> (`x` + `y`)"}},
		{"KeywordExpr", KeywordExpr("CURRENT_TIMESTAMP"), []string{"CURRENT_TIMESTAMP"}},
		{"AggregateFilter", AggregateFilter{Call: FuncCall{Name: "count", Args: []ExprNode{column}}, Where: Binary{Op: BinaryGt, Left: column, Right: one}}, []string{"count(`value`) FILTER (WHERE (`value` > 1))"}},
		{"WindowIgnoreNulls", WindowCall{Call: WindowNullTreatment{Call: FuncCall{Name: "first_value", Args: []ExprNode{column}}, Treatment: NullTreatmentIgnoreNulls}, Spec: WindowSpec{WindowName: "w"}}, []string{"first_value(`value`) IGNORE NULLS OVER `w`"}},
		{"WindowRespectNullsGroups", WindowCall{Call: WindowNullTreatment{Call: FuncCall{Name: "last_value", Args: []ExprNode{column}}, Treatment: NullTreatmentRespectNulls}, Spec: WindowSpec{OrderBy: []OrderExpr{{Expr: column}}, Frame: &WindowFrame{Mode: FrameGroups, Start: WindowBound{Kind: BoundPreceding, Offset: 1}, End: &WindowBound{Kind: BoundFollowing, Offset: 1}}}}, []string{"RESPECT NULLS OVER (ORDER BY `value` ASC GROUPS BETWEEN 1 PRECEDING AND 1 FOLLOWING)"}},
	}
	for _, tc := range exprs {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			q, err := compiler.CompileSelect(selectOf(tc.expr))
			q = requireQuery(t, q, err)
			requireSQL(t, q.Statement, tc.want...)
		})
	}

	t.Run("InferTypeGeoAndInterval", func(t *testing.T) {
		t.Parallel()
		mp := cktype.MultiPoint{{1, 2}, {3, 4}}
		if got, err := InferType(mp); err != nil || got.String() != "MultiPoint" {
			t.Fatalf("MultiPoint InferType = %v, %v", got, err)
		}
		geom, err := cktype.NewGeometry(cktype.Point{5, 6})
		if err != nil {
			t.Fatal(err)
		}
		if got, err := InferType(geom); err != nil || got.String() != "Geometry" {
			t.Fatalf("Geometry InferType = %v, %v", got, err)
		}
		iv := cktype.MustNewInterval(3, cktype.Day)
		if got, err := InferType(iv); err != nil || got.String() != "IntervalDay" {
			t.Fatalf("Interval InferType = %v, %v", got, err)
		}
		qb := cktype.MustNewQBit([]int8{-3, 0, 5, 127})
		if got, err := InferType(qb); err != nil || got.String() != "QBit(Int8, 4)" {
			t.Fatalf("QBit[int8] InferType = %v, %v", got, err)
		}
	})

	t.Run("CompileRawModes", func(t *testing.T) {
		t.Parallel()
		for _, cmd := range []string{
			"EXCHANGE TABLES t1 AND t2",
			"KILL QUERY WHERE query_id = 'q1'",
			"USE analytics",
			"BACKUP TABLE t1 TO Disk('backups', '1.zip')",
			"RESTORE TABLE t1 FROM Disk('backups', '1.zip')",
			"BEGIN TRANSACTION",
			"COMMIT",
			"ROLLBACK",
			"UNDROP TABLE t1",
			"MOVE PARTITION '202601' TO TABLE t2",
			"FREEZE TABLE t1",
			"UNFREEZE WITH NAME 'f1'",
		} {
			q, err := compiler.CompileRaw(cmd)
			q = requireQuery(t, q, err)
			if q.Mode != ModeCommand || q.Statement != cmd {
				t.Fatalf("got mode=%v stmt=%q, want %v %q", q.Mode, q.Statement, ModeCommand, cmd)
			}
		}
		for _, qry := range []string{
			"SHOW TABLES",
			"DESCRIBE TABLE t1",
			"DESC TABLE t1",
			"EXPLAIN SELECT 1",
			"EXISTS TABLE t1",
			"CHECK TABLE t1",
			"WATCH lv1",
			"WITH x AS (SELECT 1) SELECT * FROM x",
		} {
			q, err := compiler.CompileRaw(qry)
			q = requireQuery(t, q, err)
			if q.Mode != ModeQuery || q.Statement != qry {
				t.Fatalf("got mode=%v stmt=%q, want %v %q", q.Mode, q.Statement, ModeQuery, qry)
			}
		}
	})
}
