package ast

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

var boolTypeDesc, jsonTypeDesc = chtype.MustParse("Bool"), chtype.MustParse("JSON")

func write2(b *strings.Builder, s1, s2 string)                                        { b.WriteString(s1); b.WriteString(s2) }
func write3(b *strings.Builder, s1, s2, s3 string)                                    { b.WriteString(s1); b.WriteString(s2); b.WriteString(s3) }
func writeInt(b *strings.Builder, v int64)                                            { var buf [24]byte; b.Write(strconv.AppendInt(buf[:0], v, 10)) }
func writeIdentDot(rc *RenderContext, b *strings.Builder, name string)                { rc.WriteIdent(b, name); b.WriteByte('.') }
func writeIdentPrefixed(rc *RenderContext, b *strings.Builder, pre, name string)      { b.WriteString(pre); rc.WriteIdent(b, name) }
func renderWrap(rc *RenderContext, b *strings.Builder, pre string, e Expr, suf string) { b.WriteString(pre); e.Render(rc, b); b.WriteString(suf) }
func renderListParen(rc *RenderContext, b *strings.Builder, exprs []Expr)             { b.WriteByte('('); RenderExprList(rc, b, ", ", exprs); b.WriteByte(')') }
func renderQueryParen(rc *RenderContext, b *strings.Builder, q QueryNode)             { b.WriteByte('('); q.RenderQuery(rc, b); b.WriteByte(')') }
func writeIf(b *strings.Builder, cond bool, s string) {
	if cond {
		b.WriteString(s)
	}
}
func writeSep(b *strings.Builder, i int, sep string) { writeIf(b, i > 0, sep) }
func writeOpt(b *strings.Builder, pre, val string) {
	if val != "" {
		write2(b, pre, val)
	}
}
func writeRawIdent(rc *RenderContext, b *strings.Builder, name string) bool {
	if err := sqllex.ValidateIdentifier(name); err != nil {
		rc.Fail(err)
		return false
	}
	b.WriteString(name)
	return true
}
func renderOpt(rc *RenderContext, b *strings.Builder, pre string, e Expr) {
	if e != nil {
		b.WriteString(pre)
		e.Render(rc, b)
	}
}
func writeDynamicCastType(rc *RenderContext, b *strings.Builder, td chtype.TypeDesc) {
	s := td.Format()
	if !NeedsBackticksInDynamicCast(td) {
		b.WriteString(s)
		return
	}
	if err := sqllex.WriteQuotedBacktick(b, s); err != nil {
		rc.Fail(err)
	}
}
func renderWindowSuffix(rc *RenderContext, b *strings.Builder, nullBehavior string, filter Expr, winName string, winSpec *WindowSpecNode) {
	writeOpt(b, " ", nullBehavior)
	if filter != nil {
		renderWrap(rc, b, " FILTER (WHERE ", filter, ")")
	}
	if winName != "" {
		writeIdentPrefixed(rc, b, " OVER ", winName)
	} else if winSpec != nil {
		b.WriteString(" OVER (")
		winSpec.Render(rc, b)
		b.WriteByte(')')
	}
}
func checkSubquery(rc *RenderContext, q QueryNode, expected int, kind string) bool {
	if q == nil {
		rc.Fail(fmt.Errorf("ast: %s subquery is nil", kind))
		return false
	}
	if got := q.ProjectionCount(); got != expected {
		rc.Fail(fmt.Errorf("ast: %s subquery projection count %d does not match expected %d", kind, got, expected))
		return false
	}
	return true
}

