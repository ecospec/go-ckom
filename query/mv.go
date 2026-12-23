package query

import (
	"errors"
	"strings"

	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

// MaterializedViewStmt builds ClickHouse `CREATE [OR REPLACE] MATERIALIZED VIEW`
// and matching `DROP VIEW` DDL statements, automatically lowering the inner SELECT
// with ParamInlineLiteral for ClickHouse DDL compatibility.
type MaterializedViewStmt struct {
	name        string
	database    string
	cluster     string
	ifNotExists bool
	orReplace   bool
	target      *ast.Relation
	targetErr   error
	populate    bool
	selectQ     AnyQuery
	settings    []SettingKV
}

// CreateMaterializedView starts an immutable CREATE MATERIALIZED VIEW DDL builder.
func CreateMaterializedView(name string, selectQ AnyQuery) *MaterializedViewStmt {
	return &MaterializedViewStmt{
		name:    name,
		selectQ: selectQ,
	}
}

func (m *MaterializedViewStmt) clone() *MaterializedViewStmt {
	if m == nil {
		return &MaterializedViewStmt{}
	}
	cp := *m
	if m.target != nil {
		t := *m.target
		cp.target = &t
	}
	cp.settings = append([]SettingKV(nil), m.settings...)
	return &cp
}

// Database qualifies the materialized view with `db.name`.
func (m *MaterializedViewStmt) Database(db string) *MaterializedViewStmt {
	cp := m.clone()
	cp.database = db
	return cp
}

// OnCluster emits `ON CLUSTER `cluster``.
func (m *MaterializedViewStmt) OnCluster(cluster string) *MaterializedViewStmt {
	cp := m.clone()
	cp.cluster = cluster
	return cp
}

// IfNotExists emits `CREATE MATERIALIZED VIEW IF NOT EXISTS ...`.
func (m *MaterializedViewStmt) IfNotExists() *MaterializedViewStmt {
	cp := m.clone()
	cp.ifNotExists = true
	return cp
}

// OrReplace emits `CREATE OR REPLACE MATERIALIZED VIEW ...`.
func (m *MaterializedViewStmt) OrReplace() *MaterializedViewStmt {
	cp := m.clone()
	cp.orReplace = true
	return cp
}

// To points the materialized view at an existing destination table (`TO [db.]table`).
func (m *MaterializedViewStmt) To(target ast.RelationSource) *MaterializedViewStmt {
	cp := m.clone()
	if target == nil {
		cp.target = nil
		cp.targetErr = errors.New("query.CreateMaterializedView: target table is nil")
		return cp
	}
	if validatable, ok := target.(interface{ Validate() error }); ok {
		if err := validatable.Validate(); err != nil {
			cp.targetErr = err
		}
	}
	rel := target.RelationAST()
	if rel.Subquery != nil || rel.TableFunction != nil || rel.IsCTE || rel.Name == "" {
		cp.targetErr = errors.New("query.CreateMaterializedView: TO target must be a concrete table")
		return cp
	}
	cp.target = &rel
	return cp
}

// Populate emits the ClickHouse `POPULATE` clause.
func (m *MaterializedViewStmt) Populate() *MaterializedViewStmt {
	cp := m.clone()
	cp.populate = true
	return cp
}

// Settings attaches DDL/query settings to the statement.
func (m *MaterializedViewStmt) Settings(kvs ...SettingKV) *MaterializedViewStmt {
	cp := m.clone()
	cp.settings = append(cp.settings, kvs...)
	return cp
}

// ToSQL compiles the CREATE MATERIALIZED VIEW statement into a CompiledPlan,
// automatically compiling the inner SELECT with ParamInlineLiteral.
func (m *MaterializedViewStmt) ToSQL(opts ...CompileOption) (CompiledPlan, error) {
	if m == nil {
		return CompiledPlan{}, errors.New("query.CreateMaterializedView: nil statement")
	}
	if m.targetErr != nil {
		return CompiledPlan{}, m.targetErr
	}
	if m.selectQ == nil {
		return CompiledPlan{}, errors.New("query.CreateMaterializedView: SELECT query is required")
	}
	if m.ifNotExists && m.orReplace {
		return CompiledPlan{}, errors.New("query.CreateMaterializedView: cannot combine IfNotExists() and OrReplace()")
	}
	if err := ValidateSettings(m.settings); err != nil {
		return CompiledPlan{}, err
	}

	selPlan, err := m.selectQ.ToSQL(
		WithParamDialect(ParamInlineLiteral),
		WithSettingsMode(SettingsWireOutOfBand),
	)
	if err != nil {
		return CompiledPlan{}, err
	}

	target := ResolveTarget(opts)
	rc := ast.NewRenderContext(ParamInlineLiteral, target.ParamPrefix)
	for k, v := range selPlan.ForcedSettings {
		rc.ForceSetting(k, v)
	}

	meta := newPlanMeta()
	meta.addSettings(selPlan.UserSettings)
	meta.addSettings(m.settings)
	if err := meta.validate(); err != nil {
		return CompiledPlan{}, err
	}

	var b strings.Builder
	switch {
	case m.orReplace:
		b.WriteString("CREATE OR REPLACE MATERIALIZED VIEW ")
	case m.ifNotExists:
		b.WriteString("CREATE MATERIALIZED VIEW IF NOT EXISTS ")
	default:
		b.WriteString("CREATE MATERIALIZED VIEW ")
	}
	if m.database != "" {
		b.WriteString(rc.QuoteIdent(m.database))
		b.WriteByte('.')
	}
	b.WriteString(rc.QuoteIdent(m.name))
	if m.cluster != "" {
		b.WriteString(" ON CLUSTER ")
		b.WriteString(rc.QuoteIdent(m.cluster))
	}
	if m.target != nil {
		b.WriteString(" TO ")
		if m.target.Database != "" {
			b.WriteString(rc.QuoteIdent(m.target.Database))
			b.WriteByte('.')
		}
		b.WriteString(rc.QuoteIdent(m.target.Name))
	}
	if m.populate {
		b.WriteString(" POPULATE")
	}
	b.WriteString(" AS ")
	b.WriteString(selPlan.Statement)

	if rc.Err != nil {
		return CompiledPlan{}, rc.Err
	}
	AppendInlineSettings(&b, target.SettingsMode, rc.ForcedSettings, meta.userSettings)
	sqlText, err := sqllex.ValidateSingleStatement(b.String())
	if err != nil {
		return CompiledPlan{}, err
	}
	return CompiledPlan{
		Statement:      sqlText,
		ForcedSettings: rc.ForcedSettings,
		UserSettings:   append([]SettingKV(nil), meta.userSettings...),
		RequiredCaps:   selPlan.RequiredCaps &^ CapNativeParams,
		ExternalTables: selPlan.ExternalTables,
	}, nil
}

// CreateDDL renders the CREATE MATERIALIZED VIEW DDL string with any settings inlined.
func (m *MaterializedViewStmt) CreateDDL() (string, error) {
	plan, err := m.ToSQL(WithSettingsMode(SettingsInlineAll))
	if err != nil {
		return "", err
	}
	return plan.Statement, nil
}

// DropDDL renders `DROP VIEW [IF EXISTS] [db.]name [ON CLUSTER ...]`.
func (m *MaterializedViewStmt) DropDDL(ifExists ...bool) (string, error) {
	if m == nil {
		return "", errors.New("query.CreateMaterializedView: nil statement")
	}
	var b strings.Builder
	b.WriteString("DROP VIEW ")
	if len(ifExists) > 0 && ifExists[0] {
		b.WriteString("IF EXISTS ")
	}
	if m.database != "" {
		qdb, err := sqllex.QuoteBacktick(m.database)
		if err != nil {
			return "", err
		}
		b.WriteString(qdb)
		b.WriteByte('.')
	}
	qname, err := sqllex.QuoteBacktick(m.name)
	if err != nil {
		return "", err
	}
	b.WriteString(qname)
	if m.cluster != "" {
		qcl, err := sqllex.QuoteBacktick(m.cluster)
		if err != nil {
			return "", err
		}
		b.WriteString(" ON CLUSTER ")
		b.WriteString(qcl)
	}
	return sqllex.ValidateSingleStatement(b.String())
}
