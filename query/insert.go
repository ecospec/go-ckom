package query

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/schema"
)

// InsertBuilder builds immutable ClickHouse INSERT INTO ... VALUES / SELECT / BatchSpec plans.
type InsertBuilder[C schema.Cap] struct {
	info     *schema.TableInfo
	cols     []schema.InsertColumn
	rows     [][]schema.Assignment
	fromSel  AnyQuery
	settings []SettingKV
	err      error
}

func InsertInto[C schema.Cap](tbl schema.TableSource[C]) InsertBuilder[C]          { info := tbl.TableMetaInfo(); return InsertBuilder[C]{info: &info, err: info.Err} }
func (ib InsertBuilder[C]) Columns(cols ...schema.InsertColumn) InsertBuilder[C]   { ib.cols = slices.Clone(cols); return ib }
func (ib InsertBuilder[C]) Row(assigns ...schema.Assignment) InsertBuilder[C]      { ib.rows = appendSlice(ib.rows, slices.Clone(assigns)); return ib }
func (ib InsertBuilder[C]) FromSelect(q AnyQuery) InsertBuilder[C]                 { ib.fromSel = q; return ib }
func (ib InsertBuilder[C]) Settings(kvs ...SettingKV) InsertBuilder[C]             { ib.settings = appendSlice(ib.settings, kvs...); return ib }
func (ib InsertBuilder[C]) validateCommon() error                                  { if ib.err != nil { return ib.err }; return ValidateSettings(ib.settings) }
func (ib InsertBuilder[C]) writeTableQualified(b *strings.Builder) error           { if ib.info.Temporary { return sqllex.WriteQuotedBacktick(b, ib.info.Name) }; return writeQualifiedBacktick(b, ib.info.Database, ib.info.Name) }

func checkWritableRole(table, nm string, role schema.ColumnRole, ok bool) error {
	switch {
	case !ok:
		return fmt.Errorf("query.InsertInto: column %q not found on table %q", nm, table)
	case role == schema.RoleMaterialized || role == schema.RoleAlias:
		return fmt.Errorf("query.InsertInto: computed column %q is read-only", nm)
	}
	return nil
}

func validateWritable[T any](info *schema.TableInfo, items []T, nameOf func(T) string) error {
	if len(info.Columns) <= 16 && len(items) <= 16 {
		for i, it := range items {
			nm := nameOf(it)
			for j := range i {
				if nameOf(items[j]) == nm {
					return fmt.Errorf("query.InsertInto: duplicate column %q", nm)
				}
			}
			idx := slices.IndexFunc(info.Columns, func(c schema.ColumnMeta) bool { return c.Name == nm })
			var role schema.ColumnRole
			if idx >= 0 {
				role = info.Columns[idx].Role
			}
			if err := checkWritableRole(info.Name, nm, role, idx >= 0); err != nil {
				return err
			}
		}
		return nil
	}
	roleByName := make(map[string]schema.ColumnRole, len(info.Columns))
	for _, c := range info.Columns {
		roleByName[c.Name] = c.Role
	}
	seen := make(map[string]bool, len(items))
	for _, it := range items {
		nm := nameOf(it)
		if seen[nm] {
			return fmt.Errorf("query.InsertInto: duplicate column %q", nm)
		}
		seen[nm] = true
		role, ok := roleByName[nm]
		if err := checkWritableRole(info.Name, nm, role, ok); err != nil {
			return err
		}
	}
	return nil
}

func (ib InsertBuilder[C]) validateSelectAggStateMatch(sel AnyQuery) error {
	provider, ok := sel.(interface{ selectItems() []expr.SelectItem })
	if !ok {
		return nil
	}
	projs := provider.selectItems()
	if len(projs) == 0 {
		return nil
	}
	dstCols := make([]schema.ColumnMeta, 0, len(ib.info.Columns))
	if len(ib.cols) > 0 {
		for _, c := range ib.cols {
			dstCols = append(dstCols, schema.ColumnMeta{Name: c.ColumnName(), Type: c.TypeDesc()})
		}
	} else {
		for _, c := range ib.info.Columns {
			if c.Role != schema.RoleMaterialized && c.Role != schema.RoleAlias {
				dstCols = append(dstCols, c)
			}
		}
	}
	if len(projs) != len(dstCols) {
		return nil
	}
	for i, dst := range dstCols {
		srcDesc := projs[i].TypeDesc()
		dstAgg, srcAgg := dst.Type.Kind() == chtype.AggregateFunction, srcDesc.Kind() == chtype.AggregateFunction
		if (dstAgg || srcAgg) && (!dstAgg || !srcAgg || !dst.Type.Equal(srcDesc)) {
			return fmt.Errorf("query.InsertInto: column %q expects %s, but SELECT projection %d produces %s (ClickHouse Code 43 AggregateFunction mismatch)", dst.Name, dst.Type.Format(), i, srcDesc.Format())
		}
	}
	return nil
}

