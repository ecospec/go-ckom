// Package drvutil shares zero-external-dep helpers between official ClickHouse
// Layer 4 adapters (ckexec/clickhousev2 and ckexec/chgo).
package drvutil

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/errcodes"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/query"
)

const (
	SinkOpen uint8 = iota
	SinkCommitted
	SinkAborted
	SinkClosed
)

var (
	decimalPrecs     = map[string]uint8{"Decimal32": 9, "Decimal64": 18, "Decimal128": 38, "Decimal256": 76}
	fieldDumpEscaper = strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\n", `\n`, "\r", `\r`, "\t", `\t`, "\x00", `\0`)
)

type (
	CommonCfg struct {
		Database, ServerAddr string
		ServerPort           int
		CloseUnderlying      bool
		Settings             []query.SettingKV
		Timeout              time.Duration
		Plugins              []ckexec.QueryPlugin
	}
	OpBase struct {
		ExecCfg ckexec.ExecConfig
		ObsCtx  context.Context
		Cancel  context.CancelFunc
		Obs     *ckexec.Observation
		Tracker *StatsTracker
	}
	ParamKV  struct{ Key, Value string }
	SinkCore struct {
		Drv, QueryID        string
		Cols                []query.InsertColSpec
		Staged              []any
		Obs                 *ckexec.Observation
		Tracker             *StatsTracker
		Cancel              context.CancelFunc
		SentRows, SentBytes uint64
		State               uint8
	}
	StatsTracker struct {
		mu           sync.Mutex
		stats        ckexec.QueryStats
		UserProgress func(ckexec.Progress)
		UserProfile  func(ckexec.ProfileInfo)
	}
	SessionExec interface {
		ckexec.Executor
		OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error)
	}
	SessionHandle struct {
		Exec      SessionExec
		ID        string
		CloseFn   func() error
		MapErr    func(op string, err error) error
		semOnce   sync.Once
		sem       chan struct{}
		closeOnce sync.Once
		closeErr  error
	}
	queuedStream struct {
		ckexec.BlockStream
		release func()
	}
	queuedSink struct {
		ckexec.ColumnSliceSink
		release func()
	}
	ExtCol struct {
		Name, TypeSQL, BaseSQL, BaseKind string
		Nullable                         bool
	}
)

func (c *CommonCfg) InitAddr(addr string, defPort int) {
	if addr == "" {
		return
	}
	c.ServerAddr, c.ServerPort = addr, defPort
	if h, p, err := net.SplitHostPort(addr); err == nil {
		c.ServerAddr = h
		if pn, err := strconv.Atoi(p); err == nil && pn > 0 {
			c.ServerPort = pn
		}
	}
}
func (c *CommonCfg) AddPlugins(plugins []ckexec.QueryPlugin) {
	for _, p := range plugins {
		if p != nil {
			c.Plugins = append(c.Plugins, p)
		}
	}
}

