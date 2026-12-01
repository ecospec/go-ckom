//go:build e2e

package e2e_test

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func addColumn[E ckom.Engine, T any](builder *ckom.TableBuilder[E], name string, typ ckom.DataType[T]) ckom.WritableCol[T] {
	return ckom.AddColumn(builder, ckom.Column(name, typ))
}

var usersTable = func() (h struct {
	Table     ckom.Table[ckom.MergeTree]
	ID        ckom.WritableCol[int32]
	Name      ckom.WritableCol[string]
	Tier      ckom.WritableCol[string]
	CreatedAt ckom.WritableCol[cktype.DateTime64]
}) {
	b := ckom.NewTableBuilder("users", ckom.NewMergeTree())
	h.ID = addColumn(b, "id", ckom.Int32())
	h.Name = addColumn(b, "name", ckom.String())
	h.Tier = addColumn(b, "tier", ckom.String())
	h.CreatedAt = addColumn(b, "created_at", ckom.DateTime64(3))
	h.Table = b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{h.ID}})
	return h
}()

var petsTable = func() (h struct {
	Table     ckom.Table[ckom.MergeTree]
	ID        ckom.WritableCol[int32]
	OwnerID   ckom.WritableCol[int32]
	PetName   ckom.WritableCol[string]
	CreatedAt ckom.WritableCol[cktype.DateTime64]
}) {
	b := ckom.NewTableBuilder("pets", ckom.NewMergeTree())
	h.ID = addColumn(b, "id", ckom.Int32())
	h.OwnerID = addColumn(b, "owner_id", ckom.Int32())
	h.PetName = addColumn(b, "pet_name", ckom.String())
	h.CreatedAt = addColumn(b, "created_at", ckom.DateTime64(3))
	h.Table = b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{h.OwnerID, h.ID}})
	return h
}()

var webEventsTable = func() (h struct {
	Table      ckom.Table[ckom.MergeTree]
	EventID    ckom.WritableCol[uint64]
	UserID     ckom.WritableCol[int32]
	Country    ckom.WritableCol[string]
	DeviceType ckom.WritableCol[string]
	ViewedAt   ckom.WritableCol[cktype.DateTime64]
	Revenue    ckom.WritableCol[cktype.Decimal]
	Tags       ckom.WritableCol[[]string]
	TagScores  ckom.WritableCol[[]uint8]
}) {
	b := ckom.NewTableBuilder("web_events", ckom.NewMergeTree())
	h.EventID = addColumn(b, "event_id", ckom.UInt64())
	h.UserID = addColumn(b, "user_id", ckom.Int32())
	h.Country = addColumn(b, "country", ckom.LowCardinality(ckom.String()))
	h.DeviceType = addColumn(b, "device_type", ckom.LowCardinality(ckom.String()))
	h.ViewedAt = addColumn(b, "viewed_at", ckom.DateTime64(3))
	h.Revenue = addColumn(b, "revenue", ckom.Decimal(18, 2))
	h.Tags = addColumn(b, "tags", ckom.Array(ckom.String()))
	h.TagScores = addColumn(b, "tag_scores", ckom.Array(ckom.UInt8()))
	h.Table = b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{h.ViewedAt, h.UserID, h.EventID}})
	return h
}()

var rewardEventsTable = func() (h struct {
	Table        ckom.Table[ckom.ReplacingMergeTree]
	ID           ckom.WritableCol[int32]
	UserID       ckom.WritableCol[string]
	RewardPoints ckom.WritableCol[cktype.Decimal]
	OrderID      ckom.WritableCol[int64]
	Channel      ckom.WritableCol[int32]
	CreatedAt    ckom.WritableCol[cktype.DateTime64]
	SyncedAt     ckom.WritableCol[cktype.DateTime64]
	IsDeleted    ckom.WritableCol[uint8]
	Version      ckom.WritableCol[uint64]
}) {
	b := ckom.NewTableBuilder("reward_events", ckom.NewReplacingMergeTree("_peerdb_version", ""))
	h.ID = addColumn(b, "id", ckom.Int32())
	h.UserID = addColumn(b, "user_id", ckom.String())
	h.RewardPoints = addColumn(b, "reward_points", ckom.Decimal(20, 5))
	h.OrderID = addColumn(b, "order_id", ckom.Int64())
	h.Channel = addColumn(b, "channel", ckom.Int32())
	h.CreatedAt = addColumn(b, "created_at", ckom.DateTime64(3))
	h.SyncedAt = addColumn(b, "_peerdb_synced_at", ckom.DateTime64(3))
	h.IsDeleted = addColumn(b, "_peerdb_is_deleted", ckom.UInt8())
	h.Version = addColumn(b, "_peerdb_version", ckom.UInt64())
	h.Table = b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{h.UserID, h.ID}})
	return h
}()

var tradeFillsTable = func() (h struct {
	Table    ckom.Table[ckom.MergeTree]
	TradeID  ckom.WritableCol[uint64]
	UserID   ckom.WritableCol[int32]
	Symbol   ckom.WritableCol[string]
	FilledAt ckom.WritableCol[cktype.DateTime64]
	Quantity ckom.WritableCol[cktype.Decimal]
}) {
	b := ckom.NewTableBuilder("trade_fills", ckom.NewMergeTree())
	h.TradeID = addColumn(b, "trade_id", ckom.UInt64())
	h.UserID = addColumn(b, "user_id", ckom.Int32())
	h.Symbol = addColumn(b, "symbol", ckom.LowCardinality(ckom.String()))
	h.FilledAt = addColumn(b, "filled_at", ckom.DateTime64(3))
	h.Quantity = addColumn(b, "quantity", ckom.Decimal(18, 2))
	h.Table = b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{h.Symbol, h.FilledAt, h.TradeID}})
	return h
}()

