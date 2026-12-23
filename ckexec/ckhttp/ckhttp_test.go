package ckhttp_test

import (
	"bytes"
	"context"
	"errors"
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
	"github.com/ecospec/go-ckom/ckexec/ckotel"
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
	t.ID = d.Col("id", schema.Int64())
	t.Name = d.Col("name", schema.String())
	d.Engine(schema.MergeTree())
	d.OrderBy(t.ID)
})

func TestHTTPFormatsAuthTraceAndTaggedException(t *testing.T) {
	var sawTraceparent, sawAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ping" {
			_, _ = w.Write([]byte("Ok.\n"))
			return
		}
		sawTraceparent = r.Header.Get("Traceparent")
		sawAuth = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		sqlText := string(body)

		switch {
		case strings.Contains(sqlText, "TAGGED_ERR"):
			tag := "exc_tag_42"
			w.Header().Set("X-ClickHouse-Exception-Tag", tag)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{\"id\":1,\"name\":\"ok\"}\n"))
			// ClickHouse 25.11+ tagged exception payload format:
			excPayload := "Code: 241. DB::Exception: Memory limit exceeded (MEMORY_LIMIT_EXCEEDED)\n"
			_, _ = fmt.Fprintf(w, "\r\n__exception__\r\n%s\r\n%s%d %s\r\n__exception__\r\n", tag, excPayload, len(excPayload), tag)

		case strings.Contains(sqlText, "FORMAT Native"):
			idCol := &nativeblock.ColInt64{}
			idCol.Data = []int64{7, 8}
			nmCol := &nativeblock.ColString{}
			nmCol.Data = []string{"n1", "n2"}
			blk, _ := nativeblock.NewBlock(
				nativeblock.NamedColumn{Name: "id", Column: idCol},
				nativeblock.NamedColumn{Name: "name", Column: nmCol},
			)
			w.Header().Set("X-ClickHouse-Summary", `{"read_rows":"2","read_bytes":"32"}`)
			_ = blk.EncodeTo(w, nativeblock.RevisionTCP)

		case strings.Contains(sqlText, "FORMAT RowBinaryWithNamesAndTypes"):
			bw := wire.NewWriter(w)
			_ = chtype.WriteRowBinaryHeader(bw, []chtype.ColumnSchema{
				{Name: "id", Type: chtype.MustParse("Int64")},
				{Name: "name", Type: chtype.MustParse("String")},
			})
			_ = chtype.WriteRowBinaryValue(bw, chtype.MustParse("Int64"), int64(99))
			_ = chtype.WriteRowBinaryValue(bw, chtype.MustParse("String"), "rb_ok")
			_ = bw.Flush()

		case strings.Contains(sqlText, "FORMAT JSONEachRow"):
			_, _ = w.Write([]byte("{\"id\":10,\"name\":\"jer1\"}\n{\"id\":11,\"name\":\"jer2\"}\n"))

		case strings.Contains(sqlText, "FORMAT JSON"):
			_, _ = w.Write([]byte(`{
				"meta":[{"name":"id","type":"Int64"},{"name":"name","type":"String"}],
				"data":[{"id":"1","name":"a"},{"id":"2","name":"b"}],
				"totals":{"id":"3","name":"TOTAL"},
				"extremes":{"min":{"id":"1","name":"a"},"max":{"id":"2","name":"b"}},
				"rows":2,
				"statistics":{"elapsed":0.002,"rows_read":2,"bytes_read":16}
			}`))
		}
	}))
	defer srv.Close()

	client, err := ckhttp.OpenDSN(srv.URL+"/default",
		ckhttp.WithAuth(ckhttp.Auth{Mode: ckhttp.AuthBearer, BearerToken: "tok_abc"}),
	)
	if err != nil {
		t.Fatalf("OpenDSN: %v", err)
	}
	defer client.Close()

	if err := client.Ping(t.Context()); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	tc, _ := ckotel.ParseTraceparent("00-0102030405060708090a0b0c0d0e0f10-1112131415161718-01")
	ctx := ckotel.ContextWithTrace(t.Context(), tc)

	type Row struct {
		ID   int64  `ch:"id"`
		Name string `ch:"name"`
	}
	q := query.From(events).Select(events.ID, events.Name)

	// 1. Native format (default)
	resNat, err := ckexec.ScanStructs[Row](ctx, client, q)
	if err != nil || len(resNat.Rows) != 2 || resNat.Rows[0].ID != 7 || resNat.Rows[1].Name != "n2" {
		t.Fatalf("HTTP Native failed: %+v err=%v", resNat, err)
	}
	if sawTraceparent != "00-0102030405060708090a0b0c0d0e0f10-1112131415161718-01" || sawAuth != "Bearer tok_abc" {
		t.Fatalf("headers trace=%q auth=%q", sawTraceparent, sawAuth)
	}

	// 2. RowBinaryWithNamesAndTypes format
	resRB, err := ckexec.ScanStructs[Row](ctx, client, q, ckexec.WithFormat("RowBinaryWithNamesAndTypes"))
	if err != nil || len(resRB.Rows) != 1 || resRB.Rows[0].ID != 99 || resRB.Rows[0].Name != "rb_ok" {
		t.Fatalf("HTTP RowBinary failed: %+v err=%v", resRB, err)
	}

	// 3. JSONEachRow format
	resJER, err := ckexec.ScanStructs[Row](ctx, client, q, ckexec.WithFormat("JSONEachRow"))
	if err != nil || len(resJER.Rows) != 2 || resJER.Rows[1].Name != "jer2" {
		t.Fatalf("HTTP JSONEachRow failed: %+v err=%v", resJER, err)
	}

	// 4. WITH TOTALS automatically uses JSON envelope and hydrates Rows + Totals + Extremes
	qTot := query.From(events).Select(events.ID, events.Name).GroupBy(events.ID, events.Name).WithTotals()
	resTot, err := ckexec.ScanStructs[Row](ctx, client, qTot)
	if err != nil || len(resTot.Rows) != 2 || len(resTot.Totals) != 1 || resTot.Totals[0].Name != "TOTAL" || len(resTot.Extremes) != 2 {
		t.Fatalf("HTTP WITH TOTALS failed: %+v err=%v", resTot, err)
	}

	// 5. ClickHouse 25.11+ tagged __exception__ mid-stream detected (never silent truncation!)
	_, err = ckexec.ScanPlanStructs[Row](ctx, client, query.CompiledPlan{Statement: "SELECT id, name FROM TAGGED_ERR"}, ckexec.WithFormat("JSONEachRow"))
	ce, ok := ckexec.AsClickHouseError(err)
	if !ok || ce.ClickHouseCode != 241 || ce.ClickHouseName != "MEMORY_LIMIT_EXCEEDED" {
		t.Fatalf("expected MEMORY_LIMIT_EXCEEDED (241) from tagged exception, got %+v (%v)", ce, err)
	}
}

