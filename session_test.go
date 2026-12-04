package ckom

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom/internal/tcp"
)

func TestRuntimeSessionLifecycle(t *testing.T) {
	c := runtimeClient(t, Config{Transport: NewRecordingTransport(nil), SessionID: "base", Settings: Settings{"threads": 1}})
	rec := c.root.transport.(*RecordingTransport)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var captured *Session
	result, err := RunInSession(ctx, c.WithSettings(Settings{"threads": 2}), func(ctx context.Context, parent *Session) (int, error) {
		captured = parent
		runtimeWant(t, parent.SessionID(), "parent")
		requireKind(t, parent.RegisterTempTable("bad name"), ErrorKindSession)
		runtimeMust(t, parent.RegisterTempTable("first"))
		runtimeMust(t, parent.RegisterTempTable("first"))
		tbl := NewTable("second", Memory{}, TableOptions{Columns: []AnyColumn{Column("x", UInt64())}})
		runtimeMust(t, parent.CreateTemporaryTable(ctx, tbl, ExportOptions{IfNotExists: true}))
		requireKind(t, parent.CreateTemporaryTable(ctx, nil), ErrorKindClientValidation)
		requireKind(t, parent.CreateTemporaryTableRaw(ctx, "x", "SELECT 1; DROP TABLE a"), ErrorKindClientValidation)
		requireKind(t, parent.CreateTemporaryTableRaw(ctx, "x", "CREATE TEMPORARY TABLE x (v UInt8)", WithExecDisableSession()), ErrorKindSession)
		runtimeMust(t, parent.WithSettings(Settings{"threads": 4}).Exec(ctx, "SELECT {x:UInt64}", WithExecSettings(Settings{"threads": 5})))
		runtimeMust(t, parent.Exec(ctx, "SELECT 1", WithExecSessionID("")))
		runtimeMust(t, parent.Exec(ctx, "SELECT 1", WithExecSessionID("session_override"), WithExecSessionTimeout(4)))
		requireKind(t, parent.WithSettings(Settings{"database": 1}).Exec(ctx, "SELECT 1"), ErrorKindClientValidation)
		noop := func(context.Context, *Session) (int, error) { return 0, nil }
		_, err := RunInSession(ctx, parent, noop, WithSession("parent"))
		requireKind(t, err, ErrorKindSession)
		_, err = RunInSession(ctx, parent, noop, WithSession("other"), WithSessionCheck(true))
		requireKind(t, err, ErrorKindSession)
		_, err = RunInSession(ctx, parent, func(ctx context.Context, child *Session) (int, error) {
			runtimeWant(t, child.ID(), "child")
			runtimeMust(t, child.RegisterTempTable("only_child"))
			runtimeMust(t, child.Exec(ctx, "SELECT {x:UInt64}"))
			return 0, nil
		}, WithSessionIDOpt("child"), WithSessionHeaders(http.Header{"X-Example": {"child"}}), WithSessionSettings(Settings{"threads": 8}))
		runtimeMust(t, err)
		cancel()
		return 123, nil
	}, nil, WithSessionName("parent"), WithSessionCheck(true), WithSessionTimeout(19), WithSessionParams(map[string]any{"x": uint64(9)}),
		WithSessionSettings(Settings{"threads": 3}), WithSessionCleanupTimeout(time.Second), WithSessionHeaders(http.Header{"X-Example": {"parent"}}))
	runtimeMust(t, err)
	runtimeWant(t, result, 123)
	requireKind(t, captured.RegisterTempTable("late"), ErrorKindSession)
	requireKind(t, captured.Exec(t.Context(), "SELECT 1"), ErrorKindSession)
	_, err = RunInSession(t.Context(), captured, func(context.Context, *Session) (int, error) { return 0, nil })
	requireKind(t, err, ErrorKindSession)
	reqs := rec.Requests()
	runtimeWant(t, len(reqs), 8)
	runtimeWant(t, reqs[0].SessionCheck, true)
	runtimeWant(t, reqs[0].Table, "second")
	runtimeWant(t, reqs[0].SessionTimeout, 19)
	runtimeWant(t, reqs[0].Headers.Get("X-Example"), "parent")
	runtimeWant(t, reqs[1].HTTPParams["x"], "9")
	runtimeWant[any](t, reqs[1].Settings["threads"], "5")
	runtimeWant(t, reqs[2].SessionID, "")
	runtimeWant(t, reqs[2].SessionTimeout, 0)
	runtimeWant(t, reqs[3].SessionID, "session_override")
	runtimeWant(t, reqs[3].ReplicaTag, "parent")
	runtimeWant(t, reqs[4].SessionID, "child")
	runtimeWant(t, reqs[4].HTTPParams["x"], "9")
	runtimeWant(t, reqs[4].Headers.Get("X-Example"), "child")
	runtimeWant[any](t, reqs[4].Settings["threads"], "8")
	for i, name := range []string{"only_child", "second", "first"} {
		runtimeWant(t, reqs[i+5].Table, name)
		runtimeWant(t, reqs[i+5].SQL, "DROP TEMPORARY TABLE IF EXISTS `"+name+"`")
		runtimeWant(t, reqs[i+5].SessionCheck, false)
	}
	noop := func(context.Context, *Session) (int, error) { return 0, nil }
	for _, options := range [][]SessionOption{
		{WithSessionCheck(true)}, {WithSessionName("bad id")}, {WithSessionTimeout(-1)}, {WithSessionCleanupTimeout(-1)},
		{WithSessionHeaders(http.Header{"X-Bad:": {"x"}})}, {WithSessionSettings(Settings{"database": 1})},
		{WithSessionSettings(Settings{"async_insert": true, "wait_for_async_insert": false})},
	} {
		_, err = RunInSession(t.Context(), c, noop, options...)
		if err == nil {
			t.Fatal("invalid session options accepted")
		}
	}
	_, err = RunInSession[int](t.Context(), c, nil)
	requireKind(t, err, ErrorKindSession)
	_, err = RunInSession(ctx, c, noop)
	requireKind(t, err, ErrorKindAborted)
	_, err = RunInSession(t.Context(), c.WithSettings(Settings{"query": 2}), noop)
	requireKind(t, err, ErrorKindClientValidation)
}

