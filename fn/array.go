package fn

import (
	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

// ArrayJoin expands an array into one row per element.
func ArrayJoin[T any](arr ckom.Expr[[]T]) ckom.Expr[T] {
	return ckom.TypedFuncExpr[T]("arrayJoin", storageType(arr).UnwrapValue().Elem(), arr)
}

// ArrayMap applies a lambda to corresponding elements of one or more arrays.
func ArrayMap[R, T any](lambda ckom.Fragment, arr ckom.Expr[[]T], more ...ckom.AnyExpr) ckom.Expr[[]R] {
	return ckom.FuncExpr[[]R]("arrayMap", append([]ckom.AnyExpr{lambda, arr}, more...)...)
}

// ArrayFilter keeps elements of arr for which the lambda returns true.
func ArrayFilter[T any](lambda ckom.Fragment, arr ckom.Expr[[]T], more ...ckom.AnyExpr) ckom.Expr[[]T] {
	return ckom.TypedFuncExpr[[]T]("arrayFilter", storageType(arr), append([]ckom.AnyExpr{lambda, arr}, more...)...)
}

// ArrayDistinct removes duplicate elements from an array.
func ArrayDistinct[T any](arr ckom.Expr[[]T]) ckom.Expr[[]T] {
	return ckom.TypedFuncExpr[[]T]("arrayDistinct", storageType(arr), arr)
}

// ArraySort sorts an array in ascending order, optionally by a lambda key.
func ArraySort[T any](arr ckom.Expr[[]T], lambda ...ckom.Fragment) ckom.Expr[[]T] {
	switch len(lambda) {
	case 0:
		return ckom.TypedFuncExpr[[]T]("arraySort", storageType(arr), arr)
	case 1:
		return ckom.TypedFuncExpr[[]T]("arraySort", storageType(arr), lambda[0], arr)
	default:
		return invalidExpr[[]T]("arraySort accepts at most one lambda")
	}
}

func sliceExpr[T any](name string, x ckom.AnyExpr, info ckom.TypeInfo, offset any, length []any) ckom.Expr[T] {
	if len(length) > 1 {
		return invalidExpr[T](name + " accepts at most one length")
	}
	start := integerExpr(offset, false)
	if start == nil {
		return invalidExpr[T](name + " offset must be an integer or expression")
	}
	args := []ckom.AnyExpr{x, start}
	if len(length) == 1 {
		n := integerExpr(length[0], false)
		if n == nil {
			return invalidExpr[T](name + " length must be an integer or expression")
		}
		args = append(args, n)
	}
	return ckom.TypedFuncExpr[T](name, info, args...)
}

// ArraySlice takes an array slice from a one-based offset with an optional length.
func ArraySlice[T any](arr ckom.Expr[[]T], offset any, length ...any) ckom.Expr[[]T] {
	return sliceExpr[[]T]("arraySlice", arr, storageType(arr), offset, length)
}

// ArrayFlatten flattens a nested array.
func ArrayFlatten[T any](arr ckom.Expr[[][]T]) ckom.Expr[[]T] {
	return ckom.TypedFuncExpr[[]T]("arrayFlatten", storageType(arr).UnwrapValue().Elem(), arr)
}

// ArrayConcat concatenates arrays in argument order.
func ArrayConcat[T any](first ckom.Expr[[]T], rest ...ckom.Expr[[]T]) ckom.Expr[[]T] {
	args := appendExprs([]ckom.AnyExpr{first}, rest)
	return ckom.TypedFuncExpr[[]T]("arrayConcat", consistentType(args), args...)
}

// ArrayExcept removes elements from source that appear in except.
func ArrayExcept[T any](source, except ckom.Expr[[]T]) ckom.Expr[[]T] {
	return ckom.TypedFuncExpr[[]T]("arrayExcept", storageType(source), source, except)
}

// ArrayRemove removes all occurrences of elem from an array.
func ArrayRemove[T any](arr ckom.Expr[[]T], elem ckom.Expr[T]) ckom.Expr[[]T] {
	return ckom.TypedFuncExpr[[]T]("arrayRemove", storageType(arr), arr, elem)
}

// ArrayElement selects an array element by one-based index. Negative indices count from the end.
func ArrayElement[T any](arr ckom.Expr[[]T], index any) ckom.Expr[T] {
	i := integerExpr(index, false)
	if i == nil {
		return invalidExpr[T]("arrayElement index must be an integer or expression")
	}
	return ckom.TypedFuncExpr[T]("arrayElement", storageType(arr).UnwrapValue().Elem(), arr, i)
}

// Length returns the byte length of a string or the element count of a collection.
func Length(x ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("length", ckom.UInt64().TypeInfo(), x)
}

// Empty tests whether x has length zero.
func Empty(x ckom.AnyExpr) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("empty", ckom.Bool().TypeInfo(), x)
}

// NotEmpty tests whether x has nonzero length.
func NotEmpty(x ckom.AnyExpr) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("notEmpty", ckom.Bool().TypeInfo(), x)
}

// MapContains tests whether a map contains the given key.
func MapContains[K comparable, V any](m ckom.Expr[[]cktype.MapEntry[K, V]], key ckom.Expr[K]) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("mapContains", ckom.Bool().TypeInfo(), m, key)
}

// MapKeys returns a map's keys as an array.
func MapKeys[K comparable, V any](m ckom.Expr[[]cktype.MapEntry[K, V]]) ckom.Expr[[]K] {
	return ckom.TypedFuncExpr[[]K]("mapKeys", arrayType(storageType(m).UnwrapValue().Key()), m)
}

// MapValues returns a map's values as an array.
func MapValues[K comparable, V any](m ckom.Expr[[]cktype.MapEntry[K, V]]) ckom.Expr[[]V] {
	return ckom.TypedFuncExpr[[]V]("mapValues", arrayType(storageType(m).UnwrapValue().Value()), m)
}
