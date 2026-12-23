// Typed columnar batch inserts and mapped reads from a MergeTree schema.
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
	"strings"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type batchDriver interface {
	ckexec.Executor
	ckexec.BatchExecutor
}

func expectedOrders() []OrdersSelectRow {
	return []OrdersSelectRow{
		{
			ID: 1, Quantity: 2, Amount: cktype.MustParseDecimal("12.30"),
			CreatedAt: time.Date(2026, time.January, 2, 3, 4, 5, 123_000_000, time.UTC),
			Channel:   "web", ChannelUpper: "WEB",
		},
		{
			ID: 2, Quantity: 4, Amount: cktype.MustParseDecimal("0.05"),
			CreatedAt: time.Date(2026, time.January, 2, 3, 4, 5, 456_000_000, time.UTC),
			Channel:   "store", ChannelUpper: "STORE",
		},
	}
}

func insertOrder(ctx context.Context, bx ckexec.BatchExecutor, row OrdersInsertRow, columns ...schema.InsertColumn) (err error) {
	inserter, err := NewOrdersBatchInserter(ctx, bx, columns...)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, inserter.Close()) }()
	if err := inserter.Append(row); err != nil {
		return err
	}
	return inserter.Commit(ctx)
}

func run(ctx context.Context, drv batchDriver) (err error) {
	ddl, err := orders.CreateDDL()
	if err != nil {
		return err
	}
	if _, err := ckexec.Run(ctx, drv, query.CompiledPlan{Statement: ddl}); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		dropPlan, dropErr := cksql.SQL("DROP TABLE IF EXISTS ? SYNC", orders).ToSQL()
		if dropErr == nil {
			_, dropErr = ckexec.Run(cleanup, drv, dropPlan)
		}
		err = errors.Join(err, dropErr)
	}()
	if err := checkSchema(ctx, drv); err != nil {
		return err
	}

	want := expectedOrders()
	// The INSERT header omits quantity for the entire first batch, so ClickHouse applies DEFAULT 2.
	if err := insertOrder(ctx, drv, OrdersInsertRow{
		ID: 1, Amount: want[0].Amount, CreatedAt: want[0].CreatedAt, Channel: "web",
	}, orders.ID, orders.Amount, orders.CreatedAt, orders.Channel); err != nil {
		return err
	}
	if err := insertOrder(ctx, drv, OrdersInsertRow{
		ID: 2, Quantity: cktype.Some(uint32(4)), Amount: want[1].Amount, CreatedAt: want[1].CreatedAt, Channel: "store",
	}); err != nil {
		return err
	}

	q := query.From(orders).
		Select(orders.ID, orders.Quantity, orders.Amount, orders.CreatedAt, orders.Channel, orders.ChannelUpper).
		OrderBy(orders.ID.Asc())
	bound, err := ckexec.QueryMapped(ctx, drv, q, OrdersRowPlan())
	if err != nil {
		return fmt.Errorf("row binder: %w", err)
	}
	scanned, err := ckexec.ScanStructs[OrdersSelectRow](ctx, drv, q)
	if err != nil {
		return fmt.Errorf("struct scan: %w", err)
	}
	for _, rows := range [][]OrdersSelectRow{bound.Rows, scanned.Rows} {
		if len(rows) != len(want) {
			return fmt.Errorf("got %d orders, want %d", len(rows), len(want))
		}
		for i, got := range rows {
			w := want[i]
			if got.ID != w.ID || got.Quantity != w.Quantity || got.Amount.String() != w.Amount.String() ||
				got.Amount.Scale() != 2 || !got.CreatedAt.Equal(w.CreatedAt) ||
				got.Channel != w.Channel || got.ChannelUpper != w.ChannelUpper {
				return fmt.Errorf("order %d = %+v, want %+v", i, got, w)
			}
		}
	}
	return nil
}

func expectedColumns() [][3]string {
	return [][3]string{
		{"id", "UInt64", ""},
		{"quantity", "UInt32", "DEFAULT"},
		{"amount", "Decimal(18,2)", ""},
		{"created_at", "DateTime64(3,'UTC')", ""},
		{"channel", "LowCardinality(String)", ""},
		{"channel_upper", "String", "MATERIALIZED"},
	}
}

type schemaColumnRow struct {
	Name        string `db:"name"`
	Type        string `db:"type"`
	DefaultKind string `db:"default_kind"`
}

func checkSchema(ctx context.Context, exec ckexec.Executor) error {
	plan, err := cksql.SQL(
		"SELECT name, type, default_kind FROM system.columns WHERE database = currentDatabase() AND table = ? ORDER BY position",
		cksql.Param(schema.String(), orders.TableName()),
	).ToSQL(query.WithTarget(exec.CompileTarget()))
	if err != nil {
		return err
	}
	res, err := ckexec.ScanPlanStructs[schemaColumnRow](ctx, exec, plan)
	if err != nil {
		return err
	}
	want := expectedColumns()
	if len(res.Rows) != len(want) {
		return fmt.Errorf("schema has %d columns, want %d", len(res.Rows), len(want))
	}
	for i, row := range res.Rows {
		got := [3]string{row.Name, strings.ReplaceAll(row.Type, " ", ""), row.DefaultKind}
		if got != want[i] {
			return fmt.Errorf("unexpected schema column %d: %v", i, got)
		}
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
	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints: []string{cmp.Or(os.Getenv("CKOM_URL"), "http://localhost:8123")},
		Database:  os.Getenv("CKOM_DATABASE"),
		Auth:      ckhttp.Auth{Username: os.Getenv("CKOM_USER"), Password: os.Getenv("CKOM_PASSWORD")},
	})
	if err != nil {
		return err
	}
	if err := errors.Join(run(ctx, client), client.Close()); err != nil {
		return err
	}
	return printJSON(map[string]any{"orders": expectedOrders()})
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
		Name:      "codegen-typed-batch",
		Title:     "Typed columnar batches and mapped reads",
		Transport: "http",
	}
	rec := &recordingOrderDriver{}
	if err := run(ctx, rec); err != nil {
		return payload, err
	}
	labels := []string{
		"create orders",
		"inspect schema",
		"insert with server default",
		"insert with explicit quantity",
		"read with RowPlan",
		"scan typed struct",
		"drop orders",
	}
	if len(rec.statements) != len(labels) {
		return payload, fmt.Errorf("captured %d requests, want %d", len(rec.statements), len(labels))
	}
	for i, stmt := range rec.statements {
		stmt.Label = labels[i]
		payload.Statements = append(payload.Statements, stmt)
	}
	return payload, nil
}

