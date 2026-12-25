package ckadmin

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

var stringDesc = chtype.MustParse("String")

type tempTableSource interface {
	TableMetaInfo() schema.TableInfo
	CreateTemporaryDDL(ifNotExists ...bool) (string, error)
}

type (
	Mutation struct {
		info            schema.TableInfo
		isUpdate        bool
		assigns         []schema.Assignment
		where           expr.Bool
		partID, cluster string
		partExpr        expr.AnyExpr
		lwDelSync       *int
		mutSync         *int
		settings        []query.SettingKV
		err             error
	}
	OptimizeOptions struct {
		Final, Cleanup, Deduplicate, Sync bool
		DeduplicateBy                     []expr.AnyExpr
		PartitionID, OnCluster            string
		PartitionExpr                     expr.AnyExpr
		Settings                          []query.SettingKV
	}
	OptimizeStmt struct {
		info schema.TableInfo
		opts OptimizeOptions
		err  error
	}
	KillQueryStmt struct {
		queryID, cluster, mode string
		settings               []query.SettingKV
	}
	Statement struct {
		sql      string
		settings []query.SettingKV
	}
	// DDLStmt compiles table lifecycle, column evolution, index/TTL, view, and partition
	// maintenance DDL into a single-statement query.CompiledPlan executable via ckexec.Run.
	DDLStmt struct {
		info            schema.TableInfo
		targetInfo      schema.TableInfo
		op              string
		colMeta         schema.ColumnMeta
		colName, partID string
		idxExpr         ast.Expr
		idxType         string
		idxGran         uint64
		viewDB          string
		viewName        string
		viewQuery       query.AnyQuery
		cluster         string
		cond, sync      bool
		settings        []query.SettingKV
		err             error
	}
)

func addSettings(dst, more []query.SettingKV) []query.SettingKV {
	return append(slices.Clip(dst), more...)
}
func writeIf(b *strings.Builder, cond bool, s string) {
	if cond {
		b.WriteString(s)
	}
}

func LightweightDelete[C schema.Cap](tbl schema.TableSource[C], where expr.Bool) Mutation {
	info := tbl.TableMetaInfo()
	return Mutation{info: info, where: where, err: info.Err}
}

// Update compiles an ALTER TABLE ... UPDATE col = expr, ... WHERE ... mutation.
func Update[C schema.Cap](tbl schema.TableSource[C], where expr.Bool, assigns ...schema.Assignment) Mutation {
	if tbl == nil {
		return Mutation{isUpdate: true, err: errors.New("ckadmin.Update: nil table")}
	}
	info := tbl.TableMetaInfo()
	return Mutation{info: info, isUpdate: true, assigns: slices.Clone(assigns), where: where, err: info.Err}
}

