package ir

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
)

func cell(value any) InsertCell { return InsertCell{State: CellValue, Value: value} }

func insertTable() TableDef {
	return TableDef{Database: "app", Name: "target", Columns: []ColumnDef{
		{Name: "n", Key: "logical", Type: chtype.MustParse("Nullable(Int64)"), DefaultMode: DefaultValue, DefaultValue: 3},
		{Name: "events", Key: "entries", Nested: []ColumnDef{
			{Name: "at", Key: "when", Type: chtype.MustParse("DateTime64(3, 'Asia/Singapore')")},
			{Name: "msg", Type: stringType},
		}},
		{Name: "payload", Type: chtype.MustParse("Dynamic"), DefaultMode: DefaultExpr, DefaultExpr: one},
		{Name: "variant", Type: chtype.MustParse("Variant(String, UInt64)"), DefaultMode: DefaultExpr, DefaultExpr: one},
		{Name: "generated", Type: intType, Role: ColumnMaterialized, DefaultExpr: one},
		{Name: "temp", Type: intType, Role: ColumnEphemeral},
	}}
}

func TestValuesBodyStatesAndNestedFanOut(t *testing.T) {
	t.Parallel()
	target := insertTable()
	instant := time.Unix(12, 345678999).UTC()
	dynamic, err := cktype.NewDynamic("UInt64", uint64(9007199254740993))
	if err != nil {
		t.Fatal(err)
	}
	variant, err := cktype.NewVariant("String", "abc'\\")
	if err != nil {
		t.Fatal(err)
	}
	input := &InsertValuesPlan{
		Table: &target, Columns: []string{"logical", "entries", "payload", "variant"},
		Rows: [][]InsertCell{
			{{State: CellDefault}, cell([]map[string]any{{"when": instant, "msg": "a"}, {"at": time.Unix(-1, 876543211), "msg": "b"}}), cell(dynamic), cell(variant)},
			{cell(cktype.Null[int]()), cell(cktype.None[[]any]()), cell(cktype.NullDynamic()), cell(cktype.NullVariant())},
			{cell(cktype.Some(0)), cell([]map[string]any{}), cell(true), cell(uint64(5))},
			{{State: CellNull}, {}, cell("literal {orm_param1:String}"), {}},
		},
	}
	q, err := compiler.CompileInsertValues(input)
	q = requireQuery(t, q, err)
	if q.Statement != "INSERT INTO `app`.`target` (`n`, `events.at`, `events.msg`, `payload`, `variant`) FORMAT Values" || q.Mode != ModeInsert || len(q.Params) != 0 {
		t.Fatal(q)
	}
	requireSQL(t, q.Body, "(DEFAULT, [12345, -123], ['a', 'b'], 9007199254740993, 'abc\\'\\\\')",
		"(NULL, DEFAULT, DEFAULT, NULL, NULL)", "(0, [], [], true, 5)", "(NULL, DEFAULT, DEFAULT, 'literal {orm_param1:String}', DEFAULT)")
	for _, key := range []string{"input_format_values_interpret_expressions", "input_format_values_deduce_templates_of_expressions"} {
		if q.ForcedSettings[key] != 0 {
			t.Fatal(q.ForcedSettings)
		}
		_, err := NewCompiler(CompilerConfig{CallerSettings: []Setting{{Key: key, Value: 1}}}).CompileInsertValues(input)
		requireError(t, err, "conflicts")
	}
}

