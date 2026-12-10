//go:build e2e

package e2e_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/fn"
)

type fnExecKind uint8

const (
	fnExecScalar fnExecKind = iota
	fnExecAggregate
	fnExecWindow
	fnExecAllowError
)

type fnExecSpec struct {
	Kind         fnExecKind
	Build        func(name string) ckom.AnyExpr
	ExpectedCode int // optional server code when Kind == fnExecAllowError (0 means any rejected ClickHouse error)
}

func scalarSpec(args ...ckom.AnyExpr) fnExecSpec {
	return fnExecSpec{
		Kind: fnExecScalar,
		Build: func(name string) ckom.AnyExpr {
			return fn.ByName[any](name, args...)
		},
	}
}

func scalarParamSpec(params []any, args ...ckom.AnyExpr) fnExecSpec {
	return fnExecSpec{
		Kind: fnExecScalar,
		Build: func(name string) ckom.AnyExpr {
			return fn.ParametricByName[any](name, params, args...)
		},
	}
}

func aggSpec(args ...ckom.AnyExpr) fnExecSpec {
	return fnExecSpec{
		Kind: fnExecAggregate,
		Build: func(name string) ckom.AnyExpr {
			return fn.ByName[any](name, args...)
		},
	}
}

func aggParamSpec(params []any, args ...ckom.AnyExpr) fnExecSpec {
	return fnExecSpec{
		Kind: fnExecAggregate,
		Build: func(name string) ckom.AnyExpr {
			return fn.ParametricByName[any](name, params, args...)
		},
	}
}

func windowSpec(orderCol ckom.AnyExpr, args ...ckom.AnyExpr) fnExecSpec {
	return fnExecSpec{
		Kind: fnExecWindow,
		Build: func(name string) ckom.AnyExpr {
			return ckom.WindowOver(fn.WindowByName[any](name, args...), ckom.WindowSpec{OrderBy: []ckom.Order{ckom.Asc(orderCol)}})
		},
	}
}

func windowParamSpec(orderCol ckom.AnyExpr, params []any, args ...ckom.AnyExpr) fnExecSpec {
	return fnExecSpec{
		Kind: fnExecWindow,
		Build: func(name string) ckom.AnyExpr {
			base := fn.ParametricByName[any](name, params, args...)
			return ckom.RawExpr[any](cksql.Build(base, " OVER (ORDER BY ", orderCol, " ASC)"))
		},
	}
}

func allowErrSpec(code int, args ...ckom.AnyExpr) fnExecSpec {
	return fnExecSpec{
		Kind:         fnExecAllowError,
		ExpectedCode: code,
		Build: func(name string) ckom.AnyExpr {
			return fn.ByName[any](name, args...)
		},
	}
}

func allowErrParamSpec(code int, params []any, args ...ckom.AnyExpr) fnExecSpec {
	return fnExecSpec{
		Kind:         fnExecAllowError,
		ExpectedCode: code,
		Build: func(name string) ckom.AnyExpr {
			return fn.ParametricByName[any](name, params, args...)
		},
	}
}

func rawExpr(sql string) ckom.Expr[any] {
	return ckom.RawExpr[any](cksql.Raw(sql))
}

func lit(v any) ckom.AnyExpr {
	return ckom.LiteralAny(v)
}

func litStr(v string) ckom.Expr[string] {
	return ckom.Literal(ckom.String(), v)
}

func TestAllClickHouseFunctionsLive(t *testing.T) {
	requireE2E(t)

	// Enable all feature settings present on the target server so every function category executes.
	desiredSettings := ckom.Settings{
		"allow_introspection_functions":                  1,
		"allow_experimental_geo_types":                   1,
		"allow_experimental_qbit_type":                   1,
		"allow_experimental_time_series_table":           1,
		"allow_experimental_nlp_functions":               1,
		"enable_time_time64_type":                        1,
		"allow_deprecated_error_prone_window_functions":  1,
		"allow_experimental_json_type":                   1,
		"allow_experimental_dynamic_type":                1,
		"allow_experimental_variant_type":                1,
		"allow_suspicious_low_cardinality_types":         1,
		"allow_experimental_correlated_subqueries":       1,
		"allow_experimental_analyzer":                    1,
		"allow_get_client_http_header":                   1,
		"enable_ipcrypt":                                 1,
		"enable_funnel_functions":                        1,
		"enable_time_series_aggregate_functions":         1,
		"allow_fuzz_query_functions":                     1,
		"enable_xgboost":                                 1,
		"async_insert":                                   0,
	}
	activeSettings := make(ckom.Settings)
	for k, v := range desiredSettings {
		if _, ok := e2eCapabilities.DefaultSettings[k]; ok {
			activeSettings[k] = v
		}
	}
	client := openClientWithSettings(t, ckom.ProtocolHTTP, activeSettings)
	nativeClient := openClientWithSettings(t, ckom.ProtocolNative, activeSettings)
	ctx := t.Context()

	// Create rich typed fixture table.
	tblName := createTempTableWithCleanup(t, client, "fn_all_fix", `(
		id UInt64,
		u8 UInt8,
		i64 Int64,
		f64 Float64,
		s String,
		fs FixedString(16),
		dt DateTime('UTC'),
		dt64 DateTime64(3, 'UTC'),
		d Date,
		d32 Date32,
		arr Array(Int64),
		uarr Array(UInt32),
		sarr Array(String),
		farr Array(Float64),
		m Map(String, Int64),
		tup Tuple(String, Int64),
		uid UUID,
		ip4 IPv4,
		ip6 IPv6,
		dec Decimal(18, 2),
		pt Point,
		poly Polygon,
		lc LowCardinality(String),
		js JSON,
		dyn Dynamic,
		varcol Variant(String, Int64)
	) ENGINE = Memory`)

	if err := client.ExecFragment(ctx, cksql.Build(
		"INSERT INTO ", cksql.Identifier(tblName), ` VALUES
		(1, 1, 10, 0.25, 'hello world', toFixedString('0123456789abcdef', 16), '2026-01-01 00:00:00', '2026-01-01 00:00:00.123', '2026-01-01', '2026-01-01', [1, 2, 3], [1, 2, 3], ['a', 'b'], [1.0, 2.0, 3.0], {'a': 1, 'b': 2}, ('a', 1), '550e8400-e29b-41d4-a716-446655440001', '192.0.2.1', '2001:db8::1', 12.34, (1.0, 2.0), [[(0.0, 0.0), (0.0, 10.0), (10.0, 10.0), (10.0, 0.0), (0.0, 0.0)]], 'us', '{"a": 1, "b": "x"}', 42, 'x'),
		(2, 2, 20, 0.50, 'clickhouse sql', toFixedString('fedcba9876543210', 16), '2026-01-01 01:00:00', '2026-01-01 01:00:00.456', '2026-01-02', '2026-01-02', [2, 3, 4], [2, 3, 4], ['b', 'c'], [2.0, 3.0, 4.0], {'b': 2, 'c': 3}, ('b', 2), '550e8400-e29b-41d4-a716-446655440002', '192.0.2.2', '2001:db8::2', 23.45, (2.0, 3.0), [[(1.0, 1.0), (1.0, 11.0), (11.0, 11.0), (11.0, 1.0), (1.0, 1.0)]], 'eu', '{"a": 2, "b": "y"}', 'abc', 42),
		(3, 1, 30, 0.75, 'alpha beta', toFixedString('aaaaaaaaaaaaaaaa', 16), '2026-01-01 02:00:00', '2026-01-01 02:00:00.789', '2026-01-03', '2026-01-03', [3, 4, 5], [3, 4, 5], ['c', 'd'], [3.0, 4.0, 5.0], {'c': 3, 'd': 4}, ('c', 3), '550e8400-e29b-41d4-a716-446655440003', '192.0.2.3', '2001:db8::3', 34.56, (3.0, 4.0), [[(2.0, 2.0), (2.0, 12.0), (12.0, 12.0), (12.0, 2.0), (2.0, 2.0)]], 'ap', '{"a": 3, "b": "z"}', true, 'y'),
		(4, 2, 40, 0.90, 'gamma delta', toFixedString('bbbbbbbbbbbbbbbb', 16), '2026-01-01 03:00:00', '2026-01-01 03:00:00.999', '2026-01-04', '2026-01-04', [4, 5, 6], [4, 5, 6], ['d', 'e'], [4.0, 5.0, 6.0], {'d': 4, 'e': 5}, ('d', 4), '550e8400-e29b-41d4-a716-446655440004', '192.0.2.4', '2001:db8::4', 45.67, (4.0, 5.0), [[(3.0, 3.0), (3.0, 13.0), (13.0, 13.0), (13.0, 3.0), (3.0, 3.0)]], 'us', '{"a": 4, "b": "w"}', 1.5, 7)`,
	)); err != nil {
		t.Fatal(err)
	}

	// MergeTree fixture for MergeTree-specific introspection functions.
	mtName := createTempTableWithCleanup(t, client, "fn_mt_fix", "(id UInt64, v String) ENGINE = MergeTree ORDER BY id")
	if err := client.ExecFragment(ctx, cksql.Build("INSERT INTO ", cksql.Identifier(mtName), " VALUES (1, 'ok')")); err != nil {
		t.Fatal(err)
	}

	// Join-engine fixture for joinGet / joinGetOrNull.
	joinName := createTempTableWithCleanup(t, client, "fn_join_fix", "(id UInt64, val String) ENGINE = Join(ANY, LEFT, id)")
	if err := client.ExecFragment(ctx, cksql.Build("INSERT INTO ", cksql.Identifier(joinName), " VALUES (1, 'j1'), (2, 'j2')")); err != nil {
		t.Fatal(err)
	}

	// Local flat and hierarchical dictionaries for all 43 dictGet* functions.
	dicts := setupDictFixtures(t, client)

	// Table handle bound to the fixture table ref.
	tbl := ckom.NewTableBuilder(tblName, ckom.NewMemory()).Build(ckom.TableOptions{})
	colID := rawExpr("id")
	colU8 := rawExpr("u8")
	colI64 := rawExpr("i64")
	colF64 := rawExpr("f64")
	colS := rawExpr("s")
	colFS := rawExpr("fs")
	colDT := rawExpr("dt")
	colDT64 := rawExpr("dt64")
	colD := rawExpr("d")
	colD32 := rawExpr("d32")
	colArr := rawExpr("arr")
	colUArr := rawExpr("uarr")
	colSArr := rawExpr("sarr")
	colFArr := rawExpr("farr")
	colM := rawExpr("m")
	colTup := rawExpr("tup")
	colUID := rawExpr("uid")
	colIP4 := rawExpr("ip4")
	colIP6 := rawExpr("ip6")
	colDec := rawExpr("dec")
	colPt := rawExpr("pt")
	colPoly := rawExpr("poly")
	colLC := rawExpr("lc")
	colJS := rawExpr("js")
	colDyn := rawExpr("dyn")
	colVar := rawExpr("varcol")

	specs := buildAllFunctionSpecs(
		tblName, mtName, joinName, dicts,
		colID, colU8, colI64, colF64, colS, colFS, colDT, colDT64, colD, colD32,
		colArr, colUArr, colSArr, colFArr, colM, colTup, colUID, colIP4, colIP6,
		colDec, colPt, colPoly, colLC, colJS, colDyn, colVar,
	)

	liveFuncs, err := fetchSystemFunctions(ctx, client)
	if err != nil {
		t.Fatal(err)
	}
	liveByName := make(map[string]systemFunctionInfo, len(liveFuncs))
	for _, f := range liveFuncs {
		liveByName[f.Name] = f
	}

	// Verify every canonical non-alias function has an explicit spec.
	for _, f := range liveFuncs {
		if f.AliasTo != "" {
			continue
		}
		if _, ok := specs[f.Name]; !ok {
			t.Fatalf("missing execution spec for canonical function %q (category=%q, is_aggregate=%d)", f.Name, f.Categories, f.IsAggregate)
		}
	}

	// Build full invocation map covering all canonical functions AND all aliases.
	allInvocations := make(map[string]fnExecSpec, len(liveFuncs))
	for _, f := range liveFuncs {
		if spec, ok := specs[f.Name]; ok {
			allInvocations[f.Name] = spec
			continue
		}
		if f.AliasTo == "" {
			t.Fatalf("missing execution spec for canonical function %q", f.Name)
		}
		targetSpec, ok := specs[f.AliasTo]
		if !ok {
			t.Fatalf("alias %q points to %q which has no spec", f.Name, f.AliasTo)
		}
		allInvocations[f.Name] = targetSpec
	}

	// Partition into batches by execution kind.
	var scalarNames, aggNames, windowNames, allowErrNames []string
	for _, f := range liveFuncs {
		spec := allInvocations[f.Name]
		switch spec.Kind {
		case fnExecScalar:
			scalarNames = append(scalarNames, f.Name)
		case fnExecAggregate:
			aggNames = append(aggNames, f.Name)
		case fnExecWindow:
			windowNames = append(windowNames, f.Name)
		case fnExecAllowError:
			allowErrNames = append(allowErrNames, f.Name)
		}
	}

	t.Run("scalar_functions", func(t *testing.T) {
		runBatchedFnCheck(t, ctx, client, tbl, 30, true, scalarNames, allInvocations)
	})

	t.Run("aggregate_functions", func(t *testing.T) {
		runBatchedFnCheck(t, ctx, client, tbl, 25, false, aggNames, allInvocations)
	})

	t.Run("window_functions", func(t *testing.T) {
		runBatchedFnCheck(t, ctx, client, tbl, 15, true, windowNames, allInvocations)
	})

	t.Run("bounded_error_allowlist", func(t *testing.T) {
		// Enforce SPEC.md §4 M4 #2 strictly: only genuinely rejected Internal functions,
		// explicit error-throwing functions, and external provider/model/dictionary functions
		// may use allowErrSpec, and every entry must assert an explicit non-zero ClickHouse code.
		allowedBoundedErrSet := map[string]bool{
			"__getScalar":               true,
			"__groupingForCube":         true,
			"__groupingForGroupingSets": true,
			"__groupingForRollup":       true,
			"__patchPartitionID":        true,
			"throwIf":                   true,
			"aggThrow":                  true,
			"timeSeriesThrowDuplicateSeriesIf": true,
			"aiClassify":                true,
			"aiEmbed":                   true,
			"aiExtract":                 true,
			"aiFilter":                  true,
			"aiGenerate":                true,
			"aiRedact":                  true,
			"aiSimilarity":              true,
			"aiTranslate":               true,
			"predictXGBoost":            true,
			"lemmatize":                 true,
			"synonyms":                  true,
		}
		for _, name := range allowErrNames {
			canonical := name
			if f := liveByName[name]; f.AliasTo != "" {
				canonical = f.AliasTo
			}
			if !allowedBoundedErrSet[canonical] {
				t.Errorf("function %q (canonical %q) is not permitted in SPEC.md §4 M4 #2 bounded allowlist", name, canonical)
				continue
			}
			spec := allInvocations[name]
			if spec.ExpectedCode <= 0 {
				t.Errorf("allowlist %q must declare an explicit non-zero ExpectedCode (got %d)", name, spec.ExpectedCode)
				continue
			}
			var q ckom.Query[ckom.Memory]
			if liveByName[name].IsAggregate == 1 {
				q = ckom.From(tbl).Select(ckom.AsAny(spec.Build(name), "res"))
			} else {
				q = ckom.From(tbl).Select(ckom.AsAny(spec.Build(name), "res")).Limit(1)
			}
			compiled, err := q.ToSQL()
			if err != nil {
				t.Errorf("allowlist %q ToSQL error: %v", name, err)
				continue
			}
			rows, err := client.QueryRaw(ctx, compiled.Statement)
			if err == nil {
				for rows.Next() {
				}
				err = rows.Err()
				_ = rows.Close()
			}
			chErr, ok := ckom.AsClickHouseError(err)
			if !ok || chErr.Kind != ckom.ErrorKindRequestFailed || chErr.ExecutionState != ckom.ExecutionStateRejected {
				t.Errorf("allowlist %q expected rejected ClickHouse server error, got %v", name, err)
				continue
			}
			if chErr.ClickHouseCode != spec.ExpectedCode {
				t.Errorf("allowlist %q code = %d (%s), want %d", name, chErr.ClickHouseCode, chErr.ClickHouseName, spec.ExpectedCode)
			}
		}

		// Also verify non-throwing branches of throwIf and timeSeriesThrowDuplicateSeriesIf succeed!
		var res uint8
		if err := scanOne(ctx, client, cksql.Raw("SELECT throwIf(0)"), &res); err != nil || res != 0 {
			t.Fatalf("throwIf(0) = %d, want 0 (err=%v)", res, err)
		}
		if err := scanOne(ctx, client, cksql.Raw("SELECT timeSeriesThrowDuplicateSeriesIf(toUInt64(0), toUInt64(0))"), &res); err != nil || res != 0 {
			t.Fatalf("timeSeriesThrowDuplicateSeriesIf(0, 0) = %d, want 0 (err=%v)", res, err)
		}
	})

	t.Run("case_insensitivity_and_case_folding_pairs", func(t *testing.T) {
		// Verify all 24 case-folding pairs execute via exact name.
		pairNames := []string{
			"hostName", "hostname",
			"JSONMergePatch", "jsonMergePatch",
			"DATE_DIFF", "date_diff", "dateDiff",
			"TIMESTAMP_DIFF", "timestamp_diff",
			"partitionID", "partitionId",
			"readWKB", "readWkb",
			"readWKT", "readWkt",
			"serverTimeZone", "serverTimezone",
			"sparkBar", "sparkbar",
			"SVG", "svg",
			"timeZone", "timezone",
			"timeZoneOf", "timezoneOf",
			"timeZoneOffset", "timezoneOffset",
			"toTimeZone", "toTimezone",
			"WKB", "wkb",
			"WKT", "wkt",
		}
		for _, name := range pairNames {
			spec := allInvocations[name]
			var q ckom.Query[ckom.Memory]
			if liveByName[name].IsAggregate == 1 {
				q = ckom.From(tbl).Select(ckom.AsAny(spec.Build(name), "v"))
			} else {
				q = ckom.From(tbl).Select(ckom.AsAny(spec.Build(name), "v")).Limit(1)
			}
			compiled, err := q.ToSQL()
			if err != nil {
				t.Errorf("case-folding pair %q ToSQL error: %v", name, err)
				continue
			}
			if err := execSingleCompiled(ctx, client, compiled); err != nil {
				t.Errorf("case-folding pair %q failed: %v", name, err)
			}
		}

		// Verify ALL case_insensitive=1 functions (scalar, aggregate, and window)
		// accept BOTH UPPERCASE and lowercase on the live server, and verify
		// case_insensitive=0 functions reject unmatched UPPER casing with Code 46.
		var ciScalar, ciAgg, ciWindow []string
		for _, f := range liveFuncs {
			if f.CaseInsensitive != 1 {
				continue
			}
			switch allInvocations[f.Name].Kind {
			case fnExecScalar:
				ciScalar = append(ciScalar, f.Name)
			case fnExecAggregate:
				ciAgg = append(ciAgg, f.Name)
			case fnExecWindow:
				ciWindow = append(ciWindow, f.Name)
			}
		}
		runCIBatch := func(names []string, batchSize int, withLimit bool, transform func(string) string, label string) {
			for start := 0; start < len(names); start += batchSize {
				end := min(start+batchSize, len(names))
				chunk := names[start:end]
				exprs := make([]ckom.AnyExpr, 0, len(chunk))
				for i, name := range chunk {
					spec := allInvocations[name]
					compiled, err := ckom.From(tbl).Select(spec.Build(name)).Limit(1).ToSQL()
					if err != nil {
						t.Fatal(err)
					}
					sel := strings.TrimPrefix(compiled.Statement, "SELECT ")
					if idx := strings.LastIndex(sel, " FROM "); idx >= 0 {
						sel = sel[:idx]
					}
					casedCall := strings.Replace(sel, name+"(", transform(name)+"(", 1)
					exprs = append(exprs, ckom.As(rawExpr(casedCall), fmt.Sprintf("u%d", i)))
				}
				q := ckom.From(tbl).Select(exprs...)
				if withLimit {
					q = q.Limit(1)
				}
				compiled, err := q.ToSQL()
				if err != nil {
					t.Fatal(err)
				}
				if err := execSingleCompiled(ctx, client, compiled); err != nil {
					for _, name := range chunk {
						spec := allInvocations[name]
						c1, _ := ckom.From(tbl).Select(spec.Build(name)).Limit(1).ToSQL()
						sel := strings.TrimPrefix(c1.Statement, "SELECT ")
						if idx := strings.LastIndex(sel, " FROM "); idx >= 0 {
							sel = sel[:idx]
						}
						casedCall := strings.Replace(sel, name+"(", transform(name)+"(", 1)
						q2 := ckom.From(tbl).Select(ckom.As(rawExpr(casedCall), "u"))
						if withLimit {
							q2 = q2.Limit(1)
						}
						c2, _ := q2.ToSQL()
						if err := execSingleCompiled(ctx, client, c2); err != nil {
							t.Errorf("case_insensitive=1 %s %q failed: %v (sql=%s)", label, name, err, c2.Statement)
						}
					}
				}
			}
		}
		runCIBatch(ciScalar, 30, true, strings.ToUpper, "scalar uppercase")
		runCIBatch(ciScalar, 30, true, strings.ToLower, "scalar lowercase")
		runCIBatch(ciAgg, 25, false, strings.ToUpper, "aggregate uppercase")
		runCIBatch(ciAgg, 25, false, strings.ToLower, "aggregate lowercase")
		runCIBatch(ciWindow, 15, true, strings.ToUpper, "window uppercase")
		runCIBatch(ciWindow, 15, true, strings.ToLower, "window lowercase")

		// Verify sample of case_insensitive=0 functions reject wrong case on server with Code 46 UNKNOWN_FUNCTION.
		for _, name := range []string{"toInt64", "cityHash64", "arrayMap", "substringUTF8", "geoDistance"} {
			rows, err := client.QueryRaw(ctx, "SELECT "+strings.ToUpper(name)+"(1)")
			if err == nil {
				for rows.Next() {
				}
				err = rows.Err()
				_ = rows.Close()
			}
			chErr, ok := ckom.AsClickHouseError(err)
			if !ok || chErr.ClickHouseCode != 46 {
				t.Errorf("case_insensitive=0 uppercase %q expected code 46 UNKNOWN_FUNCTION, got %v", name, err)
			}
		}
	})

	t.Run("native_transport_spot_check", func(t *testing.T) {
		// Verify representative functions across families decode cleanly over Native TCP too.
		q := ckom.From(tbl).Select(
			ckom.As(fn.ByName[uint64]("cityHash64", colS), "h"),
			ckom.As(fn.ByName[string]("upperUTF8", colS), "u"),
			ckom.As(fn.ByName[float64]("geoDistance", lit(0.0), lit(0.0), lit(1.0), lit(1.0)), "gd"),
			ckom.As(fn.UTMToGeo(lit(500000.0), lit(0.0), lit(31), lit(true)), "utm"),
			ckom.As(fn.ByName[string]("dictGetString", lit(dicts.FlatDict), lit("label"), colID), "dg"),
			ckom.As(ckom.WindowOver(fn.WindowByName[uint64]("row_number"), ckom.WindowSpec{OrderBy: []ckom.Order{ckom.Asc(colID)}}), "rn"),
		).OrderBy(ckom.Asc(colID)).Limit(1)
		compiled, err := q.ToSQL()
		if err != nil {
			t.Fatal(err)
		}
		if err := execSingleCompiled(ctx, nativeClient, compiled); err != nil {
			t.Fatalf("native transport spot check failed: %v", err)
		}
	})
}

