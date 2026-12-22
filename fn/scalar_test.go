package fn

import (
	"maps"
	"net/netip"
	"strings"
	"testing"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func TestStringFunctions(t *testing.T) {
	type label string
	s := raw("s", parseType[label](t, "LowCardinality(String)"))
	txt := raw("txt", ckom.String())
	re := raw("re", ckom.String())
	checkExprs(t,
		expressionCase{Lower(s), "lower(s)", "String"},
		expressionCase{Upper(s), "upper(s)", "String"},
		expressionCase{Trim(s), "trim(s)", "String"},
		expressionCase{Substring(s, -3), "substring(s, -3)", "String"},
		expressionCase{Substring(s, uint16(2), ckom.LiteralAny(4)), "substring(s, 2, 4)", "String"},
		expressionCase{Concat(s, txt), "concat(s, txt)", "String"},
		expressionCase{Match(s, re), "match(s, re)", "Bool"},
		expressionCase{Extract(s, re), "extract(s, re)", "String"},
		expressionCase{ReplaceAll(s, re, txt), "replaceAll(s, re, txt)", "String"},
	)
	out, err := ckom.Select(Match(s, "a\\b'?"), Extract(s, "(\\w+)"), ReplaceAll(s, "old", "new'\\")).ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	want := "SELECT match(s, {orm_param1:String}), extract(s, {orm_param2:String}), replaceAll(s, {orm_param3:String}, {orm_param4:String})"
	if out.Statement != want ||
		!maps.Equal(out.Params, map[string]any{"orm_param1": "a\\b'?", "orm_param2": "(\\w+)", "orm_param3": "old", "orm_param4": "new'\\"}) ||
		!maps.Equal(out.HTTPParams, map[string]string{"orm_param1": "a\\\\b'?", "orm_param2": "(\\\\w+)", "orm_param3": "old", "orm_param4": "new'\\\\"}) {
		t.Fatalf("unexpected string function result %+v", out)
	}
	invalid(t, Concat(), "at least one")
	invalid(t, Match(s, 1), "string or expression")
	invalid(t, Extract(s, nil), "string or expression")
	invalid(t, ReplaceAll(s, re, false), "string or expression")
	invalid(t, Substring(s, 1.2), "offset must")
}

func TestConditionalFunctions(t *testing.T) {
	n := raw("n", ckom.LowCardinality(ckom.Nullable(ckom.String())))
	a := raw("a", ckom.LowCardinality(ckom.String()))
	b := raw("b", ckom.String())
	u := raw("u", ckom.UInt8())
	p := raw("p", ckom.Bool())
	checkExprs(t,
		expressionCase{Coalesce[string](a, b), "coalesce(a, b)", "String"},
		expressionCase{Coalesce[string](n, a), "coalesce(n, a)", "String"},
		expressionCase{Coalesce[string](a, n), "coalesce(a, n)", "String"},
		expressionCase{Coalesce[cktype.Option[string]](n, n), "coalesce(n, n)", "Nullable(String)"},
		expressionCase{Coalesce[any](u, b), "coalesce(u, b)", ""},
		expressionCase{Coalesce[string](raw[string]("opaque"), a), "coalesce(opaque, a)", ""},
		expressionCase{NullIf(a, b), "nullIf(a, b)", "Nullable(String)"},
		expressionCase{NullIf(raw[string]("opaque"), b), "nullIf(opaque, b)", ""},
		expressionCase{If(p, a, b), "if(p, a, b)", "String"},
		expressionCase{MultiIf[string](p, a, p, b, a), "multiIf(p, a, p, b, a)", "String"},
		expressionCase{MultiIf[any](p, a, u), "multiIf(p, a, u)", ""},
	)
	invalid(t, Coalesce[string](), "at least one")
	invalid(t, MultiIf[string](p, a), "odd number")
	invalid(t, MultiIf[string](p, a, p, b), "odd number")
}

func TestJSONFunctions(t *testing.T) {
	tb := ckom.NewTableBuilder("docs", ckom.Memory{})
	doc := ckom.AddColumn(tb, ckom.Column("doc", ckom.JSON(ckom.JSONHintPath("a.b", ckom.UInt64()))))
	path := JSONPath[uint64](doc, "a.b")
	plain := JSONPath(doc, "name", ckom.String())
	out, err := ckom.From(tb.Build()).Select(path, plain, JSONAllPaths(doc)).ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.Statement, "`docs`.`doc`.a.b") || !strings.Contains(out.Statement, "`docs`.`doc`.name") ||
		!strings.Contains(out.Statement, "JSONAllPaths(`docs`.`doc`)") ||
		out.Metadata.Projections[0].Type.Kind() != "UInt64" || out.Metadata.Projections[1].Type.Kind() != "String" ||
		out.Metadata.Projections[2].Type.String() != "Array(String)" {
		t.Fatalf("unexpected JSON path result %+v", out)
	}
	j := raw("j", ckom.String())
	d := raw("d", ckom.Dynamic())
	v := raw("v", ckom.Variant(ckom.UInt8(), ckom.String()))
	checkExprs(t,
		expressionCase{JSONExtract(j, ckom.UInt8()), "JSONExtract(j, 'UInt8')", "UInt8"},
		expressionCase{JSONExtract(j, ckom.Array(ckom.UInt8()), "a'b", -1, uint32(3), ckom.LiteralAny("tail")), "JSONExtract(j, 'a\\'b', -1, 3, 'tail', 'Array(UInt8)')", "Array(UInt8)"},
		expressionCase{JSONExtract(j, ckom.DateTime("UTC"), "ts"), "JSONExtract(j, 'ts', 'DateTime(\\'UTC\\')')", datetimeType("UTC")},
		expressionCase{DynamicType(d), "dynamicType(d)", "String"},
		expressionCase{VariantType(v), "variantType(v)", "String"},
	)
	jsonParam := ckom.Param(ckom.String(), `{"key":1}`)
	pathParam := ckom.Param(ckom.String(), "key")
	c, err := ckom.Select(JSONExtract(jsonParam, ckom.Int32(), pathParam)).ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	if c.Statement != "SELECT JSONExtract({orm_param1:String}, {orm_param2:String}, 'Int32')" ||
		!maps.Equal(c.HTTPParams, map[string]string{"orm_param1": `{"key":1}`, "orm_param2": "key"}) {
		t.Fatalf("unexpected JSONExtract params %+v", c)
	}
	invalid(t, JSONExtract(j, ckom.DataType[int]{}), "valid return type")
	invalid(t, JSONExtract(j, ckom.UInt8(), 1.5), "path segments")
	_, err = ckom.From(tb.Build()).Select(JSONPath[uint64](doc, "a;DROP")).ToSQL()
	checkValidation(t, err, "")
	_, err = ckom.From(tb.Build()).Select(JSONPath(doc, "a", ckom.String(), ckom.String())).ToSQL()
	checkValidation(t, err, "at most one type")
}

