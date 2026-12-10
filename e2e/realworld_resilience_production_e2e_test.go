//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"math/rand/v2"
	"net"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
	"github.com/MunMunMiao/go-ckom/otel"
)

func rwr_ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func rwr_withDB(t *testing.T, protocol ckom.Protocol, slug string) (string, *ckom.Client) {
	t.Helper()
	requireE2E(t)
	db := uniqueTempName("ckom_rw_" + slug)
	admin := newAdminClient(t, protocol)
	name := cksql.Identifier(db)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := admin.ExecFragment(ctx, cksql.Build("DROP DATABASE IF EXISTS ", name, " SYNC")); err != nil {
			t.Errorf("drop database %s: %v", db, err)
		}
	})
	rwr_ok(t, admin.ExecFragment(t.Context(), cksql.Build("CREATE DATABASE ", name)))
	return db, admin
}

func rwr_both(t *testing.T, slug string, run func(*testing.T, ckom.Protocol, string, *ckom.Client)) {
	t.Helper()
	requireE2E(t)
	for _, protocol := range []ckom.Protocol{ckom.ProtocolHTTP, ckom.ProtocolNative} {
		t.Run(string(protocol), func(t *testing.T) {
			db, admin := rwr_withDB(t, protocol, slug)
			run(t, protocol, db, admin)
		})
	}
}

type rwr_proxy struct {
	listener net.Listener
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	mu       sync.Mutex
	active   map[*net.TCPConn]*net.TCPConn
	hits     atomic.Int64
	mute     atomic.Bool
	withheld atomic.Int64
}

type rwr_proxyResponse struct {
	proxy *rwr_proxy
	front *net.TCPConn
}

func (w rwr_proxyResponse) Write(p []byte) (int, error) {
	if w.proxy.mute.Load() {
		w.proxy.withheld.Add(int64(len(p)))
		return len(p), nil
	}
	return w.front.Write(p)
}

func rwr_forward(t *testing.T, address, upstream string) *rwr_proxy {
	t.Helper()
	listener, err := net.Listen("tcp", address)
	rwr_ok(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	p := &rwr_proxy{listener: listener, cancel: cancel, active: make(map[*net.TCPConn]*net.TCPConn)}
	p.wg.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			front := conn.(*net.TCPConn)
			p.hits.Add(1)
			p.wg.Go(func() {
				defer front.Close()
				conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", upstream)
				if err != nil {
					return
				}
				back := conn.(*net.TCPConn)
				defer back.Close()
				p.mu.Lock()
				if ctx.Err() != nil {
					p.mu.Unlock()
					return
				}
				p.active[front] = back
				p.mu.Unlock()
				defer func() {
					p.mu.Lock()
					delete(p.active, front)
					p.mu.Unlock()
				}()

				var upload sync.WaitGroup
				upload.Go(func() {
					_, _ = io.Copy(back, front)
					_ = back.CloseWrite()
				})
				_, _ = io.Copy(rwr_proxyResponse{p, front}, back)
				_ = front.Close()
				_ = back.Close()
				upload.Wait()
			})
		}
	})
	t.Cleanup(p.close)
	return p
}

func (p *rwr_proxy) dropSockets(reset bool) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.active)
	for front, back := range p.active {
		if reset {
			_ = front.SetLinger(0)
		}
		_ = front.Close()
		_ = back.Close()
	}
	clear(p.active)
	return n
}

func (p *rwr_proxy) close() {
	p.cancel()
	_ = p.listener.Close()
	p.dropSockets(false)
	p.wg.Wait()
}

func rwr_upstream(t *testing.T, protocol ckom.Protocol) (string, *url.URL) {
	t.Helper()
	cfg := baseConfig(protocol, "default")
	if protocol == ckom.ProtocolNative {
		return cfg.Addrs[0], nil
	}
	endpoint, err := url.Parse(cfg.Host)
	rwr_ok(t, err)
	port := endpoint.Port()
	if port == "" {
		port = "80"
		if endpoint.Scheme == "https" {
			port = "443"
		}
	}
	return net.JoinHostPort(endpoint.Hostname(), port), endpoint
}

func rwr_proxyConfig(protocol ckom.Protocol, db string, endpoint *url.URL, size int, proxies ...*rwr_proxy) ckom.Config {
	cfg := baseConfig(protocol, db)
	cfg.Failover = ckom.FailoverInOrder
	cfg.Pool = ckom.PoolConfig{MaxOpenConns: size, MaxIdleConns: size, MaxIdleConnsPerHost: size, MaxConnsPerHost: size}
	cfg.Host, cfg.Addrs = "", nil
	if endpoint != nil && endpoint.Scheme == "https" {
		cfg.TLS.ServerName = endpoint.Hostname()
	}
	for _, proxy := range proxies {
		address := proxy.listener.Addr().String()
		if protocol == ckom.ProtocolNative {
			cfg.Addrs = append(cfg.Addrs, address)
		} else {
			local := endpoint.Clone()
			local.Host = address
			cfg.Endpoints = append(cfg.Endpoints, local.String())
		}
	}
	return cfg
}

func rwr_selectNumber(t *testing.T, client *ckom.Client, want uint8) {
	t.Helper()
	rows, err := client.QueryRaw(t.Context(), "SELECT "+strconv.Itoa(int(want)))
	rwr_ok(t, err)
	defer rows.Close()
	var got uint8
	if !rows.Next() {
		t.Fatalf("SELECT %d returned no row: %v", want, rows.Err())
	}
	rwr_ok(t, rows.ScanRow(&got))
	if rows.Next() || rows.Err() != nil || got != want {
		t.Fatalf("SELECT %d returned %d or an invalid tail: %v", want, got, rows.Err())
	}
}

func rwr_waitIdleClose(protocol ckom.Protocol) {
	if protocol == ckom.ProtocolHTTP {
		// Give net/http's readLoop time to evict the closed idle connection.
		time.Sleep(25 * time.Millisecond)
	}
}

// clickhouse-go #1464/#1868 and ch-go #389
func TestRealWorld37_StaleIdleTCPSocketEOFRecovery(t *testing.T) {
	rwr_both(t, "stale", func(t *testing.T, protocol ckom.Protocol, db string, _ *ckom.Client) {
		address, endpoint := rwr_upstream(t, protocol)
		proxy := rwr_forward(t, "127.0.0.1:0", address)
		client := openClient(t, rwr_proxyConfig(protocol, db, endpoint, 1, proxy))
		for i, reset := range []bool{false, true} {
			rwr_selectNumber(t, client, 1)
			before := int64(i + 1)
			if proxy.hits.Load() != before || proxy.dropSockets(reset) != 1 {
				t.Fatalf("round %d did not have exactly one pooled socket (accepts=%d)", i, proxy.hits.Load())
			}
			rwr_waitIdleClose(protocol)
			rwr_selectNumber(t, client, 42)
			rwr_selectNumber(t, client, 43)
			if hits := proxy.hits.Load(); hits != before+1 {
				t.Fatalf("round %d accepted %d total connections, want %d", i, hits, before+1)
			}
		}
	})
}

// uptrace/go-clickhouse replica failover and recovery
func TestRealWorld38_ReplicaFailoverAndSoleReplicaRecovery(t *testing.T) {
	rwr_both(t, "failover", func(t *testing.T, protocol ckom.Protocol, db string, _ *ckom.Client) {
		address, endpoint := rwr_upstream(t, protocol)
		primary := rwr_forward(t, "127.0.0.1:0", address)
		replica := rwr_forward(t, "127.0.0.1:0", address)
		primaryAddr := primary.listener.Addr().String()
		cfg := rwr_proxyConfig(protocol, db, endpoint, 2, primary, replica)
		client := openClient(t, cfg)
		rwr_selectNumber(t, client, 1)
		rwr_selectNumber(t, client, 2)
		if primary.hits.Load() == 0 || replica.hits.Load() != 0 {
			t.Fatalf("initial routing accepts: primary=%d replica=%d", primary.hits.Load(), replica.hits.Load())
		}

		primary.close()
		rwr_waitIdleClose(protocol)
		rwr_selectNumber(t, client, 41)
		rwr_selectNumber(t, client, 42)
		if replica.hits.Load() == 0 {
			t.Fatal("no query reached the surviving replica")
		}

		recovered := rwr_forward(t, primaryAddr, address)
		replicaHits := replica.hits.Load()
		// Native checks the endpoint order only on a fresh dial.
		fresh := openClient(t, cfg)
		rwr_ok(t, fresh.HealthCheck(t.Context()))
		rwr_selectNumber(t, fresh, 43)
		if recovered.hits.Load() == 0 || replica.hits.Load() != replicaHits {
			t.Fatalf("fresh routing accepts: recovered=%d replica=%d (previously %d)",
				recovered.hits.Load(), replica.hits.Load(), replicaHits)
		}
		primaryHits := recovered.hits.Load()
		replica.close()
		rwr_waitIdleClose(protocol)
		rwr_selectNumber(t, client, 44)
		if recovered.hits.Load() != primaryHits+1 {
			t.Fatal("the original client did not dial the recovered primary")
		}
	})
}

