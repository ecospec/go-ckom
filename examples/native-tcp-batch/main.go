// Native TCP streams successive insert blocks and scans the acknowledged rows.
package main

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/fn"
)

var (
	readingsBuilder = ckom.NewTableBuilder("ckom_example_native_readings", ckom.NewMergeTree())
	readingID       = ckom.AddColumn(readingsBuilder, ckom.Column("id", ckom.UInt64()))
	readingUnits    = ckom.AddColumn(readingsBuilder, ckom.Column("units", ckom.UInt64()))
	readings        = readingsBuilder.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{readingID}})
)

type reading struct {
	ID    uint64 `db:"id" json:"id"`
	Units uint64 `db:"units" json:"units"`
}

func expectedReadings() []reading {
	return []reading{{1, 10}, {2, 20}, {3, 30}, {4, 40}, {5, 50}}
}

func readingQuery() ckom.QueryRows[reading] {
	return ckom.From(readings).Where(ckom.Gte(readingID, 1)).OrderBy(ckom.Asc(readingID)).
		ScanStructs[reading](readingID, readingUnits)
}

func streamInsert(ctx context.Context, client *ckom.Client) (err error) {
	batch, err := ckom.Batch(ctx, client, readings)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, batch.Abort(ctx)) }()
	for _, chunk := range []struct{ ids, units []uint64 }{
		{[]uint64{1, 2}, []uint64{10, 20}},
		{[]uint64{3, 4}, []uint64{30, 40}},
	} {
		if err := errors.Join(ckom.AppendColumn(batch, readingID, chunk.ids), ckom.AppendColumn(batch, readingUnits, chunk.units)); err != nil {
			return err
		}
		if err := batch.Flush(ctx); err != nil {
			return err
		}
	}
	return batch.Send(ctx)
}

func atomicInsert(ctx context.Context, client *ckom.Client) (err error) {
	batch, err := ckom.NewTypedBatch(ctx, client, readings)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, batch.Abort(ctx)) }()
	id, err := ckom.BindBatchColumn(batch, readingID)
	if err != nil {
		return err
	}
	units, err := ckom.BindBatchColumn(batch, readingUnits)
	if err != nil {
		return err
	}

	partial := batch.Checkpoint()
	if err := id.Append(99); err != nil {
		return err
	}
	if err := batch.CommitRow(partial); err == nil {
		return errors.New("partial row unexpectedly committed")
	}
	if err := batch.Rollback(partial); err != nil {
		return err
	}

	row := batch.Checkpoint()
	if err := errors.Join(id.Append(5), units.Append(50)); err != nil {
		return errors.Join(err, batch.Rollback(row))
	}
	if err := batch.CommitRow(row); err != nil {
		return errors.Join(err, batch.Rollback(row))
	}
	return batch.Send(ctx)
}

func run(ctx context.Context, client *ckom.Client) (err error) {
	if err := client.CreateTable(ctx, readings); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		err = errors.Join(err, client.DropTable(cleanup, readings, ckom.DropOptions{Sync: true}))
	}()
	if err := streamInsert(ctx, client); err != nil {
		return fmt.Errorf("stream insert: %w", err)
	}
	if err := atomicInsert(ctx, client); err != nil {
		return fmt.Errorf("atomic insert: %w", err)
	}

	var got []reading
	for row, err := range readingQuery().Stream(ctx, client, ckom.WithExecSettings(ckom.Settings{"max_block_size": 2})) {
		if err != nil {
			return err
		}
		got = append(got, row)
	}
	if want := expectedReadings(); !slices.Equal(got, want) {
		return fmt.Errorf("streamed rows = %v, want %v", got, want)
	}

	totals, err := ckom.From(readings).Select2(fn.Count(), fn.Sum[uint64](readingUnits)).One(ctx, client)
	if err != nil {
		return err
	}
	if totals.V1 != 5 || totals.V2 != 150 {
		return fmt.Errorf("count = %d, sum = %d, want 5 and 150", totals.V1, totals.V2)
	}
	return nil
}

func main() {
	captureJSON := flag.Bool("capture-json", false, "print deterministic SQL capture without a server")
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if *captureJSON {
		payload, err := capture(ctx)
		if err != nil {
			log.Fatal(err)
		}
		if err := printJSON(payload); err != nil {
			log.Fatal(err)
		}
		return
	}

	cfg := ckom.Config{
		Addrs:    []string{cmp.Or(os.Getenv("CKOM_NATIVE_ADDR"), "localhost:9000")},
		Database: os.Getenv("CKOM_DATABASE"),
		Auth:     ckom.Auth{Username: os.Getenv("CKOM_USER"), Password: os.Getenv("CKOM_PASSWORD")},
	}
	tr, err := ckom.NewNativeTransport(cfg)
	if err != nil {
		log.Fatal(err)
	}
	ckom.WithTransport(tr)(&cfg)
	ckom.WithProtocol(ckom.ProtocolNative)(&cfg)
	client, err := ckom.Open(cfg)
	if err != nil {
		log.Fatal(errors.Join(err, tr.(io.Closer).Close()))
	}
	if err := errors.Join(run(ctx, client), client.Close()); err != nil {
		log.Fatal(err)
	}
	if err := printJSON(map[string]any{"rows": expectedReadings(), "count": 5, "sum": 150}); err != nil {
		log.Fatal(err)
	}
}

