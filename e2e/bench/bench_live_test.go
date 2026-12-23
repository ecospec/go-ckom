package bench_test

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"strconv"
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

const (
	liveRows = 100_000
	columns  = "id, label, delta, weight, event_at"
)

type event struct {
	ID      uint64    `ch:"id" gorm:"autoIncrement:false"`
	Label   string    `ch:"label"`
	Delta   int64     `ch:"delta"`
	Weight  float64   `ch:"weight"`
	EventAt time.Time `ch:"event_at"`
}

type eventColumns struct {
	id      proto.ColUInt64
	label   proto.ColStr
	delta   proto.ColInt64
	weight  proto.ColFloat64
	eventAt proto.ColDateTime
}

func (c *eventColumns) input() proto.Input {
	return proto.Input{
		{Name: "id", Data: &c.id},
		{Name: "label", Data: &c.label},
		{Name: "delta", Data: &c.delta},
		{Name: "weight", Data: &c.weight},
		{Name: "event_at", Data: &c.eventAt},
	}
}

type eventTable struct {
	schema.Table[eventTable, schema.CapPlain]
	ID      schema.Col[uint64]
	Label   schema.Col[string]
	Delta   schema.Col[int64]
	Weight  schema.Col[float64]
	EventAt schema.Col[time.Time]
}

func createEventTable(b *testing.B, drv ckexec.Executor) eventTable {
	b.Helper()
	table := schema.Define("bench_"+ckexec.CreateSessionID(), func(t *eventTable, d *schema.Def[schema.CapPlain]) {
		t.ID = d.Col("id", schema.UInt64())
		t.Label = d.Col("label", schema.String())
		t.Delta = d.Col("delta", schema.Int64())
		t.Weight = d.Col("weight", schema.Float64())
		t.EventAt = d.Col("event_at", schema.DateTime("UTC"))
		d.Engine(schema.Memory())
	})
	ddl, err := table.CreateDDL()
	check(b, err)
	_, err = ckexec.Run(b.Context(), drv, query.CompiledPlan{Statement: ddl})
	check(b, err)
	b.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		dropSQL, dropErr := table.DropDDL(true)
		check(b, dropErr)
		_, execErr := ckexec.Run(ctx, drv, query.CompiledPlan{Statement: dropSQL})
		check(b, execErr)
	})
	return table
}

func check(b *testing.B, err error) {
	if err == nil {
		return
	}
	b.Helper()
	if e, ok := ckexec.AsClickHouseError(err); ok {
		b.Fatalf("%v (cause: %v, response: %q, exception: %+v)", err, e.Cause, e.ResponseText, e.Exception)
	}
	b.Fatal(err)
}

func checkCount(b *testing.B, got, want int) {
	if got != want {
		b.Helper()
		b.Fatalf("got %d rows, want %d", got, want)
	}
}

func measureRows(b *testing.B, n int, operation func()) {
	b.ReportAllocs()
	for b.Loop() {
		operation()
	}
	reportRows(b, n)
}

func reportRows(b *testing.B, n int) {
	b.ReportMetric(float64(b.N)*float64(n)/b.Elapsed().Seconds(), "rows/s")
}

func envValue(primary, fallback string) string {
	if v, ok := os.LookupEnv(primary); ok {
		return v
	}
	return os.Getenv(fallback)
}

type liveEndpoints struct {
	nativeAddr string
	httpURL    string
	auth       clickhouse.Auth
}

func getLiveEndpoints(b *testing.B) liveEndpoints {
	b.Helper()
	env := liveEndpoints{
		nativeAddr: envValue("CKOM_BENCH_NATIVE_ADDR", "CKOM_E2E_NATIVE_ADDR"),
		httpURL:    envValue("CKOM_BENCH_HTTP_URL", "CKOM_E2E_HTTP_URL"),
		auth: clickhouse.Auth{
			Database: cmp.Or(envValue("CKOM_BENCH_DATABASE", "CKOM_E2E_DATABASE"), "default"),
			Username: cmp.Or(envValue("CKOM_BENCH_USER", "CKOM_E2E_USER"), "default"),
			Password: envValue("CKOM_BENCH_PASSWORD", "CKOM_E2E_PASSWORD"),
		},
	}
	if env.nativeAddr == "" && env.httpURL == "" {
		b.Skip("set CKOM_BENCH_NATIVE_ADDR/CKOM_BENCH_HTTP_URL or CKOM_E2E_NATIVE_ADDR/CKOM_E2E_HTTP_URL")
	}
	return env
}

