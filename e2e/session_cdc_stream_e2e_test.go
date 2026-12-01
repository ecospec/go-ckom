//go:build e2e

package e2e_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func TestSessionCDCStreamBuilderAndRaw(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		format := ckom.WithExecFormat("Native")
		users := ckom.From(usersTable.Table).OrderBy(ckom.Asc(usersTable.ID)).Select2(usersTable.ID, usersTable.Name)
		var built []ckom.Row2[int32, string]
		for row, err := range users.Stream(ctx, client, format) {
			if err != nil {
				t.Fatal(err)
			}
			built = append(built, row)
		}
		wantFirst := []ckom.Row2[int32, string]{
			{V1: 1, V2: "alice"}, {V1: 2, V2: "bob"}, {V1: 3, V2: "charlie"},
			{V1: 4, V2: "user_4"}, {V1: 5, V2: "user_5"},
		}
		if len(built) != datasetCounts.Users {
			t.Fatalf("builder streamed %d rows, want %d", len(built), datasetCounts.Users)
		}
		if !slices.Equal(built[:len(wantFirst)], wantFirst) {
			t.Errorf("first builder rows = %v, want %v", built[:len(wantFirst)], wantFirst)
		}
		if want := (ckom.Row2[int32, string]{V1: int32(datasetCounts.Users), V2: fmt.Sprintf("user_%d", datasetCounts.Users)}); built[len(built)-1] != want {
			t.Errorf("last builder row = %v, want %v", built[len(built)-1], want)
		}

		rows, err := client.RawQueryFragment(ctx, cksql.Format("SELECT ?, ? FROM ? ORDER BY ?",
			usersTable.ID, usersTable.Name, usersTable.Table, usersTable.ID), format)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		i := 0
		for rows.Next() {
			if i >= len(built) {
				t.Fatalf("raw stream returned more than %d rows", len(built))
			}
			var got ckom.Row2[int32, string]
			if err := rows.ScanRow(&got.V1, &got.V2); err != nil || got != built[i] {
				t.Fatalf("raw row %d = %v, want %v (error: %v)", i, got, built[i], err)
			}
			i++
		}
		if err := rows.Err(); err != nil || i != len(built) {
			t.Fatalf("raw stream returned %d rows, want %d (error: %v)", i, len(built), err)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		if err := client.Exec(ctx, "SELECT 1"); err != nil {
			t.Fatalf("query after stream exhaustion: %v", err)
		}
	})
}

func TestSessionCDCStreamDeliversFirstRowBeforeCompletion(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		defer cancel()
		queryID := ckom.CreateSessionID()
		settings := ckom.Settings{"max_block_size": 1, "max_threads": 1}
		if protocol == ckom.ProtocolHTTP {
			settings["http_response_buffer_size"] = 4096
		}
		sql := "SELECT number, repeat('x', 65536) AS pad FROM numbers(4) WHERE sleepEachRow(1) = 0"
		rows, err := client.QueryRaw(ctx, sql, ckom.WithQueryID(queryID), ckom.WithExecFormat("Native"), ckom.WithExecSettings(settings))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var seen []uint64
		for rows.Next() {
			var number uint64
			var pad string
			if err := rows.ScanRow(&number, &pad); err != nil || len(pad) != 65536 {
				t.Fatalf("sparse row %d has %d padding bytes, want 65536 (error: %v)", number, len(pad), err)
			}
			if len(seen) == 0 {
				var active uint64
				probe := cksql.Format("SELECT count() FROM system.processes WHERE query_id = ?", queryID)
				if err := scanOne(ctx, client, probe, &active); err != nil || active != 1 {
					t.Errorf("query active while reading first row = %d, want 1 (error: %v)", active, err)
				}
			}
			seen = append(seen, number)
		}
		if want := []uint64{0, 1, 2, 3}; rows.Err() != nil || !slices.Equal(seen, want) {
			t.Fatalf("sparse sequence = %v, want %v (error: %v)", seen, want, rows.Err())
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestSessionCDCStreamOuterJoinNullOptOut(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		query, scope := ckom.From(usersTable.Table).
			LeftJoinScoped(petsTable.Table, ckom.EqExpr(usersTable.ID, petsTable.OwnerID))
		petID := ckom.JoinedNullable(scope, petsTable.ID)
		matched, err := query.Where(ckom.Eq(usersTable.ID, 1)).OrderBy(ckom.Asc(petsTable.ID)).
			Limit(1).Select2(usersTable.Name, petID).One(ctx, client)
		if err != nil || matched.V1 != "alice" || matched.V2 != cktype.Some(int32(101)) {
			t.Fatalf("matched row = %v, want alice/pet 101 (error: %v)", matched, err)
		}
		missing, err := query.Where(ckom.Eq(usersTable.ID, 4001)).Select2(usersTable.Name, petID).One(ctx, client)
		if err != nil || missing.V1 != "user_4001" || !missing.V2.IsNull() {
			t.Fatalf("unmatched row = %v, want user_4001/NULL (error: %v)", missing, err)
		}

		// Builder outer joins force join_use_nulls=1. Raw SQL can request ClickHouse defaults.
		raw := cksql.Format(`SELECT p.id, p.owner_id, p.pet_name, toUnixTimestamp(p.created_at)
			FROM ? AS u LEFT JOIN ? AS p ON u.id = p.owner_id WHERE u.id = ?
			SETTINGS join_use_nulls = 0`, usersTable.Table, petsTable.Table, int32(4001))
		var id, ownerID int32
		var name string
		var unix uint32
		if err := scanOne(ctx, client, raw, &id, &ownerID, &name, &unix); err != nil ||
			id != 0 || ownerID != 0 || name != "" || unix != 0 {
			t.Fatalf("opt-out row = (%d, %d, %q, %d), want zero defaults (error: %v)", id, ownerID, name, unix, err)
		}
	})
}

