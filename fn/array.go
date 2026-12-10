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

// Array constructs an array from element expressions.
func Array[T any](elems ...ckom.Expr[T]) ckom.Expr[[]T] {
	args := make([]ckom.AnyExpr, len(elems))
	for i, e := range elems {
		args[i] = e
	}
	var info ckom.TypeInfo
	if len(args) > 0 {
		info = arrayType(consistentType(args))
	}
	return ckom.TypedFuncExpr[[]T]("array", info, args...)
}

// ArrayAll checks whether the lambda returns true for all elements.
func ArrayAll[T any](lambda ckom.Fragment, arr ckom.Expr[[]T], more ...ckom.AnyExpr) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("arrayAll", ckom.Bool().TypeInfo(), append([]ckom.AnyExpr{lambda, arr}, more...)...)
}

// ArrayExists checks whether the lambda returns true for at least one element.
func ArrayExists[T any](lambda ckom.Fragment, arr ckom.Expr[[]T], more ...ckom.AnyExpr) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("arrayExists", ckom.Bool().TypeInfo(), append([]ckom.AnyExpr{lambda, arr}, more...)...)
}

// ArrayCount counts elements in arr (or elements matching an optional lambda).
func ArrayCount(arrOrLambda ckom.AnyExpr, more ...ckom.AnyExpr) ckom.Expr[uint64] {
	args := append([]ckom.AnyExpr{arrOrLambda}, more...)
	return ckom.TypedFuncExpr[uint64]("arrayCount", ckom.UInt64().TypeInfo(), args...)
}

// ArrayFirst returns the first element for which lambda returns true.
func ArrayFirst[T any](lambda ckom.Fragment, arr ckom.Expr[[]T], more ...ckom.AnyExpr) ckom.Expr[T] {
	return ckom.TypedFuncExpr[T]("arrayFirst", storageType(arr).UnwrapValue().Elem(), append([]ckom.AnyExpr{lambda, arr}, more...)...)
}

// ArrayFirstIndex returns the 1-based index of the first element for which lambda returns true.
func ArrayFirstIndex[T any](lambda ckom.Fragment, arr ckom.Expr[[]T], more ...ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("arrayFirstIndex", ckom.UInt64().TypeInfo(), append([]ckom.AnyExpr{lambda, arr}, more...)...)
}

// ArrayLast returns the last element for which lambda returns true.
func ArrayLast[T any](lambda ckom.Fragment, arr ckom.Expr[[]T], more ...ckom.AnyExpr) ckom.Expr[T] {
	return ckom.TypedFuncExpr[T]("arrayLast", storageType(arr).UnwrapValue().Elem(), append([]ckom.AnyExpr{lambda, arr}, more...)...)
}

// ArrayLastIndex returns the 1-based index of the last element for which lambda returns true.
func ArrayLastIndex[T any](lambda ckom.Fragment, arr ckom.Expr[[]T], more ...ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("arrayLastIndex", ckom.UInt64().TypeInfo(), append([]ckom.AnyExpr{lambda, arr}, more...)...)
}

// ArrayMin returns the minimum element of an array.
func ArrayMin[T any](arr ckom.Expr[[]T]) ckom.Expr[T] {
	return ckom.TypedFuncExpr[T]("arrayMin", storageType(arr).UnwrapValue().Elem(), arr)
}

// ArrayMax returns the maximum element of an array.
func ArrayMax[T any](arr ckom.Expr[[]T]) ckom.Expr[T] {
	return ckom.TypedFuncExpr[T]("arrayMax", storageType(arr).UnwrapValue().Elem(), arr)
}

// ArraySum returns the sum of numeric array elements.
func ArraySum[R, T ckom.Numeric](arr ckom.Expr[[]T]) ckom.Expr[R] {
	return ckom.FuncExpr[R]("arraySum", arr)
}

// ArrayAvg returns the arithmetic mean of numeric array elements.
func ArrayAvg[T ckom.Numeric](arr ckom.Expr[[]T]) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("arrayAvg", ckom.Float64().TypeInfo(), arr)
}

// ArrayCompact removes consecutive duplicate elements from an array.
func ArrayCompact[T any](arr ckom.Expr[[]T]) ckom.Expr[[]T] {
	return ckom.TypedFuncExpr[[]T]("arrayCompact", storageType(arr), arr)
}