func (ib InsertBuilder[C]) BatchSpec() (InsertSpec, error) {
	if err := ib.validateCommon(); err != nil {
		return InsertSpec{}, err
	}
	var colSpecs []InsertColSpec
	caps := CapBatch
	if len(ib.cols) > 0 {
		colSpecs = make([]InsertColSpec, len(ib.cols))
		for i, c := range ib.cols {
			td := c.TypeDesc()
			colSpecs[i] = InsertColSpec{Index: i, Name: c.ColumnName(), Type: td, TypeSQL: td.Format()}
			caps |= capsFromTypeDesc(td)
		}
		if err := validateWritable(ib.info, colSpecs, func(c InsertColSpec) string { return c.Name }); err != nil {
			return InsertSpec{}, err
		}
	} else {
		colSpecs = make([]InsertColSpec, 0, len(ib.info.Columns))
		for _, c := range ib.info.Columns {
			if c.Role != schema.RoleMaterialized && c.Role != schema.RoleAlias {
				colSpecs = append(colSpecs, InsertColSpec{Index: len(colSpecs), Name: c.Name, Type: c.Type, TypeSQL: c.Type.Format()})
				caps |= capsFromTypeDesc(c.Type)
			}
		}
	}
	if len(colSpecs) == 0 {
		return InsertSpec{}, errors.New("query.InsertInto: no writable columns in BatchSpec")
	}
	var b strings.Builder
	b.Grow(48 + len(ib.info.Name) + len(colSpecs)*16)
	b.WriteString("INSERT INTO ")
	if err := ib.writeTableQualified(&b); err != nil {
		return InsertSpec{}, err
	}
	b.WriteString(" (")
	for i, c := range colSpecs {
		writeComma(&b, i)
		if err := sqllex.WriteQuotedBacktick(&b, c.Name); err != nil {
			return InsertSpec{}, err
		}
	}
	b.WriteString(") FORMAT Native")
	return InsertSpec{
		Database: ib.info.Database, Table: ib.info.Name, Statement: b.String(),
		Columns: colSpecs, Settings: slices.Clone(ib.settings), RequiredCaps: caps,
	}, nil
}

func writeBareLiteral(rc *ast.RenderContext, b *strings.Builder, typ chtype.TypeDesc, val any) {
	rebound, err := chtype.RebindParameterType(typ, val)
	if err == nil {
		var lit string
		if lit, err = chtype.FormatSQLLiteral(rebound, val); err == nil {
			b.WriteString(lit)
			return
		}
	}
	rc.Fail(err)
	b.WriteString("NULL")
}