func TestInsertValuesOtherLiterals(t *testing.T) {
	t.Parallel()
	target := TableDef{Name: "t", Columns: []ColumnDef{
		{Name: "at", Type: chtype.MustParse("DateTime64(3)")},
		{Name: "tup", Type: chtype.MustParse("Tuple(DateTime, Nullable(Int64))")},
		{Name: "doc", Type: chtype.MustParse("JSON")},
		{Name: "d", Type: chtype.MustParse("Dynamic")},
	}}
	var d cktype.Dynamic
	if err := json.Unmarshal([]byte(`{"type":"Int64","value":3}`), &d); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		at   any
		want string
	}{
		{int32(12), "'12'"},
		{uint64(12), "'12'"},
		{"2024-01-02 00:00:00", "'2024-01-02 00:00:00'"},
		{cktype.MustParseDateTime64("1970-01-01T00:00:12.345Z", 3), "12345"},
	} {
		q, err := compiler.CompileInsertValues(&InsertValuesPlan{Table: &target, Rows: [][]InsertCell{{
			cell(tc.at), cell([]any{time.Unix(25, 0), nil}), cell(map[string]int{"x": 1}), cell(d),
		}}})
		q = requireQuery(t, q, err)
		requireSQL(t, q.Statement, "(`at`, `tup`, `doc`, `d`) FORMAT Values")
		requireSQL(t, q.Body, "("+tc.want+", (25, NULL), '{\"x\":1}', 3)")
	}
	q, err := compiler.CompileInsertValues(&InsertValuesPlan{TableName: "t", Rows: [][]InsertCell{{cell(1), {State: CellNull}}}})
	if requireQuery(t, q, err).Body != "(1, NULL)" {
		t.Fatal(q)
	}
}

func TestInsertValuesFailures(t *testing.T) {
	t.Parallel()
	table := insertTable()
	for _, test := range []struct {
		columns []string
		row     []InsertCell
		err     string
	}{
		{[]string{"missing"}, []InsertCell{cell(1)}, "unknown insert column"},
		{[]string{"generated"}, []InsertCell{cell(1)}, "generated column"},
		{[]string{"logical", "n"}, []InsertCell{cell(1), cell(1)}, "duplicate insert"},
		{[]string{"n"}, nil, "has 0 cells"},
		{[]string{"n"}, []InsertCell{{State: 99}}, "invalid insert cell state"},
		{[]string{"n"}, []InsertCell{cell(one)}, "require data values"},
		{[]string{"n"}, []InsertCell{cell(cktype.Some((*int)(nil)))}, "non-nil value"},
		{[]string{"entries"}, []InsertCell{{State: CellNull}}, "does not accept NULL"},
		{[]string{"entries"}, []InsertCell{cell(1)}, "slice of records"},
		{[]string{"entries"}, []InsertCell{cell([]int{1})}, "string-keyed record"},
		{[]string{"entries"}, []InsertCell{cell([]map[string]any{{"msg": "m"}})}, "missing field"},
		{[]string{"entries"}, []InsertCell{cell([]map[string]any{{"at": 1, "when": 1, "msg": "m"}})}, "duplicate logical"},
		{[]string{"entries"}, []InsertCell{cell([]any{cktype.Some((*int)(nil))})}, "non-nil value"},
		{[]string{"entries"}, []InsertCell{cell([]map[string]any{{"msg": "m", "at": cktype.None[int]()}})}, "invalid nested"},
		{[]string{"payload"}, []InsertCell{cell(struct{}{})}, "cannot infer"},
		{[]string{"temp"}, []InsertCell{{State: CellNull}}, "does not accept NULL"},
		{[]string{"entries"}, []InsertCell{cell([]map[string]any{{"msg": "m", "at": time.Unix(1<<42, 0)}})}, "range"},
	} {
		_, err := compiler.CompileInsertValues(&InsertValuesPlan{Table: &table, Columns: test.columns, Rows: [][]InsertCell{test.row}})
		requireError(t, err, test.err)
	}
	v, err := cktype.NewVariant("Int64", 1)
	if err != nil {
		t.Fatal(err)
	}
	_, err = compiler.CompileInsertValues(&InsertValuesPlan{Table: &table, Columns: []string{"variant"}, Rows: [][]InsertCell{{cell(v)}}})
	requireError(t, err, "is not a member")
	table.Columns[1].RequiredOnInsert = true
	_, err = compiler.CompileInsertValues(&InsertValuesPlan{Table: &table, Columns: []string{"n"}, Rows: [][]InsertCell{{cell(1)}}})
	requireError(t, err, "missing required")
	_, err = compiler.CompileInsertValues(&InsertValuesPlan{Table: &table, Columns: []string{"entries"}, Rows: [][]InsertCell{{{}}}})
	requireError(t, err, "required on insert")
	_, err = compiler.CompileInsertValues(nil)
	requireError(t, err, "one row")
	_, err = compiler.CompileInsertValues(&InsertValuesPlan{Table: &TableDef{Name: "only", Columns: []ColumnDef{{Name: "v", Role: ColumnAlias}}}, Rows: [][]InsertCell{{cell(1)}}})
	requireError(t, err, "writable columns")
	_, err = compiler.CompileInsertValues(&InsertValuesPlan{Table: &TableDef{Name: "t", Alias: "a"}, Columns: []string{"n"}, Rows: [][]InsertCell{{cell(1)}}})
	requireError(t, err, "cannot be aliased")
	_, err = compiler.CompileInsertValues(&InsertValuesPlan{Table: &table, TableName: "other", Rows: [][]InsertCell{{cell(1)}}})
	requireError(t, err, "conflicts with table")
}

