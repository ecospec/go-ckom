// Package query provides the immutable, stateless ClickHouse SELECT and INSERT
// query builder and driver-agnostic CompiledPlan compiler.
// It has zero dependency on ckexec, networking, database/sql, log/slog, or unsafe.
package query

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

// ParamDialect re-exports ast.ParamDialect cleanly for Layer 3/4 callers.
type ParamDialect = ast.ParamDialect

const (
	ParamClickHouseNative   = ast.ParamClickHouseNative
	ParamClickHouseHTTP     = ast.ParamClickHouseHTTP
	ParamClickHouseNamedStd = ast.ParamClickHouseNamedStd
	ParamPositionalQMark    = ast.ParamPositionalQMark
	ParamInlineLiteral      = ast.ParamInlineLiteral
)

// SettingsMode controls whether ForcedSettings and UserSettings are carried
// out-of-band on the wire or inlined into the rendered SQL `SETTINGS ...` clause.
type SettingsMode uint8

const (
	SettingsWireOutOfBand SettingsMode = iota // Native TCP / HTTP wire settings (clean SQL)
	SettingsInlineForced                      // Inline semantically forced settings (database/sql safe)
	SettingsInlineAll                         // Inline both forced and user settings
)

// DriverCapabilities is a bitmask of ClickHouse features required by a CompiledPlan
// or supported by a Layer 4 driver (checked fail-fast before wire execution).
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

// CompileTarget configures SQL lowering for a specific execution backend.
type CompileTarget struct {
	ParamDialect ParamDialect
	ParamPrefix  string // default "ckp_" (non-reserved)
	SettingsMode SettingsMode
}

// DefaultTarget returns the default ClickHouse Native TCP compile target.
func DefaultTarget() CompileTarget {
	return CompileTarget{
		ParamDialect: ParamClickHouseNative,
		ParamPrefix:  "ckp_",
		SettingsMode: SettingsWireOutOfBand,
	}
}

// HTTPTarget returns the ClickHouse HTTP(S) compile target.
func HTTPTarget() CompileTarget {
	return CompileTarget{
		ParamDialect: ParamClickHouseHTTP,
		ParamPrefix:  "ckp_",
		SettingsMode: SettingsWireOutOfBand,
	}
}

// StdSQLTarget returns the database/sql-safe compile target (SettingsInlineForced + "ckp_").
func StdSQLTarget(positional ...bool) CompileTarget {
	d := ParamClickHouseNamedStd
	if len(positional) > 0 && positional[0] {
		d = ParamPositionalQMark
	}
	return CompileTarget{
		ParamDialect: d,
		ParamPrefix:  "ckp_",
		SettingsMode: SettingsInlineForced,
	}
}

// CompileOption customizes ToSQL lowering.
type CompileOption func(*CompileTarget)

func WithTarget(t CompileTarget) CompileOption {
	return func(dst *CompileTarget) { *dst = t }
}

func WithParamDialect(d ParamDialect) CompileOption {
	return func(dst *CompileTarget) { dst.ParamDialect = d }
}

func WithParamPrefix(prefix string) CompileOption {
	return func(dst *CompileTarget) { dst.ParamPrefix = prefix }
}

func WithSettingsMode(mode SettingsMode) CompileOption {
	return func(dst *CompileTarget) { dst.SettingsMode = mode }
}

// ResolveTarget applies CompileOptions onto DefaultTarget().
func ResolveTarget(opts []CompileOption) CompileTarget {
	t := DefaultTarget()
	for _, opt := range opts {
		if opt != nil {
			opt(&t)
		}
	}
	if t.ParamDialect == 0 {
		t.ParamDialect = ParamClickHouseNative
	}
	if t.ParamPrefix == "" {
		t.ParamPrefix = "ckp_"
	}
	return t
}

// BoundParam is one compiled query parameter carrying both the parsed TypeDesc
// (for internal/Layer 4 drivers) and canonical TypeSQL (for external contrib modules),
// plus pre-formatted HTTPText and NativeText wire representations.
type BoundParam struct {
	Name       string
	Ordinal    int
	Type       chtype.TypeDesc
	TypeSQL    string
	Value      any
	HTTPText   string
	NativeText string
}

// ConvertParams translates internal AST bound parameters into CompiledPlan BoundParams.
func ConvertParams(in []ast.BoundParam) []BoundParam {
	if len(in) == 0 {
		return nil
	}
	out := make([]BoundParam, len(in))
	for i, p := range in {
		out[i] = BoundParam{
			Name:       p.Name,
			Ordinal:    p.Ordinal,
			Type:       p.Type,
			TypeSQL:    p.Type.Format(),
			Value:      p.Value,
			HTTPText:   p.HTTPText,
			NativeText: p.NativeText,
		}
	}
	return out
}

// ProjectionMeta describes one output column of a compiled SELECT query.
type ProjectionMeta struct {
	Name     string
	Alias    string
	Type     chtype.TypeDesc
	TypeSQL  string
	Nullable bool
	SourceID uint64
}

// SettingKV is a query-level ClickHouse setting (`SETTINGS key = val`).
type SettingKV struct {
	Key   string
	Value any
}

// Setting constructs a SettingKV cleanly.
func Setting(key string, value any) SettingKV { return SettingKV{Key: key, Value: value} }

// ExternalTableColumn defines one column in a ClickHouse external table attachment.
type ExternalTableColumn struct {
	Name    string
	Type    chtype.TypeDesc
	TypeSQL string
	err     error
}

