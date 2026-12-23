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
		return nil, ckexec.NewError(ckexec.ErrorKindClientValidation, ckexec.ExecutionStateNotSent, "missing context", nil)
	}
	if c == nil || c.ctx.Err() != nil {
		return nil, ckexec.NewError(ckexec.ErrorKindSession, ckexec.ExecutionStateNotSent, "http client is closed", nil)
	}
	idx := c.pickEndpointIndex()
	ep := c.cfg.Endpoints[idx]
	tr := c.tr
	if len(c.cfg.Endpoints) > 1 {
		pinnedCfg := c.httpCfg
		pinnedCfg.Endpoints = []string{ep}
		pinnedCfg.RoundTripper = c.rt
		pinnedCfg.TransportFunc = nil
		var err error
		tr, err = httpch.New(pinnedCfg)
		if err != nil {
			return nil, ckexec.NewError(ckexec.ErrorKindSession, ckexec.ExecutionStateNotSent, "could not pin HTTP session endpoint", err)
		}
	}
	hs := &httpSession{
		parent:   c,
		meta:     sessionMeta{id: cfg.ID, timeout: cfg.Timeout, check: cfg.Check, settings: slices.Clone(cfg.Settings)},
		endpoint: ep,
		tr:       tr,
	}
	hs.closeFn = sync.OnceValue(func() error {
		hs.retired.Store(true)
		return nil
	})
	return hs, nil
}

func (s *httpSession) SessionID() string            { return s.meta.id }
func (s *httpSession) Capabilities() ckexec.DriverCap { return s.parent.Capabilities() }
func (s *httpSession) CompileTarget() query.CompileTarget {
	return s.parent.CompileTarget()
}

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

func (s *httpSession) Retire() error { return s.closeFn() }
func (s *httpSession) Close() error  { return s.closeFn() }

// recoverSession asynchronously issues KILL QUERY WHERE query_id = {ckp_1:String} SYNC
// for an abandoned named HTTP session stream, then probes SELECT 1 with 10ms -> 250ms
// exponential backoff while ClickHouse reports Code 373 (SESSION_IS_LOCKED), holding
// the FIFO concurrency slot until the session unlocks cleanly.
func (c *Client) recoverSession(tr *httpch.Transport, sess sessionMeta, abandonedQueryID string, timeout time.Duration, release func()) {
	if sess.id == "" || abandonedQueryID == "" {
		release()
		return
	}
	if !c.addWork() {
		release()
		return
	}
	go func() {
		defer c.finishWork()
		defer release()

		c.mu.Lock()
		closed := c.closed
		c.mu.Unlock()
		if closed || c.ctx.Err() != nil {
			return
		}

		recTimeout := cmp.Or(timeout, c.cfg.RequestTimeout, 30*time.Second)
		recCtx, cancel := context.WithTimeout(c.ctx, recTimeout)
		defer cancel()

		// Step 1: Send KILL QUERY WHERE query_id = {ckp_1:String} SYNC outside the locked session.
		if killPlan, err := ckadmin.KillQuery(abandonedQueryID).Sync().ToSQL(query.WithTarget(query.HTTPTarget())); err == nil {
			rawParams := make(map[string]string, len(killPlan.OrderedParams))
			for _, p := range killPlan.OrderedParams {
				rawParams[p.Name] = p.HTTPText
			}
			_, _ = tr.Command(recCtx, httpch.CommandRequest{
				QueryRequest: httpch.QueryRequest{
					RequestOptions: httpch.RequestOptions{
						QueryID:        ckexec.CreateSessionID(),
						Database:       c.cfg.Database,
						DisableSession: true,
						RequestTimeout: recTimeout,
					},
					SQL:       killPlan.Statement,
					RawParams: rawParams,
				},
			})
		}

		// Step 2: Probe SELECT 1 on the session until ClickHouse clears SESSION_IS_LOCKED (373).
		for delay := 10 * time.Millisecond; recCtx.Err() == nil; delay = min(2*delay, 250*time.Millisecond) {
			_, err := tr.Command(recCtx, httpch.CommandRequest{
				QueryRequest: httpch.QueryRequest{
					RequestOptions: httpch.RequestOptions{
						QueryID:        ckexec.CreateSessionID(),
						Database:       c.cfg.Database,
						SessionID:      sess.id,
						SessionTimeout: sess.timeout,
						SessionCheck:   false,
						ReplicaTag:     sess.id,
						RequestTimeout: recTimeout,
					},
					SQL: "SELECT 1",
				},
			})
			mapped := mapError(recCtx, "SELECT", "", sess.id, recTimeout, ckexec.ExecutionStateUnknown, err)
			ce, ok := ckexec.AsClickHouseError(mapped)
			if !ok || (ce.ClickHouseCode != 373 && ce.ClickHouseName != "SESSION_IS_LOCKED") {
				return
			}
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-recCtx.Done():
				timer.Stop()
				return
			}
		}
	}()
}
