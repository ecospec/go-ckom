package ckhttp_test

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/nativeblock"
	"github.com/ecospec/go-ckom/internal/wire"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type eventsTable struct {
	schema.Table[eventsTable, schema.CapMergeTree]
	ID   schema.Col[int64]
	Name schema.Col[string]
}

var events = schema.Define("events", func(t *eventsTable, d *schema.Def[schema.CapMergeTree]) {
	t.ID, t.Name = d.Col("id", schema.Int64()), d.Col("name", schema.String())
	d.Engine(schema.MergeTree())
	d.OrderBy(t.ID)
})

type idNameRow struct {
	ID   int64  `ch:"id"`
	Name string `ch:"name"`
}

type pluginRec struct {
	mu     sync.Mutex
	starts []ckexec.QueryStartEvent
	ends   []ckexec.QueryFinishEvent
}

func (r *pluginRec) Start(ctx context.Context, ev ckexec.QueryStartEvent) ckexec.QueryScope {
	r.mu.Lock()
	r.starts = append(r.starts, ev)
	r.mu.Unlock()
	return ckexec.QueryScope{Context: ctx, Finish: func(fe ckexec.QueryFinishEvent) { r.mu.Lock(); r.ends = append(r.ends, fe); r.mu.Unlock() }}
}
func assert(t *testing.T, cond bool, format string, args ...any) {
	if !cond {
		t.Helper()
		t.Fatalf(format, args...)
	}
}
func must[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T { t.Helper(); assert(t, err == nil, "%v", err); return v }
}