func (m Mutation) InPartitionID(id string) Mutation          { m.partID = id; return m }
func (m Mutation) InPartitionExpr(ex expr.AnyExpr) Mutation  { m.partExpr = ex; return m }
func (m Mutation) OnCluster(cluster string) Mutation         { m.cluster = cluster; return m }
func (m Mutation) LightweightDeletesSync(level int) Mutation { m.lwDelSync = new(level); return m }
func (m Mutation) MutationsSync(level int) Mutation          { m.mutSync = new(level); return m }
func (m Mutation) Settings(kvs ...query.SettingKV) Mutation {
	m.settings = addSettings(m.settings, kvs)
	return m
}
func (m Mutation) ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error) {
	return compilePlan(m.err, m.settings, opts, func(rc *ast.RenderContext, b *strings.Builder) error {
		switch {
		case m.where.IsOmitted() || m.where.ExprAST() == nil:
			return errors.New("ckadmin: mutation requires an explicit non-empty WHERE predicate")
		case m.where.IsTainted():
			return errors.New("ckadmin: mutation WHERE predicate is tainted by an omitted optional filter")
		case m.partID != "" && m.partExpr != nil && m.partExpr.ExprAST() != nil:
			return errors.New("ckadmin: cannot specify both InPartitionID and InPartitionExpr")
		}
		if m.lwDelSync != nil {
			if *m.lwDelSync < 0 || *m.lwDelSync > 2 {
				return fmt.Errorf("ckadmin: lightweight_deletes_sync level %d out of range [0..2]", *m.lwDelSync)
			}
			rc.ForceSetting("lightweight_deletes_sync", *m.lwDelSync)
		}
		if m.mutSync != nil {
			if *m.mutSync < 0 || *m.mutSync > 2 {
				return fmt.Errorf("ckadmin: mutations_sync level %d out of range [0..2]", *m.mutSync)
			}
			rc.ForceSetting("mutations_sync", *m.mutSync)
		}
		rc.UnqualifiedCols = true
		checkNoEphemeral := func(ex ast.Expr) {
			ast.Walk(ex, func(n ast.Expr) bool {
				if n.IsDDLOnly() {
					rc.Fail(fmt.Errorf("ckadmin: EPHEMERAL column %q cannot be referenced", n.Name))
				}
				return rc.Err == nil
			})
		}
		checkNoEphemeral(m.where.ExprAST())
		if m.isUpdate {
			if len(m.assigns) == 0 {
				return errors.New("ckadmin.Update: at least one assignment is required")
			}
			seen := make(map[string]bool, len(m.assigns))
			writeTableHeader(rc, b, "ALTER TABLE ", m.info, m.cluster)
			b.WriteString(" UPDATE ")
			for i, a := range m.assigns {
				if a.Default {
					return fmt.Errorf("ckadmin.Update: column %q cannot use SetDefault()", a.Column)
				}
				if seen[a.Column] {
					return fmt.Errorf("ckadmin.Update: duplicate assignment to column %q", a.Column)
				}
				seen[a.Column] = true
				idx := slices.IndexFunc(m.info.Columns, func(c schema.ColumnMeta) bool { return c.Name == a.Column })
				if idx < 0 {
					return fmt.Errorf("ckadmin.Update: column %q not found on %q", a.Column, m.info.Name)
				}
				if m.info.Columns[idx].Role != schema.RoleWritable {
					return fmt.Errorf("ckadmin.Update: column %q is not writable", a.Column)
				}
				writeIf(b, i > 0, ", ")
				rc.WriteIdent(b, a.Column)
				b.WriteString(" = ")
				if a.Expr != nil {
					checkNoEphemeral(a.Expr)
					a.Expr.Render(rc, b)
				} else {
					rc.WriteParam(b, a.Type, a.Value)
				}
			}
			writePartition(rc, b, " IN ", m.partID, m.partExpr)
			b.WriteString(" WHERE ")
			m.where.ExprAST().Render(rc, b)
			return nil
		}
		writeTableHeader(rc, b, "DELETE FROM ", m.info, m.cluster)
		writePartition(rc, b, " IN ", m.partID, m.partExpr)
		b.WriteString(" WHERE ")
		m.where.ExprAST().Render(rc, b)
		return nil
	})
}

func Optimize[C schema.Cap](tbl schema.TableSource[C], opts ...OptimizeOptions) OptimizeStmt {
	info := tbl.TableMetaInfo()
	if len(opts) > 1 {
		return OptimizeStmt{info, OptimizeOptions{}, errors.New("ckadmin.Optimize: at most 1 OptimizeOptions")}
	}
	var cfg OptimizeOptions
	if len(opts) == 1 {
		cfg = opts[0]
		cfg.DeduplicateBy, cfg.Settings = slices.Clone(cfg.DeduplicateBy), slices.Clone(cfg.Settings)
	}
	return OptimizeStmt{info, cfg, info.Err}
}
func (o OptimizeStmt) Settings(kvs ...query.SettingKV) OptimizeStmt {
	o.opts.Settings = addSettings(o.opts.Settings, kvs)
	return o
}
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
					writeIf(b, i > 0, ", ")
					e.ExprAST().Render(rc, b)
				}
			}
		}
		return nil
	})
}

