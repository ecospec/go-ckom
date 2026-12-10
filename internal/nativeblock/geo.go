package nativeblock

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/wire"
)

// ColPoint stores typed rows and writes the Native Tuple(Float64, Float64)
// layout, with all X coordinates followed by all Y coordinates.
type ColPoint struct{ values[cktype.Point] }

func (*ColPoint) Type() string { return "Point" }

func (c *ColPoint) AppendAny(v any) error {
	p, ok := v.(cktype.Point)
	if !ok {
		return badValue(c.Type(), v)
	}
	if err := p.Validate(); err != nil {
		return err
	}
	return c.values.AppendAny(p)
}

func (c *ColPoint) encode(w output) error {
	for _, p := range c.Data {
		if err := p.Validate(); err != nil {
			return err
		}
	}
	if w.validating {
		return w.Err()
	}
	for axis := range 2 {
		if err := encodeValues(w, c.Data, func(w output, p cktype.Point) error {
			return w.WriteFloat64(p[axis])
		}); err != nil {
			return err
		}
	}
	return w.Err()
}

func (c *ColPoint) DecodeColumn(r *wire.Reader, rows int) error {
	if err := checkCount(rows, maxItems); err != nil {
		return err
	}
	c.Reset()
	c.Data = slices.Grow(c.Data, min(rows, 256))
	for range rows {
		x, err := r.ReadFloat64()
		if err != nil {
			c.Reset()
			return err
		}
		c.Data = append(c.Data, cktype.Point{x, 0})
	}
	for i := range c.Data {
		y, err := r.ReadFloat64()
		if err == nil {
			c.Data[i][1] = y
			err = c.Data[i].Validate()
		}
		if err != nil {
			c.truncate(i)
			return err
		}
	}
	return nil
}

type ColRing = geoArray[cktype.Ring, cktype.Point, ColPoint]
type ColLineString = geoArray[cktype.LineString, cktype.Point, ColPoint]
type ColMultiPoint = geoArray[cktype.MultiPoint, cktype.Point, ColPoint]
type ColMultiLineString = geoArray[cktype.MultiLineString, cktype.LineString, ColLineString]
type ColPolygon = geoArray[cktype.Polygon, cktype.Ring, ColRing]
type ColMultiPolygon = geoArray[cktype.MultiPolygon, cktype.Polygon, ColPolygon]

// Geo rows share the Array wire layout and use typed elements at the row API.
type geoArray[G ~[]E, E any, C any] struct {
	arr   ColArray
	child C
}

func (c *geoArray[G, E, C]) init() {
	if c.arr.Values == nil {
		c.arr.Values = any(&c.child).(Column)
	}
}
func (*geoArray[G, E, C]) Type() string {
	var g G
	switch any(g).(type) {
	case cktype.Ring:
		return "Ring"
	case cktype.LineString:
		return "LineString"
	case cktype.MultiPoint:
		return "MultiPoint"
	case cktype.MultiLineString:
		return "MultiLineString"
	case cktype.Polygon:
		return "Polygon"
	default:
		return "MultiPolygon"
	}
}
func (c *geoArray[G, E, C]) Rows() int            { return c.arr.Rows() }
func (c *geoArray[G, E, C]) Reset()               { c.init(); c.arr.Reset() }
func (c *geoArray[G, E, C]) truncate(n int)       { c.arr.truncate(n) }
func (c *geoArray[G, E, C]) appendDefault() error { c.init(); return c.arr.appendDefault() }
func (c *geoArray[G, E, C]) AppendAny(v any) error {
	c.init()
	g, ok := v.(G)
	if !ok {
		if s, ok := v.([]E); ok {
			g = G(s)
		} else {
			return badValue(c.Type(), v)
		}
	}
	start := c.arr.Values.Rows()
	if len(g) > maxItems-start {
		return wire.ErrSizeLimitExceeded
	}
	for _, p := range g {
		if err := c.arr.Values.AppendAny(p); err != nil {
			truncate(c.arr.Values, start)
			return err
		}
	}
	return c.arr.appendDefault()
}
func (c *geoArray[G, E, C]) RowAny(row int) any {
	start, end := offsetEnd(c.arr.Offsets, row-1), offsetEnd(c.arr.Offsets, row)
	out := make(G, end-start)
	for i := range out {
		out[i] = c.arr.Values.RowAny(start + i).(E)
	}
	return out
}
func (c *geoArray[G, E, C]) encode(w output) error { c.init(); return c.arr.encode(w) }
func (c *geoArray[G, E, C]) DecodeColumn(r *wire.Reader, rows int) error {
	c.init()
	return c.arr.DecodeColumn(r, rows)
}
func (*geoArray[G, E, C]) jsonValue(raw jsontext.Value) (any, error) {
	var v G
	err := json.Unmarshal(raw, &v)
	return v, err
}

// ColGeometry encodes and decodes ClickHouse Geometry columns using the fixed
// Variant(LineString, MultiLineString, MultiPolygon, Point, Polygon, Ring, MultiPoint) wire layout.
type ColGeometry struct {
	denseColumns
}

func (c *ColGeometry) init() {
	if len(c.columns) == 0 {
		c.columns = []Column{
			&ColLineString{},      // 0
			&ColMultiLineString{}, // 1
			&ColMultiPolygon{},    // 2
			&ColPoint{},           // 3
			&ColPolygon{},         // 4
			&ColRing{},            // 5
			&ColMultiPoint{},      // 6
		}
	}
}

func (*ColGeometry) Type() string            { return "Geometry" }
func (c *ColGeometry) Rows() int               { return c.denseColumns.Rows() }
func (c *ColGeometry) Reset()                { c.init(); c.denseColumns.Reset() }
func (c *ColGeometry) truncate(n int)        { c.denseColumns.truncate(n) }
func (c *ColGeometry) appendDefault() error  { c.init(); return c.denseColumns.appendDefault() }
func (c *ColGeometry) At(row int) cktype.Geometry {
	return c.RowAny(row).(cktype.Geometry)
}
func (c *ColGeometry) RowAny(row int) any {
	_, v := c.row(row)
	if v == nil {
		return cktype.NullGeometry()
	}
	g, _ := cktype.NewGeometry(v)
	return g
}
func (c *ColGeometry) AppendAny(v any) error {
	c.init()
	if v == nil {
		return c.appendDefault()
	}
	if g, ok := v.(cktype.Geometry); ok {
		if g.IsNull() {
			return c.appendDefault()
		}
		v = g.Value()
	}
	switch x := v.(type) {
	case cktype.LineString:
		return c.appendMember(0, x)
	case cktype.MultiLineString:
		return c.appendMember(1, x)
	case cktype.MultiPolygon:
		return c.appendMember(2, x)
	case cktype.Point:
		return c.appendMember(3, x)
	case cktype.Polygon:
		return c.appendMember(4, x)
	case cktype.Ring:
		return c.appendMember(5, x)
	case cktype.MultiPoint:
		return c.appendMember(6, x)
	default:
		return badValue(c.Type(), v)
	}
}
func (c *ColGeometry) encode(w output) error {
	c.init()
	return c.encodeBody(w, variantLayout())
}
func (c *ColGeometry) DecodeColumn(r *wire.Reader, rows int) error {
	c.init()
	return c.decodeBody(r, rows, variantLayout())
}
func (c *ColGeometry) encodeState(w output) error {
	c.init()
	return encodeStateMode(w, 0, c.columns...)
}
func (c *ColGeometry) decodeState(r *wire.Reader, depth int) error {
	c.init()
	return decodeStateMode(r, depth, "Geometry", 0, c.columns...)
}
