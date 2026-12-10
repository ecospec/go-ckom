package fn

import (
	"slices"
	"strings"

	"github.com/MunMunMiao/go-ckom"
)

// FunctionInfo describes a built-in ClickHouse function from system.functions.
type FunctionInfo struct {
	Name            string
	IsAggregate     bool
	CaseInsensitive bool
	AliasTo         string
	Origin          string
	Categories      string
}

// FunctionSpec is an alias for FunctionInfo.
type FunctionSpec = FunctionInfo

// TableFunctionInfo describes a built-in ClickHouse table function from system.table_functions.
type TableFunctionInfo struct {
	Name string
}

// TableEngineInfo describes a built-in ClickHouse table engine from system.table_engines.
type TableEngineInfo struct {
	Name                    string
	SupportsSettings        bool
	SupportsSkippingIndices bool
	SupportsProjections     bool
	SupportsSortOrder       bool
	SupportsTTL             bool
	SupportsReplication     bool
	SupportsDeduplication   bool
	SupportsParallelInsert  bool
}

// DataTypeInfo describes a ClickHouse data type family from system.data_type_families.
type DataTypeInfo struct {
	Name            string
	CaseInsensitive bool
	AliasTo         string
}

// FormatInfo describes a ClickHouse data format from system.formats.
type FormatInfo struct {
	Name     string
	IsInput  bool
	IsOutput bool
}

var (
	functionsByName      map[string]FunctionInfo
	functionsByLower     map[string]FunctionInfo
	tableFunctionsByName map[string]TableFunctionInfo
	enginesByName        map[string]TableEngineInfo
	dataTypesByName      map[string]DataTypeInfo
	dataTypesByLower     map[string]DataTypeInfo
	formatsByName        map[string]FormatInfo
)

func init() {
	functionsByName = make(map[string]FunctionInfo, len(allFunctions))
	functionsByLower = make(map[string]FunctionInfo)
	for _, f := range allFunctions {
		functionsByName[f.Name] = f
		if f.CaseInsensitive {
			lower := strings.ToLower(f.Name)
			if existing, exists := functionsByLower[lower]; !exists || (existing.AliasTo != "" && f.AliasTo == "") {
				functionsByLower[lower] = f
			}
		}
	}

	tableFunctionsByName = make(map[string]TableFunctionInfo, len(allTableFunctions))
	for _, tf := range allTableFunctions {
		tableFunctionsByName[tf.Name] = tf
	}

	enginesByName = make(map[string]TableEngineInfo, len(allEngines))
	for _, eng := range allEngines {
		enginesByName[eng.Name] = eng
	}

	dataTypesByName = make(map[string]DataTypeInfo, len(allDataTypes))
	dataTypesByLower = make(map[string]DataTypeInfo)
	for _, dt := range allDataTypes {
		dataTypesByName[dt.Name] = dt
		if dt.CaseInsensitive {
			lower := strings.ToLower(dt.Name)
			if existing, exists := dataTypesByLower[lower]; !exists || (existing.AliasTo != "" && dt.AliasTo == "") {
				dataTypesByLower[lower] = dt
			}
		}
	}

	formatsByName = make(map[string]FormatInfo, len(allFormats))
	for _, fmtInfo := range allFormats {
		formatsByName[fmtInfo.Name] = fmtInfo
	}
}

// AllFunctions returns a defensive copy of all ClickHouse built-in functions in system.functions.
func AllFunctions() []FunctionInfo {
	return slices.Clone(allFunctions)
}

// Lookup looks up a built-in ClickHouse function by name.
// It checks exact case matches first, and falls back to case-insensitive matching
// only for functions where CaseInsensitive is true.
func Lookup(name string) (FunctionInfo, bool) {
	if f, ok := functionsByName[name]; ok {
		return f, true
	}
	f, ok := functionsByLower[strings.ToLower(name)]
	return f, ok
}

func resolvedFunctionName(name string) string {
	if f, ok := Lookup(name); ok {
		return f.Name
	}
	return name
}

// ByName builds a typed ClickHouse function call expression by function name.
// If name matches a case-insensitive catalog entry, its canonical catalog name is used.
func ByName[T any](name string, args ...ckom.AnyExpr) ckom.Expr[T] {
	return ckom.FuncExpr[T](resolvedFunctionName(name), args...)
}

// WindowByName builds a window-capable ClickHouse function call expression by function name.
// If name matches a case-insensitive catalog entry, its canonical catalog name is used.
func WindowByName[T any](name string, args ...ckom.AnyExpr) ckom.WindowExpr[T] {
	return ckom.FuncWindowExpr[T](resolvedFunctionName(name), args...)
}

// ParametricByName builds a parametric ClickHouse function call expression by function name.
// Elements of params may be ckom.AnyExpr values or Go literal values converted with ckom.LiteralAny.
func ParametricByName[T any](name string, params []any, args ...ckom.AnyExpr) ckom.Expr[T] {
	paramExprs := make([]ckom.AnyExpr, len(params))
	for i, p := range params {
		if p == nil {
			return invalidExpr[T]("parametric function parameter cannot be nil")
		}
		if expr, ok := p.(ckom.AnyExpr); ok {
			paramExprs[i] = expr
		} else {
			paramExprs[i] = ckom.LiteralAny(p)
		}
	}
	return ckom.ParametricFuncExpr[T](resolvedFunctionName(name), paramExprs, args...)
}

// AllTableFunctions returns a defensive copy of all ClickHouse table functions in system.table_functions.
func AllTableFunctions() []TableFunctionInfo {
	return slices.Clone(allTableFunctions)
}

// LookupTableFunction looks up a ClickHouse table function by exact name.
func LookupTableFunction(name string) (TableFunctionInfo, bool) {
	tf, ok := tableFunctionsByName[name]
	return tf, ok
}

// AllEngines returns a defensive copy of all ClickHouse table engines in system.table_engines.
func AllEngines() []TableEngineInfo {
	return slices.Clone(allEngines)
}

// LookupEngine looks up a ClickHouse table engine by exact name.
func LookupEngine(name string) (TableEngineInfo, bool) {
	eng, ok := enginesByName[name]
	return eng, ok
}

// AllDataTypes returns a defensive copy of all ClickHouse data type families in system.data_type_families.
func AllDataTypes() []DataTypeInfo {
	return slices.Clone(allDataTypes)
}

// LookupDataType looks up a ClickHouse data type family by name.
// It checks exact case matches first, and falls back to case-insensitive matching
// only for data types where CaseInsensitive is true.
func LookupDataType(name string) (DataTypeInfo, bool) {
	if dt, ok := dataTypesByName[name]; ok {
		return dt, true
	}
	dt, ok := dataTypesByLower[strings.ToLower(name)]
	return dt, ok
}

// AllFormats returns a defensive copy of all ClickHouse data formats in system.formats.
func AllFormats() []FormatInfo {
	return slices.Clone(allFormats)
}

// LookupFormat looks up a ClickHouse data format by exact name.
func LookupFormat(name string) (FormatInfo, bool) {
	fmtInfo, ok := formatsByName[name]
	return fmtInfo, ok
}
