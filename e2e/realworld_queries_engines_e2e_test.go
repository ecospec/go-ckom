//go:build e2e

package e2e_test

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
	"github.com/MunMunMiao/go-ckom/sqlcompat"
)

func rwQueryEngineTransports(t *testing.T, slug string, run func(*testing.T, *ckom.Client, string)) {
	t.Helper()
	requireE2E(t)
	for _, transport := range []struct {
		name     string
		protocol ckom.Protocol
	}{{"http", ckom.ProtocolHTTP}, {"native", ckom.ProtocolNative}} {
		t.Run(transport.name, func(t *testing.T) {
			admin := newAdminClient(t, ckom.ProtocolHTTP)
			db := uniqueTempName("ckom_rw_" + slug)
			identifier := cksql.Identifier(db)
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				if err := admin.ExecFragment(ctx, cksql.Build("DROP DATABASE IF EXISTS ", identifier, " SYNC")); err != nil {
					t.Errorf("drop database %s: %v", db, err)
				}
			})
			rwQueryEngineOK(t, admin.ExecFragment(t.Context(), cksql.Build("CREATE DATABASE ", identifier)))
			client := openClient(t, baseConfig(transport.protocol, db))
			run(t, client, db)
		})
	}
}

func rwQueryEngineOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func rwQueryEngineExec(t *testing.T, client *ckom.Client, statements ...string) {
	t.Helper()
	for _, statement := range statements {
		if err := client.Exec(t.Context(), statement, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
}

func rwQueryEngineCheck[T any](t *testing.T, label string, got, want T, err error) {
	t.Helper()
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%s = %+v, want %+v (error: %v)", label, got, want, err)
	}
}

func rwQueryEngineStopMerges(t *testing.T, client *ckom.Client, db, table string) {
	t.Helper()
	name := cksql.QualifiedIdentifier(db, table)
	rwQueryEngineOK(t, client.ExecFragment(t.Context(), cksql.Build("SYSTEM STOP MERGES ", name)))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := client.ExecFragment(ctx, cksql.Build("SYSTEM START MERGES ", name)); err != nil {
			t.Errorf("restart merges for %s.%s: %v", db, table, err)
		}
	})
}

func rwQueryEngineSQLDB(t *testing.T, client *ckom.Client, opts ...sqlcompat.Option) *sql.DB {
	t.Helper()
	db, err := sqlcompat.OpenDB(client, opts...)
	rwQueryEngineOK(t, err)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

func TestRealWorld13_ReplacingMergeTreeDuplicatesFinalArgMaxAndIsDeleted(t *testing.T) {
	rwQueryEngineTransports(t, "replacing", func(t *testing.T, client *ckom.Client, db string) {
		b := ckom.NewTableBuilder("changes", ckom.NewReplacingMergeTree("ver", "is_deleted"))
		id := addColumn(b, "id", ckom.UInt32())
		version := addColumn(b, "ver", ckom.UInt64())
		deleted := addColumn(b, "is_deleted", ckom.UInt8())
		value := addColumn(b, "val", ckom.String())
		table := b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}})
		rwQueryEngineOK(t, client.CreateTable(t.Context(), table))
		rwQueryEngineStopMerges(t, client, db, table.Name())
		rwQueryEngineExec(t, client,
			"INSERT INTO changes VALUES (1, 2, 0, 'current'), (2, 1, 0, 'live')",
			"INSERT INTO changes VALUES (1, 1, 0, 'late-old'), (2, 2, 1, 'tombstone'), (3, 1, 0, '')")

		base := ckom.From(table)
		physical, err := base.OrderBy(ckom.Asc(id), ckom.Asc(version)).Select4(id, version, deleted, value).All(t.Context(), client)
		rwQueryEngineCheck(t, "unmerged rows", physical, []ckom.Row4[uint32, uint64, uint8, string]{
			{V1: 1, V2: 1, V4: "late-old"}, {V1: 1, V2: 2, V4: "current"},
			{V1: 2, V2: 1, V4: "live"}, {V1: 2, V2: 2, V3: 1, V4: "tombstone"}, {V1: 3, V2: 1},
		}, err)

		want := []ckom.Row2[uint32, string]{{V1: 1, V2: "current"}, {V1: 3}}
		final, err := ckom.Final(base).OrderBy(ckom.Asc(id)).Select2(id, value).All(t.Context(), client)
		rwQueryEngineCheck(t, "FINAL rows", final, want, err)
		latest, err := base.GroupBy(id).Having(ckom.Eq(fn.ArgMax(deleted, version), 0)).
			OrderBy(ckom.Asc(id)).Select2(id, fn.ArgMax(value, version)).All(t.Context(), client)
		rwQueryEngineCheck(t, "argMax with latest tombstone filtering", latest, want, err)
	})
}

func TestRealWorld14_CollapsingAndVersionedCollapsingMergeTree(t *testing.T) {
	rwQueryEngineTransports(t, "collapsing", func(t *testing.T, client *ckom.Client, db string) {
		type state = ckom.Row3[uint32, uint32, int8]
		t.Run("plain", func(t *testing.T) {
			// FINAL on the plain engine keeps the last positive row for the reversed pair.
			rwQueryEngineCollapsing(t, client, db, "plain", ckom.NewCollapsingMergeTree("sign"),
				[]state{{V1: 1, V2: 1, V3: 1}, {V1: 2, V2: 2, V3: 1}})
		})
		t.Run("versioned", func(t *testing.T) {
			rwQueryEngineCollapsing(t, client, db, "versioned", ckom.NewVersionedCollapsingMergeTree("sign", "ver"),
				[]state{{V1: 2, V2: 2, V3: 1}})
		})
	})
}

