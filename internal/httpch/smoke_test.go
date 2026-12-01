package httpch

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/nativeblock"
)

func TestLiveClickHouse263HTTPSmoke(t *testing.T) {
	host := os.Getenv("CKOM_HTTP_SMOKE_URL")
	if host == "" {
		t.Skip("CKOM_HTTP_SMOKE_URL not set")
	}
	tr := testTransport(t, Config{Host: host, RequestTimeout: 10 * time.Second})
	if err := tr.Ping(t.Context()); err != nil {
		t.Fatal(err)
	}
	command := func(t *testing.T, sql string) *CommandResult {
		t.Helper()
		result, err := tr.Command(t.Context(), CommandRequest{QueryRequest: QueryRequest{SQL: sql}})
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return result
	}
	version := strings.TrimSpace(string(command(t, "SELECT version() FORMAT TabSeparated").Body))
	if !strings.HasPrefix(version, "26.3.") {
		t.Fatalf("ClickHouse version = %q, want 26.3.x", version)
	}
	t.Logf("ClickHouse %s responded to Ping and Command", version)

	db := fmt.Sprintf("ckom_http_smoke_%x", time.Now().UnixNano())
	command(t, "CREATE DATABASE IF NOT EXISTS "+db)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, sql := range []string{
			"DROP TABLE IF EXISTS " + db + ".native_rows",
			"DROP TABLE IF EXISTS " + db + ".binary_rows",
			"DROP TABLE IF EXISTS " + db + ".json_rows",
			"DROP DATABASE IF EXISTS " + db,
		} {
			if _, err := tr.Command(ctx, CommandRequest{QueryRequest: QueryRequest{SQL: sql}}); err != nil {
				t.Errorf("%s: %v", sql, err)
			}
		}
	})
	command(t, "CREATE TABLE "+db+".native_rows (id UInt64, tag String, score Float64, ts DateTime64(3), nums Array(Int32), note Nullable(String)) ENGINE = Memory")
	command(t, "CREATE TABLE "+db+".binary_rows (id UInt64, tag String) ENGINE = Memory")
	command(t, "CREATE TABLE "+db+".json_rows (id UInt64, tag String) ENGINE = Memory")

	ts := cktype.MustParseDateTime64("2026-01-02 03:04:05.678", 3)
	for i, tc := range []struct {
		name, encoding string
		mode           Compression
	}{
		{"plain", "", CompressionNone},
		{"LZ4", "", CompressionLZ4},
		{"gzip", "gzip", CompressionGzip},
		{"deflate", "deflate", CompressionDeflate},
	} {
		t.Run("Native/"+tc.name, func(t *testing.T) {
			firstID := uint64(2*i + 1)
			want := [][]any{
				{firstID, "__exception__", 1.25, ts, []any{int32(-3), int32(9)}, nil},
				{firstID + 1, "second", -2.5, ts, []any{}, "present"},
			}
			var cols []nativeblock.NamedColumn
			for col, spec := range []struct{ name, kind string }{
				{"id", "UInt64"}, {"tag", "String"}, {"score", "Float64"}, {"ts", "DateTime64(3)"},
				{"nums", "Array(Int32)"}, {"note", "Nullable(String)"},
			} {
				c, err := nativeblock.InferColumn(spec.kind)
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range want {
					if err := c.AppendAny(row[col]); err != nil {
						t.Fatal(err)
					}
				}
				cols = append(cols, nativeblock.NamedColumn{Name: spec.name, Column: c})
			}
			block, err := nativeblock.NewBlock(cols...)
			if err != nil {
				t.Fatal(err)
			}
			// The SQL URL holds the INSERT statement and the body uses RevisionHTTP.
			opts := RequestOptions{Compression: &tc.mode, RequestCompression: &tc.mode}
			req := InsertRequest{Table: db + ".native_rows", RequestOptions: opts}
			if err := tr.InsertNative(t.Context(), req, block); err != nil {
				t.Fatalf("insert: %+v", err)
			}

			if tc.mode == CompressionLZ4 {
				opts.RequestCompression = nil
			}
			stream, err := tr.QueryNative(t.Context(), QueryRequest{
				SQL:            fmt.Sprintf("SELECT * FROM %s.native_rows WHERE id BETWEEN %d AND %d ORDER BY id", db, firstID, firstID+1),
				RequestOptions: opts,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			if meta := stream.Meta(); meta.Format != "Native" || meta.Headers.Get("Content-Encoding") != tc.encoding {
				t.Fatalf("Native response metadata = %+v", meta)
			}
			count := 0
			for stream.Next() {
				b := stream.Block()
				if len(b.Columns) != len(cols) {
					t.Fatalf("Native columns = %v", b.Columns)
				}
				for j, col := range b.Columns {
					if col.Name != cols[j].Name || col.Column.Type() != cols[j].Column.Type() {
						t.Fatalf("Native column %d = %s %s", j, col.Name, col.Column.Type())
					}
				}
				for row := range b.Rows {
					if count >= len(want) {
						t.Fatal("unexpected extra Native row")
					}
					for j, col := range b.Columns {
						got := col.Column.RowAny(row)
						if d, ok := got.(cktype.DateTime64); ok && d.Equal(ts) && d.Precision() == 3 {
							got = ts
						}
						if !reflect.DeepEqual(got, want[count][j]) {
							t.Fatalf("row %d %s = %#v, want %#v", count, col.Name, got, want[count][j])
						}
					}
					count++
				}
			}
			if stream.Err() != nil || count != len(want) || stream.DeliveredRows() != int64(count) || stream.DeliveredBlocks() < 1 {
				t.Fatalf("Native completion: %d rows, %d blocks, %v", count, stream.DeliveredBlocks(), stream.Err())
			}
		})
	}

	t.Run("RowBinary", func(t *testing.T) {
		schema := []chtype.ColumnSchema{{Name: "id", Type: chtype.MustParse("UInt64")}, {Name: "tag", Type: chtype.MustParse("String")}}
		want := [][]any{{uint64(1), "one"}, {uint64(2), "two"}}
		if err := tr.InsertRowBinary(t.Context(), InsertRequest{Table: db + ".binary_rows"}, schema, false,
			func(_ context.Context, emit func([]any) error) error {
				for _, row := range want {
					if err := emit(row); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
			t.Fatal(err)
		}

		req := QueryRequest{SQL: "SELECT id, tag FROM " + db + ".binary_rows ORDER BY id"}
		for _, named := range []bool{false, true} {
			var stream *RowBinaryStream
			var err error
			if named {
				stream, err = tr.QueryRowBinaryWithNamesAndTypes(t.Context(), req)
			} else {
				stream, err = tr.QueryRowBinary(t.Context(), req, schema)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			if !reflect.DeepEqual(stream.Columns(), schema) {
				t.Fatalf("RowBinary schema = %v", stream.Columns())
			}
			for _, row := range want {
				if !stream.Next() || !reflect.DeepEqual(stream.Row(), row) {
					t.Fatalf("RowBinary row = %v, err = %v", stream.Row(), stream.Err())
				}
			}
			if stream.Next() || stream.Err() != nil || stream.DeliveredRows() != 2 {
				t.Fatalf("RowBinary completion: %d rows, %v", stream.DeliveredRows(), stream.Err())
			}
		}
	})

	t.Run("JSON totals", func(t *testing.T) {
		doc, err := tr.QueryJSON(t.Context(), QueryRequest{
			SQL: "SELECT number % 2 AS bucket, sum(number) AS n FROM numbers(3) GROUP BY bucket WITH TOTALS ORDER BY bucket",
		})
		if err != nil {
			t.Fatal(err)
		}
		meta := []JSONMetaColumn{{Name: "bucket", Type: "UInt8"}, {Name: "n", Type: "UInt64"}}
		if !reflect.DeepEqual(doc.Meta, meta) || doc.Rows != 2 || len(doc.Data) != 2 || doc.MetaHeaders.Format != "JSON" {
			t.Fatalf("JSON envelope = %+v", doc)
		}
		var totals struct {
			Bucket uint8  `json:"bucket"`
			N      string `json:"n"`
		}
		if err := json.Unmarshal(doc.Totals, &totals); err != nil || totals.Bucket != 0 || totals.N != "3" ||
			string(doc.Data[0]["bucket"]) != "0" || string(doc.Data[0]["n"]) != `"2"` ||
			string(doc.Data[1]["bucket"]) != "1" || string(doc.Data[1]["n"]) != `"1"` ||
			doc.Statistics == nil || doc.Statistics.RowsRead != 3 || doc.Statistics.BytesRead == 0 || doc.Statistics.Elapsed <= 0 {
			t.Fatalf("JSON data, totals or statistics = %+v", doc)
		}
	})

	t.Run("JSONEachRow", func(t *testing.T) {
		want := []string{`{"id":"1","tag":"__exception__"}`, `{"id":"2","tag":"normal"}`}
		if err := tr.InsertJSONEachRow(t.Context(), InsertRequest{Table: db + ".json_rows"}, [][]byte{[]byte(want[0]), []byte(want[1])}); err != nil {
			t.Fatal(err)
		}
		stream, err := tr.QueryJSONEachRow(t.Context(), QueryRequest{SQL: "SELECT id, tag FROM " + db + ".json_rows ORDER BY id"})
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()
		for _, row := range want {
			if !stream.Next() || string(stream.Row()) != row {
				t.Fatalf("JSONEachRow = %s, err = %v", stream.Row(), stream.Err())
			}
		}
		if stream.Next() || stream.Err() != nil || stream.DeliveredRows() != 2 {
			t.Fatalf("JSONEachRow completion: %d rows, %v", stream.DeliveredRows(), stream.Err())
		}
	})

	t.Run("Typed parameters", func(t *testing.T) {
		doc, err := tr.QueryJSON(t.Context(), QueryRequest{
			SQL: "SELECT {id:UInt64} AS id, {tag:String} AS tag, toUnixTimestamp64Milli({ts:DateTime64(3)}) AS ticks, {nums:Array(Int32)} AS nums",
			Params: map[string]Param{
				"id":   {Type: chtype.MustParse("UInt64"), Value: uint64(1<<63 + 7)},
				"tag":  {Type: chtype.MustParse("String"), Value: "a+b%\t\n'\\z"},
				"ts":   {Type: chtype.MustParse("DateTime64(3)"), Value: ts},
				"nums": {Type: chtype.MustParse("Array(Int32)"), Value: []int32{-3, 4}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if doc.Rows != 1 || len(doc.Data) != 1 {
			t.Fatalf("typed parameter rows = %+v", doc)
		}
		row := doc.Data[0]
		var tag string
		if err := json.Unmarshal(row["tag"], &tag); err != nil || tag != "a+b%\t\n'\\z" ||
			string(row["id"]) != `"9223372036854775815"` || string(row["ticks"]) != fmt.Sprintf("%q", fmt.Sprint(ts.Ticks())) ||
			string(row["nums"]) != "[-3,4]" {
			t.Fatalf("typed parameter values = %v, %v", row, err)
		}
	})

	t.Run("Session reuse", func(t *testing.T) {
		opts := RequestOptions{SessionID: db, SessionTimeout: 30}
		created, err := tr.Command(t.Context(), CommandRequest{QueryRequest: QueryRequest{
			SQL: "CREATE TEMPORARY TABLE session_rows (id UInt64) ENGINE = Memory", RequestOptions: opts,
		}})
		if err != nil || created.Meta.SessionID != opts.SessionID {
			t.Fatalf("create temporary table = %+v, %v", created, err)
		}
		opts.SessionCheck = true
		if err := tr.InsertJSONEachRow(t.Context(), InsertRequest{Table: "session_rows", RequestOptions: opts}, [][]byte{[]byte(`{"id":42}`)}); err != nil {
			t.Fatal(err)
		}
		doc, err := tr.QueryJSON(t.Context(), QueryRequest{SQL: "SELECT id FROM session_rows", RequestOptions: opts})
		if err != nil {
			t.Fatal(err)
		}
		if doc.MetaHeaders.SessionID != opts.SessionID || len(doc.Data) != 1 || string(doc.Data[0]["id"]) != `"42"` {
			t.Fatalf("temporary table query = %+v", doc)
		}
		if _, err := tr.Command(t.Context(), CommandRequest{QueryRequest: QueryRequest{
			SQL: "DROP TEMPORARY TABLE session_rows", RequestOptions: opts,
		}}); err != nil {
			t.Fatal(err)
		}
	})

	lateQuery := QueryRequest{
		SQL: "SELECT number, throwIf(number >= 2, 'smoke_boom') AS guard FROM system.numbers LIMIT 5 SETTINGS max_block_size = 1, max_threads = 1",
	}
	checkLate := func(t *testing.T, rows int64, meta ResponseMeta, err error) {
		t.Helper()
		e := mustError(t, err, KindRequestFailed, StateRejected)
		tag := meta.Headers.Get("X-ClickHouse-Exception-Tag")
		if rows < 1 || tag == "" || e.HTTPStatus != http.StatusOK ||
			e.ClickHouseCode != 395 || e.ClickHouseName != "FUNCTION_THROW_IF_VALUE_IS_NON_ZERO" || !strings.Contains(e.ResponseText, "smoke_boom") {
			t.Fatalf("tagged exception: %d rows, tag %q, error %#v", rows, tag, e)
		}
		t.Logf("HTTP %d delivered %d rows before ClickHouse error %d (%s), with an exception tag", e.HTTPStatus, rows, e.ClickHouseCode, e.ClickHouseName)
	}
	t.Run("Tagged 200 JSONEachRow", func(t *testing.T) {
		stream, err := tr.QueryJSONEachRow(t.Context(), lateQuery)
		if err != nil {
			t.Fatalf("open stream: %v", err)
		}
		defer stream.Close()
		rows := 0
		for stream.Next() {
			want := fmt.Sprintf(`{"number":"%d","guard":0}`, rows)
			if string(stream.Row()) != want {
				t.Fatalf("prefix row = %s, want %s", stream.Row(), want)
			}
			rows++
		}
		if rows != 2 {
			t.Fatalf("JSONEachRow delivered %d prefix rows, want 2", rows)
		}
		checkLate(t, stream.DeliveredRows(), stream.Meta(), stream.Err())
	})
	t.Run("Tagged 200 Native LZ4", func(t *testing.T) {
		// Incompressible rows fill the server's compression and HTTP buffers before throwIf runs.
		req := QueryRequest{
			SQL:            "SELECT number, randomString(262144) AS payload, throwIf(number >= 12, 'smoke_boom') AS guard FROM system.numbers LIMIT 15 SETTINGS max_block_size = 1, max_threads = 1",
			RequestOptions: RequestOptions{Compression: new(CompressionLZ4)},
		}
		stream, err := tr.QueryNative(t.Context(), req)
		if err != nil {
			t.Fatalf("open stream: %v", err)
		}
		defer stream.Close()
		var number uint64
		for stream.Next() {
			b := stream.Block()
			for row := range b.Rows {
				if got := b.Columns[0].Column.RowAny(row); got != number || number >= 12 {
					t.Fatalf("prefix Native number = %v, want %d", got, number)
				}
				number++
			}
		}
		checkLate(t, stream.DeliveredRows(), stream.Meta(), stream.Err())
	})
}
