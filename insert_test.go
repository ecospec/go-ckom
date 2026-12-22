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
				runtimeWant(t, sql, "SET ROLE `batch_writer`")
				peer.packet(t, tcp.ServerCodeEndOfStream)
				_, sql, _ = peer.query(t)
				runtimeWant(t, sql, "INSERT INTO `typed_batch` (`id`) FORMAT Native")
				peer.block(t, tcp.ServerCodeData, "id")
				block := peer.data(t)
				runtimeWant(t, block.Rows, 1)
				runtimeWant[any](t, block.Columns[0].Column.RowAny(0), uint64(5))
				runtimeWant(t, peer.data(t).Rows, 0)
				peer.packet(t, tcp.ServerCodeEndOfStream)
			})
			c := runtimeClient(t, Config{Addrs: []string{"native:9000"}, DialContext: dial, Roles: []string{"batch_writer"}})
			id := Column("id", UInt64())
			table := NewTable("typed_batch", Memory{}, TableOptions{Columns: []AnyColumn{id}})
			creationCtx, cancel := context.WithCancel(t.Context())
			b, err := NewTypedBatch(creationCtx, c, table)
			cancel()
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

func TestRuntimeBatchObserverReentry(t *testing.T) {
	for _, abortAtStart := range []bool{false, true} {
		t.Run(map[bool]string{false: "finish", true: "start"}[abortAtStart], func(t *testing.T) {
			var b *BatchWriter
			rec := NewRecordingTransport(nil)
			finished := make(chan QueryEnd, 1)
			c := runtimeClient(t, Config{Transport: rec, Plugins: []QueryPlugin{runtimePlugin(func(ctx context.Context, _ QueryStart) QueryScope {
				runtimeWant(t, b.Rows(), 1)
				if abortAtStart {
					runtimeMust(t, b.Abort(ctx))
				}
				return QueryScope{Finish: func(e QueryEnd) {
					runtimeWant(t, b.Rows(), 0)
					runtimeMust(t, b.Abort(ctx))
					finished <- e
				}}
			})}})
			table := NewTable("observed_batch", Memory{}, TableOptions{Columns: []AnyColumn{Column("id", UInt64())}})
			var err error
			b, err = Batch(t.Context(), c, table)
			runtimeMust(t, err)
			runtimeMust(t, b.AppendRow(uint64(1)))
			result := make(chan error, 1)
			go func() { result <- b.Send(t.Context()) }()
			select {
			case err := <-result:
				if abortAtStart {
					requireKind(t, err, ErrorKindAborted)
				} else {
					runtimeMust(t, err)
				}
			case <-time.After(time.Second):
				t.Fatal("observer callback deadlocked")
			}
			select {
			case e := <-finished:
				if abortAtStart {
					runtimeWant(t, e.ErrorKind, ErrorKindAborted)
				} else {
					runtimeWant(t, e.ErrorKind, ErrorKind(""))
				}
			default:
				t.Fatal("missing Finish callback")
			}
			runtimeWant(t, len(rec.Requests()) == 0, abortAtStart)
		})
	}
}

type runtimePrepareBatchFunc func(context.Context, TransportRequest, []TransportColumn) (TransportBatch, error)

func (fn runtimePrepareBatchFunc) PrepareBatch(ctx context.Context, req TransportRequest, cols []TransportColumn) (TransportBatch, error) {
	return fn(ctx, req, cols)
}

func (runtimePrepareBatchFunc) Execute(context.Context, TransportRequest) (TransportResponse, error) {
	return TransportResponse{}, errors.New("unexpected Execute")
}

func TestRuntimeBatchAbortDuringPrepare(t *testing.T) {
	preparing := make(chan struct{})
	inner := new(runtimeTestBatch)
	c := runtimeClient(t, Config{Transport: runtimePrepareBatchFunc(func(ctx context.Context, _ TransportRequest, _ []TransportColumn) (TransportBatch, error) {
		close(preparing)
		<-ctx.Done()
		// Custom transports can return a backend even after cancellation.
		return inner, nil
	})})
	table := NewTable("aborting_batch", Memory{}, TableOptions{Columns: []AnyColumn{Column("id", UInt64())}})
	b, err := Batch(t.Context(), c, table)
	runtimeMust(t, err)
	runtimeMust(t, b.AppendRow(uint64(1)))
	result := make(chan error, 1)
	go func() { result <- b.Flush(t.Context()) }()
	select {
	case <-preparing:
	case <-time.After(time.Second):
		t.Fatal("batch did not start preparing")
	}
	requireKind(t, b.Abort(nil), ErrorKindClientValidation)
	select {
	case err := <-result:
		requireKind(t, err, ErrorKindAborted)
	case <-time.After(time.Second):
		t.Fatal("prepare did not stop after Abort")
	}
	runtimeWant(t, inner.aborts, 1)
	runtimeWant(t, len(inner.blocks), 0)
	runtimeWant(t, inner.sends, 0)
}

