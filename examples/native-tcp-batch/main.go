// Native TCP streams successive insert blocks and scans the acknowledged rows.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

func expectedReadings() []reading { return []reading{{1, 10}, {2, 20}, {3, 30}, {4, 40}, {5, 50}} }

func readingQuery() query.Query[schema.CapMergeTree] {
	return query.From(readings).Select(readings.ID, readings.Units).Where(readings.ID.Gte(1)).OrderBy(readings.ID.Asc())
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
	// Alignment check: appending only one column fails on Flush; Reset recovers cleanly.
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
		if dropPlan, dropErr := cksql.SQL("DROP TABLE IF EXISTS ? SYNC", readings).ToSQL(); dropErr == nil {
			_, dropErr = ckexec.Run(cleanup, drv, dropPlan)
			err = errors.Join(err, dropErr)
		}
	}()
	if err := streamInsert(ctx, drv); err != nil {
		return err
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
		return fmt.Errorf("totals = %+v, want count=5 sum=150", totalsRes.Rows)
	}
	return nil
}

func main() {
	if err := runMain(); err != nil {
		log.Fatal(err)
	}
}

func runMain() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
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
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(map[string]any{"rows": expectedReadings(), "count": 5, "sum": 150})
}