func (env liveEndpoints) requireNative(b *testing.B) {
	b.Helper()
	if env.nativeAddr == "" {
		b.Skip("CKOM_BENCH_NATIVE_ADDR is unset")
	}
}

func (env liveEndpoints) nativeClient(b *testing.B) *native.Client {
	b.Helper()
	env.requireNative(b)
	client, err := native.Open(b.Context(), native.Config{
		Addrs:        []string{env.nativeAddr},
		Database:     env.auth.Database,
		Username:     env.auth.Username,
		Password:     env.auth.Password,
		MaxOpenConns: 1,
		MaxIdleConns: 1,
	})
	check(b, err)
	b.Cleanup(func() { check(b, client.Close()) })
	check(b, client.Ping(b.Context()))
	return client
}

func (env liveEndpoints) httpClient(b *testing.B, defaultFormat string) *ckhttp.Client {
	b.Helper()
	if env.httpURL == "" {
		b.Skip("CKOM_BENCH_HTTP_URL is unset")
	}
	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints:     []string{env.httpURL},
		Database:      env.auth.Database,
		Auth:          ckhttp.Auth{Mode: ckhttp.AuthBasic, Username: env.auth.Username, Password: env.auth.Password},
		DisableProxy:  true,
		DefaultFormat: defaultFormat,
	})
	check(b, err)
	b.Cleanup(func() { check(b, client.Close()) })
	check(b, client.Ping(b.Context()))
	return client
}

func (env liveEndpoints) nativeOptions(b *testing.B) *clickhouse.Options {
	b.Helper()
	env.requireNative(b)
	return &clickhouse.Options{
		Addr:         []string{env.nativeAddr},
		Auth:         env.auth,
		Protocol:     clickhouse.Native,
		MaxOpenConns: 1,
		MaxIdleConns: 1,
	}
}

func (env liveEndpoints) officialDB(b *testing.B) *sql.DB {
	b.Helper()
	db := clickhouse.OpenDB(env.nativeOptions(b))
	b.Cleanup(func() { check(b, db.Close()) })
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	check(b, db.PingContext(b.Context()))
	return db
}

func (env liveEndpoints) protoClient(b *testing.B, compression chgo.Compression) *chgo.Client {
	b.Helper()
	env.requireNative(b)
	client, err := chgo.Dial(b.Context(), chgo.Options{
		Address:     env.nativeAddr,
		Database:    env.auth.Database,
		User:        env.auth.Username,
		Password:    env.auth.Password,
		Compression: compression,
	})
	check(b, err)
	b.Cleanup(func() { check(b, client.Close()) })
	return client
}

func (env liveEndpoints) uptraceClient(b *testing.B) *uptrace.DB {
	b.Helper()
	env.requireNative(b)
	client := uptrace.Connect(
		uptrace.WithAddr(env.nativeAddr),
		uptrace.WithDatabase(env.auth.Database),
		uptrace.WithUser(env.auth.Username),
		uptrace.WithPassword(env.auth.Password),
		uptrace.WithPoolSize(1),
		uptrace.WithCompression(false),
	)
	b.Cleanup(func() { check(b, client.Close()) })
	check(b, client.Ping(b.Context()))
	return client
}

func (env liveEndpoints) gormDB(b *testing.B) *gorm.DB {
	b.Helper()
	db, err := gorm.Open(gormch.New(gormch.Config{Conn: env.officialDB(b)}), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Error),
	})
	check(b, err)
	return db.WithContext(b.Context())
}

func openStdSQL(b *testing.B, drv ckexec.Executor) *sql.DB {
	b.Helper()
	db, err := stdsql.OpenDB(drv)
	check(b, err)
	b.Cleanup(func() { check(b, db.Close()) })
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	check(b, db.PingContext(b.Context()))
	return db
}

func (env liveEndpoints) controlClient(b *testing.B) ckexec.Executor {
	if env.nativeAddr != "" {
		return env.nativeClient(b)
	}
	return env.httpClient(b, "Native")
}

