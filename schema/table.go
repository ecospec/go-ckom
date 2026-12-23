package schema

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

var (
	nextSourceID            atomic.Uint64
	uint64Desc, float64Desc = chtype.MustParse("UInt64"), chtype.MustParse("Float64")
)

// ColumnRole distinguishes ClickHouse column read/write roles.
type ColumnRole uint8
const (
	RoleWritable ColumnRole = iota + 1
	RoleMaterialized
	RoleAlias
	RoleEphemeral
)
// InsertColumn is implemented ONLY by Col[T] and EphemeralCol[T].
// ComputedCol[T] (MATERIALIZED / ALIAS) does NOT implement InsertColumn.
type InsertColumn interface {
	ColumnName() string
	TypeDesc() chtype.TypeDesc
	Role() ColumnRole
	columnSourceID() uint64
	insertColMarker()
}
// InsertCol is the typed counterpart to InsertColumn implemented by Col[T] and EphemeralCol[T].
type InsertCol[T any] interface {
	InsertColumn
	insertColTypeMarker(T)
}
// ColumnMeta describes one column in a table schema.
type ColumnMeta struct {
	Name        string
	Type        chtype.TypeDesc
	Role        ColumnRole
	DefaultExpr ast.Expr
	Codecs      []CodecSpec
	HasDefault  bool
}
// Assignment binds a writable or ephemeral column to a value, expression, or DEFAULT.
type Assignment struct {
	Column  string
	Type    chtype.TypeDesc
	Value   any
	Expr    ast.Expr
	Default bool
}

type colBase[T any] struct {
	sourceID uint64
	name     string
	typ      cktype.Type[T]
	desc     chtype.TypeDesc
}
func (c colBase[T]) set(v T) Assignment     { return Assignment{Column: c.name, Type: c.desc, Value: v} }
func (c colBase[T]) setDefault() Assignment { return Assignment{Column: c.name, Type: c.desc, Default: true} }
func (c colBase[T]) setOptional(opt cktype.Optional[T]) Assignment {
	if v, ok := opt.Get(); ok {
		return c.set(v)
	}
	return Assignment{Column: c.name, Type: c.desc, Default: opt.State() == cktype.Unset}
}
func (c colBase[T]) setExpr(ex expr.TypedExpr[T]) Assignment {
	a := Assignment{Column: c.name, Type: c.desc}
	if ex != nil {
		a.Expr = ex.ExprAST()
	}
	return a
}

// Col is a readable and writable ClickHouse table column.
type Col[T any] struct {
	expr.Expr[T]

	b colBase[T]
}
func (c Col[T]) ColumnName() string                          { return c.b.name }
func (c Col[T]) columnSourceID() uint64                      { return c.b.sourceID }
func (c Col[T]) Type() cktype.Type[T]                        { return c.b.typ }
func (c Col[T]) TypeDesc() chtype.TypeDesc                   { return c.b.desc }
func (c Col[T]) Role() ColumnRole                            { return RoleWritable }
func (c Col[T]) insertColMarker()                            {}
func (c Col[T]) insertColTypeMarker(T)                       {}
func (c Col[T]) Set(v T) Assignment                          { return c.b.set(v) }
func (c Col[T]) SetDefault() Assignment                      { return c.b.setDefault() }
func (c Col[T]) SetOptional(o cktype.Optional[T]) Assignment { return c.b.setOptional(o) }
func (c Col[T]) SetExpr(ex expr.TypedExpr[T]) Assignment     { return c.b.setExpr(ex) }

// ComputedCol is a read-only MATERIALIZED or ALIAS column.
type ComputedCol[T any] struct {
	expr.Expr[T]
	b    colBase[T]
	role ColumnRole
}
func (c ComputedCol[T]) ColumnName() string        { return c.b.name }
func (c ComputedCol[T]) columnSourceID() uint64    { return c.b.sourceID }
func (c ComputedCol[T]) Type() cktype.Type[T]      { return c.b.typ }
func (c ComputedCol[T]) TypeDesc() chtype.TypeDesc { return c.b.desc }
func (c ComputedCol[T]) Role() ColumnRole          { return c.role }

