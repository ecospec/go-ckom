package ir

import "github.com/MunMunMiao/go-ckom/internal/chtype"

type SelectPlan struct {
	With                     []CTE
	Distinct                 bool
	Projections              []Projection
	From                     *TableSource
	Joins                    []JoinClause
	ArrayJoins               []ArrayJoinClause
	Prewhere, Where, GroupBy []ExprNode
	WithTotals               bool
	Having                   []ExprNode
	OrderBy                  []OrderExpr
	LimitBy                  *LimitByClause
	Limit, Offset            ExprNode
	Settings                 []Setting
	Unions                   []UnionBranch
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

type OrderExpr struct {
	Expr      ExprNode
	Direction OrderDirection
}

type LimitByClause struct {
	Limit, Offset ExprNode
	By            []ExprNode
}

type UnionKind uint8

const (
	UnionAll UnionKind = iota
	UnionDistinct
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
)

type JoinStrictness uint8

const (
	StrictnessDefault JoinStrictness = iota
	StrictnessAny
	StrictnessAll
)

type JoinClause struct {
	Kind        JoinKind
	Global      bool
	Strictness  JoinStrictness
	Source      TableSource
	On          ExprNode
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