func TestRuntimeSessionCleanupErrors(t *testing.T) {
	drop := errors.New("drop failed")
	block := runtimeTransportFunc(func(ctx context.Context, req TransportRequest) (TransportResponse, error) {
		if ctx.Err() != nil {
			t.Error("cleanup reused canceled context")
		}
		if req.Operation == "DROP" {
			return TransportResponse{}, drop
		}
		return TransportResponse{}, nil
	})
	c := runtimeClient(t, Config{Transport: block})
	primary := errors.New("callback failed")
	for _, test := range []struct {
		primary error
		hook    bool
	}{{nil, false}, {primary, false}, {nil, true}, {primary, true}} {
		opts := []SessionOption{WithSessionName("session")}
		var called bool
		if test.hook {
			opts = append(opts, WithSessionOnCleanupError(func(errs []error, id string) {
				called = true
				runtimeWant(t, id, "session")
				runtimeWant(t, len(errs), 2)
				runtimeWant(t, errors.Is(errs[0], drop), true)
				panic("hook isolated")
			}))
		}
		value, err := RunInSession(t.Context(), c, func(ctx context.Context, s *Session) (int, error) {
			runtimeWant(t, strings.HasPrefix(CreateSessionID(), "ckom_"), true)
			runtimeMust(t, s.RegisterTempTable("a"))
			runtimeMust(t, s.RegisterTempTable("b"))
			return 42, test.primary
		}, opts...)
		runtimeWant(t, value, 42)
		runtimeWant(t, called, test.hook)
		switch {
		case test.primary != nil:
			runtimeWant(t, err, primary)
		case test.hook:
			runtimeMust(t, err)
		default:
			requireKind(t, err, ErrorKindSession)
			runtimeWant(t, errors.Is(err, drop), true)
		}
	}
}

