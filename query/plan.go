// Package query provides the immutable, stateless ClickHouse SELECT and INSERT
// query builder and driver-agnostic CompiledPlan compiler.
package query

import (
	"cmp"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

type (
	ParamDialect       = ast.ParamDialect
	SettingsMode       uint8
	DriverCapabilities uint32
	CompileTarget      struct {
		ParamDialect ParamDialect
		ParamPrefix  string
		SettingsMode SettingsMode
	}
	CompileOption func(*CompileTarget)
	BoundParam    struct {
		Name, TypeSQL, HTTPText, NativeText string
		Ordinal                             int
		Type                                chtype.TypeDesc
		Value                               any
	}
	ProjectionMeta struct {
		Name, Alias, TypeSQL string
		Type                 chtype.TypeDesc
		Nullable             bool
		SourceID             uint64
	}
	SettingKV struct {
		Key   string
		Value any
	}
	ExternalTableColumn struct {
		Name, TypeSQL string
		Type          chtype.TypeDesc
		err           error
	}
	ExternalColDef interface {
		externalColMeta() ExternalTableColumn
	}
	ExternalColRef[T any] struct {
		col ExternalTableColumn
	}
	ExternalTableSpec struct {
		Name, Format string
		Columns      []ExternalTableColumn
		Data         []byte
		sourceID     uint64
		colSrc       *ast.ColSource
		err          error
	}
	Executable interface {
		ToSQL(opts ...CompileOption) (CompiledPlan, error)
	}
	CompiledPlan struct {
		Statement      string
		OrderedParams  []BoundParam
		Projections    []ProjectionMeta
		ForcedSettings map[string]any
		UserSettings   []SettingKV
		RequiredCaps   DriverCapabilities
		WithTotals     bool
		ExternalTables []ExternalTableSpec
		target         CompileTarget
		rerender       func(CompileTarget, []SettingKV) (CompiledPlan, error)
	}
	InsertColSpec struct {
		Index         int
		Name, TypeSQL string
		Type          chtype.TypeDesc
	}
	InsertSpec struct {
		Database, Table, Statement string
		Columns                    []InsertColSpec
		Settings                   []SettingKV
		RequiredCaps               DriverCapabilities
	}
)

const (
	ParamClickHouseNative   = ast.ParamClickHouseNative
	ParamClickHouseHTTP     = ast.ParamClickHouseHTTP
	ParamClickHouseNamedStd = ast.ParamClickHouseNamedStd
	ParamPositionalQMark    = ast.ParamPositionalQMark
	ParamInlineLiteral      = ast.ParamInlineLiteral

	SettingsWireOutOfBand SettingsMode = iota
	SettingsInlineForced
	SettingsInlineAll

	CapTotals DriverCapabilities = 1 << iota
	CapJSON
	CapVariant
	CapDynamic
	CapQBit
	CapStreaming
	CapBatch
	CapExternalTables
	CapNativeParams
)

func DefaultTarget() CompileTarget {
	return CompileTarget{ParamClickHouseNative, "ckp_", SettingsWireOutOfBand}
}
func HTTPTarget() CompileTarget {
	return CompileTarget{ParamClickHouseHTTP, "ckp_", SettingsWireOutOfBand}
}
func StdSQLTarget(positional ...bool) CompileTarget {
	d := ParamClickHouseNamedStd
	if len(positional) > 0 && positional[0] {
		d = ParamPositionalQMark
	}
	return CompileTarget{d, "ckp_", SettingsInlineAll}
}
func WithTarget(t CompileTarget) CompileOption { return func(dst *CompileTarget) { *dst = t } }
func WithParamDialect(d ParamDialect) CompileOption {
	return func(dst *CompileTarget) { dst.ParamDialect = d }
}
func WithSettingsMode(m SettingsMode) CompileOption {
	return func(dst *CompileTarget) { dst.SettingsMode = m }
}
func ResolveTarget(opts []CompileOption) CompileTarget {
	t := DefaultTarget()
	for _, opt := range opts {
		if opt != nil {
			opt(&t)
		}
	}
	t.ParamDialect, t.ParamPrefix = cmp.Or(t.ParamDialect, ParamClickHouseNative), cmp.Or(t.ParamPrefix, "ckp_")
	return t
}
func ConvertParams(in []ast.BoundParam) []BoundParam {
	if len(in) == 0 {
		return nil
	}
	out := make([]BoundParam, len(in))
	for i, p := range in {
		out[i] = BoundParam{p.Name, p.Type.Format(), p.HTTPText, p.NativeText, p.Ordinal, p.Type, p.Value}
	}
	return out
}
func Setting(key string, value any) SettingKV                      { return SettingKV{key, value} }
func (c ExternalTableColumn) externalColMeta() ExternalTableColumn { return c }
func (c ExternalColRef[T]) externalColMeta() ExternalTableColumn   { return c.col }

// NewExternalTable constructs an immutable external table specification for
// ClickHouse external data joins and IN subqueries.
func NewExternalTable(name, format string, data []byte, cols ...ExternalColDef) ExternalTableSpec {
	id := nextCTESourceID.Add(1) + 3_000_000
	colSlice := make([]ExternalTableColumn, len(cols))
	for i, c := range cols {
		if c == nil {
			return ExternalTableSpec{Name: name, Format: format, err: fmt.Errorf("query.NewExternalTable(%q): nil column %d", name, i)}
		}
		colSlice[i] = c.externalColMeta()
	}
	return ExternalTableSpec{
		Name:     name,
		Format:   format,
		Columns:  colSlice,
		Data:     slices.Clone(data),
		sourceID: id,
		colSrc:   &ast.ColSource{ID: id, Name: name},
	}
}
func parseTypeDesc(ctx string, typ cktype.AnyType) (chtype.TypeDesc, error) {
	if typ == nil || !typ.Valid() {
		return chtype.TypeDesc{}, fmt.Errorf("%s: empty ClickHouse type", ctx)
	}
	td, err := chtype.Parse(typ.SQL())
	if err != nil {
		return chtype.TypeDesc{}, fmt.Errorf("%s: %w", ctx, err)
	}
	return td, nil
}

// ExternalCol declares a strongly typed external table column definition
// usable with NewExternalTable and ExternalTableSpec.Col.
func ExternalCol[T any](name string, typ cktype.Type[T]) ExternalColRef[T] {
	td, err := parseTypeDesc("query.ExternalCol("+name+")", typ)
	return ExternalColRef[T]{ExternalTableColumn{name, td.Format(), td, err}}
}
func validateExternalTable(ext ExternalTableSpec) error {
	if err := cmp.Or(ext.err, sqllex.ValidateIdentifierRole(ext.Name, "external table")); err != nil {
		return err
	}
	if ext.Format != "" {
		if err := sqllex.ValidateIdentifierRole(ext.Format, "format"); err != nil {
			return err
		}
	}
	if len(ext.Columns) == 0 {
		return fmt.Errorf("query.ExternalTable(%q): at least one column required", ext.Name)
	}
	seen := make(map[string]bool, len(ext.Columns))
	for _, c := range ext.Columns {
		if err := c.err; err != nil {
			return err
		}
		if seen[c.Name] || sqllex.ValidateIdentifierRole(c.Name, "column") != nil {
			return fmt.Errorf("query.ExternalTable(%q): invalid/duplicate column %q", ext.Name, c.Name)
		}
		seen[c.Name] = true
		if !c.Type.Valid() {
			if _, err := chtype.Parse(c.TypeSQL); err != nil {
				return err
			}
		}
	}
	return nil
}

// WithCompiler attaches target metadata and an AST rerender closure to p so the
// plan can be re-compiled losslessly for other CompileTargets or inline settings.
func (p CompiledPlan) WithCompiler(target CompileTarget, rerender func(CompileTarget, []SettingKV) (CompiledPlan, error)) CompiledPlan {
	p.target, p.rerender = target, rerender
	return p
}

// ToSQL adapts a CompiledPlan to the requested CompileTarget (defaulting to p's
// existing target when opts is empty, or DefaultTarget for literal plans).
func (p CompiledPlan) ToSQL(opts ...CompileOption) (CompiledPlan, error) {
	if len(opts) == 0 && p.rerender != nil {
		return p, nil
	}
	target := p.target
	if target.ParamDialect == 0 {
		target = DefaultTarget()
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&target)
		}
	}
	target.ParamDialect, target.ParamPrefix = cmp.Or(target.ParamDialect, ParamClickHouseNative), cmp.Or(target.ParamPrefix, "ckp_")
	return p.compileTo(target, nil)
}