func TestJSONEachRowShapeAndTicks(t *testing.T) {
	t.Parallel()
	table := insertTable()
	table.Columns = append(table.Columns,
		ColumnDef{Name: "map_at", Type: chtype.MustParse("Map(String, DateTime)")},
		ColumnDef{Name: "tuple_at", Type: chtype.MustParse("Tuple(DateTime64(6), DateTime)")},
	)
	instant := time.Unix(12, 345678999).UTC()
	p := &InsertJSONEachRowPlan{Table: &table, Rows: []map[string]any{
		{"entries": []map[string]any{{"when": instant, "msg": "a"}}, "logical": cktype.None[int](), "synthetic": "keep",
			"map_at": map[string]time.Time{"x": instant}, "tuple_at": []any{instant, 12}},
		{"events.at": []time.Time{time.Unix(-1, 876543211)}, "events.msg": []string{"b"}, "n": cktype.Null[int]()},
	}}
	q, err := compiler.CompileInsertJSONEachRow(p)
	q = requireQuery(t, q, err)
	if q.Statement != "INSERT INTO `app`.`target` FORMAT JSONEachRow" || q.Mode != ModeInsert || len(q.DefaultSettings) != 0 {
		t.Fatal(q)
	}
	want := "{\"events.at\":[12345],\"events.msg\":[\"a\"],\"map_at\":{\"x\":12},\"synthetic\":\"keep\",\"tuple_at\":[12345678,12]}\n" +
		"{\"events.at\":[-123],\"events.msg\":[\"b\"],\"n\":null}\n"
	if q.Body != want {
		t.Fatalf("body %q, want %q", q.Body, want)
	}
	q, err = NewCompiler(CompilerConfig{CallerSettings: []Setting{{Key: "date_time_input_format", Value: "basic"}}}).CompileInsertJSONEachRow(
		&InsertJSONEachRowPlan{TableName: "t", Rows: []map[string]any{{"at": instant, "omit": cktype.None[int]()}}})
	q = requireQuery(t, q, err)
	if q.DefaultSettings["date_time_input_format"] != "best_effort" || len(q.ForcedSettings) != 0 || !strings.Contains(q.Body, "1970-01-01T00:00:12") || strings.Contains(q.Body, "omit") {
		t.Fatal(q)
	}
}

