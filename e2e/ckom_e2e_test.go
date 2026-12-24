//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"embed"
	"log/slog"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/clickhousev2"
	"github.com/ecospec/go-ckom/ckexec/stdsql"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

//go:embed testdata/embed_probe.sql
var embedFS embed.FS

func TestAllDriversDialectTypesAndSessions(t *testing.T) {
	type orderTbl struct {
		schema.Table[orderTbl, schema.CapFinalizable]
		ID      schema.Col[uint64]
		Status  schema.Col[string]
		Amount  schema.Col[cktype.Decimal]
		Created schema.Col[time.Time]
		Note    schema.Col[cktype.Nullable[string]]
		UID     schema.Col[cktype.UUID]
		IP      schema.Col[netip.Addr]
	}
	type orderRow struct {
		ID      uint64                  `ch:"id"`
		Status  string                  `ch:"status"`
		Amount  cktype.Decimal          `ch:"amount"`
		Created time.Time               `ch:"created"`
		Note    cktype.Nullable[string] `ch:"note"`
		UID     cktype.UUID             `ch:"uid"`
		IP      netip.Addr              `ch:"ip"`
	}
	type custTbl struct {
		schema.Table[custTbl, schema.CapPlain]
		ID   schema.Col[uint64]
		Name schema.Col[string]
	}
	type tmpTbl struct {
		schema.Table[tmpTbl, schema.CapPlain]
		K schema.Col[int64]
	}

	drivers := []struct {
		name string
		open func(*testing.T) e2eExec
	}{
		{"clickhousev2-native", func(t *testing.T) e2eExec { return openV2(t, clickhouse.Native) }},
		{"clickhousev2-http", func(t *testing.T) e2eExec { return openV2(t, clickhouse.HTTP) }},
		{"chgo-native", func(t *testing.T) e2eExec { return openChGo(t) }},
	}

	for _, dc := range drivers {
		t.Run(dc.name, func(t *testing.T) {
			drv := dc.open(t)
			if err := drv.Ping(t.Context()); err != nil {
				t.Fatal(err)
			}
			orders := schema.Define(uid("orders"), func(tb *orderTbl, d *schema.Def[schema.CapFinalizable]) {
				tb.ID, tb.Status = d.Col("id", schema.UInt64()), d.Col("status", schema.LowCardinality(schema.String()))
				tb.Amount, tb.Created = d.Col("amount", schema.Decimal(20, 4)), d.Col("created", schema.DateTime64(6, "UTC"))
				tb.Note, tb.UID, tb.IP = d.Col("note", schema.Nullable(schema.String())), d.Col("uid", schema.UUID()), d.Col("ip", schema.IPv4())
				d.Engine(schema.ReplacingMergeTree(tb.Created))
				d.OrderBy(tb.ID)
			})
			custs := schema.Define(uid("custs"), func(tb *custTbl, d *schema.Def[schema.CapPlain]) {
				tb.ID, tb.Name = d.Col("id", schema.UInt64()), d.Col("name", schema.String())
				d.Engine(schema.Memory())
			})
			createTable(t, drv, orders)
			createTable(t, drv, custs)

			t0 := time.Date(2026, 6, 1, 12, 0, 0, 123456000, time.UTC)
			u1 := cktype.MustParseUUID("01020304-0506-4708-890a-0b0c0d0e0f10")
			ip1 := netip.MustParseAddr("10.0.0.1")
			rows := []orderRow{
				{1, "paid", cktype.MustParseDecimal("125.5000"), t0, cktype.Some("first"), u1, ip1},
				{2, "paid", cktype.MustParseDecimal("74.5000"), t0.Add(time.Second), cktype.Null[string](), u1, ip1},
				{3, "void", cktype.MustParseDecimal("10.0000"), t0.Add(2 * time.Second), cktype.Some("skip"), u1, ip1},
			}
			spec, _ := query.InsertInto(orders).BatchSpec()
			if err := ckexec.InsertStructs(t.Context(), drv, spec, rows); err != nil {
				t.Fatal(err)
			}
			if _, err := ckexec.Run(t.Context(), drv, query.InsertInto(custs).Row(custs.ID.Set(1), custs.Name.Set("alice"))); err != nil {
				t.Fatal(err)
			}

			// 5-tier read + CTE + LEFT JOIN + FINAL + Window + Embed SQL
			rp := ckexec.Bind(func(b *ckexec.Binder[orderRow], r *orderRow) {
				b.Bind(orders.ID, &r.ID)
				b.Bind(orders.Status, &r.Status)
				b.Bind(orders.Amount, &r.Amount)
				b.Bind(orders.Created, &r.Created)
				b.Bind(orders.Note, &r.Note)
				b.Bind(orders.UID, &r.UID)
				b.Bind(orders.IP, &r.IP)
			})
			sel := query.From(schema.Final(orders)).Select(orders.ID, orders.Status, orders.Amount, orders.Created, orders.Note, orders.UID, orders.IP).Where(orders.Status.Eq("paid")).OrderBy(orders.ID.Asc())
			var into []orderRow
			if _, err := ckexec.ReadInto(t.Context(), drv, sel, rp, &into); err != nil || len(into) != 2 || into[0].Amount.String() != "125.5000" || into[1].Note.Valid || into[0].UID != u1 || into[0].IP != ip1 {
				t.Fatalf("ReadInto = (%+v, %v)", into, err)
			}
			gotCount := 0
			for _, err := range ckexec.StreamMapped(t.Context(), drv, sel, rp) {
				if err != nil {
					t.Fatal(err)
				}
				gotCount++
				break
			}
			if gotCount != 1 {
				t.Fatalf("early stream cancel count = %d", gotCount)
			}
			sumAmt, err := ckexec.Scalar[cktype.Decimal](t.Context(), drv, query.From(schema.Final(orders)).Select(expr.Sum(orders.Amount)).Where(orders.Status.Eq("paid")))
			if err != nil || sumAmt.String() != "200.0000" {
				t.Fatalf("Scalar sum = (%v, %v)", sumAmt, err)
			}
			cte := query.CTE("paid", query.From(orders).Select(orders.ID, orders.Amount).Where(orders.Status.Eq("paid")))
			type joinRow struct {
				ID   uint64                  `ch:"id"`
				Name cktype.Nullable[string] `ch:"name"`
			}
			jRes, err := ckexec.ScanStructs[joinRow](t.Context(), drv, query.FromCTE(cte).LeftJoin(custs, cte.Col(orders.ID).EqExpr(custs.ID)).Select(cte.Col(orders.ID), expr.Nullable(custs.Name)).OrderBy(cte.Col(orders.ID).Asc()))
			if err != nil || len(jRes.Rows) != 2 || !jRes.Rows[0].Name.Valid || jRes.Rows[1].Name.Valid {
				t.Fatalf("CTE+LeftJoin = (%+v, %v)", jRes.Rows, err)
			}
			emb := cksql.Embed(embedFS, "testdata/embed_probe.sql", orders.Amount, orders, "paid", t0, uint64(5))
			if cur, err := ckexec.QueryDynamic(t.Context(), drv, emb); err != nil {
				t.Fatal(err)
			} else {
				n := 0
				for cur.Next(t.Context()) {
					n++
				}
				err := cur.Err()
				_ = cur.Close()
				if err != nil || n != 2 {
					t.Fatalf("embed rows = (%d, %v)", n, err)
				}
			}

			// External table (TSV + LowCardinality(Nullable(String)))
			ext := query.NewExternalTable("ext_e2e", "TabSeparated", []query.ExternalTableColumn{
				{Name: "k", TypeSQL: "Int64"}, {Name: "s", TypeSQL: "LowCardinality(Nullable(String))"},
			}, []byte("1\t\\N\n2\thello\n"))
			if cnt, err := ckexec.Scalar[uint64](t.Context(), drv, query.FromExternalTable(ext).Select(expr.Count())); err != nil || cnt != 2 {
				t.Fatalf("external table count = (%d, %v)", cnt, err)
			}

			// Session + LIFO temporary table + ckadmin LightweightDelete + SEC-005
			tmp := schema.DefineTemporary(uid("tmp_s"), func(tb *tmpTbl, d *schema.Def[schema.CapPlain]) {
				tb.K = d.Col("k", schema.Int64())
				d.Engine(schema.Memory())
			})
			if _, err := ckexec.RunInSession(t.Context(), drv, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
				if err := s.CreateTemporaryTable(ctx, tmp); err != nil {
					return struct{}{}, err
				}
				if _, err := ckexec.Run(ctx, s, query.InsertInto(tmp).Row(tmp.K.Set(42))); err != nil {
					return struct{}{}, err
				}
				v, err := ckexec.Scalar[int64](ctx, s, query.From(tmp).Select(tmp.K))
				if err != nil || v != 42 {
					t.Fatalf("temp table read = (%d, %v)", v, err)
				}
				return struct{}{}, nil
			}); err != nil {
				t.Fatal(err)
			}
			del, _ := ckadmin.LightweightDelete(orders, orders.Status.Eq("void")).ToSQL()
			if _, err := ckexec.Run(t.Context(), drv, del); err != nil {
				t.Fatal(err)
			}
			if _, err := ckexec.Run(t.Context(), drv, query.CompiledPlan{Statement: "SELECT * FROM nonexistent_table_sec005"}); err == nil {
				t.Fatal("expected error")
			} else if ce, ok := ckexec.AsClickHouseError(err); !ok || strings.Contains(ce.Error(), "nonexistent_table_sec005") {
				t.Fatalf("SEC-005 violation: %v", err)
			}
		})
	}
}