// clickhouse-js #1034/#974
func TestRealWorld39_HTTPMidStreamExceptionAndCRLFSafety(t *testing.T) {
	requireE2E(t)
	for _, compression := range []struct {
		name string
		mode ckom.Compression
	}{{"plain", ckom.CompressionNone}, {"gzip", ckom.CompressionGzip}} {
		t.Run(compression.name, func(t *testing.T) {
			db, _ := rwr_withDB(t, ckom.ProtocolHTTP, "crlf")
			client := openClient(t, baseConfig(ckom.ProtocolHTTP, db), ckom.WithCompression(compression.mode))
			ctx := t.Context()

			number := ckom.As(cksql.Expr(cksql.Identifier("number"), ckom.UInt64()), "number")
			// Emit enough distinct compressed bytes for gzip to flush before throwIf fires.
			payload := ckom.As(cksql.Expr(cksql.Raw("arrayStringConcat(arrayMap(seed -> base64Encode(sipHash128(number, seed)), range(8)))"), ckom.String()), "s")
			query := ckom.FromTableFn(ckom.NewTableFn("numbers", ckom.Literal(ckom.UInt64(), 50000))).
				Where(cksql.Bool(cksql.Raw("throwIf(number = 25000, 'midstream_boom') = 0"))).
				Select2(number, payload)
			for _, format := range []string{"JSONEachRow", "Native"} {
				opts := []ckom.ExecOption{ckom.WithExecFormat(format), ckom.WithExecSettings(ckom.Settings{
					"http_response_buffer_size": 4096, "max_block_size": 1000, "max_threads": 1,
					"wait_end_of_query": 0, "output_format_parallel_formatting": 0,
				})}
				check := func(t *testing.T, n int, err error) {
					t.Helper()
					server, ok := errors.AsType[*ckom.Error](err)
					if !ok || server.Kind != ckom.ErrorKindRequestFailed || server.ClickHouseCode != 395 {
						t.Errorf("after %d rows, want structured midstream_boom (395), got %v", n, err)
					}
					if n == 0 || n > 25000 {
						t.Errorf("expected streamed rows before the exception, got %d", n)
					}
				}
				t.Run(format+"/Stream", func(t *testing.T) {
					n := 0
					var final error
					for row, err := range query.Stream(t.Context(), client, opts...) {
						if err != nil {
							final = err
							break
						}
						if row.V1 != uint64(n) {
							t.Fatalf("row %d has number %d", n, row.V1)
						}
						n++
					}
					check(t, n, final)
				})
				t.Run(format+"/All", func(t *testing.T) {
					rows, err := query.All(t.Context(), client, opts...)
					check(t, len(rows), err)
				})
			}

			builder := ckom.NewTableBuilder("crlf_payloads", ckom.NewMergeTree())
			id := addColumn(builder, "id", ckom.UInt8())
			value := addColumn(builder, "value", ckom.String())
			table := builder.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}})
			rwr_ok(t, client.CreateTable(ctx, table))
			want := []string{
				"\r\n__exception__\r\n",
				"Code: 999. DB::Exception: fake error (FAKE_ERR)",
				"\r\n__exception__\r\ntag\r\n 10 fake error\r\n__exception__\r\n",
			}
			rwr_ok(t, seedBatch(ctx, client, table, func(batch *ckom.BatchWriter) error {
				for i, s := range want {
					if err := batch.AppendRow(uint8(i), s); err != nil {
						return err
					}
				}
				return nil
			}))
			for _, format := range []string{"JSON", "JSONEachRow", "Native"} {
				t.Run(format+"/literal", func(t *testing.T) {
					got, err := ckom.From(table).OrderBy(ckom.Asc(id)).Select1(value).
						All(t.Context(), client, ckom.WithExecFormat(format))
					if err != nil || !slices.Equal(got, want) {
						t.Fatalf("payload bytes = %q, want %q (error: %v)", got, want, err)
					}
				})
			}
		})
	}
}

type rwr_lz4Conn struct {
	net.Conn
	fullFrames *atomic.Int64
}

func (c *rwr_lz4Conn) Write(p []byte) (int, error) {
	// A Native LZ4 envelope has a 16-byte checksum and a 9-byte codec header.
	if len(p) >= 25 && p[16] == 0x82 &&
		int(binary.LittleEndian.Uint32(p[17:21])) == len(p)-16 &&
		binary.LittleEndian.Uint32(p[21:25]) == 1<<20 {
		c.fullFrames.Add(1)
	}
	return c.Conn.Write(p)
}

// ClickHouse #135099
func TestRealWorld40_LargeBlockOver1MiBLZ4AndGzipCompression(t *testing.T) {
	requireE2E(t)
	const mib = 1 << 20
	type fixture struct {
		data []byte
		hash [sha256.Size]byte
	}
	random := rand.NewChaCha8([32]byte{40})
	fixtures := make([]fixture, 9)
	for i := range fixtures {
		size := 300 << 10
		if i == 0 {
			size = 4*mib + 131073
		}
		data := make([]byte, size)
		_, err := io.ReadFull(random, data)
		rwr_ok(t, err)
		fixtures[i] = fixture{data, sha256.Sum256(data)}
	}
	for _, transport := range []struct {
		name        string
		protocol    ckom.Protocol
		compression ckom.Compression
	}{
		{"native_lz4", ckom.ProtocolNative, ckom.CompressionLZ4},
		{"http_gzip", ckom.ProtocolHTTP, ckom.CompressionGzip},
		{"http_lz4", ckom.ProtocolHTTP, ckom.CompressionLZ4},
	} {
		t.Run(transport.name, func(t *testing.T) {
			db, _ := rwr_withDB(t, transport.protocol, "large_block")
			ctx := t.Context()
			var frames atomic.Int64
			requestCompression := ckom.CompressionNone
			if transport.protocol == ckom.ProtocolHTTP {
				requestCompression = transport.compression
			}
			client := openClient(t, baseConfig(transport.protocol, db),
				ckom.WithCompression(transport.compression), ckom.WithRequestCompression(requestCompression), func(cfg *ckom.Config) {
					cfg.Settings["async_insert"] = 0
					cfg.Settings["max_compress_block_size"] = mib
					if transport.protocol == ckom.ProtocolHTTP {
						return
					}
					cfg.Settings["network_compression_method"] = "LZ4"
					cfg.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
						conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
						if err != nil {
							return nil, err
						}
						return &rwr_lz4Conn{Conn: conn, fullFrames: &frames}, nil
					}
				})
			builder := ckom.NewTableBuilder("large_blocks", ckom.NewMergeTree())
			id := addColumn(builder, "id", ckom.UInt32())
			body := addColumn(builder, "big", ckom.String())
			payload := addColumn(builder, "payload", ckom.Array(ckom.UInt8()))
			table := builder.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}})
			rwr_ok(t, client.CreateTable(ctx, table))

			for _, block := range [][2]int{{0, 1}, {1, len(fixtures)}} {
				before := frames.Load()
				rwr_ok(t, seedBatch(ctx, client, table, func(batch *ckom.BatchWriter) error {
					for i := block[0]; i < block[1]; i++ {
						data := fixtures[i].data
						if err := batch.AppendRow(uint32(i), string(data), data[:1024]); err != nil {
							return err
						}
					}
					return nil
				}))
				if transport.protocol == ckom.ProtocolNative && frames.Load()-before < 2 {
					t.Fatalf("block %v crossed fewer than two full LZ4 frames", block)
				}
			}

			query := ckom.From(table).OrderBy(ckom.Asc(id)).Select3(id, body, payload)
			check := func(i int, row ckom.Row3[uint32, string, []uint8]) {
				t.Helper()
				if i >= len(fixtures) || row.V1 != uint32(i) {
					t.Fatalf("row %d returned id %d", i, row.V1)
				}
				want := fixtures[i]
				if sha256.Sum256([]byte(row.V2)) != want.hash || row.V2 != string(want.data) ||
					!bytes.Equal(row.V3, want.data[:1024]) {
					t.Fatalf("row %d corrupted: got %d string bytes and %d array bytes", i, len(row.V2), len(row.V3))
				}
			}
			format := ckom.WithExecFormat("Native")
			n := 0
			for row, err := range query.Stream(ctx, client, format) {
				rwr_ok(t, err)
				check(n, row)
				n++
			}
			if n != len(fixtures) {
				t.Fatalf("Stream returned %d rows, want %d", n, len(fixtures))
			}
			rows, err := query.All(ctx, client, format)
			rwr_ok(t, err)
			if len(rows) != len(fixtures) {
				t.Fatalf("All returned %d rows, want %d", len(rows), len(fixtures))
			}
			for i, row := range rows {
				check(i, row)
			}
		})
	}
}