func ExtractParams(drv, op string, plan query.CompiledPlan, unescapeNative bool) ([]ParamKV, error) {
	if strings.TrimSpace(plan.Statement) == "" {
		return nil, ValidationErr(op, drv+": empty statement", nil)
	}
	seen, out := make(map[string]string, len(plan.OrderedParams)), make([]ParamKV, 0, len(plan.OrderedParams))
	for _, p := range plan.OrderedParams {
		if !ValidKeyName(p.Name) {
			return nil, ValidationErr(op, fmt.Sprintf("%s: invalid param %q", drv, p.Name), nil)
		}
		var val string
		var err error
		switch {
		case strings.EqualFold(p.TypeSQL, "Identifier"):
			val = cmp.Or(p.HTTPText, strings.TrimSuffix(strings.TrimPrefix(p.NativeText, "'"), "'"))
			if val == "" || strings.ContainsAny(val, "\x00\n\r\t'`\";\\") {
				err = fmt.Errorf("invalid Identifier %q", val)
			} else if !unescapeNative {
				val = "'" + val + "'"
			}
		case p.NativeText != "":
			val, err = validateNativeText(p.NativeText, unescapeNative)
		case p.HTTPText != "":
			if strings.ContainsAny(p.HTTPText, "\x00\n\r\t") {
				err = errors.New("raw control characters in HTTPText")
			} else if unescapeNative {
				val = p.HTTPText
			} else {
				val = "'" + fieldDumpEscaper.Replace(p.HTTPText) + "'"
			}
		case p.Value == "":
			if !unescapeNative {
				val = "''"
			}
		default:
			err = errors.New("missing encoded param text")
		}
		if err != nil {
			return nil, ValidationErr(op, fmt.Sprintf("%s: param %q: %v", drv, p.Name, err), err)
		}
		if prev, dup := seen[p.Name]; dup {
			if prev != val {
				return nil, ValidationErr(op, fmt.Sprintf("%s: conflicting duplicate param %q", drv, p.Name), nil)
			}
			continue
		}
		seen[p.Name] = val
		out = append(out, ParamKV{p.Name, val})
	}
	return out, nil
}

func validateNativeText(s string, unescape bool) (string, error) {
	if len(s) < 2 || s[0] != '\'' || s[len(s)-1] != '\'' {
		return "", fmt.Errorf("malformed native param %q", s)
	}
	var b strings.Builder
	if unescape {
		b.Grow(len(s) - 2)
	}
	const keys, vals = `\'nrt0`, "\\'\n\r\t\x00"
	for i := 1; i < len(s)-1; i++ {
		switch c := s[i]; c {
		case '\'', 0, '\n', '\r', '\t':
			return "", fmt.Errorf("unescaped byte 0x%02x", c)
		case '\\':
			i++
			idx := -1
			if i < len(s)-1 {
				idx = strings.IndexByte(keys, s[i])
			}
			if idx < 0 {
				return "", errors.New("invalid escape in native param")
			}
			if unescape {
				b.WriteByte(vals[idx])
			}
		default:
			if unescape {
				b.WriteByte(c)
			}
		}
	}
	if unescape {
		return b.String(), nil
	}
	return s, nil
}

func MergeSettings(drv, op string, base, spec []query.SettingKV, mapsIn ...map[string]any) (map[string]any, error) {
	merged := map[string]any{}
	for _, kvs := range [2][]query.SettingKV{base, spec} {
		for _, kv := range kvs {
			merged[kv.Key] = kv.Value
		}
	}
	for _, m := range mapsIn {
		maps.Copy(merged, m)
	}
	for k := range merged {
		if !ValidKeyName(k) {
			return nil, ValidationErr(op, fmt.Sprintf("%s: invalid setting %q", drv, k), nil)
		}
	}
	if len(merged) == 0 {
		return nil, nil
	}
	return merged, nil
}

func PrepareOp(ctx context.Context, cfg CommonCfg, caps ckexec.DriverCap, transport, mode, op, db, table, format, stmt string, reqCaps query.DriverCapabilities, opts []ckexec.ExecOption, mapErr func(string, string, ckexec.ExecutionState, error) error) (*OpBase, error) {
	if err := ctx.Err(); err != nil {
		return nil, mapErr(mode, "", ckexec.ExecutionStateNotSent, err)
	}
	if err := ckexec.CheckCapabilities(reqCaps, caps); err != nil {
		return nil, err
	}
	execCfg := ckexec.ResolveExecOptions(opts...)
	if execCfg.QueryID != "" {
		if err := sqllex.ValidateQueryID(execCfg.QueryID); err != nil {
			return nil, ValidationErr(mode, err.Error(), err)
		}
	}
	timeout := cmp.Or(execCfg.Timeout, cfg.Timeout)
	opCtx, cancel := OpTimeoutCtx(ctx, timeout)
	obsCtx, obs := ckexec.Observe(opCtx, cfg.Plugins, stmt, func() ckexec.QueryStartEvent {
		return ckexec.QueryStartEvent{Operation: op, Transport: transport, Mode: mode, QueryID: execCfg.QueryID, Database: db, Table: table, ServerAddress: cfg.ServerAddr, ServerPort: cfg.ServerPort, Format: format, RequestTimeout: timeout}
	})
	return &OpBase{execCfg, obsCtx, cancel, obs, &StatsTracker{UserProgress: execCfg.OnProgress, UserProfile: execCfg.OnProfileInfo}}, nil
}