var quoteSnapshotsTable = func() (h struct {
	Table     ckom.Table[ckom.MergeTree]
	Symbol    ckom.WritableCol[string]
	QuoteTime ckom.WritableCol[cktype.DateTime64]
	Bid       ckom.WritableCol[cktype.Decimal]
}) {
	b := ckom.NewTableBuilder("quote_snapshots", ckom.NewMergeTree())
	h.Symbol = addColumn(b, "symbol", ckom.LowCardinality(ckom.String()))
	h.QuoteTime = addColumn(b, "quote_time", ckom.DateTime64(3))
	h.Bid = addColumn(b, "bid", ckom.Decimal(18, 5))
	h.Table = b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{h.Symbol, h.QuoteTime}})
	return h
}()

var userDailySummaryTable = func() (h struct {
	Table        ckom.Table[ckom.MergeTree]
	Day          ckom.WritableCol[cktype.Date]
	UserID       ckom.WritableCol[int32]
	TotalEvents  ckom.WritableCol[uint64]
	TotalRevenue ckom.WritableCol[cktype.Decimal]
}) {
	b := ckom.NewTableBuilder("user_daily_summary", ckom.NewMergeTree())
	h.Day = addColumn(b, "day", ckom.Date())
	h.UserID = addColumn(b, "user_id", ckom.Int32())
	h.TotalEvents = addColumn(b, "total_events", ckom.UInt64())
	h.TotalRevenue = addColumn(b, "total_revenue", ckom.Decimal(18, 2))
	h.Table = b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{h.Day, h.UserID}})
	return h
}()

var auditEventsTable = func() (h struct {
	Table     ckom.Table[ckom.MergeTree]
	ID        ckom.WritableCol[int32]
	UserID    ckom.WritableCol[int32]
	EventName ckom.WritableCol[string]
	CreatedAt ckom.WritableCol[cktype.DateTime64]
}) {
	b := ckom.NewTableBuilder("audit_events", ckom.NewMergeTree())
	h.ID = addColumn(b, "id", ckom.Int32())
	h.UserID = addColumn(b, "user_id", ckom.Int32())
	h.EventName = addColumn(b, "event_name", ckom.String())
	h.CreatedAt = addColumn(b, "created_at", ckom.DateTime64(3))
	h.Table = b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{h.ID}})
	return h
}()

var writePathBigIntsTable = func() (h struct {
	Table       ckom.Table[ckom.MergeTree]
	ID          ckom.WritableCol[int32]
	Label       ckom.WritableCol[string]
	Int64Value  ckom.WritableCol[int64]
	UInt64Value ckom.WritableCol[uint64]
}) {
	b := ckom.NewTableBuilder("write_path_bigints", ckom.NewMergeTree())
	h.ID = addColumn(b, "id", ckom.Int32())
	h.Label = addColumn(b, "label", ckom.String())
	h.Int64Value = addColumn(b, "int64_value", ckom.Int64())
	h.UInt64Value = addColumn(b, "uint64_value", ckom.UInt64())
	h.Table = b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{h.ID}})
	return h
}()

var schemaPrimitivesTable = func() (h struct {
	Table            ckom.Table[ckom.MergeTree]
	ID               ckom.WritableCol[int32]
	Int8Value        ckom.WritableCol[int8]
	Int16Value       ckom.WritableCol[int16]
	Int32Value       ckom.WritableCol[int32]
	Int64Value       ckom.WritableCol[int64]
	UInt8Value       ckom.WritableCol[uint8]
	UInt16Value      ckom.WritableCol[uint16]
	UInt32Value      ckom.WritableCol[uint32]
	UInt64Value      ckom.WritableCol[uint64]
	Float32Value     ckom.WritableCol[float32]
	Float64Value     ckom.WritableCol[float64]
	BFloat16Value    ckom.WritableCol[cktype.BFloat16]
	StringValue      ckom.WritableCol[string]
	FixedStringValue ckom.WritableCol[string]
	DecimalValue     ckom.WritableCol[cktype.Decimal]
	DateValue        ckom.WritableCol[cktype.Date]
	Date32Value      ckom.WritableCol[cktype.Date32]
	TimeValue        ckom.WritableCol[cktype.Time]
	Time64Value      ckom.WritableCol[cktype.Time64]
	DateTimeValue    ckom.WritableCol[time.Time]
	DateTime64Value  ckom.WritableCol[cktype.DateTime64]
	BoolValue        ckom.WritableCol[bool]
	UUIDValue        ckom.WritableCol[cktype.UUID]
	IPv4Value        ckom.WritableCol[netip.Addr]
	IPv6Value        ckom.WritableCol[netip.Addr]
	JSONValue        ckom.WritableCol[cktype.JSONDoc]
	DynamicValue     ckom.WritableCol[cktype.Dynamic]
	Enum8Value       ckom.WritableCol[string]
	Enum16Value      ckom.WritableCol[string]
}) {
	b := ckom.NewTableBuilder("schema_primitives", ckom.NewMergeTree())
	h.ID = addColumn(b, "id", ckom.Int32())
	h.Int8Value = addColumn(b, "int8_value", ckom.Int8())
	h.Int16Value = addColumn(b, "int16_value", ckom.Int16())
	h.Int32Value = addColumn(b, "int32_value", ckom.Int32())
	h.Int64Value = addColumn(b, "int64_value", ckom.Int64())
	h.UInt8Value = addColumn(b, "uint8_value", ckom.UInt8())
	h.UInt16Value = addColumn(b, "uint16_value", ckom.UInt16())
	h.UInt32Value = addColumn(b, "uint32_value", ckom.UInt32())
	h.UInt64Value = addColumn(b, "uint64_value", ckom.UInt64())
	h.Float32Value = addColumn(b, "float32_value", ckom.Float32())
	h.Float64Value = addColumn(b, "float64_value", ckom.Float64())
	h.BFloat16Value = addColumn(b, "bfloat16_value", ckom.BFloat16())
	h.StringValue = addColumn(b, "string_value", ckom.String())
	h.FixedStringValue = addColumn(b, "fixed_string_value", ckom.FixedString(4))
	h.DecimalValue = addColumn(b, "decimal_value", ckom.Decimal(18, 2))
	h.DateValue = addColumn(b, "date_value", ckom.Date())
	h.Date32Value = addColumn(b, "date32_value", ckom.Date32())
	h.TimeValue = addColumn(b, "time_value", ckom.Time())
	h.Time64Value = addColumn(b, "time64_value", ckom.Time64(3))
	h.DateTimeValue = addColumn(b, "date_time_value", ckom.DateTime())
	h.DateTime64Value = addColumn(b, "date_time64_value", ckom.DateTime64(3))
	h.BoolValue = addColumn(b, "bool_value", ckom.Bool())
	h.UUIDValue = addColumn(b, "uuid_value", ckom.UUID())
	h.IPv4Value = addColumn(b, "ipv4_value", ckom.IPv4())
	h.IPv6Value = addColumn(b, "ipv6_value", ckom.IPv6())
	h.JSONValue = addColumn(b, "json_value", ckom.JSON())
	h.DynamicValue = addColumn(b, "dynamic_value", ckom.Dynamic())
	h.Enum8Value = addColumn(b, "enum8_value", ckom.Enum8(ckom.EnumMember{Label: "active", Value: 1}, ckom.EnumMember{Label: "paused", Value: 2}))
	h.Enum16Value = addColumn(b, "enum16_value", ckom.Enum16(ckom.EnumMember{Label: "bronze", Value: 1000}, ckom.EnumMember{Label: "silver", Value: 2000}))
	h.Table = b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{h.ID}})
	return h
}()