type recordingOrderDriver struct {
	statements []captureStatement
	batches    []recordedBatch
}

type recordedBatch struct {
	spec    query.InsertSpec
	columns map[int]any
}

func (d *recordingOrderDriver) Capabilities() ckexec.DriverCap {
	return ckexec.CapColumnarBatch | ckexec.CapStreaming | ckexec.CapHTTPParams
}

func (d *recordingOrderDriver) CompileTarget() query.CompileTarget { return query.DefaultTarget() }

func (d *recordingOrderDriver) ExecPlan(_ context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	d.statements = append(d.statements, statementFromPlan(plan, "", opts...))
	return ckexec.ExecSummary{}, nil
}

func (d *recordingOrderDriver) QueryBlocks(_ context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	d.statements = append(d.statements, statementFromPlan(plan, "Native", opts...))
	if strings.Contains(plan.Statement, "system.columns") {
		cols := expectedColumns()
		names := make([]string, len(cols))
		types := make([]string, len(cols))
		kinds := make([]string, len(cols))
		for i, c := range cols {
			names[i], types[i], kinds[i] = c[0], c[1], c[2]
		}
		return newSingleBlockStream(
			newMemCol("name", "String", names),
			newMemCol("type", "String", types),
			newMemCol("default_kind", "String", kinds),
		), nil
	}
	want := expectedOrders()
	ids := make([]uint64, len(want))
	qtys := make([]uint32, len(want))
	amounts := make([]cktype.Decimal, len(want))
	created := make([]time.Time, len(want))
	channels := make([]string, len(want))
	uppers := make([]string, len(want))
	for i, r := range want {
		ids[i], qtys[i], amounts[i], created[i], channels[i], uppers[i] = r.ID, r.Quantity, r.Amount, r.CreatedAt, r.Channel, r.ChannelUpper
	}
	return newSingleBlockStream(
		newMemCol("id", "UInt64", ids),
		newMemCol("quantity", "UInt32", qtys),
		newMemCol("amount", "Decimal(18, 2)", amounts),
		newMemCol("created_at", "DateTime64(3, 'UTC')", created),
		newMemCol("channel", "LowCardinality(String)", channels),
		newMemCol("channel_upper", "String", uppers),
	), nil
}

func (d *recordingOrderDriver) OpenInsert(_ context.Context, spec query.InsertSpec, opts ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	settings := settingsMap(spec.Settings, opts...)
	d.statements = append(d.statements, captureStatement{
		SQL:      spec.Statement,
		Params:   map[string]string{},
		Settings: settings,
		Format:   "Native",
	})
	return &recordingOrderSink{driver: d, spec: spec, columns: map[int]any{}}, nil
}

type recordingOrderSink struct {
	driver  *recordingOrderDriver
	spec    query.InsertSpec
	columns map[int]any
}

func (s *recordingOrderSink) AppendColumnSlice(colIdx int, slice any) error {
	s.columns[colIdx] = slice
	return nil
}

func (s *recordingOrderSink) AppendColumnTicks(int, []int64) error { return nil }
func (s *recordingOrderSink) AppendColumnBytes(int, []byte, []uint32) error {
	return nil
}
func (s *recordingOrderSink) Flush(context.Context) error { return nil }
func (s *recordingOrderSink) Reset()                      { clear(s.columns) }
func (s *recordingOrderSink) Commit(context.Context) error {
	s.driver.batches = append(s.driver.batches, recordedBatch{spec: s.spec, columns: s.columns})
	return nil
}
func (s *recordingOrderSink) Abort(context.Context) error { return nil }
func (s *recordingOrderSink) Close() error                { return nil }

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

func newMemCol[T any](name, typ string, vals []T) ckexec.ColumnData {
	return memCol[T]{info: ckexec.ColumnInfo{Name: name, Type: typ}, vals: vals}
}

func (c memCol[T]) Info() ckexec.ColumnInfo                 { return c.info }
func (c memCol[T]) Len() int                                { return len(c.vals) }
func (c memCol[T]) RawSlice() any                           { return c.vals }
func (c memCol[T]) RawTicks() ([]int64, bool)               { return nil, false }
func (c memCol[T]) RawBytes() ([]byte, []uint32, bool)      { return nil, nil, false }
func (c memCol[T]) Cell(rowIdx int) (any, error)            { return c.vals[rowIdx], nil }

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

func newSingleBlockStream(cols ...ckexec.ColumnData) ckexec.BlockStream {
	rows := 0
	if len(cols) > 0 {
		rows = cols[0].Len()
	}
	return &singleBlockStream{block: memBlock{cols: cols, rows: rows}}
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
