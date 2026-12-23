package query

import (
	"errors"
	"fmt"
	"strings"

	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/schema"
)

// InsertBuilder builds immutable ClickHouse INSERT INTO ... VALUES / SELECT / BatchSpec plans.
// Compile-time column role gating rejects ComputedCol (MATERIALIZED / ALIAS) while
// permitting Col and EphemeralCol.
type InsertBuilder[C schema.Cap] struct {
	info     schema.TableInfo
	cols     []schema.InsertColumn
	rows     [][]schema.Assignment
	fromSel  AnyQuery
	settings []SettingKV
	err      error
}

// InsertInto starts an immutable INSERT builder for tbl.
func InsertInto[C schema.Cap](tbl schema.TableSource[C]) InsertBuilder[C] {
	info := tbl.TableMetaInfo()
	return InsertBuilder[C]{info: info, err: info.Err}
}

// Columns specifies the target columns (rejects ComputedCol at compile time).
func (ib InsertBuilder[C]) Columns(cols ...schema.InsertColumn) InsertBuilder[C] {
	ib.cols = append([]schema.InsertColumn(nil), cols...)
	return ib
}

// Row appends a typed row of assignments (`col.Set(v)`, `col.SetDefault()`, `col.SetOptional(...)`).
func (ib InsertBuilder[C]) Row(assigns ...schema.Assignment) InsertBuilder[C] {
	out := append([][]schema.Assignment(nil), ib.rows...)
	out = append(out, append([]schema.Assignment(nil), assigns...))
	ib.rows = out
	return ib
}

// FromSelect configures `INSERT INTO tbl (cols...) SELECT ...`.
func (ib InsertBuilder[C]) FromSelect(q AnyQuery) InsertBuilder[C] {
	ib.fromSel = q
	return ib
}

// Settings attaches query-level ClickHouse settings to the INSERT.
func (ib InsertBuilder[C]) Settings(kvs ...SettingKV) InsertBuilder[C] {
	out := append([]SettingKV(nil), ib.settings...)
	out = append(out, kvs...)
	ib.settings = out
	return ib
}

func (ib InsertBuilder[C]) tableQualified() (string, error) {
	qName, err := sqllex.QuoteBacktick(ib.info.Name)
	if err != nil {
		return "", err
	}
	if ib.info.Database != "" && !ib.info.Temporary {
		qDB, err := sqllex.QuoteBacktick(ib.info.Database)
		if err != nil {
			return "", err
		}
		return qDB + "." + qName, nil
	}
	return qName, nil
}

func (ib InsertBuilder[C]) validateWritableCols(names []string) error {
	if ib.err != nil {
		return ib.err
	}
	roleByName := make(map[string]schema.ColumnRole, len(ib.info.Columns))
	for _, c := range ib.info.Columns {
		roleByName[c.Name] = c.Role
	}
	seen := make(map[string]struct{}, len(names))
	for _, nm := range names {
		if _, dup := seen[nm]; dup {
			return fmt.Errorf("query.InsertInto: duplicate column %q", nm)
		}
		seen[nm] = struct{}{}
		role, ok := roleByName[nm]
		if !ok {
			return fmt.Errorf("query.InsertInto: column %q not found on table %q", nm, ib.info.Name)
		}
		if role == schema.RoleMaterialized || role == schema.RoleAlias {
			return fmt.Errorf("query.InsertInto: computed column %q is read-only", nm)
		}
	}
	return nil
}

func (ib InsertBuilder[C]) validateSelectAggStateMatch(dstCols []schema.ColumnMeta, sel AnyQuery) error {
	provider, ok := sel.(interface{ selectItems() []expr.SelectItem })
	if !ok {
		return nil
	}
	projs := provider.selectItems()
	if len(projs) == 0 || len(projs) != len(dstCols) {
		return nil
	}
	for i, dst := range dstCols {
		srcDesc := projs[i].TypeDesc()
		dstIsAgg := dst.Type.Kind() == chtype.AggregateFunction
		srcIsAgg := srcDesc.Kind() == chtype.AggregateFunction
		if !dstIsAgg && !srcIsAgg {
			continue
		}
		if !dstIsAgg || !srcIsAgg || !dst.Type.Equal(srcDesc) {
			return fmt.Errorf(
				"query.InsertInto: column %q expects %s, but SELECT projection %d produces %s (ClickHouse Code 43 AggregateFunction mismatch)",
				dst.Name, dst.Type.Format(), i, srcDesc.Format(),
			)
		}
	}
	return nil
}

