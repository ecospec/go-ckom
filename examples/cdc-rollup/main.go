package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type ordersCDCTable struct {
	schema.Table[ordersCDCTable, schema.CapFinalizable]
	OrderID    schema.Col[uint32]
	CustomerID schema.Col[string]
	Status     schema.Col[string]
	Amount     schema.Col[cktype.Decimal]
	CreatedAt  schema.Col[time.Time]
	IsDeleted  schema.Col[int8]
	Version    schema.Col[uint64]
}

type currentOrdersTable struct {
	schema.Table[currentOrdersTable, schema.CapPlain]
	OrderID    schema.Col[uint32]
	CustomerID schema.Col[string]
	Status     schema.Col[string]
	Amount     schema.Col[cktype.Decimal]
	Day        schema.Col[cktype.Date]
}

type dailyRevenueTable struct {
	schema.Table[dailyRevenueTable, schema.CapPlain]
	Day     schema.Col[cktype.Date]
	Orders  schema.Col[uint64]
	Revenue schema.Col[cktype.Decimal]
}

var (
	ordersCDC = schema.DefineTemporary("orders_cdc", func(t *ordersCDCTable, d *schema.Def[schema.CapFinalizable]) {
		t.OrderID = d.Col("order_id", schema.UInt32())
		t.CustomerID = d.Col("customer_id", schema.String())
		t.Status = d.Col("status", schema.String())
		t.Amount = d.Col("amount", schema.Decimal(18, 2))
		t.CreatedAt = d.Col("created_at", schema.DateTime64(3, "UTC"))
		t.IsDeleted = d.Col("_peerdb_is_deleted", schema.Int8())
		t.Version = d.Col("_peerdb_version", schema.UInt64())
		d.Engine(schema.ReplacingMergeTree(t.Version))
		d.OrderBy(t.OrderID)
	})
	currentOrders = schema.DefineTemporary("current_orders", func(t *currentOrdersTable, d *schema.Def[schema.CapPlain]) {
		t.OrderID = d.Col("order_id", schema.UInt32())
		t.CustomerID = d.Col("customer_id", schema.String())
		t.Status = d.Col("status", schema.String())
		t.Amount = d.Col("amount", schema.Decimal(18, 2))
		t.Day = d.Col("day", schema.Date())
		d.Engine(schema.Memory())
	})
	dailyRevenue = schema.DefineTemporary("daily_revenue", func(t *dailyRevenueTable, d *schema.Def[schema.CapPlain]) {
		t.Day = d.Col("day", schema.Date())
		t.Orders = d.Col("orders", schema.UInt64())
		t.Revenue = d.Col("revenue", schema.Decimal(38, 2))
		d.Engine(schema.Memory())
	})
)

type dailyTotal struct {
	Day     cktype.Date    `ch:"day" json:"day"`
	Orders  uint64         `ch:"orders" json:"orders"`
	Revenue cktype.Decimal `ch:"revenue" json:"revenue"`
}

func mustTimeUTC(raw string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		panic(err)
	}
	return t.UTC()
}

func rollupQueries() (query.InsertBuilder[schema.CapPlain], query.InsertBuilder[schema.CapPlain], query.Query[schema.CapPlain]) {
	utcDay := expr.Call("toDate", schema.Date(), ordersCDC.CreatedAt, expr.Lit(schema.String(), "UTC"))
	latest := query.From(ordersCDC).
		Pipe(query.Final).
		Where(ordersCDC.IsDeleted.Eq(0)).
		Select(ordersCDC.OrderID, ordersCDC.CustomerID, ordersCDC.Status, ordersCDC.Amount, utcDay.As("day"))
	paid := query.From(currentOrders).
		Where(currentOrders.Status.Eq("paid")).
		GroupBy(currentOrders.Day).
		Select(currentOrders.Day, expr.Count().As("orders"), expr.Sum(currentOrders.Amount).Cast(schema.Decimal(38, 2)).As("revenue"))
	readQ := query.From(dailyRevenue).Select(dailyRevenue.Day, dailyRevenue.Orders, dailyRevenue.Revenue).OrderBy(dailyRevenue.Day.Asc())
	return query.InsertInto(currentOrders).FromSelect(latest), query.InsertInto(dailyRevenue).FromSelect(paid), readQ
}

