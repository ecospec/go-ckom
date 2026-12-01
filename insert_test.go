package ckom

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"io"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/tcp"
)

func TestRuntimeNativeTypedBatch(t *testing.T) {
	for _, start := range []string{"Flush", "Send"} {
		t.Run(start, func(t *testing.T) {
			dial := runtimeNativeDial(t, func(peer runtimeTCPPeer) {
				_, sql, _ := peer.query(t)
				runtimeWant(t, sql, "INSERT INTO `typed_batch` (`id`) FORMAT Native")
				peer.block(t, tcp.ServerCodeData, "id")
				block := peer.data(t)
				runtimeWant(t, block.Rows, 1)
				runtimeWant[any](t, block.Columns[0].Column.RowAny(0), uint64(5))
				runtimeWant(t, peer.data(t).Rows, 0)
				peer.packet(t, tcp.ServerCodeEndOfStream)
			})
			c := runtimeClient(t, Config{Addrs: []string{"native:9000"}, DialContext: dial})
			id := Column("id", UInt64())
			table := NewTable("typed_batch", Memory{}, TableOptions{Columns: []AnyColumn{id}})
			b, err := NewTypedBatch(t.Context(), c, table)
			runtimeMust(t, err)
			col, err := BindBatchColumn(b, id)
			runtimeMust(t, err)
			runtimeMust(t, col.Append(5))
			if start == "Flush" {
				runtimeMust(t, b.Flush(t.Context()))
			}
			runtimeMust(t, b.Send(t.Context()))
		})
	}
}

func TestRuntimeWireBatchKeepsExplicitFormat(t *testing.T) {
	b := &wireBatch{
		req: TransportRequest{SQL: "INSERT INTO t (id) fOrMaT Native; ", Format: "Native"},
		transport: runtimeTransportFunc(func(_ context.Context, req TransportRequest) (TransportResponse, error) {
			runtimeWant(t, req.SQL, "INSERT INTO t (id) fOrMaT Native")
			return TransportResponse{}, nil
		}),
	}
	runtimeMust(t, b.send(t.Context()))
}

