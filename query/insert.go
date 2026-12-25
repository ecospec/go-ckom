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

type InsertBuilder[C schema.Cap] struct {
	info     *schema.TableInfo
	cols     []schema.InsertColumn
	rows     [][]schema.Assignment
	fromSel  AnyQuery
	settings []SettingKV
	err      error
}

func InsertInto[C schema.Cap](tbl schema.TableSource[C]) InsertBuilder[C] {
	if p, ok := tbl.(interface{ TableMetaPtr() *schema.TableInfo }); ok {
		if info := p.TableMetaPtr(); info != nil {
			return InsertBuilder[C]{info: info, err: info.Err}
		}
	}
	info := tbl.TableMetaInfo()
	return InsertBuilder[C]{info: &info, err: info.Err}
}
func (ib InsertBuilder[C]) Columns(cols ...schema.InsertColumn) InsertBuilder[C] {
	ib.cols = cols
	return ib
}

// Row appends one row of column assignments (e.g. col.Set(v) or col.SetDefault())
// to a parameterized INSERT INTO ... VALUES statement executable on any ckexec.Executor.
func (ib InsertBuilder[C]) Row(assigns ...schema.Assignment) InsertBuilder[C] {
	ib.rows = append(slices.Clip(ib.rows), assigns)
	return ib
}
func (ib InsertBuilder[C]) FromSelect(q AnyQuery) InsertBuilder[C] { ib.fromSel = q; return ib }
func (ib InsertBuilder[C]) Settings(kvs ...SettingKV) InsertBuilder[C] {
	ib.settings = appendSlice(ib.settings, kvs...)
	return ib
}
func (ib InsertBuilder[C]) validateCommon() error {
	if ib.err != nil {
		return ib.err
	}
	return ValidateSettings(ib.settings)
}
func (ib InsertBuilder[C]) writeTable(b *strings.Builder) error {
	if ib.info.Temporary {
		return sqllex.WriteQuotedBacktick(b, ib.info.Name)
	}
	return writeQualifiedBacktick(b, ib.info.Database, ib.info.Name)
}
func (ib InsertBuilder[C]) targetColSpecs() []InsertColSpec {
	if len(ib.cols) > 0 {
		out := make([]InsertColSpec, len(ib.cols))
		for i, c := range ib.cols {
			td := c.TypeDesc()
			out[i] = InsertColSpec{i, c.ColumnName(), td.Format(), td}
		}
		return out
	}
	var out []InsertColSpec
	for _, c := range ib.info.Columns {
		if c.Role == schema.RoleWritable {
			out = append(out, InsertColSpec{len(out), c.Name, c.Type.Format(), c.Type})
		}
	}
	return out
}

func validateWritable[T any](info *schema.TableInfo, items []T, nameOf func(T) string) error {
	for i, it := range items {
		nm := nameOf(it)
		for j := range i {
			if nameOf(items[j]) == nm {
				return fmt.Errorf("query.InsertInto: duplicate column %q", nm)
			}
		}
		idx := slices.IndexFunc(info.Columns, func(c schema.ColumnMeta) bool { return c.Name == nm })
		if idx < 0 {
			return fmt.Errorf("query.InsertInto: column %q not found on %q", nm, info.Name)
		}
		if r := info.Columns[idx].Role; r == schema.RoleMaterialized || r == schema.RoleAlias {
			return fmt.Errorf("query.InsertInto: computed column %q is read-only", nm)
		}
	}
	return nil
}

func (ib InsertBuilder[C]) BatchSpec() (InsertSpec, error) {
	if err := ib.validateCommon(); err != nil {
		return InsertSpec{}, err
	}
	colSpecs := ib.targetColSpecs()
	if len(colSpecs) == 0 {
		return InsertSpec{}, errors.New("query.InsertInto: no writable columns in BatchSpec")
	}
	if len(ib.cols) > 0 {
		if err := validateWritable(ib.info, colSpecs, func(c InsertColSpec) string { return c.Name }); err != nil {
			return InsertSpec{}, err
		}
	}
	caps := CapBatch
	rb := ast.AcquireRender(ast.ParamClickHouseNative, "")
	defer ast.ReleaseRender(rb)
	b := &rb.B
	b.WriteString("INSERT INTO ")
	if err := ib.writeTable(b); err != nil {
		return InsertSpec{}, err
	}
	b.WriteString(" (")
	for i, c := range colSpecs {
		caps |= capsFromTypeDesc(c.Type)
		writeComma(b, i)
		if err := sqllex.WriteQuotedBacktick(b, c.Name); err != nil {
			return InsertSpec{}, err
		}
	}
	b.WriteString(") FORMAT Native")
	return InsertSpec{ib.info.Database, ib.info.Name, b.String(), colSpecs, slices.Clone(ib.settings), caps}, nil
}

func (ib InsertBuilder[C]) ToSQL(opts ...CompileOption) (CompiledPlan, error) {
	return ib.compile(ResolveTarget(opts), nil)
}

