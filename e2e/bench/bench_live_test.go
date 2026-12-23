package bench_test

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	chgo "github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/proto"
	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/ckexec/native"
	"github.com/ecospec/go-ckom/ckexec/stdsql"
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
	uptrace "github.com/uptrace/go-clickhouse/ch"
	gormch "gorm.io/driver/clickhouse"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const liveRows, columns = 100_000, "id, label, delta, weight, event_at"

type event struct {
	ID      uint64    `ch:"id" gorm:"autoIncrement:false"`
	Label   string    `ch:"label"`
	Delta   int64     `ch:"delta"`
	Weight  float64   `ch:"weight"`
	EventAt time.Time `ch:"event_at"`
}
type eventTable struct {
	schema.Table[eventTable, schema.CapPlain]
	ID      schema.Col[uint64]
	Label   schema.Col[string]
	Delta   schema.Col[int64]
	Weight  schema.Col[float64]
	EventAt schema.Col[time.Time]
}
type chgoCols struct {
	id      proto.ColUInt64
	label   proto.ColStr
	delta   proto.ColInt64
	weight  proto.ColFloat64
	eventAt proto.ColDateTime
}
type liveDriver interface {
	ckexec.Executor
	ckexec.BatchExecutor
}
type liveEnv struct {
	nativeAddr, httpURL string
	auth                clickhouse.Auth
}

func check(b *testing.B, err error) {
	if err != nil {
		b.Helper()
		b.Fatal(err)
	}
}
func checkCount(b *testing.B, got, want int) {
	if got != want {
		b.Helper()
		b.Fatalf("got %d rows, want %d", got, want)
	}
}
func measureRows(b *testing.B, n int, op func()) {
	b.ReportAllocs()
	for b.Loop() {
		op()
	}
	reportRows(b, n)
}
func reportRows(b *testing.B, n int) {
	b.ReportMetric(float64(b.N)*float64(n)/b.Elapsed().Seconds(), "rows/s")
}
func mustB[T any](v T, err error) func(*testing.B) T {
	return func(b *testing.B) T { check(b, err); return v }
}
func closeB[T io.Closer](b *testing.B, c T) T { b.Cleanup(func() { check(b, c.Close()) }); return c }
func colOK[T any](blk ckexec.ColumnBlock, col schema.Col[T]) bool {
	s, ok := ckexec.ColSlice(blk, col)
	return ok && len(s) == blk.Rows()
}

func getLiveEnv(b *testing.B) liveEnv {
	pick := func(k string) string {
		if v, ok := os.LookupEnv("CKOM_BENCH_" + k); ok {
			return v
		}
		return os.Getenv("CKOM_E2E_" + k)
	}
	e := liveEnv{pick("NATIVE_ADDR"), pick("HTTP_URL"), clickhouse.Auth{Database: cmp.Or(pick("DATABASE"), "default"), Username: cmp.Or(pick("USER"), "default"), Password: pick("PASSWORD")}}
	if e.nativeAddr == "" && e.httpURL == "" {
		b.Skip("set CKOM_BENCH_NATIVE_ADDR/CKOM_BENCH_HTTP_URL or CKOM_E2E_*")
	}
	return e
}
func (e liveEnv) v2Opts(b *testing.B) *clickhouse.Options {
	if e.nativeAddr == "" {
		b.Skip("CKOM_BENCH_NATIVE_ADDR is unset")
	}
	return &clickhouse.Options{Addr: []string{e.nativeAddr}, Auth: e.auth, Protocol: clickhouse.Native, MaxOpenConns: 1, MaxIdleConns: 1}
}
func (e liveEnv) ckom(b *testing.B, httpFmt string) liveDriver {
	if httpFmt != "" {
		if e.httpURL == "" {
			b.Skip("CKOM_BENCH_HTTP_URL is unset")
		}
		c := closeB(b, mustB(ckhttp.Open(ckhttp.Config{Endpoints: []string{e.httpURL}, Database: e.auth.Database, Auth: ckhttp.Auth{Mode: ckhttp.AuthBasic, Username: e.auth.Username, Password: e.auth.Password}, DisableProxy: true, DefaultFormat: httpFmt}))(b))
		check(b, c.Ping(b.Context()))
		return c
	}
	e.v2Opts(b)
	c := closeB(b, mustB(native.Open(b.Context(), native.Config{Addrs: []string{e.nativeAddr}, Database: e.auth.Database, Username: e.auth.Username, Password: e.auth.Password, MaxOpenConns: 1, MaxIdleConns: 1}))(b))
	check(b, c.Ping(b.Context()))
	return c
}
func (e liveEnv) prepDB(b *testing.B, db *sql.DB) *sql.DB {
	closeB(b, db)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	check(b, db.PingContext(b.Context()))
	return db
}
func (e liveEnv) openDB(b *testing.B, v2 bool) *sql.DB {
	if v2 {
		return e.prepDB(b, clickhouse.OpenDB(e.v2Opts(b)))
	}
	return e.prepDB(b, mustB(stdsql.OpenDB(e.ckom(b, "").(*native.Client)))(b))
}
func (e liveEnv) table(b *testing.B) (ckexec.Executor, eventTable) {
	httpFmt := ""
	if e.nativeAddr == "" {
		httpFmt = "Native"
	}
	drv := e.ckom(b, httpFmt)
	tbl := schema.Define("bench_"+ckexec.CreateSessionID(), func(t *eventTable, d *schema.Def[schema.CapPlain]) {
		t.ID, t.Label, t.Delta, t.Weight, t.EventAt = d.Col("id", schema.UInt64()), d.Col("label", schema.String()), d.Col("delta", schema.Int64()), d.Col("weight", schema.Float64()), d.Col("event_at", schema.DateTime("UTC"))
		d.Engine(schema.Memory())
	})
	mustB(ckexec.Run(b.Context(), drv, query.CompiledPlan{Statement: mustB(tbl.CreateDDL())(b)}))(b)
	b.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		mustB(ckexec.Run(ctx, drv, query.CompiledPlan{Statement: mustB(tbl.DropDDL(true))(b)}))(b)
	})
	return drv, tbl
}

