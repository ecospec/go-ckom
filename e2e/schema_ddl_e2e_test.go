//go:build e2e

package e2e_test

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

func sddlOwnedRef(t *testing.T, client *ckom.Client, prefix string) ckom.TableRef {
	t.Helper()
	ref := ckom.TableRef{Name: uniqueTempName(prefix)}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := client.DropTableRef(ctx, ref, ckom.DropOptions{IfExists: true, Sync: true}); err != nil {
			t.Errorf("drop %s: %v", ref.Name, err)
		}
	})
	return ref
}

func sddlOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func sddlServerError(t *testing.T, err error, name string, code int) {
	t.Helper()
	got, ok := errors.AsType[*ckom.Error](err)
	if !ok || got.Kind != ckom.ErrorKindRequestFailed || got.ClickHouseName != name || got.ClickHouseCode != code {
		t.Fatalf("expected %s (%d), got %#v (error: %v)", name, code, got, err)
	}
}

func sddlShowCreate(t *testing.T, client *ckom.Client, ref ckom.TableRef) string {
	t.Helper()
	var ddl string
	sddlOK(t, scanOne(t.Context(), client, cksql.Build("SHOW CREATE TABLE ", ref), &ddl))
	return ddl
}

func TestSchemaDDLCreateModes(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		ref := sddlOwnedRef(t, client, "ddl_table")
		id := ckom.Column("id", ckom.Int32())
		note := ckom.Column("note", ckom.String())
		label := ckom.Column("label", ckom.String())
		build := func(cols ...ckom.AnyColumn) ckom.Table[ckom.MergeTree] {
			return ckom.NewTable(ref.Name, ckom.NewMergeTree(), ckom.TableOptions{
				Columns: cols, OrderBy: []ckom.AnyExpr{id},
			})
		}
		columnNames := func(want ...string) {
			t.Helper()
			rows, err := client.RawQueryFragment(ctx, cksql.Build("DESCRIBE TABLE ", ref))
			sddlOK(t, err)
			defer rows.Close()
			var got []string
			for rows.Next() {
				cells := rows.Row()
				name, ok := cells[0].(string)
				if !ok {
					t.Fatalf("DESCRIBE name has type %T", cells[0])
				}
				got = append(got, name)
			}
			sddlOK(t, rows.Err())
			if !slices.Equal(got, want) {
				t.Fatalf("columns = %v, want %v", got, want)
			}
		}

		original := build(id, note)
		originalID := ckom.BindWritable(original, id)
		originalNote := ckom.BindWritable(original, note)
		sddlOK(t, client.CreateTable(ctx, original))
		sddlServerError(t, client.CreateTable(ctx, original), "TABLE_ALREADY_EXISTS", 57)
		sddlOK(t, ckom.Insert(original).Values(ckom.Value(originalID, 1), ckom.Value(originalNote, "keep")).
			Exec(ctx, client, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})))
		sddlOK(t, client.CreateTable(ctx, build(id), ckom.ExportOptions{IfNotExists: true}))
		columnNames("id", "note")
		kept, err := ckom.From(original).Select2(originalID, originalNote).One(ctx, client)
		if err != nil || kept.V1 != 1 || kept.V2 != "keep" {
			t.Fatalf("IF NOT EXISTS preserved row = %+v, error = %v", kept, err)
		}

		replaced := build(id, label)
		replacedID := ckom.BindWritable(replaced, id)
		replacedLabel := ckom.BindWritable(replaced, label)
		ddl, err := ckom.CompileCreateTable(replaced)
		sddlOK(t, err)
		body, ok := strings.CutPrefix(ddl.Statement, "CREATE TABLE ")
		if !ok {
			t.Fatalf("unexpected CREATE TABLE: %s", ddl.Statement)
		}
		sddlOK(t, client.Exec(ctx, "CREATE OR REPLACE TABLE "+body))
		columnNames("id", "label")
		rows, err := ckom.From(replaced).Select2(replacedID, replacedLabel).All(ctx, client)
		if err != nil || len(rows) != 0 {
			t.Fatalf("replaced table rows = %v, want empty (error: %v)", rows, err)
		}
	})
}

