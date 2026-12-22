package ckom

import (
	"cmp"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/MunMunMiao/go-ckom/internal/ir"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

// Engine identifies a supported ClickHouse table engine.
type Engine interface {
	engine()
	irEngine() ir.EngineDef
}

// MergeTreeFamily permits PREWHERE and sampling.
type MergeTreeFamily interface {
	Engine
	mergeTree()
}

// FinalizableEngine permits FINAL.
type FinalizableEngine interface {
	MergeTreeFamily
	finalizable()
}

// AlterableEngine permits column alteration.
type AlterableEngine interface {
	Engine
	alterColumns()
}

// ReplicatedEngine stores a MergeTree family table with replication.
type ReplicatedEngine interface {
	MergeTreeFamily
	replicated()
}

type MergeTree struct{}

func (MergeTree) engine()       {}
func (MergeTree) mergeTree()    {}
func (MergeTree) alterColumns() {}

func (MergeTree) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineMergeTree}
}
func NewMergeTree() MergeTree {
	return MergeTree{}
}

type ReplicatedMergeTree struct {
	ZooKeeperPath string
	ReplicaName   string
}

func (ReplicatedMergeTree) engine()       {}
func (ReplicatedMergeTree) mergeTree()    {}
func (ReplicatedMergeTree) alterColumns() {}

func (ReplicatedMergeTree) replicated() {}
func (e ReplicatedMergeTree) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineMergeTree, Replicated: true, ZooKeeperPath: e.ZooKeeperPath, ReplicaName: e.ReplicaName}
}
func NewReplicatedMergeTree(zooKeeperPath string, replicaName string) ReplicatedMergeTree {
	return ReplicatedMergeTree{ZooKeeperPath: zooKeeperPath, ReplicaName: replicaName}
}

type ReplacingMergeTree struct {
	VersionColumn   string
	IsDeletedColumn string
}

func (ReplacingMergeTree) engine()       {}
func (ReplacingMergeTree) mergeTree()    {}
func (ReplacingMergeTree) alterColumns() {}
func (ReplacingMergeTree) finalizable()  {}

func (e ReplacingMergeTree) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineReplacingMergeTree, VersionColumn: e.VersionColumn, IsDeletedColumn: e.IsDeletedColumn}
}
func NewReplacingMergeTree(versionColumn string, isDeletedColumn string) ReplacingMergeTree {
	return ReplacingMergeTree{VersionColumn: versionColumn, IsDeletedColumn: isDeletedColumn}
}

type ReplicatedReplacingMergeTree struct {
	ZooKeeperPath   string
	ReplicaName     string
	VersionColumn   string
	IsDeletedColumn string
}

func (ReplicatedReplacingMergeTree) engine()       {}
func (ReplicatedReplacingMergeTree) mergeTree()    {}
func (ReplicatedReplacingMergeTree) alterColumns() {}
func (ReplicatedReplacingMergeTree) finalizable()  {}
func (ReplicatedReplacingMergeTree) replicated()   {}
func (e ReplicatedReplacingMergeTree) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineReplacingMergeTree, Replicated: true, ZooKeeperPath: e.ZooKeeperPath, ReplicaName: e.ReplicaName, VersionColumn: e.VersionColumn, IsDeletedColumn: e.IsDeletedColumn}
}
func NewReplicatedReplacingMergeTree(zooKeeperPath string, replicaName string, versionColumn string, isDeletedColumn string) ReplicatedReplacingMergeTree {
	return ReplicatedReplacingMergeTree{ZooKeeperPath: zooKeeperPath, ReplicaName: replicaName, VersionColumn: versionColumn, IsDeletedColumn: isDeletedColumn}
}

type AggregatingMergeTree struct{}

func (AggregatingMergeTree) engine()       {}
func (AggregatingMergeTree) mergeTree()    {}
func (AggregatingMergeTree) alterColumns() {}
func (AggregatingMergeTree) finalizable()  {}

func (AggregatingMergeTree) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineAggregatingMergeTree}
}
func NewAggregatingMergeTree() AggregatingMergeTree {
	return AggregatingMergeTree{}
}

type ReplicatedAggregatingMergeTree struct {
	ZooKeeperPath string
	ReplicaName   string
}

func (ReplicatedAggregatingMergeTree) engine()       {}
func (ReplicatedAggregatingMergeTree) mergeTree()    {}
func (ReplicatedAggregatingMergeTree) alterColumns() {}
func (ReplicatedAggregatingMergeTree) finalizable()  {}
func (ReplicatedAggregatingMergeTree) replicated()   {}
func (e ReplicatedAggregatingMergeTree) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineAggregatingMergeTree, Replicated: true, ZooKeeperPath: e.ZooKeeperPath, ReplicaName: e.ReplicaName}
}
func NewReplicatedAggregatingMergeTree(zooKeeperPath string, replicaName string) ReplicatedAggregatingMergeTree {
	return ReplicatedAggregatingMergeTree{ZooKeeperPath: zooKeeperPath, ReplicaName: replicaName}
}