// ErrExpr records a deferred compilation error surfaced cleanly at ToSQL().
type ErrExpr struct {
	Err  error
	Type chtype.TypeDesc
}
func (e ErrExpr) Render(rc *RenderContext, _ *strings.Builder) { rc.Fail(e.Err) }
func (e ErrExpr) TypeDesc() chtype.TypeDesc                    { return e.Type }
// ColRef references a bound column on a specific table/relation instance.
type ColRef struct {
	SourceID uint64
	Source   string
	Name     string
	Type     chtype.TypeDesc
	Virtual  bool
	DDLOnly  bool
}
func (c ColRef) Render(rc *RenderContext, b *strings.Builder) {
	if c.Virtual {
		b.WriteString(c.Name)
		return
	}
	if !rc.UnqualifiedCols && c.Source != "" {
		writeIdentDot(rc, b, c.Source)
	}
	rc.WriteIdent(b, c.Name)
}
func (c ColRef) TypeDesc() chtype.TypeDesc { return c.Type }
// AliasRef references a named SQL identifier (ARRAY JOIN item, derived alias).
type AliasRef struct {
	Name string
	Type chtype.TypeDesc
}
func (a AliasRef) Render(rc *RenderContext, b *strings.Builder) { rc.WriteIdent(b, a.Name) }
func (a AliasRef) TypeDesc() chtype.TypeDesc                    { return a.Type }
// ScalarCTERef references a ClickHouse scalar CTE (`WITH expr AS name`) and carries
// its definition payload for automatic hoisting into the enclosing WITH clause.
type ScalarCTERef struct {
	Name string
	Type chtype.TypeDesc
	Def  any
}
func (s ScalarCTERef) Render(rc *RenderContext, b *strings.Builder) { rc.WriteIdent(b, s.Name) }
func (s ScalarCTERef) TypeDesc() chtype.TypeDesc                    { return s.Type }
// LambdaParamRef references an unquoted ClickHouse lambda variable (`e`, `t`).
type LambdaParamRef struct {
	Name string
	Type chtype.TypeDesc
}
func (l LambdaParamRef) Render(rc *RenderContext, b *strings.Builder) { writeRawIdent(rc, b, l.Name) }
func (l LambdaParamRef) TypeDesc() chtype.TypeDesc                    { return l.Type }
// LambdaExpr represents `(p1, p2) -> body`.
type LambdaExpr struct {
	Params []string
	Body   Expr
}
func (l LambdaExpr) Render(rc *RenderContext, b *strings.Builder) {
	writeIf(b, len(l.Params) != 1, "(")
	for i, p := range l.Params {
		writeSep(b, i, ", ")
		if !writeRawIdent(rc, b, p) {
			return
		}
	}
	writeIf(b, len(l.Params) != 1, ")")
	renderWrap(rc, b, " -> ", l.Body, "")
}
func (l LambdaExpr) TypeDesc() chtype.TypeDesc { return l.Body.TypeDesc() }
// ParamExpr binds a value through RenderContext's unified parameter collector.
type ParamExpr struct {
	Type  chtype.TypeDesc
	Value any
}
func (p ParamExpr) Render(rc *RenderContext, b *strings.Builder) { rc.WriteParam(b, p.Type, p.Value) }
func (p ParamExpr) TypeDesc() chtype.TypeDesc                    { return p.Type }
// LiteralExpr emits an inline ClickHouse SQL literal (DDL, constants, function params).
type LiteralExpr struct {
	Type  chtype.TypeDesc
	Value any
}
func (l LiteralExpr) Render(rc *RenderContext, b *strings.Builder) {
	if s, err := chtype.FormatTypedSQLLiteral(l.Type, l.Value); err != nil {
		rc.Fail(err)
	} else {
		b.WriteString(s)
	}
}
func (l LiteralExpr) TypeDesc() chtype.TypeDesc { return l.Type }
// RawTokenExpr emits a fixed internal SQL token (e.g. `*` inside `count(*)`).
type RawTokenExpr struct {
	Token string
	Type  chtype.TypeDesc
}
func (r RawTokenExpr) Render(_ *RenderContext, b *strings.Builder) { b.WriteString(r.Token) }
func (r RawTokenExpr) TypeDesc() chtype.TypeDesc                   { return r.Type }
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
	b.WriteString("INTERVAL ")
	writeInt(b, iv.Value)
	write2(b, " ", iv.Unit.String())
}
func (iv IntervalExpr) TypeDesc() chtype.TypeDesc {
	if k, ok := chtype.IntervalKind(iv.Unit); ok {
		d, _ := chtype.Parse(k.String())
		return d
	}
	return chtype.TypeDesc{}
}
// AliasedExpr renders context-sensitively without needing an explicit .Ref() method.
type AliasedExpr struct {
	Inner Expr
	Alias string
}
func (a AliasedExpr) Render(rc *RenderContext, b *strings.Builder) {
	if rc.AliasMode == AliasEmitDefinition {
		if cte, ok := a.Inner.(ScalarCTERef); ok && cte.Name == a.Alias {
			rc.WriteIdent(b, a.Alias)
			return
		}
		rc.AliasMode = AliasEmitInner
		a.Inner.Render(rc, b)
		rc.AliasMode = AliasEmitDefinition
		writeIdentPrefixed(rc, b, " AS ", a.Alias)
		return
	}
	if rc.AliasMode == AliasEmitRefIfDeclared && rc.HasAlias(a.Alias) {
		rc.WriteIdent(b, a.Alias)
		return
	}
	a.Inner.Render(rc, b)
}
func (a AliasedExpr) TypeDesc() chtype.TypeDesc { return a.Inner.TypeDesc() }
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
		write2(b, " ", u.Op)
		return
	}
	b.WriteString(u.Op)
	renderWrap(rc, b, "(", u.Inner, ")")
}
func (u UnaryExpr) TypeDesc() chtype.TypeDesc { return u.Type }
// BinaryExpr emits `(left op right)` or `left op right`.
type BinaryExpr struct {
	Left   Expr
	Op     string
	Right  Expr
	Type   chtype.TypeDesc
	Parens bool
}
func (e BinaryExpr) Render(rc *RenderContext, b *strings.Builder) {
	writeIf(b, e.Parens, "(")
	e.Left.Render(rc, b)
	write3(b, " ", e.Op, " ")
	e.Right.Render(rc, b)
	writeIf(b, e.Parens, ")")
}
func (e BinaryExpr) TypeDesc() chtype.TypeDesc { return e.Type }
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
			write3(b, " ", l.Op, " ")
		}
		it.Render(rc, b)
	}
	b.WriteByte(')')
}
func (l LogicExpr) TypeDesc() chtype.TypeDesc { return boolTypeDesc }
// BetweenExpr emits `target [NOT] BETWEEN low AND high`.
type BetweenExpr struct {
	Target Expr
	Low    Expr
	High   Expr
	Not    bool
}
func (bw BetweenExpr) Render(rc *RenderContext, b *strings.Builder) {
	bw.Target.Render(rc, b)
	writeIf(b, bw.Not, " NOT")
	renderWrap(rc, b, " BETWEEN ", bw.Low, " AND ")
	bw.High.Render(rc, b)
}
func (bw BetweenExpr) TypeDesc() chtype.TypeDesc { return boolTypeDesc }
// InSubqueryExpr emits `target [GLOBAL] [NOT] IN (subquery)`.
type InSubqueryExpr struct {
	Target   Expr
	Subquery QueryNode
	Global   bool
	Not      bool
	Arity    int
}
func (in InSubqueryExpr) Render(rc *RenderContext, b *strings.Builder) {
	if !checkSubquery(rc, in.Subquery, max(in.Arity, 1), "IN") {
		return
	}
	in.Target.Render(rc, b)
	writeIf(b, in.Global, " GLOBAL")
	writeIf(b, in.Not, " NOT")
	b.WriteString(" IN ")
	renderQueryParen(rc, b, in.Subquery)
}
func (in InSubqueryExpr) TypeDesc() chtype.TypeDesc { return boolTypeDesc }
// ScalarSubqueryExpr emits a single-column scalar subquery `(SELECT ...)`.
type ScalarSubqueryExpr struct {
	Subquery QueryNode
	Type     chtype.TypeDesc
}
func (s ScalarSubqueryExpr) Render(rc *RenderContext, b *strings.Builder) {
	if checkSubquery(rc, s.Subquery, 1, "scalar") {
		renderQueryParen(rc, b, s.Subquery)
	}
}
func (s ScalarSubqueryExpr) TypeDesc() chtype.TypeDesc { return s.Type }

