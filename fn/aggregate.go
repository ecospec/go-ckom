// Package fn provides typed ClickHouse function expressions.
package fn

import (
	"fmt"
	"reflect"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func invalidExpr[T any](message string) ckom.Expr[T] {
	// JoinFragments records an invalid separator as a compilation error.
	return ckom.RawExpr[T](ckom.JoinFragments("fn: " + message))
}

func invalidWindow[T any](name, message string) ckom.WindowExpr[T] {
	return ckom.FuncWindowExpr[T](name, invalidExpr[any](message))
}

func storageType(x ckom.AnyExpr) ckom.TypeInfo {
	info, _ := ckom.ExprTypeInfo(x)
	return info.UnwrapStorage()
}

func arrayType(elem ckom.TypeInfo) ckom.TypeInfo {
	if !elem.Valid() {
		return ckom.TypeInfo{}
	}
	info, _ := ckom.ParseTypeInfo("Array(" + elem.String() + ")")
	return info
}

func window[T any](name string, info ckom.TypeInfo, args ...ckom.AnyExpr) ckom.WindowExpr[T] {
	return ckom.WithWindowType(ckom.FuncWindowExpr[T](name, args...), info)
}

// Count counts rows.
func Count() ckom.WindowExpr[uint64] { return window[uint64]("count", ckom.UInt64().TypeInfo()) }

// CountOf counts rows where x is non-NULL.
func CountOf[T any](x ckom.Expr[T]) ckom.WindowExpr[uint64] {
	return window[uint64]("count", ckom.UInt64().TypeInfo(), x)
}

// CountIf counts rows for which pred is true.
func CountIf(pred ckom.BoolExpr) ckom.WindowExpr[uint64] {
	return window[uint64]("countIf", ckom.UInt64().TypeInfo(), pred)
}

var wideNumericKinds = map[reflect.Type]string{
	reflect.TypeFor[cktype.Decimal]():  "Decimal",
	reflect.TypeFor[cktype.BFloat16](): "BFloat16",
	reflect.TypeFor[cktype.Int128]():   "Int128",
	reflect.TypeFor[cktype.Int256]():   "Int256",
	reflect.TypeFor[cktype.UInt128]():  "UInt128",
	reflect.TypeFor[cktype.UInt256]():  "UInt256",
}

var scalarNumericKinds = [...]string{
	reflect.Int:     "Int",
	reflect.Int8:    "Int8",
	reflect.Int16:   "Int16",
	reflect.Int32:   "Int32",
	reflect.Int64:   "Int64",
	reflect.Uint:    "UInt",
	reflect.Uint8:   "UInt8",
	reflect.Uint16:  "UInt16",
	reflect.Uint32:  "UInt32",
	reflect.Uint64:  "UInt64",
	reflect.Float32: "Float32",
	reflect.Float64: "Float64",
}

func numericKind[T any]() string {
	typ := reflect.TypeFor[T]()
	if kind, ok := wideNumericKinds[typ]; ok {
		return kind
	}
	if k := int(typ.Kind()); k < len(scalarNumericKinds) {
		return scalarNumericKinds[k]
	}
	return ""
}

func sumResult[R, T ckom.Numeric](input ckom.TypeInfo) (ckom.TypeInfo, error) {
	input = input.UnwrapValue()
	kind := input.Kind()
	if !input.Valid() {
		kind = numericKind[T]()
	}
	var result ckom.TypeInfo
	switch kind {
	case "Int", "Int8", "Int16", "Int32", "Int64":
		result = ckom.Int64().TypeInfo()
	case "UInt", "UInt8", "UInt16", "UInt32", "UInt64":
		result = ckom.UInt64().TypeInfo()
	case "Float32", "Float64", "BFloat16":
		result = ckom.Float64().TypeInfo()
	case "Int128":
		result = ckom.Int128().TypeInfo()
	case "Int256":
		result = ckom.Int256().TypeInfo()
	case "UInt128":
		result = ckom.UInt128().TypeInfo()
	case "UInt256":
		result = ckom.UInt256().TypeInfo()
	case "Decimal":
		if !input.Valid() {
			if numericKind[R]() != "Decimal" {
				return result, fmt.Errorf("sum result for Decimal is incompatible with Go type %s", reflect.TypeFor[R]())
			}
			return result, nil
		}
		result = ckom.Decimal(min(76, max(38, input.Precision())), input.Scale()).TypeInfo()
	default:
		return result, fmt.Errorf("sum requires a numeric ClickHouse type, got %s", kind)
	}
	if numericKind[R]() != result.Kind() {
		return ckom.TypeInfo{}, fmt.Errorf("sum result for %s is %s, incompatible with Go type %s", kind, result, reflect.TypeFor[R]())
	}
	return result, nil
}

func sum[R, T ckom.Numeric](name string, x ckom.Expr[T], extra ...ckom.AnyExpr) ckom.WindowExpr[R] {
	result, err := sumResult[R, T](storageType(x))
	if err != nil {
		return invalidWindow[R](name, err.Error())
	}
	if !result.Valid() {
		return invalidWindow[R](name, name+" requires Decimal type metadata for precision and scale")
	}
	w := window[R](name, result, append([]ckom.AnyExpr{x}, extra...)...)
	if result.Kind() == "Decimal" {
		return ckom.CastWindow(w, result)
	}
	return w
}

// Sum widens the input type. R must represent the widened ClickHouse result.
func Sum[R, T ckom.Numeric](x ckom.Expr[T]) ckom.WindowExpr[R] { return sum[R]("sum", x) }

// SumDecimal widens a typed Decimal while retaining its scale.
func SumDecimal(x ckom.Expr[cktype.Decimal]) ckom.WindowExpr[cktype.Decimal] {
	return Sum[cktype.Decimal](x)
}

// SumIf sums values for which pred is true, with the same type widening as Sum.
func SumIf[R, T ckom.Numeric](x ckom.Expr[T], pred ckom.BoolExpr) ckom.WindowExpr[R] {
	return sum[R]("sumIf", x, pred)
}

// SumIfDecimal sums matching Decimal values while retaining their scale.
func SumIfDecimal(x ckom.Expr[cktype.Decimal], pred ckom.BoolExpr) ckom.WindowExpr[cktype.Decimal] {
	return SumIf[cktype.Decimal](x, pred)
}

// Avg computes the arithmetic mean as a Float64.
func Avg[T ckom.Numeric](x ckom.Expr[T]) ckom.WindowExpr[float64] {
	return window[float64]("avg", ckom.Float64().TypeInfo(), x)
}

// Min returns the smallest value of x.
func Min[T any](x ckom.Expr[T]) ckom.WindowExpr[T] { return window[T]("min", storageType(x), x) }

// Max returns the largest value of x.
func Max[T any](x ckom.Expr[T]) ckom.WindowExpr[T] { return window[T]("max", storageType(x), x) }

func uniq(name string, args []ckom.AnyExpr) ckom.WindowExpr[uint64] {
	if len(args) == 0 {
		return invalidWindow[uint64](name, name+" requires at least one argument")
	}
	return window[uint64](name, ckom.UInt64().TypeInfo(), args...)
}

// Uniq estimates the number of distinct argument combinations.
func Uniq(args ...ckom.AnyExpr) ckom.WindowExpr[uint64] { return uniq("uniq", args) }

// UniqExact counts distinct argument combinations exactly.
func UniqExact(args ...ckom.AnyExpr) ckom.WindowExpr[uint64] { return uniq("uniqExact", args) }

// UniqCombined64 estimates the number of distinct argument combinations using 64-bit hashes.
func UniqCombined64(args ...ckom.AnyExpr) ckom.WindowExpr[uint64] {
	return uniq("uniqCombined64", args)
}

// ArgMax returns a value associated with the largest key.
func ArgMax[A, K any](value ckom.Expr[A], key ckom.Expr[K]) ckom.WindowExpr[A] {
	return window[A]("argMax", storageType(value), value, key)
}

// ArgMin returns a value associated with the smallest key.
func ArgMin[A, K any](value ckom.Expr[A], key ckom.Expr[K]) ckom.WindowExpr[A] {
	return window[A]("argMin", storageType(value), value, key)
}

func validLevel(level float64) bool { return level >= 0 && level <= 1 }

func quantileType[R any](input ckom.TypeInfo) ckom.TypeInfo {
	input = input.UnwrapValue()
	kind := numericKind[R]()
	if input.Valid() && (kind == "Decimal" && input.Kind() == "Decimal" || instantKind[R]() == input.Kind()) {
		return input
	}
	if kind != "" && kind != "Decimal" && (input.IsNumeric() || !input.Valid()) {
		return ckom.Float64().TypeInfo()
	}
	return ckom.TypeInfo{}
}

func levelParam(level float64) ckom.AnyExpr { return ckom.Literal(ckom.Float64(), level) }

// Quantile estimates a quantile at a level between 0 and 1, inclusive.
func Quantile[R, T any](level float64, x ckom.Expr[T]) ckom.WindowExpr[R] {
	if !validLevel(level) {
		return invalidWindow[R]("quantile", "quantile level must be finite and in [0, 1]")
	}
	w := ckom.ParametricWindowExpr[R]("quantile", []ckom.AnyExpr{levelParam(level)}, x)
	return ckom.WithWindowType(w, quantileType[R](storageType(x)))
}

// Quantiles estimates quantiles in the order of the supplied levels.
func Quantiles[R, T any](levels []float64, x ckom.Expr[T]) ckom.WindowExpr[[]R] {
	if len(levels) == 0 {
		return invalidWindow[[]R]("quantiles", "quantiles requires at least one level")
	}
	params := make([]ckom.AnyExpr, len(levels))
	for i, level := range levels {
		if !validLevel(level) {
			return invalidWindow[[]R]("quantiles", "quantiles levels must be finite and in [0, 1]")
		}
		params[i] = levelParam(level)
	}
	w := ckom.ParametricWindowExpr[[]R]("quantiles", params, x)
	return ckom.WithWindowType(w, arrayType(quantileType[R](storageType(x))))
}

// GroupArray collects non-NULL values into an array.
func GroupArray[T any](x ckom.Expr[T]) ckom.WindowExpr[[]T] {
	return window[[]T]("groupArray", arrayType(storageType(x).UnwrapValue()), x)
}

// GroupArrayLimit collects up to limit non-NULL values into an array.
func GroupArrayLimit[T any](limit uint64, x ckom.Expr[T]) ckom.WindowExpr[[]T] {
	if limit == 0 {
		return invalidWindow[[]T]("groupArray", "groupArray limit must be positive")
	}
	w := ckom.ParametricWindowExpr[[]T]("groupArray", []ckom.AnyExpr{ckom.Literal(ckom.UInt64(), limit)}, x)
	return ckom.WithWindowType(w, arrayType(storageType(x).UnwrapValue()))
}

// WindowFunnel returns the longest sequence of successive conditions matched within the time window.
func WindowFunnel(window uint64, timestamp ckom.AnyExpr, conds ...ckom.BoolExpr) ckom.WindowExpr[uint8] {
	if len(conds) == 0 {
		return invalidWindow[uint8]("windowFunnel", "windowFunnel requires at least one condition")
	}
	args := appendExprs([]ckom.AnyExpr{timestamp}, conds)
	w := ckom.ParametricWindowExpr[uint8]("windowFunnel", []ckom.AnyExpr{ckom.Literal(ckom.UInt64(), window)}, args...)
	return ckom.WithWindowType(w, ckom.UInt8().TypeInfo())
}

// Retention reports whether the first condition occurs and which other conditions co-occur with it in the group.
func Retention(conds ...ckom.BoolExpr) ckom.WindowExpr[[]uint8] {
	if len(conds) < 1 || len(conds) > 32 {
		return invalidWindow[[]uint8]("retention", "retention requires 1 to 32 conditions")
	}
	return window[[]uint8]("retention", ckom.Array(ckom.UInt8()).TypeInfo(), appendExprs(nil, conds)...)
}

func appendExprs[E ckom.AnyExpr](args []ckom.AnyExpr, more []E) []ckom.AnyExpr {
	for _, expr := range more {
		args = append(args, expr)
	}
	return args
}

// Any returns an arbitrary value encountered for x.
func Any[T any](x ckom.Expr[T]) ckom.WindowExpr[T] {
	return window[T]("any", storageType(x), x)
}

// AnyLast returns the last value encountered for x.
func AnyLast[T any](x ckom.Expr[T]) ckom.WindowExpr[T] {
	return window[T]("anyLast", storageType(x), x)
}

// AnyHeavy selects a frequently occurring value using the heavy hitters algorithm.
func AnyHeavy[T any](x ckom.Expr[T]) ckom.WindowExpr[T] {
	return window[T]("anyHeavy", storageType(x), x)
}

// CountDistinct counts distinct non-NULL values using COUNT(DISTINCT ...).
func CountDistinct(args ...ckom.AnyExpr) ckom.WindowExpr[uint64] {
	if len(args) == 0 {
		return invalidWindow[uint64]("count", "countDistinct requires at least one argument")
	}
	return ckom.WithWindowType(ckom.DistinctWindowExpr[uint64]("count", args...), ckom.UInt64().TypeInfo())
}

// UniqHLL12 estimates distinct argument combinations using HyperLogLog.
func UniqHLL12(args ...ckom.AnyExpr) ckom.WindowExpr[uint64] { return uniq("uniqHLL12", args) }

// UniqTheta estimates distinct argument combinations using Theta Sketch.
func UniqTheta(args ...ckom.AnyExpr) ckom.WindowExpr[uint64] { return uniq("uniqTheta", args) }

// SumKahan computes the sum using Kahan compensated summation.
func SumKahan[T ckom.Numeric](x ckom.Expr[T]) ckom.WindowExpr[float64] {
	sum := window[float64]("sumKahan", ckom.Float64().TypeInfo(), x)
	if isDecimal(x) {
		return ckom.CastWindow(sum, ckom.Float64().TypeInfo())
	}
	return sum
}

// SumWithOverflow sums values using the input type without widening.
func SumWithOverflow[T ckom.Numeric](x ckom.Expr[T]) ckom.WindowExpr[T] {
	return window[T]("sumWithOverflow", storageType(x), x)
}

func quantileByName[R, T any](name string, level float64, x ckom.Expr[T], extra ...ckom.AnyExpr) ckom.WindowExpr[R] {
	if !validLevel(level) {
		return invalidWindow[R](name, name+" level must be finite and in [0, 1]")
	}
	args := append([]ckom.AnyExpr{x}, extra...)
	w := ckom.ParametricWindowExpr[R](name, []ckom.AnyExpr{levelParam(level)}, args...)
	return ckom.WithWindowType(w, quantileType[R](storageType(x)))
}

// Median estimates the median (0.5 quantile) of x.
func Median[R, T any](x ckom.Expr[T]) ckom.WindowExpr[R] {
	return window[R]("median", quantileType[R](storageType(x)), x)
}

// MedianExact computes the exact median of x.
func MedianExact[R, T any](x ckom.Expr[T]) ckom.WindowExpr[R] {
	return window[R]("medianExact", quantileType[R](storageType(x)), x)
}

// MedianExactWeighted computes the exact weighted median of x.
func MedianExactWeighted[R, T any](x ckom.Expr[T], weight ckom.AnyExpr) ckom.WindowExpr[R] {
	return window[R]("medianExactWeighted", quantileType[R](storageType(x)), x, weight)
}

// MedianTDigest estimates the median using t-digest.
func MedianTDigest[R, T any](x ckom.Expr[T]) ckom.WindowExpr[R] {
	return window[R]("medianTDigest", quantileType[R](storageType(x)), x)
}

// QuantileExact computes the exact quantile at level.
func QuantileExact[R, T any](level float64, x ckom.Expr[T]) ckom.WindowExpr[R] {
	return quantileByName[R]("quantileExact", level, x)
}

// QuantileExactWeighted computes the exact weighted quantile at level.
func QuantileExactWeighted[R, T any](level float64, x ckom.Expr[T], weight ckom.AnyExpr) ckom.WindowExpr[R] {
	return quantileByName[R]("quantileExactWeighted", level, x, weight)
}

// QuantileTDigest estimates the quantile at level using t-digest.
func QuantileTDigest[R, T any](level float64, x ckom.Expr[T]) ckom.WindowExpr[R] {
	return quantileByName[R]("quantileTDigest", level, x)
}

// QuantileDD estimates the quantile at level using DDSketch with relativeAccuracy.
func QuantileDD[R, T any](relativeAccuracy, level float64, x ckom.Expr[T]) ckom.WindowExpr[R] {
	if !validLevel(level) {
		return invalidWindow[R]("quantileDD", "quantileDD level must be finite and in [0, 1]")
	}
	if !(relativeAccuracy > 0 && relativeAccuracy < 1) {
		return invalidWindow[R]("quantileDD", "quantileDD relativeAccuracy must be in (0, 1)")
	}
	w := ckom.ParametricWindowExpr[R]("quantileDD", []ckom.AnyExpr{levelParam(relativeAccuracy), levelParam(level)}, x)
	return ckom.WithWindowType(w, quantileType[R](storageType(x)))
}

// QuantileBFloat16 estimates the quantile at level using bfloat16 precision.
func QuantileBFloat16[R, T any](level float64, x ckom.Expr[T]) ckom.WindowExpr[R] {
	return quantileByName[R]("quantileBFloat16", level, x)
}

// StdDevPop computes the population standard deviation.
func StdDevPop[T ckom.Numeric](x ckom.Expr[T]) ckom.WindowExpr[float64] {
	return window[float64]("stddevPop", ckom.Float64().TypeInfo(), x)
}

// StdDevSamp computes the sample standard deviation.
func StdDevSamp[T ckom.Numeric](x ckom.Expr[T]) ckom.WindowExpr[float64] {
	return window[float64]("stddevSamp", ckom.Float64().TypeInfo(), x)
}

// VarPop computes the population variance.
func VarPop[T ckom.Numeric](x ckom.Expr[T]) ckom.WindowExpr[float64] {
	return window[float64]("varPop", ckom.Float64().TypeInfo(), x)
}

// VarSamp computes the sample variance.
func VarSamp[T ckom.Numeric](x ckom.Expr[T]) ckom.WindowExpr[float64] {
	return window[float64]("varSamp", ckom.Float64().TypeInfo(), x)
}

// CovarPop computes the population covariance.
func CovarPop[A, B ckom.Numeric](x ckom.Expr[A], y ckom.Expr[B]) ckom.WindowExpr[float64] {
	return window[float64]("covarPop", ckom.Float64().TypeInfo(), x, y)
}

// CovarSamp computes the sample covariance.
func CovarSamp[A, B ckom.Numeric](x ckom.Expr[A], y ckom.Expr[B]) ckom.WindowExpr[float64] {
	return window[float64]("covarSamp", ckom.Float64().TypeInfo(), x, y)
}

// Corr computes the Pearson correlation coefficient.
func Corr[A, B ckom.Numeric](x ckom.Expr[A], y ckom.Expr[B]) ckom.WindowExpr[float64] {
	return window[float64]("corr", ckom.Float64().TypeInfo(), x, y)
}

// SkewPop computes the population skewness.
func SkewPop[T ckom.Numeric](x ckom.Expr[T]) ckom.WindowExpr[float64] {
	return window[float64]("skewPop", ckom.Float64().TypeInfo(), x)
}

// SkewSamp computes the sample skewness.
func SkewSamp[T ckom.Numeric](x ckom.Expr[T]) ckom.WindowExpr[float64] {
	return window[float64]("skewSamp", ckom.Float64().TypeInfo(), x)
}

// KurtPop computes the population kurtosis.
func KurtPop[T ckom.Numeric](x ckom.Expr[T]) ckom.WindowExpr[float64] {
	return window[float64]("kurtPop", ckom.Float64().TypeInfo(), x)
}

// KurtSamp computes the sample kurtosis.
func KurtSamp[T ckom.Numeric](x ckom.Expr[T]) ckom.WindowExpr[float64] {
	return window[float64]("kurtSamp", ckom.Float64().TypeInfo(), x)
}

// Entropy computes the Shannon entropy of the distribution of values.
func Entropy(args ...ckom.AnyExpr) ckom.WindowExpr[float64] {
	if len(args) == 0 {
		return invalidWindow[float64]("entropy", "entropy requires at least one argument")
	}
	return window[float64]("entropy", ckom.Float64().TypeInfo(), args...)
}

// GroupArrayLast collects the last maxSize non-NULL values into an array.
func GroupArrayLast[T any](maxSize uint64, x ckom.Expr[T]) ckom.WindowExpr[[]T] {
	if maxSize == 0 {
		return invalidWindow[[]T]("groupArrayLast", "groupArrayLast maxSize must be positive")
	}
	w := ckom.ParametricWindowExpr[[]T]("groupArrayLast", []ckom.AnyExpr{ckom.Literal(ckom.UInt64(), maxSize)}, x)
	return ckom.WithWindowType(w, arrayType(storageType(x).UnwrapValue()))
}

// GroupArraySorted collects the smallest maxSize values into a sorted array.
func GroupArraySorted[T any](maxSize uint64, x ckom.Expr[T]) ckom.WindowExpr[[]T] {
	if maxSize == 0 {
		return invalidWindow[[]T]("groupArraySorted", "groupArraySorted maxSize must be positive")
	}
	w := ckom.ParametricWindowExpr[[]T]("groupArraySorted", []ckom.AnyExpr{ckom.Literal(ckom.UInt64(), maxSize)}, x)
	return ckom.WithWindowType(w, arrayType(storageType(x).UnwrapValue()))
}

// GroupArrayInsertAt inserts value x at position pos into a result array padded with defaultVal.
func GroupArrayInsertAt[T any](defaultVal ckom.Expr[T], size uint64, x ckom.Expr[T], pos ckom.AnyExpr) ckom.WindowExpr[[]T] {
	w := ckom.ParametricWindowExpr[[]T]("groupArrayInsertAt", []ckom.AnyExpr{defaultVal, ckom.Literal(ckom.UInt64(), size)}, x, pos)
	return ckom.WithWindowType(w, arrayType(storageType(x).UnwrapValue()))
}

// GroupUniqArray collects distinct non-NULL values into an array.
func GroupUniqArray[T any](x ckom.Expr[T]) ckom.WindowExpr[[]T] {
	return window[[]T]("groupUniqArray", arrayType(storageType(x).UnwrapValue()), x)
}

// GroupArrayIntersect computes the intersection of array values across rows.
func GroupArrayIntersect[T any](x ckom.Expr[[]T]) ckom.WindowExpr[[]T] {
	return window[[]T]("groupArrayIntersect", storageType(x), x)
}

// GroupBitAnd computes the bitwise AND across rows.
func GroupBitAnd[T ckom.Numeric](x ckom.Expr[T]) ckom.WindowExpr[T] {
	return window[T]("groupBitAnd", storageType(x), x)
}

// GroupBitOr computes the bitwise OR across rows.
func GroupBitOr[T ckom.Numeric](x ckom.Expr[T]) ckom.WindowExpr[T] {
	return window[T]("groupBitOr", storageType(x), x)
}

// GroupBitXor computes the bitwise XOR across rows.
func GroupBitXor[T ckom.Numeric](x ckom.Expr[T]) ckom.WindowExpr[T] {
	return window[T]("groupBitXor", storageType(x), x)
}

// GroupBitmapAnd computes the cardinality of the bitwise AND of Roaring bitmaps.
func GroupBitmapAnd(x ckom.AnyExpr) ckom.WindowExpr[uint64] {
	return window[uint64]("groupBitmapAnd", ckom.UInt64().TypeInfo(), x)
}

// GroupBitmapOr computes the cardinality of the bitwise OR of Roaring bitmaps.
func GroupBitmapOr(x ckom.AnyExpr) ckom.WindowExpr[uint64] {
	return window[uint64]("groupBitmapOr", ckom.UInt64().TypeInfo(), x)
}

// GroupBitmapXor computes the cardinality of the bitwise XOR of Roaring bitmaps.
func GroupBitmapXor(x ckom.AnyExpr) ckom.WindowExpr[uint64] {
	return window[uint64]("groupBitmapXor", ckom.UInt64().TypeInfo(), x)
}

// TopK returns an array of the approximately k most frequent values.
func TopK[T any](k uint64, x ckom.Expr[T], loadFactor ...uint64) ckom.WindowExpr[[]T] {
	if k == 0 {
		return invalidWindow[[]T]("topK", "topK k must be positive")
	}
	if len(loadFactor) > 1 {
		return invalidWindow[[]T]("topK", "topK accepts at most one loadFactor")
	}
	params := []ckom.AnyExpr{ckom.Literal(ckom.UInt64(), k)}
	if len(loadFactor) == 1 {
		params = append(params, ckom.Literal(ckom.UInt64(), loadFactor[0]))
	}
	w := ckom.ParametricWindowExpr[[]T]("topK", params, x)
	return ckom.WithWindowType(w, arrayType(storageType(x).UnwrapValue()))
}

// TopKWeighted returns an array of the approximately k values with highest cumulative weight.
func TopKWeighted[T any](k uint64, x ckom.Expr[T], weight ckom.AnyExpr) ckom.WindowExpr[[]T] {
	if k == 0 {
		return invalidWindow[[]T]("topKWeighted", "topKWeighted k must be positive")
	}
	w := ckom.ParametricWindowExpr[[]T]("topKWeighted", []ckom.AnyExpr{ckom.Literal(ckom.UInt64(), k)}, x, weight)
	return ckom.WithWindowType(w, arrayType(storageType(x).UnwrapValue()))
}

func approxTopType(itemType ckom.TypeInfo) ckom.TypeInfo {
	if !itemType.Valid() {
		return ckom.TypeInfo{}
	}
	dt, err := ckom.DataTypeFromInfo[any](itemType.UnwrapValue())
	if err != nil {
		return ckom.TypeInfo{}
	}
	return ckom.Array(ckom.Tuple3(dt, ckom.UInt64(), ckom.UInt64())).TypeInfo()
}

// ApproxTopK returns approximate (item, count, error) tuples for the top k frequent values.
func ApproxTopK[T any](k uint64, x ckom.Expr[T]) ckom.WindowExpr[[]ckom.Triple[T, uint64, uint64]] {
	if k == 0 {
		return invalidWindow[[]ckom.Triple[T, uint64, uint64]]("approx_top_k", "approx_top_k k must be positive")
	}
	w := ckom.ParametricWindowExpr[[]ckom.Triple[T, uint64, uint64]]("approx_top_k", []ckom.AnyExpr{ckom.Literal(ckom.UInt64(), k)}, x)
	return ckom.WithWindowType(w, approxTopType(storageType(x)))
}

// ApproxTopSum returns approximate (item, weightSum, error) tuples for the top k weighted values.
func ApproxTopSum[T any](k uint64, x ckom.Expr[T], weight ckom.AnyExpr) ckom.WindowExpr[[]ckom.Triple[T, uint64, uint64]] {
	if k == 0 {
		return invalidWindow[[]ckom.Triple[T, uint64, uint64]]("approx_top_sum", "approx_top_sum k must be positive")
	}
	w := ckom.ParametricWindowExpr[[]ckom.Triple[T, uint64, uint64]]("approx_top_sum", []ckom.AnyExpr{ckom.Literal(ckom.UInt64(), k)}, x, weight)
	return ckom.WithWindowType(w, approxTopType(storageType(x)))
}

// SimpleLinearRegression computes simple linear regression (k, b) parameters.
func SimpleLinearRegression(x, y ckom.AnyExpr) ckom.WindowExpr[ckom.Pair[float64, float64]] {
	return window[ckom.Pair[float64, float64]]("simpleLinearRegression", ckom.Tuple2(ckom.Float64(), ckom.Float64()).TypeInfo(), x, y)
}

// Histogram computes an adaptive histogram with up to bins bins.
func Histogram(bins uint64, x ckom.AnyExpr) ckom.WindowExpr[[]ckom.Triple[float64, float64, float64]] {
	if bins == 0 {
		return invalidWindow[[]ckom.Triple[float64, float64, float64]]("histogram", "histogram bins must be positive")
	}
	w := ckom.ParametricWindowExpr[[]ckom.Triple[float64, float64, float64]]("histogram", []ckom.AnyExpr{ckom.Literal(ckom.UInt64(), bins)}, x)
	return ckom.WithWindowType(w, arrayType(ckom.Tuple3(ckom.Float64(), ckom.Float64(), ckom.Float64()).TypeInfo()))
}

// SequenceMatch checks whether events match a regular expression pattern over conditions.
func SequenceMatch(pattern string, timestamp ckom.AnyExpr, conds ...ckom.BoolExpr) ckom.WindowExpr[bool] {
	if len(conds) == 0 {
		return invalidWindow[bool]("sequenceMatch", "sequenceMatch requires at least one condition")
	}
	args := appendExprs([]ckom.AnyExpr{timestamp}, conds)
	w := ckom.ParametricWindowExpr[bool]("sequenceMatch", []ckom.AnyExpr{ckom.Literal(ckom.String(), pattern)}, args...)
	return ckom.WithWindowType(w, ckom.Bool().TypeInfo())
}

// SequenceCount counts non-overlapping matches of a pattern over conditions.
func SequenceCount(pattern string, timestamp ckom.AnyExpr, conds ...ckom.BoolExpr) ckom.WindowExpr[uint64] {
	if len(conds) == 0 {
		return invalidWindow[uint64]("sequenceCount", "sequenceCount requires at least one condition")
	}
	args := appendExprs([]ckom.AnyExpr{timestamp}, conds)
	w := ckom.ParametricWindowExpr[uint64]("sequenceCount", []ckom.AnyExpr{ckom.Literal(ckom.String(), pattern)}, args...)
	return ckom.WithWindowType(w, ckom.UInt64().TypeInfo())
}

// DeltaSum sums positive differences between consecutive values.
func DeltaSum[T ckom.Numeric](x ckom.Expr[T]) ckom.WindowExpr[T] {
	return window[T]("deltaSum", storageType(x), x)
}

// DeltaSumTimestamp sums positive differences ordered by timestamp.
func DeltaSumTimestamp[T ckom.Numeric](x ckom.Expr[T], ts ckom.AnyExpr) ckom.WindowExpr[T] {
	return window[T]("deltaSumTimestamp", storageType(x), x, ts)
}