func TestTuplesAndCalls(t *testing.T) {
	s := raw("s", ckom.LowCardinality(ckom.String()))
	n := raw("n", ckom.UInt8())
	d := raw("d", ckom.Decimal(10, 2))
	pair := Tuple2(s, n)
	named := raw("t", parseType[any](t, "Tuple(id UInt8, label String)"))
	checkExprs(t,
		expressionCase{pair, "tuple(s, n)", "Tuple(String, UInt8)"},
		expressionCase{Tuple3(s, n, d), "tuple(s, n, d)", "Tuple(String, UInt8, Decimal(10, 2))"},
		expressionCase{Tuple2(raw[string]("opaque"), n), "tuple(opaque, n)", ""},
		expressionCase{Tuple3(s, raw[uint8]("opaque"), d), "tuple(s, opaque, d)", ""},
		expressionCase{TupleElement[uint8](pair, uint16(2)), "tupleElement(tuple(s, n), 2)", "UInt8"},
		expressionCase{TupleElement[string](named, "label"), "tupleElement(t, 'label')", "String"},
		expressionCase{TupleElement[uint8](named, 3, n), "tupleElement(t, 3, n)", "UInt8"},
		expressionCase{TupleElement[uint8](named, "missing", n), "tupleElement(t, 'missing', n)", "UInt8"},
		expressionCase{TupleElement[any](raw[any]("opaque"), 1), "tupleElement(opaque, 1)", ""},
		expressionCase{CityHash64(s, n), "cityHash64(s, n)", "UInt64"},
		expressionCase{Call[string]("toString", n), "toString(n)", ""},
		expressionCase{ParametricCall[int]("groupArray", []ckom.AnyExpr{ckom.LiteralAny(3)}, n), "groupArray(3)(n)", ""},
	)
	invalid(t, TupleElement[any](pair, ""), "nonempty")
	for _, i := range []any{0, -1, 1.2, ckom.LiteralAny(1)} {
		invalid(t, TupleElement[any](pair, i), "positive integer")
	}
	invalid(t, TupleElement[any](pair, 1, n, n), "at most one default")
	invalid(t, CityHash64(), "at least one")
	invalid(t, Call[string]("toString() --", n), "function")
	invalid(t, ParametricCall[int]("bad;", []ckom.AnyExpr{n}, n), "function")
}

