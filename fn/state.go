package fn

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func stateType[T any](signature string, args []ckom.AnyExpr) ckom.TypeInfo {
	if len(args) == 0 {
		return ckom.TypeInfo{}
	}
	types := make([]ckom.AnyDataType, len(args))
	for i, arg := range args {
		typ, err := ckom.DataTypeFromInfo[any](storageType(arg))
		if err != nil {
			return ckom.TypeInfo{}
		}
		types[i] = typ
	}
	return ckom.AggregateFunction[T](signature, types...).TypeInfo()
}

func state[T any](name string, args ...ckom.AnyExpr) ckom.Expr[cktype.AggState[T]] {
	return ckom.TypedFuncExpr[cktype.AggState[T]](name+"State", stateType[T](name, args), args...)
}

func mergeType(x ckom.AnyExpr, signature string) (ckom.TypeInfo, error) {
	info := storageType(x).UnwrapValue()
	if actual := info.AggFunc(); actual != "" && actual != signature {
		return ckom.TypeInfo{}, fmt.Errorf("expected %s aggregate state, got %s", signature, actual)
	}
	return info, nil
}

func firstAggArg(info ckom.TypeInfo) ckom.TypeInfo {
	if args := info.AggArgs(); len(args) != 0 {
		return args[0]
	}
	return ckom.TypeInfo{}
}

func merge[T any](name string, x ckom.Expr[cktype.AggState[T]], result ckom.TypeInfo) ckom.WindowExpr[T] {
	info, err := mergeType(x, name)
	if err != nil {
		return invalidWindow[T](name+"Merge", err.Error())
	}
	if !result.Valid() {
		result = firstAggArg(info).UnwrapStorage()
	}
	return window[T](name+"Merge", result, x)
}

func mergeState[T any](name string, x ckom.Expr[cktype.AggState[T]]) ckom.Expr[cktype.AggState[T]] {
	if _, err := mergeType(x, name); err != nil {
		return invalidExpr[cktype.AggState[T]](err.Error())
	}
	info, _ := ckom.ExprTypeInfo(x)
	return ckom.TypedFuncExpr[cktype.AggState[T]](name+"MergeState", info, x)
}

// SumState builds a partial sum state. R is the widened sum result type.
func SumState[R, T ckom.Numeric](x ckom.Expr[T]) ckom.Expr[cktype.AggState[R]] {
	if _, err := sumResult[R, T](storageType(x)); err != nil {
		return invalidExpr[cktype.AggState[R]](err.Error())
	}
	return state[R]("sum", x)
}

// SumMerge merges partial sum states and returns the final sum.
func SumMerge[T ckom.Numeric](x ckom.Expr[cktype.AggState[T]]) ckom.WindowExpr[T] {
	info, err := mergeType(x, "sum")
	if err != nil {
		return invalidWindow[T]("sumMerge", err.Error())
	}
	result, err := sumResult[T, T](firstAggArg(info))
	if err != nil {
		return invalidWindow[T]("sumMerge", err.Error())
	}
	return window[T]("sumMerge", result, x)
}

// SumMergeState combines partial sum states into another sum state.
func SumMergeState[T ckom.Numeric](x ckom.Expr[cktype.AggState[T]]) ckom.Expr[cktype.AggState[T]] {
	return mergeState("sum", x)
}

// CountState builds a partial row count state.
func CountState() ckom.Expr[cktype.AggState[uint64]] { return state[uint64]("count") }

// CountOfState builds a partial count state for non-NULL values of x.
func CountOfState[T any](x ckom.Expr[T]) ckom.Expr[cktype.AggState[uint64]] {
	return state[uint64]("count", x)
}

// CountMerge merges partial count states and returns the final count.
func CountMerge(x ckom.Expr[cktype.AggState[uint64]]) ckom.WindowExpr[uint64] {
	return merge("count", x, ckom.UInt64().TypeInfo())
}

// CountMergeState combines partial count states into another count state.
func CountMergeState(x ckom.Expr[cktype.AggState[uint64]]) ckom.Expr[cktype.AggState[uint64]] {
	return mergeState("count", x)
}

// AvgState builds a partial arithmetic mean state.
func AvgState[T ckom.Numeric](x ckom.Expr[T]) ckom.Expr[cktype.AggState[float64]] {
	return state[float64]("avg", x)
}

// AvgMerge merges partial average states and returns the final mean.
func AvgMerge(x ckom.Expr[cktype.AggState[float64]]) ckom.WindowExpr[float64] {
	return merge("avg", x, ckom.Float64().TypeInfo())
}

