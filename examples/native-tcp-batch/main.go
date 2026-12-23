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

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/native"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type readingsTable struct {
	schema.Table[readingsTable, schema.CapMergeTree]
	ID    schema.Col[uint64]
	Units schema.Col[uint64]
}

var readings = schema.Define("ckom_example_native_readings", func(t *readingsTable, d *schema.Def[schema.CapMergeTree]) {
	d.Engine(schema.MergeTree())
	t.ID = d.Col("id", schema.UInt64())
	t.Units = d.Col("units", schema.UInt64())
	d.OrderBy(t.ID)
})

type nativeDriver interface {
	ckexec.Executor
	ckexec.BatchExecutor
}

type reading struct {
	ID    uint64 `db:"id" json:"id"`
	Units uint64 `db:"units" json:"units"`
}

type totalsRow struct {
	Count uint64
	Sum   uint64
}

var (
	readingRowPlan = ckexec.Bind[reading](func(b *ckexec.Binder[reading], r *reading) {
		b.Bind(readings.ID, &r.ID)
		b.Bind(readings.Units, &r.Units)
	})
	totalsRowPlan = ckexec.Bind[totalsRow](func(b *ckexec.Binder[totalsRow], r *totalsRow) {
		b.BindAt(0, &r.Count)
		b.BindAt(1, &r.Sum)
	})
)

func expectedReadings() []reading {
	return []reading{{1, 10}, {2, 20}, {3, 30}, {4, 40}, {5, 50}}
}

func readingQuery() query.Query[schema.CapMergeTree] {
	return query.From(readings).
		Select(readings.ID, readings.Units).
		Where(readings.ID.Gte(1)).
		OrderBy(readings.ID.Asc())
}

func streamInsert(ctx context.Context, bx ckexec.BatchExecutor) (err error) {
	spec, err := query.InsertInto(readings).BatchSpec()
	if err != nil {
		return err
	}
	block, err := ckexec.NewInsertBlock(ctx, bx, spec)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, block.Close()) }()

	idCol, err := block.Col(readings.ID)
	if err != nil {
		return err
	}
	unitsCol, err := block.Col(readings.Units)
	if err != nil {
		return err
	}
	for _, chunk := range []struct{ ids, units []uint64 }{
		{[]uint64{1, 2}, []uint64{10, 20}},
		{[]uint64{3, 4}, []uint64{30, 40}},
	} {
		idCol.AppendSlice(chunk.ids)
		unitsCol.AppendSlice(chunk.units)
		if err := block.Flush(ctx); err != nil {
			return err
		}
	}
	return block.Commit(ctx)
}

func atomicInsert(ctx context.Context, bx ckexec.BatchExecutor) (err error) {
	spec, err := query.InsertInto(readings).BatchSpec()
	if err != nil {
		return err
	}
	block, err := ckexec.NewInsertBlock(ctx, bx, spec)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, block.Close()) }()

	idCol, err := block.Col(readings.ID)
	if err != nil {
		return err
	}
	unitsCol, err := block.Col(readings.Units)
	if err != nil {
		return err
	}

	// Appending only one column fails alignment validation on Flush without sending a partial block.
	idCol.Append(99)
	if err := block.Flush(ctx); err == nil {
		return errors.New("partial row unexpectedly flushed")
	}
	block.Reset()

	idCol.Append(5)
	unitsCol.Append(50)
	return block.Commit(ctx)
}

func run(ctx context.Context, drv nativeDriver) (err error) {
	ddl, err := readings.CreateDDL()
	if err != nil {
		return err
	}
	if _, err := ckexec.Run(ctx, drv, query.CompiledPlan{Statement: ddl}); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		dropPlan, dropErr := cksql.SQL("DROP TABLE IF EXISTS ? SYNC", readings).ToSQL()
		if dropErr == nil {
			_, dropErr = ckexec.Run(cleanup, drv, dropPlan)
		}
		err = errors.Join(err, dropErr)
	}()
	if err := streamInsert(ctx, drv); err != nil {
		return fmt.Errorf("stream insert: %w", err)
	}
	if err := atomicInsert(ctx, drv); err != nil {
		return fmt.Errorf("atomic insert: %w", err)
	}

	var got []reading
	for row, err := range ckexec.StreamMapped(ctx, drv, readingQuery(), readingRowPlan, ckexec.WithSettings(query.Setting("max_block_size", 2))) {
		if err != nil {
			return err
		}
		got = append(got, row)
	}
	if want := expectedReadings(); !slices.Equal(got, want) {
		return fmt.Errorf("streamed rows = %v, want %v", got, want)
	}

	totalsRes, err := ckexec.QueryMapped(ctx, drv, query.From(readings).Select(expr.Count(), expr.Sum(readings.Units)), totalsRowPlan)
	if err != nil {
		return err
	}
	if len(totalsRes.Rows) != 1 || totalsRes.Rows[0].Count != 5 || totalsRes.Rows[0].Sum != 150 {
		return fmt.Errorf("totals = %+v, want count=5 and sum=150", totalsRes.Rows)
	}
	return nil
}