type SummingMergeTree struct{ Columns []string }

func (SummingMergeTree) engine()       {}
func (SummingMergeTree) mergeTree()    {}
func (SummingMergeTree) alterColumns() {}
func (SummingMergeTree) finalizable()  {}

func (e SummingMergeTree) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineSummingMergeTree, SummingColumns: slices.Clone(e.Columns)}
}
func NewSummingMergeTree(columns ...string) SummingMergeTree {
	return SummingMergeTree{Columns: slices.Clone(columns)}
}

type ReplicatedSummingMergeTree struct {
	ZooKeeperPath string
	ReplicaName   string
	Columns       []string
}

func (ReplicatedSummingMergeTree) engine()       {}
func (ReplicatedSummingMergeTree) mergeTree()    {}
func (ReplicatedSummingMergeTree) alterColumns() {}
func (ReplicatedSummingMergeTree) finalizable()  {}
func (ReplicatedSummingMergeTree) replicated()   {}
func (e ReplicatedSummingMergeTree) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineSummingMergeTree, Replicated: true, ZooKeeperPath: e.ZooKeeperPath, ReplicaName: e.ReplicaName, SummingColumns: slices.Clone(e.Columns)}
}
func NewReplicatedSummingMergeTree(zooKeeperPath string, replicaName string, columns ...string) ReplicatedSummingMergeTree {
	return ReplicatedSummingMergeTree{ZooKeeperPath: zooKeeperPath, ReplicaName: replicaName, Columns: slices.Clone(columns)}
}

type CollapsingMergeTree struct{ SignColumn string }

func (CollapsingMergeTree) engine()       {}
func (CollapsingMergeTree) mergeTree()    {}
func (CollapsingMergeTree) alterColumns() {}
func (CollapsingMergeTree) finalizable()  {}

func (e CollapsingMergeTree) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineCollapsingMergeTree, SignColumn: e.SignColumn}
}
func NewCollapsingMergeTree(signColumn string) CollapsingMergeTree {
	return CollapsingMergeTree{SignColumn: signColumn}
}

type ReplicatedCollapsingMergeTree struct {
	ZooKeeperPath string
	ReplicaName   string
	SignColumn    string
}

func (ReplicatedCollapsingMergeTree) engine()       {}
func (ReplicatedCollapsingMergeTree) mergeTree()    {}
func (ReplicatedCollapsingMergeTree) alterColumns() {}
func (ReplicatedCollapsingMergeTree) finalizable()  {}
func (ReplicatedCollapsingMergeTree) replicated()   {}
func (e ReplicatedCollapsingMergeTree) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineCollapsingMergeTree, Replicated: true, ZooKeeperPath: e.ZooKeeperPath, ReplicaName: e.ReplicaName, SignColumn: e.SignColumn}
}
func NewReplicatedCollapsingMergeTree(zooKeeperPath string, replicaName string, signColumn string) ReplicatedCollapsingMergeTree {
	return ReplicatedCollapsingMergeTree{ZooKeeperPath: zooKeeperPath, ReplicaName: replicaName, SignColumn: signColumn}
}

type VersionedCollapsingMergeTree struct {
	SignColumn    string
	VersionColumn string
}

func (VersionedCollapsingMergeTree) engine()       {}
func (VersionedCollapsingMergeTree) mergeTree()    {}
func (VersionedCollapsingMergeTree) alterColumns() {}
func (VersionedCollapsingMergeTree) finalizable()  {}

func (e VersionedCollapsingMergeTree) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineVersionedCollapsingMergeTree, SignColumn: e.SignColumn, VersionColumn: e.VersionColumn}
}
func NewVersionedCollapsingMergeTree(signColumn string, versionColumn string) VersionedCollapsingMergeTree {
	return VersionedCollapsingMergeTree{SignColumn: signColumn, VersionColumn: versionColumn}
}

type ReplicatedVersionedCollapsingMergeTree struct {
	ZooKeeperPath string
	ReplicaName   string
	SignColumn    string
	VersionColumn string
}

