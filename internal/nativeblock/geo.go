package nativeblock

import (
	"encoding/json/jsontext"
	"encoding/json/v2"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/wire"
)

type ColRing struct {
	geoArray[cktype.Ring, cktype.Point, ColPoint]
}
type ColLineString struct {
	geoArray[cktype.LineString, cktype.Point, ColPoint]
}
type ColMultiLineString struct {
	geoArray[cktype.MultiLineString, cktype.LineString, ColLineString]
}
type ColPolygon struct {
	geoArray[cktype.Polygon, cktype.Ring, ColRing]
}
type ColMultiPolygon struct {
	geoArray[cktype.MultiPolygon, cktype.Polygon, ColPolygon]
}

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
func (c *geoArray[G, E, C]) EncodeColumn(w *wire.Writer) error { return c.encode(output{Writer: w}) }
func (c *geoArray[G, E, C]) encode(w output) error             { c.init(); return c.arr.encode(w) }
func (c *geoArray[G, E, C]) DecodeColumn(r *wire.Reader, rows int) error {
	c.init()
	return c.arr.DecodeColumn(r, rows)
}
func (*geoArray[G, E, C]) jsonValue(raw jsontext.Value) (any, error) {
	var v G
	err := json.Unmarshal(raw, &v)
	return v, err
}