// CompileForTarget compiles q for target, merging any runtime extraSettings into
// UserSettings (and rendering them inline into SQL when target.SettingsMode == SettingsInlineAll).
func CompileForTarget(q Executable, target CompileTarget, extraSettings ...SettingKV) (CompiledPlan, error) {
	if q == nil {
		return CompiledPlan{}, fmt.Errorf("query: nil Executable")
	}
	target.ParamDialect, target.ParamPrefix = cmp.Or(target.ParamDialect, ParamClickHouseNative), cmp.Or(target.ParamPrefix, "ckp_")
	if err := ValidateSettings(extraSettings); err != nil {
		return CompiledPlan{}, err
	}
	if p, ok := q.(CompiledPlan); ok {
		return p.compileTo(target, extraSettings)
	}
	plan, err := q.ToSQL(WithTarget(target))
	if err != nil || len(extraSettings) == 0 {
		return plan, err
	}
	return plan.compileTo(target, extraSettings)
}

func mergeSettingKVs(base, extra []SettingKV) []SettingKV {
	if len(extra) == 0 {
		return slices.Clone(base)
	}
	out := make([]SettingKV, 0, len(base)+len(extra))
	idxByKey := make(map[string]int, len(base)+len(extra))
	for _, kv := range base {
		idxByKey[kv.Key] = len(out)
		out = append(out, kv)
	}
	for _, kv := range extra {
		if idx, ok := idxByKey[kv.Key]; ok {
			out[idx].Value = kv.Value
		} else {
			idxByKey[kv.Key] = len(out)
			out = append(out, kv)
		}
	}
	return out
}

