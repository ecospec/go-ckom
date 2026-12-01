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

func numericKind[T any]() string {
	typ := reflect.TypeFor[T]()
	switch typ {
	case reflect.TypeFor[cktype.Decimal]():
		return "Decimal"
	case reflect.TypeFor[cktype.BFloat16]():
		return "BFloat16"
	case reflect.TypeFor[cktype.Int128]():
		return "Int128"
	case reflect.TypeFor[cktype.Int256]():
		return "Int256"
	case reflect.TypeFor[cktype.UInt128]():
		return "UInt128"
	case reflect.TypeFor[cktype.UInt256]():
		return "UInt256"
	}
	switch typ.Kind() {
	case reflect.Int:
		return "Int"
	case reflect.Int8:
		return "Int8"
	case reflect.Int16:
		return "Int16"
	case reflect.Int32:
		return "Int32"
	case reflect.Int64:
		return "Int64"
	case reflect.Uint:
		return "UInt"
	case reflect.Uint8:
		return "UInt8"
	case reflect.Uint16:
		return "UInt16"
	case reflect.Uint32:
		return "UInt32"
	case reflect.Uint64:
		return "UInt64"
	case reflect.Float32:
		return "Float32"
	case reflect.Float64:
		return "Float64"
	}
	return ""
}

func sumResult[R, T ckom.Numeric](input ckom.TypeInfo) (ckom.TypeInfo, error) {
	input = input.UnwrapValue()
	kind := numericKind[T]()
	if input.Valid() {
		kind = input.Kind()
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