// gorm #7539
func TestRealWorld41_ConcurrentSharedQueryBuilderImmutability(t *testing.T) {
	rwr_both(t, "shared_builder", func(t *testing.T, protocol ckom.Protocol, db string, _ *ckom.Client) {
		client := openClient(t, baseConfig(protocol, db))
		ctx := t.Context()
		builder := ckom.NewTableBuilder("scores", ckom.NewMergeTree())
		id := addColumn(builder, "id", ckom.UInt32())
		group := addColumn(builder, "group_id", ckom.UInt8())
		score := addColumn(builder, "score", ckom.Int32())
		table := builder.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}})
		rwr_ok(t, client.CreateTable(ctx, table))
		scoreFor := func(n uint32) int32 { return int32(n * 17 % 35) }
		rwr_ok(t, seedBatch(ctx, client, table, func(batch *ckom.BatchWriter) error {
			for n := uint32(1); n <= 64; n++ {
				if err := batch.AppendRow(n, uint8((n-1)%8), scoreFor(n)); err != nil {
					return err
				}
			}
			return nil
		}))

		base := ckom.From(table).Where(ckom.Gte(id, 1)).OrderBy(ckom.Asc(id))
		before, err := base.Select2(id, group).ToSQL()
		rwr_ok(t, err)
		type result struct {
			ID    uint32 `db:"id"`
			Group uint8  `db:"group_id"`
			Score int32  `db:"score"`
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for worker := range 32 {
			wg.Go(func() {
				<-start
				g := uint8(worker % 8)
				branch := base.Where(ckom.Eq(group, g)).OrderBy(ckom.Desc(score)).Limit(3)
				bound, bindErr := branch.SelectRow(func(b *ckom.RowBinder, row *result) {
					b.Bind(id, &row.ID)
					b.Bind(group, &row.Group)
					b.Bind(score, &row.Score)
				}).All(ctx, client)
				structs, structErr := branch.ScanStructs[result](id, group, score).All(ctx, client)
				want := make([]result, 3)
				for i := range want {
					n := uint32(g) + 1 + uint32(i)*8
					want[i] = result{n, g, scoreFor(n)}
				}
				if bindErr != nil || structErr != nil || !slices.Equal(bound, want) || !slices.Equal(structs, want) {
					t.Errorf("worker %d group %d: bound=%v (%v), structs=%v (%v), want %v",
						worker, g, bound, bindErr, structs, structErr, want)
				}
			})
		}
		close(start)
		wg.Wait()
		after, err := base.Select2(id, group).ToSQL()
		rwr_ok(t, err)
		if !reflect.DeepEqual(after, before) {
			t.Errorf("shared query changed: before=%+v after=%+v", before, after)
		}
		all, err := base.Select2(id, group).All(ctx, client)
		rwr_ok(t, err)
		if len(all) != 64 {
			t.Errorf("base query returned %d rows, want 64", len(all))
		}
	})
}

func rwr_denied(t *testing.T, err error) {
	t.Helper()
	server, ok := errors.AsType[*ckom.Error](err)
	if !ok || server.Kind != ckom.ErrorKindRequestFailed || server.ClickHouseCode != 497 ||
		server.ClickHouseName != "ACCESS_DENIED" || server.ExecutionState != ckom.ExecutionStateRejected ||
		ckom.ClassifyError(err).ErrorType != "ACCESS_DENIED" {
		t.Errorf("expected rejected ACCESS_DENIED (497), got %v", err)
	}
}

func TestRealWorld42_MultiTenantRBACRolesAndAccessDenied(t *testing.T) {
	rwr_both(t, "tenant_a", func(t *testing.T, protocol ckom.Protocol, tenantA string, admin *ckom.Client) {
		t.Run("fixture_roles", func(t *testing.T) {
			analyst, auditor := os.Getenv("CKOM_E2E_ROLE_ANALYST"), os.Getenv("CKOM_E2E_ROLE_AUDITOR")
			if analyst == "" || auditor == "" || os.Getenv("CKOM_E2E_ROLE_USER") == "" || os.Getenv("CKOM_E2E_ROLE_PASSWORD") == "" {
				t.Skip("analyst and auditor role fixtures are unavailable")
			}
			ctx := t.Context()
			users := cksql.Format("SELECT count() FROM ?", cksql.QualifiedIdentifier(os.Getenv("CKOM_E2E_DATABASE"), "users"))
			log := cksql.Raw("SELECT count() FROM system.query_log")
			analystClient := newRoleClient(t, protocol, []string{analyst}, ckom.WithRoles(analyst))
			auditorClient := newRoleClient(t, protocol, []string{auditor}, ckom.WithRoles(auditor))
			var count uint64
			if err := scanOne(ctx, analystClient, users, &count); err != nil || count != uint64(datasetCounts.Users) {
				t.Errorf("analyst user count = %d, want %d (error: %v)", count, datasetCounts.Users, err)
			}
			rwr_denied(t, scanOne(ctx, analystClient, log, &count))
			rwr_ok(t, scanOne(ctx, auditorClient, log, &count))
			rwr_denied(t, scanOne(ctx, auditorClient, users, &count))
			if protocol == ckom.ProtocolHTTP {
				rwr_ok(t, analystClient.ExecFragment(ctx, log, ckom.WithExecRoles(auditor)))
				rwr_denied(t, analystClient.ExecFragment(ctx, users, ckom.WithExecRoles(auditor)))
				rwr_ok(t, scanOne(ctx, analystClient, users, &count))
			}
		})

		tenantB, _ := rwr_withDB(t, protocol, "tenant_b")
		ctx := t.Context()
		exec := func(query ckom.Fragment) {
			t.Helper()
			rwr_ok(t, admin.ExecFragment(ctx, query))
		}
		cleanup := func(query ckom.Fragment) {
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				if err := admin.ExecFragment(ctx, query); err != nil {
					t.Errorf("drop RBAC fixture: %v", err)
				}
			})
		}

		roleA, roleB := uniqueTempName("ckom_rw_role_a"), uniqueTempName("ckom_rw_role_b")
		for i, role := range []string{roleA, roleB} {
			db := []string{tenantA, tenantB}[i]
			roleID := cksql.Identifier(role)
			cleanup(cksql.Format("DROP ROLE IF EXISTS ?", roleID))
			exec(cksql.Format("CREATE ROLE ?", roleID))
			builder := ckom.NewTableBuilderIn(db, "records", ckom.NewMergeTree())
			id := addColumn(builder, "id", ckom.UInt64())
			table := builder.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}})
			rwr_ok(t, admin.CreateTable(ctx, table))
			rwr_ok(t, ckom.Insert(table).Values(ckom.Value(id, uint64(i+1))).Exec(ctx, admin))
			exec(cksql.Format("GRANT SELECT ON ?.* TO ?", cksql.Identifier(db), roleID))
		}
		user, password := uniqueTempName("ckom_rw_user"), uniqueTempName("ckom_rw_password")
		userID := cksql.Identifier(user)
		cleanup(cksql.Format("DROP USER IF EXISTS ?", userID))
		if err := admin.ExecFragment(ctx, cksql.Format("CREATE USER ? IDENTIFIED WITH sha256_password BY ?", userID, password)); err != nil {
			t.Fatalf("create ephemeral role user: %s", ckom.ClassifyError(err).ErrorType)
		}
		exec(cksql.Format("GRANT ?, ? TO ?", cksql.Identifier(roleA), cksql.Identifier(roleB), userID))
		exec(cksql.Format("SET DEFAULT ROLE NONE TO ?", userID))

		selectA := cksql.Format("SELECT id FROM ?", cksql.QualifiedIdentifier(tenantA, "records"))
		selectB := cksql.Format("SELECT id FROM ?", cksql.QualifiedIdentifier(tenantB, "records"))
		cfg := baseConfig(protocol, "default")
		cfg.Auth = ckom.Auth{Username: user, Password: password}
		clientA := openClient(t, cfg, ckom.WithRoles(roleA))
		clientB := openClient(t, cfg, ckom.WithRoles(roleB))
		checkTenant := func(t *testing.T, client *ckom.Client, allowed, denied ckom.Fragment, want uint64) {
			t.Helper()
			var got uint64
			if err := scanOne(t.Context(), client, allowed, &got); err != nil || got != want {
				t.Errorf("selected tenant id = %d, want %d (error: %v)", got, want, err)
			}
			rwr_denied(t, scanOne(t.Context(), client, denied, &got))
		}
		t.Run("tenant_a", func(t *testing.T) { checkTenant(t, clientA, selectA, selectB, 1) })
		t.Run("tenant_b", func(t *testing.T) { checkTenant(t, clientB, selectB, selectA, 2) })
		if protocol == ckom.ProtocolHTTP {
			t.Run("request_role_override", func(t *testing.T) {
				rows, err := clientA.RawQueryFragment(t.Context(), selectB, ckom.WithExecRoles(roleB))
				rwr_ok(t, err)
				defer rows.Close()
				var got uint64
				if !rows.Next() {
					t.Fatalf("role B returned no row: %v", rows.Err())
				}
				rwr_ok(t, rows.ScanRow(&got))
				if rows.Next() || rows.Err() != nil || got != 2 {
					t.Fatalf("role B returned id %d or an invalid tail: %v", got, rows.Err())
				}
				rwr_denied(t, clientA.ExecFragment(t.Context(), selectA, ckom.WithExecRoles(roleB)))
				checkTenant(t, clientA, selectA, selectB, 1)
			})
		}
	})
}