// AvgMergeState combines partial average states into another average state.
func AvgMergeState(x ckom.Expr[cktype.AggState[float64]]) ckom.Expr[cktype.AggState[float64]] {
	return mergeState("avg", x)
}

// MinState builds a partial minimum state.
func MinState[T any](x ckom.Expr[T]) ckom.Expr[cktype.AggState[T]] { return state[T]("min", x) }

// MinMerge merges partial minimum states and returns the smallest value.
func MinMerge[T any](x ckom.Expr[cktype.AggState[T]]) ckom.WindowExpr[T] {
	return merge("min", x, ckom.TypeInfo{})
}

// MinMergeState combines partial minimum states into another minimum state.
func MinMergeState[T any](x ckom.Expr[cktype.AggState[T]]) ckom.Expr[cktype.AggState[T]] {
	return mergeState("min", x)
}

// MaxState builds a partial maximum state.
func MaxState[T any](x ckom.Expr[T]) ckom.Expr[cktype.AggState[T]] { return state[T]("max", x) }

// MaxMerge merges partial maximum states and returns the largest value.
func MaxMerge[T any](x ckom.Expr[cktype.AggState[T]]) ckom.WindowExpr[T] {
	return merge("max", x, ckom.TypeInfo{})
}

// MaxMergeState combines partial maximum states into another maximum state.
func MaxMergeState[T any](x ckom.Expr[cktype.AggState[T]]) ckom.Expr[cktype.AggState[T]] {
	return mergeState("max", x)
}

// UniqState builds a partial approximate distinct count state.
func UniqState(args ...ckom.AnyExpr) ckom.Expr[cktype.AggState[uint64]] {
	if len(args) == 0 {
		return invalidExpr[cktype.AggState[uint64]]("uniqState requires at least one argument")
	}
	return state[uint64]("uniq", args...)
}

// UniqMerge merges partial distinct count states and returns the final estimate.
func UniqMerge(x ckom.Expr[cktype.AggState[uint64]]) ckom.WindowExpr[uint64] {
	return merge("uniq", x, ckom.UInt64().TypeInfo())
}

// UniqMergeState combines partial distinct count states into another state.
func UniqMergeState(x ckom.Expr[cktype.AggState[uint64]]) ckom.Expr[cktype.AggState[uint64]] {
	return mergeState("uniq", x)
}

// ArgMaxState builds a partial state for the value associated with the largest key.
func ArgMaxState[A, K any](value ckom.Expr[A], key ckom.Expr[K]) ckom.Expr[cktype.AggState[A]] {
	return state[A]("argMax", value, key)
}

// ArgMaxMerge merges partial argMax states and returns a value associated with the largest key.
func ArgMaxMerge[A any](x ckom.Expr[cktype.AggState[A]]) ckom.WindowExpr[A] {
	return merge("argMax", x, ckom.TypeInfo{})
}

func quantileSignature(level float64) string {
	return "quantile(" + strconv.FormatFloat(level+0, 'g', -1, 64) + ")"
}

// QuantileState builds a partial quantile state for the given level.
func QuantileState[R, T any](level float64, x ckom.Expr[T]) ckom.Expr[cktype.AggState[R]] {
	if !validLevel(level) {
		return invalidExpr[cktype.AggState[R]]("quantileState level must be finite and in [0, 1]")
	}
	e := ckom.ParametricFuncExpr[cktype.AggState[R]]("quantileState", []ckom.AnyExpr{levelParam(level)}, x)
	return ckom.WithExprType(e, stateType[R](quantileSignature(level), []ckom.AnyExpr{x}))
}

// QuantileMerge merges partial quantile states for the given level and returns the final estimate.
func QuantileMerge[R any](level float64, x ckom.Expr[cktype.AggState[R]]) ckom.WindowExpr[R] {
	if !validLevel(level) {
		return invalidWindow[R]("quantileMerge", "quantileMerge level must be finite and in [0, 1]")
	}
	info := storageType(x).UnwrapValue()
	if sig := info.AggFunc(); sig != "" && sig != quantileSignature(level) {
		param, isQuantile := strings.CutPrefix(sig, "quantile(")
		value, err := strconv.ParseFloat(strings.TrimSuffix(param, ")"), 64)
		if !isQuantile || err != nil || value != level {
			message := fmt.Sprintf("expected %s aggregate state, got %s", quantileSignature(level), sig)
			return invalidWindow[R]("quantileMerge", message)
		}
	}
	w := ckom.ParametricWindowExpr[R]("quantileMerge", []ckom.AnyExpr{levelParam(level)}, x)
	return ckom.WithWindowType(w, quantileType[R](firstAggArg(info)))
}