var schemaCompoundTable = func() (h struct {
	Table               ckom.Table[ckom.MergeTree]
	ID                  ckom.WritableCol[int32]
	NullableValue       ckom.WritableCol[cktype.Option[string]]
	ArrayValue          ckom.WritableCol[[]string]
	TupleValue          ckom.WritableCol[ckom.Pair[string, int32]]
	MapValue            ckom.WritableCol[[]cktype.MapEntry[string, int32]]
	VariantValue        ckom.WritableCol[cktype.Variant]
	LowCardinalityValue ckom.WritableCol[string]
	NestedValue         ckom.WritableCol[[]map[string]any]
}) {
	b := ckom.NewTableBuilder("schema_compound", ckom.NewMergeTree())
	h.ID = addColumn(b, "id", ckom.Int32())
	h.NullableValue = addColumn(b, "nullable_value", ckom.Nullable(ckom.String()))
	h.ArrayValue = addColumn(b, "array_value", ckom.Array(ckom.String()))
	h.TupleValue = addColumn(b, "tuple_value", ckom.Tuple2(ckom.String(), ckom.Int32()))
	h.MapValue = addColumn(b, "map_value", ckom.Map(ckom.String(), ckom.Int32()))
	h.VariantValue = addColumn(b, "variant_value", ckom.Variant(ckom.Int32(), ckom.String()))
	h.LowCardinalityValue = addColumn(b, "low_cardinality_value", ckom.LowCardinality(ckom.String()))
	h.NestedValue = addColumn(b, "nested_value", ckom.Nested(ckom.Field("name", ckom.String()), ckom.Field("score", ckom.Int32())))
	h.Table = b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{h.ID}})
	return h
}()

var schemaAggregatesTable = func() (h struct {
	Table          ckom.Table[ckom.AggregatingMergeTree]
	ID             ckom.WritableCol[uint32]
	AggSumState    ckom.WritableCol[cktype.AggState[uint64]]
	SimpleSumValue ckom.WritableCol[int64]
}) {
	b := ckom.NewTableBuilder("schema_aggregates", ckom.NewAggregatingMergeTree())
	h.ID = addColumn(b, "id", ckom.UInt32())
	h.AggSumState = addColumn(b, "agg_sum_state", ckom.AggregateFunction[uint64]("sum", ckom.UInt64()))
	h.SimpleSumValue = addColumn(b, "simple_sum_value", ckom.SimpleAggregateFunction("sum", ckom.Int64()))
	h.Table = b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{h.ID}})
	return h
}()

var schemaGeoTable = func() (h struct {
	Table             ckom.Table[ckom.MergeTree]
	ID                ckom.WritableCol[int32]
	PointValue        ckom.WritableCol[cktype.Point]
	RingValue         ckom.WritableCol[cktype.Ring]
	LineValue         ckom.WritableCol[cktype.LineString]
	MultiLineValue    ckom.WritableCol[cktype.MultiLineString]
	PolygonValue      ckom.WritableCol[cktype.Polygon]
	MultiPolygonValue ckom.WritableCol[cktype.MultiPolygon]
}) {
	b := ckom.NewTableBuilder("schema_geo", ckom.NewMergeTree())
	h.ID = addColumn(b, "id", ckom.Int32())
	h.PointValue = addColumn(b, "point_value", ckom.Point())
	h.RingValue = addColumn(b, "ring_value", ckom.Ring())
	h.LineValue = addColumn(b, "line_value", ckom.LineString())
	h.MultiLineValue = addColumn(b, "multi_line_value", ckom.MultiLineString())
	h.PolygonValue = addColumn(b, "polygon_value", ckom.Polygon())
	h.MultiPolygonValue = addColumn(b, "multi_polygon_value", ckom.MultiPolygon())
	h.Table = b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{h.ID}})
	return h
}()

