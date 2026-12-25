package ast

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

var boolTypeDesc = chtype.MustParse("Bool")

type (
	Expr     = *Node
	NodeKind uint8
	// Node is a 64-byte cache-line-aligned immutable SQL AST node.
	Node struct {
		Kind        NodeKind
		Flags       uint8
		Type        chtype.TypeDesc
		Name        string
		Left, Right *Node
		Val         any
	}
	ColSource struct {
		ID   uint64
		Name string
	}
	FuncExtra struct {
		Params, Args             []Expr
		Filter                   Expr
		NullBehavior, WindowName string
		WindowSpec               *WindowSpecNode
	}
	OverExtra struct {
		NullBehavior, WindowName string
		WindowSpec               *WindowSpecNode
	}
	InSubqueryExtra struct {
		Subquery QueryNode
		Arity    int
	}
	FragmentChunk struct {
		Raw, Ident string
		Expr       Expr
		Relation   *Relation
		Err        error
	}
	FillSpec struct {
		From, To, Step Expr
	}
	OrderNode struct {
		Expr           Expr
		Desc           bool
		Nulls, Collate string
		Fill           *FillSpec
	}
	WindowBoundNode struct {
		Kind   string
		Offset Expr
	}
	WindowSpecNode struct {
		RefName, FrameUnits  string
		PartitionBy          []Expr
		OrderBy              []OrderNode
		FrameStart, FrameEnd *WindowBoundNode
	}
)

const (
	KindInvalid NodeKind = iota
	KindErr
	KindCol
	KindAliasRef
	KindScalarCTE
	KindParam
	KindLiteral
	KindRawToken
	KindInterval
	KindAlias
	KindUnary
	KindBinary
	KindLogic
	KindFunc
	KindOver
	KindCast
	KindIndex
	KindJSONSubcol
	KindDynamicExtract
	KindTuple
	KindInSubquery
	KindExists
	KindScalarSubquery
	KindLambdaParam
	KindLambda
	KindLiftedNull
	KindStarExcept
	KindFragment

	FlagColVirtual     uint8 = 1 << 0
	FlagColDDLOnly     uint8 = 1 << 1
	FlagColRoleOff     uint8 = 2
	FlagUnarySuffix    uint8 = 1 << 0
	FlagBinParens      uint8 = 1 << 0
	FlagInNot          uint8 = 1 << 0
	FlagInGlobal       uint8 = 1 << 1
	FlagJSONStaticHint uint8 = 1 << 0
	FlagFuncArgMask    uint8 = 0x03
	FlagFuncNullBar    uint8 = 1 << 2
	FlagFuncUseAliases uint8 = 1 << 3
)