func (ib InsertBuilder[C]) ToSQL(opts ...CompileOption) (CompiledPlan, error) {
	if err := ib.validateCommon(); err != nil {
		return CompiledPlan{}, err
	}
	target := ResolveTarget(opts)
	rc := ast.NewRenderContext(target.ParamDialect, target.ParamPrefix)
	var b strings.Builder
	b.Grow(128 + len(ib.rows)*48)
	b.WriteString("INSERT INTO ")
	if err := ib.writeTableQualified(&b); err != nil {
		return CompiledPlan{}, err
	}
	if ib.fromSel != nil {
		if len(ib.rows) > 0 {
			return CompiledPlan{}, errors.New("query.InsertInto: cannot combine Row() and FromSelect()")
		}
		if len(ib.cols) > 0 {
			if err := validateWritable(ib.info, ib.cols, schema.InsertColumn.ColumnName); err != nil {
				return CompiledPlan{}, err
			}
			if got := ib.fromSel.ProjectionCount(); got > 0 && got != len(ib.cols) {
				return CompiledPlan{}, fmt.Errorf("query.InsertInto: %d target columns != %d SELECT projections", len(ib.cols), got)
			}
			b.WriteString(" (")
			for i, c := range ib.cols {
				writeComma(&b, i)
				rc.WriteIdent(&b, c.ColumnName())
			}
			b.WriteByte(')')
		}
		if err := ib.validateSelectAggStateMatch(ib.fromSel); err != nil {
			return CompiledPlan{}, err
		}
		var meta planMeta
		rc.Extra = &meta
		b.WriteByte(' ')
		ib.fromSel.RenderQuery(rc, &b)
		if rc.Err != nil {
			return CompiledPlan{}, rc.Err
		}
		if err := meta.addSettings(ib.settings); err != nil {
			return CompiledPlan{}, err
		}
		return buildPlan(rc, &b, target, CompiledPlan{
			UserSettings: meta.userSettings, RequiredCaps: meta.requiredCaps, ExternalTables: meta.externalTables,
		}, "")
	}
	if len(ib.rows) == 0 {
		return CompiledPlan{}, errors.New("query.InsertInto: requires at least one Row() or FromSelect()")
	}
	var colNames []string
	if len(ib.cols) > 0 {
		colNames = appendMapped(nil, ib.cols, schema.InsertColumn.ColumnName)
	} else {
		colNames = appendMapped(nil, ib.rows[0], func(a schema.Assignment) string { return a.Column })
	}
	if err := validateWritable(ib.info, colNames, func(s string) string { return s }); err != nil {
		return CompiledPlan{}, err
	}

	// Fast positional path: avoid map allocations when rows match colNames order.
	var defaultStack [64]bool
	var colHasDefault []bool
	if len(colNames) <= len(defaultStack) {
		colHasDefault = defaultStack[:len(colNames)]
	} else {
		colHasDefault = make([]bool, len(colNames))
	}
	var rowMaps []map[string]schema.Assignment
	for rIdx, row := range ib.rows {
		aligned := len(row) == len(colNames)
		for i := 0; aligned && i < len(colNames); i++ {
			aligned = row[i].Column == colNames[i]
		}
		if aligned {
			for i, a := range row {
				colHasDefault[i] = colHasDefault[i] || a.Default
			}
			continue
		}
		if rowMaps == nil {
			rowMaps = make([]map[string]schema.Assignment, len(ib.rows))
		}
		byCol := make(map[string]schema.Assignment, len(row))
		for _, a := range row {
			byCol[a.Column] = a
		}
		rowMaps[rIdx] = byCol
		for i, nm := range colNames {
			a, ok := byCol[nm]
			colHasDefault[i] = colHasDefault[i] || !ok || a.Default
		}
	}

	b.WriteString(" (")
	for i, nm := range colNames {
		writeComma(&b, i)
		rc.WriteIdent(&b, nm)
	}
	b.WriteString(") VALUES ")
	rc.Params = make([]ast.BoundParam, 0, len(ib.rows)*len(colNames))
	for rIdx, row := range ib.rows {
		writeComma(&b, rIdx)
		b.WriteByte('(')
		for cIdx, nm := range colNames {
			writeComma(&b, cIdx)
			a, ok := schema.Assignment{}, true
			if rowMaps != nil && rowMaps[rIdx] != nil {
				a, ok = rowMaps[rIdx][nm]
			} else {
				a = row[cIdx]
			}
			switch {
			case !ok || a.Default:
				b.WriteString("DEFAULT")
			case a.Expr != nil:
				checkNoDDLOnly(rc, a.Expr)
				if colHasDefault[cIdx] {
					litRC := &ast.RenderContext{Dialect: ast.ParamInlineLiteral, UnqualifiedCols: true}
					a.Expr.Render(litRC, &b)
					rc.Fail(litRC.Err)
				} else {
					a.Expr.Render(rc, &b)
				}
			case colHasDefault[cIdx]:
				writeBareLiteral(rc, &b, a.Type, a.Value)
			default:
				rc.WriteParam(&b, a.Type, a.Value)
			}
		}
		b.WriteByte(')')
	}
	return buildPlan(rc, &b, target, CompiledPlan{UserSettings: slices.Clone(ib.settings)}, "")
}