func (ReplicatedVersionedCollapsingMergeTree) engine()       {}
func (ReplicatedVersionedCollapsingMergeTree) mergeTree()    {}
func (ReplicatedVersionedCollapsingMergeTree) alterColumns() {}
func (ReplicatedVersionedCollapsingMergeTree) finalizable()  {}
func (ReplicatedVersionedCollapsingMergeTree) replicated()   {}
func (e ReplicatedVersionedCollapsingMergeTree) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineVersionedCollapsingMergeTree, Replicated: true, ZooKeeperPath: e.ZooKeeperPath, ReplicaName: e.ReplicaName, SignColumn: e.SignColumn, VersionColumn: e.VersionColumn}
}
func NewReplicatedVersionedCollapsingMergeTree(zooKeeperPath string, replicaName string, signColumn string, versionColumn string) ReplicatedVersionedCollapsingMergeTree {
	return ReplicatedVersionedCollapsingMergeTree{ZooKeeperPath: zooKeeperPath, ReplicaName: replicaName, SignColumn: signColumn, VersionColumn: versionColumn}
}

type GraphiteMergeTree struct{ ConfigName string }

func (GraphiteMergeTree) engine()       {}
func (GraphiteMergeTree) mergeTree()    {}
func (GraphiteMergeTree) alterColumns() {}

func (e GraphiteMergeTree) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineGraphiteMergeTree, GraphiteConfig: e.ConfigName}
}
func NewGraphiteMergeTree(configName string) GraphiteMergeTree {
	return GraphiteMergeTree{ConfigName: configName}
}

type ReplicatedGraphiteMergeTree struct {
	ZooKeeperPath string
	ReplicaName   string
	ConfigName    string
}

func (ReplicatedGraphiteMergeTree) engine()       {}
func (ReplicatedGraphiteMergeTree) mergeTree()    {}
func (ReplicatedGraphiteMergeTree) alterColumns() {}

func (ReplicatedGraphiteMergeTree) replicated() {}
func (e ReplicatedGraphiteMergeTree) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineGraphiteMergeTree, Replicated: true, ZooKeeperPath: e.ZooKeeperPath, ReplicaName: e.ReplicaName, GraphiteConfig: e.ConfigName}
}
func NewReplicatedGraphiteMergeTree(zooKeeperPath string, replicaName string, configName string) ReplicatedGraphiteMergeTree {
	return ReplicatedGraphiteMergeTree{ZooKeeperPath: zooKeeperPath, ReplicaName: replicaName, ConfigName: configName}
}

type CoalescingMergeTree struct{ Columns []string }

func (CoalescingMergeTree) engine()       {}
func (CoalescingMergeTree) mergeTree()    {}
func (CoalescingMergeTree) alterColumns() {}

func (e CoalescingMergeTree) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineCoalescingMergeTree, SummingColumns: slices.Clone(e.Columns)}
}
func NewCoalescingMergeTree(columns ...string) CoalescingMergeTree {
	return CoalescingMergeTree{Columns: slices.Clone(columns)}
}

type ReplicatedCoalescingMergeTree struct {
	ZooKeeperPath string
	ReplicaName   string
	Columns       []string
}

func (ReplicatedCoalescingMergeTree) engine()       {}
func (ReplicatedCoalescingMergeTree) mergeTree()    {}
func (ReplicatedCoalescingMergeTree) alterColumns() {}

func (ReplicatedCoalescingMergeTree) replicated() {}
func (e ReplicatedCoalescingMergeTree) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineCoalescingMergeTree, Replicated: true, ZooKeeperPath: e.ZooKeeperPath, ReplicaName: e.ReplicaName, SummingColumns: slices.Clone(e.Columns)}
}
func NewReplicatedCoalescingMergeTree(zooKeeperPath string, replicaName string, columns ...string) ReplicatedCoalescingMergeTree {
	return ReplicatedCoalescingMergeTree{ZooKeeperPath: zooKeeperPath, ReplicaName: replicaName, Columns: slices.Clone(columns)}
}

type Memory struct{}

func (Memory) engine() {}

func (Memory) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineMemory}
}
func NewMemory() Memory {
	return Memory{}
}

type Log struct{}

func (Log) engine() {}

func (Log) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineLog}
}
func NewLog() Log {
	return Log{}
}

type TinyLog struct{}

func (TinyLog) engine() {}

func (TinyLog) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineTinyLog}
}
func NewTinyLog() TinyLog {
	return TinyLog{}
}

type StripeLog struct{}

func (StripeLog) engine() {}

func (StripeLog) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineStripeLog}
}
func NewStripeLog() StripeLog {
	return StripeLog{}
}

type Distributed struct {
	Cluster     string
	Database    string
	Table       string
	ShardingKey AnyExpr
	Policy      string
}

func (Distributed) engine() {}

