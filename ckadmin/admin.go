package ckadmin

import (
	"errors"
	"fmt"
	"strings"

	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

var stringDesc = chtype.MustParse("String")

type mutationKind uint8

const (
	kindLightweightDelete mutationKind = iota + 1
	kindAlterDelete
	kindAlterUpdate
)

// Mutation represents a compile-only ClickHouse DELETE / ALTER DELETE / ALTER UPDATE statement.
type Mutation struct {
	kind       mutationKind
	info       schema.TableInfo
	where      expr.Bool
	sets       []schema.Assignment
	partID     string
	partExpr   ast.Expr
	cluster    string
	mutSync    *int
	lwDelSync  *int
	settings   []query.SettingKV
	err        error
}

// LightweightDelete builds ClickHouse `DELETE FROM [db.]tbl [ON CLUSTER ...] [IN PARTITION ...] WHERE ...`.
// Rejects empty, omitted, or optional-filter-tainted predicates at ToSQL().
func LightweightDelete[C schema.Cap](tbl schema.TableSource[C], where expr.Bool) Mutation {
	info := tbl.TableMetaInfo()
	return Mutation{kind: kindLightweightDelete, info: info, where: where, err: info.Err}
}

// AlterDelete builds ClickHouse `ALTER TABLE [db.]tbl [ON CLUSTER ...] DELETE [IN PARTITION ...] WHERE ...`.
// Rejects empty, omitted, or optional-filter-tainted predicates at ToSQL().
func AlterDelete[C schema.Cap](tbl schema.TableSource[C], where expr.Bool) Mutation {
	info := tbl.TableMetaInfo()
	return Mutation{kind: kindAlterDelete, info: info, where: where, err: info.Err}
}

// AlterUpdate builds ClickHouse `ALTER TABLE [db.]tbl [ON CLUSTER ...] UPDATE col = ... [IN PARTITION ...] WHERE ...`.
// Rejects empty assignments and empty, omitted, or optional-filter-tainted WHERE predicates at ToSQL().
func AlterUpdate[C schema.Cap](tbl schema.TableSource[C], assigns []schema.Assignment, where expr.Bool) Mutation {
	info := tbl.TableMetaInfo()
	return Mutation{
		kind:  kindAlterUpdate,
		info:  info,
		where: where,
		sets:  append([]schema.Assignment(nil), assigns...),
		err:   info.Err,
	}
}

// InPartitionID restricts the mutation using ClickHouse's explicit `IN PARTITION ID 'id'` syntax.
func (m Mutation) InPartitionID(id string) Mutation {
	m.partID = id
	return m
}

// InPartitionExpr restricts the mutation using ClickHouse's `IN PARTITION <expr>` syntax.
func (m Mutation) InPartitionExpr(ex expr.AnyExpr) Mutation {
	if ex != nil {
		m.partExpr = ex.ExprAST()
	}
	return m
}

// OnCluster emits `ON CLUSTER `cluster``.
func (m Mutation) OnCluster(cluster string) Mutation {
	m.cluster = cluster
	return m
}

// MutationsSync forces ClickHouse `mutations_sync = level` (0=async, 1=local replica, 2=all replicas).
func (m Mutation) MutationsSync(level int) Mutation {
	v := level
	m.mutSync = &v
	return m
}

// LightweightDeletesSync forces ClickHouse `lightweight_deletes_sync = level` (0=async, 1=local replica, 2=all replicas).
func (m Mutation) LightweightDeletesSync(level int) Mutation {
	v := level
	m.lwDelSync = &v
	return m
}

// Settings attaches query-level ClickHouse settings to the mutation.
func (m Mutation) Settings(kvs ...query.SettingKV) Mutation {
	out := append([]query.SettingKV(nil), m.settings...)
	out = append(out, kvs...)
	m.settings = out
	return m
}

// ToSQL validates the non-tainted WHERE guard and compiles the mutation into a query.CompiledPlan.
func (m Mutation) ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error) {
	if m.err != nil {
		return query.CompiledPlan{}, m.err
	}
	if err := query.ValidateSettings(m.settings); err != nil {
		return query.CompiledPlan{}, err
	}
	if m.where.IsOmitted() || m.where.ExprAST() == nil {
		return query.CompiledPlan{}, errors.New("ckadmin: mutation requires an explicit non-empty WHERE predicate")
	}
	if m.where.IsTainted() {
		return query.CompiledPlan{}, errors.New("ckadmin: mutation WHERE predicate is tainted by an omitted optional filter (use explicit predicates or expr.RequiredSlice)")
	}
	if m.partID != "" && m.partExpr != nil {
		return query.CompiledPlan{}, errors.New("ckadmin: cannot specify both InPartitionID and InPartitionExpr")
	}
	if m.mutSync != nil && (*m.mutSync < 0 || *m.mutSync > 2) {
		return query.CompiledPlan{}, fmt.Errorf("ckadmin: MutationsSync level %d out of range [0..2]", *m.mutSync)
	}
	if m.lwDelSync != nil && (*m.lwDelSync < 0 || *m.lwDelSync > 2) {
		return query.CompiledPlan{}, fmt.Errorf("ckadmin: LightweightDeletesSync level %d out of range [0..2]", *m.lwDelSync)
	}
	if m.kind == kindAlterUpdate {
		if err := validateUpdateAssignments(m.info, m.sets); err != nil {
			return query.CompiledPlan{}, err
		}
	}

	target := query.ResolveTarget(opts)
	rc := ast.NewRenderContext(target.ParamDialect, target.ParamPrefix)
	rc.UnqualifiedCols = true
	if m.mutSync != nil {
		rc.ForceSetting("mutations_sync", *m.mutSync)
	}
	if m.lwDelSync != nil {
		rc.ForceSetting("lightweight_deletes_sync", *m.lwDelSync)
	}

	var b strings.Builder
	tblSQL := formatTableName(rc, m.info)
	checkNoDDLOnly(rc, m.where.ExprAST())
	switch m.kind {
	case kindLightweightDelete:
		b.WriteString("DELETE FROM ")
		b.WriteString(tblSQL)
		writeOnCluster(rc, &b, m.cluster)
		writeInPartition(rc, &b, m.partID, m.partExpr)
		b.WriteString(" WHERE ")
		m.where.ExprAST().Render(rc, &b)
	case kindAlterDelete:
		b.WriteString("ALTER TABLE ")
		b.WriteString(tblSQL)
		writeOnCluster(rc, &b, m.cluster)
		b.WriteString(" DELETE")
		writeInPartition(rc, &b, m.partID, m.partExpr)
		b.WriteString(" WHERE ")
		m.where.ExprAST().Render(rc, &b)
	case kindAlterUpdate:
		colMetaByName := make(map[string]schema.ColumnMeta, len(m.info.Columns))
		for _, c := range m.info.Columns {
			colMetaByName[c.Name] = c
		}
		b.WriteString("ALTER TABLE ")
		b.WriteString(tblSQL)
		writeOnCluster(rc, &b, m.cluster)
		b.WriteString(" UPDATE ")
		for i, a := range m.sets {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(rc.QuoteIdent(a.Column))
			b.WriteString(" = ")
			switch {
			case a.Default:
				cm := colMetaByName[a.Column]
				if cm.HasDefault && cm.DefaultExpr != nil {
					renderInlineExpr(rc, &b, cm.DefaultExpr)
				} else {
					td := cm.Type
					if !td.Valid() {
						td = a.Type
					}
					if !td.Valid() {
						rc.Fail(fmt.Errorf("ckadmin.AlterUpdate: column %q has no valid type for defaultValueOfTypeName", a.Column))
					} else {
						b.WriteString("defaultValueOfTypeName(")
						b.WriteString(sqllex.QuoteSQLString(td.Format()))
						b.WriteByte(')')
					}
				}
			case a.Expr != nil:
				checkNoDDLOnly(rc, a.Expr)
				a.Expr.Render(rc, &b)
			default:
				b.WriteString(rc.AddParam(a.Type, a.Value))
			}
		}
		writeInPartition(rc, &b, m.partID, m.partExpr)
		b.WriteString(" WHERE ")
		m.where.ExprAST().Render(rc, &b)
	}
	return finalizePlan(rc, &b, target, m.settings)
}

