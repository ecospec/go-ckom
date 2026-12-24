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

type (
	Mutation struct {
		info            schema.TableInfo
		where           expr.Bool
		partID, cluster string
		partExpr        expr.AnyExpr
		lwDelSync       *int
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
func (m Mutation) InPartitionID(id string) Mutation          { m.partID = id; return m }
func (m Mutation) InPartitionExpr(ex expr.AnyExpr) Mutation  { m.partExpr = ex; return m }
func (m Mutation) OnCluster(cluster string) Mutation         { m.cluster = cluster; return m }
func (m Mutation) LightweightDeletesSync(level int) Mutation { m.lwDelSync = new(level); return m }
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
		rc.UnqualifiedCols = true
		ast.Walk(m.where.ExprAST(), func(n ast.Expr) bool {
			if n.IsDDLOnly() {
				rc.Fail(fmt.Errorf("ckadmin: EPHEMERAL column %q cannot be referenced", n.Name))
			}
			return rc.Err == nil
		})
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

func compilePlan(preErr error, settings []query.SettingKV, opts []query.CompileOption, render func(*ast.RenderContext, *strings.Builder) error) (query.CompiledPlan, error) {
	if err := cmp.Or(preErr, query.ValidateSettings(settings)); err != nil {
		return query.CompiledPlan{}, err
	}
	target := query.ResolveTarget(opts)
	rb := ast.AcquireRender(target.ParamDialect, target.ParamPrefix)
	defer ast.ReleaseRender(rb)
	rc, b := &rb.RC, &rb.B
	if err := cmp.Or(render(rc, b), rc.Err); err != nil {
		return query.CompiledPlan{}, err
	}
	query.AppendInlineSettings(b, target.SettingsMode, rc.ForcedSettings, settings)
	sqlText, err := sqllex.ValidateSingleStatement(b.String())
	if err != nil {
		return query.CompiledPlan{}, err
	}
	var caps query.DriverCapabilities
	if len(rc.Params) > 0 && target.ParamDialect == query.ParamClickHouseNative {
		caps |= query.CapNativeParams
	}
	return query.CompiledPlan{Statement: sqlText, OrderedParams: query.ConvertParams(rc.Params), ForcedSettings: rc.ForcedSettings, UserSettings: slices.Clone(settings), RequiredCaps: caps}, nil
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
