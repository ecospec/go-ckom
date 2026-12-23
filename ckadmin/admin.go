package ckadmin

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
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

func appendSettings(dst, more []query.SettingKV) []query.SettingKV { return append(slices.Clip(dst), more...) }
func writeComma(b *strings.Builder, i int)                         { if i > 0 { b.WriteString(", ") } }
func writeIf(b *strings.Builder, cond bool, s string)              { if cond { b.WriteString(s) } }
func clonePtr[T any](p *T) *T                                      { if p == nil { return new(T) }; cp := *p; return &cp }

// Mutation represents a compile-only ClickHouse DELETE / ALTER DELETE / ALTER UPDATE statement.
type Mutation struct {
	kind               mutationKind
	info               schema.TableInfo
	where              expr.Bool
	sets               []schema.Assignment
	partID, cluster    string
	partExpr           expr.AnyExpr
	mutSync, lwDelSync *int
	settings           []query.SettingKV
	err                error
}

func newMutation[C schema.Cap](kind mutationKind, tbl schema.TableSource[C], where expr.Bool, assigns []schema.Assignment) Mutation { info := tbl.TableMetaInfo(); return Mutation{kind: kind, info: info, where: where, sets: slices.Clone(assigns), err: info.Err} }
func LightweightDelete[C schema.Cap](tbl schema.TableSource[C], where expr.Bool) Mutation                        { return newMutation(kindLightweightDelete, tbl, where, nil) }
func AlterDelete[C schema.Cap](tbl schema.TableSource[C], where expr.Bool) Mutation                              { return newMutation(kindAlterDelete, tbl, where, nil) }
func AlterUpdate[C schema.Cap](tbl schema.TableSource[C], assigns []schema.Assignment, where expr.Bool) Mutation { return newMutation(kindAlterUpdate, tbl, where, assigns) }
func (m Mutation) InPartitionID(id string) Mutation          { m.partID = id; return m }
func (m Mutation) InPartitionExpr(ex expr.AnyExpr) Mutation  { m.partExpr = ex; return m }
func (m Mutation) OnCluster(cluster string) Mutation         { m.cluster = cluster; return m }
func (m Mutation) MutationsSync(level int) Mutation          { v := level; m.mutSync = &v; return m }
func (m Mutation) LightweightDeletesSync(level int) Mutation { v := level; m.lwDelSync = &v; return m }
func (m Mutation) Settings(kvs ...query.SettingKV) Mutation  { m.settings = appendSettings(m.settings, kvs); return m }

func (m Mutation) ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error) {
	return compilePlan(m.err, m.settings, opts, func(rc *ast.RenderContext, b *strings.Builder) error {
		switch {
		case m.where.IsOmitted() || m.where.ExprAST() == nil:
			return errors.New("ckadmin: mutation requires an explicit non-empty WHERE predicate")
		case m.where.IsTainted():
			return errors.New("ckadmin: mutation WHERE predicate is tainted by an omitted optional filter (use explicit predicates or expr.RequiredSlice)")
		case m.partID != "" && m.partExpr != nil && m.partExpr.ExprAST() != nil:
			return errors.New("ckadmin: cannot specify both InPartitionID and InPartitionExpr")
		}
		for _, s := range [2]struct{ name, key string; v *int }{{"MutationsSync", "mutations_sync", m.mutSync}, {"LightweightDeletesSync", "lightweight_deletes_sync", m.lwDelSync}} {
			if s.v != nil {
				if *s.v < 0 || *s.v > 2 {
					return fmt.Errorf("ckadmin: %s level %d out of range [0..2]", s.name, *s.v)
				}
				rc.ForceSetting(s.key, *s.v)
			}
		}
		var colMeta map[string]schema.ColumnMeta
		if m.kind == kindAlterUpdate {
			var err error
			if colMeta, err = validateUpdateAssignments(m.info, m.sets); err != nil {
				return err
			}
		}
		rc.UnqualifiedCols = true
		checkNoDDLOnly(rc, m.where.ExprAST())
		hdr := "ALTER TABLE "
		if m.kind == kindLightweightDelete {
			hdr = "DELETE FROM "
		}
		writeTableHeader(rc, b, hdr, m.info, m.cluster)
		writeIf(b, m.kind == kindAlterDelete, " DELETE")
		if m.kind == kindAlterUpdate {
			b.WriteString(" UPDATE ")
			for i, a := range m.sets {
				writeComma(b, i)
				rc.WriteIdent(b, a.Column)
				b.WriteString(" = ")
				switch {
				case a.Default:
					renderDefaultAssign(rc, b, colMeta[a.Column], a)
				case a.Expr != nil:
					checkNoDDLOnly(rc, a.Expr)
					a.Expr.Render(rc, b)
				default:
					rc.WriteParam(b, a.Type, a.Value)
				}
			}
		}
		writePartition(rc, b, " IN ", m.partID, m.partExpr)
		b.WriteString(" WHERE ")
		m.where.ExprAST().Render(rc, b)
		return nil
	})
}

