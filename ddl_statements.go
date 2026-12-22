package ckom

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/ir"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

func firstOpt[T any](opts []T) T {
	var zero T
	if len(opts) != 0 {
		return opts[0]
	}
	return zero
}

func validateExprEngine(eng Engine) (ir.EngineDef, error) {
	if isNil(eng) {
		return ir.EngineDef{}, nil
	}
	def := eng.irEngine()
	var err error
	if e, ok := eng.(Distributed); ok && e.ShardingKey != nil {
		_, err = ddlExpr(err, e.ShardingKey, nil)
	}
	if e, ok := eng.(CustomEngine); ok {
		err = cmp.Or(err, sqllex.ValidateIdentifierRole(e.Name, "engine"))
		if len(e.Args) != 0 {
			var args []ir.ExprNode
			var argErr error
			args, argErr = ddlExprs(e.Args, nil)
			def.CustomArgs = args
			err = cmp.Or(err, argErr)
		}
	}
	return def, err
}

// --- Databases & Views ---

type DatabaseOptions struct {
	IfNotExists bool
	OnCluster   string
	Engine      Engine
	Comment     string
}

func CompileCreateDatabase(name string, opts ...DatabaseOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	eng, err := validateExprEngine(o.Engine)
	if err != nil {
		return CompiledDDL{}, validationError("create database", err)
	}
	q, err := ddlCompiler.CompileCreateDatabase(ir.DatabaseDef{
		Name: name, IfNotExists: o.IfNotExists, OnCluster: o.OnCluster, Engine: eng, Comment: o.Comment,
	})
	return createDDL(q, err, "create database")
}

func CompileDropDatabase(name string, opts ...DropOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	q, err := ddlCompiler.CompileDropDatabase(name, ir.DropOptions(o))
	return createDDL(q, err, "drop database")
}

type AlterDatabaseOptions struct {
	OnCluster string
	Settings  []Setting
}

func CompileAlterDatabase(name string, opts AlterDatabaseOptions) (CompiledDDL, error) {
	settings, err := lowerSettings(opts.Settings, nil)
	if err != nil {
		return CompiledDDL{}, validationError("alter database", err)
	}
	q, err := ddlCompiler.CompileAlterDatabase(ir.AlterDatabasePlan{
		Name: name, OnCluster: opts.OnCluster, Settings: settings,
	})
	return createDDL(q, err, "alter database")
}

type ViewOptions struct {
	OrReplace   bool
	IfNotExists bool
	OnCluster   string
	Select      AnyQuery
	Comment     string
}

func CompileCreateView(name string, opts ViewOptions) (CompiledDDL, error) {
	return CompileCreateViewIn("", name, opts)
}

func CompileCreateViewIn(database, name string, opts ViewOptions) (CompiledDDL, error) {
	sel, err := planOf(opts.Select)
	if err != nil {
		return CompiledDDL{}, validationError("create view", err)
	}
	q, err := ddlCompiler.CompileCreateView(ir.ViewDef{
		Database: database, Name: name, OrReplace: opts.OrReplace, IfNotExists: opts.IfNotExists,
		OnCluster: opts.OnCluster, Select: sel, Comment: opts.Comment,
	})
	return createDDL(q, err, "create view")
}

func CompileDropView(view TableRef, opts ...DropOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	q, err := ddlCompiler.CompileDropView(view.irRef(), ir.DropOptions(o))
	return createDDL(q, err, "drop view")
}

func CompileRefreshView(view TableRef) (CompiledDDL, error) {
	q, err := ddlCompiler.CompileRefreshView(view.irRef())
	return createDDL(q, err, "refresh view")
}

// --- Dictionaries & Functions ---

type DictionaryAttribute struct {
	Name         string
	Type         AnyDataType
	Default      any
	HasDefault   bool
	Expression   AnyExpr
	Hierarchical bool
	Injective    bool
	IsObjectID   bool
}

type DictionaryOptions struct {
	OrReplace   bool
	IfNotExists bool
	OnCluster   string
	Attributes  []DictionaryAttribute
	PrimaryKey  []string
	SourceName  string
	SourceArgs  []Setting
	LifetimeMin uint64
	LifetimeMax uint64
	LayoutName  string
	LayoutArgs  []Setting
	RangeMin    string
	RangeMax    string
	Settings    []Setting
	Comment     string
}

func CompileCreateDictionary(name string, opts DictionaryOptions) (CompiledDDL, error) {
	return CompileCreateDictionaryIn("", name, opts)
}

func CompileCreateDictionaryIn(database, name string, opts DictionaryOptions) (CompiledDDL, error) {
	attrs := make([]ir.DictionaryAttribute, len(opts.Attributes))
	var err error
	for i, attr := range opts.Attributes {
		var typ chtype.TypeDesc
		if isNil(attr.Type) {
			err = cmp.Or(err, fmt.Errorf("missing dictionary attribute type for %q", attr.Name))
		} else {
			err = cmp.Or(err, attr.Type.typeError())
			typ = attr.Type.irType()
		}
		var expr ir.ExprNode
		if attr.Expression != nil {
			expr, err = ddlExpr(err, attr.Expression, nil)
		}
		attrs[i] = ir.DictionaryAttribute{
			Name: attr.Name, Type: typ, Default: normalizeIRValue(typ, attr.Default),
			HasDefault: attr.HasDefault, Expression: expr,
			Hierarchical: attr.Hierarchical, Injective: attr.Injective, IsObjectID: attr.IsObjectID,
		}
	}
	srcArgs, srcErr := lowerSettings(opts.SourceArgs, nil)
	layArgs, layErr := lowerSettings(opts.LayoutArgs, nil)
	settings, setErr := lowerSettings(opts.Settings, nil)
	if err = cmp.Or(err, srcErr, layErr, setErr); err != nil {
		return CompiledDDL{}, validationError("create dictionary", err)
	}
	q, err := ddlCompiler.CompileCreateDictionary(ir.DictionaryDef{
		Database: database, Name: name, OrReplace: opts.OrReplace, IfNotExists: opts.IfNotExists,
		OnCluster: opts.OnCluster, Attributes: attrs, PrimaryKey: slices.Clone(opts.PrimaryKey),
		SourceName: opts.SourceName, SourceArgs: srcArgs,
		LifetimeMin: opts.LifetimeMin, LifetimeMax: opts.LifetimeMax,
		LayoutName: opts.LayoutName, LayoutArgs: layArgs,
		RangeMin: opts.RangeMin, RangeMax: opts.RangeMax,
		Settings: settings, Comment: opts.Comment,
	})
	return createDDL(q, err, "create dictionary")
}

