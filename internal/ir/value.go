package ir

import (
	"fmt"
	"math/big"
	"net/netip"
	"reflect"
	"strings"
	"time"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
)

var optionPkg = reflect.TypeFor[cktype.Option[any]]().PkgPath()

// unwrap keeps omission distinct from NULL before invoking a type codec.
func unwrap(value any) (any, bool, error) {
	for range chtype.MaxNestingDepth {
		v := reflect.ValueOf(value)
		if !v.IsValid() || v.Kind() == reflect.Pointer && v.IsNil() {
			return nil, false, nil
		}
		if v.Kind() == reflect.Pointer {
			value = v.Elem().Interface()
			continue
		}
		opt, ok := value.(interface{ State() cktype.OptionState })
		if !ok || v.Type().PkgPath() != optionPkg || !strings.HasPrefix(v.Type().Name(), "Option[") {
			return value, false, nil
		}
		switch opt.State() {
		case cktype.Unset:
			return nil, true, nil
		case cktype.NullState:
			return nil, false, nil
		case cktype.Present:
			value = v.MethodByName("Get").Call(nil)[0].Interface()
			item := reflect.ValueOf(value)
			if !item.IsValid() || item.Kind() == reflect.Pointer && item.IsNil() {
				return nil, false, fmt.Errorf("ir: present Option requires a non-nil value")
			}
		}
	}
	return nil, false, fmt.Errorf("ir: value indirection exceeds %d", chtype.MaxNestingDepth)
}

// InferType infers a ClickHouse parameter type from a Go value.
func InferType(value any) (chtype.TypeDesc, error) {
	name, err := inferType(value, 0)
	if err != nil {
		return chtype.TypeDesc{}, err
	}
	return chtype.Parse(name)
}

func inferType(value any, depth int) (string, error) {
	if depth > chtype.MaxNestingDepth {
		return "", fmt.Errorf("ir: parameter type inference nesting exceeds %d", chtype.MaxNestingDepth)
	}
	value, omitted, err := unwrap(value)
	if err != nil {
		return "", err
	}
	if value == nil || omitted {
		return "", fmt.Errorf("ir: type inference requires a non-null value")
	}
	switch v := value.(type) {
	case cktype.BFloat16:
		return "BFloat16", nil
	case cktype.Int128:
		return "Int128", nil
	case cktype.UInt128:
		return "UInt128", nil
	case cktype.Int256:
		return "Int256", nil
	case cktype.UInt256:
		return "UInt256", nil
	case big.Int:
		text := v.String()
		for _, kind := range []string{"Int64", "UInt64", "Int128", "UInt128", "Int256", "UInt256"} {
			if _, err := chtype.FormatHTTPParam(chtype.MustParse(kind), text); err == nil {
				return kind, nil
			}
		}
	case cktype.Decimal:
		// Decimal values may contain trailing zeroes that do not increase integer width.
		scale := max(0, int(v.Scale()))
		if scale <= 76 {
			return fmt.Sprintf("Decimal(76, %d)", scale), nil
		}
	case cktype.UUID:
		return "UUID", nil
	case netip.Addr:
		if v.Is4() {
			return "IPv4", nil
		}
		return "IPv6", nil
	case cktype.Date:
		return "Date", nil
	case cktype.Date32:
		return "Date32", nil
	case cktype.Time:
		return "Time", nil
	case cktype.Time64:
		return fmt.Sprintf("Time64(%d)", v.Precision()), nil
	case time.Time:
		p := 3
		if v.Nanosecond()%1000000 != 0 {
			p = 9
		}
		return fmt.Sprintf("DateTime64(%d, 'UTC')", p), nil
	case cktype.DateTime64:
		return fmt.Sprintf("DateTime64(%d, 'UTC')", v.Precision()), nil
	case cktype.JSONDoc:
		return "JSON", nil
	case cktype.Point:
		return "Point", nil
	case cktype.MultiPoint:
		return "MultiPoint", nil
	case cktype.Geometry:
		if err := v.Validate(); err != nil {
			return "", err
		}
		return "Geometry", nil
	case cktype.Interval:
		if err := v.Validate(); err != nil {
			return "", err
		}
		return v.Unit().ClickHouseType(), nil
	case cktype.QBit[int8]:
		if v.IsZero() {
			return "", fmt.Errorf("ir: QBit requires at least one element")
		}
		return fmt.Sprintf("QBit(Int8, %d)", v.Dim()), nil
	case cktype.QBit[cktype.BFloat16]:
		if v.IsZero() {
			return "", fmt.Errorf("ir: QBit requires at least one element")
		}
		return fmt.Sprintf("QBit(BFloat16, %d)", v.Dim()), nil
	case cktype.QBit[float32]:
		if v.IsZero() {
			return "", fmt.Errorf("ir: QBit requires at least one element")
		}
		return fmt.Sprintf("QBit(Float32, %d)", v.Dim()), nil
	case cktype.QBit[float64]:
		if v.IsZero() {
			return "", fmt.Errorf("ir: QBit requires at least one element")
		}
		return fmt.Sprintf("QBit(Float64, %d)", v.Dim()), nil
	case []byte:
		return "String", nil
	default:
		rv := reflect.ValueOf(value)
		if k := chtype.GoPrimitiveKind(rv.Kind()); k != chtype.Invalid {
			return k.String(), nil
		}
		switch rv.Kind() {
		case reflect.Array, reflect.Slice, reflect.Map:
			kind, key := "Array", ""
			if rv.Kind() == reflect.Map {
				if rv.Type().Key().Kind() != reflect.String {
					break
				}
				kind, key = "Map", "String, "
			}
			elem := ""
			mixed := false
			for _, item := range rv.Seq2() {
				t, err := inferType(item.Interface(), depth+1)
				if err != nil {
					return "", err
				}
				mixed = mixed || elem != "" && elem != t
				elem = t
			}
			if elem == "" || mixed {
				elem = "String"
			}
			return kind + "(" + key + elem + ")", nil
		}
	}
	return "", fmt.Errorf("ir: cannot infer ClickHouse type for %T", value)
}

func paramValue(value any) any {
	switch v := value.(type) {
	case *big.Int:
		if v != nil {
			return v.String()
		}
	case big.Int:
		return v.String()
	}
	return value
}