func (s *SinkCore) Reset() { clear(s.Staged) }
func (s *SinkCore) FinishObs(err error) {
	s.Obs.Finish(s.SentRows, s.SentBytes, false, s.Tracker.Snapshot(), err)
}
func (s *SinkCore) AppendColumnSlice(colIdx int, slice any) error {
	if s.State != SinkOpen || colIdx < 0 || colIdx >= len(s.Staged) || slice == nil || reflect.TypeOf(slice).Kind() != reflect.Slice {
		return ValidationErr("insert", fmt.Sprintf("%s: invalid sink state, column %d, or slice %T", s.Drv, colIdx, slice), nil)
	}
	s.Staged[colIdx] = slice
	return nil
}
func (s *SinkCore) ValidateRows(estimateBytes bool) (int, uint64, error) {
	rowCount, bytesEst := -1, uint64(0)
	for i, st := range s.Staged {
		if st == nil {
			continue
		}
		if estimateBytes {
			bytesEst += EstimateBytes(st)
		}
		if n := reflect.ValueOf(st).Len(); n > 0 {
			if rowCount >= 0 && n != rowCount {
				return 0, 0, ValidationErr("insert", fmt.Sprintf("%s: column %q row count %d != %d", s.Drv, s.Cols[i].Name, n, rowCount), nil)
			}
			rowCount = n
		}
	}
	return max(rowCount, 0), bytesEst, nil
}
func ValidKeyName(k string) bool {
	return k != "" && !strings.ContainsFunc(k, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '.'
	})
}
func UnwrapTypeSQL(s string) string {
	s = strings.TrimSpace(s)
	for _, p := range [...]string{"LowCardinality(", "Nullable("} {
		if inner, ok := strings.CutPrefix(s, p); ok && strings.HasSuffix(inner, ")") {
			return UnwrapTypeSQL(inner[:len(inner)-1])
		}
	}
	return s
}
func ParseDecimalMeta(typeSQL string, defPrec, defScale uint8) (uint8, uint8) {
	inner, ok := strings.CutSuffix(UnwrapTypeSQL(typeSQL), ")")
	prefix, args, hasParen := strings.Cut(inner, "(")
	if !ok || !hasParen {
		return defPrec, defScale
	}
	if p, ok := decimalPrecs[prefix]; ok {
		if s, err := strconv.ParseUint(strings.TrimSpace(args), 10, 8); err == nil {
			return p, uint8(s)
		}
	} else if pStr, sStr, ok := strings.Cut(args, ","); prefix == "Decimal" && ok {
		if p, e1 := strconv.ParseUint(strings.TrimSpace(pStr), 10, 8); e1 == nil {
			if sc, e2 := strconv.ParseUint(strings.TrimSpace(sStr), 10, 8); e2 == nil {
				return uint8(p), uint8(sc)
			}
		}
	}
	return defPrec, defScale
}
func ValidationErr(op, msg string, cause error) *ckexec.Error {
	return &ckexec.Error{Kind: ckexec.ErrorKindClientValidation, ExecutionState: ckexec.ExecutionStateNotSent, Operation: op, Message: msg, Cause: cause}
}
func SanitizeException(op, queryID string, code int, name, serverMsg, stack string, cause error) *ckexec.Error {
	if name == "" {
		name, _ = errcodes.LookupClickHouseError(code)
	}
	kind, state := ckexec.ErrorKindRequestFailed, ckexec.ExecutionStateRejected
	if code == 159 || strings.EqualFold(name, "TIMEOUT_EXCEEDED") {
		kind, state = ckexec.ErrorKindTimeout, ckexec.ExecutionStateUnknown
	}
	msg := fmt.Sprintf("ClickHouse exception %d", code)
	if name != "" {
		msg = fmt.Sprintf("ClickHouse exception %d (%s)", code, name)
	}
	return &ckexec.Error{
		Kind: kind, ExecutionState: state, Operation: op, QueryID: queryID, ClickHouseCode: code, ClickHouseName: name,
		Message: msg, Exception: &ckexec.ServerException{Code: code, Name: name, Message: serverMsg, Stack: stack}, Cause: cause,
	}
}
func MapCommonErr(op, queryID string, defaultState ckexec.ExecutionState, err error) error {
	if err == nil || ckexec.IsClickHouseError(err) || ckexec.IsDecodeError(err) {
		return err
	}
	kind := ckexec.ErrorKindRequestFailed
	if errors.Is(err, context.DeadlineExceeded) {
		kind = ckexec.ErrorKindTimeout
	} else if errors.Is(err, context.Canceled) {
		kind = ckexec.ErrorKindAborted
	}
	return &ckexec.Error{Kind: kind, ExecutionState: defaultState, Operation: op, QueryID: queryID, Message: err.Error(), Cause: err}
}
func OpTimeoutCtx(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	return context.WithCancel(ctx)
}
func ToTypedColumn(info ckexec.ColumnInfo, vals []any) *ckexec.MemColumn {
	if len(vals) > 0 && vals[0] != nil {
		t := reflect.TypeOf(vals[0])
		sv := reflect.MakeSlice(reflect.SliceOf(t), len(vals), len(vals))
		for i, v := range vals {
			if v == nil || reflect.TypeOf(v) != t {
				return &ckexec.MemColumn{ColInfo: info, Slice: vals}
			}
			sv.Index(i).Set(reflect.ValueOf(v))
		}
		return &ckexec.MemColumn{ColInfo: info, Slice: sv.Interface()}
	}
	return &ckexec.MemColumn{ColInfo: info, Slice: vals}
}
func EstimateBytes(v any) uint64 {
	switch x := v.(type) {
	case nil:
		return 0
	case string:
		return uint64(len(x))
	case []byte:
		return uint64(len(x))
	case []string:
		var n uint64
		for _, s := range x {
			n += uint64(len(s))
		}
		return n
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Slice {
		return uint64(rv.Len()) * uint64(max(rv.Type().Elem().Size(), 1))
	}
	return uint64(max(rv.Type().Size(), 1))
}

func (s *StatsTracker) AddRows(blocks, rows uint64) {
	s.mu.Lock()
	s.stats.BlocksRead += blocks
	s.stats.Rows += rows
	s.mu.Unlock()
}
func (s *StatsTracker) Snapshot() ckexec.QueryStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}
func (s *StatsTracker) RecordProgress(p ckexec.Progress) {
	s.mu.Lock()
	s.stats.ReadRows += p.Rows
	s.stats.ReadBytes += p.Bytes
	s.stats.Elapsed += p.Elapsed
	s.mu.Unlock()
	if s.UserProgress != nil {
		s.UserProgress(p)
	}
}
func (s *StatsTracker) RecordProfile(p ckexec.ProfileInfo) {
	s.mu.Lock()
	s.stats.BlocksRead += p.Blocks
	s.stats.Rows = max(s.stats.Rows, p.Rows)
	if p.CalculatedRowsBeforeLimit {
		s.stats.HasRowsBeforeLimit, s.stats.RowsBeforeLimitAtLeast = true, p.RowsBeforeLimit
	}
	s.mu.Unlock()
	if s.UserProfile != nil {
		s.UserProfile(p)
	}
}

