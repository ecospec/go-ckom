package fn

import (
	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

// Geometry formatting, WKT parsing, and polygon operations.

func WKT(g ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("wkt", ckom.String().TypeInfo(), g)
}
func SVG(g ckom.AnyExpr, style ...any) ckom.Expr[string] {
	if len(style) > 1 {
		return invalidExpr[string]("svg accepts at most one style string")
	}
	args := []ckom.AnyExpr{g}
	if len(style) == 1 {
		args = append(args, stringArg(style[0]))
	}
	return ckom.TypedFuncExpr[string]("svg", ckom.String().TypeInfo(), args...)
}
func ReadWKTPoint(wkt any) ckom.Expr[cktype.Point] {
	return ckom.TypedFuncExpr[cktype.Point]("readWKTPoint", ckom.Point().TypeInfo(), stringArg(wkt))
}
func ReadWKTRing(wkt any) ckom.Expr[cktype.Ring] {
	return ckom.TypedFuncExpr[cktype.Ring]("readWKTRing", ckom.Ring().TypeInfo(), stringArg(wkt))
}
func ReadWKTLineString(wkt any) ckom.Expr[cktype.LineString] {
	return ckom.TypedFuncExpr[cktype.LineString]("readWKTLineString", ckom.LineString().TypeInfo(), stringArg(wkt))
}
func ReadWKTMultiLineString(wkt any) ckom.Expr[cktype.MultiLineString] {
	return ckom.TypedFuncExpr[cktype.MultiLineString]("readWKTMultiLineString", ckom.MultiLineString().TypeInfo(), stringArg(wkt))
}
func ReadWKTPolygon(wkt any) ckom.Expr[cktype.Polygon] {
	return ckom.TypedFuncExpr[cktype.Polygon]("readWKTPolygon", ckom.Polygon().TypeInfo(), stringArg(wkt))
}
func ReadWKTMultiPolygon(wkt any) ckom.Expr[cktype.MultiPolygon] {
	return ckom.TypedFuncExpr[cktype.MultiPolygon]("readWKTMultiPolygon", ckom.MultiPolygon().TypeInfo(), stringArg(wkt))
}
func ReadWKTMultiPoint(wkt any) ckom.Expr[cktype.MultiPoint] {
	return ckom.TypedFuncExpr[cktype.MultiPoint]("readWKTMultiPoint", ckom.MultiPoint().TypeInfo(), stringArg(wkt))
}
func PointInPolygon(point, polygon ckom.AnyExpr, more ...ckom.AnyExpr) ckom.BoolExpr {
	args := append([]ckom.AnyExpr{point, polygon}, more...)
	return ckom.TypedFuncExpr[bool]("pointInPolygon", ckom.Bool().TypeInfo(), args...)
}
func PointInEllipses(x, y ckom.AnyExpr, ellipses ...ckom.AnyExpr) ckom.BoolExpr {
	args := append([]ckom.AnyExpr{x, y}, ellipses...)
	return ckom.TypedFuncExpr[bool]("pointInEllipses", ckom.Bool().TypeInfo(), args...)
}
func PolygonAreaCartesian(polygon ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("polygonAreaCartesian", ckom.Float64().TypeInfo(), polygon)
}
func PolygonAreaSpherical(polygon ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("polygonAreaSpherical", ckom.Float64().TypeInfo(), polygon)
}
func PolygonPerimeterCartesian(polygon ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("polygonPerimeterCartesian", ckom.Float64().TypeInfo(), polygon)
}
func PolygonPerimeterSpherical(polygon ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("polygonPerimeterSpherical", ckom.Float64().TypeInfo(), polygon)
}
func PolygonConvexHullCartesian(polygon ckom.AnyExpr) ckom.Expr[cktype.Polygon] {
	return ckom.TypedFuncExpr[cktype.Polygon]("polygonConvexHullCartesian", ckom.Polygon().TypeInfo(), polygon)
}
func PolygonMinimumRotatedRectangleCartesian(polygon ckom.AnyExpr) ckom.Expr[cktype.Polygon] {
	return ckom.TypedFuncExpr[cktype.Polygon]("polygonMinimumRotatedRectangleCartesian", ckom.Polygon().TypeInfo(), polygon)
}
func PolygonsIntersectionCartesian(a, b ckom.AnyExpr) ckom.Expr[cktype.MultiPolygon] {
	return ckom.TypedFuncExpr[cktype.MultiPolygon]("polygonsIntersectionCartesian", ckom.MultiPolygon().TypeInfo(), a, b)
}
func PolygonsUnionCartesian(a, b ckom.AnyExpr) ckom.Expr[cktype.MultiPolygon] {
	return ckom.TypedFuncExpr[cktype.MultiPolygon]("polygonsUnionCartesian", ckom.MultiPolygon().TypeInfo(), a, b)
}
func PolygonsSymDifferenceCartesian(a, b ckom.AnyExpr) ckom.Expr[cktype.MultiPolygon] {
	return ckom.TypedFuncExpr[cktype.MultiPolygon]("polygonsSymDifferenceCartesian", ckom.MultiPolygon().TypeInfo(), a, b)
}
func PolygonsEqualsCartesian(a, b ckom.AnyExpr) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("polygonsEqualsCartesian", ckom.Bool().TypeInfo(), a, b)
}
func PolygonsWithinCartesian(a, b ckom.AnyExpr) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("polygonsWithinCartesian", ckom.Bool().TypeInfo(), a, b)
}
func AreaCartesian(g ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("areaCartesian", ckom.Float64().TypeInfo(), g)
}
func AreaSpherical(g ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("areaSpherical", ckom.Float64().TypeInfo(), g)
}
func PerimeterCartesian(g ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("perimeterCartesian", ckom.Float64().TypeInfo(), g)
}
func PerimeterSpherical(g ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("perimeterSpherical", ckom.Float64().TypeInfo(), g)
}
func ExteriorRing(polygon ckom.AnyExpr) ckom.Expr[cktype.Ring] {
	return ckom.TypedFuncExpr[cktype.Ring]("exteriorRing", ckom.Ring().TypeInfo(), polygon)
}
func InteriorRingN(polygon ckom.AnyExpr, index any) ckom.Expr[cktype.Ring] {
	n := integerExpr(index, true)
	if n == nil {
		return invalidExpr[cktype.Ring]("ST_InteriorRingN index must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[cktype.Ring]("ST_InteriorRingN", ckom.Ring().TypeInfo(), polygon, n)
}

// Geographic distances and Geohash.

func GeoDistance(lon1, lat1, lon2, lat2 ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("geoDistance", ckom.Float64().TypeInfo(), lon1, lat1, lon2, lat2)
}
func GreatCircleDistance(lon1, lat1, lon2, lat2 ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("greatCircleDistance", ckom.Float64().TypeInfo(), lon1, lat1, lon2, lat2)
}
func GreatCircleAngle(lon1, lat1, lon2, lat2 ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("greatCircleAngle", ckom.Float64().TypeInfo(), lon1, lat1, lon2, lat2)
}
func GeohashEncode(lon, lat ckom.AnyExpr, precision ...any) ckom.Expr[string] {
	if len(precision) > 1 {
		return invalidExpr[string]("geohashEncode accepts at most one precision")
	}
	args := []ckom.AnyExpr{lon, lat}
	if len(precision) == 1 {
		p := integerExpr(precision[0], true)
		if p == nil {
			return invalidExpr[string]("geohashEncode precision must be a nonnegative integer or expression")
		}
		args = append(args, p)
	}
	return ckom.TypedFuncExpr[string]("geohashEncode", ckom.String().TypeInfo(), args...)
}
func GeohashDecode(hash any) ckom.Expr[ckom.Pair[float64, float64]] {
	return ckom.TypedFuncExpr[ckom.Pair[float64, float64]]("geohashDecode", ckom.Tuple2(ckom.Float64(), ckom.Float64()).TypeInfo(), stringArg(hash))
}
func GeohashesInBox(lonMin, latMin, lonMax, latMax ckom.AnyExpr, precision any) ckom.Expr[[]string] {
	p := integerExpr(precision, true)
	if p == nil {
		return invalidExpr[[]string]("geohashesInBox precision must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[[]string]("geohashesInBox", ckom.Array(ckom.String()).TypeInfo(), lonMin, latMin, lonMax, latMax, p)
}

// H3 functions.

func GeoToH3(lon, lat ckom.AnyExpr, resolution any) ckom.Expr[uint64] {
	r := integerExpr(resolution, true)
	if r == nil {
		return invalidExpr[uint64]("geoToH3 resolution must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[uint64]("geoToH3", ckom.UInt64().TypeInfo(), lon, lat, r)
}
func H3ToGeo(h3Index ckom.AnyExpr) ckom.Expr[ckom.Pair[float64, float64]] {
	return ckom.TypedFuncExpr[ckom.Pair[float64, float64]]("h3ToGeo", ckom.Tuple2(ckom.Float64(), ckom.Float64()).TypeInfo(), h3Index)
}
func H3ToCenterChild(h3Index ckom.AnyExpr, resolution any) ckom.Expr[uint64] {
	r := integerExpr(resolution, true)
	if r == nil {
		return invalidExpr[uint64]("h3ToCenterChild resolution must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[uint64]("h3ToCenterChild", ckom.UInt64().TypeInfo(), h3Index, r)
}
func H3ToParent(h3Index ckom.AnyExpr, resolution any) ckom.Expr[uint64] {
	r := integerExpr(resolution, true)
	if r == nil {
		return invalidExpr[uint64]("h3ToParent resolution must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[uint64]("h3ToParent", ckom.UInt64().TypeInfo(), h3Index, r)
}
func H3ToChildren(h3Index ckom.AnyExpr, resolution any) ckom.Expr[[]uint64] {
	r := integerExpr(resolution, true)
	if r == nil {
		return invalidExpr[[]uint64]("h3ToChildren resolution must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[[]uint64]("h3ToChildren", ckom.Array(ckom.UInt64()).TypeInfo(), h3Index, r)
}
func H3GetResolution(h3Index ckom.AnyExpr) ckom.Expr[uint8] {
	return ckom.TypedFuncExpr[uint8]("h3GetResolution", ckom.UInt8().TypeInfo(), h3Index)
}
func H3IsValid(h3Index ckom.AnyExpr) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("h3IsValid", ckom.Bool().TypeInfo(), h3Index)
}
func H3EdgeAngle(resolution any) ckom.Expr[float64] {
	r := integerExpr(resolution, true)
	if r == nil {
		return invalidExpr[float64]("h3EdgeAngle resolution must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[float64]("h3EdgeAngle", ckom.Float64().TypeInfo(), r)
}
func H3EdgeLengthM(resolution any) ckom.Expr[float64] {
	r := integerExpr(resolution, true)
	if r == nil {
		return invalidExpr[float64]("h3EdgeLengthM resolution must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[float64]("h3EdgeLengthM", ckom.Float64().TypeInfo(), r)
}
func H3EdgeLengthKm(resolution any) ckom.Expr[float64] {
	r := integerExpr(resolution, true)
	if r == nil {
		return invalidExpr[float64]("h3EdgeLengthKm resolution must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[float64]("h3EdgeLengthKm", ckom.Float64().TypeInfo(), r)
}
func H3ExactEdgeLengthM(edge ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("h3ExactEdgeLengthM", ckom.Float64().TypeInfo(), edge)
}
func H3ExactEdgeLengthKm(edge ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("h3ExactEdgeLengthKm", ckom.Float64().TypeInfo(), edge)
}
func H3ExactEdgeLengthRads(edge ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("h3ExactEdgeLengthRads", ckom.Float64().TypeInfo(), edge)
}
func H3CellAreaM2(h3Index ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("h3CellAreaM2", ckom.Float64().TypeInfo(), h3Index)
}
func H3CellAreaRads2(h3Index ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("h3CellAreaRads2", ckom.Float64().TypeInfo(), h3Index)
}
func H3HexRing(origin ckom.AnyExpr, k any) ckom.Expr[[]uint64] {
	kv := integerExpr(k, true)
	if kv == nil {
		return invalidExpr[[]uint64]("h3HexRing k must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[[]uint64]("h3HexRing", ckom.Array(ckom.UInt64()).TypeInfo(), origin, kv)
}
func H3KRing(origin ckom.AnyExpr, k any) ckom.Expr[[]uint64] {
	kv := integerExpr(k, true)
	if kv == nil {
		return invalidExpr[[]uint64]("h3kRing k must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[[]uint64]("h3kRing", ckom.Array(ckom.UInt64()).TypeInfo(), origin, kv)
}
func H3Distance(a, b ckom.AnyExpr) ckom.Expr[int64] {
	return ckom.TypedFuncExpr[int64]("h3Distance", ckom.Int64().TypeInfo(), a, b)
}
func H3IndexesAreNeighbors(a, b ckom.AnyExpr) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("h3IndexesAreNeighbors", ckom.Bool().TypeInfo(), a, b)
}
func H3ToString(h3Index ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("h3ToString", ckom.String().TypeInfo(), h3Index)
}
func StringToH3(s any) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("stringToH3", ckom.UInt64().TypeInfo(), stringArg(s))
}
func H3IsResClassIII(h3Index ckom.AnyExpr) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("h3IsResClassIII", ckom.Bool().TypeInfo(), h3Index)
}
func H3IsPentagon(h3Index ckom.AnyExpr) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("h3IsPentagon", ckom.Bool().TypeInfo(), h3Index)
}
func H3GetBaseCell(h3Index ckom.AnyExpr) ckom.Expr[uint8] {
	return ckom.TypedFuncExpr[uint8]("h3GetBaseCell", ckom.UInt8().TypeInfo(), h3Index)
}
func H3GetFaces(h3Index ckom.AnyExpr) ckom.Expr[[]uint8] {
	return ckom.TypedFuncExpr[[]uint8]("h3GetFaces", ckom.Array(ckom.UInt8()).TypeInfo(), h3Index)
}
func H3Line(start, end ckom.AnyExpr) ckom.Expr[[]uint64] {
	return ckom.TypedFuncExpr[[]uint64]("h3Line", ckom.Array(ckom.UInt64()).TypeInfo(), start, end)
}
func H3PolygonToCells(polygon ckom.AnyExpr, resolution any) ckom.Expr[[]uint64] {
	r := integerExpr(resolution, true)
	if r == nil {
		return invalidExpr[[]uint64]("h3PolygonToCells resolution must be a nonnegative integer or expression")
	}
	return ckom.TypedFuncExpr[[]uint64]("h3PolygonToCells", ckom.Array(ckom.UInt64()).TypeInfo(), polygon, r)
}

// S2 and coordinate projection functions.

func GeoToS2(lon, lat ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("geoToS2", ckom.UInt64().TypeInfo(), lon, lat)
}
func S2ToGeo(s2Index ckom.AnyExpr) ckom.Expr[ckom.Pair[float64, float64]] {
	return ckom.TypedFuncExpr[ckom.Pair[float64, float64]]("s2ToGeo", ckom.Tuple2(ckom.Float64(), ckom.Float64()).TypeInfo(), s2Index)
}
func S2CapContains(center, degrees, point ckom.AnyExpr) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("s2CapContains", ckom.Bool().TypeInfo(), center, degrees, point)
}
func S2CapUnion(c1, r1, c2, r2 ckom.AnyExpr) ckom.Expr[ckom.Pair[uint64, float64]] {
	return ckom.TypedFuncExpr[ckom.Pair[uint64, float64]]("s2CapUnion", ckom.Tuple2(ckom.UInt64(), ckom.Float64()).TypeInfo(), c1, r1, c2, r2)
}
func S2RectAdd(lo, hi, point ckom.AnyExpr) ckom.Expr[ckom.Pair[uint64, uint64]] {
	return ckom.TypedFuncExpr[ckom.Pair[uint64, uint64]]("s2RectAdd", ckom.Tuple2(ckom.UInt64(), ckom.UInt64()).TypeInfo(), lo, hi, point)
}
func S2RectContains(lo, hi, point ckom.AnyExpr) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("s2RectContains", ckom.Bool().TypeInfo(), lo, hi, point)
}
func S2RectUnion(lo1, hi1, lo2, hi2 ckom.AnyExpr) ckom.Expr[ckom.Pair[uint64, uint64]] {
	return ckom.TypedFuncExpr[ckom.Pair[uint64, uint64]]("s2RectUnion", ckom.Tuple2(ckom.UInt64(), ckom.UInt64()).TypeInfo(), lo1, hi1, lo2, hi2)
}
func S2RectIntersection(lo1, hi1, lo2, hi2 ckom.AnyExpr) ckom.Expr[ckom.Pair[uint64, uint64]] {
	return ckom.TypedFuncExpr[ckom.Pair[uint64, uint64]]("s2RectIntersection", ckom.Tuple2(ckom.UInt64(), ckom.UInt64()).TypeInfo(), lo1, hi1, lo2, hi2)
}
func S2CellsIntersect(a, b ckom.AnyExpr) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("s2CellsIntersect", ckom.Bool().TypeInfo(), a, b)
}
func S2GetNeighbors(s2Index ckom.AnyExpr) ckom.Expr[[]uint64] {
	return ckom.TypedFuncExpr[[]uint64]("s2GetNeighbors", ckom.Array(ckom.UInt64()).TypeInfo(), s2Index)
}
func GeoToUTM(lon, lat ckom.AnyExpr) ckom.Expr[string] {
	return ckom.TypedFuncExpr[string]("geoToUTM", ckom.String().TypeInfo(), lon, lat)
}
func geoArg(v any) ckom.AnyExpr {
	if v == nil {
		return invalidExpr[any]("UTMToGeo argument cannot be nil")
	}
	if expr, ok := v.(ckom.AnyExpr); ok {
		return expr
	}
	return ckom.LiteralAny(v)
}

func UTMToGeo(easting, northing, zone, isNorth any) ckom.Expr[cktype.Point] {
	return ckom.TypedFuncExpr[cktype.Point]("UTMToGeo", ckom.Point().TypeInfo(), geoArg(easting), geoArg(northing), geoArg(zone), geoArg(isNorth))
}
func GeoToMGRS(lon, lat ckom.AnyExpr, precision ...any) ckom.Expr[string] {
	if len(precision) > 1 {
		return invalidExpr[string]("geoToMGRS accepts at most one precision")
	}
	args := []ckom.AnyExpr{lon, lat}
	if len(precision) == 1 {
		p := integerExpr(precision[0], true)
		if p == nil {
			return invalidExpr[string]("geoToMGRS precision must be a nonnegative integer or expression")
		}
		args = append(args, p)
	}
	return ckom.TypedFuncExpr[string]("geoToMGRS", ckom.String().TypeInfo(), args...)
}
func MGRSToGeo(mgrs any) ckom.Expr[ckom.Pair[float64, float64]] {
	return ckom.TypedFuncExpr[ckom.Pair[float64, float64]]("MGRSToGeo", ckom.Tuple2(ckom.Float64(), ckom.Float64()).TypeInfo(), stringArg(mgrs))
}