func flagIf(cond bool, fl uint8) uint8 {
	if cond {
		return fl
	}
	return 0
}
func ErrNode(err error, typ chtype.TypeDesc) Expr { return &Node{Kind: KindErr, Type: typ, Val: err} }
func ColNode(src *ColSource, name string, typ chtype.TypeDesc, fl uint8) Expr {
	return &Node{Kind: KindCol, Flags: fl, Type: typ, Name: name, Val: src}
}
func AliasRefNode(name string, typ chtype.TypeDesc) Expr {
	return &Node{Kind: KindAliasRef, Name: name, Type: typ}
}
func ScalarCTENode(name string, typ chtype.TypeDesc, def any) Expr {
	return &Node{Kind: KindScalarCTE, Name: name, Type: typ, Val: def}
}
func ParamNode(typ chtype.TypeDesc, val any) Expr { return &Node{Kind: KindParam, Type: typ, Val: val} }
func LitNode(typ chtype.TypeDesc, val any) Expr   { return &Node{Kind: KindLiteral, Type: typ, Val: val} }
func RawTokenNode(tok string, typ chtype.TypeDesc) Expr {
	return &Node{Kind: KindRawToken, Name: tok, Type: typ}
}
func AliasNode(inner Expr, alias string) Expr {
	return &Node{Kind: KindAlias, Name: alias, Left: inner, Type: inner.TypeDesc()}
}
func UnaryNode(op string, inner Expr, suffix bool, typ chtype.TypeDesc) Expr {
	return &Node{Kind: KindUnary, Flags: flagIf(suffix, FlagUnarySuffix), Name: op, Left: inner, Type: typ}
}
func BinaryNode(left Expr, op string, right Expr, parens bool, typ chtype.TypeDesc) Expr {
	return &Node{Kind: KindBinary, Flags: flagIf(parens, FlagBinParens), Name: op, Left: left, Right: right, Type: typ}
}
func Func0(name string, typ chtype.TypeDesc, extra uint8) Expr {
	return &Node{Kind: KindFunc, Flags: extra &^ FlagFuncArgMask, Name: name, Type: typ}
}
func Func1(name string, a Expr, typ chtype.TypeDesc, extra uint8) Expr {
	return &Node{Kind: KindFunc, Flags: (extra &^ FlagFuncArgMask) | 1, Name: name, Left: a, Type: typ}
}
func Func2(name string, a, b Expr, typ chtype.TypeDesc, extra uint8) Expr {
	return &Node{Kind: KindFunc, Flags: (extra &^ FlagFuncArgMask) | 2, Name: name, Left: a, Right: b, Type: typ}
}
func OverNode(inner Expr, ex *OverExtra, typ chtype.TypeDesc) Expr {
	cp := *ex
	return &Node{Kind: KindOver, Left: inner, Type: typ, Val: &cp}
}
func CastNode(inner Expr, target chtype.TypeDesc) Expr {
	return &Node{Kind: KindCast, Left: inner, Type: target}
}
func IndexNode(target, key Expr, typ chtype.TypeDesc) Expr {
	return &Node{Kind: KindIndex, Left: target, Right: key, Type: typ}
}
func JSONSubcolNode(target Expr, segs []string, targetType chtype.TypeDesc, staticHint bool) Expr {
	return &Node{Kind: KindJSONSubcol, Flags: flagIf(staticHint, FlagJSONStaticHint), Left: target, Type: targetType, Val: segs}
}
func DynamicExtractNode(target Expr, targetType chtype.TypeDesc) Expr {
	return &Node{Kind: KindDynamicExtract, Left: target, Type: targetType}
}
func LiftedNullNode(inner Expr, typ chtype.TypeDesc) Expr {
	return &Node{Kind: KindLiftedNull, Left: inner, Type: typ}
}
func StarExceptNode(names []string) Expr {
	return &Node{Kind: KindStarExcept, Val: names}
}
func FragmentNode(chunks []FragmentChunk, typ chtype.TypeDesc) Expr {
	return &Node{Kind: KindFragment, Type: typ, Val: chunks}
}
func IntervalNode(val int64, unit cktype.IntervalUnit) Expr {
	var td chtype.TypeDesc
	if k, ok := chtype.IntervalKind(unit); ok {
		td, _ = chtype.Parse(k.String())
	}
	return &Node{Kind: KindInterval, Flags: uint8(unit), Type: td, Val: val}
}
func LogicNode(op string, items []Expr) Expr {
	if len(items) == 2 {
		return &Node{Kind: KindLogic, Name: op, Left: items[0], Right: items[1], Type: boolTypeDesc}
	}
	return &Node{Kind: KindLogic, Name: op, Val: items, Type: boolTypeDesc}
}
func FuncNode(name string, args []Expr, typ chtype.TypeDesc, extra uint8, ex *FuncExtra) Expr {
	if ex == nil && len(args) <= 2 {
		switch len(args) {
		case 0:
			return Func0(name, typ, extra)
		case 1:
			return Func1(name, args[0], typ, extra)
		case 2:
			return Func2(name, args[0], args[1], typ, extra)
		}
	}
	var cp FuncExtra
	if ex != nil {
		cp = *ex
	}
	if len(args) > 0 && len(cp.Args) == 0 {
		cp.Args = args
	}
	return &Node{Kind: KindFunc, Flags: (extra &^ FlagFuncArgMask) | FlagFuncArgMask, Name: name, Type: typ, Val: &cp}
}
func TupleNode(items []Expr) Expr {
	parts, valid := make([]string, len(items)), len(items) > 0
	for i, it := range items {
		if d := it.TypeDesc(); !d.Valid() {
			valid = false
			break
		} else {
			parts[i] = d.Format()
		}
	}
	var td chtype.TypeDesc
	if valid {
		td, _ = chtype.Parse("Tuple(" + strings.Join(parts, ", ") + ")")
	}
	return &Node{Kind: KindTuple, Type: td, Val: items}
}
func InSubqueryNode(target Expr, q QueryNode, not, global bool, arity int) Expr {
	fl := flagIf(not, FlagInNot) | flagIf(global, FlagInGlobal)
	return &Node{Kind: KindInSubquery, Flags: fl, Left: target, Type: boolTypeDesc, Val: &InSubqueryExtra{Subquery: q, Arity: arity}}
}
func ExistsNode(q QueryNode, not bool) Expr {
	return &Node{Kind: KindExists, Flags: flagIf(not, FlagInNot), Type: boolTypeDesc, Val: q}
}
func ScalarSubqueryNode(q QueryNode, typ chtype.TypeDesc) Expr {
	return &Node{Kind: KindScalarSubquery, Type: typ, Val: q}
}
func LambdaParamNode(name string, typ chtype.TypeDesc) Expr {
	return &Node{Kind: KindLambdaParam, Name: name, Type: typ}
}
func LambdaNode(params []string, body Expr) Expr {
	return &Node{Kind: KindLambda, Left: body, Type: body.TypeDesc(), Val: params}
}