func rwQueryEngineCollapsing[E ckom.FinalizableEngine](t *testing.T, client *ckom.Client, db, name string, engine E, wantFinal []ckom.Row3[uint32, uint32, int8]) {
	t.Helper()
	b := ckom.NewTableBuilder(name, engine)
	id := addColumn(b, "id", ckom.UInt32())
	ver := addColumn(b, "ver", ckom.UInt32())
	sign := addColumn(b, "sign", ckom.Int8())
	amount := addColumn(b, "amount", ckom.Int32())
	table := b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}})
	rwQueryEngineOK(t, client.CreateTable(t.Context(), table))
	rwQueryEngineStopMerges(t, client, db, table.Name())
	// Key 1's cancellation arrives before its matching state. Key 2 gets a replacement.
	for _, values := range []string{
		"(1, 1, -1, 10), (2, 1, 1, 20)",
		"(1, 1, 1, 10), (2, 1, -1, 20)",
		"(2, 2, 1, 30)",
	} {
		rwQueryEngineOK(t, client.ExecFragment(t.Context(), cksql.Build("INSERT INTO ", table, " VALUES ", values),
			ckom.WithExecSettings(ckom.Settings{"async_insert": 0})))
	}

	base := ckom.From(table)
	type balance = ckom.Row3[uint32, int64, int64]
	net, signedAmount := fn.Sum[int64](sign), fn.Sum[int64](cksql.Expr(cksql.Format("? * ?", amount, sign), ckom.Int64()))
	grouped := base.GroupBy(id).OrderBy(ckom.Asc(id))
	balances, err := grouped.Select3(id, net, signedAmount).All(t.Context(), client)
	rwQueryEngineCheck(t, "unmerged signed balances", balances, []balance{{V1: 1}, {V1: 2, V2: 1, V3: 30}}, err)
	active, err := grouped.Having(ckom.Gt(net, 0)).Select3(id, net, signedAmount).All(t.Context(), client)
	rwQueryEngineCheck(t, "reconciled active state", active, []balance{{V1: 2, V2: 1, V3: 30}}, err)

	final, err := ckom.Final(base).OrderBy(ckom.Asc(id), ckom.Asc(ver), ckom.Asc(sign)).Select3(id, ver, sign).All(t.Context(), client)
	rwQueryEngineCheck(t, "FINAL physical states", final, wantFinal, err)
}