func checkNoDDLOnly(rc *ast.RenderContext, ex ast.Expr) {
	if ex == nil || rc.Err != nil {
		return
	}
	ex.Walk(func(n ast.Expr) bool {
		if rc.Err != nil {
			return false
		}
		if col, ok := n.(ast.ColRef); ok && col.DDLOnly {
			rc.Fail(fmt.Errorf("ckadmin: EPHEMERAL column %q cannot be referenced in mutation", col.Name))
			return false
		}
		return true
	})
}

func validateUpdateAssignments(info schema.TableInfo, sets []schema.Assignment) error {
	if len(sets) == 0 {
		return errors.New("ckadmin.AlterUpdate: at least one column assignment is required")
	}
	roleByName := make(map[string]schema.ColumnRole, len(info.Columns))
	for _, c := range info.Columns {
		roleByName[c.Name] = c.Role
	}
	seen := make(map[string]struct{}, len(sets))
	for _, a := range sets {
		if a.Default && a.Expr != nil {
			return fmt.Errorf("ckadmin.AlterUpdate: column %q cannot combine DEFAULT and expression assignment", a.Column)
		}
		if _, dup := seen[a.Column]; dup {
			return fmt.Errorf("ckadmin.AlterUpdate: duplicate assignment for column %q", a.Column)
		}
		seen[a.Column] = struct{}{}
		role, ok := roleByName[a.Column]
		if !ok {
			return fmt.Errorf("ckadmin.AlterUpdate: column %q not found on table %q", a.Column, info.Name)
		}
		if role == schema.RoleMaterialized || role == schema.RoleAlias || role == schema.RoleEphemeral {
			return fmt.Errorf("ckadmin.AlterUpdate: column %q cannot be updated", a.Column)
		}
	}
	return nil
}