func formatSettingsPairs(mode SettingsMode, forced map[string]any, user []SettingKV) []string {
	if mode == SettingsWireOutOfBand || (len(forced) == 0 && (mode == SettingsInlineForced || len(user) == 0)) {
		return nil
	}
	merged := make(map[string]any, len(forced)+len(user))
	if mode == SettingsInlineAll {
		for _, kv := range user {
			merged[kv.Key] = kv.Value
		}
	}
	maps.Copy(merged, forced)
	if len(merged) == 0 {
		return nil
	}
	pairs := make([]string, 0, len(merged))
	for _, k := range slices.Sorted(maps.Keys(merged)) {
		pairs = append(pairs, k+" = "+formatSettingValue(merged[k]))
	}
	return pairs
}

func (p CompiledPlan) compileTo(target CompileTarget, extra []SettingKV) (CompiledPlan, error) {
	if p.target == target && len(extra) == 0 && p.rerender != nil {
		return p, nil
	}
	if p.rerender != nil {
		return p.rerender(target, extra)
	}
	clean, err := sqllex.ValidateSingleStatement(p.Statement)
	if err != nil {
		return CompiledPlan{}, err
	}
	out := p
	out.Statement = clean
	out.UserSettings = mergeSettingKVs(p.UserSettings, extra)
	if err := ValidateSettings(out.UserSettings); err != nil {
		return CompiledPlan{}, err
	}
	if target.ParamDialect == ParamPositionalQMark && len(out.OrderedParams) > 0 {
		byName := make(map[string]BoundParam, len(out.OrderedParams))
		for _, bp := range out.OrderedParams {
			if bp.Name != "" {
				byName[bp.Name] = bp
			}
		}
		rw, names, changed, err := sqllex.RewriteNamedSlotsToQMark(out.Statement, func(n string) bool {
			_, ok := byName[n]
			return ok
		})
		if err != nil {
			return CompiledPlan{}, err
		}
		if changed {
			reordered := make([]BoundParam, len(names))
			for i, nm := range names {
				bp := byName[nm]
				bp.Ordinal = i + 1
				reordered[i] = bp
			}
			out.Statement = rw
			out.OrderedParams = reordered
			out.RequiredCaps &^= CapNativeParams
		}
	}
	if pairs := formatSettingsPairs(target.SettingsMode, out.ForcedSettings, out.UserSettings); len(pairs) > 0 {
		if out.Statement, err = sqllex.MergeSettingsClause(out.Statement, pairs); err != nil {
			return CompiledPlan{}, err
		}
	}
	out.target = target
	return out, nil
}