func TestRealWorld15_SummingAndAggregatingMergeTreeWithMV(t *testing.T) {
	rwQueryEngineTransports(t, "mv_cascade", func(t *testing.T, client *ckom.Client, db string) {
		source := ckom.NewTableBuilder("events", ckom.NewMemory())
		service := addColumn(source, "service", ckom.String())
		user := addColumn(source, "user_id", ckom.UInt32())
		latency := addColumn(source, "latency", ckom.UInt32())
		version := addColumn(source, "ver", ckom.UInt32())
		label := addColumn(source, "label", ckom.String())
		units := addColumn(source, "units", ckom.UInt64())
		events := source.Build()

		sums := ckom.NewTableBuilder("event_sums", ckom.NewSummingMergeTree("units"))
		svc := addColumn(sums, "service", ckom.String())
		uid := addColumn(sums, "user_id", ckom.UInt32())
		ms := addColumn(sums, "latency", ckom.UInt32())
		ver := addColumn(sums, "ver", ckom.UInt32())
		msg := addColumn(sums, "label", ckom.String())
		n := addColumn(sums, "units", ckom.UInt64())
		summed := sums.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{svc, uid, ms, ver, msg}})

		const digest = "quantileTDigest(0.5)"
		aggregates := ckom.NewTableBuilder("service_aggregates", ckom.NewAggregatingMergeTree())
		key := addColumn(aggregates, "service", ckom.String())
		users := addColumn(aggregates, "users_state", ckom.AggregateFunction[uint64]("uniq", ckom.UInt32()))
		p50 := addColumn(aggregates, "p50_state", ckom.AggregateFunction[float64](digest, ckom.UInt32()))
		last := addColumn(aggregates, "label_state", ckom.AggregateFunction[string]("argMax", ckom.String(), ckom.UInt32()))
		aggregated := aggregates.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{key}})
		for _, table := range []ckom.AnyTable{events, summed, aggregated} {
			rwQueryEngineOK(t, client.CreateTable(t.Context(), table))
		}
		rwQueryEngineStopMerges(t, client, db, summed.Name())
		rwQueryEngineStopMerges(t, client, db, aggregated.Name())

		digestState := cksql.Expr(cksql.Format("quantileTDigestState(0.5)(?)", ms),
			ckom.AggregateFunction[float64](digest, ckom.UInt32()))
		for _, view := range []ckom.MaterializedView{
			ckom.NewMaterializedView("service_mv", ckom.MaterializedViewOptions{
				To: aggregated,
				Select: ckom.From(summed).GroupBy(svc).Select(svc,
					ckom.As(fn.UniqState(uid), users.Name()), ckom.As(digestState, p50.Name()),
					ckom.As(fn.ArgMaxState(msg, ver), last.Name())),
			}),
			ckom.NewMaterializedView("events_mv", ckom.MaterializedViewOptions{
				To: summed, Select: ckom.From(events).Select(service, user, latency, version, label, units),
			}),
		} {
			rwQueryEngineOK(t, client.CreateMaterializedView(t.Context(), view))
		}

		rwQueryEngineExec(t, client,
			"INSERT INTO events VALUES ('checkout', 1, 10, 1, 'start', 2), ('checkout', 2, 15, 2, 'pay', 1)",
			"INSERT INTO events VALUES ('checkout', 1, 10, 1, 'start', 3), ('checkout', 3, 30, 3, 'wait', 1), ('checkout', 3, 80, 4, 'done', 4), ('search', 1, 5, 1, 'query', 7)")

		sumsQuery := ckom.From(summed)
		parts, err := sumsQuery.Where(ckom.Eq(svc, "checkout"), ckom.Eq(ver, 1)).
			OrderBy(ckom.Asc(n)).Select1(n).All(t.Context(), client)
		rwQueryEngineCheck(t, "unmerged SummingMergeTree rows", parts, []uint64{2, 3}, err)
		combined, err := ckom.Final(sumsQuery).Where(ckom.Eq(svc, "checkout"), ckom.Eq(ver, 1)).
			Select1(n).One(t.Context(), client)
		rwQueryEngineCheck(t, "summed units for the repeated key", combined, uint64(5), err)
		totals, err := ckom.Final(sumsQuery).GroupBy(svc).OrderBy(ckom.Asc(svc)).
			Select2(svc, fn.Sum[uint64](n)).All(t.Context(), client)
		rwQueryEngineCheck(t, "SummingMergeTree units", totals,
			[]ckom.Row2[string, uint64]{{V1: "checkout", V2: 11}, {V1: "search", V2: 7}}, err)

		count, err := ckom.From(aggregated).Where(ckom.Eq(key, "checkout")).CountRows().One(t.Context(), client)
		rwQueryEngineCheck(t, "checkout partial aggregate states", count, uint64(2), err)
		median := cksql.Expr(cksql.Format("quantileTDigestMerge(0.5)(?)", p50), ckom.Float64())
		got, err := ckom.From(aggregated).GroupBy(key).OrderBy(ckom.Asc(key)).
			Select4(key, fn.UniqMerge(users), median, fn.ArgMaxMerge(last)).All(t.Context(), client)
		rwQueryEngineOK(t, err)
		want := []ckom.Row4[string, uint64, float64, string]{
			{V1: "checkout", V2: 3, V3: 15, V4: "done"}, {V1: "search", V2: 1, V3: 5, V4: "query"},
		}
		if len(got) != len(want) {
			t.Fatalf("merged aggregates = %+v, want %+v", got, want)
		}
		for i, row := range got {
			if row.V1 != want[i].V1 || row.V2 != want[i].V2 || !(math.Abs(row.V3-want[i].V3) < 0.01) || row.V4 != want[i].V4 {
				t.Errorf("merged aggregates for %s = %+v, want %+v", want[i].V1, row, want[i])
			}
		}
	})
}

func TestRealWorld16_EmptyInNotInAndLargeInLists(t *testing.T) {
	rwQueryEngineTransports(t, "membership", func(t *testing.T, client *ckom.Client, _ string) {
		const quoted = "o'reilly\\ops"
		b := ckom.NewTableBuilder("members", ckom.NewMemory())
		name := addColumn(b, "name", ckom.String())
		table := b.Build()
		rwQueryEngineOK(t, client.CreateTable(t.Context(), table))
		insert := ckom.Insert(table)
		for _, member := range []string{"alpha", "beta", quoted} {
			insert = insert.Values(ckom.Value(name, member))
		}
		rwQueryEngineOK(t, insert.Exec(t.Context(), client, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})))

		large := make([]string, 5_000)
		for i := range large {
			large[i] = "absent-" + strconv.Itoa(i)
		}
		large[123], large[len(large)-1] = "alpha", quoted
		sqlDB := rwQueryEngineSQLDB(t, client)
		for _, tc := range []struct {
			name          string
			list, in, out []string
		}{
			{"empty", []string{}, nil, []string{"alpha", "beta", quoted}},
			{"one", []string{quoted}, []string{quoted}, []string{"alpha", "beta"}},
			{"five_thousand", large, []string{"alpha", quoted}, []string{"beta"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				for _, predicate := range []struct {
					name string
					expr ckom.BoolExpr
					want []string
				}{
					{"IN", ckom.In(name, tc.list), tc.in},
					{"NOT IN", ckom.NotIn(name, tc.list), tc.out},
				} {
					t.Run(predicate.name, func(t *testing.T) {
						t.Run("builder", func(t *testing.T) {
							got, err := ckom.From(table).Where(predicate.expr).OrderBy(ckom.Asc(name)).
								Select1(name).All(t.Context(), client)
							rwQueryEngineCheck(t, "builder membership", got, predicate.want, err)
						})

						if len(tc.list) == 0 {
							return
						}
						// Exercise database/sql with expanded scalar binds, as SQL mappers pass them to the driver.
						t.Run("sqlcompat_expanded", func(t *testing.T) {
							args := make([]any, len(tc.list))
							for i, value := range tc.list {
								args[i] = value
							}
							slots := strings.Repeat("?,", len(args)-1) + "?"
							rows, err := sqlDB.QueryContext(t.Context(),
								"SELECT name FROM members WHERE name "+predicate.name+" ("+slots+") ORDER BY name", args...)
							rwQueryEngineOK(t, err)
							defer rows.Close()
							var names []string
							for rows.Next() {
								var member string
								rwQueryEngineOK(t, rows.Scan(&member))
								names = append(names, member)
							}
							rwQueryEngineCheck(t, "database/sql membership", names, predicate.want, rows.Err())
						})
					})
				}
			})
		}
	})
}

