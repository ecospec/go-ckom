package ckom

import (
	"cmp"
	"fmt"

	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/ir"
	"github.com/ecospec/go-ckom/internal/irbridge"
)

// rootLowerer hands the internal form of this package's values to the
// packages layered on it. See internal/irbridge for why it is registered
// instead of exported.
type rootLowerer struct{}

func init() { irbridge.Root = rootLowerer{} }

func (rootLowerer) Expr(expr any) irbridge.Expr {
	e, _ := expr.(AnyExpr)
	d := dataOf(e)
	return irbridge.Expr{Node: d.node, Err: d.err, Omits: d.omits}
}

func (rootLowerer) Plan(query any) (*ir.SelectPlan, error) {
	q, _ := query.(AnyQuery)
	return planOf(q)
}

func (rootLowerer) Source(relation any) (ir.TableSource, error) {
	r, _ := relation.(Relation)
	return sourceOf(r)
}

func (rootLowerer) Engine(engine any) ir.EngineDef {
	e, _ := engine.(Engine)
	if isNil(e) {
		return ir.EngineDef{}
	}
	return e.irEngine()
}

func (rootLowerer) Column(column any) (ir.ColumnDef, error) {
	col, _ := column.(AnyColumn)
	if isNil(col) {
		return ir.ColumnDef{}, fmt.Errorf("missing column definition")
	}
	d := col.columnStateValue()
	return d.def, cmp.Or(d.err, d.keyErr, d.defaultExpr.err, d.codec.err, d.ttl.err)
}

func (rootLowerer) Type(dataType any) (chtype.TypeDesc, error) {
	t, _ := dataType.(AnyDataType)
	if isNil(t) {
		return chtype.TypeDesc{}, fmt.Errorf("missing data type")
	}
	return t.irType(), t.typeError()
}

func (rootLowerer) Settings(settings any) ([]ir.Setting, error) {
	s, _ := settings.([]Setting)
	return lowerSettings(s, nil)
}

func (rootLowerer) Constraint(constraint any) (ir.ConstraintDef, error) {
	c, _ := constraint.(Constraint)
	return lowerConstraint(c, nil)
}

func (rootLowerer) Value(typ chtype.TypeDesc, value any) any { return normalizeIRValue(typ, value) }

func (rootLowerer) Query(q ir.CompiledQuery) any { return wrapCompiledQuery(q) }