// OptimizeOptions configures an `OPTIMIZE TABLE` statement.
type OptimizeOptions struct {
	Final         bool
	Cleanup       bool
	Deduplicate   bool
	DeduplicateBy []expr.AnyExpr
	PartitionID   string
	PartitionExpr expr.AnyExpr
	OnCluster     string
	Sync          bool
	Settings      []query.SettingKV
}

// OptimizeStmt builds ClickHouse `OPTIMIZE TABLE [db.]tbl [ON CLUSTER ...] [PARTITION ...] [FINAL] [CLEANUP] [DEDUPLICATE [BY ...]]`.
type OptimizeStmt struct {
	info schema.TableInfo
	opts OptimizeOptions
	err  error
}

// Optimize starts a compile-only `OPTIMIZE TABLE` statement.
func Optimize[C schema.Cap](tbl schema.TableSource[C], opts ...OptimizeOptions) OptimizeStmt {
	info := tbl.TableMetaInfo()
	var cfg OptimizeOptions
	if len(opts) > 1 {
		return OptimizeStmt{info: info, err: fmt.Errorf("ckadmin.Optimize: expected at most 1 OptimizeOptions, got %d", len(opts))}
	}
	if len(opts) == 1 {
		cfg = opts[0]
		cfg.DeduplicateBy = append([]expr.AnyExpr(nil), cfg.DeduplicateBy...)
		cfg.Settings = append([]query.SettingKV(nil), cfg.Settings...)
	}
	return OptimizeStmt{info: info, opts: cfg, err: info.Err}
}

func (o OptimizeStmt) Settings(kvs ...query.SettingKV) OptimizeStmt {
	out := append([]query.SettingKV(nil), o.opts.Settings...)
	out = append(out, kvs...)
	o.opts.Settings = out
	return o
}