type rwr_exports struct {
	Starts  []otel.SpanStart
	Results []otel.SpanResult
	Metrics []otel.LatencySample
	Parents []string
}

type rwr_span struct {
	trace   ckom.TraceContext
	exports *rwr_exports
}

func (s rwr_span) TraceContext() ckom.TraceContext { return s.trace }
func (s rwr_span) Finish(result otel.SpanResult) {
	s.exports.Results = append(s.exports.Results, result)
}

func (e *rwr_exports) Start(ctx context.Context, start otel.SpanStart) (context.Context, otel.Span) {
	trace, _ := ckom.TraceContextFromContext(ctx)
	e.Parents = append(e.Parents, trace.Traceparent())
	e.Starts = append(e.Starts, start)
	return ctx, rwr_span{trace, e}
}

func (e *rwr_exports) ObserveQuery(_ context.Context, sample otel.LatencySample) {
	e.Metrics = append(e.Metrics, sample)
}

func TestRealWorld43_SystemQueryLogAndOTelTraceCorrelation(t *testing.T) {
	rwr_both(t, "correlation", func(t *testing.T, protocol ckom.Protocol, db string, admin *ckom.Client) {
		ctx := t.Context()
		table := cksql.QualifiedIdentifier(db, "trace_inputs")
		rwr_ok(t, admin.ExecFragment(ctx, cksql.Format("CREATE TABLE ? (id UInt64) ENGINE = MergeTree ORDER BY id", table)))
		rwr_ok(t, admin.ExecFragment(ctx, cksql.Format("INSERT INTO ? VALUES (1), (2), (3), (4)", table)))

		var logBuf bytes.Buffer
		var exporter rwr_exports
		client := openClient(t, baseConfig(protocol, db),
			ckom.WithLogger(slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))),
			ckom.WithPlugins(otel.Plugin(&exporter, otel.WithMetrics(&exporter),
				otel.WithPropagateTraceContext(true), otel.WithIncludeErrorDiagnostics(true))))
		traceHex := strings.ReplaceAll(uuid.New().String(), "-", "")
		spanHex := strings.ReplaceAll(uuid.New().String(), "-", "")[:16]
		parent := "00-" + traceHex + "-" + spanHex + "-01"
		trace, err := ckom.ParseTraceContext(parent, "ckom=e2e")
		rwr_ok(t, err)
		traceCtx := ckom.WithTraceContext(ctx, trace)
		okID, errID := uniqueTempName("ckom_rw_trace_ok"), uniqueTempName("ckom_rw_trace_error")
		loggingSettings := ckom.Settings{"log_queries": 1, "log_queries_probability": 1}
		if _, ok := e2eCapabilities.DefaultSettings["optimize_use_implicit_projections"]; ok {
			loggingSettings["optimize_use_implicit_projections"] = 0
		}
		logging := ckom.WithExecSettings(loggingSettings)
		rows, err := client.QueryRaw(traceCtx, "SELECT sum(id), sleep(0.02) FROM trace_inputs", ckom.WithQueryID(okID), logging)
		rwr_ok(t, err)
		defer rows.Close()
		var sum uint64
		var slept uint8
		if !rows.Next() {
			t.Fatalf("query returned no row: %v", rows.Err())
		}
		rwr_ok(t, rows.ScanRow(&sum, &slept))
		if rows.Next() || rows.Err() != nil || sum != 10 || slept != 0 {
			t.Fatalf("query result = %d, %d (error: %v)", sum, slept, rows.Err())
		}
		stats := rows.Statistics()
		if stats.RowsRead < 4 || stats.BytesRead == 0 || stats.Rows != 1 {
			t.Errorf("query statistics = %+v", stats)
		}

		secret := uniqueTempName("ckom_rw_secret")
		err = client.ExecFragment(traceCtx, cksql.Format("SELECT toUInt32(?) FROM trace_inputs", secret),
			ckom.WithQueryID(errID), logging)
		server, ok := errors.AsType[*ckom.Error](err)
		if !ok || server.QueryID != errID || server.ClickHouseCode == 0 || server.ExecutionState != ckom.ExecutionStateRejected {
			t.Fatal("secret-bearing query did not reach the server and return a structured rejection")
		}
		detail := server.ResponseText
		if server.Exception != nil {
			detail = server.Exception.Message
		}
		if !strings.Contains(detail, secret) {
			t.Error("the server diagnostic did not contain the secret used to test redaction")
		}
		failure := ckom.ClassifyError(err)
		if failure.ErrorType == "" || failure.StatusCode != strconv.Itoa(int(server.ClickHouseCode)) {
			t.Errorf("invalid error classification: %+v", failure)
		}

		okLog, err := waitQueryLog(ctx, admin, okID, 15*time.Second)
		rwr_ok(t, err)
		errLog, err := waitQueryLog(ctx, admin, errID, 15*time.Second)
		rwr_ok(t, err)
		if okLog.QueryID != okID || okLog.Type != "QueryFinish" || okLog.ReadRows < 4 || okLog.QueryDurationMS == 0 ||
			errLog.QueryID != errID || errLog.ExceptionCode != int32(server.ClickHouseCode) {
			t.Errorf("query log correlation failed: success=(%s,%s,%d,%d ms) error=(%s,%s,%d)",
				okLog.QueryID, okLog.Type, okLog.ReadRows, okLog.QueryDurationMS, errLog.QueryID, errLog.Type, errLog.ExceptionCode)
		}
		for _, column := range []string{"opentelemetry_trace_id", "trace_id"} {
			var present uint64
			rwr_ok(t, scanOne(ctx, admin, cksql.Format(
				"SELECT count() FROM system.columns WHERE database = 'system' AND table = 'query_log' AND name = ?", column), &present))
			if present == 0 {
				continue
			}
			for _, queryID := range []string{okID, errID} {
				var loggedTrace string
				rwr_ok(t, scanOne(ctx, admin, cksql.Format(
					"SELECT ifNull(toString(?), '') FROM system.query_log WHERE query_id = ? AND type != 'QueryStart' ORDER BY event_time_microseconds DESC LIMIT 1",
					cksql.Identifier(column), queryID), &loggedTrace))
				normalized := strings.ToLower(strings.ReplaceAll(loggedTrace, "-", ""))
				if normalized != "" && strings.Trim(normalized, "0") != "" && normalized != traceHex {
					t.Errorf("query %s %s = %s, want %s", queryID, column, loggedTrace, traceHex)
				}
			}
		}

		if len(exporter.Starts) != 2 || len(exporter.Results) != 2 || len(exporter.Metrics) != 2 ||
			!slices.Equal(exporter.Parents, []string{parent, parent}) {
			t.Fatalf("exports: starts=%d results=%d metrics=%d parents=%v",
				len(exporter.Starts), len(exporter.Results), len(exporter.Metrics), exporter.Parents)
		}
		for i, queryID := range []string{okID, errID} {
			start, result, sample := exporter.Starts[i], exporter.Results[i], exporter.Metrics[i]
			if start.Database != db || start.QueryID != queryID ||
				!slices.Contains(start.Attributes, otel.StringAttr("db.query.id", queryID)) ||
				result.Duration <= 0 || sample.Duration != result.Duration || sample.Status != result.Status ||
				sample.Statistics != result.Statistics {
				t.Errorf("span and metric did not correlate for %s", queryID)
			}
		}
		if result := exporter.Results[0]; result.Status != otel.StatusOK || result.Statistics != stats ||
			!result.HasRows || result.Rows != 1 {
			t.Error("successful span did not record query statistics")
		}
		result, sample := exporter.Results[1], exporter.Metrics[1]
		errorType := otel.StringAttr("error.type", failure.ErrorType)
		statusCode := otel.StringAttr("db.response.status_code", failure.StatusCode)
		if result.Status != otel.StatusError || result.Error != nil || result.StatusMessage != "" ||
			result.ErrorType != failure.ErrorType || result.StatusCode != failure.StatusCode ||
			sample.ErrorType != failure.ErrorType || sample.StatusCode != failure.StatusCode ||
			!slices.Contains(result.Attributes, errorType) || !slices.Contains(result.Attributes, statusCode) ||
			!slices.Contains(sample.Attributes, errorType) || !slices.Contains(sample.Attributes, statusCode) {
			t.Error("failed span and metric did not record safe error metadata")
		}
		exported, err := json.Marshal(exporter)
		rwr_ok(t, err)
		if bytes.Contains(exported, []byte(secret)) || strings.Contains(logBuf.String(), secret) {
			t.Error("telemetry leaked the bound secret")
		}
		logged := logBuf.String()
		if strings.Count(logged, okID) != 2 || strings.Count(logged, errID) != 2 ||
			!strings.Contains(logged, `"error_type":"`+failure.ErrorType+`"`) ||
			!strings.Contains(logged, `"status_code":"`+failure.StatusCode+`"`) {
			t.Error("slog lifecycle lacks correlated query IDs or error metadata")
		}
	})
}

