package ckom

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/MunMunMiao/go-ckom/internal/ir"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

func CreateSessionID() string {
	return "ckom_" + strings.ReplaceAll(uuid.NewV4().String(), "-", "_")
}

type SessionOption func(*sessionOptions)

type sessionOptions struct {
	id             string
	check          bool
	timeout        int
	settings       Settings
	headers        http.Header
	params         map[string]any
	onCleanupError func([]error, string)
	cleanupTimeout time.Duration
}

func WithSessionName(id string) SessionOption   { return func(o *sessionOptions) { o.id = id } }
func WithSession(id string) SessionOption       { return WithSessionName(id) }
func WithSessionIDOpt(id string) SessionOption  { return WithSessionName(id) }
func WithSessionCheck(check bool) SessionOption { return func(o *sessionOptions) { o.check = check } }
func WithSessionTimeout(seconds int) SessionOption {
	return func(o *sessionOptions) { o.timeout = seconds }
}
func WithSessionSettings(settings Settings) SessionOption {
	return func(o *sessionOptions) { o.settings = settings }
}
func WithSessionHeaders(headers http.Header) SessionOption {
	return func(o *sessionOptions) { o.headers = headers }
}
func WithSessionParams(params map[string]any) SessionOption {
	return func(o *sessionOptions) { o.params = params }
}
func WithSessionOnCleanupError(hook func([]error, string)) SessionOption {
	return func(o *sessionOptions) { o.onCleanupError = hook }
}
func WithSessionCleanupTimeout(timeout time.Duration) SessionOption {
	return func(o *sessionOptions) { o.cleanupTimeout = timeout }
}

type Session struct{ runtimeAPI }

type sessionState struct {
	id         string
	parent     *sessionState
	check      bool
	timeout    int
	settings   Settings
	headers    http.Header
	params     map[string]any
	transport  Transport
	address    string
	mu         sync.Mutex
	closed     bool
	tables     []string
	registered map[string]struct{}
}

type cleanupContextKey struct{}

func (s *sessionState) usable(ctx context.Context) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed || ctx.Value(cleanupContextKey{}) == s
}

func sessionError(message string, cause error) *Error {
	return newError(ErrorKindSession, ExecutionStateNotSent, message, cause)
}

func (s *Session) ID() string        { return s.session.id }
func (s *Session) SessionID() string { return s.ID() }

func (s *Session) WithSettings(settings Settings) *Session {
	child := *s
	child.settings, child.configErr = mergeDefaults(s.settings, settings, s.configErr)
	return &child
}

func RunInSession[T any](ctx context.Context, runner Runner, fn func(context.Context, *Session) (T, error), opts ...SessionOption) (result T, err error) {
	if isNil(runner) || fn == nil {
		return result, sessionError("session requires a runner and callback", nil)
	}
	r := runner.runtimeState()
	if r.root == nil || r.root.ctx.Err() != nil || (r.session != nil && !r.session.usable(ctx)) {
		return result, sessionError("session runner is closed", nil)
	}
	if r.configErr != nil {
		return result, r.configErr
	}
	if ctx.Err() != nil {
		return result, runtimeError(ctx, TransportRequest{}, ctx.Err(), ExecutionStateNotSent)
	}
	var o sessionOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if o.timeout < 0 || o.cleanupTimeout < 0 || (o.check && (o.id == "" || r.session != nil)) {
		return result, sessionError("invalid session check or timeout", nil)
	}
	id := cmp.Or(o.id, CreateSessionID())
	if sqllex.ValidateSessionID(id) != nil {
		return result, sessionError("invalid session ID", nil)
	}
	for p := r.session; p != nil; p = p.parent {
		if id == p.id {
			return result, sessionError("nested session reuses an ancestor session ID", nil)
		}
	}
	var priorSettings Settings
	var priorHeaders http.Header
	params := make(map[string]any)
	if p := r.session; p != nil {
		priorSettings, priorHeaders = p.settings, p.headers
		maps.Copy(params, p.params)
	}
	maps.Copy(params, o.params)
	settings, err := mergeSettingLayers(priorSettings, r.settings, o.settings)
	if err != nil {
		return result, err
	}
	if _, err := MergeSettings(r.root.client.cfg.Settings, settings); err != nil {
		return result, err
	}
	headers, err := mergeRequestHeaders(priorHeaders, o.headers)
	if err != nil {
		return result, err
	}
	transport, addr, closePin, err := combinePin(r.root, r.root.transport)
	if err != nil {
		return result, sessionError("could not pin session transport", err)
	}
	state := &sessionState{id: id, parent: r.session, check: o.check, timeout: o.timeout,
		settings: settings, headers: headers, params: params, transport: transport, address: addr}
	s := &Session{runtimeAPI{root: r.root, session: state}}
	var stopPin func() bool
	if closePin != nil {
		closePin = sync.OnceValue(closePin)
		stopPin = context.AfterFunc(r.root.ctx, func() { _ = closePin() })
	}
	defer func() {
		errs := s.cleanup(cmp.Or(o.cleanupTimeout, r.root.client.cfg.RequestTimeout, 30*time.Second))
		if closePin != nil {
			stopPin()
			if closeErr := closePin(); closeErr != nil {
				errs = append(errs, closeErr)
			}
		}
		if len(errs) == 0 {
			return
		}
		if o.onCleanupError != nil {
			func() {
				defer func() { _ = recover() }()
				o.onCleanupError(errs, id)
			}()
		} else if err == nil {
			err = sessionError("temporary session cleanup failed", errors.Join(errs...))
		}
	}()
	return fn(ctx, s)
}

