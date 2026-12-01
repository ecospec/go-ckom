//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
	"github.com/MunMunMiao/go-ckom/fn"
)

type nativeProto_helloConn struct {
	net.Conn
	in, out bytes.Buffer
	capture bool
	prefix  int
}

func (c *nativeProto_helloConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if c.capture {
		c.in.Write(p[:n])
	}
	return n, err
}

func (c *nativeProto_helloConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if remaining := c.prefix - c.out.Len(); c.capture && remaining > 0 {
		c.out.Write(p[:min(n, remaining)])
	}
	return n, err
}

func TestNativeProtocolHandshake(t *testing.T) {
	const application = "ckom-e2e-native"
	var hello *nativeProto_helloConn
	client := newNativeClient(t, ckom.WithApplication(application), ckom.WithDialContext(
		func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			// Capture only the client Hello prefix through its revision, before credentials.
			hello = &nativeProto_helloConn{Conn: conn, capture: true, prefix: len(application) + 7}
			return hello, nil
		}))
	ctx := t.Context()
	if err := client.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	if hello == nil {
		t.Fatal("Native ping did not dial a socket")
	}
	hello.capture = false

	readNumber := func(r *bytes.Buffer) uint64 {
		t.Helper()
		n, err := binary.ReadUvarint(r)
		if err != nil {
			t.Fatalf("read Hello integer: %v", err)
		}
		return n
	}
	readString := func(r *bytes.Buffer) string {
		t.Helper()
		n := readNumber(r)
		if n > uint64(r.Len()) {
			t.Fatal("truncated Hello string")
		}
		return string(r.Next(int(n)))
	}
	if packet, name := readNumber(&hello.out), readString(&hello.out); packet != 0 || name != application {
		t.Fatalf("client Hello packet=%d, name=%q", packet, name)
	}
	readNumber(&hello.out) // major
	readNumber(&hello.out) // minor
	clientRevision := readNumber(&hello.out)
	if packet, name := readNumber(&hello.in), readString(&hello.in); packet != 0 || name == "" {
		t.Fatalf("server Hello packet=%d, name=%q", packet, name)
	}
	major, minor := readNumber(&hello.in), readNumber(&hello.in)
	serverRevision := readNumber(&hello.in)
	if min(clientRevision, serverRevision) < 54460 {
		t.Fatalf("negotiated revision below 54460: client=%d server=%d", clientRevision, serverRevision)
	}
	zone := readString(&hello.in)
	readString(&hello.in) // display name
	patch := readNumber(&hello.in)

	var version, queryZone, user, marker string
	var revision uint64
	query := cksql.Format("SELECT version(), timezone(), currentUser(), toUInt64(revision()), ?", "native parameter")
	if err := scanOne(ctx, client, query, &version, &queryZone, &user, &revision, &marker); err != nil {
		t.Fatal(err)
	}
	helloVersion := fmt.Sprintf("%d.%d.%d", major, minor, patch)
	if (version != helloVersion && !strings.HasPrefix(version, helloVersion+".")) ||
		version != e2eCapabilities.Version || zone == "" || zone != queryZone || revision != serverRevision ||
		user != os.Getenv("CKOM_E2E_USER") || marker != "native parameter" {
		t.Fatalf("Hello version=%s timezone=%s revision=%d; SQL version=%s timezone=%s revision=%d user=%s marker=%q",
			helloVersion, zone, serverRevision, version, queryZone, revision, user, marker)
	}
}

type nativeProto_frameConn struct {
	net.Conn
	sizes []uint32
}

func (c *nativeProto_frameConn) Write(p []byte) (int, error) {
	// A frame has a 16-byte checksum and a 9-byte header starting with the LZ4 method.
	if len(p) >= 25 && p[16] == 0x82 && uint64(binary.LittleEndian.Uint32(p[17:21])) == uint64(len(p)-16) {
		c.sizes = append(c.sizes, binary.LittleEndian.Uint32(p[21:25]))
	}
	return c.Conn.Write(p)
}