func TestRealWorld17_OuterJoinsNullBleedAndSelfJoinAliases(t *testing.T) {
	rwQueryEngineTransports(t, "outer_joins", func(t *testing.T, client *ckom.Client, _ string) {
		b := ckom.NewTableBuilder("members", ckom.NewMemory())
		id := addColumn(b, "id", ckom.UInt32())
		parent := addColumn(b, "parent_id", ckom.UInt32())
		credit := addColumn(b, "credit", ckom.Int32())
		name := addColumn(b, "name", ckom.String())
		table := b.Build()
		rwQueryEngineOK(t, client.CreateTable(t.Context(), table))
		rwQueryEngineExec(t, client, "INSERT INTO members VALUES (1, 0, 0, ''), (2, 1, 7, 'child'), (3, 99, 8, 'orphan')")

		left, right := table.As("child"), table.As("parent")
		leftID, rightID := ckom.ColFrom(left, id), ckom.ColFrom(right, id)
		on := ckom.EqExpr(ckom.ColFrom(left, parent), rightID)
		root := ckom.From(left)
		leftJoin, leftScope := root.LeftJoinScoped(right, on, ckom.WithMatchMarker("parent_found"))
		fullJoin, fullScope := root.FullJoinScoped(right, on, ckom.WithMatchMarker("parent_found"))
		sqlDB := rwQueryEngineSQLDB(t, client, sqlcompat.WithSettings(ckom.Settings{"join_use_nulls": 1}))

		type row = ckom.Row5[cktype.Option[uint32], cktype.Option[uint32], cktype.Option[int32], *string, cktype.Option[uint8]]
		missingID, missingCredit, missingMarker := cktype.Null[uint32](), cktype.Null[int32](), cktype.Null[uint8]()
		wantLeft := []row{
			{V1: cktype.Some(uint32(1)), V2: missingID, V3: missingCredit, V5: missingMarker},
			{V1: cktype.Some(uint32(2)), V2: cktype.Some(uint32(1)), V3: cktype.Some(int32(0)), V4: new(""), V5: cktype.Some(uint8(1))},
			{V1: cktype.Some(uint32(3)), V2: missingID, V3: missingCredit, V5: missingMarker},
		}
		wantFull := append(wantLeft,
			row{V1: missingID, V2: cktype.Some(uint32(2)), V3: cktype.Some(int32(7)), V4: new("child"), V5: cktype.Some(uint8(1))},
			row{V1: missingID, V2: cktype.Some(uint32(3)), V3: cktype.Some(int32(8)), V4: new("orphan"), V5: cktype.Some(uint8(1))})
		for _, tc := range []struct {
			name  string
			query ckom.Query[ckom.Memory]
			scope ckom.JoinScope
			want  []row
		}{{"left", leftJoin, leftScope, wantLeft}, {"full", fullJoin, fullScope, wantFull}} {
			t.Run(tc.name, func(t *testing.T) {
				childID, parentID := ckom.JoinedNullable(ckom.Scope(left), leftID), ckom.JoinedNullable(tc.scope, rightID)
				selection := tc.query.OrderBy(ckom.Asc(childID), ckom.Asc(parentID)).Select5(ckom.As(childID, "child_id"), ckom.As(parentID, "matched_parent_id"),
					ckom.JoinedNullable(tc.scope, ckom.ColFrom(right, credit)), ckom.JoinedPtr(tc.scope, ckom.ColFrom(right, name)),
					tc.scope.MatchMarker())
				got, err := selection.All(t.Context(), client)
				rwQueryEngineCheck(t, "typed self-join rows", got, tc.want, err)

				compiled, err := selection.ToSQL()
				rwQueryEngineOK(t, err)
				rows, err := sqlDB.QueryContext(t.Context(), compiled.Statement)
				rwQueryEngineOK(t, err)
				defer rows.Close()
				type sqlRow struct {
					child, parent sql.Null[uint32]
					credit        sql.Null[int32]
					name          *string
					marker        sql.Null[uint8]
				}
				var actual, expected []sqlRow
				for rows.Next() {
					var scanned sqlRow
					rwQueryEngineOK(t, rows.Scan(&scanned.child, &scanned.parent, &scanned.credit, &scanned.name, &scanned.marker))
					actual = append(actual, scanned)
				}
				for _, want := range tc.want {
					id, idOK := want.V1.Get()
					p, pOK := want.V2.Get()
					c, cOK := want.V3.Get()
					m, mOK := want.V5.Get()
					expected = append(expected, sqlRow{sql.Null[uint32]{V: id, Valid: idOK}, sql.Null[uint32]{V: p, Valid: pOK},
						sql.Null[int32]{V: c, Valid: cOK}, want.V4, sql.Null[uint8]{V: m, Valid: mOK}})
				}
				rwQueryEngineCheck(t, "database/sql self-join rows", actual, expected, rows.Err())
			})
		}
	})
}