func measureWrite(b *testing.B, drv ckexec.Executor, table eventTable, write func()) {
	ctx := b.Context()
	countQ := query.From(table).Select(expr.Count())
	truncPlan, err := cksql.SQL("TRUNCATE TABLE ?", table).ToSQL(query.WithTarget(drv.CompileTarget()))
	check(b, err)
	reset := func() {
		n, err := ckexec.Scalar[uint64](ctx, drv, countQ)
		check(b, err)
		checkCount(b, int(n), liveRows)
		_, err = ckexec.Run(ctx, drv, truncPlan)
		check(b, err)
	}
	write()
	reset()
	b.ReportAllocs()
	for b.Loop() {
		write()
		b.StopTimer()
		reset()
		b.StartTimer()
	}
	reportRows(b, liveRows)
}

func appendEventJSON(dst []byte, row event) []byte {
	dst = append(dst, `{"id":`...)
	dst = strconv.AppendUint(dst, row.ID, 10)
	dst = append(dst, `,"label":`...)
	dst = strconv.AppendQuote(dst, row.Label)
	dst = append(dst, `,"delta":`...)
	dst = strconv.AppendInt(dst, row.Delta, 10)
	dst = append(dst, `,"weight":`...)
	dst = strconv.AppendFloat(dst, row.Weight, 'g', -1, 64)
	dst = append(dst, `,"event_at":"`...)
	dst = row.EventAt.UTC().AppendFormat(dst, time.DateTime)
	dst = append(dst, `"}`...)
	return dst
}