func TestClickHouse263TypesStdSQLObservabilityAndLoad(t *testing.T) {
	var logBuf bytes.Buffer
	drv := openV2(t, clickhouse.Native, clickhousev2.WithLogger(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	tc, _ := ckexec.ParseTraceparent("00-0102030405060708090a0b0c0d0e0f10-1112131415161718-01")
	if v, err := ckexec.Scalar[uint8](ckexec.ContextWithTrace(t.Context(), tc), drv, query.CompiledPlan{Statement: "SELECT 1"}); err != nil || v != 1 || !strings.Contains(logBuf.String(), "trace_id=0102030405060708090a0b0c0d0e0f10") {
		t.Fatalf("slog/trace = (%d, %v, %s)", v, err, logBuf.String())
	}

	// JSON + QBit DDL + roundtrip on ClickHouse 26.3
	type modernTbl struct {
		schema.Table[modernTbl, schema.CapMergeTree]
		ID  schema.Col[uint64]
		Doc schema.Col[cktype.JSONDoc]
		Vec schema.Col[cktype.QBit[float32]]
	}
	modern := schema.Define(uid("modern263"), func(tb *modernTbl, d *schema.Def[schema.CapMergeTree]) {
		tb.ID, tb.Doc, tb.Vec = d.Col("id", schema.UInt64()), d.Col("doc", schema.JSON()), d.Col("vec", schema.QBit(schema.Float32(), 2))
		d.Engine(schema.MergeTree())
		d.OrderBy(tb.ID)
	})
	createTable(t, drv, modern)
	doc, _ := cktype.ParseJSONDoc([]byte(`{"env":"prod","code":200}`))
	vec, _ := cktype.NewQBit([]float32{1.5, -2.5})
	spec, _ := query.InsertInto(modern).BatchSpec()
	ib, err := ckexec.NewInsertBlock(t.Context(), drv, spec)
	if err != nil {
		t.Fatal(err)
	}
	wID, _ := ib.Col(modern.ID)
	wDoc, _ := ib.Col(modern.Doc)
	wVec, _ := ib.Col(modern.Vec)
	wID.Append(1)
	wDoc.Append(doc)
	wVec.Append(vec)
	if err := ib.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	_ = ib.Close()
	if code, err := ckexec.Scalar[cktype.Nullable[int64]](t.Context(), drv, query.From(modern).Select(expr.JSONPath[int64](modern.Doc, schema.Int64(), "code"))); err != nil || !code.Valid || code.Val != 200 {
		t.Fatalf("JSON path = (%+v, %v)", code, err)
	}

	// stdsql.Wrap over clickhouse.OpenDB
	opt, _ := v2Opts(clickhouse.Native, e2eDB())
	db := clickhouse.OpenDB(opt)
	defer func() { _ = db.Close() }()
	w := stdsql.Wrap(db, stdsql.WithPositional())
	if got, err := ckexec.Scalar[uint8](t.Context(), w, query.CompiledPlan{Statement: "SELECT 1"}); err != nil || got != 1 {
		t.Fatalf("stdsql.Wrap = (%d, %v)", got, err)
	}

	// Optional 1M-row load test
	if os.Getenv("CKOM_E2E_LOAD") == "1" {
		chDrv := openChGo(t)
		var rows int
		if _, err := ckexec.ReadBlocks(t.Context(), chDrv, query.CompiledPlan{Statement: "SELECT number FROM numbers(1000000)"}, func(blk ckexec.ColumnBlock) error {
			rows += blk.Rows()
			return nil
		}); err != nil || rows != 1_000_000 {
			t.Fatalf("1M load = (%d, %v)", rows, err)
		}
	}
}