func KillQuery(queryID string) KillQueryStmt             { return KillQueryStmt{queryID: queryID} }
func (k KillQueryStmt) Sync() KillQueryStmt              { k.mode = "SYNC"; return k }
func (k KillQueryStmt) Async() KillQueryStmt             { k.mode = "ASYNC"; return k }
func (k KillQueryStmt) Test() KillQueryStmt              { k.mode = "TEST"; return k }
func (k KillQueryStmt) OnCluster(c string) KillQueryStmt { k.cluster = c; return k }
func (k KillQueryStmt) Settings(kvs ...query.SettingKV) KillQueryStmt {
	k.settings = addSettings(k.settings, kvs)
	return k
}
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

func BeginTransaction() Statement { return Statement{sql: "BEGIN TRANSACTION"} }
func Commit() Statement           { return Statement{sql: "COMMIT"} }
func Rollback() Statement         { return Statement{sql: "ROLLBACK"} }
func (s Statement) Settings(kvs ...query.SettingKV) Statement {
	s.settings = addSettings(s.settings, kvs)
	return s
}
func (s Statement) ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error) {
	return compilePlan(nil, s.settings, opts, func(_ *ast.RenderContext, b *strings.Builder) error { b.WriteString(s.sql); return nil })
}

// CreateTable compiles a CREATE [TEMPORARY] TABLE [IF NOT EXISTS] statement for tbl.
func CreateTable[C schema.Cap](tbl schema.TableSource[C], ifNotExists ...bool) DDLStmt {
	if tbl == nil {
		return DDLStmt{err: errors.New("ckadmin.CreateTable: nil table")}
	}
	info := tbl.TableMetaInfo()
	return DDLStmt{info: info, op: "CREATE", cond: len(ifNotExists) > 0 && ifNotExists[0], err: info.Err}
}

// DropTable compiles a DROP [TEMPORARY] TABLE [IF EXISTS] statement for tbl.
func DropTable[C schema.Cap](tbl schema.TableSource[C], ifExists ...bool) DDLStmt {
	if tbl == nil {
		return DDLStmt{err: errors.New("ckadmin.DropTable: nil table")}
	}
	info := tbl.TableMetaInfo()
	return DDLStmt{info: info, op: "DROP", cond: len(ifExists) > 0 && ifExists[0], err: info.Err}
}

// CompileTempTablePlans compiles both the CREATE TEMPORARY TABLE and LIFO
// DROP TEMPORARY TABLE IF EXISTS plans for a temporary table definition.
func CompileTempTablePlans(tbl tempTableSource) (createPlan, dropPlan query.CompiledPlan, err error) {
	if tbl == nil {
		return query.CompiledPlan{}, query.CompiledPlan{}, errors.New("ckadmin: nil temporary table")
	}
	info := tbl.TableMetaInfo()
	if err = cmp.Or(info.Err, sqllex.ValidateIdentifier(info.Name)); err != nil {
		return query.CompiledPlan{}, query.CompiledPlan{}, err
	}
	rawDDL, err := tbl.CreateTemporaryDDL()
	if err != nil {
		return query.CompiledPlan{}, query.CompiledPlan{}, err
	}
	createStmt, err := sqllex.ValidateSingleStatement(rawDDL)
	if err != nil {
		return query.CompiledPlan{}, query.CompiledPlan{}, err
	}
	dropStmt, err := schema.RenderDropTableDDL(info, schema.DDLOptions{Temporary: true, Conditional: true})
	if err != nil {
		return query.CompiledPlan{}, query.CompiledPlan{}, err
	}
	dropClean, err := sqllex.ValidateSingleStatement(dropStmt)
	if err != nil {
		return query.CompiledPlan{}, query.CompiledPlan{}, err
	}
	cp, err := Statement{sql: createStmt}.ToSQL()
	if err != nil {
		return query.CompiledPlan{}, query.CompiledPlan{}, err
	}
	return cp, DDLStmt{info: schema.TableInfo{Name: info.Name, Temporary: true}, op: "DROP", cond: true}.withPrevalidated(dropClean), nil
}

