package ir

import "github.com/MunMunMiao/go-ckom/internal/chtype"

type TableDef struct {
	Engine                              EngineDef
	Database, Name, Alias, OriginalName string
	SourceID                            uint64
	Columns                             []ColumnDef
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
}

func (e EngineDef) IsZero() bool { return e.Kind == 0 }
func (e EngineDef) IsMergeTreeFamily() bool {
	return e.Kind >= EngineMergeTree && e.Kind <= EngineCoalescingMergeTree
}
func (e EngineDef) SupportsFinal() bool {
	return e.Kind >= EngineReplacingMergeTree && e.Kind <= EngineVersionedCollapsingMergeTree
}
func (e EngineDef) SupportsSampling() bool   { return e.IsMergeTreeFamily() }
func (e EngineDef) SupportsPrewhere() bool   { return e.IsMergeTreeFamily() }
func (e EngineDef) IsReplicated() bool       { return e.Replicated }
func (e EngineDef) AllowedInTemporary() bool { return !e.Replicated && e.Kind <= EngineNull }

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
type MaterializedViewDef struct {
	Database, Name, ToDatabase, ToTable string
	Engine                              EngineDef
	Select                              *SelectPlan
	Populate, IfNotExists               bool
	OnCluster                           string
	Settings                            []Setting
	Comment                             string
}
type SchemaDef struct {
	Tables            []TableDef
	MaterializedViews []MaterializedViewDef
}
