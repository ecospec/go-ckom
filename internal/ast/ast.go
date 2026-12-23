// Package ast defines the immutable SQL IR and context-aware renderer shared
// across expr, schema, query, cksql, and ckadmin with zero transport dependencies.
package ast

import (
	"fmt"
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

// AliasMode controls context-aware rendering of AliasedExpr so callers never
// need an error-prone explicit .Ref() method.
type AliasMode uint8

const (
	AliasEmitInner         AliasMode = iota // WHERE / subexpressions: emit inner expr only
	AliasEmitDefinition                     // top-level SELECT: emit `inner AS alias`
	AliasEmitRefIfDeclared                  // GROUP BY/HAVING/QUALIFY/ORDER BY/LIMIT BY/INTERPOLATE: emit `alias` if declared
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
	Err             error
}

// NewRenderContext creates a RenderContext with default ClickHouse Native dialect
// and non-reserved "ckp_" parameter prefix.
func NewRenderContext(dialect ParamDialect, prefix string) *RenderContext {
	if dialect == 0 {
		dialect = ParamClickHouseNative
	}
	if prefix == "" {
		prefix = "ckp_"
	}
	return &RenderContext{
		Dialect:         dialect,
		ParamPrefix:     prefix,
		ForcedSettings:  make(map[string]any),
		ActiveCTEs:      make(map[string]struct{}),
		DeclaredAliases: make(map[string]struct{}),
	}
}

// Fail records the first compilation error encountered during rendering.
func (rc *RenderContext) Fail(err error) {
	if rc.Err == nil && err != nil {
		rc.Err = err
	}
}

// ForceSetting registers a semantically required ClickHouse setting (e.g. join_use_nulls = 1).
func (rc *RenderContext) ForceSetting(key string, val any) {
	if prev, ok := rc.ForcedSettings[key]; ok && fmt.Sprint(prev) != fmt.Sprint(val) {
		rc.Fail(fmt.Errorf("ast: conflicting forced setting %q (%v vs %v)", key, prev, val))
		return
	}
	rc.ForcedSettings[key] = val
}

// SaveAliasScope isolates alias rendering across nested subqueries and CTEs.
func (rc *RenderContext) SaveAliasScope() func() {
	prevMode := rc.AliasMode
	prevAliases := rc.DeclaredAliases
	rc.AliasMode = AliasEmitInner
	rc.DeclaredAliases = make(map[string]struct{})
	return func() {
		rc.AliasMode = prevMode
		rc.DeclaredAliases = prevAliases
	}
}

// DeclareAlias registers a SELECT alias name in the active scope.
func (rc *RenderContext) DeclareAlias(name string) {
	if name == "" {
		return
	}
	if rc.DeclaredAliases == nil {
		rc.DeclaredAliases = make(map[string]struct{})
	}
	rc.DeclaredAliases[name] = struct{}{}
}

// HasAlias reports whether name was declared in the current SELECT projection list.
func (rc *RenderContext) HasAlias(name string) bool {
	if rc.DeclaredAliases == nil {
		return false
	}
	_, ok := rc.DeclaredAliases[name]
	return ok
}

// QuoteIdent strictly validates and quotes name using backticks and records an error in rc on invalid input.
func (rc *RenderContext) QuoteIdent(name string) string {
	q, err := sqllex.QuoteIdentifier(name)
	if err != nil {
		rc.Fail(err)
		return "`invalid`"
	}
	return q
}

// QuoteString quotes s as a ClickHouse single-quoted SQL string literal.
func QuoteString(s string) string {
	return "'" + sqllex.EscapeSQLSingleQuoted(s) + "'"
}

// AddParam binds a typed value into the unified collector and returns its SQL placeholder.
func (rc *RenderContext) AddParam(desc chtype.TypeDesc, val any) string {
	rebound := desc
	if desc.Kind() != chtype.Identifier {
		r, err := chtype.RebindParameterType(desc, val)
		if err != nil {
			rc.Fail(err)
			return "NULL"
		}
		rebound = r
	}
	if rc.Dialect == ParamInlineLiteral {
		if rebound.Kind() == chtype.Identifier {
			s, err := chtype.FormatHTTPParam(rebound, val)
			if err != nil {
				rc.Fail(err)
				return "`invalid`"
			}
			return rc.QuoteIdent(s)
		}
		lit, err := chtype.FormatTypedSQLLiteral(rebound, val)
		if err != nil {
			rc.Fail(err)
			return "NULL"
		}
		return lit
	}
	httpText, err := chtype.FormatHTTPParam(rebound, val)
	if err != nil {
		rc.Fail(err)
		return "NULL"
	}
	nativeText, err := chtype.FormatNativeParam(rebound, val)
	if err != nil {
		rc.Fail(err)
		return "NULL"
	}
	ord := len(rc.Params) + 1
	name := fmt.Sprintf("%s%d", rc.ParamPrefix, ord)
	rc.Params = append(rc.Params, BoundParam{
		Name:       name,
		Ordinal:    ord,
		Type:       rebound,
		Value:      val,
		HTTPText:   httpText,
		NativeText: nativeText,
	})
	if rc.Dialect == ParamPositionalQMark {
		return "?"
	}
	return fmt.Sprintf("{%s:%s}", name, rebound.Format())
}

// WrapNullableDesc wraps desc in Nullable(...) when it is not already nullable
// and ClickHouse permits Nullable around that type.
func WrapNullableDesc(desc chtype.TypeDesc) chtype.TypeDesc {
	if !desc.Valid() || chtype.IsNullable(desc) {
		return desc
	}
	wrapped, err := chtype.Parse("Nullable(" + desc.Format() + ")")
	if err != nil {
		return desc
	}
	return wrapped
}

// NeedsBackticksInDynamicCast reports whether ClickHouse's `.:Type` / `.Type`
// syntax requires backticks around desc (compound types with parens/spaces/commas).
func NeedsBackticksInDynamicCast(desc chtype.TypeDesc) bool {
	s := desc.Format()
	return strings.ContainsAny(s, "(), '`.")
}

// Expr is the internal AST interface for every SQL expression.
type Expr interface {
	Render(rc *RenderContext, b *strings.Builder)
	TypeDesc() chtype.TypeDesc
	Walk(fn func(Expr) bool)
}

// RelationSource is implemented by tables, modified tables (FINAL/SAMPLE), CTEs,
// and subqueries so query and cksql render them cleanly with zero reflection.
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

// RefName returns the identifier used to qualify columns from r.
func (r Relation) RefName() string {
	if r.Alias != "" {
		return r.Alias
	}
	return r.Name
}

// Render emits the canonical ClickHouse relation syntax:
// [db.]table [AS alias] [FINAL] [SAMPLE ratio [OFFSET offset]]
func (r Relation) Render(rc *RenderContext, b *strings.Builder) {
	switch {
	case r.Subquery != nil:
		b.WriteByte('(')
		r.Subquery.RenderQuery(rc, b)
		b.WriteByte(')')
		if r.Alias != "" {
			b.WriteString(" AS ")
			b.WriteString(rc.QuoteIdent(r.Alias))
		}
	case r.TableFunction != nil:
		r.TableFunction.Render(rc, b)
		if r.Alias != "" {
			b.WriteString(" AS ")
			b.WriteString(rc.QuoteIdent(r.Alias))
		}
		if r.Final {
			b.WriteString(" FINAL")
		}
	default:
		if r.Database != "" && !r.IsCTE {
			b.WriteString(rc.QuoteIdent(r.Database))
			b.WriteByte('.')
		}
		b.WriteString(rc.QuoteIdent(r.Name))
		if r.Alias != "" && r.Alias != r.Name {
			b.WriteString(" AS ")
			b.WriteString(rc.QuoteIdent(r.Alias))
		}
		if r.Final {
			b.WriteString(" FINAL")
		}
		if r.HasSample {
			fmt.Fprintf(b, " SAMPLE %g", r.SampleRatio)
			if r.HasOffset {
				fmt.Fprintf(b, " OFFSET %g", r.SampleOffset)
			}
		}
	}
}
