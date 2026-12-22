package ir

import (
	"strings"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
)

type ConstraintKind uint8

const (
	ConstraintCheck ConstraintKind = iota + 1
	ConstraintAssume
)

type ConstraintDef struct {
	Name string
	Kind ConstraintKind
	Expr ExprNode
}

type TableDef struct {
	Engine                              EngineDef
	Database, Name, Alias, OriginalName string
	SourceID                            uint64
	Columns                             []ColumnDef
	Constraints                         []ConstraintDef
	OrderBy                             []ExprNode
	HasOrderBy                          bool
	PartitionBy, PrimaryKey             []ExprNode
	SampleBy                            ExprNode
	TTL                                 []ExprNode
	Settings                            []Setting
	OnCluster                           string
	Indices                             []IndexDef
	Projections                         []ProjectionDef
	Comment                             string
	Temporary                           bool
	OrReplace                           bool
	CloneAs                             *TableRef
	EmptyAs                             *TableRef
	AsTable                             *TableRef
	AsTableFunc                         *FuncCall
	AsSelect                            *SelectPlan
	DependsOn                           []TableRef
}

type ColumnDef struct {
	Name, Key        string
	Type             chtype.TypeDesc
	Role             ColumnRole
	DefaultMode      DefaultMode
	DefaultValue     any
	DefaultExpr      ExprNode
	Codecs           []CodecSpec
	TTL              ExprNode
	Comment          string
	HasComment       bool
	Nested           []ColumnDef
	RequiredOnInsert bool
}

// RequiredForInsert reports whether an insert must supply the column. Without a
// declared default, ClickHouse silently stores the type's default value.
func (c ColumnDef) RequiredForInsert() bool {
	if c.generated() {
		return false
	}
	return c.RequiredOnInsert || c.DefaultMode == DefaultNone && c.Role != ColumnEphemeral && len(nestedFields(c)) == 0
}

type ColumnRole uint8

const (
	ColumnWritable ColumnRole = iota
	ColumnMaterialized
	ColumnAlias
	ColumnEphemeral
)

type DefaultMode uint8

const (
	DefaultNone DefaultMode = iota
	DefaultValue
	DefaultExpr
	DefaultMaterialized
	DefaultAlias
	DefaultEphemeral
)

type EngineKind uint8

const (
	EngineMergeTree EngineKind = iota + 1
	EngineReplacingMergeTree
	EngineAggregatingMergeTree
	EngineSummingMergeTree
	EngineCollapsingMergeTree
	EngineVersionedCollapsingMergeTree
	EngineGraphiteMergeTree
	EngineCoalescingMergeTree
	EngineMemory
	EngineLog
	EngineTinyLog
	EngineStripeLog
	EngineDistributed
	EngineBuffer
	EngineNull
	EngineCustom
)

type EngineDef struct {
	Kind                                                                                                        EngineKind
	Replicated                                                                                                  bool
	ZooKeeperPath, ReplicaName                                                                                  string
	VersionColumn, IsDeletedColumn                                                                              string
	SummingColumns                                                                                              []string
	SignColumn, GraphiteConfig                                                                                  string
	DistributedCluster, DistributedDatabase, DistributedTable                                                   string
	DistributedShardingKey                                                                                      ExprNode
	DistributedPolicy                                                                                           string
	BufferDatabase, BufferTable                                                                                 string
	BufferNumLayers, BufferMinTime, BufferMaxTime, BufferMinRows, BufferMaxRows, BufferMinBytes, BufferMaxBytes uint64
	CustomName                                                                                                  string
	CustomArgs                                                                                                  []ExprNode
}

func (e EngineDef) IsZero() bool { return e.Kind == 0 }
func (e EngineDef) IsMergeTreeFamily() bool {
	if e.Kind == EngineCustom {
		return strings.HasSuffix(e.CustomName, "MergeTree")
	}
	return e.Kind >= EngineMergeTree && e.Kind <= EngineCoalescingMergeTree
}
func (e EngineDef) SupportsFinal() bool {
	if e.Kind == EngineCustom {
		return strings.Contains(e.CustomName, "ReplacingMergeTree") ||
			strings.Contains(e.CustomName, "AggregatingMergeTree") ||
			strings.Contains(e.CustomName, "SummingMergeTree") ||
			strings.Contains(e.CustomName, "CollapsingMergeTree") ||
			strings.Contains(e.CustomName, "VersionedCollapsingMergeTree")
	}
	return e.Kind >= EngineReplacingMergeTree && e.Kind <= EngineVersionedCollapsingMergeTree
}
func (e EngineDef) SupportsSampling() bool { return e.IsMergeTreeFamily() }
func (e EngineDef) SupportsPrewhere() bool { return e.IsMergeTreeFamily() }
func (e EngineDef) IsReplicated() bool {
	return e.Replicated || (e.Kind == EngineCustom && strings.HasPrefix(e.CustomName, "Replicated"))
}
func (e EngineDef) AllowedInTemporary() bool {
	return !e.IsReplicated() && (e.Kind <= EngineNull || e.Kind == EngineCustom)
}

type IndexDef struct {
	Name        string
	Expr        ExprNode
	Type        string
	Args        []ExprNode
	Granularity uint64
}
type ProjectionDef struct {
	Name   string
	Select *SelectPlan
}
type CodecSpec struct {
	Name string
	Args []ExprNode
}
type Setting struct {
	Key   string
	Value any
	Expr  ExprNode
}
type TableRef struct{ Database, Name string }
type RefreshMode uint8

const (
	RefreshEvery RefreshMode = iota + 1
	RefreshAfter
)

type RefreshClause struct {
	Mode      RefreshMode
	Interval  cktype.Interval
	Offset    *cktype.Interval
	Randomize *cktype.Interval
	DependsOn []TableRef
	Settings  []Setting
	Append    bool
}

type MaterializedViewDef struct {
	Database, Name, ToDatabase, ToTable string
	To                                  *TableDef // Nil when the target schema is unknown.
	Engine                              EngineDef
	Select                              *SelectPlan
	Populate, IfNotExists, OrReplace    bool
	OnCluster                           string
	Refresh                             *RefreshClause
	Settings                            []Setting
	Comment                             string
}
type SchemaDef struct {
	Tables            []TableDef
	MaterializedViews []MaterializedViewDef
}