func TestSessionCDCStreamFinalAndTombstones(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx := t.Context()
		query := ckom.From(rewardEventsTable.Table)
		physical, err := query.CountRows().One(ctx, client)
		if err != nil {
			t.Fatal(err)
		}
		final := ckom.Final(query)
		all, err := final.CountRows().One(ctx, client)
		if err != nil {
			t.Fatal(err)
		}
		live := final.Where(ckom.Eq(rewardEventsTable.IsDeleted, 0))
		survivors, err := live.CountRows().One(ctx, client)
		if want := uint64(datasetCounts.RewardEventsLogicalRows); err != nil || survivors != want || all != want+1000 || physical < all {
			t.Fatalf("physical/FINAL/live counts = %d/%d/%d, want physical >= FINAL = %d and live = %d (error: %v)",
				physical, all, survivors, want+1000, want, err)
		}
		deletedID := ckom.Eq(rewardEventsTable.ID, 3001)
		tombstone, err := final.Where(deletedID).Select1(rewardEventsTable.IsDeleted).One(ctx, client)
		if err != nil || tombstone != 1 {
			t.Fatalf("FINAL tombstone flag for ID 3001 = %d, want 1 (error: %v)", tombstone, err)
		}
		remaining, err := final.Where(ckom.And(deletedID, ckom.Eq(rewardEventsTable.IsDeleted, 0))).CountRows().One(ctx, client)
		if err != nil || remaining != 0 {
			t.Fatalf("deleted ID 3001 survived the tombstone filter %d times (error: %v)", remaining, err)
		}
	})
}

type scdc_cleanupObserver struct {
	dropped map[string]ckom.ErrorKind
}

func (p *scdc_cleanupObserver) Start(_ context.Context, start ckom.QueryStart) ckom.QueryScope {
	if start.Operation != "DROP" {
		return ckom.QueryScope{}
	}
	return ckom.QueryScope{Finish: func(end ckom.QueryEnd) { p.dropped[start.Table] = end.ErrorKind }}
}

func TestSessionCDCStreamRegisteredAndStructuredTempTables(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		manual := uniqueTempName("scdc_manual")
		builder := ckom.NewTableBuilder(uniqueTempName("scdc_structured"), ckom.NewMemory())
		userID := addColumn(builder, "user_id", ckom.Int32())
		structured := builder.Build(ckom.TableOptions{Temporary: true})
		sessionID := ckom.CreateSessionID()
		insertSettings := ckom.WithExecSettings(ckom.Settings{"async_insert": 0})
		observer := &scdc_cleanupObserver{dropped: make(map[string]ckom.ErrorKind)}
		open := newHTTPClient
		if protocol == ckom.ProtocolNative {
			open = newNativeClient
		}
		observed := open(t, ckom.WithPlugins(observer))

		got, err := ckom.RunInSession(ctx, observed, func(ctx context.Context, session *ckom.Session) ([]int32, error) {
			ddl := cksql.Format("CREATE TEMPORARY TABLE ? (user_id Int32)", cksql.Identifier(manual))
			if err := session.ExecFragment(ctx, ddl); err != nil {
				return nil, err
			}
			if err := session.RegisterTempTable(manual); err != nil {
				return nil, err
			}
			if err := session.ExecFragment(ctx, cksql.Format("INSERT INTO ? VALUES (1), (2)", cksql.Identifier(manual)), insertSettings); err != nil {
				return nil, err
			}
			if err := session.CreateTemporaryTable(ctx, structured); err != nil {
				return nil, err
			}
			if err := ckom.Insert(structured).Values(ckom.Value(userID, 3)).Exec(ctx, session, insertSettings); err != nil {
				return nil, err
			}
			filter := cksql.Bool(cksql.Format("? IN (SELECT user_id FROM ? UNION ALL SELECT user_id FROM ?)",
				usersTable.ID, cksql.Identifier(manual), structured))
			return ckom.From(usersTable.Table).Where(filter).OrderBy(ckom.Asc(usersTable.ID)).Select1(usersTable.ID).All(ctx, session)
		}, ckom.WithSessionName(sessionID), ckom.WithSessionCleanupTimeout(5*time.Second))
		if want := []int32{1, 2, 3}; err != nil || !slices.Equal(got, want) {
			t.Fatalf("session users = %v, want %v (error: %v)", got, want, err)
		}

		var opts []ckom.ExecOption
		if protocol == ckom.ProtocolHTTP {
			opts = append(opts, ckom.WithExecSessionID(sessionID), ckom.WithExecSessionCheck(true))
		}
		for _, table := range []string{manual, structured.Name()} {
			if kind, ok := observer.dropped[table]; !ok || kind != "" {
				t.Errorf("cleanup DROP for %s completed = %t, error kind = %q", table, ok, kind)
			}
			err := client.ExecFragment(ctx, cksql.Format("SELECT count() FROM ?", cksql.Identifier(table)), opts...)
			e, ok := ckom.AsClickHouseError(err)
			if !ok || e.ClickHouseCode != 60 || e.ExecutionState != ckom.ExecutionStateRejected {
				t.Errorf("query after cleanup for %s returned %v, want UNKNOWN_TABLE", table, err)
			}
		}
	})
}