func CompileDropDictionary(dict TableRef, opts ...DropOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	q, err := ddlCompiler.CompileDropDictionary(dict.irRef(), ir.DropOptions(o))
	return createDDL(q, err, "drop dictionary")
}

type FunctionOptions struct {
	OrReplace   bool
	IfNotExists bool
	OnCluster   string
}

func CompileCreateFunction(name string, params []string, body AnyExpr, opts ...FunctionOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	bodyNode, err := ddlExpr(nil, body, nil)
	if err != nil {
		return CompiledDDL{}, validationError("create function", err)
	}
	q, err := ddlCompiler.CompileCreateFunction(ir.FunctionDef{
		Name: name, OrReplace: o.OrReplace, IfNotExists: o.IfNotExists, OnCluster: o.OnCluster,
		Params: slices.Clone(params), Body: bodyNode,
	})
	return createDDL(q, err, "create function")
}

func CompileDropFunction(name string, opts ...DropOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	q, err := ddlCompiler.CompileDropFunction(name, ir.DropOptions(o))
	return createDDL(q, err, "drop function")
}

// --- ALTER TABLE ---

type AlterTableAction interface {
	lowerAlterAction() (ir.AlterTableAction, error)
}

type ColumnAssignment struct {
	Column string
	Expr   AnyExpr
}

func AssignColumn(col string, expr AnyExpr) ColumnAssignment {
	return ColumnAssignment{Column: col, Expr: expr}
}

func lowerColumnDef(col AnyColumn) (ir.ColumnDef, error) {
	if isNil(col) {
		return ir.ColumnDef{}, fmt.Errorf("missing column definition")
	}
	d := col.columnStateValue()
	return d.def, cmp.Or(d.err, d.keyErr, d.defaultExpr.err, d.codec.err, d.ttl.err)
}

func lowerAssignments(asgns []ColumnAssignment) ([]ir.ColumnAssignment, error) {
	out := make([]ir.ColumnAssignment, len(asgns))
	var err error
	for i, a := range asgns {
		var n ir.ExprNode
		n, err = ddlExpr(err, a.Expr, nil)
		out[i] = ir.ColumnAssignment{Column: a.Column, Expr: n}
	}
	return out, err
}

type AlterAddColumn struct {
	Column      AnyColumn
	IfNotExists bool
	After       string
	First       bool
}

func (a AlterAddColumn) lowerAlterAction() (ir.AlterTableAction, error) {
	col, err := lowerColumnDef(a.Column)
	return ir.AlterAddColumn{Column: col, IfNotExists: a.IfNotExists, After: a.After, First: a.First}, err
}

type AlterDropColumn struct {
	Name     string
	IfExists bool
}

func (a AlterDropColumn) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterDropColumn(a), nil
}

type AlterModifyColumn struct {
	Column     AnyColumn
	ColumnName string
	IfExists   bool
	Remove     string
}

func (a AlterModifyColumn) lowerAlterAction() (ir.AlterTableAction, error) {
	if a.Remove != "" && isNil(a.Column) {
		return ir.AlterModifyColumn{Column: ir.ColumnDef{Name: a.ColumnName}, IfExists: a.IfExists, Remove: a.Remove}, nil
	}
	col, err := lowerColumnDef(a.Column)
	return ir.AlterModifyColumn{Column: col, IfExists: a.IfExists, Remove: a.Remove}, err
}

type AlterRenameColumn struct {
	From, To string
	IfExists bool
}

func (a AlterRenameColumn) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterRenameColumn(a), nil
}

type AlterClearColumn struct {
	Name, InPartition string
	IfExists          bool
}

func (a AlterClearColumn) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterClearColumn(a), nil
}

type AlterCommentColumn struct {
	Name, Comment string
	IfExists      bool
}

func (a AlterCommentColumn) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterCommentColumn(a), nil
}

type AlterAddIndex struct {
	Index       IndexDef
	IfNotExists bool
	After       string
	First       bool
}

func (a AlterAddIndex) lowerAlterAction() (ir.AlterTableAction, error) {
	n, err := ddlExpr(nil, a.Index.Expr, nil)
	args, argErr := ddlExprs(a.Index.Args, nil)
	idx := ir.IndexDef{Name: a.Index.Name, Expr: n, Type: a.Index.Type, Args: args, Granularity: a.Index.Granularity}
	return ir.AlterAddIndex{Index: idx, IfNotExists: a.IfNotExists, After: a.After, First: a.First}, cmp.Or(err, argErr)
}

type AlterDropIndex struct {
	Name     string
	IfExists bool
}

func (a AlterDropIndex) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterDropIndex(a), nil
}

type AlterMaterializeIndex struct {
	Name, InPartition string
	IfExists          bool
}

func (a AlterMaterializeIndex) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterMaterializeIndex(a), nil
}

type AlterClearIndex struct {
	Name, InPartition string
	IfExists          bool
}