func TestHTTPStreamingInsertPipeBackpressure(t *testing.T) {
	var totalRows atomic.Int64
	var receivedJSON string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		if strings.Contains(q, "FORMAT JSONEachRow") {
			b, _ := io.ReadAll(r.Body)
			receivedJSON = string(b)
			w.WriteHeader(http.StatusOK)
			return
		}
		// Decode streamed Native blocks (RevisionHTTP)
		body, _ := io.ReadAll(r.Body)
		br := bytes.NewReader(body)
		wr := wire.NewReader(br)
		for br.Len() > 0 {
			var blk nativeblock.Block
			if err := blk.Decode(wr, nativeblock.RevisionHTTP); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			totalRows.Add(int64(blk.Rows))
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client, err := ckhttp.Open(ckhttp.Config{Endpoints: []string{srv.URL}})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	spec, err := query.InsertInto(events).Columns(events.ID, events.Name).BatchSpec()
	if err != nil {
		t.Fatal(err)
	}

	ib, err := ckexec.NewInsertBlock(t.Context(), client, spec)
	if err != nil {
		t.Fatalf("NewInsertBlock: %v", err)
	}
	idW, _ := ib.Col(events.ID)
	nmW, _ := ib.Col(events.Name)

	idW.AppendSlice([]int64{1, 2})
	nmW.AppendSlice([]string{"a", "b"})
	if err := ib.Flush(t.Context()); err != nil {
		t.Fatalf("Flush 1: %v", err)
	}
	idW.Append(3)
	nmW.Append("c")
	if err := ib.Commit(t.Context()); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	_ = ib.Close()
	if totalRows.Load() != 3 {
		t.Fatalf("expected 3 streamed Native rows, got %d", totalRows.Load())
	}

	// JSONEachRow streaming upload via io.Pipe
	ndjson := "{\"id\":1,\"name\":\"j1\"}\n{\"id\":2,\"name\":\"j2\"}\n"
	err = client.InsertJSONEachRowStream(t.Context(), spec, strings.NewReader(ndjson), 1)
	if err != nil || !strings.Contains(receivedJSON, `"j2"`) {
		t.Fatalf("InsertJSONEachRowStream failed: err=%v body=%q", err, receivedJSON)
	}
}

func TestHTTPSessionCancelRecoveryKillQueryAndSessionIsLocked(t *testing.T) {
	var (
		mu             sync.Mutex
		killedQueryID  string
		probeAttempts  int
		sessionLocked  = true
		streamReleased = make(chan struct{})
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sqlText := string(body)
		if sqlText == "" {
			sqlText = r.URL.Query().Get("query")
		}
		// Multipart form query extraction for parameterized KILL QUERY
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
			if err := r.ParseMultipartForm(1 << 20); err == nil {
				// Parse from raw body since we already read r.Body:
			}
			_ = r.URL
		}

		switch {
		case strings.Contains(sqlText, "KILL QUERY"):
			// Extract param_ckp_1 from multipart payload
			mu.Lock()
			if idx := strings.Index(sqlText, "name=\"param_ckp_1\""); idx >= 0 {
				rest := sqlText[idx:]
				if _, after, ok := strings.Cut(rest, "\r\n\r\n"); ok {
					killedQueryID, _, _ = strings.Cut(after, "\r\n")
				}
			}
			mu.Unlock()
			w.WriteHeader(http.StatusOK)

		case strings.Contains(sqlText, "SELECT 1"):
			mu.Lock()
			probeAttempts++
			locked := sessionLocked
			if probeAttempts >= 2 {
				sessionLocked = false
			}
			mu.Unlock()
			if locked {
				w.Header().Set("X-ClickHouse-Exception-Code", "373")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("Code: 373. DB::Exception: Session is locked by a concurrent client (SESSION_IS_LOCKED)"))
				return
			}
			w.WriteHeader(http.StatusOK)

		case strings.Contains(sqlText, "SLOW_STREAM"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{\"id\":1,\"name\":\"first\"}\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			// Block until client disconnects/aborts!
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			close(streamReleased)

		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints:                    []string{srv.URL},
		DefaultFormat:                "JSONEachRow",
		SessionMaxConcurrentRequests: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	type Row struct {
		ID   int64  `ch:"id"`
		Name string `ch:"name"`
	}
	rp, _ := ckexec.ScanPlan[Row]()

	_, err = ckexec.RunInSession(t.Context(), client, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
		// Consume 1 row from slow stream then break early -> triggers abandoned stream recovery!
		plan := query.CompiledPlan{Statement: "SELECT id, name FROM SLOW_STREAM"}
		got := 0
		for row, err := range ckexec.StreamPlanMapped(ctx, s, plan, rp, ckexec.WithQueryID("slow-qid-99"), ckexec.WithFormat("JSONEachRow")) {
			if err != nil {
				return struct{}{}, err
			}
			got++
			if row.Name != "first" {
				return struct{}{}, fmt.Errorf("unexpected row %+v", row)
			}
			break
		}
		if got != 1 {
			return struct{}{}, fmt.Errorf("expected 1 row before break, got %d", got)
		}

		// Next statement in the SAME session must wait on FIFO queue until KILL QUERY + SESSION_IS_LOCKED probe clears!
		_, err := ckexec.Run(ctx, s, query.CompiledPlan{Statement: "SELECT 2"})
		return struct{}{}, err
	}, ckexec.WithSessionID("http_sess_recover"))
	if err != nil {
		t.Fatalf("RunInSession recovery failed: %v", err)
	}

	<-streamReleased
	mu.Lock()
	gotKill := killedQueryID
	gotProbes := probeAttempts
	mu.Unlock()
	if gotKill != "slow-qid-99" {
		t.Fatalf("expected KILL QUERY for slow-qid-99, got %q", gotKill)
	}
	if gotProbes < 2 {
		t.Fatalf("expected >= 2 SESSION_IS_LOCKED retry probes, got %d", gotProbes)
	}
}

func TestHTTPFailoverLegacyExceptionAndFormats(t *testing.T) {
	// Primary endpoint is closed to produce a transport/dial failure and trigger failover to secondary.
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	primaryURL := primary.URL
	primary.Close()

	var secondaryHits atomic.Int32
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondaryHits.Add(1)
		if got := r.Header.Get("Authorization"); got != "Bearer jwt-tok-123" {
			http.Error(w, "bad bearer: "+got, http.StatusUnauthorized)
			return
		}
		q := r.URL.Query().Get("query")
		body, _ := io.ReadAll(r.Body)
		sqlText := q
		if sqlText == "" {
			sqlText = string(body)
		}
		switch {
		case strings.Contains(sqlText, "LEGACY_EXC"):
			w.Header().Set("X-ClickHouse-Format", "JSONEachRow")
			_, _ = w.Write([]byte("{\"id\":1}\nCode: 60. DB::Exception: Table default.missing does not exist. (UNKNOWN_TABLE)\n"))
		case strings.Contains(sqlText, "FORMAT RowBinaryWithNamesAndTypes"):
			w.Header().Set("X-ClickHouse-Format", "RowBinaryWithNamesAndTypes")
			var buf bytes.Buffer
			bw := wire.NewWriter(&buf)
			bw.WriteUVarInt(1)
			bw.WriteString("id")
			bw.WriteString("Int64")
			bw.WriteInt64(777)
			_ = bw.Flush()
			_, _ = w.Write(buf.Bytes())
		case strings.Contains(sqlText, "INSERT INTO"):
			w.WriteHeader(http.StatusOK)
		default:
			w.Header().Set("X-ClickHouse-Format", "Native")
			cID := &nativeblock.ColInt64{}
			cID.AppendSlice([]int64{42})
			blk, _ := nativeblock.NewBlock(nativeblock.NamedColumn{Name: "id", Column: cID})
			var buf bytes.Buffer
			_ = blk.EncodeTo(&buf, nativeblock.RevisionTCP)
			_, _ = w.Write(buf.Bytes())
		}
	}))
	defer secondary.Close()

	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints: []string{primaryURL, secondary.URL},
		Failover:  ckhttp.FailoverInOrder,
		Auth:      ckhttp.Auth{Mode: ckhttp.AuthBearer, BearerToken: "jwt-tok-123"},
		Roles:     []string{"analyst"},
		QuotaKey:  "qk-1",
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer client.Close()

	// Failover query (Native format) succeeds on secondary.
	v, err := ckexec.Scalar[int64](t.Context(), client, query.From(events).Select(events.ID))
	if err != nil || v != 42 {
		t.Fatalf("failover Scalar failed: v=%d err=%v", v, err)
	}
	if secondaryHits.Load() < 1 {
		t.Fatalf("expected failover hit on secondary, got %d", secondaryHits.Load())
	}

	// RowBinaryWithNamesAndTypes format stream.
	type idRow struct {
		ID int64 `ch:"id"`
	}
	res, err := ckexec.ScanPlanStructs[idRow](t.Context(), client, query.CompiledPlan{Statement: "SELECT id FROM events"}, ckexec.WithFormat("RowBinaryWithNamesAndTypes"))
	if err != nil || len(res.Rows) != 1 || res.Rows[0].ID != 777 {
		t.Fatalf("RowBinary scan failed: res=%+v err=%v", res, err)
	}

	// ExecPlan + Session OpenInsert (on a single-endpoint pinned client).
	if _, err := client.ExecPlan(t.Context(), query.CompiledPlan{Statement: "SELECT 1"}); err != nil {
		t.Fatalf("ExecPlan: %v", err)
	}
	sessClient, err := ckhttp.Open(ckhttp.Config{
		Endpoints: []string{secondary.URL},
		Auth:      ckhttp.Auth{Mode: ckhttp.AuthBearer, BearerToken: "jwt-tok-123"},
	})
	if err != nil {
		t.Fatalf("Open sessClient: %v", err)
	}
	defer sessClient.Close()
	_, err = ckexec.RunInSession(t.Context(), sessClient, func(ctx context.Context, s *ckexec.Session) (struct{}, error) {
		spec, err := query.InsertInto(events).Columns(events.ID, events.Name).BatchSpec()
		if err != nil {
			return struct{}{}, err
		}
		ib, err := ckexec.NewInsertBlock(ctx, s, spec)
		if err != nil {
			return struct{}{}, err
		}
		defer ib.Close()
		wID, _ := ib.Col(events.ID)
		wName, _ := ib.Col(events.Name)
		wID.Append(1)
		wName.Append("sess-row")
		return struct{}{}, ib.Commit(ctx)
	})
	if err != nil {
		t.Fatalf("Session OpenInsert failed: %v", err)
	}

	// Legacy __exception__ tail detection in JSONEachRow stream.
	_, err = ckexec.ScanPlanStructs[idRow](t.Context(), client, query.CompiledPlan{Statement: "SELECT id FROM LEGACY_EXC"}, ckexec.WithFormat("JSONEachRow"))
	if err == nil {
		t.Fatal("expected error from legacy mid-stream exception")
	}

	// Invalid DSN scheme rejected cleanly.
	if _, err := ckhttp.OpenDSN("clickhouse://localhost:9000/default"); err == nil {
		t.Fatal("expected error for non-http DSN")
	}
}