// EphemeralCol is a write-only ClickHouse EPHEMERAL column.
type EphemeralCol[T any] struct{ b colBase[T] }
func (c EphemeralCol[T]) ColumnName() string                          { return c.b.name }
func (c EphemeralCol[T]) columnSourceID() uint64                      { return c.b.sourceID }
func (c EphemeralCol[T]) Type() cktype.Type[T]                        { return c.b.typ }
func (c EphemeralCol[T]) TypeDesc() chtype.TypeDesc                   { return c.b.desc }
func (c EphemeralCol[T]) Role() ColumnRole                            { return RoleEphemeral }
func (c EphemeralCol[T]) insertColMarker()                            {}
func (c EphemeralCol[T]) insertColTypeMarker(T)                       {}
func (c EphemeralCol[T]) Set(v T) Assignment                          { return c.b.set(v) }
func (c EphemeralCol[T]) SetDefault() Assignment                      { return c.b.setDefault() }
func (c EphemeralCol[T]) SetOptional(o cktype.Optional[T]) Assignment { return c.b.setOptional(o) }

func virtCol[T any](name string, d chtype.TypeDesc) expr.Expr[T] { return expr.FromAST[T](ast.ColRef{Name: name, Type: d, Virtual: true}, d) }
// PartOffset returns the virtual `_part_offset` column permitted in MergeTree PROJECTIONs.
func PartOffset() expr.Expr[uint64] { return virtCol[uint64]("_part_offset", uint64Desc) }
// SampleFactor returns the virtual `_sample_factor` column exposed by SAMPLE queries.
func SampleFactor() expr.Expr[float64] { return virtCol[float64]("_sample_factor", float64Desc) }
// ColOption configures column-level DDL modifiers (DEFAULT, CODEC).
type ColOption func(*ColumnMeta)
func Default(ex expr.AnyExpr) ColOption   { return func(m *ColumnMeta) { m.DefaultExpr, m.HasDefault = ex.ExprAST(), true } }
func Codec(codecs ...CodecSpec) ColOption { return func(m *ColumnMeta) { m.Codecs = append(m.Codecs, codecs...) } }
// CodecSpec represents a ClickHouse column compression codec.
type CodecSpec struct{ SQL string }
var (
	DoubleDelta = CodecSpec{SQL: "DoubleDelta"}
	Delta       = CodecSpec{SQL: "Delta"}
	Gorilla     = CodecSpec{SQL: "Gorilla"}
	FPC         = CodecSpec{SQL: "FPC"}
	T64         = CodecSpec{SQL: "T64"}
	LZ4         = CodecSpec{SQL: "LZ4"}
	LZ4HC       = CodecSpec{SQL: "LZ4HC"}
)
func ZSTD(level ...int) CodecSpec {
	if len(level) > 0 {
		return CustomCodec("ZSTD", strconv.Itoa(level[0]))
	}
	return CodecSpec{SQL: "ZSTD"}
}
func CustomCodec(name string, args ...string) CodecSpec {
	if len(args) == 0 {
		return CodecSpec{SQL: name}
	}
	return CodecSpec{SQL: name + "(" + strings.Join(args, ", ") + ")"}
}
func renderInlineUnqualified(ex ast.Expr) (string, error) {
	rc, b := ast.NewRenderContext(ast.ParamInlineLiteral, ""), strings.Builder{}
	rc.UnqualifiedCols = true
	ex.Render(rc, &b)
	return b.String(), rc.Err
}
// IndexArg is either a positional expression or a named `key = value` argument.
type IndexArg struct {
	Name  string
	Value string
}
// IndexDef defines a ClickHouse skip / text / vector_similarity index.
type IndexDef struct {
	Name        string
	Expr        ast.Expr
	TypeName    string
	Args        []IndexArg
	Granularity uint64
}
// TextIndexConfig configures ClickHouse native inverted `TYPE text(...)` index.
type TextIndexConfig struct {
	Tokenizer    string
	Preprocessor expr.AnyExpr
	Granularity  uint64
}
// TextIndex builds `INDEX name col TYPE text(tokenizer = ...) [GRANULARITY n]`.
func TextIndex(name string, col expr.AnyExpr, cfg TextIndexConfig) IndexDef {
	var args []IndexArg
	if cfg.Tokenizer != "" {
		args = append(args, IndexArg{Name: "tokenizer", Value: sqllex.QuoteSQLString(cfg.Tokenizer)})
	}
	if cfg.Preprocessor != nil {
		pre, _ := renderInlineUnqualified(cfg.Preprocessor.ExprAST())
		args = append(args, IndexArg{Name: "preprocessor", Value: pre})
	}
	return IndexDef{Name: name, Expr: col.ExprAST(), TypeName: "text", Args: args, Granularity: cfg.Granularity}
}
// VectorIndexConfig configures ClickHouse `TYPE vector_similarity(...)` index.
type VectorIndexConfig struct {
	Method         string
	Metric         string
	Dim            uint32
	Quantization   string
	M              uint32
	EfConstruction uint32
	Granularity    uint64
}
// VectorIndex builds `INDEX name col TYPE vector_similarity(...) [GRANULARITY n]`.
func VectorIndex(name string, col expr.AnyExpr, cfg VectorIndexConfig) IndexDef {
	q, u32 := func(s string) IndexArg { return IndexArg{Value: sqllex.QuoteSQLString(s)} }, func(v uint32) IndexArg { return IndexArg{Value: strconv.FormatUint(uint64(v), 10)} }
	args := []IndexArg{q(cmp.Or(cfg.Method, "hnsw")), q(cmp.Or(cfg.Metric, "cosineDistance")), u32(cfg.Dim)}
	if cfg.Quantization != "" {
		args = append(args, q(cfg.Quantization))
	}
	if cfg.M > 0 {
		args = append(args, u32(cfg.M))
		if cfg.EfConstruction > 0 {
			args = append(args, u32(cfg.EfConstruction))
		}
	}
	return IndexDef{Name: name, Expr: col.ExprAST(), TypeName: "vector_similarity", Args: args, Granularity: cfg.Granularity}
}
// SkipIndex builds a general ClickHouse data-skipping index (bloom_filter, minmax, set, ngrambf_v1).
func SkipIndex(name string, ex expr.AnyExpr, indexType string, granularity uint64, args ...string) IndexDef {
	iargs := make([]IndexArg, len(args))
	for i, a := range args {
		iargs[i] = IndexArg{Value: a}
	}
	return IndexDef{Name: name, Expr: ex.ExprAST(), TypeName: indexType, Args: iargs, Granularity: granularity}
}
// ProjectionDef defines `PROJECTION name (SELECT ... [GROUP BY ...] [ORDER BY ...])`.
type ProjectionDef struct {
	Name        string
	SelectExprs []ast.Expr
	GroupByExpr []ast.Expr
	OrderByExpr []ast.Expr
}
func appendASTExprs(dst []ast.Expr, in []expr.AnyExpr) []ast.Expr {
	for _, e := range in {
		dst = append(dst, e.ExprAST())
	}
	return dst
}
func astExprs(in []expr.AnyExpr) []ast.Expr                             { return appendASTExprs(make([]ast.Expr, 0, len(in)), in) }
func Projection(name string, selectExprs ...expr.AnyExpr) ProjectionDef { return ProjectionDef{Name: name, SelectExprs: astExprs(selectExprs)} }
func (p ProjectionDef) OrderBy(cols ...expr.AnyExpr) ProjectionDef      { p.OrderByExpr = astExprs(cols); return p }
func (p ProjectionDef) GroupBy(cols ...expr.AnyExpr) ProjectionDef      { p.GroupByExpr = astExprs(cols); return p }
// TTLRule defines one ClickHouse table TTL action.
type TTLRule struct {
	Expr   ast.Expr
	Action string
}
func TTLDelete(ex expr.AnyExpr) TTLRule               { return TTLRule{Expr: ex.ExprAST(), Action: "DELETE"} }
func TTLToVolume(ex expr.AnyExpr, vol string) TTLRule { return TTLRule{Expr: ex.ExprAST(), Action: "TO VOLUME " + sqllex.QuoteSQLString(vol)} }
func TTLToDisk(ex expr.AnyExpr, disk string) TTLRule  { return TTLRule{Expr: ex.ExprAST(), Action: "TO DISK " + sqllex.QuoteSQLString(disk)} }
func TTLRecompress(ex expr.AnyExpr, codecs ...CodecSpec) TTLRule {
	var b strings.Builder
	writeCodecs(&b, "RECOMPRESS CODEC(", codecs)
	return TTLRule{Expr: ex.ExprAST(), Action: b.String()}
}
// SettingKV is a table DDL setting key-value pair.
type SettingKV struct {
	Key   string
	Value any
}
func Setting(key string, value any) SettingKV { return SettingKV{Key: key, Value: value} }
// TableSource is implemented by Table[Self, C] and ModifiedTable[C].
type TableSource[C Cap] interface {
	ast.RelationSource
	TableMetaInfo() TableInfo
	capTypeMarker(C)
}
// TableInfo holds immutable schema metadata shared cleanly with Layer 3/4.
type TableInfo struct {
	SourceID    uint64
	Database    string
	Name        string
	Alias       string
	Temporary   bool
	EngineSQL   string
	Columns     []ColumnMeta
	OrderBy     []ast.Expr
	PartitionBy ast.Expr
	PrimaryKey  []ast.Expr
	SampleBy    ast.Expr
	Indexes     []IndexDef
	Projections []ProjectionDef
	TTLRules    []TTLRule
	Settings    []SettingKV
	Err         error
}
// Table is embedded in user-defined Go table structs.
type Table[Self any, C Cap] struct {
	info   *TableInfo
	rebind func(sourceID uint64, alias string) Self
}
func (t *Table[Self, C]) bindTable(v Table[Self, C]) { *t = v }
func (t Table[Self, C]) capTypeMarker(C)             {}
func (t Table[Self, C]) TableMetaInfo() TableInfo {
	if t.info == nil {
		return TableInfo{}
	}
	return *t.info
}
func (t Table[Self, C]) TableName() string                                      { return t.info.Name }
func (t Table[Self, C]) Database() string                                       { return t.info.Database }
func (t Table[Self, C]) AliasName() string                                      { return t.info.Alias }
func (t Table[Self, C]) Temporary() bool                                        { return t.info.Temporary }
func (t Table[Self, C]) SourceID() uint64                                       { return t.info.SourceID }
func (t Table[Self, C]) Columns() []ColumnMeta                                  { return append([]ColumnMeta(nil), t.info.Columns...) }
func (t Table[Self, C]) Validate() error                                        { return t.info.Err }
func (t Table[Self, C]) As(alias string) Self                                   { return t.rebind(nextSourceID.Add(1), alias) }
func (t Table[Self, C]) RelationAST() ast.Relation                              { return ast.Relation{SourceID: t.info.SourceID, Database: t.info.Database, Name: t.info.Name, Alias: t.info.Alias} }
func (t Table[Self, C]) CreateDDL(ifNotExists ...bool) (string, error)          { return t.createDDL(false, ifNotExists) }
func (t Table[Self, C]) CreateTemporaryDDL(ifNotExists ...bool) (string, error) { return t.createDDL(true, ifNotExists) }
func (t Table[Self, C]) createDDL(temp bool, ifNotExists []bool) (string, error) {
	if t.info.Err != nil {
		return "", t.info.Err
	}
	if temp && t.info.Database != "" {
		return "", fmt.Errorf("schema.CreateTemporaryDDL: temporary table %q cannot specify database %q", t.info.Name, t.info.Database)
	}
	return renderCreateTable(*t.info, temp || t.info.Temporary, len(ifNotExists) > 0 && ifNotExists[0])
}
func (t Table[Self, C]) DropDDL(ifExists ...bool) (string, error) {
	if t.info.Err != nil {
		return "", t.info.Err
	}
	rc, b := ast.NewRenderContext(ast.ParamInlineLiteral, ""), strings.Builder{}
	b.Grow(48 + len(t.info.Database) + len(t.info.Name))
	writeTableHeader(&b, rc, "DROP", "IF EXISTS ", *t.info, t.info.Temporary, len(ifExists) > 0 && ifExists[0])
	return renderResult(&b, rc.Err)
}
// ModifiedTable carries per-source FINAL and/or SAMPLE modifiers while preserving capability tag C.
type ModifiedTable[C Cap] struct {
	info   TableInfo
	relAST ast.Relation
}
func (m ModifiedTable[C]) capTypeMarker(C)           {}
func (m ModifiedTable[C]) TableMetaInfo() TableInfo  { return m.info }
func (m ModifiedTable[C]) RelationAST() ast.Relation { return m.relAST }
func (m ModifiedTable[C]) Validate() error           { return m.info.Err }
func Final[C FinalizableCap](src TableSource[C]) ModifiedTable[C] {
	r := src.RelationAST()
	r.Final = true
	return ModifiedTable[C]{info: src.TableMetaInfo(), relAST: r}
}
func isFinite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
func Sample[C MergeTreeCap](src TableSource[C], ratio float64, offset ...float64) ModifiedTable[C] {
	info, r := src.TableMetaInfo(), src.RelationAST()
	if !isFinite(ratio) || ratio <= 0 {
		info.Err = cmp.Or(info.Err, fmt.Errorf("schema.Sample: ratio %v must be finite and > 0", ratio))
	}
	if len(offset) > 1 {
		info.Err = cmp.Or(info.Err, fmt.Errorf("schema.Sample: expected at most 1 offset, got %d", len(offset)))
	}
	r.HasSample, r.SampleRatio = true, ratio
	if len(offset) == 1 {
		if !isFinite(offset[0]) || offset[0] < 0 {
			info.Err = cmp.Or(info.Err, fmt.Errorf("schema.Sample: offset %v must be finite and >= 0", offset[0]))
		}
		r.HasOffset, r.SampleOffset = true, offset[0]
	}
	return ModifiedTable[C]{info: info, relAST: r}
}
type tableBinder[Self any, C Cap] interface {
	*Self
	bindTable(Table[Self, C])
}
// Def is the scoped declarative definition receiver passed to schema.Define.
type Def[C Cap] struct {
	sourceID         uint64
	db, name, alias  string
	temporary        bool
	engine           Engine[C]
	cols             []ColumnMeta
	colNames         map[string]struct{}
	orderBy, pk      []ast.Expr
	partBy, sampleBy ast.Expr
	indexes          []IndexDef
	projs            []ProjectionDef
	ttls             []TTLRule
	settings         []SettingKV
	errs             []error
}
func Define[Self any, C Cap, P tableBinder[Self, C]](name string, initFn func(t *Self, d *Def[C])) Self          { return defineTable[Self, C, P]("", name, false, initFn) }
func DefineIn[Self any, C Cap, P tableBinder[Self, C]](db, name string, initFn func(t *Self, d *Def[C])) Self    { return defineTable[Self, C, P](db, name, false, initFn) }
func DefineTemporary[Self any, C Cap, P tableBinder[Self, C]](name string, initFn func(t *Self, d *Def[C])) Self { return defineTable[Self, C, P]("", name, true, initFn) }
func defineTable[Self any, C Cap, P tableBinder[Self, C]](db, name string, temporary bool, initFn func(t *Self, d *Def[C])) Self {
	var rebind func(sourceID uint64, alias string) Self
	rebind = func(sourceID uint64, alias string) Self {
		d := Def[C]{sourceID: sourceID, db: db, name: name, alias: alias, temporary: temporary, cols: make([]ColumnMeta, 0, 8)}
		var tbl Self
		if initFn != nil {
			initFn(&tbl, &d)
		}
		P(&tbl).bindTable(d.build(rebind))
		return tbl
	}
	return rebind(nextSourceID.Add(1), "")
}

