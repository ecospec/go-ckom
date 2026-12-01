//go:build e2e

package e2e_test

import (
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

func TestSchemaRoundTripPrimitives(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		p := schemaPrimitivesTable
		type primitiveRow struct {
			ID         int32             `db:"id"`
			Int8       int8              `db:"int8_value"`
			Int16      int16             `db:"int16_value"`
			Int32      int32             `db:"int32_value"`
			Int64      int64             `db:"int64_value"`
			UInt8      uint8             `db:"uint8_value"`
			UInt16     uint16            `db:"uint16_value"`
			UInt32     uint32            `db:"uint32_value"`
			UInt64     uint64            `db:"uint64_value"`
			Float32    float32           `db:"float32_value"`
			Float64    float64           `db:"float64_value"`
			BFloat16   cktype.BFloat16   `db:"bfloat16_value"`
			String     string            `db:"string_value"`
			Fixed      string            `db:"fixed_string_value"`
			Decimal    cktype.Decimal    `db:"decimal_value"`
			Date       cktype.Date       `db:"date_value"`
			Date32     cktype.Date32     `db:"date32_value"`
			Time       cktype.Time       `db:"time_value"`
			Time64     cktype.Time64     `db:"time64_value"`
			DateTime   time.Time         `db:"date_time_value"`
			DateTime64 cktype.DateTime64 `db:"date_time64_value"`
			Bool       bool              `db:"bool_value"`
			UUID       cktype.UUID       `db:"uuid_value"`
			IPv4       netip.Addr        `db:"ipv4_value"`
			IPv6       netip.Addr        `db:"ipv6_value"`
			JSON       cktype.JSONDoc    `db:"json_value"`
			Enum8      string            `db:"enum8_value"`
			Enum16     string            `db:"enum16_value"`
		}
		ctx := t.Context()
		q := ckom.From(p.Table).OrderBy(ckom.Asc(p.ID)).Limit(1)
		got, err := q.ScanStructs[primitiveRow](
			p.ID, p.Int8Value, p.Int16Value, p.Int32Value, p.Int64Value,
			p.UInt8Value, p.UInt16Value, p.UInt32Value, p.UInt64Value,
			p.Float32Value, p.Float64Value, p.BFloat16Value, p.StringValue, p.FixedStringValue,
			p.DecimalValue, p.DateValue, p.Date32Value, p.TimeValue, p.Time64Value, p.DateTimeValue,
			p.DateTime64Value, p.BoolValue, p.UUIDValue, p.IPv4Value, p.IPv6Value, p.JSONValue,
			p.Enum8Value, p.Enum16Value,
		).One(ctx, client)
		sddlOK(t, err)
		if got.ID != 1 || got.Int8 != -8 || got.Int16 != -16 || got.Int32 != -32 || got.Int64 != -64 ||
			got.UInt8 != 8 || got.UInt16 != 16 || got.UInt32 != 32 || got.UInt64 != 64 ||
			got.Float32 != 3.25 || got.Float64 != 6.5 || got.BFloat16.Float32() != 1.75 ||
			got.String != "hello world" || got.Fixed != "ABCD" || !got.Bool ||
			got.Decimal.Scale() != 2 || !got.Decimal.Equal(cktype.MustParseDecimal("1234.56")) ||
			got.Enum8 != "active" || got.Enum16 != "silver" {
			t.Fatalf("primitive scalar values: %+v", got)
		}
		if got.Date != cktype.MustParseDate("2026-01-10") || got.Date32 != cktype.MustParseDate32("2026-01-11") ||
			got.Time != cktype.MustParseTime("12:34:56") || got.Time64 != cktype.MustParseTime64("12:34:56.789", 3) ||
			!got.DateTime.Equal(time.Date(2026, 1, 12, 1, 2, 3, 0, time.UTC)) ||
			got.DateTime64.Precision() != 3 || !got.DateTime64.Equal(cktype.MustParseDateTime64("2026-01-12T01:02:03.456Z", 3)) {
			t.Fatalf("primitive temporal values: %+v", got)
		}
		if got.UUID != cktype.MustParseUUID("123e4567-e89b-12d3-a456-426614174000") ||
			got.IPv4 != netip.MustParseAddr("192.168.10.1") || got.IPv6 != netip.MustParseAddr("2001:db8::1") {
			t.Fatalf("primitive UUID and IP values: %+v", got)
		}
		srJSONNumberPath(t, got.JSON, "1", "id")
		srJSONPath(t, got.JSON, `"json-value"`, "label")

		// Native result blocks preserve the Dynamic tag over either transport.
		dynamic, err := q.Select1(p.DynamicValue).One(ctx, client, ckom.WithExecFormat("Native"))
		sddlOK(t, err)
		if value, ok := cktype.DynamicAs[string](dynamic, "String"); !ok || value != "dynamic-value" {
			t.Fatalf("Dynamic = %v, want String(dynamic-value)", dynamic)
		}
	})
}