// ExternalCol constructs a validated ExternalTableColumn from a ClickHouse type descriptor.
func ExternalCol(name string, typ cktype.AnyType) ExternalTableColumn {
	if typ == nil || !typ.Valid() {
		return ExternalTableColumn{Name: name, err: fmt.Errorf("query.ExternalCol(%q): empty ClickHouse type", name)}
	}
	td, err := chtype.Parse(typ.SQL())
	if err != nil {
		return ExternalTableColumn{Name: name, err: fmt.Errorf("query.ExternalCol(%q): %w", name, err)}
	}
	return ExternalTableColumn{Name: name, Type: td, TypeSQL: td.Format()}
}

// ExternalTableSpec defines an external data table attached to a ClickHouse query.
// It implements ast.RelationSource so it can be passed directly to FromExternalTable
// or any JOIN method, auto-attaching itself to the compiled plan.
type ExternalTableSpec struct {
	Name     string
	Format   string // e.g., "TabSeparated", "Values", "JSONEachRow", "Native"
	Columns  []ExternalTableColumn
	Data     []byte
	sourceID uint64
	err      error
}

// NewExternalTable creates an immutable ExternalTableSpec with a defensive copy of data.
func NewExternalTable(name, format string, cols []ExternalTableColumn, data []byte) ExternalTableSpec {
	return ExternalTableSpec{
		Name:     name,
		Format:   format,
		Columns:  slices.Clone(cols),
		Data:     slices.Clone(data),
		sourceID: nextCTESourceID.Add(1) + 3_000_000,
	}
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
	seen := make(map[string]struct{}, len(ext.Columns))
	for _, c := range ext.Columns {
		if c.err != nil {
			return c.err
		}
		if err := sqllex.ValidateIdentifierRole(c.Name, "column"); err != nil {
			return fmt.Errorf("query.ExternalTable(%q): %w", ext.Name, err)
		}
		if _, dup := seen[c.Name]; dup {
			return fmt.Errorf("query.ExternalTable(%q): duplicate column %q", ext.Name, c.Name)
		}
		seen[c.Name] = struct{}{}
		if !c.Type.Valid() {
			if c.TypeSQL == "" {
				return fmt.Errorf("query.ExternalTable(%q): column %q missing type", ext.Name, c.Name)
			}
			if _, err := chtype.Parse(c.TypeSQL); err != nil {
				return fmt.Errorf("query.ExternalTable(%q): column %q: %w", ext.Name, c.Name, err)
			}
		}
	}
	return nil
}

// CompiledPlan is the open, immutable output contract produced by Layer 3 (`query`,
// `cksql`, `ckadmin`) and consumed by Layer 4 drivers (`native`, `ckhttp`, `stdsql`,
// `contrib/clickhousev2`, `contrib/chgo`).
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

// EffectiveSettings returns the merged map of UserSettings overridden by ForcedSettings.
func (p CompiledPlan) EffectiveSettings() map[string]any {
	out := make(map[string]any, len(p.UserSettings)+len(p.ForcedSettings))
	for _, kv := range p.UserSettings {
		out[kv.Key] = kv.Value
	}
	for k, v := range p.ForcedSettings {
		out[k] = v
	}
	return out
}

// InsertColSpec describes one column in a decoupled BatchSpec / InsertSpec.
type InsertColSpec struct {
	Index   int
	Name    string
	Type    chtype.TypeDesc
	TypeSQL string
}

// InsertSpec is the immutable Layer 3 columnar batch insert contract consumed by
// Layer 4 BatchExecutors (Native TCP, ch-go, clickhouse-go/v2).
type InsertSpec struct {
	Database     string
	Table        string
	Statement    string // `INSERT INTO [db.]table (`c1`, `c2`) FORMAT Native`
	Columns      []InsertColSpec
	Settings     []SettingKV
	RequiredCaps DriverCapabilities
}

// FormatSettingValue renders a ClickHouse SETTINGS value literal safely.
func FormatSettingValue(val any) string {
	switch v := val.(type) {
	case string:
		return sqllex.QuoteSQLString(v)
	case bool:
		if v {
			return "1"
		}
		return "0"
	default:
		return fmt.Sprint(v)
	}
}

// ValidateSettings checks that all user setting keys are valid non-reserved SQL identifiers.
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

// AppendInlineSettings appends deterministic `SETTINGS k = v, ...` according to mode.
func AppendInlineSettings(b *strings.Builder, mode SettingsMode, forced map[string]any, user []SettingKV) {
	if mode == SettingsWireOutOfBand {
		return
	}
	merged := make(map[string]any)
	if mode == SettingsInlineAll {
		for _, kv := range user {
			merged[kv.Key] = kv.Value
		}
	}
	for k, v := range forced {
		merged[k] = v
	}
	if len(merged) == 0 {
		return
	}
	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	b.WriteString(" SETTINGS ")
	for i, k := range keys {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(k)
		b.WriteString(" = ")
		b.WriteString(FormatSettingValue(merged[k]))
	}
}

func capsFromTypeDesc(d chtype.TypeDesc) DriverCapabilities {
	if !d.Valid() {
		return 0
	}
	var c DriverCapabilities
	switch d.Kind() {
	case chtype.JSON:
		c |= CapJSON
	case chtype.Variant:
		c |= CapVariant
		for _, v := range d.Variants() {
			c |= capsFromTypeDesc(v)
		}
	case chtype.Dynamic:
		c |= CapDynamic
	case chtype.QBit:
		c |= CapQBit
	case chtype.Array, chtype.Nullable, chtype.LowCardinality:
		c |= capsFromTypeDesc(d.Elem())
	case chtype.Map:
		c |= capsFromTypeDesc(d.Key()) | capsFromTypeDesc(d.Value())
	case chtype.Tuple:
		for _, f := range d.TupleFields() {
			c |= capsFromTypeDesc(f.Type)
		}
	case chtype.Nested:
		for _, f := range d.NestedFields() {
			c |= capsFromTypeDesc(f.Type)
		}
	}
	return c
}