func (d *Def[C]) failf(format string, args ...any)                              { d.errs = append(d.errs, fmt.Errorf(format, args...)) }
func (d *Def[C]) colRef(name string, td chtype.TypeDesc, ddlOnly bool) ast.ColRef { return ast.ColRef{SourceID: d.sourceID, Source: cmp.Or(d.alias, d.name), Name: name, Type: td, DDLOnly: ddlOnly} }
func (d *Def[C]) checkIdent(role, name string) bool {
	if err := sqllex.ValidateBacktick(name); err != nil {
		d.failf("schema: invalid %s name %q: %w", role, name, err)
		return false
	}
	return true
}
func (d *Def[C]) hasCol(name string) bool {
	if d.colNames != nil {
		_, ok := d.colNames[name]
		return ok
	}
	for i := range d.cols {
		if d.cols[i].Name == name {
			return true
		}
	}
	return false
}
func (d *Def[C]) addCol(name string, typ cktype.AnyType, role ColumnRole, def ast.Expr, opts []ColOption) chtype.TypeDesc {
	var td chtype.TypeDesc
	if typ == nil || !typ.Valid() {
		d.failf("schema: column %q has empty type", name)
	} else if parsed, err := chtype.Parse(typ.SQL()); err != nil {
		d.failf("schema: column %q: %w", name, err)
	} else {
		td = parsed
	}
	meta := ColumnMeta{Name: name, Type: td, Role: role, DefaultExpr: def, HasDefault: def != nil}
	for _, opt := range opts {
		if opt != nil {
			opt(&meta)
		}
	}
	if !d.checkIdent("column", meta.Name) {
		return td
	}
	if d.hasCol(meta.Name) {
		d.failf("schema: duplicate column %q in table %q", meta.Name, d.name)
		return td
	}
	if d.colNames == nil && len(d.cols) >= 16 {
		d.colNames = make(map[string]struct{}, len(d.cols)+8)
		for i := range d.cols {
			d.colNames[d.cols[i].Name] = struct{}{}
		}
	}
	if d.colNames != nil {
		d.colNames[meta.Name] = struct{}{}
	}
	d.cols = append(d.cols, meta)
	return td
}
func (d *Def[C]) newColBase[T any](name string, typ cktype.Type[T], role ColumnRole, def ast.Expr, opts []ColOption) colBase[T] { return colBase[T]{sourceID: d.sourceID, name: name, typ: typ, desc: d.addCol(name, typ, role, def, opts)} }
func (d *Def[C]) colExpr[T any](b colBase[T], ddlOnly bool) expr.Expr[T]                                                           { return expr.FromAST[T](d.colRef(b.name, b.desc, ddlOnly), b.desc) }
func (d *Def[C]) Col[T any](name string, typ cktype.Type[T], opts ...ColOption) Col[T] {
	b := d.newColBase(name, typ, RoleWritable, nil, opts)
	return Col[T]{Expr: d.colExpr(b, false), b: b}
}
func (d *Def[C]) addComputed[T any](role ColumnRole, name string, typ cktype.Type[T], ex expr.TypedExpr[T], opts []ColOption) ComputedCol[T] {
	b := d.newColBase(name, typ, role, ex.ExprAST(), opts)
	return ComputedCol[T]{Expr: d.colExpr(b, false), b: b, role: role}
}
func (d *Def[C]) Materialized[T any](name string, typ cktype.Type[T], ex expr.TypedExpr[T], opts ...ColOption) ComputedCol[T] { return d.addComputed(RoleMaterialized, name, typ, ex, opts) }
func (d *Def[C]) Alias[T any](name string, typ cktype.Type[T], ex expr.TypedExpr[T], opts ...ColOption) ComputedCol[T]        { return d.addComputed(RoleAlias, name, typ, ex, opts) }
func (d *Def[C]) Ephemeral[T any](name string, typ cktype.Type[T]) EphemeralCol[T]                                             { return EphemeralCol[T]{b: d.newColBase(name, typ, RoleEphemeral, nil, nil)} }
func (d *Def[C]) EphemeralRef[T any](col EphemeralCol[T]) expr.Expr[T] {
	if col.b.sourceID != d.sourceID {
		d.failf("schema: ephemeral column %q does not belong to table %q", col.b.name, d.name)
	}
	return d.colExpr(col.b, true)
}
func (d *Def[C]) Engine(e Engine[C])              { d.engine = e }
func (d *Def[C]) PartitionBy(ex expr.AnyExpr)     { d.partBy = ex.ExprAST() }
func (d *Def[C]) SampleBy(ex expr.AnyExpr)        { d.sampleBy = ex.ExprAST() }
func (d *Def[C]) Index(idx IndexDef)              { d.indexes = append(d.indexes, idx) }
func (d *Def[C]) Projection(p ProjectionDef)      { d.projs = append(d.projs, p) }
func (d *Def[C]) TTL(rules ...TTLRule)            { d.ttls = append(d.ttls, rules...) }
func (d *Def[C]) Settings(kv ...SettingKV)        { d.settings = append(d.settings, kv...) }
func (d *Def[C]) OrderBy(cols ...expr.AnyExpr)    { d.orderBy = appendASTExprs(d.orderBy, cols) }
func (d *Def[C]) PrimaryKey(cols ...expr.AnyExpr) { d.pk = appendASTExprs(d.pk, cols) }