// AddColumn compiles an ALTER TABLE ... ADD COLUMN IF NOT EXISTS statement for schema evolution.
func AddColumn[C schema.Cap, T any](tbl schema.TableSource[C], name string, typ cktype.Type[T], opts ...schema.ColOption) DDLStmt {
	if tbl == nil {
		return DDLStmt{err: errors.New("ckadmin.AddColumn: nil table")}
	}
	info := tbl.TableMetaInfo()
	err := info.Err
	var td chtype.TypeDesc
	if err == nil {
		if err = sqllex.ValidateBacktick(name); err != nil {
			err = fmt.Errorf("ckadmin.AddColumn: invalid column %q: %w", name, err)
		} else if !typ.Valid() {
			err = fmt.Errorf("ckadmin.AddColumn: column %q has empty type", name)
		} else if td, err = chtype.Parse(typ.SQL()); err != nil {
			err = fmt.Errorf("ckadmin.AddColumn: column %q: %w", name, err)
		}
	}
	meta := schema.ColumnMeta{Name: name, Type: td, Role: schema.RoleWritable}
	for _, opt := range opts {
		if opt != nil {
			opt(&meta)
		}
	}
	return DDLStmt{info: info, op: "ADD_COL", colMeta: meta, cond: true, err: err}
}

// DropColumn compiles an ALTER TABLE ... DROP COLUMN [IF EXISTS] statement.
func DropColumn[C schema.Cap](tbl schema.TableSource[C], colName string, ifExists ...bool) DDLStmt {
	if tbl == nil {
		return DDLStmt{err: errors.New("ckadmin.DropColumn: nil table")}
	}
	info := tbl.TableMetaInfo()
	err := info.Err
	if err == nil {
		if vErr := sqllex.ValidateBacktick(colName); vErr != nil {
			err = fmt.Errorf("ckadmin.DropColumn: invalid column %q: %w", colName, vErr)
		}
	}
	return DDLStmt{info: info, op: "DROP_COL", colName: colName, cond: len(ifExists) > 0 && ifExists[0], err: err}
}

// DropPartition compiles an ALTER TABLE ... DROP PARTITION ID statement for MergeTree tables.
func DropPartition[C schema.MergeTreeCap](tbl schema.TableSource[C], partitionID string) DDLStmt {
	return partitionDDL("DROP_PART", tbl, partitionID)
}

// DetachPartition compiles an ALTER TABLE ... DETACH PARTITION ID statement for MergeTree tables.
func DetachPartition[C schema.MergeTreeCap](tbl schema.TableSource[C], partitionID string) DDLStmt {
	return partitionDDL("DETACH_PART", tbl, partitionID)
}

// AttachPartition compiles an ALTER TABLE ... ATTACH PARTITION ID statement for MergeTree tables.
func AttachPartition[C schema.MergeTreeCap](tbl schema.TableSource[C], partitionID string) DDLStmt {
	return partitionDDL("ATTACH_PART", tbl, partitionID)
}

