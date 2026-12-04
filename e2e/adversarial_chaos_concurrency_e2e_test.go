//go:build e2e

package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
)

func chaosDatabase(t *testing.T) string {
	t.Helper()
	requireE2E(t)
	admin := openClient(t, baseConfig(ckom.ProtocolNative, "default"))
	db := uniqueTempName("ckom_chaos")
	quoted := cksql.Identifier(db)
	if err := admin.CommandFragment(t.Context(), cksql.Build("CREATE DATABASE ", quoted)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := admin.CommandFragment(ctx, cksql.Build("DROP DATABASE IF EXISTS ", quoted)); err != nil {
			t.Error(err)
		}
	})
	return db
}

func chaosHTTPProxy(t *testing.T, modify func(*http.Response) error) (string, *atomic.Int64) {
	t.Helper()
	target, err := url.Parse(os.Getenv("CKOM_E2E_HTTP_URL"))
	if err != nil {
		t.Fatal(err)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport, proxy.ModifyResponse, proxy.FlushInterval = transport, modify, -1
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		if errors.Is(err, http.ErrAbortHandler) {
			panic(http.ErrAbortHandler)
		}
		t.Errorf("forwarding request failed: %v", err)
		w.WriteHeader(http.StatusBadGateway)
	}
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		server.Close()
		transport.CloseIdleConnections()
	})
	return server.URL, &calls
}

type chaosInterruptedBody struct {
	io.Reader
	io.Closer
}