func (h *SessionHandle) SessionID() string { return h.ID }
func (h *SessionHandle) Capabilities() ckexec.DriverCap {
	return h.Exec.Capabilities() | ckexec.CapSessions | ckexec.CapTransactions
}
func (h *SessionHandle) CompileTarget() query.CompileTarget { return h.Exec.CompileTarget() }
func (h *SessionHandle) Retire() error                      { return h.Close() }
func (h *SessionHandle) Close() error {
	h.closeOnce.Do(func() {
		if h.CloseFn != nil {
			h.closeErr = h.CloseFn()
		}
	})
	return h.closeErr
}
func (h *SessionHandle) acquire(ctx context.Context, op string) (func(), error) {
	if ctx == nil {
		return nil, ValidationErr(op, "missing context", nil)
	}
	mapErr := func(e error) error {
		if h.MapErr != nil {
			return h.MapErr(op, e)
		}
		return e
	}
	if err := ctx.Err(); err != nil {
		return nil, mapErr(err)
	}
	h.semOnce.Do(func() { h.sem = make(chan struct{}, 1) })
	select {
	case h.sem <- struct{}{}:
		return sync.OnceFunc(func() { <-h.sem }), nil
	case <-ctx.Done():
		return nil, mapErr(ctx.Err())
	}
}
func (h *SessionHandle) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	rel, err := h.acquire(ctx, "query")
	if err != nil {
		return nil, err
	}
	s, err := h.Exec.QueryBlocks(ctx, plan, opts...)
	if err != nil {
		rel()
		return nil, err
	}
	return &queuedStream{s, rel}, nil
}
func (h *SessionHandle) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	rel, err := h.acquire(ctx, "exec")
	if err != nil {
		return ckexec.ExecSummary{}, err
	}
	defer rel()
	return h.Exec.ExecPlan(ctx, plan, opts...)
}
func (h *SessionHandle) OpenInsert(ctx context.Context, spec query.InsertSpec, opts ...ckexec.ExecOption) (ckexec.ColumnSliceSink, error) {
	rel, err := h.acquire(ctx, "insert")
	if err != nil {
		return nil, err
	}
	s, err := h.Exec.OpenInsert(ctx, spec, opts...)
	if err != nil {
		rel()
		return nil, err
	}
	return &queuedSink{s, rel}, nil
}
func (s *queuedStream) Close() error { defer s.release(); return s.BlockStream.Close() }
func (s *queuedSink) Abort(c context.Context) error {
	defer s.release()
	return s.ColumnSliceSink.Abort(c)
}
func (s *queuedSink) Close() error { defer s.release(); return s.ColumnSliceSink.Close() }
func (s *queuedSink) Commit(c context.Context) error {
	err := s.ColumnSliceSink.Commit(c)
	if err == nil {
		s.release()
	}
	return err
}