func (a AlterClearIndex) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterClearIndex(a), nil
}

type AlterAddProjection struct {
	Projection  ProjectionDef
	IfNotExists bool
	After       string
	First       bool
}

func (a AlterAddProjection) lowerAlterAction() (ir.AlterTableAction, error) {
	p, err := planOf(a.Projection.Select)
	return ir.AlterAddProjection{
		Projection: ir.ProjectionDef{Name: a.Projection.Name, Select: p},
		IfNotExists: a.IfNotExists, After: a.After, First: a.First,
	}, err
}

type AlterDropProjection struct {
	Name     string
	IfExists bool
}

func (a AlterDropProjection) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterDropProjection(a), nil
}

type AlterMaterializeProjection struct {
	Name, InPartition string
	IfExists          bool
}

func (a AlterMaterializeProjection) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterMaterializeProjection(a), nil
}

type AlterClearProjection struct {
	Name, InPartition string
	IfExists          bool
}

func (a AlterClearProjection) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterClearProjection(a), nil
}

type AlterAddConstraint struct {
	Constraint  Constraint
	IfNotExists bool
}

func (a AlterAddConstraint) lowerAlterAction() (ir.AlterTableAction, error) {
	c, err := lowerConstraint(a.Constraint, nil)
	return ir.AlterAddConstraint{Constraint: c, IfNotExists: a.IfNotExists}, err
}

type AlterDropConstraint struct {
	Name     string
	IfExists bool
}

func (a AlterDropConstraint) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterDropConstraint(a), nil
}

type AlterAddStatistics struct {
	Columns     []string
	Types       []string
	IfNotExists bool
}

func (a AlterAddStatistics) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterAddStatistics{Columns: slices.Clone(a.Columns), Types: slices.Clone(a.Types), IfNotExists: a.IfNotExists}, nil
}

type AlterModifyStatistics struct {
	Columns []string
	Types   []string
}

func (a AlterModifyStatistics) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterModifyStatistics{Columns: slices.Clone(a.Columns), Types: slices.Clone(a.Types)}, nil
}

type AlterDropStatistics struct {
	Columns  []string
	IfExists bool
}

func (a AlterDropStatistics) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterDropStatistics{Columns: slices.Clone(a.Columns), IfExists: a.IfExists}, nil
}

type AlterMaterializeStatistics struct {
	Columns     []string
	InPartition string
	IfExists    bool
}

func (a AlterMaterializeStatistics) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterMaterializeStatistics{Columns: slices.Clone(a.Columns), InPartition: a.InPartition, IfExists: a.IfExists}, nil
}

type AlterClearStatistics struct {
	Columns     []string
	InPartition string
	IfExists    bool
}

func (a AlterClearStatistics) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterClearStatistics{Columns: slices.Clone(a.Columns), InPartition: a.InPartition, IfExists: a.IfExists}, nil
}

type AlterModifyTTL struct{ TTL []AnyExpr }

func (a AlterModifyTTL) lowerAlterAction() (ir.AlterTableAction, error) {
	nodes, err := ddlExprs(a.TTL, nil)
	return ir.AlterModifyTTL{TTL: nodes}, err
}

type AlterRemoveTTL struct{}

func (AlterRemoveTTL) lowerAlterAction() (ir.AlterTableAction, error) { return ir.AlterRemoveTTL{}, nil }

type AlterMaterializeTTL struct{ InPartition string }

func (a AlterMaterializeTTL) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterMaterializeTTL(a), nil
}

type AlterModifyOrderBy struct{ Exprs []AnyExpr }

func (a AlterModifyOrderBy) lowerAlterAction() (ir.AlterTableAction, error) {
	nodes, err := ddlExprs(a.Exprs, nil)
	return ir.AlterModifyOrderBy{Exprs: nodes}, err
}

type AlterModifySampleBy struct{ Expr AnyExpr }

func (a AlterModifySampleBy) lowerAlterAction() (ir.AlterTableAction, error) {
	n, err := ddlExpr(nil, a.Expr, nil)
	return ir.AlterModifySampleBy{Expr: n}, err
}

type AlterRemoveSampleBy struct{}

func (AlterRemoveSampleBy) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterRemoveSampleBy{}, nil
}

type AlterModifySetting struct{ Settings []Setting }

func (a AlterModifySetting) lowerAlterAction() (ir.AlterTableAction, error) {
	s, err := lowerSettings(a.Settings, nil)
	return ir.AlterModifySetting{Settings: s}, err
}

type AlterResetSetting struct{ Keys []string }

func (a AlterResetSetting) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterResetSetting{Keys: slices.Clone(a.Keys)}, nil
}

type AlterModifyComment struct{ Comment string }

func (a AlterModifyComment) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterModifyComment(a), nil
}

type AlterDeleteWhere struct {
	Where       BoolExpr
	InPartition string
}

func (a AlterDeleteWhere) lowerAlterAction() (ir.AlterTableAction, error) {
	if omitsPredicate(a.Where) {
		return nil, fmt.Errorf("DELETE WHERE must not contain an omitted predicate")
	}
	w, err := ddlExpr(nil, a.Where, nil)
	return ir.AlterDeleteWhere{Where: w, InPartition: a.InPartition}, err
}

type AlterUpdateWhere struct {
	Assignments []ColumnAssignment
	Where       BoolExpr
	InPartition string
}

func (a AlterUpdateWhere) lowerAlterAction() (ir.AlterTableAction, error) {
	if omitsPredicate(a.Where) {
		return nil, fmt.Errorf("UPDATE WHERE must not contain an omitted predicate")
	}
	asgns, err := lowerAssignments(a.Assignments)
	w, wErr := ddlExpr(err, a.Where, nil)
	return ir.AlterUpdateWhere{Assignments: asgns, Where: w, InPartition: a.InPartition}, wErr
}