func TestRuntimeInsertValues(t *testing.T) {
	tb := NewTableBuilder("values_test", Memory{})
	id := AddColumn(tb, Column("id", UInt64()).RequiredOnInsert())
	value := AddColumn(tb, Column("maybe", Nullable(String())).Default(cktype.Some("default")))
	e := AddColumn(tb, Column("ephemeral", String()).Ephemeral())
	computed := AddColumn(tb, Column("derived", UInt64()).Alias(id))
	table := tb.Build()
	parent := Insert(table).Columns(id, value, e).Values(EphemeralValue(e, "o'ne"), Value(id, uint64(1)), Value(value, cktype.Null[string]()))
	a := parent.ValuesRows([]Assignment{Value(id, uint64(2)), DefaultValue(value, cktype.None[cktype.Option[string]]()), EphemeralDefaultValue(e, cktype.Some("two"))})
	b := parent.Values(Value(id, uint64(3)), DefaultValue(value, cktype.Some(cktype.Some("three"))), EphemeralDefaultValue(e, cktype.None[string]()))
	query, err := a.Settings(SettingKV("max_threads", 4)).ToSQL(nil, PrettySQL())
	runtimeMust(t, err)
	runtimeWant(t, query.Statement, "INSERT INTO `values_test` (`id`, `maybe`, `ephemeral`) FORMAT Values")
	if !strings.Contains(query.Body, "(1, NULL,") || !strings.Contains(query.Body, "(2, DEFAULT, 'two')") {
		t.Fatal(query.Body)
	}
	runtimeWant[any](t, query.ForcedSettings["input_format_values_interpret_expressions"], 0)
	runtimeWant[any](t, query.ForcedSettings["input_format_values_deduce_templates_of_expressions"], 0)
	runtimeWant[any](t, query.ForcedSettings["max_threads"], "4")
	q2, err := b.ToSQL()
	runtimeMust(t, err)
	if !strings.Contains(q2.Body, "(3, 'three', DEFAULT)") || strings.Contains(q2.Body, "(2,") {
		t.Fatal(q2.Body)
	}
	q0, err := parent.ToSQL()
	runtimeMust(t, err)
	if strings.Contains(q0.Body, "), (") {
		t.Fatal(q0.Body)
	}

	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			fork := parent
			for j := range 64 {
				fork = fork.Values(Value(id, uint64(i*100+j+2)))
			}
			q, err := fork.ToSQL()
			if err != nil || strings.Count(q.Body, "), (") != 64 {
				t.Errorf("branch %d: %v, %s", i, err, q.Body)
			}
		})
	}
	wg.Wait()

	other := NewTableBuilder("different", Memory{})
	otherID := AddColumn(other, Column("id", UInt64()))
	other.Build()
	for _, invalid := range []InsertBuilder[Memory]{
		Insert(table), Insert(table).Values(), Insert(table).Values(Assignment{}), Insert(table).Values(Value(otherID, uint64(1))),
		Insert(table).Values(Value(id, uint64(1)), Value(id, uint64(2))), Insert(table).Columns(id).Values(Value(value, cktype.Some("x"))),
		Insert(table).Columns(value).Values(Value(value, cktype.Some("x"))),
		Insert(table).Columns(id).Values(DefaultValue(id, cktype.None[uint64]())),
		Insert(table).Columns(id).Values(DefaultValue(id, cktype.Null[uint64]())),
		Insert(table).Values(Value(id, uint64(1))).Settings(SettingExpr("max_threads", computed)),
		Insert(table).Values(Value(id, uint64(1))).Settings(SettingKV("query", 4)), Insert(Table[Memory]{}).Values(Value(id, uint64(1))),
		Insert(table).Columns(Column("wrong", Int32())).Values(), Insert(table).Columns(id, id).Values(Value(id, uint64(1))),
	} {
		_, err := invalid.ToSQL()
		requireKind(t, err, ErrorKindClientValidation)
	}
	r := NewRecordingTransport(nil)
	c := runtimeClient(t, Config{Transport: r, Settings: Settings{"max_threads": 2}})
	runtimeMust(t, a.Settings(SettingKV("max_threads", 4)).Exec(t.Context(), c, WithExecSettings(Settings{"max_threads": 3}), WithExecParams(map[string]any{"x": 4})))
	req := r.Requests()[0]
	runtimeWant(t, req.Mode, "insert")
	runtimeWant(t, req.Table, "values_test")
	runtimeWant[any](t, req.Settings["max_threads"], "4")
	runtimeWant[any](t, req.Settings["input_format_values_interpret_expressions"], "0")
	runtimeWant(t, req.HTTPParams["x"], "4")
	requireKind(t, a.Exec(t.Context(), nil), ErrorKindClientValidation)
	requireKind(t, a.Exec(t.Context(), c, WithExecSettings(Settings{"query": 1})), ErrorKindClientValidation)
	requireKind(t, a.Exec(t.Context(), c, WithExecParams(map[string]any{"orm_param0": 1})), ErrorKindClientValidation)
	requireKind(t, Insert(table).Exec(t.Context(), c), ErrorKindClientValidation)
}

