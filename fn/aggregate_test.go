package fn

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

type expressionCase struct {
	expr ckom.AnyExpr
	sql  string
	typ  string
}

func checkExprs(t *testing.T, cases ...expressionCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.sql, func(t *testing.T) {
			out, err := ckom.Select(tc.expr).ToSQL()
			if err != nil {
				t.Fatal(err)
			}
			if out.Statement != "SELECT "+tc.sql {
				t.Errorf("SQL = %q, want %q", out.Statement, "SELECT "+tc.sql)
			}
			info, ok := ckom.ExprTypeInfo(tc.expr)
			if (tc.typ == "" && ok) || (tc.typ != "" && (!ok || info.String() != tc.typ)) {
				t.Errorf("type = %v (%t), want %q", info, ok, tc.typ)
			}
			if got := out.Metadata.Projections[0].Type; !got.Equal(info) {
				t.Errorf("projection type = %v, expression type = %v", got, info)
			}
		})
	}
}

func checkValidation(t *testing.T, err error, want string) {
	t.Helper()
	e, _ := ckom.AsClickHouseError(err)
	if !ckom.IsClickHouseError(err) || e.Kind != ckom.ErrorKindClientValidation || e.ExecutionState != ckom.ExecutionStateNotSent ||
		!strings.Contains(err.Error(), want) {
		t.Fatalf("expected not-sent validation error containing %q, got %v", want, err)
	}
}

func invalid(t *testing.T, expr ckom.AnyExpr, want string) {
	t.Helper()
	_, err := ckom.Select(expr).ToSQL()
	checkValidation(t, err, want)
}

func raw[T any](sql string, typ ...ckom.DataType[T]) ckom.Expr[T] {
	return ckom.RawExpr(ckom.RawFragment(sql), typ...)
}

func parseType[T any](t *testing.T, decl string) ckom.DataType[T] {
	t.Helper()
	info, err := ckom.ParseTypeInfo(decl)
	if err != nil {
		t.Fatal(err)
	}
	typ, err := ckom.DataTypeFromInfo[T](info)
	if err != nil {
		t.Fatal(err)
	}
	return typ
}

func TestAggregates(t *testing.T) {
	x := raw("x", ckom.LowCardinality(ckom.UInt32()))
	s := raw("s", ckom.LowCardinality(ckom.String()))
	p := ckom.Literal(ckom.Bool(), true)
	n := raw("n", ckom.LowCardinality(ckom.Nullable(ckom.String())))
	checkExprs(t,
		expressionCase{Count(), "count()", "UInt64"},
		expressionCase{CountOf(n), "count(n)", "UInt64"},
		expressionCase{CountIf(p), "countIf(true)", "UInt64"},
		expressionCase{Sum[uint64](x), "sum(x)", "UInt64"},
		expressionCase{SumIf[uint64](x, p), "sumIf(x, true)", "UInt64"},
		expressionCase{Avg(x), "avg(x)", "Float64"},
		expressionCase{Min(n), "min(n)", "Nullable(String)"},
		expressionCase{Max(s), "max(s)", "String"},
		expressionCase{Uniq(x, s), "uniq(x, s)", "UInt64"},
		expressionCase{UniqExact(x), "uniqExact(x)", "UInt64"},
		expressionCase{UniqCombined64(s), "uniqCombined64(s)", "UInt64"},
		expressionCase{ArgMax(s, x), "argMax(s, x)", "String"},
		expressionCase{ArgMin(n, x), "argMin(n, x)", "Nullable(String)"},
		expressionCase{GroupArray(n), "groupArray(n)", "Array(String)"},
		expressionCase{GroupArray(raw[any]("opaque")), "groupArray(opaque)", ""},
		expressionCase{GroupArrayLimit(5, s), "groupArray(5)(s)", "Array(String)"},
		expressionCase{WindowFunnel(60, x, p, p), "windowFunnel(60)(x, true, true)", "UInt8"},
		expressionCase{Retention(p, p), "retention(true, true)", "Array(UInt8)"},
	)
	for _, e := range []ckom.AnyExpr{Uniq(), UniqExact(), UniqCombined64(), WindowFunnel(1, x), Retention(), Retention(make([]ckom.BoolExpr, 33)...)} {
		invalid(t, e, "requires")
	}
	invalid(t, GroupArrayLimit(0, x), "limit must be positive")
	all := make([]ckom.BoolExpr, 32)
	for i := range all {
		all[i] = p
	}
	checkExprs(t, expressionCase{Retention(all...), "retention(" + strings.Repeat("true, ", 31) + "true)", "Array(UInt8)"})
}