func (e Distributed) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineDistributed, DistributedCluster: e.Cluster, DistributedDatabase: e.Database, DistributedTable: e.Table, DistributedShardingKey: node(e.ShardingKey), DistributedPolicy: e.Policy}
}
func NewDistributed(cluster string, database string, table string, shardingKey AnyExpr, policy string) Distributed {
	return Distributed{Cluster: cluster, Database: database, Table: table, ShardingKey: shardingKey, Policy: policy}
}

type Buffer struct {
	Database  string
	Table     string
	NumLayers uint64
	MinTime   uint64
	MaxTime   uint64
	MinRows   uint64
	MaxRows   uint64
	MinBytes  uint64
	MaxBytes  uint64
}

func (Buffer) engine() {}

func (e Buffer) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineBuffer, BufferDatabase: e.Database, BufferTable: e.Table, BufferNumLayers: e.NumLayers, BufferMinTime: e.MinTime, BufferMaxTime: e.MaxTime, BufferMinRows: e.MinRows, BufferMaxRows: e.MaxRows, BufferMinBytes: e.MinBytes, BufferMaxBytes: e.MaxBytes}
}
func NewBuffer(database string, table string, numLayers uint64, minTime uint64, maxTime uint64, minRows uint64, maxRows uint64, minBytes uint64, maxBytes uint64) Buffer {
	return Buffer{Database: database, Table: table, NumLayers: numLayers, MinTime: minTime, MaxTime: maxTime, MinRows: minRows, MaxRows: maxRows, MinBytes: minBytes, MaxBytes: maxBytes}
}

type NullEngine struct{}

func (NullEngine) engine() {}

func (NullEngine) irEngine() ir.EngineDef {
	return ir.EngineDef{Kind: ir.EngineNull}
}
func NewNullEngine() NullEngine {
	return NullEngine{}
}

// IndexDef describes a table's data-skipping index.
type IndexDef struct {
	Name        string
	Expr        AnyExpr
	Type        string
	Args        []AnyExpr
	Granularity uint64
}

func Index(name string, expr AnyExpr, kind string, granularity uint64, args ...AnyExpr) IndexDef {
	return IndexDef{Name: name, Expr: expr, Type: kind, Args: slices.Clone(args), Granularity: granularity}
}

// ProjectionDef describes a stored table projection.
type ProjectionDef struct {
	Name   string
	Select AnyQuery
}

type Setting struct {
	Key   string
	Value any
	Expr  AnyExpr
}

func SettingKV(key string, value any) Setting      { return Setting{Key: key, Value: value} }
func SettingExpr(key string, expr AnyExpr) Setting { return Setting{Key: key, Expr: expr} }

func lowerSettings(settings []Setting, refs *[]ir.ColumnRef) ([]ir.Setting, error) {
	out := make([]ir.Setting, len(settings))
	var err error
	for i, s := range settings {
		var n ir.ExprNode
		var lowerErr error
		if s.Expr != nil {
			n, lowerErr = ddlExpr(nil, s.Expr, refs)
		}
		err = cmp.Or(err, lowerErr, sqllex.ValidateIdentifierRole(s.Key, "setting"))
		out[i] = ir.Setting{Key: s.Key, Value: s.Value, Expr: n}
	}
	return out, err
}

func ddlExpr(err error, expr AnyExpr, refs *[]ir.ColumnRef) (ir.ExprNode, error) {
	d := dataOf(expr)
	if refs != nil {
		*refs = append(*refs, d.refs...)
	}
	return d.node, cmp.Or(err, d.err)
}

func ddlExprs(exprs []AnyExpr, refs *[]ir.ColumnRef) ([]ir.ExprNode, error) {
	out := make([]ir.ExprNode, len(exprs))
	var err error
	for i, e := range exprs {
		out[i], err = ddlExpr(err, e, refs)
	}
	return out, err
}

// TableRef identifies a table independently of a registered schema.
type TableRef struct{ Database, Name string }

func (t TableRef) irRef() ir.TableRef             { return ir.TableRef{Database: t.Database, Name: t.Name} }
func (t TableRef) tableTarget() (TableRef, error) { return t, t.validate() }
func (t TableRef) validate() error {
	if t.Database != "" {
		if err := ValidateIdentifier(t.Database); err != nil {
			return err
		}
	}
	return ValidateIdentifier(t.Name)
}
func (t TableRef) qualified() string {
	if t.Database == "" {
		return t.Name
	}
	return t.Database + "." + t.Name
}

