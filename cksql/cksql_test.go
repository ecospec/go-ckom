package cksql

import (
	"bytes"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func compile(t *testing.T, expr ckom.AnyExpr, want string) ckom.CompiledQuery {
	t.Helper()
	out, err := ckom.Select(expr).ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	if out.Statement != "SELECT "+want {
		t.Fatalf("SQL = %q, want %q", out.Statement, "SELECT "+want)
	}
	return out
}

func wantValidation(t *testing.T, expr ckom.AnyExpr, message string) {
	t.Helper()
	_, err := ckom.Select(expr).ToSQL()
	e, _ := ckom.AsClickHouseError(err)
	if !ckom.IsClickHouseError(err) || e.Kind != ckom.ErrorKindClientValidation || e.ExecutionState != ckom.ExecutionStateNotSent ||
		!strings.Contains(err.Error(), message) {
		t.Fatalf("expected not-sent validation error containing %q, got %v", message, err)
	}
}

func TestFragmentsAndDecimal(t *testing.T) {
	value := cktype.MustParseDecimal("12.34")
	frag := Join(", ", Raw("1"), Identifier("select"), QualifiedIdentifier("db", "tbl", "col"),
		Param(ckom.UInt8(), 7), Decimal(value, 10, 2))
	expr := Expr(frag, ckom.String())
	if info, ok := ckom.ExprTypeInfo(expr); !ok || info.Kind() != "String" {
		t.Fatalf("type = %v, %v", info, ok)
	}
	out := compile(t, expr, "1, `select`, `db`.`tbl`.`col`, {orm_param1:UInt8}, {orm_param2:Decimal(10, 2)}")
	if out.Params["orm_param1"] != uint8(7) || !out.Params["orm_param2"].(cktype.Decimal).Equal(value) ||
		out.ParamTypes["orm_param2"].Scale() != 2 || !maps.Equal(out.HTTPParams, map[string]string{"orm_param1": "7", "orm_param2": "12.34"}) {
		t.Fatalf("unexpected parameters %+v", out)
	}
	for _, tc := range []struct {
		frag ckom.Fragment
		want string
	}{
		{Decimal(value, 0, 0), "invalid Decimal"},
		{Decimal(value, 77, 2), "invalid Decimal"},
		{Decimal(value, 1, 2), "invalid Decimal"},
		{Decimal(value, 2, 2), ""},
		{Identifier("bad.name"), "identifier"},
		{QualifiedIdentifier(), "at least one"},
		{Join(" OR ", Raw("1"), Raw("2")), "separator"},
		{Param(ckom.DataType[int]{}, 1), "missing ClickHouse type"},
	} {
		wantValidation(t, tc.frag, tc.want)
	}
}

func TestBuildValuesAndSubqueries(t *testing.T) {
	inner := ckom.Select(ckom.Param(ckom.UInt16(), 56))
	outer := Build("(", ckom.LiteralAny(1), " + ", 42, " + ", inner, " + ", ckom.AsSubquery(inner, "s"), " + ", Param(ckom.Int8(), -1), ")")
	out := compile(t, outer, "(1 + {orm_param1:Int64} + (SELECT {orm_param2:UInt16}) + (SELECT {orm_param3:UInt16}) + {orm_param4:Int8})")
	if !maps.Equal(out.HTTPParams, map[string]string{"orm_param1": "42", "orm_param2": "56", "orm_param3": "56", "orm_param4": "-1"}) {
		t.Fatalf("HTTPParams = %v", out.HTTPParams)
	}

	now := time.Date(2024, 9, 8, 7, 6, 5, 0, time.UTC)
	values := Build(true, ", ", []byte{0, 0xff}, ", ", now, ", ", []uint8{2, 3}, ", ", map[string]int{"x": 4})
	out, err := ckom.Select(values).ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Params) != 5 || out.ParamTypes["orm_param1"].Kind() != "Bool" ||
		out.ParamTypes["orm_param2"].Kind() != "String" || out.ParamTypes["orm_param3"].Kind() != "DateTime64" ||
		out.ParamTypes["orm_param5"].Kind() != "Map" {
		t.Fatalf("unexpected inference %+v", out)
	}
	if got := out.Params["orm_param2"]; got != string([]byte{0, 0xff}) {
		if b, ok := got.([]byte); !ok || !bytes.Equal(b, []byte{0, 0xff}) {
			t.Fatalf("binary value = %#v", got)
		}
	}
}

