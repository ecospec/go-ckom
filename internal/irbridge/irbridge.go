// Package irbridge gives packages layered on the root package the internal
// form of root package values.
//
// The root package keeps that form behind unexported methods and state.
// ckadmin builds internal/ir plans out of root values, so it needs the same
// access without the root package exporting it. The root package installs
// Root while it is initialized, which Go completes before it initializes any
// package that imports the root package.
//
// Parameters are typed any because this package cannot import the root
// package. Each method documents the root type it expects, and callers wrap
// the methods in typed functions.
package irbridge

import (
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/ir"
)

// Expr is the lowered form of a root expression.
type Expr struct {
	Node ir.ExprNode
	Err  error
	// Omits reports an omitted predicate, or an expression that lost one
	// while it was built.
	Omits bool
}

// Lowerer converts root package values to their internal form.
type Lowerer interface {
	// Expr takes an AnyExpr.
	Expr(expr any) Expr
	// Plan takes an AnyQuery.
	Plan(query any) (*ir.SelectPlan, error)
	// Source takes a Relation.
	Source(relation any) (ir.TableSource, error)
	// Engine takes an Engine.
	Engine(engine any) ir.EngineDef
	// Column takes an AnyColumn.
	Column(column any) (ir.ColumnDef, error)
	// Type takes an AnyDataType.
	Type(dataType any) (chtype.TypeDesc, error)
	// Settings takes a []Setting.
	Settings(settings any) ([]ir.Setting, error)
	// Constraint takes a Constraint.
	Constraint(constraint any) (ir.ConstraintDef, error)
	// Value converts a Go value to the form the compiler binds for typ.
	Value(typ chtype.TypeDesc, value any) any
	// Query returns a root CompiledQuery.
	Query(q ir.CompiledQuery) any
}

// Root is the root package's Lowerer.
var Root Lowerer