func runBatchedFnCheck(
	t *testing.T,
	ctx context.Context,
	client *ckom.Client,
	tbl ckom.Table[ckom.Memory],
	batchSize int,
	withLimit bool,
	names []string,
	specs map[string]fnExecSpec,
) {
	t.Helper()
	for i := 0; i < len(names); i += batchSize {
		end := min(i+batchSize, len(names))
		execBatchRecursive(t, ctx, client, tbl, withLimit, names[i:end], specs)
	}
}

func execBatchRecursive(
	t *testing.T,
	ctx context.Context,
	client *ckom.Client,
	tbl ckom.Table[ckom.Memory],
	withLimit bool,
	batch []string,
	specs map[string]fnExecSpec,
) {
	t.Helper()
	if len(batch) == 0 {
		return
	}
	exprs := make([]ckom.AnyExpr, len(batch))
	for i, name := range batch {
		exprs[i] = ckom.AsAny(specs[name].Build(name), fmt.Sprintf("c%d", i))
	}
	q := ckom.From(tbl).Select(exprs...)
	if withLimit {
		q = q.Limit(1)
	}
	compiled, err := q.ToSQL()
	if err != nil {
		if len(batch) == 1 {
			t.Errorf("function %q ToSQL error: %v", batch[0], err)
			return
		}
		mid := len(batch) / 2
		execBatchRecursive(t, ctx, client, tbl, withLimit, batch[:mid], specs)
		execBatchRecursive(t, ctx, client, tbl, withLimit, batch[mid:], specs)
		return
	}
	if err := execSingleCompiled(ctx, client, compiled); err != nil {
		if len(batch) == 1 {
			t.Errorf("function %q live execution failed: %v\nSQL: %s", batch[0], err, compiled.Statement)
			return
		}
		mid := len(batch) / 2
		execBatchRecursive(t, ctx, client, tbl, withLimit, batch[:mid], specs)
		execBatchRecursive(t, ctx, client, tbl, withLimit, batch[mid:], specs)
	}
}

