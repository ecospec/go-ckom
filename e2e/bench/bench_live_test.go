package bench_test

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	chgo "github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/proto"
	"github.com/ClickHouse/clickhouse-go/v2"
	ckom "github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/sqlcompat"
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
	table   ckom.Table[ckom.Memory]
	id      ckom.WritableCol[uint64]
	label   ckom.WritableCol[string]
	delta   ckom.WritableCol[int64]
	weight  ckom.WritableCol[float64]
	eventAt ckom.WritableCol[time.Time]
}

func createEventTable(b *testing.B, client *ckom.Client) eventTable {
	b.Helper()
	builder := ckom.NewTableBuilder("bench_"+ckom.CreateSessionID(), ckom.NewMemory())
	id := ckom.AddColumn(builder, ckom.Column("id", ckom.UInt64()))
	label := ckom.AddColumn(builder, ckom.Column("label", ckom.String()))
	delta := ckom.AddColumn(builder, ckom.Column("delta", ckom.Int64()))
	weight := ckom.AddColumn(builder, ckom.Column("weight", ckom.Float64()))
	eventAt := ckom.AddColumn(builder, ckom.Column("event_at", ckom.DateTime("UTC")))
	table := builder.Build()
	ddl, err := ckom.CompileCreateTable(table)
	check(b, err)
	check(b, client.Exec(b.Context(), ddl.Statement))
	b.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		check(b, client.Exec(ctx, "DROP TABLE IF EXISTS "+table.Name()))
	})
	return eventTable{table, id, label, delta, weight, eventAt}
}

