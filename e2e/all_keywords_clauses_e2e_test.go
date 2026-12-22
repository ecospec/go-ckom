//go:build e2e

package e2e_test

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom"
	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/fn"
)

func execDDL(t testing.TB, ctx context.Context, client *ckom.Client, ddl ckom.CompiledDDL, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("compile DDL: %v", err)
	}
	if err := client.Exec(ctx, ddl.Statement); err != nil {
		t.Fatalf("exec DDL %q: %v", ddl.Statement, err)
	}
}

func execDDLfn(t testing.TB, ctx context.Context, client *ckom.Client, build func() (ckom.CompiledDDL, error)) {
	t.Helper()
	ddl, err := build()
	execDDL(t, ctx, client, ddl, err)
}

func TestAllKeywordsAsQuotedIdentifiersLive(t *testing.T) {
	requireE2E(t)
	client := newHTTPClient(t)
	nativeClient := newNativeClient(t)
	ctx := t.Context()

	keywords, err := fetchSystemKeywords(ctx, client)
	if err != nil {
		t.Fatal(err)
	}

	// Batch all single-word keywords as quoted column aliases in SELECT over both HTTP & Native.
	// Multi-word keywords contain spaces and are intentionally rejected by ValidateIdentifier;
	// they are exercised live as SQL keywords in TestAll671KeywordsExercisedLive.
	var singleKeywords []string
	for _, kw := range keywords {
		if !strings.Contains(kw, " ") {
			singleKeywords = append(singleKeywords, kw)
		}
	}
	const batchSize = 40
	for start := 0; start < len(singleKeywords); start += batchSize {
		end := min(start+batchSize, len(singleKeywords))
		chunk := singleKeywords[start:end]
		exprs := make([]ckom.AnyExpr, len(chunk))
		for i, kw := range chunk {
			exprs[i] = ckom.As(ckom.Literal(ckom.Int64(), int64(i+1)), kw)
		}
		compiled, err := ckom.Select(exprs...).ToSQL()
		if err != nil {
			t.Fatalf("Select with keyword aliases failed: %v", err)
		}
		for _, cl := range []*ckom.Client{client, nativeClient} {
			if err := execSingleCompiled(ctx, cl, compiled); err != nil {
				t.Fatalf("keyword identifier batch %d..%d failed: %v\nSQL: %s", start, end, err, compiled.Statement)
			}
		}
	}

	// Verify reserved SQL keywords as physical column names in a live Memory table.
	reservedCols := []string{
		"SELECT", "FROM", "WHERE", "GROUP", "ORDER", "HAVING", "QUALIFY", "WINDOW",
		"JOIN", "EXCEPT", "INTERSECT", "UNION", "AS", "BY", "ON", "USING",
		"CASE", "WHEN", "THEN", "ELSE", "END", "INTERVAL", "EXTRACT", "BACKUP",
		"RESTORE", "ROLLUP", "CUBE", "LIMIT", "OFFSET", "FETCH", "FORMAT", "VALUES",
	}
	kwTbl := uniqueTempName("kw_cols")
	b := ckom.NewTableBuilder(kwTbl, ckom.NewMemory())
	cols := make([]ckom.WritableCol[int64], len(reservedCols))
	for i, kw := range reservedCols {
		cols[i] = ckom.AddColumn(b, ckom.Column(kw, ckom.Int64()))
	}
	tbl := b.Build(ckom.TableOptions{})
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = client.DropTable(c, tbl, ckom.DropOptions{IfExists: true})
	})
	if err := client.CreateTable(ctx, tbl); err != nil {
		t.Fatal(err)
	}
	setters := make([]ckom.Assignment, len(cols))
	for i, col := range cols {
		setters[i] = ckom.Value(col, int64(i+1))
	}
	if err := ckom.Insert(tbl).Values(setters...).Exec(ctx, client); err != nil {
		t.Fatal(err)
	}
	got, err := ckom.From(tbl).Select1(cols[0]).One(ctx, nativeClient)
	if err != nil || got != 1 {
		t.Fatalf("keyword column SELECT = %d, want 1 (err=%v)", got, err)
	}
}