// AddIndex compiles an ALTER TABLE ... ADD INDEX IF NOT EXISTS statement for MergeTree tables.
func AddIndex[C schema.MergeTreeCap](tbl schema.TableSource[C], name string, ex expr.AnyExpr, indexType string, granularity uint64) DDLStmt {
	if tbl == nil {
		return DDLStmt{err: errors.New("ckadmin.AddIndex: nil table")}
	}
	info := tbl.TableMetaInfo()
	err := info.Err
	var cleanType string
	if err == nil {
		if err = sqllex.ValidateIdentifierRole(name, "index"); err != nil {
			err = fmt.Errorf("ckadmin.AddIndex: %w", err)
		} else if ex == nil || ex.ExprAST() == nil {
			err = fmt.Errorf("ckadmin.AddIndex(%q): expression is required", name)
		} else if cleanType, err = sqllex.ValidateSingleStatement(indexType); err != nil {
			err = fmt.Errorf("ckadmin.AddIndex(%q): invalid index type: %w", name, err)
		} else if granularity == 0 {
			err = fmt.Errorf("ckadmin.AddIndex(%q): granularity must be > 0", name)
		}
	}
	var node ast.Expr
	if ex != nil {
		node = ex.ExprAST()
	}
	return DDLStmt{info: info, op: "ADD_INDEX", colName: name, idxExpr: node, idxType: cleanType, idxGran: granularity, cond: true, err: err}
}

// MaterializeIndex compiles an ALTER TABLE ... MATERIALIZE INDEX statement for MergeTree tables.
func MaterializeIndex[C schema.MergeTreeCap](tbl schema.TableSource[C], name string, partitionID ...string) DDLStmt {
	if tbl == nil {
		return DDLStmt{err: errors.New("ckadmin.MaterializeIndex: nil table")}
	}
	info := tbl.TableMetaInfo()
	err := info.Err
	if err == nil {
		if err = sqllex.ValidateIdentifierRole(name, "index"); err != nil {
			err = fmt.Errorf("ckadmin.MaterializeIndex: %w", err)
		} else if len(partitionID) > 1 {
			err = errors.New("ckadmin.MaterializeIndex: at most one partitionID allowed")
		}
	}
	var partID string
	if len(partitionID) == 1 {
		partID = partitionID[0]
	}
	return DDLStmt{info: info, op: "MAT_INDEX", colName: name, partID: partID, err: err}
}

// ModifyTTL compiles an ALTER TABLE ... MODIFY TTL statement for MergeTree tables.
func ModifyTTL[C schema.MergeTreeCap](tbl schema.TableSource[C], ex expr.AnyExpr, action ...string) DDLStmt {
	if tbl == nil {
		return DDLStmt{err: errors.New("ckadmin.ModifyTTL: nil table")}
	}
	info := tbl.TableMetaInfo()
	err := info.Err
	var act string
	if err == nil {
		if ex == nil || ex.ExprAST() == nil {
			err = errors.New("ckadmin.ModifyTTL: expression is required")
		} else if len(action) > 1 {
			err = errors.New("ckadmin.ModifyTTL: at most one action string allowed")
		} else if len(action) == 1 && strings.TrimSpace(action[0]) != "" {
			if act, err = sqllex.ValidateSingleStatement(action[0]); err != nil {
				err = fmt.Errorf("ckadmin.ModifyTTL: invalid action: %w", err)
			}
		}
	}
	var node ast.Expr
	if ex != nil {
		node = ex.ExprAST()
	}
	return DDLStmt{info: info, op: "MODIFY_TTL", idxExpr: node, idxType: act, err: err}
}

// CreateMaterializedView compiles a CREATE MATERIALIZED VIEW [IF NOT EXISTS] ... TO target AS SELECT ... statement.
func CreateMaterializedView[C schema.Cap](db, name string, target schema.TableSource[C], sel query.AnyQuery, ifNotExists ...bool) DDLStmt {
	if target == nil || sel == nil {
		return DDLStmt{err: errors.New("ckadmin.CreateMaterializedView: target table and SELECT query are required")}
	}
	tInfo := target.TableMetaInfo()
	err := validateViewTarget(db, name, tInfo.Err)
	return DDLStmt{
		targetInfo: tInfo, op: "CREATE_MV", viewDB: db, viewName: name,
		viewQuery: sel, cond: len(ifNotExists) > 0 && ifNotExists[0], err: err,
	}
}

