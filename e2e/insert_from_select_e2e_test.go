//go:build e2e

package e2e_test

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

type ifs_probe func(ckom.QueryStart) ckom.QueryScope

func (p ifs_probe) Start(_ context.Context, start ckom.QueryStart) ckom.QueryScope { return p(start) }

func ifs_session(t *testing.T, client *ckom.Client, run func(*testing.T, *ckom.Session)) {
	t.Helper()
	_, err := ckom.RunInSession(t.Context(), client, func(_ context.Context, session *ckom.Session) (struct{}, error) {
		t.Run("session", func(t *testing.T) { run(t, session) })
		return struct{}{}, nil
	}, ckom.WithSessionSettings(ckom.Settings{"async_insert": 0}), ckom.WithSessionCleanupTimeout(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
}

func ifs_temp(t *testing.T, session *ckom.Session, table interface {
	ckom.AnyTable
	Ref() ckom.TableRef
}) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := session.DropTableRef(ctx, table.Ref(), ckom.DropOptions{Temporary: true, IfExists: true}); err != nil {
			t.Error(err)
		}
	})
	if err := session.CreateTemporaryTable(t.Context(), table); err != nil {
		t.Fatal(err)
	}
}

func TestInsertFromSelectMappingComputedAndObservability(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, _ *ckom.Client) {
		b := ckom.NewTableBuilder(uniqueTempName("ifs_users"), ckom.Memory{})
		id := ckom.AddColumn(b, ckom.Column("user_id", ckom.Int32()).Key("userId").RequiredOnInsert())
		name := addColumn(b, "name", ckom.String())
		tier := addColumn(b, "tier", ckom.String())
		rank := ckom.AddColumn(b, ckom.Column("rank", ckom.Int32()).Default(7))
		doubled := ckom.AddColumn(b, ckom.Column("doubled_id", ckom.Int32()).
			Materialized(ckom.RawExpr(cksql.Build("toInt32(", id, " * 2)"), ckom.Int32())))
		label := ckom.AddColumn(b, ckom.Column("label", ckom.String()).
			Alias(fn.Concat(name, ckom.Literal(ckom.String(), ":"), fn.Call[string]("toString", id))))
		table := b.Build()

		successID, failureID := uniqueTempName("ifs_success"), uniqueTempName("ifs_failure")
		type event struct {
			start ckom.QueryStart
			end   ckom.QueryEnd
		}
		events := make(chan event, 2)
		probe := ifs_probe(func(start ckom.QueryStart) ckom.QueryScope {
			if start.QueryID != successID && start.QueryID != failureID {
				return ckom.QueryScope{}
			}
			return ckom.QueryScope{Finish: func(end ckom.QueryEnd) { events <- event{start, end} }}
		})
		client := openClient(t, baseConfig(protocol, os.Getenv("CKOM_E2E_DATABASE")), ckom.WithPlugins(probe))
		admin := newAdminClient(t, protocol)
		ctx := t.Context()
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := client.DropTable(ctx, table, ckom.DropOptions{IfExists: true}); err != nil {
				t.Error(err)
			}
		})
		if err := client.CreateTable(ctx, table); err != nil {
			t.Fatal(err)
		}
		writer := client.WithSettings(ckom.Settings{"async_insert": 0})
		u := usersTable
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		source := ckom.From(u.Table)
		mappedID := ckom.As(u.ID, "source_key")
		mapping := map[string]string{"source_key": "userId"}
		base := source.Select(u.Tier, u.Name, mappedID)
		must(ckom.InsertFromSelect(table, base.Where(ckom.Eq(u.ID, -1))).TargetMap(mapping).Exec(ctx, writer))
		target := ckom.From(table)
		if count, err := target.CountRows().One(ctx, writer); err != nil || count != 0 {
			t.Fatalf("empty source wrote %d rows: %v", count, err)
		}

		filtered := ckom.NewCTE("picked_users", base.Where(ckom.In(u.ID, []int32{1, 4, 9})))
		cteID := ckom.DerivedCol(filtered, mappedID)
		cteName := ckom.DerivedCol(filtered, u.Name)
		cteTier := ckom.DerivedCol(filtered, u.Tier)
		computed := fn.MultiIf[int32](ckom.Lt(cteID, 3), ckom.Literal(ckom.Int32(), 1),
			ckom.Lt(cteID, 7), ckom.Literal(ckom.Int32(), 2), ckom.Literal(ckom.Int32(), 3))
		q := ckom.FromCTE(filtered).Select(ckom.As(computed, "rank"), cteTier, cteName, ckom.As(cteID, "source_key"))
		insert := ckom.InsertFromSelect(table, q).TargetMap(mapping)
		compiled, err := insert.ToSQL()
		must(err)
		if !strings.HasPrefix(compiled.Statement, "INSERT INTO ") ||
			!strings.Contains(compiled.Statement, "(`rank`, `tier`, `name`, `user_id`) WITH ") ||
			!strings.Contains(compiled.Statement, "`picked_users` AS (SELECT") || compiled.Body != "" {
			t.Fatalf("unexpected INSERT SELECT CTE SQL: %s", compiled.Statement)
		}
		log := ckom.WithExecSettings(ckom.Settings{"log_queries": 1, "log_queries_probability": 1})
		must(insert.Exec(ctx, writer, ckom.WithQueryID(successID), log))

		got, err := target.OrderBy(ckom.Asc(id)).Select5(id, name, rank, doubled, label).All(ctx, writer)
		must(err)
		expected, err := source.Where(ckom.In(u.ID, []int32{1, 4, 9})).OrderBy(ckom.Asc(u.ID)).Select2(u.ID, u.Name).All(ctx, client)
		must(err)
		if len(got) != 3 || len(expected) != 3 || got[0].V2 != "alice" {
			t.Fatalf("CTE output = %+v, source = %+v", got, expected)
		}
		for i, row := range got {
			wantLabel := []string{"1", "4", "9"}[i]
			if row.V1 != expected[i].V1 || row.V2 != expected[i].V2 || row.V3 != int32(i+1) ||
				row.V4 != row.V1*2 || row.V5 != row.V2+":"+wantLabel {
				t.Fatalf("wrong computed row %d: %+v", i, row)
			}
		}
		written, err := waitQueryLog(ctx, admin, successID, 10*time.Second)
		if err != nil || written.QueryID != successID || written.Type != "QueryFinish" || written.WrittenRows != 3 {
			t.Fatalf("success query log = %+v (error: %v)", written, err)
		}

		badRank := ckom.RawExpr(cksql.Build("intDiv(", u.ID, ", toInt32(0))"), ckom.Int32())
		badQuery := source.Where(ckom.Eq(u.ID, 2)).Select(mappedID, u.Tier, u.Name, ckom.As(badRank, "rank"))
		err = ckom.InsertFromSelect(table, badQuery).TargetMap(mapping).Exec(ctx, writer, ckom.WithQueryID(failureID), log)
		e, ok := errors.AsType[*ckom.Error](err)
		if !ok || e.QueryID != failureID || e.Operation != "INSERT" || e.ClickHouseCode != 153 ||
			e.ClickHouseName != "ILLEGAL_DIVISION" || e.ExecutionState != ckom.ExecutionStateRejected {
			t.Fatalf("runtime insert failure = %#v (error: %v)", e, err)
		}
		for _, wantID := range []string{successID, failureID} {
			select {
			case event := <-events:
				if event.start.QueryID != wantID || event.start.SessionID != "" ||
					event.start.Operation != "INSERT" || event.start.Mode != "insert" || event.start.Table != table.Name() {
					t.Fatalf("wrong observer metadata: %+v", event.start)
				}
				if wantID == successID && event.end.ErrorKind != "" ||
					wantID == failureID && (event.end.ErrorKind != ckom.ErrorKindRequestFailed ||
						event.end.ExecutionState != ckom.ExecutionStateRejected || event.end.Error.ClickHouseCode != 153) {
					t.Fatalf("wrong insert observer outcome for %q: %+v", wantID, event.end)
				}
			default:
				t.Fatalf("missing insert observer event for %q", wantID)
			}
		}

		for _, test := range []struct {
			insert ckom.InsertSelectBuilder
			want   string
		}{
			{ckom.InsertFromSelect(table, source.Select(u.Name, u.Tier)), "missing required column"},
			{ckom.InsertFromSelect(table, source.Select(mappedID, u.Name, u.Tier, ckom.As(u.ID, "doubled_id"))).TargetMap(mapping), "generated column"},
		} {
			err := test.insert.Exec(ctx, writer)
			e, ok := errors.AsType[*ckom.Error](err)
			if !ok || e.Kind != ckom.ErrorKindClientValidation || e.ExecutionState != ckom.ExecutionStateNotSent ||
				!strings.Contains(e.Message, test.want) {
				t.Fatalf("expected preflight rejection containing %q: %v", test.want, err)
			}
		}

		for _, userID := range []int32{11, 12} {
			q := source.Select(u.Tier, u.Name, u.ID).Where(ckom.Eq(u.ID, userID))
			must(ckom.InsertFromSelect(table, q, tier, name, id).Exec(ctx, writer))
		}
		must(ckom.Insert(table).Values(ckom.Value(id, 13), ckom.Value(name, "values path"), ckom.Value(tier, "manual")).Exec(ctx, writer))
		read, err := target.Where(ckom.Gte(id, 10)).OrderBy(ckom.Asc(id)).Select2(id, rank).All(ctx, writer)
		must(err)
		want := []ckom.Row2[int32, int32]{{V1: 11, V2: 7}, {V1: 12, V2: 7}, {V1: 13, V2: 7}}
		if !slices.Equal(read, want) {
			t.Fatalf("accumulated rows = %+v, want %+v", read, want)
		}
		count, err := target.CountRows().One(ctx, writer)
		if err != nil || count != 6 {
			t.Fatalf("total after successful and failed inserts = %d (error: %v)", count, err)
		}
	})
}