// FuncExpr emits `name[(params...)](args...)` with optional NULLS modifier, FILTER, and OVER.
type FuncExpr struct {
	Name               string
	Params             []Expr
	Args               []Expr
	Filter             Expr
	NullBehavior       string
	WindowName         string
	WindowSpec         *WindowSpecNode
	Type               chtype.TypeDesc
	NullBarrier        bool
	UseDeclaredAliases bool
}
func (f FuncExpr) Render(rc *RenderContext, b *strings.Builder) {
	b.WriteString(f.Name)
	if len(f.Params) > 0 {
		renderListParen(rc, b, f.Params)
	}
	prev := rc.AliasMode
	if f.UseDeclaredAliases {
		rc.AliasMode = AliasEmitRefIfDeclared
	}
	renderListParen(rc, b, f.Args)
	rc.AliasMode = prev
	renderWindowSuffix(rc, b, f.NullBehavior, f.Filter, f.WindowName, f.WindowSpec)
}
func (f FuncExpr) TypeDesc() chtype.TypeDesc { return f.Type }
// OverExpr wraps an expression with an optional NULLS modifier and OVER window clause.
type OverExpr struct {
	Inner        Expr
	NullBehavior string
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
	renderWindowSuffix(rc, b, o.NullBehavior, nil, o.WindowName, o.WindowSpec)
}
func (o OverExpr) TypeDesc() chtype.TypeDesc { return o.Type }
// CastExpr emits `CAST(inner AS Type)` or `accurateCastOrNull(inner, 'Type')`.
type CastExpr struct {
	Inner  Expr
	Target chtype.TypeDesc
	Try    bool
}
func (c CastExpr) Render(rc *RenderContext, b *strings.Builder) {
	if c.Try {
		renderWrap(rc, b, "accurateCastOrNull(", c.Inner, ", ")
		write2(b, QuoteString(c.Target.Format()), ")")
		return
	}
	renderWrap(rc, b, "CAST(", c.Inner, " AS ")
	write2(b, c.Target.Format(), ")")
}
func (c CastExpr) TypeDesc() chtype.TypeDesc {
	if c.Try {
		return WrapNullableDesc(c.Target)
	}
	return c.Target
}
// IndexExpr emits `target[key]`.
type IndexExpr struct {
	Target Expr
	Key    Expr
	Type   chtype.TypeDesc
}
func (ix IndexExpr) Render(rc *RenderContext, b *strings.Builder) { ix.Target.Render(rc, b); renderWrap(rc, b, "[", ix.Key, "]") }
func (ix IndexExpr) TypeDesc() chtype.TypeDesc                    { return ix.Type }
// JSONSubcolExpr emits native ClickHouse JSON path extraction using explicit variadic segments.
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
		write2(b, ".^", formatted)
		return
	}
	write2(b, ".", formatted)
	if j.TargetType.Valid() {
		b.WriteString(".:")
		writeDynamicCastType(rc, b, j.TargetType)
	}
}
func (j JSONSubcolExpr) TypeDesc() chtype.TypeDesc {
	if j.Subobject {
		return jsonTypeDesc
	}
	return WrapNullableDesc(j.TargetType)
}
// DynamicExtractExpr emits `col.String` or `` col.`Array(Int64)` `` on Dynamic/Variant.
type DynamicExtractExpr struct {
	Target     Expr
	TargetType chtype.TypeDesc
}
func (d DynamicExtractExpr) Render(rc *RenderContext, b *strings.Builder) { d.Target.Render(rc, b); b.WriteByte('.'); writeDynamicCastType(rc, b, d.TargetType) }
func (d DynamicExtractExpr) TypeDesc() chtype.TypeDesc                    { return WrapNullableDesc(d.TargetType) }
// TupleExpr emits `(e1, e2, ...)`.
type TupleExpr struct {
	Items []Expr
}
func (t TupleExpr) Render(rc *RenderContext, b *strings.Builder) { renderListParen(rc, b, t.Items) }
func (t TupleExpr) TypeDesc() chtype.TypeDesc {
	parts := make([]string, len(t.Items))
	for i, it := range t.Items {
		d := it.TypeDesc()
		if !d.Valid() {
			return chtype.TypeDesc{}
		}
		parts[i] = d.Format()
	}
	desc, _ := chtype.Parse("Tuple(" + strings.Join(parts, ", ") + ")")
	return desc
}
// LiftedNullExpr marks a nullable-side outer-join column as explicitly lifted to Nullable[T].
type LiftedNullExpr struct {
	Inner Expr
	Type  chtype.TypeDesc
}
func (l LiftedNullExpr) Render(rc *RenderContext, b *strings.Builder) { l.Inner.Render(rc, b) }
func (l LiftedNullExpr) TypeDesc() chtype.TypeDesc                    { return l.Type }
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
	rc.HasRawSQL = true
	for _, ch := range f.Chunks {
		switch {
		case ch.Err != nil:
			rc.Fail(ch.Err)
			return
		case ch.Relation != nil:
			ch.Relation.Render(rc, b)
		case ch.Expr != nil:
			ch.Expr.Render(rc, b)
		case ch.Ident != "":
			rc.WriteIdent(b, ch.Ident)
		default:
			b.WriteString(ch.Raw)
		}
	}
}
func (f FragmentExpr) TypeDesc() chtype.TypeDesc { return f.Type }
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
	renderOpt(rc, b, " ", c.Target)
	for _, br := range c.Branches {
		renderWrap(rc, b, " WHEN ", br.When, " THEN ")
		br.Then.Render(rc, b)
	}
	renderOpt(rc, b, " ELSE ", c.Else)
	b.WriteString(" END")
}
func (c CaseExpr) TypeDesc() chtype.TypeDesc { return c.Type }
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
	Nulls   string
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
	writeOpt(b, " NULLS ", o.Nulls)
	if o.Collate != "" {
		write2(b, " COLLATE ", QuoteString(o.Collate))
	}
	if f := o.Fill; f != nil {
		if f.From != nil && f.Staleness != nil {
			rc.Fail(fmt.Errorf("ast: WITH FILL STALENESS cannot be used together with WITH FILL FROM in ClickHouse"))
			return
		}
		b.WriteString(" WITH FILL")
		renderOpt(rc, b, " FROM ", f.From)
		renderOpt(rc, b, " TO ", f.To)
		renderOpt(rc, b, " STEP ", f.Step)
		renderOpt(rc, b, " STALENESS ", f.Staleness)
	}
}
// WindowBoundNode supports UNBOUNDED, CURRENT ROW, numeric N, and INTERVAL/Expr offsets.
type WindowBoundNode struct {
	Kind   string
	Offset Expr
}
func (wb WindowBoundNode) Render(rc *RenderContext, b *strings.Builder) {
	if wb.Offset != nil {
		renderWrap(rc, b, "", wb.Offset, " ")
	}
	b.WriteString(wb.Kind)
}
// WindowSpecNode represents a ClickHouse window specification inside OVER (...) or WINDOW w AS (...).
type WindowSpecNode struct {
	RefName     string
	PartitionBy []Expr
	OrderBy     []OrderNode
	FrameUnits  string
	FrameStart  *WindowBoundNode
	FrameEnd    *WindowBoundNode
}
func (w WindowSpecNode) Render(rc *RenderContext, b *strings.Builder) {
	start := b.Len()
	sep := func(s string) {
		writeIf(b, b.Len() > start, " ")
		b.WriteString(s)
	}
	if w.RefName != "" {
		rc.WriteIdent(b, w.RefName)
	}
	if len(w.PartitionBy) > 0 {
		sep("PARTITION BY ")
		RenderExprList(rc, b, ", ", w.PartitionBy)
	}
	if len(w.OrderBy) > 0 {
		sep("ORDER BY ")
		for i, o := range w.OrderBy {
			writeSep(b, i, ", ")
			o.Render(rc, b)
		}
	}
	if w.FrameUnits != "" && w.FrameStart != nil {
		sep(w.FrameUnits)
		if w.FrameEnd != nil {
			b.WriteString(" BETWEEN ")
			w.renderBound(rc, b, w.FrameStart)
			b.WriteString(" AND ")
			w.renderBound(rc, b, w.FrameEnd)
			return
		}
		b.WriteByte(' ')
		w.renderBound(rc, b, w.FrameStart)
	}
}
func (w *WindowSpecNode) walk(fn func(Expr) bool) {
	if w == nil {
		return
	}
	walkSlice(w.PartitionBy, fn)
	for _, o := range w.OrderBy {
		Walk(o.Expr, fn)
	}
	if w.FrameStart != nil {
		Walk(w.FrameStart.Offset, fn)
	}
	if w.FrameEnd != nil {
		Walk(w.FrameEnd.Offset, fn)
	}
}
func (w WindowSpecNode) renderBound(rc *RenderContext, b *strings.Builder, bound *WindowBoundNode) {
	if w.FrameUnits == "RANGE" && bound.Offset != nil {
		if iv, ok := bound.Offset.(IntervalExpr); ok {
			if n, err := lowerRangeInterval(w.OrderBy, iv); err != nil {
				rc.Fail(err)
			} else {
				writeInt(b, n)
				write2(b, " ", bound.Kind)
			}
			return
		}
	}
	bound.Render(rc, b)
}