type capturePayload struct {
	Name       string             `json:"name"`
	Title      string             `json:"title"`
	Transport  string             `json:"transport"`
	Statements []captureStatement `json:"statements"`
}

type captureStatement struct {
	Label    string         `json:"label"`
	SQL      string         `json:"sql"`
	Params   map[string]any `json:"params"`
	Settings ckom.Settings  `json:"settings"`
	Format   string         `json:"format"`
}

func printJSON(value any) error {
	data, err := json.Marshal(value, json.Deterministic(true), jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(data))
	return err
}

func capture(ctx context.Context) (capturePayload, error) {
	payload := capturePayload{Name: "native-tcp-batch", Title: "Streaming and row-atomic Native batches", Transport: "native"}
	recording := ckom.NewRecordingTransport(&stubNativeTransport{})
	client, err := ckom.Open(ckom.Config{Protocol: ckom.ProtocolNative, Transport: recording})
	if err != nil {
		return payload, err
	}
	if err := errors.Join(run(ctx, client), client.Close()); err != nil {
		return payload, err
	}
	query, err := readingQuery().ToSQL()
	if err != nil {
		return payload, err
	}
	requests := recording.Requests()
	labels := []string{"create readings", "stream column blocks", "insert an atomic row", "stream readings", "read totals", "drop readings"}
	if len(requests) != len(labels) || requests[3].SQL != query.Statement {
		return payload, errors.New("recorded stream does not match the compiled query")
	}
	for i, req := range requests {
		sql := req.SQL
		if req.Mode == "insert" {
			// Batch preparation records the header before Native TCP adds its format clause.
			sql += " FORMAT " + req.Format
		}
		payload.Statements = append(payload.Statements, captureStatement{labels[i], sql, req.Params, req.Settings, req.Format})
	}
	return payload, nil
}

type stubNativeTransport struct {
	blocks [][]reading
	stream *readingStream
}

func (t *stubNativeTransport) Execute(_ context.Context, req ckom.TransportRequest) (ckom.TransportResponse, error) {
	switch req.Mode {
	case "stream":
		t.stream = &readingStream{rows: slices.Concat(t.blocks...)}
		return ckom.TransportResponse{Stream: t.stream}, nil
	case "query":
		var count, sum uint64
		for _, block := range t.blocks {
			count += uint64(len(block))
			for _, row := range block {
				sum += row.Units
			}
		}
		return ckom.TransportResponse{Rows: [][]any{{count, sum}}}, nil
	default:
		return ckom.TransportResponse{}, nil
	}
}

func (t *stubNativeTransport) PrepareBatch(context.Context, ckom.TransportRequest, []ckom.TransportColumn) (ckom.TransportBatch, error) {
	return &stubBatch{transport: t}, nil
}

type stubBatch struct {
	transport *stubNativeTransport
	blocks    [][]reading
}

func (b *stubBatch) Flush(_ context.Context, columns [][]any) error {
	if len(columns) != 2 || len(columns[0]) != len(columns[1]) {
		return fmt.Errorf("unaligned columns: %v", columns)
	}
	rows := make([]reading, len(columns[0]))
	for i := range rows {
		id, idOK := columns[0][i].(uint64)
		units, unitsOK := columns[1][i].(uint64)
		if !idOK || !unitsOK {
			return fmt.Errorf("expected UInt64 columns: %v", columns)
		}
		rows[i] = reading{id, units}
	}
	b.blocks = append(b.blocks, rows)
	return nil
}

func (b *stubBatch) Send(context.Context) error {
	b.transport.blocks = append(b.transport.blocks, b.blocks...)
	return nil
}

func (b *stubBatch) Abort(context.Context) error {
	b.blocks = nil
	return nil
}

type readingStream struct {
	rows   []reading
	next   int
	closed bool
}

func (s *readingStream) Columns() []ckom.TransportColumn {
	return []ckom.TransportColumn{{Name: "id", Type: readingID.TypeInfo()}, {Name: "units", Type: readingUnits.TypeInfo()}}
}

func (s *readingStream) Next() bool {
	if s.next == len(s.rows) {
		return false
	}
	s.next++
	return true
}

func (s *readingStream) Row() []any {
	row := s.rows[s.next-1]
	return []any{row.ID, row.Units}
}

func (s *readingStream) Err() error { return nil }
func (s *readingStream) Close() error {
	s.closed = true
	return nil
}