func TestSumWidening(t *testing.T) {
	type namedInt64 int64
	checkExprs(t,
		expressionCase{Sum[int64](raw[int]("v")), "sum(v)", "Int64"},
		expressionCase{Sum[namedInt64](raw[int8]("v")), "sum(v)", "Int64"},
		expressionCase{Sum[int64](raw[int16]("v")), "sum(v)", "Int64"},
		expressionCase{Sum[int64](raw[int32]("v")), "sum(v)", "Int64"},
		expressionCase{Sum[int64](raw[int64]("v")), "sum(v)", "Int64"},
		expressionCase{Sum[uint64](raw[uint]("v")), "sum(v)", "UInt64"},
		expressionCase{Sum[uint64](raw[uint8]("v")), "sum(v)", "UInt64"},
		expressionCase{Sum[uint64](raw[uint16]("v")), "sum(v)", "UInt64"},
		expressionCase{Sum[uint64](raw[uint32]("v")), "sum(v)", "UInt64"},
		expressionCase{Sum[uint64](raw[uint64]("v")), "sum(v)", "UInt64"},
		expressionCase{Sum[float64](raw[float32]("v")), "sum(v)", "Float64"},
		expressionCase{Sum[float64](raw[float64]("v")), "sum(v)", "Float64"},
		expressionCase{Sum[float64](raw[cktype.BFloat16]("v")), "sum(v)", "Float64"},
		expressionCase{Sum[cktype.Int128](raw("v", ckom.Int128())), "sum(v)", "Int128"},
		expressionCase{Sum[cktype.Int256](raw("v", ckom.Int256())), "sum(v)", "Int256"},
		expressionCase{Sum[cktype.UInt128](raw("v", ckom.UInt128())), "sum(v)", "UInt128"},
		expressionCase{Sum[cktype.UInt256](raw("v", ckom.UInt256())), "sum(v)", "UInt256"},
		expressionCase{Sum[int64](raw("v", parseType[int64](t, "SimpleAggregateFunction(sum, Int32)"))), "sum(v)", "Int64"},
		expressionCase{Sum[uint64](raw("v", parseType[int64](t, "Nullable(UInt32)"))), "sum(v)", "UInt64"},
	)
	invalid(t, Sum[int32](raw("x", ckom.Int32())), "incompatible")
	invalid(t, SumIf[uint64](raw("x", ckom.Int8()), ckom.Literal(ckom.Bool(), true)), "incompatible")
	invalid(t, Sum[int64](raw("x", parseType[int64](t, "String"))), "numeric ClickHouse type")
	invalid(t, SumDecimal(raw[cktype.Decimal]("x")), "requires Decimal type metadata")
	invalid(t, Sum[float64](raw("x", ckom.Decimal32(2))), "incompatible")
	invalid(t, Sum[float64](raw[cktype.Decimal]("x")), "incompatible")
}

func TestDecimalSumAndWindowCast(t *testing.T) {
	pred := raw("p", ckom.Bool())
	for _, tc := range []struct {
		typ  ckom.DataType[cktype.Decimal]
		want string
	}{
		{ckom.Decimal32(3), "Decimal(38, 3)"},
		{ckom.Decimal(10, 2), "Decimal(38, 2)"},
		{ckom.Decimal(50, 4), "Decimal(50, 4)"},
		{ckom.Decimal256(5), "Decimal(76, 5)"},
		{parseType[cktype.Decimal](t, "LowCardinality(Nullable(Decimal32(2)))"), "Decimal(38, 2)"},
	} {
		t.Run(tc.typ.String(), func(t *testing.T) {
			x := raw("amount", tc.typ)
			spec := Window(nil, PartitionBy(raw("key", ckom.String())), OrderBy(ckom.Desc(raw("ts", ckom.UInt64()))),
				Frame(ckom.RowsBetween(ckom.UnboundedPreceding(), ckom.CurrentRow())))
			checkExprs(t,
				expressionCase{SumDecimal(x), "CAST(sum(amount) AS " + tc.want + ")", tc.want},
				expressionCase{SumIfDecimal(x, pred), "CAST(sumIf(amount, p) AS " + tc.want + ")", tc.want},
				expressionCase{Over(SumDecimal(x), spec), "CAST(sum(amount) OVER (PARTITION BY key ORDER BY ts DESC ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS " + tc.want + ")", tc.want},
				expressionCase{Over(SumIfDecimal(x, pred)), "CAST(sumIf(amount, p) OVER () AS " + tc.want + ")", tc.want},
			)
		})
	}
}

