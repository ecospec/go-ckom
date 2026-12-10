package fn

import (
	"net/netip"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

// Lower converts ASCII letters in x to lowercase.
func Lower[S ~string](x ckom.Expr[S]) ckom.Expr[S] {
	return ckom.TypedFuncExpr[S]("lower", ckom.String().TypeInfo(), x)
}

// Upper converts ASCII letters in x to uppercase.
func Upper[S ~string](x ckom.Expr[S]) ckom.Expr[S] {
	return ckom.TypedFuncExpr[S]("upper", ckom.String().TypeInfo(), x)
}

// Trim removes leading and trailing ASCII whitespace.
func Trim[S ~string](x ckom.Expr[S]) ckom.Expr[S] {
	return ckom.TypedFuncExpr[S]("trim", ckom.String().TypeInfo(), x)
}

// Substring takes a byte substring at a one-based offset with an optional length.
func Substring[S ~string](x ckom.Expr[S], offset any, length ...any) ckom.Expr[S] {
	return sliceExpr[S]("substring", x, ckom.String().TypeInfo(), offset, length)
}

// Concat concatenates arguments into a string.
func Concat(args ...ckom.AnyExpr) ckom.Expr[string] {
	if len(args) == 0 {
		return invalidExpr[string]("concat requires at least one argument")
	}
	return ckom.TypedFuncExpr[string]("concat", ckom.String().TypeInfo(), args...)
}

func stringArg(value any) ckom.AnyExpr {
	switch v := value.(type) {
	case string:
		return ckom.Param(ckom.String(), v)
	case ckom.AnyExpr:
		return v
	default:
		return invalidExpr[string]("pattern or replacement must be a string or expression")
	}
}

// Match tests whether a string matches a regular expression.
func Match[S ~string](haystack ckom.Expr[S], pattern any) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("match", ckom.Bool().TypeInfo(), haystack, stringArg(pattern))
}

// Extract extracts a substring using a regular expression.
func Extract[S ~string](haystack ckom.Expr[S], pattern any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("extract", ckom.String().TypeInfo(), haystack, stringArg(pattern))
}

// ReplaceAll replaces every occurrence of a literal pattern in a string.
func ReplaceAll[S ~string](haystack ckom.Expr[S], pattern, replacement any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("replaceAll", ckom.String().TypeInfo(), haystack, stringArg(pattern), stringArg(replacement))
}

func consistentType(args []ckom.AnyExpr) ckom.TypeInfo {
	info := storageType(args[0])
	for _, arg := range args[1:] {
		if !info.Equal(storageType(arg)) {
			return ckom.TypeInfo{}
		}
	}
	return info
}

// Coalesce returns the first non-NULL argument.
func Coalesce[T any](args ...ckom.AnyExpr) ckom.Expr[T] {
	if len(args) == 0 {
		return invalidExpr[T]("coalesce requires at least one argument")
	}
	info := storageType(args[0])
	valueType := info.UnwrapValue()
	for _, arg := range args[1:] {
		next := storageType(arg)
		if !valueType.Equal(next.UnwrapValue()) {
			info = ckom.TypeInfo{}
			break
		}
		if !next.IsNullable() {
			info = next
		}
	}
	return ckom.TypedFuncExpr[T]("coalesce", info, args...)
}

// NullIf returns NULL when the two arguments are equal and left otherwise.
func NullIf[T any](left, right ckom.Expr[T]) ckom.NullableExpr[T] {
	return ckom.LiftNullable(ckom.TypedFuncExpr[T]("nullIf", storageType(left), left, right))
}

// If returns thenVal when cond is true and elseVal otherwise.
func If[T any](cond ckom.BoolExpr, thenVal, elseVal ckom.Expr[T]) ckom.Expr[T] {
	return ckom.TypedFuncExpr[T]("if", consistentType([]ckom.AnyExpr{thenVal, elseVal}), cond, thenVal, elseVal)
}

// MultiIf returns the value for the first true condition, or the final fallback.
func MultiIf[T any](args ...ckom.AnyExpr) ckom.Expr[T] {
	if len(args) < 3 || len(args)%2 == 0 {
		return invalidExpr[T]("multiIf requires an odd number of arguments, at least three")
	}
	values := make([]ckom.AnyExpr, 0, len(args)/2+1)
	for i := 1; i < len(args); i += 2 {
		values = append(values, args[i])
	}
	values = append(values, args[len(args)-1])
	return ckom.TypedFuncExpr[T]("multiIf", consistentType(values), args...)
}