func TestAdversarialChaos_MidStreamKillSelectVsInsert(t *testing.T) {
	db := chaosDatabase(t)
	t.Run("select_presend_failover", func(t *testing.T) {
		dead, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		deadAddr := dead.Addr().String()
		_ = dead.Close()

		second, replica := chaosHTTPProxy(t, nil)
		cfg := baseConfig(ckom.ProtocolHTTP, db)
		cfg.Host, cfg.Endpoints = "", []string{"http://" + deadAddr, second}
		c := openClient(t, cfg)
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		rows, err := c.QueryRaw(ctx, "SELECT number AS n FROM numbers(8) ORDER BY n", ckom.WithExecFormat("JSONEachRow"))
		if err != nil {
			t.Fatalf("pre-send SELECT failover failed: %v", err)
		}
		defer rows.Close()
		var got []uint64
		for rows.Next() {
			var n uint64
			if err := rows.ScanRow(&n); err != nil {
				t.Fatal(err)
			}
			got = append(got, n)
		}
		if err := rows.Err(); err != nil || !slices.Equal(got, []uint64{0, 1, 2, 3, 4, 5, 6, 7}) || replica.Load() != 1 {
			t.Errorf("pre-send SELECT failover rows=%v replica=%d err=%v", got, replica.Load(), err)
		}
	})
	t.Run("select_midstream_kill_and_caller_retry", func(t *testing.T) {
		var cut atomic.Bool
		first, attempts := chaosHTTPProxy(t, func(res *http.Response) error {
			if res.StatusCode != http.StatusOK {
				return fmt.Errorf("fixture expected upstream SELECT success, got %s", res.Status)
			}
			input := bufio.NewReader(res.Body)
			line, err := input.ReadString('\n')
			if err != nil {
				return err
			}
			next, err := input.ReadByte()
			if err != nil {
				return err
			}
			// Deliver one complete row and part of the next, then lose the connection.
			res.Body = chaosInterruptedBody{
				Reader: io.MultiReader(strings.NewReader(line+string(next)), chaosUnexpectedEOF{}),
				Closer: res.Body,
			}
			cut.Store(true)
			return nil
		})
		second, replica := chaosHTTPProxy(t, nil)
		cfg := baseConfig(ckom.ProtocolHTTP, db)
		cfg.Host, cfg.Endpoints = "", []string{first, second}
		c := openClient(t, cfg)
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		rows, err := c.QueryRaw(ctx, "SELECT number AS n FROM numbers(8) ORDER BY n", ckom.WithExecFormat("JSONEachRow"))
		var partial []uint64
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var n uint64
				if err = rows.ScanRow(&n); err != nil {
					break
				}
				partial = append(partial, n)
			}
			if err == nil {
				err = rows.Err()
			}
		}
		if !cut.Load() || attempts.Load() != 1 {
			t.Fatalf("SELECT fault was not applied exactly once: cut=%t primary requests=%d", cut.Load(), attempts.Load())
		}
		if e, ok := ckom.AsClickHouseError(err); !ok || e.ExecutionState != ckom.ExecutionStateUnknown {
			t.Errorf("mid-stream SELECT kill must surface ExecutionStateUnknown (partial=%v), got %v", partial, err)
		}
		if replica.Load() != 0 {
			t.Errorf("post-send SELECT must not auto-replay mid-stream, replica requests=%d", replica.Load())
		}

		// Caller-controlled retry on ExecutionStateUnknown against healthy replica succeeds cleanly.
		retryCfg := baseConfig(ckom.ProtocolHTTP, db)
		retryCfg.Host = second
		rc := openClient(t, retryCfg)
		rRows, err := rc.QueryRaw(ctx, "SELECT number AS n FROM numbers(8) ORDER BY n", ckom.WithExecFormat("JSONEachRow"))
		if err != nil {
			t.Fatalf("caller SELECT retry failed: %v", err)
		}
		defer rRows.Close()
		var got []uint64
		for rRows.Next() {
			var n uint64
			if err := rRows.ScanRow(&n); err != nil {
				t.Fatal(err)
			}
			got = append(got, n)
		}
		if err := rRows.Err(); err != nil || !slices.Equal(got, []uint64{0, 1, 2, 3, 4, 5, 6, 7}) {
			t.Errorf("caller SELECT retry rows=%v err=%v", got, err)
		}
	})
	t.Run("insert_no_replay_http", func(t *testing.T) {
		admin := openClient(t, baseConfig(ckom.ProtocolNative, db))
		if err := admin.Command(t.Context(), "CREATE TABLE chaos_writes (id UInt64) ENGINE=MergeTree ORDER BY id"); err != nil {
			t.Fatal(err)
		}
		var accepted atomic.Bool
		first, attempts := chaosHTTPProxy(t, func(res *http.Response) error {
			if res.StatusCode != http.StatusOK {
				return fmt.Errorf("fixture expected upstream INSERT success, got %s", res.Status)
			}
			if _, err := io.Copy(io.Discard, res.Body); err != nil {
				return err
			}
			accepted.Store(true)
			return http.ErrAbortHandler
		})
		// Abort before ReverseProxy sends the upstream status to the client.
		second, replica := chaosHTTPProxy(t, nil)
		cfg := baseConfig(ckom.ProtocolHTTP, db)
		cfg.Host, cfg.Endpoints = "", []string{first, second}
		c := openClient(t, cfg)
		err := ckom.InsertJSONEachRow(t.Context(), c, ckom.TableRef{Name: "chaos_writes"}, []map[string]any{{"id": 7}})
		if e, ok := ckom.AsClickHouseError(err); !ok || e.ExecutionState != ckom.ExecutionStateUnknown {
			t.Errorf("lost INSERT reply must report ExecutionStateUnknown, got %v", err)
		}
		if !accepted.Load() || attempts.Load() != 1 || replica.Load() != 0 {
			t.Errorf("upstream accepted=%t primary requests=%d replica requests=%d", accepted.Load(), attempts.Load(), replica.Load())
		}
		var count uint64
		if err := scanOne(t.Context(), admin, cksql.Raw("SELECT count() FROM chaos_writes WHERE id = 7"), &count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Errorf("want one stored occurrence and zero duplicates, got %d", count)
		}
	})
	t.Run("insert_no_replay_native", func(t *testing.T) {
		admin := openClient(t, baseConfig(ckom.ProtocolNative, db))
		table := ckom.NewTable("chaos_native_writes", ckom.MergeTree{}, ckom.TableOptions{
			Columns: []ckom.AnyColumn{ckom.Column("id", ckom.UInt64())},
		})
		if err := admin.Command(t.Context(), "CREATE TABLE chaos_native_writes (id UInt64) ENGINE=MergeTree ORDER BY id"); err != nil {
			t.Fatal(err)
		}
		upstream := baseConfig(ckom.ProtocolNative, db).Addrs[0]
		var armDrop, dropped atomic.Bool
		var primaryConns, replicaConns atomic.Int64

		startForwarder := func(onCount *atomic.Int64, dropOnReply bool) string {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			wg.Go(func() {
				for {
					down, err := l.(*net.TCPListener).AcceptTCP()
					if err != nil {
						return
					}
					onCount.Add(1)
					wg.Go(func() {
						defer down.Close()
						ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
						defer cancel()
						up, err := (&net.Dialer{}).DialContext(ctx, "tcp", upstream)
						if err != nil {
							t.Error(err)
							return
						}
						defer up.Close()
						stop := context.AfterFunc(ctx, func() { _ = up.Close(); _ = down.Close() })
						defer stop()
						var sendForwarded atomic.Bool
						var copies sync.WaitGroup
						copies.Go(func() {
							defer up.(*net.TCPConn).CloseWrite()
							if !dropOnReply {
								_, _ = io.Copy(up, down)
								return
							}
							// Send ends this uncompressed INSERT with an empty Native Data block.
							delimiter := []byte{2, 0, 1, 0, 2, 0xff, 0xff, 0xff, 0xff, 0, 0, 0}
							buf := make([]byte, 32<<10)
							kept := 0
							for {
								n, readErr := down.Read(buf[kept:])
								if n > 0 {
									chunk := buf[:kept+n]
									if armDrop.Load() && bytes.HasSuffix(chunk, delimiter) {
										sendForwarded.Store(true)
									}
									if _, err := up.Write(chunk[kept:]); err != nil {
										return
									}
									kept = copy(buf, chunk[max(0, len(chunk)-len(delimiter)+1):])
								}
								if readErr != nil {
									return
								}
							}
						})
						buf := make([]byte, 32<<10)
						replyDrained := false
						for {
							n, readErr := up.Read(buf)
							if n > 0 {
								if sendForwarded.Load() {
									// Drain the INSERT reply so ClickHouse can finish before the reset.
									replyDrained = true
									_ = up.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
								} else if _, writeErr := down.Write(buf[:n]); writeErr != nil {
									break
								}
							}
							if readErr != nil {
								if replyDrained {
									dropped.Store(true)
									_ = down.SetLinger(0)
									_ = down.Close()
									_ = up.Close()
								}
								break
							}
						}
						_ = down.Close()
						copies.Wait()
					})
				}
			})
			t.Cleanup(func() { _ = l.Close(); wg.Wait() })
			return l.Addr().String()
		}

		primaryAddr := startForwarder(&primaryConns, true)
		replicaAddr := startForwarder(&replicaConns, false)
		cfg := baseConfig(ckom.ProtocolNative, db)
		cfg.Addrs = []string{primaryAddr, replicaAddr}
		c := openClient(t, cfg)
		b, err := ckom.Batch(t.Context(), c, table)
		if err != nil {
			t.Fatal(err)
		}
		if err := b.AppendRow(uint64(42)); err != nil {
			t.Fatal(err)
		}
		if err := b.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
		// Arm the proxy to drop the reply after the Send delimiter reaches ClickHouse.
		armDrop.Store(true)
		err = b.Send(t.Context())
		if e, ok := ckom.AsClickHouseError(err); !ok || e.ExecutionState != ckom.ExecutionStateUnknown {
			t.Errorf("lost Native INSERT reply must report ExecutionStateUnknown, got %v", err)
		}
		if !dropped.Load() || primaryConns.Load() != 1 || replicaConns.Load() != 0 {
			t.Errorf("dropped=%t primary conns=%d replica conns=%d", dropped.Load(), primaryConns.Load(), replicaConns.Load())
		}
		var count uint64
		if err := scanOne(t.Context(), admin, cksql.Raw("SELECT count() FROM chaos_native_writes WHERE id = 42"), &count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Errorf("want one stored Native occurrence and zero duplicates, got %d", count)
		}
	})
}

