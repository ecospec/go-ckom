package schema

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

var (
	nextSourceID atomic.Uint64
	uint64Desc   = chtype.MustParse("UInt64")
	float64Desc  = chtype.MustParse("Float64")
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
// ComputedCol[T] (MATERIALIZED / ALIAS) does NOT implement InsertColumn,
// rejecting writes to computed columns at compile time.
type InsertColumn interface {
	ColumnName() string
	TypeDesc() chtype.TypeDesc
	Role() ColumnRole
	columnSourceID() uint64
	insertColMarker()
}

// InsertCol is the typed counterpart to InsertColumn implemented by Col[T] and EphemeralCol[T]
// (and explicitly NOT by ComputedCol[T]), used by columnar writers to bind ColWriter[T].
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

// Assignment binds a writable or ephemeral column to a value, expression, or DEFAULT
// for INSERT or ALTER UPDATE.
type Assignment struct {
	Column  string
	Type    chtype.TypeDesc
	Value   any
	Expr    ast.Expr
	Default bool
}

// Col is a readable and writable ClickHouse table column.
// Embedding expr.Expr[T] promotes universal operators (.Eq, .Gt, .As, .Asc, .Cast).
type Col[T any] struct {
	expr.Expr[T]
	sourceID uint64
	name     string
	typ      cktype.Type[T]
	desc     chtype.TypeDesc
}

func (c Col[T]) ColumnName() string        { return c.name }
func (c Col[T]) columnSourceID() uint64    { return c.sourceID }
func (c Col[T]) Type() cktype.Type[T]      { return c.typ }
func (c Col[T]) TypeDesc() chtype.TypeDesc { return c.desc }
func (c Col[T]) Role() ColumnRole          { return RoleWritable }
func (c Col[T]) insertColMarker()          {}
func (c Col[T]) insertColTypeMarker(T)     {}

// Set creates a typed assignment `col = v` for INSERT VALUES or ALTER UPDATE.
func (c Col[T]) Set(v T) Assignment {
	return Assignment{Column: c.name, Type: c.desc, Value: v}
}

// SetExpr creates a typed expression assignment `col = ex` for ALTER UPDATE.
func (c Col[T]) SetExpr(ex expr.TypedExpr[T]) Assignment {
	if ex == nil {
		return Assignment{Column: c.name, Type: c.desc}
	}
	return Assignment{Column: c.name, Type: c.desc, Expr: ex.ExprAST()}
}

// SetDefault emits DEFAULT for this column in INSERT VALUES or ALTER UPDATE.
func (c Col[T]) SetDefault() Assignment {
	return Assignment{Column: c.name, Type: c.desc, Default: true}
}

// SetOptional maps 3-state cktype.Optional[T] to DEFAULT (Unset), NULL (NullState), or value (Present).
func (c Col[T]) SetOptional(opt cktype.Optional[T]) Assignment {
	switch opt.State() {
	case cktype.Unset:
		return c.SetDefault()
	case cktype.NullState:
		return Assignment{Column: c.name, Type: c.desc, Value: nil}
	default:
		v, _ := opt.Get()
		return c.Set(v)
	}
}

// ComputedCol is a read-only MATERIALIZED or ALIAS column.
// It embeds expr.Expr[T] for SELECT/WHERE, but does NOT implement InsertColumn
// and has no .Set method — rejecting INSERT/UPDATE writes at compile time.
type ComputedCol[T any] struct {
	expr.Expr[T]
	sourceID uint64
	name     string
	typ      cktype.Type[T]
	desc     chtype.TypeDesc
	role     ColumnRole
}

func (c ComputedCol[T]) ColumnName() string        { return c.name }
func (c ComputedCol[T]) columnSourceID() uint64    { return c.sourceID }
func (c ComputedCol[T]) Type() cktype.Type[T]      { return c.typ }
func (c ComputedCol[T]) TypeDesc() chtype.TypeDesc { return c.desc }
func (c ComputedCol[T]) Role() ColumnRole          { return c.role }

// EphemeralCol is a write-only ClickHouse EPHEMERAL column.
// It does NOT embed expr.Expr[T] and does NOT implement expr.AnyExpr or expr.SelectItem,
// rejecting SELECT/WHERE/ORDER BY reads at compile time while allowing INSERT/Batch writes.
type EphemeralCol[T any] struct {
	sourceID uint64
	name     string
	typ      cktype.Type[T]
	desc     chtype.TypeDesc
}

func (c EphemeralCol[T]) ColumnName() string        { return c.name }
func (c EphemeralCol[T]) columnSourceID() uint64    { return c.sourceID }
func (c EphemeralCol[T]) Type() cktype.Type[T]      { return c.typ }
func (c EphemeralCol[T]) TypeDesc() chtype.TypeDesc { return c.desc }
func (c EphemeralCol[T]) Role() ColumnRole          { return RoleEphemeral }
func (c EphemeralCol[T]) insertColMarker()          {}
func (c EphemeralCol[T]) insertColTypeMarker(T)     {}

// Set creates a typed INSERT assignment for an EPHEMERAL column.
func (c EphemeralCol[T]) Set(v T) Assignment {
	return Assignment{Column: c.name, Type: c.desc, Value: v}
}

// SetDefault emits DEFAULT for an EPHEMERAL column in INSERT VALUES.
func (c EphemeralCol[T]) SetDefault() Assignment {
	return Assignment{Column: c.name, Type: c.desc, Default: true}
}

// SetOptional maps 3-state cktype.Optional[T] for an EPHEMERAL column.
func (c EphemeralCol[T]) SetOptional(opt cktype.Optional[T]) Assignment {
	switch opt.State() {
	case cktype.Unset:
		return c.SetDefault()
	case cktype.NullState:
		return Assignment{Column: c.name, Type: c.desc, Value: nil}
	default:
		v, _ := opt.Get()
		return c.Set(v)
	}
}

// PartOffset returns the virtual `_part_offset` column permitted in MergeTree PROJECTIONs.
func PartOffset() expr.Expr[uint64] {
	return expr.FromAST[uint64](ast.ColRef{Name: "_part_offset", Type: uint64Desc, Virtual: true}, uint64Desc)
}

// SampleFactor returns the virtual `_sample_factor` column exposed by SAMPLE queries.
func SampleFactor() expr.Expr[float64] {
	return expr.FromAST[float64](ast.ColRef{Name: "_sample_factor", Type: float64Desc, Virtual: true}, float64Desc)
}

// ColOption configures column-level DDL modifiers (DEFAULT, CODEC).
type ColOption func(*ColumnMeta)

func Default(ex expr.AnyExpr) ColOption {
	return func(m *ColumnMeta) {
		m.DefaultExpr = ex.ExprAST()
		m.HasDefault = true
	}
}

func Codec(codecs ...CodecSpec) ColOption {
	return func(m *ColumnMeta) {
		m.Codecs = append(m.Codecs, codecs...)
	}
}

// CodecSpec represents a ClickHouse column compression codec.
type CodecSpec struct {
	SQL string
}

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
		return CodecSpec{SQL: fmt.Sprintf("ZSTD(%d)", level[0])}
	}
	return CodecSpec{SQL: "ZSTD"}
}

