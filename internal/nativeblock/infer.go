package nativeblock

import (
	"fmt"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/wire"
)

func parseType(typeExpr string) (chtype.TypeDesc, error) {
	if len(typeExpr) > maxTypeLen {
		return chtype.TypeDesc{}, wire.ErrSizeLimitExceeded
	}
	return chtype.Parse(typeExpr)
}

func InferColumn(typeExpr string) (Column, error) {
	desc, err := parseType(typeExpr)
	if err != nil {
		return nil, err
	}
	return InferColumnDesc(desc)
}

func makeColumn[C any, P interface {
	*C
	Column
}]() Column {
	return P(new(C))
}

var simpleColumns = [...]func() Column{
	chtype.Int8:            makeColumn[ColInt8],
	chtype.Int16:           makeColumn[ColInt16],
	chtype.Int32:           makeColumn[ColInt32],
	chtype.Int64:           makeColumn[ColInt64],
	chtype.Int128:          makeColumn[ColInt128],
	chtype.Int256:          makeColumn[ColInt256],
	chtype.UInt8:           makeColumn[ColUInt8],
	chtype.UInt16:          makeColumn[ColUInt16],
	chtype.UInt32:          makeColumn[ColUInt32],
	chtype.UInt64:          makeColumn[ColUInt64],
	chtype.UInt128:         makeColumn[ColUInt128],
	chtype.UInt256:         makeColumn[ColUInt256],
	chtype.Float32:         makeColumn[ColFloat32],
	chtype.Float64:         makeColumn[ColFloat64],
	chtype.BFloat16:        makeColumn[ColBFloat16],
	chtype.Bool:            makeColumn[ColBool],
	chtype.String:          makeColumn[ColString],
	chtype.UUID:            makeColumn[ColUUID],
	chtype.IPv4:            makeColumn[ColIPv4],
	chtype.IPv6:            makeColumn[ColIPv6],
	chtype.Date:            makeColumn[ColDate],
	chtype.Date32:          makeColumn[ColDate32],
	chtype.Time:            makeColumn[ColTime],
	chtype.Point:           makeColumn[ColPoint],
	chtype.Ring:            makeColumn[ColRing],
	chtype.LineString:      makeColumn[ColLineString],
	chtype.MultiPoint:      makeColumn[ColMultiPoint],
	chtype.MultiLineString: makeColumn[ColMultiLineString],
	chtype.Polygon:         makeColumn[ColPolygon],
	chtype.MultiPolygon:    makeColumn[ColMultiPolygon],
	chtype.Nothing:         makeColumn[ColNothing],
	chtype.Null:            makeColumn[ColNothing],
}

func InferColumnDesc(d chtype.TypeDesc) (Column, error) {
	if k := int(d.Kind()); k < len(simpleColumns) && simpleColumns[k] != nil {
		return simpleColumns[k](), nil
	}
	if unit, ok := d.Kind().IntervalUnit(); ok {
		return &ColInterval{Unit: unit}, nil
	}
	switch d.Kind() {
	case chtype.FixedString:
		c := &ColFixedString{Size: d.FixedLen()}
		return c, c.size()
	case chtype.DateTime, chtype.DateTime32:
		loc, err := descriptorLocation(d)
		return &ColDateTime{Location: loc, decl: d.String()}, err
	case chtype.Geometry:
		c := &ColGeometry{}
		c.init()
		return c, nil
	case chtype.DateTime64:
		loc, err := descriptorLocation(d)
		return &ColDateTime64{Precision: d.Precision(), Location: loc, zone: d.Timezone()}, err
	case chtype.Time64:
		return &ColTime64{Precision: d.Precision()}, nil
	case chtype.Decimal:
		spec := d.DecimalSpec()
		width, err := spec.ByteWidth()
		if err != nil {
			return nil, err
		}
		switch width {
		case 4:
			return &ColDecimal32{decimalColumn: newDecimal[int32](d, spec)}, nil
		case 8:
			return &ColDecimal64{decimalColumn: newDecimal[int64](d, spec)}, nil
		case 16:
			return &ColDecimal128{decimalColumn: newDecimal[cktype.Int128](d, spec)}, nil
		default:
			return &ColDecimal256{decimalColumn: newDecimal[cktype.Int256](d, spec)}, nil
		}
	case chtype.Enum8:
		c := &ColEnum8{}
		c.setMembers(d.EnumMembers())
		return c, nil
	case chtype.Enum16:
		c := &ColEnum16{}
		c.setMembers(d.EnumMembers())
		return c, nil
	case chtype.Nullable, chtype.LowCardinality, chtype.Array:
		elem := d.Elem()
		nullableDict := d.Kind() == chtype.LowCardinality && elem.Kind() == chtype.Nullable
		if nullableDict {
			elem = elem.Elem()
		}
		inner, err := InferColumnDesc(elem)
		if err != nil {
			return nil, err
		}
		switch d.Kind() {
		case chtype.Nullable:
			return &ColNullable{Inner: inner}, nil
		case chtype.LowCardinality:
			return &ColLowCardinality{Dictionary: inner, Nullable: nullableDict}, nil
		default:
			return &ColArray{Values: inner, decl: d.String()}, nil
		}
	case chtype.Tuple:
		return inferTuple(d.TupleFields())
	case chtype.Nested:
		t, err := inferTuple(d.NestedFields())
		if err != nil {
			return nil, err
		}
		return &ColArray{Values: t, decl: d.String()}, nil
	case chtype.Map:
		k, err := InferColumnDesc(d.Key())
		if err != nil {
			return nil, err
		}
		v, err := InferColumnDesc(d.Value())
		if err != nil {
			return nil, err
		}
		return &ColMap{Keys: k, Values: v}, nil
	case chtype.SimpleAggregateFunction:
		inner, err := InferColumnDesc(d.AggArgs()[0])
		if err != nil {
			return nil, err
		}
		return &ColSimpleAggregate{Function: d.AggFunc(), Column: inner}, nil
	case chtype.Variant:
		c := &ColVariant{types: d.Variants()}
		if err := checkCount(len(c.types), variantNull); err != nil {
			return nil, err
		}
		for _, t := range c.types {
			col, err := InferColumnDesc(t)
			if err != nil {
				return nil, err
			}
			c.columns = append(c.columns, col)
		}
		return c, nil
	case chtype.Dynamic:
		return &ColDynamic{MaxTypes: d.MaxDynamicTypes(), decl: d.String()}, nil
	case chtype.JSON:
		return newJSON(d)
	case chtype.QBit:
		return NewColQBit(d.Elem().Kind(), d.QBitDim())
	default:
		return nil, fmt.Errorf("nativeblock: unsupported type %q", d.String())
	}
}

func newDecimal[T coefficient](d chtype.TypeDesc, s cktype.DecimalSpec) decimalColumn[T] {
	return decimalColumn[T]{Precision: s.Precision, Scale: s.Scale, decl: d.String()}
}
func inferTuple(fields []chtype.Field) (*ColTuple, error) {
	if err := checkCount(len(fields), maxColumns); err != nil {
		return nil, err
	}
	c := &ColTuple{Fields: make([]NamedColumn, 0, len(fields))}
	for _, f := range fields {
		col, err := InferColumnDesc(f.Type)
		if err != nil {
			return nil, err
		}
		c.Fields = append(c.Fields, NamedColumn{Name: f.Name, Column: col})
	}
	return c, nil
}