func TestQuantiles(t *testing.T) {
	x := raw("x", ckom.UInt32())
	date := raw("d", ckom.Date())
	datetime := raw("dt", ckom.DateTime("UTC"))
	decimal := raw("n", ckom.Decimal64(3))
	checkExprs(t,
		expressionCase{Quantile[float64](0.5, x), "quantile(0.5)(x)", "Float64"},
		expressionCase{Quantile[uint64](0.5, x), "quantile(0.5)(x)", "Float64"},
		expressionCase{Quantiles[float64]([]float64{0, 0.25, 1}, x), "quantiles(0.0, 0.25, 1.0)(x)", "Array(Float64)"},
		expressionCase{Quantile[cktype.Date](0.75, date), "quantile(0.75)(d)", "Date"},
		expressionCase{Quantile[time.Time](0.5, datetime), "quantile(0.5)(dt)", datetimeType("UTC")},
		expressionCase{Quantiles[cktype.Decimal]([]float64{0.5}, decimal), "quantiles(0.5)(n)", "Array(Decimal64(3))"},
		expressionCase{Quantile[float64](0.5, date), "quantile(0.5)(d)", ""},
		expressionCase{Quantile[string](0.5, x), "quantile(0.5)(x)", ""},
	)
	for _, level := range []float64{-0.01, 1.01, math.NaN(), math.Inf(-1), math.Inf(1)} {
		t.Run(fmt.Sprint(level), func(t *testing.T) {
			invalid(t, Quantile[float64](level, x), "finite")
			invalid(t, Quantiles[float64]([]float64{0.5, level}, x), "finite")
		})
	}
	invalid(t, Quantiles[float64](nil, x), "at least one level")
}

func datetimeType(zone string) string { return ckom.DateTime(zone).String() }