func (n *Node) TypeDesc() chtype.TypeDesc {
	if n == nil {
		return chtype.TypeDesc{}
	}
	if n.Kind == KindJSONSubcol || n.Kind == KindDynamicExtract {
		return WrapNullableDesc(n.Type)
	}
	return n.Type
}
func (n *Node) colSource() *ColSource {
	if n != nil && n.Kind == KindCol {
		s, _ := n.Val.(*ColSource)
		return s
	}
	return nil
}
func (n *Node) ColSourceID() uint64 {
	if s := n.colSource(); s != nil {
		return s.ID
	}
	return 0
}
func (n *Node) ColSourceName() string {
	if s := n.colSource(); s != nil {
		return s.Name
	}
	return ""
}
func (n *Node) IsDDLOnly() bool { return n != nil && n.Kind == KindCol && n.Flags&FlagColDDLOnly != 0 }
func (n *Node) ErrVal() error {
	if n != nil && n.Kind == KindErr {
		e, _ := n.Val.(error)
		return e
	}
	return nil
}
func (n *Node) ColRole() uint8 {
	if n == nil {
		return 0
	}
	return n.Flags >> FlagColRoleOff
}
func (n *Node) FuncArgs(buf *[2]Expr) []Expr {
	if n == nil || n.Kind != KindFunc {
		return nil
	}
	switch n.Flags & FlagFuncArgMask {
	case 0:
		return nil
	case 1:
		buf[0] = n.Left
		return buf[:1]
	case 2:
		buf[0], buf[1] = n.Left, n.Right
		return buf[:2]
	default:
		return n.Val.(*FuncExtra).Args
	}
}
func (n *Node) FuncExtraCopy() FuncExtra {
	if n.Flags&FlagFuncArgMask == FlagFuncArgMask {
		return *n.Val.(*FuncExtra)
	}
	var buf [2]Expr
	return FuncExtra{Args: slices.Clone(n.FuncArgs(&buf))}
}

