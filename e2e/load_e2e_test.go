//go:build e2e

package e2e_test

import (
	"context"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
)

const load_batchRows = 50_000

func TestLoadStreaming50K(t *testing.T) {
	load_streaming(t, load_batchRows)
}

func TestLoadStreamingMillion(t *testing.T) {
	if os.Getenv("CKOM_E2E_LOAD") != "1" {
		t.Skip("set CKOM_E2E_LOAD=1 to exercise one million rows")
	}
	load_streaming(t, 1_000_000)
}

func load_streaming(t *testing.T, total int) {
	forEachTransport(t, func(t *testing.T, protocol ckom.Protocol, _ *ckom.Client) {
		client := openClient(t, baseConfig(protocol, os.Getenv("CKOM_E2E_DATABASE")), func(cfg *ckom.Config) {
			cfg.Settings["async_insert"] = 0
			cfg.Pool.MaxOpenConns, cfg.Pool.MaxIdleConns = 1, 1
			cfg.Pool.MaxConnsPerHost = 1
		})
		ctx := t.Context()
		name := uniqueTempName("load_rows")
		builder := ckom.NewTableBuilder(name, ckom.NewMergeTree())
		id := addColumn(builder, "id", ckom.UInt64())
		table := builder.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}})
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := client.Exec(ctx, "DROP TABLE IF EXISTS "+name); err != nil {
				t.Error(err)
			}
		})
		if err := client.CreateTable(ctx, table); err != nil {
			t.Fatal(err)
		}

		var baseline, sample runtime.MemStats
		var peakHeap uint64
		checkMemory := total > load_batchRows
		if checkMemory {
			runtime.GC()
			runtime.ReadMemStats(&baseline)
			peakHeap = baseline.HeapAlloc
		}
		sampleHeap := func() {
			if checkMemory {
				runtime.ReadMemStats(&sample)
				peakHeap = max(peakHeap, sample.HeapAlloc)
			}
		}

		values := make([]uint64, 10_000)
		for offset := 0; offset < total; offset += load_batchRows {
			err := seedBatch(ctx, client, table, func(batch *ckom.BatchWriter) error {
				for start := offset; start < offset+load_batchRows; start += len(values) {
					for i := range values {
						values[i] = uint64(start + i + 1)
					}
					if err := ckom.AppendColumn(batch, id, values); err != nil {
						return err
					}
					if err := batch.Flush(ctx); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				t.Fatalf("batch at %d: %v", offset, err)
			}
			sampleHeap()
		}

		var count uint64
		if err := scanOne(ctx, client, cksql.Raw("SELECT count() FROM "+name), &count); err != nil || count != uint64(total) {
			t.Fatalf("table count = %d, want %d (error: %v)", count, total, err)
		}
		query := "SELECT id FROM " + name + " ORDER BY id"
		scan := func(limit int) (received int, last uint64) {
			t.Helper()
			rows, err := client.QueryRaw(ctx, query, ckom.WithExecFormat("Native"), ckom.WithExecSettings(ckom.Settings{"max_block_size": 4096}))
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			for rows.Next() {
				received++
				if err := rows.ScanRow(&last); err != nil || last != uint64(received) {
					t.Fatalf("row %d has id %d (error: %v)", received, last, err)
				}
				if received == limit {
					if err := rows.Close(); err != nil {
						t.Fatalf("close after %d rows: %v", received, err)
					}
					if rows.Next() {
						t.Fatal("closed stream returned another row")
					}
					break
				}
				if received%load_batchRows == 0 {
					sampleHeap()
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			return received, last
		}
		if received, last := scan(0); received != total || last != uint64(total) {
			t.Fatalf("stream count = %d, final id = %d, want %d for both", received, last, total)
		}
		if checkMemory {
			sampleHeap()
			heapGrowth := peakHeap - baseline.HeapAlloc
			t.Logf("peak sampled heap growth = %d bytes, total allocated = %d bytes", heapGrowth, sample.TotalAlloc-baseline.TotalAlloc)
			if heapGrowth > 200<<20 {
				t.Fatalf("heap grew by %d bytes, limit is 200 MiB", heapGrowth)
			}
		}

		if received, _ := scan(1_000); received != 1_000 {
			t.Fatalf("interrupted stream delivered %d rows, want 1,000", received)
		}
		followUp, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		var last uint64
		if err := scanOne(followUp, client, cksql.Raw("SELECT max(id) FROM "+name), &last); err != nil || last != uint64(total) {
			t.Fatalf("same-pool follow-up max(id) = %d, want %d (error: %v)", last, total, err)
		}
	})
}