func TestJSONEachRowFailures(t *testing.T) {
	t.Parallel()
	table := insertTable()
	table.Columns = append(table.Columns,
		ColumnDef{Name: "tup", Type: chtype.MustParse("Tuple(String)")},
		ColumnDef{Name: "invalid", Key: "n", Type: intType},
	)
	_, err := compiler.CompileInsertJSONEachRow(&InsertJSONEachRowPlan{Table: &table, Rows: []map[string]any{{"n": 1}}})
	requireError(t, err, "ambiguous")
	table.Columns = table.Columns[:len(table.Columns)-1]
	for _, test := range []struct {
		row map[string]any
		err string
	}{
		{nil, "non-nil record"},
		{map[string]any{"n": 1, "logical": cktype.None[int]()}, "duplicate logical"},
		{map[string]any{"entries": []map[string]any{}, "events.at": []time.Time{}}, "duplicate JSONEachRow"},
		{map[string]any{"generated": 1}, "generated column"},
		{map[string]any{"entries": nil}, "slice of records"},
		{map[string]any{"temp": nil}, "does not accept NULL"},
		{map[string]any{"tup": []string{"a", "b"}}, "invalid JSONEachRow Tuple"},
		{map[string]any{"tup": []any{cktype.None[string]()}}, "cannot omit"},
		{map[string]any{"unknown": func() {}}, "marshal"},
	} {
		_, err := compiler.CompileInsertJSONEachRow(&InsertJSONEachRowPlan{Table: &table, Rows: []map[string]any{test.row}})
		requireError(t, err, test.err)
	}
	_, err = compiler.CompileInsertJSONEachRow(nil)
	requireError(t, err, "one row")
}

func TestInsertSelectNestedAndMapping(t *testing.T) {
	t.Parallel()
	table := insertTable()
	typ := chtype.MustParse("Nested(when DateTime64(3), msg String)")
	p := outerPlan(JoinLeft)
	p.Projections = []Projection{
		{Key: "event_data", Alias: "projected", Expr: ColumnRef{Type: typ, SourceID: 1, Name: "nested_source"}},
		{Key: "adjustment", Alias: "adjusted", Expr: Param{Value: 1}},
	}
	plan := &InsertFromSelectPlan{Table: &table, Select: p, TargetMap: map[string]string{"event_data": "entries", "adjustment": "logical"}}
	q, err := compiler.CompileInsertFromSelect(plan)
	q = requireQuery(t, q, err)
	requireSQL(t, q.Statement, "INSERT INTO `app`.`target` (`events.at`, `events.msg`, `n`)",
		"SELECT `__ck_inner`.`projected`.`when`, `__ck_inner`.`projected`.`msg`, `__ck_inner`.`adjusted` FROM (",
		"`base`.`nested_source` AS `projected`", "{orm_param1:Int64} AS `adjusted`", ") AS `__ck_inner`")
	if q.ForcedSettings["join_use_nulls"] != 1 || !reflect.DeepEqual(q.Params, map[string]any{"orm_param1": 1}) || q.Body != "" {
		t.Fatal(q)
	}

	bad := *p
	bad.Projections = append([]Projection(nil), p.Projections...)
	plan.Select = &bad
	for _, test := range []struct {
		expr ExprNode
		err  string
	}{
		{FuncCall{Name: "tuple"}, "direct Nested reference"},
		{ColumnRef{Name: "src", Type: typ, Computed: true}, "direct Nested reference"},
		{ColumnRef{Name: "src", Type: chtype.MustParse("Nested(msg String)")}, "missing field"},
	} {
		bad.Projections[0].Expr = test.expr
		_, err := compiler.CompileInsertFromSelect(plan)
		requireError(t, err, test.err)
	}
	bad.Projections[0] = p.Projections[0]
	plan.TargetColumns = []string{"n"}
	_, err = compiler.CompileInsertFromSelect(plan)
	requireError(t, err, "projection count")
	plan.TargetColumns = []string{"n", "n"}
	_, err = compiler.CompileInsertFromSelect(plan)
	requireError(t, err, "conflicting")
	plan.TargetColumns = nil
	plan.TargetMap["unknown"] = "logical"
	_, err = compiler.CompileInsertFromSelect(plan)
	requireError(t, err, "unknown projection")
	_, err = compiler.CompileInsertFromSelect(nil)
	requireError(t, err, "requires a SELECT")
	_, err = compiler.CompileInsertFromSelect(&InsertFromSelectPlan{Table: &table, Select: &SelectPlan{From: p.From}})
	requireError(t, err, "requires known projections")
	table.Columns[1].RequiredOnInsert = true
	_, err = compiler.CompileInsertFromSelect(&InsertFromSelectPlan{Table: &table, Select: selectOf(one), TargetColumns: []string{"logical"}})
	requireError(t, err, "missing required column")
}