type TableOptions struct {
	Columns                          []AnyColumn
	Constraints                      []Constraint
	OrderBy, PartitionBy, PrimaryKey []AnyExpr
	SampleBy                         AnyExpr
	TTL                              []AnyExpr
	Settings                         []Setting
	OnCluster                        string
	Indices                          []IndexDef
	Projections                      []ProjectionDef
	Comment                          string
	Temporary                        bool
	OrReplace                        bool
	CloneAs                          *TableRef
	EmptyAs                          *TableRef
	AsTable                          *TableRef
	AsTableFn                        *TableFunction
	AsSelect                         AnyQuery
	DependsOn                        []TableRef
}

// AnyTable is the heterogeneous form of a table definition.
type AnyTable interface {
	Relation
	MaterializedViewTarget
	irTable() (ir.TableDef, error)
}

// TableSource is a table relation with a known engine capability.
type TableSource[E Engine] interface {
	AnyTable
	tableEngineType() E
	bindingOwner() uint64
}

// Table is a schema definition and a readable query source.
type Table[E Engine] struct {
	engine  E
	def     ir.TableDef
	source  *ir.TableSource
	batch   *defaultBatch
	columns []AnyColumn
	err     error
}

// AliasedTable is an independently addressable occurrence of a table.
type AliasedTable[E Engine] struct {
	table Table[E]
	alias string
	id    uint64
	err   error
}

var sourceIDs atomic.Uint64

func nextSourceID() uint64 { return sourceIDs.Add(1) }

// TableBuilder collects columns before publishing an immutable table.
type TableBuilder[E Engine] struct {
	table   Table[E]
	columns []AnyColumn
}

func NewTable[E Engine](name string, engine E, opts ...TableOptions) Table[E] {
	return NewTableIn("", name, engine, opts...)
}
func NewTableIn[E Engine](database, name string, engine E, opts ...TableOptions) Table[E] {
	return NewTableBuilderIn(database, name, engine).Build(opts...)
}

func NewTableBuilder[E Engine](name string, engine E) *TableBuilder[E] {
	return NewTableBuilderIn("", name, engine)
}
func NewTableBuilderIn[E Engine](database, name string, engine E) *TableBuilder[E] {
	def := ir.TableDef{Database: database, Name: name, SourceID: nextSourceID()}
	if !isNil(engine) {
		def.Engine = engine.irEngine()
	}
	return &TableBuilder[E]{table: Table[E]{engine: engine, def: def}}
}

// AddColumn binds a column to the builder's table and registers it.
func AddColumn[E Engine, C BindableColumn[C]](tb *TableBuilder[E], col C) C {
	if tb == nil {
		return col
	}
	bound := ColFrom[E](tb.table, col)
	tb.columns = append(tb.columns, bound)
	return bound
}

func (tb *TableBuilder[E]) Build(opts ...TableOptions) Table[E] {
	if tb == nil {
		return Table[E]{err: invalidConfig("missing table builder")}
	}
	var options TableOptions
	if len(opts) != 0 {
		options = opts[0]
	}
	options.Columns = append(slices.Clone(tb.columns), options.Columns...)
	t := tb.table.WithOptions(options)
	if len(opts) > 1 {
		t.err = cmp.Or(t.err, fmt.Errorf("expected at most one table options value"))
	}
	return t
}

func (t Table[E]) Name() string         { return t.def.Name }
func (t Table[E]) Database() string     { return t.def.Database }
func (t Table[E]) Ref() TableRef        { return TableRef{Database: t.def.Database, Name: t.def.Name} }
func (t Table[E]) tableEngineType() E   { return t.engine }
func (t Table[E]) bindingOwner() uint64 { return t.def.SourceID }

func (t Table[E]) tableTarget() (TableRef, error) { return t.Ref(), cmp.Or(t.err, t.Ref().validate()) }
func (t Table[E]) irTable() (ir.TableDef, error) {
	if t.err != nil {
		return t.def, t.err
	}
	if t.def.SourceID == 0 {
		return t.def, fmt.Errorf("missing table definition")
	}
	return t.def, nil
}

func (t Table[E]) relationSource() (ir.TableSource, error) {
	if t.source != nil {
		return *t.source, t.err
	}
	d, err := t.irTable()
	return ir.TableSource{Table: new(d), SourceID: d.SourceID}, err
}

func (t Table[E]) As(alias string) AliasedTable[E] {
	return AliasedTable[E]{table: t, alias: alias, id: nextSourceID(), err: ValidateIdentifier(alias)}
}
func Alias[E Engine](t Table[E], alias string) AliasedTable[E] { return t.As(alias) }