// ToSQL compiles the OPTIMIZE TABLE statement into a query.CompiledPlan.
func (o OptimizeStmt) ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error) {
	if o.err != nil {
		return query.CompiledPlan{}, o.err
	}
	if err := query.ValidateSettings(o.opts.Settings); err != nil {
		return query.CompiledPlan{}, err
	}
	if o.opts.PartitionID != "" && o.opts.PartitionExpr != nil {
		return query.CompiledPlan{}, errors.New("ckadmin.Optimize: cannot specify both PartitionID and PartitionExpr")
	}

	target := query.ResolveTarget(opts)
	rc := ast.NewRenderContext(target.ParamDialect, target.ParamPrefix)
	rc.UnqualifiedCols = true
	if o.opts.Sync {
		rc.ForceSetting("alter_sync", 1)
	}

	var b strings.Builder
	b.WriteString("OPTIMIZE TABLE ")
	b.WriteString(formatTableName(rc, o.info))
	writeOnCluster(rc, &b, o.opts.OnCluster)
	if o.opts.PartitionID != "" {
		b.WriteString(" PARTITION ID ")
		b.WriteString(sqllex.QuoteSQLString(o.opts.PartitionID))
	} else if o.opts.PartitionExpr != nil {
		b.WriteString(" PARTITION ")
		renderInlineExpr(rc, &b, o.opts.PartitionExpr.ExprAST())
	}
	if o.opts.Final {
		b.WriteString(" FINAL")
	}
	if o.opts.Cleanup {
		b.WriteString(" CLEANUP")
	}
	if o.opts.Deduplicate || len(o.opts.DeduplicateBy) > 0 {
		b.WriteString(" DEDUPLICATE")
		if len(o.opts.DeduplicateBy) > 0 {
			b.WriteString(" BY ")
			for i, e := range o.opts.DeduplicateBy {
				if i > 0 {
					b.WriteString(", ")
				}
				e.ExprAST().Render(rc, &b)
			}
		}
	}
	return finalizePlan(rc, &b, target, o.opts.Settings)
}

// PartitionStmt builds `ALTER TABLE ... DROP/DETACH/ATTACH/REPLACE PARTITION ID ...`.
type PartitionStmt struct {
	op       string // "DROP", "DETACH", "ATTACH", or "REPLACE"
	dst      schema.TableInfo
	src      schema.TableInfo
	partID   string
	cluster  string
	sync     bool
	settings []query.SettingKV
	err      error
}

// DropPartition compiles `ALTER TABLE [db.]tbl [ON CLUSTER ...] DROP PARTITION ID 'partID'`.
func DropPartition[C schema.Cap](tbl schema.TableSource[C], partID string) PartitionStmt {
	info := tbl.TableMetaInfo()
	return PartitionStmt{op: "DROP", dst: info, partID: partID, err: info.Err}
}

// DetachPartition compiles `ALTER TABLE [db.]tbl [ON CLUSTER ...] DETACH PARTITION ID 'partitionID'`.
func DetachPartition[C schema.MergeTreeCap](tbl schema.TableSource[C], partitionID string) *PartitionStmt {
	info := tbl.TableMetaInfo()
	return &PartitionStmt{op: "DETACH", dst: info, partID: partitionID, err: info.Err}
}

// AttachPartition compiles `ALTER TABLE [db.]tbl [ON CLUSTER ...] ATTACH PARTITION ID 'partitionID'`.
func AttachPartition[C schema.MergeTreeCap](tbl schema.TableSource[C], partitionID string) *PartitionStmt {
	info := tbl.TableMetaInfo()
	return &PartitionStmt{op: "ATTACH", dst: info, partID: partitionID, err: info.Err}
}

// ReplacePartition compiles `ALTER TABLE [db.]tbl [ON CLUSTER ...] REPLACE PARTITION ID 'partID' FROM [db.]fromTbl`.
func ReplacePartition[C1, C2 schema.Cap](tbl schema.TableSource[C1], partID string, fromTbl schema.TableSource[C2]) PartitionStmt {
	dInfo, sInfo := tbl.TableMetaInfo(), fromTbl.TableMetaInfo()
	err := dInfo.Err
	if err == nil {
		err = sInfo.Err
	}
	return PartitionStmt{op: "REPLACE", dst: dInfo, src: sInfo, partID: partID, err: err}
}

func (p PartitionStmt) OnCluster(cluster string) PartitionStmt { p.cluster = cluster; return p }
func (p PartitionStmt) Sync() PartitionStmt                    { p.sync = true; return p }
func (p PartitionStmt) Settings(kvs ...query.SettingKV) PartitionStmt {
	out := append([]query.SettingKV(nil), p.settings...)
	out = append(out, kvs...)
	p.settings = out
	return p
}

