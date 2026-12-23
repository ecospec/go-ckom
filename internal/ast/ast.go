// Package ast defines the immutable SQL IR and context-aware renderer shared
// across expr, schema, query, cksql, and ckadmin with zero transport dependencies.
package ast

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"

	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

// ParamDialect controls how bound parameters are emitted in compiled SQL.
type ParamDialect uint8

const (
	ParamClickHouseNative ParamDialect = iota + 1 // {ckp_N:Type} + Native FieldDump text
	ParamClickHouseHTTP                           // {ckp_N:Type} + HTTP TSV-escaped text
	ParamClickHouseNamedStd                       // {ckp_N:Type} + sql.NamedArg compatibility
	ParamPositionalQMark                          // ? + ordered values
	ParamInlineLiteral                            // inlined SQL literals (DDL / diagnostics)
)

// AliasMode controls context-aware rendering of AliasedExpr.
type AliasMode uint8

const (
	AliasEmitInner AliasMode = iota
	AliasEmitDefinition
	AliasEmitRefIfDeclared
)

// BoundParam is one compiled query parameter emitted by the unified collector.
type BoundParam struct {
	Name       string
	Ordinal    int
	Type       chtype.TypeDesc
	Value      any
	HTTPText   string
	NativeText string
}

var defaultParamNames = [33]string{
	"", "ckp_1", "ckp_2", "ckp_3", "ckp_4", "ckp_5", "ckp_6", "ckp_7", "ckp_8", "ckp_9", "ckp_10",
	"ckp_11", "ckp_12", "ckp_13", "ckp_14", "ckp_15", "ckp_16", "ckp_17", "ckp_18", "ckp_19", "ckp_20",
	"ckp_21", "ckp_22", "ckp_23", "ckp_24", "ckp_25", "ckp_26", "ckp_27", "ckp_28", "ckp_29", "ckp_30", "ckp_31", "ckp_32",
}

// RenderContext collects bound parameters, forced settings, active CTEs,
// context-aware alias scopes, and deferred compilation errors.
type RenderContext struct {
	Dialect         ParamDialect
	ParamPrefix     string
	Params          []BoundParam
	ForcedSettings  map[string]any
	ActiveCTEs      map[string]struct{}
	AliasMode       AliasMode
	DeclaredAliases map[string]struct{}
	UnqualifiedCols bool
	HasRawSQL       bool
	Extra           any
	Err             error
}

// NewRenderContext creates a RenderContext with lazy maps and default Native dialect.
func NewRenderContext(dialect ParamDialect, prefix string) *RenderContext { return &RenderContext{Dialect: cmp.Or(dialect, ParamClickHouseNative), ParamPrefix: cmp.Or(prefix, "ckp_")} }
func (rc *RenderContext) Fail(err error)                                  { rc.Err = cmp.Or(rc.Err, err) }
func (rc *RenderContext) failWrite(b *strings.Builder, err error, fb string) { rc.Fail(err); b.WriteString(fb) }
func (rc *RenderContext) ForceSetting(key string, val any) {
	if rc.ForcedSettings == nil {
		rc.ForcedSettings = make(map[string]any, 2)
	} else if prev, ok := rc.ForcedSettings[key]; ok && prev != val && fmt.Sprint(prev) != fmt.Sprint(val) {
		rc.Fail(fmt.Errorf("ast: conflicting forced setting %q (%v vs %v)", key, prev, val))
		return
	}
	rc.ForcedSettings[key] = val
}
func (rc *RenderContext) SaveAliasScope() func() {
	prevMode, prevAliases := rc.AliasMode, rc.DeclaredAliases
	rc.AliasMode, rc.DeclaredAliases = AliasEmitInner, nil
	return func() { rc.AliasMode, rc.DeclaredAliases = prevMode, prevAliases }
}
func (rc *RenderContext) DeclareAlias(name string) {
	if name == "" {
		return
	}
	if rc.DeclaredAliases == nil {
		rc.DeclaredAliases = make(map[string]struct{}, 4)
	}
	rc.DeclaredAliases[name] = struct{}{}
}
func (rc *RenderContext) HasAlias(name string) bool { _, ok := rc.DeclaredAliases[name]; return ok }