func (d *Def[C]) build[Self any](rebind func(sourceID uint64, alias string) Self) Table[Self, C] {
	d.checkIdent("table", d.name)
	if d.db != "" {
		d.checkIdent("database", d.db)
		if d.temporary {
			d.failf("schema: temporary table %q cannot specify database %q", d.name, d.db)
		}
	}
	if d.engine.err != nil {
		d.errs = append(d.errs, d.engine.err)
	}
	for _, ref := range d.engine.colRefs {
		if ref == nil {
			continue
		}
		if ref.columnSourceID() != d.sourceID {
			d.failf("schema: engine column %q does not belong to table %q", ref.ColumnName(), d.name)
		} else if !d.hasCol(ref.ColumnName()) {
			d.failf("schema: engine column %q not defined on table %q", ref.ColumnName(), d.name)
		}
	}
	for _, p := range d.projs {
		d.validateDDLExprs(p.SelectExprs, true)
		d.validateDDLExprs(p.GroupByExpr, false)
		d.validateDDLExprs(p.OrderByExpr, false)
	}
	return Table[Self, C]{info: &TableInfo{
		SourceID: d.sourceID, Database: d.db, Name: d.name, Alias: d.alias, Temporary: d.temporary,
		EngineSQL: d.engine.sql, Columns: d.cols, OrderBy: d.orderBy, PartitionBy: d.partBy,
		PrimaryKey: d.pk, SampleBy: d.sampleBy, Indexes: d.indexes, Projections: d.projs,
		TTLRules: d.ttls, Settings: d.settings, Err: errors.Join(d.errs...),
	}, rebind: rebind}
}
func (d *Def[C]) validateDDLExprs(exprs []ast.Expr, allowVirtual bool) {
	for _, ex := range exprs {
		ast.Walk(ex, func(n ast.Expr) bool {
			col, ok := n.(ast.ColRef)
			if !ok || (col.Virtual && allowVirtual && col.Name == "_part_offset") {
				return true
			}
			if col.DDLOnly {
				d.failf("schema: EPHEMERAL column %q cannot be referenced in PROJECTION of table %q", col.Name, d.name)
			} else if !d.hasCol(col.Name) {
				d.failf("schema: unknown DDL column %q in table %q", col.Name, d.name)
			}
			return true
		})
	}
}