type chaosUnexpectedEOF struct{}

func (chaosUnexpectedEOF) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func chaosTCPProxy(t *testing.T, upstream string) (string, <-chan *net.TCPConn) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan *net.TCPConn, 16)
	var workers sync.WaitGroup
	workers.Go(func() {
		defer close(accepted)
		for {
			down, err := l.(*net.TCPListener).AcceptTCP()
			if err != nil {
				return
			}
			select {
			case accepted <- down:
			default:
			}
			workers.Go(func() {
				defer down.Close()
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				up, err := (&net.Dialer{}).DialContext(ctx, "tcp", upstream)
				if err != nil {
					t.Error(err)
					return
				}
				defer up.Close()
				stop := context.AfterFunc(ctx, func() { _ = up.Close(); _ = down.Close() })
				defer stop()
				var copies sync.WaitGroup
				copies.Go(func() {
					_, _ = io.Copy(up, down)
					_ = up.(*net.TCPConn).CloseWrite()
				})
				_, _ = io.Copy(down, up)
				_ = down.Close()
				copies.Wait()
			})
		}
	})
	t.Cleanup(func() { _ = l.Close(); workers.Wait() })
	return l.Addr().String(), accepted
}

func TestAdversarialChaos_StaleIdleSocketFINRecovery(t *testing.T) {
	db := chaosDatabase(t)
	cfg := baseConfig(ckom.ProtocolNative, db)
	addr, accepted := chaosTCPProxy(t, cfg.Addrs[0])
	cfg.Addrs = []string{addr}
	cfg.Pool = ckom.PoolConfig{MaxOpenConns: 1, MaxIdleConns: 1}
	c := openClient(t, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	check := func() {
		t.Helper()
		var n uint8
		if err := scanOne(ctx, c, cksql.Raw("SELECT toUInt8(1)"), &n); err != nil || n != 1 {
			t.Fatalf("SELECT = %d, %v", n, err)
		}
	}
	check()
	var old *net.TCPConn
	select {
	case old = <-accepted:
	case <-ctx.Done():
		t.Fatal("fixture did not record the first connection")
	}
	if err := old.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	check()
	select {
	case fresh := <-accepted:
		if fresh == old || fresh == nil {
			t.Fatal("stale connection was reused")
		}
	case <-ctx.Done():
		t.Fatal("fixture did not record a new connection after FIN")
	}
	check()
}

func TestAdversarialChaos_PoolSaturationDeadlinesAndCancellations(t *testing.T) {
	db := chaosDatabase(t)
	t.Run("native", func(t *testing.T) {
		cfg := baseConfig(ckom.ProtocolNative, db)
		cfg.Pool = ckom.PoolConfig{MaxOpenConns: 4, MaxIdleConns: 4}
		c := openClient(t, cfg)
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		acquire := func() []*ckom.RawRows {
			t.Helper()
			var all []*ckom.RawRows
			for range 4 {
				rows, err := c.QueryRaw(ctx, "SELECT toUInt8(1)")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = rows.Close() })
				all = append(all, rows)
			}
			return all
		}
		drain := func(all []*ckom.RawRows) {
			t.Helper()
			for _, rows := range all {
				var got uint8
				if !rows.Next() {
					t.Fatalf("leased query missing row: %v", rows.Err())
				}
				if err := rows.ScanRow(&got); err != nil || got != 1 || rows.Next() || rows.Err() != nil {
					t.Fatalf("leased query readback=%d scan=%v stream=%v", got, err, rows.Err())
				}
			}
		}
		held := acquire()
		start, done := make(chan struct{}), make(chan struct{})
		var workers sync.WaitGroup
		for i := range 64 {
			workers.Go(func() {
				<-start
				op, cancel := context.WithTimeout(ctx, time.Duration(5+i%46)*time.Millisecond)
				defer cancel()
				if i%3 == 0 {
					cancel()
				}
				err := c.Ping(op)
				if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("worker %d: saturated pool must honor cancellation or deadline, got %v", i, err)
				}
			})
		}
		close(start)
		go func() { workers.Wait(); close(done) }()
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("saturated waiters did not exit")
		}
		drain(held)
		drain(acquire())
	})
	t.Run("http", func(t *testing.T) {
		release := make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseOnce)
		proxyURL, _ := chaosHTTPProxy(t, func(res *http.Response) error {
			if res.Header.Get("X-ClickHouse-Format") == "JSONEachRow" {
				pr, pw := io.Pipe()
				orig := res.Body
				go func() {
					defer orig.Close()
					first := make([]byte, 1)
					n, _ := orig.Read(first)
					if n > 0 {
						_, _ = pw.Write(first[:n])
					}
					select {
					case <-release:
						_, _ = io.Copy(pw, orig)
						_ = pw.Close()
					case <-t.Context().Done():
						_ = pw.CloseWithError(t.Context().Err())
					}
				}()
				res.Body = pr
			}
			return nil
		})
		cfg := baseConfig(ckom.ProtocolHTTP, db)
		cfg.Host = proxyURL
		cfg.Pool = ckom.PoolConfig{MaxConnsPerHost: 4, MaxIdleConnsPerHost: 4}
		c := openClient(t, cfg)
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		var held []*ckom.RawRows
		for range 4 {
			rows, err := c.QueryRaw(ctx, "SELECT toUInt8(1)", ckom.WithExecFormat("JSONEachRow"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = rows.Close() })
			held = append(held, rows)
		}
		start, done := make(chan struct{}), make(chan struct{})
		var workers sync.WaitGroup
		for i := range 64 {
			workers.Go(func() {
				<-start
				op, cancel := context.WithTimeout(ctx, time.Duration(5+i%46)*time.Millisecond)
				defer cancel()
				if i%3 == 0 {
					cancel()
				}
				err := c.Ping(op)
				if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("http worker %d: saturated pool must honor cancellation or deadline, got %v", i, err)
				}
			})
		}
		close(start)
		go func() { workers.Wait(); close(done) }()
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("saturated HTTP waiters did not exit")
		}
		releaseOnce()
		for _, rows := range held {
			var got uint8
			if !rows.Next() {
				t.Fatalf("HTTP held query missing row: %v", rows.Err())
			}
			if err := rows.ScanRow(&got); err != nil || got != 1 || rows.Next() || rows.Err() != nil {
				t.Fatalf("HTTP held query readback=%d scan=%v stream=%v", got, err, rows.Err())
			}
		}
		if err := c.Ping(ctx); err != nil {
			t.Fatalf("HTTP pool unhealthy after saturation: %v", err)
		}
	})
}