func TestHTTPFormatsAuthFailoverExtTablesAndErrors(t *testing.T) {
	dead := httptest.NewServer(nil)
	dead.Close()

	natBlk, _ := nativeblock.NewBlock(nativeblock.NamedColumn{Name: "id", Column: &nativeblock.ColInt64{Data: []int64{7, 8}}}, nativeblock.NamedColumn{Name: "name", Column: &nativeblock.ColString{Data: []string{"n1", "n2"}}})
	var natBuf bytes.Buffer
	_ = natBlk.EncodeTo(&natBuf, nativeblock.RevisionTCP)
	rbBuf := wire.NewWriter(nil)
	_ = chtype.WriteRowBinaryHeader(rbBuf, []chtype.ColumnSchema{{Name: "id", Type: chtype.MustParse("Int64")}, {Name: "name", Type: chtype.MustParse("String")}})
	_ = chtype.WriteRowBinaryValue(rbBuf, chtype.MustParse("Int64"), int64(99))
	_ = chtype.WriteRowBinaryValue(rbBuf, chtype.MustParse("String"), "rb_ok")
	const excTag, excMsg = "exc_42", "Code: 241. DB::Exception: limit (MEMORY_LIMIT_EXCEEDED)\n"
	canned := []struct {
		match, hdrK, hdrV string
		status            int
		body              []byte
	}{
		{"TAGGED_ERR", "X-ClickHouse-Exception-Tag", excTag, 200, []byte(fmt.Sprintf("{\"id\":1,\"name\":\"ok\"}\n\r\n__exception__\r\n%s\r\n%s%d %s\r\n__exception__\r\n", excTag, excMsg, len(excMsg), excTag))},
		{"LEGACY_EXC", "", "", 200, []byte("{\"id\":1,\"name\":\"x\"}\nCode: 60. DB::Exception: missing (UNKNOWN_TABLE)\n")},
		{"TIMEOUT_159", "X-ClickHouse-Exception-Code", "159", 500, []byte("Code: 159. DB::Exception: Timeout exceeded (TIMEOUT_EXCEEDED)")},
		{"BAD_CELL", "", "", 200, []byte(`{"meta":[{"name":"id","type":"Int64"}],"data":[{"id":"bad"}],"rows":1}`)},
		{"RAW_WITH_TOTALS", "", "", 200, []byte(`{"meta":[{"name":"k","type":"String"},{"name":"dec","type":"Decimal(20, 5)"},{"name":"dyn","type":"Dynamic"},{"name":"v","type":"Variant(Int64, String)"}],"data":[{"k":"a","dec":"10.50000","dyn":"gw","v":42}],"totals":{"k":"ALL","dec":"10.50000","dyn":99,"v":"t"},"rows":1}`)},
		{"FORMAT Native", "X-ClickHouse-Summary", `{"read_rows":"2","read_bytes":"32"}`, 200, natBuf.Bytes()},
		{"FORMAT RowBinaryWithNamesAndTypes", "", "", 200, rbBuf.Bytes()},
		{"FORMAT JSONEachRow", "", "", 200, []byte("{\"id\":10,\"name\":\"jer1\"}\n{\"id\":11,\"name\":\"jer2\"}\n")},
		{"FORMAT JSON", "", "", 200, []byte(`{"meta":[{"name":"id","type":"Int64"},{"name":"name","type":"String"}],"data":[{"id":"1","name":"a"},{"id":"2","name":"b"}],"totals":{"id":"3","name":"TOTAL"},"extremes":{"min":{"id":"1","name":"a"},"max":{"id":"2","name":"b"}},"rows":2,"statistics":{"elapsed":0.002,"rows_read":2,"bytes_read":16}}`)},
	}

	var mu sync.Mutex
	var sawTrace, sawAuth, sawExtStruct, sawExtBody string
	lock := func(fn func()) { mu.Lock(); fn(); mu.Unlock() }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ping" {
			_, _ = w.Write([]byte("Ok.\n"))
			return
		}
		lock(func() { sawTrace, sawAuth = r.Header.Get("Traceparent"), r.Header.Get("Authorization") })
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") && r.ParseMultipartForm(1<<20) == nil {
			f, _, _ := r.FormFile("ext_allow")
			b, _ := io.ReadAll(f)
			_ = f.Close()
			lock(func() { sawExtStruct, sawExtBody = r.URL.Query().Get("ext_allow_structure"), string(b) })
			w.Header().Set("X-ClickHouse-Format", "JSON")
			_, _ = w.Write([]byte(`{"meta":[{"name":"id","type":"Int64"}],"data":[{"id":"9"}],"rows":1}`))
			return
		}
		body, _ := io.ReadAll(r.Body)
		sqlText := cmp.Or(r.URL.Query().Get("query"), string(body))
		for _, c := range canned {
			if strings.Contains(sqlText, c.match) {
				if c.hdrK != "" {
					w.Header().Set(c.hdrK, c.hdrV)
				}
				w.WriteHeader(c.status)
				_, _ = w.Write(c.body)
				return
			}
		}
	}))
	defer srv.Close()

	client := must(ckhttp.Open(ckhttp.Config{Endpoints: []string{dead.URL, srv.URL}, Failover: ckhttp.FailoverInOrder, Auth: ckhttp.Auth{Mode: ckhttp.AuthBearer, BearerToken: "tok_abc"}, Plugins: []ckexec.QueryPlugin{&pluginRec{}}}))(t)
	defer client.Close()
	assert(t, client.Ping(t.Context()) == nil, "ping")
	const tp = "00-0102030405060708090a0b0c0d0e0f10-1112131415161718-01"
	tc, _ := ckexec.ParseTraceparent(tp)
	ctx, q := ckexec.ContextWithTrace(t.Context(), tc), query.From(events).Select(events.ID, events.Name)

	res := must(ckexec.ScanStructs[idNameRow](ctx, client, q))(t)
	assert(t, len(res.Rows) == 2 && res.Rows[0].ID == 7 && sawTrace == tp && sawAuth == "Bearer tok_abc", "Native: %+v", res.Rows)
	res = must(ckexec.ScanStructs[idNameRow](ctx, client, q, ckexec.WithFormat("RowBinaryWithNamesAndTypes")))(t)
	assert(t, len(res.Rows) == 1 && res.Rows[0].Name == "rb_ok", "RowBinary: %+v", res.Rows)
	res = must(ckexec.ScanStructs[idNameRow](ctx, client, q, ckexec.WithFormat("JSONEachRow")))(t)
	assert(t, len(res.Rows) == 2 && res.Rows[1].Name == "jer2", "JSONEachRow: %+v", res.Rows)
	res = must(ckexec.ScanStructs[idNameRow](ctx, client, q.GroupBy(events.ID, events.Name).WithTotals()))(t)
	assert(t, len(res.Totals) == 1 && res.Totals[0].Name == "TOTAL" && len(res.Extremes) == 2, "TOTALS: %+v", res)

	st := must(client.QueryBlocks(ctx, query.CompiledPlan{Statement: "SELECT k, dec, dyn, v FROM RAW_WITH_TOTALS GROUP BY k WITH TOTALS"}))(t)
	blk := must(st.NextBlock(ctx))(t)
	decs, ok1 := ckexec.ColSliceAt[cktype.Decimal](blk, 1)
	dyns, ok2 := ckexec.ColSliceAt[cktype.Dynamic](blk, 2)
	vars, ok3 := ckexec.ColSliceAt[cktype.Variant](blk, 3)
	tot, hasTot := st.Totals()
	assert(t, ok1 && decs[0].String() == "10.50000" && ok2 && dyns[0].Value() == "gw" && ok3 && vars[0].Value() == int64(42) && hasTot && tot.Rows() == 1, "typed JSON")
	_ = st.Close()

	v := must(ckexec.ScalarPlan[int64](ctx, client, query.CompiledPlan{
		Statement: "SELECT id FROM ext_allow FORMAT JSON",
		ExternalTables: []query.ExternalTableSpec{query.NewExternalTable("ext_allow", "TabSeparated",
			[]query.ExternalTableColumn{query.ExternalCol("id", schema.Int64()), query.ExternalCol("label", schema.String())}, []byte("9\tok\n"))},
	}))(t)
	assert(t, v == 9 && sawExtStruct == "id Int64, label String" && sawExtBody == "9\tok\n", "ext=%d (%q/%q)", v, sawExtStruct, sawExtBody)

	for _, tc := range []struct {
		sql, format string
		code        int
		kind        ckexec.ErrorKind
	}{{"SELECT id, name FROM TAGGED_ERR", "JSONEachRow", 241, ckexec.ErrorKindRequestFailed}, {"SELECT id FROM LEGACY_EXC", "JSONEachRow", 60, ckexec.ErrorKindRequestFailed}, {"SELECT * FROM TIMEOUT_159", "", 159, ckexec.ErrorKindTimeout}} {
		var err error
		if tc.format == "" {
			_, err = client.ExecPlan(ctx, query.CompiledPlan{Statement: tc.sql})
		} else {
			_, err = ckexec.ScanPlanStructs[idNameRow](ctx, client, query.CompiledPlan{Statement: tc.sql}, ckexec.WithFormat(tc.format))
		}
		ce, matched := ckexec.AsClickHouseError(err)
		assert(t, matched && ce.ClickHouseCode == tc.code && ce.Kind == tc.kind, "%s: (%+v, %v)", tc.sql, ce, err)
	}
	_, err := ckexec.ScanPlanStructs[idNameRow](ctx, client, query.CompiledPlan{Statement: "SELECT id FROM BAD_CELL"}, ckexec.WithFormat("JSON"))
	_, dsnErr := ckhttp.OpenDSN("clickhouse://localhost:9000/default")
	assert(t, ckexec.IsDecodeError(err) && dsnErr != nil, "decode=%v dsn=%v", err, dsnErr)
}