var schemaJSONAdvancedTable = func() (h struct {
	Table              ckom.Table[ckom.MergeTree]
	ID                 ckom.WritableCol[int32]
	Payload            ckom.WritableCol[cktype.JSONDoc]
	PayloadWithDefault ckom.WritableCol[cktype.JSONDoc]
}) {
	b := ckom.NewTableBuilder("schema_json_advanced", ckom.NewMergeTree())
	h.ID = addColumn(b, "id", ckom.Int32())
	h.Payload = addColumn(b, "payload", ckom.JSON(ckom.MaxDynamicPaths(128), ckom.MaxDynamicTypes(8), ckom.JSONHintPath("user_id", ckom.UInt64()), ckom.JSONHintPath("nested.score", ckom.UInt32()), ckom.SkipPath("debug"), ckom.SkipRegexp("^_tmp")))
	h.PayloadWithDefault = ckom.AddColumn(b, ckom.Column("payload_with_default", ckom.JSON()).DefaultExpr(cksql.Expr(cksql.Raw("'{}'"), ckom.JSON())))
	h.Table = b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{h.ID}})
	return h
}()

var schemaQBitTable = func() (h struct {
	Table     ckom.Table[ckom.MergeTree]
	ID        ckom.WritableCol[int32]
	QBitValue ckom.WritableCol[cktype.QBit[float32]]
}) {
	b := ckom.NewTableBuilder("schema_qbit", ckom.NewMergeTree())
	h.ID = addColumn(b, "id", ckom.Int32())
	h.QBitValue = addColumn(b, "qbit_value", ckom.QBit(ckom.Float32(), 8))
	h.Table = b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{h.ID}})
	return h
}()

var scenarioClickhouseLogPlatformTable = func() (h struct {
	Table              ckom.Table[ckom.MergeTree]
	Timestamp          ckom.WritableCol[cktype.DateTime64]
	EventDate          ckom.WritableCol[cktype.Date]
	EventTime          ckom.WritableCol[time.Time]
	TraceID            ckom.WritableCol[string]
	SpanID             ckom.WritableCol[string]
	TraceFlags         ckom.WritableCol[uint32]
	SeverityText       ckom.WritableCol[string]
	SeverityNumber     ckom.WritableCol[int32]
	ServiceName        ckom.WritableCol[string]
	Body               ckom.WritableCol[string]
	Namespace          ckom.WritableCol[string]
	Cell               ckom.WritableCol[string]
	CloudProvider      ckom.WritableCol[string]
	Region             ckom.WritableCol[string]
	ContainerName      ckom.WritableCol[string]
	PodName            ckom.WritableCol[string]
	LoggerName         ckom.WritableCol[string]
	LogLevel           ckom.WritableCol[string]
	ScopeAttributes    ckom.WritableCol[[]cktype.MapEntry[string, string]]
	ResourceAttributes ckom.WritableCol[[]cktype.MapEntry[string, string]]
	LogAttributes      ckom.WritableCol[[]cktype.MapEntry[string, string]]
}) {
	b := ckom.NewTableBuilder("scenario_clickhouse_log_platform", ckom.NewMergeTree())
	h.Timestamp = ckom.AddColumn(b, ckom.Column("timestamp", ckom.DateTime64(9, "UTC")).Codec(ckom.CodecDelta(8), ckom.CodecZSTD(1)))
	h.EventDate = addColumn(b, "event_date", ckom.Date())
	h.EventTime = addColumn(b, "event_time", ckom.DateTime())
	h.TraceID = ckom.AddColumn(b, ckom.Column("trace_id", ckom.String()).Codec(ckom.CodecZSTD(1)))
	h.SpanID = ckom.AddColumn(b, ckom.Column("span_id", ckom.String()).Codec(ckom.CodecZSTD(1)))
	h.TraceFlags = ckom.AddColumn(b, ckom.Column("trace_flags", ckom.UInt32()).Codec(ckom.CodecZSTD(1)))
	h.SeverityText = ckom.AddColumn(b, ckom.Column("severity_text", ckom.LowCardinality(ckom.String())).Codec(ckom.CodecZSTD(1)))
	h.SeverityNumber = ckom.AddColumn(b, ckom.Column("severity_number", ckom.Int32()).Codec(ckom.CodecZSTD(1)))
	h.ServiceName = ckom.AddColumn(b, ckom.Column("service_name", ckom.LowCardinality(ckom.String())).Codec(ckom.CodecZSTD(1)))
	h.Body = ckom.AddColumn(b, ckom.Column("body", ckom.String()).Codec(ckom.CodecZSTD(1)))
	h.Namespace = addColumn(b, "namespace", ckom.LowCardinality(ckom.String()))
	h.Cell = addColumn(b, "cell", ckom.LowCardinality(ckom.String()))
	h.CloudProvider = addColumn(b, "cloud_provider", ckom.LowCardinality(ckom.String()))
	h.Region = addColumn(b, "region", ckom.LowCardinality(ckom.String()))
	h.ContainerName = addColumn(b, "container_name", ckom.LowCardinality(ckom.String()))
	h.PodName = addColumn(b, "pod_name", ckom.LowCardinality(ckom.String()))
	h.LoggerName = addColumn(b, "logger_name", ckom.LowCardinality(ckom.String()))
	h.LogLevel = addColumn(b, "log_level", ckom.LowCardinality(ckom.String()))
	h.ScopeAttributes = ckom.AddColumn(b, ckom.Column("scope_attributes", ckom.Map(ckom.String(), ckom.String())).Codec(ckom.CodecZSTD(1)))
	h.ResourceAttributes = ckom.AddColumn(b, ckom.Column("resource_attributes", ckom.Map(ckom.String(), ckom.String())).Codec(ckom.CodecZSTD(1)))
	h.LogAttributes = ckom.AddColumn(b, ckom.Column("log_attributes", ckom.Map(ckom.String(), ckom.String())).Codec(ckom.CodecZSTD(1)))
	h.Table = b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{h.PodName, h.Timestamp},
		PartitionBy: []ckom.AnyExpr{h.EventDate},
		TTL:         []ckom.AnyExpr{cksql.Expr(cksql.Raw("event_time + toIntervalDay(180)"), ckom.DateTime())},
		Settings:    []ckom.Setting{ckom.SettingKV("index_granularity", 8192), ckom.SettingKV("ttl_only_drop_parts", 1)},
		Comment:     "Synthetic OpenTelemetry log table",
	})
	return h
}()