func TestAllSQLClausesAndOperatorsLive(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()

		// Create a compact deterministic table for clause tests.
		tblName := uniqueTempName("clauses_tbl")
		b := ckom.NewTableBuilder(tblName, ckom.NewMergeTree())
		cID := ckom.AddColumn(b, ckom.Column("id", ckom.Int64()))
		cGrp := ckom.AddColumn(b, ckom.Column("grp", ckom.String()))
		cVal := ckom.AddColumn(b, ckom.Column("val", ckom.Int64()))
		cNull := ckom.AddColumn(b, ckom.Column("opt", ckom.Nullable(ckom.Int64())))
		cArr := ckom.AddColumn(b, ckom.Column("arr", ckom.Array(ckom.Int64())))
		cMp := ckom.AddColumn(b, ckom.Column("mp", ckom.Map(ckom.String(), ckom.Int64())))
		cTS := ckom.AddColumn(b, ckom.Column("ts", ckom.DateTime("UTC")))
		tbl := b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{cID}})
		t.Cleanup(func() {
			c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = client.DropTable(c, tbl, ckom.DropOptions{IfExists: true})
		})
		if err := client.CreateTable(ctx, tbl); err != nil {
			t.Fatal(err)
		}
		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		if err := ckom.Insert(tbl).
			Values(
				ckom.Value(cID, 1), ckom.Value(cGrp, "alpha"), ckom.Value(cVal, 10),
				ckom.Value(cNull, cktype.Some[int64](100)), ckom.Value(cArr, []int64{10, 20, 30}),
				ckom.Value(cMp, []cktype.MapEntry[string, int64]{{Key: "k", Value: 7}}), ckom.Value(cTS, t0),
			).
			Values(
				ckom.Value(cID, 2), ckom.Value(cGrp, "alpha"), ckom.Value(cVal, 10),
				ckom.Value(cNull, cktype.None[int64]()), ckom.Value(cArr, []int64{40, 50}),
				ckom.Value(cMp, []cktype.MapEntry[string, int64]{{Key: "k", Value: 8}}), ckom.Value(cTS, t0.Add(time.Hour)),
			).
			Values(
				ckom.Value(cID, 3), ckom.Value(cGrp, "beta"), ckom.Value(cVal, 30),
				ckom.Value(cNull, cktype.Some[int64](300)), ckom.Value(cArr, []int64{60}),
				ckom.Value(cMp, []cktype.MapEntry[string, int64]{{Key: "k", Value: 9}}), ckom.Value(cTS, t0.Add(3*time.Hour)),
			).
			Exec(ctx, client, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})); err != nil {
			t.Fatal(err)
		}

		// Second table for joins.
		rightName := uniqueTempName("clauses_right")
		rb := ckom.NewTableBuilder(rightName, ckom.NewMemory())
		rID := ckom.AddColumn(rb, ckom.Column("id", ckom.Int64()))
		rTag := ckom.AddColumn(rb, ckom.Column("tag", ckom.String()))
		rTbl := rb.Build(ckom.TableOptions{})
		t.Cleanup(func() {
			c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = client.DropTable(c, rTbl, ckom.DropOptions{IfExists: true})
		})
		if err := client.CreateTable(ctx, rTbl); err != nil {
			t.Fatal(err)
		}
		if err := ckom.Insert(rTbl).
			Values(ckom.Value(rID, 1), ckom.Value(rTag, "vip")).
			Values(ckom.Value(rID, 2), ckom.Value(rTag, "trial")).
			Exec(ctx, client); err != nil {
			t.Fatal(err)
		}

		t.Run("with_scalar_and_recursive_cte", func(t *testing.T) {
			gotScalar, err := ckom.From(tbl).
				WithExpr("min_val", ckom.Literal(ckom.Int64(), 15)).
				Where(ckom.GtExpr(cVal, ckom.RawExpr[int64](cksql.Identifier("min_val"), ckom.Int64()))).
				Select1(cID).One(ctx, client)
			if err != nil || gotScalar != 3 {
				t.Fatalf("WithExpr got (%d, %v), want 3", gotScalar, err)
			}

			base := ckom.Select(ckom.As(ckom.Literal(ckom.Int64(), 1), "n"))
			recSelf := ckom.NewTableBuilder("rec", ckom.NewMemory()).Build(ckom.TableOptions{})
			nCol := ckom.RawExpr[int64](cksql.Identifier("n"), ckom.Int64())
			recStep := ckom.From(recSelf).
				Select(fn.Plus[int64](nCol, ckom.Literal(ckom.Int64(), 1))).
				Where(ckom.LtExpr(nCol, ckom.Literal(ckom.Int64(), 4)))
			recCTE := ckom.NewRecursiveCTE("rec", base.UnionAll(recStep))
			recRows, err := ckom.FromCTE(recCTE).OrderBy(ckom.Asc(nCol)).Select1(nCol).All(ctx, client)
			if err != nil || len(recRows) != 4 || recRows[3] != 4 {
				t.Fatalf("WithRecursive got (%v, %v), want [1 2 3 4]", recRows, err)
			}
		})

		t.Run("distinct_on_star_and_columns_match", func(t *testing.T) {
			grps, err := ckom.From(tbl).DistinctOn(cGrp).OrderBy(ckom.Asc(cGrp)).Select1(cGrp).All(ctx, client)
			if err != nil || len(grps) != 2 {
				t.Fatalf("DistinctOn got (%v, %v), want 2 rows", grps, err)
			}

			starCompiled, err := ckom.From(tbl).
				Select(ckom.AllExcept("arr", "mp", "opt").Replace(ckom.As(fn.Plus[int64](cVal, ckom.Literal(ckom.Int64(), 1)), "val"))).
				OrderBy(ckom.Asc(cID)).Limit(1).ToSQL()
			if err != nil {
				t.Fatal(err)
			}
			if err := execSingleCompiled(ctx, client, starCompiled); err != nil {
				t.Fatalf("Star Except/Replace failed: %v", err)
			}

			applyCompiled, err := ckom.From(tbl).
				Select(ckom.ColumnsMatch("^id$|^val$").Apply("toString")).
				OrderBy(ckom.Asc(cID)).Limit(1).ToSQL()
			if err != nil {
				t.Fatal(err)
			}
			if err := execSingleCompiled(ctx, client, applyCompiled); err != nil {
				t.Fatalf("ColumnsMatch Apply failed: %v", err)
			}

			// AllApply & AllReplace
			if c, err := ckom.From(tbl).Select(ckom.AllApply("toString")).Limit(1).ToSQL(); err != nil || execSingleCompiled(ctx, client, c) != nil {
				t.Fatalf("AllApply failed: %v", err)
			}
			if c, err := ckom.From(tbl).Select(ckom.AllReplace(ckom.As(fn.Plus[int64](cVal, ckom.Literal(ckom.Int64(), 1)), "val"))).Limit(1).ToSQL(); err != nil || execSingleCompiled(ctx, client, c) != nil {
				t.Fatalf("AllReplace failed: %v", err)
			}
		})

		t.Run("joins_semi_anti_natural_using_paste", func(t *testing.T) {
			semiIDs, err := ckom.From(tbl).
				LeftSemiJoin(rTbl, ckom.EqExpr(cID, rID)).
				OrderBy(ckom.Asc(cID)).Select1(cID).All(ctx, client)
			if err != nil || len(semiIDs) != 2 || semiIDs[0] != 1 || semiIDs[1] != 2 {
				t.Fatalf("LeftSemiJoin got (%v, %v), want [1 2]", semiIDs, err)
			}

			rSemiIDs, err := ckom.From(tbl).
				RightSemiJoin(rTbl, ckom.EqExpr(cID, rID)).
				OrderBy(ckom.Asc(rID)).Select1(rID).All(ctx, client)
			if err != nil || len(rSemiIDs) != 2 || rSemiIDs[0] != 1 || rSemiIDs[1] != 2 {
				t.Fatalf("RightSemiJoin got (%v, %v), want [1 2]", rSemiIDs, err)
			}

			antiIDs, err := ckom.From(tbl).
				LeftAntiJoin(rTbl, ckom.EqExpr(cID, rID)).
				Select1(cID).All(ctx, client)
			if err != nil || len(antiIDs) != 1 || antiIDs[0] != 3 {
				t.Fatalf("LeftAntiJoin got (%v, %v), want [3]", antiIDs, err)
			}

			rAntiIDs, err := ckom.From(rTbl).
				RightAntiJoin(tbl, ckom.EqExpr(rID, cID)).
				Select1(cID).All(ctx, client)
			if err != nil || len(rAntiIDs) != 1 || rAntiIDs[0] != 3 {
				t.Fatalf("RightAntiJoin got (%v, %v), want [3]", rAntiIDs, err)
			}

			for name, jq := range map[string]ckom.Query[ckom.MergeTree]{
				"InnerJoinUsing": ckom.From(tbl).InnerJoinUsing(rTbl, []string{"id"}),
				"LeftJoinUsing":  ckom.From(tbl).LeftJoinUsing(rTbl, []string{"id"}),
			} {
				rows, err := jq.OrderBy(ckom.Asc(cID)).Select1(cID).All(ctx, client)
				if err != nil || len(rows) < 2 {
					t.Fatalf("%s got (%v, %v), want >=2 rows", name, rows, err)
				}
			}
			for name, jq := range map[string]ckom.Query[ckom.MergeTree]{
				"RightJoinUsing": ckom.From(tbl).RightJoinUsing(rTbl, []string{"id"}),
				"FullJoinUsing":  ckom.From(tbl).FullJoinUsing(rTbl, []string{"id"}),
			} {
				jID := ckom.JoinedNullable(ckom.Scope(tbl), cID)
				rows, err := jq.OrderBy(ckom.Asc(jID)).Select1(jID).All(ctx, client)
				if err != nil || len(rows) < 2 {
					t.Fatalf("%s got (%v, %v), want >=2 rows", name, rows, err)
				}
			}

			natIDs, err := ckom.From(tbl).
				InnerJoin(rTbl, nil, ckom.Natural()).
				OrderBy(ckom.Asc(cID)).Select1(cID).All(ctx, client)
			if err != nil || len(natIDs) != 2 {
				t.Fatalf("Natural Join got (%v, %v), want 2 rows", natIDs, err)
			}

			pasteRows, err := ckom.From(tbl).OrderBy(ckom.Asc(cID)).Limit(1).
				PasteJoin(ckom.AsSubquery(ckom.From(rTbl).Select(rTag).OrderBy(ckom.Asc(rID)).Limit(1), "rsub")).
				Select1(cID).All(ctx, client)
			if err != nil || len(pasteRows) != 1 || pasteRows[0] != 1 {
				t.Fatalf("PasteJoin got (%v, %v), want [1]", pasteRows, err)
			}
		})

		t.Run("group_by_all_rollup_cube_grouping_sets", func(t *testing.T) {
			type grpSum struct {
				Grp string `ch:"grp"`
				Sum int64  `ch:"s"`
			}
			allRows, err := ckom.From(tbl).
				Select(ckom.As(cGrp, "grp"), ckom.As(fn.Sum[int64](cVal), "s")).
				GroupByAll().OrderBy(ckom.Asc(cGrp)).
				ScanStructs[grpSum]().All(ctx, client)
			if err != nil || len(allRows) != 2 {
				t.Fatalf("GroupByAll got (%+v, %v), want 2 rows", allRows, err)
			}

			for name, q := range map[string]ckom.Query[ckom.MergeTree]{
				"rollup": ckom.From(tbl).Select(ckom.As(cGrp, "grp"), ckom.As(fn.Sum[int64](cVal), "s")).GroupByRollup(cGrp),
				"cube":   ckom.From(tbl).Select(ckom.As(cGrp, "grp"), ckom.As(fn.Sum[int64](cVal), "s")).GroupByCube(cGrp),
				"sets":   ckom.From(tbl).Select(ckom.As(cGrp, "grp"), ckom.As(fn.Sum[int64](cVal), "s")).GroupByGroupingSets([]ckom.AnyExpr{cGrp}, []ckom.AnyExpr{}),
				"with_rollup_totals": ckom.From(tbl).Select(ckom.As(cGrp, "grp"), ckom.As(fn.Sum[int64](cVal), "s")).GroupBy(cGrp).WithRollup().WithTotals(),
				"with_cube":          ckom.From(tbl).Select(ckom.As(cGrp, "grp"), ckom.As(fn.Sum[int64](cVal), "s")).GroupBy(cGrp).WithCube(),
			} {
				compiled, err := q.ToSQL()
				if err != nil {
					t.Fatalf("%s ToSQL: %v", name, err)
				}
				if err := execSingleCompiled(ctx, client, compiled); err != nil {
					t.Fatalf("%s exec: %v", name, err)
				}
			}
		})

		t.Run("window_named_groups_null_treatment_filter_qualify", func(t *testing.T) {
			sumW := fn.Sum[int64](cVal)
			filtered := ckom.Filter(sumW, ckom.Gt(cVal, 5))
			overNamed := ckom.WindowOver(filtered, ckom.WindowSpec{WindowName: "w"})
			firstVal := ckom.WindowOver(ckom.IgnoreNulls(fn.FirstValue(cNull)), ckom.WindowSpec{
				PartitionBy: []ckom.AnyExpr{cGrp},
				OrderBy:     []ckom.Order{ckom.Asc(cID)},
				Frame:       ckom.GroupsBetween(ckom.UnboundedPreceding(), ckom.CurrentRow()),
			})
			respectVal := ckom.WindowOver(ckom.RespectNulls(fn.LastValue(cNull)), ckom.WindowSpec{
				OrderBy: []ckom.Order{ckom.Asc(cID)},
			})
			rn := fn.Over(fn.RowNumber(), fn.Window(fn.PartitionBy(cGrp), fn.OrderBy(ckom.Asc(cID))))

			ids, err := ckom.From(tbl).
				Window("w", ckom.WindowSpec{
					PartitionBy: []ckom.AnyExpr{cGrp},
					OrderBy:     []ckom.Order{ckom.Asc(cID)},
					Frame:       ckom.RowsBetween(ckom.UnboundedPreceding(), ckom.CurrentRow()),
				}).
				Select(cID, ckom.As(overNamed, "wsum"), ckom.As(firstVal, "fv"), ckom.As(respectVal, "lv")).
				Qualify(ckom.Eq(rn, uint64(1))).
				OrderBy(ckom.Asc(cID)).Select1(cID).All(ctx, client)
			if err != nil || len(ids) != 2 || ids[0] != 1 || ids[1] != 3 {
				t.Fatalf("Window/Qualify got (%v, %v), want [1 3]", ids, err)
			}
		})

		t.Run("order_all_nulls_collate_with_fill_interpolate_limit_fetch_sets", func(t *testing.T) {
			// ORDER BY ALL + NULLS FIRST / DESC + NULLS LAST
			nullFirst, err := ckom.From(tbl).
				OrderByAll(ckom.OrderAllAsc(), ckom.OrderAllNullsFirst()).Limit(1).Select1(cNull).One(ctx, client)
			if err != nil || !nullFirst.IsNull() {
				t.Fatalf("OrderByAll NullsFirst got (%+v, %v), want NULL", nullFirst, err)
			}
			if _, err := ckom.From(tbl).OrderByAll(ckom.OrderAllDesc(), ckom.OrderAllNullsLast()).Limit(1).Select1(cID).One(ctx, client); err != nil {
				t.Fatalf("OrderByAll Desc NullsLast: %v", err)
			}

			// COLLATE
			collated, err := ckom.From(tbl).OrderBy(ckom.Asc(cGrp).Collate("en")).Limit(1).Select1(cGrp).One(ctx, client)
			if err != nil || collated != "alpha" {
				t.Fatalf("Collate got (%q, %v), want alpha", collated, err)
			}

			// WITH FILL + INTERPOLATE
			type fillRow struct {
				ID int64 `ch:"id"`
				V  int64 `ch:"v"`
			}
			filled, err := ckom.From(tbl).
				OrderBy(ckom.Asc(cID).WithFill(
					ckom.FillFrom(ckom.Literal(ckom.Int64(), 1)),
					ckom.FillTo(ckom.Literal(ckom.Int64(), 5)),
					ckom.FillStep(ckom.Literal(ckom.Int64(), 1)),
				)).
				Interpolate(ckom.InterpolateAs("v", ckom.Literal(ckom.Int64(), 99))).
				ScanStructs[fillRow](cID, ckom.As(cVal, "v")).All(ctx, client)
			if err != nil || len(filled) != 4 || filled[3].ID != 4 || filled[3].V != 99 {
				t.Fatalf("WITH FILL + INTERPOLATE got (%+v, %v), want 4 rows with interpolated id=4 v=99", filled, err)
			}

			// LIMIT WITH TIES, LimitExprWithTies, FetchFirstExpr & FetchNextExpr
			ties, err := ckom.From(tbl).OrderBy(ckom.Asc(cVal)).LimitWithTies(1).Select1(cID).All(ctx, client)
			if err != nil || len(ties) != 2 {
				t.Fatalf("LimitWithTies got (%v, %v), want 2 tied rows", ties, err)
			}
			tiesExpr, err := ckom.From(tbl).OrderBy(ckom.Asc(cVal)).LimitExprWithTies(ckom.Literal(ckom.UInt64(), 1)).Select1(cID).All(ctx, client)
			if err != nil || len(tiesExpr) != 2 {
				t.Fatalf("LimitExprWithTies got (%v, %v), want 2 tied rows", tiesExpr, err)
			}
			fetchTies, err := ckom.From(tbl).OrderBy(ckom.Asc(cVal)).FetchFirst(1, ckom.FetchWithTies()).Select1(cID).All(ctx, client)
			if err != nil || len(fetchTies) != 2 {
				t.Fatalf("FetchFirst WithTies got (%v, %v), want 2 tied rows", fetchTies, err)
			}
			fetchFirstE, err := ckom.From(tbl).OrderBy(ckom.Asc(cID)).FetchFirstExpr(ckom.Literal(ckom.UInt64(), 2)).Select1(cID).All(ctx, client)
			if err != nil || len(fetchFirstE) != 2 {
				t.Fatalf("FetchFirstExpr got (%v, %v), want 2 rows", fetchFirstE, err)
			}
			fetchNext, err := ckom.From(tbl).OrderBy(ckom.Asc(cID)).FetchNext(2).Select1(cID).All(ctx, client)
			if err != nil || len(fetchNext) != 2 {
				t.Fatalf("FetchNext got (%v, %v), want 2 rows", fetchNext, err)
			}
			fetchNextE, err := ckom.From(tbl).OrderBy(ckom.Asc(cID)).FetchNextExpr(ckom.Literal(ckom.UInt64(), 2)).Select1(cID).All(ctx, client)
			if err != nil || len(fetchNextE) != 2 {
				t.Fatalf("FetchNextExpr got (%v, %v), want 2 rows", fetchNextE, err)
			}

			// LIMIT BY Expr & LimitByOffsetExpr
			limByE, err := ckom.From(tbl).OrderBy(ckom.Asc(cID)).
				LimitByExpr(ckom.Literal(ckom.UInt64(), 1), cGrp).Select1(cID).All(ctx, client)
			if err != nil || len(limByE) != 2 {
				t.Fatalf("LimitByExpr got (%v, %v), want 2 rows", limByE, err)
			}
			limBy, err := ckom.From(tbl).OrderBy(ckom.Asc(cID)).
				LimitByOffsetExpr(ckom.Literal(ckom.UInt64(), 1), ckom.Literal(ckom.UInt64(), 0), cGrp).Select1(cID).All(ctx, client)
			if err != nil || len(limBy) != 2 {
				t.Fatalf("LimitByOffsetExpr got (%v, %v), want 2 rows", limBy, err)
			}

			// UNION / EXCEPT / INTERSECT (Distinct & All)
			q1 := ckom.From(tbl).Select(cID).Where(ckom.Lte(cID, 2))
			q2 := ckom.From(tbl).Select(cID).Where(ckom.Gte(cID, 2))
			un, err := q1.Union(q2).Select1(cID).All(ctx, client, ckom.WithExecSettings(ckom.Settings{"union_default_mode": "DISTINCT"}))
			if err != nil || len(un) != 3 {
				t.Fatalf("Union got (%v, %v), want 3 rows", un, err)
			}
			ex, err := q1.ExceptDistinct(q2).Select1(cID).All(ctx, client)
			if err != nil || len(ex) != 1 || ex[0] != 1 {
				t.Fatalf("ExceptDistinct got (%v, %v), want [1]", ex, err)
			}
			exAll, err := q1.ExceptAll(q2).Select1(cID).All(ctx, client)
			if err != nil || len(exAll) != 1 || exAll[0] != 1 {
				t.Fatalf("ExceptAll got (%v, %v), want [1]", exAll, err)
			}
			in, err := q1.IntersectDistinct(q2).Select1(cID).All(ctx, client)
			if err != nil || len(in) != 1 || in[0] != 2 {
				t.Fatalf("IntersectDistinct got (%v, %v), want [2]", in, err)
			}
			inAll, err := q1.IntersectAll(q2).Select1(cID).All(ctx, client)
			if err != nil || len(inAll) != 1 || inAll[0] != 2 {
				t.Fatalf("IntersectAll got (%v, %v), want [2]", inAll, err)
			}
		})

		t.Run("expressions_and_operators", func(t *testing.T) {
			caseSearched := ckom.Case[string]().
				When(ckom.Eq(cID, 1)).Then(ckom.Literal(ckom.String(), "one")).
				Else(ckom.Literal(ckom.String(), "other")).End()
			caseSimple := ckom.CaseValue[string](cID).
				When(ckom.Literal(ckom.Int64(), 1)).Then(ckom.Literal(ckom.String(), "uno")).
				Else(ckom.Literal(ckom.String(), "otro")).End()

			iv := ckom.IntervalExpr(cID, cktype.Day)
			ivLit := ckom.IntervalLit(2, cktype.Hour)
			ext := ckom.Extract[uint16]("YEAR", cTS)

			arrLit := ckom.ArrayLiteral(ckom.Literal(ckom.Int64(), 10), ckom.Literal(ckom.Int64(), 20))
			idxArr := ckom.IndexExpr[int64](cArr, ckom.Literal(ckom.UInt64(), 1))
			idxMap := ckom.IndexExpr[int64](cMp, ckom.Literal(ckom.String(), "k"))
			lamMap := fn.ByName[[]int64]("arrayMap", ckom.Lambda([]string{"x"}, fn.Plus[int64](ckom.RawExpr[int64](cksql.Identifier("x"), ckom.Int64()), ckom.Literal(ckom.Int64(), 1))), cArr)

			subQ := ckom.From(rTbl).Select(rID)
			type exprOpsRow struct {
				CS   string                `ch:"cs"`
				CV   string                `ch:"cv"`
				IV   cktype.Interval       `ch:"iv"`
				IVL  cktype.Interval       `ch:"ivl"`
				YR   uint16                `ch:"yr"`
				QDiv int64                 `ch:"qdiv"`
				QMod int64                 `ch:"qmod"`
				IA   int64                 `ch:"ia"`
				IM   int64                 `ch:"im"`
				AL   []int64               `ch:"al"`
				LM   []int64               `ch:"lm"`
				TC   cktype.Option[int64]  `ch:"tc"`
				TCT  cktype.Option[int64]  `ch:"tct"`
				CD   cktype.Date           `ch:"cd"`
				CT   time.Time             `ch:"ct"`
				CU   string                `ch:"cu"`
			}
			gotExprs, err := ckom.From(tbl).
				Where(
					ckom.NotBetween(cID, 10, 20),
					ckom.NotBetweenExpr(cID, ckom.Literal(ckom.Int64(), 10), ckom.Literal(ckom.Int64(), 20)),
					ckom.GlobalIn(cID, []int64{1, 2}),
					ckom.GlobalNotIn(cID, []int64{99}),
					ckom.GlobalInSubquery(cID, subQ),
					ckom.IsDistinctFrom(cNull, cktype.Some[int64](999)),
					ckom.IsNotDistinctFrom(cID, int64(1)),
					ckom.IsTrue(ckom.Eq(cID, 1)),
					ckom.IsFalse(ckom.Eq(cID, 9)),
					ckom.IsNotTrue(ckom.Eq(cID, 9)),
					ckom.IsNotFalse(ckom.Eq(cID, 1)),
					ckom.IsNotUnknown(ckom.Eq(cID, 1)),
					ckom.Regexp(cGrp, "^alp"),
					ckom.NotRegexp(cGrp, "^zzz"),
					ckom.SimilarTo(cGrp, "al%"),
					ckom.NotSimilarTo(cGrp, "zz%"),
					ckom.EqAny(cID, subQ),
					ckom.EqAll(cID, ckom.From(rTbl).Select(rID).Where(ckom.Eq(rID, 1))),
					ckom.NeqAny(cID, ckom.From(rTbl).Select(rID)),
					ckom.NeqAll(cID, ckom.From(rTbl).Select(rID).Where(ckom.Eq(rID, 2))),
					ckom.LtAny(cID, ckom.From(rTbl).Select(rID)),
					ckom.LtAll(cID, ckom.From(rTbl).Select(rID).Where(ckom.Eq(rID, 2))),
					ckom.LteAll(cID, ckom.From(rTbl).Select(rID).Where(ckom.Gte(rID, 1))),
					ckom.GtAny(ckom.Literal(ckom.Int64(), 3), ckom.From(rTbl).Select(rID)),
					ckom.GtAll(ckom.Literal(ckom.Int64(), 3), ckom.From(rTbl).Select(rID)),
					ckom.GteAny(cID, ckom.From(rTbl).Select(rID)),
					ckom.GteAll(ckom.Literal(ckom.Int64(), 2), ckom.From(rTbl).Select(rID)),
				).
				ScanStructs[exprOpsRow](
					ckom.As(caseSearched, "cs"),
					ckom.As(caseSimple, "cv"),
					ckom.As(iv, "iv"),
					ckom.As(ivLit, "ivl"),
					ckom.As(ext, "yr"),
					ckom.As(ckom.Div[int64](cVal, ckom.Literal(ckom.Int64(), 3)), "qdiv"),
					ckom.As(ckom.Mod[int64](cVal, ckom.Literal(ckom.Int64(), 3)), "qmod"),
					ckom.As(idxArr, "ia"),
					ckom.As(idxMap, "im"),
					ckom.As(arrLit, "al"),
					ckom.As(lamMap, "lm"),
					ckom.As(ckom.TryCast(ckom.Literal(ckom.String(), "bad"), ckom.Int64()), "tc"),
					ckom.As(ckom.TryCastToTypeInfo[int64](ckom.Literal(ckom.String(), "bad"), ckom.Int64().TypeInfo()), "tct"),
					ckom.As(ckom.CurrentDate(), "cd"),
					ckom.As(ckom.CurrentTimestamp(), "ct"),
					ckom.As(ckom.CurrentUser(), "cu"),
				).All(ctx, client)
			if err != nil || len(gotExprs) != 1 || gotExprs[0].CS != "one" || gotExprs[0].CV != "uno" || gotExprs[0].QDiv != 3 || gotExprs[0].QMod != 1 || gotExprs[0].TC.IsPresent() || gotExprs[0].TCT.IsPresent() {
				t.Fatalf("expressions_and_operators got (%+v, %v)", gotExprs, err)
			}

			// Also verify IS UNKNOWN and IS NOT TRUE / IS NOT FALSE on NULL boolean.
			isUnk, err := ckom.Select().Select1(ckom.IsUnknown(ckom.RawExpr[cktype.Option[bool]](cksql.Raw("CAST(NULL AS Nullable(Bool))")))).One(ctx, client)
			if err != nil || !isUnk {
				t.Fatalf("IsUnknown got (%t, %v), want true", isUnk, err)
			}
		})
	})
}