func TestAggregateStateCombinators(t *testing.T) {
	x := raw("x", ckom.UInt8())
	s := raw("s", ckom.LowCardinality(ckom.String()))
	d := raw("d", ckom.Decimal(50, 4))
	sumState := SumState[uint64](x)
	sumDecimal := SumState[cktype.Decimal](d)
	countState := CountOfState(s)
	avgState, minState, maxState := AvgState(x), MinState(s), MaxState(x)
	uniqState, argMaxState := UniqState(s, x), ArgMaxState(s, x)
	quantile := QuantileState[float64](0.5, x)
	equivalent := raw("state", ckom.AggregateFunction[float64]("quantile(0.50)", ckom.UInt8()))
	checkExprs(t,
		expressionCase{sumState, "sumState(x)", "AggregateFunction(sum, UInt8)"},
		expressionCase{SumMerge(sumState), "sumMerge(sumState(x))", "UInt64"},
		expressionCase{SumMergeState(sumState), "sumMergeState(sumState(x))", "AggregateFunction(sum, UInt8)"},
		expressionCase{sumDecimal, "sumState(d)", "AggregateFunction(sum, Decimal(50, 4))"},
		expressionCase{SumMerge(sumDecimal), "sumMerge(sumState(d))", "Decimal(50, 4)"},
		expressionCase{SumMerge(raw[cktype.AggState[cktype.Decimal]]("opaque")), "sumMerge(opaque)", ""},
		expressionCase{SumMerge(raw[cktype.AggState[int64]]("opaque")), "sumMerge(opaque)", "Int64"},
		expressionCase{CountState(), "countState()", "AggregateFunction(count)"},
		expressionCase{CountMerge(CountState()), "countMerge(countState())", "UInt64"},
		expressionCase{countState, "countState(s)", "AggregateFunction(count, String)"},
		expressionCase{CountMerge(countState), "countMerge(countState(s))", "UInt64"},
		expressionCase{CountMergeState(countState), "countMergeState(countState(s))", "AggregateFunction(count, String)"},
		expressionCase{avgState, "avgState(x)", "AggregateFunction(avg, UInt8)"},
		expressionCase{AvgMerge(avgState), "avgMerge(avgState(x))", "Float64"},
		expressionCase{AvgMergeState(avgState), "avgMergeState(avgState(x))", "AggregateFunction(avg, UInt8)"},
		expressionCase{minState, "minState(s)", "AggregateFunction(min, String)"},
		expressionCase{MinMerge(minState), "minMerge(minState(s))", "String"},
		expressionCase{MinMergeState(minState), "minMergeState(minState(s))", "AggregateFunction(min, String)"},
		expressionCase{maxState, "maxState(x)", "AggregateFunction(max, UInt8)"},
		expressionCase{MaxMerge(maxState), "maxMerge(maxState(x))", "UInt8"},
		expressionCase{MaxMergeState(maxState), "maxMergeState(maxState(x))", "AggregateFunction(max, UInt8)"},
		expressionCase{uniqState, "uniqState(s, x)", "AggregateFunction(uniq, String, UInt8)"},
		expressionCase{UniqMerge(uniqState), "uniqMerge(uniqState(s, x))", "UInt64"},
		expressionCase{UniqMergeState(uniqState), "uniqMergeState(uniqState(s, x))", "AggregateFunction(uniq, String, UInt8)"},
		expressionCase{argMaxState, "argMaxState(s, x)", "AggregateFunction(argMax, String, UInt8)"},
		expressionCase{ArgMaxMerge(argMaxState), "argMaxMerge(argMaxState(s, x))", "String"},
		expressionCase{quantile, "quantileState(0.5)(x)", "AggregateFunction(quantile(0.5), UInt8)"},
		expressionCase{QuantileMerge(0.5, quantile), "quantileMerge(0.5)(quantileState(0.5)(x))", "Float64"},
		expressionCase{QuantileMerge(0.5, equivalent), "quantileMerge(0.5)(state)", "Float64"},
		expressionCase{QuantileMerge(0.5, raw[cktype.AggState[float64]]("opaque")), "quantileMerge(0.5)(opaque)", "Float64"},
		expressionCase{QuantileMerge(0.5, QuantileState[cktype.Decimal](0.5, d)), "quantileMerge(0.5)(quantileState(0.5)(d))", "Decimal(50, 4)"},
		expressionCase{SumState[uint64](raw[uint8]("opaque")), "sumState(opaque)", ""},
		expressionCase{SumState[cktype.Decimal](raw[cktype.Decimal]("opaque")), "sumState(opaque)", ""},
	)
	wordState := raw("state", ckom.AggregateFunction[uint64]("argMax", ckom.UInt64(), ckom.UInt8()))
	for _, e := range []ckom.AnyExpr{SumMerge(wordState), SumMergeState(wordState), CountMerge(wordState), CountMergeState(wordState), UniqMerge(wordState), UniqMergeState(wordState)} {
		invalid(t, e, "aggregate state")
	}
	invalid(t, MinMerge(MaxState(s)), "expected min")
	wrongResult := raw("state", ckom.AggregateFunction[uint32]("sum", ckom.UInt8()))
	invalid(t, SumMerge(wrongResult), "incompatible")
	invalid(t, SumState[int64](x), "incompatible")
	invalid(t, UniqState(), "at least one")
	invalid(t, QuantileState[float64](math.NaN(), x), "finite")
	invalid(t, QuantileMerge(math.Inf(1), quantile), "finite")
	invalid(t, QuantileMerge(0.75, quantile), "expected quantile")
}