var scenarioCDPUserEventsTable = func() (h struct {
	Table       ckom.Table[ckom.MergeTree]
	EventID     ckom.WritableCol[cktype.UUID]
	EventTime   ckom.WritableCol[cktype.DateTime64]
	EventDate   ckom.ComputedCol[cktype.Date]
	UserID      ckom.WritableCol[uint64]
	SessionID   ckom.WritableCol[string]
	EventType   ckom.WritableCol[string]
	PageURL     ckom.WritableCol[string]
	Referrer    ckom.WritableCol[string]
	ProductID   ckom.WritableCol[cktype.Option[uint32]]
	CategoryID  ckom.WritableCol[cktype.Option[uint16]]
	SearchQuery ckom.WritableCol[string]
	DeviceType  ckom.WritableCol[string]
	Country     ckom.WritableCol[string]
	Properties  ckom.WritableCol[[]cktype.MapEntry[string, string]]
}) {
	b := ckom.NewTableBuilder("scenario_cdp_user_events", ckom.NewMergeTree())
	h.EventID = addColumn(b, "event_id", ckom.UUID())
	h.EventTime = addColumn(b, "event_time", ckom.DateTime64(3, "UTC"))
	h.EventDate = ckom.AddColumn(b, ckom.Column("event_date", ckom.Date()).Materialized(cksql.Expr(cksql.Raw("toDate(event_time)"), ckom.Date())))
	h.UserID = addColumn(b, "user_id", ckom.UInt64())
	h.SessionID = addColumn(b, "session_id", ckom.String())
	h.EventType = addColumn(b, "event_type", ckom.LowCardinality(ckom.String()))
	h.PageURL = addColumn(b, "page_url", ckom.String())
	h.Referrer = addColumn(b, "referrer", ckom.LowCardinality(ckom.String()))
	h.ProductID = addColumn(b, "product_id", ckom.Nullable(ckom.UInt32()))
	h.CategoryID = addColumn(b, "category_id", ckom.Nullable(ckom.UInt16()))
	h.SearchQuery = addColumn(b, "search_query", ckom.String())
	h.DeviceType = addColumn(b, "device_type", ckom.LowCardinality(ckom.String()))
	h.Country = addColumn(b, "country", ckom.LowCardinality(ckom.String()))
	h.Properties = addColumn(b, "properties", ckom.Map(ckom.String(), ckom.String()))
	h.Table = b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{h.UserID, h.EventDate, h.EventType, h.EventTime},
		PartitionBy: []ckom.AnyExpr{h.EventDate},
		TTL:         []ckom.AnyExpr{cksql.Expr(cksql.Raw("event_date + toIntervalDay(730)"), ckom.Date())},
	})
	return h
}()

var scenarioCDPOrdersTable = func() (h struct {
	Table       ckom.Table[ckom.ReplacingMergeTree]
	OrderID     ckom.WritableCol[string]
	UpdatedAt   ckom.WritableCol[cktype.DateTime64]
	UserID      ckom.WritableCol[uint64]
	OrderDate   ckom.WritableCol[cktype.Date]
	Status      ckom.WritableCol[string]
	TotalAmount ckom.WritableCol[cktype.Decimal]
	Currency    ckom.WritableCol[string]
	ItemCount   ckom.WritableCol[uint16]
	Items       ckom.WritableCol[[]uint32]
}) {
	b := ckom.NewTableBuilder("scenario_cdp_orders", ckom.NewReplacingMergeTree("updated_at", ""))
	h.OrderID = addColumn(b, "order_id", ckom.String())
	h.UpdatedAt = addColumn(b, "updated_at", ckom.DateTime64(3, "UTC"))
	h.UserID = addColumn(b, "user_id", ckom.UInt64())
	h.OrderDate = addColumn(b, "order_date", ckom.Date())
	h.Status = addColumn(b, "status", ckom.LowCardinality(ckom.String()))
	h.TotalAmount = addColumn(b, "total_amount", ckom.Decimal(18, 4))
	h.Currency = addColumn(b, "currency", ckom.LowCardinality(ckom.String()))
	h.ItemCount = addColumn(b, "item_count", ckom.UInt16())
	h.Items = addColumn(b, "items", ckom.Array(ckom.UInt32()))
	h.Table = b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{h.UserID, h.OrderID},
		PartitionBy: []ckom.AnyExpr{cksql.Expr(cksql.Raw("toYYYYMM(order_date)"), ckom.UInt32())},
	})
	return h
}()

var scenarioNewJSONEventsTable = func() (h struct {
	Table      ckom.Table[ckom.MergeTree]
	ID         ckom.WritableCol[uint64]
	ReceivedAt ckom.WritableCol[cktype.DateTime64]
	Payload    ckom.WritableCol[cktype.JSONDoc]
}) {
	b := ckom.NewTableBuilder("scenario_newjson_events", ckom.NewMergeTree())
	h.ID = addColumn(b, "id", ckom.UInt64())
	h.ReceivedAt = addColumn(b, "received_at", ckom.DateTime64(3, "UTC"))
	h.Payload = addColumn(b, "payload", ckom.JSON(ckom.MaxDynamicPaths(256), ckom.MaxDynamicTypes(16), ckom.JSONHintPath("user_id", ckom.UInt64()), ckom.JSONHintPath("session.tier", ckom.UInt8()), ckom.SkipPath("debug"), ckom.SkipRegexp("^_tmp_")))
	h.Table = b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{h.ReceivedAt, h.ID}})
	return h
}()