func TestNativeProtocolLZ4ChunkBoundaries(t *testing.T) {
	const mib = 1 << 20
	var wireConn *nativeProto_frameConn
	client := newNativeClient(t, ckom.WithCompression(ckom.CompressionLZ4), func(cfg *ckom.Config) {
		cfg.Settings["async_insert"] = 0
		cfg.Settings["network_compression_method"] = "LZ4"
		cfg.Settings["max_compress_block_size"] = mib
		cfg.Pool.MaxOpenConns, cfg.Pool.MaxIdleConns = 1, 1
		cfg.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			wireConn = &nativeProto_frameConn{Conn: conn}
			return wireConn, nil
		}
	})
	ctx := t.Context()
	name := uniqueTempName("native_proto_chunks")
	builder := ckom.NewTableBuilder(name, ckom.NewMergeTree())
	id := addColumn(builder, "id", ckom.UInt8())
	body := addColumn(builder, "body", ckom.String())
	items := addColumn(builder, "items", ckom.Array(ckom.UInt8()))
	table := builder.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}})
	nativeProto_createTable(t, client, table)
	checkFrames := func(size int) {
		t.Helper()
		frames := wireConn.sizes
		var total int
		for _, n := range frames {
			total += int(n)
		}
		if len(frames) < 2 || slices.Max(frames) != mib || total < 2*size {
			t.Fatalf("LZ4 frame sizes for a %d-byte string and array: %v", size, frames)
		}
	}

	sizes := []int{mib - 1, mib, mib + 1, 2*mib + 17}
	payloads := make([][]byte, len(sizes))
	random := rand.NewChaCha8([32]byte{1})
	batch, err := ckom.Batch(ctx, client, table)
	if err != nil {
		t.Fatal(err)
	}
	defer batch.Abort(ctx)
	for i, size := range sizes {
		payload := make([]byte, size)
		if _, err := io.ReadFull(random, payload); err != nil {
			t.Fatal(err)
		}
		payloads[i] = payload
		if err := batch.AppendRow(uint8(i), string(payload), payload); err != nil {
			t.Fatalf("append %d-byte row: %v", size, err)
		}
		wireConn.sizes = wireConn.sizes[:0]
		if i < len(sizes)-1 {
			if err := batch.Flush(ctx); err != nil {
				t.Fatalf("flush %d-byte row: %v", size, err)
			}
			if batch.Rows() != 0 {
				t.Fatal("Flush left rows staged")
			}
		} else if err := batch.Send(ctx); err != nil {
			t.Fatal(err)
		}
		checkFrames(size)
	}

	i := 0
	query := ckom.From(table).OrderBy(ckom.Asc(id)).Select3(id, body, items)
	for row, err := range query.Stream(ctx, client) {
		if err != nil {
			t.Fatal(err)
		}
		if i >= len(payloads) || row.V1 != uint8(i) || row.V2 != string(payloads[i]) || !bytes.Equal(row.V3, payloads[i]) {
			t.Fatalf("chunk round trip at row %d: got id=%d string bytes=%d array elements=%d", i, row.V1, len(row.V2), len(row.V3))
		}
		i++
	}
	if i != len(sizes) {
		t.Fatalf("read %d rows, want %d", i, len(sizes))
	}
}

func nativeProto_createTable[E ckom.Engine](t *testing.T, client *ckom.Client, table ckom.Table[E]) {
	t.Helper()
	name := table.Ref().Name
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := client.Exec(ctx, "DROP TABLE IF EXISTS "+name); err != nil {
			t.Error(err)
		}
	})
	if err := client.CreateTable(t.Context(), table); err != nil {
		t.Fatal(err)
	}
}

func TestNativeProtocolTotalsProgressAndProfile(t *testing.T) {
	client := newNativeClient(t)
	ctx := t.Context()
	id := usersTable.ID
	result, err := ckom.From(usersTable.Table).Where(ckom.Lte(id, 4)).GroupBy(id).WithTotals().
		OrderBy(ckom.Asc(id)).Select2(id, fn.Count()).AllWithTotals(ctx, client)
	want := []ckom.Row2[int32, uint64]{{V1: 1, V2: 1}, {V1: 2, V2: 1}, {V1: 3, V2: 1}, {V1: 4, V2: 1}}
	if err != nil || !slices.Equal(result.Rows, want) || !result.HasTotals || result.Totals != (ckom.Row2[int32, uint64]{V2: 4}) {
		t.Fatalf("WITH TOTALS result = %+v, error = %v", result, err)
	}
	rows, err := client.QueryRaw(ctx, "SELECT number FROM numbers(16384) ORDER BY number DESC LIMIT 3")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for _, want := range []uint64{16383, 16382, 16381} {
		var got uint64
		if !rows.Next() {
			t.Fatalf("missing row %d: %v", want, rows.Err())
		}
		if err := rows.ScanRow(&got); err != nil || got != want {
			t.Fatalf("number = %d, want %d (error: %v)", got, want, err)
		}
	}
	if rows.Next() || rows.Err() != nil {
		t.Fatalf("unexpected query tail: %v", rows.Err())
	}
	// Native Progress and ProfileInfo packets are exposed through QueryStatistics.
	stats := rows.Statistics()
	if stats.RowsRead < 3 || stats.BytesRead == 0 || stats.Elapsed <= 0 || stats.Rows != 3 {
		t.Fatalf("progress/profile statistics = %+v", stats)
	}
}