func renderDefaultAssign(rc *ast.RenderContext, b *strings.Builder, cm schema.ColumnMeta, a schema.Assignment) {
	if cm.HasDefault && cm.DefaultExpr != nil {
		renderInlineExpr(rc, b, cm.DefaultExpr)
		return
	}
	td := cm.Type
	if !td.Valid() {
		td = a.Type
	}
	if !td.Valid() {
		rc.Fail(fmt.Errorf("ckadmin.AlterUpdate: column %q has no valid type for defaultValueOfTypeName", a.Column))
		return
	}
	b.WriteString("defaultValueOfTypeName(" + sqllex.QuoteSQLString(td.Format()) + ")")
}
func checkNoDDLOnly(rc *ast.RenderContext, ex ast.Expr) {
	ast.Walk(ex, func(n ast.Expr) bool {
		if col, ok := n.(ast.ColRef); ok && col.DDLOnly {
			rc.Fail(fmt.Errorf("ckadmin: EPHEMERAL column %q cannot be referenced in mutation", col.Name))
		}
		return rc.Err == nil
	})
}
func validateUpdateAssignments(info schema.TableInfo, sets []schema.Assignment) (map[string]schema.ColumnMeta, error) {
	if len(sets) == 0 {
		return nil, errors.New("ckadmin.AlterUpdate: at least one column assignment is required")
	}
	colMeta := make(map[string]schema.ColumnMeta, len(info.Columns))
	for _, c := range info.Columns {
		colMeta[c.Name] = c
	}
	seen := make(map[string]bool, len(sets))
	for _, a := range sets {
		cm, ok := colMeta[a.Column]
		switch {
		case a.Default && a.Expr != nil:
			return nil, fmt.Errorf("ckadmin.AlterUpdate: column %q cannot combine DEFAULT and expression assignment", a.Column)
		case seen[a.Column]:
			return nil, fmt.Errorf("ckadmin.AlterUpdate: duplicate assignment for column %q", a.Column)
		case !ok:
			return nil, fmt.Errorf("ckadmin.AlterUpdate: column %q not found on table %q", a.Column, info.Name)
		case cm.Role == schema.RoleMaterialized || cm.Role == schema.RoleAlias || cm.Role == schema.RoleEphemeral:
			return nil, fmt.Errorf("ckadmin.AlterUpdate: column %q cannot be updated", a.Column)
		}
		seen[a.Column] = true
	}
	return colMeta, nil
}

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
type OptimizeStmt struct {
	info schema.TableInfo
	opts OptimizeOptions
	err  error
}

