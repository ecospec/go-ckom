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

func InferColumnDesc(d chtype.TypeDesc) (Column, error) {
	switch d.Kind() {
	case chtype.Int8:
		return &ColInt8{}, nil
	case chtype.Int16:
		return &ColInt16{}, nil
	case chtype.Int32:
		return &ColInt32{}, nil
	case chtype.Int64:
		return &ColInt64{}, nil
	case chtype.Int128:
		return &ColInt128{}, nil
	case chtype.Int256:
		return &ColInt256{}, nil
	case chtype.UInt8:
		return &ColUInt8{}, nil
	case chtype.UInt16:
		return &ColUInt16{}, nil
	case chtype.UInt32:
		return &ColUInt32{}, nil
	case chtype.UInt64:
		return &ColUInt64{}, nil
	case chtype.UInt128:
		return &ColUInt128{}, nil
	case chtype.UInt256:
		return &ColUInt256{}, nil
	case chtype.Float32:
		return &ColFloat32{}, nil
	case chtype.Float64:
		return &ColFloat64{}, nil
	case chtype.BFloat16:
		return &ColBFloat16{}, nil
	case chtype.Bool:
		return &ColBool{}, nil
	case chtype.String:
		return &ColString{}, nil
	case chtype.FixedString:
		c := &ColFixedString{Size: d.FixedLen()}
		return c, c.size()
	case chtype.UUID:
		return &ColUUID{}, nil
	case chtype.IPv4:
		return &ColIPv4{}, nil
	case chtype.IPv6:
		return &ColIPv6{}, nil
	case chtype.Date:
		return &ColDate{}, nil
	case chtype.Date32:
		return &ColDate32{}, nil
	case chtype.DateTime:
		loc, err := descriptorLocation(d)
		return &ColDateTime{Location: loc, zone: d.Timezone()}, err
	case chtype.DateTime64:
		loc, err := descriptorLocation(d)
		return &ColDateTime64{Precision: d.Precision(), Location: loc, zone: d.Timezone()}, err
	case chtype.Time:
		return &ColTime{}, nil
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
			return &ColArray{Values: inner}, nil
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
		return &ColSimpleAggregate{Function: d.AggFunc(), Inner: inner}, nil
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
	case chtype.Point:
		return &ColPoint{}, nil
	case chtype.Ring:
		return &ColRing{}, nil
	case chtype.LineString:
		return &ColLineString{}, nil
	case chtype.MultiLineString:
		return &ColMultiLineString{}, nil
	case chtype.Polygon:
		return &ColPolygon{}, nil
	case chtype.MultiPolygon:
		return &ColMultiPolygon{}, nil
	case chtype.Nothing, chtype.Null:
		return &ColNothing{}, nil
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