func fetchRows(ctx context.Context, drv ckexec.Executor, opts ...ckexec.SessionOption) ([]dailyTotal, error) {
	change := func(id uint32, customer, state, total, at string, deleted int8, ver uint64) []schema.Assignment {
		return []schema.Assignment{
			ordersCDC.OrderID.Set(id), ordersCDC.CustomerID.Set(customer), ordersCDC.Status.Set(state),
			ordersCDC.Amount.Set(cktype.MustParseDecimal(total)), ordersCDC.CreatedAt.Set(mustTimeUTC(at)),
			ordersCDC.IsDeleted.Set(deleted), ordersCDC.Version.Set(ver),
		}
	}
	var cleanupErr error
	opts = append(opts, ckexec.WithSessionOnCleanupError(func(errs []error, _ string) { cleanupErr = errors.Join(errs...) }))
	rows, err := ckexec.RunInSession(ctx, drv, func(ctx context.Context, session *ckexec.Session) ([]dailyTotal, error) {
		for _, tbl := range []ckexec.TempTableDDLSource{ordersCDC, currentOrders, dailyRevenue} {
			if err := session.CreateTemporaryTable(ctx, tbl); err != nil {
				return nil, err
			}
		}
		syncInsert := ckexec.WithSettings(query.Setting("async_insert", 0))
		batches := []query.InsertBuilder[schema.CapFinalizable]{
			query.InsertInto(ordersCDC).
				Row(change(1, "c1", "paid", "120.00", "2026-02-01T09:00:00Z", 0, 1)...).
				Row(change(2, "c2", "paid", "80.50", "2026-02-01T15:30:00Z", 0, 1)...).
				Row(change(3, "c1", "paid", "42.00", "2026-02-02T08:00:00Z", 0, 1)...).
				Row(change(4, "c3", "pending", "10.00", "2026-02-02T23:59:59.999Z", 0, 1)...),
			query.InsertInto(ordersCDC).
				Row(change(2, "c2", "refunded", "80.50", "2026-02-01T15:30:00Z", 0, 2)...).
				Row(change(3, "c1", "paid", "42.00", "2026-02-02T08:00:00Z", 1, 2)...).
				Row(change(4, "c3", "paid", "10.00", "2026-02-02T23:59:59.999Z", 0, 2)...),
		}
		for _, b := range batches {
			plan, err := b.ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
			if err != nil {
				return nil, err
			}
			if _, err := ckexec.Run(ctx, session, plan, syncInsert); err != nil {
				return nil, err
			}
		}
		rollupCurrent, rollupDaily, readQ := rollupQueries()
		p1, err := rollupCurrent.ToSQL(query.WithTarget(session.CompileTarget()))
		if err != nil {
			return nil, err
		}
		if _, err := ckexec.Run(ctx, session, p1, ckexec.WithSettings(query.Setting("async_insert", 0), query.Setting("optimize_move_to_prewhere_if_final", 0))); err != nil {
			return nil, err
		}
		p2, err := rollupDaily.ToSQL(query.WithTarget(session.CompileTarget()))
		if err != nil {
			return nil, err
		}
		if _, err := ckexec.Run(ctx, session, p2, syncInsert); err != nil {
			return nil, err
		}
		res, err := ckexec.ScanStructs[dailyTotal](ctx, session, readQ)
		return res.Rows, err
	}, opts...)
	return rows, errors.Join(err, cleanupErr)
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
		Endpoints:     []string{cmp.Or(os.Getenv("CKOM_URL"), "http://localhost:8123")},
		Database:      os.Getenv("CKOM_DATABASE"),
		Auth:          ckhttp.Auth{Username: os.Getenv("CKOM_USER"), Password: os.Getenv("CKOM_PASSWORD")},
		DefaultFormat: "JSON",
	})
	if err != nil {
		return err
	}
	rows, err := fetchRows(ctx, client)
	if err = errors.Join(err, client.Close()); err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(rows)
}