func Optimize[C schema.Cap](tbl schema.TableSource[C], opts ...OptimizeOptions) OptimizeStmt {
	info := tbl.TableMetaInfo()
	if len(opts) > 1 {
		return OptimizeStmt{info: info, err: fmt.Errorf("ckadmin.Optimize: expected at most 1 OptimizeOptions, got %d", len(opts))}
	}
	var cfg OptimizeOptions
	if len(opts) == 1 {
		cfg = opts[0]
		cfg.DeduplicateBy, cfg.Settings = slices.Clone(cfg.DeduplicateBy), slices.Clone(cfg.Settings)
	}
	return OptimizeStmt{info: info, opts: cfg, err: info.Err}
}
func (o OptimizeStmt) Settings(kvs ...query.SettingKV) OptimizeStmt { o.opts.Settings = appendSettings(o.opts.Settings, kvs); return o }
func (o OptimizeStmt) ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error) {
	return compilePlan(o.err, o.opts.Settings, opts, func(rc *ast.RenderContext, b *strings.Builder) error {
		if o.opts.PartitionID != "" && o.opts.PartitionExpr != nil {
			return errors.New("ckadmin.Optimize: cannot specify both PartitionID and PartitionExpr")
		}
		rc.UnqualifiedCols = true
		if o.opts.Sync {
			rc.ForceSetting("alter_sync", 1)
		}
		writeTableHeader(rc, b, "OPTIMIZE TABLE ", o.info, o.opts.OnCluster)
		writePartition(rc, b, " ", o.opts.PartitionID, o.opts.PartitionExpr)
		writeIf(b, o.opts.Final, " FINAL")
		writeIf(b, o.opts.Cleanup, " CLEANUP")
		if o.opts.Deduplicate || len(o.opts.DeduplicateBy) > 0 {
			b.WriteString(" DEDUPLICATE")
			if len(o.opts.DeduplicateBy) > 0 {
				b.WriteString(" BY ")
				for i, e := range o.opts.DeduplicateBy {
					writeComma(b, i)
					e.ExprAST().Render(rc, b)
				}
			}
		}
		return nil
	})
}

type PartitionStmt struct {
	op, partID, cluster string
	dst, src            schema.TableInfo
	sync                bool
	settings            []query.SettingKV
	err                 error
}

func newPartition[C schema.Cap](op string, tbl schema.TableSource[C], partID string) PartitionStmt         { info := tbl.TableMetaInfo(); return PartitionStmt{op: op, dst: info, partID: partID, err: info.Err} }
func DropPartition[C schema.Cap](tbl schema.TableSource[C], partID string) PartitionStmt                   { return newPartition("DROP", tbl, partID) }
func DetachPartition[C schema.MergeTreeCap](tbl schema.TableSource[C], partitionID string) *PartitionStmt  { p := newPartition("DETACH", tbl, partitionID); return &p }
func AttachPartition[C schema.MergeTreeCap](tbl schema.TableSource[C], partitionID string) *PartitionStmt  { p := newPartition("ATTACH", tbl, partitionID); return &p }
func ReplacePartition[C1, C2 schema.Cap](tbl schema.TableSource[C1], partID string, fromTbl schema.TableSource[C2]) PartitionStmt { p := newPartition("REPLACE", tbl, partID); p.src = fromTbl.TableMetaInfo(); p.err = cmp.Or(p.err, p.src.Err); return p }
func (p PartitionStmt) OnCluster(cluster string) PartitionStmt        { p.cluster = cluster; return p }
func (p PartitionStmt) Sync() PartitionStmt                           { p.sync = true; return p }
func (p PartitionStmt) Settings(kvs ...query.SettingKV) PartitionStmt { p.settings = appendSettings(p.settings, kvs); return p }
func (p PartitionStmt) ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error) {
	return compilePlan(p.err, p.settings, opts, func(rc *ast.RenderContext, b *strings.Builder) error {
		if strings.TrimSpace(p.partID) == "" {
			return fmt.Errorf("ckadmin.%sPartition: partition ID is required", p.op)
		}
		if p.sync {
			rc.ForceSetting("alter_sync", 1)
		}
		writeTableHeader(rc, b, "ALTER TABLE ", p.dst, p.cluster)
		b.WriteString(" " + p.op + " PARTITION ID " + sqllex.QuoteSQLString(p.partID))
		if p.op == "REPLACE" {
			b.WriteString(" FROM ")
			writeTableName(rc, b, p.src)
		}
		return nil
	})
}

