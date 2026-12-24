// Package query provides the immutable, stateless ClickHouse SELECT and INSERT
// query builder and driver-agnostic CompiledPlan compiler.
package query

import (
	"cmp"
	"fmt"
	"maps"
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
	ExternalTableSpec struct {
		Name, Format string
		Columns      []ExternalTableColumn
		Data         []byte
		sourceID     uint64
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
	return CompileTarget{d, "ckp_", SettingsInlineForced}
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
func Setting(key string, value any) SettingKV { return SettingKV{key, value} }
func NewExternalTable(name, format string, cols []ExternalTableColumn, data []byte) ExternalTableSpec {
	return ExternalTableSpec{name, format, slices.Clone(cols), slices.Clone(data), nextCTESourceID.Add(1) + 3_000_000, nil}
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
func ExternalCol(name string, typ cktype.AnyType) ExternalTableColumn {
	td, err := parseTypeDesc("query.ExternalCol("+name+")", typ)
	return ExternalTableColumn{name, td.Format(), td, err}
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
func (p CompiledPlan) ToSQL(...CompileOption) (CompiledPlan, error) { return p, nil }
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
func buildPlan(rc *ast.RenderContext, b *strings.Builder, target CompileTarget, p CompiledPlan, format string) (CompiledPlan, error) {
	if rc.Err != nil {
		return CompiledPlan{}, rc.Err
	}
	AppendInlineSettings(b, target.SettingsMode, rc.ForcedSettings, p.UserSettings)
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
	p.Statement, p.OrderedParams, p.ForcedSettings = sqlText, ConvertParams(rc.Params), rc.ForcedSettings
	return p, nil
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
	case chtype.Array, chtype.Nullable, chtype.LowCardinality:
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