func BenchmarkLiveWrite100k(b *testing.B) {
	env := getLiveEndpoints(b)
	control := env.controlClient(b)
	rows := make([]event, liveRows)
	start := time.Date(2025, time.January, 2, 3, 4, 5, 0, time.UTC)
	for i := range rows {
		rows[i] = event{
			ID:      uint64(i),
			Label:   fmt.Sprintf("event-%d", i%1_024),
			Delta:   int64(i%2_001 - 1_000),
			Weight:  float64(i%8_192) / 8,
			EventAt: start.Add(time.Duration(i%86_400) * time.Second),
		}
	}
	id := make([]uint64, liveRows)
	label := make([]string, liveRows)
	delta := make([]int64, liveRows)
	weight := make([]float64, liveRows)
	eventAt := make([]time.Time, liveRows)
	for i, row := range rows {
		id[i], label[i], delta[i], weight[i], eventAt[i] = row.ID, row.Label, row.Delta, row.Weight, row.EventAt
	}
	const insertValues = " VALUES (?, ?, ?, ?, ?)"
	run := func(name string, setup func(*testing.B, eventTable) func()) {
		b.Run(name, func(b *testing.B) {
			table := createEventTable(b, control)
			measureWrite(b, control, table, setup(b, table))
		})
	}
	insertSQL := func(table eventTable) string {
		return "INSERT INTO " + table.TableName() + " (" + columns + ")"
	}
	insertSpec := func(table eventTable) query.InsertSpec {
		spec, err := query.InsertInto(table).
			Columns(table.ID, table.Label, table.Delta, table.Weight, table.EventAt).
			BatchSpec()
		check(b, err)
		return spec
	}

	writeBlockSlices := func(ctx context.Context, bx ckexec.BatchExecutor, table eventTable, spec query.InsertSpec) {
		ib, err := ckexec.NewInsertBlock(ctx, bx, spec)
		check(b, err)
		defer func() { check(b, ib.Close()) }()

		idW, err := ib.Col(table.ID)
		check(b, err)
		labelW, err := ib.Col(table.Label)
		check(b, err)
		deltaW, err := ib.Col(table.Delta)
		check(b, err)
		weightW, err := ib.Col(table.Weight)
		check(b, err)
		eventAtW, err := ib.Col(table.EventAt)
		check(b, err)

		idW.AppendSlice(id)
		labelW.AppendSlice(label)
		deltaW.AppendSlice(delta)
		weightW.AppendSlice(weight)
		eventAtW.AppendSlice(eventAt)
		check(b, ib.Commit(ctx))
	}

	run("go-ckom/Native-InsertBlock", func(b *testing.B, table eventTable) func() {
		client := env.nativeClient(b)
		spec := insertSpec(table)
		ctx := b.Context()
		return func() { writeBlockSlices(ctx, client, table, spec) }
	})

	run("go-ckom/Native-InsertBlock-Rows", func(b *testing.B, table eventTable) func() {
		client := env.nativeClient(b)
		spec := insertSpec(table)
		ctx := b.Context()
		return func() {
			ib, err := ckexec.NewInsertBlock(ctx, client, spec)
			check(b, err)
			defer func() { check(b, ib.Close()) }()

			idW, err := ib.Col(table.ID)
			check(b, err)
			labelW, err := ib.Col(table.Label)
			check(b, err)
			deltaW, err := ib.Col(table.Delta)
			check(b, err)
			weightW, err := ib.Col(table.Weight)
			check(b, err)
			eventAtW, err := ib.Col(table.EventAt)
			check(b, err)

			for _, row := range rows {
				idW.Append(row.ID)
				labelW.Append(row.Label)
				deltaW.Append(row.Delta)
				weightW.Append(row.Weight)
				eventAtW.Append(row.EventAt)
			}
			check(b, ib.Commit(ctx))
		}
	})

	run("go-ckom/Native-InsertStructs", func(b *testing.B, table eventTable) func() {
		client := env.nativeClient(b)
		spec := insertSpec(table)
		ctx := b.Context()
		return func() { check(b, ckexec.InsertStructs(ctx, client, spec, rows)) }
	})

	run("go-ckom/HTTP-Native", func(b *testing.B, table eventTable) func() {
		client := env.httpClient(b, "Native")
		spec := insertSpec(table)
		ctx := b.Context()
		return func() { writeBlockSlices(ctx, client, table, spec) }
	})

	run("go-ckom/HTTP-JSONEachRow", func(b *testing.B, table eventTable) func() {
		client := env.httpClient(b, "JSON")
		spec := insertSpec(table)
		ctx := b.Context()
		return func() {
			pr, pw := io.Pipe()
			go func() {
				var buf [256]byte
				for _, row := range rows {
					line := append(appendEventJSON(buf[:0], row), '\n')
					if _, err := pw.Write(line); err != nil {
						_ = pw.CloseWithError(err)
						return
					}
				}
				_ = pw.Close()
			}()
			check(b, client.InsertJSONEachRowStream(ctx, spec, pr, 4096))
		}
	})

	run("go-ckom/stdsql-Native-TxBatch", func(b *testing.B, table eventTable) func() {
		db := openStdSQL(b, env.nativeClient(b))
		return func() { writeSQLBatch(b, db, insertSQL(table)+insertValues, rows) }
	})

	run("go-ckom/stdsql-Values", func(b *testing.B, table eventTable) func() {
		db := openStdSQL(b, env.nativeClient(b))
		const chunkSize = 1_000
		prefix := insertSQL(table) + " VALUES "
		return func() {
			for start := 0; start < len(rows); start += chunkSize {
				var stmt strings.Builder
				stmt.Grow(len(prefix) + chunkSize*64)
				stmt.WriteString(prefix)
				for i, row := range rows[start:min(start+chunkSize, len(rows))] {
					if i > 0 {
						stmt.WriteByte(',')
					}
					// The fixture generates only numeric values, event-N labels and UTC timestamps.
					fmt.Fprintf(&stmt, "(%d,'%s',%d,%g,'%s')", row.ID, row.Label, row.Delta, row.Weight, row.EventAt.Format(time.DateTime))
				}
				_, err := db.ExecContext(b.Context(), stmt.String())
				check(b, err)
			}
		}
	})

	for _, mode := range protoModes {
		run("ch-go/"+mode.name, func(b *testing.B, table eventTable) func() {
			client := env.protoClient(b, mode.compression)
			data := eventColumns{
				id:      proto.ColUInt64(id),
				delta:   proto.ColInt64(delta),
				weight:  proto.ColFloat64(weight),
				eventAt: proto.ColDateTime{Location: time.UTC},
			}
			input := data.input()
			q := chgo.Query{Body: input.Into(table.TableName()), Input: input}
			return func() {
				data.label.Reset()
				data.eventAt.Reset()
				for i := range label {
					data.label.Append(label[i])
					data.eventAt.Append(eventAt[i])
				}
				check(b, client.Do(b.Context(), q))
			}
		})
	}

	for _, mode := range []string{"Native-Batch", "AppendStruct"} {
		run("clickhouse-go-v2/"+mode, func(b *testing.B, table eventTable) func() {
			conn, err := clickhouse.Open(env.nativeOptions(b))
			check(b, err)
			b.Cleanup(func() { check(b, conn.Close()) })
			ctx := b.Context()
			return func() {
				batch, err := conn.PrepareBatch(ctx, insertSQL(table))
				check(b, err)
				defer func() {
					if !batch.IsSent() {
						check(b, batch.Close())
					}
				}()
				for i := range rows {
					row := &rows[i]
					if mode == "AppendStruct" {
						check(b, batch.AppendStruct(row))
					} else {
						check(b, batch.Append(row.ID, row.Label, row.Delta, row.Weight, row.EventAt))
					}
				}
				check(b, batch.Send())
			}
		})
	}

	run("clickhouse-go-v2/OpenDB", func(b *testing.B, table eventTable) func() {
		db := env.officialDB(b)
		return func() { writeSQLBatch(b, db, insertSQL(table)+insertValues, rows) }
	})

	run("uptrace-go-clickhouse/Insert", func(b *testing.B, table eventTable) func() {
		client := env.uptraceClient(b)
		return func() {
			_, err := client.NewInsert().Model(&rows).ModelTableExpr(table.TableName()).Exec(b.Context())
			check(b, err)
		}
	})

	run("gorm-clickhouse/CreateInBatches", func(b *testing.B, table eventTable) func() {
		db := env.gormDB(b)
		return func() { check(b, db.Table(table.TableName()).CreateInBatches(&rows, liveRows).Error) }
	})
}