func TestSchemaRoundTripQBit(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		if !e2eCapabilities.QBit {
			t.Skip("server does not support QBit")
		}
		q := schemaQBitTable
		row, err := ckom.From(q.Table).OrderBy(ckom.Asc(q.ID)).Limit(1).
			Select2(q.ID, q.QBitValue).One(t.Context(), client, ckom.WithExecFormat("Native"))
		if err != nil || row.V1 != 1 || !slices.Equal(row.V2.Values(), []float32{1, 2, 3, 4, 5, 6, 7, 8}) {
			t.Fatalf("QBit row = %+v (error: %v)", row, err)
		}
	})
}

func TestSchemaRoundTripCompound(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		c := schemaCompoundTable
		ctx := t.Context()
		q := ckom.From(c.Table).OrderBy(ckom.Asc(c.ID)).Limit(1)
		row, err := q.Select5(c.ID, c.NullableValue, c.ArrayValue, c.TupleValue, c.MapValue).One(ctx, client)
		if err != nil || row.V1 != 1 || !row.V2.IsNull() || !slices.Equal(row.V3, []string{"alpha", "beta"}) ||
			row.V4 != (ckom.Pair[string, int32]{V1: "login", V2: 42}) ||
			!slices.Equal(row.V5, []cktype.MapEntry[string, int32]{{Key: "a", Value: 1}, {Key: "b", Value: 2}}) {
			t.Fatalf("compound row = %+v (error: %v)", row, err)
		}

		// ClickHouse stores Nested fields as parallel arrays with flatten_nested enabled.
		names := cksql.Expr(cksql.Raw("`nested_value.name`"), ckom.Array(ckom.String()))
		scores := cksql.Expr(cksql.Raw("`nested_value.score`"), ckom.Array(ckom.Int32()))
		nested, err := q.Select3(c.LowCardinalityValue, names, scores).One(ctx, client)
		if err != nil || nested.V1 != "vip" || !slices.Equal(nested.V2, []string{"first", "second"}) ||
			!slices.Equal(nested.V3, []int32{10, 20}) {
			t.Fatalf("LowCardinality and Nested = %+v (error: %v)", nested, err)
		}

		variant, err := q.Select1(c.VariantValue).One(ctx, client, ckom.WithExecFormat("Native"))
		sddlOK(t, err)
		if value, ok := cktype.VariantAs[int32](variant, "Int32"); !ok || value != 7 {
			t.Fatalf("Variant = %v, want Int32(7)", variant)
		}
	})
}

