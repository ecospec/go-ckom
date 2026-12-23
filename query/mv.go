package query

import (
	"cmp"
	"errors"
	"strings"

	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

// MaterializedViewStmt builds ClickHouse `CREATE [OR REPLACE] MATERIALIZED VIEW`
// and matching `DROP VIEW` DDL statements, lowering inner SELECT with ParamInlineLiteral.
type MaterializedViewStmt struct {
	name, database, cluster          string
	ifNotExists, orReplace, populate bool
	target                           *ast.Relation
	targetErr                        error
	selectQ                          AnyQuery
	settings                         []SettingKV
}

func CreateMaterializedView(name string, selectQ AnyQuery) *MaterializedViewStmt { return &MaterializedViewStmt{name: name, selectQ: selectQ} }
func (m *MaterializedViewStmt) clone() *MaterializedViewStmt {
	var cp MaterializedViewStmt
	if m != nil {
		cp = *m
	}
	return &cp
}
func (m *MaterializedViewStmt) Database(db string) *MaterializedViewStmt        { cp := m.clone(); cp.database = db; return cp }
func (m *MaterializedViewStmt) OnCluster(c string) *MaterializedViewStmt        { cp := m.clone(); cp.cluster = c; return cp }
func (m *MaterializedViewStmt) IfNotExists() *MaterializedViewStmt              { cp := m.clone(); cp.ifNotExists = true; return cp }
func (m *MaterializedViewStmt) OrReplace() *MaterializedViewStmt                { cp := m.clone(); cp.orReplace = true; return cp }
func (m *MaterializedViewStmt) Populate() *MaterializedViewStmt                 { cp := m.clone(); cp.populate = true; return cp }
func (m *MaterializedViewStmt) Settings(kvs ...SettingKV) *MaterializedViewStmt { cp := m.clone(); cp.settings = appendSlice(cp.settings, kvs...); return cp }
func (m *MaterializedViewStmt) To(target ast.RelationSource) *MaterializedViewStmt {
	cp := m.clone()
	if target == nil {
		cp.target, cp.targetErr = nil, errors.New("query.CreateMaterializedView: target table is nil")
		return cp
	}
	if v, ok := target.(interface{ Validate() error }); ok {
		cp.targetErr = cmp.Or(v.Validate(), cp.targetErr)
	}
	rel := target.RelationAST()
	if rel.Subquery != nil || rel.TableFunction != nil || rel.IsCTE || rel.Name == "" {
		cp.targetErr = errors.New("query.CreateMaterializedView: TO target must be a concrete table")
		return cp
	}
	cp.target = &rel
	return cp
}

func (m *MaterializedViewStmt) ToSQL(opts ...CompileOption) (CompiledPlan, error) {
	switch {
	case m == nil:
		return CompiledPlan{}, errors.New("query.CreateMaterializedView: nil statement")
	case m.targetErr != nil:
		return CompiledPlan{}, m.targetErr
	case m.selectQ == nil:
		return CompiledPlan{}, errors.New("query.CreateMaterializedView: SELECT query is required")
	case m.ifNotExists && m.orReplace:
		return CompiledPlan{}, errors.New("query.CreateMaterializedView: cannot combine IfNotExists() and OrReplace()")
	}
	if err := ValidateSettings(m.settings); err != nil {
		return CompiledPlan{}, err
	}
	selPlan, err := m.selectQ.ToSQL(WithParamDialect(ParamInlineLiteral), WithSettingsMode(SettingsWireOutOfBand))
	if err != nil {
		return CompiledPlan{}, err
	}
	target := ResolveTarget(opts)
	rc := ast.NewRenderContext(ParamInlineLiteral, target.ParamPrefix)
	rc.HasRawSQL = true
	for k, v := range selPlan.ForcedSettings {
		rc.ForceSetting(k, v)
	}
	var meta planMeta
	if err := cmp.Or(meta.addSettings(selPlan.UserSettings), meta.addSettings(m.settings)); err != nil {
		return CompiledPlan{}, err
	}
	var b strings.Builder
	b.Grow(96 + len(selPlan.Statement))
	hdr := "CREATE MATERIALIZED VIEW "
	if m.orReplace {
		hdr = "CREATE OR REPLACE MATERIALIZED VIEW "
	} else if m.ifNotExists {
		hdr = "CREATE MATERIALIZED VIEW IF NOT EXISTS "
	}
	b.WriteString(hdr)
	writeQualifiedIdent(rc, &b, m.database, m.name)
	if m.cluster != "" {
		b.WriteString(" ON CLUSTER ")
		rc.WriteIdent(&b, m.cluster)
	}
	if m.target != nil {
		b.WriteString(" TO ")
		writeQualifiedIdent(rc, &b, m.target.Database, m.target.Name)
	}
	writeIf(&b, m.populate, " POPULATE")
	b.WriteString(" AS ")
	b.WriteString(selPlan.Statement)
	return buildPlan(rc, &b, target, CompiledPlan{
		UserSettings: meta.userSettings, RequiredCaps: selPlan.RequiredCaps &^ CapNativeParams, ExternalTables: selPlan.ExternalTables,
	}, "")
}

func (m *MaterializedViewStmt) CreateDDL() (string, error) {
	plan, err := m.ToSQL(WithSettingsMode(SettingsInlineAll))
	return plan.Statement, err
}
func (m *MaterializedViewStmt) DropDDL(ifExists ...bool) (string, error) {
	if m == nil {
		return "", errors.New("query.CreateMaterializedView: nil statement")
	}
	var b strings.Builder
	b.WriteString("DROP VIEW ")
	writeIf(&b, len(ifExists) > 0 && ifExists[0], "IF EXISTS ")
	if err := writeQualifiedBacktick(&b, m.database, m.name); err != nil {
		return "", err
	}
	if m.cluster != "" {
		b.WriteString(" ON CLUSTER ")
		if err := sqllex.WriteQuotedBacktick(&b, m.cluster); err != nil {
			return "", err
		}
	}
	return sqllex.ValidateSingleStatement(b.String())
}
