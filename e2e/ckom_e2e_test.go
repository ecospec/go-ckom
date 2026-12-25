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
			ext := query.NewExternalTable("ext_e2e", "TabSeparated", []byte("1\t\\N\n2\thello\n"),
				query.ExternalCol("k", schema.Int64()),
				query.ExternalCol("s", schema.LowCardinality(schema.Nullable(schema.String()))),
			)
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

	// JSON + Variant + Dynamic + QBit + Ticks64 + ckadmin DDL + InsertBlock reuse on ClickHouse 26.3
	type modernTbl struct {
		schema.Table[modernTbl, schema.CapMergeTree]
		ID   schema.Col[uint64]
		TsNs schema.Col[cktype.Ticks64]
		Doc  schema.Col[cktype.JSONDoc]
		Var  schema.Col[cktype.Variant]
		Dyn  schema.Col[cktype.Dynamic]
		Vec  schema.Col[cktype.QBit[float32]]
	}
	modern := schema.Define(uid("modern263"), func(tb *modernTbl, d *schema.Def[schema.CapMergeTree]) {
		tb.ID = d.Col("id", schema.UInt64())
		tb.TsNs = d.Col("ts_ns", schema.Ticks64(9, "UTC"))
		tb.Doc = d.Col("doc", schema.JSON())
		tb.Var = d.Col("var", schema.Variant(schema.Int64(), schema.String()))
		tb.Dyn = d.Col("dyn", schema.Dynamic())
		tb.Vec = d.Col("vec", schema.QBit(schema.Float32(), 2))
		d.Engine(schema.MergeTree())
		d.OrderBy(tb.ID)
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = ckexec.Run(ctx, drv, ckadmin.DropTable(modern, true).Sync())
	})
	if _, err := ckexec.Run(t.Context(), drv, ckadmin.CreateTable(modern, true)); err != nil {
		t.Fatal(err)
	}
	if _, err := ckexec.Run(t.Context(), drv, ckadmin.AddColumn(modern, "extra_tag", schema.String(), schema.Default(expr.Lit(schema.String(), "v1"))).Sync()); err != nil {
		t.Fatal(err)
	}
	if _, err := ckexec.Run(t.Context(), drv, ckadmin.DropColumn(modern, "extra_tag", true).Sync()); err != nil {
		t.Fatal(err)
	}
	tk0, _ := cktype.Ticks64FromTime(time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC), 9, "UTC")
	doc, _ := cktype.ParseJSONDoc([]byte(`{"env":"prod","code":200}`))
	vInt, _ := cktype.NewVariant("Int64", int64(42))
	dInt, _ := cktype.NewDynamic("Int64", int64(99))
	vec, _ := cktype.NewQBit([]float32{1.5, -2.5})
	spec, _ := query.InsertInto(modern).BatchSpec()
	ib, err := ckexec.NewInsertBlock(t.Context(), drv, spec)
	if err != nil {
		t.Fatal(err)
	}
	wID, _ := ib.Col(modern.ID)
	wTs, _ := ib.Col(modern.TsNs)
	wDoc, _ := ib.Col(modern.Doc)
	wVar, _ := ib.Col(modern.Var)
	wDyn, _ := ib.Col(modern.Dyn)
	wVec, _ := ib.Col(modern.Vec)
	wID.Append(1)
	wTs.Append(tk0)
	wDoc.Append(doc)
	wVar.Append(vInt)
	wDyn.Append(dInt)
	wVec.Append(vec)
	if err := ib.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Verify Commit -> Reset -> Append -> Commit reuse on InsertBlock
	ib.Reset()
	wID.Append(2)
	wTs.Append(tk0)
	wDoc.Append(doc)
	wVar.Append(vInt)
	wDyn.Append(dInt)
	wVec.Append(vec)
	if err := ib.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	_ = ib.Close()
	if _, err := ckexec.Run(t.Context(), drv, query.InsertInto(modern).Row(
		modern.ID.Set(3), modern.TsNs.Set(tk0), modern.Doc.Set(doc), modern.Var.Set(vInt), modern.Dyn.Set(dInt), modern.Vec.Set(vec),
	)); err != nil {
		t.Fatal(err)
	}
	type modernRow struct {
		ID   uint64               `ch:"id"`
		TsNs cktype.Ticks64       `ch:"ts_ns"`
		Doc  cktype.JSONDoc       `ch:"doc"`
		Var  cktype.Variant       `ch:"var"`
		Dyn  cktype.Dynamic       `ch:"dyn"`
		Vec  cktype.QBit[float32] `ch:"vec"`
	}
	mRes, err := ckexec.ScanStructs[modernRow](t.Context(), drv, query.From(modern).Select(modern.ID, modern.TsNs, modern.Doc, modern.Var, modern.Dyn, modern.Vec).OrderBy(modern.ID.Asc()))
	if err != nil || len(mRes.Rows) != 3 || mRes.Rows[0].TsNs.Precision != 9 || mRes.Rows[0].TsNs.TZ != "UTC" ||
		mRes.Rows[0].Var.Type() != "Int64" || mRes.Rows[2].Dyn.Type() != "Int64" || mRes.Rows[2].Dyn.Value() != int64(99) || !strings.Contains(mRes.Rows[0].Doc.String(), `"code":200`) {
		t.Fatalf("modern263 ScanStructs = (%+v, %v)", mRes.Rows, err)
	}
	avgCode, err := ckexec.Scalar[cktype.Nullable[float64]](t.Context(), drv, query.From(modern).Select(expr.AvgOpt(expr.JSONPath[int64](modern.Doc, schema.Int64(), "code"))))
	if err != nil || !avgCode.Valid || avgCode.Val != 200 {
		t.Fatalf("AvgOpt(JSONPath) = (%+v, %v)", avgCode, err)
	}
	qDist, err := ckexec.Scalar[float64](t.Context(), drv, query.From(modern).Select(expr.CosineDistanceQBit(modern.Vec, []float32{1.5, -2.5}, 32)).Where(modern.ID.Eq(1)))
	if err != nil || qDist > 1e-5 {
		t.Fatalf("CosineDistanceQBit = (%v, %v)", qDist, err)
	}

	// Verify chgo JSONDoc native read/write round-trip
	chDrvJSON := openChGo(t)
	type chJSONTbl struct {
		schema.Table[chJSONTbl, schema.CapMergeTree]
		ID  schema.Col[uint64]
		Doc schema.Col[cktype.JSONDoc]
	}
	chJT := schema.Define(uid("chgo_json263"), func(tb *chJSONTbl, d *schema.Def[schema.CapMergeTree]) {
		tb.ID, tb.Doc = d.Col("id", schema.UInt64()), d.Col("doc", schema.JSON())
		d.Engine(schema.MergeTree())
		d.OrderBy(tb.ID)
	})
	createTable(t, chDrvJSON, chJT)
	chSpec, _ := query.InsertInto(chJT).BatchSpec()
	if err := ckexec.InsertStructs(t.Context(), chDrvJSON, chSpec, []struct {
		ID  uint64         `ch:"id"`
		Doc cktype.JSONDoc `ch:"doc"`
	}{{1, doc}}); err != nil {
		t.Fatalf("chgo JSONDoc InsertStructs: %v", err)
	}
	chRows, err := ckexec.ScanStructs[struct {
		ID  uint64         `ch:"id"`
		Doc cktype.JSONDoc `ch:"doc"`
	}](t.Context(), chDrvJSON, query.From(chJT).Select(chJT.ID, chJT.Doc))
	if err != nil || len(chRows.Rows) != 1 || !strings.Contains(chRows.Rows[0].Doc.String(), `"code":200`) {
		t.Fatalf("chgo JSONDoc ScanStructs = (%+v, %v)", chRows.Rows, err)
	}

	// stdsql.Wrap over clickhouse.OpenDB
	opt, _ := v2Opts(clickhouse.Native, e2eDB())
	db := clickhouse.OpenDB(opt)
	defer func() { _ = db.Close() }()
	w := stdsql.Wrap(db, stdsql.WithPositional())
	if got, err := ckexec.Scalar[uint8](t.Context(), w, query.CompiledPlan{Statement: "SELECT 1"}); err != nil || got != 1 {
		t.Fatalf("stdsql.Wrap = (%d, %v)", got, err)
	}
	if _, err := ckexec.Run(t.Context(), w,
		query.InsertInto(chJT).Row(chJT.ID.Set(2), chJT.Doc.Set(doc)).Settings(query.Setting("max_insert_block_size", 1024)),
		ckexec.WithSettings(query.Setting("async_insert", 0)),
	); err != nil {
		t.Fatalf("stdsql positional INSERT ... SETTINGS ... VALUES failed: %v", err)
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

	// Rebate-style end-to-end pattern: IfNullOpt/CoalesceOpt + Sum + InSubquery/NotInSubquery
	// + ExternalTable propagation + HasAny/ArrayAt + 3-array Lambda3/ArrayExists + 11-col fast path
	type recTbl struct {
		schema.Table[recTbl, schema.CapFinalizable]
		ID        schema.Col[uint64]
		CreatedAt schema.Col[time.Time]
		Audit     schema.Col[int16]
		HoldSec   schema.Col[cktype.Nullable[int32]]
		PayeeUID  schema.Col[cktype.Nullable[cktype.UUID]]
		SalesUID  schema.Col[cktype.Nullable[cktype.UUID]]
		RebateAmt schema.Col[cktype.Nullable[cktype.Decimal]]
		RegArr    schema.Col[[]string]
		Ancestors schema.Col[[]cktype.UUID]
	}
	type regDimTbl struct {
		schema.Table[regDimTbl, schema.CapFinalizable]
		UserUID   schema.Col[cktype.UUID]
		RangeMins schema.Col[[]int64]
		RangeMaxs schema.Col[[]int64]
		RegLists  schema.Col[[][]string]
		Version   schema.Col[uint64]
	}
	type recRow struct {
		ID        uint64                          `ch:"id"`
		CreatedAt time.Time                       `ch:"created_at"`
		Audit     int16                           `ch:"audit_status"`
		HoldSec   cktype.Nullable[int32]          `ch:"hold_time_seconds"`
		PayeeUID  cktype.Nullable[cktype.UUID]    `ch:"payee_uid"`
		SalesUID  cktype.Nullable[cktype.UUID]    `ch:"payee_sales_uid"`
		RebateAmt cktype.Nullable[cktype.Decimal] `ch:"rebate_amount"`
		RegArr    []string                        `ch:"regulatory_arr"`
		Ancestors []cktype.UUID                   `ch:"ancestors"`
	}
	recs := schema.Define(uid("rebate_rec"), func(tb *recTbl, d *schema.Def[schema.CapFinalizable]) {
		tb.ID, tb.CreatedAt = d.Col("id", schema.UInt64()), d.Col("created_at", schema.DateTime("UTC"))
		tb.Audit, tb.HoldSec = d.Col("audit_status", schema.Int16()), d.Col("hold_time_seconds", schema.Nullable(schema.Int32()))
		tb.PayeeUID, tb.SalesUID = d.Col("payee_uid", schema.Nullable(schema.UUID())), d.Col("payee_sales_uid", schema.Nullable(schema.UUID()))
		tb.RebateAmt = d.Col("rebate_amount", schema.Nullable(schema.Decimal(38, 18)))
		tb.RegArr, tb.Ancestors = d.Col("regulatory_arr", schema.Array(schema.String())), d.Col("ancestors", schema.Array(schema.UUID()))
		d.Engine(schema.ReplacingMergeTree(tb.CreatedAt))
		d.OrderBy(tb.ID)
	})
	regDim := schema.Define(uid("dim_reg_period"), func(tb *regDimTbl, d *schema.Def[schema.CapFinalizable]) {
		tb.UserUID = d.Col("user_uid", schema.UUID())
		tb.RangeMins, tb.RangeMaxs = d.Col("range_mins", schema.Array(schema.Int64())), d.Col("range_maxs", schema.Array(schema.Int64()))
		tb.RegLists, tb.Version = d.Col("reg_lists", schema.Array(schema.Array(schema.String()))), d.Col("version", schema.UInt64())
		d.Engine(schema.ReplacingMergeTree(tb.Version))
		d.OrderBy(tb.UserUID)
	})
	createTable(t, drv, recs)
	createTable(t, drv, regDim)
	uPayee := cktype.MustParseUUID("11111111-1111-4111-8111-111111111111")
	uSales := cktype.MustParseUUID("22222222-2222-4222-8222-222222222222")
	uTop := cktype.MustParseUUID("33333333-3333-4333-8333-333333333333")
	uZero := cktype.MustParseUUID("00000000-0000-0000-0000-000000000000")
	tRef := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	recSpec, _ := query.InsertInto(recs).BatchSpec()
	if err := ckexec.InsertStructs(t.Context(), drv, recSpec, []recRow{
		{1, tRef, 2, cktype.Some(int32(30)), cktype.Some(uPayee), cktype.Some(uSales), cktype.Some(cktype.MustParseDecimal("12.500000000000000000")), []string{"AU", "UK"}, []cktype.UUID{uTop}},
		{2, tRef.Add(time.Hour), 3, cktype.Null[int32](), cktype.Null[cktype.UUID](), cktype.Null[cktype.UUID](), cktype.Null[cktype.Decimal](), []string{"SG"}, []cktype.UUID{}},
	}); err != nil {
		t.Fatal(err)
	}
	dimSpec, _ := query.InsertInto(regDim).BatchSpec()
	ibDim, err := ckexec.NewInsertBlock(t.Context(), drv, dimSpec)
	if err != nil {
		t.Fatal(err)
	}
	wU, _ := ibDim.Col(regDim.UserUID)
	wLo, _ := ibDim.Col(regDim.RangeMins)
	wHi, _ := ibDim.Col(regDim.RangeMaxs)
	wRl, _ := ibDim.Col(regDim.RegLists)
	wVer, _ := ibDim.Col(regDim.Version)
	wU.Append(uPayee)
	wLo.Append([]int64{tRef.Unix() - 10})
	wHi.Append([]int64{tRef.Unix() + 10})
	wRl.Append([][]string{{"AU"}})
	wVer.Append(1)
	if err := ibDim.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	_ = ibDim.Close()

	extSales := query.NewExternalTable("sales_filter0", "TabSeparated", []byte(uSales.String()+"\n"),
		query.ExternalCol("uid", schema.UUID()),
	)
	salesSub := query.FromExternalTable(extSales)
	preSub := query.From(recs).Select(recs.ID).Where(expr.IfNullOpt(recs.SalesUID, uZero).InSubquery(salesSub))
	createdSec := expr.Call("toInt64", schema.Int64(), recs.CreatedAt)
	targetRegs := expr.Param(schema.Array(schema.String()), []string{"AU"})
	regExists := expr.ArrayExists(expr.Lambda3("lo", schema.Int64(), "hi", schema.Int64(), "rg", schema.Array(schema.String()), func(lo, hi expr.Expr[int64], rg expr.Expr[[]string]) expr.Bool {
		return createdSec.GteExpr(lo).And(createdSec.LteExpr(hi), expr.HasAny(rg, targetRegs))
	}), regDim.RangeMins, regDim.RangeMaxs, regDim.RegLists)
	rebateQ := query.From(schema.Final(recs)).
		LeftJoin(schema.Final(regDim), regDim.UserUID.EqExpr(expr.IfNullOptExpr(recs.PayeeUID, expr.Lit(schema.UUID(), uZero)))).
		Select(expr.Sum(expr.CoalesceOpt(recs.RebateAmt, expr.ToDecimal128(expr.Lit(schema.String(), "0"), 18))).As("amt")).
		Where(
			expr.Tuple(recs.ID).InSubquery(preSub),
			expr.HasAny(recs.RegArr, targetRegs),
			expr.ArrayAt(recs.Ancestors, expr.Lit(schema.Int64(), int64(1))).Eq(uTop),
			regExists,
		)
	for _, d := range []*clickhousev2.Driver{openV2(t, clickhouse.Native, clickhousev2.WithBlockSize(2)), openV2(t, clickhouse.HTTP, clickhousev2.WithBlockSize(2))} {
		sumDec, err := ckexec.Scalar[cktype.Decimal](t.Context(), d, rebateQ)
		if err != nil || sumDec.String() != "12.500000000000000000" {
			t.Fatalf("rebate query = (%v, %v)", sumDec, err)
		}
		if _, err := ckexec.ReadBlocks(t.Context(), d, query.From(schema.Final(recs)).Select(recs.Audit, recs.HoldSec, recs.PayeeUID, recs.RebateAmt, recs.RegArr, recs.Ancestors).OrderBy(recs.ID.Asc()), func(blk ckexec.ColumnBlock) error {
			c0, _ := blk.Column(0)
			c1, _ := blk.Column(1)
			c2, _ := blk.Column(2)
			c3, _ := blk.Column(3)
			c4, _ := blk.Column(4)
			c5, _ := blk.Column(5)
			s0, ok0 := c0.RawSlice().([]int16)
			s1, ok1 := c1.RawSlice().([]cktype.Nullable[int32])
			s2, ok2 := c2.RawSlice().([]cktype.Nullable[cktype.UUID])
			s3, ok3 := c3.RawSlice().([]cktype.Nullable[cktype.Decimal])
			s4, ok4 := c4.RawSlice().([][]string)
			s5, ok5 := c5.RawSlice().([][]cktype.UUID)
			if !ok0 || !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || len(s0) != 2 || s0[0] != 2 || s1[1].Valid || s2[1].Valid || s3[1].Valid || len(s4[0]) != 2 || len(s5[0]) != 1 || s5[0][0] != uTop {
				t.Fatalf("fast-path RawSlice mismatch: (%T,%T,%T,%T,%T,%T) rows=%d", c0.RawSlice(), c1.RawSlice(), c2.RawSlice(), c3.RawSlice(), c4.RawSlice(), c5.RawSlice(), len(s0))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}