// SQLDriverValue lowers a compiled BoundParam to a Go value ready for standard
// database/sql parameter binding without leaking ClickHouse type descriptors to transport adapters.
func (p BoundParam) SQLDriverValue(positional bool) (any, error) {
	v := p.Value
	if av, ok := v.(interface{ AnyValue() (any, bool) }); ok {
		if inner, valid := av.AnyValue(); !valid {
			v = nil
		} else {
			v = inner
		}
	}
	if positional && v != nil && p.HTTPText != "" && p.Type.Valid() {
		if chtype.UnwrapValueType(p.Type).Kind() == chtype.DateTime64 {
			return p.HTTPText, nil
		}
	}
	return lowerSQLDriverValue(v)
}

func lowerSQLDriverValue(v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	if av, ok := v.(interface{ AnyValue() (any, bool) }); ok {
		inner, valid := av.AnyValue()
		if !valid {
			return nil, nil
		}
		return lowerSQLDriverValue(inner)
	}
	if sv, ok := v.(interface{ SQLValue() (any, error) }); ok {
		return sv.SQLValue()
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice:
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			return v, nil
		}
		if !needsCompositeSQLLower(rv.Type().Elem()) {
			return v, nil
		}
		out := make([]any, rv.Len())
		for i := range rv.Len() {
			elem, err := lowerSQLDriverValue(rv.Index(i).Interface())
			if err != nil {
				return nil, err
			}
			out[i] = elem
		}
		return out, nil
	case reflect.Map:
		if !needsCompositeSQLLower(rv.Type().Key()) && !needsCompositeSQLLower(rv.Type().Elem()) {
			return v, nil
		}
		out := make(map[any]any, rv.Len())
		for it := rv.MapRange(); it.Next(); {
			k, err := lowerSQLDriverValue(it.Key().Interface())
			if err != nil {
				return nil, err
			}
			val, err := lowerSQLDriverValue(it.Value().Interface())
			if err != nil {
				return nil, err
			}
			out[k] = val
		}
		return out, nil
	}
	return v, nil
}

var (
	anyValuerReflectType = reflect.TypeFor[interface{ AnyValue() (any, bool) }]()
	sqlValuerReflectType = reflect.TypeFor[interface{ SQLValue() (any, error) }]()
)

func needsCompositeSQLLower(t reflect.Type) bool {
	if t.Implements(anyValuerReflectType) || t.Implements(sqlValuerReflectType) {
		return true
	}
	switch t.Kind() {
	case reflect.Slice, reflect.Array, reflect.Pointer:
		return needsCompositeSQLLower(t.Elem())
	case reflect.Map:
		return needsCompositeSQLLower(t.Key()) || needsCompositeSQLLower(t.Elem())
	}
	return false
}