func TestAdversarialChaos_ConcurrentRunInSessionCancelCloseRaces(t *testing.T) {
	db := chaosDatabase(t)
	for _, protocol := range []ckom.Protocol{ckom.ProtocolHTTP, ckom.ProtocolNative} {
		t.Run(string(protocol), func(t *testing.T) {
			cfg := baseConfig(protocol, db)
			cfg.RequestTimeout = 4 * time.Second
			c := openClient(t, cfg)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			const workers = 16
			ready, start, done := make(chan struct{}, workers), make(chan struct{}), make(chan struct{})
			var wg sync.WaitGroup
			for i := range workers {
				wg.Go(func() {
					op, stop := context.WithCancel(ctx)
					defer stop()
					_, err := ckom.RunInSession(op, c, func(op context.Context, s *ckom.Session) (int, error) {
						if err := s.CreateTemporaryTableRaw(op, "chaos_temp", "CREATE TEMPORARY TABLE chaos_temp (id UInt64)"); err != nil {
							return 0, err
						}
						ready <- struct{}{}
						select {
						case <-start:
						case <-op.Done():
							return 0, op.Err()
						}
						if i%2 == 0 {
							stop()
						}
						rows, err := s.QueryRaw(op, "SELECT id FROM chaos_temp")
						if err != nil {
							return 0, err
						}
						defer rows.Close()
						if rows.Next() {
							return 0, errors.New("new temporary table unexpectedly contains data")
						}
						return 0, rows.Err()
					}, ckom.WithSessionCleanupTimeout(2*time.Second))
					if err != nil {
						e, ok := ckom.AsClickHouseError(err)
						if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) &&
							(!ok || (e.Kind != ckom.ErrorKindSession && e.Kind != ckom.ErrorKindClientValidation)) {
							t.Errorf("worker %d returned unexpected error: %v", i, err)
						}
					}
				})
			}
			go func() { wg.Wait(); close(done) }()
			for range workers {
				select {
				case <-ready:
				case <-ctx.Done():
					t.Fatal("session setup did not reach the race boundary")
				}
			}
			closed := make(chan error, 1)
			go func() { <-start; closed <- c.Close() }()
			close(start)
			select {
			case err := <-closed:
				if err != nil {
					t.Error(err)
				}
			case <-ctx.Done():
				t.Fatal("client Close deadlocked")
			}
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("session callbacks or teardown did not finish")
			}
			if err := c.Ping(ctx); err == nil {
				t.Error("closed client accepted new work")
			}
			probe := openClient(t, cfg)
			if err := checkConnection(ctx, probe); err != nil {
				t.Fatal(err)
			}
		})
	}
}