func TestInsertFromSelectOrderedAndLargeTypedProjection(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ifs_session(t, client, func(t *testing.T, session *ckom.Session) {
			ctx := t.Context()
			u := usersTable
			topBuilder := ckom.NewTableBuilder(uniqueTempName("ifs_top_users"), ckom.Memory{})
			topID := addColumn(topBuilder, "id", ckom.Int32())
			topTier := addColumn(topBuilder, "tier", ckom.String())
			top := topBuilder.Build()
			ifs_temp(t, session, top)
			topQuery := ckom.From(u.Table).Where(ckom.Lte(u.ID, 20)).OrderBy(ckom.Desc(u.ID)).
				LimitBy(1, u.Tier).Select(u.ID, u.Tier)
			if err := ckom.InsertFromSelect(top, topQuery).Exec(ctx, session); err != nil {
				t.Fatal(err)
			}
			result, err := ckom.From(top).OrderBy(ckom.Asc(topTier)).Select2(topTier, topID).All(ctx, session)
			if err != nil {
				t.Fatal(err)
			}
			want := ckom.From(u.Table).Where(ckom.Lte(u.ID, 20)).GroupBy(u.Tier).OrderBy(ckom.Asc(u.Tier))
			expected, err := want.Select2(u.Tier, fn.Max(u.ID)).All(ctx, client)
			if err != nil || len(expected) < 2 || !slices.Equal(result, expected) {
				t.Fatalf("top per tier = %v, max(id) by tier = %v (error: %v)", result, expected, err)
			}

			w := webEventsTable
			b := ckom.NewTableBuilder(uniqueTempName("ifs_event_projection"), ckom.Memory{})
			event := addColumn(b, "event_id", ckom.UInt64())
			country := addColumn(b, "country", ckom.LowCardinality(ckom.String()))
			at := addColumn(b, "viewed_at", ckom.DateTime64(3))
			amount := addColumn(b, "revenue", ckom.Decimal(18, 2))
			tags := addColumn(b, "tags", ckom.Array(ckom.String()))
			table := b.Build()
			ifs_temp(t, session, table)
			const volume uint64 = 10_000
			source := ckom.From(w.Table).OrderBy(ckom.Asc(w.EventID))
			insert := ckom.InsertFromSelect(table, source.Select(w.Tags, w.ViewedAt, w.EventID, w.Revenue, w.Country).Limit(volume))
			if err := insert.Exec(ctx, session); err != nil {
				t.Fatal(err)
			}
			target := ckom.From(table)
			var count, sum, maximum uint64
			rows, err := session.QueryRaw(ctx, "SELECT count(), sum(event_id), max(event_id) FROM "+table.Name())
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			if !rows.Next() {
				t.Fatalf("missing large insert aggregate: %v", rows.Err())
			}
			if err := rows.ScanRow(&count, &sum, &maximum); err != nil || count != volume || sum != volume*(volume+1)/2 || maximum != volume {
				t.Fatalf("large projection count=%d sum=%d max=%d, error: %v", count, sum, maximum, err)
			}
			if rows.Next() || rows.Err() != nil {
				t.Fatalf("unexpected aggregate result tail: %v", rows.Err())
			}

			samples := []uint64{1, 8, 4_177, volume}
			before, err := source.Where(ckom.In(w.EventID, samples)).Select5(w.EventID, w.Country, w.ViewedAt, w.Revenue, w.Tags).All(ctx, client)
			if err != nil {
				t.Fatal(err)
			}
			after, err := target.Where(ckom.In(event, samples)).OrderBy(ckom.Asc(event)).Select5(event, country, at, amount, tags).All(ctx, session)
			if err != nil || len(before) != len(samples) || len(after) != len(samples) {
				t.Fatalf("read %d source and %d target rows for %v (error: %v)", len(before), len(after), samples, err)
			}
			for i, got := range after {
				want := before[i]
				if got.V1 != want.V1 || got.V2 != want.V2 || !got.V3.Time().Equal(want.V3.Time()) || got.V3.Precision() != 3 ||
					!got.V4.Equal(want.V4) || !slices.Equal(got.V5, want.V5) {
					t.Fatalf("typed event %d = %+v, want %+v", i, got, want)
				}
			}
		})
	})
}