// CreateView compiles a CREATE VIEW [IF NOT EXISTS] ... AS SELECT ... statement.
func CreateView(db, name string, sel query.AnyQuery, ifNotExists ...bool) DDLStmt {
	if sel == nil {
		return DDLStmt{err: errors.New("ckadmin.CreateView: SELECT query is required")}
	}
	err := validateViewTarget(db, name, nil)
	return DDLStmt{
		op: "CREATE_VIEW", viewDB: db, viewName: name,
		viewQuery: sel, cond: len(ifNotExists) > 0 && ifNotExists[0], err: err,
	}
}

// DropView compiles a DROP VIEW [IF EXISTS] ... [SYNC] statement.
func DropView(db, name string, ifExists ...bool) DDLStmt {
	err := validateViewTarget(db, name, nil)
	return DDLStmt{
		op: "DROP_VIEW", viewDB: db, viewName: name,
		cond: len(ifExists) > 0 && ifExists[0], err: err,
	}
}

func validateViewTarget(db, name string, preErr error) error {
	if preErr != nil {
		return preErr
	}
	if err := sqllex.ValidateBacktick(name); err != nil {
		return fmt.Errorf("ckadmin: invalid view name %q: %w", name, err)
	}
	if db != "" {
		if err := sqllex.ValidateBacktick(db); err != nil {
			return fmt.Errorf("ckadmin: invalid database %q: %w", db, err)
		}
	}
	return nil
}

func partitionDDL[C schema.MergeTreeCap](op string, tbl schema.TableSource[C], partID string) DDLStmt {
	if tbl == nil {
		return DDLStmt{err: errors.New("ckadmin: nil table")}
	}
	info := tbl.TableMetaInfo()
	err := info.Err
	if err == nil && partID == "" {
		err = errors.New("ckadmin: partition ID must not be empty")
	}
	return DDLStmt{info: info, op: op, partID: partID, err: err}
}

func (d DDLStmt) OnCluster(cluster string) DDLStmt { d.cluster = cluster; return d }
func (d DDLStmt) Sync() DDLStmt                    { d.sync = true; return d }
func (d DDLStmt) Settings(kvs ...query.SettingKV) DDLStmt {
	d.settings = addSettings(d.settings, kvs)
	return d
}
func (d DDLStmt) withPrevalidated(stmt string) query.CompiledPlan {
	p, _ := d.ToSQL()
	if p.Statement == "" {
		p.Statement = stmt
	}
	return p
}

