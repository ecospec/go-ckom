//go:build e2e

package e2e_test

import (
	"cmp"
	"context"
	"maps"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

func TestIndustryClickstream(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		defer cancel()
		writer := client.WithSettings(ckom.Settings{"async_insert": 0})

		b := ckom.NewTableBuilder(uniqueTempName("click_events"), ckom.NewMergeTree())
		tenant := addColumn(b, "tenant", ckom.String())
		user := addColumn(b, "user_id", ckom.UInt64())
		session := addColumn(b, "session_id", ckom.UInt64())
		seq := addColumn(b, "seq", ckom.UInt64())
		ts := ckom.AddColumn(b, ckom.Column("ts", ckom.DateTime64(6, "UTC")).Codec(ckom.CodecDoubleDelta(), ckom.CodecZSTD(1)))
		kind := addColumn(b, "kind", ckom.LowCardinality(ckom.String()))
		tags := ckom.AddColumn(b, ckom.Column("tags", ckom.Array(ckom.String())).Codec(ckom.CodecZSTD(1)))
		hash := ckom.TypedFuncExpr[uint64]("cityHash64", ckom.UInt64().TypeInfo(), user)
		sampleKey := ckom.AddColumn(b, ckom.Column("sample_key", ckom.UInt64()).Materialized(hash))
		table := b.Build(ckom.TableOptions{
			PartitionBy: []ckom.AnyExpr{fn.ToYYYYMM(ts)},
			OrderBy:     []ckom.AnyExpr{tenant, sampleKey, ts, seq},
			SampleBy:    sampleKey,
			TTL:         []ckom.AnyExpr{cksql.Expr(cksql.Raw("toDateTime(ts) + INTERVAL 90 DAY"), ckom.DateTime())},
			Indices:     []ckom.IndexDef{ckom.Index("kind_bf", kind, "bloom_filter", 2, ckom.Literal(ckom.Float64(), 0.01))},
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
			t.Fatalf("create clickstream table: %v", err)
		}

		var now uint32
		if err := scanOne(ctx, client, cksql.Raw("SELECT toUnixTimestamp(now('UTC'))"), &now); err != nil {
			t.Fatal(err)
		}
		day0 := time.Unix(int64(now), 0).UTC().Truncate(24*time.Hour).AddDate(0, 0, -2)
		day1 := day0.AddDate(0, 0, 1)
		start := day0.Add(12 * time.Hour)
		asDate := func(day time.Time) cktype.Date {
			t.Helper()
			date, err := cktype.DateFromTime(day)
			if err != nil {
				t.Fatal(err)
			}
			return date
		}

		type sessionKey struct{ user, session uint64 }
		type click struct {
			tenant string
			key    sessionKey
			after  time.Duration
			kind   string
			tags   []string
		}
		fixture := []click{
			{"a", sessionKey{1, 1}, 0, "view", []string{"summer", "promo", "promo"}},
			{"a", sessionKey{1, 1}, 20 * time.Second, "cart", []string{"promo", "summer"}},
			{"a", sessionKey{1, 1}, time.Minute, "buy", []string{"purchase"}},
			{"a", sessionKey{1, 2}, 0, "view", []string{"summer"}},
			{"a", sessionKey{1, 3}, 10 * time.Second, "cart", []string{"promo"}},
			{"a", sessionKey{1, 3}, 20 * time.Second, "buy", []string{"promo"}},
			{"a", sessionKey{1, 4}, 0, "view", []string{"summer"}},
			{"a", sessionKey{1, 4}, 61 * time.Second, "cart", []string{"summer"}},
			{"a", sessionKey{1, 5}, 24 * time.Hour, "view", []string{"return"}},
			{"a", sessionKey{2, 1}, 0, "view", []string{"video", "landing"}},
			{"a", sessionKey{2, 1}, 30 * time.Second, "buy", []string{"landing"}},
			{"a", sessionKey{3, 1}, 24 * time.Hour, "view", []string{"article"}},
			{"b", sessionKey{1, 1}, 0, "view", []string{"aaa"}},
			{"b", sessionKey{2, 1}, 10 * time.Second, "cart", []string{"aaa"}},
			{"b", sessionKey{2, 1}, 24 * time.Hour, "view", []string{"aaa"}},
			{"b", sessionKey{4, 1}, 0, "view", []string{"aaa"}},
		}
		batch, err := ckom.Batch(ctx, writer, table)
		if err != nil {
			t.Fatal(err)
		}
		defer batch.Abort(ctx)
		for i, event := range fixture {
			stamp, err := cktype.NewDateTime64(start.Add(event.after), 6)
			if err != nil {
				t.Fatal(err)
			}
			if err := batch.AppendRow(event.tenant, event.key.user, event.key.session, uint64(i), stamp, event.kind, event.tags); err != nil {
				t.Fatalf("append click %d: %v", i, err)
			}
		}
		const population = 4096
		const firstSampleUser = 10_000
		stamp, err := cktype.NewDateTime64(start, 6)
		if err != nil {
			t.Fatal(err)
		}
		for i := range population {
			id := uint64(firstSampleUser + i)
			if err := batch.AppendRow("sample", id, id, uint64(i), stamp, "view", []string{"sample"}); err != nil {
				t.Fatalf("append sample user %d: %v", id, err)
			}
		}
		if err := batch.Send(ctx); err != nil {
			t.Fatalf("send clicks without sample_key: %v", err)
		}
		var total, badKeys uint64
		err = scanOne(ctx, client, cksql.Build("SELECT count(), countIf(sample_key != cityHash64(user_id)) FROM ", table), &total, &badKeys)
		if err != nil || total != uint64(len(fixture)+population) || badKeys != 0 {
			t.Fatalf("materialized key readback: rows=%d mismatches=%d err=%v", total, badKeys, err)
		}

		for _, tenantID := range []string{"a", "b"} {
			type tagPick struct {
				tag string
				seq uint64
			}
			firstTags := map[uint64]tagPick{}
			days := map[uint64][2]bool{}
			sessions := map[sessionKey][]click{}
			for i, event := range fixture {
				if event.tenant != tenantID {
					continue
				}
				id := event.key.user
				sessions[event.key] = append(sessions[event.key], event)
				seen := days[id]
				day := int(start.Add(event.after).Sub(day0) / (24 * time.Hour))
				seen[day] = true
				days[id] = seen
				for _, tag := range event.tags {
					first, ok := firstTags[id]
					if !ok || tag < first.tag || (tag == first.tag && uint64(i) < first.seq) {
						firstTags[id] = tagPick{tag, uint64(i)}
					}
				}
			}

			wantLevels := map[sessionKey]uint8{}
			for key, events := range sessions {
				slices.SortStableFunc(events, func(a, b click) int { return cmp.Compare(a.after, b.after) })
				// Each stage remembers the latest start time of a chain that reached it.
				var level uint8
				started := [3]time.Duration{-1, -1, -1}
				for _, event := range events {
					stage := slices.Index([]string{"view", "cart", "buy"}, event.kind)
					if stage == 0 {
						started[0] = event.after
					} else {
						previous := started[stage-1]
						if previous < 0 || event.after-previous > time.Minute {
							continue
						}
						started[stage] = previous
					}
					level = max(level, uint8(stage+1))
				}
				wantLevels[key] = level
			}

			scoped := ckom.From(table).Where(ckom.Eq(tenant, tenantID))
			funnel := fn.WindowFunnel(60, fn.ToUnixTimestamp(ts), ckom.Eq(kind, "view"), ckom.Eq(kind, "cart"), ckom.Eq(kind, "buy"))
			levels, err := scoped.GroupBy(user, session).OrderBy(ckom.Asc(user), ckom.Asc(session)).
				Select3(user, session, ckom.As(funnel, "level")).All(ctx, client)
			if err != nil || len(levels) != len(wantLevels) {
				t.Fatalf("tenant %s funnel: got %v, want %v, err=%v", tenantID, levels, wantLevels, err)
			}
			for _, row := range levels {
				key := sessionKey{row.V1, row.V2}
				if want, ok := wantLevels[key]; !ok || row.V3 != want {
					t.Fatalf("tenant %s user/session %+v: funnel=%d want=%d (present=%t)", tenantID, key, row.V3, want, ok)
				}
				delete(wantLevels, key)
			}

			date := fn.ToDate(ts)
			retention := fn.Retention(ckom.Eq(date, asDate(day0)), ckom.Eq(date, asDate(day1)))
			retained, err := scoped.GroupBy(user).OrderBy(ckom.Asc(user)).
				Select2(user, ckom.As(retention, "retained")).All(ctx, client)
			ids := slices.Sorted(maps.Keys(days))
			if err != nil || len(retained) != len(ids) {
				t.Fatalf("tenant %s retention: got %v, want users %v, err=%v", tenantID, retained, ids, err)
			}
			for i, id := range ids {
				seen := days[id]
				want := []uint8{0, 0}
				if seen[0] {
					want[0] = 1
					if seen[1] {
						want[1] = 1
					}
				}
				if row := retained[i]; row.V1 != id || !slices.Equal(row.V2, want) {
					t.Fatalf("tenant %s user %d: retention got %+v, want %v", tenantID, id, row, want)
				}
			}

			distinct, err := ckom.Sample(scoped, 1).
				Select2(ckom.As(fn.UniqExact(user), "exact"), ckom.As(fn.UniqCombined64(user), "estimated")).One(ctx, client)
			if want := uint64(len(ids)); err != nil || distinct.V1 != want || distinct.V2 != want {
				t.Fatalf("tenant %s SAMPLE 1: exact=%d estimated=%d want=%d err=%v", tenantID, distinct.V1, distinct.V2, want, err)
			}

			arrayJoin, tag := ckom.ArrayJoinElem(tags, "tag")
			first, err := scoped.ArrayJoin(arrayJoin).OrderBy(ckom.Asc(user), ckom.Asc(tag), ckom.Asc(seq)).
				LimitBy(1, user).Select3(user, tag, seq).All(ctx, client)
			if err != nil || len(first) != len(ids) {
				t.Fatalf("tenant %s first tags: got %v, want %v, err=%v", tenantID, first, firstTags, err)
			}
			for i, id := range ids {
				row, want := first[i], firstTags[id]
				if row.V1 != id || row.V2 != want.tag || row.V3 != want.seq {
					t.Fatalf("tenant %s user %d: first tag got %+v, want %+v", tenantID, id, row, want)
				}
			}
		}

		sample := ckom.Sample(ckom.From(table).Where(ckom.Eq(tenant, "sample")), 0.5).
			OrderBy(ckom.Asc(user)).Select1(user)
		members, err := sample.All(ctx, client)
		if err != nil {
			t.Fatalf("fractional sample: %v", err)
		}
		repeated, err := sample.All(ctx, client)
		if err != nil || !slices.Equal(members, repeated) {
			t.Fatalf("fractional sample membership changed: first=%d, second=%d, err=%v", len(members), len(repeated), err)
		}
		for i, id := range members {
			if id < firstSampleUser || id >= firstSampleUser+population || (i > 0 && id <= members[i-1]) {
				t.Fatalf("fractional sample has an out-of-fixture, duplicate or unsorted user: %d at row %d", id, i)
			}
		}
		want := float64(population) / 2
		// For uniform UInt64 hashes, six binomial standard deviations allow ordinary sampling variance.
		if delta := math.Abs(float64(len(members)) - want); delta > 6*math.Sqrt(float64(population)/4) {
			t.Fatalf("SAMPLE 0.5 returned %d of %d users, want within six standard deviations of %.0f", len(members), population, want)
		}
	})
}