func seedDataset(ctx context.Context, admin *ckom.Client, cfg ckom.Config) error {
	database := cksql.Identifier(cfg.Database)
	if err := admin.ExecFragment(ctx, cksql.Build("DROP DATABASE IF EXISTS ", database, " SYNC")); err != nil {
		return err
	}
	if err := admin.ExecFragment(ctx, cksql.Build("CREATE DATABASE ", database)); err != nil {
		return err
	}
	// Init SQL grants the default database. Reuse those principals for a Compose database override.
	if os.Getenv("CKOM_E2E_PROJECT") != "" && cfg.Database != "ck_orm_e2e" {
		for _, grant := range []struct{ privilege, principal string }{
			{"SELECT", os.Getenv("CKOM_E2E_ROLE_ANALYST")},
			{"ALL", os.Getenv("CKOM_E2E_MTLS_USER")},
		} {
			sql := cksql.Build("GRANT "+grant.privilege+" ON ", database, ".* TO ", cksql.Identifier(grant.principal))
			if err := admin.ExecFragment(ctx, sql); err != nil {
				return err
			}
		}
	}

	client, err := ckom.Open(cfg)
	if err != nil {
		return err
	}
	defer client.Close()
	tables := []ckom.AnyTable{
		usersTable.Table, petsTable.Table, webEventsTable.Table, rewardEventsTable.Table,
		tradeFillsTable.Table, quoteSnapshotsTable.Table, userDailySummaryTable.Table,
		auditEventsTable.Table, writePathBigIntsTable.Table, schemaPrimitivesTable.Table,
		schemaCompoundTable.Table, schemaAggregatesTable.Table, schemaGeoTable.Table,
		schemaJSONAdvancedTable.Table, scenarioClickhouseLogPlatformTable.Table,
		scenarioCDPUserEventsTable.Table, scenarioCDPOrdersTable.Table, scenarioNewJSONEventsTable.Table,
	}
	if e2eCapabilities.QBit {
		tables = append(tables, schemaQBitTable.Table)
	}
	for _, table := range tables {
		if err := client.CreateTable(ctx, table); err != nil {
			return fmt.Errorf("create %s: %w", table.(interface{ Name() string }).Name(), err)
		}
	}
	// Historical scenario rows must remain readable after their TTL dates pass.
	for _, table := range []string{"scenario_clickhouse_log_platform", "scenario_cdp_user_events"} {
		if err := client.ExecFragment(ctx, cksql.Build("SYSTEM STOP TTL MERGES ", cksql.Identifier(table))); err != nil {
			return err
		}
	}

	for _, seed := range []struct {
		table string
		run   func(context.Context, *ckom.Client) error
	}{
		{"users", seedUsers}, {"pets", seedPets}, {"web_events", seedWebEvents},
		{"reward_events", seedRewardEvents}, {"trade_fills", seedTradeFills}, {"quote_snapshots", seedQuoteSnapshots},
	} {
		if err := seed.run(ctx, client); err != nil {
			return fmt.Errorf("seed %s: %w", seed.table, err)
		}
	}

	httpCfg := baseConfig(ckom.ProtocolHTTP, cfg.Database)
	httpCfg.Settings = cfg.Settings
	httpClient, err := ckom.Open(httpCfg)
	if err != nil {
		return err
	}
	defer httpClient.Close()
	if err := ckom.InsertJSONEachRow(ctx, httpClient, schemaCompoundTable.Table, []map[string]any{{
		"id": int32(1), "nullable_value": nil, "array_value": []string{"alpha", "beta"},
		"tuple_value": []any{"login", int32(42)},
		"map_value":   map[string]int32{"a": 1, "b": 2}, "variant_value": int32(7),
		"low_cardinality_value": "vip",
		"nested_value":          []map[string]any{{"name": "first", "score": int32(10)}, {"name": "second", "score": int32(20)}},
	}}); err != nil {
		return fmt.Errorf("seed schema_compound: %w", err)
	}
	for _, sql := range schemaAndScenarioRows {
		if err := client.Exec(ctx, sql); err != nil {
			return fmt.Errorf("seed statement %q: %w", strings.SplitN(sql, "\n", 2)[0], err)
		}
	}
	if e2eCapabilities.QBit {
		return client.Exec(ctx, "INSERT INTO schema_qbit SELECT toInt32(1), CAST([1, 2, 3, 4, 5, 6, 7, 8] AS QBit(Float32, 8))")
	}
	return nil
}

func seedBatch[E ckom.Engine](ctx context.Context, client *ckom.Client, table ckom.Table[E], appendRows func(*ckom.BatchWriter) error) error {
	batch, err := ckom.Batch(ctx, client, table)
	if err != nil {
		return err
	}
	defer batch.Abort(ctx)
	if err := appendRows(batch); err != nil {
		return err
	}
	return batch.Send(ctx)
}

func fixtureTime(month time.Month, seconds int) cktype.DateTime64 {
	t := time.Date(2026, month, 1, 0, 0, seconds, 0, time.UTC)
	out, err := cktype.NewDateTime64(t, 3)
	if err != nil {
		panic(err)
	}
	return out
}

func fixtureDecimal(coefficient int64, scale int32) cktype.Decimal {
	out, err := cktype.NewDecimal(coefficient, scale)
	if err != nil {
		panic(err)
	}
	return out
}

func seedUsers(ctx context.Context, client *ckom.Client) error {
	h := usersTable
	count := datasetCounts.Users
	ids, names, tiers := make([]int32, count), make([]string, count), make([]string, count)
	created := make([]cktype.DateTime64, count)
	for i := range count {
		ids[i] = int32(i + 1)
		switch i {
		case 0:
			names[i] = "alice"
		case 1:
			names[i] = "bob"
		case 2:
			names[i] = "charlie"
		default:
			names[i] = "user_" + strconv.Itoa(i+1)
		}
		switch {
		case i%7 == 0:
			tiers[i] = "vip"
		case i%3 == 0:
			tiers[i] = "standard"
		default:
			tiers[i] = "trial"
		}
		created[i] = fixtureTime(time.January, i)
	}
	return seedBatch(ctx, client, h.Table, func(b *ckom.BatchWriter) error {
		return errors.Join(ckom.AppendColumn(b, h.ID, ids), ckom.AppendColumn(b, h.Name, names),
			ckom.AppendColumn(b, h.Tier, tiers), ckom.AppendColumn(b, h.CreatedAt, created))
	})
}

