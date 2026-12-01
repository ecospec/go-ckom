//go:build e2e

package e2e_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
)

func TestSessionSecurityNestedIsolation(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		defer assertProtectedCanary(t, client)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		outerID := ckom.CreateSessionID()
		outerTable := uniqueTempName("ssec_outer")
		childTable := uniqueTempName("ssec_child")
		ids := make(map[string]bool)
		checkIdentity := func(session *ckom.Session) {
			t.Helper()
			id := session.ID()
			if id == "" || ids[id] {
				t.Errorf("expected a fresh session identity, got %q", id)
			}
			ids[id] = true
		}
		readScalar := func(ctx context.Context, runner ckom.Runner, query ckom.Fragment, dst any, opts ...ckom.ExecOption) {
			t.Helper()
			rows, err := runner.RawQueryFragment(ctx, query, opts...)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			if !rows.Next() {
				t.Fatalf("expected a scalar row (error: %v)", rows.Err())
			}
			if err := rows.ScanRow(dst); err != nil {
				t.Fatal(err)
			}
			if rows.Next() || rows.Err() != nil {
				t.Fatalf("expected exactly one scalar row (error: %v)", rows.Err())
			}
		}
		checkSetting := func(ctx context.Context, session *ckom.Session, want uint64) {
			t.Helper()
			var got uint64
			readScalar(ctx, session, cksql.Raw("SELECT toUInt64(getSetting('max_threads'))"), &got)
			if got != want {
				t.Errorf("session %q max_threads = %d, want %d", session.ID(), got, want)
			}
		}
		checkExists := func(ctx context.Context, runner ckom.Runner, table string, want uint8, opts ...ckom.ExecOption) {
			t.Helper()
			var got uint8
			// An expected server error would retire the Native pin before the isolation checks finish.
			readScalar(ctx, runner, cksql.Format("EXISTS TEMPORARY TABLE ?", cksql.Identifier(table)), &got, opts...)
			if got != want {
				t.Errorf("temporary table %s existence = %d, want %d", table, got, want)
			}
		}
		checkPresent := func(ctx context.Context, session *ckom.Session, name string, want int32) {
			t.Helper()
			builder := ckom.NewTableBuilder(name, ckom.NewMemory())
			id := addColumn(builder, "id", ckom.Int32())
			got, err := ckom.From(builder.Build()).Select1(id).One(ctx, session)
			if err != nil || got != want {
				t.Errorf("reading %s returned %d, want %d (error: %v)", name, got, want, err)
			}
		}
		create := func(ctx context.Context, session *ckom.Session, table string, value int32) error {
			if err := session.CreateTemporaryTableRaw(ctx, table, "CREATE TEMPORARY TABLE "+table+" (id Int32)"); err != nil {
				return err
			}
			return session.ExecFragment(ctx, cksql.Format("INSERT INTO ? SELECT ?", cksql.Identifier(table), value),
				ckom.WithExecSettings(ckom.Settings{"async_insert": 0}))
		}
		checkRejected := func(ctx context.Context, session *ckom.Session, diagnostic string, opts ...ckom.SessionOption) {
			t.Helper()
			_, err := ckom.RunInSession(ctx, session, func(context.Context, *ckom.Session) (struct{}, error) {
				t.Error("invalid nested session invoked its callback")
				return struct{}{}, nil
			}, opts...)
			e, ok := ckom.AsClickHouseError(err)
			if !ok || e.Kind != ckom.ErrorKindSession || e.ExecutionState != ckom.ExecutionStateNotSent ||
				!strings.Contains(e.Error(), diagnostic) {
				t.Errorf("nested session error = %v, want pre-send rejection containing %q", err, diagnostic)
			}
		}

		var closed *ckom.Session
		_, err := ckom.RunInSession(ctx, client, func(ctx context.Context, outer *ckom.Session) (struct{}, error) {
			closed = outer
			if outer.ID() != outerID {
				t.Errorf("outer session identity = %q, want %q", outer.ID(), outerID)
			}
			checkIdentity(outer)
			checkSetting(ctx, outer, 1)
			if err := create(ctx, outer, outerTable, 11); err != nil {
				return struct{}{}, err
			}
			checkExists(ctx, outer, outerTable, 1)
			checkRejected(ctx, outer, "ancestor session ID", ckom.WithSessionName(outer.ID()))
			checkRejected(ctx, outer, "invalid session check", ckom.WithSessionName(ckom.CreateSessionID()), ckom.WithSessionCheck(true))

			// Each Native scope owns its own pin, so queries keep the ancestor connections live.
			_, err := ckom.RunInSession(ctx, outer.WithSettings(ckom.Settings{"max_threads": 2}), func(ctx context.Context, child *ckom.Session) (struct{}, error) {
				checkIdentity(child)
				checkSetting(ctx, child, 2)
				checkExists(ctx, child, outerTable, 0)
				if err := create(ctx, child, childTable, 22); err != nil {
					return struct{}{}, err
				}
				checkPresent(ctx, child, childTable, 22)
				checkExists(ctx, outer, childTable, 0)
				return ckom.RunInSession(ctx, child, func(ctx context.Context, grandchild *ckom.Session) (struct{}, error) {
					checkIdentity(grandchild)
					checkSetting(ctx, grandchild, 2)
					checkExists(ctx, grandchild, outerTable, 0)
					checkExists(ctx, grandchild, childTable, 0)
					checkRejected(ctx, grandchild, "ancestor session ID", ckom.WithSessionName(outer.ID()))
					checkRejected(ctx, grandchild, "ancestor session ID", ckom.WithSessionName(child.ID()))
					return struct{}{}, nil
				})
			})
			if err != nil {
				return struct{}{}, err
			}

			_, err = ckom.RunInSession(ctx, outer, func(ctx context.Context, sibling *ckom.Session) (struct{}, error) {
				checkIdentity(sibling)
				checkSetting(ctx, sibling, 1)
				checkExists(ctx, sibling, outerTable, 0)
				checkExists(ctx, sibling, childTable, 0)
				invalid := "tmp; SELECT 2"
				ddl := "CREATE TEMPORARY TABLE " + uniqueTempName("ssec_unused") + " (id Int32)"
				for _, err := range []error{sibling.RegisterTempTable(invalid), sibling.CreateTemporaryTableRaw(ctx, invalid, ddl)} {
					e, ok := ckom.AsClickHouseError(err)
					if !ok || e.Kind != ckom.ErrorKindSession || e.ExecutionState != ckom.ExecutionStateNotSent ||
						!strings.Contains(e.Error(), "invalid temporary table name") {
						t.Errorf("malformed temporary table name returned %v, want pre-send name validation", err)
					}
				}
				return struct{}{}, nil
			})
			checkPresent(ctx, outer, outerTable, 11)
			checkSetting(ctx, outer, 1)
			return struct{}{}, err
		}, ckom.WithSessionName(outerID), ckom.WithSessionSettings(ckom.Settings{"max_threads": 1}),
			ckom.WithSessionCleanupTimeout(5*time.Second))
		if err != nil {
			t.Fatal(err)
		}

		if err := closed.Exec(ctx, "SELECT 1"); err == nil {
			t.Error("closed session accepted a query")
		} else if e, ok := ckom.AsClickHouseError(err); !ok || e.Kind != ckom.ErrorKindSession || e.ExecutionState != ckom.ExecutionStateNotSent {
			t.Errorf("closed session query returned %v, want pre-send session error", err)
		}
		if protocol == ckom.ProtocolHTTP {
			checkExists(ctx, client, outerTable, 0, ckom.WithExecSessionID(outerID), ckom.WithExecSessionCheck(true))
		} else {
			checkExists(ctx, client, outerTable, 0)
		}
	})
}