func TestBuildRelations(t *testing.T) {
	table := ckom.NewTableIn("db", "events", ckom.ReplacingMergeTree{})
	alias := table.As("e")
	view := ckom.NewMaterializedViewIn("db", "daily", ckom.MaterializedViewOptions{Select: ckom.Select(ckom.LiteralAny(1))})
	function := ckom.NewTableFn("numbers", ckom.LiteralAny(4)).As("n")
	for _, tc := range []struct {
		value any
		want  string
	}{
		{table, "`db`.`events`"},
		{&table, "`db`.`events`"},
		{alias, "`db`.`events` AS `e`"},
		{table.As("events"), "`db`.`events`"},
		{ckom.FinalSource(alias), "`db`.`events` AS `e`"},
		{ckom.FinalSource(ckom.FinalSource(table)), "`db`.`events`"},
		{view, "`db`.`daily`"},
		{&view, "`db`.`daily`"},
		{ckom.TableRef{Name: "solo"}, "`solo`"},
		{&ckom.TableRef{Database: "db", Name: "t"}, "`db`.`t`"},
		{function, "numbers(4) AS `n`"},
		{&function, "numbers(4) AS `n`"},
	} {
		compile(t, Build("* FROM ", tc.value), "* FROM "+tc.want)
		compile(t, Format("* FROM ?", tc.value), "* FROM "+tc.want)
	}
}

func TestBuildAndFormatWithNativeJoinAndCTE(t *testing.T) {
	left := ckom.NewTableBuilderIn("db", "left_table", ckom.Memory{})
	id := ckom.AddColumn(left, ckom.Column("id", ckom.UInt64()))
	base := left.Build()
	right := ckom.NewTableBuilder("right_table", ckom.Memory{})
	rightID := ckom.AddColumn(right, ckom.Column("id", ckom.UInt64()))
	aliased := right.Build().As("r")
	rightID = ckom.ColFrom(aliased, rightID)
	seed := ckom.NewCTE("seed", ckom.Select(ckom.As(ckom.Param(ckom.UInt64(), 6), "n")))
	cteQuery := ckom.FromCTE(seed).Select(ckom.DerivedColByName(seed, "n", ckom.UInt64()))
	pred := Bool(Format("? = ?", id, rightID))
	out, err := ckom.From(base).InnerJoin(aliased, pred).
		Select(Expr(Build(id, " + ", cteQuery), ckom.UInt64())).
		Where(Bool(Format("? > ?", id, uint64(5)))).ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	want := "SELECT `left_table`.`id` + (WITH `seed` AS (SELECT {orm_param1:UInt64} AS `n`) SELECT `seed`.`n` FROM `seed`) FROM `db`.`left_table` INNER JOIN `right_table` AS `r` ON `left_table`.`id` = `r`.`id` WHERE `left_table`.`id` > {orm_param2:UInt64}"
	if out.Statement != want || out.Metadata.JoinCount != 1 ||
		!maps.Equal(out.HTTPParams, map[string]string{"orm_param1": "6", "orm_param2": "5"}) {
		t.Fatalf("unexpected join query %+v", out)
	}
}

func TestTableFunctionSourceRequiresExpectedSelect(t *testing.T) {
	for _, sql := range []string{"SELECT 1", "SELECT 1 FROM "} {
		wantValidation(t, tableFunctionSource(sql), "could not render table function source")
	}
}

type unsupportedTable struct{ ckom.AnyTable }

func TestBuildValidation(t *testing.T) {
	query := ckom.Select(ckom.LiteralAny(1))
	for _, tc := range []struct {
		value any
		want  string
	}{
		{nil, "nil cannot infer"},
		{ckom.Fragment{}, "missing expression"},
		{ckom.Column("x", ckom.Int64()).Ephemeral(), "DDL-only"},
		{(*ckom.TableRef)(nil), "nil *TableRef"},
		{(*ckom.Table[ckom.Memory])(nil), "nil table or view"},
		{(*ckom.AliasedTable[ckom.Memory])(nil), "nil table or view"},
		{(*ckom.ModifiedTable[ckom.MergeTree])(nil), "nil table"},
		{(*ckom.MaterializedView)(nil), "nil table or view"},
		{unsupportedTable{}, "unsupported table reference"},
		{ckom.ModifiedTable[ckom.MergeTree]{}, "nil cannot infer"},
		{ckom.TableRef{Name: "bad;SELECT"}, "identifier"},
		{ckom.NewTable("events", ckom.Memory{}).As("bad name"), "identifier"},
		{ckom.NewCTE("q", query), "Query.With or FromCTE"},
		{(*ckom.Query[ckom.Engine])(nil), "missing SELECT"},
		{(*ckom.TableFunction)(nil), "nil table function"},
		{ckom.TableFunction{}, "invalid table function"},
		{ckom.NewTableFn("bad-name"), "invalid table function"},
		{ckom.NewTableFn("numbers", ckom.ParamAny(4)), "parameterized table functions"},
		{struct{}{}, "cannot infer"},
	} {
		wantValidation(t, Build(tc.value), tc.want)
		wantValidation(t, Format("?", tc.value), tc.want)
	}
	wantValidation(t, Build(), "at least one part")
}