type AlterDropPartition struct {
	Partition string
	Part      bool
}

func (a AlterDropPartition) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterDropPartition(a), nil
}

type AlterDetachPartition struct {
	Partition string
	Part      bool
}

func (a AlterDetachPartition) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterDetachPartition(a), nil
}

type AlterAttachPartition struct {
	Partition string
	Part      bool
}

func (a AlterAttachPartition) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterAttachPartition(a), nil
}

type AlterReplacePartition struct {
	Partition string
	From      TableRef
}

func (a AlterReplacePartition) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterReplacePartition{Partition: a.Partition, From: a.From.irRef()}, nil
}

type AlterMovePartition struct {
	Partition string
	Part      bool
	ToDisk    string
	ToVolume  string
	ToTable   *TableRef
}

func (a AlterMovePartition) lowerAlterAction() (ir.AlterTableAction, error) {
	var toTable *ir.TableRef
	if a.ToTable != nil {
		toTable = new(a.ToTable.irRef())
	}
	return ir.AlterMovePartition{Partition: a.Partition, Part: a.Part, ToDisk: a.ToDisk, ToVolume: a.ToVolume, ToTable: toTable}, nil
}

type AlterFetchPartition struct {
	Partition string
	Part      bool
	FromPath  string
}

func (a AlterFetchPartition) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterFetchPartition(a), nil
}

type AlterFreeze struct{ Partition, WithName string }

func (a AlterFreeze) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterFreeze(a), nil
}

type AlterUnfreeze struct{ Partition, WithName string }

func (a AlterUnfreeze) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterUnfreeze(a), nil
}

type AlterApplyDeletedMask struct{ InPartition string }

func (a AlterApplyDeletedMask) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterApplyDeletedMask(a), nil
}

type AlterApplyPatches struct{ InPartition string }

func (a AlterApplyPatches) lowerAlterAction() (ir.AlterTableAction, error) {
	return ir.AlterApplyPatches(a), nil
}

type AlterTableOptions struct {
	OnCluster string
}

func CompileAlterTable(table TableRef, actions []AlterTableAction, opts ...AlterTableOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	lowered := make([]ir.AlterTableAction, len(actions))
	var err error
	for i, action := range actions {
		if isNil(action) {
			err = cmp.Or(err, fmt.Errorf("missing ALTER TABLE action"))
			continue
		}
		var actErr error
		lowered[i], actErr = action.lowerAlterAction()
		err = cmp.Or(err, actErr)
	}
	if err != nil {
		return CompiledDDL{}, validationError("alter table", err)
	}
	q, err := ddlCompiler.CompileAlterTable(ir.AlterTablePlan{
		Table: table.irRef(), OnCluster: o.OnCluster, Actions: lowered,
	})
	return createDDL(q, err, "alter table")
}

// --- DML Mutations (allow bound parameters) ---

type DeleteOptions struct {
	OnCluster string
	Settings  []Setting
}

func CompileDeleteFrom(table TableRef, where BoolExpr, opts ...DeleteOptions) (CompiledQuery, error) {
	o := firstOpt(opts)
	if omitsPredicate(where) {
		return CompiledQuery{}, validationError("delete", fmt.Errorf("DELETE FROM WHERE must not contain an omitted predicate"))
	}
	w, err := ddlExpr(nil, where, nil)
	settings, sErr := lowerSettings(o.Settings, nil)
	if err = cmp.Or(err, sErr); err != nil {
		return CompiledQuery{}, validationError("delete", err)
	}
	q, err := ir.NewCompiler(ir.CompilerConfig{}).CompileDeleteFrom(ir.DeletePlan{
		Table: table.irRef(), OnCluster: o.OnCluster, Where: w, Settings: settings,
	})
	if err != nil {
		return CompiledQuery{}, validationError("delete", err)
	}
	return wrapCompiledQuery(q), nil
}

type UpdateOptions struct {
	OnCluster string
	Settings  []Setting
}

func CompileUpdate(table TableRef, assignments []ColumnAssignment, where BoolExpr, opts ...UpdateOptions) (CompiledQuery, error) {
	o := firstOpt(opts)
	if omitsPredicate(where) {
		return CompiledQuery{}, validationError("update", fmt.Errorf("UPDATE WHERE must not contain an omitted predicate"))
	}
	asgns, err := lowerAssignments(assignments)
	w, wErr := ddlExpr(err, where, nil)
	settings, sErr := lowerSettings(o.Settings, nil)
	if err = cmp.Or(wErr, sErr); err != nil {
		return CompiledQuery{}, validationError("update", err)
	}
	q, err := ir.NewCompiler(ir.CompilerConfig{}).CompileUpdate(ir.UpdatePlan{
		Table: table.irRef(), OnCluster: o.OnCluster, Assignments: asgns, Where: w, Settings: settings,
	})
	if err != nil {
		return CompiledQuery{}, validationError("update", err)
	}
	return wrapCompiledQuery(q), nil
}

// --- Table / DB Admin ---

func CompileTruncateTable(table TableRef, opts ...DropOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	q, err := ddlCompiler.CompileTruncateTable(table.irRef(), ir.DropOptions(o))
	return createDDL(q, err, "truncate table")
}

func CompileTruncateDatabase(name string, opts ...DropOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	q, err := ddlCompiler.CompileTruncateDatabase(name, ir.DropOptions(o))
	return createDDL(q, err, "truncate database")
}

type RenamePair struct {
	From, To TableRef
}

type RenameOptions struct {
	OnCluster string
}