func CustomCodec(name string, args ...string) CodecSpec {
	if len(args) == 0 {
		return CodecSpec{SQL: name}
	}
	return CodecSpec{SQL: fmt.Sprintf("%s(%s)", name, strings.Join(args, ", "))}
}

// IndexArg is either a positional expression or a named `key = value` argument.
type IndexArg struct {
	Name  string
	Value string
}

// IndexDef defines a ClickHouse skip / text / vector_similarity index.
// Granularity == 0 omits the GRANULARITY clause so ClickHouse applies engine defaults.
type IndexDef struct {
	Name        string
	Expr        ast.Expr
	TypeName    string
	Args        []IndexArg
	Granularity uint64
}

// TextIndexConfig configures ClickHouse 26.x native inverted `TYPE text(...)` index.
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
		rc := ast.NewRenderContext(ast.ParamInlineLiteral, "")
		rc.UnqualifiedCols = true
		var b strings.Builder
		cfg.Preprocessor.ExprAST().Render(rc, &b)
		args = append(args, IndexArg{Name: "preprocessor", Value: b.String()})
	}
	return IndexDef{
		Name:        name,
		Expr:        col.ExprAST(),
		TypeName:    "text",
		Args:        args,
		Granularity: cfg.Granularity,
	}
}

// VectorIndexConfig configures ClickHouse `TYPE vector_similarity(...)` index.
type VectorIndexConfig struct {
	Method         string // e.g., "hnsw"
	Metric         string // e.g., "cosineDistance", "L2Distance"
	Dim            uint32
	Quantization   string // e.g., "bf16", "f32", "i8"
	M              uint32
	EfConstruction uint32
	Granularity    uint64 // 0 omits GRANULARITY so ClickHouse applies engine default
}