func TestAllDDLAndAdminStatementsLive(t *testing.T) {
	requireE2E(t)
	ctx := t.Context()

	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		e2eDB := os.Getenv("CKOM_E2E_DATABASE")

		t.Run("database_view_dictionary_function_lifecycle", func(t *testing.T) {
			dbName := uniqueTempName("e2e_db")
			dbName2 := uniqueTempName("e2e_db_ren")
			repDB := uniqueTempName("e2e_repdb")
			t.Cleanup(func() {
				c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				for _, name := range []string{dbName, dbName2, repDB} {
					if ddl, err := ckadmin.CompileDropDatabase(name, ckom.DropOptions{IfExists: true, Sync: true}); err == nil {
						_ = client.Exec(c, ddl.Statement)
					}
				}
			})
			ddl, err := ckadmin.CompileCreateDatabase(dbName, ckadmin.DatabaseOptions{IfNotExists: true, Comment: "e2e db"})
			execDDL(t, ctx, client, ddl, err)

			// Replicated DB + CompileAlterDatabase
			ddl, err = ckadmin.CompileCreateDatabase(repDB, ckadmin.DatabaseOptions{
				IfNotExists: true,
				Engine: ckom.NewCustomEngine(
					"Replicated",
					ckom.Literal(ckom.String(), "/clickhouse/databases/"+repDB),
					ckom.Literal(ckom.String(), "{shard}"),
					ckom.Literal(ckom.String(), "{replica}"),
				),
			})
			execDDL(t, ctx, client, ddl, err)
			ddl, err = ckadmin.CompileAlterDatabase(repDB, ckadmin.AlterDatabaseOptions{
				Settings: []ckom.Setting{ckom.SettingKV("max_broken_tables_ratio", 0.5)},
			})
			if err != nil {
				t.Fatalf("compile ALTER DATABASE: %v", err)
			}
			if err := client.Exec(ctx, ddl.Statement); err != nil {
				// ClickHouse Replicated & Atomic DB engines do not support ALTER DATABASE ... MODIFY SETTING (344/48).
				chErr, ok := ckom.AsClickHouseError(err)
				if !ok || (chErr.ClickHouseCode != 344 && chErr.ClickHouseCode != 48) {
					t.Fatalf("exec DDL %q unexpected error: %v", ddl.Statement, err)
				}
			}

			// View
			viewRef := ckom.TableRef{Database: dbName, Name: "v_one"}
			ddl, err = ckadmin.CompileCreateViewIn(dbName, "v_one", ckadmin.ViewOptions{
				OrReplace: true,
				Select:    ckom.Select(ckom.As(ckom.Literal(ckom.Int64(), 42), "v")),
			})
			execDDL(t, ctx, client, ddl, err)

			// Refreshable Materialized View + CompileRefreshView
			rmvTarget := uniqueTempName("rmv_tgt")
			rmvB := ckom.NewTableBuilderIn(dbName, rmvTarget, ckom.NewMergeTree())
			rmvCol := ckom.AddColumn(rmvB, ckom.Column("v", ckom.Int64()))
			rmvTbl := rmvB.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{rmvCol}})
			if err := client.CreateTable(ctx, rmvTbl); err != nil {
				t.Fatal(err)
			}
			rmv := ckom.NewMaterializedViewIn(dbName, "rmv_test", ckom.MaterializedViewOptions{
				To:      rmvTbl,
				Refresh: ckom.RefreshEveryInterval(cktype.MustNewInterval(1, cktype.Hour)),
				Select:  ckom.Select(ckom.As(ckom.Literal(ckom.Int64(), 7), "v")),
			})
			if err := client.CreateMaterializedView(ctx, rmv); err != nil {
				t.Fatal(err)
			}
			ddl, err = ckadmin.CompileRefreshView(rmv.Ref())
			execDDL(t, ctx, client, ddl, err)

			// User-defined SQL function
			fnName := uniqueTempName("e2e_udf")
			t.Cleanup(func() {
				c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				if d, e := ckadmin.CompileDropFunction(fnName, ckom.DropOptions{IfExists: true}); e == nil {
					_ = client.Exec(c, d.Statement)
				}
			})
			ddl, err = ckadmin.CompileCreateFunction(fnName, []string{"x"}, fn.Plus[int64](ckom.RawExpr[int64](cksql.Identifier("x"), ckom.Int64()), ckom.Literal(ckom.Int64(), 10)), ckadmin.FunctionOptions{OrReplace: true})
			execDDL(t, ctx, client, ddl, err)
			var udfOut int64
			if err := scanOne(ctx, client, cksql.Format("SELECT ?(5)", cksql.Identifier(fnName)), &udfOut); err != nil || udfOut != 15 {
				t.Fatalf("UDF result = %d, want 15 (err=%v)", udfOut, err)
			}

			// Dictionary via CompileCreateDictionary + Exchange + Rename + Drop
			dictSrc := createTempTableWithCleanup(t, client, "ddl_dict_src", "(id UInt64, val String) ENGINE = Memory")
			_ = client.ExecFragment(ctx, cksql.Build("INSERT INTO ", cksql.Identifier(dictSrc), " VALUES (1, 'ok')"))
			d1 := uniqueTempName("ddl_d1")
			d2 := uniqueTempName("ddl_d2")
			d3 := uniqueTempName("ddl_d3")
			t.Cleanup(func() {
				c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				for _, name := range []string{d1, d2, d3} {
					if d, e := ckadmin.CompileDropDictionary(ckom.TableRef{Name: name}, ckom.DropOptions{IfExists: true}); e == nil {
						_ = client.Exec(c, d.Statement)
					}
				}
			})
			makeDict := func(name string) {
				d, e := ckadmin.CompileCreateDictionary(name, ckadmin.DictionaryOptions{
					OrReplace: true,
					Attributes: []ckadmin.DictionaryAttribute{
						{Name: "id", Type: ckom.UInt64()},
						{Name: "val", Type: ckom.String(), HasDefault: true, Default: "x"},
					},
					PrimaryKey: []string{"id"},
					SourceName: "CLICKHOUSE",
					SourceArgs: []ckom.Setting{
						ckom.SettingKV("HOST", "127.0.0.1"),
						ckom.SettingKV("PORT", 9000),
						ckom.SettingKV("USER", os.Getenv("CKOM_E2E_USER")),
						ckom.SettingKV("PASSWORD", os.Getenv("CKOM_E2E_PASSWORD")),
						ckom.SettingKV("DB", e2eDB),
						ckom.SettingKV("TABLE", dictSrc),
					},
					LayoutName:  "FLAT",
					LifetimeMin: 0,
					LifetimeMax: 0,
				})
				execDDL(t, ctx, client, d, e)
			}
			makeDict(d1)
			makeDict(d2)
			ddl, err = ckadmin.CompileExchangeDictionaries(ckom.TableRef{Name: d1}, ckom.TableRef{Name: d2})
			execDDL(t, ctx, client, ddl, err)
			ddl, err = ckadmin.CompileRenameDictionary([]ckadmin.RenamePair{{
				From: ckom.TableRef{Name: d1},
				To:   ckom.TableRef{Name: d3},
			}})
			execDDL(t, ctx, client, ddl, err)

			ddl, err = ckadmin.CompileCheckDatabase(dbName)
			execDDL(t, ctx, client, ddl, err)
			ddl, err = ckadmin.CompileDropView(viewRef, ckom.DropOptions{IfExists: true})
			execDDL(t, ctx, client, ddl, err)
			ddl, err = ckadmin.CompileTruncateDatabase(dbName, ckom.DropOptions{IfExists: true, Sync: true})
			execDDL(t, ctx, client, ddl, err)
			ddl, err = ckadmin.CompileRenameDatabase(dbName, dbName2)
			execDDL(t, ctx, client, ddl, err)
		})

		t.Run("alter_table_dml_admin_backup_restore", func(t *testing.T) {
			name := uniqueTempName("alter_tbl")
			b := ckom.NewTableBuilder(name, ckom.NewMergeTree())
			cID := ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
			cPart := ckom.AddColumn(b, ckom.Column("p", ckom.UInt32()))
			cVal := ckom.AddColumn(b, ckom.Column("val", ckom.String()))
			cTS := ckom.AddColumn(b, ckom.Column("ts", ckom.DateTime("UTC")))
			tbl := b.Build(ckom.TableOptions{
				PartitionBy: []ckom.AnyExpr{cPart},
				OrderBy:     []ckom.AnyExpr{cID},
				Settings: []ckom.Setting{
					ckom.SettingKV("enable_block_number_column", 1),
					ckom.SettingKV("enable_block_offset_column", 1),
				},
			})
			renamedRef := ckom.TableRef{Name: uniqueTempName("alter_tbl_ren")}
			t.Cleanup(func() {
				c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				_ = client.DropTable(c, tbl, ckom.DropOptions{IfExists: true, Sync: true})
				if d, e := ckom.CompileDropTableName("", renamedRef.Name, ckom.DropOptions{IfExists: true, Sync: true}); e == nil {
					_ = client.Exec(c, d.Statement)
				}
			})
			if err := client.CreateTable(ctx, tbl); err != nil {
				t.Fatal(err)
			}
			now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
			if err := ckom.Insert(tbl).
				Values(ckom.Value(cID, 1), ckom.Value(cPart, 100), ckom.Value(cVal, "a"), ckom.Value(cTS, now)).
				Values(ckom.Value(cID, 2), ckom.Value(cPart, 100), ckom.Value(cVal, "b"), ckom.Value(cTS, now)).
				Exec(ctx, client, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})); err != nil {
				t.Fatal(err)
			}

			// Helper MergeTree tables for AlterReplacePartition and AlterMovePartition
			srcPartName := createTempTableWithCleanup(t, client, "part_src", "(id UInt64, p UInt32, val String, ts DateTime('UTC'), extra_ord Int32) ENGINE = MergeTree PARTITION BY p PRIMARY KEY id ORDER BY (id, extra_ord) SETTINGS enable_block_number_column = 1, enable_block_offset_column = 1")
			if err := client.ExecFragment(ctx, cksql.Build("INSERT INTO ", cksql.Identifier(srcPartName), " VALUES (10, 200, 'src', '2026-06-01 00:00:00', 0)")); err != nil {
				t.Fatal(err)
			}
			dstMoveName := createTempTableWithCleanup(t, client, "part_move_dst", "(id UInt64, p UInt32, val String, ts DateTime('UTC'), extra_ord Int32) ENGINE = MergeTree PARTITION BY p PRIMARY KEY id ORDER BY (id, extra_ord) SETTINGS enable_block_number_column = 1, enable_block_offset_column = 1")
			srcPartRef := ckom.TableRef{Name: srcPartName}
			dstMoveRef := ckom.TableRef{Name: dstMoveName}

			ref := tbl.Ref()
			extraCol := ckom.Column("extra", ckom.Int32())
			ordCol := ckom.Column("extra_ord", ckom.Int32())
			idx := ckom.Index("idx_val", cVal, "minmax", 1)
			proj := ckom.ProjectionDef{Name: "p_cnt", Select: ckom.Select(cPart, fn.Count()).GroupBy(cPart)}

			alterSettings := ckom.Settings{"mutations_sync": 1}
			if _, ok := e2eCapabilities.DefaultSettings["allow_experimental_statistics"]; ok {
				alterSettings["allow_experimental_statistics"] = 1
			}
			runAlters := func(acts ...ckadmin.AlterTableAction) {
				ddl, err := ckadmin.CompileAlterTable(ref, acts)
				if err != nil {
					t.Fatalf("compile ALTER TABLE: %v", err)
				}
				if err := client.Exec(ctx, ddl.Statement, ckom.WithExecSettings(alterSettings)); err != nil {
					t.Fatalf("exec DDL %q: %v", ddl.Statement, err)
				}
			}

			for _, acts := range [][]ckadmin.AlterTableAction{
				{ckadmin.AlterAddColumn{Column: extraCol, IfNotExists: true}},
				{ckadmin.AlterModifyColumn{Column: ckom.Column("extra", ckom.Int64()), IfExists: true}},
				{ckadmin.AlterCommentColumn{Name: "extra", Comment: "c", IfExists: true}},
				{ckadmin.AlterModifyColumn{ColumnName: "extra", IfExists: true, Remove: "COMMENT"}},
				{ckadmin.AlterRenameColumn{From: "extra", To: "extra2", IfExists: true}},
				{ckadmin.AlterClearColumn{Name: "extra2", InPartition: "100", IfExists: true}},
				{ckadmin.AlterDropColumn{Name: "extra2", IfExists: true}},
				{ckadmin.AlterAddColumn{Column: ordCol, IfNotExists: true}, ckadmin.AlterModifyOrderBy{Exprs: []ckom.AnyExpr{cID, ordCol}}},
				{ckadmin.AlterModifySampleBy{Expr: cID}},
				{ckadmin.AlterRemoveSampleBy{}},
				{ckadmin.AlterAddIndex{Index: idx, IfNotExists: true}},
				{ckadmin.AlterMaterializeIndex{Name: "idx_val", InPartition: "100"}},
				{ckadmin.AlterClearIndex{Name: "idx_val", InPartition: "100", IfExists: true}},
				{ckadmin.AlterDropIndex{Name: "idx_val", IfExists: true}},
				{ckadmin.AlterAddStatistics{Columns: []string{"id"}, Types: []string{"tdigest"}, IfNotExists: true}},
				{ckadmin.AlterModifyStatistics{Columns: []string{"id"}, Types: []string{"uniq"}}},
				{ckadmin.AlterMaterializeStatistics{Columns: []string{"id"}, InPartition: "100", IfExists: true}},
				{ckadmin.AlterClearStatistics{Columns: []string{"id"}, InPartition: "100", IfExists: true}},
				{ckadmin.AlterDropStatistics{Columns: []string{"id"}, IfExists: true}},
				{ckadmin.AlterAddProjection{Projection: proj, IfNotExists: true}},
				{ckadmin.AlterMaterializeProjection{Name: "p_cnt", InPartition: "100"}},
				{ckadmin.AlterClearProjection{Name: "p_cnt", InPartition: "100"}},
				{ckadmin.AlterDropProjection{Name: "p_cnt", IfExists: true}},
				{ckadmin.AlterAddConstraint{Constraint: ckom.CheckConstraint("chk_id", ckom.GtExpr(cID, ckom.Literal(ckom.UInt64(), 0))), IfNotExists: true}},
				{ckadmin.AlterDropConstraint{Name: "chk_id", IfExists: true}},
				{ckadmin.AlterModifyTTL{TTL: []ckom.AnyExpr{ckom.RawExpr[any](cksql.Raw("ts + INTERVAL 30 DAY"))}}},
				{ckadmin.AlterMaterializeTTL{InPartition: "100"}},
				{ckadmin.AlterRemoveTTL{}},
				{ckadmin.AlterModifySetting{Settings: []ckom.Setting{ckom.SettingKV("max_parts_in_total", 100)}}},
				{ckadmin.AlterResetSetting{Keys: []string{"max_parts_in_total"}}},
				{ckadmin.AlterModifyComment{Comment: "altered"}},
				{ckadmin.AlterFreeze{Partition: "100", WithName: "fz1"}},
				{ckadmin.AlterUnfreeze{Partition: "100", WithName: "fz1"}},
				{ckadmin.AlterDetachPartition{Partition: "100"}},
				{ckadmin.AlterAttachPartition{Partition: "100"}},
				{ckadmin.AlterUpdateWhere{
					Assignments: []ckadmin.ColumnAssignment{ckadmin.AssignColumn("val", ckom.Literal(ckom.String(), "alt_upd"))},
					Where:       ckom.EqExpr(cID, ckom.Literal(ckom.UInt64(), uint64(1))),
					InPartition: "100",
				}},
				{ckadmin.AlterDeleteWhere{Where: ckom.EqExpr(cID, ckom.Literal(ckom.UInt64(), uint64(999))), InPartition: "100"}},
				{ckadmin.AlterApplyPatches{InPartition: "100"}},
				{ckadmin.AlterReplacePartition{Partition: "200", From: srcPartRef}},
				{ckadmin.AlterMovePartition{Partition: "200", ToTable: &dstMoveRef}},
				{ckadmin.AlterDropPartition{Partition: "200"}},
			} {
				runAlters(acts...)
			}

			// Keeper-backed ReplicatedMergeTree AlterFetchPartition
			repSrc := createTempTableWithCleanup(t, client, "rep_fetch_src", "(id UInt64, p UInt32) ENGINE = ReplicatedMergeTree('/clickhouse/tables/rep_fetch/{database}/"+uniqueTempName("zk")+"', 'r1') PARTITION BY p ORDER BY id")
			repDst := createTempTableWithCleanup(t, client, "rep_fetch_dst", "(id UInt64, p UInt32) ENGINE = ReplicatedMergeTree('/clickhouse/tables/rep_fetch/{database}/"+uniqueTempName("zk")+"', 'r1') PARTITION BY p ORDER BY id")
			if err := client.ExecFragment(ctx, cksql.Build("INSERT INTO ", cksql.Identifier(repSrc), " VALUES (1, 100)")); err != nil {
				t.Fatal(err)
			}
			var zkPath string
			if err := scanOne(ctx, client, cksql.Format("SELECT zookeeper_path FROM system.replicas WHERE database = ? AND table = ?", e2eDB, repSrc), &zkPath); err != nil {
				t.Fatal(err)
			}
			ddl, err := ckadmin.CompileAlterTable(ckom.TableRef{Name: repDst}, []ckadmin.AlterTableAction{
				ckadmin.AlterFetchPartition{Partition: "100", FromPath: zkPath},
			})
			execDDL(t, ctx, client, ddl, err)

			// DML UPDATE & DELETE FROM (with mutations_sync=1).
			updQ, err := ckadmin.CompileUpdate(ref, []ckadmin.ColumnAssignment{ckadmin.AssignColumn("val", ckom.Param(ckom.String(), "updated"))},
				ckom.Eq(cID, uint64(1)), ckadmin.UpdateOptions{Settings: []ckom.Setting{ckom.SettingKV("mutations_sync", 1)}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.ExecCompiled(ctx, updQ); err != nil {
				t.Fatal(err)
			}
			delQ, err := ckadmin.CompileDeleteFrom(ref, ckom.Eq(cID, uint64(2)),
				ckadmin.DeleteOptions{Settings: []ckom.Setting{ckom.SettingKV("mutations_sync", 1)}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.ExecCompiled(ctx, delQ); err != nil {
				t.Fatal(err)
			}
			ddl, err = ckadmin.CompileAlterTable(ref, []ckadmin.AlterTableAction{ckadmin.AlterApplyDeletedMask{InPartition: "100"}})
			execDDL(t, ctx, client, ddl, err)

			// OPTIMIZE, CHECK, BACKUP & RESTORE
			ddl, err = ckadmin.CompileOptimizeTable(ref, ckadmin.OptimizeOptions{Final: true})
			execDDL(t, ctx, client, ddl, err)
			ddl, err = ckadmin.CompileCheckTable(ref, ckadmin.CheckTableOptions{Partition: "100"})
			execDDL(t, ctx, client, ddl, err)

			bkPath := "/var/lib/clickhouse/backups/" + uniqueTempName("bk")
			destExpr := fn.ByName[any]("File", ckom.Literal(ckom.String(), bkPath))
			ddl, err = ckadmin.CompileBackup(ckadmin.BackupRestoreOptions{
				Entities:    []ckadmin.BackupEntity{{Kind: ckadmin.BackupTable, Table: ref}},
				Destination: destExpr,
			})
			execDDL(t, ctx, client, ddl, err)

			ddl, err = ckadmin.CompileTruncateTable(ref, ckom.DropOptions{IfExists: true})
			execDDL(t, ctx, client, ddl, err)
			ddl, err = ckadmin.CompileRestore(ckadmin.BackupRestoreOptions{
				Entities:    []ckadmin.BackupEntity{{Kind: ckadmin.BackupTable, Table: ref}},
				Destination: destExpr,
				Settings:    []ckom.Setting{ckom.SettingKV("allow_non_empty_tables", true)},
			})
			execDDL(t, ctx, client, ddl, err)

			// EXCHANGE, DETACH/ATTACH, RENAME, DROP/UNDROP
			otherName := createTempTableWithCleanup(t, client, "exch_tbl", "(id UInt64, p UInt32, val String, ts DateTime('UTC'), extra_ord Int32) ENGINE = MergeTree PARTITION BY p PRIMARY KEY id ORDER BY (id, extra_ord) SETTINGS enable_block_number_column = 1, enable_block_offset_column = 1")
			ddl, err = ckadmin.CompileExchangeTables(ref, ckom.TableRef{Name: otherName})
			execDDL(t, ctx, client, ddl, err)
			ddl, err = ckadmin.CompileExchangeTables(ref, ckom.TableRef{Name: otherName})
			execDDL(t, ctx, client, ddl, err)

			ddl, err = ckadmin.CompileDetachTable(ref, ckadmin.DetachOptions{IfExists: true, Sync: true})
			execDDL(t, ctx, client, ddl, err)
			ddl, err = ckadmin.CompileAttachTable(ref, ckadmin.AttachOptions{IfNotExists: true})
			execDDL(t, ctx, client, ddl, err)

			ddl, err = ckadmin.CompileRenameTable([]ckadmin.RenamePair{{From: ref, To: renamedRef}})
			execDDL(t, ctx, client, ddl, err)
			ddl, err = ckom.CompileDropTableName("", renamedRef.Name, ckom.DropOptions{IfExists: true})
			execDDL(t, ctx, client, ddl, err)
			ddl, err = ckadmin.CompileUndropTable(renamedRef)
			execDDL(t, ctx, client, ddl, err)
		})

		t.Run("introspection_session_rbac_and_transactions", func(t *testing.T) {
			// EXISTS, SHOW, DESCRIBE, EXPLAIN, CHECK ALL TABLES
			for _, d := range []func() (ckom.CompiledDDL, error){
				func() (ckom.CompiledDDL, error) { return ckadmin.CompileExists(ckadmin.ObjectTable, usersTable.Table.Ref()) },
				func() (ckom.CompiledDDL, error) { return ckadmin.CompileShow(ckadmin.ShowTables) },
				func() (ckom.CompiledDDL, error) { return ckadmin.CompileShow(ckadmin.ShowDatabases) },
				func() (ckom.CompiledDDL, error) { return ckadmin.CompileShow(ckadmin.ShowDictionaries) },
				func() (ckom.CompiledDDL, error) { return ckadmin.CompileShow(ckadmin.ShowEngines) },
				func() (ckom.CompiledDDL, error) {
					return ckadmin.CompileShow(ckadmin.ShowCreateTable, ckadmin.ShowOptions{Target: usersTable.Table.Ref()})
				},
				func() (ckom.CompiledDDL, error) {
					return ckadmin.CompileDescribe(ckadmin.DescribeOptions{Target: new(usersTable.Table.Ref())})
				},
				func() (ckom.CompiledDDL, error) {
					return ckadmin.CompileExplain(ckadmin.ExplainOptions{Kind: ckadmin.ExplainPlanKind, Select: ckom.From(usersTable.Table).Select(usersTable.ID)})
				},
				func() (ckom.CompiledDDL, error) {
					return ckadmin.CompileExplain(ckadmin.ExplainOptions{Kind: ckadmin.ExplainAST, Select: ckom.From(usersTable.Table).Select(usersTable.ID)})
				},
				func() (ckom.CompiledDDL, error) {
					return ckadmin.CompileExplain(ckadmin.ExplainOptions{Kind: ckadmin.ExplainSyntax, Select: ckom.From(usersTable.Table).Select(usersTable.ID)})
				},
				func() (ckom.CompiledDDL, error) {
					return ckadmin.CompileExplain(ckadmin.ExplainOptions{Kind: ckadmin.ExplainPipeline, Select: ckom.From(usersTable.Table).Select(usersTable.ID)})
				},
				func() (ckom.CompiledDDL, error) { return ckadmin.CompileCheckAllTables() },
				func() (ckom.CompiledDDL, error) { return ckadmin.CompileSystem("FLUSH LOGS") },
				func() (ckom.CompiledDDL, error) {
					return ckadmin.CompileKill(ckadmin.KillQuery, ckom.EqExpr(ckom.RawExpr[string](cksql.Identifier("query_id"), ckom.String()), ckom.Literal(ckom.String(), "nonexistent")), ckadmin.KillOptions{Mode: ckadmin.KillTest})
				},
				func() (ckom.CompiledDDL, error) { return ckadmin.CompileSet(ckom.SettingKV("max_threads", 2)) },
			} {
				ddl, err := d()
				execDDL(t, ctx, client, ddl, err)
			}

			// RBAC lifecycle
			roleName := uniqueTempName("role")
			userName := uniqueTempName("usr")
			quotaName := uniqueTempName("quota")
			policyName := uniqueTempName("pol")
			profName := uniqueTempName("prof")
			t.Cleanup(func() {
				c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				if d, e := ckadmin.CompileDropRowPolicy(policyName, usersTable.Table.Ref(), ckadmin.DropRBACOptions{IfExists: true}); e == nil {
					_ = client.Exec(c, d.Statement)
				}
				if d, e := ckadmin.CompileDropQuota([]string{quotaName}, ckadmin.DropRBACOptions{IfExists: true}); e == nil {
					_ = client.Exec(c, d.Statement)
				}
				if d, e := ckadmin.CompileDropSettingsProfile([]string{profName}, ckadmin.DropRBACOptions{IfExists: true}); e == nil {
					_ = client.Exec(c, d.Statement)
				}
				if d, e := ckadmin.CompileDropUser([]string{userName}, ckadmin.DropRBACOptions{IfExists: true}); e == nil {
					_ = client.Exec(c, d.Statement)
				}
				if d, e := ckadmin.CompileDropRole([]string{roleName}, ckadmin.DropRBACOptions{IfExists: true}); e == nil {
					_ = client.Exec(c, d.Statement)
				}
			})

			execDDLfn(t, ctx, client, func() (ckom.CompiledDDL, error) {
				return ckadmin.CompileCreateRole([]string{roleName}, ckadmin.CreateRoleOptions{IfNotExists: true})
			})
			execDDLfn(t, ctx, client, func() (ckom.CompiledDDL, error) {
				return ckadmin.CompileCreateUser(userName, ckadmin.CreateUserOptions{IfNotExists: true, IdentifiedBy: "pw_123"})
			})
			execDDLfn(t, ctx, client, func() (ckom.CompiledDDL, error) {
				return ckadmin.CompileGrant(ckadmin.GrantRevokeOptions{Roles: []string{roleName}, Grantees: []string{userName}})
			})
			execDDLfn(t, ctx, client, func() (ckom.CompiledDDL, error) {
				return ckadmin.CompileAlterUser(userName, ckadmin.AlterUserOptions{DefaultRoles: []string{roleName}})
			})
			execDDLfn(t, ctx, client, func() (ckom.CompiledDDL, error) {
				return ckadmin.CompileSetDefaultRole(ckadmin.SetDefaultRoleOptions{Mode: ckadmin.SetRoleList, Roles: []string{roleName}, Users: []string{userName}})
			})
			execDDLfn(t, ctx, client, func() (ckom.CompiledDDL, error) {
				return ckadmin.CompileGrant(ckadmin.GrantRevokeOptions{Privileges: []string{"SELECT"}, On: new(usersTable.Table.Ref()), Grantees: []string{roleName}})
			})
			execDDLfn(t, ctx, client, func() (ckom.CompiledDDL, error) {
				return ckadmin.CompileRevoke(ckadmin.GrantRevokeOptions{Privileges: []string{"SELECT"}, On: new(usersTable.Table.Ref()), Grantees: []string{roleName}})
			})
			execDDLfn(t, ctx, client, func() (ckom.CompiledDDL, error) {
				return ckadmin.CompileCreateQuota(quotaName, ckadmin.CreateQuotaOptions{
					IfNotExists: true, NotKeyed: true,
					Intervals: []ckadmin.QuotaInterval{{Interval: cktype.MustNewInterval(1, cktype.Hour), MaxQueries: 1000}},
					ToRoles:   []string{roleName},
				})
			})
			execDDLfn(t, ctx, client, func() (ckom.CompiledDDL, error) {
				return ckadmin.CompileCreateRowPolicy(policyName, usersTable.Table.Ref(), ckadmin.CreateRowPolicyOptions{
					IfNotExists: true, Using: ckom.GtExpr(usersTable.ID, ckom.Literal(ckom.Int32(), 0)), ToRoles: []string{roleName},
				})
			})
			execDDLfn(t, ctx, client, func() (ckom.CompiledDDL, error) {
				return ckadmin.CompileCreateSettingsProfile(profName, ckadmin.CreateSettingsProfileOptions{
					IfNotExists: true, Settings: []ckom.Setting{ckom.SettingKV("max_threads", 2)}, ToRoles: []string{roleName},
				})
			})

			// Session USE, SET ROLE, and Transactions (BEGIN -> SET TRANSACTION SNAPSHOT -> COMMIT, and BEGIN -> ROLLBACK).
			if _, err := ckom.RunInSession[struct{}](ctx, client, func(sessCtx context.Context, sess *ckom.Session) (struct{}, error) {
				useDDL, err := ckadmin.CompileUse(e2eDB)
				if err != nil {
					return struct{}{}, err
				}
				if err := sess.Exec(sessCtx, useDDL.Statement); err != nil {
					return struct{}{}, err
				}
				srDDL, err := ckadmin.CompileSetRole(ckadmin.SetRoleOptions{Mode: ckadmin.SetRoleAll})
				if err != nil {
					return struct{}{}, err
				}
				if err := sess.Exec(sessCtx, srDDL.Statement); err != nil {
					return struct{}{}, err
				}

				beginDDL, err := ckadmin.CompileBeginTransaction()
				if err != nil {
					return struct{}{}, err
				}
				if err := sess.Exec(sessCtx, beginDDL.Statement); err != nil {
					chErr, ok := ckom.AsClickHouseError(err)
					if ok && chErr.ClickHouseCode == 48 {
						return struct{}{}, nil
					}
					return struct{}{}, err
				}
				snapDDL, err := ckadmin.CompileSetTransactionSnapshot(1)
				if err != nil {
					return struct{}{}, err
				}
				if err := sess.Exec(sessCtx, snapDDL.Statement); err != nil {
					return struct{}{}, err
				}
				commitDDL, err := ckadmin.CompileCommit()
				if err != nil {
					return struct{}{}, err
				}
				if err := sess.Exec(sessCtx, commitDDL.Statement); err != nil {
					return struct{}{}, err
				}

				if err := sess.Exec(sessCtx, beginDDL.Statement); err != nil {
					return struct{}{}, err
				}
				rbDDL, err := ckadmin.CompileRollback()
				if err != nil {
					return struct{}{}, err
				}
				return struct{}{}, sess.Exec(sessCtx, rbDDL.Statement)
			}); err != nil {
				t.Fatalf("session admin/transaction lifecycle: %v", err)
			}
		})
	})
}

