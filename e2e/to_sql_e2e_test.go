//go:build e2e

package e2e_test

import (
	"context"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

func TestToSQL(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		transport := tsqlTransport(t, protocol)
		u, p, w := usersTable, petsTable, webEventsTable
		users := ckom.From(u.Table)

		t.Run("CTE joined to a table", func(t *testing.T) {
			monthly := ckom.NewCTE("monthly", ckom.From(w.Table).
				Where(ckom.Lt(w.UserID, 6)).GroupBy(w.UserID).
				Select(w.UserID, ckom.As(fn.SumDecimal(w.Revenue), "total")))
			userID := ckom.DerivedCol(monthly, w.UserID)
			query := ckom.FromCTE(monthly).InnerJoin(u.Table, ckom.EqExpr(u.ID, userID)).
				OrderBy(ckom.Asc(userID)).Select2(userID, u.Name)
			tsqlCheckSelect(t, client, transport, query, false)
		})

		t.Run("boolean operators, between, in and like", func(t *testing.T) {
			pred := ckom.And(
				ckom.Or(ckom.Eq(u.Tier, "gold"), ckom.Eq(u.Tier, "silver"), ckom.Like(u.Name, "%a%")),
				ckom.Between(u.ID, 1, 8),
				ckom.In(u.ID, []int32{1, 2, 3, 4, 5, 6}),
				ckom.Not(ckom.Eq(u.Name, "nobody")),
			)
			query := users.Where(pred).OrderBy(ckom.Asc(u.ID)).Select2(u.ID, u.Name)
			tsqlCheckSelect(t, client, transport, query, false)
		})

		t.Run("left join with forced settings", func(t *testing.T) {
			type joinedRow struct {
				ID           int32                            `db:"id"`
				Name         string                           `db:"name"`
				Tier         string                           `db:"tier"`
				CreatedAt    cktype.DateTime64                `db:"created_at"`
				PetID        cktype.Option[int32]             `db:"pet_id"`
				PetOwnerID   cktype.Option[int32]             `db:"owner_id"`
				PetName      cktype.Option[string]            `db:"pet_name"`
				PetCreatedAt cktype.Option[cktype.DateTime64] `db:"pet_created_at"`
			}
			left, joined := users.LeftJoinScoped(p.Table, ckom.EqExpr(u.ID, p.OwnerID))
			query := left.OrderBy(ckom.Asc(u.ID), ckom.Asc(p.ID)).ScanStructs[joinedRow](
				u.ID, u.Name, u.Tier, u.CreatedAt,
				ckom.As(ckom.JoinedNullable(joined, p.ID), "pet_id"),
				ckom.JoinedNullable(joined, p.OwnerID), ckom.JoinedNullable(joined, p.PetName),
				ckom.As(ckom.JoinedNullable(joined, p.CreatedAt), "pet_created_at"),
			)
			tsqlCheckSelect(t, client, transport, query, true)
		})

		t.Run("subquery in a condition", func(t *testing.T) {
			owners := ckom.From(p.Table).Select(ckom.As(p.OwnerID, "id"))
			query := users.Where(ckom.InSubquery(u.ID, owners)).OrderBy(ckom.Asc(u.ID)).Select1(u.ID)
			tsqlCheckSelect(t, client, transport, query, false)
		})

		t.Run("ASOF left join", func(t *testing.T) {
			f, q := tradeFillsTable, quoteSnapshotsTable
			fills, quotes := ckom.From(f.Table).AsofLeftJoinScoped(q.Table, ckom.And(
				ckom.EqExpr(f.Symbol, q.Symbol), ckom.GteExpr(f.FilledAt, q.QuoteTime),
			))
			query := fills.Where(ckom.Lte(f.TradeID, 3)).OrderBy(ckom.Asc(f.TradeID)).
				Select2(f.TradeID, ckom.JoinedNullable(quotes, q.Bid))
			tsqlCheckSelect(t, client, transport, query, true)
		})

		t.Run("pretty values and insert select", func(t *testing.T) {
			tsqlCheckInserts(t, client, transport)
		})
	})
}

