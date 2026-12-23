package native

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/internal/tcp"
	"github.com/ecospec/go-ckom/query"
)

var errPinnedConnectionLost = errors.New("native: pinned physical connection was lost")

type pinnedConn struct {
	net.Conn
	lost *atomic.Bool
}

func (c *pinnedConn) Close() error { c.lost.Store(true); return c.Conn.Close() }

type nativeSession struct {
	parent   *Client
	id       string
	addr     string
	tr       *tcp.Client
	settings []query.SettingKV
	lost     *atomic.Bool
	retired  atomic.Bool
	slots    ckexec.SessionQueue
	closeFn  func() error
}

var (
	_ ckexec.SessionHandle      = (*nativeSession)(nil)
	_ ckexec.BatchExecutor      = (*nativeSession)(nil)
	_ ckexec.JSONStreamExecutor = (*nativeSession)(nil)
)

// OpenSession creates a pinned single-socket Native TCP session handle for ckexec.RunInSession.
// If the physical TCP connection drops or Retire() is called, the handle refuses to silently
// reconnect to a fresh stateless socket.
func (c *Client) OpenSession(ctx context.Context, cfg ckexec.SessionConfig) (ckexec.SessionHandle, error) {
	if ctx == nil {
		return nil, valErr("missing context", nil)
	}
	if c == nil || c.ctx.Err() != nil {
		return nil, ckexec.NewError(ckexec.ErrorKindSession, ckexec.ExecutionStateNotSent, "native client is closed", nil)
	}
	addr := c.cfg.Addrs[c.pickEndpointIndex()]
	pinnedCfg := c.tcpCfg
	pinnedCfg.Pinned, pinnedCfg.Addrs, pinnedCfg.MaxOpenConns, pinnedCfg.MaxIdleConns = true, []string{addr}, 1, 1
	pinnedCfg.ConnMaxLifetime, pinnedCfg.ConnMaxIdleTime = 0, 0
	dial := pinnedCfg.DialContext
	if dial == nil {
		dial = (&net.Dialer{Timeout: pinnedCfg.DialTimeout}).DialContext
	}
	used, lost := new(atomic.Bool), new(atomic.Bool)
	pinnedCfg.DialContext = func(dctx context.Context, network, _ string) (net.Conn, error) {
		if used.Load() {
			return nil, errPinnedConnectionLost
		}
		conn, err := dial(dctx, network, addr)
		if err != nil {
			return nil, err
		}
		if conn == nil {
			return nil, errors.New("native dialer returned nil connection")
		}
		used.Store(true)
		return &pinnedConn{Conn: conn, lost: lost}, nil
	}

	tr, err := tcp.New(pinnedCfg)
	if err != nil {
		return nil, ckexec.NewError(ckexec.ErrorKindSession, ckexec.ExecutionStateNotSent, "could not open pinned native session", err)
	}
	ns := &nativeSession{parent: c, id: cfg.ID, addr: addr, tr: tr, settings: slices.Clone(cfg.Settings), lost: lost}
	ns.closeFn = sync.OnceValue(func() error { ns.retired.Store(true); return tr.Close() })
	return ns, nil
}

func (s *nativeSession) SessionID() string              { return s.id }
func (s *nativeSession) Capabilities() ckexec.DriverCap { return s.parent.Capabilities() }
func (s *nativeSession) CompileTarget() query.CompileTarget {
	return s.parent.CompileTarget()
}

func (s *nativeSession) checkPinned() error {
	if s.retired.Load() || s.lost.Load() {
		return ckexec.NewError(ckexec.ErrorKindSession, ckexec.ExecutionStateNotSent, errPinnedConnectionLost.Error(), errPinnedConnectionLost)
	}
	return nil
}

func (s *nativeSession) acquire(ctx context.Context, op string) (func(), error) {
	if err := s.checkPinned(); err != nil {
		return nil, err
	}
	release, err := s.slots.Acquire(ctx, s.id, 1)
	if err != nil {
		return nil, mapError(ctx, op, "", s.id, 0, ckexec.ExecutionStateNotSent, err)
	}
	if err := s.checkPinned(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func (s *nativeSession) classifyPinnedErr(err error) error {
	if err == nil || !s.lost.Load() {
		return err
	}
	if e, ok := ckexec.AsClickHouseError(err); ok && (e.ClickHouseCode != 0 || e.Kind == ckexec.ErrorKindAborted || e.Kind == ckexec.ErrorKindTimeout) {
		return err
	}
	state := ckexec.ExecutionStateUnknown
	if errors.Is(err, errPinnedConnectionLost) {
		state = ckexec.ExecutionStateNotSent
	}
	return ckexec.NewError(ckexec.ErrorKindSession, state, errPinnedConnectionLost.Error(), err)
}

func (s *nativeSession) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	release, err := s.acquire(ctx, "QUERY")
	if err != nil {
		return nil, err
	}
	stream, err := s.parent.queryBlocksOn(ctx, s.tr, s.id, s.addr, s.settings, plan, opts...)
	if err != nil {
		release()
		return nil, s.classifyPinnedErr(err)
	}
	if nbs, ok := stream.(*nativeBlockStream); ok {
		nbs.onClose = release
	} else {
		release()
	}
	return stream, nil
}

func (s *nativeSession) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	release, err := s.acquire(ctx, "EXEC")
	if err != nil {
		return ckexec.ExecSummary{}, err
	}
	defer release()
	sum, err := s.parent.execPlanOn(ctx, s.tr, s.id, s.addr, s.settings, plan, opts...)
	return sum, s.classifyPinnedErr(err)
}

func (s *nativeSession) OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	release, err := s.acquire(ctx, "INSERT")
	if err != nil {
		return nil, err
	}
	sink, err := s.parent.openInsertOn(ctx, s.tr, s.id, s.addr, s.settings, spec, opts...)
	if err != nil {
		release()
		return nil, s.classifyPinnedErr(err)
	}
	if nis, ok := sink.(*nativeInsertSink); ok {
		nis.onClose = release
	} else {
		release()
	}
	return sink, nil
}

func (s *nativeSession) InsertJSONEachRowStream(ctx context.Context, spec query.InsertSpec, r io.Reader, chunkRows int, opts ...ckexec.ExecOption) error {
	if err := s.checkPinned(); err != nil {
		return err
	}
	return s.classifyPinnedErr(s.parent.insertJSONEachRowStreamWith(ctx, s.OpenInsert, spec, r, chunkRows, opts...))
}

func (s *nativeSession) Retire() error { s.lost.Store(true); return s.closeFn() }
func (s *nativeSession) Close() error  { return s.closeFn() }
