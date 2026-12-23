package ckexec

import (
	"cmp"
	"context"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
	"uuid"

	"github.com/ecospec/go-ckom/internal/sqllex"
)

type QueryPlugin interface {
	Start(ctx context.Context, event QueryStartEvent) QueryScope
}
type QueryStartEvent struct {
	Operation, Transport, Mode, QueryID, SessionID, ExecutionID string
	Database, Table, ServerAddress                              string
	ServerPort                                                  int
	Format, Fingerprint, FingerprintHash, UnsafeStatement       string
	RequestTimeout                                              time.Duration
	StartTime                                                   time.Time
}
type QueryScope struct {
	Context context.Context
	Finish  func(QueryFinishEvent)
}
type QueryFinishEvent struct {
	Duration       time.Duration
	Rows, Bytes    uint64
	HasRows        bool
	Stats          QueryStats
	Trace          TraceContext
	ErrorKind      ErrorKind
	ExecutionState ExecutionState
	Error          SafeErrorClassification
	UnsafeErr      error
}

func CompactStatement(sql string) string         { return sqllex.CompactStatement(sql) }
func StructuralFingerprint(sql string) string    { return sqllex.StructuralFingerprint(sql) }
func StatementFingerprintHash(sql string) string { return sqllex.StructuralFingerprintHash(sql) }

type Observation struct {
	once   sync.Once
	start  time.Time
	trace  TraceContext
	finish []pluginFinish
}
type pluginFinish struct {
	run         func(QueryFinishEvent)
	diagnostics bool
}
type UnsafeDiagnosticPlugin interface {
	QueryPlugin
	IncludeUnsafeStatement() bool
	IncludeUnsafeDiagnostics() bool
}
type observerContext struct {
	context.Context
	values context.Context
}

func (c observerContext) Value(key any) any {
	if v := func() (value any) { defer func() { _ = recover() }(); return c.values.Value(key) }(); v != nil {
		return v
	}
	return c.Context.Value(key)
}
func Observe(ctx context.Context, plugins []QueryPlugin, rawSQL string, build func() QueryStartEvent) (context.Context, *Observation) {
	if len(plugins) > 0 {
		return observeSlow(ctx, plugins, rawSQL, build)
	}
	return ctx, nil
}
func observeSlow(ctx context.Context, plugins []QueryPlugin, rawSQL string, build func() QueryStartEvent) (context.Context, *Observation) {
	event := build()
	if event.StartTime.IsZero() {
		event.StartTime = time.Now()
	}
	event.ExecutionID = cmp.Or(event.ExecutionID, uuid.NewV4().String())
	if rawSQL != "" {
		event.Fingerprint = cmp.Or(event.Fingerprint, sqllex.StructuralFingerprint(rawSQL))
		event.FingerprintHash = cmp.Or(event.FingerprintHash, sqllex.StructuralFingerprintHash(rawSQL))
	}
	obs := &Observation{start: event.StartTime, finish: make([]pluginFinish, 0, len(plugins))}
	for _, p := range plugins {
		if p == nil {
			continue
		}
		start, wantDiag := event, false
		if opt, ok := p.(UnsafeDiagnosticPlugin); ok {
			if opt.IncludeUnsafeStatement() && rawSQL != "" {
				start.UnsafeStatement = rawSQL
			}
			wantDiag = opt.IncludeUnsafeDiagnostics()
		}
		scope := func() (sc QueryScope) { defer func() { _ = recover() }(); return p.Start(ctx, start) }()
		if scope.Context != nil {
			ctx = observerContext{Context: ctx, values: scope.Context}
		}
		if scope.Finish != nil {
			obs.finish = append(obs.finish, pluginFinish{run: scope.Finish, diagnostics: wantDiag})
		}
	}
	obs.trace, _ = TraceFromContext(ctx)
	return ctx, obs
}
func (o *Observation) Finish(rows, bytes uint64, hasRows bool, stats QueryStats, err error) {
	if o == nil {
		return
	}
	o.finishSlow(rows, bytes, hasRows, stats, err)
}
func (o *Observation) finishSlow(rows, bytes uint64, hasRows bool, stats QueryStats, err error) {
	o.once.Do(func() {
		safe := ClassifyError(err)
		base := QueryFinishEvent{
			Duration: time.Since(o.start), Rows: rows, Bytes: bytes, HasRows: hasRows, Stats: stats,
			Trace: o.trace, ErrorKind: ErrorKind(safe.Kind), ExecutionState: ExecutionState(safe.ExecutionState), Error: safe,
		}
		for i := len(o.finish) - 1; i >= 0; i-- {
			hook, ev := o.finish[i], base
			if hook.diagnostics {
				ev.UnsafeErr = err
			}
			func() { defer func() { _ = recover() }(); hook.run(ev) }()
		}
		clear(o.finish)
		o.finish = nil
	})
}

