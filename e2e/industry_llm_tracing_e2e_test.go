//go:build e2e

package e2e_test

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

func TestIndustryLLMTracing(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		writer := client.WithSettings(ckom.Settings{"async_insert": 0})

		var now cktype.DateTime64
		if err := scanOne(ctx, client, cksql.Raw("SELECT now64(6, 'UTC')"), &now); err != nil {
			t.Fatal(err)
		}
		anchor := now.Time().UTC().Truncate(time.Second).Add(-time.Minute)
		at := func(micros int64) cktype.DateTime64 {
			ts, err := cktype.DateTime64FromTicks(anchor.UnixMicro()+654_321+micros, 6)
			if err != nil {
				t.Fatal(err)
			}
			return ts
		}

		tb := ckom.NewTableBuilder(uniqueTempName("llm_tracing_trace_spans"), ckom.NewMergeTree())
		project := addColumn(tb, "project", ckom.String())
		trace := addColumn(tb, "trace", ckom.UUID())
		span := addColumn(tb, "span", ckom.UInt64())
		parent := addColumn(tb, "parent", ckom.Nullable(ckom.UInt64()))
		kind := addColumn(tb, "kind", ckom.Enum8(
			ckom.EnumMember{Label: "trace", Value: 1},
			ckom.EnumMember{Label: "span", Value: 2},
			ckom.EnumMember{Label: "generation", Value: 3},
		))
		ts := ckom.AddColumn(tb, ckom.Column("ts", ckom.DateTime64(6, "UTC")).Codec(ckom.CodecDoubleDelta(), ckom.CodecZSTD(1)))
		latency := addColumn(tb, "latency_us", ckom.UInt64())
		attrs := ckom.AddColumn(tb, ckom.Column("attrs", ckom.Map(ckom.String(), ckom.String())).Codec(ckom.CodecZSTD(1)))
		metadata := addColumn(tb, "metadata", ckom.JSON(ckom.JSONHintPath("model", ckom.String())))
		message := ckom.AddColumn(tb, ckom.Column("message", ckom.String()).Codec(ckom.CodecZSTD(1)))
		table := tb.Build(ckom.TableOptions{
			PartitionBy: []ckom.AnyExpr{cksql.Expr(cksql.Raw("toYYYYMM(ts)"), ckom.UInt32())},
			OrderBy:     []ckom.AnyExpr{project, ts, trace, span},
			TTL:         []ckom.AnyExpr{cksql.Expr(cksql.Raw("toDateTime(ts) + INTERVAL 30 DAY"), ckom.DateTime())},
			Indices: []ckom.IndexDef{
				ckom.Index("trace_bf", trace, "bloom_filter", 2, ckom.LiteralAny(0.01)),
				ckom.Index("msg_ng", message, "ngrambf_v1", 2,
					ckom.LiteralAny(3), ckom.LiteralAny(4096), ckom.LiteralAny(3), ckom.LiteralAny(0)),
			},
			Settings: []ckom.Setting{ckom.SettingKV("index_granularity", 8192)},
		})
		t.Cleanup(func() {
			cleanup, stop := context.WithTimeout(context.Background(), 15*time.Second)
			defer stop()
			if err := client.DropTable(cleanup, table, ckom.DropOptions{IfExists: true, Sync: true}); err != nil {
				t.Errorf("drop %s: %v", table.Name(), err)
			}
		})
		if err := client.CreateTable(ctx, table); err != nil {
			t.Fatalf("create trace spans: %v", err)
		}

		var ddl string
		if err := scanOne(ctx, client, cksql.Build("SHOW CREATE TABLE ", cksql.Identifier(table.Name())), &ddl); err != nil {
			t.Fatal(err)
		}
		normalizedDDL := strings.Join(strings.Fields(strings.ReplaceAll(ddl, "`", "")), " ")
		for _, index := range []string{
			"INDEX trace_bf trace TYPE bloom_filter(0.01) GRANULARITY 2",
			"INDEX msg_ng message TYPE ngrambf_v1(3, 4096, 3, 0) GRANULARITY 2",
		} {
			if !strings.Contains(normalizedDDL, index) {
				t.Errorf("SHOW CREATE TABLE missing %q:\n%s", index, ddl)
			}
		}

		const projectA, projectB = "proj_a", "proj_b"
		traceID := cktype.NewUUID()

		type toolPayload struct {
			Name string `json:"name"`
			Step int    `json:"step"`
		}
		type spanMetadata struct {
			Model string      `json:"model"`
			Tool  toolPayload `json:"tool,omitzero"`
		}
		type spanFixture struct {
			project, kind, message, provider string
			ts                               cktype.DateTime64
			id, latency                      uint64
			parent                           *uint64
			metadata                         spanMetadata
		}
		fixture := []spanFixture{
			{project: projectB, id: 3, parent: new(uint64(1)), kind: "generation", ts: at(10), latency: 99_999,
				message: "interactive tool search", provider: "tenant-b", metadata: spanMetadata{"m2", toolPayload{"external", 9}}},
			{project: projectA, id: 4, parent: new(uint64(1)), kind: "span", ts: at(10), latency: 250, message: "interactive tool search"},
			{project: projectA, id: 3, parent: new(uint64(2)), kind: "generation", ts: at(10), latency: 200,
				message: "interactive tool search", provider: "test", metadata: spanMetadata{"m1", toolPayload{"search", 1}}},
			{project: projectA, id: 1, kind: "trace", ts: at(0), latency: 1_500, message: "request root"},
			{project: projectA, id: 2, parent: new(uint64(1)), kind: "span", ts: at(10), latency: 500, message: "agent"},
			{project: projectA, id: 5, parent: new(uint64(4)), kind: "generation", ts: at(20), latency: 200,
				message: "interactive tool lookup", provider: "test", metadata: spanMetadata{"m1", toolPayload{"lookup", 2}}},
			{project: projectA, id: 6, parent: new(uint64(1)), kind: "generation", ts: at(5), latency: 175,
				message: "interactive warmup", provider: "test", metadata: spanMetadata{"m1", toolPayload{"warmup", 1}}},
			{project: projectA, id: 7, parent: new(uint64(2)), kind: "generation", ts: at(12), latency: 350,
				message: "background rerank", provider: "test", metadata: spanMetadata{"m1", toolPayload{"rerank", 1}}},
			{project: projectB, id: 1, kind: "trace", ts: at(0), latency: 100_000, message: "request root"},
		}
		const bulkCount = 256
		agentID := new(uint64(2))
		for i := range bulkCount {
			fixture = append(fixture, spanFixture{
				project: projectA, id: uint64(1_000 + i), parent: agentID, kind: "generation",
				ts: at(int64(100 + i/2)), latency: uint64(100 + 5*((i*73)%bulkCount)),
				message: "batch embedding", provider: "test", metadata: spanMetadata{"m1", toolPayload{"embed", 1}},
			})
		}
		if err := seedBatch(ctx, writer, table, func(batch *ckom.BatchWriter) error {
			for _, s := range fixture {
				raw, err := json.Marshal(s.metadata)
				if err != nil {
					return err
				}
				doc, err := cktype.ParseJSONDoc(raw)
				if err != nil {
					return err
				}
				if err := batch.AppendRow(s.project, traceID, s.id, cktype.OptFromPtr(s.parent), s.kind, s.ts, s.latency,
					[]cktype.MapEntry[string, string]{{Key: "provider", Value: s.provider}}, doc, s.message); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("insert trace spans: %v", err)
		}

		slices.SortFunc(fixture, func(a, b spanFixture) int {
			return cmp.Or(cmp.Compare(a.ts.Ticks(), b.ts.Ticks()), cmp.Compare(a.id, b.id), cmp.Compare(a.project, b.project))
		})
		source := ckom.From(table)
		scoped := ckom.Prewhere(source, ckom.Eq(project, projectA))
		model := fn.JSONPath[string](metadata, "model")
		provider := ckom.TypedFuncExpr[string]("arrayElement", ckom.String().TypeInfo(), attrs, ckom.LiteralAny("provider"))

		t.Run("tenant hierarchy", func(t *testing.T) {
			type row struct {
				project, kind, model, provider string
				trace                          cktype.UUID
				id, latency                    uint64
				parent                         cktype.Option[uint64]
				ts                             cktype.DateTime64
				metadata                       cktype.JSONDoc
			}
			query := scoped.Where(ckom.Eq(trace, traceID)).OrderBy(ckom.Asc(ts), ckom.Asc(span))
			rows, err := query.SelectRow(func(b *ckom.RowBinder, r *row) {
				b.Bind(project, &r.project)
				b.Bind(trace, &r.trace)
				b.Bind(span, &r.id)
				b.Bind(parent, &r.parent)
				b.Bind(kind, &r.kind)
				b.Bind(ts, &r.ts)
				b.Bind(latency, &r.latency)
				b.Bind(metadata, &r.metadata)
				b.Bind(model, &r.model)
				b.Bind(provider, &r.provider)
			}).All(ctx, client)
			if err != nil {
				t.Fatal(err)
			}
			wantRows := slices.DeleteFunc(slices.Clone(fixture), func(s spanFixture) bool { return s.project != projectA })
			if len(rows) != len(wantRows) {
				t.Fatalf("tenant %s has %d spans, want %d", projectA, len(rows), len(wantRows))
			}

			seen := make(map[uint64]bool, len(rows))
			children := make(map[uint64][]uint64)
			// ClickHouse HTTP JSON can quote integers inside JSON objects.
			metadataOptions := json.WithUnmarshalers(json.UnmarshalFromFunc(func(dec *jsontext.Decoder, step *int) error {
				token, err := dec.ReadToken()
				if err != nil {
					return err
				}
				*step, err = strconv.Atoi(token.String())
				return err
			}))
			for i, got := range rows {
				want := wantRows[i]
				if got.project != projectA || got.trace != traceID || got.id != want.id ||
					got.kind != want.kind || got.latency != want.latency {
					t.Errorf("span row %d = %+v, want project %s trace %s span %d kind %s latency %d",
						i, got, projectA, traceID, want.id, want.kind, want.latency)
				}
				if got.ts.Ticks() != want.ts.Ticks() || got.ts.Precision() != 6 || got.ts.Location().String() != "UTC" {
					t.Errorf("span %d timestamp = %s (%s, precision %d), want %s UTC at precision 6",
						want.id, got.ts, got.ts.Location(), got.ts.Precision(), want.ts)
				}
				if got.parent != cktype.OptFromPtr(want.parent) {
					t.Errorf("span %d parent = %+v, want %+v", want.id, got.parent, cktype.OptFromPtr(want.parent))
				}
				if parentID, ok := got.parent.Get(); ok {
					if !seen[parentID] {
						t.Errorf("span %d references missing or later parent %d", got.id, parentID)
					}
					children[parentID] = append(children[parentID], got.id)
				}
				seen[got.id] = true

				payload, err := cktype.JSONAs[spanMetadata](got.metadata, metadataOptions)
				if err != nil || payload != want.metadata || got.model != want.metadata.Model || got.provider != want.provider {
					t.Errorf("span %d metadata = %s, model = %q, provider = %q, decode error = %v; want %+v, %q",
						want.id, got.metadata, got.model, got.provider, err, want.metadata, want.provider)
				}
			}
			if !slices.Equal(children[1], []uint64{6, 2, 4}) || len(children[2]) != bulkCount+2 ||
				!slices.Equal(children[2][:2], []uint64{3, 7}) || !slices.Equal(children[4], []uint64{5}) {
				t.Errorf("unexpected hierarchy: root children %v, agent child count %d, retriever children %v",
					children[1], len(children[2]), children[4])
			}
		})

		t.Run("generation latency percentiles", func(t *testing.T) {
			const percentile = 0.95
			p95 := ckom.WithExprType(ckom.ParametricFuncExpr[float64]("quantileTDigest",
				[]ckom.AnyExpr{ckom.LiteralAny(percentile)}, latency), ckom.Float64().TypeInfo())
			anyModel := ckom.TypedFuncExpr[string]("any", ckom.String().TypeInfo(), model)
			anyProvider := ckom.TypedFuncExpr[string]("any", ckom.String().TypeInfo(), provider)

			for _, tc := range []struct {
				name, text  string
				count       int
				toleranceUS float64
			}{
				{name: "singleton", text: "interactive tool search", count: 1},
				{name: "constant", text: "interactive tool", count: 2},
				// Ten microseconds allows TDigest interpolation and compression across two fixture steps.
				{name: "varied", text: "batch embedding", count: bulkCount, toleranceUS: 10},
			} {
				t.Run(tc.name, func(t *testing.T) {
					generations := scoped.Where(ckom.Eq(kind, "generation"), ckom.Contains(message, tc.text))
					query := generations.Select4(fn.Count(), p95, anyModel, anyProvider)
					compiled, err := query.ToSQL()
					if err != nil {
						t.Fatal(err)
					}
					boundPattern := false
					for _, value := range compiled.Params {
						if pattern, ok := value.(string); ok && pattern == "%"+tc.text+"%" {
							boundPattern = true
							break
						}
					}
					if !strings.Contains(compiled.Statement, " PREWHERE ") || !strings.Contains(compiled.Statement, " LIKE {") ||
						!boundPattern {
						t.Fatalf("expected PREWHERE and bound LIKE pattern, got %s with %v", compiled.Statement, compiled.Params)
					}
					got, err := query.One(ctx, client)
					if err != nil {
						t.Fatal(err)
					}

					var exact []uint64
					for _, s := range fixture {
						if s.project == projectA && s.kind == "generation" && strings.Contains(s.message, tc.text) {
							exact = append(exact, s.latency)
						}
					}
					if len(exact) != tc.count {
						t.Fatalf("percentile oracle matched %d fixture rows, want %d", len(exact), tc.count)
					}
					slices.Sort(exact)
					want := float64(exact[int(math.Ceil(percentile*float64(len(exact))))-1])
					if got.V1 != uint64(len(exact)) || got.V3 != "m1" || got.V4 != "test" ||
						math.IsNaN(got.V2) || math.Abs(got.V2-want) > tc.toleranceUS {
						t.Errorf("generation stats = %+v, want count %d, p95 %g µs ± %g, model m1, provider test",
							got, len(exact), want, tc.toleranceUS)
					}
				})
			}
		})

		t.Run("optional filters and CountRows", func(t *testing.T) {
			for _, tc := range []struct {
				name                string
				project, kind, text *string
				start, end          *cktype.DateTime64
			}{
				{name: "all nil"},
				{name: "partial tenant", project: new(projectA), start: new(at(10))},
				{name: "partial cross tenant", text: new("interactive tool search")},
				{name: "all set", project: new(projectA), kind: new("generation"), text: new("interactive"), start: new(at(10)), end: new(at(20))},
				{name: "empty result", project: new(projectB), text: new("batch embedding")},
			} {
				t.Run(tc.name, func(t *testing.T) {
					filtered := ckom.Prewhere(source, ckom.EqOpt(project, tc.project)).
						Where(ckom.EqOpt(kind, tc.kind), ckom.GteOpt(ts, tc.start), ckom.LtOpt(ts, tc.end), ckom.ContainsOpt(message, tc.text)).
						OrderBy(ckom.Asc(ts), ckom.Asc(span), ckom.Asc(project))
					got, err := filtered.Select4(project, span, ts, latency).All(ctx, client)
					if err != nil {
						t.Fatal(err)
					}
					count, err := filtered.CountRows().One(ctx, client)
					if err != nil {
						t.Fatal(err)
					}

					var want []spanFixture
					for _, s := range fixture {
						if (tc.project == nil || s.project == *tc.project) &&
							(tc.kind == nil || s.kind == *tc.kind) &&
							(tc.text == nil || strings.Contains(s.message, *tc.text)) &&
							(tc.start == nil || s.ts.Ticks() >= tc.start.Ticks()) &&
							(tc.end == nil || s.ts.Ticks() < tc.end.Ticks()) {
							want = append(want, s)
						}
					}
					if len(got) != len(want) || count != uint64(len(want)) {
						t.Fatalf("got %d rows and CountRows() = %d, want %d", len(got), count, len(want))
					}
					for i, row := range got {
						s := want[i]
						if row.V1 != s.project || row.V2 != s.id || row.V3.Ticks() != s.ts.Ticks() || row.V4 != s.latency {
							t.Errorf("row %d = %+v, want project %s span %d at %s with latency %d",
								i, row, s.project, s.id, s.ts, s.latency)
						}
					}
				})
			}
		})
	})
}