// JSONPath selects a native JSON path with an optional result type.
func JSONPath[T any](col ckom.AnyExpr, path string, typ ...ckom.DataType[T]) ckom.Expr[T] {
	return ckom.JSONPathExpr(col, path, typ...)
}

// JSONExtract extracts a typed value from JSON using optional keys or indices.
func JSONExtract[T any](jsonExpr ckom.AnyExpr, typ ckom.DataType[T], path ...any) ckom.Expr[T] {
	if !typ.TypeInfo().Valid() {
		return invalidExpr[T]("JSONExtract requires a valid return type")
	}
	args := []ckom.AnyExpr{jsonExpr}
	for _, segment := range path {
		if name, ok := segment.(string); ok {
			args = append(args, ckom.Literal(ckom.String(), name))
			continue
		}
		expr := integerExpr(segment, false)
		if expr == nil {
			return invalidExpr[T]("JSONExtract path segments must be strings, integers, or expressions")
		}
		args = append(args, expr)
	}
	args = append(args, ckom.Literal(ckom.String(), typ.String()))
	return ckom.TypedFuncExpr[T]("JSONExtract", typ.TypeInfo(), args...)
}

// JSONAllPaths lists the paths present in a native JSON value.
func JSONAllPaths(col ckom.AnyExpr) ckom.Expr[[]string] {
	return ckom.TypedFuncExpr[[]string]("JSONAllPaths", ckom.Array(ckom.String()).TypeInfo(), col)
}

// DynamicType returns the active type name of a Dynamic value.
func DynamicType(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("dynamicType", ckom.String().TypeInfo(), x)
}

// VariantType returns the active alternative's type name in a Variant value.
func VariantType(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("variantType", ckom.String().TypeInfo(), x)
}

// Tuple2 constructs a tuple with two elements.
func Tuple2[A, B any](a ckom.Expr[A], b ckom.Expr[B]) ckom.Expr[ckom.Pair[A, B]] {
	at, _ := ckom.DataTypeFromInfo[A](storageType(a))
	bt, _ := ckom.DataTypeFromInfo[B](storageType(b))
	return ckom.TypedFuncExpr[ckom.Pair[A, B]]("tuple", ckom.Tuple2(at, bt).TypeInfo(), a, b)
}

// Tuple3 constructs a tuple with three elements.
func Tuple3[A, B, C any](a ckom.Expr[A], b ckom.Expr[B], c ckom.Expr[C]) ckom.Expr[ckom.Triple[A, B, C]] {
	at, _ := ckom.DataTypeFromInfo[A](storageType(a))
	bt, _ := ckom.DataTypeFromInfo[B](storageType(b))
	ct, _ := ckom.DataTypeFromInfo[C](storageType(c))
	return ckom.TypedFuncExpr[ckom.Triple[A, B, C]]("tuple", ckom.Tuple3(at, bt, ct).TypeInfo(), a, b, c)
}

// TupleElement selects a tuple field by name or one-based index, with an optional default.
func TupleElement[R any](tuple ckom.AnyExpr, indexOrName any, defaultVal ...ckom.AnyExpr) ckom.Expr[R] {
	if len(defaultVal) > 1 {
		return invalidExpr[R]("tupleElement accepts at most one default")
	}
	var index ckom.AnyExpr
	var info ckom.TypeInfo
	fields := storageType(tuple).UnwrapValue().TupleFields()
	if name, ok := indexOrName.(string); ok {
		if name == "" {
			return invalidExpr[R]("tupleElement name must be nonempty")
		}
		index = ckom.Literal(ckom.String(), name)
		for _, field := range fields {
			if field.Name == name {
				info = field.Type
				break
			}
		}
	} else {
		_, n, ok := integerValue(indexOrName)
		if !ok || n == 0 {
			return invalidExpr[R]("tupleElement index must be a positive integer")
		}
		index = ckom.Literal(ckom.UInt64(), n)
		if n <= uint64(len(fields)) {
			info = fields[n-1].Type
		}
	}
	if !info.Valid() && len(fields) > 0 && len(defaultVal) == 1 {
		info = storageType(defaultVal[0])
	}
	return ckom.TypedFuncExpr[R]("tupleElement", info, append([]ckom.AnyExpr{tuple, index}, defaultVal...)...)
}