func TestSchemaRoundTripAggregatesAndGeo(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		a := schemaAggregatesTable
		final := ckom.TypedFuncExpr[uint64]("finalizeAggregation", ckom.UInt64().TypeInfo(), a.AggSumState)
		agg, err := ckom.From(a.Table).OrderBy(ckom.Asc(a.ID)).Limit(1).Select3(a.ID, final, a.SimpleSumValue).One(ctx, client)
		if err != nil || agg != (ckom.Row3[uint32, uint64, int64]{V1: 1, V2: 7, V3: 11}) {
			t.Fatalf("aggregate row = %+v (error: %v)", agg, err)
		}

		g := schemaGeoTable
		type geoRow struct {
			ID           int32                  `db:"id"`
			Point        cktype.Point           `db:"point_value"`
			Ring         cktype.Ring            `db:"ring_value"`
			Line         cktype.LineString      `db:"line_value"`
			MultiLine    cktype.MultiLineString `db:"multi_line_value"`
			Polygon      cktype.Polygon         `db:"polygon_value"`
			MultiPolygon cktype.MultiPolygon    `db:"multi_polygon_value"`
		}
		got, err := ckom.From(g.Table).OrderBy(ckom.Asc(g.ID)).Limit(1).ScanStructs[geoRow](
			g.ID, g.PointValue, g.RingValue, g.LineValue, g.MultiLineValue, g.PolygonValue, g.MultiPolygonValue,
		).One(ctx, client)
		ring := cktype.Ring{{0, 0}, {1, 0}, {1, 1}, {0, 0}}
		line := cktype.LineString{{0, 0}, {1, 1}}
		want := geoRow{
			ID: 1, Point: cktype.Point{1.5, 2.5}, Ring: ring, Line: line,
			MultiLine: cktype.MultiLineString{line, {{2, 2}, {3, 3}}},
			Polygon:   cktype.Polygon{ring}, MultiPolygon: cktype.MultiPolygon{{ring}},
		}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("geo row = %+v, want %+v (error: %v)", got, want, err)
		}
	})
}

func srJSONPath(t *testing.T, doc cktype.JSONDoc, want string, path ...string) {
	t.Helper()
	value, found, err := doc.Path(path...)
	if err != nil || !found || string(value) != want {
		t.Fatalf("JSON path %v in %s = %s, want %s (found: %t, error: %v)", path, doc, value, want, found, err)
	}
}

func srJSONNumberPath(t *testing.T, doc cktype.JSONDoc, want string, path ...string) {
	t.Helper()
	value, found, err := doc.Path(path...)
	if err != nil || !found || (string(value) != want && string(value) != strconv.Quote(want)) {
		t.Fatalf("JSON number at %v = %s, want %s (found: %t, error: %v)", path, value, want, found, err)
	}
}

func TestSchemaRoundTripJSONAndAlias(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		j := schemaJSONAdvancedTable
		uid := fn.JSONPath[uint64](j.Payload, "user_id")
		rows, err := ckom.From(j.Table).OrderBy(ckom.Asc(j.ID)).
			Select4(j.ID, j.Payload, j.PayloadWithDefault, uid).All(ctx, client)
		if err != nil || len(rows) != 2 {
			t.Fatalf("advanced JSON rows = %+v (error: %v)", rows, err)
		}
		for i, want := range []struct {
			uid        uint64
			score, tag string
		}{{999, "42", `"alpha"`}, {1000, "5", `"beta"`}} {
			row := rows[i]
			if row.V1 != int32(i+1) || row.V4 != want.uid {
				t.Fatalf("advanced JSON row %d = %+v", i, row)
			}
			srJSONNumberPath(t, row.V2, strconv.FormatUint(want.uid, 10), "user_id")
			srJSONPath(t, row.V2, want.score, "nested", "score")
			srJSONPath(t, row.V2, want.tag, "tag")
		}
		srJSONPath(t, rows[0].V3, `"first"`, "note")
		if got := rows[1].V3.String(); got != "{}" {
			t.Fatalf("default JSON = %s, want {}", got)
		}

		u := usersTable.Table.As("u")
		id := ckom.ColFrom(u, usersTable.ID)
		name := ckom.ColFrom(u, usersTable.Name)
		var gotID int32
		var gotName string
		query := cksql.Build("SELECT ", id, ", ", name, " FROM ", u, " WHERE ", ckom.Eq(id, 1))
		if err := scanOne(ctx, client, query, &gotID, &gotName); err != nil || gotID != 1 || gotName != "alice" {
			t.Fatalf("aliased user = (%d, %q), want (1, alice) (error: %v)", gotID, gotName, err)
		}
	})
}