func (ib InsertBuilder[C]) targetColumnMetas() []schema.ColumnMeta {
	if len(ib.cols) > 0 {
		out := make([]schema.ColumnMeta, len(ib.cols))
		for i, c := range ib.cols {
			out[i] = schema.ColumnMeta{Name: c.ColumnName(), Type: c.TypeDesc(), Role: c.Role()}
		}
		return out
	}
	out := make([]schema.ColumnMeta, 0, len(ib.info.Columns))
	for _, c := range ib.info.Columns {
		if c.Role == schema.RoleMaterialized || c.Role == schema.RoleAlias {
			continue
		}
		out = append(out, c)
	}
	return out
}

// BatchSpec builds a decoupled Layer 3 InsertSpec for Layer 4 columnar batch writers.
func (ib InsertBuilder[C]) BatchSpec() (InsertSpec, error) {
	if ib.err != nil {
		return InsertSpec{}, ib.err
	}
	if err := ValidateSettings(ib.settings); err != nil {
		return InsertSpec{}, err
	}
	metas := ib.targetColumnMetas()
	if len(metas) == 0 {
		return InsertSpec{}, errors.New("query.InsertInto: no writable columns in BatchSpec")
	}
	colSpecs := make([]InsertColSpec, len(metas))
	colNames := make([]string, len(metas))
	caps := CapBatch
	for i, m := range metas {
		colNames[i] = m.Name
		colSpecs[i] = InsertColSpec{Index: i, Name: m.Name, Type: m.Type, TypeSQL: m.Type.Format()}
		caps |= capsFromTypeDesc(m.Type)
	}
	if err := ib.validateWritableCols(colNames); err != nil {
		return InsertSpec{}, err
	}
	tblSQL, err := ib.tableQualified()
	if err != nil {
		return InsertSpec{}, err
	}
	var b strings.Builder
	b.WriteString("INSERT INTO ")
	b.WriteString(tblSQL)
	b.WriteString(" (")
	for i, c := range colSpecs {
		if i > 0 {
			b.WriteString(", ")
		}
		q, err := sqllex.QuoteBacktick(c.Name)
		if err != nil {
			return InsertSpec{}, err
		}
		b.WriteString(q)
	}
	b.WriteString(") FORMAT Native")
	return InsertSpec{
		Database:     ib.info.Database,
		Table:        ib.info.Name,
		Statement:    b.String(),
		Columns:      colSpecs,
		Settings:     append([]SettingKV(nil), ib.settings...),
		RequiredCaps: caps,
	}, nil
}

