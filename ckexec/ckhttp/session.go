package ckhttp

import (
	"cmp"
	"context"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/internal/httpch"
	"github.com/ecospec/go-ckom/query"
)

type httpSession struct {
	parent   *Client
	meta     sessionMeta
	endpoint string
	tr       *httpch.Transport
	retired  atomic.Bool
	closeFn  func() error
}

var (
	_ ckexec.SessionHandle      = (*httpSession)(nil)
	_ ckexec.BatchExecutor      = (*httpSession)(nil)
	_ ckexec.JSONStreamExecutor = (*httpSession)(nil)
)

// OpenSession pins a ClickHouse HTTP session to a single endpoint with FIFO concurrency
// control and abandoned-stream background KILL QUERY SYNC + SESSION_IS_LOCKED recovery.
func (c *Client) OpenSession(ctx context.Context, cfg ckexec.SessionConfig) (ckexec.SessionHandle, error) {
	if ctx == nil {
		return nil, valErr("missing context", nil)
	}
	if c == nil || c.ctx.Err() != nil {
		return nil, ckexec.NewError(ckexec.ErrorKindSession, ckexec.ExecutionStateNotSent, "http client is closed", nil)
	}
	ep, tr := c.cfg.Endpoints[c.pickEndpointIndex()], c.tr
	if len(c.cfg.Endpoints) > 1 {
		pinned := c.httpCfg
		pinned.Endpoints, pinned.RoundTripper, pinned.TransportFunc = []string{ep}, c.rt, nil
		var err error
		if tr, err = httpch.New(pinned); err != nil {
			return nil, ckexec.NewError(ckexec.ErrorKindSession, ckexec.ExecutionStateNotSent, "could not pin HTTP session endpoint", err)
		}
	}
	hs := &httpSession{
		parent: c, endpoint: ep, tr: tr,
		meta: sessionMeta{id: cfg.ID, timeout: cfg.Timeout, check: cfg.Check, settings: slices.Clone(cfg.Settings)},
	}
	hs.closeFn = sync.OnceValue(func() error { hs.retired.Store(true); return nil })
	return hs, nil
}

func (s *httpSession) SessionID() string                  { return s.meta.id }
func (s *httpSession) Capabilities() ckexec.DriverCap     { return s.parent.Capabilities() }
func (s *httpSession) CompileTarget() query.CompileTarget { return s.parent.CompileTarget() }
func (s *httpSession) Retire() error                      { return s.closeFn() }
func (s *httpSession) Close() error                       { return s.closeFn() }

func (s *httpSession) checkOpen() error {
	if s.retired.Load() {
		return ckexec.NewError(ckexec.ErrorKindSession, ckexec.ExecutionStateNotSent, "http session is closed or retired", nil)
	}
	return nil
}

func (s *httpSession) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	if err := s.checkOpen(); err != nil {
		return nil, err
	}
	return s.parent.queryBlocksOn(ctx, s.tr, s.meta, s.endpoint, plan, opts...)
}

func (s *httpSession) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	if err := s.checkOpen(); err != nil {
		return ckexec.ExecSummary{}, err
	}
	return s.parent.execPlanOn(ctx, s.tr, s.meta, s.endpoint, plan, opts...)
}

func (s *httpSession) OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	if err := s.checkOpen(); err != nil {
		return nil, err
	}
	return s.parent.openInsertOn(ctx, s.tr, s.meta, s.endpoint, spec, opts...)
}

func (s *httpSession) InsertJSONEachRowStream(ctx context.Context, spec query.InsertSpec, r io.Reader, chunkRows int, opts ...ckexec.ExecOption) error {
	if err := s.checkOpen(); err != nil {
		return err
	}
	return s.parent.insertJSONEachRowStreamOn(ctx, s.tr, s.meta, s.endpoint, spec, r, chunkRows, opts...)
}

func (c *Client) recoverSession(tr *httpch.Transport, sess sessionMeta, abandonedQueryID string, timeout time.Duration, release func()) {
	if sess.id == "" || abandonedQueryID == "" || !c.addWork() {
		release()
		return
	}
	go func() {
		defer c.wg.Done()
		defer release()
		if c.ctx.Err() != nil {
			return
		}
		recTimeout := cmp.Or(timeout, c.cfg.RequestTimeout, 30*time.Second)
		recCtx, cancel := context.WithTimeout(c.ctx, recTimeout)
		defer cancel()
		if killPlan, err := ckadmin.KillQuery(abandonedQueryID).Sync().ToSQL(query.WithTarget(query.HTTPTarget())); err == nil {
			rawParams := make(map[string]string, len(killPlan.OrderedParams))
			for _, p := range killPlan.OrderedParams {
				rawParams[p.Name] = p.HTTPText
			}
			_, _ = tr.Exec(recCtx, httpch.CommandRequest{QueryRequest: httpch.QueryRequest{
				RequestOptions: httpch.RequestOptions{QueryID: ckexec.CreateSessionID(), Database: c.cfg.Database, DisableSession: true, RequestTimeout: recTimeout},
				SQL:            killPlan.Statement, RawParams: rawParams,
			}})
		}
		for delay := 10 * time.Millisecond; recCtx.Err() == nil; delay = min(2*delay, 250*time.Millisecond) {
			_, err := tr.Exec(recCtx, httpch.CommandRequest{QueryRequest: httpch.QueryRequest{
				RequestOptions: httpch.RequestOptions{QueryID: ckexec.CreateSessionID(), Database: c.cfg.Database, SessionID: sess.id, SessionTimeout: sess.timeout, ReplicaTag: sess.id, RequestTimeout: recTimeout},
				SQL:            "SELECT 1",
			}})
			if ce, ok := ckexec.AsClickHouseError(mapError(recCtx, "SELECT", "", sess.id, recTimeout, ckexec.ExecutionStateUnknown, err)); !ok || (ce.ClickHouseCode != 373 && ce.ClickHouseName != "SESSION_IS_LOCKED") {
				return
			}
			t := time.NewTimer(delay)
			select {
			case <-t.C:
			case <-recCtx.Done():
				t.Stop()
				return
			}
		}
	}()
}
