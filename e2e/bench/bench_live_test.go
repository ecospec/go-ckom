package bench_test

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	ckom "github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
	"github.com/MunMunMiao/go-ckom/sqlcompat"
	"github.com/shopspring/decimal"
)

const liveRows = 100_000

type benchmarkRow struct {
	ID        uint64         `ch:"id"`
	Label     string         `ch:"label"`
	Flags     []uint8        `ch:"flags"`
	CreatedAt time.Time      `ch:"created_at"`
	Amount    cktype.Decimal `ch:"amount"`
}

type driverRow struct {
	ID        uint64          `ch:"id"`
	Label     string          `ch:"label"`
	Flags     []uint8         `ch:"flags"`
	CreatedAt time.Time       `ch:"created_at"`
	Amount    decimal.Decimal `ch:"amount"`
}

func bindRow(id ckom.Expr[uint64], label ckom.Expr[string], flags ckom.Expr[[]uint8],
	createdAt ckom.Expr[time.Time], amount ckom.Expr[cktype.Decimal]) func(*ckom.RowBinder, *benchmarkRow) {
	return func(bind *ckom.RowBinder, row *benchmarkRow) {
		bind.Bind(id, &row.ID)
		bind.Bind(label, &row.Label)
		bind.Bind(flags, &row.Flags)
		bind.Bind(createdAt, &row.CreatedAt)
		bind.Bind(amount, &row.Amount)
	}
}

type benchmarkInputs struct {
	id        []uint64
	label     []string
	flags     [][]uint8
	createdAt []time.Time
	amount    []cktype.Decimal
}

func newInputs(n int) benchmarkInputs {
	input := benchmarkInputs{
		id: make([]uint64, n), label: make([]string, n), flags: make([][]uint8, n),
		createdAt: make([]time.Time, n), amount: make([]cktype.Decimal, n),
	}
	flags := []uint8{1, 2, 255}
	instant := time.Date(2025, time.January, 2, 3, 4, 5, 0, time.UTC)
	amount := cktype.MustParseDecimal(amountText)
	for i := range n {
		input.id[i] = uint64(i)
		input.label[i] = "bench-" + strconv.Itoa(i)
		input.flags[i] = flags
		input.createdAt[i] = instant
		input.amount[i] = amount
	}
	return input
}

type benchmarkTable struct {
	table     ckom.Table[ckom.NullEngine]
	id        ckom.WritableCol[uint64]
	label     ckom.WritableCol[string]
	flags     ckom.WritableCol[[]uint8]
	createdAt ckom.WritableCol[time.Time]
	amount    ckom.WritableCol[cktype.Decimal]
}

func newBenchmarkTable(name string) benchmarkTable {
	builder := ckom.NewTableBuilder(name, ckom.NewNullEngine())
	id := ckom.AddColumn(builder, ckom.Column("id", ckom.UInt64()))
	label := ckom.AddColumn(builder, ckom.Column("label", ckom.String()))
	flags := ckom.AddColumn(builder, ckom.Column("flags", ckom.Array(ckom.UInt8())))
	createdAt := ckom.AddColumn(builder, ckom.Column("created_at", ckom.DateTime("UTC")))
	amount := ckom.AddColumn(builder, ckom.Column("amount", ckom.Decimal(18, 4)))
	return benchmarkTable{builder.Build(), id, label, flags, createdAt, amount}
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

func sendTypedBatch(b *testing.B, client *ckom.Client, table benchmarkTable, input benchmarkInputs) {
	ctx := b.Context()
	batch, err := ckom.NewTypedBatch(ctx, client, table.table)
	check(b, err)
	defer func() { check(b, batch.Abort(ctx)) }()
	appendTyped(b, batch, table.id, input.id)
	appendTyped(b, batch, table.label, input.label)
	appendTyped(b, batch, table.flags, input.flags)
	appendTyped(b, batch, table.createdAt, input.createdAt)
	appendTyped(b, batch, table.amount, input.amount)
	checkCount(b, batch.Rows(), len(input.id))
	check(b, batch.Send(ctx))
}

func appendTyped[T any](b *testing.B, batch *ckom.TypedBatch, col ckom.WritableCol[T], values []T) {
	bound, err := ckom.BindBatchColumn(batch, col)
	check(b, err)
	check(b, bound.AppendSlice(values))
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

func (env liveEndpoints) ckomClient(b *testing.B, protocol ckom.Protocol, needsTable bool) *ckom.Client {
	b.Helper()
	cfg := ckom.Config{
		Protocol: protocol, Database: env.auth.Database,
		Auth: ckom.Auth{Username: env.auth.Username, Password: env.auth.Password},
		// Native temporary tables are visible to the connection that created them.
		Pool: ckom.PoolConfig{MaxOpenConns: 1, MaxIdleConns: 1},
	}
	if protocol == ckom.ProtocolNative {
		if env.nativeAddr == "" {
			b.Skip("CKOM_BENCH_NATIVE_ADDR is unset")
		}
		cfg.Addrs = []string{env.nativeAddr}
	} else {
		if env.httpURL == "" {
			b.Skip("CKOM_BENCH_HTTP_URL is unset")
		}
		cfg.Endpoints = []string{env.httpURL}
		cfg.DefaultHTTPFormat = "JSON"
		if needsTable {
			cfg.SessionID = ckom.CreateSessionID()
		}
	}
	client := openClient(b, cfg)
	check(b, client.Ping(b.Context()))
	return client
}

func (env liveEndpoints) nativeOptions(b *testing.B) *clickhouse.Options {
	b.Helper()
	if env.nativeAddr == "" {
		b.Skip("CKOM_BENCH_NATIVE_ADDR is unset")
	}
	return &clickhouse.Options{
		Addr: []string{env.nativeAddr}, Auth: env.auth, Protocol: clickhouse.Native,
		MaxOpenConns: 1, MaxIdleConns: 1,
	}
}

func createWriteTable(b *testing.B, exec func(context.Context, string) error) benchmarkTable {
	b.Helper()
	table := newBenchmarkTable("bench_" + ckom.CreateSessionID())
	create, err := ckom.CompileCreateTemporaryTable(table.table)
	check(b, err)
	drop, err := ckom.CompileDropTable(table.table, ckom.DropOptions{Temporary: true, IfExists: true})
	check(b, err)
	check(b, exec(b.Context(), create.Statement))
	b.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		check(b, exec(ctx, drop.Statement))
	})
	return table
}

