// Join session-local temporary tables through a CTE to a permanent lookup table,
// demonstrating RunInSession, DefineTemporary, CreateTemporaryTable, and LIFO cleanup.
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
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type productsTable struct {
	schema.Table[productsTable, schema.CapMergeTree]
	ProductID   schema.Col[uint64]
	ProductName schema.Col[string]
}

type stagingTable struct {
	schema.Table[stagingTable, schema.CapPlain]
	ProductID schema.Col[uint64]
	Units     schema.Col[uint32]
}

type adjustmentsTable struct {
	schema.Table[adjustmentsTable, schema.CapPlain]
	ProductID schema.Col[uint64]
	Delta     schema.Col[uint32]
}

var (
	products = schema.Define("ckom_example_session_products", func(t *productsTable, d *schema.Def[schema.CapMergeTree]) {
		d.Engine(schema.MergeTree())
		t.ProductID = d.Col("product_id", schema.UInt64())
		t.ProductName = d.Col("product_name", schema.String())
		d.OrderBy(t.ProductID)
	})
	staging = schema.DefineTemporary("ckom_example_session_staging", func(t *stagingTable, d *schema.Def[schema.CapPlain]) {
		d.Engine(schema.Memory())
		t.ProductID = d.Col("product_id", schema.UInt64())
		t.Units = d.Col("units", schema.UInt32())
	})
	adjustments = schema.DefineTemporary("ckom_example_session_adjustments", func(t *adjustmentsTable, d *schema.Def[schema.CapPlain]) {
		d.Engine(schema.Memory())
		t.ProductID = d.Col("product_id", schema.UInt64())
		t.Delta = d.Col("delta", schema.UInt32())
	})
)

type joinedRow struct {
	Product string `db:"product_name" json:"product"`
	Units   uint32 `db:"units" json:"units"`
}

func expectedJoin() []joinedRow { return []joinedRow{{"pencil", 4}, {"eraser", 1}} }

func joinedQuery() query.Query[schema.CapPlain] {
	s, a, p := staging.As("s"), adjustments.As("a"), products.As("p")
	staged := query.CTE("staged_orders",
		query.From(s).
			LeftJoin(a, s.ProductID.EqExpr(a.ProductID)).
			Select(
				s.ProductID.As("product_id"),
				expr.Call("plus", schema.UInt64(), s.Units, expr.IfNull(a.Delta, uint32(0))).Cast(schema.UInt32()).As("units"),
			),
	)
	stagedProduct := staged.ColByName("product_id", schema.UInt64())
	stagedUnits := staged.ColByName("units", schema.UInt32())
	return query.FromCTE(staged).InnerJoin(p, stagedProduct.EqExpr(p.ProductID)).Select(p.ProductName, stagedUnits).OrderBy(stagedProduct.Asc())
}

func temporaryExists(ctx context.Context, exec ckexec.Executor, tableName string) (uint8, error) {
	plan, err := cksql.SQL("EXISTS TEMPORARY TABLE ?", cksql.Ident(tableName)).ToSQL()
	if err != nil {
		return 0, err
	}
	return ckexec.ScalarPlan[uint8](ctx, exec, plan)
}

func runSession(ctx context.Context, client, independent ckexec.Executor, sessionID string) (err error) {
	ddl, err := products.CreateDDL()
	if err != nil {
		return err
	}
	if _, err := ckexec.Run(ctx, client, query.CompiledPlan{Statement: ddl}); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if dropPlan, dropErr := cksql.SQL("DROP TABLE IF EXISTS ? SYNC", products).ToSQL(); dropErr == nil {
			_, dropErr = ckexec.Run(cleanup, client, dropPlan)
			err = errors.Join(err, dropErr)
		}
	}()
	syncInsert := ckexec.WithSettings(query.Setting("async_insert", 0))
	seedProducts, err := query.InsertInto(products).
		Row(products.ProductID.Set(10), products.ProductName.Set("pencil")).
		Row(products.ProductID.Set(20), products.ProductName.Set("eraser")).
		ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
	if err != nil {
		return err
	}
	if _, err := ckexec.Run(ctx, client, seedProducts, syncInsert); err != nil {
		return err
	}

	var closed *ckexec.Session
	var cleanupErr error
	got, err := ckexec.RunInSession(ctx, client, func(ctx context.Context, session *ckexec.Session) ([]joinedRow, error) {
		closed = session
		for _, tbl := range []ckexec.TempTableDDLSource{staging, adjustments} {
			if err := session.CreateTemporaryTable(ctx, tbl); err != nil {
				return nil, err
			}
		}
		seedStaging, err := query.InsertInto(staging).
			Row(staging.ProductID.Set(10), staging.Units.Set(3)).
			Row(staging.ProductID.Set(20), staging.Units.Set(1)).
			Row(staging.ProductID.Set(99), staging.Units.Set(5)).
			ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
		if err != nil {
			return nil, err
		}
		if _, err := ckexec.Run(ctx, session, seedStaging, syncInsert); err != nil {
			return nil, err
		}
		seedAdj, err := query.InsertInto(adjustments).
			Row(adjustments.ProductID.Set(10), adjustments.Delta.Set(1)).
			ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
		if err != nil {
			return nil, err
		}
		if _, err := ckexec.Run(ctx, session, seedAdj, syncInsert); err != nil {
			return nil, err
		}
		if exists, err := temporaryExists(ctx, independent, staging.TableName()); err != nil {
			return nil, err
		} else if exists != 0 {
			return nil, errors.New("independent client can see the staging table")
		}
		res, err := ckexec.ScanStructs[joinedRow](ctx, session, joinedQuery())
		return res.Rows, err
	},
		ckexec.WithSessionID(sessionID),
		ckexec.WithSessionCleanupTimeout(5*time.Second),
		ckexec.WithSessionOnCleanupError(func(errs []error, _ string) { cleanupErr = errors.Join(errs...) }),
	)
	if err = errors.Join(err, cleanupErr); err != nil {
		return err
	}
	if want := expectedJoin(); !slices.Equal(got, want) {
		return fmt.Errorf("joined rows = %v, want %v", got, want)
	}
	if _, err := closed.ExecPlan(ctx, query.CompiledPlan{Statement: "SELECT 1"}); err == nil {
		return errors.New("closed session accepted a query")
	}
	exists, err := ckexec.RunInSession(ctx, independent, func(ctx context.Context, probe *ckexec.Session) (uint8, error) {
		return temporaryExists(ctx, probe, staging.TableName())
	}, ckexec.WithSessionID(sessionID), ckexec.WithSessionCheck(true))
	if err != nil {
		return fmt.Errorf("staging cleanup check: %w", err)
	}
	if exists != 0 {
		return fmt.Errorf("staging cleanup check: temporary table still exists (%d)", exists)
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
	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints: []string{cmp.Or(os.Getenv("CKOM_URL"), "http://localhost:8123")},
		Database:  os.Getenv("CKOM_DATABASE"),
		Auth:      ckhttp.Auth{Username: os.Getenv("CKOM_USER"), Password: os.Getenv("CKOM_PASSWORD")},
	})
	if err != nil {
		return err
	}
	if err := errors.Join(runSession(ctx, client, client, ckexec.CreateSessionID()), client.Close()); err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(expectedJoin())
}
