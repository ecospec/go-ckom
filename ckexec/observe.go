package ckexec

import (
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

// QueryPlugin observes the start and finish of a Layer 4 ClickHouse operation.
// Plugins start in registration order and finish in reverse order exactly once.
type QueryPlugin interface {
	Start(ctx context.Context, event QueryStartEvent) QueryScope
}

// QueryStartEvent carries safe, low-cardinality metadata when an operation begins.
// UnsafeStatement is populated ONLY when explicitly enabled by an opt-in plugin.
type QueryStartEvent struct {
	Operation       string
	Transport       string
	Mode            string
	QueryID         string
	SessionID       string
	ExecutionID     string
	Database        string
	Table           string
	ServerAddress   string
	ServerPort      int
	Format          string
	Fingerprint     string
	FingerprintHash string
	RequestTimeout  time.Duration
	StartTime       time.Time
	UnsafeStatement string
}

// QueryScope carries an optionally enriched context and a completion callback
// returned by QueryPlugin.Start.
type QueryScope struct {
	Context context.Context
	Finish  func(QueryFinishEvent)
}

// QueryFinishEvent carries safe, low-cardinality completion telemetry.
// UnsafeErr is populated ONLY when explicitly enabled by an opt-in plugin.
type QueryFinishEvent struct {
	Duration       time.Duration
	Rows           uint64
	Bytes          uint64
	HasRows        bool
	Stats          QueryStats
	Trace          TraceContext
	ErrorKind      ErrorKind
	ExecutionState ExecutionState
	Error          SafeErrorClassification
	UnsafeErr      error
}

// CompactStatement collapses whitespace runs and trims a SQL statement.
func CompactStatement(sql string) string { return sqllex.CompactStatement(sql) }

// StructuralFingerprint returns a redacted structural SQL fingerprint.
func StructuralFingerprint(sql string) string { return sqllex.StructuralFingerprint(sql) }

// StatementFingerprintHash returns the FNV-1a hash of the structural SQL fingerprint.
func StatementFingerprintHash(sql string) string { return sqllex.StructuralFingerprintHash(sql) }

// Observation tracks active plugin finish hooks and guarantees reverse-order
// once-only execution with full panic isolation.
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

// UnsafeDiagnosticPlugin may optionally be implemented by a QueryPlugin to opt in
// to receiving raw SQL statements or unredacted errors for bounded redaction.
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
	v := func() (value any) {
		defer func() { _ = recover() }()
		return c.values.Value(key)
	}()
	if v != nil {
		return v
	}
	return c.Context.Value(key)
}

func startPluginSafe(ctx context.Context, p QueryPlugin, event QueryStartEvent) (scope QueryScope) {
	defer func() { _ = recover() }()
	return p.Start(ctx, event)
}