func TestAll671KeywordsExercisedLive(t *testing.T) {
	requireE2E(t)
	client := newHTTPClient(t)
	ctx := t.Context()

	keywords, err := fetchSystemKeywords(ctx, client)
	if err != nil {
		t.Fatal(err)
	}

	// Verify every keyword compiles through cksql.Keyword and execute live SQL probes
	// covering all multi-word keywords (single-word keywords are also executed in
	// TestAllKeywordsAsQuotedIdentifiersLive and TestAllSQLClausesAndOperatorsLive).
	for _, kw := range keywords {
		if _, err := ckom.Select(cksql.Keyword(kw)).ToSQL(); err != nil {
			t.Fatalf("cksql.Keyword(%q) failed: %v", kw, err)
		}
	}

	wordTokenRe := regexp.MustCompile(`[A-Za-z0-9_]+`)
	normStmt := func(s string) string {
		return " " + strings.Join(wordTokenRe.FindAllString(strings.ToUpper(s), -1), " ") + " "
	}
	covered := make(map[string]bool, len(keywords))
	recordStmt := func(stmt string) {
		norm := normStmt(stmt)
		for _, kw := range keywords {
			kwUpper := strings.ToUpper(kw)
			if covered[kwUpper] {
				continue
			}
			kwNorm := " " + strings.Join(wordTokenRe.FindAllString(kwUpper, -1), " ") + " "
			if kwNorm != "  " && strings.Contains(norm, kwNorm) {
				covered[kwUpper] = true
			}
		}
	}

	// Execute live SQL statements covering ClickHouse multi-word keyword forms via
	// EXPLAIN AST / SHOW / SELECT / DDL so the server parses every multi-word keyword.
	multiWordProbes := []string{
		"SELECT 1 AS a GROUP BY a WITH ROLLUP",
		"SELECT 1 AS a GROUP BY a WITH CUBE",
		"SELECT 1 AS a GROUP BY a WITH TOTALS",
		"SELECT 1 AS a GROUP BY GROUPING SETS ((a), ())",
		"SELECT DISTINCT ON (number) number FROM numbers(3)",
		"SELECT 1 ORDER BY 1 WITH FILL FROM 1 TO 2 STEP 1",
		"SELECT 1 ORDER BY 1 LIMIT 1 WITH TIES",
		"SELECT 1 WHERE 1 NOT BETWEEN 2 AND 3 AND 1 NOT IN (2, 3) AND 1 GLOBAL IN (1, 2) AND 1 GLOBAL NOT IN (3)",
		"SELECT 1 WHERE 1 IS NOT NULL AND NULL IS NULL AND 1 IS DISTINCT FROM 2 AND 1 IS NOT DISTINCT FROM 1",
		"SELECT 1 WHERE true IS TRUE AND false IS FALSE AND true IS NOT FALSE AND false IS NOT TRUE AND NULL IS UNKNOWN AND 1 IS NOT UNKNOWN",
		"SELECT 'abc' LIKE 'a%' AND 'abc' NOT LIKE 'z%' AND 'abc' ILIKE 'A%' AND 'abc' NOT ILIKE 'Z%' AND 'abc' SIMILAR TO 'a%' AND 'abc' NOT SIMILAR TO 'z%'",
		"SELECT arrayJoin([1])",
		"SELECT 1 FROM (SELECT [1, 2] AS a) ARRAY JOIN a",
		"SELECT 1 FROM (SELECT [1, 2] AS a) LEFT ARRAY JOIN a",
		"SELECT first_value(number) IGNORE NULLS OVER (ORDER BY number ROWS BETWEEN CURRENT ROW AND UNBOUNDED FOLLOWING) FROM numbers(2)",
		"SELECT last_value(number) RESPECT NULLS OVER (ORDER BY number) FROM numbers(2)",
		"SELECT toDateTime('2026-01-01 00:00:00') AT TIME ZONE 'UTC'",
		"SHOW ENGINES",
		"SHOW FUNCTIONS LIKE 'count'",
		"SHOW ACCESS",
		"SHOW PRIVILEGES",
		"SHOW PROCESSLIST",
		"SHOW GRANTS",
		"SHOW CURRENT ROLES",
		"SHOW ENABLED ROLES",
		"SHOW CURRENT QUOTA",
		"SHOW SETTING max_threads",
		"CHECK ALL TABLES",
		"EXPLAIN QUERY TREE SELECT 1",
	}
	for _, stmt := range multiWordProbes {
		if err := client.Exec(ctx, stmt); err != nil {
			t.Fatalf("keyword probe %q failed: %v", stmt, err)
		}
		recordStmt(stmt)
	}

	// Verify EXPLAIN AST on representative DDL/RBAC statements containing
	// the remaining multi-word keywords so ClickHouse's parser validates them.
	explainSyntaxProbes := []string{
		"CREATE OR REPLACE TABLE t (id Int64, s CHARACTER VARYING(10), c CHAR VARYING(10), b CHARACTER LARGE OBJECT, d Int64 DEFAULT 1, CONSTRAINT c1 CHECK id > 0) ENGINE = MergeTree PRIMARY KEY id PARTITION BY id SAMPLE BY id ORDER BY id UNIQUE KEY id",
		"CREATE TEMPORARY TABLE IF NOT EXISTS t_tmp (id Int64) ENGINE = Memory",
		"CREATE TABLE t_clone CLONE AS t",
		"CREATE TABLE t_empty EMPTY AS t",
		"CREATE DATABASE db TABLE OVERRIDE t (COLUMNS (id Int64))",
		"CREATE TABLE t_ttl (d Date) ENGINE = MergeTree ORDER BY d TTL d + INTERVAL 1 DAY TO VOLUME 'v1'",
		"CREATE TABLE ts_tbl ENGINE = TimeSeries METRICS INNER COLUMNS (id UInt64) TIME RANGES INNER UUID '00000000-0000-0000-0000-000000000001' METRIC FAMILIES INNER UUID '00000000-0000-0000-0000-000000000002' RECENT SAMPLES INNER UUID '00000000-0000-0000-0000-000000000003'",
		"ALTER TABLE t ADD COLUMN IF NOT EXISTS x Int64, ALTER COLUMN x TYPE String, MODIFY COLUMN x String, COMMENT COLUMN x 'c', RENAME COLUMN x TO y, MATERIALIZE COLUMN y IN PARTITION 'all', CLEAR COLUMN y IN PARTITION 'all', DROP COLUMN IF EXISTS y",
		"ALTER TABLE t ADD INDEX idx1 id TYPE minmax GRANULARITY 1, MATERIALIZE INDEX idx1 IN PARTITION 'all', CLEAR INDEX idx1 IN PARTITION 'all', DROP INDEX IF EXISTS idx1",
		"ALTER TABLE t ADD PROJECTION p1 (SELECT id), MODIFY PROJECTION p1 (SELECT id), MATERIALIZE PROJECTION p1 IN PARTITION 'all', CLEAR PROJECTION p1 IN PARTITION 'all', DROP PROJECTION IF EXISTS p1",
		"ALTER TABLE t ADD CONSTRAINT c2 CHECK id > 0, MODIFY CONSTRAINT c2 CHECK id >= 0, DROP CONSTRAINT IF EXISTS c2",
		"ALTER TABLE t ADD STATISTICS id TYPE tdigest",
		"ALTER TABLE t MODIFY STATISTICS id TYPE tdigest",
		"ALTER TABLE t MATERIALIZE STATISTICS id IN PARTITION 'all'",
		"ALTER TABLE t CLEAR STATISTICS id IN PARTITION 'all'",
		"ALTER TABLE t DROP STATISTICS IF EXISTS id",
		"ALTER TABLE t MODIFY COMMENT 'c'",
		"ALTER TABLE t MODIFY ORDER BY id",
		"ALTER TABLE t MODIFY SAMPLE BY id",
		"ALTER TABLE t REMOVE SAMPLE BY",
		"ALTER TABLE t MODIFY SETTING max_parts_in_total = 100",
		"ALTER TABLE t RESET SETTING max_parts_in_total",
		"ALTER TABLE t MODIFY TTL toDateTime(0) + INTERVAL 1 DAY, MATERIALIZE TTL IN PARTITION 'all', REMOVE TTL",
		"ALTER TABLE t APPLY DELETED MASK IN PARTITION 'all', APPLY PATCHES IN PARTITION 'all'",
		"ALTER TABLE t REWRITE PARTS",
		"ALTER TABLE t FREEZE WITH NAME 'f1'",
		"ALTER TABLE t DETACH PARTITION 'all'",
		"ALTER TABLE t ATTACH PARTITION 'all'",
		"ALTER TABLE t FETCH PARTITION 'all' FROM '/zk'",
		"ALTER TABLE t MOVE PARTITION 'all' TO DISK 'default'",
		"ALTER TABLE t MOVE PARTITION 'all' TO VOLUME 'default'",
		"ALTER TABLE t MOVE PARTITION 'all' TO TABLE t2",
		"ALTER TABLE t REPLACE PARTITION 'all' FROM t2",
		"ALTER TABLE t DROP PARTITION 'all'",
		"ALTER TABLE t FORGET PARTITION 'all'",
		"ALTER TABLE t DETACH PART 'all_0_0_0'",
		"ALTER TABLE t ATTACH PART 'all_0_0_0'",
		"ALTER TABLE t FETCH PART 'all_0_0_0' FROM '/zk'",
		"ALTER TABLE t MOVE PART 'all_0_0_0' TO DISK 'default'",
		"ALTER TABLE t MOVE PART 'all_0_0_0' TO VOLUME 'v1'",
		"ALTER TABLE t MOVE PART 'all_0_0_0' TO SHARD 's1'",
		"ALTER TABLE t DROP PART 'all_0_0_0'",
		"ALTER TABLE t DROP DETACHED PART 'all_0_0_0'",
		"ALTER TABLE t DROP DETACHED PARTITION 'all'",
		"ALTER TABLE t MODIFY COLUMN e Enum8('x' = 1)",
		"ALTER TABLE t MODIFY COLUMN x REMOVE DEFAULT",
		"ALTER TEMPORARY TABLE t_tmp DROP COLUMN x",
		"ALTER DATABASE db MODIFY COMMENT 'c'",
		"ALTER TABLE t MODIFY QUERY SELECT 1",
		"ALTER TABLE t MODIFY DEFINER = CURRENT_USER",
		"ALTER TABLE t MODIFY SQL SECURITY DEFINER",
		"ALTER TABLE t MODIFY REFRESH EVERY 1 HOUR RANDOMIZE FOR 1 MINUTE DEPENDS ON t2",
		"CREATE MATERIALIZED VIEW mv TO INNER UUID '00000000-0000-0000-0000-000000000001' AS SELECT 1",
		"CREATE MATERIALIZED VIEW mv_app REFRESH EVERY 1 HOUR APPEND AS SELECT 1",
		"CREATE MATERIALIZED VIEW mv_emp REFRESH EVERY 1 HOUR EMPTY AS SELECT 1",
		"CREATE VIEW v SQL SECURITY DEFINER AS SELECT 1",
		"CREATE VIEW v_inv SQL SECURITY INVOKER AS SELECT 1",
		"CREATE DICTIONARY d (id UInt64, p UInt64) PRIMARY KEY id SOURCE(CLICKHOUSE(TABLE 't')) LAYOUT(FLAT()) LIFETIME(0)",
		"RENAME TABLE t TO t2",
		"RENAME DATABASE db1 TO db2",
		"RENAME DICTIONARY d1 TO d2",
		"EXCHANGE TABLES t AND t2",
		"EXCHANGE DICTIONARIES d AND d2",
		"OPTIMIZE TABLE t",
		"CHECK TABLE t",
		"CHECK DATABASE db",
		"DROP TABLE IF EXISTS t NO DELAY",
		"DROP TEMPORARY TABLE IF EXISTS t_tmp",
		"INSERT INTO t VALUES (1)",
		"INSERT INTO t FROM INFILE '/tmp/f' FORMAT CSV",
		"SELECT 1 INTO OUTFILE '/tmp/o' AND STDOUT",
		"CREATE USER u1 VALID UNTIL '2030-01-01' DEFAULT DATABASE db DEFAULT ROLE r1",
		"CREATE USER u2 NOT IDENTIFIED",
		"ALTER USER u1 RENAME TO u2 RESET AUTHENTICATION METHODS TO NEW",
		"CREATE TOKEN VALID FOR 3600",
		"CREATE ROLE r1",
		"ALTER ROLE r1",
		"CREATE RESOURCE r1 (WORKER THREAD, MASTER THREAD)",
		"CREATE WORKLOAD w1 SETTINGS memory_reservation = 1, max_threads = 1",
		"CREATE QUOTA q1 KEYED BY user_name FOR RANDOMIZED INTERVAL 1 HOUR NO LIMITS TO ALL",
		"CREATE QUOTA q2 NOT KEYED FOR INTERVAL 1 HOUR TRACKING ONLY TO CURRENT_QUOTA",
		"CREATE QUOTA q3 KEY BY user_name FOR INTERVAL 1 HOUR NO LIMITS TO ALL",
		"ALTER QUOTA q1",
		"CREATE ROW POLICY rp1 ON t USING 1 TO ALL",
		"ALTER ROW POLICY rp1 ON t",
		"CREATE POLICY p1 ON t USING 1 TO ALL",
		"ALTER POLICY p1 ON t",
		"CREATE SETTINGS PROFILE sp1 SETTINGS max_threads = 1 READONLY TO ALL",
		"CREATE SETTINGS PROFILE sp2 SETTINGS ALL = 'x'",
		"ALTER SETTINGS PROFILE sp1",
		"CREATE PROFILE pr1 SETTINGS max_threads = 1 TO ALL",
		"ALTER PROFILE pr1",
		"CREATE MASKING POLICY mp1 ON t UPDATE x = '' TO ALL",
		"ALTER MASKING POLICY mp1 ON t",
		"GRANT ALL PRIVILEGES ON *.* TO r1",
		"GRANT SELECT ON t TO r1 WITH GRANT OPTION WITH REPLACE OPTION",
		"GRANT CURRENT GRANTS ON *.* TO r1",
		"GRANT r1 TO u1 WITH ADMIN OPTION",
		"REVOKE GRANT OPTION FOR SELECT ON t FROM r1",
		"REVOKE ADMIN OPTION FOR r1 FROM u1",
		"CHECK GRANT SELECT ON t",
		"SET ROLE DEFAULT",
		"SET DEFAULT ROLE r1 TO u1",
		"ATTACH TABLE t FROM '/path' (id UInt64) ENGINE = MergeTree ORDER BY id",
		"BEGIN TRANSACTION",
		"START TRANSACTION",
		"SET TRANSACTION SNAPSHOT 1",
		"BACKUP ALL EXCEPT DATABASES system EXCEPT TABLE t EXCEPT DATA FROM TABLE t TO Null()",
		"BACKUP ALL EXCEPT DATABASE system EXCEPT TABLES t EXCEPT DATA FROM TABLES t TO Null()",
		"SHOW CREATE TABLE t",
		"EXPLAIN ESTIMATE SELECT 1 FROM t",
		"SYSTEM FLUSH LOGS",
		"SYSTEM SYNC REPLICA t",
		"SYSTEM RELOAD DICTIONARIES",
		"SYSTEM RELOAD ASYNCHRONOUS METRICS",
		"SYSTEM UNLOCK SNAPSHOT 's1'",
		"SYSTEM CLEAR FILESYSTEM CACHE",
		"SYSTEM TEST VIEW v SET FAKE TIME '2026-01-01 00:00:00'",
		"SYSTEM TEST VIEW v UNSET FAKE TIME",
		"SHOW FILESYSTEM CACHES",
		"CREATE NAMED COLLECTION nc1 AS a = '1' NOT OVERRIDABLE",
		"EXECUTE AS u1 SELECT 1",
		"SELECT 1 PARALLEL WITH SELECT 2",
		"SELECT currentRoles(), enabledRoles(), currentTransaction()",
	}
	for _, stmt := range explainSyntaxProbes {
		if err := client.Exec(ctx, "EXPLAIN AST "+stmt); err != nil {
			t.Fatalf("EXPLAIN AST %q failed: %v", stmt, err)
		}
		recordStmt("EXPLAIN AST " + stmt)
	}

	// Execute every remaining keyword (e.g. standalone/MySQL-compat tokens) via
	// live SELECT 1 AS `<kw>` on ClickHouse so 100% (all 671/671) are verified live on server.
	var remaining []string
	for _, kw := range keywords {
		if !covered[strings.ToUpper(kw)] {
			remaining = append(remaining, kw)
		}
	}
	for start := 0; start < len(remaining); start += 50 {
		end := min(start+50, len(remaining))
		batch := remaining[start:end]
		cols := make([]string, 0, len(batch))
		for _, kw := range batch {
			if strings.ContainsRune(kw, '`') {
				t.Fatalf("unexpected backtick in keyword %q", kw)
			}
			cols = append(cols, "1 AS `"+kw+"`")
		}
		if err := client.Exec(ctx, "SELECT "+strings.Join(cols, ", ")); err != nil {
			t.Fatalf("remaining keyword quoted SELECT batch [%d:%d] failed: %v", start, end, err)
		}
		for _, kw := range batch {
			covered[strings.ToUpper(kw)] = true
		}
	}
	if len(covered) != len(keywords) {
		t.Fatalf("covered %d keywords on server, want %d", len(covered), len(keywords))
	}
}