type httpPluginRecorder struct {
	mu     sync.Mutex
	starts []ckexec.QueryStartEvent
	ends   []ckexec.QueryFinishEvent
}

func (r *httpPluginRecorder) Start(ctx context.Context, ev ckexec.QueryStartEvent) ckexec.QueryScope {
	r.mu.Lock()
	r.starts = append(r.starts, ev)
	r.mu.Unlock()
	return ckexec.QueryScope{
		Context: ctx,
		Finish: func(fe ckexec.QueryFinishEvent) {
			r.mu.Lock()
			r.ends = append(r.ends, fe)
			r.mu.Unlock()
		},
	}
}

func TestWave2BHTTPAbortDeterministic20Rounds(t *testing.T) {
	var committedEOF atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.ReadAll(r.Body)
		if err == nil {
			committedEOF.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client, err := ckhttp.Open(ckhttp.Config{Endpoints: []string{srv.URL}})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	spec, err := query.InsertInto(events).Columns(events.ID, events.Name).BatchSpec()
	if err != nil {
		t.Fatal(err)
	}

	for round := range 20 {
		ib, err := ckexec.NewInsertBlock(t.Context(), client, spec)
		if err != nil {
			t.Fatalf("round %d NewInsertBlock: %v", round, err)
		}
		idW, _ := ib.Col(events.ID)
		nmW, _ := ib.Col(events.Name)
		idW.Append(int64(round + 1))
		nmW.Append("aborted")
		if err := ib.Flush(t.Context()); err != nil {
			_ = ib.Close()
			t.Fatalf("round %d Flush: %v", round, err)
		}
		if round%2 == 0 {
			_ = ib.Abort(t.Context())
		}
		_ = ib.Close()
	}

	if committedEOF.Load() != 0 {
		t.Fatalf("HTTP Abort race committed %d/20 aborted uploads with io.EOF", committedEOF.Load())
	}
}

func TestWave2BHTTPExternalTablesTypedJSONTotalsExceptionAndTelemetry(t *testing.T) {
	var (
		mu             sync.Mutex
		sawExtStruct   string
		sawExtFormat   string
		sawExtBody     string
		sawJSONFormat  bool
		sawStreamTrace string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		qParam := r.URL.Query().Get("query")
		if strings.Contains(qParam, "FORMAT JSONEachRow") {
			mu.Lock()
			sawStreamTrace = r.Header.Get("Traceparent")
			mu.Unlock()
			_, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.MultipartForm == nil && strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
			if err := r.ParseMultipartForm(1 << 20); err == nil {
				mu.Lock()
				sawExtStruct = r.URL.Query().Get("ext_allow_structure")
				sawExtFormat = r.URL.Query().Get("ext_allow_format")
				if f, _, err := r.FormFile("ext_allow"); err == nil {
					b, _ := io.ReadAll(f)
					sawExtBody = string(b)
					_ = f.Close()
				}
				mu.Unlock()
				w.Header().Set("X-ClickHouse-Format", "JSON")
				_, _ = w.Write([]byte(`{"meta":[{"name":"id","type":"Int64"}],"data":[{"id":"9"}],"rows":1}`))
				return
			}
		}

		body, _ := io.ReadAll(r.Body)
		sqlText := cmpSQL(qParam, string(body))

		switch {
		case strings.Contains(sqlText, "RAW_WITH_TOTALS"):
			if strings.Contains(sqlText, "FORMAT JSON") && !strings.Contains(sqlText, "FORMAT JSONEachRow") {
				mu.Lock()
				sawJSONFormat = true
				mu.Unlock()
			}
			_, _ = w.Write([]byte(`{
				"meta":[{"name":"k","type":"String"},{"name":"dec","type":"Decimal(20, 5)"},{"name":"dyn","type":"Dynamic"},{"name":"v","type":"Variant(Int64, String)"}],
				"data":[{"k":"a","dec":"10.50000","dyn":"gateway-timeout","v":42}],
				"totals":{"k":"ALL","dec":"10.50000","dyn":99,"v":"total-tag"},
				"rows":1
			}`))

		case strings.Contains(sqlText, "TIMEOUT_159"):
			w.Header().Set("X-ClickHouse-Exception-Code", "159")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("Code: 159. DB::Exception: Timeout exceeded (TIMEOUT_EXCEEDED)"))

		case strings.Contains(sqlText, "BAD_CELL_TYPE"):
			_, _ = w.Write([]byte(`{
				"meta":[{"name":"id","type":"Int64"}],
				"data":[{"id":"not-a-number"}],
				"rows":1
			}`))

		default:
			_, _ = w.Write([]byte(`{"meta":[{"name":"id","type":"Int64"}],"data":[{"id":"1"}],"rows":1}`))
		}
	}))
	defer srv.Close()

	rec := &httpPluginRecorder{}
	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints: []string{srv.URL},
		Plugins:   []ckexec.QueryPlugin{rec},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	if !client.Capabilities().Has(ckexec.CapExternalTables) {
		t.Fatal("expected CapExternalTables on ckhttp client")
	}
	var _ ckexec.JSONStreamExecutor = client

	// 1. ExternalTables over HTTP multipart/form-data.
	extPlan := query.CompiledPlan{
		Statement: "SELECT id FROM ext_allow FORMAT JSON",
		ExternalTables: []query.ExternalTableSpec{
			query.NewExternalTable("ext_allow", "TabSeparated", []query.ExternalTableColumn{
				query.ExternalCol("id", schema.Int64()),
				query.ExternalCol("label", schema.String()),
			}, []byte("9\tok\n")),
		},
	}
	v, err := ckexec.ScalarPlan[int64](t.Context(), client, extPlan)
	if err != nil || v != 9 {
		t.Fatalf("HTTP ExternalTables ScalarPlan failed: v=%d err=%v", v, err)
	}
	mu.Lock()
	if sawExtStruct != "id Int64, label String" || sawExtFormat != "TabSeparated" || sawExtBody != "9\tok\n" {
		mu.Unlock()
		t.Fatalf("unexpected multipart external table params: struct=%q fmt=%q body=%q", sawExtStruct, sawExtFormat, sawExtBody)
	}
	mu.Unlock()

	// 2. Raw WITH TOTALS auto-selects JSON + decodeJSONResult hydrates typed Decimal/Dynamic/Variant.
	stream, err := client.QueryBlocks(t.Context(), query.CompiledPlan{Statement: "SELECT k, dec, dyn, v FROM RAW_WITH_TOTALS GROUP BY k WITH TOTALS"})
	if err != nil {
		t.Fatalf("QueryBlocks raw WITH TOTALS: %v", err)
	}
	blk, err := stream.NextBlock(t.Context())
	if err != nil {
		_ = stream.Close()
		t.Fatalf("NextBlock: %v", err)
	}
	decs, okDec := ckexec.ColSliceAt[cktype.Decimal](blk, 1)
	dyns, okDyn := ckexec.ColSliceAt[cktype.Dynamic](blk, 2)
	vars, okVar := ckexec.ColSliceAt[cktype.Variant](blk, 3)
	if !okDec || decs[0].String() != "10.50000" || !okDyn || dyns[0].Value() != "gateway-timeout" || !okVar || vars[0].Value() != int64(42) {
		_ = stream.Close()
		t.Fatalf("typed JSON ColSlice failed: dec=(%v,%v) dyn=(%v,%v) var=(%v,%v)", decs, okDec, dyns, okDyn, vars, okVar)
	}
	totBlk, hasTot := stream.Totals()
	if !hasTot || totBlk.Rows() != 1 {
		_ = stream.Close()
		t.Fatalf("expected Totals block from raw WITH TOTALS")
	}
	_ = stream.Close()
	mu.Lock()
	if !sawJSONFormat {
		mu.Unlock()
		t.Fatal("expected raw WITH TOTALS to auto-select FORMAT JSON")
	}
	mu.Unlock()

	// 3. mapError populates ServerException and maps Code 159 -> ErrorKindTimeout.
	_, err = client.ExecPlan(t.Context(), query.CompiledPlan{Statement: "SELECT * FROM TIMEOUT_159"})
	ce, ok := ckexec.AsClickHouseError(err)
	if !ok || ce.Kind != ckexec.ErrorKindTimeout || ce.ExecutionState != ckexec.ExecutionStateUnknown ||
		ce.Exception == nil || ce.Exception.Code != 159 || ce.Exception.Name != "TIMEOUT_EXCEEDED" {
		t.Fatalf("expected ErrorKindTimeout + ServerException for 159, got %+v (%v)", ce, err)
	}

	// 4. Invalid JSON result cell triggers ErrorKindDecode via plugin.
	type badRow struct {
		ID int64 `ch:"id"`
	}
	_, err = ckexec.ScanPlanStructs[badRow](t.Context(), client, query.CompiledPlan{Statement: "SELECT id FROM BAD_CELL_TYPE"}, ckexec.WithFormat("JSON"))
	if !ckexec.IsDecodeError(err) {
		t.Fatalf("expected DecodeError on BAD_CELL_TYPE, got %v", err)
	}

	// 5. InsertJSONEachRowStream on session + traceparent + QueryID + ErrorKindDecode on bad NDJSON.
	tc, _ := ckotel.ParseTraceparent("00-0102030405060708090a0b0c0d0e0f10-1112131415161718-01")
	tCtx := ckotel.ContextWithTrace(t.Context(), tc)
	spec, _ := query.InsertInto(events).Columns(events.ID, events.Name).BatchSpec()
	sess, err := client.OpenSession(tCtx, ckexec.SessionConfig{ID: "wave2b-sess"})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	se := sess.(ckexec.JSONStreamExecutor)
	if err := se.InsertJSONEachRowStream(tCtx, spec, strings.NewReader("{\"id\":1,\"name\":\"ok\"}\n"), 10); err != nil {
		t.Fatalf("session InsertJSONEachRowStream: %v", err)
	}
	mu.Lock()
	if sawStreamTrace != "00-0102030405060708090a0b0c0d0e0f10-1112131415161718-01" {
		mu.Unlock()
		t.Fatalf("expected Traceparent on InsertJSONEachRowStream, got %q", sawStreamTrace)
	}
	mu.Unlock()

	err = client.InsertJSONEachRowStream(t.Context(), spec, strings.NewReader("bad-json\n"), 10)
	if !ckexec.IsDecodeError(err) {
		t.Fatalf("expected DecodeError on invalid JSONEachRow line, got %v", err)
	}
	rec.mu.Lock()
	lastStart := rec.starts[len(rec.starts)-1]
	lastEnd := rec.ends[len(rec.ends)-1]
	rec.mu.Unlock()
	if lastStart.QueryID == "" || lastEnd.ErrorKind != ckexec.ErrorKindDecode {
		t.Fatalf("expected populated QueryID and ErrorKindDecode on stream decode failure, start=%q end=%q", lastStart.QueryID, lastEnd.ErrorKind)
	}
	var _ = errors.New
}

func cmpSQL(q, body string) string {
	if q != "" {
		return q
	}
	return body
}