func (ib InsertBuilder[C]) compile(target CompileTarget, extra []SettingKV) (CompiledPlan, error) {
	if err := ib.validateCommon(); err != nil {
		return CompiledPlan{}, err
	}
	if err := ValidateSettings(extra); err != nil {
		return CompiledPlan{}, err
	}
	rb := ast.AcquireRender(target.ParamDialect, target.ParamPrefix)
	defer ast.ReleaseRender(rb)
	rc, b := &rb.RC, &rb.B
	b.WriteString("INSERT INTO ")
	if err := ib.writeTable(b); err != nil {
		return CompiledPlan{}, err
	}
	if ib.fromSel != nil {
		plan, err := ib.renderFromSelect(rc, b, target, extra)
		if err != nil {
			return CompiledPlan{}, err
		}
		return plan.WithCompiler(target, ib.compile), nil
	}
	if len(ib.rows) == 0 {
		return CompiledPlan{}, errors.New("query.InsertInto: requires Row() or FromSelect()")
	}
	var nameBuf [16]string
	colNames := nameBuf[:0]
	if len(ib.cols) > 0 {
		for _, c := range ib.cols {
			colNames = append(colNames, c.ColumnName())
		}
	} else {
		for _, a := range ib.rows[0] {
			colNames = append(colNames, a.Column)
		}
	}
	if err := validateWritable(ib.info, colNames, func(s string) string { return s }); err != nil {
		return CompiledPlan{}, err
	}
	var (
		defBuf        [64]bool
		colHasDefault []bool
	)
	if len(colNames) <= len(defBuf) {
		colHasDefault = defBuf[:len(colNames)]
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
	userSettings := mergeSettingKVs(ib.settings, extra)
	b.WriteString(" (")
	for i, nm := range colNames {
		writeComma(b, i)
		rc.WriteIdent(b, nm)
	}
	b.WriteByte(')')
	AppendInlineSettings(b, target.SettingsMode, rc.ForcedSettings, userSettings)
	b.WriteString(" VALUES ")
	if want := len(ib.rows) * len(colNames); want > cap(rc.Params) {
		rc.Params = make([]ast.BoundParam, 0, want)
	}
	for rIdx, row := range ib.rows {
		writeComma(b, rIdx)
		b.WriteByte('(')
		for cIdx, nm := range colNames {
			writeComma(b, cIdx)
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
					litRC := ast.RenderContext{Dialect: ast.ParamInlineLiteral, UnqualifiedCols: true}
					a.Expr.Render(&litRC, b)
					rc.Fail(litRC.Err)
				} else {
					a.Expr.Render(rc, b)
				}
			case colHasDefault[cIdx]:
				rebound, err := chtype.RebindParameterType(a.Type, a.Value)
				if err == nil {
					if lit, lerr := chtype.FormatSQLLiteral(rebound, a.Value); lerr == nil {
						b.WriteString(lit)
						continue
					} else {
						err = lerr
					}
				}
				rc.Fail(err)
				b.WriteString("NULL")
			default:
				rc.WriteParam(b, a.Type, a.Value)
			}
		}
		b.WriteByte(')')
	}
	plan, err := finalizeRenderedPlan(rc, b, target, CompiledPlan{UserSettings: userSettings}, false, "")
	if err != nil {
		return CompiledPlan{}, err
	}
	return plan.WithCompiler(target, ib.compile), nil
}

func (ib InsertBuilder[C]) renderFromSelect(rc *ast.RenderContext, b *strings.Builder, target CompileTarget, extra []SettingKV) (CompiledPlan, error) {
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
			writeComma(b, i)
			rc.WriteIdent(b, c.ColumnName())
		}
		b.WriteByte(')')
	}
	if provider, ok := ib.fromSel.(interface{ selectItems() []expr.SelectItem }); ok {
		projs, dstCols := provider.selectItems(), ib.targetColSpecs()
		if len(projs) > 0 && len(projs) == len(dstCols) {
			for i, dst := range dstCols {
				if src := projs[i].TypeDesc(); (dst.Type.Kind() == chtype.AggregateFunction || src.Kind() == chtype.AggregateFunction) && !dst.Type.Equal(src) {
					return CompiledPlan{}, fmt.Errorf("query.InsertInto: column %q expects %s, SELECT projection %d produces %s (Code 43)", dst.Name, dst.Type.Format(), i, src.Format())
				}
			}
		}
	}
	var meta planMeta
	rc.Extra = &meta
	b.WriteByte(' ')
	ib.fromSel.RenderQuery(rc, b)
	if rc.Err != nil {
		return CompiledPlan{}, rc.Err
	}
	if err := meta.addSettings(ib.settings); err != nil {
		return CompiledPlan{}, err
	}
	if err := meta.addSettings(extra); err != nil {
		return CompiledPlan{}, err
	}
	return buildPlan(rc, b, target, CompiledPlan{UserSettings: meta.userSettings, RequiredCaps: meta.requiredCaps, ExternalTables: meta.externalTables}, "")
}
