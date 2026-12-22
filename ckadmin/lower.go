package ckadmin

import (
	"cmp"
	"reflect"

	ckom "github.com/ecospec/go-ckom"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/ir"
	"github.com/ecospec/go-ckom/internal/irbridge"
)

// This file is the only place that reaches the root package's internal
// state. Each function restores the root type that irbridge had to erase.

var ddlCompiler = ir.NewDDLCompiler(ir.CompilerConfig{})

// validationError matches the error the root package returns for a statement
// it rejects before sending.
func validationError(operation string, cause error) *ckom.Error {
	return &ckom.Error{
		Kind: ckom.ErrorKindClientValidation, ExecutionState: ckom.ExecutionStateNotSent,
		Message: cause.Error(), Operation: operation, Cause: cause,
	}
}

func createDDL(q ir.CompiledQuery, err error, operation string) (ckom.CompiledDDL, error) {
	if err != nil {
		return ckom.CompiledDDL{}, validationError(operation, err)
	}
	return ckom.CompiledDDL{Statement: q.Statement, TableName: q.Metadata.TableName}, nil
}

func wrapCompiledQuery(q ir.CompiledQuery) ckom.CompiledQuery {
	return irbridge.Root.Query(q).(ckom.CompiledQuery)
}

func irRef(t ckom.TableRef) ir.TableRef { return ir.TableRef{Database: t.Database, Name: t.Name} }

func ddlExpr(err error, expr ckom.AnyExpr) (ir.ExprNode, error) {
	d := irbridge.Root.Expr(expr)
	return d.Node, cmp.Or(err, d.Err)
}

func ddlExprs(exprs []ckom.AnyExpr) ([]ir.ExprNode, error) {
	out := make([]ir.ExprNode, len(exprs))
	var err error
	for i, e := range exprs {
		out[i], err = ddlExpr(err, e)
	}
	return out, err
}

func isOmitted(x ckom.AnyExpr) bool {
	_, ok := irbridge.Root.Expr(x).Node.(ir.OmittedSentinel)
	return ok
}

func omitsPredicate(x ckom.AnyExpr) bool { return irbridge.Root.Expr(x).Omits }

func planOf(q ckom.AnyQuery) (*ir.SelectPlan, error) { return irbridge.Root.Plan(q) }

func relationSource(r ckom.Relation) (ir.TableSource, error) { return irbridge.Root.Source(r) }

func irEngine(e ckom.Engine) ir.EngineDef { return irbridge.Root.Engine(e) }

func lowerColumnDef(col ckom.AnyColumn) (ir.ColumnDef, error) { return irbridge.Root.Column(col) }

func irType(t ckom.AnyDataType) (chtype.TypeDesc, error) { return irbridge.Root.Type(t) }

func lowerSettings(settings []ckom.Setting) ([]ir.Setting, error) {
	return irbridge.Root.Settings(settings)
}

func lowerConstraint(con ckom.Constraint) (ir.ConstraintDef, error) {
	return irbridge.Root.Constraint(con)
}

func normalizeIRValue(typ chtype.TypeDesc, value any) any { return irbridge.Root.Value(typ, value) }

// isNil also reports a nil pointer held in a non-nil interface.
func isNil(value any) bool {
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Pointer, reflect.Interface:
		return v.IsNil()
	}
	return false
}