func seedPets(ctx context.Context, client *ckom.Client) error {
	h := petsTable
	count := datasetCounts.Pets
	ids, owners, names := make([]int32, count), make([]int32, count), make([]string, count)
	created := make([]cktype.DateTime64, count)
	for i := range count {
		ids[i], owners[i] = int32(i+101), int32(i%4000+1)
		switch i {
		case 0:
			names[i] = "milo"
		case 1:
			names[i] = "luna"
		default:
			names[i] = "pet_" + strconv.Itoa(i+1)
		}
		created[i] = fixtureTime(time.January, 3600+i)
	}
	return seedBatch(ctx, client, h.Table, func(b *ckom.BatchWriter) error {
		return errors.Join(ckom.AppendColumn(b, h.ID, ids), ckom.AppendColumn(b, h.OwnerID, owners),
			ckom.AppendColumn(b, h.PetName, names), ckom.AppendColumn(b, h.CreatedAt, created))
	})
}

func seedWebEvents(ctx context.Context, client *ckom.Client) error {
	h := webEventsTable
	countries, devices := [...]string{"US", "SG", "AU", "GB"}, [...]string{"ios", "android", "web"}
	return seedBatch(ctx, client, h.Table, func(b *ckom.BatchWriter) error {
		const chunkSize = 10_000
		for start := 0; start < datasetCounts.WebEvents; start += chunkSize {
			n := min(chunkSize, datasetCounts.WebEvents-start)
			ids, users := make([]uint64, n), make([]int32, n)
			country, device := make([]string, n), make([]string, n)
			viewed, revenue := make([]cktype.DateTime64, n), make([]cktype.Decimal, n)
			tags, scores := make([][]string, n), make([][]uint8, n)
			for j := range n {
				i := start + j
				ids[j], users[j] = uint64(i+1), int32(i%datasetCounts.Users+1)
				country[j], device[j] = countries[i%len(countries)], devices[i%len(devices)]
				viewed[j] = fixtureTime(time.February, i*37)
				revenue[j] = fixtureDecimal(int64(i%2500)*10, 2)
				tags[j] = []string{"tag_" + strconv.Itoa(i%10), "segment_" + strconv.Itoa(i%5)}
				scores[j] = []uint8{uint8(i%10 + 1), uint8((i+3)%10 + 1)}
			}
			if err := errors.Join(
				ckom.AppendColumn(b, h.EventID, ids), ckom.AppendColumn(b, h.UserID, users),
				ckom.AppendColumn(b, h.Country, country), ckom.AppendColumn(b, h.DeviceType, device),
				ckom.AppendColumn(b, h.ViewedAt, viewed), ckom.AppendColumn(b, h.Revenue, revenue),
				ckom.AppendColumn(b, h.Tags, tags), ckom.AppendColumn(b, h.TagScores, scores),
			); err != nil {
				return err
			}
			if err := b.Flush(ctx); err != nil {
				return err
			}
		}
		return nil
	})
}

