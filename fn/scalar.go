package fn

import "github.com/MunMunMiao/go-ckom"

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