type rwr_insertWire struct {
	net.Conn
	proxy        *rwr_proxy
	queryID      string
	dataEnvelope bool
	emptyBlocks  int
}

func (c *rwr_insertWire) Write(p []byte) (int, error) {
	if c.queryID != "" {
		// Native INSERT VALUES carries the rows inline in the Query packet.
		if len(p) > 0 && p[0] == 1 && bytes.Contains(p, []byte(c.queryID)) {
			c.proxy.mute.Store(true)
		}
	} else {
		// ClientData (2), empty table name, BlockInfo and zero columns/rows.
		const emptyBlock = "\x01\x00\x02\xff\xff\xff\xff\x00\x00\x00"
		if c.dataEnvelope && string(p) == emptyBlock {
			c.emptyBlocks++
			// The first empty block ends external tables. The second ends the INSERT data.
			if c.emptyBlocks == 2 {
				c.proxy.mute.Store(true)
			}
		}
		c.dataEnvelope = len(p) == 2 && p[0] == 2 && p[1] == 0
	}
	return c.Conn.Write(p)
}

func TestRealWorld44_AmbiguousWriteFailureNeverAutoRetriesInsert(t *testing.T) {
	rwr_both(t, "ambiguous_write", func(t *testing.T, protocol ckom.Protocol, db string, admin *ckom.Client) {
		upstream, endpoint := rwr_upstream(t, protocol)
		for i, mode := range []string{"insert", "batch"} {
			t.Run(mode, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				builder := ckom.NewTableBuilderIn(db, "ambiguous_"+mode, ckom.NewMergeTree())
				id := addColumn(builder, "id", ckom.UInt64())
				table := builder.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}})
				rwr_ok(t, admin.CreateTable(ctx, table))

				primary := rwr_forward(t, "127.0.0.1:0", upstream)
				replica := rwr_forward(t, "127.0.0.1:0", upstream)
				cfg := rwr_proxyConfig(protocol, db, endpoint, 2, primary, replica)
				queryID := uniqueTempName("ckom_rw_ambiguous")
				client := openClient(t, cfg, ckom.WithCompression(ckom.CompressionNone), func(cfg *ckom.Config) {
					cfg.Settings["async_insert"] = 0
					cfg.Settings["insert_deduplicate"] = 0
					if protocol == ckom.ProtocolHTTP {
						primary.mute.Store(true)
						return
					}
					cfg.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
						conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
						if err != nil {
							return nil, err
						}
						if addr != primary.listener.Addr().String() {
							return conn, nil
						}
						wire := &rwr_insertWire{Conn: conn, proxy: primary}
						if mode == "insert" {
							wire.queryID = queryID
						}
						return wire, nil
					}
				})

				wantID := uint64(i + 100)
				done := make(chan error, 1)
				var wg sync.WaitGroup
				wg.Go(func() {
					if mode == "insert" {
						done <- ckom.Insert(table).Values(ckom.Value(id, wantID)).Exec(ctx, client, ckom.WithQueryID(queryID))
						return
					}
					done <- seedBatch(ctx, client, table, func(batch *ckom.BatchWriter) error {
						return batch.AppendRow(wantID)
					})
				})
				defer func() {
					cancel()
					wg.Wait()
				}()
				readback := cksql.Format("SELECT count() FROM ? WHERE id = ?", table, wantID)
				tick := time.NewTicker(25 * time.Millisecond)
				defer tick.Stop()
				for {
					var count uint64
					rwr_ok(t, scanOne(ctx, admin, readback, &count))
					if count > 1 {
						t.Fatalf("write appeared %d times before fault injection", count)
					}
					// Visibility from another connection proves ClickHouse consumed the complete write.
					if count == 1 && primary.withheld.Load() > 0 {
						break
					}
					select {
					case <-tick.C:
					case err := <-done:
						t.Fatalf("write completed before the proxy could withhold the response: %v", err)
					case <-ctx.Done():
						t.Fatal("ClickHouse did not confirm receipt of the write before the deadline")
					}
				}
				if dropped := primary.dropSockets(true); dropped != 1 {
					t.Fatalf("dropped %d primary sockets, want 1", dropped)
				}
				err := <-done
				server, ok := errors.AsType[*ckom.Error](err)
				if !ok || server.ExecutionState != ckom.ExecutionStateUnknown || ctx.Err() != nil {
					t.Errorf("ambiguous %s returned %v, want a structured unknown outcome from the socket drop", mode, err)
				}
				if primary.hits.Load() != 1 || replica.hits.Load() != 0 {
					t.Errorf("write retried: primary=%d replica=%d", primary.hits.Load(), replica.hits.Load())
				}
				var count uint64
				rwr_ok(t, scanOne(ctx, admin, readback, &count))
				if count != 1 {
					t.Errorf("write persisted %d copies, want exactly one after confirmed receipt", count)
				}
			})
		}
	})
}

func TestRealWorld45_DynamicSearchLikeEscapingAndUnicodeCollation(t *testing.T) {
	rwr_both(t, "literal_search", func(t *testing.T, protocol ckom.Protocol, db string, _ *ckom.Client) {
		client := openClient(t, baseConfig(protocol, db))
		ctx := t.Context()
		builder := ckom.NewTableBuilder("search_values", ckom.NewMergeTree())
		id := addColumn(builder, "id", ckom.UInt8())
		value := addColumn(builder, "value", ckom.String())
		table := builder.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}})
		rwr_ok(t, client.CreateTable(ctx, table))
		fixtures := []string{
			"100% legit", "1000 legit", "user_name_1", "userXnameY1", "back\\slash", "quote'and\"double",
			"nul\x00byte", "rocket 🚀 family 👨‍👩‍👧‍👦", "你好世界日本語한국어", "café", "cafe\u0301",
		}
		rwr_ok(t, seedBatch(ctx, client, table, func(batch *ckom.BatchWriter) error {
			for i, s := range fixtures {
				if err := batch.AppendRow(uint8(i+1), s); err != nil {
					return err
				}
			}
			return nil
		}))
		base := ckom.From(table).OrderBy(ckom.Asc(id))
		for _, term := range []string{"%", "_", "\\", "'", "\"", "nul\x00byte", "🚀", "你好世界",
			"café", "cafe\u0301", "100%", "user_", "\\slash", "_1", "ROCKET"} {
			for _, check := range []struct {
				name      string
				predicate ckom.BoolExpr
				match     func(string, string) bool
			}{
				{"contains", ckom.Contains(value, term), strings.Contains},
				{"contains_ignore_case", ckom.ContainsIgnoreCase(value, term), func(s, term string) bool {
					return strings.Contains(strings.ToLower(s), strings.ToLower(term))
				}},
				{"starts_with", ckom.StartsWith(value, term), strings.HasPrefix},
				{"ends_with", ckom.EndsWith(value, term), strings.HasSuffix},
				{"equal", ckom.Eq(value, term), func(s, term string) bool { return s == term }},
			} {
				want := slices.DeleteFunc(slices.Clone(fixtures), func(s string) bool { return !check.match(s, term) })
				got, err := base.Where(check.predicate).Select1(value).All(ctx, client)
				if err != nil || !slices.Equal(got, want) {
					t.Errorf("%s(%q) = %q, want %q (error: %v)", check.name, term, got, want, err)
				}
			}
			t.Run(fmt.Sprintf("format_%q", term), func(t *testing.T) {
				rows, err := client.RawQueryFragment(t.Context(), cksql.Format(
					"SELECT value FROM ? WHERE position(value, ?) > 0 ORDER BY id", table, term))
				rwr_ok(t, err)
				defer rows.Close()
				var got []string
				for rows.Next() {
					var s string
					rwr_ok(t, rows.ScanRow(&s))
					got = append(got, s)
				}
				rwr_ok(t, rows.Err())
				want := slices.DeleteFunc(slices.Clone(fixtures), func(s string) bool { return !strings.Contains(s, term) })
				if !slices.Equal(got, want) {
					t.Errorf("bound position(%q) = %q, want %q", term, got, want)
				}
			})
		}
	})
}

