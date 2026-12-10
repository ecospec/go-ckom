package ir

import "github.com/MunMunMiao/go-ckom/internal/chtype"

type GroupByMode uint8

const (
	GroupByOrdinary GroupByMode = iota
	GroupByAll
	GroupByRollup
	GroupByCube
	GroupByGroupingSets
)

type NamedWindow struct {
	Name string
	Spec WindowSpec
}

type InterpolateExpr struct {
	Column string
	Expr   ExprNode
}

type InterpolateClause struct {
	Items []InterpolateExpr
}

type FetchClause struct {
	Count    ExprNode
	WithTies bool
	Next     bool
}

type SelectPlan struct {
	With                     []CTE
	Distinct                 bool
	DistinctOn               []ExprNode
	Projections              []Projection
	From                     *TableSource
	Joins                    []JoinClause
	ArrayJoins               []ArrayJoinClause
	Prewhere, Where, GroupBy []ExprNode
	GroupByMode              GroupByMode
	GroupingSets             [][]ExprNode
	WithRollup, WithCube     bool
	WithTotals               bool
	Having                   []ExprNode
	Windows                  []NamedWindow
	Qualify                  []ExprNode
	OrderBy                  []OrderExpr
	OrderByAll               bool
	OrderByAllDir            *OrderDirection
	OrderByAllNulls          OrderNulls
	Interpolate              *InterpolateClause
	LimitBy                  *LimitByClause
	Limit, Offset            ExprNode
	LimitWithTies            bool
	Fetch                    *FetchClause
	Settings                 []Setting
	Unions                   []UnionBranch
	Format                   string
}

type Projection struct {
	Expr       ExprNode
	Key, Alias string
	Type       chtype.TypeDesc
}

type OrderDirection uint8

const (
	OrderAsc OrderDirection = iota
	OrderDesc
)

type OrderNulls uint8

const (
	OrderNullsDefault OrderNulls = iota
	OrderNullsFirst
	OrderNullsLast
)

type WithFillClause struct {
	From, To, Step, Staleness ExprNode
}

type OrderExpr struct {
	Expr      ExprNode
	Direction OrderDirection
	Nulls     OrderNulls
	Collate   string
	WithFill  *WithFillClause
}

type LimitByClause struct {
	Limit, Offset ExprNode
	By            []ExprNode
}

type UnionKind uint8

const (
	UnionAll UnionKind = iota
	UnionDistinct
	UnionBare
	UnionExceptAll
	UnionExceptDistinct
	UnionExceptBare
	UnionIntersectAll
	UnionIntersectDistinct
	UnionIntersectBare
)

type UnionBranch struct {
	Kind  UnionKind
	Query *SelectPlan
}

type CTE struct {
	SourceID  uint64
	Name      string
	Anonymous bool
	Query     *SelectPlan
	Scalar    bool
	Expr      ExprNode
	Recursive bool
}

type TableSource struct {
	Table     *TableDef
	TableRef  TableRef
	CTE       *CTE
	Subquery  *SelectPlan
	Anonymous bool
	TableFunc *FuncCall
	Alias     string
	SourceID  uint64
	Final     bool
	Sample    *SampleClause
}

type SampleClause struct {
	Ratio  ExprNode
	Offset ExprNode
}

type JoinKind uint8

const (
	JoinInner JoinKind = iota
	JoinLeft
	JoinRight
	JoinFull
	JoinCross
	JoinAsof
	JoinAsofLeft
	JoinPaste
)

type JoinStrictness uint8

const (
	StrictnessDefault JoinStrictness = iota
	StrictnessAny
	StrictnessAll
	StrictnessSemi
	StrictnessAnti
)

type JoinClause struct {
	Kind        JoinKind
	Global      bool
	Natural     bool
	Strictness  JoinStrictness
	Source      TableSource
	On          ExprNode
	Using       []string
	MatchMarker string
}
type ArrayJoinClause struct {
	Left  bool
	Items []ExprNode
}

// InsertPlan is one of the three supported insert formats.
type InsertPlan interface{ insertPlan() }
type InsertValuesPlan struct {
	Table               *TableDef
	Database, TableName string
	Columns             []string
	Rows                [][]InsertCell
}
type InsertJSONEachRowPlan struct {
	Table               *TableDef
	Database, TableName string
	Rows                []map[string]any
}
type InsertFromSelectPlan struct {
	Table               *TableDef
	Database, TableName string
	TargetColumns       []string
	Select              *SelectPlan
	TargetMap           map[string]string
}

func (InsertValuesPlan) insertPlan()      {}
func (InsertJSONEachRowPlan) insertPlan() {}
func (InsertFromSelectPlan) insertPlan()  {}

type InsertCellState uint8

const (
	CellDefault InsertCellState = iota
	CellNull
	CellValue
)

type InsertCell struct {
	State InsertCellState
	Value any
}
