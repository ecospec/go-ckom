package ckom

import (
	"context"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

type Logger interface {
	Enabled(context.Context, slog.Level) bool
	LogAttrs(context.Context, slog.Level, string, ...slog.Attr)
}

var _ Logger = (*slog.Logger)(nil)

type QueryPlugin interface {
	Start(context.Context, QueryStart) QueryScope
}

type QueryStart struct {
	Operation, Mode, Kind           string
	Fingerprint, FingerprintHash    string
	ExecutionID, QueryID, SessionID string
	Database, Table, ServerAddress  string
	ServerPort                      int
	Format                          string
	RequestTimeout                  time.Duration
	StartTime                       time.Time
	UnsafeStatement                 string
}

// CompactStatement collapses whitespace runs and trims the statement.
func CompactStatement(sql string) string { return sqllex.CompactStatement(sql) }

// StatementFingerprintHash hashes the bounded, redacted SQL with FNV-1a.
func StatementFingerprintHash(sql string) string { return sqllex.StructuralFingerprintHash(sql) }

type QueryScope struct {
	Context context.Context
	Trace   TraceContext
	Finish  func(QueryEnd)
}

type QueryEnd struct {
	Duration       time.Duration
	Rows           uint64
	HasRows        bool
	Statistics     QueryStatistics
	ErrorKind      ErrorKind
	ExecutionState ExecutionState
	Error          SafeErrorClassification
	UnsafeErr      error
}

type QueryStatistics struct {
	Elapsed                time.Duration
	Rows, RowsRead         uint64
	BytesRead              uint64
	RowsBeforeLimitAtLeast uint64
	HasRowsBeforeLimit     bool
}

type TraceContext struct {
	TraceID [16]byte
	SpanID  [8]byte
	Flags   byte
	State   string
	version string
	suffix  string
}

func (t TraceContext) Valid() bool {
	return t.TraceID != [16]byte{} && t.SpanID != [8]byte{} && validTracestate(t.State)
}

func (t TraceContext) IsSampled() bool { return t.Flags&1 != 0 }

func (t TraceContext) Traceparent() string {
	if !t.Valid() {
		return ""
	}
	version := t.version
	if version == "" {
		version = "00"
	}
	return fmt.Sprintf("%s-%x-%x-%02x%s", version, t.TraceID, t.SpanID, t.Flags, t.suffix)
}

func (t TraceContext) Tracestate() string {
	if !t.Valid() {
		return ""
	}
	return t.State
}

func lowerHex(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'f')
	})
}

func ParseTraceContext(traceparent, tracestate string) (TraceContext, error) {
	invalid := invalidConfig("invalid W3C trace context")
	if len(traceparent) < 55 || traceparent[2] != '-' || traceparent[35] != '-' || traceparent[52] != '-' {
		return TraceContext{}, invalid
	}
	version := traceparent[:2]
	suffix := traceparent[55:]
	if version == "ff" || !lowerHex(version) || (suffix != "" &&
		(version == "00" || len(suffix) < 2 || suffix[0] != '-' ||
			strings.ContainsFunc(suffix, func(r rune) bool { return r <= ' ' || r >= 127 }))) {
		return TraceContext{}, invalid
	}
	traceID, spanID, flags := traceparent[3:35], traceparent[36:52], traceparent[53:55]
	if !lowerHex(traceID) || !lowerHex(spanID) || !lowerHex(flags) {
		return TraceContext{}, invalid
	}
	t := TraceContext{State: tracestate, suffix: suffix}
	if version != "00" {
		t.version = version
	}
	_, _ = hex.Decode(t.TraceID[:], []byte(traceID))
	_, _ = hex.Decode(t.SpanID[:], []byte(spanID))
	var flag [1]byte
	_, _ = hex.Decode(flag[:], []byte(flags))
	t.Flags = flag[0]
	if !t.Valid() {
		return TraceContext{}, invalid
	}
	return t, nil
}

func validTracestate(s string) bool {
	if s == "" {
		return true
	}
	if len(s) > 512 {
		return false
	}
	seen := make(map[string]struct{})
	for member := range strings.SplitSeq(s, ",") {
		member = strings.Trim(member, " \t")
		key, val, ok := strings.Cut(member, "=")
		if !ok || !validTraceKey(key) || val == "" || len(val) > 256 ||
			strings.ContainsFunc(val, func(r rune) bool { return r < ' ' || r > '~' || r == '=' }) {
			return false
		}
		if _, duplicate := seen[key]; duplicate || len(seen) == 32 {
			return false
		}
		seen[key] = struct{}{}
	}
	return true
}

func validTraceKey(key string) bool {
	part := func(s string, maxLen int, digitStart bool) bool {
		if s == "" || len(s) > maxLen {
			return false
		}
		for i, c := range s {
			if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' && (i > 0 || digitStart) ||
				i > 0 && strings.ContainsRune("_-*/", c) {
				continue
			}
			return false
		}
		return true
	}
	tenant, system, multi := strings.Cut(key, "@")
	if multi {
		return part(tenant, 241, true) && part(system, 14, false)
	}
	return part(key, 256, false)
}

type traceKey struct{}

func WithTraceContext(ctx context.Context, trace TraceContext) context.Context {
	return context.WithValue(ctx, traceKey{}, trace)
}

func TraceContextFromContext(ctx context.Context) (TraceContext, bool) {
	if ctx == nil {
		return TraceContext{}, false
	}
	t, ok := ctx.Value(traceKey{}).(TraceContext)
	return t, ok && t.Valid()
}

type slogPlugin struct {
	logger                 Logger
	level                  *slog.Level
	statement, diagnostics bool
}