func (t AliasedTable[E]) Name() string         { return t.alias }
func (t AliasedTable[E]) Ref() TableRef        { return t.table.Ref() }
func (t AliasedTable[E]) tableEngineType() E   { return t.table.engine }
func (t AliasedTable[E]) bindingOwner() uint64 { return t.table.bindingOwner() }
func (t AliasedTable[E]) tableTarget() (TableRef, error) {
	return t.Ref(), fmt.Errorf("aliased table cannot be a materialized view target")
}
func (t AliasedTable[E]) irTable() (ir.TableDef, error) {
	d, err := t.table.irTable()
	d.Alias, d.OriginalName, d.SourceID = t.alias, d.Name, t.id
	return d, cmp.Or(err, t.err)
}
func (t AliasedTable[E]) relationSource() (ir.TableSource, error) {
	d, err := t.irTable()
	return ir.TableSource{Table: new(d), Alias: t.alias, SourceID: t.id}, err
}

func ColFrom[E Engine, C BindableColumn[C]](src TableSource[E], col C) C {
	if isNil(col) {
		return col
	}
	owner := col.columnStateValue().owner
	source, err := sourceOf(src)
	if err != nil || source.Table == nil {
		return col.bindColumn(owner, 0, "", "")
	}
	base := src.bindingOwner()
	if owner != 0 && owner != base {
		return col.bindColumn(owner, 0, "", "")
	}
	return col.bindColumn(base, source.SourceID, source.Table.Name, source.Alias)
}

func BindWritable[E Engine, T any](src TableSource[E], col WritableCol[T]) WritableCol[T] {
	return ColFrom[E](src, col)
}
func BindComputed[E Engine, T any](src TableSource[E], col ComputedCol[T]) ComputedCol[T] {
	return ColFrom[E](src, col)
}
func BindEphemeral[E Engine, T any](src TableSource[E], col EphemeralCol[T]) EphemeralCol[T] {
	return ColFrom[E](src, col)
}

// WithOptions replaces table options while preserving the table's identity.
// A nil Columns slice retains the current columns.
func (t Table[E]) WithOptions(opts TableOptions) Table[E] {
	if opts.Columns != nil {
		t.columns = slices.Clone(opts.Columns)
	}
	d := ir.TableDef{
		Engine: t.def.Engine, Database: t.def.Database, Name: t.def.Name, SourceID: t.def.SourceID,
		HasOrderBy: opts.OrderBy != nil, OnCluster: opts.OnCluster, Comment: opts.Comment,
		Temporary: opts.Temporary, OrReplace: opts.OrReplace,
	}
	t.err = t.Ref().validate()
	hasSourceSpec := opts.CloneAs != nil || opts.EmptyAs != nil || opts.AsTable != nil || opts.AsTableFn != nil
	if d.Engine.IsZero() && !hasSourceSpec {
		t.err = cmp.Or(t.err, fmt.Errorf("missing table engine"))
	}
	if opts.OnCluster != "" {
		t.err = cmp.Or(t.err, ValidateIdentifier(opts.OnCluster))
	}

	var refs []ir.ColumnRef
	var err error
	var names map[string]bool
	d.Columns, names, err = lowerColumns(t.columns, d.SourceID, &refs)
	t.err = cmp.Or(t.err, err)
	for _, group := range []struct {
		in  []AnyExpr
		out *[]ir.ExprNode
	}{
		{opts.OrderBy, &d.OrderBy}, {opts.PartitionBy, &d.PartitionBy}, {opts.PrimaryKey, &d.PrimaryKey}, {opts.TTL, &d.TTL},
	} {
		*group.out, err = ddlExprs(group.in, &refs)
		t.err = cmp.Or(t.err, err)
	}
	if opts.SampleBy != nil {
		d.SampleBy, t.err = ddlExpr(t.err, opts.SampleBy, &refs)
	}
	d.Settings, err = lowerSettings(opts.Settings, &refs)
	t.err = cmp.Or(t.err, err)
	if engine, ok := any(t.engine).(Distributed); ok && engine.ShardingKey != nil {
		d.Engine.DistributedShardingKey, t.err = ddlExpr(t.err, engine.ShardingKey, &refs)
	}
	if engine, ok := any(t.engine).(CustomEngine); ok {
		if hasSourceSpec && engine.Name == "" && len(engine.Args) == 0 {
			d.Engine = ir.EngineDef{}
		} else {
			t.err = cmp.Or(t.err, sqllex.ValidateIdentifierRole(engine.Name, "engine"))
			if len(engine.Args) != 0 {
				d.Engine.CustomArgs, err = ddlExprs(engine.Args, &refs)
				t.err = cmp.Or(t.err, err)
			}
		}
	}
	d.Indices = make([]ir.IndexDef, len(opts.Indices))
	for i, index := range opts.Indices {
		n, err := ddlExpr(nil, index.Expr, &refs)
		args, argErr := ddlExprs(index.Args, &refs)
		t.err = cmp.Or(t.err, err, argErr)
		d.Indices[i] = ir.IndexDef{Name: index.Name, Expr: n, Type: index.Type, Args: args, Granularity: index.Granularity}
	}
	d.Projections = make([]ir.ProjectionDef, len(opts.Projections))
	for i, projection := range opts.Projections {
		p, err := ddlProjectionPlan(projection.Select, d.SourceID, names)
		t.err = cmp.Or(t.err, err)
		d.Projections[i] = ir.ProjectionDef{Name: projection.Name, Select: p}
	}
	if len(opts.Constraints) != 0 {
		d.Constraints, err = lowerConstraints(opts.Constraints, &refs)
		t.err = cmp.Or(t.err, err)
	}
	if opts.CloneAs != nil {
		t.err = cmp.Or(t.err, opts.CloneAs.validate())
		d.CloneAs = new(opts.CloneAs.irRef())
	}
	if opts.EmptyAs != nil {
		t.err = cmp.Or(t.err, opts.EmptyAs.validate())
		d.EmptyAs = new(opts.EmptyAs.irRef())
	}
	if opts.AsTable != nil {
		t.err = cmp.Or(t.err, opts.AsTable.validate())
		d.AsTable = new(opts.AsTable.irRef())
	}
	if opts.AsTableFn != nil {
		src, fnErr := opts.AsTableFn.relationSource()
		t.err = cmp.Or(t.err, fnErr)
		d.AsTableFunc = src.TableFunc
	}
	if opts.AsSelect != nil {
		p, selErr := planOf(opts.AsSelect)
		t.err = cmp.Or(t.err, selErr)
		d.AsSelect = p
	}
	for _, dep := range opts.DependsOn {
		t.err = cmp.Or(t.err, dep.validate())
		d.DependsOn = append(d.DependsOn, dep.irRef())
	}
	t.err = cmp.Or(t.err, validateDDLRefs(refs, d.SourceID, names))
	t.def = d
	t.source, t.batch = &ir.TableSource{Table: &d, SourceID: d.SourceID}, new(defaultBatch)
	return t
}