func seedRewardEvents(ctx context.Context, client *ckom.Client) error {
	h := rewardEventsTable
	return seedBatch(ctx, client, h.Table, func(b *ckom.BatchWriter) error {
		for _, group := range []struct {
			count, offset, orderBase, channel, syncOffset int
			extraScaled                                   int64
			deleted                                       uint8
			version                                       uint64
		}{
			{count: 20_000, orderBase: 900_000, syncOffset: 5, version: 1},
			{count: 3_000, orderBase: 900_000, channel: 2, syncOffset: 4*3600 + 5, extraScaled: 125_000, version: 2},
			{count: 1_000, offset: 3_000, orderBase: 930_000, channel: 1, syncOffset: 8*3600 + 5, extraScaled: 75_000, deleted: 1, version: 2},
		} {
			for i := range group.count {
				j := i + group.offset
				channel := group.channel
				if channel == 0 {
					channel = 2 - i%2
				}
				points := fixtureDecimal(int64(i%3000)*1000+group.extraScaled, 5)
				if err := b.AppendRow(int32(j+1), "user_"+strconv.Itoa(j%datasetCounts.Users+1), points,
					int64(group.orderBase+i+1), int32(channel), fixtureTime(time.March, j),
					fixtureTime(time.March, j+group.syncOffset), group.deleted, group.version); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

var symbols = [...]string{"EURUSD", "XAUUSD", "BTCUSD", "AAPL", "TSLA"}

func seedTradeFills(ctx context.Context, client *ckom.Client) error {
	return seedBatch(ctx, client, tradeFillsTable.Table, func(b *ckom.BatchWriter) error {
		for i := range datasetCounts.TradeFills {
			if err := b.AppendRow(uint64(i+1), int32(i%datasetCounts.Users+1), symbols[i%len(symbols)],
				fixtureTime(time.April, i*12+7), fixtureDecimal(int64((i%40+1)*50), 2)); err != nil {
				return err
			}
		}
		return nil
	})
}

func seedQuoteSnapshots(ctx context.Context, client *ckom.Client) error {
	baseScaled := [...]int64{110_000, 235_000_000, 6_500_000_000, 18_000_000, 29_000_000}
	return seedBatch(ctx, client, quoteSnapshotsTable.Table, func(b *ckom.BatchWriter) error {
		for i := range datasetCounts.QuoteSnapshots {
			symbol := i % len(symbols)
			bid := fixtureDecimal(baseScaled[symbol]+int64(i%100)*100, 5)
			if err := b.AppendRow(symbols[symbol], fixtureTime(time.April, i*6), bid); err != nil {
				return err
			}
		}
		return nil
	})
}

var schemaAndScenarioRows = []string{
	`INSERT INTO schema_primitives
    SELECT
      toInt32(1),
      toInt8(-8),
      toInt16(-16),
      toInt32(-32),
      toInt64(-64),
      toUInt8(8),
      toUInt16(16),
      toUInt32(32),
      toUInt64(64),
      CAST(3.25 AS Float32),
      CAST(6.5 AS Float64),
      toBFloat16(1.75),
      'hello world',
      CAST('ABCD' AS FixedString(4)),
      CAST(1234.56 AS Decimal(18, 2)),
      toDate('2026-01-10'),
      toDate32('2026-01-11'),
      CAST('12:34:56' AS Time),
      CAST('12:34:56.789' AS Time64(3)),
      toDateTime('2026-01-12 01:02:03'),
      toDateTime64('2026-01-12 01:02:03.456', 3),
      toBool(1),
      toUUID('123e4567-e89b-12d3-a456-426614174000'),
      toIPv4('192.168.10.1'),
      toIPv6('2001:db8::1'),
      CAST('{"id":1,"label":"json-value"}' AS JSON),
      CAST('dynamic-value' AS Dynamic),
      CAST('active' AS Enum8('active' = 1, 'paused' = 2)),
      CAST('silver' AS Enum16('bronze' = 1000, 'silver' = 2000))`,
	`INSERT INTO schema_aggregates
    SELECT
      toUInt32(1),
      sumState(toUInt64(7)),
      toInt64(11)`,
	`INSERT INTO schema_geo
    SELECT
      toInt32(1),
      (1.5, 2.5),
      [(0., 0.), (1., 0.), (1., 1.), (0., 0.)],
      [(0., 0.), (1., 1.)],
      [[(0., 0.), (1., 1.)], [(2., 2.), (3., 3.)]],
      [[(0., 0.), (1., 0.), (1., 1.), (0., 0.)]],
      [[[(0., 0.), (1., 0.), (1., 1.), (0., 0.)]]]`,
	`INSERT INTO schema_json_advanced (id, payload, payload_with_default) VALUES
      (1, '{"user_id":"999","tag":"alpha","nested":{"score":42}}', '{"note":"first"}'),
      (2, '{"user_id":"1000","tag":"beta","nested":{"score":5}}', DEFAULT)`,
	`INSERT INTO scenario_clickhouse_log_platform (
      timestamp, event_date, event_time, trace_id, span_id, trace_flags,
      severity_text, severity_number, service_name, body, namespace, cell,
      cloud_provider, region, container_name, pod_name, logger_name, log_level,
      scope_attributes, resource_attributes, log_attributes
    ) VALUES
      (toDateTime64('2026-05-11 10:00:00.000000000', 9), toDate('2026-05-11'),
       toDateTime('2026-05-11 10:00:00'), 'trace-aaa1', 'span-001', 1,
       'INFO', 9, 'orders-service', 'order created', 'production', 'us-east-1a',
       'aws', 'us-east-1', 'orders-7c8d', 'orders-7c8d-xyz', 'app.orders',
       'INFO', map('module','order'), map('service.version','1.4.2'), map('order_id','o-1001')),
      (toDateTime64('2026-05-11 10:05:00.000000000', 9), toDate('2026-05-11'),
       toDateTime('2026-05-11 10:05:00'), 'trace-aaa2', 'span-002', 1,
       'ERROR', 17, 'payments-service', 'card declined', 'production', 'us-east-1b',
       'aws', 'us-east-1', 'pay-9f1', 'pay-9f1-abc', 'app.payments',
       'ERROR', map('module','charge'), map('service.version','3.2.0'), map('error_code','CARD_DECLINED'))`,
	`INSERT INTO scenario_cdp_user_events (
      event_id, event_time, user_id, session_id, event_type, page_url, referrer,
      product_id, category_id, search_query, device_type, country, properties
    ) VALUES
      (toUUID('00000000-0000-4000-8000-000000000001'), toDateTime64('2026-05-11 10:00:00.000', 3), 1001, 'sess-1',
       'page_view', '/', 'google', NULL, NULL, '', 'mobile', 'US', map()),
      (toUUID('00000000-0000-4000-8000-000000000002'), toDateTime64('2026-05-11 10:01:00.000', 3), 1001, 'sess-1',
       'add_to_cart', '/p/widget', '', 5001, 12, '', 'mobile', 'US', map('qty','2')),
      (toUUID('00000000-0000-4000-8000-000000000003'), toDateTime64('2026-05-11 10:02:00.000', 3), 1001, 'sess-1',
       'checkout', '/checkout', '', NULL, NULL, '', 'mobile', 'US', map()),
      (toUUID('00000000-0000-4000-8000-000000000004'), toDateTime64('2026-05-11 10:03:00.000', 3), 1001, 'sess-1',
       'purchase_complete', '/thanks', '', NULL, NULL, '', 'mobile', 'US', map())`,
	`INSERT INTO scenario_cdp_orders (
      order_id, updated_at, user_id, order_date, status, total_amount, currency,
      item_count, items
    ) VALUES
      ('ord-1', toDateTime64('2026-05-11 10:03:30.000', 3), 1001,
       toDate('2026-05-11'), 'paid', 79.99, 'USD', 2, [5001, 5002]),
      ('ord-2', toDateTime64('2026-04-20 14:15:00.000', 3), 1002,
       toDate('2026-04-20'), 'paid', 199.00, 'USD', 1, [5001]),
      ('ord-3', toDateTime64('2026-03-10 11:00:00.000', 3), 1001,
       toDate('2026-03-10'), 'paid', 25.50, 'USD', 1, [5002])`,
}