func TestRealWorld18_LimitByVsWindowRowNumberDeterminism(t *testing.T) {
	rwQueryEngineTransports(t, "limit_by", func(t *testing.T, client *ckom.Client, _ string) {
		b := ckom.NewTableBuilder("scores", ckom.NewMemory())
		group := addColumn(b, "group_id", ckom.String())
		id := addColumn(b, "id", ckom.UInt32())
		score := addColumn(b, "score", ckom.Int32())
		table := b.Build()
		rwQueryEngineOK(t, client.CreateTable(t.Context(), table))
		rwQueryEngineExec(t, client, `INSERT INTO scores VALUES
			('b', 6, 9), ('a', 3, 8), ('a', 2, 10), ('b', 5, 9), ('a', 1, 10), ('b', 4, 11)`)

		orders := []ckom.Order{ckom.Desc(score), ckom.Asc(id)}
		base := ckom.From(table)
		ordered := base.OrderBy(ckom.Asc(group), orders[0], orders[1])
		rank := ckom.As(fn.Over(fn.RowNumber(), ckom.WindowSpec{PartitionBy: []ckom.AnyExpr{group}, OrderBy: orders}), "rn")
		ranked := ckom.AsSubquery(base.Select(group, id, rank), "ranked")
		rankGroup, rankID, rowNumber := ckom.DerivedCol(ranked, group), ckom.DerivedCol(ranked, id), ckom.DerivedCol(ranked, rank)
		type row = ckom.Row2[string, uint32]
		for _, tc := range []struct {
			name      string
			firstRank uint64
			limit     ckom.Query[ckom.Memory]
			want      []row
		}{
			{"first_two", 1, ordered.LimitBy(2, group), []row{{V1: "a", V2: 1}, {V1: "a", V2: 2}, {V1: "b", V2: 4}, {V1: "b", V2: 5}}},
			{"skip_first", 2, ordered.LimitByOffset(2, 1, group), []row{{V1: "a", V2: 2}, {V1: "a", V2: 3}, {V1: "b", V2: 5}, {V1: "b", V2: 6}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				limited, err := tc.limit.Select2(group, id).All(t.Context(), client)
				rwQueryEngineCheck(t, "LIMIT BY", limited, tc.want, err)
				window, err := ckom.FromSubquery(ranked).
					Where(ckom.Between(rowNumber, tc.firstRank, tc.firstRank+1)).
					OrderBy(ckom.Asc(rankGroup), ckom.Asc(rowNumber)).Select2(rankGroup, rankID).All(t.Context(), client)
				rwQueryEngineCheck(t, "ROW_NUMBER", window, tc.want, err)
			})
		}
		commaOffset := advReadRows(t, client, cksql.Raw(`
			SELECT group_id, id FROM scores
			ORDER BY group_id, score DESC, id LIMIT 1, 2 BY group_id`),
			func(rows *ckom.RawRows, dst *row) error { return rows.ScanRow(&dst.V1, &dst.V2) })
		rwQueryEngineCheck(t, "LIMIT offset, count BY", commaOffset, []row{
			{V1: "a", V2: 2}, {V1: "a", V2: 3}, {V1: "b", V2: 5}, {V1: "b", V2: 6},
		}, nil)
	})
}

func TestRealWorld19_ArrayJoinVsLeftArrayJoinZipped(t *testing.T) {
	rwQueryEngineTransports(t, "array_join", func(t *testing.T, client *ckom.Client, _ string) {
		b := ckom.NewTableBuilder("shipments", ckom.NewMemory())
		id := addColumn(b, "id", ckom.UInt32())
		names := addColumn(b, "names", ckom.Array(ckom.String()))
		quantities := addColumn(b, "quantities", ckom.Array(ckom.UInt32()))
		table := b.Build()
		rwQueryEngineOK(t, client.CreateTable(t.Context(), table))
		rwQueryEngineExec(t, client, `INSERT INTO shipments VALUES
			(1, ['b','a'], [20,10]), (2, [], []), (3, ['', 'c'], [0,30])`)

		nameItem, name := ckom.ArrayJoinElem(names, "item")
		quantityItem, quantity := ckom.ArrayJoinElem(quantities, "quantity")
		base := ckom.From(table).OrderBy(ckom.Asc(id), ckom.Asc(name))
		type row = ckom.Row3[uint32, string, uint32]
		for _, tc := range []struct {
			name  string
			query ckom.Query[ckom.Memory]
			want  []row
		}{
			{"zipped", base.ArrayJoin(nameItem, quantityItem), []row{
				{V1: 1, V2: "a", V3: 10}, {V1: 1, V2: "b", V3: 20}, {V1: 3}, {V1: 3, V2: "c", V3: 30},
			}},
			{"left_zipped", base.LeftArrayJoin(nameItem, quantityItem), []row{
				{V1: 1, V2: "a", V3: 10}, {V1: 1, V2: "b", V3: 20}, {V1: 2}, {V1: 3}, {V1: 3, V2: "c", V3: 30},
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, err := tc.query.Select3(id, name, quantity).All(t.Context(), client)
				rwQueryEngineCheck(t, "array join rows", got, tc.want, err)
			})
		}
	})
}

