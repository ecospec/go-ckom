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
)

type (
	QueryPlugin interface {
		Start(ctx context.Context, event QueryStartEvent) QueryScope
	}
	UnsafeDiagnosticPlugin interface {
		QueryPlugin
		IncludeUnsafeStatement() bool
		IncludeUnsafeDiagnostics() bool
	}
	QueryStartEvent struct {
		Operation, Transport, Mode, QueryID, SessionID, ExecutionID string
		Database, Table, ServerAddress, Format, UnsafeStatement     string
		ServerPort                                                  int
		RequestTimeout                                              time.Duration
		StartTime                                                   time.Time
	}
	QueryScope struct {
		Context context.Context
		Finish  func(QueryFinishEvent)
	}
	QueryFinishEvent struct {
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
	finishHook struct {
		run         func(QueryFinishEvent)
		diagnostics bool
	}
	Observation struct {
		once   sync.Once
		start  time.Time
		trace  TraceContext
		finish []finishHook
	}
	observerContext struct {
		context.Context
		values context.Context
	}
	slogPlugin struct{ logger *slog.Logger }
)

func CompactStatement(sql string) string {
	return strings.Join(strings.FieldsFunc(sql, func(r rune) bool { return r == '\uFEFF' || (r != '\u0085' && unicode.IsSpace(r)) }), " ")
}

func (c observerContext) Value(key any) any {
	if v := c.values.Value(key); v != nil {
		return v
	}
	return c.Context.Value(key)
}
func Observe(ctx context.Context, plugins []QueryPlugin, rawSQL string, build func() QueryStartEvent) (context.Context, *Observation) {
	if len(plugins) == 0 {
		return ctx, nil
	}
	event := build()
	if event.StartTime.IsZero() {
		event.StartTime = time.Now()
	}
	event.ExecutionID = cmp.Or(event.ExecutionID, uuid.NewV4().String())
	obs := &Observation{start: event.StartTime}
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
			ctx = observerContext{ctx, scope.Context}
		}
		if scope.Finish != nil {
			obs.finish = append(obs.finish, finishHook{scope.Finish, wantDiag})
		}
	}
	obs.trace, _ = TraceFromContext(ctx)
	return ctx, obs
}
func (o *Observation) Finish(rows, bytes uint64, hasRows bool, stats QueryStats, err error) {
	if o == nil {
		return
	}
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
		o.finish = nil
	})
}

func NewSlogPlugin(logger *slog.Logger) QueryPlugin { return &slogPlugin{logger} }
func (p *slogPlugin) Start(ctx context.Context, start QueryStartEvent) QueryScope {
	return QueryScope{Finish: func(end QueryFinishEvent) {
		level, msg := slog.LevelDebug, "clickhouse operation completed"
		if end.Error.ErrorType != "" {
			level, msg = slog.LevelError, "clickhouse operation failed"
		}
		if p.logger == nil || !p.logger.Enabled(ctx, level) {
			return
		}
		attrs := []slog.Attr{
			slog.String("op", start.Operation), slog.String("transport", start.Transport), slog.String("query_id", start.QueryID),
			slog.Float64("duration_ms", float64(end.Duration)/float64(time.Millisecond)), slog.Uint64("rows", end.Rows), slog.Uint64("bytes", end.Bytes),
		}
		if end.Error.ErrorType != "" {
			attrs = append(attrs, slog.String("execution_state", end.Error.ExecutionState), slog.String("error_kind", end.Error.Kind), slog.Int("ch_code", end.Error.ClickHouseCode))
		}
		tc := end.Trace
		if !tc.Valid() {
			tc, _ = TraceFromContext(ctx)
		}
		if tc.Valid() {
			attrs = append(attrs, slog.String("trace_id", tc.TraceIDHex()), slog.String("span_id", tc.SpanIDHex()))
		}
		p.logger.LogAttrs(ctx, level, msg, attrs...)
	}}
}

const credValPat = `(?:"(?:\\.|[^"\\])*(?:"|\\?$)|'(?:\\.|[^'\\])*(?:'|\\?$)|[^\s"'&,;<>]+)`

var (
	urlUserinfoRe = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^\s/?#"'<>]+@`)
	authValueRe   = regexp.MustCompile(`(?i)(\bauthorization["']?\s*[:=]\s*["']?(?:bearer|basic)|\bbearer)\s+` + credValPat)
	secretValueRe = regexp.MustCompile(`(?i)(\b(?:password|passwd|pwd|secret|token|api_key|access_key|x-clickhouse-key)["']?\s*[:=]\s*)` + credValPat)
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