func lowerRenamePlan(pairs []RenamePair, opts []RenameOptions) ir.RenamePlan {
	o := firstOpt(opts)
	out := make([]ir.RenamePair, len(pairs))
	for i, p := range pairs {
		out[i] = ir.RenamePair{From: p.From.irRef(), To: p.To.irRef()}
	}
	return ir.RenamePlan{Pairs: out, OnCluster: o.OnCluster}
}

func CompileRenameTable(pairs []RenamePair, opts ...RenameOptions) (CompiledDDL, error) {
	q, err := ddlCompiler.CompileRenameTable(lowerRenamePlan(pairs, opts))
	return createDDL(q, err, "rename table")
}

func CompileRenameDictionary(pairs []RenamePair, opts ...RenameOptions) (CompiledDDL, error) {
	q, err := ddlCompiler.CompileRenameDictionary(lowerRenamePlan(pairs, opts))
	return createDDL(q, err, "rename dictionary")
}

func CompileRenameDatabase(from, to string, opts ...RenameOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	q, err := ddlCompiler.CompileRenameDatabase(from, to, o.OnCluster)
	return createDDL(q, err, "rename database")
}

func CompileExchangeTables(a, b TableRef, opts ...RenameOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	q, err := ddlCompiler.CompileExchangeTables(a.irRef(), b.irRef(), o.OnCluster)
	return createDDL(q, err, "exchange tables")
}

func CompileExchangeDictionaries(a, b TableRef, opts ...RenameOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	q, err := ddlCompiler.CompileExchangeDictionaries(a.irRef(), b.irRef(), o.OnCluster)
	return createDDL(q, err, "exchange dictionaries")
}

type OptimizeOptions struct {
	OnCluster         string
	Partition         string
	Final             bool
	Deduplicate       bool
	DeduplicateBy     []string
	DeduplicateExcept []string
}

func CompileOptimizeTable(table TableRef, opts ...OptimizeOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	q, err := ddlCompiler.CompileOptimizeTable(ir.OptimizePlan{
		Table: table.irRef(), OnCluster: o.OnCluster, Partition: o.Partition,
		Final: o.Final, Deduplicate: o.Deduplicate,
		DeduplicateBy: slices.Clone(o.DeduplicateBy), DeduplicateExcept: slices.Clone(o.DeduplicateExcept),
	})
	return createDDL(q, err, "optimize table")
}

type CheckTableOptions struct {
	Partition string
}

func CompileCheckTable(table TableRef, opts ...CheckTableOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	q, err := ddlCompiler.CompileCheckTable(ir.CheckTablePlan{Table: table.irRef(), Partition: o.Partition})
	return createDDL(q, err, "check table")
}

func CompileCheckAllTables() (CompiledDDL, error) {
	q, err := ddlCompiler.CompileCheckAllTables()
	return createDDL(q, err, "check all tables")
}

func CompileCheckDatabase(name string) (CompiledDDL, error) {
	q, err := ddlCompiler.CompileCheckDatabase(name)
	return createDDL(q, err, "check database")
}

type AttachOptions struct {
	IfNotExists bool
	OnCluster   string
}

func CompileAttachTable(table TableRef, opts ...AttachOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	q, err := ddlCompiler.CompileAttachTable(ir.AttachPlan{
		Table: table.irRef(), IfNotExists: o.IfNotExists, OnCluster: o.OnCluster,
	})
	return createDDL(q, err, "attach table")
}

type DetachOptions struct {
	IfExists    bool
	OnCluster   string
	Permanently bool
	Sync        bool
}

func CompileDetachTable(table TableRef, opts ...DetachOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	q, err := ddlCompiler.CompileDetachTable(ir.DetachPlan{
		Table: table.irRef(), IfExists: o.IfExists, OnCluster: o.OnCluster, Permanently: o.Permanently, Sync: o.Sync,
	})
	return createDDL(q, err, "detach table")
}

type UndropOptions struct {
	OnCluster string
	UUID      string
}

func CompileUndropTable(table TableRef, opts ...UndropOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	q, err := ddlCompiler.CompileUndropTable(ir.UndropPlan{
		Table: table.irRef(), OnCluster: o.OnCluster, UUID: o.UUID,
	})
	return createDDL(q, err, "undrop table")
}

// --- Introspection & Utility Queries ---

type ObjectKind uint8

const (
	ObjectTable ObjectKind = iota
	ObjectDatabase
	ObjectDictionary
	ObjectView
	ObjectTemporaryTable
)

func CompileExists(kind ObjectKind, target TableRef) (CompiledDDL, error) {
	q, err := ddlCompiler.CompileExists(ir.ExistsPlan{Kind: ir.ObjectKind(kind), Target: target.irRef()})
	return createDDL(q, err, "exists")
}

type ShowKind uint8

const (
	ShowTables ShowKind = iota
	ShowDatabases
	ShowDictionaries
	ShowFunctions
	ShowSettings
	ShowEngines
	ShowClusters
	ShowProcesslist
	ShowGrants
	ShowRoles
	ShowUsers
	ShowCreateTable
	ShowCreateDatabase
	ShowCreateView
	ShowCreateDictionary
	ShowColumns
)

type ShowOptions struct {
	Target TableRef
	From   string
	Like   string
	ILike  string
	Where  BoolExpr
	Limit  AnyExpr
}

func CompileShow(kind ShowKind, opts ...ShowOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	var whereNode, limitNode ir.ExprNode
	var err error
	if o.Where != nil && !isOmitted(o.Where) {
		whereNode, err = ddlExpr(err, o.Where, nil)
	}
	if o.Limit != nil {
		limitNode, err = ddlExpr(err, o.Limit, nil)
	}
	if err != nil {
		return CompiledDDL{}, validationError("show", err)
	}
	q, err := ddlCompiler.CompileShow(ir.ShowPlan{
		Kind: ir.ShowKind(kind), Target: o.Target.irRef(), From: o.From,
		Like: o.Like, ILike: o.ILike, Where: whereNode, Limit: limitNode,
	})
	return createDDL(q, err, "show")
}

