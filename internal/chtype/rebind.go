package chtype

import (
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/ecospec/go-ckom/cktype"
)

func UnwrapLowCardinality(d TypeDesc) TypeDesc {
	for d.Kind() == LowCardinality {
		d = d.Elem()
	}
	return d
}

func UnwrapSimpleAggregate(d TypeDesc) TypeDesc {
	for d.Kind() == SimpleAggregateFunction {
		d = d.args[len(d.args)-1]
	}
	return d
}

// storageCore peels consecutive storage shells at the current position.
func storageCore(d TypeDesc) TypeDesc {
	for {
		switch d.Kind() {
		case LowCardinality:
			d = d.Elem()
		case SimpleAggregateFunction:
			d = d.args[len(d.args)-1]
		default:
			return d
		}
	}
}

func UnwrapStorage(d TypeDesc) TypeDesc {
	d = storageCore(d)
	if d.Kind() == Nullable {
		child := UnwrapStorage(d.Elem())
		if child != d.Elem() {
			d = replaceArg(d, 0, child)
		}
	}
	return d
}

func UnwrapValueType(d TypeDesc) TypeDesc {
	d = storageCore(d)
	for d.Kind() == Nullable {
		d = storageCore(d.Elem())
	}
	return d
}

func IsNullable(d TypeDesc) bool {
	return storageCore(d).Kind().has(acceptsNull)
}

func IsNumeric(d TypeDesc) bool {
	k := UnwrapValueType(d).Kind()
	return k >= Int8 && k <= BFloat16 || k == Decimal
}

func replaceArg(d TypeDesc, i int, child TypeDesc) TypeDesc {
	n := *d.typeNode
	n.formatted = ""
	n.args = slices.Clone(n.args)
	n.args[i] = child
	return TypeDesc{&n}
}

func RebindInstantUTC(d TypeDesc, hasSubSecond bool) TypeDesc {
	d = storageCore(d)
	switch d.Kind() {
	case Nullable:
		return replaceArg(d, 0, RebindInstantUTC(d.Elem(), hasSubSecond))
	case DateTime, DateTime32, DateTime64:
		n := *d.typeNode
		n.formatted = ""
		n.setTimezone("UTC")
		if n.kind == DateTime32 {
			n.kind = DateTime
		}
		if hasSubSecond && n.kind == DateTime64 {
			n.precision = max(n.precision, 3)
		}
		return TypeDesc{&n}
	}
	return d
}

type datetimeEvidence uint8

const (
	instantEvidence datetimeEvidence = 1 << iota
	fractionEvidence
	stringEvidence
)

func (e datetimeEvidence) mixed() bool {
	return e&(instantEvidence|stringEvidence) == instantEvidence|stringEvidence
}

// RebindParameterType drops storage shells and rebinds positions containing
// Go instants. A tuple position or map side gets its own precision decision.
func RebindParameterType(d TypeDesc, val any) (TypeDesc, error) {
	budget := maxCollectionItems
	out, _, err := rebind(d, []any{val}, &budget)
	if err != nil {
		return TypeDesc{}, err
	}
	return out, nil
}

func rebind(d TypeDesc, vals []any, budget *int) (TypeDesc, datetimeEvidence, error) {
	d = storageCore(d)
	if d.Kind() == Nullable {
		elem, evidence, err := rebind(d.Elem(), vals, budget)
		if err != nil {
			return TypeDesc{}, 0, err
		}
		if elem != d.Elem() {
			d = replaceArg(d, 0, elem)
		}
		return d, evidence, nil
	}
	var evidence datetimeEvidence
	var groups [][]any
	switch d.Kind() {
	case Array, Nested:
		groups = make([][]any, 1)
	case Map:
		groups = make([][]any, 2)
	case Tuple:
		groups = make([][]any, len(d.fields))
	case Invalid:
		return TypeDesc{}, 0, valueError(d, nil)
	}
	for _, val := range vals {
		v, err := unwrapValue(val)
		if err != nil {
			return TypeDesc{}, 0, err
		}
		if v == nil {
			continue
		}
		switch d.Kind() {
		case DateTime, DateTime32, DateTime64:
			switch t := v.(type) {
			case time.Time:
				evidence |= instantEvidence
				if t.Nanosecond() != 0 {
					evidence |= fractionEvidence
				}
			case cktype.DateTime64:
				evidence |= instantEvidence
				if t.Time().Nanosecond() != 0 {
					evidence |= fractionEvidence
				}
			case cktype.Ticks64:
				evidence |= instantEvidence
				if t.Precision > 0 {
					evidence |= fractionEvidence
				}
			default:
				if reflect.ValueOf(v).Kind() == reflect.String {
					evidence |= stringEvidence
				}
			}
		case Array, Tuple, Nested:
			items, err := sequence(d, v)
			if err != nil {
				return TypeDesc{}, 0, err
			}
			if err := spend(budget, items.Len()); err != nil {
				return TypeDesc{}, 0, err
			}
			for i := range items.Len() {
				pos := 0
				if d.Kind() == Tuple {
					pos = i
				}
				groups[pos] = append(groups[pos], items.Index(i).Interface())
			}
		case Map:
			entries, _, err := mapEntries(d, v)
			if err != nil {
				return TypeDesc{}, 0, err
			}
			if err := spend(budget, len(entries)); err != nil {
				return TypeDesc{}, 0, err
			}
			for _, entry := range entries {
				groups[0] = append(groups[0], entry.Key)
				groups[1] = append(groups[1], entry.Value)
			}
		}
	}
	if evidence&instantEvidence != 0 {
		d = RebindInstantUTC(d, evidence&fractionEvidence != 0)
	}
	if len(groups) == 0 {
		return d, evidence, nil
	}
	n := *d.typeNode
	n.formatted = ""
	n.fields = slices.Clone(n.fields)
	n.args = slices.Clone(n.args)
	for i, group := range groups {
		if d.Kind() == Nested {
			bound, observed, err := rebind(d.NestedRecord(), group, budget)
			if err != nil {
				return TypeDesc{}, 0, err
			}
			if observed.mixed() {
				return TypeDesc{}, 0, fmt.Errorf("chtype: %s parameter mixes datetime instants with datetime strings", d.Kind())
			}
			evidence |= observed
			n.fields = bound.fields
			continue
		}
		var child *TypeDesc
		if d.Kind() == Tuple {
			child = &n.fields[i].Type
		} else {
			child = &n.args[i]
		}
		bound, observed, err := rebind(*child, group, budget)
		if err != nil {
			return TypeDesc{}, 0, err
		}
		if d.Kind() != Tuple && observed.mixed() {
			return TypeDesc{}, 0, fmt.Errorf("chtype: %s parameter mixes datetime instants with datetime strings", d.Kind())
		}
		evidence |= observed
		*child = bound
	}
	return TypeDesc{&n}, evidence, nil
}
