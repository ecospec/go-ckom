//go:build e2e

package e2e_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom"
	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/fn"
)

func TestIntervalTypesRoundTripLive(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()

		tblName := uniqueTempName("iv_all")
		b := ckom.NewTableBuilder(tblName, ckom.NewMemory())
		cID := ckom.AddColumn(b, ckom.Column("id", ckom.UInt32()))
		cNs := ckom.AddColumn(b, ckom.Column("ns", ckom.IntervalNanosecond()))
		cUs := ckom.AddColumn(b, ckom.Column("us", ckom.IntervalMicrosecond()))
		cMs := ckom.AddColumn(b, ckom.Column("ms", ckom.IntervalMillisecond()))
		cSec := ckom.AddColumn(b, ckom.Column("sec", ckom.IntervalSecond()))
		cMin := ckom.AddColumn(b, ckom.Column("min", ckom.IntervalMinute()))
		cHr := ckom.AddColumn(b, ckom.Column("hr", ckom.IntervalHour()))
		cDay := ckom.AddColumn(b, ckom.Column("day", ckom.IntervalDay()))
		cWk := ckom.AddColumn(b, ckom.Column("wk", ckom.IntervalWeek()))
		cMo := ckom.AddColumn(b, ckom.Column("mo", ckom.IntervalMonth()))
		cQtr := ckom.AddColumn(b, ckom.Column("qtr", ckom.IntervalQuarter()))
		cYr := ckom.AddColumn(b, ckom.Column("yr", ckom.IntervalYear()))
		tbl := b.Build(ckom.TableOptions{})
		t.Cleanup(func() {
			c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = client.DropTable(c, tbl, ckom.DropOptions{IfExists: true})
		})
		if err := client.CreateTable(ctx, tbl); err != nil {
			t.Fatal(err)
		}

		want := struct {
			ID  uint32          `ch:"id"`
			Ns  cktype.Interval `ch:"ns"`
			Us  cktype.Interval `ch:"us"`
			Ms  cktype.Interval `ch:"ms"`
			Sec cktype.Interval `ch:"sec"`
			Min cktype.Interval `ch:"min"`
			Hr  cktype.Interval `ch:"hr"`
			Day cktype.Interval `ch:"day"`
			Wk  cktype.Interval `ch:"wk"`
			Mo  cktype.Interval `ch:"mo"`
			Qtr cktype.Interval `ch:"qtr"`
			Yr  cktype.Interval `ch:"yr"`
		}{
			ID:  1,
			Ns:  cktype.MustNewInterval(100, cktype.Nanosecond),
			Us:  cktype.MustNewInterval(200, cktype.Microsecond),
			Ms:  cktype.MustNewInterval(300, cktype.Millisecond),
			Sec: cktype.MustNewInterval(45, cktype.Second),
			Min: cktype.MustNewInterval(15, cktype.Minute),
			Hr:  cktype.MustNewInterval(6, cktype.Hour),
			Day: cktype.MustNewInterval(3, cktype.Day),
			Wk:  cktype.MustNewInterval(2, cktype.Week),
			Mo:  cktype.MustNewInterval(4, cktype.Month),
			Qtr: cktype.MustNewInterval(1, cktype.Quarter),
			Yr:  cktype.MustNewInterval(5, cktype.Year),
		}

		if err := ckom.Insert(tbl).Values(
			ckom.Value(cID, want.ID),
			ckom.Value(cNs, want.Ns),
			ckom.Value(cUs, want.Us),
			ckom.Value(cMs, want.Ms),
			ckom.Value(cSec, want.Sec),
			ckom.Value(cMin, want.Min),
			ckom.Value(cHr, want.Hr),
			ckom.Value(cDay, want.Day),
			ckom.Value(cWk, want.Wk),
			ckom.Value(cMo, want.Mo),
			ckom.Value(cQtr, want.Qtr),
			ckom.Value(cYr, want.Yr),
		).Exec(ctx, client); err != nil {
			t.Fatal(err)
		}

		got, err := ckom.From(tbl).Select(cID, cNs, cUs, cMs, cSec, cMin, cHr, cDay, cWk, cMo, cQtr, cYr).ScanStructs[struct {
			ID  uint32          `ch:"id"`
			Ns  cktype.Interval `ch:"ns"`
			Us  cktype.Interval `ch:"us"`
			Ms  cktype.Interval `ch:"ms"`
			Sec cktype.Interval `ch:"sec"`
			Min cktype.Interval `ch:"min"`
			Hr  cktype.Interval `ch:"hr"`
			Day cktype.Interval `ch:"day"`
			Wk  cktype.Interval `ch:"wk"`
			Mo  cktype.Interval `ch:"mo"`
			Qtr cktype.Interval `ch:"qtr"`
			Yr  cktype.Interval `ch:"yr"`
		}]().One(ctx, client)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("Interval struct round-trip = %+v, want %+v", got, want)
		}

		// Also verify decoding into int64 and parameter binding.
		dayInt, err := ckom.From(tbl).Select1(ckom.RawExpr[int64](cksql.Identifier("day"), ckom.Int64())).One(ctx, client)
		if err != nil || dayInt != 3 {
			t.Fatalf("Interval -> int64 = (%d, %v), want 3", dayInt, err)
		}

		paramGot, err := ckom.Select().Select1(ckom.Param(ckom.IntervalDay(), want.Day)).One(ctx, client)
		if err != nil || paramGot != want.Day {
			t.Fatalf("Param(IntervalDay) = (%+v, %v), want %+v", paramGot, err, want.Day)
		}

		if _, err := ckom.Select().Select1(ckom.Param(ckom.IntervalDay(), cktype.MustNewInterval(1, cktype.Hour))).ToSQL(); err == nil {
			t.Fatalf("expected unit mismatch error for Param(IntervalDay, Hour)")
		}
	})
}