// ArrayReverse reverses the order of elements in an array.
func ArrayReverse[T any](arr ckom.Expr[[]T]) ckom.Expr[[]T] {
	return ckom.TypedFuncExpr[[]T]("arrayReverse", storageType(arr), arr)
}

// ArrayReverseSort sorts an array in descending order, optionally by a lambda key.
func ArrayReverseSort[T any](arr ckom.Expr[[]T], lambda ...ckom.Fragment) ckom.Expr[[]T] {
	switch len(lambda) {
	case 0:
		return ckom.TypedFuncExpr[[]T]("arrayReverseSort", storageType(arr), arr)
	case 1:
		return ckom.TypedFuncExpr[[]T]("arrayReverseSort", storageType(arr), lambda[0], arr)
	default:
		return invalidExpr[[]T]("arrayReverseSort accepts at most one lambda")
	}
}

// ArrayZip combines multiple arrays element-wise into an array of tuples.
func ArrayZip[R any](arrays ...ckom.AnyExpr) ckom.Expr[[]R] {
	if len(arrays) == 0 {
		return invalidExpr[[]R]("arrayZip requires at least one array")
	}
	return ckom.FuncExpr[[]R]("arrayZip", arrays...)
}

// ArrayUniq counts distinct elements in an array (or tuples across arrays).
func ArrayUniq(arrays ...ckom.AnyExpr) ckom.Expr[uint64] {
	if len(arrays) == 0 {
		return invalidExpr[uint64]("arrayUniq requires at least one array")
	}
	return ckom.TypedFuncExpr[uint64]("arrayUniq", ckom.UInt64().TypeInfo(), arrays...)
}

// ArrayShuffle randomly shuffles array elements, optionally with a seed.
func ArrayShuffle[T any](arr ckom.Expr[[]T], seed ...any) ckom.Expr[[]T] {
	if len(seed) > 1 {
		return invalidExpr[[]T]("arrayShuffle accepts at most one seed")
	}
	args := []ckom.AnyExpr{arr}
	if len(seed) == 1 {
		s := integerExpr(seed[0], false)
		if s == nil {
			return invalidExpr[[]T]("arrayShuffle seed must be an integer or expression")
		}
		args = append(args, s)
	}
	return ckom.TypedFuncExpr[[]T]("arrayShuffle", storageType(arr), args...)
}