func TestRuntimeSessionHTTPPin(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	tr := runtimeRoundTrip(func(r *http.Request) (*http.Response, error) {
		stmt := readRuntimeBody(t, r.Body)
		mu.Lock()
		seen = append(seen, r.URL.Host+" "+r.Header.Get("X-ClickHouse-Replica-Tag")+" "+r.URL.Query().Get("session_id")+" "+stmt)
		mu.Unlock()
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	direct, err := NewHTTPTransport(Config{Endpoints: []string{"http://a:8123", "http://b:8123"}, RoundTripper: tr, Failover: FailoverRoundRobin})
	runtimeMust(t, err)
	record := NewRecordingTransport(direct)
	c := runtimeClient(t, Config{Transport: record, Failover: FailoverRoundRobin})
	for _, id := range []string{"first", "second"} {
		_, err := RunInSession(t.Context(), c, func(ctx context.Context, s *Session) (int, error) {
			runtimeMust(t, s.CreateTemporaryTableRaw(ctx, "temp", "CREATE TEMPORARY TABLE temp (x UInt8)"))
			runtimeMust(t, s.Exec(ctx, "SELECT 1", WithExecDisableSession(), WithExecReplicaTag("ignored")))
			return 0, nil
		}, WithSessionName(id))
		runtimeMust(t, err)
	}
	mu.Lock()
	defer mu.Unlock()
	for i, host := range []string{"a:8123", "b:8123"} {
		id := []string{"first", "second"}[i]
		runtimeWant(t, seen[i*3], host+" "+id+" "+id+" CREATE TEMPORARY TABLE temp (x UInt8)")
		runtimeWant(t, seen[i*3+1], host+" "+id+"  SELECT 1")
		runtimeWant(t, seen[i*3+2], host+" "+id+" "+id+" DROP TEMPORARY TABLE IF EXISTS `temp`")
	}
	runtimeWant(t, record.Requests()[0].ServerAddress, "a")
	runtimeWant(t, record.Requests()[3].ServerAddress, "b")
	for range 5 {
		n := c.root.endpointIndex(FailoverRandom, 2)
		if n != 0 && n != 1 {
			t.Fatal(n)
		}
	}
}

func waitRuntime(t *testing.T, pred func() bool) {
	t.Helper()
	until := time.NewTimer(time.Second)
	defer until.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for !pred() {
		select {
		case <-until.C:
			t.Fatal("condition did not become true")
		case <-tick.C:
		}
	}
}

func TestRuntimeSessionFIFO(t *testing.T) {
	q := new(sessionQueue)
	ctx := t.Context()
	a, err := q.acquire(ctx, "id", 2)
	runtimeMust(t, err)
	b, err := q.acquire(ctx, "id", 2)
	runtimeMust(t, err)
	other, err := q.acquire(ctx, "independent", 1)
	runtimeMust(t, err)
	other()
	other()
	waiters := func() int {
		q.mu.Lock()
		defer q.mu.Unlock()
		s := q.entries["id"]
		n := 0
		for w := s.head; w != nil; w = w.next {
			n++
		}
		return n
	}
	var order []int
	var mu sync.Mutex
	var wg sync.WaitGroup
	var cancelled atomic.Int64
	ctxs := make([]context.CancelFunc, 5)
	for i := range ctxs {
		wait, cancel := context.WithCancel(ctx)
		ctxs[i] = cancel
		wg.Go(func() {
			free, err := q.acquire(wait, "id", 2)
			if errors.Is(err, context.Canceled) {
				cancelled.Add(1)
				return
			}
			runtimeMust(t, err)
			mu.Lock()
			order = append(order, i)
			mu.Unlock()
			free()
		})
		waitRuntime(t, func() bool { return waiters() == i+1 })
	}
	ctxs[0]()
	ctxs[2]()
	ctxs[4]()
	waitRuntime(t, func() bool { return waiters() == 2 })
	a()
	a()
	wg.Wait()
	b()
	for _, cancel := range ctxs {
		cancel()
	}
	runtimeWant(t, cancelled.Load(), int64(3))
	runtimeWant(t, reflect.DeepEqual(order, []int{1, 3}), true)
	runtimeWant(t, len(q.entries), 0)
	empty, err := q.acquire(ctx, "", 1)
	runtimeMust(t, err)
	empty()
}

func TestRuntimeAbandonedSessionRecovery(t *testing.T) {
	var observed atomic.Int32
	hook := runtimePlugin(func(context.Context, QueryStart) QueryScope {
		observed.Add(1)
		return QueryScope{}
	})
	type event struct{ req TransportRequest }
	requests := make(chan event, 10)
	pollGate := make(chan struct{})
	var polls atomic.Int32
	stream := &runtimeStream{cols: []ColumnMeta{{"v", UInt64().TypeInfo()}}, rows: [][]any{{uint64(8)}, {uint64(9)}}}
	tr := runtimeTransportFunc(func(ctx context.Context, req TransportRequest) (TransportResponse, error) {
		requests <- event{req}
		switch {
		case strings.HasPrefix(req.SQL, "KILL QUERY"):
			return TransportResponse{}, errors.New("best-effort kill failed")
		case req.Mode == "stream":
			return TransportResponse{Stream: stream}, nil
		case req.SQL == "SELECT 1":
			if polls.Add(1) == 1 {
				return TransportResponse{}, &Error{Kind: ErrorKindRequestFailed, ExecutionState: ExecutionStateRejected, ClickHouseCode: 373}
			}
			select {
			case <-pollGate:
			case <-ctx.Done():
				return TransportResponse{}, ctx.Err()
			}
			return TransportResponse{}, nil
		default:
			return TransportResponse{}, nil
		}
	})
	c := runtimeClient(t, Config{Transport: tr, SessionID: "named", RequestTimeout: time.Second, Plugins: []QueryPlugin{hook}})
	for v, err := range Select().Select1(As(Literal(UInt64(), 1), "v")).Stream(t.Context(), c, WithQueryID("original"), WithExecRoles("ops"), WithExecReplicaTag("pin"), WithExecHeaders(http.Header{"X-Test": {"carry"}})) {
		runtimeMust(t, err)
		runtimeWant(t, v, uint64(8))
		break
	}
	runtimeWant(t, stream.closed, 1)
	first := (<-requests).req
	runtimeWant(t, first.SessionID, "named")
	kill := (<-requests).req
	runtimeWant(t, kill.DisableSession, true)
	runtimeWant(t, kill.SessionID, "")
	runtimeWant(t, kill.Params["id"], any("original"))
	runtimeWant(t, kill.Roles[0], "ops")
	runtimeWant(t, kill.Headers.Get("X-Test"), "carry")
	runtimeWant(t, kill.ReplicaTag, "pin")
	if kill.QueryID == "original" || kill.QueryID == "" {
		t.Fatal(kill.QueryID)
	}
	runtimeWant(t, (<-requests).req.SessionID, "named")
	runtimeWant(t, (<-requests).req.SQL, "SELECT 1")
	done := make(chan error, 1)
	go func() { done <- c.Exec(t.Context(), "SELECT 2") }()
	select {
	case early := <-requests:
		t.Fatalf("queued request executed early: %s", early.req.SQL)
	case <-time.After(15 * time.Millisecond):
	}
	close(pollGate)
	runtimeWant(t, (<-requests).req.SQL, "SELECT 2")
	runtimeMust(t, <-done)
	runtimeWant(t, observed.Load(), int32(2))
}

func TestRuntimeClientCloseCancelsRecoveryAndAdmission(t *testing.T) {
	started := make(chan struct{})
	stream := &runtimeStream{cols: []ColumnMeta{{"v", UInt64().TypeInfo()}}, rows: [][]any{{uint64(8)}}}
	c := runtimeClient(t, Config{SessionID: "same", Transport: runtimeTransportFunc(func(ctx context.Context, req TransportRequest) (TransportResponse, error) {
		if req.Mode == "query" {
			return TransportResponse{Stream: stream}, nil
		}
		close(started)
		<-ctx.Done()
		return TransportResponse{}, ctx.Err()
	})})
	raw, err := c.QueryRaw(t.Context(), "SELECT 1")
	runtimeMust(t, err)
	runtimeMust(t, raw.Close())
	<-started
	result := make(chan error, 1)
	go func() { result <- c.Exec(t.Context(), "SELECT 2") }()
	waitRuntime(t, func() bool {
		c.root.slots.mu.Lock()
		defer c.root.slots.mu.Unlock()
		slot := c.root.slots.entries["same"]
		return slot != nil && slot.head != nil
	})
	runtimeMust(t, c.Close())
	runtimeWant(t, errors.Is(<-result, context.Canceled), true)
}

func TestRuntimePinnedSessionPreservesManualRole(t *testing.T) {
	dial := runtimeNativeDial(t, func(peer runtimeTCPPeer) {
		steps := []struct {
			query string
			ping  bool
		}{
			{"SET ROLE `manual`", false},
			{"SELECT 1", true},
			{"SET ROLE `reader`", true},
			{"SELECT 2", false},
			{"SET ROLE NONE", true},
			{"SELECT 3", false},
			{"SET ROLE DEFAULT", true},
			{"SELECT 4", false},
		}
		for _, step := range steps {
			if step.ping {
				runtimeWant(t, runtimeRead(t, peer.r.ReadUVarInt), uint64(tcp.ClientCodePing))
				peer.packet(t, tcp.ServerCodePong)
			}
			_, sql, _ := peer.query(t)
			runtimeWant(t, sql, step.query)
			peer.packet(t, tcp.ServerCodeEndOfStream)
		}
	})
	c := runtimeClient(t, Config{Addrs: []string{"native:9000"}, DialContext: dial})
	_, err := RunInSession(t.Context(), c, func(ctx context.Context, s *Session) (int, error) {
		runtimeMust(t, s.Exec(ctx, "SET ROLE `manual`"))
		runtimeMust(t, s.Exec(ctx, "SELECT 1"))
		runtimeMust(t, s.Exec(ctx, "SELECT 2", WithExecRoles("reader")))
		runtimeMust(t, s.Exec(ctx, "SELECT 3", WithExecRoles()))
		runtimeMust(t, s.Exec(ctx, "SELECT 4"))
		runtimeMust(t, s.close())
		requireKind(t, s.Exec(ctx, "SELECT 5"), ErrorKindSession)
		runtimeMust(t, c.Close())
		return 0, nil
	})
	runtimeMust(t, err)
}

func TestRuntimePinnedBatchDisconnectState(t *testing.T) {
	var connections atomic.Int32
	dial := runtimeNativeDial(t, func(peer runtimeTCPPeer) {
		connections.Add(1)
		_, sql, _ := peer.query(t)
		runtimeWant(t, sql, "INSERT INTO `pinned_batch` (`id`) FORMAT Native")
		peer.block(t, tcp.ServerCodeData, "id")
		runtimeWant(t, peer.data(t).Rows, 1)
		runtimeWant(t, peer.data(t).Rows, 0)
		// Drop the reply after receiving the complete insert.
	})
	c := runtimeClient(t, Config{Addrs: []string{"native:9000"}, DialContext: dial})
	table := NewTable("pinned_batch", Memory{}, TableOptions{Columns: []AnyColumn{Column("id", UInt64())}})
	_, err := RunInSession(t.Context(), c, func(ctx context.Context, s *Session) (int, error) {
		b, err := Batch(ctx, s, table)
		runtimeMust(t, err)
		runtimeMust(t, b.AppendRow(uint64(1)))
		lost := requireKind(t, b.Send(ctx), ErrorKindSession)
		runtimeWant(t, lost.ExecutionState, ExecutionStateUnknown)
		runtimeWant(t, errors.Is(lost, io.EOF), true)
		lost = requireKind(t, s.Exec(ctx, "SELECT 1"), ErrorKindSession)
		runtimeWant(t, lost.ExecutionState, ExecutionStateNotSent)
		runtimeWant(t, errors.Is(lost, errPinnedConnectionLost), true)
		b, err = Batch(ctx, s, table)
		runtimeMust(t, err)
		runtimeMust(t, b.AppendRow(uint64(2)))
		lost = requireKind(t, b.Send(ctx), ErrorKindSession)
		runtimeWant(t, lost.ExecutionState, ExecutionStateNotSent)
		runtimeWant(t, errors.Is(lost, errPinnedConnectionLost), true)
		return 0, nil
	})
	runtimeMust(t, err)
	runtimeWant(t, connections.Load(), int32(1))
}

type runtimeCloseTransport struct {
	runtimeTransportFunc
	close func() error
}

func (tr runtimeCloseTransport) Close() error { return tr.close() }

func TestRuntimeClientCloseWaitsForRecoveryStreamClose(t *testing.T) {
	transportClosing, streamClosing := make(chan struct{}), make(chan struct{})
	releaseTransport, releaseStream := make(chan struct{}), make(chan struct{})
	allowTransport := sync.OnceFunc(func() { close(releaseTransport) })
	allowStream := sync.OnceFunc(func() { close(releaseStream) })
	defer allowTransport()
	defer allowStream()
	c := runtimeClient(t, Config{Transport: runtimeCloseTransport{close: func() error {
		close(transportClosing)
		<-releaseTransport
		return nil
	}}})
	closed := make(chan error, 1)
	go func() { closed <- c.Close() }()
	<-transportClosing
	done := make(chan struct{})
	c.api().recoverSession(TransportRequest{SessionID: "named"}, func() { close(done) }, func() error {
		close(streamClosing)
		<-releaseStream
		return nil
	})
	<-done
	<-streamClosing
	allowTransport()
	select {
	case err := <-closed:
		t.Fatalf("Client.Close returned while stream close was pending: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	allowStream()
	runtimeMust(t, <-closed)
}