// ToSQL compiles INSERT INTO ... VALUES or INSERT INTO ... SELECT into a CompiledPlan.
func (ib InsertBuilder[C]) ToSQL(opts ...CompileOption) (CompiledPlan, error) {
	if ib.err != nil {
		return CompiledPlan{}, ib.err
	}
	if err := ValidateSettings(ib.settings); err != nil {
		return CompiledPlan{}, err
	}
	tblSQL, err := ib.tableQualified()
	if err != nil {
		return CompiledPlan{}, err
	}
	target := ResolveTarget(opts)
	rc := ast.NewRenderContext(target.ParamDialect, target.ParamPrefix)
	var b strings.Builder

	if ib.fromSel != nil {
		if len(ib.rows) > 0 {
			return CompiledPlan{}, errors.New("query.InsertInto: cannot combine Row() and FromSelect()")
		}
		b.WriteString("INSERT INTO ")
		b.WriteString(tblSQL)
		if len(ib.cols) > 0 {
			names := make([]string, len(ib.cols))
			for i, c := range ib.cols {
				names[i] = c.ColumnName()
			}
			if err := ib.validateWritableCols(names); err != nil {
				return CompiledPlan{}, err
			}
			if got := ib.fromSel.ProjectionCount(); got > 0 && got != len(ib.cols) {
				return CompiledPlan{}, fmt.Errorf("query.InsertInto: %d target columns != %d SELECT projections", len(ib.cols), got)
			}
			b.WriteString(" (")
			for i, nm := range names {
				if i > 0 {
					b.WriteString(", ")
				}
				b.WriteString(rc.QuoteIdent(nm))
			}
			b.WriteByte(')')
		}
		if err := ib.validateSelectAggStateMatch(ib.targetColumnMetas(), ib.fromSel); err != nil {
			return CompiledPlan{}, err
		}

		// Propagate ExternalTables, UserSettings, and RequiredCaps from the inner SELECT.
		meta := newPlanMeta()
		collectAnyQueryMeta(ib.fromSel, meta, make(map[uint64]bool))
		meta.addSettings(ib.settings)
		if err := meta.validate(); err != nil {
			return CompiledPlan{}, err
		}

		b.WriteByte(' ')
		ib.fromSel.RenderQuery(rc, &b)
		if rc.Err != nil {
			return CompiledPlan{}, rc.Err
		}
		AppendInlineSettings(&b, target.SettingsMode, rc.ForcedSettings, meta.userSettings)
		sqlText, err := sqllex.ValidateSingleStatement(b.String())
		if err != nil {
			return CompiledPlan{}, err
		}
		caps := meta.requiredCaps
		if len(meta.externalTables) > 0 {
			caps |= CapExternalTables
		}
		if len(rc.Params) > 0 && target.ParamDialect == ParamClickHouseNative {
			caps |= CapNativeParams
		}
		return CompiledPlan{
			Statement:      sqlText,
			OrderedParams:  ConvertParams(rc.Params),
			ForcedSettings: rc.ForcedSettings,
			UserSettings:   append([]SettingKV(nil), meta.userSettings...),
			RequiredCaps:   caps,
			ExternalTables: append([]ExternalTableSpec(nil), meta.externalTables...),
		}, nil
	}

	if len(ib.rows) == 0 {
		return CompiledPlan{}, errors.New("query.InsertInto: requires at least one Row() or FromSelect()")
	}

	// Determine column order from explicit .Columns(...) or first Row().
	var colNames []string
	if len(ib.cols) > 0 {
		colNames = make([]string, len(ib.cols))
		for i, c := range ib.cols {
			colNames[i] = c.ColumnName()
		}
	} else {
		colNames = make([]string, len(ib.rows[0]))
		for i, a := range ib.rows[0] {
			colNames[i] = a.Column
		}
	}
	if err := ib.validateWritableCols(colNames); err != nil {
		return CompiledPlan{}, err
	}

	// Pre-index rows and detect columns containing DEFAULT in any row so ClickHouse
	// ValuesBlockInputFormat stays on its streaming fast path without Code 47.
	rowMaps := make([]map[string]schema.Assignment, len(ib.rows))
	colHasDefault := make(map[string]bool, len(colNames))
	for rIdx, row := range ib.rows {
		byCol := make(map[string]schema.Assignment, len(row))
		for _, a := range row {
			byCol[a.Column] = a
		}
		rowMaps[rIdx] = byCol
		for _, nm := range colNames {
			a, ok := byCol[nm]
			if !ok || a.Default {
				colHasDefault[nm] = true
			}
		}
	}

	b.WriteString("INSERT INTO ")
	b.WriteString(tblSQL)
	b.WriteString(" (")
	for i, nm := range colNames {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(rc.QuoteIdent(nm))
	}
	b.WriteString(") VALUES ")

	for rIdx, byCol := range rowMaps {
		if rIdx > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('(')
		for cIdx, nm := range colNames {
			if cIdx > 0 {
				b.WriteString(", ")
			}
			a, ok := byCol[nm]
			if !ok || a.Default {
				b.WriteString("DEFAULT")
				continue
			}
			if a.Expr != nil {
				checkNoDDLOnly(rc, a.Expr)
				if colHasDefault[nm] {
					litRC := ast.NewRenderContext(ast.ParamInlineLiteral, "")
					litRC.UnqualifiedCols = true
					a.Expr.Render(litRC, &b)
					if litRC.Err != nil {
						rc.Fail(litRC.Err)
					}
				} else {
					a.Expr.Render(rc, &b)
				}
				continue
			}
			if colHasDefault[nm] {
				rebound, err := chtype.RebindParameterType(a.Type, a.Value)
				if err != nil {
					rc.Fail(err)
					b.WriteString("NULL")
					continue
				}
				lit, err := chtype.FormatSQLLiteral(rebound, a.Value)
				if err != nil {
					rc.Fail(err)
					b.WriteString("NULL")
					continue
				}
				b.WriteString(lit)
				continue
			}
			b.WriteString(rc.AddParam(a.Type, a.Value))
		}
		b.WriteByte(')')
	}
	if rc.Err != nil {
		return CompiledPlan{}, rc.Err
	}
	AppendInlineSettings(&b, target.SettingsMode, rc.ForcedSettings, ib.settings)
	sqlText, err := sqllex.ValidateSingleStatement(b.String())
	if err != nil {
		return CompiledPlan{}, err
	}
	var caps DriverCapabilities
	if len(rc.Params) > 0 && target.ParamDialect == ParamClickHouseNative {
		caps |= CapNativeParams
	}
	return CompiledPlan{
		Statement:      sqlText,
		OrderedParams:  ConvertParams(rc.Params),
		ForcedSettings: rc.ForcedSettings,
		UserSettings:   append([]SettingKV(nil), ib.settings...),
		RequiredCaps:   caps,
	}, nil
}