type DescribeOptions struct {
	Target  *TableRef
	TableFn *TableFunction
	Select  AnyQuery
}

func CompileDescribe(opts DescribeOptions) (CompiledDDL, error) {
	var plan ir.DescribePlan
	var err error
	if opts.Target != nil {
		plan.Target = new(opts.Target.irRef())
	}
	if opts.TableFn != nil {
		src, fnErr := opts.TableFn.relationSource()
		err = cmp.Or(err, fnErr)
		plan.TableFunc = src.TableFunc
	}
	if opts.Select != nil {
		var selErr error
		plan.Select, selErr = planOf(opts.Select)
		err = cmp.Or(err, selErr)
	}
	if err != nil {
		return CompiledDDL{}, validationError("describe", err)
	}
	q, err := ddlCompiler.CompileDescribe(plan)
	return createDDL(q, err, "describe")
}

type ExplainKind uint8

const (
	ExplainPlanKind ExplainKind = iota
	ExplainAST
	ExplainSyntax
	ExplainQueryTree
	ExplainPipeline
	ExplainEstimate
	ExplainTableOverride
)

type ExplainOptions struct {
	Kind         ExplainKind
	Settings     []Setting
	Select       AnyQuery
	RawStatement string
}

func CompileExplain(opts ExplainOptions) (CompiledDDL, error) {
	settings, err := lowerSettings(opts.Settings, nil)
	var sel *ir.SelectPlan
	if opts.Select != nil {
		var selErr error
		sel, selErr = planOf(opts.Select)
		err = cmp.Or(err, selErr)
	}
	if err != nil {
		return CompiledDDL{}, validationError("explain", err)
	}
	q, err := ddlCompiler.CompileExplain(ir.ExplainPlan{
		Kind: ir.ExplainKind(opts.Kind), Settings: settings, Select: sel, RawStatement: opts.RawStatement,
	})
	return createDDL(q, err, "explain")
}

// --- Operational & Session Commands ---

func CompileSystem(action string, target ...TableRef) (CompiledDDL, error) {
	var tgt *ir.TableRef
	if len(target) > 1 {
		return CompiledDDL{}, validationError("system", fmt.Errorf("SYSTEM accepts at most one target"))
	}
	if len(target) == 1 {
		tgt = new(target[0].irRef())
	}
	q, err := ddlCompiler.CompileSystem(ir.SystemPlan{Action: action, Target: tgt})
	return createDDL(q, err, "system")
}

type KillTarget uint8

const (
	KillQuery KillTarget = iota
	KillMutation
)

type KillMode uint8

const (
	KillDefault KillMode = iota
	KillSync
	KillAsync
	KillTest
)

type KillOptions struct {
	OnCluster string
	Mode      KillMode
}

func CompileKill(target KillTarget, where BoolExpr, opts ...KillOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	if omitsPredicate(where) {
		return CompiledDDL{}, validationError("kill", fmt.Errorf("KILL WHERE must not contain an omitted predicate"))
	}
	w, err := ddlExpr(nil, where, nil)
	if err != nil {
		return CompiledDDL{}, validationError("kill", err)
	}
	q, err := ddlCompiler.CompileKill(ir.KillPlan{
		Target: ir.KillTarget(target), OnCluster: o.OnCluster, Where: w, Mode: ir.KillMode(o.Mode),
	})
	return createDDL(q, err, "kill")
}

func CompileSet(settings ...Setting) (CompiledDDL, error) {
	s, err := lowerSettings(settings, nil)
	if err != nil {
		return CompiledDDL{}, validationError("set", err)
	}
	q, err := ddlCompiler.CompileSet(s)
	return createDDL(q, err, "set")
}

type SetRoleMode uint8

const (
	SetRoleList SetRoleMode = iota
	SetRoleNone
	SetRoleDefault
	SetRoleAll
	SetRoleAllExcept
)

type SetRoleOptions struct {
	Mode  SetRoleMode
	Roles []string
}

func CompileSetRole(opts SetRoleOptions) (CompiledDDL, error) {
	q, err := ddlCompiler.CompileSetRole(ir.SetRolePlan{
		Mode: ir.SetRoleMode(opts.Mode), Roles: slices.Clone(opts.Roles),
	})
	return createDDL(q, err, "set role")
}

type SetDefaultRoleOptions struct {
	Mode        SetRoleMode
	Roles       []string
	Users       []string
	CurrentUser bool
}

func CompileSetDefaultRole(opts SetDefaultRoleOptions) (CompiledDDL, error) {
	q, err := ddlCompiler.CompileSetDefaultRole(ir.SetDefaultRolePlan{
		Mode: ir.SetRoleMode(opts.Mode), Roles: slices.Clone(opts.Roles),
		Users: slices.Clone(opts.Users), CurrentUser: opts.CurrentUser,
	})
	return createDDL(q, err, "set default role")
}

func CompileUse(database string) (CompiledDDL, error) {
	q, err := ddlCompiler.CompileUse(database)
	return createDDL(q, err, "use")
}

// --- RBAC ---

type CreateRoleOptions struct {
	OrReplace   bool
	IfNotExists bool
	OnCluster   string
	Settings    []Setting
}

func CompileCreateRole(names []string, opts ...CreateRoleOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	settings, err := lowerSettings(o.Settings, nil)
	if err != nil {
		return CompiledDDL{}, validationError("create role", err)
	}
	q, err := ddlCompiler.CompileCreateRole(ir.CreateRolePlan{
		Names: slices.Clone(names), OrReplace: o.OrReplace, IfNotExists: o.IfNotExists,
		OnCluster: o.OnCluster, Settings: settings,
	})
	return createDDL(q, err, "create role")
}