func openSQLCompat(b *testing.B, client *ckom.Client) *sql.DB {
	b.Helper()
	db, err := sqlcompat.OpenDB(client)
	check(b, err)
	b.Cleanup(func() { check(b, db.Close()) })
	return db
}

func BenchmarkLiveWrite100k(b *testing.B) {
	env := getLiveEndpoints(b)
	input := newInputs(liveRows)

	b.Run("go-ckom/Native-TypedBatch", func(b *testing.B) {
		client := env.ckomClient(b, ckom.ProtocolNative, true)
		table := createWriteTable(b, func(ctx context.Context, sql string) error { return client.Exec(ctx, sql) })
		measureRows(b, liveRows, func() { sendTypedBatch(b, client, table, input) })
	})

	for _, path := range []struct {
		name     string
		protocol ckom.Protocol
	}{
		{"Native-BatchWriter", ckom.ProtocolNative},
		{"HTTP-Native", ckom.ProtocolHTTP},
	} {
		b.Run("go-ckom/"+path.name, func(b *testing.B) {
			client := env.ckomClient(b, path.protocol, true)
			table := createWriteTable(b, func(ctx context.Context, sql string) error { return client.Exec(ctx, sql) })
			ctx := b.Context()
			measureRows(b, liveRows, func() {
				batch, err := ckom.Batch(ctx, client, table.table)
				check(b, err)
				defer func() { check(b, batch.Abort(ctx)) }()
				for i, id := range input.id {
					check(b, batch.AppendRow(id, input.label[i], input.flags[i], input.createdAt[i], input.amount[i]))
				}
				check(b, batch.Send(ctx))
			})
		})
	}

	b.Run("go-ckom/HTTP-JSONEachRow", func(b *testing.B) {
		client := env.ckomClient(b, ckom.ProtocolHTTP, true)
		table := createWriteTable(b, func(ctx context.Context, sql string) error { return client.Exec(ctx, sql) })
		rows := make([]map[string]any, liveRows)
		for i, id := range input.id {
			rows[i] = map[string]any{
				"id": id, "label": input.label[i], "flags": input.flags[i],
				"created_at": input.createdAt[i], "amount": input.amount[i],
			}
		}
		ctx := b.Context()
		measureRows(b, liveRows, func() { check(b, ckom.InsertJSONEachRow(ctx, client, table.table, rows)) })
	})

	for _, path := range sqlcompatPaths {
		b.Run("go-ckom/sqlcompat/"+path.name, func(b *testing.B) {
			client := env.ckomClient(b, path.protocol, true)
			db := openSQLCompat(b, client)
			table := createWriteTable(b, func(ctx context.Context, query string) error {
				_, err := db.ExecContext(ctx, query)
				return err
			})
			ctx := b.Context()
			chunks := sqlcompatInsertChunks(table.table.Name(), input)
			measureRows(b, liveRows, func() {
				for _, query := range chunks {
					_, err := db.ExecContext(ctx, query)
					check(b, err)
				}
			})
		})
	}

	for _, mode := range []string{"Append", "AppendStruct"} {
		b.Run("clickhouse-go-v2/Native-PrepareBatch-"+mode, func(b *testing.B) {
			conn, err := clickhouse.Open(env.nativeOptions(b))
			check(b, err)
			b.Cleanup(func() { check(b, conn.Close()) })
			table := createWriteTable(b, func(ctx context.Context, sql string) error { return conn.Exec(ctx, sql) })
			insert := "INSERT INTO " + table.table.Name() + " (id, label, flags, created_at, amount)"
			rows := driverInputs(input)
			ctx := b.Context()
			measureRows(b, liveRows, func() {
				batch, err := conn.PrepareBatch(ctx, insert)
				check(b, err)
				defer func() {
					if !batch.IsSent() {
						check(b, batch.Close())
					}
				}()
				if mode == "AppendStruct" {
					for i := range rows {
						check(b, batch.AppendStruct(&rows[i]))
					}
				} else {
					for _, row := range rows {
						check(b, batch.Append(row.ID, row.Label, row.Flags, row.CreatedAt, row.Amount))
					}
				}
				check(b, batch.Send())
			})
		})
	}

	b.Run("clickhouse-go-v2/database-sql-OpenDB", func(b *testing.B) {
		db := clickhouse.OpenDB(env.nativeOptions(b))
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		b.Cleanup(func() { check(b, db.Close()) })
		table := createWriteTable(b, func(ctx context.Context, query string) error {
			_, err := db.ExecContext(ctx, query)
			return err
		})
		insert := "INSERT INTO " + table.table.Name() + " (id, label, flags, created_at, amount)"
		rows := driverInputs(input)
		ctx := b.Context()
		measureRows(b, liveRows, func() {
			tx, err := db.BeginTx(ctx, nil)
			check(b, err)
			defer tx.Rollback()
			stmt, err := tx.PrepareContext(ctx, insert)
			check(b, err)
			defer func() { check(b, stmt.Close()) }()
			for _, row := range rows {
				_, err := stmt.ExecContext(ctx, row.ID, row.Label, row.Flags, row.CreatedAt, row.Amount)
				check(b, err)
			}
			check(b, tx.Commit())
		})
	})
}