var protoModes = [...]struct {
	name        string
	compression chgo.Compression
}{
	{"Proto", chgo.CompressionDisabled},
	{"Proto-LZ4", chgo.CompressionLZ4},
}

func writeSQLBatch(b *testing.B, db *sql.DB, insert string, rows []event) {
	ctx := b.Context()
	tx, err := db.BeginTx(ctx, nil)
	check(b, err)
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, insert)
	check(b, err)
	defer func() { check(b, stmt.Close()) }()
	for _, row := range rows {
		_, err := stmt.ExecContext(ctx, row.ID, row.Label, row.Delta, row.Weight, row.EventAt)
		check(b, err)
	}
	check(b, tx.Commit())
}

func BenchmarkLiveRead100k(b *testing.B) {
	env := getLiveEndpoints(b)
	control := env.controlClient(b)
	table := createEventTable(b, control)
	name := table.TableName()
	seedSQL := fmt.Sprintf(`INSERT INTO %s (%s)
SELECT number, concat('event-', toString(number %% 1024)),
       toInt64(number %% 2001) - 1000, toFloat64(number %% 8192) / 8,
       toDateTime('2025-01-02 03:04:05', 'UTC') + toUInt32(number %% 86400)
FROM numbers(%d)`, name, columns, liveRows)
	_, err := ckexec.Run(b.Context(), control, query.CompiledPlan{Statement: seedSQL})
	check(b, err)

	selected := query.From(table).Select(table.ID, table.Label, table.Delta, table.Weight, table.EventAt)
	rowPlan := ckexec.Bind(func(bd *ckexec.Binder[event], row *event) {
		bd.Bind(table.ID, &row.ID)
		bd.Bind(table.Label, &row.Label)
		bd.Bind(table.Delta, &row.Delta)
		bd.Bind(table.Weight, &row.Weight)
		bd.Bind(table.EventAt, &row.EventAt)
	})
	check(b, rowPlan.Err())

	sqlText := "SELECT " + columns + " FROM " + name
	run := func(name string, setup func(*testing.B) func()) {
		b.Run(name, func(b *testing.B) {
			read := setup(b)
			read()
			measureRows(b, liveRows, read)
		})
	}
	readInto := func(b *testing.B, drv ckexec.Executor) func() {
		dst := make([]event, 0, liveRows)
		ctx := b.Context()
		return func() {
			_, err := ckexec.ReadInto(ctx, drv, selected, rowPlan, &dst)
			check(b, err)
			checkCount(b, len(dst), liveRows)
		}
	}

	run("go-ckom/Native-ReadInto", func(b *testing.B) func() {
		return readInto(b, env.nativeClient(b))
	})

	run("go-ckom/Native-ReadBlocks", func(b *testing.B) func() {
		client := env.nativeClient(b)
		ctx := b.Context()
		return func() {
			var count int
			_, err := ckexec.ReadBlocks(ctx, client, selected, func(blk ckexec.ColumnBlock) error {
				ids, ok1 := ckexec.ColSlice(blk, table.ID)
				labels, ok2 := ckexec.ColSlice(blk, table.Label)
				deltas, ok3 := ckexec.ColSlice(blk, table.Delta)
				weights, ok4 := ckexec.ColSlice(blk, table.Weight)
				eventsAt, ok5 := ckexec.ColSlice(blk, table.EventAt)
				if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
					return fmt.Errorf("missing expected ColSlice (%v,%v,%v,%v,%v)", ok1, ok2, ok3, ok4, ok5)
				}
				n := blk.Rows()
				if len(ids) != n || len(labels) != n || len(deltas) != n || len(weights) != n || len(eventsAt) != n {
					return fmt.Errorf("column slice length mismatch at %d rows", n)
				}
				count += n
				return nil
			})
			check(b, err)
			checkCount(b, count, liveRows)
		}
	})

	run("go-ckom/Native-ScanStructs", func(b *testing.B) func() {
		client := env.nativeClient(b)
		ctx := b.Context()
		return func() {
			res, err := ckexec.ScanStructs[event](ctx, client, selected)
			check(b, err)
			checkCount(b, len(res.Rows), liveRows)
		}
	})

	run("go-ckom/HTTP-Native", func(b *testing.B) func() {
		return readInto(b, env.httpClient(b, "Native"))
	})

	run("go-ckom/HTTP-JSON", func(b *testing.B) func() {
		return readInto(b, env.httpClient(b, "JSON"))
	})

	run("go-ckom/stdsql-Native", func(b *testing.B) func() {
		return sqlRead(b, openStdSQL(b, env.nativeClient(b)), sqlText)
	})

	for _, mode := range protoModes {
		run("ch-go/"+mode.name, func(b *testing.B) func() {
			client := env.protoClient(b, mode.compression)
			data := eventColumns{eventAt: proto.ColDateTime{Location: time.UTC}}
			var count int
			q := chgo.Query{
				Body: sqlText,
				Result: proto.Results{
					{Name: "id", Data: &data.id},
					{Name: "label", Data: &data.label},
					{Name: "delta", Data: &data.delta},
					{Name: "weight", Data: &data.weight},
					{Name: "event_at", Data: &data.eventAt},
				},
				OnResult: func(_ context.Context, block proto.Block) error {
					count += block.Rows
					return nil
				},
			}
			return func() {
				count = 0
				check(b, client.Do(b.Context(), q))
				checkCount(b, count, liveRows)
			}
		})
	}

	for _, mode := range []string{"Native-Query", "Native-Select"} {
		run("clickhouse-go-v2/"+mode, func(b *testing.B) func() {
			conn, err := clickhouse.Open(env.nativeOptions(b))
			check(b, err)
			b.Cleanup(func() { check(b, conn.Close()) })
			ctx := b.Context()
			if mode == "Native-Select" {
				return func() {
					var rows []event
					check(b, conn.Select(ctx, &rows, sqlText))
					checkCount(b, len(rows), liveRows)
				}
			}
			return func() {
				rows, err := conn.Query(ctx, sqlText)
				check(b, err)
				scanRows(b, rows)
			}
		})
	}

	run("clickhouse-go-v2/OpenDB", func(b *testing.B) func() {
		return sqlRead(b, env.officialDB(b), sqlText)
	})

	run("uptrace-go-clickhouse/Select", func(b *testing.B) func() {
		client := env.uptraceClient(b)
		return func() {
			var rows []event
			check(b, client.NewSelect().Model(&rows).ModelTableExpr(name).ColumnExpr(columns).Scan(b.Context()))
			checkCount(b, len(rows), liveRows)
		}
	})

	run("gorm-clickhouse/Find", func(b *testing.B) func() {
		db := env.gormDB(b)
		return func() {
			var rows []event
			check(b, db.Table(name).Select(columns).Find(&rows).Error)
			checkCount(b, len(rows), liveRows)
		}
	})
}

func sqlRead(b *testing.B, db *sql.DB, query string) func() {
	return func() {
		rows, err := db.QueryContext(b.Context(), query)
		check(b, err)
		scanRows(b, rows)
	}
}

func scanRows(b *testing.B, rows interface {
	Next() bool
	Scan(...any) error
	Err() error
	Close() error
}) {
	defer func() { check(b, rows.Close()) }()
	var row event
	var count int
	for rows.Next() {
		check(b, rows.Scan(&row.ID, &row.Label, &row.Delta, &row.Weight, &row.EventAt))
		count++
	}
	check(b, rows.Err())
	checkCount(b, count, liveRows)
}
