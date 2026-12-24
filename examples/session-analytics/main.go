// Command session-analytics demonstrates chgo pooled sessions, LIFO temporary
// tables, and columnar ReadBlocks.
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/chpool"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/chgo"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type stageTable struct {
	schema.Table[stageTable, schema.CapPlain]
	ID    schema.Col[uint64]
	Score schema.Col[int64]
}

var stage = schema.DefineTemporary("tmp_stage_scores", func(t *stageTable, d *schema.Def[schema.CapPlain]) {
	t.ID, t.Score = d.Col("id", schema.UInt64()), d.Col("score", schema.Int64())
	d.Engine(schema.Memory())
})

func runSession(ctx context.Context, drv ckexec.SessionExecutor) (int64, error) {
	return ckexec.RunInSession(ctx, drv, func(ctx context.Context, s *ckexec.Session) (int64, error) {
		if err := s.CreateTemporaryTable(ctx, stage); err != nil {
			return 0, err
		}
		spec, _ := query.InsertInto(stage).BatchSpec()
		ib, err := ckexec.NewInsertBlock(ctx, s, spec)
		if err != nil {
			return 0, err
		}
		defer func() { _ = ib.Close() }()
		wID, _ := ib.Col(stage.ID)
		wScore, _ := ib.Col(stage.Score)
		wID.AppendSlice([]uint64{1, 2, 3})
		wScore.AppendSlice([]int64{10, 20, 30})
		if err := ib.Commit(ctx); err != nil {
			return 0, err
		}
		var sum int64
		_, err = ckexec.ReadBlocks(ctx, s, query.From(stage).Select(stage.Score), func(blk ckexec.ColumnBlock) error {
			if scores, ok := ckexec.ColSlice(blk, stage.Score); ok {
				for _, v := range scores {
					sum += v
				}
			}
			return nil
		})
		return sum, err
	})
}

func main() {
	addr := os.Getenv("CLICKHOUSE_ADDR")
	if addr == "" {
		ddl, _ := stage.CreateDDL()
		fmt.Println(ddl)
		return
	}
	drv, err := chgo.Open(context.Background(), chpool.Options{ClientOptions: ch.Options{Address: addr}})
	if err != nil {
		log.Fatal(err)
	}
	sum, err := runSession(context.Background(), drv)
	_ = drv.Close()
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(sum)
}
