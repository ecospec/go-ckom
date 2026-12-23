package chtype

import (
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/ecospec/go-ckom/cktype"
)

const maxCollectionItems = 1 << 20

var errUnset = errors.New("chtype: cannot encode an unset Option")

var optionPackage = reflect.TypeFor[cktype.Option[any]]().PkgPath()

// Option.Get returns T, so reflection is needed to retrieve it without
// converting the value through SQL or JSON.
func unwrapValue(val any) (any, error) {
	for range MaxNestingDepth + 1 {
		rv := reflect.ValueOf(val)
		if !rv.IsValid() {
			return nil, nil
		}
		if rv.Kind() == reflect.Pointer {
			if rv.IsNil() {
				return nil, nil
			}
			val = rv.Elem().Interface()
			continue
		}
		if opt, ok := val.(interface {
			State() cktype.OptionState
			AnyValue() (any, bool)
		}); ok && rv.Type().PkgPath() == optionPackage && strings.HasPrefix(rv.Type().Name(), "Option[") {
			switch opt.State() {
			case cktype.Unset:
				return nil, errUnset
			case cktype.NullState:
				return nil, nil
			case cktype.Present:
				inner, _ := opt.AnyValue()
				val = inner
				if v := reflect.ValueOf(val); !v.IsValid() || v.Kind() == reflect.Pointer && v.IsNil() {
					return nil, errors.New("chtype: present Option requires a non-nil value")
				}
				continue
			}
		}
		if nul, ok := val.(interface {
			IsNull() bool
			AnyValue() (any, bool)
		}); ok && rv.Type().PkgPath() == optionPackage && strings.HasPrefix(rv.Type().Name(), "Nullable[") {
			if nul.IsNull() {
				return nil, nil
			}
			inner, _ := nul.AnyValue()
			val = inner
			if v := reflect.ValueOf(val); !v.IsValid() || v.Kind() == reflect.Pointer && v.IsNil() {
				return nil, errors.New("chtype: valid Nullable requires a non-nil value")
			}
			continue
		}
		return val, nil
	}
	return nil, fmt.Errorf("chtype: value indirection exceeds %d", MaxNestingDepth)
}

func valueError(d TypeDesc, val any) error {
	return fmt.Errorf("chtype: invalid %s value of Go type %T", d.Kind(), val)
}

func (d TypeDesc) item(i int) TypeDesc {
	switch d.Kind() {
	case Tuple:
		return d.fields[i].Type
	case Nested:
		return d.NestedRecord()
	default:
		return d.Elem()
	}
}

func sequence(d TypeDesc, val any) (reflect.Value, error) {
	if d.Kind() == QBit {
		switch v := val.(type) {
		case cktype.QBit[float32]:
			val = v.Values()
		case cktype.QBit[float64]:
			val = v.Values()
		case cktype.QBit[cktype.BFloat16]:
			val = v.Values()
		}
	}
	v := reflect.ValueOf(val)
	if d.Kind() == Tuple && v.Kind() == reflect.Struct {
		t := v.Type()
		fields := make([]any, 0, t.NumField())
		for i := range t.NumField() {
			if t.Field(i).IsExported() {
				fields = append(fields, v.Field(i).Interface())
			}
		}
		v = reflect.ValueOf(fields)
	}
	if v.Kind() != reflect.Array && v.Kind() != reflect.Slice {
		return reflect.Value{}, valueError(d, val)
	}
	switch {
	case v.Len() > maxCollectionItems:
		return reflect.Value{}, fmt.Errorf("chtype: %s length %d exceeds %d", d.Kind(), v.Len(), maxCollectionItems)
	case d.Kind() == Tuple && v.Len() != len(d.fields):
		return reflect.Value{}, fmt.Errorf("chtype: Tuple expects %d items, got %d", len(d.fields), v.Len())
	case d.Kind() == QBit && v.Len() != d.number:
		return reflect.Value{}, fmt.Errorf("chtype: QBit expects %d items, got %d", d.number, v.Len())
	}
	return v, nil
}

func mapEntries(d TypeDesc, val any) ([]cktype.MapEntry[any, any], bool, error) {
	v := reflect.ValueOf(val)
	if v.Kind() != reflect.Map && v.Kind() != reflect.Slice && v.Kind() != reflect.Array {
		return nil, false, valueError(d, val)
	}
	if v.Len() > maxCollectionItems {
		return nil, false, fmt.Errorf("chtype: Map length %d exceeds %d", v.Len(), maxCollectionItems)
	}
	entries := make([]cktype.MapEntry[any, any], 0, v.Len())
	if v.Kind() == reflect.Map {
		iter := v.MapRange()
		for iter.Next() {
			entries = append(entries, cktype.MapEntry[any, any]{Key: iter.Key().Interface(), Value: iter.Value().Interface()})
		}
		return entries, true, nil
	}
	t := v.Type().Elem()
	if t.Kind() != reflect.Struct {
		return nil, false, valueError(d, val)
	}
	key, hasKey := t.FieldByName("Key")
	value, hasValue := t.FieldByName("Value")
	if !hasKey || !hasValue || !key.IsExported() || !value.IsExported() ||
		len(key.Index) != 1 || len(value.Index) != 1 {
		return nil, false, valueError(d, val)
	}
	for i := range v.Len() {
		entry := v.Index(i)
		entries = append(entries, cktype.MapEntry[any, any]{
			Key: entry.Field(key.Index[0]).Interface(), Value: entry.Field(value.Index[0]).Interface(),
		})
	}
	return entries, false, nil
}