func (s *Session) RegisterTempTable(name string) error {
	if ValidateIdentifier(name) != nil {
		return sessionError("invalid temporary table name", nil)
	}
	state := s.session
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.closed {
		return sessionError("session is closed", nil)
	}
	if state.registered == nil {
		state.registered = make(map[string]struct{})
	}
	if _, ok := state.registered[name]; !ok {
		state.registered[name] = struct{}{}
		state.tables = append(state.tables, name)
	}
	return nil
}

func (s *Session) CreateTemporaryTable(ctx context.Context, table AnyTable, opts ...ExportOptions) error {
	d, err := tableDefinition(table)
	if err != nil {
		return validationError("create temporary table", err)
	}
	compiled, err := ddlCompiler.CompileCreateTemporaryTable(d, exportOptions(opts)...)
	if err != nil {
		return validationError("create temporary table", err)
	}
	return s.CreateTemporaryTableRaw(ctx, d.Name, compiled.Statement)
}

func (s *Session) CreateTemporaryTableRaw(ctx context.Context, name, sql string, opts ...ExecOption) error {
	o := executionOptions(opts)
	if o.request.DisableSession || o.sessionSet && o.request.SessionID != s.ID() {
		return sessionError("temporary table requires its owning session", nil)
	}
	q, err := s.rawCompiled(sql, o)
	if err != nil {
		return err
	}
	q.Metadata.TableName = name
	req, err := s.request(ctx, o, q, "command")
	if err != nil {
		return err
	}
	if err := s.RegisterTempTable(name); err != nil {
		return err
	}
	return s.commandRequest(ctx, req)
}

func (s *Session) cleanup(timeout time.Duration) []error {
	state := s.session
	state.mu.Lock()
	state.closed = true
	tables := state.tables
	state.tables, state.registered = nil, nil
	state.mu.Unlock()
	if len(tables) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), cleanupContextKey{}, state), timeout)
	defer cancel()
	var errs []error
	for i := len(tables) - 1; i >= 0; i-- {
		ddl, err := CompileDropTableName("", tables[i], DropOptions{Temporary: true, IfExists: true})
		if err == nil {
			req, reqErr := s.request(ctx, executionOptions([]ExecOption{WithExecSessionCheck(false)}),
				CompiledQuery{Statement: ddl.Statement, Metadata: QueryMetadata{TableName: tables[i]}}, "command")
			err = reqErr
			if err == nil {
				err = s.commandRequest(ctx, req)
			}
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

type sessionQueue struct {
	mu      sync.Mutex
	entries map[string]*sessionSlot
}

type sessionSlot struct {
	active     int
	head, tail *sessionWaiter
}

type sessionWaiter struct {
	prev, next *sessionWaiter
	ready      chan struct{}
	ctx        context.Context
}

func (s *sessionSlot) unlink(w *sessionWaiter) {
	if w.prev == nil {
		s.head = w.next
	} else {
		w.prev.next = w.next
	}
	if w.next == nil {
		s.tail = w.prev
	} else {
		w.next.prev = w.prev
	}
	w.prev, w.next, w.ctx = nil, nil, nil
}

func (q *sessionQueue) acquire(ctx context.Context, id string, capacity int) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if id == "" {
		return func() {}, nil
	}
	q.mu.Lock()
	if q.entries == nil {
		q.entries = make(map[string]*sessionSlot)
	}
	s := q.entries[id]
	if s == nil {
		s = &sessionSlot{}
		q.entries[id] = s
	}
	release := func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		s.active--
		for w := s.head; w != nil; w = s.head {
			cancelled := w.ctx.Err() != nil
			s.unlink(w)
			if !cancelled {
				s.active++
				close(w.ready)
				break
			}
		}
		if s.active == 0 && s.head == nil {
			delete(q.entries, id)
		}
	}
	if s.active < capacity && s.head == nil {
		s.active++
		q.mu.Unlock()
		return sync.OnceFunc(release), nil
	}
	w := &sessionWaiter{ready: make(chan struct{}), ctx: ctx, prev: s.tail}
	if s.tail == nil {
		s.head = w
	} else {
		s.tail.next = w
	}
	s.tail = w
	q.mu.Unlock()

	select {
	case <-w.ready:
		if err := ctx.Err(); err != nil {
			release()
			return nil, err
		}
		return sync.OnceFunc(release), nil
	case <-ctx.Done():
		q.mu.Lock()
		if w.ctx != nil {
			s.unlink(w)
		}
		q.mu.Unlock()
		select {
		case <-w.ready:
			release()
		default:
		}
		return nil, ctx.Err()
	}
}