func lowerColumns(cols []AnyColumn, source uint64, refs *[]ir.ColumnRef) ([]ir.ColumnDef, map[string]bool, error) {
	names := make(map[string]bool, len(cols))
	defs := make([]ir.ColumnDef, 0, len(cols))
	for _, col := range cols {
		if isNil(col) {
			return nil, nil, fmt.Errorf("missing table column")
		}
		d := col.columnStateValue()
		if err := cmp.Or(d.err, d.keyErr, d.defaultExpr.err, d.codec.err, d.ttl.err); err != nil {
			return nil, nil, err
		}
		if d.owner != 0 && (d.owner != source || d.ref.SourceID != source) {
			return nil, nil, fmt.Errorf("column %q belongs to a different table source", d.def.Name)
		}
		if err := addPhysicalName(names, d.def.Name); err != nil {
			return nil, nil, err
		}
		for _, field := range d.def.Type.NestedFields() {
			if err := addPhysicalName(names, d.def.Name+"."+field.Name); err != nil {
				return nil, nil, err
			}
		}
		*refs = append(*refs, d.defaultExpr.refs...)
		*refs = append(*refs, d.codec.refs...)
		*refs = append(*refs, d.ttl.refs...)
		defs = append(defs, d.def)
	}
	return defs, names, nil
}

func addPhysicalName(names map[string]bool, name string) error {
	if names[name] {
		return fmt.Errorf("duplicate physical column %q", name)
	}
	names[name] = true
	return nil
}

func validateDDLRefs(refs []ir.ColumnRef, id uint64, names map[string]bool) error {
	for _, ref := range refs {
		if ref.SourceID != 0 && ref.SourceID != id {
			return fmt.Errorf("DDL column %q belongs to a different source", ref.Name)
		}
		if !names[ref.Name] {
			return fmt.Errorf("unknown DDL column %q", ref.Name)
		}
	}
	return nil
}

// MaterializedViewTarget is a table or table reference usable in TO.
type MaterializedViewTarget interface{ tableTarget() (TableRef, error) }

type MaterializedViewOptions struct {
	To                    MaterializedViewTarget
	Engine                Engine
	Select                AnyQuery
	Populate, IfNotExists bool
	OrReplace             bool
	Refresh               *RefreshOptions
	OnCluster             string
	Settings              []Setting
	Comment               string
}

type MaterializedView struct {
	def ir.MaterializedViewDef
	err error
}