func TestFormatLexicalBoundaries(t *testing.T) {
	// All question marks in quotes, comments and heredocs survive verbatim.
	prefix := "'?\\'?''?', \"?\\\"?\"\"?\", `?\\`?``?`, /* ? /* ?? */ ? */ " +
		"$$?$$, $1_tag$?'/*??$1_tag$$tag$??$tag$, token$part$, $token, -- ?\r\n # ??\n "
	out := compile(t, Format(prefix+"?, ??, ???, ???? # ?", "a' OR 1=1 --\\x", Identifier("x")),
		prefix+"{orm_param1:String}, ?, ?`x`, ?? # ?")
	if out.Params["orm_param1"] != "a' OR 1=1 --\\x" || out.HTTPParams["orm_param1"] != "a' OR 1=1 --\\\\x" {
		t.Fatalf("unexpected bound parameter %+v", out)
	}
	compile(t, Format("?,? + ?", Raw("1"), QualifiedIdentifier("x", "y"), ckom.LiteralAny(2)), "1,`x`.`y` + 2")
	compile(t, Format("1 -- ?"), "1 -- ?")
	compile(t, Format("$$?$$ + ?/* ok */", 1), "$$?$$ + {orm_param1:Int64}/* ok */")

	for _, tc := range []struct {
		tmpl string
		args []any
		want string
	}{
		{"?, ?", []any{1}, "without an argument"},
		{"??", []any{1}, "used 0 of 1"},
		{"?", []any{1, 2}, "used 1 of 2"},
		{"'\\", nil, "unterminated"},
		{"\"?", nil, "unterminated"},
		{"`?", nil, "unterminated"},
		{"1 /*? /* */", nil, "unterminated block comment"},
		{"$x$?$X$", nil, "unterminated heredoc"},
		{"$$?$$$x$?", nil, "unterminated heredoc"},
		{"?", []any{Raw("1;SELECT 2")}, "multiple statements"},
		{"1, {orm_param1:Int64}, ?", []any{7}, "colliding"},
		{"", nil, "empty SQL fragment"},
	} {
		wantValidation(t, Format(tc.tmpl, tc.args...), tc.want)
	}
}

func TestFormatDigitHeredocsAndLineComments(t *testing.T) {
	for _, prefix := range []string{
		`1$q$' $q$, `, `1.5$q$' $q$, `, `12abc$q$' $q$, `,
		"1, -- comment\r ?\n # comment\r ?\n ",
	} {
		compile(t, Format(prefix+"?", Raw("7")), prefix+"7")
	}
}

func TestValidateSingleStatement(t *testing.T) {
	got, err := ValidateSingleStatement(" SELECT ';', $$;$$ /*;*/; -- stays ")
	if err != nil || got != "SELECT ';', $$;$$ /*;*/ -- stays" {
		t.Fatalf("got %q, %v", got, err)
	}
	for _, sql := range []string{"SELECT 1; SELECT 2", "# comment only", "SELECT /*", "SELECT $x$"} {
		if _, err := ValidateSingleStatement(sql); err == nil {
			t.Errorf("expected validation error for %q", sql)
		}
	}
}

func TestClauseAndFragmentHelpers(t *testing.T) {
	sub := ckom.Select(ckom.LiteralAny(1))
	expr := Join(" ",
		Keyword("select"),
		List(Alias(Literal(42), "n"), Alias(Subquery(sub), "s")),
		Clause("where", Paren(Identifier("x"), Raw(">"), Param(ckom.UInt8(), 3))),
		Keyword("with ties"),
		Clause("format", Keyword("protobuf")),
	)
	out := compile(t, Expr(expr, ckom.Int64()),
		"SELECT 42 AS `n`, (SELECT 1) AS `s` WHERE (`x` > {orm_param1:UInt8}) WITH TIES FORMAT Protobuf")
	if out.Params["orm_param1"] != uint8(3) {
		t.Fatalf("Params = %v", out.Params)
	}
	if info, ok := ckom.ExprTypeInfo(Expr(Keyword("select"), ckom.String())); !ok || info.Kind() != "String" {
		t.Fatalf("type = %v, %v", info, ok)
	}
	for _, tc := range []struct {
		frag ckom.Fragment
		want string
	}{
		{Keyword("not_a_keyword"), "unknown ClickHouse keyword"},
		{Clause("SELECT 1; DROP TABLE t", Raw("1")), "unknown ClickHouse keyword"},
		{Clause("WHERE", ckom.Fragment{}), "missing expression"},
		{Paren(), "Paren requires at least one fragment"},
		{List(), "List requires at least one fragment"},
		{Alias(Raw("1"), "bad.alias"), "identifier"},
		{Literal(nil), "non-null value"},
	} {
		wantValidation(t, tc.frag, tc.want)
	}
}

func TestSQLBindsArgumentsOfConstantTemplate(t *testing.T) {
	t.Parallel()
	hostile := "x' OR 1=1 --"
	q := compile(t, Expr(SQL("? = ?", Identifier("site"), hostile), ckom.Bool()), "`site` = {orm_param1:String}")
	if q.Params["orm_param1"] != hostile {
		t.Fatalf("unexpected parameters %v", q.Params)
	}
	wantValidation(t, Expr(SQL("? = ?", hostile), ckom.Bool()), "without an argument")
}
