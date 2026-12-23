package ast

import (
	"fmt"
	"math"
	"strings"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

var (
	boolTypeDesc = chtype.MustParse("Bool")
	jsonTypeDesc = chtype.MustParse("JSON")
)

// ErrExpr records a deferred compilation error surfaced cleanly at ToSQL().
type ErrExpr struct {
	Err  error
	Type chtype.TypeDesc
}

func (e ErrExpr) Render(rc *RenderContext, _ *strings.Builder) { rc.Fail(e.Err) }
func (e ErrExpr) TypeDesc() chtype.TypeDesc                    { return e.Type }
func (e ErrExpr) Walk(fn func(Expr) bool)                      { fn(e) }

// ColRef references a bound column on a specific table/relation instance.
type ColRef struct {
	SourceID uint64
	Source   string
	Name     string
	Type     chtype.TypeDesc
	Virtual  bool // e.g. _part_offset
	DDLOnly  bool // e.g. EPHEMERAL column usable only in DDL expressions
}

func (c ColRef) Render(rc *RenderContext, b *strings.Builder) {
	if c.Virtual {
		b.WriteString(c.Name)
		return
	}
	if !rc.UnqualifiedCols && c.Source != "" {
		b.WriteString(rc.QuoteIdent(c.Source))
		b.WriteByte('.')
	}
	b.WriteString(rc.QuoteIdent(c.Name))
}
func (c ColRef) TypeDesc() chtype.TypeDesc { return c.Type }
func (c ColRef) Walk(fn func(Expr) bool)   { fn(c) }

// AliasRef references a named SQL identifier (ARRAY JOIN item, derived alias).
type AliasRef struct {
	Name string
	Type chtype.TypeDesc
}

func (a AliasRef) Render(rc *RenderContext, b *strings.Builder) { b.WriteString(rc.QuoteIdent(a.Name)) }
func (a AliasRef) TypeDesc() chtype.TypeDesc                    { return a.Type }
func (a AliasRef) Walk(fn func(Expr) bool)                      { fn(a) }

// ScalarCTERef references a ClickHouse scalar CTE (`WITH expr AS name`) and carries
// its definition payload for automatic hoisting into the enclosing WITH clause.
type ScalarCTERef struct {
	Name string
	Type chtype.TypeDesc
	Def  any
}

func (s ScalarCTERef) Render(rc *RenderContext, b *strings.Builder) { b.WriteString(rc.QuoteIdent(s.Name)) }
func (s ScalarCTERef) TypeDesc() chtype.TypeDesc                    { return s.Type }
func (s ScalarCTERef) Walk(fn func(Expr) bool)                      { fn(s) }

// LambdaParamRef references an unquoted ClickHouse lambda variable (`e`, `t`).
type LambdaParamRef struct {
	Name string
	Type chtype.TypeDesc
}

func (l LambdaParamRef) Render(rc *RenderContext, b *strings.Builder) {
	if err := sqllex.ValidateIdentifier(l.Name); err != nil {
		rc.Fail(err)
		return
	}
	b.WriteString(l.Name)
}
func (l LambdaParamRef) TypeDesc() chtype.TypeDesc { return l.Type }
func (l LambdaParamRef) Walk(fn func(Expr) bool)   { fn(l) }

// LambdaExpr represents `(p1, p2) -> body`.
type LambdaExpr struct {
	Params []string
	Body   Expr
}

func (l LambdaExpr) Render(rc *RenderContext, b *strings.Builder) {
	for _, p := range l.Params {
		if err := sqllex.ValidateIdentifier(p); err != nil {
			rc.Fail(err)
			return
		}
	}
	if len(l.Params) == 1 {
		b.WriteString(l.Params[0])
	} else {
		b.WriteByte('(')
		b.WriteString(strings.Join(l.Params, ", "))
		b.WriteByte(')')
	}
	b.WriteString(" -> ")
	l.Body.Render(rc, b)
}
func (l LambdaExpr) TypeDesc() chtype.TypeDesc { return l.Body.TypeDesc() }
func (l LambdaExpr) Walk(fn func(Expr) bool) {
	if fn(l) && l.Body != nil {
		l.Body.Walk(fn)
	}
}

// ParamExpr binds a value through RenderContext's unified parameter collector.
type ParamExpr struct {
	Type  chtype.TypeDesc
	Value any
}

func (p ParamExpr) Render(rc *RenderContext, b *strings.Builder) {
	b.WriteString(rc.AddParam(p.Type, p.Value))
}
func (p ParamExpr) TypeDesc() chtype.TypeDesc { return p.Type }
func (p ParamExpr) Walk(fn func(Expr) bool)   { fn(p) }

// LiteralExpr emits an inline ClickHouse SQL literal (DDL, constants, function params).
type LiteralExpr struct {
	Type  chtype.TypeDesc
	Value any
}

func (l LiteralExpr) Render(rc *RenderContext, b *strings.Builder) {
	s, err := chtype.FormatTypedSQLLiteral(l.Type, l.Value)
	if err != nil {
		rc.Fail(err)
		return
	}
	b.WriteString(s)
}
func (l LiteralExpr) TypeDesc() chtype.TypeDesc { return l.Type }
func (l LiteralExpr) Walk(fn func(Expr) bool)   { fn(l) }

// RawTokenExpr emits a fixed internal SQL token (e.g. `*` inside `count(*)`).
type RawTokenExpr struct {
	Token string
	Type  chtype.TypeDesc
}

func (r RawTokenExpr) Render(_ *RenderContext, b *strings.Builder) { b.WriteString(r.Token) }
func (r RawTokenExpr) TypeDesc() chtype.TypeDesc                   { return r.Type }
func (r RawTokenExpr) Walk(fn func(Expr) bool)                     { fn(r) }

// IntervalExpr emits `INTERVAL n UNIT`.
type IntervalExpr struct {
	Value int64
	Unit  cktype.IntervalUnit
}

func (iv IntervalExpr) Render(rc *RenderContext, b *strings.Builder) {
	if !iv.Unit.Valid() {
		rc.Fail(fmt.Errorf("ast: invalid interval unit %v", iv.Unit))
		return
	}
	fmt.Fprintf(b, "INTERVAL %d %s", iv.Value, iv.Unit.String())
}
func (iv IntervalExpr) TypeDesc() chtype.TypeDesc {
	if k, ok := chtype.IntervalKind(iv.Unit); ok {
		if d, err := chtype.Parse(k.String()); err == nil {
			return d
		}
	}
	return chtype.TypeDesc{}
}
func (iv IntervalExpr) Walk(fn func(Expr) bool) { fn(iv) }

// AliasedExpr renders context-sensitively without needing an explicit .Ref() method.
type AliasedExpr struct {
	Inner Expr
	Alias string
}

func (a AliasedExpr) Render(rc *RenderContext, b *strings.Builder) {
	switch rc.AliasMode {
	case AliasEmitDefinition:
		if cte, ok := a.Inner.(ScalarCTERef); ok && cte.Name == a.Alias {
			b.WriteString(rc.QuoteIdent(a.Alias))
			return
		}
		prev := rc.AliasMode
		rc.AliasMode = AliasEmitInner
		a.Inner.Render(rc, b)
		rc.AliasMode = prev
		b.WriteString(" AS ")
		b.WriteString(rc.QuoteIdent(a.Alias))
	case AliasEmitRefIfDeclared:
		if rc.HasAlias(a.Alias) {
			b.WriteString(rc.QuoteIdent(a.Alias))
			return
		}
		a.Inner.Render(rc, b)
	default:
		a.Inner.Render(rc, b)
	}
}
func (a AliasedExpr) TypeDesc() chtype.TypeDesc { return a.Inner.TypeDesc() }
func (a AliasedExpr) Walk(fn func(Expr) bool) {
	if fn(a) && a.Inner != nil {
		a.Inner.Walk(fn)
	}
}

// UnaryExpr emits `op(inner)` or `inner op`.
type UnaryExpr struct {
	Op     string
	Inner  Expr
	Suffix bool
	Type   chtype.TypeDesc
}

func (u UnaryExpr) Render(rc *RenderContext, b *strings.Builder) {
	if u.Suffix {
		u.Inner.Render(rc, b)
		b.WriteByte(' ')
		b.WriteString(u.Op)
		return
	}
	b.WriteString(u.Op)
	b.WriteByte('(')
	u.Inner.Render(rc, b)
	b.WriteByte(')')
}
func (u UnaryExpr) TypeDesc() chtype.TypeDesc { return u.Type }
func (u UnaryExpr) Walk(fn func(Expr) bool) {
	if fn(u) && u.Inner != nil {
		u.Inner.Walk(fn)
	}
}

// BinaryExpr emits `(left op right)` or `left op right`.
type BinaryExpr struct {
	Left   Expr
	Op     string
	Right  Expr
	Type   chtype.TypeDesc
	Parens bool
}

func (e BinaryExpr) Render(rc *RenderContext, b *strings.Builder) {
	if e.Parens {
		b.WriteByte('(')
	}
	e.Left.Render(rc, b)
	b.WriteByte(' ')
	b.WriteString(e.Op)
	b.WriteByte(' ')
	e.Right.Render(rc, b)
	if e.Parens {
		b.WriteByte(')')
	}
}
func (e BinaryExpr) TypeDesc() chtype.TypeDesc { return e.Type }
func (e BinaryExpr) Walk(fn func(Expr) bool) {
	if fn(e) {
		if e.Left != nil {
			e.Left.Walk(fn)
		}
		if e.Right != nil {
			e.Right.Walk(fn)
		}
	}
}

// LogicExpr emits `(e1 AND e2 ...)` or `(e1 OR e2 ...)`.
type LogicExpr struct {
	Op    string
	Items []Expr
}

func (l LogicExpr) Render(rc *RenderContext, b *strings.Builder) {
	if len(l.Items) == 1 {
		l.Items[0].Render(rc, b)
		return
	}
	b.WriteByte('(')
	for i, it := range l.Items {
		if i > 0 {
			b.WriteByte(' ')
			b.WriteString(l.Op)
			b.WriteByte(' ')
		}
		it.Render(rc, b)
	}
	b.WriteByte(')')
}
func (l LogicExpr) TypeDesc() chtype.TypeDesc { return boolTypeDesc }
func (l LogicExpr) Walk(fn func(Expr) bool) {
	if fn(l) {
		for _, it := range l.Items {
			it.Walk(fn)
		}
	}
}

// BetweenExpr emits `target [NOT] BETWEEN low AND high`.
type BetweenExpr struct {
	Target Expr
	Low    Expr
	High   Expr
	Not    bool
}

func (bw BetweenExpr) Render(rc *RenderContext, b *strings.Builder) {
	bw.Target.Render(rc, b)
	if bw.Not {
		b.WriteString(" NOT")
	}
	b.WriteString(" BETWEEN ")
	bw.Low.Render(rc, b)
	b.WriteString(" AND ")
	bw.High.Render(rc, b)
}
func (bw BetweenExpr) TypeDesc() chtype.TypeDesc { return boolTypeDesc }
func (bw BetweenExpr) Walk(fn func(Expr) bool) {
	if fn(bw) {
		bw.Target.Walk(fn)
		bw.Low.Walk(fn)
		bw.High.Walk(fn)
	}
}

// InSubqueryExpr emits `target [GLOBAL] [NOT] IN (subquery)`.
type InSubqueryExpr struct {
	Target   Expr
	Subquery QueryNode
	Global   bool
	Not      bool
	Arity    int
}

func (in InSubqueryExpr) Render(rc *RenderContext, b *strings.Builder) {
	expected := in.Arity
	if expected <= 0 {
		expected = 1
	}
	if in.Subquery == nil {
		rc.Fail(fmt.Errorf("ast: IN subquery is nil"))
		return
	}
	if got := in.Subquery.ProjectionCount(); got != expected {
		rc.Fail(fmt.Errorf("ast: IN subquery projection count %d does not match LHS arity %d", got, expected))
		return
	}
	in.Target.Render(rc, b)
	if in.Global {
		b.WriteString(" GLOBAL")
	}
	if in.Not {
		b.WriteString(" NOT")
	}
	b.WriteString(" IN (")
	in.Subquery.RenderQuery(rc, b)
	b.WriteByte(')')
}
func (in InSubqueryExpr) TypeDesc() chtype.TypeDesc { return boolTypeDesc }
func (in InSubqueryExpr) Walk(fn func(Expr) bool) {
	if fn(in) && in.Target != nil {
		in.Target.Walk(fn)
	}
}

// ScalarSubqueryExpr emits a single-column scalar subquery `(SELECT ...)`.
type ScalarSubqueryExpr struct {
	Subquery QueryNode
	Type     chtype.TypeDesc
}

func (s ScalarSubqueryExpr) Render(rc *RenderContext, b *strings.Builder) {
	if s.Subquery == nil {
		rc.Fail(fmt.Errorf("ast: scalar subquery is nil"))
		return
	}
	if got := s.Subquery.ProjectionCount(); got != 1 {
		rc.Fail(fmt.Errorf("ast: scalar subquery must project exactly 1 column, got %d", got))
		return
	}
	b.WriteByte('(')
	s.Subquery.RenderQuery(rc, b)
	b.WriteByte(')')
}
func (s ScalarSubqueryExpr) TypeDesc() chtype.TypeDesc { return s.Type }
func (s ScalarSubqueryExpr) Walk(fn func(Expr) bool)   { fn(s) }

// FuncExpr emits `name[(params...)](args...)` with optional NULLS modifier, FILTER, and OVER.
type FuncExpr struct {
	Name               string
	Params             []Expr
	Args               []Expr
	Filter             Expr
	NullBehavior       string // "IGNORE NULLS" or "RESPECT NULLS"
	WindowName         string
	WindowSpec         *WindowSpecNode
	Type               chtype.TypeDesc
	NullBarrier        bool // true for ifNull / coalesce / isNull / isNotNull
	UseDeclaredAliases bool // true for grouping(...) so aliased args emit their declared alias
}

func (f FuncExpr) Render(rc *RenderContext, b *strings.Builder) {
	b.WriteString(f.Name)
	if len(f.Params) > 0 {
		b.WriteByte('(')
		for i, p := range f.Params {
			if i > 0 {
				b.WriteString(", ")
			}
			p.Render(rc, b)
		}
		b.WriteByte(')')
	}
	b.WriteByte('(')
	prevAliasMode := rc.AliasMode
	if f.UseDeclaredAliases {
		rc.AliasMode = AliasEmitRefIfDeclared
	}
	for i, a := range f.Args {
		if i > 0 {
			b.WriteString(", ")
		}
		a.Render(rc, b)
	}
	rc.AliasMode = prevAliasMode
	b.WriteByte(')')
	if f.NullBehavior != "" {
		b.WriteByte(' ')
		b.WriteString(f.NullBehavior)
	}
	if f.Filter != nil {
		b.WriteString(" FILTER (WHERE ")
		f.Filter.Render(rc, b)
		b.WriteByte(')')
	}
	if f.WindowName != "" {
		b.WriteString(" OVER ")
		b.WriteString(rc.QuoteIdent(f.WindowName))
	} else if f.WindowSpec != nil {
		b.WriteString(" OVER (")
		f.WindowSpec.Render(rc, b)
		b.WriteByte(')')
	}
}
func (f FuncExpr) TypeDesc() chtype.TypeDesc { return f.Type }
func (f FuncExpr) Walk(fn func(Expr) bool) {
	if !fn(f) {
		return
	}
	for _, p := range f.Params {
		p.Walk(fn)
	}
	for _, a := range f.Args {
		a.Walk(fn)
	}
	if f.Filter != nil {
		f.Filter.Walk(fn)
	}
	if f.WindowSpec != nil {
		f.WindowSpec.walk(fn)
	}
}

// OverExpr wraps an expression with an optional NULLS modifier and OVER window clause.
type OverExpr struct {
	Inner        Expr
	NullBehavior string // "IGNORE NULLS" or "RESPECT NULLS"
	WindowName   string
	WindowSpec   *WindowSpecNode
	Type         chtype.TypeDesc
}

func (o OverExpr) Render(rc *RenderContext, b *strings.Builder) {
	if o.Inner == nil {
		rc.Fail(fmt.Errorf("ast: OVER expression has nil inner expression"))
		return
	}
	o.Inner.Render(rc, b)
	if o.NullBehavior != "" {
		b.WriteByte(' ')
		b.WriteString(o.NullBehavior)
	}
	if o.WindowName != "" {
		b.WriteString(" OVER ")
		b.WriteString(rc.QuoteIdent(o.WindowName))
	} else if o.WindowSpec != nil {
		b.WriteString(" OVER (")
		o.WindowSpec.Render(rc, b)
		b.WriteByte(')')
	}
}
func (o OverExpr) TypeDesc() chtype.TypeDesc { return o.Type }
func (o OverExpr) Walk(fn func(Expr) bool) {
	if !fn(o) {
		return
	}
	if o.Inner != nil {
		o.Inner.Walk(fn)
	}
	if o.WindowSpec != nil {
		o.WindowSpec.walk(fn)
	}
}

// CastExpr emits `CAST(inner AS Type)` or `accurateCastOrNull(inner, 'Type')`.
type CastExpr struct {
	Inner  Expr
	Target chtype.TypeDesc
	Try    bool
}

func (c CastExpr) Render(rc *RenderContext, b *strings.Builder) {
	if c.Try {
		b.WriteString("accurateCastOrNull(")
		c.Inner.Render(rc, b)
		b.WriteString(", ")
		b.WriteString(QuoteString(c.Target.Format()))
		b.WriteByte(')')
		return
	}
	b.WriteString("CAST(")
	c.Inner.Render(rc, b)
	b.WriteString(" AS ")
	b.WriteString(c.Target.Format())
	b.WriteByte(')')
}
func (c CastExpr) TypeDesc() chtype.TypeDesc {
	if c.Try {
		return WrapNullableDesc(c.Target)
	}
	return c.Target
}
func (c CastExpr) Walk(fn func(Expr) bool) {
	if fn(c) && c.Inner != nil {
		c.Inner.Walk(fn)
	}
}

// IndexExpr emits `target[key]`.
type IndexExpr struct {
	Target Expr
	Key    Expr
	Type   chtype.TypeDesc
}

func (ix IndexExpr) Render(rc *RenderContext, b *strings.Builder) {
	ix.Target.Render(rc, b)
	b.WriteByte('[')
	ix.Key.Render(rc, b)
	b.WriteByte(']')
}
func (ix IndexExpr) TypeDesc() chtype.TypeDesc { return ix.Type }
func (ix IndexExpr) Walk(fn func(Expr) bool) {
	if fn(ix) {
		ix.Target.Walk(fn)
		ix.Key.Walk(fn)
	}
}

// JSONSubcolExpr emits native ClickHouse JSON path extraction using explicit
// variadic segments: `` `payload`.`attributes`.`http.response.status_code`.:Int64 ``
// or subobject `` `payload`.^`attributes` ``.
type JSONSubcolExpr struct {
	Target     Expr
	Segments   []string
	TargetType chtype.TypeDesc
	Subobject  bool
}

func (j JSONSubcolExpr) Render(rc *RenderContext, b *strings.Builder) {
	formatted, err := sqllex.FormatJSONSegments(j.Segments)
	if err != nil {
		rc.Fail(err)
		return
	}
	j.Target.Render(rc, b)
	if j.Subobject {
		b.WriteString(".^")
		b.WriteString(formatted)
		return
	}
	b.WriteByte('.')
	b.WriteString(formatted)
	if j.TargetType.Valid() {
		b.WriteString(".:")
		if NeedsBackticksInDynamicCast(j.TargetType) {
			q, err := sqllex.QuoteBacktick(j.TargetType.Format())
			if err != nil {
				rc.Fail(err)
				return
			}
			b.WriteString(q)
		} else {
			b.WriteString(j.TargetType.Format())
		}
	}
}
func (j JSONSubcolExpr) TypeDesc() chtype.TypeDesc {
	if j.Subobject {
		return jsonTypeDesc
	}
	return WrapNullableDesc(j.TargetType)
}
func (j JSONSubcolExpr) Walk(fn func(Expr) bool) {
	if fn(j) && j.Target != nil {
		j.Target.Walk(fn)
	}
}

// DynamicExtractExpr emits `col.String` or `` col.`Array(Int64)` `` on Dynamic/Variant.
type DynamicExtractExpr struct {
	Target     Expr
	TargetType chtype.TypeDesc
}

func (d DynamicExtractExpr) Render(rc *RenderContext, b *strings.Builder) {
	d.Target.Render(rc, b)
	b.WriteByte('.')
	if NeedsBackticksInDynamicCast(d.TargetType) {
		q, err := sqllex.QuoteBacktick(d.TargetType.Format())
		if err != nil {
			rc.Fail(err)
			return
		}
		b.WriteString(q)
	} else {
		b.WriteString(d.TargetType.Format())
	}
}
func (d DynamicExtractExpr) TypeDesc() chtype.TypeDesc { return WrapNullableDesc(d.TargetType) }
func (d DynamicExtractExpr) Walk(fn func(Expr) bool) {
	if fn(d) && d.Target != nil {
		d.Target.Walk(fn)
	}
}

// TupleExpr emits `(e1, e2, ...)`.
type TupleExpr struct {
	Items []Expr
}

func (t TupleExpr) Render(rc *RenderContext, b *strings.Builder) {
	b.WriteByte('(')
	for i, it := range t.Items {
		if i > 0 {
			b.WriteString(", ")
		}
		it.Render(rc, b)
	}
	b.WriteByte(')')
}
func (t TupleExpr) TypeDesc() chtype.TypeDesc {
	parts := make([]string, len(t.Items))
	for i, it := range t.Items {
		d := it.TypeDesc()
		if !d.Valid() {
			return chtype.TypeDesc{}
		}
		parts[i] = d.Format()
	}
	desc, err := chtype.Parse(fmt.Sprintf("Tuple(%s)", strings.Join(parts, ", ")))
	if err != nil {
		return chtype.TypeDesc{}
	}
	return desc
}
func (t TupleExpr) Walk(fn func(Expr) bool) {
	if fn(t) {
		for _, it := range t.Items {
			it.Walk(fn)
		}
	}
}

// LiftedNullExpr marks a nullable-side outer-join column as explicitly lifted to Nullable[T].
type LiftedNullExpr struct {
	Inner Expr
	Type  chtype.TypeDesc
}

func (l LiftedNullExpr) Render(rc *RenderContext, b *strings.Builder) { l.Inner.Render(rc, b) }
func (l LiftedNullExpr) TypeDesc() chtype.TypeDesc                    { return l.Type }
func (l LiftedNullExpr) Walk(fn func(Expr) bool)                      { fn(l) }

// FragmentChunk is one piece of a safe cksql.Fragment.
type FragmentChunk struct {
	Raw      string
	Expr     Expr
	Relation *Relation
	Ident    string
	Err      error
}

// FragmentExpr renders a verified cksql fragment directly via RenderContext.
type FragmentExpr struct {
	Chunks []FragmentChunk
	Type   chtype.TypeDesc
}

func (f FragmentExpr) Render(rc *RenderContext, b *strings.Builder) {
	for _, ch := range f.Chunks {
		if ch.Err != nil {
			rc.Fail(ch.Err)
			return
		}
		switch {
		case ch.Relation != nil:
			ch.Relation.Render(rc, b)
		case ch.Expr != nil:
			ch.Expr.Render(rc, b)
		case ch.Ident != "":
			b.WriteString(rc.QuoteIdent(ch.Ident))
		default:
			b.WriteString(ch.Raw)
		}
	}
}
func (f FragmentExpr) TypeDesc() chtype.TypeDesc { return f.Type }
func (f FragmentExpr) Walk(fn func(Expr) bool) {
	if fn(f) {
		for _, ch := range f.Chunks {
			if ch.Expr != nil {
				ch.Expr.Walk(fn)
			}
		}
	}
}

// CaseBranchNode is one WHEN ... THEN ... branch.
type CaseBranchNode struct {
	When Expr
	Then Expr
}

// CaseExpr emits `CASE [target] WHEN ... THEN ... [ELSE ...] END`.
type CaseExpr struct {
	Target   Expr
	Branches []CaseBranchNode
	Else     Expr
	Type     chtype.TypeDesc
}

func (c CaseExpr) Render(rc *RenderContext, b *strings.Builder) {
	b.WriteString("CASE")
	if c.Target != nil {
		b.WriteByte(' ')
		c.Target.Render(rc, b)
	}
	for _, br := range c.Branches {
		b.WriteString(" WHEN ")
		br.When.Render(rc, b)
		b.WriteString(" THEN ")
		br.Then.Render(rc, b)
	}
	if c.Else != nil {
		b.WriteString(" ELSE ")
		c.Else.Render(rc, b)
	}
	b.WriteString(" END")
}
func (c CaseExpr) TypeDesc() chtype.TypeDesc { return c.Type }
func (c CaseExpr) Walk(fn func(Expr) bool) {
	if !fn(c) {
		return
	}
	if c.Target != nil {
		c.Target.Walk(fn)
	}
	for _, br := range c.Branches {
		br.When.Walk(fn)
		br.Then.Walk(fn)
	}
	if c.Else != nil {
		c.Else.Walk(fn)
	}
}

// FillNode captures ClickHouse `WITH FILL [FROM ...] [TO ...] [STEP ...] [STALENESS ...]`.
type FillNode struct {
	From      Expr
	To        Expr
	Step      Expr
	Staleness Expr
}

// OrderNode captures one ORDER BY item.
type OrderNode struct {
	Expr    Expr
	Desc    bool
	Nulls   string // "FIRST" or "LAST"
	Collate string
	Fill    *FillNode
}

// Render writes the ORDER BY item.
func (o OrderNode) Render(rc *RenderContext, b *strings.Builder) {
	o.Expr.Render(rc, b)
	if o.Desc {
		b.WriteString(" DESC")
	} else {
		b.WriteString(" ASC")
	}
	if o.Nulls != "" {
		b.WriteString(" NULLS ")
		b.WriteString(o.Nulls)
	}
	if o.Collate != "" {
		b.WriteString(" COLLATE ")
		b.WriteString(QuoteString(o.Collate))
	}
	if o.Fill != nil {
		if o.Fill.From != nil && o.Fill.Staleness != nil {
			rc.Fail(fmt.Errorf("ast: WITH FILL STALENESS cannot be used together with WITH FILL FROM in ClickHouse"))
			return
		}
		b.WriteString(" WITH FILL")
		if o.Fill.From != nil {
			b.WriteString(" FROM ")
			o.Fill.From.Render(rc, b)
		}
		if o.Fill.To != nil {
			b.WriteString(" TO ")
			o.Fill.To.Render(rc, b)
		}
		if o.Fill.Step != nil {
			b.WriteString(" STEP ")
			o.Fill.Step.Render(rc, b)
		}
		if o.Fill.Staleness != nil {
			b.WriteString(" STALENESS ")
			o.Fill.Staleness.Render(rc, b)
		}
	}
}

// WindowBoundNode supports UNBOUNDED, CURRENT ROW, numeric N, and INTERVAL/Expr offsets.
type WindowBoundNode struct {
	Kind   string // "UNBOUNDED PRECEDING", "CURRENT ROW", "UNBOUNDED FOLLOWING", "PRECEDING", "FOLLOWING"
	Offset Expr
}

func (wb WindowBoundNode) Render(rc *RenderContext, b *strings.Builder) {
	if wb.Offset != nil {
		wb.Offset.Render(rc, b)
		b.WriteByte(' ')
		b.WriteString(wb.Kind)
		return
	}
	b.WriteString(wb.Kind)
}

// WindowSpecNode represents a ClickHouse window specification inside OVER (...) or WINDOW w AS (...).
type WindowSpecNode struct {
	RefName     string
	PartitionBy []Expr
	OrderBy     []OrderNode
	FrameUnits  string // "ROWS", "RANGE", "GROUPS"
	FrameStart  *WindowBoundNode
	FrameEnd    *WindowBoundNode
}

func (w WindowSpecNode) Render(rc *RenderContext, b *strings.Builder) {
	needSpace := false
	writeSep := func() {
		if needSpace {
			b.WriteByte(' ')
		}
		needSpace = true
	}
	if w.RefName != "" {
		writeSep()
		b.WriteString(rc.QuoteIdent(w.RefName))
	}
	if len(w.PartitionBy) > 0 {
		writeSep()
		b.WriteString("PARTITION BY ")
		for i, p := range w.PartitionBy {
			if i > 0 {
				b.WriteString(", ")
			}
			p.Render(rc, b)
		}
	}
	if len(w.OrderBy) > 0 {
		writeSep()
		b.WriteString("ORDER BY ")
		for i, o := range w.OrderBy {
			if i > 0 {
				b.WriteString(", ")
			}
			o.Render(rc, b)
		}
	}
	if w.FrameUnits != "" && w.FrameStart != nil {
		writeSep()
		b.WriteString(w.FrameUnits)
		if w.FrameEnd != nil {
			b.WriteString(" BETWEEN ")
			w.renderBound(rc, b, w.FrameStart)
			b.WriteString(" AND ")
			w.renderBound(rc, b, w.FrameEnd)
		} else {
			b.WriteByte(' ')
			w.renderBound(rc, b, w.FrameStart)
		}
	}
}

func (w *WindowSpecNode) walk(fn func(Expr) bool) {
	for _, e := range w.PartitionBy {
		if e != nil {
			e.Walk(fn)
		}
	}
	for _, o := range w.OrderBy {
		if o.Expr != nil {
			o.Expr.Walk(fn)
		}
	}
	if w.FrameStart != nil && w.FrameStart.Offset != nil {
		w.FrameStart.Offset.Walk(fn)
	}
	if w.FrameEnd != nil && w.FrameEnd.Offset != nil {
		w.FrameEnd.Offset.Walk(fn)
	}
}

func (w WindowSpecNode) renderBound(rc *RenderContext, b *strings.Builder, bound *WindowBoundNode) {
	if w.FrameUnits == "RANGE" && bound.Offset != nil {
		if iv, ok := bound.Offset.(IntervalExpr); ok {
			n, err := lowerRangeInterval(w.OrderBy, iv)
			if err != nil {
				rc.Fail(err)
				return
			}
			fmt.Fprintf(b, "%d %s", n, bound.Kind)
			return
		}
	}
	bound.Render(rc, b)
}

func lowerRangeInterval(orderBy []OrderNode, iv IntervalExpr) (int64, error) {
	if !iv.Unit.Valid() {
		return 0, fmt.Errorf("ast: invalid interval unit %v", iv.Unit)
	}
	if iv.Value < 0 {
		return 0, fmt.Errorf("ast: RANGE window frame offset must be non-negative, got %d", iv.Value)
	}
	if len(orderBy) != 1 || orderBy[0].Expr == nil {
		return 0, fmt.Errorf("ast: RANGE window frame with INTERVAL offset requires a single temporal ORDER BY expression")
	}
	td := orderBy[0].Expr.TypeDesc()
	if !td.Valid() {
		return 0, fmt.Errorf("ast: RANGE window frame with INTERVAL offset requires a typed temporal ORDER BY expression")
	}
	kind := chtype.UnwrapValueType(td).Kind()
	switch kind {
	case chtype.DateTime, chtype.DateTime32:
		var mult int64
		switch iv.Unit {
		case cktype.Second:
			mult = 1
		case cktype.Minute:
			mult = 60
		case cktype.Hour:
			mult = 3600
		case cktype.Day:
			mult = 86400
		case cktype.Week:
			mult = 604800
		case cktype.Month, cktype.Quarter, cktype.Year:
			return 0, fmt.Errorf("ast: RANGE window frame over %s does not support variable calendar interval unit %s; use Second, Minute, Hour, Day, or Week", kind, iv.Unit)
		case cktype.Nanosecond, cktype.Microsecond, cktype.Millisecond:
			return 0, fmt.Errorf("ast: RANGE window frame over %s does not support subsecond interval unit %s", kind, iv.Unit)
		default:
			return 0, fmt.Errorf("ast: unsupported RANGE window interval unit %s for %s", iv.Unit, kind)
		}
		if iv.Value > math.MaxInt64/mult {
			return 0, fmt.Errorf("ast: RANGE window interval %d %s overflows int64 seconds", iv.Value, iv.Unit)
		}
		return iv.Value * mult, nil
	case chtype.Date, chtype.Date32:
		var mult int64
		switch iv.Unit {
		case cktype.Day:
			mult = 1
		case cktype.Week:
			mult = 7
		default:
			return 0, fmt.Errorf("ast: RANGE window frame over %s only supports Day or Week interval units, got %s", kind, iv.Unit)
		}
		if iv.Value > math.MaxInt64/mult {
			return 0, fmt.Errorf("ast: RANGE window interval %d %s overflows int64 days", iv.Value, iv.Unit)
		}
		return iv.Value * mult, nil
	case chtype.DateTime64:
		return 0, fmt.Errorf("ast: ClickHouse does not implement RANGE OFFSET frames for DateTime64; order by expr.ToDateTime(col) or a numeric epoch expression instead")
	default:
		return 0, fmt.Errorf("ast: RANGE window frame with INTERVAL offset requires Date, Date32, or DateTime ORDER BY expression, got %s", kind)
	}
}