// WriteIdent validates and writes a backtick-quoted SQL identifier directly into b.
func (rc *RenderContext) WriteIdent(b *strings.Builder, name string) {
	if err := sqllex.WriteQuotedIdentifier(b, name); err != nil {
		rc.failWrite(b, err, "`invalid`")
	}
}
func (rc *RenderContext) QuoteIdent(name string) string {
	if q, err := sqllex.QuoteIdentifier(name); err == nil {
		return q
	} else {
		rc.Fail(err)
		return "`invalid`"
	}
}
func QuoteString(s string) string { return sqllex.QuoteSQLString(s) }

// WriteParam binds a typed value and writes its SQL placeholder directly into b.
func (rc *RenderContext) WriteParam(b *strings.Builder, desc chtype.TypeDesc, val any) {
	if desc.Kind() != chtype.Identifier {
		var err error
		if desc, err = chtype.RebindParameterType(desc, val); err != nil {
			rc.failWrite(b, err, "NULL")
			return
		}
	}
	if rc.Dialect == ParamInlineLiteral {
		if desc.Kind() == chtype.Identifier {
			if s, err := chtype.FormatHTTPParam(desc, val); err != nil {
				rc.failWrite(b, err, "`invalid`")
			} else {
				rc.WriteIdent(b, s)
			}
		} else if lit, err := chtype.FormatTypedSQLLiteral(desc, val); err != nil {
			rc.failWrite(b, err, "NULL")
		} else {
			b.WriteString(lit)
		}
		return
	}
	httpText, err := chtype.FormatHTTPParam(desc, val)
	if err != nil {
		rc.failWrite(b, err, "NULL")
		return
	}
	ord, name := len(rc.Params)+1, rc.ParamPrefix
	if name == "ckp_" && ord < len(defaultParamNames) {
		name = defaultParamNames[ord]
	} else {
		name += strconv.Itoa(ord)
	}
	rc.Params = append(rc.Params, BoundParam{Name: name, Ordinal: ord, Type: desc, Value: val, HTTPText: httpText, NativeText: sqllex.QuoteNativeFieldDump(httpText)})
	if rc.Dialect == ParamPositionalQMark {
		b.WriteByte('?')
		return
	}
	write3(b, "{", name, ":")
	write2(b, desc.Format(), "}")
}

// AddParam binds a typed value and returns its SQL placeholder.
func (rc *RenderContext) AddParam(desc chtype.TypeDesc, val any) string { var b strings.Builder; rc.WriteParam(&b, desc, val); return b.String() }

// RenderExprList renders exprs separated by sep into b.
func RenderExprList(rc *RenderContext, b *strings.Builder, sep string, exprs []Expr) {
	for i, e := range exprs {
		writeSep(b, i, sep)
		e.Render(rc, b)
	}
}
func walk2(fn func(Expr) bool, a, b Expr) { Walk(a, fn); Walk(b, fn) }
func walkSlice(exprs []Expr, fn func(Expr) bool) {
	for _, e := range exprs {
		Walk(e, fn)
	}
}