// WireParams validates p.Statement as a single SQL statement and extracts
// deduplicated wire-protocol parameter key/value slices (unescaped for
// HTTP/clickhouse-go, or FieldDump-quoted for ch-go Native TCP).
func (p CompiledPlan) WireParams(unescapeNative bool) (string, []string, []string, error) {
	stmt, err := sqllex.ValidateSingleStatement(p.Statement)
	if err != nil {
		return "", nil, nil, err
	}
	if len(p.OrderedParams) == 0 {
		return stmt, nil, nil, nil
	}
	seen := make(map[string]string, len(p.OrderedParams))
	keys := make([]string, 0, len(p.OrderedParams))
	vals := make([]string, 0, len(p.OrderedParams))
	for _, bp := range p.OrderedParams {
		if !sqllex.ValidKeyName(bp.Name) {
			return "", nil, nil, fmt.Errorf("invalid param %q", bp.Name)
		}
		var val string
		switch {
		case strings.EqualFold(bp.TypeSQL, "Identifier"):
			val = cmp.Or(bp.HTTPText, strings.TrimSuffix(strings.TrimPrefix(bp.NativeText, "'"), "'"))
			if err = sqllex.ValidateIdentifier(val); err != nil {
				return "", nil, nil, fmt.Errorf("param %q: %w", bp.Name, err)
			}
			if !unescapeNative {
				val = "'" + val + "'"
			}
		case bp.NativeText != "":
			val, err = sqllex.ValidateNativeFieldDump(bp.NativeText, unescapeNative)
		case bp.HTTPText != "":
			if strings.ContainsAny(bp.HTTPText, "\x00\n\r\t") {
				err = fmt.Errorf("raw control characters in HTTPText")
			} else if unescapeNative {
				val = bp.HTTPText
			} else {
				val = sqllex.QuoteNativeFieldDump(bp.HTTPText)
			}
		case bp.Value == "":
			if !unescapeNative {
				val = "''"
			}
		default:
			err = fmt.Errorf("missing encoded param text")
		}
		if err != nil {
			return "", nil, nil, fmt.Errorf("param %q: %w", bp.Name, err)
		}
		if prev, dup := seen[bp.Name]; dup {
			if prev != val {
				return "", nil, nil, fmt.Errorf("conflicting duplicate param %q", bp.Name)
			}
			continue
		}
		seen[bp.Name] = val
		keys = append(keys, bp.Name)
		vals = append(vals, val)
	}
	return stmt, keys, vals, nil
}

// ValidateName validates ClickHouse protocol tokens ("query_id", "session_id",
// "identifier", or "key") using the SQL compiler's lexical rules.
func ValidateName(role, value string) error {
	switch role {
	case "query_id":
		return sqllex.ValidateQueryID(value)
	case "session_id":
		return sqllex.ValidateSessionID(value)
	case "key":
		if sqllex.ValidKeyName(value) {
			return nil
		}
		return fmt.Errorf("invalid setting %q", value)
	default:
		return sqllex.ValidateIdentifier(value)
	}
}