// ArrayRandomSample selects k random elements from arr without replacement.
func ArrayRandomSample[T any](arr ckom.Expr[[]T], k any) ckom.Expr[[]T] {
	kv := integerExpr(k, true)
	if kv == nil {
		return invalidExpr[[]T]("arrayRandomSample sample size must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[[]T]("arrayRandomSample", storageType(arr), arr, kv)
}

// ArrayResize resizes arr to length, padding with optional fill element.
func ArrayResize[T any](arr ckom.Expr[[]T], size any, extender ...ckom.Expr[T]) ckom.Expr[[]T] {
	if len(extender) > 1 {
		return invalidExpr[[]T]("arrayResize accepts at most one extender value")
	}
	sz := integerExpr(size, true)
	if sz == nil {
		return invalidExpr[[]T]("arrayResize size must be a nonnegative integer or expression")
	}
	args := []ckom.AnyExpr{arr, sz}
	if len(extender) == 1 {
		args = append(args, extender[0])
	}
	return ckom.TypedFuncExpr[[]T]("arrayResize", storageType(arr), args...)
}

// ArrayPopBack removes the last element from arr.
func ArrayPopBack[T any](arr ckom.Expr[[]T]) ckom.Expr[[]T] {
	return ckom.TypedFuncExpr[[]T]("arrayPopBack", storageType(arr), arr)
}

// ArrayPopFront removes the first element from arr.
func ArrayPopFront[T any](arr ckom.Expr[[]T]) ckom.Expr[[]T] {
	return ckom.TypedFuncExpr[[]T]("arrayPopFront", storageType(arr), arr)
}

// ArrayPushBack appends x to arr.
func ArrayPushBack[T any](arr ckom.Expr[[]T], x ckom.Expr[T]) ckom.Expr[[]T] {
	return ckom.TypedFuncExpr[[]T]("arrayPushBack", storageType(arr), arr, x)
}

// ArrayPushFront prepends x to arr.
func ArrayPushFront[T any](arr ckom.Expr[[]T], x ckom.Expr[T]) ckom.Expr[[]T] {
	return ckom.TypedFuncExpr[[]T]("arrayPushFront", storageType(arr), arr, x)
}

// ArrayEnumerate returns [1, 2, ..., length(arr)].
func ArrayEnumerate[T any](arr ckom.Expr[[]T]) ckom.Expr[[]uint64] {
	return ckom.TypedFuncExpr[[]uint64]("arrayEnumerate", ckom.Array(ckom.UInt64()).TypeInfo(), arr)
}

// ArrayEnumerateDense returns dense rank numbers for equal elements.
func ArrayEnumerateDense[T any](arr ckom.Expr[[]T]) ckom.Expr[[]uint64] {
	return ckom.TypedFuncExpr[[]uint64]("arrayEnumerateDense", ckom.Array(ckom.UInt64()).TypeInfo(), arr)
}

// ArrayEnumerateUniq returns occurrence indices for each element.
func ArrayEnumerateUniq(arrays ...ckom.AnyExpr) ckom.Expr[[]uint64] {
	if len(arrays) == 0 {
		return invalidExpr[[]uint64]("arrayEnumerateUniq requires at least one array")
	}
	return ckom.TypedFuncExpr[[]uint64]("arrayEnumerateUniq", ckom.Array(ckom.UInt64()).TypeInfo(), arrays...)
}

// ArrayDifference computes consecutive differences between adjacent elements.
func ArrayDifference[R, T ckom.Numeric](arr ckom.Expr[[]T]) ckom.Expr[[]R] {
	return ckom.FuncExpr[[]R]("arrayDifference", arr)
}

// ArrayCumSum computes cumulative sums of array elements.
func ArrayCumSum[R, T ckom.Numeric](arr ckom.Expr[[]T]) ckom.Expr[[]R] {
	return ckom.FuncExpr[[]R]("arrayCumSum", arr)
}

// ArrayCumSumNonNegative computes non-negative cumulative sums.
func ArrayCumSumNonNegative[R, T ckom.Numeric](arr ckom.Expr[[]T]) ckom.Expr[[]R] {
	return ckom.FuncExpr[[]R]("arrayCumSumNonNegative", arr)
}

// ArrayProduct multiplies all elements of a numeric array.
func ArrayProduct[T ckom.Numeric](arr ckom.Expr[[]T]) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("arrayProduct", ckom.Float64().TypeInfo(), arr)
}

// ArrayIntersect returns elements common to all provided arrays.
func ArrayIntersect[T any](first ckom.Expr[[]T], rest ...ckom.Expr[[]T]) ckom.Expr[[]T] {
	args := appendExprs([]ckom.AnyExpr{first}, rest)
	return ckom.TypedFuncExpr[[]T]("arrayIntersect", consistentType(args), args...)
}

// ArraySymmetricDifference returns elements appearing in an odd number of arrays.
func ArraySymmetricDifference[T any](first ckom.Expr[[]T], rest ...ckom.Expr[[]T]) ckom.Expr[[]T] {
	args := appendExprs([]ckom.AnyExpr{first}, rest)
	return ckom.TypedFuncExpr[[]T]("arraySymmetricDifference", consistentType(args), args...)
}

// ArrayFold folds an array with an initial accumulator and a lambda (acc, elem) -> acc.
func ArrayFold[Acc, T any](lambda ckom.Fragment, arr ckom.Expr[[]T], init ckom.Expr[Acc]) ckom.Expr[Acc] {
	return ckom.TypedFuncExpr[Acc]("arrayFold", storageType(init), lambda, arr, init)
}

// ArrayReduce applies an aggregate function by name to array elements.
func ArrayReduce[R any](aggName string, arrays ...ckom.AnyExpr) ckom.Expr[R] {
	if aggName == "" {
		return invalidExpr[R]("arrayReduce requires a nonempty aggregate function name")
	}
	args := append([]ckom.AnyExpr{ckom.Literal(ckom.String(), aggName)}, arrays...)
	return ckom.FuncExpr[R]("arrayReduce", args...)
}

// ArraySplit splits arr at elements where lambda returns true.
func ArraySplit[T any](lambda ckom.Fragment, arr ckom.Expr[[]T], more ...ckom.AnyExpr) ckom.Expr[[][]T] {
	return ckom.TypedFuncExpr[[][]T]("arraySplit", arrayType(storageType(arr)), append([]ckom.AnyExpr{lambda, arr}, more...)...)
}

// ArrayReverseSplit splits arr after elements where lambda returns true.
func ArrayReverseSplit[T any](lambda ckom.Fragment, arr ckom.Expr[[]T], more ...ckom.AnyExpr) ckom.Expr[[][]T] {
	return ckom.TypedFuncExpr[[][]T]("arrayReverseSplit", arrayType(storageType(arr)), append([]ckom.AnyExpr{lambda, arr}, more...)...)
}

// ArrayRotateLeft rotates array elements left by n positions.
func ArrayRotateLeft[T any](arr ckom.Expr[[]T], n any) ckom.Expr[[]T] {
	cnt := integerExpr(n, false)
	if cnt == nil {
		return invalidExpr[[]T]("arrayRotateLeft count must be an integer or expression")
	}
	return ckom.TypedFuncExpr[[]T]("arrayRotateLeft", storageType(arr), arr, cnt)
}

// ArrayRotateRight rotates array elements right by n positions.
func ArrayRotateRight[T any](arr ckom.Expr[[]T], n any) ckom.Expr[[]T] {
	cnt := integerExpr(n, false)
	if cnt == nil {
		return invalidExpr[[]T]("arrayRotateRight count must be an integer or expression")
	}
	return ckom.TypedFuncExpr[[]T]("arrayRotateRight", storageType(arr), arr, cnt)
}

// ArrayShiftLeft shifts array elements left by n positions, padding with optional default.
func ArrayShiftLeft[T any](arr ckom.Expr[[]T], n any, fill ...ckom.Expr[T]) ckom.Expr[[]T] {
	if len(fill) > 1 {
		return invalidExpr[[]T]("arrayShiftLeft accepts at most one fill value")
	}
	cnt := integerExpr(n, false)
	if cnt == nil {
		return invalidExpr[[]T]("arrayShiftLeft count must be an integer or expression")
	}
	args := []ckom.AnyExpr{arr, cnt}
	if len(fill) == 1 {
		args = append(args, fill[0])
	}
	return ckom.TypedFuncExpr[[]T]("arrayShiftLeft", storageType(arr), args...)
}

// ArrayShiftRight shifts array elements right by n positions, padding with optional default.
func ArrayShiftRight[T any](arr ckom.Expr[[]T], n any, fill ...ckom.Expr[T]) ckom.Expr[[]T] {
	if len(fill) > 1 {
		return invalidExpr[[]T]("arrayShiftRight accepts at most one fill value")
	}
	cnt := integerExpr(n, false)
	if cnt == nil {
		return invalidExpr[[]T]("arrayShiftRight count must be an integer or expression")
	}
	args := []ckom.AnyExpr{arr, cnt}
	if len(fill) == 1 {
		args = append(args, fill[0])
	}
	return ckom.TypedFuncExpr[[]T]("arrayShiftRight", storageType(arr), args...)
}

// ArrayLevenshteinDistance computes the Levenshtein distance between two arrays.
func ArrayLevenshteinDistance[T any](a, b ckom.Expr[[]T]) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("arrayLevenshteinDistance", ckom.UInt64().TypeInfo(), a, b)
}