type rwr_wideColumn interface {
	ckom.WriteColumn
	ckom.AnyExpr
}

type rwr_wideRow struct {
	C00 uint64                `db:"c00"`
	C01 int32                 `db:"c01"`
	C02 string                `db:"c02"`
	C03 cktype.Decimal        `db:"c03"`
	C04 cktype.DateTime64     `db:"c04"`
	C05 string                `db:"c05"`
	C06 cktype.Option[string] `db:"c06"`
	C07 []uint16              `db:"c07"`
	C08 uint64                `db:"c08"`
	C09 int32                 `db:"c09"`
	C10 string                `db:"c10"`
	C11 cktype.Decimal        `db:"c11"`
	C12 cktype.DateTime64     `db:"c12"`
	C13 string                `db:"c13"`
	C14 cktype.Option[string] `db:"c14"`
	C15 []uint16              `db:"c15"`
	C16 uint64                `db:"c16"`
	C17 int32                 `db:"c17"`
	C18 string                `db:"c18"`
	C19 cktype.Decimal        `db:"c19"`
	C20 cktype.DateTime64     `db:"c20"`
	C21 string                `db:"c21"`
	C22 cktype.Option[string] `db:"c22"`
	C23 []uint16              `db:"c23"`
	C24 uint64                `db:"c24"`
	C25 int32                 `db:"c25"`
	C26 string                `db:"c26"`
	C27 cktype.Decimal        `db:"c27"`
	C28 cktype.DateTime64     `db:"c28"`
	C29 string                `db:"c29"`
	C30 cktype.Option[string] `db:"c30"`
	C31 []uint16              `db:"c31"`
	C32 uint64                `db:"c32"`
	C33 int32                 `db:"c33"`
	C34 string                `db:"c34"`
	C35 cktype.Decimal        `db:"c35"`
	C36 cktype.DateTime64     `db:"c36"`
	C37 string                `db:"c37"`
	C38 cktype.Option[string] `db:"c38"`
	C39 []uint16              `db:"c39"`
	C40 uint64                `db:"c40"`
	C41 int32                 `db:"c41"`
	C42 string                `db:"c42"`
	C43 cktype.Decimal        `db:"c43"`
	C44 cktype.DateTime64     `db:"c44"`
	C45 string                `db:"c45"`
	C46 cktype.Option[string] `db:"c46"`
	C47 []uint16              `db:"c47"`
	C48 uint64                `db:"c48"`
	C49 int32                 `db:"c49"`
	C50 string                `db:"c50"`
	C51 cktype.Decimal        `db:"c51"`
	C52 cktype.DateTime64     `db:"c52"`
	C53 string                `db:"c53"`
	C54 cktype.Option[string] `db:"c54"`
	C55 []uint16              `db:"c55"`
	C56 uint64                `db:"c56"`
	C57 int32                 `db:"c57"`
	C58 string                `db:"c58"`
	C59 cktype.Decimal        `db:"c59"`
	C60 cktype.DateTime64     `db:"c60"`
	C61 string                `db:"c61"`
	C62 cktype.Option[string] `db:"c62"`
	C63 []uint16              `db:"c63"`
	C64 uint64                `db:"c64"`
	C65 int32                 `db:"c65"`
	C66 string                `db:"c66"`
	C67 cktype.Decimal        `db:"c67"`
	C68 cktype.DateTime64     `db:"c68"`
	C69 string                `db:"c69"`
	C70 cktype.Option[string] `db:"c70"`
	C71 []uint16              `db:"c71"`
	C72 uint64                `db:"c72"`
	C73 int32                 `db:"c73"`
	C74 string                `db:"c74"`
	C75 cktype.Decimal        `db:"c75"`
	C76 cktype.DateTime64     `db:"c76"`
	C77 string                `db:"c77"`
	C78 cktype.Option[string] `db:"c78"`
	C79 []uint16              `db:"c79"`
	C80 uint64                `db:"c80"`
	C81 int32                 `db:"c81"`
	C82 string                `db:"c82"`
	C83 cktype.Decimal        `db:"c83"`
	C84 cktype.DateTime64     `db:"c84"`
	C85 string                `db:"c85"`
	C86 cktype.Option[string] `db:"c86"`
	C87 []uint16              `db:"c87"`
	C88 uint64                `db:"c88"`
	C89 int32                 `db:"c89"`
	C90 string                `db:"c90"`
	C91 cktype.Decimal        `db:"c91"`
	C92 cktype.DateTime64     `db:"c92"`
	C93 string                `db:"c93"`
	C94 cktype.Option[string] `db:"c94"`
	C95 []uint16              `db:"c95"`
	C96 uint64                `db:"c96"`
	C97 int32                 `db:"c97"`
	C98 string                `db:"c98"`
	C99 cktype.Decimal        `db:"c99"`
}

func TestRealWorld46_EmptyResultMetadataAnd100ColumnWideTable(t *testing.T) {
	rwr_both(t, "wide_table", func(t *testing.T, protocol ckom.Protocol, db string, _ *ckom.Client) {
		client := openClient(t, baseConfig(protocol, db))
		ctx := t.Context()
		builder := ckom.NewTableBuilder("wide_table", ckom.NewMergeTree())
		var schema [100]ckom.ColumnMeta
		projections := make([]ckom.AnyExpr, len(schema))
		for i := range schema {
			name := fmt.Sprintf("c%02d", i)
			var column rwr_wideColumn
			switch i % 8 {
			case 0:
				column = addColumn(builder, name, ckom.UInt64())
			case 1:
				column = addColumn(builder, name, ckom.Int32())
			case 2:
				column = addColumn(builder, name, ckom.String())
			case 3:
				column = addColumn(builder, name, ckom.Decimal(18, 4))
			case 4:
				column = addColumn(builder, name, ckom.DateTime64(3, "UTC"))
			case 5:
				column = addColumn(builder, name, ckom.LowCardinality(ckom.String()))
			case 6:
				column = addColumn(builder, name, ckom.Nullable(ckom.String()))
			case 7:
				column = addColumn(builder, name, ckom.Array(ckom.UInt16()))
			}
			schema[i] = ckom.ColumnMeta{Name: name, Type: column.TypeInfo()}
			projections[i] = column
		}
		table := builder.Build(ckom.TableOptions{OrderBy: projections[:1]})
		rwr_ok(t, client.CreateTable(ctx, table))

		checkMetadata := func(cols []ckom.ColumnMeta) {
			t.Helper()
			if len(cols) != len(schema) {
				t.Fatalf("received %d columns, want %d", len(cols), len(schema))
			}
			for i, want := range schema {
				got := cols[i]
				if got.Name != want.Name || !got.Type.Equal(want.Type) {
					t.Errorf("column %d = %s %s, want %s %s", i, got.Name, got.Type, want.Name, want.Type)
				}
			}
		}
		emptySQL := "SELECT * FROM " + table.Name() + " WHERE 1 = 0"
		cols, err := client.QueryColumnMetadata(ctx, emptySQL)
		rwr_ok(t, err)
		checkMetadata(cols)
		empty, err := client.QueryRaw(ctx, emptySQL)
		rwr_ok(t, err)
		defer empty.Close()
		checkMetadata(empty.Columns())
		if empty.Next() || empty.Err() != nil {
			t.Fatalf("empty raw query returned a row or error: %v", empty.Err())
		}
		typed := ckom.From(table).Where(cksql.Bool(cksql.Raw("1 = 0"))).ScanStructs[rwr_wideRow](projections...)
		compiled, err := typed.ToSQL()
		rwr_ok(t, err)
		var projected []ckom.ColumnMeta
		for _, projection := range compiled.Metadata.Projections {
			projected = append(projected, ckom.ColumnMeta{Name: projection.Key, Type: projection.Type})
		}
		checkMetadata(projected)
		noRows, err := typed.All(ctx, client)
		if err != nil || len(noRows) != 0 {
			t.Fatalf("empty struct query returned %d rows: %v", len(noRows), err)
		}

		const rowCount = 5
		var fixtures [rowCount][]any
		for row := range fixtures {
			for i := range schema {
				n := row*100 + i
				label := fmt.Sprintf("row-%d-column-%d", row, i)
				var value any
				switch i % 8 {
				case 0:
					value = uint64(1<<63) + uint64(n)
				case 1:
					value = int32(-n)
				case 2, 5:
					value = label
				case 3:
					d, err := cktype.NewDecimal(-123456789+int64(n), 4)
					rwr_ok(t, err)
					value = d
				case 4:
					ts, err := cktype.DateTime64FromTicks(1770000000000+int64(n), 3)
					rwr_ok(t, err)
					value = ts
				case 6:
					value = cktype.Null[string]()
					if (row+i/8)%2 != 0 {
						value = cktype.Some(label)
					}
				case 7:
					value = []uint16{uint16(n), 65535}
				}
				fixtures[row] = append(fixtures[row], value)
			}
		}
		rwr_ok(t, seedBatch(ctx, client, table, func(batch *ckom.BatchWriter) error {
			for _, values := range fixtures {
				if err := batch.AppendRow(values...); err != nil {
					return err
				}
			}
			return nil
		}))
		rows, err := client.QueryRaw(ctx, "SELECT * FROM "+table.Name()+" ORDER BY c00")
		rwr_ok(t, err)
		defer rows.Close()
		checkMetadata(rows.Columns())
		row := 0
		for rows.Next() {
			if row >= rowCount {
				t.Fatal("wide query returned more than five rows")
			}
			var decoded rwr_wideRow
			fields := reflect.ValueOf(&decoded).Elem()
			destinations := make([]any, fields.NumField())
			for i := range destinations {
				destinations[i] = fields.Field(i).Addr().Interface()
			}
			rwr_ok(t, rows.ScanRow(destinations...))
			for i, want := range fixtures[row] {
				got := fields.Field(i).Interface()
				equal := reflect.DeepEqual(got, want)
				switch want := want.(type) {
				case cktype.Decimal:
					d := got.(cktype.Decimal)
					equal = d.Scale() == want.Scale() && d.Coefficient().Cmp(want.Coefficient()) == 0
				case cktype.DateTime64:
					ts := got.(cktype.DateTime64)
					equal = ts.Precision() == want.Precision() && ts.Ticks() == want.Ticks()
				}
				if !equal {
					t.Errorf("row %d %s = %v, want %v", row, schema[i].Name, got, want)
				}
			}
			row++
		}
		rwr_ok(t, rows.Err())
		if row != rowCount {
			t.Fatalf("wide query returned %d rows, want %d", row, rowCount)
		}
	})
}