func TestRuntimeInsertSelect(t *testing.T) {
	a := Column("a", UInt64()).RequiredOnInsert()
	b := Column("b", String())
	table := NewTable("insert_select", Memory{}, TableOptions{Columns: []AnyColumn{a, b}})
	q := Select(As(Param(UInt64(), uint64(11)), "x"), As(Literal(String(), "x"), "y"))
	target := map[string]string{"x": "a", "y": "b"}
	ins := InsertFromSelect(table, q).TargetMap(target).Settings(SettingKV("max_threads", 3))
	target["x"] = "bad"
	sql, err := ins.ToSQL(PrettySQL())
	runtimeMust(t, err)
	if !strings.Contains(sql.Statement, "INSERT INTO `insert_select` (`a`, `b`)") || !strings.Contains(sql.Statement, "SELECT") {
		t.Fatal(sql.Statement)
	}
	r := NewRecordingTransport(nil)
	c := runtimeClient(t, Config{Transport: r})
	runtimeMust(t, ins.Exec(t.Context(), c))
	runtimeMust(t, InsertFromSelect(table, q, a, b).Exec(t.Context(), c))
	runtimeWant(t, r.Requests()[0].HTTPParams["orm_param1"], "11")
	for _, ins := range []InsertSelectBuilder{
		InsertFromSelect(table, nil), InsertFromSelect(Table[Memory]{}, q), InsertFromSelect(table, q, Column("missing", UInt64()), b),
		InsertFromSelect(table, q).TargetMap(map[string]string{"x": "bad", "y": "b"}),
		InsertFromSelect(table, q, a, b).Settings(SettingExpr("max_threads", Literal(UInt64(), 1))),
	} {
		_, err := ins.ToSQL()
		requireKind(t, err, ErrorKindClientValidation)
	}
}

type runtimeCloser func() error

func (c runtimeCloser) Close() error { return c() }

func TestRuntimeJSONEachRow(t *testing.T) {
	log := NewRecordingTransport(nil)
	c := runtimeClient(t, Config{Transport: log})
	tb := NewTableBuilder("nested_rows", Memory{})
	AddColumn(tb, Column("event", DateTime64(3)))
	AddColumn(tb, Column("nested", Nested(Field("count", UInt8()), Field("label", String()))))
	AddColumn(tb, Column("omitted", String()))
	table := tb.Build()
	event := cktype.MustParseDateTime64("1970-01-01T00:00:02.345Z", 3)
	records := []map[string]any{
		{"event": event, "nested": []map[string]any{{"label": "one", "count": uint8(4)}, {"label": "two", "count": uint8(5)}}, "omitted": cktype.None[string]()},
		{"event": event, "nested": []map[string]any{}},
	}
	var closed atomic.Int64
	closeSource := WithSourceCloser(runtimeCloser(func() error { closed.Add(1); return nil }))
	runtimeMust(t, InsertJSONEachRow(t.Context(), c, table, records, closeSource))
	runtimeWant(t, closed.Load(), int64(1))
	r := log.Requests()[0]
	runtimeWant(t, r.SQL, "INSERT INTO `nested_rows` FORMAT JSONEachRow")
	runtimeWant(t, r.Body, "{\"event\":2345,\"nested.count\":[4,5],\"nested.label\":[\"one\",\"two\"]}\n{\"event\":2345,\"nested.count\":[],\"nested.label\":[]}\n")
	runtimeMust(t, InsertJSONEachRow(t.Context(), c, TableRef{"db", "raw"}, []map[string]any{{"val": "a"}}, WithExecSettings(Settings{"date_time_input_format": "basic"})))
	r = log.Requests()[1]
	runtimeWant(t, r.SQL, "INSERT INTO `db`.`raw` FORMAT JSONEachRow")
	runtimeWant[any](t, r.Settings["date_time_input_format"], "basic")
	runtimeMust(t, InsertJSONEachRow(t.Context(), c, TableRef{Name: "raw"}, []map[string]any{{"val": 1}}))
	runtimeWant[any](t, log.Requests()[2].Settings["date_time_input_format"], "best_effort")
	runtimeMust(t, InsertJSONEachRow(t.Context(), c, TableRef{Name: "raw"}, nil, closeSource))
	runtimeWant(t, closed.Load(), int64(2))
	runtimeWant(t, len(log.Requests()), 3)
	closeErr := errors.New("source close failed")
	err := InsertJSONEachRow(t.Context(), c, TableRef{Name: "raw"}, []map[string]any{{"val": 1}},
		WithSourceCloser(runtimeCloser(func() error { return closeErr })))
	runtimeWant(t, err, closeErr)
}