func TestInsertFromSelectPersistentGroupedSummary(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		b := ckom.NewTableBuilder(uniqueTempName("ifs_user_daily_summary"), ckom.NewMergeTree())
		day := addColumn(b, "day", ckom.Date())
		user := addColumn(b, "user_id", ckom.Int32())
		events := addColumn(b, "total_events", ckom.UInt64())
		revenue := addColumn(b, "total_revenue", ckom.Decimal(18, 2))
		table := b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{day, user}})
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := client.DropTable(ctx, table, ckom.DropOptions{IfExists: true}); err != nil {
				t.Error(err)
			}
		})
		if err := client.CreateTable(ctx, table); err != nil {
			t.Fatal(err)
		}
		w := webEventsTable
		eventMonth, total := fn.ToStartOfMonth(w.ViewedAt), fn.Count()
		grouped := ckom.From(w.Table).Where(ckom.Lte(w.UserID, 4)).GroupBy(eventMonth, w.UserID).Having(ckom.Gt(total, 1)).
			Select(ckom.As(eventMonth, "day"), w.UserID, ckom.As(total, "total_events"),
				ckom.As(ckom.Cast(fn.SumDecimal(w.Revenue), ckom.Decimal(18, 2)), "total_revenue"))
		err := ckom.InsertFromSelect(table, grouped).Exec(ctx, client, ckom.WithExecSettings(ckom.Settings{"async_insert": 0}))
		if err != nil {
			t.Fatal(err)
		}
		totals, err := ckom.From(table).OrderBy(ckom.Asc(day), ckom.Asc(user)).Select4(day, user, events, revenue).All(ctx, client)
		if err != nil || len(totals) != 8 {
			t.Fatalf("grouped result = %v (error: %v)", totals, err)
		}
		for _, row := range totals {
			var wantCount uint64
			var wantTotal cktype.Decimal
			q := cksql.Format(`SELECT count(), toDecimal64(sum(revenue), 2) FROM web_events
				WHERE user_id = ? AND toStartOfMonth(viewed_at) = toDate(?)`, row.V2, row.V1.String())
			err := scanOne(ctx, client, q, &wantCount, &wantTotal)
			if err != nil || wantCount <= 1 || row.V3 != wantCount || !row.V4.Equal(wantTotal) {
				t.Fatalf("summary row = %+v, source count=%d total=%s (error: %v)", row, wantCount, wantTotal, err)
			}
		}
	})
}