type rwr_rollupRow struct {
	service             string
	bucket              uint32
	sum, min, max, uniq uint64
}

func rwr_rollupQuery[E ckom.Engine](q ckom.Query[E], service ckom.Expr[string], bucket ckom.Expr[time.Time],
	sum, min, max, uniq ckom.Expr[uint64],
) ckom.QueryRows[rwr_rollupRow] {
	return q.GroupBy(service, bucket).OrderBy(ckom.Asc(service), ckom.Asc(bucket)).
		SelectRow(func(b *ckom.RowBinder, row *rwr_rollupRow) {
			b.Bind(service, &row.service)
			b.Bind(fn.ToUnixTimestamp(bucket), &row.bucket)
			b.Bind(ckom.As(sum, "sum_value"), &row.sum)
			b.Bind(ckom.As(min, "min_value"), &row.min)
			b.Bind(ckom.As(max, "max_value"), &row.max)
			b.Bind(ckom.As(uniq, "unique_devices"), &row.uniq)
		})
}

func TestRealWorld47_TimeSeriesDownsamplingTTLAndPartitionLifecycle(t *testing.T) {
	rwr_both(t, "metrics", func(t *testing.T, protocol ckom.Protocol, db string, _ *ckom.Client) {
		client := openClient(t, baseConfig(protocol, db))
		ctx := t.Context()
		builder := ckom.NewTableBuilder("raw_metrics", ckom.NewMergeTree())
		service := addColumn(builder, "service", ckom.String())
		ts := addColumn(builder, "ts", ckom.DateTime64(3, "UTC"))
		value := addColumn(builder, "value", ckom.UInt64())
		device := addColumn(builder, "device", ckom.UInt32())
		raw := builder.Build(ckom.TableOptions{
			OrderBy: []ckom.AnyExpr{service, ts}, PartitionBy: []ckom.AnyExpr{fn.ToYYYYMMDD(ts)},
			TTL: []ckom.AnyExpr{cksql.Expr(cksql.Raw("toDateTime(ts) + INTERVAL 30 DAY"), ckom.DateTime("UTC"))},
		})
		rwr_ok(t, client.CreateTable(ctx, raw))

		type rollup struct {
			table       ckom.Table[ckom.AggregatingMergeTree]
			raw, merged ckom.QueryRows[rwr_rollupRow]
			buckets     int
		}
		var rollups []rollup
		for _, resolution := range []struct {
			name    string
			bucket  ckom.Expr[time.Time]
			buckets int
		}{
			{"1m", fn.ToDateTime(fn.ToStartOfMinute(ts), "UTC"), 16},
			{"1h", fn.ToDateTime(fn.ToStartOfHour(ts), "UTC"), 8},
		} {
			b := ckom.NewTableBuilder("metrics_"+resolution.name, ckom.NewAggregatingMergeTree())
			svc := addColumn(b, "service", ckom.String())
			bucket := addColumn(b, "bucket_"+resolution.name, ckom.DateTime("UTC"))
			sum := addColumn(b, "sum_s", ckom.AggregateFunction[uint64]("sum", ckom.UInt64()))
			minimum := addColumn(b, "min_s", ckom.AggregateFunction[uint64]("min", ckom.UInt64()))
			maximum := addColumn(b, "max_s", ckom.AggregateFunction[uint64]("max", ckom.UInt64()))
			unique := addColumn(b, "uniq_s", ckom.AggregateFunction[uint64]("uniq", ckom.UInt32()))
			table := b.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{svc, bucket}})
			rwr_ok(t, client.CreateTable(ctx, table))
			view := ckom.NewMaterializedView("rollup_"+resolution.name, ckom.MaterializedViewOptions{
				To: table,
				Select: ckom.From(raw).GroupBy(service, resolution.bucket).Select(service,
					ckom.As(resolution.bucket, bucket.Name()),
					ckom.As(fn.SumState[uint64](value), sum.Name()), ckom.As(fn.MinState(value), minimum.Name()),
					ckom.As(fn.MaxState(value), maximum.Name()), ckom.As(fn.UniqState(device), unique.Name())),
			})
			rwr_ok(t, client.CreateMaterializedView(ctx, view))
			rollups = append(rollups, rollup{
				table: table, buckets: resolution.buckets,
				raw: rwr_rollupQuery(ckom.From(raw), service, resolution.bucket,
					fn.Sum[uint64](value), fn.Min(value), fn.Max(value), fn.Uniq(device)),
				merged: rwr_rollupQuery(ckom.From(table), svc, bucket,
					fn.SumMerge(sum), fn.MinMerge(minimum), fn.MaxMerge(maximum), fn.UniqMerge(unique)),
			})
		}
		var serverNow time.Time
		rwr_ok(t, scanOne(ctx, client, cksql.Raw("SELECT now('UTC')"), &serverNow))
		today := serverNow.UTC().Truncate(24 * time.Hour)
		days := []time.Time{today.AddDate(0, 0, -1), today}
		const seconds = 180
		for parity := range 2 {
			rwr_ok(t, seedBatch(ctx, client, raw, func(batch *ckom.BatchWriter) error {
				for day, date := range days {
					for serviceID, name := range []string{"api", "worker"} {
						for second := parity; second < seconds; second += 2 {
							at := date.Add(58*time.Minute + time.Duration(30+second)*time.Second)
							stamp, err := cktype.NewDateTime64(at, 3)
							if err != nil {
								return err
							}
							n := uint64(day*10000 + serviceID*1000 + second)
							if err := batch.AppendRow(name, stamp, n, uint32((second/2)%19)); err != nil {
								return err
							}
						}
					}
				}
				return nil
			}))
		}
		for _, rollup := range rollups {
			want, err := rollup.raw.All(ctx, client)
			rwr_ok(t, err)
			if len(want) != rollup.buckets {
				t.Fatalf("%s raw buckets = %d, want %d", rollup.table.Name(), len(want), rollup.buckets)
			}
			for _, phase := range []string{"before FINAL", "after FINAL"} {
				if phase == "after FINAL" {
					rwr_ok(t, client.ExecFragment(ctx, cksql.Format("OPTIMIZE TABLE ? FINAL", rollup.table)))
				}
				got, err := rollup.merged.All(ctx, client)
				if err != nil || !slices.Equal(got, want) {
					t.Errorf("%s %s: got %+v, want %+v (error: %v)", rollup.table.Name(), phase, got, want, err)
				}
			}
		}

		partitions := []string{days[0].Format("20060102"), days[1].Format("20060102")}
		checkPartitions := func(wantA, wantB uint64) {
			t.Helper()
			for i, want := range []uint64{wantA, wantB} {
				var got uint64
				rwr_ok(t, scanOne(ctx, client, cksql.Format("SELECT count() FROM ? WHERE toString(toYYYYMMDD(ts)) = ?",
					raw, partitions[i]), &got))
				if got != want {
					t.Errorf("partition %s count = %d, want %d", partitions[i], got, want)
				}
			}
		}
		checkPartitions(2*seconds, 2*seconds)
		rwr_ok(t, client.ExecFragment(ctx, cksql.Format("ALTER TABLE ? DETACH PARTITION ID ?", raw, partitions[0])))
		checkPartitions(0, 2*seconds)
		rwr_ok(t, client.ExecFragment(ctx, cksql.Format("ALTER TABLE ? ATTACH PARTITION ID ?", raw, partitions[0])))
		checkPartitions(2*seconds, 2*seconds)
		rwr_ok(t, client.ExecFragment(ctx, cksql.Format("ALTER TABLE ? DROP PARTITION ID ?", raw, partitions[1])))
		checkPartitions(2*seconds, 0)
		var detached uint64
		rwr_ok(t, scanOne(ctx, client, cksql.Format(
			"SELECT count() FROM system.detached_parts WHERE database = ? AND table = ? AND partition_id = ?",
			db, raw.Name(), partitions[1]), &detached))
		if detached != 0 {
			t.Errorf("DROP left %d detached parts for partition %s", detached, partitions[1])
		}
	})
}