func TestRuntimeHTTPJSONValuesRepresentations(t *testing.T) {
	type payload struct {
		ID uint64 `json:"id"`
	}
	const id = uint64(9007199254740993)
	const document = `{"id":9007199254740993}`
	rt := runtimeRoundTrip(func(r *http.Request) (*http.Response, error) {
		literal := "('" + document + "')"
		runtimeWant(t, r.URL.Query().Get("query"), "INSERT INTO `json_values` (`payload`) FORMAT Values")
		body := readRuntimeBody(t, r.Body)
		runtimeWant(t, body, strings.Join([]string{literal, literal, literal, literal}, ", "))
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}, nil
	})
	client := runtimeClient(t, Config{RoundTripper: rt})
	typ, err := DataTypeFromInfo[any](JSON().TypeInfo())
	runtimeMust(t, err)
	builder := NewTableBuilder("json_values", Memory{})
	col := AddColumn(builder, Column("payload", typ))
	insert := Insert(builder.Build())
	for _, value := range []any{cktype.MustParseJSONDoc([]byte(document)), map[string]any{"id": id}, jsontext.Value(document), payload{ID: id}} {
		insert = insert.Values(Value(col, value))
	}
	runtimeMust(t, insert.Exec(t.Context(), client))
}

func TestRuntimeJSONPreflightAndSourceFailure(t *testing.T) {
	log := NewRecordingTransport(nil)
	c := runtimeClient(t, Config{Transport: log})
	ctx := t.Context()
	var pulls atomic.Int64
	source := func(yield func(map[string]any, error) bool) {
		pulls.Add(1)
		yield(map[string]any{"v": 1}, nil)
	}
	bad := make(chan struct{}, 8)
	closer := WithSourceCloser(runtimeCloser(func() error { bad <- struct{}{}; return errors.New("ignored close failure") }))
	for _, test := range []struct {
		runner Runner
		target InsertTarget
		opts   []ExecOption
	}{
		{nil, TableRef{Name: "test"}, nil}, {c, nil, nil}, {c, TableRef{Name: "not a name"}, nil},
		{c, TableRef{Name: "test"}, []ExecOption{WithExecSettings(Settings{"query": 1})}},
		{c, TableRef{Name: "test"}, []ExecOption{WithExecParams(map[string]any{"orm_param0": 1})}},
		{c, TableRef{Name: "test"}, []ExecOption{WithQueryID("bad id")}},
		{c, TableRef{Name: "test"}, []ExecOption{WithExecAuth(Auth{Mode: 42})}},
	} {
		requireKind(t, InsertJSONEachRowStream(ctx, test.runner, test.target, source, append(test.opts, closer)...), ErrorKindClientValidation)
		<-bad
	}
	requireKind(t, InsertJSONEachRowSeq(ctx, c, TableRef{Name: "test"}, nil), ErrorKindClientValidation)
	runtimeWant(t, pulls.Load(), int64(0))
	runtimeWant(t, len(log.Requests()), 0)
	requireKind(t, InsertJSONEachRow(ctx, c, TableRef{Name: "test"}, []map[string]any{nil}), ErrorKindClientValidation)
	fail := errors.New("producer failed")
	err := InsertJSONEachRowStream(ctx, c, TableRef{Name: "test"}, func(yield func(map[string]any, error) bool) {
		yield(nil, fail)
	})
	runtimeWant(t, err, fail)
	err = InsertJSONEachRowStream(ctx, c, TableRef{Name: "test"}, func(yield func(map[string]any, error) bool) {
		if yield(map[string]any{"v": 1}, nil) {
			yield(nil, fail)
		}
	})
	runtimeWant(t, errors.Is(err, fail), true)
	err = InsertJSONEachRowStream(ctx, c, TableRef{Name: "test"}, func(yield func(map[string]any, error) bool) {
		if yield(map[string]any{"v": 1}, nil) {
			yield(nil, nil)
		}
	})
	requireKind(t, err, ErrorKindClientValidation)
	err = InsertJSONEachRowStream(ctx, c, TableRef{Name: "test"}, func(yield func(map[string]any, error) bool) {
		if yield(map[string]any{"v": 1}, nil) {
			panic("source failed")
		}
	})
	requireKind(t, err, ErrorKindClientValidation)
}

