package schema

import (
	"cmp"
	"errors"
	"fmt"
	"strconv"
	"strings"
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
		HasDefault  bool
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
func (t Table[Self, C]) As(alias string) Self  { return t.rebind(nextSourceID.Add(1), alias) }
func (t Table[Self, C]) RelationAST() ast.Relation {
	return ast.Relation{SourceID: t.info.SourceID, Database: t.info.Database, Name: t.info.Name, Alias: t.info.Alias}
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
	return renderCreateTable(*t.info, temp || t.info.Temporary, len(ifNotExists) > 0 && ifNotExists[0])
}
func (t Table[Self, C]) DropDDL(ifExists ...bool) (string, error) {
	if t.info.Err != nil {
		return "", t.info.Err
	}
	rb := ast.AcquireRender(ast.ParamInlineLiteral, "")
	defer ast.ReleaseRender(rb)
	writeTableHeader(&rb.B, &rb.RC, "DROP", "IF EXISTS ", *t.info, t.info.Temporary, len(ifExists) > 0 && ifExists[0])
	return rb.B.String(), rb.RC.Err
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
	var rebind func(uint64, string) Self
	rebind = func(sourceID uint64, alias string) Self {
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
	return rebind(nextSourceID.Add(1), "")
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
	return Table[Self, C]{&TableInfo{
		SourceID: d.sourceID, Database: d.db, Name: d.name, Alias: d.alias, Temporary: d.temporary,
		EngineSQL: d.engine.sql, Columns: d.cols, OrderBy: d.orderBy, PartitionBy: d.partBy,
		PrimaryKey: d.pk, SampleBy: d.sampleBy, Settings: d.settings, Err: errors.Join(d.errs...),
	}, rebind}
}

func writeTableHeader(b *strings.Builder, rc *ast.RenderContext, verb, cond string, info TableInfo, temporary, withCond bool) {
	b.WriteString(verb)
	if temporary {
		b.WriteString(" TEMPORARY")
	}
	b.WriteString(" TABLE ")
	if withCond {
		b.WriteString(cond)
	}
	if info.Database != "" && !temporary {
		rc.WriteIdent(b, info.Database)
		b.WriteByte('.')
	}
	rc.WriteIdent(b, info.Name)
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

func renderCreateTable(info TableInfo, temporary, ifNotExists bool) (string, error) {
	if len(info.Columns) == 0 {
		return "", fmt.Errorf("schema: table %q must declare at least one column", info.Name)
	}
	if !temporary && info.EngineSQL == "" {
		return "", fmt.Errorf("schema: table %q requires an ENGINE", info.Name)
	}
	rb := ast.AcquireRender(ast.ParamInlineLiteral, "")
	defer ast.ReleaseRender(rb)
	rc, b := &rb.RC, &rb.B
	rc.UnqualifiedCols = true
	writeTableHeader(b, rc, "CREATE", "IF NOT EXISTS ", info, temporary, ifNotExists)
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