type DropRBACOptions struct {
	IfExists  bool
	OnCluster string
}

func CompileDropRole(names []string, opts ...DropRBACOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	q, err := ddlCompiler.CompileDropRole(ir.DropRBACPlan{Names: slices.Clone(names), IfExists: o.IfExists, OnCluster: o.OnCluster})
	return createDDL(q, err, "drop role")
}

type CreateUserOptions struct {
	OrReplace      bool
	IfNotExists    bool
	OnCluster      string
	IdentifiedWith string
	IdentifiedBy   string
	Host           string
	DefaultRoles   []string
	DefaultRoleAll bool
	Settings       []Setting
}

func CompileCreateUser(name string, opts ...CreateUserOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	settings, err := lowerSettings(o.Settings, nil)
	if err != nil {
		return CompiledDDL{}, validationError("create user", err)
	}
	q, err := ddlCompiler.CompileCreateUser(ir.CreateUserPlan{
		Name: name, OrReplace: o.OrReplace, IfNotExists: o.IfNotExists, OnCluster: o.OnCluster,
		IdentifiedWith: o.IdentifiedWith, IdentifiedBy: o.IdentifiedBy, Host: o.Host,
		DefaultRoles: slices.Clone(o.DefaultRoles), DefaultRoleAll: o.DefaultRoleAll, Settings: settings,
	})
	return createDDL(q, err, "create user")
}

type AlterUserOptions struct {
	IfExists        bool
	OnCluster       string
	RenameTo        string
	IdentifiedWith  string
	IdentifiedBy    string
	DefaultRoles    []string
	DefaultRoleAll  bool
	DefaultRoleNone bool
	Settings        []Setting
}

func CompileAlterUser(name string, opts AlterUserOptions) (CompiledDDL, error) {
	settings, err := lowerSettings(opts.Settings, nil)
	if err != nil {
		return CompiledDDL{}, validationError("alter user", err)
	}
	q, err := ddlCompiler.CompileAlterUser(ir.AlterUserPlan{
		Name: name, IfExists: opts.IfExists, OnCluster: opts.OnCluster, RenameTo: opts.RenameTo,
		IdentifiedWith: opts.IdentifiedWith, IdentifiedBy: opts.IdentifiedBy,
		DefaultRoles: slices.Clone(opts.DefaultRoles), DefaultRoleAll: opts.DefaultRoleAll,
		DefaultRoleNone: opts.DefaultRoleNone, Settings: settings,
	})
	return createDDL(q, err, "alter user")
}

func CompileDropUser(names []string, opts ...DropRBACOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	q, err := ddlCompiler.CompileDropUser(ir.DropRBACPlan{Names: slices.Clone(names), IfExists: o.IfExists, OnCluster: o.OnCluster})
	return createDDL(q, err, "drop user")
}

type QuotaInterval struct {
	Interval         cktype.Interval
	Randomized       bool
	MaxQueries       uint64
	MaxErrors        uint64
	MaxResultRows    uint64
	MaxResultBytes   uint64
	MaxReadRows      uint64
	MaxReadBytes     uint64
	MaxExecutionTime uint64
}

type CreateQuotaOptions struct {
	OrReplace   bool
	IfNotExists bool
	OnCluster   string
	KeyedBy     string
	NotKeyed    bool
	Intervals   []QuotaInterval
	ToRoles     []string
	ToAll       bool
	ToAllExcept []string
}

func CompileCreateQuota(name string, opts CreateQuotaOptions) (CompiledDDL, error) {
	intervals := make([]ir.QuotaInterval, len(opts.Intervals))
	for i, iv := range opts.Intervals {
		intervals[i] = ir.QuotaInterval(iv)
	}
	q, err := ddlCompiler.CompileCreateQuota(ir.CreateQuotaPlan{
		Name: name, OrReplace: opts.OrReplace, IfNotExists: opts.IfNotExists, OnCluster: opts.OnCluster,
		KeyedBy: opts.KeyedBy, NotKeyed: opts.NotKeyed, Intervals: intervals,
		ToRoles: slices.Clone(opts.ToRoles), ToAll: opts.ToAll || len(opts.ToAllExcept) != 0, ToAllExcept: slices.Clone(opts.ToAllExcept),
	})
	return createDDL(q, err, "create quota")
}

func CompileDropQuota(names []string, opts ...DropRBACOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	q, err := ddlCompiler.CompileDropQuota(ir.DropRBACPlan{Names: slices.Clone(names), IfExists: o.IfExists, OnCluster: o.OnCluster})
	return createDDL(q, err, "drop quota")
}

type CreateRowPolicyOptions struct {
	OrReplace   bool
	IfNotExists bool
	OnCluster   string
	Restrictive bool
	Using       BoolExpr
	ToRoles     []string
	ToAll       bool
	ToAllExcept []string
}

func CompileCreateRowPolicy(name string, table TableRef, opts CreateRowPolicyOptions) (CompiledDDL, error) {
	var usingNode ir.ExprNode
	var err error
	if opts.Using != nil && !isOmitted(opts.Using) {
		usingNode, err = ddlExpr(nil, opts.Using, nil)
	}
	if err != nil {
		return CompiledDDL{}, validationError("create row policy", err)
	}
	q, err := ddlCompiler.CompileCreateRowPolicy(ir.CreateRowPolicyPlan{
		Name: name, Table: table.irRef(), OrReplace: opts.OrReplace, IfNotExists: opts.IfNotExists,
		OnCluster: opts.OnCluster, Restrictive: opts.Restrictive, Using: usingNode,
		ToRoles: slices.Clone(opts.ToRoles), ToAll: opts.ToAll || len(opts.ToAllExcept) != 0, ToAllExcept: slices.Clone(opts.ToAllExcept),
	})
	return createDDL(q, err, "create row policy")
}