// Observe starts all plugins in registration order. When len(plugins) == 0, it
// returns (ctx, nil) immediately without calling build (zero-allocation fast path).
func Observe(ctx context.Context, plugins []QueryPlugin, rawSQL string, build func() QueryStartEvent) (context.Context, *Observation) {
	if len(plugins) == 0 {
		return ctx, nil
	}
	now := time.Now()
	event := build()
	if event.StartTime.IsZero() {
		event.StartTime = now
	}
	if event.ExecutionID == "" {
		event.ExecutionID = uuid.NewV4().String()
	}
	if rawSQL != "" {
		if event.Fingerprint == "" {
			event.Fingerprint = sqllex.StructuralFingerprint(rawSQL)
		}
		if event.FingerprintHash == "" {
			event.FingerprintHash = sqllex.StructuralFingerprintHash(rawSQL)
		}
	}
	obs := &Observation{
		start:  event.StartTime,
		finish: make([]pluginFinish, 0, len(plugins)),
	}
	for _, p := range plugins {
		if p == nil {
			continue
		}
		start := event
		var wantDiag bool
		if opt, ok := p.(UnsafeDiagnosticPlugin); ok {
			if opt.IncludeUnsafeStatement() && rawSQL != "" {
				start.UnsafeStatement = rawSQL
			}
			wantDiag = opt.IncludeUnsafeDiagnostics()
		}
		scope := startPluginSafe(ctx, p, start)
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

// Finish closes all active plugin scopes in reverse registration order exactly once.
func (o *Observation) Finish(rows, bytes uint64, hasRows bool, stats QueryStats, err error) {
	if o == nil {
		return
	}
	o.once.Do(func() {
		safe := ClassifyError(err)
		base := QueryFinishEvent{
			Duration:       time.Since(o.start),
			Rows:           rows,
			Bytes:          bytes,
			HasRows:        hasRows,
			Stats:          stats,
			Trace:          o.trace,
			ErrorKind:      ErrorKind(safe.Kind),
			ExecutionState: ExecutionState(safe.ExecutionState),
			Error:          safe,
		}
		for i := len(o.finish) - 1; i >= 0; i-- {
			hook := o.finish[i]
			ev := base
			if hook.diagnostics {
				ev.UnsafeErr = err
			}
			func() {
				defer func() { _ = recover() }()
				hook.run(ev)
			}()
		}
		clear(o.finish)
		o.finish = nil
	})
}

// SlogOption configures NewSlogPlugin.
type SlogOption func(*slogPlugin)

type slogPlugin struct {
	logger             *slog.Logger
	level              *slog.Level
	includeStatement   bool
	includeDiagnostics bool
	maxDiagBytes       int
}

// WithSlogLevel sets a minimum slog level for records emitted by the plugin.
func WithSlogLevel(level slog.Level) SlogOption {
	return func(p *slogPlugin) { p.level = new(level) }
}

// WithSlogUnsafeStatement opts in to logging bounded, redacted SQL statements.
func WithSlogUnsafeStatement(enable bool) SlogOption {
	return func(p *slogPlugin) { p.includeStatement = enable }
}

// WithSlogUnsafeErrorDiagnostics opts in to logging bounded, redacted raw error strings.
func WithSlogUnsafeErrorDiagnostics(enable bool) SlogOption {
	return func(p *slogPlugin) { p.includeDiagnostics = enable }
}

// WithSlogMaxDiagnosticBytes caps redacted diagnostic strings (default 1024, max 4096).
func WithSlogMaxDiagnosticBytes(n int) SlogOption {
	return func(p *slogPlugin) { p.maxDiagBytes = n }
}

// NewSlogPlugin creates a QueryPlugin backed by the standard library log/slog.
// By default it emits only safe low-cardinality attributes (op, transport, query_id,
// duration_ms, rows, bytes, execution_state, error_kind, ch_code, plus trace_id and
// span_id when trace context is present) and never logs raw SQL, parameters, or credentials.
func NewSlogPlugin(logger *slog.Logger, opts ...SlogOption) QueryPlugin {
	p := &slogPlugin{logger: logger, maxDiagBytes: 1024}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	if p.maxDiagBytes <= 0 {
		p.maxDiagBytes = 1024
	}
	p.maxDiagBytes = min(p.maxDiagBytes, 4096)
	return p
}

func (p *slogPlugin) IncludeUnsafeStatement() bool   { return p.includeStatement }
func (p *slogPlugin) IncludeUnsafeDiagnostics() bool { return p.includeDiagnostics }

func (p *slogPlugin) enabled(ctx context.Context, level slog.Level) bool {
	if p.logger == nil {
		return false
	}
	if p.level != nil && level < *p.level {
		return false
	}
	return p.logger.Enabled(ctx, level)
}

func (p *slogPlugin) Start(ctx context.Context, start QueryStartEvent) QueryScope {
	op := start.Operation
	transport := start.Transport
	queryID := start.QueryID

	if p.enabled(ctx, slog.LevelDebug) {
		attrs := make([]slog.Attr, 0, 8)
		attrs = append(attrs,
			slog.String("op", op),
			slog.String("transport", transport),
			slog.String("query_id", queryID),
		)
		if tc, ok := TraceFromContext(ctx); ok {
			attrs = append(attrs,
				slog.String("trace_id", tc.TraceIDHex()),
				slog.String("span_id", tc.SpanIDHex()),
			)
		}
		if p.includeStatement && start.UnsafeStatement != "" {
			attrs = append(attrs, slog.String("statement", RedactDiagnostic(CompactStatement(start.UnsafeStatement), p.maxDiagBytes)))
		}
		p.logger.LogAttrs(ctx, slog.LevelDebug, "clickhouse operation started", attrs...)
	}

	return QueryScope{
		Finish: func(end QueryFinishEvent) {
			level, msg := slog.LevelDebug, "clickhouse operation completed"
			if end.Error.ErrorType != "" {
				level, msg = slog.LevelError, "clickhouse operation failed"
			}
			if !p.enabled(ctx, level) {
				return
			}
			attrs := make([]slog.Attr, 0, 12)
			attrs = append(attrs,
				slog.String("op", op),
				slog.String("transport", transport),
				slog.String("query_id", queryID),
				slog.Float64("duration_ms", float64(end.Duration)/float64(time.Millisecond)),
				slog.Uint64("rows", end.Rows),
				slog.Uint64("bytes", end.Bytes),
			)
			tc := end.Trace
			hasTrace := tc.Valid()
			if !hasTrace {
				tc, hasTrace = TraceFromContext(ctx)
			}
			if hasTrace {
				attrs = append(attrs,
					slog.String("trace_id", tc.TraceIDHex()),
					slog.String("span_id", tc.SpanIDHex()),
				)
			}
			if end.Error.ErrorType != "" {
				attrs = append(attrs,
					slog.String("execution_state", end.Error.ExecutionState),
					slog.String("error_kind", end.Error.Kind),
					slog.Int("ch_code", end.Error.ClickHouseCode),
				)
			}
			if p.includeDiagnostics && end.UnsafeErr != nil {
				attrs = append(attrs, slog.String("diagnostic", RedactDiagnostic(end.UnsafeErr.Error(), p.maxDiagBytes)))
			}
			p.logger.LogAttrs(ctx, level, msg, attrs...)
		},
	}
}

const credentialValuePattern = `(?:"(?:\\.|[^"\\])*(?:"|\\?$)|'(?:\\.|[^'\\])*(?:'|\\?$)|[^\s"'&,;<>]+)`

var (
	urlUserinfoRe = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^\s/?#"'<>]+@`)
	authValueRe   = regexp.MustCompile(`(?i)(\bauthorization["']?\s*[:=]\s*["']?(?:bearer|basic)|\bbearer)\s+` + credentialValuePattern)
	secretValueRe = regexp.MustCompile(`(?i)(\b(?:password|passwd|pwd|secret|token|api_key|access_key|x-clickhouse-key)["']?\s*[:=]\s*)` + credentialValuePattern)
)

// RedactDiagnostic strips control characters, scrubs credentials/URL userinfo, and
// truncates message to at most limit UTF-8 bytes.
func RedactDiagnostic(message string, limit int) string {
	if limit <= 0 {
		limit = 1024
	}
	message = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case !unicode.IsControl(r) && !unicode.Is(unicode.Cf, r):
			return r
		default:
			return -1
		}
	}, message)
	message = urlUserinfoRe.ReplaceAllString(message, "${1}***@")
	message = authValueRe.ReplaceAllString(message, "${1} ***")
	message = secretValueRe.ReplaceAllString(message, "${1}***")
	if len(message) <= limit {
		return message
	}
	const suffix = "..."
	n := limit - len(suffix)
	if n < 0 {
		return suffix[:limit]
	}
	for n > 0 && !utf8.RuneStart(message[n]) {
		n--
	}
	return message[:n] + suffix
}