// A standalone transport can replay compiler-owned parameters and a separate body verbatim.
func tsqlTransport(t *testing.T, protocol ckom.Protocol) ckom.Transport {
	t.Helper()
	cfg := baseConfig(protocol, os.Getenv("CKOM_E2E_DATABASE"))
	open := ckom.NewHTTPTransport
	if protocol == ckom.ProtocolNative {
		open = ckom.NewNativeTransport
	}
	transport, err := open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if closer, ok := transport.(io.Closer); ok {
		t.Cleanup(func() {
			if err := closer.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	return transport
}

func tsqlReplay(t *testing.T, transport ckom.Transport, compiled ckom.CompiledQuery, mode string) [][]any {
	t.Helper()
	var requestSettings ckom.Settings
	if mode == "insert" {
		requestSettings = ckom.Settings{"async_insert": 0}
	}
	settings, err := ckom.MergeSettings(compiled.DefaultSettings, experimentalSettings, requestSettings, compiled.ForcedSettings)
	if err != nil {
		t.Fatal(err)
	}
	req := ckom.TransportRequest{
		Mode: mode, SQL: compiled.Statement, Body: compiled.Body, Settings: settings,
		Params: compiled.Params, ParamTypes: compiled.ParamTypes, HTTPParams: compiled.HTTPParams,
	}
	if compiled.Body != "" {
		req.Format = "Values"
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	res, err := transport.Execute(ctx, req)
	if err != nil {
		t.Fatalf("replay %s: %v", compiled.Statement, err)
	}
	if res.Stream == nil {
		return res.Rows
	}
	defer func() {
		if err := res.Stream.Close(); err != nil {
			t.Error(err)
		}
	}()
	rows := res.Rows
	for res.Stream.Next() {
		rows = append(rows, res.Stream.Row())
	}
	if err := res.Stream.Err(); err != nil {
		t.Fatal(err)
	}
	return rows
}

func tsqlCheckSelect[T any](t *testing.T, client *ckom.Client, transport ckom.Transport, query ckom.QueryRows[T], forcesNulls bool) {
	t.Helper()
	expected, err := query.All(t.Context(), client)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := query.ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	pretty, err := query.ToSQL(ckom.PrettySQL())
	if err != nil {
		t.Fatal(err)
	}
	if plain.Statement == pretty.Statement || !strings.Contains(pretty.Statement, "\n") {
		t.Fatalf("expected a multiline pretty statement, got %q", pretty.Statement)
	}
	if !reflect.DeepEqual(plain.Params, pretty.Params) || !reflect.DeepEqual(plain.ParamTypes, pretty.ParamTypes) ||
		!reflect.DeepEqual(plain.HTTPParams, pretty.HTTPParams) || !reflect.DeepEqual(plain.ForcedSettings, pretty.ForcedSettings) ||
		!reflect.DeepEqual(plain.DefaultSettings, pretty.DefaultSettings) {
		t.Fatal("pretty SQL changed compiled parameters or settings")
	}
	if forcesNulls && plain.ForcedSettings["join_use_nulls"] != 1 {
		t.Fatalf("join_use_nulls = %v, want 1", plain.ForcedSettings["join_use_nulls"])
	}

	plainRows := tsqlReplay(t, transport, plain, "query")
	prettyRows := tsqlReplay(t, transport, pretty, "query")
	if len(plainRows) == 0 || len(plainRows) != len(expected) {
		t.Fatalf("plain row count = %d, want %d nonempty builder rows", len(plainRows), len(expected))
	}
	if len(prettyRows) != len(plainRows) {
		t.Fatalf("pretty row count = %d, want %d", len(prettyRows), len(plainRows))
	}
	for i, row := range plainRows {
		if !reflect.DeepEqual(prettyRows[i], row) {
			t.Fatalf("pretty row %d = %v, want %v", i, prettyRows[i], row)
		}
	}
}

func tsqlCheckInserts(t *testing.T, client *ckom.Client, transport ckom.Transport) {
	t.Helper()
	ctx := t.Context()
	create := func(prefix string) (ckom.Table[ckom.Memory], ckom.WritableCol[uint32], ckom.WritableCol[string]) {
		t.Helper()
		builder := ckom.NewTableBuilder(uniqueTempName(prefix), ckom.NewMemory())
		id := addColumn(builder, "id", ckom.UInt32())
		name := addColumn(builder, "name", ckom.String())
		table := builder.Build(ckom.TableOptions{})
		t.Cleanup(func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := client.DropTable(cleanupCtx, table, ckom.DropOptions{IfExists: true}); err != nil {
				t.Errorf("drop %s: %v", table.Name(), err)
			}
		})
		if err := client.CreateTable(ctx, table); err != nil {
			t.Fatal(err)
		}
		return table, id, name
	}
	source, sourceID, sourceName := create("tosql_source")
	target, targetID, targetName := create("tosql_target")
	want := []ckom.Row2[uint32, string]{
		{V1: 1, V2: "a, b"},
		{V1: 2, V2: "it's (x), (y)"},
		{V1: 3, V2: "line\nbreak"},
	}

	values := ckom.Insert(source)
	for _, row := range want {
		values = values.Values(ckom.Value(sourceID, row.V1), ckom.Value(sourceName, row.V2))
	}
	compiled, err := values.ToSQL(ckom.PrettySQL())
	if err != nil {
		t.Fatal(err)
	}
	const body = `(1, 'a, b'), (2, 'it\'s (x), (y)'), (3, 'line\nbreak')`
	if compiled.Body != body {
		t.Fatalf("VALUES body = %q, want %q", compiled.Body, body)
	}
	tsqlReplay(t, transport, compiled, "insert")

	checkRows := func(query ckom.QueryRows[ckom.Row2[uint32, string]], want []ckom.Row2[uint32, string]) {
		t.Helper()
		got, err := query.All(ctx, client)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("inserted rows = %+v, want %+v (error: %v)", got, want, err)
		}
	}
	checkRows(ckom.From(source).OrderBy(ckom.Asc(sourceID)).Select2(sourceID, sourceName), want)

	selected := ckom.From(source).Where(ckom.Gte(sourceID, 2)).Select(sourceID, sourceName)
	copied, err := ckom.InsertFromSelect(target, selected).ToSQL(ckom.PrettySQL())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(copied.Statement, " SELECT ") || !strings.Contains(copied.Statement, "\nFROM ") ||
		!strings.Contains(copied.Statement, "\nWHERE ") {
		t.Fatalf("expected a multiline INSERT SELECT, got %q", copied.Statement)
	}
	tsqlReplay(t, transport, copied, "insert")
	checkRows(ckom.From(target).OrderBy(ckom.Asc(targetID)).Select2(targetID, targetName), want[1:])
}