func TestRealWorld20_WithFillInterpolateSparseTimeSeries(t *testing.T) {
	rwQueryEngineTransports(t, "fill", func(t *testing.T, client *ckom.Client, _ string) {
		rwQueryEngineExec(t, client,
			`CREATE TABLE readings (
				ts DateTime('UTC'), reading Nullable(Int32), hits UInt32, note Nullable(String)
			) ENGINE = Memory`,
			`INSERT INTO readings VALUES
				('2026-01-01 00:00:00', 7, 2, ''), ('2026-01-01 02:00:00', NULL, 3, 'offline'),
				('2026-01-01 04:00:00', 0, 1, NULL)`)

		start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
		query := cksql.Format(`
			SELECT ts, reading, hits, note FROM readings
			ORDER BY ts WITH FILL FROM ? TO ? STEP INTERVAL 1 HOUR INTERPOLATE (reading)`,
			cksql.Param(ckom.DateTime("UTC"), start), cksql.Param(ckom.DateTime("UTC"), start.Add(6*time.Hour)))
		type row struct {
			at      int64
			reading cktype.Option[int32]
			hits    uint32
			note    cktype.Option[string]
		}
		got := advReadRows(t, client, query, func(rows *ckom.RawRows, dst *row) error {
			var at time.Time
			err := rows.ScanRow(&at, &dst.reading, &dst.hits, &dst.note)
			dst.at = at.Unix()
			return err
		})
		unsetReading, unsetNote := cktype.Null[int32](), cktype.Null[string]()
		rwQueryEngineCheck(t, "filled hourly rows", got, []row{
			{start.Unix(), cktype.Some(int32(7)), 2, cktype.Some("")},
			{start.Add(time.Hour).Unix(), cktype.Some(int32(7)), 0, unsetNote},
			{start.Add(2 * time.Hour).Unix(), unsetReading, 3, cktype.Some("offline")},
			{start.Add(3 * time.Hour).Unix(), unsetReading, 0, unsetNote},
			{start.Add(4 * time.Hour).Unix(), cktype.Some(int32(0)), 1, unsetNote},
			{start.Add(5 * time.Hour).Unix(), cktype.Some(int32(0)), 0, unsetNote},
		}, nil)
	})
}

func TestRealWorld21_AsofJoinInequalityBoundariesAndUnmatched(t *testing.T) {
	rwQueryEngineTransports(t, "asof_edges", func(t *testing.T, client *ckom.Client, _ string) {
		orderBuilder := ckom.NewTableBuilder("orders", ckom.NewMemory())
		id := addColumn(orderBuilder, "id", ckom.UInt32())
		orderSymbol := addColumn(orderBuilder, "symbol", ckom.String())
		orderTime := addColumn(orderBuilder, "at", ckom.DateTime("UTC"))
		orders := orderBuilder.Build()
		quoteBuilder := ckom.NewTableBuilder("quotes", ckom.NewMemory())
		quoteSymbol := addColumn(quoteBuilder, "symbol", ckom.String())
		quoteTime := addColumn(quoteBuilder, "at", ckom.DateTime("UTC"))
		price := addColumn(quoteBuilder, "price", ckom.UInt32())
		quotes := quoteBuilder.Build()
		rwQueryEngineOK(t, client.CreateTable(t.Context(), orders))
		rwQueryEngineOK(t, client.CreateTable(t.Context(), quotes))
		rwQueryEngineExec(t, client,
			`INSERT INTO orders VALUES
				(1, 'A', '2026-01-01 00:00:10'), (2, 'A', '2026-01-01 00:00:20'),
				(3, 'A', '2026-01-01 00:00:30'), (4, 'A', '2026-01-01 00:00:05'),
				(5, 'A', '2026-01-01 00:00:35'), (6, 'B', '2026-01-01 00:00:20')`,
			`INSERT INTO quotes VALUES ('A', '2026-01-01 00:00:30', 30), ('A', '2026-01-01 00:00:10', 0)`)

		none, zero, thirty := cktype.Null[uint32](), cktype.Some(uint32(0)), cktype.Some(uint32(30))
		sameSymbol := ckom.EqExpr(orderSymbol, quoteSymbol)
		for _, tc := range []struct {
			name       string
			inequality ckom.BoolExpr
			want       []cktype.Option[uint32]
		}{
			{"gte", ckom.GteExpr(orderTime, quoteTime), []cktype.Option[uint32]{zero, zero, thirty, none, thirty, none}},
			{"gt", ckom.GtExpr(orderTime, quoteTime), []cktype.Option[uint32]{none, zero, zero, none, thirty, none}},
			{"lte", ckom.LteExpr(orderTime, quoteTime), []cktype.Option[uint32]{zero, thirty, thirty, zero, none, none}},
			{"lt", ckom.LtExpr(orderTime, quoteTime), []cktype.Option[uint32]{thirty, thirty, none, zero, none, none}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				base, on := ckom.From(orders), ckom.And(sameSymbol, tc.inequality)
				var wantLeft []ckom.Row2[uint32, cktype.Option[uint32]]
				var wantInner []ckom.Row2[uint32, uint32]
				for i, value := range tc.want {
					orderID := uint32(i + 1)
					wantLeft = append(wantLeft, ckom.Row2[uint32, cktype.Option[uint32]]{V1: orderID, V2: value})
					if matched, ok := value.Get(); ok {
						wantInner = append(wantInner, ckom.Row2[uint32, uint32]{V1: orderID, V2: matched})
					}
				}
				left, scope := base.AsofLeftJoinScoped(quotes, on)
				leftRows, err := left.OrderBy(ckom.Asc(id)).
					Select2(id, ckom.JoinedNullable(scope, price)).All(t.Context(), client)
				rwQueryEngineCheck(t, "ASOF LEFT JOIN quotes", leftRows, wantLeft, err)
				innerRows, err := base.AsofJoin(quotes, on).OrderBy(ckom.Asc(id)).Select2(id, price).All(t.Context(), client)
				rwQueryEngineCheck(t, "ASOF JOIN quotes", innerRows, wantInner, err)
			})
		}
	})
}