func ParseExternalTable(ext query.ExternalTableSpec, onSchema func([]ExtCol) error, onRow func([]any) error) error {
	fmtName := cmp.Or(ext.Format, "TabSeparated")
	if sqllex.ValidateIdentifier(ext.Name) != nil || len(ext.Columns) == 0 || (!strings.EqualFold(fmtName, "TabSeparated") && !strings.EqualFold(fmtName, "TSV")) {
		return fmt.Errorf("invalid external table %q (%q)", ext.Name, ext.Format)
	}
	cols, seen := make([]ExtCol, len(ext.Columns)), make(map[string]bool, len(ext.Columns))
	for i, c := range ext.Columns {
		ts := c.TypeSQL
		if ts == "" && c.Type.Valid() {
			ts = c.Type.Format()
		}
		if sqllex.ValidateIdentifier(c.Name) != nil || seen[c.Name] || strings.TrimSpace(ts) == "" {
			return fmt.Errorf("external table %q: invalid col %q", ext.Name, c.Name)
		}
		seen[c.Name] = true
		base := UnwrapTypeSQL(ts)
		kind, _, _ := strings.Cut(base, "(")
		cols[i] = ExtCol{c.Name, ts, base, strings.TrimSpace(kind), strings.Contains(ts, "Nullable(")}
	}
	if err := onSchema(cols); err != nil || len(ext.Data) == 0 {
		return err
	}
	row, sc := make([]any, len(cols)), bufio.NewScanner(bytes.NewReader(ext.Data))
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for sc.Scan() {
		line := bytes.TrimSuffix(sc.Bytes(), []byte{'\r'})
		if len(line) == 0 {
			continue
		}
		parts := bytes.Split(line, []byte{'\t'})
		if len(parts) != len(cols) {
			return fmt.Errorf("external table %q: row has %d fields, want %d", ext.Name, len(parts), len(cols))
		}
		for i, c := range cols {
			if raw := string(parts[i]); c.Nullable && raw == `\N` {
				row[i] = nil
			} else if v, err := parseExtText(raw, c.BaseSQL, c.BaseKind); err != nil {
				return fmt.Errorf("external table %q: %w", ext.Name, err)
			} else {
				row[i] = v
			}
		}
		if err := onRow(row); err != nil {
			return err
		}
	}
	return sc.Err()
}