type ExistsStmt struct {
	database, name string
	temporary      bool
	settings       []query.SettingKV
}

func ExistsTable(name string) *ExistsStmt                         { return &ExistsStmt{name: name} }
func ExistsTemporaryTable(name string) *ExistsStmt                { return &ExistsStmt{name: name, temporary: true} }
func (e *ExistsStmt) Database(db string) *ExistsStmt              { cp := clonePtr(e); cp.database = db; return cp }
func (e *ExistsStmt) Settings(kvs ...query.SettingKV) *ExistsStmt { cp := clonePtr(e); cp.settings = appendSettings(cp.settings, kvs); return cp }
func (e *ExistsStmt) ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error) {
	if e == nil {
		return query.CompiledPlan{}, errors.New("ckadmin.Exists: nil statement")
	}
	return compilePlan(nil, e.settings, opts, func(rc *ast.RenderContext, b *strings.Builder) error {
		if e.temporary && e.database != "" {
			return fmt.Errorf("ckadmin.ExistsTemporaryTable: temporary table %q cannot specify database %q", e.name, e.database)
		}
		b.WriteString("EXISTS ")
		writeIf(b, e.temporary, "TEMPORARY ")
		b.WriteString("TABLE ")
		writeTableName(rc, b, schema.TableInfo{Database: e.database, Name: e.name, Temporary: e.temporary})
		return nil
	})
}

type DropViewStmt struct {
	database, name, cluster string
	ifExists, sync          bool
	settings                []query.SettingKV
}

func DropView(name string, ifExists ...bool) *DropViewStmt            { return &DropViewStmt{name: name, ifExists: len(ifExists) > 0 && ifExists[0]} }
func (d *DropViewStmt) Database(db string) *DropViewStmt              { cp := clonePtr(d); cp.database = db; return cp }
func (d *DropViewStmt) OnCluster(c string) *DropViewStmt              { cp := clonePtr(d); cp.cluster = c; return cp }
func (d *DropViewStmt) Sync() *DropViewStmt                           { cp := clonePtr(d); cp.sync = true; return cp }
func (d *DropViewStmt) Settings(kvs ...query.SettingKV) *DropViewStmt { cp := clonePtr(d); cp.settings = appendSettings(cp.settings, kvs); return cp }
func (d *DropViewStmt) ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error) {
	if d == nil {
		return query.CompiledPlan{}, errors.New("ckadmin.DropView: nil statement")
	}
	return compilePlan(nil, d.settings, opts, func(rc *ast.RenderContext, b *strings.Builder) error {
		hdr := "DROP VIEW "
		if d.ifExists {
			hdr = "DROP VIEW IF EXISTS "
		}
		writeTableHeader(rc, b, hdr, schema.TableInfo{Database: d.database, Name: d.name}, d.cluster)
		writeIf(b, d.sync, " SYNC")
		return nil
	})
}

type KillQueryStmt struct {
	queryID, cluster, mode string
	settings               []query.SettingKV
}

func KillQuery(queryID string) KillQueryStmt                          { return KillQueryStmt{queryID: queryID} }
func (k KillQueryStmt) Sync() KillQueryStmt                           { k.mode = "SYNC"; return k }
func (k KillQueryStmt) Async() KillQueryStmt                          { k.mode = "ASYNC"; return k }
func (k KillQueryStmt) Test() KillQueryStmt                           { k.mode = "TEST"; return k }
func (k KillQueryStmt) OnCluster(c string) KillQueryStmt              { k.cluster = c; return k }
func (k KillQueryStmt) Settings(kvs ...query.SettingKV) KillQueryStmt { k.settings = appendSettings(k.settings, kvs); return k }
func (k KillQueryStmt) ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error) {
	return compilePlan(nil, k.settings, opts, func(rc *ast.RenderContext, b *strings.Builder) error {
		if err := sqllex.ValidateQueryID(k.queryID); err != nil {
			return fmt.Errorf("ckadmin.KillQuery: %w", err)
		}
		b.WriteString("KILL QUERY")
		writeOnCluster(rc, b, k.cluster)
		b.WriteString(" WHERE query_id = ")
		rc.WriteParam(b, stringDesc, k.queryID)
		writeIf(b, k.mode != "", " "+k.mode)
		return nil
	})
}