type SlogOption func(*slogPlugin)
type slogPlugin struct {
	logger                               *slog.Logger
	level                                *slog.Level
	includeStatement, includeDiagnostics bool
	maxDiagBytes                         int
}

func WithSlogLevel(level slog.Level) SlogOption { return func(p *slogPlugin) { p.level = new(level) } }
func WithSlogUnsafeStatement(enable bool) SlogOption {
	return func(p *slogPlugin) { p.includeStatement = enable }
}
func WithSlogUnsafeErrorDiagnostics(enable bool) SlogOption {
	return func(p *slogPlugin) { p.includeDiagnostics = enable }
}
func WithSlogMaxDiagnosticBytes(n int) SlogOption { return func(p *slogPlugin) { p.maxDiagBytes = n } }
func NewSlogPlugin(logger *slog.Logger, opts ...SlogOption) QueryPlugin {
	p := &slogPlugin{logger: logger, maxDiagBytes: 1024}
	applyOpts(p, opts)
	p.maxDiagBytes = min(cmp.Or(max(p.maxDiagBytes, 0), 1024), 4096)
	return p
}
func (p *slogPlugin) IncludeUnsafeStatement() bool   { return p.includeStatement }
func (p *slogPlugin) IncludeUnsafeDiagnostics() bool { return p.includeDiagnostics }
func (p *slogPlugin) enabled(ctx context.Context, level slog.Level) bool {
	return p.logger != nil && (p.level == nil || level >= *p.level) && p.logger.Enabled(ctx, level)
}
func (p *slogPlugin) log(ctx context.Context, level slog.Level, msg string, tc TraceContext, attrs ...slog.Attr) {
	if !tc.Valid() {
		tc, _ = TraceFromContext(ctx)
	}
	if tc.Valid() {
		attrs = append(attrs, slog.String("trace_id", tc.TraceIDHex()), slog.String("span_id", tc.SpanIDHex()))
	}
	p.logger.LogAttrs(ctx, level, msg, attrs...)
}
func (p *slogPlugin) Start(ctx context.Context, start QueryStartEvent) QueryScope {
	base := []slog.Attr{slog.String("op", start.Operation), slog.String("transport", start.Transport), slog.String("query_id", start.QueryID)}
	if p.enabled(ctx, slog.LevelDebug) {
		attrs := base
		if p.includeStatement && start.UnsafeStatement != "" {
			attrs = append(append([]slog.Attr(nil), base...), slog.String("statement", RedactDiagnostic(CompactStatement(start.UnsafeStatement), p.maxDiagBytes)))
		}
		p.log(ctx, slog.LevelDebug, "clickhouse operation started", TraceContext{}, attrs...)
	}
	return QueryScope{Finish: func(end QueryFinishEvent) {
		level, msg := slog.LevelDebug, "clickhouse operation completed"
		if end.Error.ErrorType != "" {
			level, msg = slog.LevelError, "clickhouse operation failed"
		}
		if !p.enabled(ctx, level) {
			return
		}
		attrs := append(append([]slog.Attr(nil), base...), slog.Float64("duration_ms", float64(end.Duration)/float64(time.Millisecond)), slog.Uint64("rows", end.Rows), slog.Uint64("bytes", end.Bytes))
		if end.Error.ErrorType != "" {
			attrs = append(attrs, slog.String("execution_state", end.Error.ExecutionState), slog.String("error_kind", end.Error.Kind), slog.Int("ch_code", end.Error.ClickHouseCode))
		}
		if p.includeDiagnostics && end.UnsafeErr != nil {
			attrs = append(attrs, slog.String("diagnostic", RedactDiagnostic(end.UnsafeErr.Error(), p.maxDiagBytes)))
		}
		p.log(ctx, level, msg, end.Trace, attrs...)
	}}
}

const credentialValuePattern = `(?:"(?:\\.|[^"\\])*(?:"|\\?$)|'(?:\\.|[^'\\])*(?:'|\\?$)|[^\s"'&,;<>]+)`

var (
	urlUserinfoRe = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^\s/?#"'<>]+@`)
	authValueRe   = regexp.MustCompile(`(?i)(\bauthorization["']?\s*[:=]\s*["']?(?:bearer|basic)|\bbearer)\s+` + credentialValuePattern)
	secretValueRe = regexp.MustCompile(`(?i)(\b(?:password|passwd|pwd|secret|token|api_key|access_key|x-clickhouse-key)["']?\s*[:=]\s*)` + credentialValuePattern)
)

func RedactDiagnostic(message string, limit int) string {
	limit = cmp.Or(max(limit, 0), 1024)
	message = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, message)
	message = secretValueRe.ReplaceAllString(authValueRe.ReplaceAllString(urlUserinfoRe.ReplaceAllString(message, "${1}***@"), "${1} ***"), "${1}***")
	if len(message) <= limit {
		return message
	}
	if limit < 3 {
		return "..."[:limit]
	}
	n := limit - 3
	for n > 0 && !utf8.RuneStart(message[n]) {
		n--
	}
	return message[:n] + "..."
}