// Range generates an integer array [start, end) with an optional step.
func Range[T ckom.Numeric](args ...any) ckom.Expr[[]T] {
	if len(args) < 1 || len(args) > 3 {
		return invalidExpr[[]T]("range requires 1 to 3 arguments")
	}
	exprs := make([]ckom.AnyExpr, len(args))
	for i, arg := range args {
		exprs[i] = integerExpr(arg, false)
		if exprs[i] == nil {
			return invalidExpr[[]T]("range arguments must be integers or expressions")
		}
	}
	return ckom.FuncExpr[[]T]("range", exprs...)
}

// MapFromArrays constructs a Map from parallel key and value arrays.
func MapFromArrays[K comparable, V any](keys ckom.Expr[[]K], values ckom.Expr[[]V]) ckom.Expr[[]cktype.MapEntry[K, V]] {
	return ckom.FuncExpr[[]cktype.MapEntry[K, V]]("mapFromArrays", keys, values)
}

// MapConcat merges multiple maps, with later maps overwriting duplicate keys.
func MapConcat[K comparable, V any](first ckom.Expr[[]cktype.MapEntry[K, V]], rest ...ckom.Expr[[]cktype.MapEntry[K, V]]) ckom.Expr[[]cktype.MapEntry[K, V]] {
	args := appendExprs([]ckom.AnyExpr{first}, rest)
	return ckom.TypedFuncExpr[[]cktype.MapEntry[K, V]]("mapConcat", consistentType(args), args...)
}