func execSingleCompiled(ctx context.Context, client *ckom.Client, compiled ckom.CompiledQuery) error {
	var opts []ckom.ExecOption
	if len(compiled.Params) > 0 {
		opts = append(opts, ckom.WithExecParams(compiled.Params))
	}
	rows, err := client.QueryRaw(ctx, compiled.Statement, opts...)
	if err != nil {
		return err
	}
	defer rows.Close()
	cols := rows.Columns()
	dest := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range dest {
		ptrs[i] = &dest[i]
	}
	rowCount := 0
	for rows.Next() {
		if err := rows.ScanRow(ptrs...); err != nil {
			return err
		}
		rowCount++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if rowCount == 0 {
		return fmt.Errorf("query returned 0 rows: %s", compiled.Statement)
	}
	return nil
}

func buildAllFunctionSpecs(
	tblName, mtName, joinName string,
	dicts dictFixtures,
	colID, colU8, colI64, colF64, colS, colFS, colDT, colDT64, colD, colD32,
	colArr, colUArr, colSArr, colFArr, colM, colTup, colUID, colIP4, colIP6,
	colDec, colPt, colPoly, colLC, colJS, colDyn, colVar ckom.Expr[any],
) map[string]fnExecSpec {
	s1 := litStr("hello")
	s2 := litStr("world")
	n1 := lit(int64(1))
	n2 := lit(int64(2))
	u1 := lit(uint64(1))
	u2 := lit(uint64(2))
	f1 := lit(0.5)
	f2 := lit(1.0)
	b1 := lit(true)
	lambdaUnary := rawExpr("x -> x + 1")
	lambdaBinary := rawExpr("(x, y) -> x + y")
	lambdaPred := rawExpr("x -> x > 0")
	lambdaMapKV := rawExpr("(k, v) -> v + 1")
	lambdaMapBool := rawExpr("(k, v) -> v > 0")
	lambdaFold := rawExpr("(acc, x) -> acc + x")

	bitmapExpr := rawExpr("bitmapBuild([toUInt32(1), toUInt32(2), toUInt32(3)])")
	bitmapExpr2 := rawExpr("bitmapBuild([toUInt32(2), toUInt32(3), toUInt32(4)])")
	nivExpr := rawExpr("numericIndexedVectorBuild(map(toUInt32(1), 2.5, toUInt32(2), 3.5))")
	nivExpr2 := rawExpr("numericIndexedVectorBuild(map(toUInt32(1), 1.5, toUInt32(2), 2.5))")
	ivSec := rawExpr("toIntervalSecond(1)")
	ivDay := rawExpr("toIntervalDay(1)")
	ivMin := rawExpr("toIntervalMinute(5)")
	ivTup := rawExpr("tuple(toIntervalSecond(1), toIntervalDay(1))")
	tsTags := rawExpr("[('__name__', 'cpu'), ('env', 'prod')]")
	tsTags2 := rawExpr("[('region', 'us')]")
	ringExpr := rawExpr("[(0.0, 0.0), (0.0, 10.0), (10.0, 10.0), (10.0, 0.0), (0.0, 0.0)]")
	lineExpr := rawExpr("[(0.0, 0.0), (1.0, 1.0)]")
	mLineExpr := rawExpr("[[(0.0, 0.0), (1.0, 1.0)]]")
	mPolyExpr := rawExpr("[[[(0.0, 0.0), (0.0, 10.0), (10.0, 10.0), (10.0, 0.0), (0.0, 0.0)]]]")
	mPointExpr := rawExpr("[(0.0, 0.0), (1.0, 1.0)]")
	wkbPt := rawExpr("unhex('010100000000000000000000000000000000000000')")
	wkbLine := rawExpr("unhex('01020000000200000000000000000000000000000000000000000000000000F03F000000000000F03F')")
	wkbPoly := rawExpr("unhex('0103000000010000000400000000000000000000000000000000000000000000000000F03F00000000000000000000000000000000000000000000F03F000000000000000000000000000000000000000000000000')")
	wkbMLine := rawExpr("unhex('01050000000100000001020000000200000000000000000000000000000000000000000000000000F03F000000000000F03F')")
	wkbMPt := rawExpr("unhex('010400000001000000010100000000000000000000000000000000000000')")
	wkbMPoly := rawExpr("unhex('0106000000010000000103000000010000000400000000000000000000000000000000000000000000000000F03F00000000000000000000000000000000000000000000F03F000000000000000000000000000000000000000000000000')")
	h3Idx1 := rawExpr("geoToH3(0.0, 0.0, 5)")
	h3Idx2 := rawExpr("geoToH3(0.01, 0.01, 5)")
	h3Edge := rawExpr("h3GetUnidirectionalEdge(geoToH3(0.0, 0.0, 5), h3kRing(geoToH3(0.0, 0.0, 5), 1)[2])")
	s2Idx1 := rawExpr("geoToS2(0.0, 0.0)")
	s2Idx2 := rawExpr("geoToS2(0.01, 0.01)")
	urlExpr := litStr("https://sub.example.com:8443/a/b/c?x=1&y=2#frag")
	jsonStr := litStr(`{"a": 1, "b": "x", "arr": [1, 2], "obj": {"k": "v"}}`)
	aggStateInt := rawExpr("sumState(i64)")
	aggStateTheta1 := rawExpr("uniqThetaState(id)")
	qbitExpr := rawExpr("CAST([1.0, 2.0, 3.0, 4.0], 'QBit(BFloat16, 4)')")
	qbitFloatExpr := rawExpr("CAST([1.0, 2.0, 3.0, 4.0], 'QBit(Float32, 4)')")
	qbitQ8 := rawExpr("quantizeBFloat16ToInt8(CAST([1.0, 2.0, 3.0, 4.0], 'QBit(BFloat16, 4)'))")
	f32ArrExpr := rawExpr("CAST([1.0, 2.0, 3.0, 4.0], 'Array(Float32)')")
	tsGroup1 := rawExpr("timeSeriesTagsToGroup([('__name__', 'cpu'), ('env', 'prod')])")
	tsGroup2 := rawExpr("timeSeriesTagsToGroup([('region', 'us'), ('env', 'dev')])")
	tsStoredID := rawExpr("assumeNotNull(if(timeSeriesStoreTags(id, [('a', 'b')]) >= 0, id, NULL))")

	m := map[string]fnExecSpec{
		// ===== Internal - Executed live when valid in SQL, else bounded error allowlist =====
		"_CAST":                     scalarSpec(colI64, lit("Int64")),
		"__actionName":              scalarSpec(lit("x"), lit("y")),
		"__applyFilter":             scalarSpec(lit("x"), colI64),
		"__bitBoolMaskAnd":          scalarSpec(colU8, colU8),
		"__bitBoolMaskOr":           scalarSpec(colU8, colU8),
		"__bitSwapLastTwo":          scalarSpec(colU8),
		"__bitWrapperFunc":          scalarSpec(colU8),
		"__divideIntegers":          scalarSpec(colI64, n2),
		"__getScalar":               allowErrSpec(36, lit("missing_scalar")),
		"__groupingForCube":         allowErrSpec(170, rawExpr("toUInt64(0)"), rawExpr("toUInt64(1)"), rawExpr("toUInt64(0)"), rawExpr("[toUInt64(0)]"), rawExpr("toUInt64(0)")),
		"__groupingForGroupingSets": allowErrSpec(170, rawExpr("toUInt64(0)"), rawExpr("toUInt64(1)"), rawExpr("toUInt64(0)"), rawExpr("[toUInt64(0)]"), rawExpr("toUInt64(0)")),
		"__groupingForRollup":       allowErrSpec(170, rawExpr("toUInt64(0)"), rawExpr("toUInt64(1)"), rawExpr("toUInt64(0)"), rawExpr("[toUInt64(0)]"), rawExpr("toUInt64(0)")),
		"__groupingOrdinary":        scalarSpec(rawExpr("toUInt64(0)"), rawExpr("[toUInt64(1)]"), rawExpr("toUInt64(0)")),
		"__patchPartitionID":        allowErrSpec(36, lit("all"), lit("0")),
		"__scalarSubqueryResult":    scalarSpec(colI64),
		"__toYearCalendarOnly":      scalarSpec(colD),
		"caseWithExpression":        scalarSpec(colI64, n1, s1, s2),
		"nested":                    scalarSpec(rawExpr("['a', 'b']"), rawExpr("[1, 2]"), rawExpr("[3, 4]")),
		"validateNestedArraySizes":  scalarSpec(rawExpr("toUInt8(1)"), rawExpr("[1, 2]"), rawExpr("[3, 4]")),

		// ===== Explicit Error-Throwing / Fuzzing - Bounded Error Allowlist =====
		"throwIf":                        allowErrSpec(395, n1),
		"aggThrow":                       allowErrSpec(503, colI64),
		"timeSeriesThrowDuplicateSeriesIf": allowErrSpec(768, u1, rawExpr("toUInt64(0)")),
		"fuzzQuery":                      scalarSpec(lit("SELECT 1")),

		// ===== External Provider / Model / Dict Files (11) - Bounded Error Allowlist =====
		"aiClassify":      allowErrSpec(36, lit("hello"), rawExpr("['a', 'b']")),
		"aiEmbed":         allowErrSpec(36, lit("hello"), lit("text-embedding-3-small")),
		"aiExtract":       allowErrSpec(36, lit("hello"), lit("extract")),
		"aiFilter":        allowErrSpec(36, lit("hello"), lit("is greeting")),
		"aiGenerate":      allowErrSpec(36, lit("hello")),
		"aiRedact":        allowErrSpec(36, lit("hello"), rawExpr("['name']")),
		"aiSimilarity":    allowErrSpec(36, lit("hello"), lit("world"), lit("text-embedding-3-small")),
		"aiTranslate":     allowErrSpec(36, lit("hello"), lit("es")),
		"predictXGBoost":  allowErrSpec(36, lit("nonexistent_model"), colF64),
		"lemmatize":       allowErrSpec(318, lit("en"), lit("running")),
		"synonyms":        allowErrSpec(318, lit("en"), lit("good")),

		// ===== Arithmetic (37) =====
		"abs":                  scalarSpec(colI64),
		"avg2":                 scalarSpec(colI64, n2),
		"byteSwap":             scalarSpec(colID),
		"divide":               scalarSpec(colF64, f2),
		"divideDecimal":        scalarSpec(colDec, rawExpr("toDecimal64('2.00', 2)")),
		"divideExact":          scalarSpec(colDec, rawExpr("toDecimal64('2.00', 2)")),
		"divideOrNull":         scalarSpec(colF64, f2),
		"gcd":                  scalarSpec(colI64, n2),
		"ifNotFinite":          scalarSpec(colF64, f1),
		"intDiv":               scalarSpec(colI64, n2),
		"intDivOrNull":         scalarSpec(colI64, n2),
		"intDivOrZero":         scalarSpec(colI64, n2),
		"isFinite":             scalarSpec(colF64),
		"isInfinite":           scalarSpec(colF64),
		"isNaN":                scalarSpec(colF64),
		"kqlBin":               scalarSpec(colI64, n2),
		"kqlBinAt":             scalarSpec(colI64, n2, n1),
		"kqlDateTimeBinAt":     scalarSpec(rawExpr("toDateTime64('2026-01-01 12:34:56', 9, 'UTC')"), rawExpr("toIntervalNanosecond(3600000000000)"), rawExpr("toDateTime64('2026-01-01 00:00:00', 9, 'UTC')")),
		"kqlDivide":            scalarSpec(colF64, f2),
		"kqlMultiply":          scalarSpec(colF64, f2),
		"kqlRangeCount":        scalarSpec(n1, lit(int64(10)), n2),
		"lcm":                  scalarSpec(colI64, n2),
		"max2":                 scalarSpec(colI64, n2),
		"midpoint":             scalarSpec(colI64, n2),
		"min2":                 scalarSpec(colI64, n2),
		"minus":                scalarSpec(colI64, n1),
		"modulo":               scalarSpec(colI64, n2),
		"moduloLegacy":         scalarSpec(colI64, n2),
		"moduloOrNull":         scalarSpec(colI64, n2),
		"moduloOrZero":         scalarSpec(colI64, n2),
		"multiply":             scalarSpec(colI64, n2),
		"multiplyDecimal":      scalarSpec(colDec, rawExpr("toDecimal64('2.00', 2)")),
		"negate":               scalarSpec(colI64),
		"plus":                 scalarSpec(colI64, n1),
		"positiveModulo":       scalarSpec(colI64, n2),
		"positiveModuloOrNull": scalarSpec(colI64, n2),
		"sqr":                  scalarSpec(colI64),

		// ===== Mathematical (41) =====
		"acos":            scalarSpec(colF64),
		"acosh":           scalarSpec(f2),
		"asin":            scalarSpec(colF64),
		"asinh":           scalarSpec(colF64),
		"atan":            scalarSpec(colF64),
		"atan2":           scalarSpec(colF64, f2),
		"atanh":           scalarSpec(colF64),
		"cbrt":            scalarSpec(colF64),
		"cos":             scalarSpec(colF64),
		"cosh":            scalarSpec(colF64),
		"degrees":         scalarSpec(colF64),
		"e":               scalarSpec(),
		"erf":             scalarSpec(colF64),
		"erfc":            scalarSpec(colF64),
		"exp":             scalarSpec(colF64),
		"exp10":           scalarSpec(colF64),
		"exp2":            scalarSpec(colF64),
		"factorial":       scalarSpec(lit(uint8(5))),
		"hypot":           scalarSpec(colF64, f2),
		"intExp10":        scalarSpec(lit(uint8(3))),
		"intExp2":         scalarSpec(lit(uint8(3))),
		"isPrime":         scalarSpec(colID),
		"isProbablePrime": scalarSpec(colID),
		"lgamma":          scalarSpec(colF64),
		"log":             scalarSpec(colF64),
		"log10":           scalarSpec(colF64),
		"log1p":           scalarSpec(colF64),
		"log2":            scalarSpec(colF64),
		"pi":              scalarSpec(),
		"pow":             scalarSpec(colF64, f2),
		"proportionsZTest": scalarSpec(lit(uint64(10)), lit(uint64(100)), lit(uint64(20)), lit(uint64(100)), lit(0.95), lit("unpooled")),
		"radians":         scalarSpec(colF64),
		"sigmoid":         scalarSpec(colF64),
		"sign":            scalarSpec(colI64),
		"sin":             scalarSpec(colF64),
		"sinh":            scalarSpec(colF64),
		"sqrt":            scalarSpec(colF64),
		"tan":             scalarSpec(colF64),
		"tanh":            scalarSpec(colF64),
		"tgamma":          scalarSpec(colF64),
		"widthBucket":     scalarSpec(colF64, lit(0.0), lit(1.0), lit(uint64(5))),

		// ===== Rounding (9) =====
		"ceil":         scalarSpec(colF64),
		"floor":        scalarSpec(colF64),
		"round":        scalarSpec(colF64, lit(2)),
		"roundAge":     scalarSpec(colI64),
		"roundBankers": scalarSpec(colF64, lit(1)),
		"roundDown":    scalarSpec(colF64, rawExpr("[0.0, 0.5, 1.0]")),
		"roundDuration": scalarSpec(colI64),
		"roundToExp2":  scalarSpec(colI64),
		"trunc":        scalarSpec(colF64, lit(1)),

		// ===== Logical (4) =====
		"and": scalarSpec(b1, b1),
		"not": scalarSpec(b1),
		"or":  scalarSpec(b1, lit(false)),
		"xor": scalarSpec(b1, lit(false)),

		// ===== Conditional (5) =====
		"clamp":    scalarSpec(colI64, lit(int64(0)), lit(int64(25))),
		"greatest": scalarSpec(colI64, n2),
		"if":       scalarSpec(b1, s1, s2),
		"least":    scalarSpec(colI64, n2),
		"multiIf":  scalarSpec(b1, s1, lit(false), s2, s1),

		// ===== Comparison (24) =====
		"equals":                  scalarSpec(colI64, n1),
		"globalIn":                scalarSpec(colU8, rawExpr("(1, 2)")),
		"globalInIgnoreSet":       scalarSpec(colU8, rawExpr("(1, 2)")),
		"globalNotIn":             scalarSpec(colU8, rawExpr("(9)")),
		"globalNotInIgnoreSet":    scalarSpec(colU8, rawExpr("(9)")),
		"globalNotNullIn":         scalarSpec(colU8, rawExpr("(9)")),
		"globalNotNullInIgnoreSet": scalarSpec(colU8, rawExpr("(9)")),
		"globalNullIn":            scalarSpec(colU8, rawExpr("(1, 2)")),
		"globalNullInIgnoreSet":   scalarSpec(colU8, rawExpr("(1, 2)")),
		"greater":                 scalarSpec(colI64, n1),
		"greaterOrEquals":         scalarSpec(colI64, n1),
		"in":                      scalarSpec(colU8, rawExpr("(1, 2)")),
		"inIgnoreSet":             scalarSpec(colU8, rawExpr("(1, 2)")),
		"isDistinctFrom":          scalarSpec(colI64, n2),
		"isNotDistinctFrom":       scalarSpec(colI64, n1),
		"less":                    scalarSpec(colI64, n2),
		"lessOrEquals":            scalarSpec(colI64, n2),
		"notEquals":               scalarSpec(colI64, n2),
		"notIn":                   scalarSpec(colU8, rawExpr("(9)")),
		"notInIgnoreSet":          scalarSpec(colU8, rawExpr("(9)")),
		"notNullIn":               scalarSpec(colU8, rawExpr("(9)")),
		"notNullInIgnoreSet":      scalarSpec(colU8, rawExpr("(9)")),
		"nullIn":                  scalarSpec(colU8, rawExpr("(1, 2)")),
		"nullInIgnoreSet":         scalarSpec(colU8, rawExpr("(1, 2)")),

		// ===== Bit (14) =====
		"bitAnd":             scalarSpec(colID, u2),
		"bitCount":           scalarSpec(colID),
		"bitHammingDistance": scalarSpec(colID, u2),
		"bitNot":             scalarSpec(colID),
		"bitOr":              scalarSpec(colID, u2),
		"bitRotateLeft":      scalarSpec(colID, lit(uint8(1))),
		"bitRotateRight":     scalarSpec(colID, lit(uint8(1))),
		"bitShiftLeft":       scalarSpec(colID, lit(uint8(1))),
		"bitShiftRight":      scalarSpec(colID, lit(uint8(1))),
		"bitSlice":           scalarSpec(colS, lit(1), lit(4)),
		"bitTest":            scalarSpec(colID, lit(uint8(0))),
		"bitTestAll":         scalarSpec(colID, lit(uint8(0)), lit(uint8(1))),
		"bitTestAny":         scalarSpec(colID, lit(uint8(0)), lit(uint8(1))),
		"bitXor":             scalarSpec(colID, u2),

		// ===== Null (10) =====
		"assumeNotNull":   scalarSpec(rawExpr("toNullable(i64)")),
		"coalesce":        scalarSpec(rawExpr("NULL"), colI64),
		"firstNonDefault": scalarSpec(lit(int64(0)), colI64),
		"ifNull":          scalarSpec(rawExpr("NULL"), colI64),
		"isNotNull":       scalarSpec(colI64),
		"isNull":          scalarSpec(colI64),
		"isNullable":      scalarSpec(colI64),
		"isZeroOrNull":    scalarSpec(colI64),
		"nullIf":          scalarSpec(colI64, n1),
		"toNullable":      scalarSpec(colI64),

		// ===== Random Number (20) - Crash/hang guarded =====
		"fuzzBits":             scalarSpec(lit("hello"), lit(0.01)),
		"rand":                 scalarSpec(),
		"rand64":               scalarSpec(),
		"randBernoulli":        scalarSpec(lit(0.5)),
		"randBinomial":         scalarSpec(lit(uint64(10)), lit(0.5)),
		"randCanonical":        scalarSpec(),
		"randChiSquared":       scalarSpec(lit(2.0)),
		"randConstant":         scalarSpec(),
		"randExponential":      scalarSpec(lit(1.0)),
		"randFisherF":          scalarSpec(lit(2.0), lit(3.0)),
		"randLogNormal":        scalarSpec(lit(0.0), lit(1.0)),
		"randNegativeBinomial": scalarSpec(lit(uint64(5)), lit(0.5)),
		"randNormal":           scalarSpec(lit(0.0), lit(1.0)),
		"randPoisson":          scalarSpec(lit(1.0)),
		"randStudentT":         scalarSpec(lit(3.0)),
		"randUniform":          scalarSpec(lit(0.0), lit(1.0)),
		"randomFixedString":    scalarSpec(lit(uint64(8))),
		"randomPrintableASCII": scalarSpec(lit(uint64(8))),
		"randomString":         scalarSpec(lit(uint64(8))),
		"randomStringUTF8":     scalarSpec(lit(uint64(8))),

		// ===== ULID & UUID (16) =====
		"ULIDStringToDateTime":     scalarSpec(rawExpr("toString(generateULID())")),
		"generateULID":             scalarSpec(),
		"UUIDNumToString":          scalarSpec(rawExpr("UUIDStringToNum('550e8400-e29b-41d4-a716-446655440001')")),
		"UUIDStringToNum":          scalarSpec(lit("550e8400-e29b-41d4-a716-446655440001")),
		"UUIDToNum":                scalarSpec(colUID),
		"UUIDv7ToDateTime":         scalarSpec(rawExpr("generateUUIDv7()")),
		"dateTime64ToSnowflakeID":  scalarSpec(colDT64),
		"dateTimeToSnowflakeID":    scalarSpec(colDT),
		"dateTimeToUUIDv7":         scalarSpec(colDT),
		"generateSnowflakeID":      scalarSpec(),
		"generateUUIDv4":           scalarSpec(),
		"generateUUIDv7":           scalarSpec(),
		"snowflakeIDToDateTime":    scalarSpec(rawExpr("generateSnowflakeID()")),
		"snowflakeIDToDateTime64":  scalarSpec(rawExpr("generateSnowflakeID()")),
		"toUUIDOrDefault":          scalarSpec(lit("bad"), colUID),
		"toUUIDOrNull":             scalarSpec(lit("bad")),

		// ===== IP Address (28) =====
		"IPv4CIDRToRange":         scalarSpec(colIP4, lit(uint8(24))),
		"IPv4NumToString":         scalarSpec(rawExpr("IPv4StringToNum('192.0.2.1')")),
		"IPv4NumToStringClassC":   scalarSpec(rawExpr("IPv4StringToNum('192.0.2.1')")),
		"IPv4StringToNum":         scalarSpec(lit("192.0.2.1")),
		"IPv4StringToNumOrDefault": scalarSpec(lit("bad")),
		"IPv4StringToNumOrNull":   scalarSpec(lit("bad")),
		"IPv4ToIPv6":              scalarSpec(colIP4),
		"IPv6CIDRToRange":         scalarSpec(colIP6, lit(uint8(64))),
		"IPv6NumToString":         scalarSpec(rawExpr("IPv6StringToNum('2001:db8::1')")),
		"IPv6StringToNum":         scalarSpec(lit("2001:db8::1")),
		"IPv6StringToNumOrDefault": scalarSpec(lit("bad")),
		"IPv6StringToNumOrNull":   scalarSpec(lit("bad")),
		"cutIPv6":                 scalarSpec(colIP6, lit(uint8(1)), lit(uint8(1))),
		"ipcryptDecrypt":          scalarSpec(rawExpr("ipcryptEncrypt(ip4, '0123456789abcdef')"), lit("0123456789abcdef")),
		"ipcryptEncrypt":          scalarSpec(colIP4, lit("0123456789abcdef")),
		"ipcryptPrefixDecrypt":    scalarSpec(rawExpr("ipcryptPrefixEncrypt(ip4, '0123456789abcdeffedcba9876543210')"), lit("0123456789abcdeffedcba9876543210")),
		"ipcryptPrefixEncrypt":    scalarSpec(colIP4, lit("0123456789abcdeffedcba9876543210")),
		"isIPAddressInRange":      scalarSpec(lit("192.0.2.1"), lit("192.0.2.0/24")),
		"isIPv4String":            scalarSpec(lit("192.0.2.1")),
		"isIPv6String":            scalarSpec(lit("2001:db8::1")),
		"toIPv4":                  scalarSpec(lit("192.0.2.1")),
		"toIPv4OrDefault":         scalarSpec(lit("bad"), colIP4),
		"toIPv4OrNull":            scalarSpec(lit("bad")),
		"toIPv4OrZero":            scalarSpec(lit("bad")),
		"toIPv6":                  scalarSpec(lit("2001:db8::1")),
		"toIPv6OrDefault":         scalarSpec(lit("bad"), colIP6),
		"toIPv6OrNull":            scalarSpec(lit("bad")),
		"toIPv6OrZero":            scalarSpec(lit("bad")),

		// ===== Encryption (6) =====
		"HMAC":             scalarSpec(lit("sha256"), lit("msg"), lit("key")),
		"aes_decrypt_mysql": scalarSpec(lit("aes-128-ecb"), rawExpr("aes_encrypt_mysql('aes-128-ecb', 'hello', '0123456789abcdef')"), lit("0123456789abcdef")),
		"aes_encrypt_mysql": scalarSpec(lit("aes-128-ecb"), lit("hello"), lit("0123456789abcdef")),
		"decrypt":          scalarSpec(lit("aes-128-cbc"), rawExpr("encrypt('aes-128-cbc', 'hello', '0123456789abcdef', '0123456789abcdef')"), lit("0123456789abcdef"), lit("0123456789abcdef")),
		"encrypt":          scalarSpec(lit("aes-128-cbc"), lit("hello"), lit("0123456789abcdef"), lit("0123456789abcdef")),
		"tryDecrypt":       scalarSpec(lit("aes-128-cbc"), rawExpr("encrypt('aes-128-cbc', 'hello', '0123456789abcdef', '0123456789abcdef')"), lit("0123456789abcdef"), lit("0123456789abcdef")),

		// ===== Encoding (18) =====
		"bech32Decode":          scalarSpec(rawExpr("bech32Encode('bc', unhex('0011'))")),
		"bech32Encode":          scalarSpec(lit("bc"), rawExpr("unhex('0011')")),
		"bin":                   scalarSpec(colID),
		"bitPositionsToArray":   scalarSpec(colID),
		"bitmaskToArray":        scalarSpec(colID),
		"bitmaskToList":         scalarSpec(colID),
		"char":                  scalarSpec(lit(uint8(65)), lit(uint8(66))),
		"decodeQuotedPrintable": scalarSpec(lit("hello=20world")),
		"encodeQuotedPrintable": scalarSpec(colS),
		"hex":                   scalarSpec(colS),
		"hilbertDecode":         scalarSpec(lit(uint8(2)), rawExpr("hilbertEncode(toUInt64(1), toUInt64(2))")),
		"hilbertEncode":         scalarSpec(u1, u2),
		"mortonDecode":          scalarSpec(lit(uint8(2)), rawExpr("mortonEncode(toUInt64(1), toUInt64(2))")),
		"mortonEncode":          scalarSpec(u1, u2),
		"sqidDecode":            scalarSpec(rawExpr("sqidEncode(1, 2)")),
		"sqidEncode":            scalarSpec(u1, u2),
		"unbin":                 scalarSpec(lit("01000001")),
		"unhex":                 scalarSpec(lit("4142")),

		// ===== Financial (4) =====
		"financialInternalRateOfReturn":         scalarSpec(rawExpr("[-100.0, 50.0, 60.0]")),
		"financialInternalRateOfReturnExtended": scalarSpec(rawExpr("[-100.0, 50.0, 60.0]"), rawExpr("[toDate('2026-01-01'), toDate('2026-06-01'), toDate('2027-01-01')]")),
		"financialNetPresentValue":              scalarSpec(lit(0.1), rawExpr("[-100.0, 50.0, 60.0]")),
		"financialNetPresentValueExtended":      scalarSpec(lit(0.1), rawExpr("[-100.0, 50.0, 60.0]"), rawExpr("[toDate('2026-01-01'), toDate('2026-06-01'), toDate('2027-01-01')]")),

		// ===== QBit (2) =====
		"dequantizeInt8ToBFloat16": scalarSpec(qbitQ8),
		"quantizeBFloat16ToInt8":   scalarSpec(qbitExpr),

		// ===== Natural Language Processing (5) - 3 live, 2 in bounded allowlist =====
		"detectLanguage":      scalarSpec(lit("Hello world, this is a test sentence in English.")),
		"detectLanguageMixed": scalarSpec(lit("Hello world, this is a test sentence in English.")),
		"stem":                scalarSpec(lit("running"), lit("en")),

		// ===== Introspection (9) - Safe inputs with allow_introspection_functions=1 =====
		"addressToLine":            scalarSpec(rawExpr("toUInt64(0)")),
		"addressToLineWithInlines": scalarSpec(rawExpr("toUInt64(0)")),
		"addressToSymbol":          scalarSpec(rawExpr("toUInt64(0)")),
		"demangle":                 scalarSpec(lit("_Z3foov")),
		"getQueryProfileEvent":     scalarSpec(lit("Query")),
		"isMergeTreePartCoveredBy": scalarSpec(lit("all_0_0_0"), lit("all_0_0_0")),
		"logTrace":                 scalarSpec(lit("e2e")),
		"mergeTreePartInfo":        scalarSpec(lit("all_0_0_0")),
		"tid":                      scalarSpec(),

		// ===== Bitmap (20) =====
		"bitmapAnd":              scalarSpec(bitmapExpr, bitmapExpr2),
		"bitmapAndCardinality":   scalarSpec(bitmapExpr, bitmapExpr2),
		"bitmapAndnot":           scalarSpec(bitmapExpr, bitmapExpr2),
		"bitmapAndnotCardinality": scalarSpec(bitmapExpr, bitmapExpr2),
		"bitmapBuild":            scalarSpec(colUArr),
		"bitmapCardinality":      scalarSpec(bitmapExpr),
		"bitmapContains":         scalarSpec(bitmapExpr, rawExpr("toUInt32(1)")),
		"bitmapHasAll":           scalarSpec(bitmapExpr, bitmapExpr2),
		"bitmapHasAny":           scalarSpec(bitmapExpr, bitmapExpr2),
		"bitmapMax":              scalarSpec(bitmapExpr),
		"bitmapMin":              scalarSpec(bitmapExpr),
		"bitmapOr":               scalarSpec(bitmapExpr, bitmapExpr2),
		"bitmapOrCardinality":    scalarSpec(bitmapExpr, bitmapExpr2),
		"bitmapSubsetInRange":    scalarSpec(bitmapExpr, rawExpr("toUInt32(1)"), rawExpr("toUInt32(3)")),
		"bitmapSubsetLimit":      scalarSpec(bitmapExpr, rawExpr("toUInt32(1)"), rawExpr("toUInt32(2)")),
		"bitmapToArray":          scalarSpec(bitmapExpr),
		"bitmapTransform":        scalarSpec(bitmapExpr, rawExpr("[toUInt32(1)]"), rawExpr("[toUInt32(10)]")),
		"bitmapXor":              scalarSpec(bitmapExpr, bitmapExpr2),
		"bitmapXorCardinality":   scalarSpec(bitmapExpr, bitmapExpr2),
		"subBitmap":              scalarSpec(bitmapExpr, rawExpr("toUInt32(0)"), rawExpr("toUInt32(2)")),

		// ===== NumericIndexedVector (16) =====
		"numericIndexedVectorAllValueSum":           scalarSpec(nivExpr),
		"numericIndexedVectorBuild":                 scalarSpec(rawExpr("map(toUInt32(1), 2.5)")),
		"numericIndexedVectorCardinality":           scalarSpec(nivExpr),
		"numericIndexedVectorGetValue":              scalarSpec(nivExpr, rawExpr("toUInt32(1)")),
		"numericIndexedVectorPointwiseAdd":          scalarSpec(nivExpr, nivExpr2),
		"numericIndexedVectorPointwiseDivide":       scalarSpec(nivExpr, nivExpr2),
		"numericIndexedVectorPointwiseEqual":        scalarSpec(nivExpr, nivExpr2),
		"numericIndexedVectorPointwiseGreater":      scalarSpec(nivExpr, nivExpr2),
		"numericIndexedVectorPointwiseGreaterEqual": scalarSpec(nivExpr, nivExpr2),
		"numericIndexedVectorPointwiseLess":         scalarSpec(nivExpr, nivExpr2),
		"numericIndexedVectorPointwiseLessEqual":    scalarSpec(nivExpr, nivExpr2),
		"numericIndexedVectorPointwiseMultiply":     scalarSpec(nivExpr, nivExpr2),
		"numericIndexedVectorPointwiseNotEqual":     scalarSpec(nivExpr, nivExpr2),
		"numericIndexedVectorPointwiseSubtract":     scalarSpec(nivExpr, nivExpr2),
		"numericIndexedVectorShortDebugString":      scalarSpec(nivExpr),
		"numericIndexedVectorToMap":                 scalarSpec(nivExpr),

		// ===== Time Window (6) =====
		"hop":         scalarSpec(colDT, ivMin, ivMin),
		"hopEnd":      scalarSpec(colDT, ivMin, ivMin),
		"hopStart":    scalarSpec(colDT, ivMin, ivMin),
		"tumble":      scalarSpec(colDT, ivMin),
		"tumbleEnd":   scalarSpec(colDT, ivMin),
		"tumbleStart": scalarSpec(colDT, ivMin),

		// ===== Embedded Dictionary (10, backed by GeoBase fixture in e2e-server-features.xml) =====
		"regionHierarchy":      scalarSpec(rawExpr("toUInt32(213)")),
		"regionIn":             scalarSpec(rawExpr("toUInt32(213)"), rawExpr("toUInt32(225)")),
		"regionToArea":         scalarSpec(rawExpr("toUInt32(213)")),
		"regionToCity":         scalarSpec(rawExpr("toUInt32(213)")),
		"regionToContinent":    scalarSpec(rawExpr("toUInt32(213)")),
		"regionToCountry":      scalarSpec(rawExpr("toUInt32(213)")),
		"regionToDistrict":     scalarSpec(rawExpr("toUInt32(213)")),
		"regionToName":         scalarSpec(rawExpr("toUInt32(213)")),
		"regionToPopulation":   scalarSpec(rawExpr("toUInt32(213)")),
		"regionToTopContinent": scalarSpec(rawExpr("toUInt32(213)")),

		// ===== Dictionary (43) =====
		"dictGet":                   scalarSpec(lit(dicts.FlatDict), lit("label"), colID),
		"dictGetAll":                scalarSpec(lit(dicts.RegexpDict), lit("label"), lit("foobar")),
		"dictGetChildren":           scalarSpec(lit(dicts.HierarchicalDict), u1),
		"dictGetDate":               scalarSpec(lit(dicts.FlatDict), lit("d"), colID),
		"dictGetDateOrDefault":      scalarSpec(lit(dicts.FlatDict), lit("d"), colID, colD),
		"dictGetDateTime":           scalarSpec(lit(dicts.FlatDict), lit("dt"), colID),
		"dictGetDateTimeOrDefault":  scalarSpec(lit(dicts.FlatDict), lit("dt"), colID, colDT),
		"dictGetDescendants":        scalarSpec(lit(dicts.HierarchicalDict), u1),
		"dictGetFloat32":            scalarSpec(lit(dicts.FlatDict), lit("f32"), colID),
		"dictGetFloat32OrDefault":   scalarSpec(lit(dicts.FlatDict), lit("f32"), colID, rawExpr("toFloat32(0)")),
		"dictGetFloat64":            scalarSpec(lit(dicts.FlatDict), lit("score"), colID),
		"dictGetFloat64OrDefault":   scalarSpec(lit(dicts.FlatDict), lit("score"), colID, lit(0.0)),
		"dictGetHierarchy":          scalarSpec(lit(dicts.HierarchicalDict), u2),
		"dictGetIPv4":               scalarSpec(lit(dicts.FlatDict), lit("ip4"), colID),
		"dictGetIPv4OrDefault":      scalarSpec(lit(dicts.FlatDict), lit("ip4"), colID, colIP4),
		"dictGetIPv6":               scalarSpec(lit(dicts.FlatDict), lit("ip6"), colID),
		"dictGetIPv6OrDefault":      scalarSpec(lit(dicts.FlatDict), lit("ip6"), colID, colIP6),
		"dictGetInt16":              scalarSpec(lit(dicts.FlatDict), lit("i16"), colID),
		"dictGetInt16OrDefault":     scalarSpec(lit(dicts.FlatDict), lit("i16"), colID, rawExpr("toInt16(0)")),
		"dictGetInt32":              scalarSpec(lit(dicts.FlatDict), lit("i32"), colID),
		"dictGetInt32OrDefault":     scalarSpec(lit(dicts.FlatDict), lit("i32"), colID, rawExpr("toInt32(0)")),
		"dictGetInt64":              scalarSpec(lit(dicts.FlatDict), lit("i64"), colID),
		"dictGetInt64OrDefault":     scalarSpec(lit(dicts.FlatDict), lit("i64"), colID, rawExpr("toInt64(0)")),
		"dictGetInt8":               scalarSpec(lit(dicts.FlatDict), lit("i8"), colID),
		"dictGetInt8OrDefault":      scalarSpec(lit(dicts.FlatDict), lit("i8"), colID, rawExpr("toInt8(0)")),
		"dictGetKeys":               scalarSpec(lit(dicts.FlatDict), lit("label"), lit("root")),
		"dictGetOrDefault":          scalarSpec(lit(dicts.FlatDict), lit("label"), colID, lit("fallback")),
		"dictGetOrNull":             scalarSpec(lit(dicts.FlatDict), lit("label"), colID),
		"dictGetRoot":               scalarSpec(lit(dicts.HierarchicalDict), u2),
		"dictGetString":             scalarSpec(lit(dicts.FlatDict), lit("label"), colID),
		"dictGetStringOrDefault":    scalarSpec(lit(dicts.FlatDict), lit("label"), colID, lit("fallback")),
		"dictGetUInt16":             scalarSpec(lit(dicts.FlatDict), lit("u16"), colID),
		"dictGetUInt16OrDefault":    scalarSpec(lit(dicts.FlatDict), lit("u16"), colID, rawExpr("toUInt16(0)")),
		"dictGetUInt32":             scalarSpec(lit(dicts.FlatDict), lit("u32"), colID),
		"dictGetUInt32OrDefault":    scalarSpec(lit(dicts.FlatDict), lit("u32"), colID, rawExpr("toUInt32(0)")),
		"dictGetUInt64":             scalarSpec(lit(dicts.FlatDict), lit("u64"), colID),
		"dictGetUInt64OrDefault":    scalarSpec(lit(dicts.FlatDict), lit("u64"), colID, rawExpr("toUInt64(0)")),
		"dictGetUInt8":              scalarSpec(lit(dicts.FlatDict), lit("u8"), colID),
		"dictGetUInt8OrDefault":     scalarSpec(lit(dicts.FlatDict), lit("u8"), colID, rawExpr("toUInt8(0)")),
		"dictGetUUID":               scalarSpec(lit(dicts.FlatDict), lit("uid"), colID),
		"dictGetUUIDOrDefault":      scalarSpec(lit(dicts.FlatDict), lit("uid"), colID, colUID),
		"dictHas":                   scalarSpec(lit(dicts.FlatDict), colID),
		"dictIsIn":                  scalarSpec(lit(dicts.HierarchicalDict), u2, u1),

		// ===== Distance (21) =====
		"L1Distance":                        scalarSpec(colFArr, colFArr),
		"L1Norm":                            scalarSpec(colFArr),
		"L1Normalize":                       scalarSpec(colFArr),
		"L2Distance":                        scalarSpec(colFArr, colFArr),
		"L2DistanceTransposed":              scalarSpec(qbitFloatExpr, f32ArrExpr, lit(uint64(4))),
		"L2DistanceTransposedQuantized":     scalarSpec(qbitQ8, f32ArrExpr, lit(uint64(4))),
		"L2Norm":                            scalarSpec(colFArr),
		"L2Normalize":                       scalarSpec(colFArr),
		"L2SquaredDistance":                 scalarSpec(colFArr, colFArr),
		"L2SquaredNorm":                     scalarSpec(colFArr),
		"LinfDistance":                      scalarSpec(colFArr, colFArr),
		"LinfNorm":                          scalarSpec(colFArr),
		"LinfNormalize":                     scalarSpec(colFArr),
		"LpDistance":                        scalarSpec(colFArr, colFArr, lit(3.0)),
		"LpNorm":                            scalarSpec(colFArr, lit(3.0)),
		"LpNormalize":                       scalarSpec(colFArr, lit(3.0)),
		"cosineDistance":                    scalarSpec(colFArr, colFArr),
		"cosineDistanceTransposed":          scalarSpec(qbitFloatExpr, f32ArrExpr, lit(uint64(4))),
		"cosineDistanceTransposedQuantized": scalarSpec(qbitQ8, f32ArrExpr, lit(uint64(4))),
		"dotProductTransposed":              scalarSpec(qbitFloatExpr, f32ArrExpr, lit(uint64(4))),
		"dotProductTransposedQuantized":     scalarSpec(qbitQ8, f32ArrExpr, lit(uint64(4))),

		// ===== Machine Learning (9) =====
		"assignCentroid":                   scalarSpec(rawExpr("[1.5, 2.5]"), rawExpr("[[1.0, 2.0], [3.0, 4.0]]")),
		"evalMLMethod":                     scalarSpec(rawExpr("(SELECT stochasticLinearRegressionState(0.1, 0.0, 2, 'SGD')(f64, toFloat64(id)) FROM " + tblName + ")"), lit(1.0)),
		"hierarchicalKMeans":               aggParamSpec([]any{1, 2, 10, 100}, rawExpr("[toFloat64(id), f64]")),
		"naiveBayesClassifier":             scalarSpec(lit(dicts.NaiveBayesDict), lit("hello world")),
		"naiveBayesClassifierWithAllProbs": scalarSpec(lit(dicts.NaiveBayesDict), lit("hello world")),
		"naiveBayesClassifierWithProb":     scalarSpec(lit(dicts.NaiveBayesDict), lit("hello world")),
		"stochasticLinearRegression":    aggParamSpec([]any{0.1, 0.0, 2, "SGD"}, colF64, rawExpr("toFloat64(id)")),
		"stochasticLogisticRegression":  aggParamSpec([]any{0.1, 0.0, 2, "SGD"}, rawExpr("if(id % 2 = 0, 1.0, -1.0)"), colF64),
	}

	// Continue filling remaining families in helper functions to keep code readable.
	fillDateAndConversionSpecs(m, colID, colI64, colF64, colS, colFS, colDT, colDT64, colD, colD32, colUID, ivSec, ivDay, ivMin, ivTup)
	fillStringAndURLSpecs(m, colS, colSArr, s1, s2, urlExpr)
	fillArrayMapTupleJSONSpecs(m, colID, colI64, colF64, colS, colArr, colSArr, colM, colTup, colJS, colDyn, colVar, jsonStr, lambdaUnary, lambdaBinary, lambdaPred, lambdaMapKV, lambdaMapBool, lambdaFold)
	fillHashGeoOtherSpecs(m, tblName, mtName, joinName, colID, colU8, colI64, colF64, colS, colFS, colDT, colDT64, colD, colArr, colLC, colJS, colDyn, colVar, colPt, colPoly, s1, s2, ringExpr, lineExpr, mLineExpr, mPolyExpr, mPointExpr, wkbPt, wkbLine, wkbPoly, wkbMLine, wkbMPt, wkbMPoly, h3Idx1, h3Idx2, h3Edge, s2Idx1, s2Idx2, aggStateInt, aggStateTheta1)
	fillAggregateAndTimeSeriesSpecs(m, colID, colU8, colI64, colF64, colS, colDT, colArr, colSArr, colM, colJS, colDyn, tsTags, tsTags2, tsGroup1, tsGroup2, tsStoredID, bitmapExpr, nivExpr)

	return m
}

func fillDateAndConversionSpecs(
	m map[string]fnExecSpec,
	colID, colI64, colF64, colS, colFS, colDT, colDT64, colD, colD32, colUID, ivSec, ivDay, ivMin, ivTup ckom.Expr[any],
) {
	dateSpecs := map[string]fnExecSpec{
		"UTCTimestamp":                 scalarSpec(),
		"YYYYMMDDToDate":               scalarSpec(lit(uint32(20260101))),
		"YYYYMMDDToDate32":             scalarSpec(lit(uint32(20260101))),
		"YYYYMMDDhhmmssToDateTime":     scalarSpec(lit(uint64(20260101000000))),
		"YYYYMMDDhhmmssToDateTime64":   scalarSpec(lit(uint64(20260101000000)), lit(3)),
		"addDate":                      scalarSpec(colD, ivDay),
		"addDays":                      scalarSpec(colD, lit(1)),
		"addHours":                     scalarSpec(colDT, lit(1)),
		"addInterval":                  scalarSpec(ivSec, ivSec),
		"addMicroseconds":              scalarSpec(colDT64, lit(100)),
		"addMilliseconds":              scalarSpec(colDT64, lit(100)),
		"addMinutes":                   scalarSpec(colDT, lit(5)),
		"addMonths":                    scalarSpec(colD, lit(1)),
		"addNanoseconds":               scalarSpec(colDT64, lit(100)),
		"addQuarters":                  scalarSpec(colD, lit(1)),
		"addSeconds":                   scalarSpec(colDT, lit(10)),
		"addTupleOfIntervals":          scalarSpec(colDT, ivTup),
		"addWeeks":                     scalarSpec(colD, lit(1)),
		"addYears":                     scalarSpec(colD, lit(1)),
		"age":                          scalarSpec(lit("day"), colD, colD),
		"changeDay":                    scalarSpec(colD, lit(2)),
		"changeHour":                   scalarSpec(colDT, lit(2)),
		"changeMinute":                 scalarSpec(colDT, lit(2)),
		"changeMonth":                  scalarSpec(colD, lit(2)),
		"changeSecond":                 scalarSpec(colDT, lit(2)),
		"changeYear":                   scalarSpec(colD, lit(2027)),
		"dateDiff":                     scalarSpec(lit("day"), colD, colD),
		"dateName":                     scalarSpec(lit("month"), colDT),
		"dateTrunc":                    scalarSpec(lit("day"), colDT),
		"formatDateTime":               scalarSpec(colDT, lit("%Y-%m-%d")),
		"formatDateTimeInJodaSyntax":   scalarSpec(colDT, lit("yyyy-MM-dd")),
		"fromDaysSinceYearZero":        scalarSpec(lit(739617)),
		"fromDaysSinceYearZero32":      scalarSpec(lit(739617)),
		"fromModifiedJulianDay":        scalarSpec(lit(60000)),
		"fromModifiedJulianDayOrNull":  scalarSpec(lit(60000)),
		"fromUTCTimestamp":             scalarSpec(rawExpr("toDateTime('2026-01-01 00:00:00')"), lit("UTC")),
		"fromUnixTimestamp":            scalarSpec(lit(uint32(1700000000))),
		"fromUnixTimestampInJodaSyntax": scalarSpec(lit(uint32(1700000000)), lit("yyyy-MM-dd")),
		"localtime":                    scalarSpec(),
		"makeDate":                     scalarSpec(lit(2026), lit(1), lit(1)),
		"makeDate32":                   scalarSpec(lit(2026), lit(1), lit(1)),
		"makeDateTime":                 scalarSpec(lit(2026), lit(1), lit(1), lit(0), lit(0), lit(0)),
		"makeDateTime64":               scalarSpec(lit(2026), lit(1), lit(1), lit(0), lit(0), lit(0), lit(0), lit(3)),
		"monthName":                    scalarSpec(colD),
		"now":                          scalarSpec(),
		"now64":                        scalarSpec(lit(3)),
		"nowInBlock":                   scalarSpec(),
		"nowInBlock64":                 scalarSpec(lit(3)),
		"serverTimezone":               scalarSpec(),
		"subDate":                      scalarSpec(colD, ivDay),
		"subtractDays":                 scalarSpec(colD, lit(1)),
		"subtractHours":                scalarSpec(colDT, lit(1)),
		"subtractInterval":             scalarSpec(ivSec, ivSec),
		"subtractMicroseconds":         scalarSpec(colDT64, lit(100)),
		"subtractMilliseconds":         scalarSpec(colDT64, lit(100)),
		"subtractMinutes":              scalarSpec(colDT, lit(5)),
		"subtractMonths":               scalarSpec(colD, lit(1)),
		"subtractNanoseconds":          scalarSpec(colDT64, lit(100)),
		"subtractQuarters":             scalarSpec(colD, lit(1)),
		"subtractSeconds":              scalarSpec(colDT, lit(10)),
		"subtractTupleOfIntervals":     scalarSpec(colDT, ivTup),
		"subtractWeeks":                scalarSpec(colD, lit(1)),
		"subtractYears":                scalarSpec(colD, lit(1)),
		"timeDiff":                     scalarSpec(colDT, colDT),
		"timeSlot":                     scalarSpec(colDT),
		"timeSlots":                    scalarSpec(rawExpr("toDateTime('2026-01-01 00:00:00')"), rawExpr("toUInt32(3600)")),
		"timestamp":                    scalarSpec(lit("2026-01-01 00:00:00")),
		"timezone":                     scalarSpec(),
		"timezoneOf":                   scalarSpec(colDT),
		"timezoneOffset":               scalarSpec(colDT),
		"toDayOfMonth":                 scalarSpec(colD),
		"toDayOfWeek":                  scalarSpec(colD),
		"toDayOfYear":                  scalarSpec(colD),
		"toDaysInMonth":                scalarSpec(colD),
		"toDaysSinceYearZero":          scalarSpec(colD),
		"toHour":                       scalarSpec(colDT),
		"toISOWeek":                    scalarSpec(colD),
		"toISOYear":                    scalarSpec(colD),
		"toLastDayOfMonth":             scalarSpec(colD),
		"toLastDayOfWeek":              scalarSpec(colD),
		"toMicrosecond":                scalarSpec(colDT64),
		"toMillisecond":                scalarSpec(colDT64),
		"toMinute":                     scalarSpec(colDT),
		"toModifiedJulianDay":          scalarSpec(lit("2026-01-01")),
		"toModifiedJulianDayOrNull":    scalarSpec(lit("2026-01-01")),
		"toMonday":                     scalarSpec(colD),
		"toMonth":                      scalarSpec(colD),
		"toMonthNumSinceEpoch":         scalarSpec(colD),
		"toNanosecond":                 scalarSpec(colDT64),
		"toQuarter":                    scalarSpec(colD),
		"toRelativeDayNum":             scalarSpec(colD),
		"toRelativeHourNum":            scalarSpec(colDT),
		"toRelativeMinuteNum":          scalarSpec(colDT),
		"toRelativeMonthNum":           scalarSpec(colD),
		"toRelativeQuarterNum":         scalarSpec(colD),
		"toRelativeSecondNum":          scalarSpec(colDT),
		"toRelativeWeekNum":            scalarSpec(colD),
		"toRelativeYearNum":            scalarSpec(colD),
		"toSecond":                     scalarSpec(colDT),
		"toStartOfDay":                 scalarSpec(colDT),
		"toStartOfFifteenMinutes":      scalarSpec(colDT),
		"toStartOfFiveMinutes":         scalarSpec(colDT),
		"toStartOfHour":                scalarSpec(colDT),
		"toStartOfISOYear":             scalarSpec(colD),
		"toStartOfInterval":            scalarSpec(colDT, ivMin),
		"toStartOfMicrosecond":         scalarSpec(colDT64),
		"toStartOfMillisecond":         scalarSpec(colDT64),
		"toStartOfMinute":              scalarSpec(colDT),
		"toStartOfMonth":               scalarSpec(colD),
		"toStartOfNanosecond":          scalarSpec(colDT64),
		"toStartOfQuarter":             scalarSpec(colD),
		"toStartOfSecond":              scalarSpec(colDT64),
		"toStartOfTenMinutes":          scalarSpec(colDT),
		"toStartOfWeek":                scalarSpec(colD),
		"toStartOfYear":                scalarSpec(colD),
		"toTimeWithFixedDate":          scalarSpec(colDT),
		"toTimezone":                   scalarSpec(colDT, lit("UTC")),
		"toUTCTimestamp":               scalarSpec(rawExpr("toDateTime('2026-01-01 00:00:00')"), lit("UTC")),
		"toUnixTimestamp":              scalarSpec(colDT),
		"toWeek":                       scalarSpec(colD),
		"toYYYYMM":                     scalarSpec(colD),
		"toYYYYMMDD":                   scalarSpec(colD),
		"toYYYYMMDDhhmmss":             scalarSpec(colDT),
		"toYear":                       scalarSpec(colD),
		"toYearNumSinceEpoch":          scalarSpec(colD),
		"toYearWeek":                   scalarSpec(colD),
		"today":                        scalarSpec(),
		"yesterday":                    scalarSpec(),

		// ===== Type Conversion (183) =====
		"CAST":                                  scalarSpec(colI64, lit("String")),
		"DATE":                                  scalarSpec(lit("2026-01-01")),
		"accurateCast":                          scalarSpec(colI64, lit("Int32")),
		"accurateCastOrDefault":                 scalarSpec(colI64, lit("Int32"), rawExpr("toInt32(0)")),
		"accurateCastOrNull":                    scalarSpec(colI64, lit("Int32")),
		"formatRow":                             scalarSpec(lit("JSONEachRow"), colID, colS),
		"formatRowNoNewline":                    scalarSpec(lit("JSONEachRow"), colID, colS),
		"fromUnixTimestamp64Micro":              scalarSpec(lit(int64(1700000000000000))),
		"fromUnixTimestamp64Milli":              scalarSpec(lit(int64(1700000000000))),
		"fromUnixTimestamp64Nano":               scalarSpec(lit(int64(1700000000000000000))),
		"fromUnixTimestamp64Second":             scalarSpec(lit(int64(1700000000))),
		"kqlParameterCast":                      scalarSpec(lit(1), lit("int"), lit("x")),
		"kqlToTimespan":                         scalarSpec(lit("1d")),
		"parseDateTime":                         scalarSpec(lit("2026-01-01 00:00:00"), lit("%Y-%m-%d %H:%i:%s")),
		"parseDateTime32BestEffort":             scalarSpec(lit("2026-01-01 00:00:00")),
		"parseDateTime32BestEffortOrNull":       scalarSpec(lit("bad")),
		"parseDateTime32BestEffortOrZero":       scalarSpec(lit("bad")),
		"parseDateTime64":                       scalarSpec(lit("2026-01-01 00:00:00"), lit("%Y-%m-%d %H:%i:%s")),
		"parseDateTime64BestEffort":             scalarSpec(lit("2026-01-01 00:00:00.123")),
		"parseDateTime64BestEffortOrNull":       scalarSpec(lit("bad")),
		"parseDateTime64BestEffortOrZero":       scalarSpec(lit("bad")),
		"parseDateTime64BestEffortUS":           scalarSpec(lit("01/02/2026 00:00:00")),
		"parseDateTime64BestEffortUSOrNull":     scalarSpec(lit("bad")),
		"parseDateTime64BestEffortUSOrZero":     scalarSpec(lit("bad")),
		"parseDateTime64InJodaSyntax":           scalarSpec(lit("2026-01-01"), lit("yyyy-MM-dd")),
		"parseDateTime64InJodaSyntaxOrNull":     scalarSpec(lit("bad"), lit("yyyy-MM-dd")),
		"parseDateTime64InJodaSyntaxOrZero":     scalarSpec(lit("bad"), lit("yyyy-MM-dd")),
		"parseDateTime64OrNull":                 scalarSpec(lit("bad"), lit("%Y-%m-%d")),
		"parseDateTime64OrZero":                 scalarSpec(lit("bad"), lit("%Y-%m-%d")),
		"parseDateTimeBestEffort":               scalarSpec(lit("2026-01-01 00:00:00")),
		"parseDateTimeBestEffortOrNull":         scalarSpec(lit("bad")),
		"parseDateTimeBestEffortOrZero":         scalarSpec(lit("bad")),
		"parseDateTimeBestEffortUS":             scalarSpec(lit("01/02/2026 00:00:00")),
		"parseDateTimeBestEffortUSOrNull":       scalarSpec(lit("bad")),
		"parseDateTimeBestEffortUSOrZero":       scalarSpec(lit("bad")),
		"parseDateTimeInJodaSyntax":             scalarSpec(lit("2026-01-01"), lit("yyyy-MM-dd")),
		"parseDateTimeInJodaSyntaxOrNull":       scalarSpec(lit("bad"), lit("yyyy-MM-dd")),
		"parseDateTimeInJodaSyntaxOrZero":       scalarSpec(lit("bad"), lit("yyyy-MM-dd")),
		"parseDateTimeOrNull":                   scalarSpec(lit("bad"), lit("%Y-%m-%d")),
		"parseDateTimeOrZero":                   scalarSpec(lit("bad"), lit("%Y-%m-%d")),
		"reinterpret":                           scalarSpec(colI64, lit("UInt64")),
		"reinterpretAsBFloat16":                 scalarSpec(lit(uint16(0x3f80))),
		"reinterpretAsDate":                     scalarSpec(lit(uint16(20000))),
		"reinterpretAsDateTime":                 scalarSpec(lit(uint32(1700000000))),
		"reinterpretAsFixedString":              scalarSpec(colI64),
		"reinterpretAsFloat32":                  scalarSpec(lit(uint32(0x3f800000))),
		"reinterpretAsFloat64":                  scalarSpec(colI64),
		"reinterpretAsInt128":                   scalarSpec(colFS),
		"reinterpretAsInt16":                    scalarSpec(lit(uint16(1))),
		"reinterpretAsInt256":                   scalarSpec(rawExpr("toFixedString('0123456789abcdef0123456789abcdef', 32)")),
		"reinterpretAsInt32":                    scalarSpec(lit(uint32(1))),
		"reinterpretAsInt64":                    scalarSpec(colID),
		"reinterpretAsInt8":                     scalarSpec(lit(uint8(1))),
		"reinterpretAsString":                   scalarSpec(colI64),
		"reinterpretAsUInt128":                  scalarSpec(colFS),
		"reinterpretAsUInt16":                   scalarSpec(lit(int16(1))),
		"reinterpretAsUInt256":                  scalarSpec(rawExpr("toFixedString('0123456789abcdef0123456789abcdef', 32)")),
		"reinterpretAsUInt32":                   scalarSpec(lit(int32(1))),
		"reinterpretAsUInt64":                   scalarSpec(colI64),
		"reinterpretAsUInt8":                    scalarSpec(lit(int8(1))),
		"reinterpretAsUUID":                     scalarSpec(colFS),
		"toBFloat16":                            scalarSpec(colF64),
		"toBFloat16OrNull":                      scalarSpec(lit("bad")),
		"toBFloat16OrZero":                      scalarSpec(lit("bad")),
		"toBool":                                scalarSpec(lit(1)),
		"toDate":                                scalarSpec(colDT),
		"toDate32":                              scalarSpec(colDT),
		"toDate32OrDefault":                     scalarSpec(lit("bad"), colD32),
		"toDate32OrNull":                        scalarSpec(lit("bad")),
		"toDate32OrZero":                        scalarSpec(lit("bad")),
		"toDateOrDefault":                       scalarSpec(lit("bad"), colD),
		"toDateOrNull":                          scalarSpec(lit("bad")),
		"toDateOrZero":                          scalarSpec(lit("bad")),
		"toDateTime":                            scalarSpec(colD),
		"toDateTime32":                          scalarSpec(colD),
		"toDateTime64":                          scalarSpec(colDT, lit(3)),
		"toDateTime64OrDefault":                 scalarSpec(lit("bad"), lit(3), lit("UTC"), rawExpr("toDateTime64(0, 3)")),
		"toDateTime64OrNull":                    scalarSpec(lit("bad"), lit(3)),
		"toDateTime64OrZero":                    scalarSpec(lit("bad"), lit(3)),
		"toDateTimeOrDefault":                   scalarSpec(lit("bad"), lit("UTC"), rawExpr("toDateTime(0)")),
		"toDateTimeOrNull":                      scalarSpec(lit("bad")),
		"toDateTimeOrZero":                      scalarSpec(lit("bad")),
		"toDecimal128":                          scalarSpec(lit("12.34"), lit(2)),
		"toDecimal128OrDefault":                 scalarSpec(lit("bad"), lit(2), rawExpr("toDecimal128('0', 2)")),
		"toDecimal128OrNull":                    scalarSpec(lit("bad"), lit(2)),
		"toDecimal128OrZero":                    scalarSpec(lit("bad"), lit(2)),
		"toDecimal256":                          scalarSpec(lit("12.34"), lit(2)),
		"toDecimal256OrDefault":                 scalarSpec(lit("bad"), lit(2), rawExpr("toDecimal256('0', 2)")),
		"toDecimal256OrNull":                    scalarSpec(lit("bad"), lit(2)),
		"toDecimal256OrZero":                    scalarSpec(lit("bad"), lit(2)),
		"toDecimal32":                           scalarSpec(lit("12.34"), lit(2)),
		"toDecimal32OrDefault":                  scalarSpec(lit("bad"), lit(2), rawExpr("toDecimal32('0', 2)")),
		"toDecimal32OrNull":                     scalarSpec(lit("bad"), lit(2)),
		"toDecimal32OrZero":                     scalarSpec(lit("bad"), lit(2)),
		"toDecimal64":                           scalarSpec(lit("12.34"), lit(2)),
		"toDecimal64OrDefault":                  scalarSpec(lit("bad"), lit(2), rawExpr("toDecimal64('0', 2)")),
		"toDecimal64OrNull":                     scalarSpec(lit("bad"), lit(2)),
		"toDecimal64OrZero":                     scalarSpec(lit("bad"), lit(2)),
		"toDecimalString":                       scalarSpec(colF64, lit(2)),
		"toFixedString":                         scalarSpec(lit("abc"), lit(4)),
		"toFloat32":                             scalarSpec(colF64),
		"toFloat32OrDefault":                    scalarSpec(lit("bad"), rawExpr("toFloat32(0)")),
		"toFloat32OrNull":                       scalarSpec(lit("bad")),
		"toFloat32OrZero":                       scalarSpec(lit("bad")),
		"toFloat64":                             scalarSpec(colI64),
		"toFloat64OrDefault":                    scalarSpec(lit("bad"), lit(0.0)),
		"toFloat64OrNull":                       scalarSpec(lit("bad")),
		"toFloat64OrZero":                       scalarSpec(lit("bad")),
		"toInt128":                              scalarSpec(colI64),
		"toInt128OrDefault":                     scalarSpec(lit("bad"), rawExpr("toInt128(0)")),
		"toInt128OrNull":                        scalarSpec(lit("bad")),
		"toInt128OrZero":                        scalarSpec(lit("bad")),
		"toInt16":                               scalarSpec(colI64),
		"toInt16OrDefault":                      scalarSpec(lit("bad"), rawExpr("toInt16(0)")),
		"toInt16OrNull":                         scalarSpec(lit("bad")),
		"toInt16OrZero":                         scalarSpec(lit("bad")),
		"toInt256":                              scalarSpec(colI64),
		"toInt256OrDefault":                     scalarSpec(lit("bad"), rawExpr("toInt256(0)")),
		"toInt256OrNull":                        scalarSpec(lit("bad")),
		"toInt256OrZero":                        scalarSpec(lit("bad")),
		"toInt32":                               scalarSpec(colI64),
		"toInt32OrDefault":                      scalarSpec(lit("bad"), rawExpr("toInt32(0)")),
		"toInt32OrNull":                         scalarSpec(lit("bad")),
		"toInt32OrZero":                         scalarSpec(lit("bad")),
		"toInt64":                               scalarSpec(colID),
		"toInt64OrDefault":                      scalarSpec(lit("bad"), rawExpr("toInt64(0)")),
		"toInt64OrNull":                         scalarSpec(lit("bad")),
		"toInt64OrZero":                         scalarSpec(lit("bad")),
		"toInt8":                                scalarSpec(colI64),
		"toInt8OrDefault":                       scalarSpec(lit("bad"), rawExpr("toInt8(0)")),
		"toInt8OrNull":                          scalarSpec(lit("bad")),
		"toInt8OrZero":                          scalarSpec(lit("bad")),
		"toInterval":                            scalarSpec(lit(1), lit("second")),
		"toIntervalDay":                         scalarSpec(lit(1)),
		"toIntervalHour":                        scalarSpec(lit(1)),
		"toIntervalMicrosecond":                 scalarSpec(lit(1)),
		"toIntervalMillisecond":                 scalarSpec(lit(1)),
		"toIntervalMinute":                      scalarSpec(lit(1)),
		"toIntervalMonth":                       scalarSpec(lit(1)),
		"toIntervalNanosecond":                  scalarSpec(lit(1)),
		"toIntervalQuarter":                     scalarSpec(lit(1)),
		"toIntervalSecond":                      scalarSpec(lit(1)),
		"toIntervalWeek":                        scalarSpec(lit(1)),
		"toIntervalYear":                        scalarSpec(lit(1)),
		"toLowCardinality":                      scalarSpec(colS),
		"toString":                              scalarSpec(colI64),
		"toStringCutToZero":                     scalarSpec(colFS),
		"toTime":                                scalarSpec(lit("12:34:56")),
		"toTime64":                              scalarSpec(lit("12:34:56.789"), lit(3)),
		"toTime64OrNull":                        scalarSpec(lit("bad"), lit(3)),
		"toTime64OrZero":                        scalarSpec(lit("bad"), lit(3)),
		"toTimeOrNull":                          scalarSpec(lit("bad")),
		"toTimeOrZero":                          scalarSpec(lit("bad")),
		"toUInt128":                             scalarSpec(colID),
		"toUInt128OrDefault":                    scalarSpec(lit("bad"), rawExpr("toUInt128(0)")),
		"toUInt128OrNull":                       scalarSpec(lit("bad")),
		"toUInt128OrZero":                       scalarSpec(lit("bad")),
		"toUInt16":                              scalarSpec(colID),
		"toUInt16OrDefault":                     scalarSpec(lit("bad"), rawExpr("toUInt16(0)")),
		"toUInt16OrNull":                        scalarSpec(lit("bad")),
		"toUInt16OrZero":                        scalarSpec(lit("bad")),
		"toUInt256":                             scalarSpec(colID),
		"toUInt256OrDefault":                    scalarSpec(lit("bad"), rawExpr("toUInt256(0)")),
		"toUInt256OrNull":                       scalarSpec(lit("bad")),
		"toUInt256OrZero":                       scalarSpec(lit("bad")),
		"toUInt32":                              scalarSpec(colID),
		"toUInt32OrDefault":                     scalarSpec(lit("bad"), rawExpr("toUInt32(0)")),
		"toUInt32OrNull":                        scalarSpec(lit("bad")),
		"toUInt32OrZero":                        scalarSpec(lit("bad")),
		"toUInt64":                              scalarSpec(colI64),
		"toUInt64OrDefault":                     scalarSpec(lit("bad"), rawExpr("toUInt64(0)")),
		"toUInt64OrNull":                        scalarSpec(lit("bad")),
		"toUInt64OrZero":                        scalarSpec(lit("bad")),
		"toUInt8":                               scalarSpec(colID),
		"toUInt8OrDefault":                      scalarSpec(lit("bad"), lit(uint8(0))),
		"toUInt8OrNull":                         scalarSpec(lit("bad")),
		"toUInt8OrZero":                         scalarSpec(lit("bad")),
		"toUUID":                                scalarSpec(lit("550e8400-e29b-41d4-a716-446655440001")),
		"toUUIDOrZero":                          scalarSpec(lit("bad")),
		"toUnixTimestamp64Micro":                scalarSpec(colDT64),
		"toUnixTimestamp64Milli":                scalarSpec(colDT64),
		"toUnixTimestamp64Nano":                 scalarSpec(colDT64),
		"toUnixTimestamp64Second":               scalarSpec(colDT64),
	}
	for k, v := range dateSpecs {
		m[k] = v
	}
}

func fillStringAndURLSpecs(
	m map[string]fnExecSpec,
	colS, colSArr ckom.Expr[any],
	s1, s2, urlExpr ckom.Expr[string],
) {
	specs := map[string]fnExecSpec{
		// ===== String (101) =====
		"CRC32":                        scalarSpec(colS),
		"CRC32IEEE":                    scalarSpec(colS),
		"CRC64":                        scalarSpec(colS),
		"appendTrailingCharIfAbsent":   scalarSpec(colS, lit("/")),
		"ascii":                        scalarSpec(colS),
		"base32Decode":                 scalarSpec(rawExpr("base32Encode('hello')")),
		"base32Encode":                 scalarSpec(colS),
		"base58Decode":                 scalarSpec(rawExpr("base58Encode('hello')")),
		"base58Encode":                 scalarSpec(colS),
		"base64Decode":                 scalarSpec(rawExpr("base64Encode('hello')")),
		"base64Encode":                 scalarSpec(colS),
		"base64URLDecode":              scalarSpec(rawExpr("base64URLEncode('hello')")),
		"base64URLEncode":              scalarSpec(colS),
		"basename":                     scalarSpec(lit("/a/b/c.txt")),
		"byteHammingDistance":          scalarSpec(colS, s1),
		"caseFoldUTF8":                 scalarSpec(colS),
		"compareSubstrings":            scalarSpec(colS, s1, lit(0), lit(0), lit(3)),
		"concat":                       scalarSpec(colS, s2),
		"concatAssumeInjective":        scalarSpec(colS, s2),
		"concatWithSeparator":          scalarSpec(lit("-"), colS, s2),
		"concatWithSeparatorAssumeInjective": scalarSpec(lit("-"), colS, s2),
		"conv":                         scalarSpec(lit("FF"), lit(16), lit(10)),
		"convertCharset":               scalarSpec(colS, lit("UTF-8"), lit("ASCII")),
		"damerauLevenshteinDistance":   scalarSpec(colS, s1),
		"decodeHTMLComponent":          scalarSpec(lit("a&amp;b")),
		"decodeXMLComponent":           scalarSpec(lit("a&amp;b")),
		"editDistance":                 scalarSpec(colS, s1),
		"editDistanceRatio":            scalarSpec(colS, s1),
		"editDistanceRatioUTF8":        scalarSpec(colS, s1),
		"editDistanceUTF8":             scalarSpec(colS, s1),
		"encodeXMLComponent":           scalarSpec(colS),
		"endsWith":                     scalarSpec(colS, lit("d")),
		"endsWithCaseInsensitive":      scalarSpec(colS, lit("D")),
		"endsWithCaseInsensitiveUTF8":  scalarSpec(colS, lit("D")),
		"endsWithUTF8":                 scalarSpec(colS, lit("d")),
		"extractTextFromHTML":          scalarSpec(lit("<p>hello</p>")),
		"firstLine":                    scalarSpec(lit("a\nb")),
		"idnaDecode":                   scalarSpec(lit("xn--bcher-kva.example")),
		"idnaEncode":                   scalarSpec(lit("bücher.example")),
		"initcap":                      scalarSpec(colS),
		"initcapUTF8":                  scalarSpec(colS),
		"isValidASCII":                 scalarSpec(colS),
		"isValidUTF8":                  scalarSpec(colS),
		"jaroSimilarity":               scalarSpec(colS, s1),
		"jaroWinklerSimilarity":        scalarSpec(colS, s1),
		"left":                         scalarSpec(colS, lit(3)),
		"leftPad":                      scalarSpec(colS, lit(20), lit(" ")),
		"leftPadUTF8":                  scalarSpec(colS, lit(20), lit(" ")),
		"leftUTF8":                     scalarSpec(colS, lit(3)),
		"lengthUTF8":                   scalarSpec(colS),
		"lower":                        scalarSpec(colS),
		"lowerUTF8":                    scalarSpec(colS),
		"naturalSortKey":               scalarSpec(colS),
		"normalizeUTF8NFC":             scalarSpec(colS),
		"normalizeUTF8NFD":             scalarSpec(colS),
		"normalizeUTF8NFKC":            scalarSpec(colS),
		"normalizeUTF8NFKCCasefold":    scalarSpec(colS),
		"normalizeUTF8NFKD":            scalarSpec(colS),
		"punycodeDecode":               scalarSpec(rawExpr("punycodeEncode('bücher')")),
		"punycodeEncode":               scalarSpec(lit("bücher")),
		"regexpExtract":                scalarSpec(colS, lit("([a-z]+)"), lit(1)),
		"regexpPosition":               scalarSpec(colS, lit("[a-z]+")),
		"removeDiacriticsUTF8":         scalarSpec(lit("café")),
		"repeat":                       scalarSpec(s1, lit(2)),
		"reverseUTF8":                  scalarSpec(colS),
		"right":                        scalarSpec(colS, lit(3)),
		"rightPad":                     scalarSpec(colS, lit(20), lit(" ")),
		"rightPadUTF8":                 scalarSpec(colS, lit(20), lit(" ")),
		"rightUTF8":                    scalarSpec(colS, lit(3)),
		"soundex":                      scalarSpec(colS),
		"space":                        scalarSpec(lit(3)),
		"sparseGrams":                  scalarSpec(colS),
		"sparseGramsHashes":            scalarSpec(colS),
		"sparseGramsHashesUTF8":        scalarSpec(colS),
		"sparseGramsUTF8":              scalarSpec(colS),
		"startsWith":                   scalarSpec(colS, lit("h")),
		"startsWithCaseInsensitive":    scalarSpec(colS, lit("H")),
		"startsWithCaseInsensitiveUTF8": scalarSpec(colS, lit("H")),
		"startsWithUTF8":               scalarSpec(colS, lit("h")),
		"stringBytesEntropy":           scalarSpec(colS),
		"stringBytesUniq":              scalarSpec(colS),
		"stringJaccardIndex":           scalarSpec(colS, s1),
		"stringJaccardIndexUTF8":       scalarSpec(colS, s1),
		"stringSimilarityRatio":        scalarSpec(colS, s1),
		"stringSimilarityRatioUTF8":    scalarSpec(colS, s1),
		"substring":                    scalarSpec(colS, lit(1), lit(3)),
		"substringIndex":               scalarSpec(colS, lit(" "), lit(1)),
		"substringIndexUTF8":           scalarSpec(colS, lit(" "), lit(1)),
		"substringUTF8":                scalarSpec(colS, lit(1), lit(3)),
		"toValidUTF8":                  scalarSpec(colS),
		"trimBoth":                     scalarSpec(colS),
		"trimLeft":                     scalarSpec(colS),
		"trimRight":                    scalarSpec(colS),
		"tryBase32Decode":              scalarSpec(lit("!!!")),
		"tryBase58Decode":              scalarSpec(lit("0OIl")),
		"tryBase64Decode":              scalarSpec(lit("!!!")),
		"tryBase64URLDecode":           scalarSpec(lit("!!!")),
		"tryIdnaEncode":                scalarSpec(lit("bücher.example")),
		"tryPunycodeDecode":            scalarSpec(lit("!!!")),
		"upper":                        scalarSpec(colS),
		"upperUTF8":                    scalarSpec(colS),

		// ===== String Replacement (11) =====
		"format":            scalarSpec(lit("{0}-{1}"), s1, s2),
		"overlay":           scalarSpec(colS, lit("X"), lit(1), lit(1)),
		"overlayUTF8":       scalarSpec(colS, lit("X"), lit(1), lit(1)),
		"printf":            scalarSpec(lit("%s-%s"), s1, s2),
		"regexpQuoteMeta":   scalarSpec(lit("a.b+c")),
		"replaceAll":        scalarSpec(colS, lit(" "), lit("_")),
		"replaceOne":        scalarSpec(colS, lit(" "), lit("_")),
		"replaceRegexpAll":  scalarSpec(colS, lit("[ ]"), lit("_")),
		"replaceRegexpOne":  scalarSpec(colS, lit("[ ]"), lit("_")),
		"translate":         scalarSpec(colS, lit("eo"), lit("EO")),
		"translateUTF8":     scalarSpec(colS, lit("eo"), lit("EO")),

		// ===== String Search (66) =====
		"countMatches":                              scalarSpec(colS, lit("[a-z]+")),
		"countMatchesCaseInsensitive":               scalarSpec(colS, lit("[A-Z]+")),
		"countSubstrings":                           scalarSpec(colS, lit("l")),
		"countSubstringsCaseInsensitive":            scalarSpec(colS, lit("L")),
		"countSubstringsCaseInsensitiveUTF8":        scalarSpec(colS, lit("L")),
		"extract":                                   scalarSpec(colS, lit("([a-z]+)")),
		"extractAll":                                scalarSpec(colS, lit("([a-z]+)")),
		"extractAllGroupsHorizontal":                scalarSpec(colS, lit("([a-z]+)")),
		"extractGroups":                             scalarSpec(colS, lit("([a-z]+)")),
		"hasAllTokens":                              scalarSpec(colS, rawExpr("['hello']")),
		"hasAnyTokens":                              scalarSpec(colS, rawExpr("['hello', 'world']")),
		"hasPhrase":                                 scalarSpec(colS, lit("hello world")),
		"hasSubsequence":                            scalarSpec(colS, lit("hlo")),
		"hasSubsequenceCaseInsensitive":             scalarSpec(colS, lit("HLO")),
		"hasSubsequenceCaseInsensitiveUTF8":         scalarSpec(colS, lit("HLO")),
		"hasSubsequenceUTF8":                        scalarSpec(colS, lit("hlo")),
		"hasToken":                                  scalarSpec(colS, lit("hello")),
		"hasTokenCaseInsensitive":                   scalarSpec(colS, lit("HELLO")),
		"hasTokenCaseInsensitiveOrNull":             scalarSpec(colS, lit("HELLO")),
		"hasTokenOrNull":                            scalarSpec(colS, lit("hello")),
		"highlight":                                 scalarSpec(colS, rawExpr("['hello']")),
		"ilike":                                     scalarSpec(colS, lit("%HELLO%")),
		"like":                                      scalarSpec(colS, lit("%hello%")),
		"locate":                                    scalarSpec(colS, lit("o")),
		"match":                                     scalarSpec(colS, lit("[a-z]+")),
		"matchCaseInsensitive":                      scalarSpec(colS, lit("[A-Z]+")),
		"multiFuzzyMatchAllIndices":                 scalarSpec(colS, lit(1), rawExpr("['hello', 'world']")),
		"multiFuzzyMatchAny":                        scalarSpec(colS, lit(1), rawExpr("['hello', 'world']")),
		"multiFuzzyMatchAnyIndex":                   scalarSpec(colS, lit(1), rawExpr("['hello', 'world']")),
		"multiMatchAllIndices":                      scalarSpec(colS, rawExpr("['hello', 'world']")),
		"multiMatchAny":                             scalarSpec(colS, rawExpr("['hello', 'world']")),
		"multiMatchAnyIndex":                        scalarSpec(colS, rawExpr("['hello', 'world']")),
		"multiSearchAllPositions":                   scalarSpec(colS, rawExpr("['hello', 'world']")),
		"multiSearchAllPositionsCaseInsensitive":    scalarSpec(colS, rawExpr("['HELLO', 'WORLD']")),
		"multiSearchAllPositionsCaseInsensitiveUTF8": scalarSpec(colS, rawExpr("['HELLO', 'WORLD']")),
		"multiSearchAllPositionsUTF8":               scalarSpec(colS, rawExpr("['hello', 'world']")),
		"multiSearchAny":                            scalarSpec(colS, rawExpr("['hello', 'world']")),
		"multiSearchAnyCaseInsensitive":             scalarSpec(colS, rawExpr("['HELLO', 'WORLD']")),
		"multiSearchAnyCaseInsensitiveUTF8":         scalarSpec(colS, rawExpr("['HELLO', 'WORLD']")),
		"multiSearchAnyUTF8":                        scalarSpec(colS, rawExpr("['hello', 'world']")),
		"multiSearchFirstIndex":                     scalarSpec(colS, rawExpr("['hello', 'world']")),
		"multiSearchFirstIndexCaseInsensitive":      scalarSpec(colS, rawExpr("['HELLO', 'WORLD']")),
		"multiSearchFirstIndexCaseInsensitiveUTF8":  scalarSpec(colS, rawExpr("['HELLO', 'WORLD']")),
		"multiSearchFirstIndexUTF8":                 scalarSpec(colS, rawExpr("['hello', 'world']")),
		"multiSearchFirstPosition":                  scalarSpec(colS, rawExpr("['hello', 'world']")),
		"multiSearchFirstPositionCaseInsensitive":   scalarSpec(colS, rawExpr("['HELLO', 'WORLD']")),
		"multiSearchFirstPositionCaseInsensitiveUTF8": scalarSpec(colS, rawExpr("['HELLO', 'WORLD']")),
		"multiSearchFirstPositionUTF8":              scalarSpec(colS, rawExpr("['hello', 'world']")),
		"ngramDistance":                             scalarSpec(colS, s1),
		"ngramDistanceCaseInsensitive":              scalarSpec(colS, s1),
		"ngramDistanceCaseInsensitiveUTF8":          scalarSpec(colS, s1),
		"ngramDistanceUTF8":                         scalarSpec(colS, s1),
		"ngramSearch":                               scalarSpec(colS, s1),
		"ngramSearchCaseInsensitive":                scalarSpec(colS, s1),
		"ngramSearchCaseInsensitiveUTF8":            scalarSpec(colS, s1),
		"ngramSearchUTF8":                           scalarSpec(colS, s1),
		"notILike":                                  scalarSpec(colS, lit("%zzz%")),
		"notLike":                                   scalarSpec(colS, lit("%zzz%")),
		"notMatch":                                  scalarSpec(colS, lit("[0-9]+")),
		"notMatchCaseInsensitive":                   scalarSpec(colS, lit("[0-9]+")),
		"notSimilarTo":                              scalarSpec(colS, lit("%zzz%")),
		"position":                                  scalarSpec(colS, lit("o")),
		"positionCaseInsensitive":                   scalarSpec(colS, lit("O")),
		"positionCaseInsensitiveUTF8":               scalarSpec(colS, lit("O")),
		"positionUTF8":                              scalarSpec(colS, lit("o")),
		"similarTo":                                 scalarSpec(colS, lit("%hello%")),

		// ===== String Splitting (13) =====
		"alphaTokens":              scalarSpec(colS),
		"arrayStringConcat":        scalarSpec(colSArr, lit(",")),
		"extractAllGroupsVertical": scalarSpec(colS, lit("([a-z]+)")),
		"naiveBayesNgrams":         scalarSpec(lit("hello world"), lit(2), lit("token")),
		"ngrams":                   scalarSpec(colS, lit(3)),
		"reverseBySeparator":       scalarSpec(colS, lit(" ")),
		"splitByChar":              scalarSpec(lit(" "), colS),
		"splitByNonAlpha":          scalarSpec(colS),
		"splitByRegexp":            scalarSpec(lit("\\s+"), colS),
		"splitByString":            scalarSpec(lit(" "), colS),
		"splitByWhitespace":        scalarSpec(colS),
		"tokens":                   scalarSpec(colS),
		"tokensForLikePattern":     scalarSpec(lit("%hello%")),

		// ===== URL (41) =====
		"URLHierarchy":                                 scalarSpec(urlExpr),
		"URLPathHierarchy":                             scalarSpec(urlExpr),
		"cutFragment":                                  scalarSpec(urlExpr),
		"cutQueryString":                               scalarSpec(urlExpr),
		"cutQueryStringAndFragment":                    scalarSpec(urlExpr),
		"cutToFirstSignificantSubdomain":               scalarSpec(urlExpr),
		"cutToFirstSignificantSubdomainCustom":         scalarSpec(urlExpr, lit("custom_tld")),
		"cutToFirstSignificantSubdomainCustomRFC":      scalarSpec(urlExpr, lit("custom_tld")),
		"cutToFirstSignificantSubdomainCustomWithWWW":  scalarSpec(urlExpr, lit("custom_tld")),
		"cutToFirstSignificantSubdomainCustomWithWWWRFC": scalarSpec(urlExpr, lit("custom_tld")),
		"cutToFirstSignificantSubdomainRFC":            scalarSpec(urlExpr),
		"cutToFirstSignificantSubdomainWithWWW":        scalarSpec(urlExpr),
		"cutToFirstSignificantSubdomainWithWWWRFC":     scalarSpec(urlExpr),
		"cutURLParameter":                              scalarSpec(urlExpr, lit("x")),
		"cutWWW":                                       scalarSpec(urlExpr),
		"decodeURLComponent":                           scalarSpec(lit("a%20b")),
		"decodeURLFormComponent":                       scalarSpec(lit("a+b")),
		"domain":                                       scalarSpec(urlExpr),
		"domainRFC":                                    scalarSpec(urlExpr),
		"domainWithoutWWW":                             scalarSpec(urlExpr),
		"domainWithoutWWWRFC":                          scalarSpec(urlExpr),
		"encodeURLComponent":                           scalarSpec(lit("a b")),
		"encodeURLFormComponent":                       scalarSpec(lit("a b")),
		"extractURLParameter":                          scalarSpec(urlExpr, lit("x")),
		"extractURLParameterNames":                     scalarSpec(urlExpr),
		"extractURLParameters":                         scalarSpec(urlExpr),
		"firstSignificantSubdomain":                    scalarSpec(urlExpr),
		"firstSignificantSubdomainCustom":              scalarSpec(urlExpr, lit("custom_tld")),
		"firstSignificantSubdomainCustomRFC":           scalarSpec(urlExpr, lit("custom_tld")),
		"firstSignificantSubdomainRFC":                 scalarSpec(urlExpr),
		"fragment":                                     scalarSpec(urlExpr),
		"netloc":                                       scalarSpec(urlExpr),
		"path":                                         scalarSpec(urlExpr),
		"pathFull":                                     scalarSpec(urlExpr),
		"port":                                         scalarSpec(urlExpr),
		"portRFC":                                      scalarSpec(urlExpr),
		"protocol":                                     scalarSpec(urlExpr),
		"queryString":                                  scalarSpec(urlExpr),
		"queryStringAndFragment":                       scalarSpec(urlExpr),
		"topLevelDomain":                               scalarSpec(urlExpr),
		"topLevelDomainRFC":                            scalarSpec(urlExpr),
	}
	for k, v := range specs {
		m[k] = v
	}
}

func fillArrayMapTupleJSONSpecs(
	m map[string]fnExecSpec,
	colID, colI64, colF64, colS, colArr, colSArr, colM, colTup, colJS, colDyn, colVar ckom.Expr[any],
	jsonStr ckom.Expr[string],
	lambdaUnary, lambdaBinary, lambdaPred, lambdaMapKV, lambdaMapBool, lambdaFold ckom.Expr[any],
) {
	specs := map[string]fnExecSpec{
		// ===== Arrays (123) =====
		"array":                             scalarSpec(lit(1), lit(2), lit(3)),
		"arrayAUCPR":                        scalarSpec(colArr, colArr),
		"arrayAll":                          scalarSpec(lambdaPred, colArr),
		"arrayAutocorrelation":              scalarSpec(colArr, lit(1)),
		"arrayAvg":                          scalarSpec(colArr),
		"arrayBottomK":                      scalarSpec(lit(2), colArr),
		"arrayCombinations":                 scalarSpec(colArr, lit(2)),
		"arrayCompact":                      scalarSpec(colArr),
		"arrayConcat":                       scalarSpec(colArr, colArr),
		"arrayCount":                        scalarSpec(lambdaPred, colArr),
		"arrayCumSum":                       scalarSpec(colArr),
		"arrayCumSumNonNegative":            scalarSpec(colArr),
		"arrayDifference":                   scalarSpec(colArr),
		"arrayDistinct":                     scalarSpec(colArr),
		"arrayDotProduct":                   scalarSpec(colArr, colArr),
		"arrayElement":                      scalarSpec(colArr, lit(1)),
		"arrayElementOrNull":                scalarSpec(colArr, lit(1)),
		"arrayEnumerate":                    scalarSpec(colArr),
		"arrayEnumerateDense":               scalarSpec(colArr),
		"arrayEnumerateDenseRanked":         scalarSpec(lit(1), colArr, lit(1)),
		"arrayEnumerateUniq":                scalarSpec(colArr),
		"arrayEnumerateUniqRanked":          scalarSpec(lit(1), colArr, lit(1)),
		"arrayExcept":                       scalarSpec(colArr, rawExpr("[toInt64(2)]")),
		"arrayExists":                       scalarSpec(lambdaPred, colArr),
		"arrayFill":                         scalarSpec(lambdaPred, colArr),
		"arrayFilter":                       scalarSpec(lambdaPred, colArr),
		"arrayFirst":                        scalarSpec(lambdaPred, colArr),
		"arrayFirstIndex":                   scalarSpec(lambdaPred, colArr),
		"arrayFirstOrNull":                  scalarSpec(lambdaPred, colArr),
		"arrayFlatten":                      scalarSpec(rawExpr("[[1, 2], [3]]")),
		"arrayFlattenedLength":              scalarSpec(rawExpr("[[1, 2], [3]]")),
		"arrayFold":                         scalarSpec(lambdaFold, colArr, rawExpr("toInt64(0)")),
		"arrayIntersect":                    scalarSpec(colArr, colArr),
		"arrayJaccardIndex":                 scalarSpec(colArr, colArr),
		"arrayJoin":                         scalarSpec(rawExpr("[1]")),
		"arrayLast":                         scalarSpec(lambdaPred, colArr),
		"arrayLastIndex":                    scalarSpec(lambdaPred, colArr),
		"arrayLastOrNull":                   scalarSpec(lambdaPred, colArr),
		"arrayLevenshteinDistance":          scalarSpec(colArr, colArr),
		"arrayLevenshteinDistanceWeighted":  scalarSpec(colArr, colArr, rawExpr("[1.0, 1.0, 1.0]"), rawExpr("[1.0, 1.0, 1.0]")),
		"arrayMap":                          scalarSpec(lambdaUnary, colArr),
		"arrayMax":                          scalarSpec(colArr),
		"arrayMaxIndex":                     scalarSpec(colArr),
		"arrayMin":                          scalarSpec(colArr),
		"arrayMinIndex":                     scalarSpec(colArr),
		"arrayNormalizedGini":               scalarSpec(colArr, colArr),
		"arrayPackBitGroupsToFixedString":   scalarSpec(rawExpr("x -> x"), lit(1), lit(2), rawExpr("[0, 1, 2, 3]")),
		"arrayPackBitGroupsToString":        scalarSpec(rawExpr("x -> x"), lit(2), rawExpr("[0, 1, 2, 3]")),
		"arrayPackBitGroupsToUInt64":        scalarSpec(rawExpr("x -> x"), lit(2), rawExpr("[0, 1, 2, 3]")),
		"arrayPackBitsToFixedString":        scalarSpec(rawExpr("x -> x > 0"), lit(1), rawExpr("[1, 0, 1, 0, 1, 0, 1, 0]")),
		"arrayPackBitsToString":             scalarSpec(rawExpr("x -> x > 0"), rawExpr("[1, 0, 1, 0, 1, 0, 1, 0]")),
		"arrayPackBitsToUInt64":             scalarSpec(rawExpr("x -> x > 0"), rawExpr("[1, 0, 1, 0]")),
		"arrayPartialPermutations":          scalarSpec(colArr, lit(2)),
		"arrayPartialReverseSort":           scalarSpec(lit(2), colArr),
		"arrayPartialShuffle":               scalarSpec(colArr, lit(2)),
		"arrayPartialSort":                  scalarSpec(lit(2), colArr),
		"arrayPermutations":                 scalarSpec(rawExpr("[1, 2]")),
		"arrayPopBack":                      scalarSpec(colArr),
		"arrayPopFront":                     scalarSpec(colArr),
		"arrayProduct":                      scalarSpec(colArr),
		"arrayPushBack":                     scalarSpec(colArr, lit(int64(9))),
		"arrayPushFront":                    scalarSpec(colArr, lit(int64(0))),
		"arrayROCAUC":                       scalarSpec(colArr, colArr),
		"arrayRandomSample":                 scalarSpec(colArr, lit(2)),
		"arrayReduce":                       scalarSpec(lit("sum"), colArr),
		"arrayReduceInRanges":               scalarSpec(lit("sum"), rawExpr("[(1, 2)]"), colArr),
		"arrayRemove":                       scalarSpec(colArr, lit(int64(2))),
		"arrayRemoveAt":                     scalarSpec(colArr, lit(1)),
		"arrayResize":                       scalarSpec(colArr, lit(5)),
		"arrayReverse":                      scalarSpec(colArr),
		"arrayReverseFill":                  scalarSpec(lambdaPred, colArr),
		"arrayReverseSort":                  scalarSpec(colArr),
		"arrayReverseSplit":                 scalarSpec(lambdaPred, colArr),
		"arrayRotateLeft":                   scalarSpec(colArr, lit(1)),
		"arrayRotateRight":                  scalarSpec(colArr, lit(1)),
		"arrayShiftLeft":                    scalarSpec(colArr, lit(1)),
		"arrayShiftRight":                   scalarSpec(colArr, lit(1)),
		"arrayShingles":                     scalarSpec(colArr, lit(2)),
		"arrayShuffle":                      scalarSpec(colArr),
		"arraySimilarity":                   scalarSpec(colArr, colArr, rawExpr("[1.0, 1.0, 1.0]"), rawExpr("[1.0, 1.0, 1.0]")),
		"arraySlice":                        scalarSpec(colArr, lit(1), lit(2)),
		"arraySort":                         scalarSpec(colArr),
		"arraySplit":                        scalarSpec(lambdaPred, colArr),
		"arraySum":                          scalarSpec(colArr),
		"arraySymmetricDifference":          scalarSpec(colArr, rawExpr("[2, 9]")),
		"arrayTopK":                         scalarSpec(lit(2), colArr),
		"arrayTranspose":                    scalarSpec(rawExpr("[[1, 2], [3, 4]]")),
		"arrayTreePreorder":                 scalarSpec(rawExpr("[0, 1, 1]"), colArr),
		"arrayUnion":                        scalarSpec(colArr, rawExpr("[9]")),
		"arrayUniq":                         scalarSpec(colArr),
		"arrayWithConstant":                 scalarSpec(lit(3), lit(1)),
		"arrayZip":                          scalarSpec(colArr, colArr),
		"arrayZipUnaligned":                 scalarSpec(colArr, rawExpr("[1]")),
		"array_position":                    scalarSpec(colArr, lit(int64(2))),
		"countEqual":                        scalarSpec(colArr, lit(int64(2))),
		"empty":                             scalarSpec(colArr),
		"emptyArrayDate":                    scalarSpec(),
		"emptyArrayDateTime":                scalarSpec(),
		"emptyArrayFloat32":                 scalarSpec(),
		"emptyArrayFloat64":                 scalarSpec(),
		"emptyArrayInt16":                   scalarSpec(),
		"emptyArrayInt32":                   scalarSpec(),
		"emptyArrayInt64":                   scalarSpec(),
		"emptyArrayInt8":                    scalarSpec(),
		"emptyArrayString":                  scalarSpec(),
		"emptyArrayToSingle":                scalarSpec(colArr),
		"emptyArrayUInt16":                  scalarSpec(),
		"emptyArrayUInt32":                  scalarSpec(),
		"emptyArrayUInt64":                  scalarSpec(),
		"emptyArrayUInt8":                   scalarSpec(),
		"has":                               scalarSpec(colArr, lit(int64(2))),
		"hasAll":                            scalarSpec(colArr, rawExpr("[2]")),
		"hasAny":                            scalarSpec(colArr, rawExpr("[2, 9]")),
		"hasSubstr":                         scalarSpec(colArr, rawExpr("[1, 2]")),
		"indexOf":                           scalarSpec(colArr, lit(int64(2))),
		"indexOfAssumeSorted":               scalarSpec(colArr, lit(int64(2))),
		"length":                            scalarSpec(colArr),
		"notEmpty":                          scalarSpec(colArr),
		"notHas":                            scalarSpec(colArr, lit(int64(99))),
		"randomHadamardTransform":           scalarSpec(rawExpr("[1.0, 2.0, 3.0, 4.0]")),
		"range":                             scalarSpec(lit(5)),
		"replicate":                         scalarSpec(lit(1), colArr),
		"reverse":                           scalarSpec(colArr),

		// ===== Map (28) =====
		"extractKeyValuePairs":             scalarSpec(lit("a:1,b:2")),
		"extractKeyValuePairsWithEscaping": scalarSpec(lit("a:1,b:2")),
		"map":                              scalarSpec(lit("a"), lit(int64(1))),
		"mapAdd":                           scalarSpec(colM, colM),
		"mapAll":                           scalarSpec(lambdaMapBool, colM),
		"mapApply":                         scalarSpec(rawExpr("(k, v) -> (k, v + 1)"), colM),
		"mapConcat":                        scalarSpec(colM, rawExpr("map('z', toInt64(9))")),
		"mapContainsKey":                   scalarSpec(colM, lit("a")),
		"mapContainsKeyLike":               scalarSpec(colM, lit("%a%")),
		"mapContainsKeyValue":              scalarSpec(colM, lit("a"), lit(int64(1))),
		"mapContainsValue":                 scalarSpec(colM, lit(int64(1))),
		"mapContainsValueLike":             scalarSpec(rawExpr("map('a', 'x')"), lit("%x%")),
		"mapEntries":                       scalarSpec(colM),
		"mapExists":                        scalarSpec(lambdaMapBool, colM),
		"mapExtractKeyLike":                scalarSpec(colM, lit("%a%")),
		"mapExtractValueLike":              scalarSpec(rawExpr("map('a', 'x')"), lit("%x%")),
		"mapFilter":                        scalarSpec(lambdaMapBool, colM),
		"mapFromArrays":                    scalarSpec(colSArr, rawExpr("[1, 2]")),
		"mapKeys":                          scalarSpec(colM),
		"mapPartialReverseSort":            scalarSpec(lit(1), colM),
		"mapPartialSort":                   scalarSpec(lit(1), colM),
		"mapPopulateSeries":                scalarSpec(rawExpr("map(1, 10, 3, 30)")),
		"mapRemove":                        scalarSpec(colM, lit("a")),
		"mapReverseSort":                   scalarSpec(colM),
		"mapSort":                          scalarSpec(colM),
		"mapSubtract":                      scalarSpec(colM, colM),
		"mapUpdate":                        scalarSpec(colM, rawExpr("map('a', toInt64(9))")),
		"mapValues":                        scalarSpec(colM),

		// ===== Tuple (22) =====
		"dotProduct":                    scalarSpec(rawExpr("(1.0, 2.0)"), rawExpr("(3.0, 4.0)")),
		"flattenTuple":                  scalarSpec(rawExpr("CAST((1, CAST((2, 3), 'Tuple(a Int64, b Int64)')), 'Tuple(x Int64, y Tuple(a Int64, b Int64))')")),
		"tuple":                         scalarSpec(colS, colI64),
		"tupleConcat":                   scalarSpec(colTup, rawExpr("tuple(2)")),
		"tupleDivide":                   scalarSpec(rawExpr("(4.0, 6.0)"), rawExpr("(2.0, 3.0)")),
		"tupleDivideByNumber":           scalarSpec(rawExpr("(4.0, 6.0)"), lit(2.0)),
		"tupleElement":                  scalarSpec(colTup, lit(1)),
		"tupleHammingDistance":          scalarSpec(rawExpr("(1, 2)"), rawExpr("(1, 3)")),
		"tupleIntDiv":                   scalarSpec(rawExpr("(4, 6)"), rawExpr("(2, 3)")),
		"tupleIntDivByNumber":           scalarSpec(rawExpr("(4, 6)"), lit(2)),
		"tupleIntDivOrZero":             scalarSpec(rawExpr("(4, 6)"), rawExpr("(2, 0)")),
		"tupleIntDivOrZeroByNumber":     scalarSpec(rawExpr("(4, 6)"), lit(0)),
		"tupleMinus":                    scalarSpec(rawExpr("(4, 6)"), rawExpr("(1, 2)")),
		"tupleModulo":                   scalarSpec(rawExpr("(5, 7)"), rawExpr("(2, 3)")),
		"tupleModuloByNumber":           scalarSpec(rawExpr("(5, 7)"), lit(2)),
		"tupleMultiply":                 scalarSpec(rawExpr("(2, 3)"), rawExpr("(4, 5)")),
		"tupleMultiplyByNumber":         scalarSpec(rawExpr("(2, 3)"), lit(2)),
		"tupleNames":                    scalarSpec(rawExpr("CAST((1, 2), 'Tuple(x Int64, y Int64)')")),
		"tupleNegate":                   scalarSpec(rawExpr("(1, 2)")),
		"tuplePlus":                     scalarSpec(rawExpr("(1, 2)"), rawExpr("(3, 4)")),
		"tuplePositiveModuloByNumber":   scalarSpec(rawExpr("(5, -1)"), lit(3)),
		"tupleToNameValuePairs":         scalarSpec(rawExpr("CAST((1, 2), 'Tuple(x Int64, y Int64)')")),

		// ===== JSON (54) =====
		"JSONAllPaths":                              scalarSpec(colJS),
		"JSONAllPathsWithTypes":                     scalarSpec(colJS),
		"JSONAllValues":                             scalarSpec(colJS),
		"JSONArrayLength":                           scalarSpec(lit("[1, 2]")),
		"JSONDynamicPaths":                          scalarSpec(colJS),
		"JSONDynamicPathsWithTypes":                 scalarSpec(colJS),
		"JSONExtract":                               scalarSpec(jsonStr, lit("a"), lit("Int64")),
		"JSONExtractArrayRaw":                       scalarSpec(jsonStr, lit("arr")),
		"JSONExtractArrayRawCaseInsensitive":        scalarSpec(jsonStr, lit("ARR")),
		"JSONExtractBool":                           scalarSpec(lit(`{"ok":true}`), lit("ok")),
		"JSONExtractBoolCaseInsensitive":            scalarSpec(lit(`{"ok":true}`), lit("OK")),
		"JSONExtractCaseInsensitive":                scalarSpec(jsonStr, lit("A"), lit("Int64")),
		"JSONExtractFloat":                          scalarSpec(jsonStr, lit("a")),
		"JSONExtractFloatCaseInsensitive":           scalarSpec(jsonStr, lit("A")),
		"JSONExtractInt":                            scalarSpec(jsonStr, lit("a")),
		"JSONExtractIntCaseInsensitive":             scalarSpec(jsonStr, lit("A")),
		"JSONExtractKeys":                           scalarSpec(jsonStr),
		"JSONExtractKeysAndValues":                  scalarSpec(jsonStr, lit("String")),
		"JSONExtractKeysAndValuesCaseInsensitive":   scalarSpec(jsonStr, lit("String")),
		"JSONExtractKeysAndValuesRaw":               scalarSpec(jsonStr),
		"JSONExtractKeysAndValuesRawCaseInsensitive": scalarSpec(jsonStr),
		"JSONExtractKeysCaseInsensitive":            scalarSpec(jsonStr),
		"JSONExtractLeafPathsAndValues":             scalarSpec(jsonStr),
		"JSONExtractLeafValues":                     scalarSpec(jsonStr),
		"JSONExtractRaw":                            scalarSpec(jsonStr, lit("obj")),
		"JSONExtractRawCaseInsensitive":             scalarSpec(jsonStr, lit("OBJ")),
		"JSONExtractString":                         scalarSpec(jsonStr, lit("b")),
		"JSONExtractStringCaseInsensitive":          scalarSpec(jsonStr, lit("B")),
		"JSONExtractUInt":                           scalarSpec(jsonStr, lit("a")),
		"JSONExtractUIntCaseInsensitive":            scalarSpec(jsonStr, lit("A")),
		"JSONHas":                                   scalarSpec(jsonStr, lit("a")),
		"JSONKey":                                   scalarSpec(jsonStr, lit(1)),
		"JSONLength":                                scalarSpec(jsonStr),
		"JSONMergePatch":                            scalarSpec(jsonStr, lit(`{"c": 3}`)),
		"JSONRemove":                                scalarSpec(jsonStr, lit("$.b")),
		"JSONSharedDataPaths":                       scalarSpec(colJS),
		"JSONSharedDataPathsWithTypes":              scalarSpec(colJS),
		"JSONType":                                  scalarSpec(jsonStr, lit("a")),
		"JSON_EXISTS":                               scalarSpec(jsonStr, lit("$.a")),
		"JSON_QUERY":                                scalarSpec(jsonStr, lit("$.obj")),
		"JSON_VALUE":                                scalarSpec(jsonStr, lit("$.a")),
		"dynamicElement":                            scalarSpec(colDyn, lit("Int64")),
		"dynamicType":                               scalarSpec(colDyn),
		"isDynamicElementInSharedData":              scalarSpec(colDyn),
		"isValidJSON":                               scalarSpec(jsonStr),
		"prettyPrintJSON":                           scalarSpec(jsonStr),
		"simpleJSONExtractBool":                     scalarSpec(lit(`{"ok":true}`), lit("ok")),
		"simpleJSONExtractFloat":                    scalarSpec(jsonStr, lit("a")),
		"simpleJSONExtractInt":                      scalarSpec(jsonStr, lit("a")),
		"simpleJSONExtractRaw":                      scalarSpec(jsonStr, lit("obj")),
		"simpleJSONExtractString":                   scalarSpec(jsonStr, lit("b")),
		"simpleJSONExtractUInt":                     scalarSpec(jsonStr, lit("a")),
		"simpleJSONHas":                             scalarSpec(jsonStr, lit("a")),
		"toJSONString":                              scalarSpec(colTup),
	}
	for k, v := range specs {
		m[k] = v
	}
	_ = lambdaBinary
	_ = lambdaMapKV
	_ = colID
	_ = colI64
	_ = colF64
	_ = colS
	_ = colVar
}

func fillHashGeoOtherSpecs(
	m map[string]fnExecSpec,
	tblName, mtName, joinName string,
	colID, colU8, colI64, colF64, colS, colFS, colDT, colDT64, colD, colArr, colLC, colJS, colDyn, colVar, colPt, colPoly ckom.Expr[any],
	s1, s2 ckom.Expr[string],
	ringExpr, lineExpr, mLineExpr, mPolyExpr, mPointExpr, wkbPt, wkbLine, wkbPoly, wkbMLine, wkbMPt, wkbMPoly, h3Idx1, h3Idx2, h3Edge, s2Idx1, s2Idx2, aggStateInt, aggStateTheta1 ckom.Expr[any],
) {
	key16 := lit("0123456789abcdef")
	specs := map[string]fnExecSpec{
		// ===== Hash (68) =====
		"BLAKE3":                             scalarSpec(colS),
		"MD4":                                scalarSpec(colS),
		"MD5":                                scalarSpec(colS),
		"RIPEMD160":                          scalarSpec(colS),
		"SHA1":                               scalarSpec(colS),
		"SHA224":                             scalarSpec(colS),
		"SHA256":                             scalarSpec(colS),
		"SHA384":                             scalarSpec(colS),
		"SHA512":                             scalarSpec(colS),
		"SHA512_256":                         scalarSpec(colS),
		"URLHash":                            scalarSpec(lit("https://example.com")),
		"cityHash64":                         scalarSpec(colS),
		"farmFingerprint64":                  scalarSpec(colS),
		"farmHash64":                         scalarSpec(colS),
		"gccMurmurHash":                      scalarSpec(colS),
		"halfMD5":                            scalarSpec(colS),
		"hiveHash":                           scalarSpec(colS),
		"icebergHash":                        scalarSpec(colI64),
		"intHash32":                          scalarSpec(colID),
		"intHash64":                          scalarSpec(colID),
		"javaHash":                           scalarSpec(colS),
		"javaHashUTF16LE":                    scalarSpec(colFS),
		"jumpConsistentHash":                 scalarSpec(colID, lit(16)),
		"kafkaMurmurHash":                    scalarSpec(colS),
		"keccak256":                          scalarSpec(colS),
		"kostikConsistentHash":               scalarSpec(colID, lit(16)),
		"metroHash64":                        scalarSpec(colS),
		"murmurHash2_32":                     scalarSpec(colS),
		"murmurHash2_64":                     scalarSpec(colS),
		"murmurHash3_128":                    scalarSpec(colS),
		"murmurHash3_32":                     scalarSpec(colS),
		"murmurHash3_64":                     scalarSpec(colS),
		"ngramMinHash":                       scalarSpec(colS),
		"ngramMinHashArg":                    scalarSpec(colS),
		"ngramMinHashArgCaseInsensitive":     scalarSpec(colS),
		"ngramMinHashArgCaseInsensitiveUTF8": scalarSpec(colS),
		"ngramMinHashArgUTF8":                scalarSpec(colS),
		"ngramMinHashCaseInsensitive":        scalarSpec(colS),
		"ngramMinHashCaseInsensitiveUTF8":    scalarSpec(colS),
		"ngramMinHashUTF8":                   scalarSpec(colS),
		"ngramSimHash":                       scalarSpec(colS),
		"ngramSimHashCaseInsensitive":        scalarSpec(colS),
		"ngramSimHashCaseInsensitiveUTF8":    scalarSpec(colS),
		"ngramSimHashUTF8":                   scalarSpec(colS),
		"sipHash128":                         scalarSpec(colS),
		"sipHash128Keyed":                    scalarSpec(rawExpr("(toUInt64(1), toUInt64(2))"), colS),
		"sipHash128Reference":                scalarSpec(colS),
		"sipHash128ReferenceKeyed":           scalarSpec(rawExpr("(toUInt64(1), toUInt64(2))"), colS),
		"sipHash64":                          scalarSpec(colS),
		"sipHash64Keyed":                     scalarSpec(rawExpr("(toUInt64(1), toUInt64(2))"), colS),
		"wordShingleMinHash":                 scalarSpec(colS),
		"wordShingleMinHashArg":              scalarSpec(colS),
		"wordShingleMinHashArgCaseInsensitive": scalarSpec(colS),
		"wordShingleMinHashArgCaseInsensitiveUTF8": scalarSpec(colS),
		"wordShingleMinHashArgUTF8":          scalarSpec(colS),
		"wordShingleMinHashCaseInsensitive":  scalarSpec(colS),
		"wordShingleMinHashCaseInsensitiveUTF8": scalarSpec(colS),
		"wordShingleMinHashUTF8":             scalarSpec(colS),
		"wordShingleSimHash":                 scalarSpec(colS),
		"wordShingleSimHashCaseInsensitive":  scalarSpec(colS),
		"wordShingleSimHashCaseInsensitiveUTF8": scalarSpec(colS),
		"wordShingleSimHashUTF8":             scalarSpec(colS),
		"wyHash64":                           scalarSpec(colS),
		"xxHash32":                           scalarSpec(colS),
		"xxHash64":                           scalarSpec(colS),
		"xxHash64Spark":                      scalarSpec(colS),
		"xxh3":                               scalarSpec(colS),
		"xxh3_128":                           scalarSpec(colS),

		// ===== Geo (87) =====
		"MGRSToGeo":                  scalarSpec(lit("31NAA6602100000")),
		"MVTBoundingBox":             scalarSpec(lit(int32(0)), lit(int32(0)), lit(int32(0))),
		"MVTBoundingBoxMercator":     scalarSpec(lit(int32(0)), lit(int32(0)), lit(int32(0))),
		"UTMToGeo":                   scalarSpec(lit(500000.0), lit(0.0), lit(31), lit(1)),
		"areaCartesian":              scalarSpec(colPoly),
		"areaSpherical":              scalarSpec(colPoly),
		"exteriorRing":               scalarSpec(colPoly),
		"geoDistance":                scalarSpec(lit(0.0), lit(0.0), lit(1.0), lit(1.0)),
		"geoToH3":                    scalarSpec(lit(0.0), lit(0.0), lit(5)),
		"geoToMGRS":                  scalarSpec(lit(0.0), lit(0.0), lit(5)),
		"geoToS2":                    scalarSpec(lit(0.0), lit(0.0)),
		"geoToUTM":                   scalarSpec(lit(0.0), lit(0.0)),
		"geohashDecode":              scalarSpec(lit("s0000")),
		"geohashEncode":              scalarSpec(lit(0.0), lit(0.0), lit(5)),
		"geohashesInBox":             scalarSpec(lit(0.0), lit(0.0), lit(0.1), lit(0.1), lit(3)),
		"geometryIntersectCartesian": scalarSpec(colPoly, colPoly),
		"geometryIntersectSpherical": scalarSpec(colPoly, colPoly),
		"greatCircleAngle":           scalarSpec(lit(0.0), lit(0.0), lit(1.0), lit(1.0)),
		"greatCircleDistance":        scalarSpec(lit(0.0), lit(0.0), lit(1.0), lit(1.0)),
		"h3CellAreaM2":               scalarSpec(h3Idx1),
		"h3CellAreaRads2":            scalarSpec(h3Idx1),
		"h3Distance":                 scalarSpec(h3Idx1, h3Idx2),
		"h3EdgeAngle":                scalarSpec(lit(5)),
		"h3EdgeLengthKm":             scalarSpec(lit(5)),
		"h3EdgeLengthM":              scalarSpec(lit(5)),
		"h3ExactEdgeLengthKm":        scalarSpec(h3Edge),
		"h3ExactEdgeLengthM":         scalarSpec(h3Edge),
		"h3ExactEdgeLengthRads":      scalarSpec(h3Edge),
		"h3GetBaseCell":              scalarSpec(h3Idx1),
		"h3GetDestinationIndexFromUnidirectionalEdge": scalarSpec(h3Edge),
		"h3GetFaces":                 scalarSpec(h3Idx1),
		"h3GetIndexesFromUnidirectionalEdge": scalarSpec(h3Edge),
		"h3GetOriginIndexFromUnidirectionalEdge": scalarSpec(h3Edge),
		"h3GetPentagonIndexes":       scalarSpec(lit(5)),
		"h3GetRes0Indexes":           scalarSpec(),
		"h3GetResolution":            scalarSpec(h3Idx1),
		"h3GetUnidirectionalEdge":    scalarSpec(h3Idx1, rawExpr("h3kRing(geoToH3(0.0, 0.0, 5), 1)[2]")),
		"h3GetUnidirectionalEdgeBoundary": scalarSpec(h3Edge),
		"h3GetUnidirectionalEdgesFromHexagon": scalarSpec(h3Idx1),
		"h3HexAreaKm2":               scalarSpec(lit(5)),
		"h3HexAreaM2":                scalarSpec(lit(5)),
		"h3HexRing":                  scalarSpec(h3Idx1, rawExpr("toUInt16(1)")),
		"h3IndexesAreNeighbors":      scalarSpec(h3Idx1, h3Idx2),
		"h3IsPentagon":               scalarSpec(h3Idx1),
		"h3IsResClassIII":            scalarSpec(h3Idx1),
		"h3IsValid":                  scalarSpec(h3Idx1),
		"h3Line":                     scalarSpec(h3Idx1, h3Idx2),
		"h3NumHexagons":              scalarSpec(lit(5)),
		"h3PointDistKm":              scalarSpec(lit(0.0), lit(0.0), lit(1.0), lit(1.0)),
		"h3PointDistM":               scalarSpec(lit(0.0), lit(0.0), lit(1.0), lit(1.0)),
		"h3PointDistRads":            scalarSpec(lit(0.0), lit(0.0), lit(1.0), lit(1.0)),
		"h3PolygonToCells":           scalarSpec(colPoly, lit(5)),
		"h3PolygonToCellsWithContainment": scalarSpec(colPoly, lit(5), lit(0)),
		"h3ToCenterChild":            scalarSpec(h3Idx1, lit(6)),
		"h3ToChildren":               scalarSpec(h3Idx1, lit(6)),
		"h3ToGeo":                    scalarSpec(h3Idx1),
		"h3ToGeoBoundary":            scalarSpec(h3Idx1),
		"h3ToParent":                 scalarSpec(h3Idx1, lit(4)),
		"h3ToString":                 scalarSpec(h3Idx1),
		"h3UnidirectionalEdgeIsValid": scalarSpec(h3Edge),
		"h3kRing":                    scalarSpec(h3Idx1, lit(1)),
		"interiorRingN":              scalarSpec(colPoly, lit(1)),
		"lengthCartesian":            scalarSpec(lineExpr),
		"lengthSpherical":            scalarSpec(lineExpr),
		"lengthSpheroid":             scalarSpec(lineExpr),
		"perimeterCartesian":         scalarSpec(colPoly),
		"perimeterSpherical":         scalarSpec(colPoly),
		"pointInEllipses":            scalarSpec(lit(0.0), lit(0.0), lit(0.0), lit(0.0), lit(1.0), lit(1.0)),
		"pointInPolygon":             scalarSpec(colPt, ringExpr),
		"pointN":                     scalarSpec(ringExpr, lit(1)),
		"polygonsIntersectCartesian": scalarSpec(colPoly, colPoly),
		"polygonsIntersectSpherical": scalarSpec(colPoly, colPoly),
		"readWKB":                    scalarSpec(wkbPt),
		"readWKT":                    scalarSpec(lit("POINT(1 2)")),
		"s2CapContains":              scalarSpec(s2Idx1, lit(10.0), s2Idx2),
		"s2CapUnion":                 scalarSpec(s2Idx1, lit(10.0), s2Idx2, lit(10.0)),
		"s2CellsIntersect":           scalarSpec(s2Idx1, s2Idx2),
		"s2GetNeighbors":             scalarSpec(s2Idx1),
		"s2RectAdd":                  scalarSpec(s2Idx1, s2Idx2, s2Idx1),
		"s2RectContains":             scalarSpec(s2Idx1, s2Idx2, s2Idx1),
		"s2RectIntersection":         scalarSpec(s2Idx1, s2Idx2, s2Idx1, s2Idx2),
		"s2RectUnion":                scalarSpec(s2Idx1, s2Idx2, s2Idx1, s2Idx2),
		"s2ToGeo":                    scalarSpec(s2Idx1),
		"stringToH3":                 scalarSpec(lit("85754e67fffffff")),
		"svg":                        scalarSpec(colPt),
		"wkb":                        scalarSpec(colPt),
		"wkt":                        scalarSpec(colPt),

		// ===== Geo Polygon (32) =====
		"MVTEncode":                           aggParamSpec([]any{"layer1"}, rawExpr("MVTEncodeGeom(pt, 0, 0, 0)")),
		"MVTEncodeGeom":                       scalarSpec(colPt, lit(0), lit(0), lit(0)),
		"polygonAreaCartesian":                scalarSpec(colPoly),
		"polygonAreaSpherical":                scalarSpec(colPoly),
		"polygonConvexHullCartesian":          scalarSpec(colPoly),
		"polygonMinimumRotatedRectangleCartesian": scalarSpec(colPoly),
		"polygonPerimeterCartesian":           scalarSpec(colPoly),
		"polygonPerimeterSpherical":           scalarSpec(colPoly),
		"polygonsDistanceCartesian":           scalarSpec(colPoly, colPoly),
		"polygonsDistanceSpherical":           scalarSpec(colPoly, colPoly),
		"polygonsEqualsCartesian":             scalarSpec(colPoly, colPoly),
		"polygonsIntersectionCartesian":       scalarSpec(colPoly, colPoly),
		"polygonsIntersectionSpherical":       scalarSpec(colPoly, colPoly),
		"polygonsSymDifferenceCartesian":      scalarSpec(colPoly, colPoly),
		"polygonsSymDifferenceSpherical":      scalarSpec(colPoly, colPoly),
		"polygonsUnionCartesian":              scalarSpec(colPoly, colPoly),
		"polygonsUnionSpherical":              scalarSpec(colPoly, colPoly),
		"polygonsWithinCartesian":             scalarSpec(colPoly, colPoly),
		"polygonsWithinSpherical":             scalarSpec(colPoly, colPoly),
		"readWKBLineString":                   scalarSpec(wkbLine),
		"readWKBMultiLineString":              scalarSpec(wkbMLine),
		"readWKBMultiPoint":                   scalarSpec(wkbMPt),
		"readWKBMultiPolygon":                 scalarSpec(wkbMPoly),
		"readWKBPoint":                        scalarSpec(wkbPt),
		"readWKBPolygon":                      scalarSpec(wkbPoly),
		"readWKTLineString":                   scalarSpec(lit("LINESTRING(0 0, 1 1)")),
		"readWKTMultiLineString":              scalarSpec(lit("MULTILINESTRING((0 0, 1 1))")),
		"readWKTMultiPoint":                   scalarSpec(lit("MULTIPOINT((0 0), (1 1))")),
		"readWKTMultiPolygon":                 scalarSpec(lit("MULTIPOLYGON(((0 0, 0 1, 1 1, 1 0, 0 0)))")),
		"readWKTPoint":                        scalarSpec(lit("POINT(1 2)")),
		"readWKTPolygon":                      scalarSpec(lit("POLYGON((0 0, 0 1, 1 1, 1 0, 0 0))")),
		"readWKTRing":                         scalarSpec(lit("POLYGON((0 0, 0 1, 1 1, 1 0, 0 0))")),

		// ===== Other (144, minus throwIf & fuzzQuery in allowlist) =====
		"FQDN":                                     scalarSpec(),
		"MACNumToString":                           scalarSpec(colID),
		"MACStringToNum":                           scalarSpec(lit("01:02:03:04:05:06")),
		"MACStringToOUI":                           scalarSpec(lit("01:02:03:04:05:06")),
		"authenticatedUser":                        scalarSpec(),
		"bar":                                      scalarSpec(colF64, lit(0.0), lit(1.0), lit(10)),
		"blockNumber":                              scalarSpec(),
		"blockSerializedSize":                      scalarSpec(colS),
		"blockSize":                                scalarSpec(),
		"buildId":                                  scalarSpec(),
		"byteSize":                                 scalarSpec(colS),
		"colorOKLABToSRGB":                         scalarSpec(rawExpr("(0.5, 0.0, 0.0)")),
		"colorOKLCHToSRGB":                         scalarSpec(rawExpr("(0.5, 0.1, 180.0)")),
		"colorSRGBToOKLAB":                         scalarSpec(rawExpr("(128, 128, 128)")),
		"colorSRGBToOKLCH":                         scalarSpec(rawExpr("(128, 128, 128)")),
		"connectionId":                             scalarSpec(),
		"countDigits":                              scalarSpec(colID),
		"currentDatabase":                          scalarSpec(),
		"currentHandler":                           scalarSpec(),
		"currentProfiles":                          scalarSpec(),
		"currentQueryID":                           scalarSpec(),
		"currentRequestURL":                        scalarSpec(),
		"currentRoles":                             scalarSpec(),
		"currentSchemas":                           scalarSpec(lit(true)),
		"currentUser":                              scalarSpec(),
		"current_setting":                          scalarSpec(lit("server_version")),
		"defaultProfiles":                          scalarSpec(),
		"defaultRoles":                             scalarSpec(),
		"defaultValueOfArgumentType":               scalarSpec(colI64),
		"defaultValueOfTypeName":                   scalarSpec(lit("Int64")),
		"digits":                                   scalarSpec(lit(123), lit(2), lit(2)),
		"displayName":                              scalarSpec(),
		"dumpColumnStructure":                      scalarSpec(colS),
		"enabledProfiles":                          scalarSpec(),
		"enabledRoles":                             scalarSpec(),
		"errorCodeToName":                          scalarSpec(lit(46)),
		"file":                                     scalarSpec(lit("/dev/null"), lit("none")),
		"filesystemAvailable":                      scalarSpec(),
		"filesystemCapacity":                       scalarSpec(),
		"filesystemUnreserved":                     scalarSpec(),
		"finalizeAggregation":                      scalarSpec(aggStateInt),
		"flipCoordinates":                          scalarSpec(colPt),
		"formatQuery":                              scalarSpec(lit("SELECT 1")),
		"formatQueryFromJSON":                      scalarSpec(rawExpr("parseQueryToJSON('SELECT 1')")),
		"formatQueryOrNull":                        scalarSpec(lit("SELECT 1")),
		"formatQuerySingleLine":                    scalarSpec(lit("SELECT 1")),
		"formatQuerySingleLineOrNull":              scalarSpec(lit("SELECT 1")),
		"formatReadableDecimalSize":                scalarSpec(lit(1024)),
		"formatReadableQuantity":                   scalarSpec(lit(1024)),
		"formatReadableSize":                       scalarSpec(lit(1024)),
		"formatReadableTimeDelta":                  scalarSpec(lit(90)),
		"format_type":                              scalarSpec(lit(23), lit(0)),
		"generateRandomStructure":                  scalarSpec(lit(2), lit(42)),
		"generateSerialID":                         scalarSpec(lit("e2e_serial")),
		"getClientHTTPHeader":                      scalarSpec(lit("Host")),
		"getMacro":                                 scalarSpec(lit("shard")),
		"getMaxTableNameLengthForDatabase":         scalarSpec(rawExpr("currentDatabase()")),
		"getMergeTreeSetting":                      scalarSpec(lit("index_granularity")),
		"getOSKernelVersion":                       scalarSpec(),
		"getServerPort":                            scalarSpec(lit("tcp_port")),
		"getServerSetting":                         scalarSpec(lit("max_connections")),
		"getSetting":                               scalarSpec(lit("max_threads")),
		"getSettingOrDefault":                      scalarSpec(lit("max_threads"), lit(1)),
		"getSizeOfEnumType":                        scalarSpec(rawExpr("CAST('a', 'Enum8(\\'a\\'=1, \\'b\\'=2)')")),
		"getSubcolumn":                             scalarSpec(colJS, lit("a")),
		"getTypeSerializationStreams":              scalarSpec(lit("Int64")),
		"globalVariable":                           scalarSpec(lit("version")),
		"hasColumnInTable":                         scalarSpec(rawExpr("currentDatabase()"), lit(tblName), lit("id")),
		"hasThreadFuzzer":                          scalarSpec(),
		"highlightQuery":                           scalarSpec(lit("SELECT 1")),
		"hostName":                                 scalarSpec(),
		"icebergBucket":                            scalarSpec(lit(4), colI64),
		"icebergDay":                               scalarSpec(colD),
		"icebergHour":                              scalarSpec(colDT),
		"icebergMonth":                             scalarSpec(colD),
		"icebergTruncate":                          scalarSpec(lit(10), colI64),
		"icebergYear":                              scalarSpec(colD),
		"identity":                                 scalarSpec(colI64),
		"ignore":                                   scalarSpec(colI64),
		"indexHint":                                scalarSpec(rawExpr("id > 0")),
		"initialQueryID":                           scalarSpec(),
		"initialQueryStartTime":                    scalarSpec(),
		"initializeAggregation":                    scalarSpec(lit("sumState"), colI64),
		"isConstant":                               scalarSpec(s1),
		"isDecimalOverflow":                        scalarSpec(rawExpr("toDecimal64('12.34', 2)")),
		"joinGet":                                  scalarSpec(lit(joinName), lit("val"), colID),
		"joinGetOrNull":                            scalarSpec(lit(joinName), lit("val"), colID),
		"lowCardinalityIndices":                    scalarSpec(colLC),
		"lowCardinalityKeys":                       scalarSpec(colLC),
		"materialize":                              scalarSpec(s1),
		"minSampleSizeContinuous":                  scalarSpec(lit(0.5), lit(0.1), lit(0.05), lit(0.8), lit(0.5)),
		"minSampleSizeConversion":                  scalarSpec(lit(0.1), lit(0.05), lit(0.05), lit(0.8)),
		"neighbor":                                 scalarSpec(colI64, lit(1), lit(int64(0))),
		"normalizeQuery":                           scalarSpec(lit("SELECT 1")),
		"normalizeQueryKeepNames":                  scalarSpec(lit("SELECT 1")),
		"normalizedQueryHash":                      scalarSpec(lit("SELECT 1")),
		"normalizedQueryHashKeepNames":             scalarSpec(lit("SELECT 1")),
		"normalizedQueryHashUnordered":             scalarSpec(lit("SELECT 1")),
		"obfuscateQuery":                           scalarSpec(lit("SELECT 1")),
		"obfuscateQueryWithSeed":                   scalarSpec(lit("SELECT 1"), lit("seed")),
		"parseISO8601Duration":                     scalarSpec(lit("PT1H")),
		"parseQueryToJSON":                         scalarSpec(lit("SELECT 1")),
		"parseReadableSize":                        scalarSpec(lit("1 KiB")),
		"parseReadableSizeOrNull":                  scalarSpec(lit("bad")),
		"parseReadableSizeOrZero":                  scalarSpec(lit("bad")),
		"parseTimeDelta":                           scalarSpec(lit("1h 2m")),
		"partitionId":                              scalarSpec(colD),
		"pgGetUserById":                            scalarSpec(lit(uint32(1))),
		"pgTableIsVisible":                         scalarSpec(lit(uint32(1))),
		"queryID":                                  scalarSpec(),
		"revision":                                 scalarSpec(),
		"rowNumberInAllBlocks":                     scalarSpec(),
		"rowNumberInBlock":                         scalarSpec(),
		"runningAccumulate":                        scalarSpec(aggStateInt),
		"runningConcurrency":                       scalarSpec(colDT, colDT),
		"runningDifference":                        scalarSpec(colI64),
		"runningDifferenceStartingWithFirstValue":  scalarSpec(colI64),
		"serverUUID":                               scalarSpec(),
		"shardCount":                               scalarSpec(),
		"shardNum":                                 scalarSpec(),
		"showCertificate":                          scalarSpec(),
		"sleep":                                    scalarSpec(lit(0.001)),
		"sleepEachRow":                             scalarSpec(lit(0.001)),
		"structureToCapnProtoSchema":               scalarSpec(lit("a Int64"), lit("Msg")),
		"structureToProtobufSchema":                scalarSpec(lit("a Int64"), lit("Msg")),
		"tcpPort":                                  scalarSpec(),
		"toColumnTypeName":                         scalarSpec(colI64),
		"toTypeName":                               scalarSpec(colI64),
		"tokenizeQuery":                            scalarSpec(lit("SELECT 1")),
		"transactionID":                            scalarSpec(),
		"transactionLatestSnapshot":                scalarSpec(),
		"transactionOldestSnapshot":                scalarSpec(),
		"transform":                                scalarSpec(colI64, rawExpr("[10, 20]"), rawExpr("['ten', 'twenty']"), lit("other")),
		"uniqThetaIntersect":                       scalarSpec(aggStateTheta1, aggStateTheta1),
		"uniqThetaNot":                             scalarSpec(aggStateTheta1, aggStateTheta1),
		"uniqThetaUnion":                           scalarSpec(aggStateTheta1, aggStateTheta1),
		"uptime":                                   scalarSpec(),
		"variantElement":                           scalarSpec(colVar, lit("String")),
		"variantType":                              scalarSpec(colVar),
		"version":                                  scalarSpec(),
		"visibleWidth":                             scalarSpec(colS),
		"zookeeperSessionUptime":                   scalarSpec(),
	}
	_ = key16
	_ = mtName
	_ = mLineExpr
	_ = mPolyExpr
	_ = mPointExpr
	_ = s1
	_ = s2
	_ = colU8
	_ = colFS
	_ = colDT64
	_ = colArr
	_ = colJS
	_ = colDyn
	_ = colVar
	for k, v := range specs {
		m[k] = v
	}
}

func fillAggregateAndTimeSeriesSpecs(
	m map[string]fnExecSpec,
	colID, colU8, colI64, colF64, colS, colDT, colArr, colSArr, colM, colJS, colDyn, tsTags, tsTags2, tsGroup1, tsGroup2, tsStoredID, bitmapExpr, nivExpr ckom.Expr[any],
) {
	tsGridParams := []any{rawExpr("toDateTime('2026-01-01 00:00:00')"), rawExpr("toDateTime('2026-01-01 03:00:00')"), 3600, 3600}
	tsPredictGridParams := []any{rawExpr("toDateTime('2026-01-01 00:00:00')"), rawExpr("toDateTime('2026-01-01 03:00:00')"), 3600, 3600, 600}

	specs := map[string]fnExecSpec{
		// ===== Time Series (24, minus timeSeriesThrowDuplicateSeriesIf in allowlist) =====
		"seriesDecomposeSTL":             scalarSpec(rawExpr("[1.0, 2.0, 1.0, 2.0, 1.0, 2.0]"), lit(2)),
		"seriesOutliersDetectTukey":      scalarSpec(rawExpr("[1.0, 2.0, 3.0, 4.0, 100.0]")),
		"seriesPeriodDetectFFT":          scalarSpec(rawExpr("[1.0, 2.0, 1.0, 2.0, 1.0, 2.0]")),
		"timeSeriesCopyTag":              scalarSpec(tsGroup1, tsGroup2, lit("env")),
		"timeSeriesCopyTags":             scalarSpec(tsGroup1, tsGroup2, rawExpr("['env']")),
		"timeSeriesExtractTag":           scalarSpec(tsGroup1, lit("env")),
		"timeSeriesFromGrid":             scalarSpec(rawExpr("toDateTime('2026-01-01 00:00:00')"), rawExpr("toDateTime('2026-01-01 02:00:00')"), lit(3600), rawExpr("[1.0, 2.0, 3.0]")),
		"timeSeriesGroupToSamplingKey":   scalarSpec(tsGroup1),
		"timeSeriesGroupToTags":          scalarSpec(tsGroup1),
		"timeSeriesIdToGroup":            scalarSpec(tsStoredID),
		"timeSeriesIdToTags":             scalarSpec(tsStoredID),
		"timeSeriesJoinTags":             scalarSpec(tsGroup1, lit("dest"), lit(","), rawExpr("['__name__', 'env']")),
		"timeSeriesMetricTypeToSuffixes": scalarSpec(lit("counter")),
		"timeSeriesPrometheusValueToString": scalarSpec(lit(1.5)),
		"timeSeriesRange":                scalarSpec(rawExpr("toDateTime('2026-01-01 00:00:00')"), rawExpr("toDateTime('2026-01-01 02:00:00')"), lit(3600)),
		"timeSeriesRemoveAllTagsExcept":  scalarSpec(tsGroup1, rawExpr("['env']")),
		"timeSeriesRemoveTag":            scalarSpec(tsGroup1, lit("env")),
		"timeSeriesRemoveTags":           scalarSpec(tsGroup1, rawExpr("['env']")),
		"timeSeriesReplaceTag":           scalarSpec(tsGroup1, lit("env"), lit("dev"), lit("env"), lit(".*")),
		"timeSeriesSliceSortedArray":     scalarSpec(rawExpr("[(toDateTime('2026-01-01 00:00:00'), 1.0)]"), rawExpr("toDateTime('2026-01-01 00:00:00')"), rawExpr("toDateTime('2026-01-01 01:00:00')")),
		"timeSeriesStoreTags":            scalarSpec(lit(uint64(1)), tsTags),
		"timeSeriesTagsToGroup":          scalarSpec(tsTags),
		"timeSeriesTagsToMap":            scalarSpec(tsTags),

		// ===== Aggregate Functions (212, minus aggThrow in allowlist) =====
		"array_concat_agg":                  aggSpec(colArr),
		"connection_id":                     scalarSpec(),
		"analysisOfVariance":               aggSpec(colF64, rawExpr("toUInt8(u8 - 1)")),
		"any":                              aggSpec(colI64),
		"anyHeavy":                         aggSpec(colI64),
		"anyLast":                          aggSpec(colI64),
		"anyLast_respect_nulls":            aggSpec(colI64),
		"any_respect_nulls":                aggSpec(colI64),
		"approx_top_k":                     aggParamSpec([]any{2}, colS),
		"approx_top_sum":                   aggParamSpec([]any{2}, colS, colI64),
		"argAndMax":                        aggSpec(colS, colI64),
		"argAndMin":                        aggSpec(colS, colI64),
		"argMax":                           aggSpec(colS, colI64),
		"argMin":                           aggSpec(colS, colI64),
		"avg":                              aggSpec(colF64),
		"avgWeighted":                      aggSpec(colF64, colI64),
		"boundingRatio":                    aggSpec(colF64, colDT),
		"categoricalInformationValue":      aggSpec(colU8, rawExpr("id % 2 = 0")),
		"contingency":                      aggSpec(colU8, colS),
		"corr":                             aggSpec(colF64, rawExpr("toFloat64(i64)")),
		"corrMatrix":                       aggSpec(colF64, rawExpr("toFloat64(i64)")),
		"corrStable":                       aggSpec(colF64, rawExpr("toFloat64(i64)")),
		"count":                            aggSpec(),
		"covarPop":                         aggSpec(colF64, rawExpr("toFloat64(i64)")),
		"covarPopMatrix":                   aggSpec(colF64, rawExpr("toFloat64(i64)")),
		"covarPopStable":                   aggSpec(colF64, rawExpr("toFloat64(i64)")),
		"covarSamp":                        aggSpec(colF64, rawExpr("toFloat64(i64)")),
		"covarSampMatrix":                  aggSpec(colF64, rawExpr("toFloat64(i64)")),
		"covarSampStable":                  aggSpec(colF64, rawExpr("toFloat64(i64)")),
		"cramersV":                         aggSpec(colU8, colS),
		"cramersVBiasCorrected":            aggSpec(colU8, colS),
		"cume_dist":                        windowSpec(colID),
		"deltaSum":                         aggSpec(colI64),
		"deltaSumTimestamp":                aggSpec(colI64, colDT),
		"denseRank":                        windowSpec(colID),
		"distinctDynamicTypes":             aggSpec(colDyn),
		"distinctJSONPaths":                aggSpec(colJS),
		"distinctJSONPathsAndTypes":        aggSpec(colJS),
		"entropy":                          aggSpec(colS),
		"estimateCompressionRatio":         aggSpec(colS),
		"exponentialMovingAverage":         windowParamSpec(colID, []any{0.5}, colF64, colID),
		"exponentialTimeDecayedAvg":        windowParamSpec(colID, []any{100.0}, colF64, colID),
		"exponentialTimeDecayedCount":      windowParamSpec(colID, []any{100.0}, colID),
		"exponentialTimeDecayedMax":        windowParamSpec(colID, []any{100.0}, colF64, colID),
		"exponentialTimeDecayedSum":        windowParamSpec(colID, []any{100.0}, colF64, colID),
		"flameGraph":                       aggSpec(colSArr),
		"gini":                             aggSpec(colF64),
		"groupArray":                       aggSpec(colI64),
		"groupArrayInsertAt":               aggSpec(colS, rawExpr("toUInt32(id - 1)")),
		"groupArrayIntersect":              aggSpec(colArr),
		"groupArrayLast":                   aggParamSpec([]any{2}, colI64),
		"groupArrayMovingAvg":              aggParamSpec([]any{2}, colF64),
		"groupArrayMovingSum":              aggParamSpec([]any{2}, colI64),
		"groupArraySample":                 aggParamSpec([]any{2}, colI64),
		"groupArraySorted":                 aggParamSpec([]any{2}, colI64),
		"groupBitAnd":                      aggSpec(colID),
		"groupBitOr":                       aggSpec(colID),
		"groupBitXor":                      aggSpec(colID),
		"groupBitmap":                      aggSpec(colU8),
		"groupBitmapAnd":                   aggSpec(bitmapExpr),
		"groupBitmapOr":                    aggSpec(bitmapExpr),
		"groupBitmapXor":                   aggSpec(bitmapExpr),
		"groupConcat":                      aggParamSpec([]any{","}, colS),
		"groupFormat":                      aggParamSpec([]any{"CSV"}, colS),
		"groupNumericIndexedVector":        aggSpec(rawExpr("toUInt32(id)"), colF64),
		"groupUniqArray":                   aggSpec(colU8),
		"histogram":                        aggParamSpec([]any{3}, colF64),
		"intervalLengthSum":                aggSpec(colDT, rawExpr("addMinutes(dt, 10)")),
		"kolmogorovSmirnovTest":            aggSpec(colF64, rawExpr("u8 - 1")),
		"kurtPop":                          aggSpec(colF64),
		"kurtSamp":                         aggSpec(colF64),
		"lag":                              windowSpec(colID, colI64, lit(1), lit(int64(0))),
		"lagInFrame":                       windowSpec(colID, colI64, lit(1), lit(int64(0))),
		"largestTriangleThreeBuckets":      aggParamSpec([]any{2}, colID, colF64),
		"lead":                             windowSpec(colID, colI64, lit(1), lit(int64(0))),
		"leadInFrame":                      windowSpec(colID, colI64, lit(1), lit(int64(0))),
		"mannWhitneyUTest":                 aggSpec(colF64, rawExpr("u8 - 1")),
		"max":                              aggSpec(colI64),
		"maxIntersections":                 aggSpec(colI64, rawExpr("i64 + 5")),
		"maxIntersectionsPosition":         aggSpec(colI64, rawExpr("i64 + 5")),
		"maxMappedArrays":                  aggSpec(colSArr, rawExpr("[1, 2]")),
		"meanZTest":                        aggParamSpec([]any{0.1, 0.1, 0.95}, colF64, rawExpr("u8 - 1")),
		"mergedJSONPatch":                  aggSpec(colJS, colID),
		"min":                              aggSpec(colI64),
		"minMappedArrays":                  aggSpec(colSArr, rawExpr("[1, 2]")),
		"nonNegativeDerivative":            windowSpec(colID, colF64, colDT),
		"nothing":                          aggSpec(colI64),
		"nothingNull":                      aggSpec(colI64),
		"nothingUInt64":                    aggSpec(colID),
		"nth_value":                        windowSpec(colID, colI64, lit(1)),
		"ntile":                            windowSpec(colID, lit(2)),
		"percentRank":                      windowSpec(colID),
		"quantile":                         aggParamSpec([]any{0.5}, colF64),
		"quantileBFloat16":                 aggParamSpec([]any{0.5}, colF64),
		"quantileBFloat16Weighted":         aggParamSpec([]any{0.5}, colF64, colID),
		"quantileDD":                       aggParamSpec([]any{0.01, 0.5}, colF64),
		"quantileDeterministic":            aggParamSpec([]any{0.5}, colF64, colID),
		"quantileExact":                    aggParamSpec([]any{0.5}, colF64),
		"quantileExactExclusive":           aggParamSpec([]any{0.5}, colF64),
		"quantileExactHigh":                aggParamSpec([]any{0.5}, colF64),
		"quantileExactInclusive":           aggParamSpec([]any{0.5}, colF64),
		"quantileExactLow":                 aggParamSpec([]any{0.5}, colF64),
		"quantileExactWeighted":            aggParamSpec([]any{0.5}, colF64, colID),
		"quantileExactWeightedInterpolated": aggParamSpec([]any{0.5}, colF64, colID),
		"quantileGK":                       aggParamSpec([]any{100, 0.5}, colF64),
		"quantileInterpolatedWeighted":     aggParamSpec([]any{0.5}, colF64, colID),
		"quantilePrometheusHistogram":      aggParamSpec([]any{0.5}, colF64, colF64),
		"quantileTDigest":                  aggParamSpec([]any{0.5}, colF64),
		"quantileTDigestWeighted":          aggParamSpec([]any{0.5}, colF64, colID),
		"quantileTiming":                   aggParamSpec([]any{0.5}, colID),
		"quantileTimingWeighted":           aggParamSpec([]any{0.5}, colID, colU8),
		"quantiles":                        aggParamSpec([]any{0.25, 0.75}, colF64),
		"quantilesBFloat16":                aggParamSpec([]any{0.25, 0.75}, colF64),
		"quantilesBFloat16Weighted":        aggParamSpec([]any{0.25, 0.75}, colF64, colID),
		"quantilesDD":                      aggParamSpec([]any{0.01, 0.25, 0.75}, colF64),
		"quantilesDeterministic":           aggParamSpec([]any{0.25, 0.75}, colF64, colID),
		"quantilesExact":                   aggParamSpec([]any{0.25, 0.75}, colF64),
		"quantilesExactExclusive":          aggParamSpec([]any{0.25, 0.75}, colF64),
		"quantilesExactHigh":               aggParamSpec([]any{0.25, 0.75}, colF64),
		"quantilesExactInclusive":          aggParamSpec([]any{0.25, 0.75}, colF64),
		"quantilesExactLow":                aggParamSpec([]any{0.25, 0.75}, colF64),
		"quantilesExactWeighted":           aggParamSpec([]any{0.25, 0.75}, colF64, colID),
		"quantilesExactWeightedInterpolated": aggParamSpec([]any{0.25, 0.75}, colF64, colID),
		"quantilesGK":                      aggParamSpec([]any{100, 0.25, 0.75}, colF64),
		"quantilesInterpolatedWeighted":    aggParamSpec([]any{0.25, 0.75}, colF64, colID),
		"quantilesPrometheusHistogram":     aggParamSpec([]any{0.25, 0.75}, colF64, colF64),
		"quantilesTDigest":                 aggParamSpec([]any{0.25, 0.75}, colF64),
		"quantilesTDigestWeighted":         aggParamSpec([]any{0.25, 0.75}, colF64, colID),
		"quantilesTiming":                  aggParamSpec([]any{0.25, 0.75}, colID),
		"quantilesTimingWeighted":          aggParamSpec([]any{0.25, 0.75}, colID, colU8),
		"rank":                             windowSpec(colID),
		"rankCorr":                         aggSpec(colF64, rawExpr("toFloat64(i64)")),
		"regr_avgx":                        aggSpec(colF64, rawExpr("toFloat64(i64)")),
		"regr_avgy":                        aggSpec(colF64, rawExpr("toFloat64(i64)")),
		"regr_count":                       aggSpec(colF64, rawExpr("toFloat64(i64)")),
		"regr_intercept":                   aggSpec(colF64, rawExpr("toFloat64(i64)")),
		"regr_r2":                          aggSpec(colF64, rawExpr("toFloat64(i64)")),
		"regr_slope":                       aggSpec(colF64, rawExpr("toFloat64(i64)")),
		"regr_sxx":                         aggSpec(colF64, rawExpr("toFloat64(i64)")),
		"regr_sxy":                         aggSpec(colF64, rawExpr("toFloat64(i64)")),
		"regr_syy":                         aggSpec(colF64, rawExpr("toFloat64(i64)")),
		"retention":                        aggSpec(rawExpr("id >= 1"), rawExpr("id >= 2")),
		"row_number":                       windowSpec(colID),
		"sequenceCount":                    aggParamSpec([]any{"(?1)(?2)"}, colDT, rawExpr("id = 1"), rawExpr("id = 2")),
		"sequenceMatch":                    aggParamSpec([]any{"(?1)(?2)"}, colDT, rawExpr("id = 1"), rawExpr("id = 2")),
		"sequenceMatchEvents":              aggParamSpec([]any{"(?1)(?2)"}, colDT, rawExpr("id = 1"), rawExpr("id = 2")),
		"sequenceNextNode":                 aggParamSpec([]any{"forward", "head"}, colDT, colS, rawExpr("id = 1"), rawExpr("id = 2")),
		"simpleLinearRegression":           aggSpec(colF64, rawExpr("toFloat64(i64)")),
		"singleValueOrNull":                aggSpec(rawExpr("if(id = 1, i64, NULL)")),
		"skewPop":                          aggSpec(colF64),
		"skewSamp":                         aggSpec(colF64),
		"sparkbar":                         aggParamSpec([]any{4}, colID, colF64),
		"stddevPop":                        aggSpec(colF64),
		"stddevPopStable":                  aggSpec(colF64),
		"stddevSamp":                       aggSpec(colF64),
		"stddevSampStable":                 aggSpec(colF64),
		"studentTTest":                     aggSpec(colF64, rawExpr("u8 - 1")),
		"studentTTestOneSample":            aggSpec(colF64, lit(0.5)),
		"sum":                              aggSpec(colI64),
		"sumCount":                         aggSpec(colI64),
		"sumKahan":                         aggSpec(colF64),
		"sumMapFiltered":                   aggParamSpec([]any{[]string{"a"}}, colSArr, rawExpr("[toInt64(1), toInt64(2)]")),
		"sumMapFilteredWithOverflow":       aggParamSpec([]any{[]string{"a"}}, colSArr, rawExpr("[toInt64(1), toInt64(2)]")),
		"sumMapWithOverflow":               aggSpec(colSArr, rawExpr("[toInt64(1), toInt64(2)]")),
		"sumMappedArrays":                  aggSpec(colSArr, rawExpr("[1, 2]")),
		"sumWithOverflow":                  aggSpec(colI64),
		"theilsU":                          aggSpec(colU8, colS),
		"timeSeriesAvgToGrid":              aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesBottomKMasks":           aggSpec(lit(2), colID, rawExpr("[1.0, 2.0]")),
		"timeSeriesChangesToGrid":          aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesCountToGrid":            aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesDeltaToGrid":            aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesDerivToGrid":            aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesFirstToGrid":            aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesGroupArray":             aggSpec(colDT, colF64),
		"timeSeriesIncreaseToGrid":         aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesInstantDeltaToGrid":     aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesInstantRateToGrid":      aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesLastToGrid":             aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesLastTwoSamples":         aggSpec(colDT, colF64),
		"timeSeriesLimitKMasks":            aggSpec(lit(2), colID, colID, rawExpr("[1.0, 2.0]")),
		"timeSeriesLinearRegressionToGrid": aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesMadToGrid":              aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesMaxToGrid":              aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesMinToGrid":              aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesPredictLinearToGrid":    aggParamSpec(tsPredictGridParams, colDT, colF64),
		"timeSeriesPresentToGrid":          aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesQuantileToGrid":         aggParamSpec(tsGridParams, colDT, colF64, lit(0.5)),
		"timeSeriesRateToGrid":             aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesResetsToGrid":           aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesStddevToGrid":           aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesStdvarToGrid":           aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesSumToGrid":              aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesTimestampOfFirstToGrid": aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesTimestampOfLastToGrid":  aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesTimestampOfMaxToGrid":   aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesTimestampOfMinToGrid":   aggParamSpec(tsGridParams, colDT, colF64),
		"timeSeriesTopKMasks":              aggSpec(lit(2), colID, rawExpr("[1.0, 2.0]")),
		"topK":                             aggParamSpec([]any{2}, colS),
		"topKWeighted":                     aggParamSpec([]any{2}, colS, colID),
		"uniq":                             aggSpec(colI64),
		"uniqCombined":                     aggSpec(colI64),
		"uniqCombined64":                   aggSpec(colI64),
		"uniqExact":                        aggSpec(colI64),
		"uniqHLL12":                        aggSpec(colI64),
		"uniqTheta":                        aggSpec(colI64),
		"uniqUpTo":                         aggParamSpec([]any{10}, colI64),
		"varPop":                           aggSpec(colF64),
		"varPopStable":                     aggSpec(colF64),
		"varSamp":                          aggSpec(colF64),
		"varSampStable":                    aggSpec(colF64),
		"welchTTest":                       aggSpec(colF64, rawExpr("u8 - 1")),
		"windowFunnel":                     aggParamSpec([]any{3600}, colDT, rawExpr("id = 1"), rawExpr("id = 2")),
	}
	_ = tsTags2
	_ = colM
	_ = bitmapExpr
	_ = nivExpr
	for k, v := range specs {
		m[k] = v
	}
}