func CompileDropRowPolicy(name string, table TableRef, opts ...DropRBACOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	q, err := ddlCompiler.CompileDropRowPolicy(ir.DropRowPolicyPlan{
		Name: name, Table: table.irRef(), IfExists: o.IfExists, OnCluster: o.OnCluster,
	})
	return createDDL(q, err, "drop row policy")
}

type CreateSettingsProfileOptions struct {
	OrReplace   bool
	IfNotExists bool
	OnCluster   string
	Settings    []Setting
	ToRoles     []string
	ToAll       bool
	ToAllExcept []string
}

func CompileCreateSettingsProfile(name string, opts CreateSettingsProfileOptions) (CompiledDDL, error) {
	settings, err := lowerSettings(opts.Settings, nil)
	if err != nil {
		return CompiledDDL{}, validationError("create settings profile", err)
	}
	q, err := ddlCompiler.CompileCreateSettingsProfile(ir.CreateSettingsProfilePlan{
		Name: name, OrReplace: opts.OrReplace, IfNotExists: opts.IfNotExists, OnCluster: opts.OnCluster,
		Settings: settings, ToRoles: slices.Clone(opts.ToRoles), ToAll: opts.ToAll || len(opts.ToAllExcept) != 0, ToAllExcept: slices.Clone(opts.ToAllExcept),
	})
	return createDDL(q, err, "create settings profile")
}

func CompileDropSettingsProfile(names []string, opts ...DropRBACOptions) (CompiledDDL, error) {
	o := firstOpt(opts)
	q, err := ddlCompiler.CompileDropSettingsProfile(ir.DropRBACPlan{Names: slices.Clone(names), IfExists: o.IfExists, OnCluster: o.OnCluster})
	return createDDL(q, err, "drop settings profile")
}

type GrantRevokeOptions struct {
	OnCluster         string
	Privileges        []string
	Roles             []string
	On                *TableRef
	OnDatabase        string
	OnGlobal          bool
	Grantees          []string
	WithGrantOption   bool
	WithReplaceOption bool
}

func lowerGrantRevoke(opts GrantRevokeOptions) ir.GrantRevokePlan {
	var on *ir.TableRef
	if opts.On != nil {
		on = new(opts.On.irRef())
	}
	return ir.GrantRevokePlan{
		OnCluster: opts.OnCluster, Privileges: slices.Clone(opts.Privileges), Roles: slices.Clone(opts.Roles),
		On: on, OnDatabase: opts.OnDatabase, OnGlobal: opts.OnGlobal, Grantees: slices.Clone(opts.Grantees),
		WithGrantOption: opts.WithGrantOption, WithReplaceOption: opts.WithReplaceOption,
	}
}

func CompileGrant(opts GrantRevokeOptions) (CompiledDDL, error) {
	q, err := ddlCompiler.CompileGrant(lowerGrantRevoke(opts))
	return createDDL(q, err, "grant")
}

func CompileRevoke(opts GrantRevokeOptions) (CompiledDDL, error) {
	q, err := ddlCompiler.CompileRevoke(lowerGrantRevoke(opts))
	return createDDL(q, err, "revoke")
}

// --- Transactions & Backup ---

func CompileBeginTransaction() (CompiledDDL, error) {
	q, err := ddlCompiler.CompileBeginTransaction()
	return createDDL(q, err, "begin transaction")
}

func CompileCommit() (CompiledDDL, error) {
	q, err := ddlCompiler.CompileCommit()
	return createDDL(q, err, "commit")
}

func CompileRollback() (CompiledDDL, error) {
	q, err := ddlCompiler.CompileRollback()
	return createDDL(q, err, "rollback")
}

func CompileSetTransactionSnapshot(csn uint64) (CompiledDDL, error) {
	q, err := ddlCompiler.CompileSetTransactionSnapshot(csn)
	return createDDL(q, err, "set transaction snapshot")
}

type BackupTargetKind uint8

const (
	BackupTable BackupTargetKind = iota
	BackupDatabase
	BackupAll
)

type BackupEntity struct {
	Kind       BackupTargetKind
	Table      TableRef
	Database   string
	Partitions []string
}

type BackupRestoreOptions struct {
	Entities    []BackupEntity
	Destination AnyExpr
	Settings    []Setting
	Async       bool
}

func lowerBackupRestore(opts BackupRestoreOptions) (ir.BackupRestorePlan, error) {
	entities := make([]ir.BackupEntity, len(opts.Entities))
	for i, e := range opts.Entities {
		entities[i] = ir.BackupEntity{
			Kind: ir.BackupTargetKind(e.Kind), Table: e.Table.irRef(), Database: e.Database, Partitions: slices.Clone(e.Partitions),
		}
	}
	dest, err := ddlExpr(nil, opts.Destination, nil)
	settings, sErr := lowerSettings(opts.Settings, nil)
	return ir.BackupRestorePlan{Entities: entities, Destination: dest, Settings: settings, Async: opts.Async}, cmp.Or(err, sErr)
}

func CompileBackup(opts BackupRestoreOptions) (CompiledDDL, error) {
	plan, err := lowerBackupRestore(opts)
	if err != nil {
		return CompiledDDL{}, validationError("backup", err)
	}
	q, err := ddlCompiler.CompileBackup(plan)
	return createDDL(q, err, "backup")
}

func CompileRestore(opts BackupRestoreOptions) (CompiledDDL, error) {
	plan, err := lowerBackupRestore(opts)
	if err != nil {
		return CompiledDDL{}, validationError("restore", err)
	}
	q, err := ddlCompiler.CompileRestore(plan)
	return createDDL(q, err, "restore")
}