func BenchmarkLiveWrite100k(b *testing.B) {
	env, rows := getLiveEnv(b), make([]event, liveRows)
	id, label, delta, weight, eventAt := make([]uint64, liveRows), make([]string, liveRows), make([]int64, liveRows), make([]float64, liveRows), make([]time.Time, liveRows)
	start := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	for i := range rows {
		r := event{uint64(i), fmt.Sprintf("event-%d", i%1_024), int64(i%2_001 - 1_000), float64(i%8_192) / 8, start.Add(time.Duration(i%86_400) * time.Second)}
		rows[i], id[i], label[i], delta[i], weight[i], eventAt[i] = r, r.ID, r.Label, r.Delta, r.Weight, r.EventAt
	}
	run := func(name string, setup func(*testing.B, eventTable, query.InsertSpec) func() error) {
		b.Run(name, func(b *testing.B) {
			ctrl, t := env.table(b)
			spec := mustB(query.InsertInto(t).Columns(t.ID, t.Label, t.Delta, t.Weight, t.EventAt).BatchSpec())(b)
			write, countQ, trunc := setup(b, t, spec), query.From(t).Select(expr.Count()), mustB(cksql.SQL("TRUNCATE TABLE ?", t).ToSQL(query.WithTarget(ctrl.CompileTarget())))(b)
			reset := func() {
				checkCount(b, int(mustB(ckexec.Scalar[uint64](b.Context(), ctrl, countQ))(b)), liveRows)
				mustB(ckexec.Run(b.Context(), ctrl, trunc))(b)
			}
			check(b, write())
			reset()
			measureRows(b, liveRows, func() { check(b, write()); b.StopTimer(); reset(); b.StartTimer() })
		})
	}
	for i, name := range []string{"go-ckom/Native-InsertBlock", "go-ckom/Native-InsertBlock-Rows", "go-ckom/HTTP-Native"} {
		run(name, func(b *testing.B, t eventTable, spec query.InsertSpec) func() error {
			bx := env.ckom(b, []string{"", "", "Native"}[i])
			return func() error {
				ib := mustB(ckexec.NewInsertBlock(b.Context(), bx, spec))(b)
				defer func() { check(b, ib.Close()) }()
				w1, w2, w3, w4, w5 := mustB(ib.Col(t.ID))(b), mustB(ib.Col(t.Label))(b), mustB(ib.Col(t.Delta))(b), mustB(ib.Col(t.Weight))(b), mustB(ib.Col(t.EventAt))(b)
				if i == 1 {
					for _, r := range rows {
						w1.Append(r.ID)
						w2.Append(r.Label)
						w3.Append(r.Delta)
						w4.Append(r.Weight)
						w5.Append(r.EventAt)
					}
				} else {
					w1.AppendSlice(id)
					w2.AppendSlice(label)
					w3.AppendSlice(delta)
					w4.AppendSlice(weight)
					w5.AppendSlice(eventAt)
				}
				return ib.Commit(b.Context())
			}
		})
	}
	run("go-ckom/Native-InsertStructs", func(b *testing.B, _ eventTable, spec query.InsertSpec) func() error {
		c := env.ckom(b, "")
		return func() error { return ckexec.InsertStructs(b.Context(), c, spec, rows) }
	})
	run("go-ckom/HTTP-JSONEachRow", func(b *testing.B, _ eventTable, spec query.InsertSpec) func() error {
		c := env.ckom(b, "JSON").(*ckhttp.Client)
		return func() error {
			pr, pw := io.Pipe()
			go func() {
				var err error
				for _, r := range rows {
					if _, err = fmt.Fprintf(pw, "{\"id\":%d,\"label\":%q,\"delta\":%d,\"weight\":%g,\"event_at\":\"%s\"}\n", r.ID, r.Label, r.Delta, r.Weight, r.EventAt.UTC().Format(time.DateTime)); err != nil {
						break
					}
				}
				_ = pw.CloseWithError(err)
			}()
			return c.InsertJSONEachRowStream(b.Context(), spec, pr, 4096)
		}
	})
	for i, name := range []string{"go-ckom/stdsql-Native-TxBatch", "clickhouse-go-v2/OpenDB"} {
		run(name, func(b *testing.B, t eventTable, _ query.InsertSpec) func() error {
			db, stmtSQL := env.openDB(b, i == 1), "INSERT INTO "+t.TableName()+" ("+columns+") VALUES (?, ?, ?, ?, ?)"
			return func() error {
				tx := mustB(db.BeginTx(b.Context(), nil))(b)
				defer func() { _ = tx.Rollback() }()
				stmt := closeB(b, mustB(tx.PrepareContext(b.Context(), stmtSQL))(b))
				for _, r := range rows {
					mustB(stmt.ExecContext(b.Context(), r.ID, r.Label, r.Delta, r.Weight, r.EventAt))(b)
				}
				return tx.Commit()
			}
		})
	}
	run("go-ckom/stdsql-Values", func(b *testing.B, t eventTable, _ query.InsertSpec) func() error {
		db, prefix := env.openDB(b, false), "INSERT INTO "+t.TableName()+" ("+columns+") VALUES "
		var sb strings.Builder
		return func() error {
			for s := 0; s < len(rows); s += 1_000 {
				sb.Reset()
				sb.WriteString(prefix)
				for i, r := range rows[s:min(s+1_000, len(rows))] {
					sep := ","
					if i == 0 {
						sep = ""
					}
					fmt.Fprintf(&sb, "%s(%d,'%s',%d,%g,'%s')", sep, r.ID, r.Label, r.Delta, r.Weight, r.EventAt.Format(time.DateTime))
				}
				mustB(db.ExecContext(b.Context(), sb.String()))(b)
			}
			return nil
		}
	})
	for i, name := range []string{"ch-go/Proto", "ch-go/Proto-LZ4"} {
		run(name, func(b *testing.B, t eventTable, _ query.InsertSpec) func() error {
			env.v2Opts(b)
			c, d := closeB(b, mustB(chgo.Dial(b.Context(), chgo.Options{Address: env.nativeAddr, Database: env.auth.Database, User: env.auth.Username, Password: env.auth.Password, Compression: []chgo.Compression{chgo.CompressionDisabled, chgo.CompressionLZ4}[i]}))(b)), chgoCols{id: proto.ColUInt64(id), delta: proto.ColInt64(delta), weight: proto.ColFloat64(weight), eventAt: proto.ColDateTime{Location: time.UTC}}
			in := proto.Input{{Name: "id", Data: &d.id}, {Name: "label", Data: &d.label}, {Name: "delta", Data: &d.delta}, {Name: "weight", Data: &d.weight}, {Name: "event_at", Data: &d.eventAt}}
			q := chgo.Query{Body: in.Into(t.TableName()), Input: in}
			return func() error {
				d.label.Reset()
				d.eventAt.Reset()
				for j := range label {
					d.label.Append(label[j])
					d.eventAt.Append(eventAt[j])
				}
				return c.Do(b.Context(), q)
			}
		})
	}
	for _, mode := range []string{"Native-Batch", "AppendStruct"} {
		run("clickhouse-go-v2/"+mode, func(b *testing.B, t eventTable, _ query.InsertSpec) func() error {
			conn, ins := closeB(b, mustB(clickhouse.Open(env.v2Opts(b)))(b)), "INSERT INTO "+t.TableName()+" ("+columns+")"
			return func() error {
				batch := mustB(conn.PrepareBatch(b.Context(), ins))(b)
				defer func() { _ = batch.Close() }()
				for i := range rows {
					if mode == "AppendStruct" {
						check(b, batch.AppendStruct(&rows[i]))
					} else {
						check(b, batch.Append(rows[i].ID, rows[i].Label, rows[i].Delta, rows[i].Weight, rows[i].EventAt))
					}
				}
				return batch.Send()
			}
		})
	}
	run("uptrace-go-clickhouse/Insert", func(b *testing.B, t eventTable, _ query.InsertSpec) func() error {
		env.v2Opts(b)
		c := closeB(b, uptrace.Connect(uptrace.WithAddr(env.nativeAddr), uptrace.WithDatabase(env.auth.Database), uptrace.WithUser(env.auth.Username), uptrace.WithPassword(env.auth.Password), uptrace.WithPoolSize(1), uptrace.WithCompression(false)))
		check(b, c.Ping(b.Context()))
		return func() error {
			_, err := c.NewInsert().Model(&rows).ModelTableExpr(t.TableName()).Exec(b.Context())
			return err
		}
	})
	run("gorm-clickhouse/CreateInBatches", func(b *testing.B, t eventTable, _ query.InsertSpec) func() error {
		gdb := mustB(gorm.Open(gormch.New(gormch.Config{Conn: env.openDB(b, true)}), &gorm.Config{Logger: logger.Default.LogMode(logger.Error)}))(b).WithContext(b.Context())
		return func() error { return gdb.Table(t.TableName()).CreateInBatches(&rows, liveRows).Error }
	})
}