var (
	rangeDateTimeMult = map[cktype.IntervalUnit]int64{cktype.Second: 1, cktype.Minute: 60, cktype.Hour: 3600, cktype.Day: 86400, cktype.Week: 604800}
	rangeDateMult     = map[cktype.IntervalUnit]int64{cktype.Day: 1, cktype.Week: 7}
)
func lowerRangeInterval(orderBy []OrderNode, iv IntervalExpr) (int64, error) {
	if !iv.Unit.Valid() || iv.Value < 0 {
		return 0, fmt.Errorf("ast: invalid RANGE window interval %d %v", iv.Value, iv.Unit)
	}
	if len(orderBy) != 1 || orderBy[0].Expr == nil || !orderBy[0].Expr.TypeDesc().Valid() {
		return 0, fmt.Errorf("ast: RANGE window frame with INTERVAL offset requires a single temporal ORDER BY expression")
	}
	kind, mult := chtype.UnwrapValueType(orderBy[0].Expr.TypeDesc()).Kind(), int64(0)
	switch kind {
	case chtype.DateTime, chtype.DateTime32:
		if mult = rangeDateTimeMult[iv.Unit]; mult == 0 {
			if iv.Unit == cktype.Month || iv.Unit == cktype.Quarter || iv.Unit == cktype.Year {
				return 0, fmt.Errorf("ast: RANGE window frame over %s does not support variable calendar unit %s", kind, iv.Unit)
			}
			return 0, fmt.Errorf("ast: RANGE window frame over %s does not support subsecond/unsupported unit %s", kind, iv.Unit)
		}
	case chtype.Date, chtype.Date32:
		if mult = rangeDateMult[iv.Unit]; mult == 0 {
			return 0, fmt.Errorf("ast: RANGE window frame over %s only supports Day or Week, got %s", kind, iv.Unit)
		}
	case chtype.DateTime64:
		return 0, fmt.Errorf("ast: ClickHouse does not implement RANGE OFFSET frames for DateTime64")
	default:
		return 0, fmt.Errorf("ast: RANGE window frame requires Date, Date32, or DateTime ORDER BY, got %s", kind)
	}
	if iv.Value > math.MaxInt64/mult {
		return 0, fmt.Errorf("ast: RANGE window interval %d %s overflows int64", iv.Value, iv.Unit)
	}
	return iv.Value * mult, nil
}