func TestInsertFromSelectNestedProjectionRules(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ifs_session(t, client, func(t *testing.T, session *ckom.Session) {
			ctx := t.Context()
			sourceBuilder := ckom.NewTableBuilder(uniqueTempName("ifs_nested_source"), ckom.Memory{})
			sourceID := addColumn(sourceBuilder, "id", ckom.UInt32())
			sku, qty := ckom.Field("sku", ckom.String()), ckom.Field("qty", ckom.UInt32())
			state := ckom.Field("state", ckom.String())
			seq := ckom.Field("seq", ckom.UInt8())
			lines := addColumn(sourceBuilder, "lines", ckom.Nested(sku, qty, ckom.Field("debug", ckom.String())))
			history := addColumn(sourceBuilder, "history", ckom.Nested(state, seq))
			source := sourceBuilder.Build()

			targetBuilder := ckom.NewTableBuilder(uniqueTempName("ifs_nested_target"), ckom.Memory{})
			id := addColumn(targetBuilder, "id", ckom.UInt32())
			items := ckom.AddColumn(targetBuilder, ckom.Column("items", ckom.Nested(sku, qty)).RequiredOnInsert())
			status := addColumn(targetBuilder, "status", ckom.Nested(state, seq))
			target := targetBuilder.Build()

			// Unflattened source groups expose named tuple subcolumns to the SELECT.
			ifs_temp(t, session.WithSettings(ckom.Settings{"flatten_nested": 0}), source)
			ifs_temp(t, session.WithSettings(ckom.Settings{"flatten_nested": 1}), target)
			if err := session.Exec(ctx, "INSERT INTO "+source.Name()+` VALUES
				(1, [('a', 2, 'private-a'), ('b', 5, 'private-b')], [('created', 1), ('paid', 2), ('shipped', 3)]),
				(2, [('c', 8, 'private-c')], [('created', 1)]),
				(3, [], [])`); err != nil {
				t.Fatal(err)
			}
			q := ckom.From(source).Where(ckom.Lte(sourceID, 2)).Select(sourceID, lines, history)
			cte := ckom.NewCTE("archive_source", q)
			projection := ckom.FromCTE(cte).Select(ckom.As(ckom.DerivedCol(cte, history), "status"),
				ckom.DerivedCol(cte, sourceID), ckom.As(ckom.DerivedCol(cte, lines), "item_projection"))
			archive := ckom.InsertFromSelect(target, projection).TargetMap(map[string]string{"item_projection": "items"})
			compiled, err := archive.ToSQL()
			if err != nil {
				t.Fatal(err)
			}
			for _, part := range []string{"`items.sku`", "`items.qty`", "`status.state`", "`status.seq`",
				"`item_projection`.`sku`", "`item_projection`.`qty`", "FROM (WITH "} {
				if !strings.Contains(compiled.Statement, part) {
					t.Errorf("nested projection missing %q in %s", part, compiled.Statement)
				}
			}
			if strings.Contains(compiled.Statement, "`items.debug`") {
				t.Fatalf("source-only field present in target projection: %s", compiled.Statement)
			}
			if err := archive.Exec(ctx, session); err != nil {
				t.Fatal(err)
			}
			subset := ckom.From(source).Where(ckom.Eq(sourceID, 3)).Select(sourceID, ckom.As(lines, "items"))
			if err := ckom.InsertFromSelect(target, subset).Exec(ctx, session); err != nil {
				t.Fatalf("omit optional Nested group: %v", err)
			}

			for _, test := range []struct {
				insert ckom.InsertSelectBuilder
				want   string
			}{
				{ckom.InsertFromSelect(target, ckom.From(source).Select(sourceID)), "missing required column"},
				{ckom.InsertFromSelect(target, ckom.From(source).Select(sourceID,
					ckom.As(ckom.RawExpr(cksql.Raw("[]"), ckom.Nested(sku, qty)), "items"))), "direct Nested reference"},
				{ckom.InsertFromSelect(source, ckom.From(target).Select(id, ckom.As(items, "lines"), ckom.As(status, "history"))), "missing field \"debug\""},
			} {
				err := test.insert.Exec(ctx, session)
				e, ok := errors.AsType[*ckom.Error](err)
				if !ok || e.Kind != ckom.ErrorKindClientValidation || e.ExecutionState != ckom.ExecutionStateNotSent ||
					!strings.Contains(e.Message, test.want) {
					t.Fatalf("expected Nested preflight failure containing %q, got %v", test.want, err)
				}
			}

			sql := "SELECT id, `items.sku`, `items.qty`, `status.state`, `status.seq` FROM " + target.Name() + " ORDER BY id"
			rows, err := session.QueryRaw(ctx, sql)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			for i, want := range []struct {
				skus, states []string
				quantities   []uint32
				sequences    []uint8
			}{
				{[]string{"a", "b"}, []string{"created", "paid", "shipped"}, []uint32{2, 5}, []uint8{1, 2, 3}},
				{[]string{"c"}, []string{"created"}, []uint32{8}, []uint8{1}},
				{},
			} {
				var gotID uint32
				var skus, states []string
				var quantities []uint32
				var sequences []uint8
				if !rows.Next() {
					t.Fatalf("missing archive row %d: %v", i+1, rows.Err())
				}
				if err := rows.ScanRow(&gotID, &skus, &quantities, &states, &sequences); err != nil ||
					gotID != uint32(i+1) || !slices.Equal(skus, want.skus) || !slices.Equal(quantities, want.quantities) ||
					!slices.Equal(states, want.states) || !slices.Equal(sequences, want.sequences) {
					t.Fatalf("archive row %d: items=(%v, %v) history=(%v, %v) (error: %v)", gotID, skus, quantities, states, sequences, err)
				}
			}
			if rows.Next() || rows.Err() != nil {
				t.Fatalf("unexpected archive result tail: %v", rows.Err())
			}
		})
	})
}
