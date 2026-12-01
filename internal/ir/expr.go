// Package ir defines ClickHouse plans and compiles them without I/O.
// Plan fields are for construction. Treat plans and their referenced values as
// read-only after publication. Compilers never modify them.
package ir

import (
	"slices"

	"github.com/MunMunMiao/go-ckom/internal/chtype"
)

type ExprNode interface{ exprNode() }

type ColumnRef struct {
	SourceID                           uint64
	SourceName, SourceAlias, Name, Key string
	Type                               chtype.TypeDesc
	Nullable, Computed, Ephemeral      bool
}

func (c ColumnRef) WithAlias(alias string) ColumnRef {
	c.SourceAlias = alias
	return c
}

func (c ColumnRef) LiftNullable() ColumnRef {
	c.Nullable = true
	return c
}

type Alias struct {
	Expr  ExprNode
	Alias string
}

type Param struct {
	Type  chtype.TypeDesc
	Value any
}

type Literal struct {
	Type   chtype.TypeDesc
	Value  any
	IsNull bool
}

type UnaryOp string

const (
	UnaryNegate UnaryOp = "-"
	UnaryPlus   UnaryOp = "+"
	UnaryBitNot UnaryOp = "~"
)

type Unary struct {
	Op   UnaryOp
	Expr ExprNode
}

type BinaryOp string

const (
	BinaryEq         BinaryOp = "="
	BinaryNe         BinaryOp = "!="
	BinaryLt         BinaryOp = "<"
	BinaryLe         BinaryOp = "<="
	BinaryGt         BinaryOp = ">"
	BinaryGe         BinaryOp = ">="
	BinaryNullSafeEq BinaryOp = "<=>"
	BinaryAdd        BinaryOp = "+"
	BinarySub        BinaryOp = "-"
	BinaryMul        BinaryOp = "*"
	BinaryDiv        BinaryOp = "/"
	BinaryMod        BinaryOp = "%"
	BinaryConcat     BinaryOp = "||"
)

type Binary struct {
	Op          BinaryOp
	Left, Right ExprNode
}

type FuncCall struct {
	Name     string
	Args     []ExprNode
	Distinct bool
}

type ParametricFuncCall struct {
	Name         string
	Params, Args []ExprNode
}

type Cast struct {
	Expr       ExprNode
	TargetType chtype.TypeDesc
}

type WindowCall struct {
	Call ExprNode
	Spec WindowSpec
}

type WindowSpec struct {
	PartitionBy []ExprNode
	OrderBy     []OrderExpr
	Frame       *WindowFrame
}

type WindowFrameMode uint8

const (
	FrameRows WindowFrameMode = iota + 1
	FrameRange
)

type WindowFrame struct {
	Mode  WindowFrameMode
	Start WindowBound
	End   *WindowBound
}

type WindowBoundKind uint8

const (
	BoundUnboundedPreceding WindowBoundKind = iota + 1
	BoundPreceding
	BoundCurrentRow
	BoundFollowing
	BoundUnboundedFollowing
)

type WindowBound struct {
	Kind   WindowBoundKind
	Offset uint64
}

type RawFragment struct{ Parts []FragmentPart }

// FragmentPart represents an authored SQL token or a structured interpolation.
type FragmentPart struct {
	kind  uint8
	text  string
	expr  ExprNode
	ident []string
	query *SelectPlan
}

// RawText embeds trusted SQL. Use RawExpr or RawIdent for interpolated values.
func RawText(text string) FragmentPart           { return FragmentPart{kind: 1, text: text} }
func RawExpr(expr ExprNode) FragmentPart         { return FragmentPart{kind: 2, expr: expr} }
func RawIdent(parts ...string) FragmentPart      { return FragmentPart{kind: 3, ident: slices.Clone(parts)} }
func RawSubquery(query *SelectPlan) FragmentPart { return FragmentPart{kind: 4, query: query} }

type SubqueryExpr struct{ Query *SelectPlan }
type TupleExpr struct{ Elements []ExprNode }

type JSONPathMode uint8

const (
	JSONPathPlain JSONPathMode = iota
	JSONPathMerged
	JSONPathArray
)

type JSONPath struct {
	Column ExprNode
	Path   string
	Mode   JSONPathMode
}
type JSONHintCast struct {
	Column     ExprNode
	Path       string
	TargetType chtype.TypeDesc
}
type JSONDynamicCast JSONHintCast
type JSONSubobject struct {
	Column ExprNode
	Path   string
}

type InValues struct {
	Left     ExprNode
	ElemType chtype.TypeDesc
	Values   []any
	Exprs    []ExprNode
}
type NotInValues InValues
type InSubquery struct {
	Left  ExprNode
	Query *SelectPlan
}
type NotInSubquery InSubquery
type Between struct{ Expr, Low, High ExprNode }
type Like struct {
	Expr        ExprNode
	Pattern     string
	PatternExpr ExprNode
}
type ILike Like
type NotLike Like
type NotILike Like
type Contains struct {
	Expr ExprNode
	Text string
}
type ContainsIgnoreCase Contains
type StartsWith Contains
type StartsWithIgnoreCase Contains
type EndsWith Contains
type EndsWithIgnoreCase Contains
type IsNull struct{ Expr ExprNode }
type IsNotNull IsNull
type And struct{ Exprs []ExprNode }
type Or And
type Not IsNull
type ArrayHas struct{ Array, Value ExprNode }
type ArrayHasAll ArrayHas
type ArrayHasAny ArrayHas
type ArrayHasSubstr ArrayHas
type Exists struct{ Query *SelectPlan }
type NotExists Exists
type OmittedSentinel struct{}

func (ColumnRef) exprNode()            {}
func (Alias) exprNode()                {}
func (Param) exprNode()                {}
func (Literal) exprNode()              {}
func (Unary) exprNode()                {}
func (Binary) exprNode()               {}
func (FuncCall) exprNode()             {}
func (ParametricFuncCall) exprNode()   {}
func (Cast) exprNode()                 {}
func (WindowCall) exprNode()           {}
func (RawFragment) exprNode()          {}
func (SubqueryExpr) exprNode()         {}
func (TupleExpr) exprNode()            {}
func (JSONPath) exprNode()             {}
func (JSONHintCast) exprNode()         {}
func (JSONDynamicCast) exprNode()      {}
func (JSONSubobject) exprNode()        {}
func (InValues) exprNode()             {}
func (NotInValues) exprNode()          {}
func (InSubquery) exprNode()           {}
func (NotInSubquery) exprNode()        {}
func (Between) exprNode()              {}
func (Like) exprNode()                 {}
func (ILike) exprNode()                {}
func (NotLike) exprNode()              {}
func (NotILike) exprNode()             {}
func (Contains) exprNode()             {}
func (ContainsIgnoreCase) exprNode()   {}
func (StartsWith) exprNode()           {}
func (StartsWithIgnoreCase) exprNode() {}
func (EndsWith) exprNode()             {}
func (EndsWithIgnoreCase) exprNode()   {}
func (IsNull) exprNode()               {}
func (IsNotNull) exprNode()            {}
func (And) exprNode()                  {}
func (Or) exprNode()                   {}
func (Not) exprNode()                  {}
func (ArrayHas) exprNode()             {}
func (ArrayHasAll) exprNode()          {}
func (ArrayHasAny) exprNode()          {}
func (ArrayHasSubstr) exprNode()       {}
func (Exists) exprNode()               {}
func (NotExists) exprNode()            {}
func (OmittedSentinel) exprNode()      {}