type Statement struct {
	sql      string
	settings []query.SettingKV
	err      error
}

func BeginTransaction() Statement                             { return Statement{sql: "BEGIN TRANSACTION"} }
func Commit() Statement                                       { return Statement{sql: "COMMIT"} }
func Rollback() Statement                                     { return Statement{sql: "ROLLBACK"} }
func (s Statement) Settings(kvs ...query.SettingKV) Statement { s.settings = appendSettings(s.settings, kvs); return s }
func SetTransactionSnapshot(csn uint64) Statement             { if csn == 0 { return Statement{err: errors.New("ckadmin.SetTransactionSnapshot: CSN must be > 0")} }; return Statement{sql: fmt.Sprintf("SET TRANSACTION SNAPSHOT %d", csn)} }
func (s Statement) ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error) {
	return compilePlan(s.err, s.settings, opts, func(_ *ast.RenderContext, b *strings.Builder) error { b.WriteString(s.sql); return nil })
}

func compilePlan(preErr error, settings []query.SettingKV, opts []query.CompileOption, render func(*ast.RenderContext, *strings.Builder) error) (query.CompiledPlan, error) {
	if preErr == nil {
		preErr = query.ValidateSettings(settings)
	}
	if preErr != nil {
		return query.CompiledPlan{}, preErr
	}
	target := query.ResolveTarget(opts)
	rc := ast.NewRenderContext(target.ParamDialect, target.ParamPrefix)
	var b strings.Builder
	if err := cmp.Or(render(rc, &b), rc.Err); err != nil {
		return query.CompiledPlan{}, err
	}
	query.AppendInlineSettings(&b, target.SettingsMode, rc.ForcedSettings, settings)
	sqlText, err := sqllex.ValidateSingleStatement(b.String())
	if err != nil {
		return query.CompiledPlan{}, err
	}
	var caps query.DriverCapabilities
	if len(rc.Params) > 0 && target.ParamDialect == query.ParamClickHouseNative {
		caps |= query.CapNativeParams
	}
	return query.CompiledPlan{
		Statement: sqlText, OrderedParams: query.ConvertParams(rc.Params),
		ForcedSettings: rc.ForcedSettings, UserSettings: slices.Clone(settings), RequiredCaps: caps,
	}, nil
}

func writeTableName(rc *ast.RenderContext, b *strings.Builder, info schema.TableInfo) { if !info.Temporary && info.Database != "" { rc.WriteIdent(b, info.Database); b.WriteByte('.') }; rc.WriteIdent(b, info.Name) }
func writeOnCluster(rc *ast.RenderContext, b *strings.Builder, cluster string)        { if cluster != "" { b.WriteString(" ON CLUSTER "); rc.WriteIdent(b, cluster) } }
func writeTableHeader(rc *ast.RenderContext, b *strings.Builder, prefix string, info schema.TableInfo, cluster string) { b.WriteString(prefix); writeTableName(rc, b, info); writeOnCluster(rc, b, cluster) }
func writePartition(rc *ast.RenderContext, b *strings.Builder, prefix, partID string, partExpr expr.AnyExpr) {
	if partID != "" {
		b.WriteString(prefix + "PARTITION ID " + sqllex.QuoteSQLString(partID))
	} else if partExpr != nil && partExpr.ExprAST() != nil {
		b.WriteString(prefix + "PARTITION ")
		renderInlineExpr(rc, b, partExpr.ExprAST())
	}
}
func renderInlineExpr(rc *ast.RenderContext, b *strings.Builder, ex ast.Expr) { lit := &ast.RenderContext{Dialect: ast.ParamInlineLiteral, UnqualifiedCols: true}; ex.Render(lit, b); rc.Fail(lit.Err) }
