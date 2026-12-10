// Package ir defines ClickHouse plans and compiles them without I/O.
// Plan fields are for construction. Treat plans and their referenced values as
// read-only after publication. Compilers never modify them.
package ir

import (
	"slices"

	"github.com/MunMunMiao/go-ckom/cktype"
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
	BinaryEq              BinaryOp = "="
	BinaryNe              BinaryOp = "!="
	BinaryLt              BinaryOp = "<"
	BinaryLe              BinaryOp = "<="
	BinaryGt              BinaryOp = ">"
	BinaryGe              BinaryOp = ">="
	BinaryNullSafeEq      BinaryOp = "<=>"
	BinaryAdd             BinaryOp = "+"
	BinarySub             BinaryOp = "-"
	BinaryMul             BinaryOp = "*"
	BinaryDiv             BinaryOp = "/"
	BinaryMod             BinaryOp = "%"
	BinaryConcat          BinaryOp = "||"
	BinaryIntDiv          BinaryOp = "DIV"
	BinaryModKW           BinaryOp = "MOD"
	BinaryIsDistinctFrom  BinaryOp = "IS DISTINCT FROM"
	BinaryIsNotDistinctFrom BinaryOp = "IS NOT DISTINCT FROM"
	BinaryRegexp          BinaryOp = "REGEXP"
	BinaryNotRegexp       BinaryOp = "NOT REGEXP"
	BinarySimilarTo       BinaryOp = "SIMILAR TO"
	BinaryNotSimilarTo    BinaryOp = "NOT SIMILAR TO"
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

type TryCast struct {
	Expr       ExprNode
	TargetType chtype.TypeDesc
}

type WindowCall struct {
	Call ExprNode
	Spec WindowSpec
}

type WindowSpec struct {
	WindowName  string
	PartitionBy []ExprNode
	OrderBy     []OrderExpr
	Frame       *WindowFrame
}

type WindowFrameMode uint8

const (
	FrameRows WindowFrameMode = iota + 1
	FrameRange
	FrameGroups
)

type NullTreatment uint8

const (
	NullTreatmentDefault NullTreatment = iota
	NullTreatmentIgnoreNulls
	NullTreatmentRespectNulls
)

type AggregateFilter struct {
	Call  ExprNode
	Where ExprNode
}

type WindowNullTreatment struct {
	Call      ExprNode
	Treatment NullTreatment
}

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
	Global   bool
}
type NotInValues InValues
type InSubquery struct {
	Left   ExprNode
	Query  *SelectPlan
	Global bool
}
type NotInSubquery InSubquery
type Between struct{ Expr, Low, High ExprNode }
type NotBetween struct{ Expr, Low, High ExprNode }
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
type IsTrue IsNull
type IsFalse IsNull
type IsUnknown IsNull
type IsNotTrue IsNull
type IsNotFalse IsNull
type IsNotUnknown IsNull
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

type CaseWhen struct {
	When ExprNode
	Then ExprNode
}

type CaseExpr struct {
	Target ExprNode
	Whens  []CaseWhen
	Else   ExprNode
}

type IntervalExpr struct {
	Value ExprNode
	Unit  cktype.IntervalUnit
}

type ExtractExpr struct {
	Part string
	Expr ExprNode
}

type QuantifierKind uint8

const (
	QuantifierAny QuantifierKind = iota + 1
	QuantifierAll
)

type SubqueryQuantified struct {
	Left       ExprNode
	Op         BinaryOp
	Quantifier QuantifierKind
	Query      *SelectPlan
}

type IndexExpr struct {
	Target ExprNode
	Index  ExprNode
}

type ArrayLiteral struct {
	Elements []ExprNode
}

type Lambda struct {
	Params []string
	Body   ExprNode
}

type KeywordExpr string

type StarExpr struct {
	SourceAlias string
	Except      []string
	Replace     []Alias
	Apply       []string
}

type ColumnsExpr struct {
	Pattern string
	Except  []string
	Replace []Alias
	Apply   []string
}

func (ColumnRef) exprNode()            {}
func (Alias) exprNode()                {}
func (Param) exprNode()                {}
func (Literal) exprNode()              {}
func (Unary) exprNode()                {}
func (Binary) exprNode()               {}
func (FuncCall) exprNode()             {}
func (ParametricFuncCall) exprNode()   {}
func (Cast) exprNode()                 {}
func (TryCast) exprNode()              {}
func (WindowCall) exprNode()           {}
func (AggregateFilter) exprNode()      {}
func (WindowNullTreatment) exprNode()  {}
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
func (NotBetween) exprNode()           {}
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
func (IsTrue) exprNode()               {}
func (IsFalse) exprNode()              {}
func (IsUnknown) exprNode()            {}
func (IsNotTrue) exprNode()            {}
func (IsNotFalse) exprNode()           {}
func (IsNotUnknown) exprNode()         {}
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
func (CaseExpr) exprNode()             {}
func (IntervalExpr) exprNode()         {}
func (ExtractExpr) exprNode()          {}
func (SubqueryQuantified) exprNode()   {}
func (IndexExpr) exprNode()            {}
func (ArrayLiteral) exprNode()         {}
func (Lambda) exprNode()               {}
func (KeywordExpr) exprNode()          {}
func (StarExpr) exprNode()             {}
func (ColumnsExpr) exprNode()          {}