func TestRealWorld48_FullSaaSMultiTenantBillingWorkload(t *testing.T) {
	rwr_both(t, "billing", func(t *testing.T, protocol ckom.Protocol, db string, _ *ckom.Client) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		client := openClient(t, baseConfig(protocol, db), func(cfg *ckom.Config) {
			cfg.Settings["async_insert"] = 0
			cfg.Pool = ckom.PoolConfig{MaxOpenConns: 8, MaxIdleConns: 8, MaxConnsPerHost: 8}
		})
		builder := ckom.NewTableBuilder("ledger", ckom.NewReplacingMergeTree("version", "is_deleted"))
		tenant := addColumn(builder, "tenant_id", ckom.LowCardinality(ckom.String()))
		invoice := addColumn(builder, "invoice_id", ckom.UInt64())
		line := addColumn(builder, "line_id", ckom.UInt32())
		amount := addColumn(builder, "amount", ckom.Decimal(38, 9))
		version := addColumn(builder, "version", ckom.UInt64())
		deleted := addColumn(builder, "is_deleted", ckom.UInt8())
		updated := addColumn(builder, "updated_at", ckom.DateTime64(3, "UTC"))
		ledger := builder.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{tenant, invoice, line}})
		rwr_ok(t, client.CreateTable(ctx, ledger))
		query := ckom.Final(ckom.From(ledger)).Where(ckom.Eq(deleted, 0)).GroupBy(tenant).
			WithTotals().OrderBy(ckom.Asc(tenant)).Select2(tenant, fn.SumDecimal(amount))

		const tenantCount, linesPerInvoice = 4, 12
		type entry struct {
			original, amended cktype.Decimal
			tombstone         bool
		}
		var entries [tenantCount][linesPerInvoice]entry
		var names [tenantCount]string
		var expected [tenantCount]big.Int
		var grand big.Int
		unit := new(big.Int).Exp(big.NewInt(10), big.NewInt(23), nil)
		for i := range entries {
			names[i] = fmt.Sprintf("tenant-%d", i+1)
			for j := range entries[i] {
				coef := new(big.Int).Mul(unit, big.NewInt(int64((i+1)*(j+1))))
				coef.Add(coef, big.NewInt(int64(j+1)))
				original, err := cktype.DecimalFromBigInt(coef, 9)
				rwr_ok(t, err)
				e := entry{original: original, tombstone: j%5 == 0}
				if j%2 == 0 {
					coef.Neg(coef)
					coef.Add(coef, big.NewInt(int64(i+j+1)))
					e.amended, err = cktype.DecimalFromBigInt(coef, 9)
					rwr_ok(t, err)
				}
				entries[i][j] = e
				if !e.tombstone {
					expected[i].Add(&expected[i], coef)
				}
			}
			grand.Add(&grand, &expected[i])
		}
		var stamps [3]cktype.DateTime64
		for i := range stamps {
			stamp, err := cktype.NewDateTime64(time.Unix(1770000000, int64(i)*int64(time.Millisecond)), 3)
			rwr_ok(t, err)
			stamps[i] = stamp
		}

		var wg sync.WaitGroup
		start := make(chan struct{})
		firstInsert := make(chan struct{})
		signalFirstInsert := sync.OnceFunc(func() { close(firstInsert) })
		var readersReady sync.WaitGroup
		readersReady.Add(3)
		for i, name := range names {
			wg.Go(func() {
				<-start
				invoiceID := uint64(i + 1)
				initialErr := seedBatch(ctx, client, ledger, func(batch *ckom.BatchWriter) error {
					for j, e := range entries[i] {
						if err := batch.AppendRow(name, invoiceID, uint32(j+1), e.original, uint64(1), uint8(0), stamps[0]); err != nil {
							return err
						}
					}
					return nil
				})
				signalFirstInsert()
				if initialErr != nil {
					t.Errorf("%s initial lines: %v", name, initialErr)
					return
				}
				readersReady.Wait()
				if err := seedBatch(ctx, client, ledger, func(batch *ckom.BatchWriter) error {
					for j := 0; j < linesPerInvoice; j += 2 {
						e := entries[i][j]
						if err := batch.AppendRow(name, invoiceID, uint32(j+1), e.amended, uint64(2), uint8(0), stamps[1]); err != nil {
							return err
						}
					}
					return nil
				}); err != nil {
					t.Errorf("%s amendments: %v", name, err)
					return
				}
				tombstones := ckom.Insert(ledger)
				for j, e := range entries[i] {
					if e.tombstone {
						tombstones = tombstones.Values(ckom.Value(tenant, name), ckom.Value(invoice, invoiceID),
							ckom.Value(line, uint32(j+1)), ckom.Value(amount, e.original), ckom.Value(version, 3),
							ckom.Value(deleted, 1), ckom.Value(updated, stamps[2]))
					}
				}
				if err := tombstones.Exec(ctx, client); err != nil {
					t.Errorf("%s tombstones: %v", name, err)
				}
			})
		}
		for reader := range 3 {
			wg.Go(func() {
				<-start
				<-firstInsert
				readersReady.Done()
				for iteration := range 8 {
					snapshot, err := query.AllWithTotals(ctx, client)
					if err != nil || !snapshot.HasTotals || len(snapshot.Rows) == 0 {
						t.Errorf("reader %d iteration %d returned %d rows, totals=%t (error: %v)",
							reader, iteration, len(snapshot.Rows), snapshot.HasTotals, err)
						return
					}
					var sum big.Int
					var prior string
					for _, row := range snapshot.Rows {
						if !slices.Contains(names[:], row.V1) || row.V1 <= prior || row.V2.Scale() != 9 {
							t.Errorf("reader %d iteration %d got an invalid tenant row: %+v", reader, iteration, row)
						}
						prior = row.V1
						sum.Add(&sum, row.V2.Coefficient())
					}
					if snapshot.Totals.V2.Scale() != 9 || snapshot.Totals.V2.Coefficient().Cmp(&sum) != 0 {
						t.Errorf("reader %d iteration %d totals = %s, want coefficient %s at scale 9",
							reader, iteration, snapshot.Totals.V2, &sum)
					}
				}
			})
		}
		close(start)
		wg.Wait()

		result, err := query.AllWithTotals(ctx, client)
		rwr_ok(t, err)
		if len(result.Rows) != tenantCount || !result.HasTotals {
			t.Fatalf("final billing report has %d tenants, totals=%t", len(result.Rows), result.HasTotals)
		}
		for i, row := range result.Rows {
			if row.V1 != names[i] || row.V2.Scale() != 9 || row.V2.Coefficient().Cmp(&expected[i]) != 0 {
				t.Errorf("tenant row %d = %s %s, want %s coefficient %s at scale 9",
					i, row.V1, row.V2, names[i], &expected[i])
			}
		}
		if result.Totals.V1 != "" || result.Totals.V2.Scale() != 9 || result.Totals.V2.Coefficient().Cmp(&grand) != 0 {
			t.Errorf("grand total = %+v, want coefficient %s at scale 9", result.Totals, &grand)
		}
	})
}