func check(b *testing.B, err error) {
	if err == nil {
		return
	}
	b.Helper()
	if e, ok := errors.AsType[*ckom.Error](err); ok {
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

func openClient(b *testing.B, cfg ckom.Config) *ckom.Client {
	b.Helper()
	client, err := ckom.Open(cfg)
	check(b, err)
	b.Cleanup(func() { check(b, client.Close()) })
	return client
}

type liveEndpoints struct {
	nativeAddr string
	httpURL    string
	auth       clickhouse.Auth
}

func getLiveEndpoints(b *testing.B) liveEndpoints {
	b.Helper()
	env := liveEndpoints{
		nativeAddr: os.Getenv("CKOM_BENCH_NATIVE_ADDR"),
		httpURL:    os.Getenv("CKOM_BENCH_HTTP_URL"),
		auth: clickhouse.Auth{
			Database: cmp.Or(os.Getenv("CKOM_BENCH_DATABASE"), "default"),
			Username: cmp.Or(os.Getenv("CKOM_BENCH_USER"), "default"),
			Password: os.Getenv("CKOM_BENCH_PASSWORD"),
		},
	}
	if env.nativeAddr == "" && env.httpURL == "" {
		b.Skip("set CKOM_BENCH_NATIVE_ADDR or CKOM_BENCH_HTTP_URL")
	}
	return env
}

func (env liveEndpoints) requireNative(b *testing.B) {
	b.Helper()
	if env.nativeAddr == "" {
		b.Skip("CKOM_BENCH_NATIVE_ADDR is unset")
	}
}

func (env liveEndpoints) ckomClient(b *testing.B, protocol ckom.Protocol) *ckom.Client {
	b.Helper()
	cfg := ckom.Config{
		Protocol: protocol, Database: env.auth.Database,
		Auth: ckom.Auth{Username: env.auth.Username, Password: env.auth.Password},
		Pool: ckom.PoolConfig{MaxOpenConns: 1, MaxIdleConns: 1},
	}
	if protocol == ckom.ProtocolNative {
		env.requireNative(b)
		cfg.Addrs = []string{env.nativeAddr}
	} else {
		if env.httpURL == "" {
			b.Skip("CKOM_BENCH_HTTP_URL is unset")
		}
		cfg.Endpoints = []string{env.httpURL}
		cfg.DefaultHTTPFormat = "JSON"
	}
	client := openClient(b, cfg)
	check(b, client.Ping(b.Context()))
	return client
}

func (env liveEndpoints) nativeOptions(b *testing.B) *clickhouse.Options {
	b.Helper()
	env.requireNative(b)
	return &clickhouse.Options{
		Addr: []string{env.nativeAddr}, Auth: env.auth, Protocol: clickhouse.Native,
		MaxOpenConns: 1, MaxIdleConns: 1,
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
		Address: env.nativeAddr, Database: env.auth.Database,
		User: env.auth.Username, Password: env.auth.Password, Compression: compression,
	})
	check(b, err)
	b.Cleanup(func() { check(b, client.Close()) })
	return client
}

func (env liveEndpoints) uptraceClient(b *testing.B) *uptrace.DB {
	b.Helper()
	env.requireNative(b)
	client := uptrace.Connect(
		uptrace.WithAddr(env.nativeAddr), uptrace.WithDatabase(env.auth.Database),
		uptrace.WithUser(env.auth.Username), uptrace.WithPassword(env.auth.Password),
		uptrace.WithPoolSize(1), uptrace.WithCompression(false),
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

func openSQLCompat(b *testing.B, client *ckom.Client) *sql.DB {
	b.Helper()
	db, err := sqlcompat.OpenDB(client)
	check(b, err)
	b.Cleanup(func() { check(b, db.Close()) })
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	check(b, db.PingContext(b.Context()))
	return db
}

func (env liveEndpoints) controlClient(b *testing.B) *ckom.Client {
	if env.nativeAddr != "" {
		return env.ckomClient(b, ckom.ProtocolNative)
	}
	return env.ckomClient(b, ckom.ProtocolHTTP)
}

func measureWrite(b *testing.B, client *ckom.Client, table eventTable, write func()) {
	ctx := b.Context()
	count := ckom.From(table.table).CountRows()
	reset := func() {
		n, err := count.One(ctx, client)
		check(b, err)
		checkCount(b, int(n), liveRows)
		check(b, client.Exec(ctx, "TRUNCATE TABLE "+table.table.Name()))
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

func BenchmarkLiveWrite100k(b *testing.B) {
	env := getLiveEndpoints(b)
	control := env.controlClient(b)
	rows := make([]event, liveRows)
	start := time.Date(2025, time.January, 2, 3, 4, 5, 0, time.UTC)
	for i := range rows {
		rows[i] = event{uint64(i), fmt.Sprintf("event-%d", i%1_024), int64(i%2_001 - 1_000), float64(i%8_192) / 8, start.Add(time.Duration(i%86_400) * time.Second)}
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
		return "INSERT INTO " + table.table.Name() + " (" + columns + ")"
	}

	run("go-ckom/Native-TypedBatch", func(b *testing.B, table eventTable) func() {
		client := env.ckomClient(b, ckom.ProtocolNative)
		ctx := b.Context()
		return func() {
			batch, err := ckom.NewTypedBatch(ctx, client, table.table)
			check(b, err)
			defer func() { check(b, batch.Abort(ctx)) }()
			appendTyped(b, batch, table.id, id)
			appendTyped(b, batch, table.label, label)
			appendTyped(b, batch, table.delta, delta)
			appendTyped(b, batch, table.weight, weight)
			appendTyped(b, batch, table.eventAt, eventAt)
			check(b, batch.Send(ctx))
		}
	})

	for _, path := range []struct {
		name     string
		protocol ckom.Protocol
	}{
		{"Native-BatchWriter", ckom.ProtocolNative},
		{"HTTP-Native", ckom.ProtocolHTTP},
	} {
		run("go-ckom/"+path.name, func(b *testing.B, table eventTable) func() {
			client := env.ckomClient(b, path.protocol)
			ctx := b.Context()
			return func() {
				batch, err := ckom.Batch(ctx, client, table.table)
				check(b, err)
				defer func() { check(b, batch.Abort(ctx)) }()
				for _, row := range rows {
					check(b, batch.AppendRow(row.ID, row.Label, row.Delta, row.Weight, row.EventAt))
				}
				check(b, batch.Send(ctx))
			}
		})
	}

	run("go-ckom/HTTP-JSONEachRow", func(b *testing.B, table eventTable) func() {
		client := env.ckomClient(b, ckom.ProtocolHTTP)
		input := make([]map[string]any, liveRows)
		for i, row := range rows {
			input[i] = map[string]any{
				"id": row.ID, "label": row.Label, "delta": row.Delta,
				"weight": row.Weight, "event_at": row.EventAt,
			}
		}
		return func() { check(b, ckom.InsertJSONEachRow(b.Context(), client, table.table, input)) }
	})

	run("go-ckom/sqlcompat-Native-TxBatch", func(b *testing.B, table eventTable) func() {
		db := openSQLCompat(b, env.ckomClient(b, ckom.ProtocolNative))
		return func() { writeSQLBatch(b, db, insertSQL(table)+insertValues, rows) }
	})

	run("go-ckom/sqlcompat-Values", func(b *testing.B, table eventTable) func() {
		db := openSQLCompat(b, env.ckomClient(b, ckom.ProtocolNative))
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
				id: proto.ColUInt64(id), delta: proto.ColInt64(delta), weight: proto.ColFloat64(weight),
				eventAt: proto.ColDateTime{Location: time.UTC},
			}
			input := data.input()
			query := chgo.Query{Body: input.Into(table.table.Name()), Input: input}
			return func() {
				data.label.Reset()
				data.eventAt.Reset()
				for i := range label {
					data.label.Append(label[i])
					data.eventAt.Append(eventAt[i])
				}
				check(b, client.Do(b.Context(), query))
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
			_, err := client.NewInsert().Model(&rows).ModelTableExpr(table.table.Name()).Exec(b.Context())
			check(b, err)
		}
	})

	run("gorm-clickhouse/CreateInBatches", func(b *testing.B, table eventTable) func() {
		db := env.gormDB(b)
		return func() { check(b, db.Table(table.table.Name()).CreateInBatches(&rows, liveRows).Error) }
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
	defer tx.Rollback()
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
	name := table.table.Name()
	check(b, control.Exec(b.Context(), fmt.Sprintf(`INSERT INTO %s (%s)
SELECT number, concat('event-', toString(number %% 1024)),
       toInt64(number %% 2001) - 1000, toFloat64(number %% 8192) / 8,
       toDateTime('%s', 'UTC') + toUInt32(number %% 86400)
FROM numbers(%d)`, name, columns, timeText, liveRows)))
	base := ckom.From(table.table)
	selected := base.Select(table.id, table.label, table.delta, table.weight, table.eventAt)
	query := "SELECT " + columns + " FROM " + name
	run := func(name string, setup func(*testing.B) func()) {
		b.Run(name, func(b *testing.B) {
			read := setup(b)
			read()
			measureRows(b, liveRows, read)
		})
	}
	typedRead := func(b *testing.B, protocol ckom.Protocol, query ckom.QueryRows[event]) func() {
		client := env.ckomClient(b, protocol)
		return func() {
			rows, err := query.All(b.Context(), client)
			check(b, err)
			checkCount(b, len(rows), liveRows)
		}
	}
	bound := base.SelectRow(func(bind *ckom.RowBinder, row *event) {
		bind.Bind(table.id, &row.ID)
		bind.Bind(table.label, &row.Label)
		bind.Bind(table.delta, &row.Delta)
		bind.Bind(table.weight, &row.Weight)
		bind.Bind(table.eventAt, &row.EventAt)
	})
	run("go-ckom/Native-RowBinder", func(b *testing.B) func() {
		return typedRead(b, ckom.ProtocolNative, bound)
	})
	run("go-ckom/Native-ScanStructs", func(b *testing.B) func() {
		return typedRead(b, ckom.ProtocolNative, selected.ScanStructs[event]())
	})
	run("go-ckom/HTTP-JSON", func(b *testing.B) func() {
		return typedRead(b, ckom.ProtocolHTTP, bound)
	})
	run("go-ckom/sqlcompat-Native", func(b *testing.B) func() {
		return sqlRead(b, openSQLCompat(b, env.ckomClient(b, ckom.ProtocolNative)), query)
	})

	for _, mode := range protoModes {
		run("ch-go/"+mode.name, func(b *testing.B) func() {
			client := env.protoClient(b, mode.compression)
			data := eventColumns{eventAt: proto.ColDateTime{Location: time.UTC}}
			var count int
			q := chgo.Query{
				Body: query,
				Result: proto.Results{
					{Name: "id", Data: &data.id}, {Name: "label", Data: &data.label},
					{Name: "delta", Data: &data.delta}, {Name: "weight", Data: &data.weight},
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
					check(b, conn.Select(ctx, &rows, query))
					checkCount(b, len(rows), liveRows)
				}
			}
			return func() {
				rows, err := conn.Query(ctx, query)
				check(b, err)
				scanRows(b, rows)
			}
		})
	}

	run("clickhouse-go-v2/OpenDB", func(b *testing.B) func() {
		return sqlRead(b, env.officialDB(b), query)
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