func (d DDLStmt) ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error) {
	return compilePlan(d.err, d.settings, opts, func(rc *ast.RenderContext, b *strings.Builder) error {
		if d.info.Temporary && d.cluster != "" {
			return errors.New("ckadmin: temporary table DDL cannot use ON CLUSTER")
		}
		switch d.op {
		case "CREATE":
			raw, err := schema.RenderCreateTableDDL(d.info, schema.DDLOptions{
				Temporary:   d.info.Temporary,
				Conditional: d.cond,
				OnCluster:   d.cluster,
			})
			if err != nil {
				return err
			}
			b.WriteString(raw)
		case "DROP":
			raw, err := schema.RenderDropTableDDL(d.info, schema.DDLOptions{
				Temporary:   d.info.Temporary,
				Conditional: d.cond,
				OnCluster:   d.cluster,
				Sync:        d.sync,
			})
			if err != nil {
				return err
			}
			b.WriteString(raw)
		case "ADD_COL":
			if d.sync {
				rc.ForceSetting("alter_sync", 1)
			}
			rc.UnqualifiedCols = true
			writeTableHeader(rc, b, "ALTER TABLE ", d.info, d.cluster)
			b.WriteString(" ADD COLUMN ")
			writeIf(b, d.cond, "IF NOT EXISTS ")
			rc.WriteIdent(b, d.colMeta.Name)
			b.WriteString(" " + d.colMeta.Type.Format())
			if d.colMeta.HasDefault && d.colMeta.DefaultExpr != nil {
				b.WriteString(" DEFAULT ")
				lit := &ast.RenderContext{Dialect: ast.ParamInlineLiteral, UnqualifiedCols: true}
				d.colMeta.DefaultExpr.Render(lit, b)
				rc.Fail(lit.Err)
			}
			if len(d.colMeta.Codecs) > 0 {
				b.WriteString(" CODEC(")
				for i, cd := range d.colMeta.Codecs {
					writeIf(b, i > 0, ", ")
					b.WriteString(cd.SQL)
				}
				b.WriteByte(')')
			}
		case "DROP_COL":
			if d.sync {
				rc.ForceSetting("alter_sync", 1)
			}
			writeTableHeader(rc, b, "ALTER TABLE ", d.info, d.cluster)
			b.WriteString(" DROP COLUMN ")
			writeIf(b, d.cond, "IF EXISTS ")
			rc.WriteIdent(b, d.colName)
		case "DROP_PART", "DETACH_PART", "ATTACH_PART":
			if d.sync {
				rc.ForceSetting("alter_sync", 1)
			}
			verb := strings.TrimSuffix(d.op, "_PART")
			writeTableHeader(rc, b, "ALTER TABLE ", d.info, d.cluster)
			b.WriteString(" " + verb + " PARTITION ID " + sqllex.QuoteSQLString(d.partID))
		case "ADD_INDEX":
			if d.sync {
				rc.ForceSetting("alter_sync", 1)
			}
			writeTableHeader(rc, b, "ALTER TABLE ", d.info, d.cluster)
			b.WriteString(" ADD INDEX ")
			writeIf(b, d.cond, "IF NOT EXISTS ")
			rc.WriteIdent(b, d.colName)
			b.WriteByte(' ')
			lit := &ast.RenderContext{Dialect: ast.ParamInlineLiteral, UnqualifiedCols: true}
			d.idxExpr.Render(lit, b)
			rc.Fail(lit.Err)
			b.WriteString(" TYPE " + d.idxType + " GRANULARITY " + strconv.FormatUint(d.idxGran, 10))
		case "MAT_INDEX":
			if d.sync {
				rc.ForceSetting("mutations_sync", 1)
			}
			writeTableHeader(rc, b, "ALTER TABLE ", d.info, d.cluster)
			b.WriteString(" MATERIALIZE INDEX ")
			rc.WriteIdent(b, d.colName)
			if d.partID != "" {
				b.WriteString(" IN PARTITION ID " + sqllex.QuoteSQLString(d.partID))
			}
		case "MODIFY_TTL":
			if d.sync {
				rc.ForceSetting("mutations_sync", 1)
			}
			writeTableHeader(rc, b, "ALTER TABLE ", d.info, d.cluster)
			b.WriteString(" MODIFY TTL ")
			lit := &ast.RenderContext{Dialect: ast.ParamInlineLiteral, UnqualifiedCols: true}
			d.idxExpr.Render(lit, b)
			rc.Fail(lit.Err)
			if d.idxType != "" {
				b.WriteByte(' ')
				b.WriteString(d.idxType)
			}
		case "CREATE_MV":
			b.WriteString("CREATE MATERIALIZED VIEW ")
			writeIf(b, d.cond, "IF NOT EXISTS ")
			writeQualifiedView(rc, b, d.viewDB, d.viewName, d.cluster)
			b.WriteString(" TO ")
			if d.targetInfo.Database != "" {
				rc.WriteIdent(b, d.targetInfo.Database)
				b.WriteByte('.')
			}
			rc.WriteIdent(b, d.targetInfo.Name)
			b.WriteString(" AS ")
			viewPlan, err := d.viewQuery.ToSQL(query.WithParamDialect(query.ParamInlineLiteral), query.WithSettingsMode(query.SettingsInlineAll))
			if err != nil {
				return err
			}
			b.WriteString(viewPlan.Statement)
		case "CREATE_VIEW":
			b.WriteString("CREATE VIEW ")
			writeIf(b, d.cond, "IF NOT EXISTS ")
			writeQualifiedView(rc, b, d.viewDB, d.viewName, d.cluster)
			b.WriteString(" AS ")
			viewPlan, err := d.viewQuery.ToSQL(query.WithParamDialect(query.ParamInlineLiteral), query.WithSettingsMode(query.SettingsInlineAll))
			if err != nil {
				return err
			}
			b.WriteString(viewPlan.Statement)
		case "DROP_VIEW":
			b.WriteString("DROP VIEW ")
			writeIf(b, d.cond, "IF EXISTS ")
			writeQualifiedView(rc, b, d.viewDB, d.viewName, d.cluster)
			writeIf(b, d.sync, " SYNC")
		default:
			return fmt.Errorf("ckadmin: unknown DDL op %q", d.op)
		}
		return nil
	})
}

