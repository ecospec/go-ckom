package schema

import (
	"cmp"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

var nextSourceID atomic.Uint64

type ColumnRole uint8

const (
	RoleWritable ColumnRole = iota + 1
	RoleMaterialized
	RoleAlias
	RoleEphemeral
)

type (
	InsertColumn interface {
		ColumnName() string
		TypeDesc() chtype.TypeDesc
		Role() ColumnRole
		columnSourceID() uint64
		insertColMarker()
	}
	InsertCol[T any] interface {
		InsertColumn
		insertColTypeMarker(T)
	}
	ColumnMeta struct {
		Name        string
		Type        chtype.TypeDesc
		Role        ColumnRole
		DefaultExpr ast.Expr
		Codecs      []CodecSpec
		TTLExpr     ast.Expr
		HasDefault  bool
	}
	IndexMeta struct {
		Name        string
		Expr        ast.Expr
		TypeSQL     string
		Granularity uint64
	}
	ProjectionSpec struct {
		Select  []expr.SelectItem
		GroupBy []expr.AnyExpr
		OrderBy []expr.AnyExpr
	}
	ProjectionMeta struct {
		Name    string
		Select  []ast.Expr
		GroupBy []ast.Expr
		OrderBy []ast.Expr
	}
	TTLMeta struct {
		Expr   ast.Expr
		Action string
	}
	Assignment struct {
		Column  string
		Type    chtype.TypeDesc
		Value   any
		Expr    ast.Expr
		Default bool
	}
	Col[T any]          struct{ expr.Expr[T] }
	ComputedCol[T any]  struct{ expr.Expr[T] }
	EphemeralCol[T any] struct{ n *ast.Node }
	ColOption           func(*ColumnMeta)
	CodecSpec           struct{ SQL string }
	SettingKV           struct {
		Key   string
		Value any
	}
	// DDLOptions configures structured CREATE TABLE and DROP TABLE rendering.
	DDLOptions struct {
		Temporary   bool
		Conditional bool
		OnCluster   string
		Sync        bool
	}
	TableSource[C Cap] interface {
		ast.RelationSource
		TableMetaInfo() TableInfo
		capTypeMarker(C)
	}
	TableInfo struct {
		SourceID              uint64
		Database, Name, Alias string
		Temporary             bool
		EngineSQL             string
		Columns               []ColumnMeta
		ColTypes              []chtype.TypeDesc
		Indexes               []IndexMeta
		Projections           []ProjectionMeta
		TTLs                  []TTLMeta
		OrderBy, PrimaryKey   []ast.Expr
		PartitionBy, SampleBy ast.Expr
		Settings              []SettingKV
		Err                   error
	}
	Table[Self any, C Cap] struct {
		info   *TableInfo
		rebind func(sourceID uint64, alias string) Self
	}
	ModifiedTable[C Cap] struct {
		info   TableInfo
		relAST ast.Relation
	}
	tableBinder[Self any, C Cap] interface {
		*Self
		bindTable(Table[Self, C])
	}
	Def[C Cap] struct {
		sourceID         uint64
		colSrc           *ast.ColSource
		db, name, alias  string
		temporary        bool
		engine           Engine[C]
		cols             []ColumnMeta
		colNames         map[string]struct{}
		indexes          []IndexMeta
		projections      []ProjectionMeta
		ttls             []TTLMeta
		orderBy, pk      []ast.Expr
		partBy, sampleBy ast.Expr
		settings         []SettingKV
		errs             []error
	}
)

var (
	DoubleDelta, Delta, LZ4 = CodecSpec{"DoubleDelta"}, CodecSpec{"Delta"}, CodecSpec{"LZ4"}
	colRoleKW               = [...]string{RoleMaterialized: " MATERIALIZED ", RoleAlias: " ALIAS "}
)

func (c Col[T]) ColumnName() string {
	if n := c.ExprAST(); n != nil {
		return n.Name
	}
	return ""
}
func (c Col[T]) columnSourceID() uint64 { return c.ExprAST().ColSourceID() }
func (c Col[T]) Type() cktype.Type[T]   { return cktype.NewType[T](c.TypeDesc().Format()) }
func (c Col[T]) Role() ColumnRole       { return RoleWritable }
func (c Col[T]) insertColMarker()       {}
func (c Col[T]) insertColTypeMarker(T)  {}
func (c Col[T]) Set(v T) Assignment {
	return Assignment{Column: c.ColumnName(), Type: c.TypeDesc(), Value: v}
}
func (c Col[T]) SetExpr(ex expr.TypedExpr[T]) Assignment {
	if ex == nil {
		return Assignment{Column: c.ColumnName(), Type: c.TypeDesc(), Expr: ast.ErrNode(errors.New("schema.SetExpr: nil expression"), c.TypeDesc())}
	}
	return Assignment{Column: c.ColumnName(), Type: c.TypeDesc(), Expr: ex.ExprAST()}
}
func (c Col[T]) SetDefault() Assignment {
	return Assignment{Column: c.ColumnName(), Type: c.TypeDesc(), Default: true}
}

func (c ComputedCol[T]) ColumnName() string {
	if n := c.ExprAST(); n != nil {
		return n.Name
	}
	return ""
}
func (c ComputedCol[T]) columnSourceID() uint64 { return c.ExprAST().ColSourceID() }
func (c ComputedCol[T]) Type() cktype.Type[T]   { return cktype.NewType[T](c.TypeDesc().Format()) }
func (c ComputedCol[T]) Role() ColumnRole       { return ColumnRole(c.ExprAST().ColRole()) }

func (c EphemeralCol[T]) ColumnName() string {
	if c.n != nil {
		return c.n.Name
	}
	return ""
}
func (c EphemeralCol[T]) columnSourceID() uint64    { return c.n.ColSourceID() }
func (c EphemeralCol[T]) TypeDesc() chtype.TypeDesc { return c.n.TypeDesc() }
func (c EphemeralCol[T]) Type() cktype.Type[T]      { return cktype.NewType[T](c.n.TypeDesc().Format()) }
func (c EphemeralCol[T]) Role() ColumnRole          { return RoleEphemeral }
func (c EphemeralCol[T]) insertColMarker()          {}
func (c EphemeralCol[T]) insertColTypeMarker(T)     {}
func (c EphemeralCol[T]) Set(v T) Assignment {
	return Assignment{Column: c.ColumnName(), Type: c.TypeDesc(), Value: v}
}
func (c EphemeralCol[T]) SetDefault() Assignment {
	return Assignment{Column: c.ColumnName(), Type: c.TypeDesc(), Default: true}
}

func Default(ex expr.AnyExpr) ColOption {
	return func(m *ColumnMeta) { m.DefaultExpr, m.HasDefault = ex.ExprAST(), true }
}
func Codec(codecs ...CodecSpec) ColOption {
	return func(m *ColumnMeta) { m.Codecs = append(m.Codecs, codecs...) }
}
func ColTTL(ex expr.AnyExpr) ColOption {
	return func(m *ColumnMeta) {
		if ex != nil {
			m.TTLExpr = ex.ExprAST()
		}
	}
}
func Setting(key string, value any) SettingKV {
	return SettingKV{key, value}
}
func ZSTD(level ...int) CodecSpec {
	if len(level) > 0 {
		return CodecSpec{"ZSTD(" + strconv.Itoa(level[0]) + ")"}
	}
	return CodecSpec{"ZSTD"}
}
func renderInlineUnqualified(ex ast.Expr) (string, error) {
	rb := ast.AcquireRender(ast.ParamInlineLiteral, "")
	defer ast.ReleaseRender(rb)
	rb.RC.UnqualifiedCols = true
	ex.Render(&rb.RC, &rb.B)
	return rb.B.String(), rb.RC.Err
}
func appendASTExprs(dst []ast.Expr, in []expr.AnyExpr) []ast.Expr {
	for _, e := range in {
		dst = append(dst, e.ExprAST())
	}
	return dst
}

func (t *Table[Self, C]) bindTable(v Table[Self, C]) { *t = v }
func (t Table[Self, C]) capTypeMarker(C)             {}
func (t Table[Self, C]) TableMetaPtr() *TableInfo    { return t.info }
func (t Table[Self, C]) TableMetaInfo() TableInfo {
	if t.info == nil {
		return TableInfo{}
	}
	return *t.info
}
func (t Table[Self, C]) TableName() string     { return t.info.Name }
func (t Table[Self, C]) Database() string      { return t.info.Database }
func (t Table[Self, C]) AliasName() string     { return t.info.Alias }
func (t Table[Self, C]) Temporary() bool       { return t.info.Temporary }
func (t Table[Self, C]) SourceID() uint64      { return t.info.SourceID }
func (t Table[Self, C]) Columns() []ColumnMeta { return append([]ColumnMeta(nil), t.info.Columns...) }
func (t Table[Self, C]) Validate() error       { return t.info.Err }
func (t Table[Self, C]) As(alias string) Self  { return t.rebind(0, alias) }
func (t Table[Self, C]) RelationAST() ast.Relation {
	return ast.Relation{SourceID: t.info.SourceID, Database: t.info.Database, Name: t.info.Name, Alias: t.info.Alias, ColTypes: t.info.ColTypes}
}
func (t Table[Self, C]) CreateDDL(ifNotExists ...bool) (string, error) {
	return t.createDDL(false, ifNotExists)
}
func (t Table[Self, C]) CreateTemporaryDDL(ifNotExists ...bool) (string, error) {
	return t.createDDL(true, ifNotExists)
}
func (t Table[Self, C]) createDDL(temp bool, ifNotExists []bool) (string, error) {
	if t.info.Err != nil {
		return "", t.info.Err
	}
	if temp && t.info.Database != "" {
		return "", fmt.Errorf("schema.CreateTemporaryDDL: temporary table %q cannot specify database %q", t.info.Name, t.info.Database)
	}
	return RenderCreateTableDDL(*t.info, DDLOptions{
		Temporary:   temp || t.info.Temporary,
		Conditional: len(ifNotExists) > 0 && ifNotExists[0],
	})
}
func (t Table[Self, C]) DropDDL(ifExists ...bool) (string, error) {
	if t.info.Err != nil {
		return "", t.info.Err
	}
	return RenderDropTableDDL(*t.info, DDLOptions{
		Temporary:   t.info.Temporary,
		Conditional: len(ifExists) > 0 && ifExists[0],
	})
}

func (m ModifiedTable[C]) capTypeMarker(C)           {}
func (m ModifiedTable[C]) TableMetaInfo() TableInfo  { return m.info }
func (m ModifiedTable[C]) RelationAST() ast.Relation { return m.relAST }
func (m ModifiedTable[C]) Validate() error           { return m.info.Err }
func Final[C FinalizableCap](src TableSource[C]) ModifiedTable[C] {
	r := src.RelationAST()
	r.Final = true
	return ModifiedTable[C]{src.TableMetaInfo(), r}
}

func Define[Self any, C Cap, P tableBinder[Self, C]](name string, initFn func(*Self, *Def[C])) Self {
	return defineTable[Self, C, P]("", name, false, initFn)
}
func DefineIn[Self any, C Cap, P tableBinder[Self, C]](db, name string, initFn func(*Self, *Def[C])) Self {
	return defineTable[Self, C, P](db, name, false, initFn)
}
func DefineTemporary[Self any, C Cap, P tableBinder[Self, C]](name string, initFn func(*Self, *Def[C])) Self {
	return defineTable[Self, C, P]("", name, true, initFn)
}
func defineTable[Self any, C Cap, P tableBinder[Self, C]](db, name string, temporary bool, initFn func(*Self, *Def[C])) Self {
	originID := nextSourceID.Add(1)
	var aliasIDs sync.Map
	var rebind func(uint64, string) Self
	rebind = func(sourceID uint64, alias string) Self {
		if sourceID == 0 {
			if alias == "" {
				sourceID = originID
			} else if v, ok := aliasIDs.Load(alias); ok {
				sourceID = v.(uint64)
			} else {
				actual, _ := aliasIDs.LoadOrStore(alias, nextSourceID.Add(1))
				sourceID = actual.(uint64)
			}
		}
		d := Def[C]{
			sourceID: sourceID, colSrc: &ast.ColSource{ID: sourceID, Name: cmp.Or(alias, name)},
			db: db, name: name, alias: alias, temporary: temporary, cols: make([]ColumnMeta, 0, 8),
		}
		var tbl Self
		if initFn != nil {
			initFn(&tbl, &d)
		}
		P(&tbl).bindTable(d.build(rebind))
		return tbl
	}
	return rebind(originID, "")
}

func (d *Def[C]) failf(format string, args ...any) {
	d.errs = append(d.errs, fmt.Errorf(format, args...))
}
func (d *Def[C]) colNode(name string, td chtype.TypeDesc, role ColumnRole, ddlOnly bool) ast.Expr {
	fl := uint8(role) << ast.FlagColRoleOff
	if ddlOnly {
		fl |= ast.FlagColDDLOnly
	}
	return ast.ColNode(d.colSrc, name, td, fl)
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
	if err := sqllex.ValidateBacktick(meta.Name); err != nil {
		d.failf("schema: invalid column %q: %w", meta.Name, err)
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
func (d *Def[C]) Col[T any](name string, typ cktype.Type[T], opts ...ColOption) Col[T] {
	td := d.addCol(name, typ, RoleWritable, nil, opts)
	return Col[T]{expr.FromAST[T](d.colNode(name, td, RoleWritable, false), td)}
}
func (d *Def[C]) addComputed[T any](role ColumnRole, name string, typ cktype.Type[T], ex expr.TypedExpr[T], opts []ColOption) ComputedCol[T] {
	td := d.addCol(name, typ, role, ex.ExprAST(), opts)
	return ComputedCol[T]{expr.FromAST[T](d.colNode(name, td, role, false), td)}
}
func (d *Def[C]) Materialized[T any](name string, typ cktype.Type[T], ex expr.TypedExpr[T], opts ...ColOption) ComputedCol[T] {
	return d.addComputed(RoleMaterialized, name, typ, ex, opts)
}
func (d *Def[C]) Alias[T any](name string, typ cktype.Type[T], ex expr.TypedExpr[T], opts ...ColOption) ComputedCol[T] {
	return d.addComputed(RoleAlias, name, typ, ex, opts)
}
func (d *Def[C]) Ephemeral[T any](name string, typ cktype.Type[T]) EphemeralCol[T] {
	td := d.addCol(name, typ, RoleEphemeral, nil, nil)
	return EphemeralCol[T]{d.colNode(name, td, RoleEphemeral, true)}
}
func (d *Def[C]) EphemeralRef[T any](col EphemeralCol[T]) expr.Expr[T] {
	if col.columnSourceID() != d.sourceID {
		d.failf("schema: ephemeral column %q does not belong to table %q", col.ColumnName(), d.name)
	}
	return expr.FromAST[T](col.n, col.TypeDesc())
}
func (d *Def[C]) Engine(e Engine[C])              { d.engine = e }
func (d *Def[C]) PartitionBy(ex expr.AnyExpr)     { d.partBy = ex.ExprAST() }
func (d *Def[C]) SampleBy(ex expr.AnyExpr)        { d.sampleBy = ex.ExprAST() }
func (d *Def[C]) Settings(kv ...SettingKV)        { d.settings = append(d.settings, kv...) }
func (d *Def[C]) OrderBy(cols ...expr.AnyExpr)    { d.orderBy = appendASTExprs(d.orderBy, cols) }
func (d *Def[C]) PrimaryKey(cols ...expr.AnyExpr) { d.pk = appendASTExprs(d.pk, cols) }

// Index declares a MergeTree data skipping index inside CREATE TABLE.
func (d *Def[C]) Index(name string, ex expr.AnyExpr, indexType string, granularity uint64) {
	if err := sqllex.ValidateIdentifierRole(name, "index"); err != nil {
		d.failf("schema.Index: %w", err)
		return
	}
	if ex == nil || ex.ExprAST() == nil {
		d.failf("schema.Index(%q): expression is required", name)
		return
	}
	cleanType, err := validateDDLClause(indexType, "index type")
	if err != nil {
		d.failf("schema.Index(%q): %w", name, err)
		return
	}
	if granularity == 0 {
		d.failf("schema.Index(%q): granularity must be > 0", name)
		return
	}
	d.indexes = append(d.indexes, IndexMeta{Name: name, Expr: ex.ExprAST(), TypeSQL: cleanType, Granularity: granularity})
}

// Projection declares a MergeTree PROJECTION inside CREATE TABLE.
func (d *Def[C]) Projection(name string, spec ProjectionSpec) {
	if err := sqllex.ValidateIdentifierRole(name, "projection"); err != nil {
		d.failf("schema.Projection: %w", err)
		return
	}
	if len(spec.Select) == 0 {
		d.failf("schema.Projection(%q): at least one SELECT item is required", name)
		return
	}
	sel := make([]ast.Expr, len(spec.Select))
	for i, s := range spec.Select {
		if s == nil || s.ExprAST() == nil {
			d.failf("schema.Projection(%q): nil select item %d", name, i)
			return
		}
		sel[i] = s.ExprAST()
	}
	gb := make([]ast.Expr, len(spec.GroupBy))
	for i, g := range spec.GroupBy {
		if g == nil || g.ExprAST() == nil {
			d.failf("schema.Projection(%q): nil group by item %d", name, i)
			return
		}
		gb[i] = g.ExprAST()
	}
	ob := make([]ast.Expr, len(spec.OrderBy))
	for i, o := range spec.OrderBy {
		if o == nil || o.ExprAST() == nil {
			d.failf("schema.Projection(%q): nil order by item %d", name, i)
			return
		}
		ob[i] = o.ExprAST()
	}
	d.projections = append(d.projections, ProjectionMeta{Name: name, Select: sel, GroupBy: gb, OrderBy: ob})
}

// TTL appends a table-level TTL rule (e.g. DELETE, TO VOLUME 'cold', TO DISK 's3').
// When action is omitted, ClickHouse defaults to DELETE.
func (d *Def[C]) TTL(ex expr.AnyExpr, action ...string) {
	if ex == nil || ex.ExprAST() == nil {
		d.failf("schema.TTL: expression is required")
		return
	}
	if len(action) > 1 {
		d.failf("schema.TTL: at most one action string allowed")
		return
	}
	var act string
	if len(action) == 1 && strings.TrimSpace(action[0]) != "" {
		var err error
		if act, err = validateDDLClause(action[0], "TTL action"); err != nil {
			d.failf("schema.TTL: %w", err)
			return
		}
	}
	d.ttls = append(d.ttls, TTLMeta{Expr: ex.ExprAST(), Action: act})
}

func validateDDLClause(clause, role string) (string, error) {
	clean, err := sqllex.ValidateSingleStatement(clause)
	if err != nil {
		return "", fmt.Errorf("invalid %s: %w", role, err)
	}
	return clean, nil
}

func (d *Def[C]) build[Self any](rebind func(uint64, string) Self) Table[Self, C] {
	if err := sqllex.ValidateBacktick(d.name); err != nil {
		d.failf("schema: invalid table %q: %w", d.name, err)
	}
	if d.db != "" {
		if err := sqllex.ValidateBacktick(d.db); err != nil {
			d.failf("schema: invalid database %q: %w", d.db, err)
		}
		if d.temporary {
			d.failf("schema: temporary table %q cannot specify database %q", d.name, d.db)
		}
	}
	if d.engine.err != nil {
		d.errs = append(d.errs, d.engine.err)
	}
	for _, ref := range d.engine.colRefs {
		if ref != nil && (ref.columnSourceID() != d.sourceID || !d.hasCol(ref.ColumnName())) {
			d.failf("schema: engine column %q does not belong to table %q", ref.ColumnName(), d.name)
		}
	}
	colTypes := make([]chtype.TypeDesc, 0, len(d.cols))
	for _, c := range d.cols {
		if c.Role != RoleEphemeral && c.Type.Valid() {
			colTypes = append(colTypes, c.Type)
		}
	}
	return Table[Self, C]{&TableInfo{
		SourceID: d.sourceID, Database: d.db, Name: d.name, Alias: d.alias, Temporary: d.temporary,
		EngineSQL: d.engine.sql, Columns: d.cols, ColTypes: colTypes, Indexes: d.indexes,
		Projections: d.projections, TTLs: d.ttls, OrderBy: d.orderBy, PartitionBy: d.partBy,
		PrimaryKey: d.pk, SampleBy: d.sampleBy, Settings: d.settings, Err: errors.Join(d.errs...),
	}, rebind}
}

func writeTableHeader(b *strings.Builder, rc *ast.RenderContext, verb, cond string, info TableInfo, opts DDLOptions) {
	b.WriteString(verb)
	if opts.Temporary {
		b.WriteString(" TEMPORARY")
	}
	b.WriteString(" TABLE ")
	if opts.Conditional {
		b.WriteString(cond)
	}
	if info.Database != "" && !opts.Temporary {
		rc.WriteIdent(b, info.Database)
		b.WriteByte('.')
	}
	rc.WriteIdent(b, info.Name)
	if opts.OnCluster != "" {
		b.WriteString(" ON CLUSTER ")
		rc.WriteIdent(b, opts.OnCluster)
	}
}
func writeListClause(rc *ast.RenderContext, b *strings.Builder, kw string, exprs []ast.Expr) {
	if len(exprs) == 0 {
		return
	}
	b.WriteString(kw)
	if len(exprs) > 1 {
		b.WriteByte('(')
		ast.RenderExprList(rc, b, ", ", exprs)
		b.WriteByte(')')
		return
	}
	ast.RenderExprList(rc, b, ", ", exprs)
}

// RenderDropTableDDL renders a structured DROP [TEMPORARY] TABLE statement.
func RenderDropTableDDL(info TableInfo, opts DDLOptions) (string, error) {
	if info.Err != nil {
		return "", info.Err
	}
	opts.Temporary = opts.Temporary || info.Temporary
	if opts.Temporary && opts.OnCluster != "" {
		return "", errors.New("schema: temporary table DDL cannot use ON CLUSTER")
	}
	if info.Name == "" {
		return "", errors.New("schema: table name must not be empty")
	}
	rb := ast.AcquireRender(ast.ParamInlineLiteral, "")
	defer ast.ReleaseRender(rb)
	writeTableHeader(&rb.B, &rb.RC, "DROP", "IF EXISTS ", info, opts)
	if opts.Sync {
		rb.B.WriteString(" SYNC")
	}
	return rb.B.String(), rb.RC.Err
}

// RenderCreateTableDDL renders a structured CREATE [TEMPORARY] TABLE statement.
func RenderCreateTableDDL(info TableInfo, opts DDLOptions) (string, error) {
	if info.Err != nil {
		return "", info.Err
	}
	opts.Temporary = opts.Temporary || info.Temporary
	if opts.Temporary && opts.OnCluster != "" {
		return "", errors.New("schema: temporary table DDL cannot use ON CLUSTER")
	}
	if len(info.Columns) == 0 {
		return "", fmt.Errorf("schema: table %q must declare at least one column", info.Name)
	}
	if !opts.Temporary && info.EngineSQL == "" {
		return "", fmt.Errorf("schema: table %q requires an ENGINE", info.Name)
	}
	rb := ast.AcquireRender(ast.ParamInlineLiteral, "")
	defer ast.ReleaseRender(rb)
	rc, b := &rb.RC, &rb.B
	rc.UnqualifiedCols = true
	writeTableHeader(b, rc, "CREATE", "IF NOT EXISTS ", info, opts)
	b.WriteString(" (\n")
	for i, c := range info.Columns {
		if i > 0 {
			b.WriteString(",\n")
		}
		b.WriteString("    ")
		rc.WriteIdent(b, c.Name)
		b.WriteString(" " + c.Type.Format())
		if c.Role == RoleEphemeral {
			b.WriteString(" EPHEMERAL")
		} else if kw := colRoleKW[c.Role]; (kw != "" || c.HasDefault) && c.DefaultExpr != nil {
			b.WriteString(cmp.Or(kw, " DEFAULT "))
			c.DefaultExpr.Render(rc, b)
		}
		if len(c.Codecs) > 0 {
			b.WriteString(" CODEC(")
			for j, cd := range c.Codecs {
				if j > 0 {
					b.WriteString(", ")
				}
				b.WriteString(cd.SQL)
			}
			b.WriteByte(')')
		}
		if c.TTLExpr != nil {
			b.WriteString(" TTL ")
			c.TTLExpr.Render(rc, b)
		}
	}
	for _, idx := range info.Indexes {
		b.WriteString(",\n    INDEX ")
		rc.WriteIdent(b, idx.Name)
		b.WriteByte(' ')
		idx.Expr.Render(rc, b)
		b.WriteString(" TYPE " + idx.TypeSQL + " GRANULARITY " + strconv.FormatUint(idx.Granularity, 10))
	}
	for _, proj := range info.Projections {
		b.WriteString(",\n    PROJECTION ")
		rc.WriteIdent(b, proj.Name)
		b.WriteString(" (SELECT ")
		prevMode := rc.AliasMode
		rc.AliasMode = ast.AliasEmitDefinition
		ast.RenderExprList(rc, b, ", ", proj.Select)
		rc.AliasMode = prevMode
		if len(proj.GroupBy) > 0 {
			b.WriteString(" GROUP BY ")
			ast.RenderExprList(rc, b, ", ", proj.GroupBy)
		}
		if len(proj.OrderBy) > 0 {
			b.WriteString(" ORDER BY ")
			ast.RenderExprList(rc, b, ", ", proj.OrderBy)
		}
		b.WriteByte(')')
	}
	b.WriteString("\n)")
	if info.EngineSQL != "" {
		b.WriteString(" ENGINE = " + info.EngineSQL)
	}
	if info.PartitionBy != nil {
		b.WriteString("\nPARTITION BY ")
		info.PartitionBy.Render(rc, b)
	}
	writeListClause(rc, b, "\nPRIMARY KEY ", info.PrimaryKey)
	writeListClause(rc, b, "\nORDER BY ", info.OrderBy)
	if info.SampleBy != nil {
		b.WriteString("\nSAMPLE BY ")
		info.SampleBy.Render(rc, b)
	}
	if len(info.TTLs) > 0 {
		b.WriteString("\nTTL ")
		for i, t := range info.TTLs {
			if i > 0 {
				b.WriteString(", ")
			}
			t.Expr.Render(rc, b)
			if t.Action != "" {
				b.WriteByte(' ')
				b.WriteString(t.Action)
			}
		}
	}
	if len(info.Settings) > 0 {
		var num [24]byte
		b.WriteString("\nSETTINGS ")
		for i, kv := range info.Settings {
			if err := sqllex.ValidateIdentifier(kv.Key); err != nil {
				rc.Fail(fmt.Errorf("schema: invalid setting %q: %w", kv.Key, err))
				break
			}
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(kv.Key + " = ")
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
				fmt.Fprint(b, v)
			}
		}
	}
	return b.String(), rc.Err
}