func BenchmarkLiveRead100k(b *testing.B) {
	env := getLiveEnv(b)
	ctrl, tbl := env.table(b)
	name := tbl.TableName()
	mustB(ckexec.Run(b.Context(), ctrl, query.CompiledPlan{Statement: fmt.Sprintf(
		`INSERT INTO %s (%s) SELECT number, concat('event-', toString(number %% 1024)), toInt64(number %% 2001) - 1000, toFloat64(number %% 8192) / 8, toDateTime('2025-01-02 03:04:05', 'UTC') + toUInt32(number %% 86400) FROM numbers(%d)`,
		name, columns, liveRows)}))(b)

	sel, sqlText := query.From(tbl).Select(tbl.ID, tbl.Label, tbl.Delta, tbl.Weight, tbl.EventAt), "SELECT "+columns+" FROM "+name
	rp := ckexec.Bind(func(bd *ckexec.Binder[event], r *event) {
		bd.Bind(tbl.ID, &r.ID)
		bd.Bind(tbl.Label, &r.Label)
		bd.Bind(tbl.Delta, &r.Delta)
		bd.Bind(tbl.Weight, &r.Weight)
		bd.Bind(tbl.EventAt, &r.EventAt)
	})
	check(b, rp.Err())
	run := func(n string, setup func(*testing.B) func() (int, error)) {
		b.Run(n, func(b *testing.B) {
			read := setup(b)
			op := func() { n, err := read(); check(b, err); checkCount(b, n, liveRows) }
			op()
			measureRows(b, liveRows, op)
		})
	}
	scanRows := func(rows interface {
		Next() bool
		Scan(...any) error
		Err() error
		Close() error
	}) (int, error) {
		defer func() { _ = rows.Close() }()
		var r event
		var n int
		for ; rows.Next(); n++ {
			if err := rows.Scan(&r.ID, &r.Label, &r.Delta, &r.Weight, &r.EventAt); err != nil {
				return n, err
			}
		}
		return n, rows.Err()
	}
	for i, n := range []string{"go-ckom/Native-ReadInto", "go-ckom/HTTP-Native", "go-ckom/HTTP-JSON"} {
		run(n, func(b *testing.B) func() (int, error) {
			drv, dst := env.ckom(b, []string{"", "Native", "JSON"}[i]), make([]event, 0, liveRows)
			return func() (int, error) { _, err := ckexec.ReadInto(b.Context(), drv, sel, rp, &dst); return len(dst), err }
		})
	}
	run("go-ckom/Native-ReadBlocks", func(b *testing.B) func() (int, error) {
		c := env.ckom(b, "")
		return func() (int, error) {
			n := 0
			_, err := ckexec.ReadBlocks(b.Context(), c, sel, func(blk ckexec.ColumnBlock) error {
				if !colOK(blk, tbl.ID) || !colOK(blk, tbl.Label) || !colOK(blk, tbl.Delta) || !colOK(blk, tbl.Weight) || !colOK(blk, tbl.EventAt) {
					return fmt.Errorf("col mismatch at %d", blk.Rows())
				}
				n += blk.Rows()
				return nil
			})
			return n, err
		}
	})
	run("go-ckom/Native-ScanStructs", func(b *testing.B) func() (int, error) {
		c := env.ckom(b, "")
		return func() (int, error) { r, err := ckexec.ScanStructs[event](b.Context(), c, sel); return len(r.Rows), err }
	})
	for i, n := range []string{"go-ckom/stdsql-Native", "clickhouse-go-v2/OpenDB", "clickhouse-go-v2/Native-Query", "clickhouse-go-v2/Native-Select"} {
		run(n, func(b *testing.B) func() (int, error) {
			if i >= 2 {
				conn := closeB(b, mustB(clickhouse.Open(env.v2Opts(b)))(b))
				if i == 3 {
					return func() (int, error) { var r []event; return len(r), conn.Select(b.Context(), &r, sqlText) }
				}
				return func() (int, error) { return scanRows(mustB(conn.Query(b.Context(), sqlText))(b)) }
			}
			db := env.openDB(b, i == 1)
			return func() (int, error) { return scanRows(mustB(db.QueryContext(b.Context(), sqlText))(b)) }
		})
	}
	for i, n := range []string{"ch-go/Proto", "ch-go/Proto-LZ4"} {
		run(n, func(b *testing.B) func() (int, error) {
			env.v2Opts(b)
			c, d, count := closeB(b, mustB(chgo.Dial(b.Context(), chgo.Options{Address: env.nativeAddr, Database: env.auth.Database, User: env.auth.Username, Password: env.auth.Password, Compression: []chgo.Compression{chgo.CompressionDisabled, chgo.CompressionLZ4}[i]}))(b)), chgoCols{eventAt: proto.ColDateTime{Location: time.UTC}}, 0
			q := chgo.Query{Body: sqlText, Result: proto.Results{{Name: "id", Data: &d.id}, {Name: "label", Data: &d.label}, {Name: "delta", Data: &d.delta}, {Name: "weight", Data: &d.weight}, {Name: "event_at", Data: &d.eventAt}}, OnResult: func(_ context.Context, block proto.Block) error { count += block.Rows; return nil }}
			return func() (int, error) { count = 0; err := c.Do(b.Context(), q); return count, err }
		})
	}
	run("uptrace-go-clickhouse/Select", func(b *testing.B) func() (int, error) {
		env.v2Opts(b)
		c := closeB(b, uptrace.Connect(uptrace.WithAddr(env.nativeAddr), uptrace.WithDatabase(env.auth.Database), uptrace.WithUser(env.auth.Username), uptrace.WithPassword(env.auth.Password), uptrace.WithPoolSize(1), uptrace.WithCompression(false)))
		check(b, c.Ping(b.Context()))
		return func() (int, error) {
			var r []event
			return len(r), c.NewSelect().Model(&r).ModelTableExpr(name).ColumnExpr(columns).Scan(b.Context())
		}
	})
	run("gorm-clickhouse/Find", func(b *testing.B) func() (int, error) {
		gdb := mustB(gorm.Open(gormch.New(gormch.Config{Conn: env.openDB(b, true)}), &gorm.Config{Logger: logger.Default.LogMode(logger.Error)}))(b).WithContext(b.Context())
		return func() (int, error) { var r []event; return len(r), gdb.Table(name).Select(columns).Find(&r).Error }
	})
}