var sqlcompatPaths = [...]struct {
	name     string
	protocol ckom.Protocol
}{
	{"Native", ckom.ProtocolNative},
	{"HTTP", ckom.ProtocolHTTP},
}

func driverInputs(input benchmarkInputs) []driverRow {
	rows := make([]driverRow, len(input.id))
	amount := decimal.RequireFromString(amountText)
	for i, id := range input.id {
		rows[i] = driverRow{id, input.label[i], input.flags[i], input.createdAt[i], amount}
	}
	return rows
}

func sqlcompatInsertChunks(tableName string, input benchmarkInputs) []string {
	const chunkSize = 1_000
	prefix := "INSERT INTO " + tableName + " (id, label, flags, created_at, amount) VALUES "
	chunks := make([]string, 0, (len(input.id)+chunkSize-1)/chunkSize)
	for start := 0; start < len(input.id); start += chunkSize {
		var sql strings.Builder
		sql.Grow(chunkSize * 80)
		sql.WriteString(prefix)
		end := min(start+chunkSize, len(input.id))
		for i := start; i < end; i++ {
			if i != start {
				sql.WriteByte(',')
			}
			// Labels and scalar literals are generated by this fixture.
			flags := input.flags[i]
			fmt.Fprintf(&sql, "(%d,'%s',[%d,%d,%d],'%s',%s)",
				input.id[i], input.label[i], flags[0], flags[1], flags[2], timeText, amountText)
		}
		chunks = append(chunks, sql.String())
	}
	return chunks
}