func TestDateTime32MultiPointGeometryAndSQLAliasesLive(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, origClient *ckom.Client) {
		ctx := t.Context()
		geoSettings := make(ckom.Settings)
		if _, ok := e2eCapabilities.DefaultSettings["allow_experimental_geo_types"]; ok {
			geoSettings["allow_experimental_geo_types"] = 1
		}
		client := openClientWithSettings(t, protocol, geoSettings)

		// DateTime32 + MultiPoint
		tblName := uniqueTempName("dt32_mp")
		b := ckom.NewTableBuilder(tblName, ckom.NewMemory())
		cDT32 := ckom.AddColumn(b, ckom.Column("dt32", ckom.DateTime32("UTC")))
		cMP := ckom.AddColumn(b, ckom.Column("mp", ckom.MultiPoint()))
		tbl := b.Build(ckom.TableOptions{})
		t.Cleanup(func() {
			c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = client.DropTable(c, tbl, ckom.DropOptions{IfExists: true})
		})
		if err := client.CreateTable(ctx, tbl); err != nil {
			t.Fatal(err)
		}

		wantDT := time.Date(2026, 7, 15, 12, 30, 0, 0, time.UTC)
		wantMP := cktype.MultiPoint{{1.5, 2.5}, {3.5, 4.5}}
		if err := ckom.Insert(tbl).Values(
			ckom.Value(cDT32, wantDT),
			ckom.Value(cMP, wantMP),
		).Exec(ctx, client); err != nil {
			t.Fatal(err)
		}
		gotDT, err := ckom.From(tbl).Select1(cDT32).One(ctx, client)
		if err != nil || !gotDT.Equal(wantDT) {
			t.Fatalf("DateTime32 = (%v, %v), want %v", gotDT, err, wantDT)
		}
		gotMP, err := ckom.From(tbl).Select1(cMP).One(ctx, client)
		if err != nil || !slices.Equal(gotMP, wantMP) {
			t.Fatalf("MultiPoint = (%v, %v), want %v", gotMP, err, wantMP)
		}

		// Geometry: all 7 member types + NULL Geometry (Geometry is nullable directly without Nullable())
		geoTblName := uniqueTempName("geom_all")
		gb := ckom.NewTableBuilder(geoTblName, ckom.NewMergeTree())
		gID := ckom.AddColumn(gb, ckom.Column("id", ckom.UInt32()))
		gCol := ckom.AddColumn(gb, ckom.Column("g", ckom.Geometry()))
		gTbl := gb.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{gID}})
		t.Cleanup(func() {
			c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = client.DropTable(c, gTbl, ckom.DropOptions{IfExists: true})
		})
		if err := client.CreateTable(ctx, gTbl); err != nil {
			t.Fatal(err)
		}

		pt := cktype.Point{1, 2}
		ring := cktype.Ring{{0, 0}, {0, 4}, {4, 4}, {4, 0}, {0, 0}}
		line := cktype.LineString{{0, 0}, {2, 2}}
		mline := cktype.MultiLineString{line}
		poly := cktype.Polygon{ring}
		mpoly := cktype.MultiPolygon{poly}
		mpoint := cktype.MultiPoint{{1, 2}, {3, 4}}

		members := []any{pt, ring, line, mline, poly, mpoly, mpoint}
		wantTypes := []string{"Point", "Ring", "LineString", "MultiLineString", "Polygon", "MultiPolygon", "MultiPoint"}
		// 1. VALUES text-mode path: ClickHouse coerces ambiguous bare tuples
		// (Ring/MultiPoint -> LineString, Polygon -> MultiLineString) when expressions are disabled.
		ins := ckom.Insert(gTbl)
		for i, member := range members {
			geom, err := cktype.NewGeometry(member)
			if err != nil {
				t.Fatal(err)
			}
			ins = ins.Values(ckom.Value(gID, uint32(i+1)), ckom.Value(gCol, geom))
		}
		ins = ins.Values(ckom.Value(gID, uint32(len(members)+1)), ckom.Value(gCol, cktype.NullGeometry()))
		if err := ins.Exec(ctx, client, ckom.WithExecSettings(ckom.Settings{"async_insert": 0})); err != nil {
			t.Fatal(err)
		}

		type geomRow struct {
			ID uint32          `ch:"id"`
			G  cktype.Geometry `ch:"g"`
		}
		rows, err := ckom.From(gTbl).Select(gID, gCol).OrderBy(ckom.Asc(gID)).ScanStructs[geomRow]().All(ctx, client)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != len(members)+1 {
			t.Fatalf("Geometry VALUES row count = %d, want %d", len(rows), len(members)+1)
		}
		for i := range members {
			if rows[i].G.IsNull() || rows[i].G.Type() == "" {
				t.Fatalf("VALUES row %d Geometry invalid/NULL: %+v", i, rows[i].G)
			}
		}
		if !rows[len(members)].G.IsNull() {
			t.Fatalf("expected NULL Geometry on final VALUES row, got %+v", rows[len(members)].G)
		}

		// 2. Native Batch path: exact Geometry variant tag preservation across all 7 variants + NULL.
		gbExact := ckom.NewTableBuilder(uniqueTempName("geom_exact"), ckom.NewMergeTree())
		gExID := ckom.AddColumn(gbExact, ckom.Column("id", ckom.UInt32()))
		gExCol := ckom.AddColumn(gbExact, ckom.Column("g", ckom.Geometry()))
		gExTbl := gbExact.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{gExID}})
		t.Cleanup(func() {
			c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = client.DropTable(c, gExTbl, ckom.DropOptions{IfExists: true})
		})
		if err := client.CreateTable(ctx, gExTbl); err != nil {
			t.Fatal(err)
		}
		bw, err := ckom.Batch(ctx, client, gExTbl, gExID, gExCol)
		if err != nil {
			t.Fatal(err)
		}
		for i, member := range members {
			geom, err := cktype.NewGeometry(member)
			if err != nil {
				t.Fatal(err)
			}
			if err := bw.AppendRow(uint32(i+1), geom); err != nil {
				t.Fatal(err)
			}
		}
		if err := bw.AppendRow(uint32(len(members)+1), cktype.NullGeometry()); err != nil {
			t.Fatal(err)
		}
		if err := bw.Send(ctx); err != nil {
			t.Fatal(err)
		}
		exactRows, err := ckom.From(gExTbl).Select(gExID, gExCol).OrderBy(ckom.Asc(gExID)).ScanStructs[geomRow]().All(ctx, client)
		if err != nil {
			t.Fatal(err)
		}
		if len(exactRows) != len(members)+1 {
			t.Fatalf("Geometry Batch row count = %d, want %d", len(exactRows), len(members)+1)
		}
		for i := range members {
			if exactRows[i].G.IsNull() || exactRows[i].G.Type() == "" {
				t.Fatalf("Batch row %d Geometry invalid/NULL: %+v", i, exactRows[i].G)
			}
			if protocol == ckom.ProtocolNative && exactRows[i].G.Type() != wantTypes[i] {
				t.Fatalf("Native Batch Geometry[%d].Type() = %q, want %q", i, exactRows[i].G.Type(), wantTypes[i])
			}
		}
		if !exactRows[len(members)].G.IsNull() {
			t.Fatalf("expected NULL Geometry on final Batch row, got %+v", exactRows[len(members)].G)
		}

		// SQL Data Type Aliases
		aliases := []string{
			"INT", "INTEGER", "BIGINT", "SMALLINT", "TINYINT", "MEDIUMINT", "INT1",
			"FLOAT", "DOUBLE", "DOUBLE PRECISION", "REAL",
			"VARCHAR(20)", "CHAR(4)", "TEXT", "BLOB", "BYTEA",
			"DEC(10, 2)", "NUMERIC(10, 2)", "TIMESTAMP", "INET4", "INET6", "YEAR", "BOOLEAN",
		}
		for _, decl := range aliases {
			if _, err := ckom.ParseTypeInfo(decl); err != nil {
				t.Errorf("ParseTypeInfo(%q) failed: %v", decl, err)
			}
		}
		aliasTbl := createTempTableWithCleanup(t, client, "sql_aliases",
			"(a INT, b BIGINT, c DOUBLE PRECISION, d VARCHAR(20), e BOOLEAN, f TIMESTAMP, g INET4, h INET6, i DEC(10, 2)) ENGINE = Memory")
		if err := client.ExecFragment(ctx, cksql.Build(
			"INSERT INTO ", cksql.Identifier(aliasTbl), " VALUES (1, 2, 3.5, 'ok', true, '2026-01-01 00:00:00', '192.0.2.1', '2001:db8::1', 12.34)",
		)); err != nil {
			t.Fatal(err)
		}
		var a int32
		if err := scanOne(ctx, client, cksql.Build("SELECT a FROM ", cksql.Identifier(aliasTbl)), &a); err != nil || a != 1 {
			t.Fatalf("SQL alias SELECT = (%d, %v), want 1", a, err)
		}
	})
}