func parseI[T ~int8 | ~int16 | ~int32 | ~int64](s string, b int) (any, error) {
	v, e := strconv.ParseInt(s, 10, b)
	return T(v), e
}
func parseU[T ~uint8 | ~uint16 | ~uint32 | ~uint64](s string, b int) (any, error) {
	v, e := strconv.ParseUint(s, 10, b)
	return T(v), e
}
func parseExtText(s, baseSQL, baseKind string) (any, error) {
	switch baseKind {
	case "Bool":
		return strconv.ParseBool(s)
	case "Int8":
		return parseI[int8](s, 8)
	case "Int16":
		return parseI[int16](s, 16)
	case "Int32":
		return parseI[int32](s, 32)
	case "Int64":
		return parseI[int64](s, 64)
	case "UInt8":
		return parseU[uint8](s, 8)
	case "UInt16":
		return parseU[uint16](s, 16)
	case "UInt32":
		return parseU[uint32](s, 32)
	case "UInt64":
		return parseU[uint64](s, 64)
	case "Float32":
		v, e := strconv.ParseFloat(s, 32)
		return float32(v), e
	case "Float64":
		return strconv.ParseFloat(s, 64)
	case "UUID":
		return cktype.ParseUUID(s)
	case "Date":
		return cktype.ParseDate(s)
	case "Date32":
		return cktype.ParseDate32(s)
	case "IPv4", "IPv6":
		return netip.ParseAddr(s)
	case "String", "Enum8", "Enum16", "FixedString":
		s = unescapeTSV(s)
		if baseKind == "FixedString" {
			return []byte(s), nil
		}
		return s, nil
	case "Decimal", "Decimal32", "Decimal64", "Decimal128", "Decimal256":
		return cktype.ParseDecimal(s)
	case "DateTime", "DateTime64":
		prec := uint8(0)
		if _, args, ok := strings.Cut(baseSQL, "("); baseKind == "DateTime64" && ok {
			pStr, _, _ := strings.Cut(strings.TrimSuffix(args, ")"), ",")
			if p, err := strconv.ParseUint(strings.TrimSpace(pStr), 10, 8); err == nil {
				prec = uint8(p)
			}
		}
		dt, err := cktype.ParseDateTime64(s, prec, cktype.WithWideRange())
		if baseKind == "DateTime" {
			return dt.Time(), err
		}
		return dt, err
	}
	return nil, fmt.Errorf("unsupported external table type %q", baseSQL)
}

func unescapeTSV(s string) string {
	if strings.IndexByte(s, '\\') < 0 {
		return s
	}
	const keys, vals = "ntr0bfvae\\'", "\n\t\r\x00\b\f\v\a\x1b\\'"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			if idx := strings.IndexByte(keys, s[i+1]); idx >= 0 {
				b.WriteByte(vals[idx])
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