func TestRuntimeBatchCanceledExecutionState(t *testing.T) {
	for _, started := range []bool{false, true} {
		for _, send := range []bool{false, true} {
			inner := new(runtimeTestBatch)
			c := runtimeClient(t, Config{Transport: &runtimeBatchTransport{runtimeTestBatch: inner}})
			table := NewTable("state_batch", Memory{}, TableOptions{Columns: []AnyColumn{Column("id", UInt64())}})
			b, err := Batch(t.Context(), c, table)
			runtimeMust(t, err)
			runtimeMust(t, b.AppendRow(uint64(1)))
			want, aborts := ExecutionStateNotSent, 0
			if started {
				runtimeMust(t, b.Flush(t.Context()))
				want, aborts = ExecutionStateUnknown, 1
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if send {
				err = b.Send(ctx)
			} else {
				err = b.Flush(ctx)
			}
			runtimeWant(t, requireKind(t, err, ErrorKindAborted).ExecutionState, want)
			runtimeWant(t, errors.Is(err, context.Canceled), true)
			runtimeWant(t, inner.aborts, aborts)
		}
	}
}

type panickingInsertValue struct{}

func (panickingInsertValue) MarshalJSON() ([]byte, error) { panic("encode first row") }

func TestRuntimeJSONEachRowFirstRowPanic(t *testing.T) {
	for _, encode := range []bool{false, true} {
		rec := NewRecordingTransport(nil)
		c := runtimeClient(t, Config{Transport: rec})
		stopped := false
		err := InsertJSONEachRowStream(t.Context(), c, TableRef{Name: "events"}, func(yield func(map[string]any, error) bool) {
			defer func() { stopped = true }()
			if !encode {
				panic("produce first row")
			}
			yield(map[string]any{"id": panickingInsertValue{}}, nil)
		})
		runtimeWant(t, requireKind(t, err, ErrorKindClientValidation).Message, "JSONEachRow source panicked")
		runtimeWant(t, stopped, true)
		runtimeWant(t, len(rec.Requests()), 0)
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

func TestInsertRequiresColumnsWithoutDefault(t *testing.T) {
	tb := NewTableBuilder("accounts", Memory{})
	id := AddColumn(tb, Column("id", UInt64()))
	email := AddColumn(tb, Column("email", String()))
	note := AddColumn(tb, Column("note", Nullable(String())))
	plan := AddColumn(tb, Column("plan", String()).Default("free"))
	AddColumn(tb, Column("tags", Nested(Field("name", String()))))
	AddColumn(tb, Column("upper_email", String()).Materialized(RawExpr[string](RawFragment("upper(email)"))))
	seed := AddColumn(tb, Column("seed", String()).Ephemeral())
	table := tb.Build()

	full := []Assignment{Value(id, 1), Value(email, "a"), Value(note, cktype.Null[string]())}
	for _, tc := range []struct {
		name    string
		insert  InsertBuilder[Memory]
		missing string
	}{
		{"statement", Insert(table).Values(Value(id, 1), Value(email, "a")), "note"},
		{"explicit columns", Insert(table).Columns(id, note).Values(Value(id, 1), Value(note, cktype.Null[string]())), "email"},
		{"later row", Insert(table).Values(full...).Values(Value(id, 2), Value(note, cktype.Null[string]())), "email"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.insert.ToSQL()
			requireValidation(t, err, `required insert column "`+tc.missing+`"`)
		})
	}

	// Defaulted, Nested, generated, and ephemeral columns stay optional. An
	// explicit unset option is a deliberate request for DEFAULT.
	q, err := Insert(table).Values(full...).ToSQL()
	runtimeMust(t, err)
	runtimeWant(t, q.Body, "(1, 'a', NULL)")
	q, err = Insert(table).Columns(id, email, note, plan, seed).Values(
		append(full, DefaultValue(plan, cktype.None[string]()))...,
	).Values(Value(id, 2), DefaultValue(email, cktype.None[string]()), Value(note, cktype.Some("n"))).ToSQL()
	runtimeMust(t, err)
	runtimeWant(t, q.Body, "(1, 'a', NULL, DEFAULT, DEFAULT), (2, DEFAULT, 'n', DEFAULT, DEFAULT)")
}