// ToSQL compiles the partition maintenance statement into a query.CompiledPlan.
func (p PartitionStmt) ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error) {
	if p.err != nil {
		return query.CompiledPlan{}, p.err
	}
	if err := query.ValidateSettings(p.settings); err != nil {
		return query.CompiledPlan{}, err
	}
	if strings.TrimSpace(p.partID) == "" {
		return query.CompiledPlan{}, fmt.Errorf("ckadmin.%sPartition: partition ID is required", p.op)
	}
	target := query.ResolveTarget(opts)
	rc := ast.NewRenderContext(target.ParamDialect, target.ParamPrefix)
	if p.sync {
		rc.ForceSetting("alter_sync", 1)
	}
	var b strings.Builder
	b.WriteString("ALTER TABLE ")
	b.WriteString(formatTableName(rc, p.dst))
	writeOnCluster(rc, &b, p.cluster)
	switch p.op {
	case "DROP":
		b.WriteString(" DROP PARTITION ID ")
		b.WriteString(sqllex.QuoteSQLString(p.partID))
	case "DETACH":
		b.WriteString(" DETACH PARTITION ID ")
		b.WriteString(sqllex.QuoteSQLString(p.partID))
	case "ATTACH":
		b.WriteString(" ATTACH PARTITION ID ")
		b.WriteString(sqllex.QuoteSQLString(p.partID))
	case "REPLACE":
		b.WriteString(" REPLACE PARTITION ID ")
		b.WriteString(sqllex.QuoteSQLString(p.partID))
		b.WriteString(" FROM ")
		b.WriteString(formatTableName(rc, p.src))
	}
	return finalizePlan(rc, &b, target, p.settings)
}

// ExistsStmt builds ClickHouse `EXISTS [TEMPORARY] TABLE [db.]name`.
type ExistsStmt struct {
	database  string
	name      string
	temporary bool
	settings  []query.SettingKV
}

// ExistsTable compiles `EXISTS TABLE [db.]name`.
func ExistsTable(name string) *ExistsStmt {
	return &ExistsStmt{name: name}
}

// ExistsTemporaryTable compiles `EXISTS TEMPORARY TABLE name`.
func ExistsTemporaryTable(name string) *ExistsStmt {
	return &ExistsStmt{name: name, temporary: true}
}

func (e *ExistsStmt) clone() *ExistsStmt {
	if e == nil {
		return &ExistsStmt{}
	}
	cp := *e
	cp.settings = append([]query.SettingKV(nil), e.settings...)
	return &cp
}

func (e *ExistsStmt) Database(db string) *ExistsStmt {
	cp := e.clone()
	cp.database = db
	return cp
}

func (e *ExistsStmt) Settings(kvs ...query.SettingKV) *ExistsStmt {
	cp := e.clone()
	cp.settings = append(cp.settings, kvs...)
	return cp
}

// ToSQL compiles the EXISTS TABLE statement into a query.CompiledPlan.
func (e *ExistsStmt) ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error) {
	if e == nil {
		return query.CompiledPlan{}, errors.New("ckadmin.Exists: nil statement")
	}
	if err := query.ValidateSettings(e.settings); err != nil {
		return query.CompiledPlan{}, err
	}
	if e.temporary && e.database != "" {
		return query.CompiledPlan{}, fmt.Errorf("ckadmin.ExistsTemporaryTable: temporary table %q cannot specify database %q", e.name, e.database)
	}
	target := query.ResolveTarget(opts)
	rc := ast.NewRenderContext(target.ParamDialect, target.ParamPrefix)
	var b strings.Builder
	if e.temporary {
		b.WriteString("EXISTS TEMPORARY TABLE ")
	} else {
		b.WriteString("EXISTS TABLE ")
	}
	if e.database != "" && !e.temporary {
		b.WriteString(rc.QuoteIdent(e.database))
		b.WriteByte('.')
	}
	b.WriteString(rc.QuoteIdent(e.name))
	return finalizePlan(rc, &b, target, e.settings)
}

// DropViewStmt builds ClickHouse `DROP VIEW [IF EXISTS] [db.]name [ON CLUSTER ...] [SYNC]`.
type DropViewStmt struct {
	database string
	name     string
	ifExists bool
	cluster  string
	sync     bool
	settings []query.SettingKV
}