func TestCompileInsertDispatch(t *testing.T) {
	t.Parallel()
	values := InsertValuesPlan{TableName: "t", Rows: [][]InsertCell{{cell(1)}}}
	jsonRows := InsertJSONEachRowPlan{TableName: "t", Rows: []map[string]any{{"x": 1}}}
	selectRows := InsertFromSelectPlan{TableName: "t", Select: selectOf(one)}
	for _, p := range []InsertPlan{values, &values, jsonRows, &jsonRows, selectRows, &selectRows} {
		q, err := compiler.CompileInsert(p)
		if requireQuery(t, q, err).Mode != ModeInsert {
			t.Fatal(q)
		}
	}
	_, err := compiler.CompileInsert(nil)
	requireError(t, err, "invalid insert plan")
}

func TestInsertValuesIntervalAndGeometry(t *testing.T) {
	t.Parallel()
	tbl := TableDef{
		Name: "vals",
		Columns: []ColumnDef{
			{Name: "iv", Type: chtype.MustParse("IntervalDay")},
			{Name: "g", Type: chtype.MustParse("Geometry")},
		},
	}
	pt, err := cktype.NewGeometry(cktype.Point{1.5, 2.5})
	if err != nil {
		t.Fatal(err)
	}
	line, err := cktype.NewGeometry(cktype.LineString{{0, 0}, {2, 2}})
	if err != nil {
		t.Fatal(err)
	}
	q, err := compiler.CompileInsertValues(&InsertValuesPlan{
		Table: &tbl,
		Rows: [][]InsertCell{
			{cell(cktype.MustNewInterval(3, cktype.Day)), cell(pt)},
			{cell(cktype.MustNewInterval(7, cktype.Day)), cell(line)},
			{cell(cktype.MustNewInterval(1, cktype.Day)), cell(cktype.NullGeometry())},
		},
	})
	q = requireQuery(t, q, err)
	wantBody := "(3, (1.5,2.5)), (7, [(0,0),(2,2)]), (1, NULL)"
	if q.Body != wantBody {
		t.Fatalf("Body = %q, want %q", q.Body, wantBody)
	}
	if q.ForcedSettings["input_format_values_interpret_expressions"] != 0 {
		t.Fatalf("expected interpret_expressions=0, got %v", q.ForcedSettings)
	}

	// Untyped VALUES still emit plain literals compatible with interpret_expressions=0.
	qUntyped, err := compiler.CompileInsertValues(&InsertValuesPlan{
		TableName: "vals",
		Rows:      [][]InsertCell{{cell(cktype.MustNewInterval(9, cktype.Hour)), cell(pt)}, {cell(cktype.MustNewInterval(1, cktype.Hour)), cell(cktype.NullGeometry())}},
	})
	qUntyped = requireQuery(t, qUntyped, err)
	if qUntyped.Body != "(9, (1.5,2.5)), (1, NULL)" {
		t.Fatalf("untyped Body = %q", qUntyped.Body)
	}

	// Unit mismatch on typed Interval column must still fail.
	_, err = compiler.CompileInsertValues(&InsertValuesPlan{
		Table: &tbl,
		Rows:  [][]InsertCell{{cell(cktype.MustNewInterval(3, cktype.Hour)), cell(pt)}},
	})
	requireError(t, err, "IntervalDay")
}
