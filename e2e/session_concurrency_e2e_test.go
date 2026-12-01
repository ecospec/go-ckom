//go:build e2e

package e2e_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/fn"
)

func TestSessionConcurrencySerializesOnlySameSession(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		for _, tc := range []struct {
			name      string
			peak      uint64
			defaultID bool
		}{
			{"same", 1, false},
			{"independent", 2, false},
			{"client-default", 1, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sharedID := ckom.CreateSessionID()
				runner := client
				if tc.defaultID {
					open := newHTTPClient
					if protocol == ckom.ProtocolNative {
						open = newNativeClient
					}
					runner = open(t, ckom.WithSessionID(sharedID))
				}

				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				var workers sync.WaitGroup
				defer workers.Wait()
				defer cancel()
				ready, start := make(chan struct{}, 2), make(chan struct{})
				results := make(chan error, 2)
				firstQuery, secondQuery := ckom.CreateSessionID(), ckom.CreateSessionID()
				for i, queryID := range []string{firstQuery, secondQuery} {
					opts := []ckom.ExecOption{ckom.WithQueryID(queryID)}
					if !tc.defaultID {
						id := sharedID
						if tc.peak == 2 && i == 1 {
							id = ckom.CreateSessionID()
						}
						opts = append(opts, ckom.WithExecSessionID(id))
					}
					workers.Go(func() {
						ready <- struct{}{}
						<-start
						rows, err := runner.QueryRaw(ctx, "SELECT sleep(1.25), toUInt8(1)", opts...)
						if err != nil {
							results <- err
							return
						}
						defer rows.Close()
						if !rows.Next() {
							results <- fmt.Errorf("query %s returned no row (error: %v)", queryID, rows.Err())
							return
						}
						var slept, one uint8
						if err := rows.ScanRow(&slept, &one); err != nil || slept != 0 || one != 1 || rows.Next() {
							results <- fmt.Errorf("query %s returned (%d, %d), want one row (0, 1) (error: %v)", queryID, slept, one, err)
							return
						}
						results <- rows.Err()
					})
				}
				<-ready
				<-ready
				close(start)

				probe := cksql.Format("SELECT count() FROM system.processes WHERE query_id IN (?, ?)", firstQuery, secondQuery)
				ticker := time.NewTicker(25 * time.Millisecond)
				defer ticker.Stop()
				var peak uint64
				for completed := 0; completed < 2; {
					select {
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					case err := <-results:
						completed++
						if err != nil {
							t.Error(err)
						}
					case <-ticker.C:
						var active uint64
						if err := scanOne(ctx, client, probe, &active); err != nil {
							t.Fatal(err)
						}
						peak = max(peak, active)
					}
				}
				if peak != tc.peak {
					t.Errorf("peak concurrently active queries = %d, want %d", peak, tc.peak)
				}
			})
		}
	})
}

func TestSessionConcurrencyStreamReleasesSlot(t *testing.T) {
	forEachTransport(t, func(t *testing.T, _ ckom.Protocol, client *ckom.Client) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		session := ckom.WithExecSessionID(ckom.CreateSessionID())
		format := ckom.WithExecFormat("Native")

		// An explicit ID also exercises the Native session queue while allowing a retired socket to be replaced.
		rows, err := client.QueryRaw(ctx, "SELECT number FROM numbers(4096)", session, format)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var first uint64
		if !rows.Next() {
			t.Fatalf("stream returned no first row (error: %v)", rows.Err())
		}
		if err := rows.ScanRow(&first); err != nil || first != 0 {
			t.Fatalf("first number = %d, want 0 (error: %v)", first, err)
		}
		waiterCtx, cancelWaiter := context.WithTimeout(ctx, 250*time.Millisecond)
		err = client.Exec(waiterCtx, "SELECT 1", session)
		cancelWaiter()
		if e, ok := ckom.AsClickHouseError(err); !ok || e.ExecutionState != ckom.ExecutionStateNotSent ||
			!errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("query during open stream returned %v, want pre-send queue timeout", err)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		if err := client.Exec(ctx, "SELECT 1", session); err != nil {
			t.Fatalf("same-session query after close: %v", err)
		}

		query := ckom.FromTableFn(fn.Numbers(4096)).Select1(cksql.Expr(cksql.Raw("number"), ckom.UInt64()))
		var got []uint64
		for value, err := range query.Stream(ctx, client, session, format) {
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, value)
			if len(got) == 3 {
				break
			}
		}
		if want := []uint64{0, 1, 2}; !slices.Equal(got, want) {
			t.Errorf("stream prefix = %v, want %v", got, want)
		}
		if err := client.Exec(ctx, "SELECT 1", session); err != nil {
			t.Fatalf("same-session query after early break: %v", err)
		}
	})
}

func TestSessionConcurrencySparseStreamCancellation(t *testing.T) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, client *ckom.Client) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		streamCtx, cancelStream := context.WithCancel(ctx)
		defer cancelStream()
		id := ckom.CreateSessionID()
		session := ckom.WithExecSessionID(ckom.CreateSessionID())
		settings := ckom.Settings{"max_block_size": 1, "max_threads": 1, "max_execution_time": 15}
		if protocol == ckom.ProtocolHTTP {
			settings["http_response_buffer_size"] = 4096
			settings["cancel_http_readonly_queries_on_client_close"] = 1
		}
		const sql = `SELECT number, repeat('x', 65536) AS pad FROM numbers(120)
			WHERE (number % 40 = 0) + sleepEachRow(0.1) = 1`
		rows, err := client.QueryRaw(streamCtx, sql, session, ckom.WithQueryID(id),
			ckom.WithExecFormat("Native"), ckom.WithExecSettings(settings))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		if !rows.Next() {
			t.Fatalf("sparse stream returned no first row (error: %v)", rows.Err())
		}
		var first uint64
		var pad string
		if err := rows.ScanRow(&first, &pad); err != nil || first != 0 || len(pad) != 65536 {
			t.Fatalf("first row was (%d, %d bytes), want (0, 65536 bytes) (error: %v)", first, len(pad), err)
		}

		probe := cksql.Format("SELECT count() FROM system.processes WHERE query_id = ?", id)
		var running uint64
		if err := scanOne(ctx, client, probe, &running); err != nil || running != 1 {
			t.Fatalf("sparse query active after its first row = %d, want 1 (error: %v)", running, err)
		}
		cancelStream()
		if rows.Next() || !errors.Is(rows.Err(), context.Canceled) {
			t.Errorf("stream cancellation ended with %v, want context.Canceled", rows.Err())
		}
		if err := client.Exec(ctx, "SELECT 1", session); err != nil {
			t.Fatalf("same-session query after cancellation: %v", err)
		}
		waitCtx, stopWait := context.WithTimeout(ctx, 3*time.Second)
		defer stopWait()
		tick := time.NewTicker(25 * time.Millisecond)
		defer tick.Stop()
		for {
			if err := scanOne(waitCtx, client, probe, &running); err != nil {
				t.Fatalf("check canceled sparse query state: %v", err)
			}
			if running == 0 {
				break
			}
			select {
			case <-waitCtx.Done():
				t.Fatalf("sparse query still active after cancellation = %d, want 0", running)
			case <-tick.C:
			}
		}
	})
}