func TestCombinatorsAndExtendedAggregates(t *testing.T) {
	x := raw("x", ckom.UInt8())
	y := raw("y", ckom.Float64())
	arr := raw("arr", ckom.Array(ckom.UInt8()))
	s := raw("s", ckom.String())
	p := raw("p", ckom.Bool())
	ts := raw("ts", ckom.UInt64())

	sumSt := CombineState[uint64]("sum", x)
	checkExprs(t,
		expressionCase{CombineIf[uint64]("sum", p, x), "sumIf(x, p)", ""},
		expressionCase{sumSt, "sumState(x)", "AggregateFunction(sum, UInt8)"},
		expressionCase{CombineMerge("sum", sumSt), "sumMerge(sumState(x))", ""},
		expressionCase{CombineMergeState("sum", sumSt), "sumMergeState(sumState(x))", "AggregateFunction(sum, UInt8)"},
		expressionCase{CombineForEach[uint64]("sum", arr), "sumForEach(arr)", ""},
		expressionCase{CombineOrDefault[uint64]("sum", x), "sumOrDefault(x)", ""},
		expressionCase{CombineOrNull[uint64]("sum", x), "sumOrNull(x)", ""},
		expressionCase{CombineArgMin[uint64]("sum", x, y), "sumArgMin(x, y)", ""},
		expressionCase{CombineArgMax[uint64]("sum", x, y), "sumArgMax(x, y)", ""},
		expressionCase{CombineDistinct[uint64]("sum", x), "sumDistinct(x)", ""},
		expressionCase{CombineResample[uint64]("sum", ckom.LiteralAny(0), ckom.LiteralAny(10), ckom.LiteralAny(2), x, ts), "sumResample(0, 10, 2)(x, ts)", ""},
		expressionCase{CombineSimpleState[uint64]("sum", x), "sumSimpleState(x)", ""},
		expressionCase{CombineArray[uint64]("sum", arr), "sumArray(arr)", ""},
		expressionCase{AggFilter(Count(), p), "count() FILTER (WHERE p)", "UInt64"},
		expressionCase{Over(AggFilter(Sum[uint64](x), p), Window(PartitionBy(s))), "sum(x) FILTER (WHERE p) OVER (PARTITION BY s)", "UInt64"},
		expressionCase{Any(x), "any(x)", "UInt8"},
		expressionCase{AnyLast(x), "anyLast(x)", "UInt8"},
		expressionCase{AnyHeavy(x), "anyHeavy(x)", "UInt8"},
		expressionCase{CountDistinct(x, s), "count(DISTINCT x, s)", "UInt64"},
		expressionCase{UniqHLL12(x), "uniqHLL12(x)", "UInt64"},
		expressionCase{UniqTheta(x), "uniqTheta(x)", "UInt64"},
		expressionCase{SumKahan(x), "sumKahan(x)", "Float64"},
		expressionCase{SumKahan(raw("d", ckom.Decimal(18, 4))), "CAST(sumKahan(d) AS Float64)", "Float64"},
		expressionCase{SumWithOverflow(x), "sumWithOverflow(x)", "UInt8"},
		expressionCase{Median[float64](x), "median(x)", "Float64"},
		expressionCase{MedianExact[float64](x), "medianExact(x)", "Float64"},
		expressionCase{MedianExactWeighted[float64](x, y), "medianExactWeighted(x, y)", "Float64"},
		expressionCase{MedianTDigest[float64](x), "medianTDigest(x)", "Float64"},
		expressionCase{QuantileExact[float64](0.9, x), "quantileExact(0.9)(x)", "Float64"},
		expressionCase{QuantileExactWeighted[float64](0.9, x, y), "quantileExactWeighted(0.9)(x, y)", "Float64"},
		expressionCase{QuantileTDigest[float64](0.9, x), "quantileTDigest(0.9)(x)", "Float64"},
		expressionCase{QuantileDD[float64](0.01, 0.9, x), "quantileDD(0.01, 0.9)(x)", "Float64"},
		expressionCase{QuantileBFloat16[float64](0.9, x), "quantileBFloat16(0.9)(x)", "Float64"},
		expressionCase{StdDevPop(x), "stddevPop(x)", "Float64"},
		expressionCase{StdDevSamp(x), "stddevSamp(x)", "Float64"},
		expressionCase{VarPop(x), "varPop(x)", "Float64"},
		expressionCase{VarSamp(x), "varSamp(x)", "Float64"},
		expressionCase{CovarPop(x, y), "covarPop(x, y)", "Float64"},
		expressionCase{CovarSamp(x, y), "covarSamp(x, y)", "Float64"},
		expressionCase{Corr(x, y), "corr(x, y)", "Float64"},
		expressionCase{SkewPop(x), "skewPop(x)", "Float64"},
		expressionCase{SkewSamp(x), "skewSamp(x)", "Float64"},
		expressionCase{KurtPop(x), "kurtPop(x)", "Float64"},
		expressionCase{KurtSamp(x), "kurtSamp(x)", "Float64"},
		expressionCase{Entropy(x), "entropy(x)", "Float64"},
		expressionCase{GroupArrayLast(5, x), "groupArrayLast(5)(x)", "Array(UInt8)"},
		expressionCase{GroupArraySorted(5, x), "groupArraySorted(5)(x)", "Array(UInt8)"},
		expressionCase{GroupArrayInsertAt(ckom.Literal(ckom.UInt8(), 0), 4, x, ts), "groupArrayInsertAt(0, 4)(x, ts)", "Array(UInt8)"},
		expressionCase{GroupUniqArray(x), "groupUniqArray(x)", "Array(UInt8)"},
		expressionCase{GroupArrayIntersect(arr), "groupArrayIntersect(arr)", "Array(UInt8)"},
		expressionCase{GroupBitAnd(x), "groupBitAnd(x)", "UInt8"},
		expressionCase{GroupBitOr(x), "groupBitOr(x)", "UInt8"},
		expressionCase{GroupBitXor(x), "groupBitXor(x)", "UInt8"},
		expressionCase{GroupBitmapAnd(x), "groupBitmapAnd(x)", "UInt64"},
		expressionCase{GroupBitmapOr(x), "groupBitmapOr(x)", "UInt64"},
		expressionCase{GroupBitmapXor(x), "groupBitmapXor(x)", "UInt64"},
		expressionCase{TopK(3, s), "topK(3)(s)", "Array(String)"},
		expressionCase{TopK(3, s, 5), "topK(3, 5)(s)", "Array(String)"},
		expressionCase{TopKWeighted(3, s, y), "topKWeighted(3)(s, y)", "Array(String)"},
		expressionCase{ApproxTopK(3, s), "approx_top_k(3)(s)", "Array(Tuple(String, UInt64, UInt64))"},
		expressionCase{ApproxTopSum(3, s, y), "approx_top_sum(3)(s, y)", "Array(Tuple(String, UInt64, UInt64))"},
		expressionCase{ApproxTopK(3, raw[string]("opaque")), "approx_top_k(3)(opaque)", ""},
		expressionCase{SimpleLinearRegression(x, y), "simpleLinearRegression(x, y)", "Tuple(Float64, Float64)"},
		expressionCase{Histogram(10, x), "histogram(10)(x)", "Array(Tuple(Float64, Float64, Float64))"},
		expressionCase{SequenceMatch("(?1).*(?2)", ts, p, p), "sequenceMatch('(?1).*(?2)')(ts, p, p)", "Bool"},
		expressionCase{SequenceCount("(?1).*(?2)", ts, p, p), "sequenceCount('(?1).*(?2)')(ts, p, p)", "UInt64"},
		expressionCase{DeltaSum(x), "deltaSum(x)", "UInt8"},
		expressionCase{DeltaSumTimestamp(x, ts), "deltaSumTimestamp(x, ts)", "UInt8"},
	)

	for _, e := range []ckom.AnyExpr{
		CombineIf[uint64]("", p, x),
		CombineState[uint64]("", x),
		CombineMerge("", sumSt),
		CombineMerge("avg", sumSt),
		CombineMergeState("", sumSt),
		CombineForEach[uint64]("sum"),
		CombineOrDefault[uint64]("", x),
		CombineOrNull[uint64]("", x),
		CombineArgMin[uint64]("sum"),
		CombineArgMax[uint64]("sum"),
		CombineDistinct[uint64]("sum"),
		CombineResample[uint64]("sum", x, x, x),
		CombineSimpleState[uint64]("", x),
		CombineArray[uint64]("sum"),
		CountDistinct(),
		QuantileDD[float64](0, 0.5, x),
		QuantileDD[float64](0.1, 1.5, x),
		Entropy(),
		GroupArrayLast(0, x),
		GroupArraySorted(0, x),
		TopK(0, s),
		TopK(3, s, 5, 6),
		TopKWeighted(0, s, y),
		ApproxTopK(0, s),
		ApproxTopSum(0, s, y),
		Histogram(0, x),
		SequenceMatch("(?1)", ts),
		SequenceCount("(?1)", ts),
	} {
		if _, err := ckom.Select(e).ToSQL(); err == nil {
			t.Errorf("expected validation error for %+v", e)
		}
	}
}