func TestMathStringHashGeoAndScalarWrappers(t *testing.T) {
	x := raw("x", ckom.Float64())
	y := raw("y", ckom.Float64())
	u := raw("u", ckom.UInt64())
	s := raw("s", ckom.String())
	ns := raw("ns", ckom.Nullable(ckom.String()))
	arr := raw("arr", ckom.Array(ckom.String()))
	vec := raw("vec", ckom.Array(ckom.Float64()))
	ip := raw("ip", ckom.IPv4())
	ip6 := raw("ip6", ckom.IPv6())
	poly := raw("poly", ckom.Polygon())
	pt := raw("pt", ckom.Point())
	b := raw("b", ckom.Bool())

	checkExprs(t,
		// math
		expressionCase{Plus[float64](x, y), "plus(x, y)", ""},
		expressionCase{Divide(x, y), "divide(x, y)", "Float64"},
		expressionCase{Divide(raw("d", ckom.Decimal(18, 4)), y), "toFloat64(divide(d, y))", "Float64"},
		expressionCase{Divide(x, raw("d", ckom.Nullable(ckom.Decimal(18, 4)))), "toFloat64(divide(x, d))", "Float64"},
		expressionCase{DivideOrNull(x, y), "divideOrNull(x, y)", "Nullable(Float64)"},
		expressionCase{Round[float64](x, 2), "round(x, 2)", ""},
		expressionCase{Floor[float64](x), "floor(x)", ""},
		expressionCase{Ceil[float64](x), "ceil(x)", ""},
		expressionCase{Sqrt(x), "sqrt(x)", "Float64"},
		expressionCase{Sin(x), "sin(x)", "Float64"},
		expressionCase{Pi(), "pi()", "Float64"},
		expressionCase{Euler(), "e()", "Float64"},
		expressionCase{IsNaN(x), "isNaN(x)", "Bool"},
		expressionCase{Rand(), "rand()", "UInt32"},
		expressionCase{L2Distance(vec, vec), "L2Distance(vec, vec)", "Float64"},
		expressionCase{CosineDistance(vec, vec), "cosineDistance(vec, vec)", "Float64"},
		// string
		expressionCase{LowerUTF8(s), "lowerUTF8(s)", "String"},
		expressionCase{TrimBoth(s, " "), "trimBoth(s, {orm_param1:String})", "String"},
		expressionCase{LeftPad(s, 4, "0"), "leftPad(s, 4, {orm_param1:String})", "String"},
		expressionCase{PositionUTF8(s, "a"), "positionUTF8(s, {orm_param1:String})", "UInt64"},
		expressionCase{Locate(s, "a", 2), "locate({orm_param1:String}, s, 2)", "UInt64"},
		expressionCase{StartsWith(s, "pre"), "startsWith(s, {orm_param1:String})", "Bool"},
		expressionCase{EndsWith(s, "suf"), "endsWith(s, {orm_param1:String})", "Bool"},
		expressionCase{SplitByChar(",", s), "splitByChar({orm_param1:String}, s)", "Array(String)"},
		expressionCase{FormatString("{} {}", s, u), "format({orm_param1:String}, s, u)", "String"},
		expressionCase{EditDistance(s, "abc"), "editDistance(s, {orm_param1:String})", "UInt64"},
		expressionCase{EncodeXMLComponent(s), "encodeXMLComponent(s)", "String"},
		// hash/encoding/id
		expressionCase{SHA256(s), "SHA256(s)", "FixedString(32)"},
		expressionCase{BLAKE3(s), "BLAKE3(s)", "FixedString(32)"},
		expressionCase{SipHash64(s, u), "sipHash64(s, u)", "UInt64"},
		expressionCase{XxHash64(s), "xxHash64(s)", "UInt64"},
		expressionCase{HMAC("sha256", s, "k"), "HMAC({orm_param1:String}, s, {orm_param2:String})", "String"},
		expressionCase{GenerateUUIDv4(), "generateUUIDv4()", "UUID"},
		expressionCase{GenerateULID(), "generateULID()", "String"},
		expressionCase{GenerateSnowflakeID(), "generateSnowflakeID()", "UInt64"},
		expressionCase{Base64Encode(s), "base64Encode(s)", "String"},
		expressionCase{Hex(s), "hex(s)", "String"},
		// geo
		expressionCase{WKT(pt), "wkt(pt)", "String"},
		expressionCase{PointInPolygon(pt, poly), "pointInPolygon(pt, poly)", "Bool"},
		expressionCase{GeoDistance(x, y, x, y), "geoDistance(x, y, x, y)", "Float64"},
		expressionCase{GeohashEncode(x, y, 5), "geohashEncode(x, y, 5)", "String"},
		expressionCase{GeoToH3(x, y, 7), "geoToH3(x, y, 7)", "UInt64"},
		expressionCase{H3KRing(u, 1), "h3kRing(u, 1)", "Array(UInt64)"},
		expressionCase{GeoToS2(x, y), "geoToS2(x, y)", "UInt64"},
		expressionCase{GeoToUTM(x, y), "geoToUTM(x, y)", "String"},
		expressionCase{UTMToGeo(500000.0, 4649776.0, uint8(32), true), "UTMToGeo(500000.0, 4.649776e+06, 32, true)", "Point"},
		// scalar conditional/bitwise/JSON/IP/URL/introspection
		expressionCase{IfNull(ns, s), "ifNull(ns, s)", "String"},
		expressionCase{AssumeNotNull(ns), "assumeNotNull(ns)", "String"},
		expressionCase{ToNullable(s), "toNullable(s)", "Nullable(String)"},
		expressionCase{Xor(b, b), "xor(b, b)", "Bool"},
		expressionCase{BitAnd(u, u), "bitAnd(u, u)", "UInt64"},
		expressionCase{BitShiftLeft(u, 2), "bitShiftLeft(u, 2)", "UInt64"},
		expressionCase{BitCount(u), "bitCount(u)", "UInt8"},
		expressionCase{JSONHas(s, "a"), "JSONHas(s, 'a')", "Bool"},
		expressionCase{JSONArrayLength(s), "JSONArrayLength(s)", "Nullable(UInt64)"},
		expressionCase{JSONExtractString(s, "a"), "JSONExtractString(s, 'a')", "String"},
		expressionCase{JSONExtractKeysAndValues(s, ckom.UInt64(), "a"), "JSONExtractKeysAndValues(s, 'a', 'UInt64')", ""},
		expressionCase{IsValidJSON(s), "isValidJSON(s)", "Bool"},
		expressionCase{IPv4ToIPv6(ip), "IPv4ToIPv6(ip)", "IPv6"},
		expressionCase{IPv4CIDRToRange(ip, 24), "IPv4CIDRToRange(ip, 24)", "Tuple(IPv4, IPv4)"},
		expressionCase{IPv6CIDRToRange(ip6, 64), "IPv6CIDRToRange(ip6, 64)", "Tuple(IPv6, IPv6)"},
		expressionCase{Domain(s), "domain(s)", "String"},
		expressionCase{URLPath(s), "path(s)", "String"},
		expressionCase{Version(), "version()", "String"},
		expressionCase{TypeName(u), "toTypeName(u)", "String"},
		expressionCase{FormatReadableSize(u), "formatReadableSize(u)", "String"},
		expressionCase{Identity(u), "identity(u)", "UInt64"},
		expressionCase{ArrayStringConcat(arr, ","), "arrayStringConcat(arr, {orm_param1:String})", "String"},
	)
	_ = netip.Addr{}
}