// DropView compiles `DROP VIEW [IF EXISTS] [db.]name [ON CLUSTER ...] [SYNC]`.
func DropView(name string, ifExists ...bool) *DropViewStmt {
	return &DropViewStmt{
		name:     name,
		ifExists: len(ifExists) > 0 && ifExists[0],
	}
}

func (d *DropViewStmt) clone() *DropViewStmt {
	if d == nil {
		return &DropViewStmt{}
	}
	cp := *d
	cp.settings = append([]query.SettingKV(nil), d.settings...)
	return &cp
}

func (d *DropViewStmt) Database(db string) *DropViewStmt {
	cp := d.clone()
	cp.database = db
	return cp
}

func (d *DropViewStmt) OnCluster(cluster string) *DropViewStmt {
	cp := d.clone()
	cp.cluster = cluster
	return cp
}

func (d *DropViewStmt) Sync() *DropViewStmt {
	cp := d.clone()
	cp.sync = true
	return cp
}

func (d *DropViewStmt) Settings(kvs ...query.SettingKV) *DropViewStmt {
	cp := d.clone()
	cp.settings = append(cp.settings, kvs...)
	return cp
}

// ToSQL compiles the DROP VIEW statement into a query.CompiledPlan.
func (d *DropViewStmt) ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error) {
	if d == nil {
		return query.CompiledPlan{}, errors.New("ckadmin.DropView: nil statement")
	}
	if err := query.ValidateSettings(d.settings); err != nil {
		return query.CompiledPlan{}, err
	}
	target := query.ResolveTarget(opts)
	rc := ast.NewRenderContext(target.ParamDialect, target.ParamPrefix)
	var b strings.Builder
	b.WriteString("DROP VIEW ")
	if d.ifExists {
		b.WriteString("IF EXISTS ")
	}
	if d.database != "" {
		b.WriteString(rc.QuoteIdent(d.database))
		b.WriteByte('.')
	}
	b.WriteString(rc.QuoteIdent(d.name))
	writeOnCluster(rc, &b, d.cluster)
	if d.sync {
		b.WriteString(" SYNC")
	}
	return finalizePlan(rc, &b, target, d.settings)
}

// KillQueryStmt builds ClickHouse `KILL QUERY [ON CLUSTER ...] WHERE query_id = {ckp_1:String} [SYNC|ASYNC|TEST]`.
type KillQueryStmt struct {
	queryID  string
	cluster  string
	mode     string // "", "SYNC", "ASYNC", "TEST"
	settings []query.SettingKV
}

// KillQuery compiles a typed `KILL QUERY WHERE query_id = ...` statement.
func KillQuery(queryID string) KillQueryStmt {
	return KillQueryStmt{queryID: queryID}
}

func (k KillQueryStmt) Sync() KillQueryStmt               { k.mode = "SYNC"; return k }
func (k KillQueryStmt) Async() KillQueryStmt              { k.mode = "ASYNC"; return k }
func (k KillQueryStmt) Test() KillQueryStmt               { k.mode = "TEST"; return k }
func (k KillQueryStmt) OnCluster(c string) KillQueryStmt  { k.cluster = c; return k }
func (k KillQueryStmt) Settings(kvs ...query.SettingKV) KillQueryStmt {
	out := append([]query.SettingKV(nil), k.settings...)
	out = append(out, kvs...)
	k.settings = out
	return k
}

// ToSQL validates queryID and compiles the KILL QUERY statement into a query.CompiledPlan.
func (k KillQueryStmt) ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error) {
	if err := sqllex.ValidateQueryID(k.queryID); err != nil {
		return query.CompiledPlan{}, fmt.Errorf("ckadmin.KillQuery: %w", err)
	}
	if err := query.ValidateSettings(k.settings); err != nil {
		return query.CompiledPlan{}, err
	}
	target := query.ResolveTarget(opts)
	rc := ast.NewRenderContext(target.ParamDialect, target.ParamPrefix)
	var b strings.Builder
	b.WriteString("KILL QUERY")
	writeOnCluster(rc, &b, k.cluster)
	b.WriteString(" WHERE query_id = ")
	b.WriteString(rc.AddParam(stringDesc, k.queryID))
	if k.mode != "" {
		b.WriteByte(' ')
		b.WriteString(k.mode)
	}
	return finalizePlan(rc, &b, target, k.settings)
}