// MergeSettingsSQL merges inline SETTINGS pairs into a validated ClickHouse SQL statement.
func MergeSettingsSQL(stmt string, mode SettingsMode, forced map[string]any, user []SettingKV) (string, error) {
	return sqllex.MergeSettingsClause(stmt, formatSettingsPairs(mode, forced, user))
}
func (p CompiledPlan) EffectiveSettings() map[string]any {
	out := make(map[string]any, len(p.UserSettings)+len(p.ForcedSettings))
	for _, kv := range p.UserSettings {
		out[kv.Key] = kv.Value
	}
	maps.Copy(out, p.ForcedSettings)
	return out
}
func formatSettingValue(val any) string {
	switch v := val.(type) {
	case string:
		return sqllex.QuoteSQLString(v)
	case bool:
		if v {
			return "1"
		}
		return "0"
	}
	return fmt.Sprint(val)
}
func ValidateSettings(kvs []SettingKV) error {
	for _, kv := range kvs {
		if err := sqllex.ValidateIdentifierRole(kv.Key, "setting"); err != nil {
			return err
		}
		if sqllex.ReservedSettingKey(strings.ToLower(kv.Key)) {
			return fmt.Errorf("query: setting key %q is reserved", kv.Key)
		}
	}
	return nil
}
func AppendInlineSettings(b *strings.Builder, mode SettingsMode, forced map[string]any, user []SettingKV) {
	if mode == SettingsWireOutOfBand || (len(forced) == 0 && (mode == SettingsInlineForced || len(user) == 0)) {
		return
	}
	merged := make(map[string]any, len(forced)+len(user))
	if mode == SettingsInlineAll {
		for _, kv := range user {
			merged[kv.Key] = kv.Value
		}
	}
	maps.Copy(merged, forced)
	b.WriteString(" SETTINGS ")
	for i, k := range slices.Sorted(maps.Keys(merged)) {
		writeComma(b, i)
		b.WriteString(k + " = " + formatSettingValue(merged[k]))
	}
}
func finalizeRenderedPlan(rc *ast.RenderContext, b *strings.Builder, target CompileTarget, p CompiledPlan, appendTrailingSettings bool, format string) (CompiledPlan, error) {
	if rc.Err != nil {
		return CompiledPlan{}, rc.Err
	}
	if appendTrailingSettings {
		AppendInlineSettings(b, target.SettingsMode, rc.ForcedSettings, p.UserSettings)
	}
	if format != "" {
		b.WriteString(" FORMAT " + format)
	}
	sqlText := b.String()
	hasInline := target.SettingsMode != SettingsWireOutOfBand && (len(rc.ForcedSettings) > 0 || (target.SettingsMode == SettingsInlineAll && len(p.UserSettings) > 0))
	if rc.HasRawSQL || hasInline {
		var err error
		if sqlText, err = sqllex.ValidateSingleStatement(sqlText); err != nil {
			return CompiledPlan{}, err
		}
	} else if strings.IndexByte(sqlText, 0) >= 0 {
		return CompiledPlan{}, fmt.Errorf("sql: statement contains NUL byte")
	}
	if len(p.ExternalTables) > 0 {
		p.RequiredCaps |= CapExternalTables
	}
	if len(rc.Params) > 0 && target.ParamDialect == ParamClickHouseNative {
		p.RequiredCaps |= CapNativeParams
	}
	p.Statement, p.OrderedParams, p.ForcedSettings, p.target = sqlText, ConvertParams(rc.Params), rc.ForcedSettings, target
	return p, nil
}
func buildPlan(rc *ast.RenderContext, b *strings.Builder, target CompileTarget, p CompiledPlan, format string) (CompiledPlan, error) {
	return finalizeRenderedPlan(rc, b, target, p, true, format)
}
func capsFromTypeDesc(d chtype.TypeDesc) (c DriverCapabilities) {
	switch d.Kind() {
	case chtype.JSON:
		return CapJSON
	case chtype.Dynamic:
		return CapDynamic
	case chtype.QBit:
		return CapQBit
	case chtype.Variant:
		c = CapVariant
		for _, v := range d.Variants() {
			c |= capsFromTypeDesc(v)
		}
	case chtype.Array, chtype.Nullable, chtype.LowCardinality, chtype.SimpleAggregateFunction:
		return capsFromTypeDesc(d.Elem())
	case chtype.Map:
		return capsFromTypeDesc(d.Key()) | capsFromTypeDesc(d.Value())
	case chtype.Tuple:
		for _, f := range d.TupleFields() {
			c |= capsFromTypeDesc(f.Type)
		}
	}
	return c
}
