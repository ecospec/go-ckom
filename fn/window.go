package fn

import (
	"reflect"
	"slices"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

// Over adds an OVER clause. With no specification, it emits OVER ().
func Over[T any](w ckom.WindowExpr[T], spec ...ckom.WindowSpec) ckom.Expr[T] {
	switch len(spec) {
	case 0:
		return ckom.WindowOver(w, ckom.WindowSpec{})
	case 1:
		return ckom.WindowOver(w, spec[0])
	default:
		return invalidExpr[T]("Over accepts at most one WindowSpec")
	}
}

// RowNumber numbers rows from 1 within each partition.
func RowNumber() ckom.WindowExpr[uint64] {
	return window[uint64]("row_number", ckom.UInt64().TypeInfo())
}

// Rank ranks rows within each partition, leaving gaps after ties.
func Rank() ckom.WindowExpr[uint64] { return window[uint64]("rank", ckom.UInt64().TypeInfo()) }

// DenseRank ranks rows within each partition without gaps after ties.
func DenseRank() ckom.WindowExpr[uint64] {
	return window[uint64]("dense_rank", ckom.UInt64().TypeInfo())
}

// FirstValue returns the first value of x in the window frame.
func FirstValue[T any](x ckom.Expr[T]) ckom.WindowExpr[T] {
	return window[T]("first_value", storageType(x), x)
}

// LastValue returns the last value of x in the window frame.
func LastValue[T any](x ckom.Expr[T]) ckom.WindowExpr[T] {
	return window[T]("last_value", storageType(x), x)
}

// LagInFrame reads an earlier row within the frame, with an optional offset and default.
func LagInFrame[T any](x ckom.Expr[T], offsetAndDefault ...any) ckom.WindowExpr[T] {
	return frameValue("lagInFrame", x, offsetAndDefault)
}

// LeadInFrame reads a later row within the frame, with an optional offset and default.
func LeadInFrame[T any](x ckom.Expr[T], offsetAndDefault ...any) ckom.WindowExpr[T] {
	return frameValue("leadInFrame", x, offsetAndDefault)
}

func frameValue[T any](name string, x ckom.Expr[T], options []any) ckom.WindowExpr[T] {
	info := storageType(x)
	args := []ckom.AnyExpr{x}
	if len(options) > 2 {
		return invalidWindow[T](name, name+" accepts at most an offset and a default")
	}
	if len(options) > 0 {
		offset := integerExpr(options[0], true)
		if offset == nil {
			return invalidWindow[T](name, name+" offset must be a nonnegative integer or expression")
		}
		args = append(args, offset)
	}
	if len(options) == 2 {
		switch value := options[1].(type) {
		case ckom.AnyExpr:
			args = append(args, value)
		case T:
			if typ, err := ckom.DataTypeFromInfo[T](info); err == nil {
				args = append(args, ckom.Param(typ, value))
			} else {
				args = append(args, ckom.ParamAny(value))
			}
		default:
			return invalidWindow[T](name, name+" default must be an expression or match the value's Go type")
		}
	}
	return window[T](name, info, args...)
}

func integerExpr(value any, nonnegative bool) ckom.AnyExpr {
	if expr, ok := value.(ckom.AnyExpr); ok {
		return expr
	}
	negative, unsigned, ok := integerValue(value)
	if !ok || nonnegative && negative < 0 {
		return nil
	}
	if negative < 0 {
		return ckom.Literal(ckom.Int64(), negative)
	}
	return ckom.Literal(ckom.UInt64(), unsigned)
}

// integerValue keeps the full unsigned range and separates negative values.
func integerValue(value any) (negative int64, unsigned uint64, ok bool) {
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if n := v.Int(); n < 0 {
			return n, 0, true
		}
		return 0, uint64(v.Int()), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		if _, bfloat := value.(cktype.BFloat16); !bfloat {
			return 0, v.Uint(), true
		}
	}
	return 0, 0, false
}

// WindowOption sets a part of a WindowSpec.
type WindowOption func(*ckom.WindowSpec)

// Window builds a specification for Over.
func Window(opts ...WindowOption) ckom.WindowSpec {
	var spec ckom.WindowSpec
	for _, opt := range opts {
		if opt != nil {
			opt(&spec)
		}
	}
	return spec
}

// PartitionBy sets the expressions that define each window partition.
func PartitionBy(exprs ...ckom.AnyExpr) WindowOption {
	return func(spec *ckom.WindowSpec) { spec.PartitionBy = slices.Clone(exprs) }
}

// OrderBy sets the ordering within each window partition.
func OrderBy(orders ...ckom.Order) WindowOption {
	return func(spec *ckom.WindowSpec) { spec.OrderBy = slices.Clone(orders) }
}

// Frame sets the window frame boundaries.
func Frame(frame *ckom.WindowFrame) WindowOption {
	return func(spec *ckom.WindowSpec) { spec.Frame = frame }
}