// MapUpdate updates a map with entries from another map.
func MapUpdate[K comparable, V any](base, updates ckom.Expr[[]cktype.MapEntry[K, V]]) ckom.Expr[[]cktype.MapEntry[K, V]] {
	return ckom.TypedFuncExpr[[]cktype.MapEntry[K, V]]("mapUpdate", storageType(base), base, updates)
}

// MapFilter keeps map entries where lambda(key, value) returns true.
func MapFilter[K comparable, V any](lambda ckom.Fragment, m ckom.Expr[[]cktype.MapEntry[K, V]]) ckom.Expr[[]cktype.MapEntry[K, V]] {
	return ckom.TypedFuncExpr[[]cktype.MapEntry[K, V]]("mapFilter", storageType(m), lambda, m)
}

// MapApply transforms map entries using lambda(key, value).
func MapApply[KR comparable, VR any, K comparable, V any](lambda ckom.Fragment, m ckom.Expr[[]cktype.MapEntry[K, V]]) ckom.Expr[[]cktype.MapEntry[KR, VR]] {
	return ckom.FuncExpr[[]cktype.MapEntry[KR, VR]]("mapApply", lambda, m)
}

// MapExists checks whether lambda(key, value) returns true for any entry.
func MapExists[K comparable, V any](lambda ckom.Fragment, m ckom.Expr[[]cktype.MapEntry[K, V]]) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("mapExists", ckom.Bool().TypeInfo(), lambda, m)
}

// MapAll checks whether lambda(key, value) returns true for all entries.
func MapAll[K comparable, V any](lambda ckom.Fragment, m ckom.Expr[[]cktype.MapEntry[K, V]]) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("mapAll", ckom.Bool().TypeInfo(), lambda, m)
}

// MapContainsKeyLike checks whether any key matches a LIKE pattern.
func MapContainsKeyLike[K comparable, V any](m ckom.Expr[[]cktype.MapEntry[K, V]], pattern any) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("mapContainsKeyLike", ckom.Bool().TypeInfo(), m, stringArg(pattern))
}

// MapExtractKeyLike returns a sub-map with keys matching a LIKE pattern.
func MapExtractKeyLike[K comparable, V any](m ckom.Expr[[]cktype.MapEntry[K, V]], pattern any) ckom.Expr[[]cktype.MapEntry[K, V]] {
	return ckom.TypedFuncExpr[[]cktype.MapEntry[K, V]]("mapExtractKeyLike", storageType(m), m, stringArg(pattern))
}

// TupleConcat concatenates multiple tuples into a single tuple.
func TupleConcat[R any](tuples ...ckom.AnyExpr) ckom.Expr[R] {
	if len(tuples) == 0 {
		return invalidExpr[R]("tupleConcat requires at least one tuple")
	}
	return ckom.FuncExpr[R]("tupleConcat", tuples...)
}

// FlattenTuple flattens nested tuples inside a tuple.
func FlattenTuple[R any](t ckom.AnyExpr) ckom.Expr[R] {
	return ckom.FuncExpr[R]("flattenTuple", t)
}

// TupleNames returns the field names of a tuple.
func TupleNames(t ckom.AnyExpr) ckom.Expr[[]string] {
	return ckom.TypedFuncExpr[[]string]("tupleNames", ckom.Array(ckom.String()).TypeInfo(), t)
}