func write2(b *strings.Builder, s1, s2 string)                                          { b.WriteString(s1); b.WriteString(s2) }
func write3(b *strings.Builder, s1, s2, s3 string)                                      { b.WriteString(s1); b.WriteString(s2); b.WriteString(s3) }
func writeIdentSep(rc *ast.RenderContext, b *strings.Builder, name string, sep byte)    { rc.WriteIdent(b, name); b.WriteByte(sep) }
func writeIf(b *strings.Builder, cond bool, s string) {
	if cond {
		b.WriteString(s)
	}
}
func writeSep(b *strings.Builder, i int, sep string) { writeIf(b, i > 0, sep) }
func renderResult(b *strings.Builder, err error) (string, error) {
	if err != nil {
		return "", err
	}
	return b.String(), nil
}
func writeCodecs(b *strings.Builder, prefix string, codecs []CodecSpec) {
	b.WriteString(prefix)
	for i, cd := range codecs {
		writeSep(b, i, ", ")
		b.WriteString(cd.SQL)
	}
	b.WriteByte(')')
}
func writeTableHeader(b *strings.Builder, rc *ast.RenderContext, verb, cond string, info TableInfo, temporary, withCond bool) {
	b.WriteString(verb)
	writeIf(b, temporary, " TEMPORARY")
	b.WriteString(" TABLE ")
	writeIf(b, withCond, cond)
	if info.Database != "" && !temporary {
		writeIdentSep(rc, b, info.Database, '.')
	}
	rc.WriteIdent(b, info.Name)
}
func writeExprClause(rc *ast.RenderContext, b *strings.Builder, kw string, ex ast.Expr) {
	if ex != nil {
		b.WriteString(kw)
		ex.Render(rc, b)
	}
}
func writeListClause(rc *ast.RenderContext, b *strings.Builder, kw string, exprs []ast.Expr, tuple bool) {
	if len(exprs) == 0 {
		return
	}
	b.WriteString(kw)
	wrap := tuple && len(exprs) > 1
	writeIf(b, wrap, "(")
	ast.RenderExprList(rc, b, ", ", exprs)
	writeIf(b, wrap, ")")
}
func writeItemSep(b *strings.Builder, count *int, prefix string) {
	writeIf(b, *count > 0, ",\n")
	*count++
	b.WriteString(prefix)
}
var colRoleKW = [...]string{RoleMaterialized: " MATERIALIZED ", RoleAlias: " ALIAS "}
func renderCreateTable(info TableInfo, temporary, ifNotExists bool) (string, error) {
	if len(info.Columns) == 0 {
		return "", fmt.Errorf("schema: table %q must declare at least one column", info.Name)
	}
	if !temporary && info.EngineSQL == "" {
		return "", fmt.Errorf("schema: table %q requires an ENGINE", info.Name)
	}
	rc, b := ast.NewRenderContext(ast.ParamInlineLiteral, ""), strings.Builder{}
	rc.UnqualifiedCols = true
	b.Grow(128 + len(info.Columns)*48)
	writeTableHeader(&b, rc, "CREATE", "IF NOT EXISTS ", info, temporary, ifNotExists)
	b.WriteString(" (\n")
	var num [24]byte
	n := 0
	for _, c := range info.Columns {
		writeItemSep(&b, &n, "    ")
		writeIdentSep(rc, &b, c.Name, ' ')
		b.WriteString(c.Type.Format())
		if c.Role == RoleEphemeral {
			b.WriteString(" EPHEMERAL")
		} else if kw := colRoleKW[c.Role]; kw != "" || c.HasDefault {
			writeExprClause(rc, &b, cmp.Or(kw, " DEFAULT "), c.DefaultExpr)
		}
		if len(c.Codecs) > 0 {
			writeCodecs(&b, " CODEC(", c.Codecs)
		}
	}
	for _, idx := range info.Indexes {
		writeItemSep(&b, &n, "    INDEX ")
		writeIdentSep(rc, &b, idx.Name, ' ')
		idx.Expr.Render(rc, &b)
		write3(&b, " TYPE ", idx.TypeName, "(")
		for i, arg := range idx.Args {
			writeSep(&b, i, ", ")
			if arg.Name != "" {
				write2(&b, arg.Name, " = ")
			}
			b.WriteString(arg.Value)
		}
		b.WriteByte(')')
		if idx.Granularity > 0 {
			b.WriteString(" GRANULARITY ")
			b.Write(strconv.AppendUint(num[:0], idx.Granularity, 10))
		}
	}
	for _, p := range info.Projections {
		writeItemSep(&b, &n, "    PROJECTION ")
		rc.WriteIdent(&b, p.Name)
		writeListClause(rc, &b, " (SELECT ", p.SelectExprs, false)
		writeListClause(rc, &b, " GROUP BY ", p.GroupByExpr, false)
		writeListClause(rc, &b, " ORDER BY ", p.OrderByExpr, false)
		b.WriteByte(')')
	}
	b.WriteString("\n)")
	if info.EngineSQL != "" {
		write2(&b, " ENGINE = ", info.EngineSQL)
	}
	writeExprClause(rc, &b, "\nPARTITION BY ", info.PartitionBy)
	writeListClause(rc, &b, "\nPRIMARY KEY ", info.PrimaryKey, true)
	writeListClause(rc, &b, "\nORDER BY ", info.OrderBy, true)
	writeExprClause(rc, &b, "\nSAMPLE BY ", info.SampleBy)
	if len(info.TTLRules) > 0 {
		b.WriteString("\nTTL ")
		for i, r := range info.TTLRules {
			writeSep(&b, i, ", ")
			r.Expr.Render(rc, &b)
			write2(&b, " ", r.Action)
		}
	}
	if len(info.Settings) > 0 {
		b.WriteString("\nSETTINGS ")
		for i, kv := range info.Settings {
			if err := sqllex.ValidateIdentifier(kv.Key); err != nil {
				rc.Fail(fmt.Errorf("schema: invalid table setting key %q: %w", kv.Key, err))
				break
			}
			writeSep(&b, i, ", ")
			write2(&b, kv.Key, " = ")
			switch v := kv.Value.(type) {
			case string:
				b.WriteString(sqllex.QuoteSQLString(v))
			case bool:
				if v {
					b.WriteByte('1')
				} else {
					b.WriteByte('0')
				}
			case int:
				b.Write(strconv.AppendInt(num[:0], int64(v), 10))
			default:
				fmt.Fprint(&b, v)
			}
		}
	}
	return renderResult(&b, rc.Err)
}
