package fn

import (
	"maps"
	"math"
	"testing"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func TestQueryWithTablesCTEsAndJoins(t *testing.T) {
	eventBuilder := ckom.NewTableBuilder("events", ckom.Memory{})
	accountID := ckom.AddColumn(eventBuilder, ckom.Column("account_id", ckom.UInt64()))
	occurredAt := ckom.AddColumn(eventBuilder, ckom.Column("occurred_at", ckom.DateTime("UTC")))
	tags := ckom.AddColumn(eventBuilder, ckom.Column("tags", ckom.Array(ckom.String())))
	units := ckom.AddColumn(eventBuilder, ckom.Column("units", ckom.UInt8()))
	amount := ckom.AddColumn(eventBuilder, ckom.Column("amount", ckom.Decimal32(2)))
	payload := ckom.AddColumn(eventBuilder, ckom.Column("payload", ckom.JSON(ckom.JSONHintPath("source", ckom.String()))))
	events := eventBuilder.Build().As("e")
	eventAccount := ckom.ColFrom(events, accountID)
	hour := ToStartOfHour(ckom.ColFrom(events, occurredAt), "UTC")
	tag := ArrayJoin(ckom.ColFrom(events, tags))
	hourOut, tagOut := ckom.As(hour, "hour"), ckom.As(tag, "tag")
	unitsOut := ckom.As(SumState[uint64](ckom.ColFrom(events, units)), "units_state")
	amountOut := ckom.As(SumDecimal(ckom.ColFrom(events, amount)), "amount_total")
	rollup := ckom.NewCTE("hourly_events", ckom.From(events).
		Select(eventAccount, hourOut, tagOut, unitsOut, amountOut).
		Where(ckom.Eq(JSONPath[string](ckom.ColFrom(events, payload), "source"), "web")).
		GroupBy(eventAccount, hour, tag)).As("h")

	accountBuilder := ckom.NewTableBuilder("accounts", ckom.Memory{})
	id := ckom.AddColumn(accountBuilder, ckom.Column("id", ckom.UInt64()))
	tier := ckom.AddColumn(accountBuilder, ckom.Column("tier", ckom.String()))
	accounts := accountBuilder.Build().As("a")
	q, scope := ckom.FromCTE(rollup).LeftJoinScoped(accounts,
		ckom.EqExpr(ckom.DerivedCol(rollup, eventAccount), ckom.ColFrom(accounts, id)))
	joinedTier := ckom.JoinedNullable(scope, ckom.ColFrom(accounts, tier))
	bucket := ckom.DerivedCol(rollup, hourOut)
	totalUnits := SumMerge(ckom.DerivedCol(rollup, unitsOut))
	out, err := q.Select(
		ckom.As(bucket, "bucket"),
		ckom.As(joinedTier, "account_tier"),
		ckom.As(Coalesce[string](joinedTier, ckom.Param(ckom.String(), "unassigned")), "tier"),
		ckom.As(SumDecimal(ckom.DerivedCol(rollup, amountOut)), "revenue"),
		ckom.As(CountIf(ckom.Eq(ckom.DerivedCol(rollup, tagOut), "sale")), "sale_buckets"),
		ckom.As(totalUnits, "total_units"),
		ckom.As(Over(RowNumber(), Window(PartitionBy(joinedTier), OrderBy(ckom.Asc(bucket)))), "bucket_number"),
	).GroupBy(bucket, joinedTier).Having(ckom.Gt(totalUnits, 10)).
		OrderBy(ckom.Asc(bucket), ckom.Asc(joinedTier)).ToSQL()
	if err != nil {
		t.Fatal(err)
	}

	wantSQL := "WITH `hourly_events` AS (SELECT `e`.`account_id`, toStartOfHour(`e`.`occurred_at`, 'UTC') AS `hour`, " +
		"arrayJoin(`e`.`tags`) AS `tag`, sumState(`e`.`units`) AS `units_state`, CAST(sum(`e`.`amount`) AS Decimal(38, 2)) AS `amount_total` " +
		"FROM `events` AS `e` WHERE (`e`.`payload`.source = {orm_param1:String}) " +
		"GROUP BY `e`.`account_id`, toStartOfHour(`e`.`occurred_at`, 'UTC'), arrayJoin(`e`.`tags`)) " +
		"SELECT `h`.`hour` AS `bucket`, `a`.`tier` AS `account_tier`, coalesce(`a`.`tier`, {orm_param2:String}) AS `tier`, " +
		"CAST(sum(`h`.`amount_total`) AS Decimal(38, 2)) AS `revenue`, countIf((`h`.`tag` = {orm_param3:String})) AS `sale_buckets`, " +
		"sumMerge(`h`.`units_state`) AS `total_units`, row_number() OVER (PARTITION BY `a`.`tier` ORDER BY `h`.`hour` ASC) AS `bucket_number` " +
		"FROM `hourly_events` AS `h` LEFT JOIN `accounts` AS `a` ON (`h`.`account_id` = `a`.`id`) " +
		"GROUP BY `h`.`hour`, `a`.`tier` HAVING (sumMerge(`h`.`units_state`) > {orm_param4:UInt64}) ORDER BY `h`.`hour` ASC, `a`.`tier` ASC"
	if out.Statement != wantSQL {
		t.Errorf("SQL = %s\nwant  %s", out.Statement, wantSQL)
	}
	wantParams := map[string]any{"orm_param1": "web", "orm_param2": "unassigned", "orm_param3": "sale", "orm_param4": uint64(10)}
	if !maps.Equal(out.Params, wantParams) {
		t.Errorf("parameters = %v, want %v", out.Params, wantParams)
	}
	wantHTTPParams := map[string]string{"orm_param1": "web", "orm_param2": "unassigned", "orm_param3": "sale", "orm_param4": "10"}
	if !maps.Equal(out.HTTPParams, wantHTTPParams) {
		t.Errorf("HTTP parameters = %v, want %v", out.HTTPParams, wantHTTPParams)
	}
	wantParamTypes := map[string]string{"orm_param1": "String", "orm_param2": "String", "orm_param3": "String", "orm_param4": "UInt64"}
	if !maps.EqualFunc(out.ParamTypes, wantParamTypes, func(info ckom.TypeInfo, want string) bool { return info.String() == want }) {
		t.Errorf("parameter types = %v, want %v", out.ParamTypes, wantParamTypes)
	}
	if !maps.Equal(out.ForcedSettings, map[string]any{"join_use_nulls": 1}) {
		t.Errorf("forced settings = %v, want join_use_nulls=1", out.ForcedSettings)
	}

	wantProjections := []struct{ alias, typ string }{
		{"bucket", "DateTime('UTC')"},
		{"account_tier", "Nullable(String)"},
		{"tier", "String"},
		{"revenue", "Decimal(38, 2)"},
		{"sale_buckets", "UInt64"},
		{"total_units", "UInt64"},
		{"bucket_number", "UInt64"},
	}
	projections := out.Metadata.Projections
	if len(projections) != len(wantProjections) {
		t.Fatalf("got %d projections, want %d", len(projections), len(wantProjections))
	}
	for i, want := range wantProjections {
		p := projections[i]
		if p.Key != want.alias || p.Alias != want.alias || p.Type.String() != want.typ {
			t.Errorf("projection %d = %+v, want alias and key %q with type %s", i, p, want.alias, want.typ)
		}
	}
	if col := projections[0].Column; col == nil || col.SourceAlias != "h" || col.Name != "hour" || col.Nullable {
		t.Errorf("bucket source column = %+v, want non-nullable h.hour", col)
	}
	if col := projections[1].Column; col == nil || col.SourceAlias != "a" || col.Name != "tier" || !col.Nullable {
		t.Errorf("account_tier source column = %+v, want nullable a.tier", col)
	}
}

func TestWindowFunctions(t *testing.T) {
	x := raw("x", ckom.LowCardinality(ckom.String()))
	offset := ckom.Param(ckom.UInt64(), 2)
	fallback := raw("fallback", ckom.String())
	ranged := Window(OrderBy(ckom.Asc(x)), Frame(ckom.RangeBetween(ckom.Preceding(1), ckom.Following(2))))
	checkExprs(t,
		expressionCase{Over(RowNumber()), "row_number() OVER ()", "UInt64"},
		expressionCase{Over(Rank(), ranged), "rank() OVER (ORDER BY x ASC RANGE BETWEEN 1 PRECEDING AND 2 FOLLOWING)", "UInt64"},
		expressionCase{DenseRank(), "dense_rank()", "UInt64"},
		expressionCase{Over(FirstValue(x)), "first_value(x) OVER ()", "String"},
		expressionCase{Over(LastValue(x)), "last_value(x) OVER ()", "String"},
		expressionCase{LagInFrame(x), "lagInFrame(x)", "String"},
		expressionCase{LagInFrame(x, 0), "lagInFrame(x, 0)", "String"},
		expressionCase{LeadInFrame(x, int16(1), fallback), "leadInFrame(x, 1, fallback)", "String"},
		expressionCase{LeadInFrame(x, uint32(3), ckom.LiteralAny("v")), "leadInFrame(x, 3, 'v')", "String"},
		expressionCase{LagInFrame(raw[string]("opaque"), 1, "v"), "lagInFrame(opaque, 1, {orm_param1:String})", ""},
		expressionCase{Over(Quantile[float64](0.5, raw("n", ckom.Int8())), Window()), "quantile(0.5)(n) OVER ()", "Float64"},
	)
	out, err := ckom.Select(Over(LagInFrame(x, offset, "can't\\escape"))).ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	if out.Statement != "SELECT lagInFrame(x, {orm_param1:UInt64}, {orm_param2:String}) OVER ()" ||
		out.Params["orm_param1"] != uint64(2) || out.Params["orm_param2"] != "can't\\escape" ||
		!maps.Equal(out.HTTPParams, map[string]string{"orm_param1": "2", "orm_param2": "can't\\\\escape"}) {
		t.Fatalf("unexpected lag query %+v", out)
	}
	invalid(t, Over(Count(), ranged, ranged), "at most one WindowSpec")
	invalid(t, Over[uint64](nil), "missing window expression")
	invalid(t, Over(Count(), Window(Frame(ckom.RowsBetween(ckom.Following(2), ckom.Preceding(1))))), "frame")
	invalid(t, LagInFrame(x, 1, "v", 1), "at most an offset and a default")
	invalid(t, Over(LagInFrame(x, -1)), "nonnegative integer")
	invalid(t, LeadInFrame(x, 1.25), "nonnegative integer")
	invalid(t, LagInFrame(x, 0, 1), "default must")
}

func TestArraysAndMaps(t *testing.T) {
	a := raw("a", ckom.Array(ckom.UInt8()))
	b := raw("b", ckom.Array(ckom.UInt8()))
	nested := raw("nested", ckom.Array(ckom.Array(ckom.UInt8())))
	elem := raw("x", ckom.UInt8())
	m := raw("m", ckom.Map(ckom.String(), ckom.Decimal32(2)))
	key := ckom.Literal(ckom.String(), "foo")
	two := ckom.Literal(ckom.UInt8(), 2)
	lambda := ckom.RawFragment("(x, y) -> x > y")
	checkExprs(t,
		expressionCase{ArrayJoin(a), "arrayJoin(a)", "UInt8"},
		expressionCase{ArrayJoin(raw[[]uint8]("opaque")), "arrayJoin(opaque)", ""},
		expressionCase{ArrayMap[bool](lambda, a, b), "arrayMap((x, y) -> x > y, a, b)", ""},
		expressionCase{ArrayFilter(lambda, a, b), "arrayFilter((x, y) -> x > y, a, b)", "Array(UInt8)"},
		expressionCase{ArrayDistinct(a), "arrayDistinct(a)", "Array(UInt8)"},
		expressionCase{ArraySort(a), "arraySort(a)", "Array(UInt8)"},
		expressionCase{ArraySort(a, ckom.RawFragment("x -> -x")), "arraySort(x -> -x, a)", "Array(UInt8)"},
		expressionCase{ArraySlice(a, int8(-2)), "arraySlice(a, -2)", "Array(UInt8)"},
		expressionCase{ArraySlice(a, two, uint8(3)), "arraySlice(a, 2, 3)", "Array(UInt8)"},
		expressionCase{ArraySlice(a, 1, two), "arraySlice(a, 1, 2)", "Array(UInt8)"},
		expressionCase{ArrayFlatten(nested), "arrayFlatten(nested)", "Array(UInt8)"},
		expressionCase{ArrayConcat(a), "arrayConcat(a)", "Array(UInt8)"},
		expressionCase{ArrayConcat(a, b), "arrayConcat(a, b)", "Array(UInt8)"},
		expressionCase{ArrayExcept(a, b), "arrayExcept(a, b)", "Array(UInt8)"},
		expressionCase{ArrayRemove(a, elem), "arrayRemove(a, x)", "Array(UInt8)"},
		expressionCase{ArrayElement(a, -1), "arrayElement(a, -1)", "UInt8"},
		expressionCase{ArrayElement(a, two), "arrayElement(a, 2)", "UInt8"},
		expressionCase{Length(a), "length(a)", "UInt64"},
		expressionCase{Empty(a), "empty(a)", "Bool"},
		expressionCase{NotEmpty(a), "notEmpty(a)", "Bool"},
		expressionCase{MapContains(m, key), "mapContains(m, 'foo')", "Bool"},
		expressionCase{MapKeys(m), "mapKeys(m)", "Array(String)"},
		expressionCase{MapValues(m), "mapValues(m)", "Array(Decimal32(2))"},
		expressionCase{MapKeys(raw[[]cktype.MapEntry[string, int]]("opaque")), "mapKeys(opaque)", ""},
	)
	for _, tc := range []struct {
		expr ckom.AnyExpr
		want string
	}{
		{ArrayMap[bool](ckom.Fragment{}, a), "missing expression"},
		{ArraySort(a, lambda, lambda), "at most one lambda"},
		{ArraySlice(a, 1, 2, 3), "at most one length"},
		{ArraySlice(a, "1"), "offset must"},
		{ArraySlice(a, 1, nil), "length must"},
		{ArrayElement(a, 1.0), "index must"},
		{ArrayElement(a, cktype.BFloat16FromFloat32(1)), "index must"},
	} {
		invalid(t, tc.expr, tc.want)
	}
}

func TestNumbers(t *testing.T) {
	type count uint64
	for _, tc := range []struct {
		args []any
		sql  string
		want string
	}{
		{[]any{count(math.MaxUint64)}, "SELECT 1 FROM numbers(18446744073709551615)", ""},
		{[]any{0, 9}, "SELECT 1 FROM numbers(0, 9)", ""},
		{[]any{uint16(2), ckom.Param(ckom.UInt64(), 5), 3}, "SELECT 1 FROM numbers(2, {orm_param1:UInt64}, 3)", ""},
		{nil, "", "1 to 3"},
		{[]any{1, 2, 3, 4}, "", "1 to 3"},
		{[]any{-1}, "", "nonnegative integers"},
		{[]any{"123"}, "", "nonnegative integers"},
		{[]any{1.0}, "", "nonnegative integers"},
	} {
		out, err := ckom.FromTableFn(Numbers(tc.args...)).Select(ckom.LiteralAny(1)).ToSQL()
		switch {
		case tc.want != "":
			checkValidation(t, err, tc.want)
		case err != nil || out.Statement != tc.sql:
			t.Errorf("got %s, %v, want %s", out.Statement, err, tc.sql)
		case len(tc.args) == 3 && (out.HTTPParams["orm_param1"] != "5" || out.Params["orm_param1"] != uint64(5)):
			t.Errorf("unexpected parameters %+v", out)
		}
	}
}

func TestExtendedWindowArrayAndTableFunctions(t *testing.T) {
	x := raw("x", ckom.String())
	n := raw("n", ckom.UInt64())
	a := raw("a", ckom.Array(ckom.UInt8()))
	b := raw("b", ckom.Array(ckom.UInt8()))
	m := raw("m", ckom.Map(ckom.String(), ckom.UInt8()))
	lam := ckom.Lambda([]string{"v"}, ckom.Gt(raw[uint8]("v"), 0))
	mapLam := ckom.Lambda([]string{"k", "v"}, ckom.Gt(raw[uint8]("v"), 0))

	checkExprs(t,
		expressionCase{Over(WindowIgnoreNulls(FirstValue(x))), "first_value(x) IGNORE NULLS OVER ()", "String"},
		expressionCase{Over(WindowRespectNulls(LastValue(x)), Window(WindowName("w"))), "last_value(x) RESPECT NULLS OVER `w`", "String"},
		expressionCase{Over(Lag(x, 1, "d")), "lag(x, 1, {orm_param1:String}) OVER ()", "String"},
		expressionCase{Over(Lead(x, 1)), "lead(x, 1) OVER ()", "String"},
		expressionCase{Over(NthValue(x, 2)), "nth_value(x, 2) OVER ()", "String"},
		expressionCase{Over(Ntile(4)), "ntile(4) OVER ()", "UInt64"},
		expressionCase{Over(PercentRank()), "percent_rank() OVER ()", "Float64"},
		expressionCase{Over(CumeDist()), "cume_dist() OVER ()", "Float64"},
		expressionCase{Over(ExponentialMovingAverage(0.5, n, n)), "exponentialMovingAverage(0.5)(n, n) OVER ()", "Float64"},
		expressionCase{Over(NonNegativeDerivative(n, n)), "nonNegativeDerivative(n, n) OVER ()", "Float64"},
		expressionCase{RunningDifference[int64](n), "runningDifference(n)", ""},
		expressionCase{RunningDifferenceStartingWithFirstValue[int64](n), "runningDifferenceStartingWithFirstValue(n)", ""},
		expressionCase{Neighbor(x, -1), "neighbor(x, -1)", "String"},
		expressionCase{Array(ckom.Literal(ckom.UInt8(), 1), ckom.Literal(ckom.UInt8(), 2)), "array(1, 2)", "Array(UInt8)"},
		expressionCase{ArrayAll(lam, a), "arrayAll((v) -> (v > {orm_param1:UInt8}), a)", "Bool"},
		expressionCase{ArrayExists(lam, a), "arrayExists((v) -> (v > {orm_param1:UInt8}), a)", "Bool"},
		expressionCase{ArrayCount(a), "arrayCount(a)", "UInt64"},
		expressionCase{ArrayFirst(lam, a), "arrayFirst((v) -> (v > {orm_param1:UInt8}), a)", "UInt8"},
		expressionCase{ArrayFirstIndex(lam, a), "arrayFirstIndex((v) -> (v > {orm_param1:UInt8}), a)", "UInt64"},
		expressionCase{ArrayLast(lam, a), "arrayLast((v) -> (v > {orm_param1:UInt8}), a)", "UInt8"},
		expressionCase{ArrayLastIndex(lam, a), "arrayLastIndex((v) -> (v > {orm_param1:UInt8}), a)", "UInt64"},
		expressionCase{ArrayMin(a), "arrayMin(a)", "UInt8"},
		expressionCase{ArrayMax(a), "arrayMax(a)", "UInt8"},
		expressionCase{ArraySum[uint64](a), "arraySum(a)", ""},
		expressionCase{ArrayAvg(a), "arrayAvg(a)", "Float64"},
		expressionCase{ArrayCompact(a), "arrayCompact(a)", "Array(UInt8)"},
		expressionCase{ArrayReverse(a), "arrayReverse(a)", "Array(UInt8)"},
		expressionCase{ArrayReverseSort(a), "arrayReverseSort(a)", "Array(UInt8)"},
		expressionCase{ArrayZip[ckom.Pair[uint8, uint8]](a, b), "arrayZip(a, b)", ""},
		expressionCase{ArrayUniq(a), "arrayUniq(a)", "UInt64"},
		expressionCase{ArrayShuffle(a, 1), "arrayShuffle(a, 1)", "Array(UInt8)"},
		expressionCase{ArrayRandomSample(a, 2), "arrayRandomSample(a, 2)", "Array(UInt8)"},
		expressionCase{ArrayResize(a, 5), "arrayResize(a, 5)", "Array(UInt8)"},
		expressionCase{ArrayPopBack(a), "arrayPopBack(a)", "Array(UInt8)"},
		expressionCase{ArrayPopFront(a), "arrayPopFront(a)", "Array(UInt8)"},
		expressionCase{ArrayPushBack(a, ckom.Literal(ckom.UInt8(), 9)), "arrayPushBack(a, 9)", "Array(UInt8)"},
		expressionCase{ArrayPushFront(a, ckom.Literal(ckom.UInt8(), 9)), "arrayPushFront(a, 9)", "Array(UInt8)"},
		expressionCase{ArrayEnumerate(a), "arrayEnumerate(a)", "Array(UInt64)"},
		expressionCase{ArrayEnumerateDense(a), "arrayEnumerateDense(a)", "Array(UInt64)"},
		expressionCase{ArrayEnumerateUniq(a), "arrayEnumerateUniq(a)", "Array(UInt64)"},
		expressionCase{ArrayDifference[int16](a), "arrayDifference(a)", ""},
		expressionCase{ArrayCumSum[uint64](a), "arrayCumSum(a)", ""},
		expressionCase{ArrayCumSumNonNegative[uint64](a), "arrayCumSumNonNegative(a)", ""},
		expressionCase{ArrayProduct(a), "arrayProduct(a)", "Float64"},
		expressionCase{ArrayIntersect(a, b), "arrayIntersect(a, b)", "Array(UInt8)"},
		expressionCase{ArraySymmetricDifference(a, b), "arraySymmetricDifference(a, b)", "Array(UInt8)"},
		expressionCase{ArrayFold(ckom.Lambda([]string{"acc", "v"}, ckom.Literal(ckom.UInt64(), 0)), a, ckom.Literal(ckom.UInt64(), 0)), "arrayFold((acc, v) -> 0, a, 0)", "UInt64"},
		expressionCase{ArrayReduce[uint64]("sum", a), "arrayReduce('sum', a)", ""},
		expressionCase{ArraySplit(lam, a), "arraySplit((v) -> (v > {orm_param1:UInt8}), a)", "Array(Array(UInt8))"},
		expressionCase{ArrayReverseSplit(lam, a), "arrayReverseSplit((v) -> (v > {orm_param1:UInt8}), a)", "Array(Array(UInt8))"},
		expressionCase{ArrayRotateLeft(a, 1), "arrayRotateLeft(a, 1)", "Array(UInt8)"},
		expressionCase{ArrayRotateRight(a, 1), "arrayRotateRight(a, 1)", "Array(UInt8)"},
		expressionCase{ArrayShiftLeft(a, 1), "arrayShiftLeft(a, 1)", "Array(UInt8)"},
		expressionCase{ArrayShiftRight(a, 1), "arrayShiftRight(a, 1)", "Array(UInt8)"},
		expressionCase{ArrayLevenshteinDistance(a, b), "arrayLevenshteinDistance(a, b)", "UInt64"},
		expressionCase{Range[uint64](1, 5, 2), "range(1, 5, 2)", ""},
		expressionCase{MapFromArrays(raw("ks", ckom.Array(ckom.String())), a), "mapFromArrays(ks, a)", ""},
		expressionCase{MapConcat(m, m), "mapConcat(m, m)", "Map(String, UInt8)"},
		expressionCase{MapUpdate(m, m), "mapUpdate(m, m)", "Map(String, UInt8)"},
		expressionCase{MapFilter(mapLam, m), "mapFilter((k, v) -> (v > {orm_param1:UInt8}), m)", "Map(String, UInt8)"},
		expressionCase{MapApply[string, uint8](mapLam, m), "mapApply((k, v) -> (v > {orm_param1:UInt8}), m)", ""},
		expressionCase{MapExists(mapLam, m), "mapExists((k, v) -> (v > {orm_param1:UInt8}), m)", "Bool"},
		expressionCase{MapAll(mapLam, m), "mapAll((k, v) -> (v > {orm_param1:UInt8}), m)", "Bool"},
		expressionCase{MapContainsKeyLike(m, "a%"), "mapContainsKeyLike(m, {orm_param1:String})", "Bool"},
		expressionCase{MapExtractKeyLike(m, "a%"), "mapExtractKeyLike(m, {orm_param1:String})", "Map(String, UInt8)"},
		expressionCase{TupleConcat[ckom.Pair[uint8, uint8]](Tuple2(n, n)), "tupleConcat(tuple(n, n))", ""},
		expressionCase{FlattenTuple[ckom.Pair[uint8, uint8]](Tuple2(n, n)), "flattenTuple(tuple(n, n))", ""},
		expressionCase{TupleNames(Tuple2(n, n)), "tupleNames(tuple(n, n))", "Array(String)"},
	)

	for _, tc := range []struct {
		tf   ckom.TableFunction
		want string
	}{
		{TableFn("numbers", ckom.LiteralAny(3)), "SELECT 1 FROM numbers(3)"},
		{NumbersMT(1, 5), "SELECT 1 FROM numbers_mt(1, 5)"},
		{Zeros(4), "SELECT 1 FROM zeros(4)"},
		{ZerosMT(4), "SELECT 1 FROM zeros_mt(4)"},
		{Primes(5), "SELECT 1 FROM primes(5)"},
		{GenerateSeries(1, 10, 2), "SELECT 1 FROM generateSeries(1, 10, 2)"},
		{GenerateRandom("a UInt32", 1), "SELECT 1 FROM generateRandom('a UInt32', 1)"},
		{Values("a UInt32", ckom.LiteralAny(1)), "SELECT 1 FROM values('a UInt32', 1)"},
		{NullTable("a UInt32"), "SELECT 1 FROM null('a UInt32')"},
		{ViewTable(ckom.Select(ckom.LiteralAny(1))), "SELECT 1 FROM view(SELECT 1)"},
		{ViewTable(ckom.Select(ckom.Param(ckom.UInt8(), 7))), "SELECT 1 FROM view(SELECT {orm_param1:UInt8})"},
		{Cluster("c", "db", "tbl"), "SELECT 1 FROM cluster('c', 'db', 'tbl')"},
		{ClusterAllReplicas("c", "db", "tbl"), "SELECT 1 FROM clusterAllReplicas('c', 'db', 'tbl')"},
		{Remote("localhost", "db", "tbl", "default"), "SELECT 1 FROM remote('localhost', 'db', 'tbl', 'default')"},
		{RemoteSecure("localhost", "db", "tbl"), "SELECT 1 FROM remoteSecure('localhost', 'db', 'tbl')"},
		{MergeTables("db", "^t_"), "SELECT 1 FROM merge('db', '^t_')"},
		{FormatTable("JSONEachRow", `{"a":1}`), "SELECT 1 FROM format('JSONEachRow', '{\"a\":1}')"},
		{FileTable("data.csv", "CSV"), "SELECT 1 FROM file('data.csv', 'CSV')"},
		{URLTable("https://example.com/a.csv", "CSV"), "SELECT 1 FROM url('https://example.com/a.csv', 'CSV')"},
		{DictionaryTable("dict"), "SELECT 1 FROM dictionary('dict')"},
		{InputTable("a UInt32"), "SELECT 1 FROM input('a UInt32')"},
	} {
		out, err := ckom.FromTableFn(tc.tf).Select(ckom.LiteralAny(1)).ToSQL()
		if err != nil || out.Statement != tc.want {
			t.Errorf("table fn = %q, err=%v, want %q", out.Statement, err, tc.want)
		}
	}
}
