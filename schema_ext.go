package ckom

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/ir"
)

// CustomEngine identifies any ClickHouse table or database engine by name and arguments.
type CustomEngine struct {
	Name string
	Args []AnyExpr
}

func (CustomEngine) engine() {}

func (e CustomEngine) irEngine() ir.EngineDef {
	args, _ := ddlExprs(e.Args, nil)
	return ir.EngineDef{Kind: ir.EngineCustom, CustomName: e.Name, CustomArgs: args}
}

func NewCustomEngine(name string, args ...AnyExpr) CustomEngine {
	return CustomEngine{Name: name, Args: slices.Clone(args)}
}

// ConstraintKind selects CHECK or ASSUME table constraint semantics.
type ConstraintKind uint8

const (
	ConstraintCheck ConstraintKind = iota + 1
	ConstraintAssume
)

// Constraint describes a table CHECK or ASSUME constraint.
type Constraint struct {
	Name string
	Kind ConstraintKind
	Expr BoolExpr
}

func CheckConstraint(name string, expr BoolExpr) Constraint {
	return Constraint{Name: name, Kind: ConstraintCheck, Expr: expr}
}

func AssumeConstraint(name string, expr BoolExpr) Constraint {
	return Constraint{Name: name, Kind: ConstraintAssume, Expr: expr}
}

func lowerConstraint(con Constraint, refs *[]ir.ColumnRef) (ir.ConstraintDef, error) {
	n, err := ddlExpr(ValidateIdentifier(con.Name), con.Expr, refs)
	if con.Kind != ConstraintCheck && con.Kind != ConstraintAssume {
		err = cmp.Or(err, fmt.Errorf("invalid constraint kind for %q", con.Name))
	}
	return ir.ConstraintDef{Name: con.Name, Kind: ir.ConstraintKind(con.Kind), Expr: n}, err
}

func lowerConstraints(cons []Constraint, refs *[]ir.ColumnRef) ([]ir.ConstraintDef, error) {
	out := make([]ir.ConstraintDef, len(cons))
	var err error
	for i, con := range cons {
		var itemErr error
		out[i], itemErr = lowerConstraint(con, refs)
		err = cmp.Or(err, itemErr)
	}
	return out, err
}

// RefreshMode selects REFRESH EVERY or REFRESH AFTER on a refreshable materialized view.
type RefreshMode uint8

const (
	RefreshEvery RefreshMode = iota + 1
	RefreshAfter
)

// RefreshOptions configures REFRESH EVERY / REFRESH AFTER on a materialized view.
type RefreshOptions struct {
	Mode      RefreshMode
	Interval  cktype.Interval
	Offset    *cktype.Interval
	Randomize *cktype.Interval
	DependsOn []TableRef
	Settings  []Setting
	Append    bool
}

func RefreshEveryInterval(interval cktype.Interval) *RefreshOptions {
	return &RefreshOptions{Mode: RefreshEvery, Interval: interval}
}

func RefreshAfterInterval(interval cktype.Interval) *RefreshOptions {
	return &RefreshOptions{Mode: RefreshAfter, Interval: interval}
}

func lowerRefreshOptions(opts *RefreshOptions) (*ir.RefreshClause, error) {
	if opts == nil {
		return nil, nil
	}
	err := opts.Interval.Validate()
	if opts.Offset != nil {
		err = cmp.Or(err, opts.Offset.Validate())
	}
	if opts.Randomize != nil {
		err = cmp.Or(err, opts.Randomize.Validate())
	}
	deps := make([]ir.TableRef, len(opts.DependsOn))
	for i, dep := range opts.DependsOn {
		err = cmp.Or(err, dep.validate())
		deps[i] = dep.irRef()
	}
	settings, sErr := lowerSettings(opts.Settings, nil)
	err = cmp.Or(err, sErr)
	return &ir.RefreshClause{
		Mode:      ir.RefreshMode(opts.Mode),
		Interval:  opts.Interval,
		Offset:    opts.Offset,
		Randomize: opts.Randomize,
		DependsOn: deps,
		Settings:  settings,
		Append:    opts.Append,
	}, err
}