// Walk traverses an AST without re-boxing value-receiver Expr nodes onto the heap.
func Walk(e Expr, fn func(Expr) bool) {
	if e == nil || !fn(e) {
		return
	}
	switch n := e.(type) {
	case ColRef, AliasRef, ScalarCTERef, LambdaParamRef, ParamExpr, LiteralExpr, RawTokenExpr, IntervalExpr, ErrExpr, LiftedNullExpr, ScalarSubqueryExpr:
	case AliasedExpr:
		Walk(n.Inner, fn)
	case UnaryExpr:
		Walk(n.Inner, fn)
	case CastExpr:
		Walk(n.Inner, fn)
	case InSubqueryExpr:
		Walk(n.Target, fn)
	case JSONSubcolExpr:
		Walk(n.Target, fn)
	case DynamicExtractExpr:
		Walk(n.Target, fn)
	case LambdaExpr:
		Walk(n.Body, fn)
	case BinaryExpr:
		walk2(fn, n.Left, n.Right)
	case IndexExpr:
		walk2(fn, n.Target, n.Key)
	case BetweenExpr:
		Walk(n.Target, fn)
		walk2(fn, n.Low, n.High)
	case LogicExpr:
		walkSlice(n.Items, fn)
	case TupleExpr:
		walkSlice(n.Items, fn)
	case FuncExpr:
		walkSlice(n.Params, fn)
		walkSlice(n.Args, fn)
		Walk(n.Filter, fn)
		n.WindowSpec.walk(fn)
	case OverExpr:
		Walk(n.Inner, fn)
		n.WindowSpec.walk(fn)
	case FragmentExpr:
		for _, ch := range n.Chunks {
			Walk(ch.Expr, fn)
		}
	case CaseExpr:
		Walk(n.Target, fn)
		for _, br := range n.Branches {
			walk2(fn, br.When, br.Then)
		}
		Walk(n.Else, fn)
	default:
		if w, ok := e.(interface{ WalkChildren(func(Expr) bool) }); ok {
			w.WalkChildren(fn)
		}
	}
}

// WrapNullableDesc wraps desc in Nullable(...) when not already nullable and ClickHouse permits it.
func WrapNullableDesc(desc chtype.TypeDesc) chtype.TypeDesc {
	if desc.Valid() && !chtype.IsNullable(desc) {
		if wrapped, err := chtype.Parse("Nullable(" + desc.Format() + ")"); err == nil {
			return wrapped
		}
	}
	return desc
}
func NeedsBackticksInDynamicCast(desc chtype.TypeDesc) bool { return strings.ContainsAny(desc.Format(), "(), '`.") }

// Expr is the internal AST interface for every SQL expression.
type Expr interface {
	Render(rc *RenderContext, b *strings.Builder)
	TypeDesc() chtype.TypeDesc
}

// RelationSource is implemented by tables, modified tables, CTEs, and subqueries.
type RelationSource interface {
	RelationAST() Relation
}

// QueryNode is implemented by query.Query[C] for subqueries, CTEs, and UNIONs.
type QueryNode interface {
	RenderQuery(rc *RenderContext, b *strings.Builder)
	ProjectionCount() int
}

// Relation describes any FROM or JOIN target.
type Relation struct {
	SourceID      uint64
	Database      string
	Name          string
	Alias         string
	Final         bool
	HasSample     bool
	SampleRatio   float64
	HasOffset     bool
	SampleOffset  float64
	Subquery      QueryNode
	IsCTE         bool
	TableFunction Expr
}
func (r Relation) RefName() string { return cmp.Or(r.Alias, r.Name) }

// Render emits [db.]table [AS alias] [FINAL] [SAMPLE ratio [OFFSET offset]].
func (r Relation) Render(rc *RenderContext, b *strings.Builder) {
	switch {
	case r.Subquery != nil:
		renderQueryParen(rc, b, r.Subquery)
	case r.TableFunction != nil:
		r.TableFunction.Render(rc, b)
	default:
		if r.Database != "" && !r.IsCTE {
			writeIdentDot(rc, b, r.Database)
		}
		rc.WriteIdent(b, r.Name)
	}
	if r.Alias != "" && (r.Subquery != nil || r.TableFunction != nil || r.Alias != r.Name) {
		writeIdentPrefixed(rc, b, " AS ", r.Alias)
	}
	writeIf(b, r.Subquery == nil && r.Final, " FINAL")
	if r.Subquery == nil && r.TableFunction == nil && r.HasSample {
		var num [32]byte
		b.WriteString(" SAMPLE ")
		b.Write(strconv.AppendFloat(num[:0], r.SampleRatio, 'g', -1, 64))
		if r.HasOffset {
			b.WriteString(" OFFSET ")
			b.Write(strconv.AppendFloat(num[:0], r.SampleOffset, 'g', -1, 64))
		}
	}
}
