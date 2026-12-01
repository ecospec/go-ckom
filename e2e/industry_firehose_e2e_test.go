//go:build e2e

package e2e_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

func TestIndustryFirehose(t *testing.T) {
	requireE2E(t)
	settings := ckom.Settings{"async_insert": 0}
	for _, family := range []string{"json", "dynamic", "variant"} {
		found := false
		for _, name := range []string{"allow_experimental_" + family + "_type", "enable_" + family + "_type"} {
			if _, ok := e2eCapabilities.DefaultSettings[name]; ok {
				settings[name] = 1
				found = true
			}
		}
		if !found {
			t.Skipf("ClickHouse %s does not expose a %s type setting", e2eCapabilities.Version, family)
		}
	}
	const partialRegexp = "type_json_use_partial_match_to_skip_paths_by_regexp"
	if _, ok := e2eCapabilities.DefaultSettings[partialRegexp]; !ok {
		t.Skipf("ClickHouse %s cannot apply SKIP REGEXP '^_tmp_' as a prefix match", e2eCapabilities.Version)
	}
	settings[partialRegexp] = 1

	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		defer cancel()
		client = client.WithSettings(settings)

		b := ckom.NewTableBuilder(uniqueTempName("firehose"), ckom.NewMergeTree())
		received := ckom.AddColumn(b, ckom.Column("received", ckom.DateTime64(6, "UTC")).Codec(ckom.CodecDoubleDelta(), ckom.CodecZSTD(1)))
		id := addColumn(b, "id", ckom.UInt64())
		payload := addColumn(b, "payload", ckom.JSON(
			ckom.MaxDynamicPaths(2), ckom.MaxDynamicTypes(2),
			ckom.JSONHintPath("did", ckom.String()), ckom.JSONHintPath("time_us", ckom.UInt64()),
			ckom.JSONHintPath("kind", ckom.LowCardinality(ckom.String())),
			ckom.JSONHintPath("commit.collection", ckom.LowCardinality(ckom.String())),
			ckom.SkipPath("debug"), ckom.SkipRegexp("^_tmp_"),
		))
		detail := addColumn(b, "detail", ckom.Dynamic(2))
		quality := addColumn(b, "quality", ckom.Variant(ckom.UInt64(), ckom.String()))
		did := ckom.JSONPathExpr(payload, "did", ckom.String())
		table := b.Build(ckom.TableOptions{
			PartitionBy: []ckom.AnyExpr{fn.ToYYYYMM(received)},
			OrderBy:     []ckom.AnyExpr{received, id},
			TTL:         []ckom.AnyExpr{cksql.Expr(cksql.Raw("toDateTime(received) + INTERVAL 14 DAY"), ckom.DateTime())},
			Indices:     []ckom.IndexDef{ckom.Index("did_bf", did, "bloom_filter", 2, ckom.Literal(ckom.Float64(), 0.01))},
			Settings:    []ckom.Setting{ckom.SettingKV("index_granularity", 8192)},
		})
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := client.ExecFragment(ctx, cksql.Build("DROP TABLE IF EXISTS ", table, " SYNC")); err != nil {
				t.Errorf("drop %s: %v", table.Name(), err)
			}
		})
		if err := client.CreateTable(ctx, table); err != nil {
			t.Fatalf("create firehose table: %v", err)
		}

		var serverNow uint32
		if err := scanOne(ctx, client, cksql.Raw("SELECT toUnixTimestamp(now('UTC'))"), &serverNow); err != nil {
			t.Fatal(err)
		}
		anchor := time.Unix(int64(serverNow), 0).UTC().Add(-time.Hour)
		stamp, err := cktype.NewDateTime64(anchor, 6)
		if err != nil {
			t.Fatal(err)
		}

		newDynamic := func(arm string, value any) cktype.Dynamic {
			t.Helper()
			v, err := cktype.NewDynamic(arm, value)
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
		newVariant := func(arm string, value any) cktype.Variant {
			t.Helper()
			v, err := cktype.NewVariant(arm, value)
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
		fixture := []struct {
			document   string
			did        string
			micros     uint64
			collection string
			text       cktype.Option[string]
			record     bool
			detail     cktype.Dynamic
			quality    cktype.Variant
		}{
			{
				document: `{"did":"did:plc:first","time_us":9007199254740993,"kind":"commit","commit":{"collection":"app.bsky.feed.post","record":{"text":"hello"}},"debug":{"discard":1},"_tmp_scratch":true}`,
				did:      "did:plc:first", micros: 9007199254740993, collection: "app.bsky.feed.post", text: cktype.Some("hello"), record: true,
				detail: newDynamic("Int64", int64(-42)), quality: newVariant("UInt64", uint64(9007199254740993)),
			},
			{
				document: `{"did":"did:plc:second","time_us":9007199254740994,"kind":"commit","commit":{"collection":"app.bsky.feed.post","record":{"text":42}}}`,
				did:      "did:plc:second", micros: 9007199254740994, collection: "app.bsky.feed.post", text: cktype.Null[string](), record: true,
				detail: newDynamic("String", "relay"), quality: newVariant("String", "verified"),
			},
			{
				document: `{"did":"did:plc:partial","time_us":3,"kind":"commit","commit":{"operation":"delete"}}`,
				did:      "did:plc:partial", micros: 3, text: cktype.Null[string](),
				detail: newDynamic("Int64", int64(3)), quality: newVariant("UInt64", uint64(3)),
			},
			{
				document: `{"did":"did:plc:identity","time_us":4,"kind":"identity"}`,
				did:      "did:plc:identity", micros: 4, text: cktype.Null[string](),
				detail: cktype.NullDynamic(), quality: cktype.NullVariant(),
			},
			{
				document: `{"did":"did:plc:overflow","time_us":5,"kind":"identity","extra_a":"alpha","extra_b":"beta","extra_c":"gamma","extra_d":"delta"}`,
				did:      "did:plc:overflow", micros: 5, text: cktype.Null[string](),
				detail: newDynamic("String", "overflow"), quality: cktype.NullVariant(),
			},
		}
		batch, err := ckom.Batch(ctx, client, table)
		if err != nil {
			t.Fatal(err)
		}
		defer batch.Abort(ctx)

		assertRejected := func(label string, payload any, variant cktype.Variant) {
			t.Helper()
			err := batch.AppendRow(stamp, uint64(999), payload, cktype.NullDynamic(), variant)
			ckErr, ok := errors.AsType[*ckom.Error](err)
			if !ok || ckErr.Kind != ckom.ErrorKindClientValidation || ckErr.ExecutionState != ckom.ExecutionStateNotSent || batch.Rows() != 0 {
				t.Fatalf("%s: expected client validation before dispatch with zero staged rows, got rows=%d err=%v", label, batch.Rows(), err)
			}
		}
		assertRejected("JSON array", `[{"value":1}]`, cktype.NullVariant())
		assertRejected("JSON scalar", `42`, cktype.NullVariant())
		assertRejected("undeclared Variant arm", cktype.JSONDoc{}, newVariant("Int64", int64(1)))
		assertRejected("unrepresentable Variant value", cktype.JSONDoc{}, newVariant("UInt64", int64(-1)))
		for i, row := range fixture {
			at, err := cktype.NewDateTime64(anchor.Add(time.Duration(i)*time.Microsecond), 6)
			if err != nil {
				t.Fatal(err)
			}
			doc, err := cktype.ParseJSONDoc([]byte(row.document))
			if err != nil {
				t.Fatalf("parse event %d: %v", i+1, err)
			}
			if err := batch.AppendRow(at, uint64(i+1), doc, row.detail, row.quality); err != nil {
				t.Fatalf("append event %d: %v", i+1, err)
			}
		}
		if err := batch.Send(ctx); err != nil {
			t.Fatalf("send firehose block: %v", err)
		}

		type event struct {
			id, micros             uint64
			did, detail, quality   string
			text                   cktype.Option[string]
			commit                 cktype.JSONDoc
			paths, dynamic, shared []string
		}
		query := ckom.From(table).OrderBy(ckom.Asc(id)).SelectRow(func(b *ckom.RowBinder, row *event) {
			b.Bind(id, &row.id)
			b.Bind(ckom.As(did, "did"), &row.did)
			b.Bind(ckom.As(ckom.JSONPathExpr(payload, "time_us", ckom.UInt64()), "micros"), &row.micros)
			b.Bind(ckom.As(ckom.LiftNullable(ckom.JSONDynamicCastExpr(payload, "commit.record.text", ckom.String())), "text"), &row.text)
			b.Bind(ckom.As(ckom.JSONSubobjectExpr(payload, "commit"), "commit_object"), &row.commit)
			b.Bind(ckom.As(fn.DynamicType(detail), "detail_type"), &row.detail)
			b.Bind(ckom.As(ckom.Cast(fn.VariantType(quality), ckom.String()), "quality_type"), &row.quality)
			b.Bind(ckom.As(fn.JSONAllPaths(payload), "paths"), &row.paths)
			b.Bind(ckom.As(ckom.TypedFuncExpr[[]string]("JSONDynamicPaths", ckom.Array(ckom.String()).TypeInfo(), payload), "dynamic_paths"), &row.dynamic)
			b.Bind(ckom.As(ckom.TypedFuncExpr[[]string]("JSONSharedDataPaths", ckom.Array(ckom.String()).TypeInfo(), payload), "shared_paths"), &row.shared)
		})
		rows, err := query.All(ctx, client)
		if err != nil || len(rows) != len(fixture) {
			t.Fatalf("firehose readback: got %d rows, want %d, err=%v", len(rows), len(fixture), err)
		}
		for i, row := range rows {
			want := fixture[i]
			if row.id != uint64(i+1) || row.did != want.did || row.micros != want.micros || row.text != want.text {
				t.Fatalf("event %d: id=%d did=%q time_us=%d text=%v, want did=%q time_us=%d text=%v", i+1, row.id, row.did, row.micros, row.text, want.did, want.micros, want.text)
			}
			detailType, qualityType := want.detail.Type(), want.quality.Type()
			if want.detail.IsNull() {
				detailType = "None"
			}
			if want.quality.IsNull() {
				qualityType = "None"
			}
			if row.detail != detailType || row.quality != qualityType {
				t.Fatalf("event %d: dynamicType=%q variantType=%q, want %q and %q", row.id, row.detail, row.quality, detailType, qualityType)
			}
			commit, err := cktype.JSONAs[struct {
				Collection *string `json:"collection"`
			}](row.commit)
			if err != nil || commit.Collection == nil || *commit.Collection != want.collection {
				t.Fatalf("event %d: commit=%s, want collection=%q, err=%v", row.id, row.commit, want.collection, err)
			}
			if _, present, err := row.commit.Path("record"); err != nil || present != want.record {
				t.Fatalf("event %d: commit=%s, want record present=%t, err=%v", row.id, row.commit, want.record, err)
			}
			if row.id == 2 {
				text, present, err := row.commit.Path("record", "text")
				if err != nil || !present || (string(text) != `42` && string(text) != `"42"`) {
					t.Fatalf("numeric event text: got %s, want 42, err=%v", text, err)
				}
			}
			if _, present, err := row.commit.Path("operation"); err != nil || present != (row.id == 3) {
				t.Fatalf("event %d: commit=%s, want operation present=%t, err=%v", row.id, row.commit, row.id == 3, err)
			}
			for _, path := range row.paths {
				if path == "debug" || strings.HasPrefix(path, "debug.") || strings.HasPrefix(path, "_tmp_") {
					t.Fatalf("event %d unexpectedly retained skipped path %q", row.id, path)
				}
			}
			if len(row.dynamic) > 2 {
				t.Fatalf("event %d exceeded the dynamic path limit: %v", row.id, row.dynamic)
			}
		}

		overflow := rows[len(rows)-1]
		extras := []string{"extra_a", "extra_b", "extra_c", "extra_d"}
		if len(overflow.shared) < len(extras)-2 {
			t.Fatalf("overflow event has insufficient shared paths: %v", overflow.shared)
		}
		for _, path := range extras {
			if !slices.Contains(overflow.paths, path) || !(slices.Contains(overflow.dynamic, path) || slices.Contains(overflow.shared, path)) {
				t.Fatalf("overflow path %q missing: all=%v dynamic=%v shared=%v", path, overflow.paths, overflow.dynamic, overflow.shared)
			}
		}
		var parts uint64
		if err := scanOne(ctx, client, cksql.Build("SELECT uniqExact(_part) FROM ", table), &parts); err != nil || parts != 1 {
			t.Fatalf("firehose fixture must occupy one part, got %d, err=%v", parts, err)
		}

		project := func(path string) ckom.Expr[cktype.Option[string]] {
			return ckom.As(ckom.LiftNullable(ckom.JSONDynamicCastExpr(payload, path, ckom.String())), path)
		}
		values, err := ckom.From(table).Where(ckom.Eq(id, overflow.id)).
			Select4(project(extras[0]), project(extras[1]), project(extras[2]), project(extras[3])).One(ctx, client)
		if got := [4]cktype.Option[string]{values.V1, values.V2, values.V3, values.V4}; err != nil ||
			got != [4]cktype.Option[string]{cktype.Some("alpha"), cktype.Some("beta"), cktype.Some("gamma"), cktype.Some("delta")} {
			t.Fatalf("overflow path access: got %v, err=%v", got, err)
		}
	})
}