type SlogOption func(*slogPlugin)

func WithSlogLevel(level slog.Level) SlogOption {
	return func(p *slogPlugin) { p.level = new(level) }
}

func WithSlogUnsafeStatement(enable bool) SlogOption {
	return func(p *slogPlugin) { p.statement = enable }
}

func WithSlogUnsafeErrorDiagnostics(enable bool) SlogOption {
	return func(p *slogPlugin) { p.diagnostics = enable }
}

func NewSlogPlugin(logger Logger, opts ...SlogOption) QueryPlugin {
	p := &slogPlugin{logger: logger}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	return p
}

func (p *slogPlugin) log(ctx context.Context, level slog.Level, msg string, attrs func() []slog.Attr) {
	if p.logger != nil && (p.level == nil || level >= *p.level) && p.logger.Enabled(ctx, level) {
		p.logger.LogAttrs(ctx, level, msg, attrs()...)
	}
}

func (p *slogPlugin) Start(ctx context.Context, start QueryStart) QueryScope {
	id := slog.String("query_id", start.QueryID)
	p.log(ctx, slog.LevelDebug, "ClickHouse request started", func() []slog.Attr {
		attrs := []slog.Attr{id, slog.String("operation", start.Operation), slog.String("mode", start.Mode),
			slog.String("fingerprint", start.Fingerprint), slog.String("fingerprint_hash", start.FingerprintHash)}
		if p.statement && start.UnsafeStatement != "" {
			attrs = append(attrs, slog.String("statement", start.UnsafeStatement))
		}
		return attrs
	})
	return QueryScope{Finish: func(end QueryEnd) {
		level, message := slog.LevelDebug, "ClickHouse request completed"
		if end.Error.ErrorType != "" {
			level, message = slog.LevelError, "ClickHouse request failed"
		}
		p.log(ctx, level, message, func() []slog.Attr {
			attrs := []slog.Attr{id, slog.Duration("duration", end.Duration)}
			if end.HasRows {
				attrs = append(attrs, slog.Uint64("rows", end.Rows))
			}
			if end.Error.ErrorType != "" {
				attrs = append(attrs, slog.String("error_type", end.Error.ErrorType),
					slog.String("error_kind", end.Error.Kind), slog.String("execution_state", end.Error.ExecutionState),
					slog.String("status_code", end.Error.StatusCode))
			}
			if p.diagnostics && end.UnsafeErr != nil {
				attrs = append(attrs, slog.Any("error", end.UnsafeErr))
			}
			return attrs
		})
	}}
}

type observation struct {
	once   sync.Once
	start  time.Time
	finish []observerFinish
}

type observerFinish struct {
	run         func(QueryEnd)
	diagnostics bool
}

func startPlugin(p QueryPlugin, ctx context.Context, event QueryStart) (scope QueryScope) {
	defer func() { _ = recover() }()
	return p.Start(ctx, event)
}

type observerContext struct {
	context.Context
	values context.Context
}

func (c observerContext) Value(key any) any {
	v := func() (value any) {
		defer func() { _ = recover() }()
		return c.values.Value(key)
	}()
	if v != nil {
		return v
	}
	return c.Context.Value(key)
}

func (c *Client) observe(ctx context.Context, request *TransportRequest) (context.Context, *observation) {
	if len(c.plugins) == 0 {
		return ctx, nil
	}
	now := time.Now()
	obs := &observation{start: now}
	event := QueryStart{
		Operation: request.Operation, Mode: request.Mode, Kind: string(c.cfg.Protocol),
		Fingerprint: sqllex.StructuralFingerprint(request.SQL), FingerprintHash: StatementFingerprintHash(request.SQL),
		ExecutionID: uuid.NewV4().String(), QueryID: request.QueryID, SessionID: request.SessionID,
		Database: request.Database, Table: request.Table, Format: request.Format, RequestTimeout: request.Timeout, StartTime: now,
		ServerAddress: request.ServerAddress, ServerPort: request.ServerPort,
	}
	for _, p := range c.plugins {
		start := event
		unsafeStatement, unsafeErr := c.cfg.UnsafeIncludeStatement, c.cfg.UnsafeIncludeErrorDiagnostics
		if logger, ok := p.(*slogPlugin); ok && logger != nil {
			unsafeStatement, unsafeErr = logger.statement, logger.diagnostics
		}
		if unsafeStatement {
			start.UnsafeStatement = request.SQL
		}
		scope := startPlugin(p, ctx, start)
		if scope.Context != nil {
			ctx = observerContext{Context: ctx, values: scope.Context}
		}
		if scope.Trace.Valid() && request.Trace == (TraceContext{}) {
			request.Trace = scope.Trace
		}
		if scope.Finish != nil {
			obs.finish = append(obs.finish, observerFinish{run: scope.Finish, diagnostics: unsafeErr})
		}
	}
	return ctx, obs
}

func (o *observation) end(rows uint64, hasRows bool, stats QueryStatistics, err error) {
	if o == nil {
		return
	}
	o.once.Do(func() {
		safe := ClassifyError(err)
		base := QueryEnd{Duration: time.Since(o.start), Rows: rows, HasRows: hasRows, Statistics: stats,
			Error: safe, ErrorKind: ErrorKind(safe.Kind), ExecutionState: ExecutionState(safe.ExecutionState)}
		for i := len(o.finish) - 1; i >= 0; i-- {
			hook := o.finish[i]
			end := base
			if hook.diagnostics {
				end.UnsafeErr = err
			}
			func() {
				defer func() { _ = recover() }()
				hook.run(end)
			}()
		}
		clear(o.finish)
		o.finish = nil
	})
}