func TestRealWorld22_GroupByRollupCubeTotalsAndQualify(t *testing.T) {
	rwQueryEngineTransports(t, "grouping", func(t *testing.T, client *ckom.Client, _ string) {
		b := ckom.NewTableBuilder("sales", ckom.NewMemory())
		region := addColumn(b, "region", ckom.String())
		product := addColumn(b, "product", ckom.String())
		units := addColumn(b, "units", ckom.UInt32())
		table := b.Build()
		rwQueryEngineOK(t, client.CreateTable(t.Context(), table))
		rwQueryEngineExec(t, client, "INSERT INTO sales VALUES ('east', 'a', 2), ('east', 'b', 3), ('west', 'a', 7), ('west', 'b', 1)")

		type row = ckom.Row3[string, string, uint64]
		scan := func(rows *ckom.RawRows, dst *row) error { return rows.ScanRow(&dst.V1, &dst.V2, &dst.V3) }
		const groupQuery = "SELECT region, product, sum(units) FROM sales GROUP BY region, product "
		const sorted = " ORDER BY region, product SETTINGS group_by_use_nulls = 0"
		detail := []row{
			{V1: "east", V3: 5}, {V1: "east", V2: "a", V3: 2}, {V1: "east", V2: "b", V3: 3},
			{V1: "west", V3: 8}, {V1: "west", V2: "a", V3: 7}, {V1: "west", V2: "b", V3: 1},
		}
		rollup := advReadRows(t, client, cksql.Raw(groupQuery+"WITH ROLLUP"+sorted), scan)
		rwQueryEngineCheck(t, "ROLLUP", rollup, append([]row{{V3: 13}}, detail...), nil)
		cube := advReadRows(t, client, cksql.Raw(groupQuery+"WITH CUBE"+sorted), scan)
		rwQueryEngineCheck(t, "CUBE", cube, append([]row{{V3: 13}, {V2: "a", V3: 9}, {V2: "b", V3: 4}}, detail...), nil)

		sum := fn.Sum[uint64](units)
		result, err := ckom.From(table).GroupBy(region, product).WithTotals().Having(ckom.Gt(sum, 2)).
			Settings(ckom.SettingKV("totals_mode", "before_having")).
			OrderBy(ckom.Asc(region), ckom.Asc(product)).Select3(region, product, sum).AllWithTotals(t.Context(), client)
		wantTop := []row{{V1: "east", V2: "b", V3: 3}, {V1: "west", V2: "a", V3: 7}}
		rwQueryEngineCheck(t, "groups after HAVING", result.Rows, wantTop, err)
		if !result.HasTotals || result.Totals != (row{V3: 13}) {
			t.Fatalf("WITH TOTALS before HAVING = %+v, want 13 across all groups", result)
		}

		qualified := advReadRows(t, client, cksql.Format(`
			SELECT region, product, toUInt64(units) FROM sales
			QUALIFY row_number() OVER (PARTITION BY region ORDER BY units DESC, product) = ?
			ORDER BY region`, uint64(1)), scan)
		rwQueryEngineCheck(t, "QUALIFY", qualified, wantTop, nil)
	})
}

func TestRealWorld23_FinalPrewhereRewriteAndSample(t *testing.T) {
	rwQueryEngineTransports(t, "prewhere_sample", func(t *testing.T, client *ckom.Client, db string) {
		b := ckom.NewTableBuilder("changes", ckom.NewReplacingMergeTree("ver", ""))
		id := addColumn(b, "id", ckom.UInt32())
		addColumn(b, "ver", ckom.UInt32())
		value := addColumn(b, "value", ckom.String())
		table := b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}})
		rwQueryEngineOK(t, client.CreateTable(t.Context(), table))
		rwQueryEngineStopMerges(t, client, db, table.Name())
		rwQueryEngineExec(t, client, "INSERT INTO changes VALUES (1, 1, 'keep'), (2, 1, 'keep'), (3, 1, 'keep')",
			"INSERT INTO changes VALUES (1, 2, 'drop'), (3, 2, 'keep')")

		final := ckom.Final(ckom.From(table))
		key, keep := ckom.Lt(id, 3), ckom.Eq(value, "keep")
		for _, rewrite := range []int{0, 1} {
			t.Run("rewrite_"+strconv.Itoa(rewrite), func(t *testing.T) {
				settings := []ckom.Setting{ckom.SettingKV("optimize_move_to_prewhere", 1),
					ckom.SettingKV("optimize_move_to_prewhere_if_final", rewrite)}
				implicit := final.Where(key, keep).Settings(settings...)
				want := []uint32{2}
				rows, err := implicit.Select1(id).All(t.Context(), client)
				rwQueryEngineCheck(t, "FINAL with automatic PREWHERE setting", rows, want, err)
				rows, err = ckom.Prewhere(final, key).Where(keep).Settings(settings...).Select1(id).All(t.Context(), client)
				rwQueryEngineCheck(t, "FINAL with explicit key PREWHERE", rows, want, err)

				explain := cksql.Build("EXPLAIN PLAN actions = 1 SELECT * FROM ", ckom.SubqueryFragment(implicit.Select(id)))
				lines := advReadRows(t, client, explain, func(rows *ckom.RawRows, line *string) error { return rows.ScanRow(line) })
				plan := strings.Join(lines, "\n")
				hasPrewhere := strings.Contains(plan, "Prewhere info") || strings.Contains(plan, "Prewhere filter")
				if hasPrewhere != (rewrite == 1) {
					t.Fatalf("unexpected PREWHERE plan for rewrite=%d:\n%s", rewrite, plan)
				}
			})
		}

		sampleBuilder := ckom.NewTableBuilder("sample_events", ckom.NewMergeTree())
		sampleID := addColumn(sampleBuilder, "id", ckom.UInt32())
		sampleKey := addColumn(sampleBuilder, "sample_key", ckom.UInt32())
		sampled := sampleBuilder.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{sampleKey, sampleID}, SampleBy: sampleKey})
		rwQueryEngineOK(t, client.CreateTable(t.Context(), sampled))
		rwQueryEngineExec(t, client, `INSERT INTO sample_events VALUES
			(4, 4294967295), (2, 2147483647), (3, 2147483648), (1, 0)`)
		for _, tc := range []struct {
			offset float64
			want   []uint32
		}{{0, []uint32{1, 2}}, {0.5, []uint32{3, 4}}} {
			query := ckom.Sample(ckom.From(sampled), 0.5, tc.offset).OrderBy(ckom.Asc(sampleID)).Select1(sampleID)
			for attempt := range 2 {
				got, err := query.All(t.Context(), client)
				rwQueryEngineCheck(t, fmt.Sprintf("SAMPLE offset %g attempt %d", tc.offset, attempt+1), got, tc.want, err)
			}
		}
	})
}