func TestCustomEnginesAndTableOptionsLive(t *testing.T) {
	requireE2E(t)
	client := newHTTPClient(t)
	ctx := t.Context()

	// Representative CustomEngine executions (including Keeper-backed ReplicatedMergeTree and GraphiteMergeTree).
	engineCases := []struct {
		name   string
		engine ckom.CustomEngine
		cols   func(*ckom.TableBuilder[ckom.CustomEngine]) (ckom.TableOptions, bool)
	}{
		{
			name:   "Memory",
			engine: ckom.NewCustomEngine("Memory"),
			cols: func(b *ckom.TableBuilder[ckom.CustomEngine]) (ckom.TableOptions, bool) {
				ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
				return ckom.TableOptions{}, true
			},
		},
		{
			name:   "MergeTree",
			engine: ckom.NewCustomEngine("MergeTree"),
			cols: func(b *ckom.TableBuilder[ckom.CustomEngine]) (ckom.TableOptions, bool) {
				id := ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
				return ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}}, true
			},
		},
		{
			name:   "ReplacingMergeTree",
			engine: ckom.NewCustomEngine("ReplacingMergeTree"),
			cols: func(b *ckom.TableBuilder[ckom.CustomEngine]) (ckom.TableOptions, bool) {
				id := ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
				return ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}}, true
			},
		},
		{
			name:   "SummingMergeTree",
			engine: ckom.NewCustomEngine("SummingMergeTree"),
			cols: func(b *ckom.TableBuilder[ckom.CustomEngine]) (ckom.TableOptions, bool) {
				id := ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
				ckom.AddColumn(b, ckom.Column("v", ckom.Int64()))
				return ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}}, true
			},
		},
		{
			name:   "AggregatingMergeTree",
			engine: ckom.NewCustomEngine("AggregatingMergeTree"),
			cols: func(b *ckom.TableBuilder[ckom.CustomEngine]) (ckom.TableOptions, bool) {
				id := ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
				return ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}}, true
			},
		},
		{
			name:   "CollapsingMergeTree",
			engine: ckom.NewCustomEngine("CollapsingMergeTree", ckom.RawExpr[int8](cksql.Identifier("sign"))),
			cols: func(b *ckom.TableBuilder[ckom.CustomEngine]) (ckom.TableOptions, bool) {
				id := ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
				ckom.AddColumn(b, ckom.Column("sign", ckom.Int8()))
				return ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}}, true
			},
		},
		{
			name:   "VersionedCollapsingMergeTree",
			engine: ckom.NewCustomEngine("VersionedCollapsingMergeTree", ckom.RawExpr[int8](cksql.Identifier("sign")), ckom.RawExpr[uint64](cksql.Identifier("ver"))),
			cols: func(b *ckom.TableBuilder[ckom.CustomEngine]) (ckom.TableOptions, bool) {
				id := ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
				ckom.AddColumn(b, ckom.Column("sign", ckom.Int8()))
				ckom.AddColumn(b, ckom.Column("ver", ckom.UInt64()))
				return ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}}, true
			},
		},
		{
			name:   "GraphiteMergeTree",
			engine: ckom.NewCustomEngine("GraphiteMergeTree", ckom.Literal(ckom.String(), "graphite_rollup")),
			cols: func(b *ckom.TableBuilder[ckom.CustomEngine]) (ckom.TableOptions, bool) {
				p := ckom.AddColumn(b, ckom.Column("Path", ckom.String()))
				tm := ckom.AddColumn(b, ckom.Column("Time", ckom.DateTime("UTC")))
				ckom.AddColumn(b, ckom.Column("Value", ckom.Float64()))
				ckom.AddColumn(b, ckom.Column("Timestamp", ckom.UInt32()))
				return ckom.TableOptions{OrderBy: []ckom.AnyExpr{p, tm}}, true
			},
		},
		{
			name: "ReplicatedMergeTree",
			engine: ckom.NewCustomEngine("ReplicatedMergeTree",
				ckom.Literal(ckom.String(), "/clickhouse/tables/{shard}/"+uniqueTempName("rep_eng")),
				ckom.Literal(ckom.String(), "{replica}")),
			cols: func(b *ckom.TableBuilder[ckom.CustomEngine]) (ckom.TableOptions, bool) {
				id := ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
				return ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}}, true
			},
		},
		{
			name:   "Log",
			engine: ckom.NewCustomEngine("Log"),
			cols: func(b *ckom.TableBuilder[ckom.CustomEngine]) (ckom.TableOptions, bool) {
				ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
				return ckom.TableOptions{}, true
			},
		},
		{
			name:   "TinyLog",
			engine: ckom.NewCustomEngine("TinyLog"),
			cols: func(b *ckom.TableBuilder[ckom.CustomEngine]) (ckom.TableOptions, bool) {
				ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
				return ckom.TableOptions{}, true
			},
		},
		{
			name:   "StripeLog",
			engine: ckom.NewCustomEngine("StripeLog"),
			cols: func(b *ckom.TableBuilder[ckom.CustomEngine]) (ckom.TableOptions, bool) {
				ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
				return ckom.TableOptions{}, true
			},
		},
		{
			name:   "Set",
			engine: ckom.NewCustomEngine("Set"),
			cols: func(b *ckom.TableBuilder[ckom.CustomEngine]) (ckom.TableOptions, bool) {
				ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
				return ckom.TableOptions{}, false
			},
		},
		{
			name:   "Join",
			engine: ckom.NewCustomEngine("Join", ckom.RawExpr[any](cksql.Raw("ANY")), ckom.RawExpr[any](cksql.Raw("LEFT")), ckom.RawExpr[any](cksql.Identifier("id"))),
			cols: func(b *ckom.TableBuilder[ckom.CustomEngine]) (ckom.TableOptions, bool) {
				ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
				return ckom.TableOptions{}, false
			},
		},
		{
			name:   "Null",
			engine: ckom.NewCustomEngine("Null"),
			cols: func(b *ckom.TableBuilder[ckom.CustomEngine]) (ckom.TableOptions, bool) {
				ckom.AddColumn(b, ckom.Column("id", ckom.UInt64()))
				return ckom.TableOptions{}, true
			},
		},
	}

	for _, tc := range engineCases {
		t.Run("engine_"+tc.name, func(t *testing.T) {
			name := uniqueTempName("eng_" + strings.ToLower(tc.name))
			b := ckom.NewTableBuilder(name, tc.engine)
			opts, selectable := tc.cols(b)
			tbl := b.Build(opts)
			t.Cleanup(func() {
				c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				_ = client.DropTable(c, tbl, ckom.DropOptions{IfExists: true, Sync: true})
			})
			if err := client.CreateTable(ctx, tbl); err != nil {
				t.Fatalf("CreateTable(%s) failed: %v", tc.name, err)
			}
			if selectable {
				var cnt uint64
				if err := scanOne(ctx, client, cksql.Build("SELECT count() FROM ", tbl), &cnt); err != nil {
					t.Fatalf("SELECT count() from %s failed: %v", tc.name, err)
				}
			}
		})
	}

	t.Run("engine_Buffer", func(t *testing.T) {
		dstName := createTempTableWithCleanup(t, client, "buf_dst", "(id UInt64) ENGINE = Memory")
		bufName := uniqueTempName("eng_buffer")
		bb := ckom.NewTableBuilder(bufName, ckom.NewCustomEngine("Buffer",
			ckom.RawExpr[string](cksql.Raw("currentDatabase()")),
			ckom.Literal(ckom.String(), dstName),
			ckom.Literal(ckom.UInt64(), 1),
			ckom.Literal(ckom.UInt64(), 10),
			ckom.Literal(ckom.UInt64(), 100),
			ckom.Literal(ckom.UInt64(), 10000),
			ckom.Literal(ckom.UInt64(), 1000000),
			ckom.Literal(ckom.UInt64(), 10000000),
			ckom.Literal(ckom.UInt64(), 100000000),
		))
		ckom.AddColumn(bb, ckom.Column("id", ckom.UInt64()))
		bufTbl := bb.Build(ckom.TableOptions{})
		t.Cleanup(func() {
			c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = client.DropTable(c, bufTbl, ckom.DropOptions{IfExists: true})
		})
		if err := client.CreateTable(ctx, bufTbl); err != nil {
			t.Fatalf("CreateTable(Buffer) failed: %v", err)
		}
		var cnt uint64
		if err := scanOne(ctx, client, cksql.Build("SELECT count() FROM ", bufTbl), &cnt); err != nil {
			t.Fatalf("SELECT count() from Buffer failed: %v", err)
		}
	})

	// TableOptions extensions: OrReplace, Constraints, CloneAs, EmptyAs, AsTable, AsTableFn, AsSelect, RefreshOptions
	t.Run("table_options_extensions", func(t *testing.T) {
		baseName := uniqueTempName("topt_base")
		bb := ckom.NewTableBuilder(baseName, ckom.NewMergeTree())
		bID := ckom.AddColumn(bb, ckom.Column("id", ckom.Int64()))
		baseTbl := bb.Build(ckom.TableOptions{
			OrReplace: true,
			OrderBy:   []ckom.AnyExpr{bID},
			Constraints: []ckom.Constraint{
				ckom.CheckConstraint("chk_pos", ckom.GtExpr(bID, ckom.Literal(ckom.Int64(), 0))),
				ckom.AssumeConstraint("asm_bound", ckom.LtExpr(bID, ckom.Literal(ckom.Int64(), 1000000))),
			},
		})
		t.Cleanup(func() {
			c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = client.DropTable(c, baseTbl, ckom.DropOptions{IfExists: true})
		})
		if err := client.CreateTable(ctx, baseTbl); err != nil {
			t.Fatal(err)
		}
		if err := ckom.Insert(baseTbl).Values(ckom.Value(bID, 42)).Exec(ctx, client); err != nil {
			t.Fatal(err)
		}

		baseRef := baseTbl.Ref()
		for _, tc := range []struct {
			prefix string
			tbl    ckom.AnyTable
			want   uint64
		}{
			{"clone", ckom.NewTableBuilder(uniqueTempName("topt_clone"), ckom.CustomEngine{}).Build(ckom.TableOptions{CloneAs: &baseRef}), 1},
			{"empty", ckom.NewTableBuilder(uniqueTempName("topt_empty"), ckom.CustomEngine{}).Build(ckom.TableOptions{EmptyAs: &baseRef}), 0},
			{"astbl", ckom.NewTableBuilder(uniqueTempName("topt_as"), ckom.CustomEngine{}).Build(ckom.TableOptions{AsTable: &baseRef}), 0},
			{"astfn", ckom.NewTableBuilder(uniqueTempName("topt_fn"), ckom.CustomEngine{}).Build(ckom.TableOptions{AsTableFn: new(fn.Numbers(3))}), 3},
			{"assel", ckom.NewTableBuilder(uniqueTempName("topt_sel"), ckom.NewMemory()).Build(ckom.TableOptions{AsSelect: ckom.From(baseTbl).Select(bID)}), 1},
		} {
			tbl := tc.tbl
			t.Cleanup(func() {
				c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				_ = client.DropTable(c, tbl, ckom.DropOptions{IfExists: true})
			})
			if err := client.CreateTable(ctx, tbl); err != nil {
				t.Fatalf("%s CreateTable: %v", tc.prefix, err)
			}
			var cnt uint64
			if err := scanOne(ctx, client, cksql.Build("SELECT count() FROM ", tbl), &cnt); err != nil || cnt != tc.want {
				t.Fatalf("%s count = (%d, %v), want %d", tc.prefix, cnt, err, tc.want)
			}
		}

		// Refreshable MaterializedView (RefreshAfterInterval + OrReplace)
		mvTarget := uniqueTempName("topt_mv_dst")
		mvB := ckom.NewTableBuilder(mvTarget, ckom.NewMergeTree())
		mvCol := ckom.AddColumn(mvB, ckom.Column("id", ckom.Int64()))
		mvDst := mvB.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{mvCol}})
		t.Cleanup(func() {
			c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = client.DropTable(c, mvDst, ckom.DropOptions{IfExists: true})
		})
		if err := client.CreateTable(ctx, mvDst); err != nil {
			t.Fatal(err)
		}
		mv := ckom.NewMaterializedView(uniqueTempName("topt_rmv"), ckom.MaterializedViewOptions{
			To:        mvDst,
			OrReplace: true,
			Refresh:   ckom.RefreshAfterInterval(cktype.MustNewInterval(1, cktype.Hour)),
			Select:    ckom.From(baseTbl).Select(bID),
		})
		t.Cleanup(func() {
			c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if d, e := ckadmin.CompileDropView(mv.Ref(), ckom.DropOptions{IfExists: true}); e == nil {
				_ = client.Exec(c, d.Statement)
			}
		})
		if err := client.CreateMaterializedView(ctx, mv); err != nil {
			t.Fatalf("CreateMaterializedView RefreshAfterInterval: %v", err)
		}
	})
}