func TestRuntimeJSONEarlyFailureReleasesSession(t *testing.T) {
	serverErr := errors.New("server rejected the upload")
	producerWaiting := make(chan struct{})
	sourceRelease := make(chan struct{})
	closerWaiting := make(chan struct{})
	closerRelease := make(chan struct{})
	closerDone := make(chan struct{})
	var cleanupCount atomic.Int64
	tr := runtimeTransportFunc(func(ctx context.Context, r TransportRequest) (TransportResponse, error) {
		if r.Source == nil {
			return TransportResponse{}, nil
		}
		expected := []byte("{\"v\":1}\n")
		first := make([]byte, len(expected))
		_, err := io.ReadFull(r.Source, first)
		runtimeMust(t, err)
		runtimeWant(t, bytes.Equal(first, expected), true)
		go func() {
			_, _ = io.Copy(io.Discard, r.Source)
		}()
		<-producerWaiting
		return TransportResponse{}, serverErr
	})
	c := runtimeClient(t, Config{Transport: tr, SessionID: "source"})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- InsertJSONEachRowStream(ctx, c, TableRef{Name: "test"}, func(yield func(map[string]any, error) bool) {
			if yield(map[string]any{"v": 1}, nil) {
				close(producerWaiting)
				<-sourceRelease
				yield(map[string]any{"v": 2}, nil)
			}
		}, WithSourceCloser(runtimeCloser(func() error {
			cleanupCount.Add(1)
			close(closerWaiting)
			<-closerRelease
			close(closerDone)
			return errors.New("secondary close error")
		})))
	}()
	select {
	case err := <-done:
		runtimeWant(t, errors.Is(err, serverErr), true)
	case <-ctx.Done():
		t.Fatal("upload waited on stalled source")
	}
	<-closerWaiting
	runtimeMust(t, c.Exec(ctx, "SELECT 1"))
	close(sourceRelease)
	close(closerRelease)
	<-closerDone
	runtimeWant(t, cleanupCount.Load(), int64(1))
}

func TestRuntimeSettingsAndParamsAcrossInsert(t *testing.T) {
	rec := NewRecordingTransport(nil)
	c := runtimeClient(t, Config{Transport: rec, Settings: Settings{"date_time_input_format": "basic"}})
	_, err := RunInSession(t.Context(), c, func(ctx context.Context, s *Session) (int, error) {
		err := InsertJSONEachRow(ctx, s, TableRef{Name: "t"}, []map[string]any{{"n": 1}}, WithExecSettings(Settings{"date_time_input_format": "best_effort_us"}))
		return 0, err
	}, WithSessionSettings(Settings{"date_time_input_format": "best_effort"}), WithSessionParams(map[string]any{"x": uint64(8)}))
	runtimeMust(t, err)
	req := rec.Requests()[0]
	runtimeWant(t, reflect.DeepEqual(req.HTTPParams, map[string]string{"x": "8"}), true)
	runtimeWant[any](t, req.Settings["date_time_input_format"], "best_effort_us")
	q := CompiledQuery{Params: make(map[string]any), HTTPParams: make(map[string]string), ParamTypes: make(map[string]TypeInfo)}
	runtimeMust(t, c.addRequestParams(&q, executionOptions([]ExecOption{WithExecParams(map[string]any{"x": 9})})))
	runtimeWant(t, maps.Equal(q.HTTPParams, map[string]string{"x": "9"}), true)
}