func NewMaterializedView(name string, opts MaterializedViewOptions) MaterializedView {
	return NewMaterializedViewIn("", name, opts)
}
func NewMaterializedViewIn(database, name string, opts MaterializedViewOptions) MaterializedView {
	d := ir.MaterializedViewDef{
		Database: database, Name: name, Populate: opts.Populate, IfNotExists: opts.IfNotExists,
		OrReplace: opts.OrReplace, OnCluster: opts.OnCluster, Comment: opts.Comment,
	}
	ref := TableRef{Database: database, Name: name}
	err := ref.validate()
	var selectErr, settingsErr, refreshErr error
	d.Select, selectErr = planOf(opts.Select)
	d.Settings, settingsErr = lowerSettings(opts.Settings, nil)
	if opts.Refresh != nil {
		d.Refresh, refreshErr = lowerRefreshOptions(opts.Refresh)
	}
	err = cmp.Or(err, selectErr, settingsErr, refreshErr)
	if !isNil(opts.Engine) {
		d.Engine = opts.Engine.irEngine()
		if e, ok := opts.Engine.(Distributed); ok && e.ShardingKey != nil {
			_, err = ddlExpr(err, e.ShardingKey, nil)
		}
		if e, ok := opts.Engine.(CustomEngine); ok {
			err = cmp.Or(err, sqllex.ValidateIdentifierRole(e.Name, "engine"))
			if len(e.Args) != 0 {
				var args []ir.ExprNode
				var argErr error
				args, argErr = ddlExprs(e.Args, nil)
				d.Engine.CustomArgs = args
				err = cmp.Or(err, argErr)
			}
		}
	}
	if !isNil(opts.To) {
		target, targetErr := opts.To.tableTarget()
		d.ToDatabase, d.ToTable = target.Database, target.Name
		err = cmp.Or(err, targetErr)
		if table, ok := opts.To.(AnyTable); ok && targetErr == nil {
			def, defErr := table.irTable()
			err = cmp.Or(err, defErr)
			if len(def.Columns) != 0 {
				d.To = &def
			}
		}
	}
	return MaterializedView{def: d, err: err}
}
func (mv MaterializedView) Ref() TableRef {
	return TableRef{Database: mv.def.Database, Name: mv.def.Name}
}
func (mv MaterializedView) irView() (ir.MaterializedViewDef, error) {
	return mv.def, cmp.Or(mv.err, mv.Ref().validate())
}

// Schema holds a registry that can be snapshotted while registrations proceed.
type Schema struct{ state *schemaState }
type schemaState struct {
	mu    sync.RWMutex
	names map[TableRef]bool
	def   ir.SchemaDef
}

func NewSchema() Schema { return Schema{state: &schemaState{names: make(map[TableRef]bool)}} }

func (s *Schema) register(ref TableRef, add func(*ir.SchemaDef)) error {
	if s.state == nil {
		*s = NewSchema()
	}
	state := s.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.names[ref] {
		return fmt.Errorf("duplicate schema object %s", ref.qualified())
	}
	state.names[ref] = true
	add(&state.def)
	return nil
}

func (s *Schema) RegisterTable(t AnyTable) error {
	if isNil(t) {
		return validationError("register table", fmt.Errorf("missing table"))
	}
	d, err := t.irTable()
	if err == nil && d.Alias != "" {
		err = fmt.Errorf("cannot register an aliased table")
	}
	if err == nil {
		err = s.register(TableRef{Database: d.Database, Name: d.Name}, func(schema *ir.SchemaDef) {
			schema.Tables = append(schema.Tables, d)
		})
	}
	if err != nil {
		return validationError("register table", err)
	}
	return nil
}

func (s *Schema) RegisterMaterializedView(mv MaterializedView) error {
	d, err := mv.irView()
	if err == nil {
		err = s.register(mv.Ref(), func(schema *ir.SchemaDef) { schema.MaterializedViews = append(schema.MaterializedViews, d) })
	}
	if err != nil {
		return validationError("register materialized view", err)
	}
	return nil
}

func (s *Schema) MustRegisterTable(t AnyTable) {
	if err := s.RegisterTable(t); err != nil {
		panic(err)
	}
}
func (s *Schema) MustRegisterMaterializedView(mv MaterializedView) {
	if err := s.RegisterMaterializedView(mv); err != nil {
		panic(err)
	}
}

func (s Schema) irSchema() ir.SchemaDef {
	if s.state == nil {
		return ir.SchemaDef{}
	}
	s.state.mu.RLock()
	defer s.state.mu.RUnlock()
	return ir.SchemaDef{
		Tables:            slices.Clone(s.state.def.Tables),
		MaterializedViews: slices.Clone(s.state.def.MaterializedViews),
	}
}