func (r runtimeAPI) recoverSession(req TransportRequest, done func(), closeStream ...func() error) {
	if req.SessionID == "" {
		done()
		return
	}
	root := r.root
	root.mu.Lock()
	defer root.mu.Unlock()
	if root.closed {
		done()
		for _, close := range closeStream {
			go func() { _ = close() }()
		}
		return
	}
	root.work.Go(func() {
		defer done()
		for _, close := range closeStream {
			_ = close()
		}
		ctx, cancel := context.WithTimeout(root.ctx, cmp.Or(req.Timeout, 30*time.Second))
		defer cancel()
		tr := r.transport()
		kill := req
		kill.QueryID = CreateSessionID()
		kill.SQL, kill.Operation, kill.Mode = "KILL QUERY WHERE query_id = {id:String} SYNC", "QUERY", "command"
		kill.Format, kill.Body, kill.Table = "", "", ""
		kill.SessionID, kill.SessionTimeout, kill.SessionCheck, kill.DisableSession = "", 0, false, true
		kill.Params = map[string]any{"id": req.QueryID}
		kill.ParamTypes = map[string]TypeInfo{"id": String().TypeInfo()}
		kill.HTTPParams = map[string]string{"id": req.QueryID}
		kill.Source = nil
		kill.IgnoreErrorResponse = false
		if pinned, ok := baseTransport(tr).(*nativeTransport); ok && pinned.lost != nil {
			if separate, err := pinned.recoveryTransport(); err == nil {
				_ = recoveryCommand(ctx, separate, kill)
				_ = separate.Close()
			}
		} else {
			_ = recoveryCommand(ctx, tr, kill)
		}

		probe := req
		probe.SQL, probe.Operation, probe.Mode = "SELECT 1", "SELECT", "command"
		probe.Format, probe.Body, probe.Table, probe.Source = "", "", "", nil
		probe.Params, probe.ParamTypes, probe.HTTPParams = nil, nil, nil
		probe.SessionCheck, probe.IgnoreErrorResponse = false, false
		for delay := 10 * time.Millisecond; ctx.Err() == nil; delay = min(2*delay, 250*time.Millisecond) {
			probe.QueryID = CreateSessionID()
			err := recoveryCommand(ctx, tr, probe)
			e, ok := AsClickHouseError(err)
			if !ok || (e.ClickHouseCode != 373 && e.ClickHouseName != "SESSION_IS_LOCKED") {
				return
			}
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return
			}
		}
	})
}

func recoveryCommand(ctx context.Context, tr Transport, req TransportRequest) error {
	if deadline, ok := ctx.Deadline(); ok {
		req.Timeout = time.Until(deadline)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	res, err := tr.Execute(ctx, req)
	if res.Stream != nil {
		for err == nil && res.Stream.Next() {
		}
		err = cmp.Or(err, res.Stream.Err(), res.Stream.Close())
	}
	return runtimeError(ctx, req, err, ExecutionStateUnknown)
}

var _ InsertTarget = TableRef{}
var _ InsertTarget = Table[Memory]{}

func insertTargetDef(target InsertTarget) (TableRef, *ir.TableDef, error) {
	if isNil(target) {
		return TableRef{}, nil, invalidConfig("missing insert target")
	}
	ref, err := target.tableTarget()
	if err != nil {
		return ref, nil, validationError("insert", err)
	}
	if table, ok := target.(AnyTable); ok {
		d, err := table.irTable()
		if err != nil {
			return ref, nil, validationError("insert", err)
		}
		return ref, &d, nil
	}
	return ref, nil, nil
}