func TestNativeProtocolConcurrentQueriesAndTypedBatches(t *testing.T) {
	client := newNativeClient(t, ckom.WithPool(ckom.PoolConfig{MaxOpenConns: 3, MaxIdleConns: 3}), func(cfg *ckom.Config) {
		cfg.Settings["async_insert"] = 0
	})
	ctx := t.Context()
	name := uniqueTempName("native_proto_concurrent")
	builder := ckom.NewTableBuilder(name, ckom.NewMergeTree())
	id := addColumn(builder, "id", ckom.UInt64())
	table := builder.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}})
	nativeProto_createTable(t, client, table)

	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			<-start
			want := uint64(i)
			var got uint64
			if err := scanOne(ctx, client, cksql.Format("SELECT ?", want), &got); err != nil || got != want {
				t.Errorf("worker %d read %d (error: %v)", i, got, err)
			}
		})
		wg.Go(func() {
			<-start
			batch, err := ckom.NewTypedBatch(ctx, client, table, id)
			if err != nil {
				t.Errorf("worker %d open batch: %v", i, err)
				return
			}
			defer batch.Abort(ctx)
			column, err := ckom.BindBatchColumn(batch, id)
			if err != nil {
				t.Errorf("worker %d bind batch: %v", i, err)
				return
			}
			if err := column.Append(uint64(2 * i)); err != nil {
				t.Errorf("worker %d append first block: %v", i, err)
				return
			}
			if err := batch.Flush(ctx); err != nil {
				t.Errorf("worker %d flush: %v", i, err)
				return
			}
			if err := column.Append(uint64(2*i + 1)); err != nil {
				t.Errorf("worker %d append final block: %v", i, err)
				return
			}
			if err := batch.Send(ctx); err != nil {
				t.Errorf("worker %d send: %v", i, err)
			}
		})
	}
	close(start)
	wg.Wait()

	ids, err := ckom.From(table).OrderBy(ckom.Asc(id)).Select1(id).All(ctx, client)
	if err != nil || len(ids) != 2*workers {
		t.Fatalf("concurrent write IDs = %v (error: %v)", ids, err)
	}
	for i, got := range ids {
		if got != uint64(i) {
			t.Fatalf("concurrent write IDs = %v", ids)
		}
	}
}

func TestNativeProtocolCancelInFlight(t *testing.T) {
	client := newNativeClient(t, ckom.WithPool(ckom.PoolConfig{MaxOpenConns: 1, MaxIdleConns: 1}))
	observer := newNativeClient(t)
	queryID := uniqueTempName("native_proto_cancel")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rows, err := client.QueryRaw(ctx, "SELECT sum(number + sleepEachRow(0.001)) FROM numbers(100000)",
		ckom.WithQueryID(queryID), ckom.WithExecSettings(ckom.Settings{"max_block_size": 1000, "max_threads": 1}))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	probeCtx, stopProbe := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopProbe()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		var running uint64
		query := cksql.Format("SELECT count() FROM system.processes WHERE query_id = ?", queryID)
		if err := scanOne(probeCtx, observer, query, &running); err != nil {
			t.Fatalf("observe running query: %v", err)
		}
		if running == 1 {
			break
		}
		select {
		case <-probeCtx.Done():
			t.Fatalf("query %s never appeared in system.processes", queryID)
		case <-tick.C:
		}
	}
	cancel()
	if rows.Next() {
		t.Fatal("canceled query returned a row")
	}
	err = rows.Err()
	aborted, ok := errors.AsType[*ckom.Error](err)
	if !ok || aborted.Kind != ckom.ErrorKindAborted || aborted.QueryID != queryID || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled query returned %v", err)
	}
	followUp, stopFollowUp := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopFollowUp()
	if err := checkConnection(followUp, client); err != nil {
		t.Fatalf("same Native pool after cancellation: %v", err)
	}
}

func TestNativeProtocolEndpointFailover(t *testing.T) {
	requireE2E(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unreachable := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	healthy := os.Getenv("CKOM_E2E_NATIVE_ADDR")
	var attempted []string
	client := newNativeClient(t, func(cfg *ckom.Config) {
		cfg.Addrs = []string{unreachable, healthy}
		cfg.Failover = ckom.FailoverInOrder
		cfg.Pool.MaxOpenConns, cfg.Pool.MaxIdleConns = 1, 1
		cfg.Pool.DialTimeout = 2 * time.Second
		cfg.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			attempted = append(attempted, address)
			return (&net.Dialer{}).DialContext(ctx, network, address)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := checkConnection(ctx, client); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(attempted, []string{unreachable, healthy}) {
		t.Fatalf("Native dial order = %v, want [%s %s]", attempted, unreachable, healthy)
	}
}