func TestSchemaDDLMaterializedViews(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		eventsRef := sddlOwnedRef(t, client, "ddl_events")
		minutesRef := sddlOwnedRef(t, client, "ddl_minutes")
		viewRef := sddlOwnedRef(t, client, "ddl_minutes_mv")

		events := ckom.NewTableBuilder(eventsRef.Name, ckom.NewMergeTree())
		tenant := addColumn(events, "tenant", ckom.String())
		at := addColumn(events, "occurred_at", ckom.DateTime64(3, "UTC"))
		units := addColumn(events, "units", ckom.UInt64())
		eventTable := events.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{tenant, at}})

		minutes := ckom.NewTableBuilder(minutesRef.Name, ckom.NewAggregatingMergeTree())
		tenantID := addColumn(minutes, "tenant_id", ckom.String())
		bucket := addColumn(minutes, "minute", ckom.DateTime64(3, "UTC"))
		usage := addColumn(minutes, "usage_state", ckom.AggregateFunction[uint64]("sum", ckom.UInt64()))
		minuteTable := minutes.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{tenantID, bucket}})
		sddlOK(t, client.CreateTable(ctx, eventTable))
		sddlOK(t, client.CreateTable(ctx, minuteTable))

		minute := ckom.Cast(fn.ToStartOfInterval(at, fn.NewInterval(1, fn.UnitMinute), "UTC"), ckom.DateTime64(3, "UTC"))
		makeView := func(filter string) ckom.MaterializedView {
			return ckom.NewMaterializedView(viewRef.Name, ckom.MaterializedViewOptions{
				To: minuteTable,
				Select: ckom.From(eventTable).Where(ckom.EqExpr(tenant, ckom.Literal(ckom.String(), filter))).GroupBy(tenant, minute).
					Select(ckom.As(tenant, "tenant_id"), ckom.As(minute, "minute"), ckom.As(fn.SumState[uint64](units), "usage_state")),
			})
		}
		view := makeView("alpha")
		sddlOK(t, client.CreateMaterializedView(ctx, view))
		for i, stamp := range []string{"2026-01-01T00:00:10Z", "2026-01-01T00:00:40Z"} {
			sddlOK(t, ckom.Insert(eventTable).Values(
				ckom.Value(tenant, "alpha"), ckom.Value(at, cktype.MustParseDateTime64(stamp, 3)),
				ckom.Value(units, uint64(i+2)),
			).Exec(ctx, client, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})))
		}
		checkMinutes := func() {
			t.Helper()
			got, err := ckom.From(minuteTable).GroupBy(tenantID, bucket).Select3(tenantID, bucket, fn.SumMerge(usage)).One(ctx, client)
			want := cktype.MustParseDateTime64("2026-01-01T00:00:00Z", 3)
			if err != nil || got.V1 != "alpha" || !got.V2.Equal(want) || got.V3 != 5 {
				t.Fatalf("materialized minute = %+v, want alpha at %v with usage 5 (error: %v)", got, want, err)
			}
		}
		checkMinutes()

		stored := sddlShowCreate(t, client, viewRef)
		if !strings.Contains(stored, "'alpha'") || !strings.Contains(stored, "toStartOfInterval") || strings.Contains(stored, "{orm_param") {
			t.Fatalf("stored view did not inline its filter: %s", stored)
		}
		sddlOK(t, client.CreateMaterializedView(ctx, makeView("should-not-replace"), ckom.ExportOptions{IfNotExists: true}))
		if after := sddlShowCreate(t, client, viewRef); after != stored {
			t.Fatalf("IF NOT EXISTS changed the view:\nbefore: %s\nafter: %s", stored, after)
		}
		sddlServerError(t, client.CreateMaterializedView(ctx, view), "TABLE_ALREADY_EXISTS", 57)
		sddlOK(t, client.DropTableRef(ctx, viewRef, ckom.DropOptions{Sync: true}))
		checkMinutes()
	})
}

func TestSchemaDDLViewJoinSettings(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		srcRef := sddlOwnedRef(t, client, "ddl_src")
		dimRef := sddlOwnedRef(t, client, "ddl_dim")
		targetRef := sddlOwnedRef(t, client, "ddl_target")
		viewRef := sddlOwnedRef(t, client, "ddl_join_mv")
		src := ckom.NewTableBuilder(srcRef.Name, ckom.NewMemory())
		srcKey := addColumn(src, "k", ckom.UInt32())
		source := src.Build()
		dim := ckom.NewTableBuilder(dimRef.Name, ckom.NewMemory())
		dimKey := addColumn(dim, "k", ckom.UInt32())
		label := addColumn(dim, "label", ckom.String())
		dimension := dim.Build()
		dst := ckom.NewTableBuilder(targetRef.Name, ckom.NewMemory())
		key := addColumn(dst, "k", ckom.Nullable(ckom.UInt32()))
		dstLabel := addColumn(dst, "label", ckom.Nullable(ckom.String()))
		target := dst.Build()
		for _, table := range []ckom.AnyTable{source, dimension, target} {
			sddlOK(t, client.CreateTable(ctx, table))
		}
		query, scope := ckom.From(source).LeftJoinScoped(dimension, ckom.EqExpr(srcKey, dimKey))
		view := ckom.NewMaterializedView(viewRef.Name, ckom.MaterializedViewOptions{
			To: target, Select: query.Select(ckom.As(srcKey, "k"), ckom.As(ckom.JoinedNullable(scope, label), "label")),
		})
		sddlOK(t, client.CreateMaterializedView(ctx, view))
		stored := sddlShowCreate(t, client, viewRef)
		if !regexp.MustCompile("(?i)SETTINGS\\s+`?join_use_nulls`?\\s*=\\s*1").MatchString(stored) {
			t.Fatalf("view lost join_use_nulls: %s", stored)
		}
		sddlOK(t, ckom.Insert(source).Values(ckom.Value(srcKey, 7)).
			Exec(ctx, client, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})))
		checkTarget := func() {
			t.Helper()
			got, err := ckom.From(target).Select2(key, dstLabel).One(ctx, client)
			if err != nil || got.V1 != cktype.Some(uint32(7)) || !got.V2.IsNull() {
				t.Fatalf("target = %+v, want (7, NULL) (error: %v)", got, err)
			}
		}
		checkTarget()
		sddlOK(t, client.DropTableRef(ctx, viewRef, ckom.DropOptions{Sync: true}))
		checkTarget()
	})
}

func TestSchemaDDLDropTable(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		ref := sddlOwnedRef(t, client, "ddl_drop")
		b := ckom.NewTableBuilder(ref.Name, ckom.NewMergeTree())
		id := addColumn(b, "id", ckom.Int32())
		table := b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}})

		sddlServerError(t, client.DropTableRef(ctx, ref), "UNKNOWN_TABLE", 60)
		sddlOK(t, client.DropTableRef(ctx, ref, ckom.DropOptions{IfExists: true}))
		sddlOK(t, client.CreateTable(ctx, table))
		sddlOK(t, ckom.Insert(table).Values(ckom.Value(id, 1)).
			Exec(ctx, client, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})))
		sddlOK(t, client.DropTable(ctx, table, ckom.DropOptions{Sync: true}))
		_, err := ckom.From(table).Select1(id).All(ctx, client)
		sddlServerError(t, err, "UNKNOWN_TABLE", 60)
	})
}