func compilePlan(preErr error, settings []query.SettingKV, opts []query.CompileOption, render func(*ast.RenderContext, *strings.Builder) error) (query.CompiledPlan, error) {
	var compile func(query.CompileTarget, []query.SettingKV) (query.CompiledPlan, error)
	compile = func(target query.CompileTarget, extra []query.SettingKV) (query.CompiledPlan, error) {
		if err := cmp.Or(preErr, query.ValidateSettings(settings), query.ValidateSettings(extra)); err != nil {
			return query.CompiledPlan{}, err
		}
		userSettings := append(slices.Clone(settings), extra...)
		rb := ast.AcquireRender(target.ParamDialect, target.ParamPrefix)
		defer ast.ReleaseRender(rb)
		rc, b := &rb.RC, &rb.B
		if err := cmp.Or(render(rc, b), rc.Err); err != nil {
			return query.CompiledPlan{}, err
		}
		sqlText, err := query.MergeSettingsSQL(b.String(), target.SettingsMode, rc.ForcedSettings, userSettings)
		if err != nil {
			return query.CompiledPlan{}, err
		}
		var caps query.DriverCapabilities
		if len(rc.Params) > 0 && target.ParamDialect == query.ParamClickHouseNative {
			caps |= query.CapNativeParams
		}
		p := query.CompiledPlan{
			Statement: sqlText, OrderedParams: query.ConvertParams(rc.Params),
			ForcedSettings: rc.ForcedSettings, UserSettings: userSettings, RequiredCaps: caps,
		}
		return p.WithCompiler(target, compile), nil
	}
	return compile(query.ResolveTarget(opts), nil)
}
func writeQualifiedView(rc *ast.RenderContext, b *strings.Builder, db, name, cluster string) {
	if db != "" {
		rc.WriteIdent(b, db)
		b.WriteByte('.')
	}
	rc.WriteIdent(b, name)
	writeOnCluster(rc, b, cluster)
}
func writeOnCluster(rc *ast.RenderContext, b *strings.Builder, cluster string) {
	if cluster != "" {
		b.WriteString(" ON CLUSTER ")
		rc.WriteIdent(b, cluster)
	}
}
func writeTableHeader(rc *ast.RenderContext, b *strings.Builder, prefix string, info schema.TableInfo, cluster string) {
	b.WriteString(prefix)
	if !info.Temporary && info.Database != "" {
		rc.WriteIdent(b, info.Database)
		b.WriteByte('.')
	}
	rc.WriteIdent(b, info.Name)
	writeOnCluster(rc, b, cluster)
}
func writePartition(rc *ast.RenderContext, b *strings.Builder, prefix, partID string, partExpr expr.AnyExpr) {
	if partID != "" {
		b.WriteString(prefix + "PARTITION ID " + sqllex.QuoteSQLString(partID))
	} else if partExpr != nil && partExpr.ExprAST() != nil {
		b.WriteString(prefix + "PARTITION ")
		lit := &ast.RenderContext{Dialect: ast.ParamInlineLiteral, UnqualifiedCols: true}
		partExpr.ExprAST().Render(lit, b)
		rc.Fail(lit.Err)
	}
}