func TestQueryFormatsAndContractsLive(t *testing.T) {
	requireE2E(t)
	httpClient := newHTTPClient(t)
	nativeClient := newNativeClient(t)
	ctx := t.Context()

	// 1. All 117 system.formats compile cleanly in Query.Format(fmtName).
	liveFormats, err := fetchSystemFormats(ctx, httpClient)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range liveFormats {
		if _, err := ckom.From(usersTable.Table).Limit(1).Format(f.Name).Select1(usersTable.ID).ToSQL(); err != nil {
			t.Fatalf("Query.Format(%q).ToSQL() failed: %v", f.Name, err)
		}
	}

	// 2. Execute parameterized Query.Format(...) via ExecRaw, ExecCompiled, and Command.
	for _, fmtName := range []string{"CSV", "TSV", "Pretty", "JSON", "JSONEachRow", "Markdown"} {
		q := ckom.From(usersTable.Table).
			Where(ckom.Eq(usersTable.ID, 1)).
			Select(usersTable.ID, usersTable.Name).
			Format(fmtName)
		res, err := q.ExecRaw(ctx, httpClient)
		if err != nil {
			t.Fatalf("Format(%q) q.ExecRaw: %v", fmtName, err)
		}
		if len(res.Body) == 0 {
			t.Fatalf("Format(%q) q.ExecRaw returned empty body", fmtName)
		}
		compiled, err := q.ToSQL()
		if err != nil {
			t.Fatalf("Format(%q) ToSQL: %v", fmtName, err)
		}
		res2, err := httpClient.ExecCompiled(ctx, compiled)
		if err != nil {
			t.Fatalf("Format(%q) ExecCompiled: %v", fmtName, err)
		}
		if len(res2.Body) == 0 {
			t.Fatalf("Format(%q) ExecCompiled returned empty body", fmtName)
		}
	}
	cmdCompiled, err := ckom.From(usersTable.Table).
		Where(ckom.EqExpr(usersTable.ID, ckom.Literal(ckom.Int32(), 1))).
		Select(usersTable.ID, usersTable.Name).
		Format("TSV").
		ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	if err := httpClient.Command(ctx, cmdCompiled.Statement); err != nil {
		t.Fatalf("Format(TSV) Command: %v", err)
	}

	// 3. QueryRows transport format contracts:
	for name, cl := range map[string]*ckom.Client{"http": httpClient, "native": nativeClient} {
		if _, err := ckom.From(usersTable.Table).Limit(1).Format("CSV").Select1(usersTable.ID).All(ctx, cl); err == nil {
			t.Fatalf("QueryRows(%s) unexpectedly accepted Format(\"CSV\")", name)
		}
	}
	for _, fmtName := range []string{"JSON", "JSONEachRow"} {
		got, err := ckom.From(usersTable.Table).Where(ckom.Eq(usersTable.ID, 1)).Format(fmtName).Select1(usersTable.ID).One(ctx, httpClient)
		if err != nil || got != 1 {
			t.Fatalf("HTTP QueryRows Format(%q) = (%d, %v), want 1", fmtName, got, err)
		}
		if _, err := ckom.From(usersTable.Table).Limit(1).Format(fmtName).Select1(usersTable.ID).One(ctx, nativeClient); err == nil {
			t.Fatalf("Native QueryRows unexpectedly accepted Format(%q)", fmtName)
		}
	}
	if got, err := ckom.From(usersTable.Table).Where(ckom.Eq(usersTable.ID, 1)).Format("Native").Select1(usersTable.ID).One(ctx, nativeClient); err != nil || got != 1 {
		t.Fatalf("Native QueryRows Format(\"Native\") = (%d, %v), want 1", got, err)
	}

	// 4. CountRows rejection and stripping contracts.
	base := ckom.From(usersTable.Table)
	for name, q := range map[string]ckom.Query[ckom.MergeTree]{
		"format":      base.Format("CSV"),
		"distinct_on": base.DistinctOn(usersTable.Tier),
		"group_all":   base.GroupByAll(),
		"with_rollup": base.GroupBy(usersTable.Tier).WithRollup(),
		"with_cube":   base.GroupBy(usersTable.Tier).WithCube(),
		"qualify":     base.Qualify(ckom.Gt(usersTable.ID, 0)),
		"except":      base.Select(usersTable.ID).Except(base.Select(usersTable.ID)),
		"intersect":   base.Select(usersTable.ID).Intersect(base.Select(usersTable.ID)),
	} {
		if _, err := q.CountRows().ToSQL(); err == nil {
			t.Fatalf("CountRows(%s) unexpectedly succeeded", name)
		}
	}
	cnt, err := base.Where(ckom.Lte(usersTable.ID, 10)).
		OrderByAll(ckom.OrderAllAsc()).
		LimitWithTies(2).
		FetchFirst(2).
		CountRows().One(ctx, httpClient)
	if err != nil || cnt != 10 {
		t.Fatalf("CountRows stripping OrderByAll/LimitWithTies/FetchFirst = (%d, %v), want 10", cnt, err)
	}
}
