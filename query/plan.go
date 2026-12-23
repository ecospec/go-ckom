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

type ParamDialect = ast.ParamDialect

const (
	ParamClickHouseNative   = ast.ParamClickHouseNative
	ParamClickHouseHTTP     = ast.ParamClickHouseHTTP
	ParamClickHouseNamedStd = ast.ParamClickHouseNamedStd
	ParamPositionalQMark    = ast.ParamPositionalQMark
	ParamInlineLiteral      = ast.ParamInlineLiteral
)

type SettingsMode uint8

const (
	SettingsWireOutOfBand SettingsMode = iota
	SettingsInlineForced
	SettingsInlineAll
)

type DriverCapabilities uint32

const (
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

type CompileTarget struct {
	ParamDialect ParamDialect
	ParamPrefix  string
	SettingsMode SettingsMode
}
type CompileOption func(*CompileTarget)

func DefaultTarget() CompileTarget { return CompileTarget{ParamDialect: ParamClickHouseNative, ParamPrefix: "ckp_", SettingsMode: SettingsWireOutOfBand} }
func HTTPTarget() CompileTarget    { return CompileTarget{ParamDialect: ParamClickHouseHTTP, ParamPrefix: "ckp_", SettingsMode: SettingsWireOutOfBand} }
func StdSQLTarget(positional ...bool) CompileTarget {
	t := CompileTarget{ParamDialect: ParamClickHouseNamedStd, ParamPrefix: "ckp_", SettingsMode: SettingsInlineForced}
	if len(positional) > 0 && positional[0] {
		t.ParamDialect = ParamPositionalQMark
	}
	return t
}
func WithTarget(t CompileTarget) CompileOption      { return func(dst *CompileTarget) { *dst = t } }
func WithParamDialect(d ParamDialect) CompileOption { return func(dst *CompileTarget) { dst.ParamDialect = d } }
func WithParamPrefix(p string) CompileOption        { return func(dst *CompileTarget) { dst.ParamPrefix = p } }
func WithSettingsMode(m SettingsMode) CompileOption { return func(dst *CompileTarget) { dst.SettingsMode = m } }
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

type BoundParam struct {
	Name       string
	Ordinal    int
	Type       chtype.TypeDesc
	TypeSQL    string
	Value      any
	HTTPText   string
	NativeText string
}

func ConvertParams(in []ast.BoundParam) []BoundParam {
	if len(in) == 0 {
		return nil
	}
	out := make([]BoundParam, len(in))
	for i, p := range in {
		out[i] = BoundParam{Name: p.Name, Ordinal: p.Ordinal, Type: p.Type, TypeSQL: p.Type.Format(), Value: p.Value, HTTPText: p.HTTPText, NativeText: p.NativeText}
	}
	return out
}

type ProjectionMeta struct {
	Name     string
	Alias    string
	Type     chtype.TypeDesc
	TypeSQL  string
	Nullable bool
	SourceID uint64
}
type SettingKV struct {
	Key   string
	Value any
}
type ExternalTableColumn struct {
	Name    string
	Type    chtype.TypeDesc
	TypeSQL string
	err     error
}
type ExternalTableSpec struct {
	Name     string
	Format   string
	Columns  []ExternalTableColumn
	Data     []byte
	sourceID uint64
	err      error
}

func Setting(key string, value any) SettingKV { return SettingKV{Key: key, Value: value} }
func NewExternalTable(name, format string, cols []ExternalTableColumn, data []byte) ExternalTableSpec { return ExternalTableSpec{Name: name, Format: format, Columns: slices.Clone(cols), Data: slices.Clone(data), sourceID: nextCTESourceID.Add(1) + 3_000_000} }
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
	td, err := parseTypeDesc(fmt.Sprintf("query.ExternalCol(%q)", name), typ)
	if err != nil {
		return ExternalTableColumn{Name: name, err: err}
	}
	return ExternalTableColumn{Name: name, Type: td, TypeSQL: td.Format()}
}
func validateExternalTable(ext ExternalTableSpec) error {
	if ext.err != nil {
		return ext.err
	}
	if err := sqllex.ValidateIdentifierRole(ext.Name, "external table"); err != nil {
		return fmt.Errorf("query.ExternalTable: %w", err)
	}
	if ext.Format != "" {
		if err := sqllex.ValidateIdentifierRole(ext.Format, "format"); err != nil {
			return fmt.Errorf("query.ExternalTable(%q): %w", ext.Name, err)
		}
	}
	if len(ext.Columns) == 0 {
		return fmt.Errorf("query.ExternalTable(%q): at least one column is required", ext.Name)
	}
	seen := make(map[string]bool, len(ext.Columns))
	for _, c := range ext.Columns {
		switch {
		case c.err != nil:
			return c.err
		case seen[c.Name]:
			return fmt.Errorf("query.ExternalTable(%q): duplicate column %q", ext.Name, c.Name)
		}
		if err := sqllex.ValidateIdentifierRole(c.Name, "column"); err != nil {
			return fmt.Errorf("query.ExternalTable(%q): %w", ext.Name, err)
		}
		seen[c.Name] = true
		if !c.Type.Valid() {
			if _, err := chtype.Parse(c.TypeSQL); err != nil {
				return fmt.Errorf("query.ExternalTable(%q): column %q: %w", ext.Name, c.Name, err)
			}
		}
	}
	return nil
}

type CompiledPlan struct {
	Statement      string
	OrderedParams  []BoundParam
	Projections    []ProjectionMeta
	ForcedSettings map[string]any
	UserSettings   []SettingKV
	RequiredCaps   DriverCapabilities
	WithTotals     bool
	ExternalTables []ExternalTableSpec
}
type InsertColSpec struct {
	Index   int
	Name    string
	Type    chtype.TypeDesc
	TypeSQL string
}
type InsertSpec struct {
	Database     string
	Table        string
	Statement    string
	Columns      []InsertColSpec
	Settings     []SettingKV
	RequiredCaps DriverCapabilities
}

func (p CompiledPlan) EffectiveSettings() map[string]any {
	out := make(map[string]any, len(p.UserSettings)+len(p.ForcedSettings))
	for _, kv := range p.UserSettings {
		out[kv.Key] = kv.Value
	}
	maps.Copy(out, p.ForcedSettings)
	return out
}
func FormatSettingValue(val any) string {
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
		b.WriteString(k)
		b.WriteString(" = ")
		b.WriteString(FormatSettingValue(merged[k]))
	}
}

func buildPlan(rc *ast.RenderContext, b *strings.Builder, target CompileTarget, p CompiledPlan, format string) (CompiledPlan, error) {
	if rc.Err != nil {
		return CompiledPlan{}, rc.Err
	}
	AppendInlineSettings(b, target.SettingsMode, rc.ForcedSettings, p.UserSettings)
	if format != "" {
		b.WriteString(" FORMAT ")
		b.WriteString(format)
	}
	sqlText := b.String()
	if rc.HasRawSQL || (target.SettingsMode != SettingsWireOutOfBand && (len(rc.ForcedSettings) > 0 || (target.SettingsMode == SettingsInlineAll && len(p.UserSettings) > 0))) {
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
	case chtype.Tuple, chtype.Nested:
		fields := d.TupleFields()
		if d.Kind() == chtype.Nested {
			fields = d.NestedFields()
		}
		for _, f := range fields {
			c |= capsFromTypeDesc(f.Type)
		}
	}
	return c
}