func main() {
	captureJSON := flag.Bool("capture-json", false, "print deterministic SQL capture without a server")
	flag.Parse()
	if err := execute(*captureJSON); err != nil {
		log.Fatal(err)
	}
}

func execute(captureJSON bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if captureJSON {
		payload, err := capture(ctx)
		if err != nil {
			return err
		}
		return printJSON(payload)
	}

	client, err := native.Open(ctx, native.Config{
		Addrs:    []string{cmp.Or(os.Getenv("CKOM_NATIVE_ADDR"), "localhost:9000")},
		Database: os.Getenv("CKOM_DATABASE"),
		Username: os.Getenv("CKOM_USER"),
		Password: os.Getenv("CKOM_PASSWORD"),
	})
	if err != nil {
		return err
	}
	if err := errors.Join(run(ctx, client), client.Close()); err != nil {
		return err
	}
	return printJSON(map[string]any{"rows": expectedReadings(), "count": 5, "sum": 150})
}

type capturePayload struct {
	Name       string             `json:"name"`
	Title      string             `json:"title"`
	Transport  string             `json:"transport"`
	Statements []captureStatement `json:"statements"`
}

type captureStatement struct {
	Label    string            `json:"label"`
	SQL      string            `json:"sql"`
	Params   map[string]string `json:"params"`
	Settings map[string]string `json:"settings"`
	Format   string            `json:"format"`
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
	payload := capturePayload{
		Name:      "native-tcp-batch",
		Title:     "Streaming and row-aligned Native batches",
		Transport: "native",
	}
	stub := &stubNativeDriver{}
	if err := run(ctx, stub); err != nil {
		return payload, err
	}
	compiled, err := readingQuery().ToSQL()
	if err != nil {
		return payload, err
	}
	labels := []string{
		"create readings",
		"stream column blocks",
		"insert an aligned row",
		"stream readings",
		"read totals",
		"drop readings",
	}
	if len(stub.statements) != len(labels) || stub.statements[3].SQL != compiled.Statement {
		return payload, errors.New("recorded stream does not match the compiled query")
	}
	for i, stmt := range stub.statements {
		stmt.Label = labels[i]
		payload.Statements = append(payload.Statements, stmt)
	}
	return payload, nil
}

type stubNativeDriver struct {
	statements []captureStatement
	blocks     [][]reading
	stream     *readingStream
}

func (d *stubNativeDriver) Capabilities() ckexec.DriverCap {
	return ckexec.CapColumnarBatch | ckexec.CapStreaming | ckexec.CapNativeParams
}

func (d *stubNativeDriver) CompileTarget() query.CompileTarget { return query.DefaultTarget() }

func (d *stubNativeDriver) ExecPlan(_ context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	d.statements = append(d.statements, statementFromPlan(plan, "", opts...))
	return ckexec.ExecSummary{}, nil
}

func (d *stubNativeDriver) QueryBlocks(_ context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	d.statements = append(d.statements, statementFromPlan(plan, "Native", opts...))
	if plan.Statement == "SELECT count(), sum(`ckom_example_native_readings`.`units`) FROM `ckom_example_native_readings`" {
		var count, sum uint64
		for _, block := range d.blocks {
			count += uint64(len(block))
			for _, row := range block {
				sum += row.Units
			}
		}
		return &singleBlockStream{
			block: memBlock{
				rows: 1,
				cols: []ckexec.ColumnData{
					memCol[uint64]{info: ckexec.ColumnInfo{Name: "count()", Type: "UInt64"}, vals: []uint64{count}},
					memCol[uint64]{info: ckexec.ColumnInfo{Name: "sum(units)", Type: "UInt64"}, vals: []uint64{sum}},
				},
			},
		}, nil
	}
	d.stream = &readingStream{rows: slices.Concat(d.blocks...)}
	return d.stream, nil
}

func (d *stubNativeDriver) OpenInsert(_ context.Context, spec query.InsertSpec, opts ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	d.statements = append(d.statements, captureStatement{
		SQL:      spec.Statement,
		Params:   map[string]string{},
		Settings: settingsMap(spec.Settings, opts...),
		Format:   "Native",
	})
	return &stubNativeSink{driver: d}, nil
}

type stubNativeSink struct {
	driver  *stubNativeDriver
	ids     []uint64
	units   []uint64
	flushed [][]reading
}

func (s *stubNativeSink) AppendColumnSlice(colIdx int, slice any) error {
	vals, ok := slice.([]uint64)
	if !ok {
		return fmt.Errorf("expected []uint64 column, got %T", slice)
	}
	copied := slices.Clone(vals)
	switch colIdx {
	case 0:
		s.ids = append(s.ids, copied...)
	case 1:
		s.units = append(s.units, copied...)
	default:
		return fmt.Errorf("unexpected column index %d", colIdx)
	}
	return nil
}

func (s *stubNativeSink) AppendColumnTicks(int, []int64) error          { return nil }
func (s *stubNativeSink) AppendColumnBytes(int, []byte, []uint32) error { return nil }