func BenchmarkLiveRead100k(b *testing.B) {
	env := getLiveEndpoints(b)
	q := ckom.FromTableFn(fn.Numbers(liveRows))
	id := projection("number", "id", ckom.UInt64())
	label := projection("concat('bench-', toString(number))", "label", ckom.String())
	flags := projection("CAST([1, 2, 255] AS Array(UInt8))", "flags", ckom.Array(ckom.UInt8()))
	createdAt := projection("toDateTime('"+timeText+"', 'UTC')", "created_at", ckom.DateTime("UTC"))
	amount := projection("CAST('"+amountText+"' AS Decimal(18, 4))", "amount", ckom.Decimal(18, 4))
	selected := q.Select(id, label, flags, createdAt, amount)
	compiled, err := selected.ToSQL()
	check(b, err)

	for _, path := range []struct {
		name     string
		protocol ckom.Protocol
	}{
		{"Native-RowBinder", ckom.ProtocolNative},
		{"HTTP-JSON", ckom.ProtocolHTTP},
	} {
		b.Run("go-ckom/"+path.name, func(b *testing.B) {
			client := env.ckomClient(b, path.protocol, false)
			query := q.SelectRow(bindRow(id, label, flags, createdAt, amount))
			readTypedRows(b, client, query)
		})
	}

	b.Run("go-ckom/Native-ScanStructs", func(b *testing.B) {
		client := env.ckomClient(b, ckom.ProtocolNative, false)
		readTypedRows(b, client, selected.ScanStructs[benchmarkRow]())
	})

	for _, path := range sqlcompatPaths {
		b.Run("go-ckom/sqlcompat/"+path.name, func(b *testing.B) {
			client := env.ckomClient(b, path.protocol, false)
			db := openSQLCompat(b, client)
			ctx := b.Context()
			measureRows(b, liveRows, func() {
				rows, err := db.QueryContext(ctx, compiled.Statement)
				check(b, err)
				var row benchmarkRow
				var flags, amount string
				scanRows(b, rows, &row.ID, &row.Label, &flags, &row.CreatedAt, &amount)
			})
		})
	}

	b.Run("clickhouse-go-v2/Native-Query", func(b *testing.B) {
		conn, err := clickhouse.Open(env.nativeOptions(b))
		check(b, err)
		b.Cleanup(func() { check(b, conn.Close()) })
		ctx := b.Context()
		check(b, conn.Ping(ctx))
		measureRows(b, liveRows, func() {
			rows, err := conn.Query(ctx, compiled.Statement)
			check(b, err)
			var row driverRow
			scanRows(b, rows, &row.ID, &row.Label, &row.Flags, &row.CreatedAt, &row.Amount)
		})
	})

	b.Run("clickhouse-go-v2/database-sql-OpenDB", func(b *testing.B) {
		db := clickhouse.OpenDB(env.nativeOptions(b))
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		b.Cleanup(func() { check(b, db.Close()) })
		ctx := b.Context()
		check(b, db.PingContext(ctx))
		measureRows(b, liveRows, func() {
			rows, err := db.QueryContext(ctx, compiled.Statement)
			check(b, err)
			var row driverRow
			scanRows(b, rows, &row.ID, &row.Label, &row.Flags, &row.CreatedAt, &row.Amount)
		})
	})
}

func projection[T any](sql, name string, typ ckom.DataType[T]) ckom.Expr[T] {
	return ckom.As(ckom.RawExpr(ckom.RawFragment(sql), typ), name)
}

func readTypedRows(b *testing.B, client *ckom.Client, query ckom.QueryRows[benchmarkRow]) {
	ctx := b.Context()
	measureRows(b, liveRows, func() {
		rows, err := query.All(ctx, client)
		check(b, err)
		checkCount(b, len(rows), liveRows)
	})
}

func scanRows(b *testing.B, rows interface {
	Next() bool
	Scan(...any) error
	Err() error
	Close() error
}, dest ...any) {
	defer func() {
		if err := rows.Close(); err != nil {
			b.Error(err)
		}
	}()
	var count int
	for rows.Next() {
		check(b, rows.Scan(dest...))
		count++
	}
	check(b, rows.Err())
	checkCount(b, count, liveRows)
}

// BenchmarkLiveSQLCompatInsert compares a 100,000-row batch with a bounded sample
// of single-row executions of the same prepared INSERT.
func BenchmarkLiveSQLCompatInsert(b *testing.B) {
	env := getLiveEndpoints(b)
	input := newInputs(liveRows)
	for _, batch := range []bool{true, false} {
		name := "SingleRow"
		if batch {
			name = "TxBatch"
		}
		b.Run(name, func(b *testing.B) {
			client := env.ckomClient(b, ckom.ProtocolNative, true)
			db := openSQLCompat(b, client)
			table := createWriteTable(b, func(ctx context.Context, query string) error {
				_, err := db.ExecContext(ctx, query)
				return err
			})
			ctx := b.Context()
			insert := "INSERT INTO " + table.table.Name() + " (id, label) VALUES (?, ?)"
			if batch {
				measureRows(b, liveRows, func() {
					tx, err := db.BeginTx(ctx, nil)
					check(b, err)
					defer tx.Rollback()
					stmt, err := tx.PrepareContext(ctx, insert)
					check(b, err)
					for i, id := range input.id {
						_, err := stmt.ExecContext(ctx, id, input.label[i])
						check(b, err)
					}
					check(b, tx.Commit())
				})
			} else {
				stmt, err := db.PrepareContext(ctx, insert)
				check(b, err)
				defer stmt.Close()
				const sampleRows = 200
				measureRows(b, sampleRows, func() {
					for i, id := range input.id[:sampleRows] {
						_, err := stmt.ExecContext(ctx, id, input.label[i])
						check(b, err)
					}
				})
			}
		})
	}
}