func TestRealWorld24_NestedCTEsSetOpsAndParamCollision(t *testing.T) {
	rwQueryEngineTransports(t, "nested_ctes", func(t *testing.T, client *ckom.Client, _ string) {
		b := ckom.NewTableBuilder("entries", ckom.NewMemory())
		id := addColumn(b, "id", ckom.UInt32())
		kind := addColumn(b, "kind", ckom.String())
		score := addColumn(b, "score", ckom.UInt32())
		table := b.Build()
		rwQueryEngineOK(t, client.CreateTable(t.Context(), table))
		rwQueryEngineExec(t, client, `INSERT INTO entries VALUES
			(1, 'event', 10), (2, 'event', 20), (3, 'event', 30), (5, 'event', 15), (6, 'event', 60),
			(1, 'approved', 0), (2, 'approved', 0), (5, 'approved', 0), (6, 'approved', 0),
			(1, 'listed', 0), (2, 'listed', 0), (3, 'listed', 0), (6, 'listed', 0),
			(2, 'alternate', 0), (4, 'alternate', 0),
			(2, 'intersection', 0), (4, 'intersection', 0), (8, 'intersection', 0),
			(2, 'excluded', 0), (9, 'excluded', 0)`)

		base := ckom.From(table)
		idsForKind := func(value string) ckom.Query[ckom.Memory] {
			return base.Where(ckom.Eq(kind, value)).Select(ckom.As(id, "id"))
		}
		events := ckom.NewCTE("events", base.Where(ckom.Eq(kind, "event")).Select(id, score))
		eventID, eventScore := ckom.DerivedCol(events, id), ckom.DerivedCol(events, score)
		approval := table.As("approval")
		approved := ckom.From(approval).Where(
			ckom.EqExpr(ckom.ColFrom(approval, id), eventID),
			ckom.Eq(ckom.ColFrom(approval, kind), "approved"),
		).Select(ckom.Literal(ckom.UInt8(), 1))

		qualified := ckom.NewCTE("qualified", ckom.FromCTE(events).
			Where(ckom.Exists(approved), ckom.InSubquery(eventID, idsForKind("listed"))).
			Select(eventID, eventScore))
		qID, qScore := ckom.DerivedCol(qualified, id), ckom.DerivedCol(qualified, score)
		union := ckom.FromCTE(qualified).With(events, qualified).Where(ckom.Lte(qScore, 30)).
			Select(ckom.As(qID, "id")).UnionAll(idsForKind("alternate"))

		// Each embedded plan uses the same default parameter namespace when compiled independently.
		unionSQL := ckom.SubqueryFragment(union)
		intersection := cksql.Format("(? INTERSECT DISTINCT ?)", unionSQL, ckom.SubqueryFragment(idsForKind("intersection")))
		difference := cksql.Format("(? EXCEPT DISTINCT ?)", intersection, ckom.SubqueryFragment(idsForKind("excluded")))
		for _, tc := range []struct {
			name string
			set  ckom.Fragment
			want []uint32
		}{
			{"union_all", unionSQL, []uint32{1, 2, 2, 4}},
			{"intersect", intersection, []uint32{2, 4}},
			{"except", difference, []uint32{4}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				query := cksql.Format("SELECT id FROM ? ORDER BY id", tc.set)
				if _, ok := e2eCapabilities.DefaultSettings["allow_experimental_correlated_subqueries"]; ok {
					query = cksql.Build(query, " SETTINGS allow_experimental_correlated_subqueries = 1")
				}
				got := advReadRows(t, client, query, func(rows *ckom.RawRows, id *uint32) error { return rows.ScanRow(id) })
				rwQueryEngineCheck(t, "set operation IDs", got, tc.want, nil)
			})
		}
	})
}