func (s *stubNativeSink) flushPending() error {
	if len(s.ids) != len(s.units) {
		return fmt.Errorf("unaligned columns: %d vs %d", len(s.ids), len(s.units))
	}
	if len(s.ids) == 0 {
		return nil
	}
	rows := make([]reading, len(s.ids))
	for i := range rows {
		rows[i] = reading{ID: s.ids[i], Units: s.units[i]}
	}
	s.flushed = append(s.flushed, rows)
	s.ids, s.units = nil, nil
	return nil
}

func (s *stubNativeSink) Flush(context.Context) error { return s.flushPending() }
func (s *stubNativeSink) Reset()                      { s.ids, s.units = nil, nil }
func (s *stubNativeSink) Commit(context.Context) error {
	if err := s.flushPending(); err != nil {
		return err
	}
	s.driver.blocks = append(s.driver.blocks, s.flushed...)
	s.flushed = nil
	return nil
}
func (s *stubNativeSink) Abort(context.Context) error {
	s.ids, s.units, s.flushed = nil, nil, nil
	return nil
}
func (s *stubNativeSink) Close() error { return nil }

func statementFromPlan(plan query.CompiledPlan, format string, opts ...ckexec.ExecOption) captureStatement {
	params := make(map[string]string, len(plan.OrderedParams))
	for _, p := range plan.OrderedParams {
		params[p.Name] = fmt.Sprint(p.Value)
	}
	settings := make(map[string]string)
	for k, v := range plan.EffectiveSettings() {
		settings[k] = fmt.Sprint(v)
	}
	cfg := ckexec.ResolveExecOptions(opts...)
	for k, v := range cfg.Settings {
		settings[k] = fmt.Sprint(v)
	}
	return captureStatement{
		SQL:      plan.Statement,
		Params:   params,
		Settings: settings,
		Format:   format,
	}
}

func settingsMap(base []query.SettingKV, opts ...ckexec.ExecOption) map[string]string {
	out := make(map[string]string, len(base))
	for _, kv := range base {
		out[kv.Key] = fmt.Sprint(kv.Value)
	}
	cfg := ckexec.ResolveExecOptions(opts...)
	for k, v := range cfg.Settings {
		out[k] = fmt.Sprint(v)
	}
	return out
}

type memCol[T any] struct {
	info ckexec.ColumnInfo
	vals []T
}

func (c memCol[T]) Info() ckexec.ColumnInfo            { return c.info }
func (c memCol[T]) Len() int                           { return len(c.vals) }
func (c memCol[T]) RawSlice() any                      { return c.vals }
func (c memCol[T]) RawTicks() ([]int64, bool)          { return nil, false }
func (c memCol[T]) RawBytes() ([]byte, []uint32, bool) { return nil, nil, false }
func (c memCol[T]) Cell(rowIdx int) (any, error)       { return c.vals[rowIdx], nil }

type memBlock struct {
	cols []ckexec.ColumnData
	rows int
}

func (b memBlock) Rows() int { return b.rows }
func (b memBlock) Columns() []ckexec.ColumnInfo {
	out := make([]ckexec.ColumnInfo, len(b.cols))
	for i, c := range b.cols {
		out[i] = c.Info()
	}
	return out
}
func (b memBlock) Column(idx int) (ckexec.ColumnData, error) { return b.cols[idx], nil }

type singleBlockStream struct {
	block memBlock
	done  bool
}

func (s *singleBlockStream) NextBlock(context.Context) (ckexec.ColumnBlock, error) {
	if s.done {
		return nil, io.EOF
	}
	s.done = true
	return s.block, nil
}
func (s *singleBlockStream) Totals() (ckexec.ColumnBlock, bool)   { return nil, false }
func (s *singleBlockStream) Extremes() (ckexec.ColumnBlock, bool) { return nil, false }
func (s *singleBlockStream) Stats() ckexec.QueryStats             { return ckexec.QueryStats{} }
func (s *singleBlockStream) Close() error                         { return nil }

type readingStream struct {
	rows   []reading
	offset int
	closed bool
}

func (s *readingStream) NextBlock(context.Context) (ckexec.ColumnBlock, error) {
	if s.offset >= len(s.rows) {
		return nil, io.EOF
	}
	end := min(s.offset+2, len(s.rows))
	chunk := s.rows[s.offset:end]
	s.offset = end
	ids := make([]uint64, len(chunk))
	units := make([]uint64, len(chunk))
	for i, r := range chunk {
		ids[i], units[i] = r.ID, r.Units
	}
	return memBlock{
		rows: len(chunk),
		cols: []ckexec.ColumnData{
			memCol[uint64]{info: ckexec.ColumnInfo{Name: "id", Type: "UInt64"}, vals: ids},
			memCol[uint64]{info: ckexec.ColumnInfo{Name: "units", Type: "UInt64"}, vals: units},
		},
	}, nil
}
func (s *readingStream) Totals() (ckexec.ColumnBlock, bool)   { return nil, false }
func (s *readingStream) Extremes() (ckexec.ColumnBlock, bool) { return nil, false }
func (s *readingStream) Stats() ckexec.QueryStats             { return ckexec.QueryStats{} }
func (s *readingStream) Close() error {
	s.closed = true
	return nil
}