// CityHash64 hashes its arguments with ClickHouse's 64-bit CityHash function.
func CityHash64(args ...ckom.AnyExpr) ckom.Expr[uint64] {
	if len(args) == 0 {
		return invalidExpr[uint64]("cityHash64 requires at least one argument")
	}
	return ckom.TypedFuncExpr[uint64]("cityHash64", ckom.UInt64().TypeInfo(), args...)
}

// Numbers creates a numbers table function with one to three arguments.
func Numbers(args ...any) ckom.TableFunction {
	if len(args) < 1 || len(args) > 3 {
		return ckom.NewTableFn("numbers", invalidExpr[any]("numbers requires 1 to 3 arguments"))
	}
	exprs := make([]ckom.AnyExpr, len(args))
	for i, arg := range args {
		exprs[i] = integerExpr(arg, true)
		if exprs[i] == nil {
			return ckom.NewTableFn("numbers", invalidExpr[any]("numbers arguments must be nonnegative integers or expressions"))
		}
	}
	return ckom.NewTableFn("numbers", exprs...)
}

// Call builds a ClickHouse function call with the Go result type T.
func Call[T any](name string, args ...ckom.AnyExpr) ckom.Expr[T] {
	return ckom.FuncExpr[T](name, args...)
}

// ParametricCall builds a ClickHouse function call with separate parameters and arguments.
func ParametricCall[T any](name string, params []ckom.AnyExpr, args ...ckom.AnyExpr) ckom.Expr[T] {
	return ckom.ParametricFuncExpr[T](name, params, args...)
}

// Conditional and null-handling functions.

func IfNull[T any](x ckom.NullableExpr[T], alt ckom.Expr[T]) ckom.Expr[T] {
	return ckom.TypedFuncExpr[T]("ifNull", storageType(alt), x, alt)
}
func AssumeNotNull[T any](x ckom.NullableExpr[T]) ckom.Expr[T] {
	return ckom.TypedFuncExpr[T]("assumeNotNull", storageType(x).UnwrapValue(), x)
}
func ToNullable[T any](x ckom.Expr[T]) ckom.NullableExpr[T] {
	return ckom.LiftNullable(ckom.TypedFuncExpr[T]("toNullable", storageType(x), x))
}
func IsZeroOrNull(x ckom.AnyExpr) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("isZeroOrNull", ckom.Bool().TypeInfo(), x)
}
func FirstNonDefault[T any](args ...ckom.AnyExpr) ckom.Expr[T] {
	if len(args) == 0 {
		return invalidExpr[T]("firstNonDefault requires at least one argument")
	}
	return ckom.TypedFuncExpr[T]("firstNonDefault", consistentType(args), args...)
}
func Greatest[T any](a, b ckom.Expr[T]) ckom.Expr[T] {
	return ckom.TypedFuncExpr[T]("greatest", consistentType([]ckom.AnyExpr{a, b}), a, b)
}
func Least[T any](a, b ckom.Expr[T]) ckom.Expr[T] {
	return ckom.TypedFuncExpr[T]("least", consistentType([]ckom.AnyExpr{a, b}), a, b)
}
func Clamp[T any](x, lo, hi ckom.Expr[T]) ckom.Expr[T] {
	return ckom.TypedFuncExpr[T]("clamp", consistentType([]ckom.AnyExpr{x, lo, hi}), x, lo, hi)
}
func Xor(args ...ckom.BoolExpr) ckom.BoolExpr {
	if len(args) < 2 {
		return invalidExpr[bool]("xor requires at least two arguments")
	}
	return ckom.TypedFuncExpr[bool]("xor", ckom.Bool().TypeInfo(), appendExprs(nil, args)...)
}

// Bitwise functions.