// VectorIndex builds `INDEX name col TYPE vector_similarity(...) [GRANULARITY n]`.
func VectorIndex(name string, col expr.AnyExpr, cfg VectorIndexConfig) IndexDef {
	method := cfg.Method
	if method == "" {
		method = "hnsw"
	}
	metric := cfg.Metric
	if metric == "" {
		metric = "cosineDistance"
	}
	args := []IndexArg{
		{Value: sqllex.QuoteSQLString(method)},
		{Value: sqllex.QuoteSQLString(metric)},
		{Value: fmt.Sprint(cfg.Dim)},
	}
	if cfg.Quantization != "" {
		args = append(args, IndexArg{Value: sqllex.QuoteSQLString(cfg.Quantization)})
	}
	if cfg.M > 0 {
		args = append(args, IndexArg{Value: fmt.Sprint(cfg.M)})
		if cfg.EfConstruction > 0 {
			args = append(args, IndexArg{Value: fmt.Sprint(cfg.EfConstruction)})
		}
	}
	return IndexDef{
		Name:        name,
		Expr:        col.ExprAST(),
		TypeName:    "vector_similarity",
		Args:        args,
		Granularity: cfg.Granularity,
	}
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

// Projection starts a declarative PROJECTION definition (allows schema.PartOffset()).
func Projection(name string, selectExprs ...expr.AnyExpr) ProjectionDef {
	sel := make([]ast.Expr, len(selectExprs))
	for i, e := range selectExprs {
		sel[i] = e.ExprAST()
	}
	return ProjectionDef{Name: name, SelectExprs: sel}
}

func (p ProjectionDef) OrderBy(cols ...expr.AnyExpr) ProjectionDef {
	ord := make([]ast.Expr, len(cols))
	for i, e := range cols {
		ord[i] = e.ExprAST()
	}
	p.OrderByExpr = ord
	return p
}

func (p ProjectionDef) GroupBy(cols ...expr.AnyExpr) ProjectionDef {
	grp := make([]ast.Expr, len(cols))
	for i, e := range cols {
		grp[i] = e.ExprAST()
	}
	p.GroupByExpr = grp
	return p
}

// TTLRule defines one ClickHouse table TTL action.
type TTLRule struct {
	Expr   ast.Expr
	Action string
}

func TTLDelete(ex expr.AnyExpr) TTLRule { return TTLRule{Expr: ex.ExprAST(), Action: "DELETE"} }

func TTLToVolume(ex expr.AnyExpr, vol string) TTLRule {
	return TTLRule{Expr: ex.ExprAST(), Action: "TO VOLUME " + sqllex.QuoteSQLString(vol)}
}

func TTLToDisk(ex expr.AnyExpr, disk string) TTLRule {
	return TTLRule{Expr: ex.ExprAST(), Action: "TO DISK " + sqllex.QuoteSQLString(disk)}
}

func TTLRecompress(ex expr.AnyExpr, codecs ...CodecSpec) TTLRule {
	parts := make([]string, len(codecs))
	for i, c := range codecs {
		parts[i] = c.SQL
	}
	return TTLRule{Expr: ex.ExprAST(), Action: fmt.Sprintf("RECOMPRESS CODEC(%s)", strings.Join(parts, ", "))}
}

// SettingKV is a table DDL setting key-value pair.
type SettingKV struct {
	Key   string
	Value any
}

// Setting constructs a table-level DDL setting key-value pair.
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

// Table is embedded in user-defined Go table structs. It carries zero execution
// state, zero sync.Pool buffers, and supports zero-reflection `.As("alias")`.
type Table[Self any, C Cap] struct {
	info   TableInfo
	rebind func(sourceID uint64, alias string) Self
}

func (t *Table[Self, C]) bindTable(v Table[Self, C]) { *t = v }
func (t Table[Self, C]) capTypeMarker(C)             {}
func (t Table[Self, C]) TableMetaInfo() TableInfo    { return t.info }
func (t Table[Self, C]) TableName() string           { return t.info.Name }
func (t Table[Self, C]) Database() string            { return t.info.Database }
func (t Table[Self, C]) AliasName() string           { return t.info.Alias }
func (t Table[Self, C]) Temporary() bool             { return t.info.Temporary }
func (t Table[Self, C]) SourceID() uint64            { return t.info.SourceID }
func (t Table[Self, C]) Columns() []ColumnMeta       { return append([]ColumnMeta(nil), t.info.Columns...) }
func (t Table[Self, C]) Validate() error             { return t.info.Err }

// As returns a fresh copy of Self with every column field rebound to `alias`
// and a distinct SourceID for self-joins — zero reflection, zero manual rebinding.
func (t Table[Self, C]) As(alias string) Self {
	return t.rebind(nextSourceID.Add(1), alias)
}

// RelationAST exposes the table as an ast.RelationSource for query and cksql.
func (t Table[Self, C]) RelationAST() ast.Relation {
	return ast.Relation{
		SourceID: t.info.SourceID,
		Database: t.info.Database,
		Name:     t.info.Name,
		Alias:    t.info.Alias,
	}
}

// CreateDDL renders the ClickHouse `CREATE [TEMPORARY] TABLE` DDL statement.
func (t Table[Self, C]) CreateDDL(ifNotExists ...bool) (string, error) {
	if t.info.Err != nil {
		return "", t.info.Err
	}
	return renderCreateTable(t.info, t.info.Temporary, len(ifNotExists) > 0 && ifNotExists[0])
}

// CreateTemporaryDDL renders a ClickHouse `CREATE TEMPORARY TABLE` DDL statement.
// Rejects tables declaring a database prefix, as ClickHouse temporary tables are session-scoped.
func (t Table[Self, C]) CreateTemporaryDDL(ifNotExists ...bool) (string, error) {
	if t.info.Err != nil {
		return "", t.info.Err
	}
	if t.info.Database != "" {
		return "", fmt.Errorf("schema.CreateTemporaryDDL: temporary table %q cannot specify database %q", t.info.Name, t.info.Database)
	}
	return renderCreateTable(t.info, true, len(ifNotExists) > 0 && ifNotExists[0])
}

// DropDDL renders `DROP [TEMPORARY] TABLE [IF EXISTS] [db.]table`.
func (t Table[Self, C]) DropDDL(ifExists ...bool) (string, error) {
	if t.info.Err != nil {
		return "", t.info.Err
	}
	var b strings.Builder
	if t.info.Temporary {
		b.WriteString("DROP TEMPORARY TABLE ")
	} else {
		b.WriteString("DROP TABLE ")
	}
	if len(ifExists) > 0 && ifExists[0] {
		b.WriteString("IF EXISTS ")
	}
	if t.info.Database != "" && !t.info.Temporary {
		qdb, err := sqllex.QuoteBacktick(t.info.Database)
		if err != nil {
			return "", err
		}
		b.WriteString(qdb)
		b.WriteByte('.')
	}
	qname, err := sqllex.QuoteBacktick(t.info.Name)
	if err != nil {
		return "", err
	}
	b.WriteString(qname)
	return b.String(), nil
}

// ModifiedTable carries per-source FINAL and/or SAMPLE modifiers while preserving
// capability tag C and implementing ast.RelationSource (so cksql NEVER strips FINAL/SAMPLE).
type ModifiedTable[C Cap] struct {
	info   TableInfo
	relAST ast.Relation
}

func (m ModifiedTable[C]) capTypeMarker(C)           {}
func (m ModifiedTable[C]) TableMetaInfo() TableInfo  { return m.info }
func (m ModifiedTable[C]) RelationAST() ast.Relation { return m.relAST }
func (m ModifiedTable[C]) Validate() error           { return m.info.Err }

// Final attaches ClickHouse `FINAL` to a FinalizableCap table source (for JOINs and cksql).
func Final[C FinalizableCap](src TableSource[C]) ModifiedTable[C] {
	r := src.RelationAST()
	r.Final = true
	return ModifiedTable[C]{info: src.TableMetaInfo(), relAST: r}
}

// Sample attaches `SAMPLE ratio [OFFSET offset]` to a MergeTreeCap table source.
func Sample[C MergeTreeCap](src TableSource[C], ratio float64, offset ...float64) ModifiedTable[C] {
	info := src.TableMetaInfo()
	r := src.RelationAST()
	if math.IsNaN(ratio) || math.IsInf(ratio, 0) || ratio <= 0 {
		if info.Err == nil {
			info.Err = fmt.Errorf("schema.Sample: ratio %v must be finite and > 0", ratio)
		}
	}
	if len(offset) > 1 {
		if info.Err == nil {
			info.Err = fmt.Errorf("schema.Sample: expected at most 1 offset, got %d", len(offset))
		}
	}
	r.HasSample = true
	r.SampleRatio = ratio
	if len(offset) == 1 {
		if math.IsNaN(offset[0]) || math.IsInf(offset[0], 0) || offset[0] < 0 {
			if info.Err == nil {
				info.Err = fmt.Errorf("schema.Sample: offset %v must be finite and >= 0", offset[0])
			}
		}
		r.HasOffset = true
		r.SampleOffset = offset[0]
	}
	return ModifiedTable[C]{info: info, relAST: r}
}

// tableBinder is satisfied ONLY by *Self when Self embeds schema.Table[Self, C].
// Enforced at compile time with zero reflection — eliminates `p.Table = d.Build()`.
type tableBinder[Self any, C Cap] interface {
	*Self
	bindTable(Table[Self, C])
}

// Def is the scoped declarative definition receiver passed to schema.Define.
// Go 1.27 concrete generic methods (.Col, .Materialized, .Alias, .Ephemeral)
// infer T directly from cktype.Type[T].
type Def[C Cap] struct {
	sourceID  uint64
	db        string
	name      string
	alias     string
	temporary bool
	engine    Engine[C]
	hasEngine bool
	cols      []ColumnMeta
	colNames  map[string]struct{}
	orderBy   []ast.Expr
	partBy    ast.Expr
	pk        []ast.Expr
	sampleBy  ast.Expr
	indexes   []IndexDef
	projs     []ProjectionDef
	ttls      []TTLRule
	settings  []SettingKV
	errs      []error
}

// Define declares a struct-grouped table handle in the default database with
// zero reflection and automatic Table embedding binding.
func Define[Self any, C Cap, P tableBinder[Self, C]](name string, initFn func(t *Self, d *Def[C])) Self {
	return defineTable[Self, C, P]("", name, false, initFn)
}

// DefineIn declares a struct-grouped table handle in database `db`.
func DefineIn[Self any, C Cap, P tableBinder[Self, C]](db, name string, initFn func(t *Self, d *Def[C])) Self {
	return defineTable[Self, C, P](db, name, false, initFn)
}

// DefineTemporary declares a session-scoped ClickHouse temporary table handle.
func DefineTemporary[Self any, C Cap, P tableBinder[Self, C]](name string, initFn func(t *Self, d *Def[C])) Self {
	return defineTable[Self, C, P]("", name, true, initFn)
}

func defineTable[Self any, C Cap, P tableBinder[Self, C]](db, name string, temporary bool, initFn func(t *Self, d *Def[C])) Self {
	var rebind func(sourceID uint64, alias string) Self
	rebind = func(sourceID uint64, alias string) Self {
		d := &Def[C]{
			sourceID:  sourceID,
			db:        db,
			name:      name,
			alias:     alias,
			temporary: temporary,
			colNames:  make(map[string]struct{}),
		}
		var tbl Self
		if initFn != nil {
			initFn(&tbl, d)
		}
		built := d.build(rebind)
		P(&tbl).bindTable(built)
		return tbl
	}
	return rebind(nextSourceID.Add(1), "")
}

func (d *Def[C]) refSource() string {
	if d.alias != "" {
		return d.alias
	}
	return d.name
}

func (d *Def[C]) parseColType(name string, typ cktype.AnyType) chtype.TypeDesc {
	if typ == nil || !typ.Valid() {
		d.errs = append(d.errs, fmt.Errorf("schema: column %q has empty type", name))
		return chtype.TypeDesc{}
	}
	td, err := chtype.Parse(typ.SQL())
	if err != nil {
		d.errs = append(d.errs, fmt.Errorf("schema: column %q: %w", name, err))
		return chtype.TypeDesc{}
	}
	return td
}

// Col declares a readable and writable column.
func (d *Def[C]) Col[T any](name string, typ cktype.Type[T], opts ...ColOption) Col[T] {
	td := d.parseColType(name, typ)
	meta := ColumnMeta{Name: name, Type: td, Role: RoleWritable}
	for _, opt := range opts {
		if opt != nil {
			opt(&meta)
		}
	}
	d.registerCol(meta)
	ref := ast.ColRef{SourceID: d.sourceID, Source: d.refSource(), Name: name, Type: td}
	return Col[T]{
		Expr:     expr.FromAST[T](ref, td),
		sourceID: d.sourceID,
		name:     name,
		typ:      typ,
		desc:     td,
	}
}

// Materialized declares a read-only MATERIALIZED computed column.
func (d *Def[C]) Materialized[T any](name string, typ cktype.Type[T], ex expr.TypedExpr[T], opts ...ColOption) ComputedCol[T] {
	td := d.parseColType(name, typ)
	meta := ColumnMeta{Name: name, Type: td, Role: RoleMaterialized, DefaultExpr: ex.ExprAST(), HasDefault: true}
	for _, opt := range opts {
		if opt != nil {
			opt(&meta)
		}
	}
	d.registerCol(meta)
	ref := ast.ColRef{SourceID: d.sourceID, Source: d.refSource(), Name: name, Type: td}
	return ComputedCol[T]{
		Expr:     expr.FromAST[T](ref, td),
		sourceID: d.sourceID,
		name:     name,
		typ:      typ,
		desc:     td,
		role:     RoleMaterialized,
	}
}

// Alias declares a read-only ALIAS computed column.
func (d *Def[C]) Alias[T any](name string, typ cktype.Type[T], ex expr.TypedExpr[T], opts ...ColOption) ComputedCol[T] {
	td := d.parseColType(name, typ)
	meta := ColumnMeta{Name: name, Type: td, Role: RoleAlias, DefaultExpr: ex.ExprAST(), HasDefault: true}
	for _, opt := range opts {
		if opt != nil {
			opt(&meta)
		}
	}
	d.registerCol(meta)
	ref := ast.ColRef{SourceID: d.sourceID, Source: d.refSource(), Name: name, Type: td}
	return ComputedCol[T]{
		Expr:     expr.FromAST[T](ref, td),
		sourceID: d.sourceID,
		name:     name,
		typ:      typ,
		desc:     td,
		role:     RoleAlias,
	}
}

// Ephemeral declares a write-only EPHEMERAL column (cannot be selected or filtered).
func (d *Def[C]) Ephemeral[T any](name string, typ cktype.Type[T]) EphemeralCol[T] {
	td := d.parseColType(name, typ)
	d.registerCol(ColumnMeta{Name: name, Type: td, Role: RoleEphemeral})
	return EphemeralCol[T]{sourceID: d.sourceID, name: name, typ: typ, desc: td}
}

// EphemeralRef creates a DDL-only expression referencing an EPHEMERAL column on this table,
// usable inside Materialized, Alias, and Default expressions and rejected by SELECT/WHERE queries.
func (d *Def[C]) EphemeralRef[T any](col EphemeralCol[T]) expr.Expr[T] {
	if col.sourceID != d.sourceID {
		d.errs = append(d.errs, fmt.Errorf("schema: ephemeral column %q does not belong to table %q", col.name, d.name))
	}
	ref := ast.ColRef{
		SourceID: d.sourceID,
		Source:   d.refSource(),
		Name:     col.name,
		Type:     col.desc,
		DDLOnly:  true,
	}
	return expr.FromAST[T](ref, col.desc)
}

func (d *Def[C]) registerCol(meta ColumnMeta) {
	if _, err := sqllex.QuoteBacktick(meta.Name); err != nil {
		d.errs = append(d.errs, fmt.Errorf("schema: invalid column name %q: %w", meta.Name, err))
		return
	}
	if _, dup := d.colNames[meta.Name]; dup {
		d.errs = append(d.errs, fmt.Errorf("schema: duplicate column %q in table %q", meta.Name, d.name))
		return
	}
	d.colNames[meta.Name] = struct{}{}
	d.cols = append(d.cols, meta)
}

func (d *Def[C]) Engine(e Engine[C]) { d.engine = e; d.hasEngine = true }

func (d *Def[C]) OrderBy(cols ...expr.AnyExpr) {
	for _, c := range cols {
		d.orderBy = append(d.orderBy, c.ExprAST())
	}
}

func (d *Def[C]) PartitionBy(ex expr.AnyExpr) { d.partBy = ex.ExprAST() }

func (d *Def[C]) PrimaryKey(cols ...expr.AnyExpr) {
	for _, c := range cols {
		d.pk = append(d.pk, c.ExprAST())
	}
}

func (d *Def[C]) SampleBy(ex expr.AnyExpr)   { d.sampleBy = ex.ExprAST() }
func (d *Def[C]) Index(idx IndexDef)         { d.indexes = append(d.indexes, idx) }
func (d *Def[C]) Projection(p ProjectionDef) { d.projs = append(d.projs, p) }
func (d *Def[C]) TTL(rules ...TTLRule)       { d.ttls = append(d.ttls, rules...) }
func (d *Def[C]) Settings(kv ...SettingKV)   { d.settings = append(d.settings, kv...) }

func (d *Def[C]) build[Self any](rebind func(sourceID uint64, alias string) Self) Table[Self, C] {
	if _, err := sqllex.QuoteBacktick(d.name); err != nil {
		d.errs = append(d.errs, fmt.Errorf("schema: invalid table name %q: %w", d.name, err))
	}
	if d.db != "" {
		if _, err := sqllex.QuoteBacktick(d.db); err != nil {
			d.errs = append(d.errs, fmt.Errorf("schema: invalid database name %q: %w", d.db, err))
		}
	}
	if d.temporary && d.db != "" {
		d.errs = append(d.errs, fmt.Errorf("schema: temporary table %q cannot specify database %q", d.name, d.db))
	}
	if d.engine.err != nil {
		d.errs = append(d.errs, d.engine.err)
	}
	for _, ref := range d.engine.colRefs {
		if ref == nil {
			continue
		}
		if ref.columnSourceID() != d.sourceID {
			d.errs = append(d.errs, fmt.Errorf("schema: engine column %q does not belong to table %q", ref.ColumnName(), d.name))
			continue
		}
		if _, ok := d.colNames[ref.ColumnName()]; !ok {
			d.errs = append(d.errs, fmt.Errorf("schema: engine column %q not defined on table %q", ref.ColumnName(), d.name))
		}
	}
	for _, p := range d.projs {
		for _, sel := range p.SelectExprs {
			d.validateDDLExpr(sel, true)
		}
		for _, grp := range p.GroupByExpr {
			d.validateDDLExpr(grp, false)
		}
		for _, ord := range p.OrderByExpr {
			d.validateDDLExpr(ord, false)
		}
	}
	var err error
	if len(d.errs) > 0 {
		err = errors.Join(d.errs...)
	}
	return Table[Self, C]{
		info: TableInfo{
			SourceID:    d.sourceID,
			Database:    d.db,
			Name:        d.name,
			Alias:       d.alias,
			Temporary:   d.temporary,
			EngineSQL:   d.engine.sql,
			Columns:     append([]ColumnMeta(nil), d.cols...),
			OrderBy:     append([]ast.Expr(nil), d.orderBy...),
			PartitionBy: d.partBy,
			PrimaryKey:  append([]ast.Expr(nil), d.pk...),
			SampleBy:    d.sampleBy,
			Indexes:     append([]IndexDef(nil), d.indexes...),
			Projections: append([]ProjectionDef(nil), d.projs...),
			TTLRules:    append([]TTLRule(nil), d.ttls...),
			Settings:    append([]SettingKV(nil), d.settings...),
			Err:         err,
		},
		rebind: rebind,
	}
}

func (d *Def[C]) validateDDLExpr(ex ast.Expr, allowVirtual bool) {
	if ex == nil {
		return
	}
	ex.Walk(func(n ast.Expr) bool {
		if col, ok := n.(ast.ColRef); ok {
			if col.DDLOnly {
				d.errs = append(d.errs, fmt.Errorf("schema: EPHEMERAL column %q cannot be referenced in PROJECTION of table %q", col.Name, d.name))
				return true
			}
			if col.Virtual && allowVirtual && col.Name == "_part_offset" {
				return true
			}
			if _, exists := d.colNames[col.Name]; !exists {
				d.errs = append(d.errs, fmt.Errorf("schema: unknown DDL column %q in table %q", col.Name, d.name))
			}
		}
		return true
	})
}

func renderCreateTable(info TableInfo, temporary, ifNotExists bool) (string, error) {
	if len(info.Columns) == 0 {
		return "", fmt.Errorf("schema: table %q must declare at least one column", info.Name)
	}
	if !temporary && info.EngineSQL == "" {
		return "", fmt.Errorf("schema: table %q requires an ENGINE", info.Name)
	}
	rc := ast.NewRenderContext(ast.ParamInlineLiteral, "")
	rc.UnqualifiedCols = true
	var b strings.Builder
	if temporary {
		b.WriteString("CREATE TEMPORARY TABLE ")
	} else {
		b.WriteString("CREATE TABLE ")
	}
	if ifNotExists {
		b.WriteString("IF NOT EXISTS ")
	}
	if info.Database != "" && !temporary {
		b.WriteString(rc.QuoteIdent(info.Database))
		b.WriteByte('.')
	}
	b.WriteString(rc.QuoteIdent(info.Name))
	b.WriteString(" (\n")

	itemCount := 0
	writeComma := func() {
		if itemCount > 0 {
			b.WriteString(",\n")
		}
		itemCount++
	}

	for _, c := range info.Columns {
		writeComma()
		b.WriteString("    ")
		b.WriteString(rc.QuoteIdent(c.Name))
		b.WriteByte(' ')
		b.WriteString(c.Type.Format())
		switch c.Role {
		case RoleMaterialized:
			b.WriteString(" MATERIALIZED ")
			c.DefaultExpr.Render(rc, &b)
		case RoleAlias:
			b.WriteString(" ALIAS ")
			c.DefaultExpr.Render(rc, &b)
		case RoleEphemeral:
			b.WriteString(" EPHEMERAL")
		default:
			if c.HasDefault && c.DefaultExpr != nil {
				b.WriteString(" DEFAULT ")
				c.DefaultExpr.Render(rc, &b)
			}
		}
		if len(c.Codecs) > 0 {
			parts := make([]string, len(c.Codecs))
			for i, cd := range c.Codecs {
				parts[i] = cd.SQL
			}
			b.WriteString(" CODEC(")
			b.WriteString(strings.Join(parts, ", "))
			b.WriteByte(')')
		}
	}

	for _, idx := range info.Indexes {
		writeComma()
		b.WriteString("    INDEX ")
		b.WriteString(rc.QuoteIdent(idx.Name))
		b.WriteByte(' ')
		idx.Expr.Render(rc, &b)
		b.WriteString(" TYPE ")
		b.WriteString(idx.TypeName)
		b.WriteByte('(')
		for i, arg := range idx.Args {
			if i > 0 {
				b.WriteString(", ")
			}
			if arg.Name != "" {
				b.WriteString(arg.Name)
				b.WriteString(" = ")
			}
			b.WriteString(arg.Value)
		}
		b.WriteByte(')')
		if idx.Granularity > 0 {
			fmt.Fprintf(&b, " GRANULARITY %d", idx.Granularity)
		}
	}

	for _, p := range info.Projections {
		writeComma()
		b.WriteString("    PROJECTION ")
		b.WriteString(rc.QuoteIdent(p.Name))
		b.WriteString(" (SELECT ")
		for i, se := range p.SelectExprs {
			if i > 0 {
				b.WriteString(", ")
			}
			se.Render(rc, &b)
		}
		if len(p.GroupByExpr) > 0 {
			b.WriteString(" GROUP BY ")
			for i, g := range p.GroupByExpr {
				if i > 0 {
					b.WriteString(", ")
				}
				g.Render(rc, &b)
			}
		}
		if len(p.OrderByExpr) > 0 {
			b.WriteString(" ORDER BY ")
			for i, o := range p.OrderByExpr {
				if i > 0 {
					b.WriteString(", ")
				}
				o.Render(rc, &b)
			}
		}
		b.WriteByte(')')
	}

	if info.EngineSQL != "" {
		b.WriteString("\n) ENGINE = ")
		b.WriteString(info.EngineSQL)
	} else {
		b.WriteString("\n)")
	}

	if info.PartitionBy != nil {
		b.WriteString("\nPARTITION BY ")
		info.PartitionBy.Render(rc, &b)
	}
	if len(info.PrimaryKey) > 0 {
		b.WriteString("\nPRIMARY KEY ")
		renderExprTuple(rc, &b, info.PrimaryKey)
	}
	if len(info.OrderBy) > 0 {
		b.WriteString("\nORDER BY ")
		renderExprTuple(rc, &b, info.OrderBy)
	}
	if info.SampleBy != nil {
		b.WriteString("\nSAMPLE BY ")
		info.SampleBy.Render(rc, &b)
	}
	if len(info.TTLRules) > 0 {
		b.WriteString("\nTTL ")
		for i, r := range info.TTLRules {
			if i > 0 {
				b.WriteString(", ")
			}
			r.Expr.Render(rc, &b)
			b.WriteByte(' ')
			b.WriteString(r.Action)
		}
	}
	if len(info.Settings) > 0 {
		b.WriteString("\nSETTINGS ")
		for i, kv := range info.Settings {
			if err := sqllex.ValidateIdentifier(kv.Key); err != nil {
				rc.Fail(fmt.Errorf("schema: invalid table setting key %q: %w", kv.Key, err))
				break
			}
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(kv.Key)
			b.WriteString(" = ")
			switch v := kv.Value.(type) {
			case string:
				b.WriteString(sqllex.QuoteSQLString(v))
			case bool:
				if v {
					b.WriteString("1")
				} else {
					b.WriteString("0")
				}
			default:
				fmt.Fprint(&b, v)
			}
		}
	}
	if rc.Err != nil {
		return "", rc.Err
	}
	return b.String(), nil
}

func renderExprTuple(rc *ast.RenderContext, b *strings.Builder, exprs []ast.Expr) {
	if len(exprs) == 1 {
		exprs[0].Render(rc, b)
		return
	}
	b.WriteByte('(')
	for i, e := range exprs {
		if i > 0 {
			b.WriteString(", ")
		}
		e.Render(rc, b)
	}
	b.WriteByte(')')
}