// Statement represents a simple compile-only ClickHouse session/transaction statement.
type Statement struct {
	sql      string
	settings []query.SettingKV
	err      error
}

// BeginTransaction compiles `BEGIN TRANSACTION`.
func BeginTransaction() Statement { return Statement{sql: "BEGIN TRANSACTION"} }

// Commit compiles `COMMIT`.
func Commit() Statement { return Statement{sql: "COMMIT"} }

// Rollback compiles `ROLLBACK`.
func Rollback() Statement { return Statement{sql: "ROLLBACK"} }

// SetTransactionSnapshot compiles `SET TRANSACTION SNAPSHOT <csn>`.
func SetTransactionSnapshot(csn uint64) Statement {
	if csn == 0 {
		return Statement{err: errors.New("ckadmin.SetTransactionSnapshot: CSN must be > 0")}
	}
	return Statement{sql: fmt.Sprintf("SET TRANSACTION SNAPSHOT %d", csn)}
}

func (s Statement) Settings(kvs ...query.SettingKV) Statement {
	out := append([]query.SettingKV(nil), s.settings...)
	out = append(out, kvs...)
	s.settings = out
	return s
}

// ToSQL compiles the transaction statement into a query.CompiledPlan.
func (s Statement) ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error) {
	if s.err != nil {
		return query.CompiledPlan{}, s.err
	}
	if err := query.ValidateSettings(s.settings); err != nil {
		return query.CompiledPlan{}, err
	}
	target := query.ResolveTarget(opts)
	rc := ast.NewRenderContext(target.ParamDialect, target.ParamPrefix)
	var b strings.Builder
	b.WriteString(s.sql)
	return finalizePlan(rc, &b, target, s.settings)
}

func finalizePlan(rc *ast.RenderContext, b *strings.Builder, target query.CompileTarget, user []query.SettingKV) (query.CompiledPlan, error) {
	if rc.Err != nil {
		return query.CompiledPlan{}, rc.Err
	}
	query.AppendInlineSettings(b, target.SettingsMode, rc.ForcedSettings, user)
	sqlText, err := sqllex.ValidateSingleStatement(b.String())
	if err != nil {
		return query.CompiledPlan{}, err
	}
	var caps query.DriverCapabilities
	if len(rc.Params) > 0 && target.ParamDialect == query.ParamClickHouseNative {
		caps |= query.CapNativeParams
	}
	return query.CompiledPlan{
		Statement:      sqlText,
		OrderedParams:  query.ConvertParams(rc.Params),
		ForcedSettings: rc.ForcedSettings,
		UserSettings:   append([]query.SettingKV(nil), user...),
		RequiredCaps:   caps,
	}, nil
}

func formatTableName(rc *ast.RenderContext, info schema.TableInfo) string {
	if info.Database != "" && !info.Temporary {
		return rc.QuoteIdent(info.Database) + "." + rc.QuoteIdent(info.Name)
	}
	return rc.QuoteIdent(info.Name)
}

func writeOnCluster(rc *ast.RenderContext, b *strings.Builder, cluster string) {
	if cluster != "" {
		b.WriteString(" ON CLUSTER ")
		b.WriteString(rc.QuoteIdent(cluster))
	}
}

func writeInPartition(rc *ast.RenderContext, b *strings.Builder, partID string, partExpr ast.Expr) {
	if partID != "" {
		b.WriteString(" IN PARTITION ID ")
		b.WriteString(sqllex.QuoteSQLString(partID))
	} else if partExpr != nil {
		b.WriteString(" IN PARTITION ")
		renderInlineExpr(rc, b, partExpr)
	}
}

func renderInlineExpr(rc *ast.RenderContext, b *strings.Builder, ex ast.Expr) {
	litRC := ast.NewRenderContext(ast.ParamInlineLiteral, "")
	litRC.UnqualifiedCols = true
	ex.Render(litRC, b)
	if litRC.Err != nil {
		rc.Fail(litRC.Err)
	}
}