func TestHTTPInsertsAbortAndSessionRecovery(t *testing.T) {
	var totalRows, committedAborts atomic.Int64
	var mu sync.Mutex
	var gotJSON, killedQID string
	lock := func(fn func()) { mu.Lock(); fn(); mu.Unlock() }
	probeAttempts, streamDone := 0, make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		sqlText := cmp.Or(q, string(body))
		switch {
		case strings.Contains(q, "FORMAT JSONEachRow"):
			lock(func() { gotJSON = string(body) })
		case strings.Contains(q, "INSERT INTO"):
			if r.Header.Get("X-Mode") == "abort" {
				committedAborts.Add(1)
				return
			}
			br := bytes.NewReader(body)
			for wr := wire.NewReader(br); br.Len() > 0; {
				var blk nativeblock.Block
				if err := blk.Decode(wr, nativeblock.RevisionHTTP); err != nil {
					http.Error(w, err.Error(), 400)
					return
				}
				totalRows.Add(int64(blk.Rows))
			}
		case strings.Contains(sqlText, "KILL QUERY"):
			if _, after, found := strings.Cut(sqlText[max(0, strings.Index(sqlText, `name="param_ckp_1"`)):], "\r\n\r\n"); found {
				lock(func() { killedQID, _, _ = strings.Cut(after, "\r\n") })
			}
		case strings.Contains(sqlText, "SELECT 1"):
			locked := false
			lock(func() { probeAttempts++; locked = probeAttempts <= 2 })
			if locked {
				w.Header().Set("X-ClickHouse-Exception-Code", "373")
				w.WriteHeader(500)
				_, _ = w.Write([]byte("Code: 373. DB::Exception: locked (SESSION_IS_LOCKED)"))
			}
		case strings.Contains(sqlText, "SLOW_STREAM"):
			_, _ = w.Write([]byte("{\"id\":1,\"name\":\"first\"}\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			close(streamDone)
		}
	}))
	defer srv.Close()

	rec := &pluginRec{}
	client := must(ckhttp.Open(ckhttp.Config{Endpoints: []string{srv.URL}, DefaultFormat: "JSONEachRow", SessionMaxConcurrentRequests: 1, Plugins: []ckexec.QueryPlugin{rec}}))(t)
	defer client.Close()
	spec, _ := query.InsertInto(events).Columns(events.ID, events.Name).BatchSpec()

	ib := must(ckexec.NewInsertBlock(t.Context(), client, spec))(t)
	idW, nmW := must(ib.Col(events.ID))(t), must(ib.Col(events.Name))(t)
	idW.AppendSlice([]int64{1, 2})
	nmW.AppendSlice([]string{"a", "b"})
	assert(t, ib.Flush(t.Context()) == nil, "flush")
	idW.Append(3)
	nmW.Append("c")
	assert(t, ib.Commit(t.Context()) == nil, "commit")
	_ = ib.Close()
	assert(t, totalRows.Load() == 3, "streamed Native rows = %d", totalRows.Load())
	assert(t, client.InsertJSONEachRowStream(t.Context(), spec, strings.NewReader("{\"id\":1,\"name\":\"j1\"}\n"), 1) == nil && strings.Contains(gotJSON, `"j1"`), "gotJSON=%q", gotJSON)
	err := client.InsertJSONEachRowStream(t.Context(), spec, strings.NewReader("bad-json\n"), 1)
	assert(t, ckexec.IsDecodeError(err) && rec.starts[len(rec.starts)-1].QueryID != "" && rec.ends[len(rec.ends)-1].ErrorKind == ckexec.ErrorKindDecode, "decode telemetry: %v", err)

	abortCli := must(ckhttp.Open(ckhttp.Config{Endpoints: []string{srv.URL}, Headers: http.Header{"X-Mode": {"abort"}}}))(t)
	defer abortCli.Close()
	for r := range 20 {
		ab := must(ckexec.NewInsertBlock(t.Context(), abortCli, spec))(t)
		must(ab.Col(events.ID))(t).Append(int64(r + 1))
		must(ab.Col(events.Name))(t).Append("x")
		assert(t, ab.Flush(t.Context()) == nil, "abort flush")
		if r%2 == 0 {
			_ = ab.Abort(t.Context())
		}
		_ = ab.Close()
	}
	assert(t, committedAborts.Load() == 0, "committed %d/20 aborted uploads", committedAborts.Load())

	rp, _ := ckexec.ScanPlan[idNameRow]()
	_, err = ckexec.RunInSession(t.Context(), client, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
		for row, err := range ckexec.StreamPlanMapped(ctx, s, query.CompiledPlan{Statement: "SELECT id, name FROM SLOW_STREAM"}, rp, ckexec.WithQueryID("slow-99"), ckexec.WithFormat("JSONEachRow")) {
			assert(t, err == nil && row.Name == "first", "row=%+v err=%v", row, err)
			break
		}
		_, err := ckexec.Run(ctx, s, query.CompiledPlan{Statement: "SELECT 2"})
		return struct{}{}, err
	}, ckexec.WithSessionID("http_sess_rec"))
	assert(t, err == nil, "session: %v", err)
	<-streamDone
	assert(t, killedQID == "slow-99" && probeAttempts >= 2, "kill=%q probes=%d", killedQID, probeAttempts)
}