func BitAnd[T ckom.Numeric](a, b ckom.Expr[T]) ckom.Expr[T] {
	return ckom.TypedFuncExpr[T]("bitAnd", consistentType([]ckom.AnyExpr{a, b}), a, b)
}
func BitOr[T ckom.Numeric](a, b ckom.Expr[T]) ckom.Expr[T] {
	return ckom.TypedFuncExpr[T]("bitOr", consistentType([]ckom.AnyExpr{a, b}), a, b)
}
func BitXor[T ckom.Numeric](a, b ckom.Expr[T]) ckom.Expr[T] {
	return ckom.TypedFuncExpr[T]("bitXor", consistentType([]ckom.AnyExpr{a, b}), a, b)
}
func BitNot[T ckom.Numeric](x ckom.Expr[T]) ckom.Expr[T] {
	return ckom.TypedFuncExpr[T]("bitNot", storageType(x), x)
}
func BitShiftLeft[T ckom.Numeric](x ckom.Expr[T], bits any) ckom.Expr[T] {
	b := integerExpr(bits, true)
	if b == nil {
		return invalidExpr[T]("bitShiftLeft bits must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[T]("bitShiftLeft", storageType(x), x, b)
}
func BitShiftRight[T ckom.Numeric](x ckom.Expr[T], bits any) ckom.Expr[T] {
	b := integerExpr(bits, true)
	if b == nil {
		return invalidExpr[T]("bitShiftRight bits must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[T]("bitShiftRight", storageType(x), x, b)
}
func BitRotateLeft[T ckom.Numeric](x ckom.Expr[T], bits any) ckom.Expr[T] {
	b := integerExpr(bits, true)
	if b == nil {
		return invalidExpr[T]("bitRotateLeft bits must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[T]("bitRotateLeft", storageType(x), x, b)
}
func BitRotateRight[T ckom.Numeric](x ckom.Expr[T], bits any) ckom.Expr[T] {
	b := integerExpr(bits, true)
	if b == nil {
		return invalidExpr[T]("bitRotateRight bits must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[T]("bitRotateRight", storageType(x), x, b)
}
func BitTest(x ckom.AnyExpr, bit any) ckom.Expr[uint8] {
	b := integerExpr(bit, true)
	if b == nil {
		return invalidExpr[uint8]("bitTest bit must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[uint8]("bitTest", ckom.UInt8().TypeInfo(), x, b)
}
func BitTestAll(x ckom.AnyExpr, bits ...any) ckom.Expr[uint8] {
	if len(bits) == 0 {
		return invalidExpr[uint8]("bitTestAll requires at least one bit position")
	}
	args := []ckom.AnyExpr{x}
	for _, bit := range bits {
		b := integerExpr(bit, true)
		if b == nil {
			return invalidExpr[uint8]("bitTestAll bits must be nonnegative integers or expressions")
		}
		args = append(args, b)
	}
	return ckom.TypedFuncExpr[uint8]("bitTestAll", ckom.UInt8().TypeInfo(), args...)
}
func BitTestAny(x ckom.AnyExpr, bits ...any) ckom.Expr[uint8] {
	if len(bits) == 0 {
		return invalidExpr[uint8]("bitTestAny requires at least one bit position")
	}
	args := []ckom.AnyExpr{x}
	for _, bit := range bits {
		b := integerExpr(bit, true)
		if b == nil {
			return invalidExpr[uint8]("bitTestAny bits must be nonnegative integers or expressions")
		}
		args = append(args, b)
	}
	return ckom.TypedFuncExpr[uint8]("bitTestAny", ckom.UInt8().TypeInfo(), args...)
}
func BitCount(x ckom.AnyExpr) ckom.Expr[uint8] {
	return ckom.TypedFuncExpr[uint8]("bitCount", ckom.UInt8().TypeInfo(), x)
}
func BitHammingDistance(a, b ckom.AnyExpr) ckom.Expr[uint8] {
	return ckom.TypedFuncExpr[uint8]("bitHammingDistance", ckom.UInt8().TypeInfo(), a, b)
}
func BitSlice(s ckom.AnyExpr, offset, length any) ckom.Expr[string] {
	off := integerExpr(offset, false)
	ln := integerExpr(length, true)
	if off == nil || ln == nil {
		return invalidExpr[string]("bitSlice offset and length must be integers or expressions")
	}
	return ckom.TypedFuncExpr[string]("bitSlice", ckom.String().TypeInfo(), s, off, ln)
}
func BitPositionsToArray(x ckom.AnyExpr) ckom.Expr[[]uint64] {
	return ckom.TypedFuncExpr[[]uint64]("bitPositionsToArray", ckom.Array(ckom.UInt64()).TypeInfo(), x)
}
func BitmaskToArray(x ckom.AnyExpr) ckom.Expr[[]uint64] {
	return ckom.TypedFuncExpr[[]uint64]("bitmaskToArray", ckom.Array(ckom.UInt64()).TypeInfo(), x)
}
func BitmaskToList(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("bitmaskToList", ckom.String().TypeInfo(), x)
}

// JSON helper functions.

func jsonCall[T any](name string, typ ckom.TypeInfo, jsonExpr ckom.AnyExpr, path ...any) ckom.Expr[T] {
	args := []ckom.AnyExpr{jsonExpr}
	for _, segment := range path {
		if s, ok := segment.(string); ok {
			args = append(args, ckom.Literal(ckom.String(), s))
			continue
		}
		expr := integerExpr(segment, false)
		if expr == nil {
			return invalidExpr[T](name + " path segments must be strings, integers, or expressions")
		}
		args = append(args, expr)
	}
	return ckom.TypedFuncExpr[T](name, typ, args...)
}

func JSONHas(jsonExpr ckom.AnyExpr, path ...any) ckom.BoolExpr {
	return jsonCall[bool]("JSONHas", ckom.Bool().TypeInfo(), jsonExpr, path...)
}
func JSONLength(jsonExpr ckom.AnyExpr, path ...any) ckom.Expr[uint64] {
	return jsonCall[uint64]("JSONLength", ckom.UInt64().TypeInfo(), jsonExpr, path...)
}
func JSONType(jsonExpr ckom.AnyExpr, path ...any) ckom.Expr[string] {
	return jsonCall[string]("JSONType", ckom.String().TypeInfo(), jsonExpr, path...)
}
func JSONExtractInt(jsonExpr ckom.AnyExpr, path ...any) ckom.Expr[int64] {
	return jsonCall[int64]("JSONExtractInt", ckom.Int64().TypeInfo(), jsonExpr, path...)
}
func JSONExtractUInt(jsonExpr ckom.AnyExpr, path ...any) ckom.Expr[uint64] {
	return jsonCall[uint64]("JSONExtractUInt", ckom.UInt64().TypeInfo(), jsonExpr, path...)
}
func JSONExtractFloat(jsonExpr ckom.AnyExpr, path ...any) ckom.Expr[float64] {
	return jsonCall[float64]("JSONExtractFloat", ckom.Float64().TypeInfo(), jsonExpr, path...)
}
func JSONExtractBool(jsonExpr ckom.AnyExpr, path ...any) ckom.BoolExpr {
	return jsonCall[bool]("JSONExtractBool", ckom.Bool().TypeInfo(), jsonExpr, path...)
}
func JSONExtractString(jsonExpr ckom.AnyExpr, path ...any) ckom.Expr[string] {
	return jsonCall[string]("JSONExtractString", ckom.String().TypeInfo(), jsonExpr, path...)
}
func JSONExtractRaw(jsonExpr ckom.AnyExpr, path ...any) ckom.Expr[string] {
	return jsonCall[string]("JSONExtractRaw", ckom.String().TypeInfo(), jsonExpr, path...)
}
func JSONExtractArrayRaw(jsonExpr ckom.AnyExpr, path ...any) ckom.Expr[[]string] {
	return jsonCall[[]string]("JSONExtractArrayRaw", ckom.Array(ckom.String()).TypeInfo(), jsonExpr, path...)
}
func JSONExtractKeys(jsonExpr ckom.AnyExpr, path ...any) ckom.Expr[[]string] {
	return jsonCall[[]string]("JSONExtractKeys", ckom.Array(ckom.String()).TypeInfo(), jsonExpr, path...)
}
func JSONExtractKeysAndValues[T any](jsonExpr ckom.AnyExpr, valueType ckom.DataType[T], path ...any) ckom.Expr[[]ckom.Pair[string, T]] {
	if !valueType.TypeInfo().Valid() {
		return invalidExpr[[]ckom.Pair[string, T]]("JSONExtractKeysAndValues requires a valid value type")
	}
	args := []ckom.AnyExpr{jsonExpr}
	for _, segment := range path {
		if s, ok := segment.(string); ok {
			args = append(args, ckom.Literal(ckom.String(), s))
			continue
		}
		expr := integerExpr(segment, false)
		if expr == nil {
			return invalidExpr[[]ckom.Pair[string, T]]("JSONExtractKeysAndValues path segments must be strings, integers, or expressions")
		}
		args = append(args, expr)
	}
	args = append(args, ckom.Literal(ckom.String(), valueType.String()))
	return ckom.FuncExpr[[]ckom.Pair[string, T]]("JSONExtractKeysAndValues", args...)
}
func JSONArrayLength(jsonExpr ckom.AnyExpr) ckom.NullableExpr[uint64] {
	return ckom.TypedFuncExpr[cktype.Option[uint64]]("JSONArrayLength", ckom.Nullable(ckom.UInt64()).TypeInfo(), jsonExpr)
}
func JSONAllValues(col ckom.AnyExpr) ckom.Expr[[]cktype.Dynamic] {
	return ckom.TypedFuncExpr[[]cktype.Dynamic]("JSONAllValues", ckom.Array(ckom.Dynamic()).TypeInfo(), col)
}
func JSONDynamicPaths(col ckom.AnyExpr) ckom.Expr[[]string] {
	return ckom.TypedFuncExpr[[]string]("JSONDynamicPaths", ckom.Array(ckom.String()).TypeInfo(), col)
}
func JSONSharedDataPaths(col ckom.AnyExpr) ckom.Expr[[]string] {
	return ckom.TypedFuncExpr[[]string]("JSONSharedDataPaths", ckom.Array(ckom.String()).TypeInfo(), col)
}
func ToJSONString(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("toJSONString", ckom.String().TypeInfo(), x)
}
func IsValidJSON(s any) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("isValidJSON", ckom.Bool().TypeInfo(), stringArg(s))
}

// IP address functions.

func IPv4NumToString(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("IPv4NumToString", ckom.String().TypeInfo(), x)
}
func IPv4NumToStringClassC(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("IPv4NumToStringClassC", ckom.String().TypeInfo(), x)
}
func IPv4StringToNum(s any) ckom.Expr[uint32] {
	return ckom.TypedFuncExpr[uint32]("IPv4StringToNum", ckom.UInt32().TypeInfo(), stringArg(s))
}
func IPv4StringToNumOrNull(s any) ckom.NullableExpr[uint32] {
	return ckom.TypedFuncExpr[cktype.Option[uint32]]("IPv4StringToNumOrNull", ckom.Nullable(ckom.UInt32()).TypeInfo(), stringArg(s))
}
func IPv4ToIPv6(x ckom.Expr[netip.Addr]) ckom.Expr[netip.Addr] {
	return ckom.TypedFuncExpr[netip.Addr]("IPv4ToIPv6", ckom.IPv6().TypeInfo(), x)
}
func IPv6NumToString(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("IPv6NumToString", ckom.String().TypeInfo(), x)
}
func IPv6StringToNum(s any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("IPv6StringToNum", ckom.FixedString(16).TypeInfo(), stringArg(s))
}
func IPv6StringToNumOrNull(s any) ckom.NullableExpr[string] {
	return ckom.TypedFuncExpr[cktype.Option[string]]("IPv6StringToNumOrNull", ckom.Nullable(ckom.FixedString(16)).TypeInfo(), stringArg(s))
}
func IsIPv4String(s any) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("isIPv4String", ckom.Bool().TypeInfo(), stringArg(s))
}
func IsIPv6String(s any) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("isIPv6String", ckom.Bool().TypeInfo(), stringArg(s))
}
func IPv4CIDRToRange(addr ckom.Expr[netip.Addr], cidr any) ckom.Expr[ckom.Pair[netip.Addr, netip.Addr]] {
	c := integerExpr(cidr, true)
	if c == nil {
		return invalidExpr[ckom.Pair[netip.Addr, netip.Addr]]("IPv4CIDRToRange cidr must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[ckom.Pair[netip.Addr, netip.Addr]]("IPv4CIDRToRange", ckom.Tuple2(ckom.IPv4(), ckom.IPv4()).TypeInfo(), addr, c)
}
func IPv6CIDRToRange(addr ckom.Expr[netip.Addr], cidr any) ckom.Expr[ckom.Pair[netip.Addr, netip.Addr]] {
	c := integerExpr(cidr, true)
	if c == nil {
		return invalidExpr[ckom.Pair[netip.Addr, netip.Addr]]("IPv6CIDRToRange cidr must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[ckom.Pair[netip.Addr, netip.Addr]]("IPv6CIDRToRange", ckom.Tuple2(ckom.IPv6(), ckom.IPv6()).TypeInfo(), addr, c)
}

// URL inspection functions.

func Domain(u any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("domain", ckom.String().TypeInfo(), stringArg(u))
}
func DomainWithoutWWW(u any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("domainWithoutWWW", ckom.String().TypeInfo(), stringArg(u))
}
func TopLevelDomain(u any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("topLevelDomain", ckom.String().TypeInfo(), stringArg(u))
}
func FirstSignificantSubdomain(u any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("firstSignificantSubdomain", ckom.String().TypeInfo(), stringArg(u))
}
func Protocol(u any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("protocol", ckom.String().TypeInfo(), stringArg(u))
}
func URLPath(u any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("path", ckom.String().TypeInfo(), stringArg(u))
}
func URLPathFull(u any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("pathFull", ckom.String().TypeInfo(), stringArg(u))
}
func URLQueryString(u any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("queryString", ckom.String().TypeInfo(), stringArg(u))
}
func URLFragment(u any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("fragment", ckom.String().TypeInfo(), stringArg(u))
}
func URLQueryStringAndFragment(u any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("queryStringAndFragment", ckom.String().TypeInfo(), stringArg(u))
}
func ExtractURLParameter(u, name any) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("extractURLParameter", ckom.String().TypeInfo(), stringArg(u), stringArg(name))
}
func ExtractURLParameters(u any) ckom.Expr[[]string] {
	return ckom.TypedFuncExpr[[]string]("extractURLParameters", ckom.Array(ckom.String()).TypeInfo(), stringArg(u))
}
func ExtractURLParameterNames(u any) ckom.Expr[[]string] {
	return ckom.TypedFuncExpr[[]string]("extractURLParameterNames", ckom.Array(ckom.String()).TypeInfo(), stringArg(u))
}
func URLHierarchy(u any) ckom.Expr[[]string] {
	return ckom.TypedFuncExpr[[]string]("URLHierarchy", ckom.Array(ckom.String()).TypeInfo(), stringArg(u))
}
func URLPathHierarchy(u any) ckom.Expr[[]string] {
	return ckom.TypedFuncExpr[[]string]("URLPathHierarchy", ckom.Array(ckom.String()).TypeInfo(), stringArg(u))
}

// Server, block, and formatting introspection functions.

func Version() ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("version", ckom.String().TypeInfo())
}
func CurrentDatabase() ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("currentDatabase", ckom.String().TypeInfo())
}
func AuthenticatedUser() ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("authenticatedUser", ckom.String().TypeInfo())
}
func HostName() ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("hostName", ckom.String().TypeInfo())
}
func FQDN() ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("FQDN", ckom.String().TypeInfo())
}
func Uptime() ckom.Expr[uint32] {
	return ckom.TypedFuncExpr[uint32]("uptime", ckom.UInt32().TypeInfo())
}
func BlockSize() ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("blockSize", ckom.UInt64().TypeInfo())
}
func RowNumberInBlock() ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("rowNumberInBlock", ckom.UInt64().TypeInfo())
}
func RowNumberInAllBlocks() ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("rowNumberInAllBlocks", ckom.UInt64().TypeInfo())
}
func TypeName(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("toTypeName", ckom.String().TypeInfo(), x)
}
func ByteSize(args ...ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("byteSize", ckom.UInt64().TypeInfo(), args...)
}
func FormatReadableSize(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("formatReadableSize", ckom.String().TypeInfo(), x)
}
func FormatReadableQuantity(x ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("formatReadableQuantity", ckom.String().TypeInfo(), x)
}
func FormatReadableTimeDelta(x ckom.AnyExpr, maxUnit ...any) ckom.Expr[string] {
	if len(maxUnit) > 1 {
		return invalidExpr[string]("formatReadableTimeDelta accepts at most one maximum unit")
	}
	args := []ckom.AnyExpr{x}
	if len(maxUnit) == 1 {
		args = append(args, stringArg(maxUnit[0]))
	}
	return ckom.TypedFuncExpr[string]("formatReadableTimeDelta", ckom.String().TypeInfo(), args...)
}
func Identity[T any](x ckom.Expr[T]) ckom.Expr[T] {
	return ckom.TypedFuncExpr[T]("identity", storageType(x), x)
}
func Materialize[T any](x ckom.Expr[T]) ckom.Expr[T] {
	return ckom.TypedFuncExpr[T]("materialize", storageType(x), x)
}
func Ignore(args ...ckom.AnyExpr) ckom.Expr[uint8] {
	return ckom.TypedFuncExpr[uint8]("ignore", ckom.UInt8().TypeInfo(), args...)
}
func Sleep(seconds float64) ckom.Expr[uint8] {
	return ckom.TypedFuncExpr[uint8]("sleep", ckom.UInt8().TypeInfo(), ckom.Literal(ckom.Float64(), seconds))
}