type chaosPlugin func(context.Context, ckom.QueryStart) ckom.QueryScope

func (p chaosPlugin) Start(ctx context.Context, event ckom.QueryStart) ckom.QueryScope {
	return p(ctx, event)
}

func TestAdversarialChaos_HostilePanickingPluginLiveClickHouse(t *testing.T) {
	db := chaosDatabase(t)
	for _, protocol := range []ckom.Protocol{ckom.ProtocolHTTP, ckom.ProtocolNative} {
		t.Run(string(protocol), func(t *testing.T) {
			defer func() {
				if p := recover(); p != nil {
					t.Errorf("PANIC in live query: %v\n%s", p, debug.Stack())
				}
			}()
			var starts, finishes, subsequent atomic.Int64
			client := openClient(t, baseConfig(protocol, db), ckom.WithPlugins(
				chaosPlugin(func(context.Context, ckom.QueryStart) ckom.QueryScope {
					return ckom.QueryScope{Finish: func(ckom.QueryEnd) { subsequent.Add(1) }}
				}),
				chaosPlugin(func(context.Context, ckom.QueryStart) ckom.QueryScope {
					starts.Add(1)
					panic("Start callback")
				}),
				chaosPlugin(func(context.Context, ckom.QueryStart) ckom.QueryScope { return ckom.QueryScope{} }),
				chaosPlugin(func(context.Context, ckom.QueryStart) ckom.QueryScope {
					return ckom.QueryScope{Finish: func(ckom.QueryEnd) {
						finishes.Add(1)
						panic("Finish callback")
					}}
				}),
			))
			var number uint8
			if err := scanOne(t.Context(), client, cksql.Raw("SELECT toUInt8(1)"), &number); err != nil || number != 1 {
				t.Fatalf("observed SELECT = %d, %v", number, err)
			}
			if starts.Load() != 1 || finishes.Load() != 1 || subsequent.Load() != 1 {
				t.Errorf("started=%d finished=%d subsequent finish=%d, want 1 each", starts.Load(), finishes.Load(), subsequent.Load())
			}
		})
	}
}