func (n *Node) Render(rc *RenderContext, b *strings.Builder) {
	if n == nil {
		return
	}
	switch n.Kind {
	case KindErr:
		rc.Fail(n.ErrVal())
	case KindCol:
		if n.Flags&FlagColVirtual != 0 {
			b.WriteString(n.Name)
			return
		}
		if !rc.UnqualifiedCols {
			if src := n.ColSourceName(); src != "" {
				rc.CheckColumnBinding(n.ColSourceID(), src, n.Name)
				rc.WriteIdent(b, src)
				b.WriteByte('.')
			}
		}
		rc.WriteIdent(b, n.Name)
	case KindAliasRef, KindScalarCTE:
		rc.WriteIdent(b, n.Name)
	case KindParam:
		rc.WriteParam(b, n.Type, n.Val)
	case KindLiteral:
		if s, err := chtype.FormatTypedSQLLiteral(n.Type, n.Val); err != nil {
			rc.Fail(err)
		} else {
			b.WriteString(s)
		}
	case KindRawToken:
		b.WriteString(n.Name)
	case KindInterval:
		u := cktype.IntervalUnit(n.Flags)
		if !u.Valid() {
			rc.Fail(fmt.Errorf("ast: invalid interval unit %v", u))
			return
		}
		var buf [24]byte
		b.WriteString("INTERVAL ")
		b.Write(strconv.AppendInt(buf[:0], n.Val.(int64), 10))
		b.WriteString(" " + u.String())
	case KindAlias:
		if rc.AliasMode == AliasEmitDefinition {
			if n.Left != nil && n.Left.Kind == KindScalarCTE && n.Left.Name == n.Name {
				rc.WriteIdent(b, n.Name)
				return
			}
			rc.AliasMode = AliasEmitInner
			n.Left.Render(rc, b)
			rc.AliasMode = AliasEmitDefinition
			b.WriteString(" AS ")
			rc.WriteIdent(b, n.Name)
		} else if rc.AliasMode == AliasEmitRefIfDeclared && rc.hasAlias(n.Name) {
			rc.WriteIdent(b, n.Name)
		} else {
			n.Left.Render(rc, b)
		}
	case KindUnary:
		if n.Flags&FlagUnarySuffix != 0 {
			n.Left.Render(rc, b)
			b.WriteString(" " + n.Name)
		} else {
			b.WriteString(n.Name + "(")
			n.Left.Render(rc, b)
			b.WriteByte(')')
		}
	case KindBinary:
		if n.Flags&FlagBinParens != 0 {
			b.WriteByte('(')
		}
		n.Left.Render(rc, b)
		b.WriteString(" " + n.Name + " ")
		n.Right.Render(rc, b)
		if n.Flags&FlagBinParens != 0 {
			b.WriteByte(')')
		}
	case KindLogic:
		var pair [2]Expr
		items := pair[:]
		if n.Val == nil {
			pair[0], pair[1] = n.Left, n.Right
		} else if items = n.Val.([]Expr); len(items) == 1 {
			items[0].Render(rc, b)
			return
		}
		b.WriteByte('(')
		RenderExprList(rc, b, " "+n.Name+" ", items)
		b.WriteByte(')')
	case KindFunc:
		b.WriteString(n.Name)
		prev := rc.AliasMode
		if n.Flags&FlagFuncUseAliases != 0 {
			rc.AliasMode = AliasEmitRefIfDeclared
		}
		if n.Flags&FlagFuncArgMask != FlagFuncArgMask {
			var buf [2]Expr
			b.WriteByte('(')
			RenderExprList(rc, b, ", ", n.FuncArgs(&buf))
			b.WriteByte(')')
			rc.AliasMode = prev
			return
		}
		ex := n.Val.(*FuncExtra)
		if len(ex.Params) > 0 {
			prevDialect := rc.Dialect
			rc.AliasMode = prev
			rc.Dialect = ParamInlineLiteral
			b.WriteByte('(')
			RenderExprList(rc, b, ", ", ex.Params)
			b.WriteByte(')')
			rc.Dialect = prevDialect
			if n.Flags&FlagFuncUseAliases != 0 {
				rc.AliasMode = AliasEmitRefIfDeclared
			}
		}
		b.WriteByte('(')
		RenderExprList(rc, b, ", ", ex.Args)
		b.WriteByte(')')
		rc.AliasMode = prev
		renderWindowSuffix(rc, b, ex.NullBehavior, ex.Filter, ex.WindowName, ex.WindowSpec)
	case KindOver:
		if n.Left == nil {
			rc.Fail(fmt.Errorf("ast: OVER expression has nil inner expression"))
			return
		}
		ex := n.Val.(*OverExtra)
		n.Left.Render(rc, b)
		renderWindowSuffix(rc, b, ex.NullBehavior, nil, ex.WindowName, ex.WindowSpec)
	case KindCast:
		b.WriteString("CAST(")
		n.Left.Render(rc, b)
		b.WriteString(" AS " + n.Type.Format() + ")")
	case KindIndex:
		n.Left.Render(rc, b)
		b.WriteByte('[')
		n.Right.Render(rc, b)
		b.WriteByte(']')
	case KindJSONSubcol:
		formatted, err := sqllex.FormatJSONSegments(n.Val.([]string))
		if err != nil {
			rc.Fail(err)
			return
		}
		n.Left.Render(rc, b)
		b.WriteString("." + formatted)
		if n.Type.Valid() && n.Flags&FlagJSONStaticHint == 0 {
			b.WriteString(".:")
			writeDynamicCastType(rc, b, n.Type)
		}
	case KindDynamicExtract:
		n.Left.Render(rc, b)
		b.WriteByte('.')
		writeDynamicCastType(rc, b, n.Type)
	case KindTuple:
		b.WriteByte('(')
		RenderExprList(rc, b, ", ", n.Val.([]Expr))
		b.WriteByte(')')
	case KindInSubquery:
		ex := n.Val.(*InSubqueryExtra)
		want := max(ex.Arity, 1)
		if ex.Subquery == nil {
			rc.Fail(fmt.Errorf("ast: IN subquery is nil"))
			return
		}
		if got := ex.Subquery.ProjectionCount(); got != want {
			rc.Fail(fmt.Errorf("ast: IN subquery projection count %d != %d", got, want))
			return
		}
		n.Left.Render(rc, b)
		if n.Flags&FlagInGlobal != 0 {
			b.WriteString(" GLOBAL")
		}
		if n.Flags&FlagInNot != 0 {
			b.WriteString(" NOT")
		}
		b.WriteString(" IN (")
		prevUnqual := rc.UnqualifiedCols
		rc.UnqualifiedCols = false
		ex.Subquery.RenderQuery(rc, b)
		rc.UnqualifiedCols = prevUnqual
		b.WriteByte(')')
	case KindExists:
		q, _ := n.Val.(QueryNode)
		if q == nil {
			rc.Fail(fmt.Errorf("ast: EXISTS subquery is nil"))
			return
		}
		if n.Flags&FlagInNot != 0 {
			b.WriteString("NOT ")
		}
		b.WriteString("EXISTS (")
		prevUnqual := rc.UnqualifiedCols
		rc.UnqualifiedCols = false
		q.RenderQuery(rc, b)
		rc.UnqualifiedCols = prevUnqual
		b.WriteByte(')')
	case KindScalarSubquery:
		q, _ := n.Val.(QueryNode)
		if q == nil {
			rc.Fail(fmt.Errorf("ast: scalar subquery is nil"))
			return
		}
		if got := q.ProjectionCount(); got != 1 {
			rc.Fail(fmt.Errorf("ast: scalar subquery must select exactly 1 column, got %d", got))
			return
		}
		b.WriteByte('(')
		prevUnqual := rc.UnqualifiedCols
		rc.UnqualifiedCols = false
		q.RenderQuery(rc, b)
		rc.UnqualifiedCols = prevUnqual
		b.WriteByte(')')
	case KindLambdaParam:
		if err := sqllex.ValidateIdentifierRole(n.Name, "lambda parameter"); err != nil {
			rc.Fail(err)
			return
		}
		b.WriteString(n.Name)
	case KindLambda:
		params := n.Val.([]string)
		if len(params) == 0 || n.Left == nil {
			rc.Fail(fmt.Errorf("ast: invalid lambda expression"))
			return
		}
		if len(params) != 1 {
			b.WriteByte('(')
		}
		for i, p := range params {
			if i > 0 {
				b.WriteString(", ")
			}
			if err := sqllex.ValidateIdentifierRole(p, "lambda parameter"); err != nil {
				rc.Fail(err)
				return
			}
			b.WriteString(p)
		}
		if len(params) != 1 {
			b.WriteByte(')')
		}
		b.WriteString(" -> ")
		n.Left.Render(rc, b)
	case KindLiftedNull:
		n.Left.Render(rc, b)
	case KindStarExcept:
		names := n.Val.([]string)
		if len(names) == 0 {
			rc.Fail(fmt.Errorf("ast: EXCEPT requires at least one column name"))
			return
		}
		b.WriteString("* EXCEPT (")
		for i, nm := range names {
			if i > 0 {
				b.WriteString(", ")
			}
			rc.WriteIdent(b, nm)
		}
		b.WriteByte(')')
	case KindFragment:
		rc.HasRawSQL = true
		for _, ch := range n.Val.([]FragmentChunk) {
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
}

func Walk(n Expr, fn func(Expr) bool) {
	if n == nil || !fn(n) {
		return
	}
	switch n.Kind {
	case KindAlias, KindUnary, KindCast, KindJSONSubcol, KindDynamicExtract, KindInSubquery, KindLambda, KindLiftedNull:
		Walk(n.Left, fn)
	case KindBinary, KindIndex:
		Walk(n.Left, fn)
		Walk(n.Right, fn)
	case KindLogic:
		if n.Val == nil {
			Walk(n.Left, fn)
			Walk(n.Right, fn)
		} else {
			walkSlice(n.Val.([]Expr), fn)
		}
	case KindTuple:
		walkSlice(n.Val.([]Expr), fn)
	case KindFunc:
		if n.Flags&FlagFuncArgMask != FlagFuncArgMask {
			Walk(n.Left, fn)
			Walk(n.Right, fn)
		} else {
			ex := n.Val.(*FuncExtra)
			walkSlice(ex.Params, fn)
			walkSlice(ex.Args, fn)
			Walk(ex.Filter, fn)
			ex.WindowSpec.Walk(fn)
		}
	case KindOver:
		Walk(n.Left, fn)
		n.Val.(*OverExtra).WindowSpec.Walk(fn)
	case KindFragment:
		for _, ch := range n.Val.([]FragmentChunk) {
			Walk(ch.Expr, fn)
		}
	}
}
func walkSlice(exprs []Expr, fn func(Expr) bool) {
	for _, e := range exprs {
		Walk(e, fn)
	}
}

func (o OrderNode) Render(rc *RenderContext, b *strings.Builder) {
	o.Expr.Render(rc, b)
	if o.Desc {
		b.WriteString(" DESC")
	} else {
		b.WriteString(" ASC")
	}
	if o.Nulls != "" {
		b.WriteString(" NULLS " + o.Nulls)
	}
	if o.Collate != "" {
		b.WriteString(" COLLATE " + sqllex.QuoteSQLString(o.Collate))
	}
	if o.Fill != nil {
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
	}
}

func (w WindowSpecNode) Render(rc *RenderContext, b *strings.Builder) {
	start := b.Len()
	sep := func(s string) {
		if b.Len() > start {
			b.WriteByte(' ')
		}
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
			if i > 0 {
				b.WriteString(", ")
			}
			o.Render(rc, b)
		}
	}
	if w.FrameUnits != "" && w.FrameStart != nil {
		sep(w.FrameUnits)
		if w.FrameEnd != nil {
			b.WriteString(" BETWEEN ")
			renderBound(rc, b, w.FrameStart)
			b.WriteString(" AND ")
			renderBound(rc, b, w.FrameEnd)
			return
		}
		b.WriteByte(' ')
		renderBound(rc, b, w.FrameStart)
	}
}
func (w *WindowSpecNode) Walk(fn func(Expr) bool) {
	if w == nil {
		return
	}
	walkSlice(w.PartitionBy, fn)
	for _, o := range w.OrderBy {
		Walk(o.Expr, fn)
	}
	for _, fb := range [2]*WindowBoundNode{w.FrameStart, w.FrameEnd} {
		if fb != nil {
			Walk(fb.Offset, fn)
		}
	}
}
func renderBound(rc *RenderContext, b *strings.Builder, bound *WindowBoundNode) {
	if bound.Offset != nil {
		prevDialect := rc.Dialect
		rc.Dialect = ParamInlineLiteral
		bound.Offset.Render(rc, b)
		rc.Dialect = prevDialect
		b.WriteByte(' ')
	}
	b.WriteString(bound.Kind)
}
func writeDynamicCastType(rc *RenderContext, b *strings.Builder, td chtype.TypeDesc) {
	if s := td.Format(); !strings.ContainsAny(s, "(), '`.") {
		b.WriteString(s)
	} else if err := sqllex.WriteQuotedBacktick(b, s); err != nil {
		rc.Fail(err)
	}
}
func renderWindowSuffix(rc *RenderContext, b *strings.Builder, nullBeh string, filter Expr, winName string, winSpec *WindowSpecNode) {
	if nullBeh != "" {
		b.WriteString(" " + nullBeh)
	}
	if filter != nil {
		b.WriteString(" FILTER (WHERE ")
		filter.Render(rc, b)
		b.WriteByte(')')
	}
	if winName != "" {
		b.WriteString(" OVER ")
		rc.WriteIdent(b, winName)
	} else if winSpec != nil {
		b.WriteString(" OVER (")
		winSpec.Render(rc, b)
		b.WriteByte(')')
	}
}
