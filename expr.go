package ckom

import (
	"cmp"
	"fmt"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/ir"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

// AnyExpr is the heterogeneous expression interface used by SQL builders.
type AnyExpr interface {
	irExpr() ir.ExprNode
	exprType() chtype.TypeDesc
	exprData() expressionData
}

// Expr produces a value of Go type T.
type Expr[T any] interface {
	AnyExpr
	valueType() T
}

type BoolExpr = Expr[bool]
type NullableExpr[T any] = Expr[cktype.Option[T]]

// WindowExpr can be used directly or with an OVER clause.
type WindowExpr[T any] interface {
	Expr[T]
	windowData() windowData
}

// Numeric is the set of Go types supported by typed numeric helpers.
type Numeric interface {
	// The interface term allows ~uint16 to overlap cktype.BFloat16.
	~int | ~int8 | ~int16 | ~int32 | ~int64 | ~uint | ~uint8 | interface{ ~uint16 } | ~uint32 | ~uint64 |
		~float32 | ~float64 | cktype.BFloat16 | cktype.Int128 | cktype.Int256 |
		cktype.UInt128 | cktype.UInt256 | cktype.Decimal
}

// Instant is the set of Go date and datetime representations.
type Instant interface {
	time.Time | cktype.DateTime64 | cktype.Date | cktype.Date32
}

type expressionData struct {
	node ir.ExprNode
	typ  chtype.TypeDesc
	err  error
	refs []ir.ColumnRef
	null bool

	// omits marks an omitted predicate and every expression built from one.
	// And and Or drop omitted operands from the tree, so the node alone cannot
	// tell a mutation that part of its WHERE is gone.
	omits bool
}

func (e expressionData) irExpr() ir.ExprNode       { return e.node }
func (e expressionData) exprType() chtype.TypeDesc { return e.typ }
func (e expressionData) exprData() expressionData  { return e }

type expression[T any] struct{ expressionData }

func (expression[T]) valueType() (v T) { return }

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

func dataOf(e AnyExpr) expressionData {
	if isNil(e) {
		return expressionData{err: fmt.Errorf("missing expression")}
	}
	d := e.exprData()
	if d.node == nil && d.err == nil {
		d.err = fmt.Errorf("missing expression")
	}
	return d
}

func node(e AnyExpr) ir.ExprNode {
	if isNil(e) {
		return nil
	}
	return e.irExpr()
}

func nodes[E AnyExpr](exprs []E) []ir.ExprNode {
	out := make([]ir.ExprNode, len(exprs))
	for i, e := range exprs {
		out[i] = node(e)
	}
	return out
}

func concatRefs(a, b []ir.ColumnRef) []ir.ColumnRef {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 || len(b) == 1 && slices.Contains(a, b[0]) {
		return a
	}
	return slices.Concat(a, b)
}

type refList struct {
	values []ir.ColumnRef
	owned  bool
}

func (r *refList) add(refs []ir.ColumnRef) {
	switch {
	case len(refs) == 0:
	case r.owned:
		r.values = append(r.values, refs...)
	case len(r.values) == 0:
		r.values = refs
	default:
		r.values, r.owned = slices.Concat(r.values, refs), true
	}
}

func makeExpr[T any](n ir.ExprNode, typ TypeInfo, children ...AnyExpr) expression[T] {
	d := expressionData{node: n, typ: typ.desc}
	var refs refList
	for _, child := range children {
		c := dataOf(child)
		d.err = cmp.Or(d.err, c.err)
		d.omits = d.omits || c.omits
		refs.add(c.refs)
	}
	d.refs = refs.values
	return expression[T]{d}
}

func invalidExpr[T any](err error) expression[T] {
	return expression[T]{expressionData{err: err}}
}

// ExprTypeInfo returns the declared or inferred SQL result type when available.
func ExprTypeInfo(e AnyExpr) (TypeInfo, bool) {
	if isNil(e) {
		return TypeInfo{}, false
	}
	d := dataOf(e)
	info := TypeInfo{d.typ}
	return info, d.err == nil && info.Valid()
}

// WithExprType attaches result metadata without changing the SQL expression.
func WithExprType[T any](e Expr[T], typ TypeInfo) Expr[T] {
	d := dataOf(e)
	d.typ = typ.desc
	return expression[T]{d}
}

// WithWindowType attaches result metadata while retaining window capability.
func WithWindowType[T any](w WindowExpr[T], typ TypeInfo) WindowExpr[T] {
	if isNil(w) {
		return windowExpr[T]{expression: invalidExpr[T](fmt.Errorf("missing window expression"))}
	}
	d := w.windowData()
	e := dataOf(w)
	e.typ = typ.desc
	return windowExpr[T]{expression[T]{e}, d}
}

// FuncExpr builds a function call with an unspecified result descriptor.
func FuncExpr[T any](name string, args ...AnyExpr) Expr[T] {
	return TypedFuncExpr[T](name, TypeInfo{}, args...)
}

// TypedFuncExpr builds a function call with explicit result metadata.
func TypedFuncExpr[T any](name string, typ TypeInfo, args ...AnyExpr) Expr[T] {
	return makeExpr[T](ir.FuncCall{Name: name, Args: nodes(args)}, typ, args...)
}

// DistinctFuncExpr builds a function call whose argument list starts with DISTINCT.
func DistinctFuncExpr[T any](name string, args ...AnyExpr) Expr[T] {
	return makeExpr[T](ir.FuncCall{Name: name, Args: nodes(args), Distinct: true}, TypeInfo{}, args...)
}

// ParametricFuncExpr builds a call with ClickHouse's separate parameter list.
func ParametricFuncExpr[T any](name string, params []AnyExpr, args ...AnyExpr) Expr[T] {
	children := append(slices.Clone(params), args...)
	return makeExpr[T](ir.ParametricFuncCall{Name: name, Params: nodes(params), Args: nodes(args)}, TypeInfo{}, children...)
}

type windowData struct {
	call  ir.ExprNode
	casts []chtype.TypeDesc
}

type windowExpr[T any] struct {
	expression[T]
	window windowData
}

func (w windowExpr[T]) windowData() windowData { return w.window }

func asWindow[T any](e Expr[T]) WindowExpr[T] {
	d := dataOf(e)
	return windowExpr[T]{expression[T]{d}, windowData{call: d.node}}
}

// FuncWindowExpr builds a window-capable function call.
func FuncWindowExpr[T any](name string, args ...AnyExpr) WindowExpr[T] {
	d := makeExpr[T](ir.FuncCall{Name: name, Args: nodes(args)}, TypeInfo{}, args...)
	return windowExpr[T]{d, windowData{call: d.node}}
}

// DistinctWindowExpr builds a window-capable DISTINCT call.
func DistinctWindowExpr[T any](name string, args ...AnyExpr) WindowExpr[T] {
	return asWindow(DistinctFuncExpr[T](name, args...))
}

// ParametricWindowExpr builds a window-capable call with a separate parameter list.
func ParametricWindowExpr[T any](name string, params []AnyExpr, args ...AnyExpr) WindowExpr[T] {
	return asWindow(ParametricFuncExpr[T](name, params, args...))
}

// CastWindow casts the result of a window-capable call. WindowOver places OVER
// on the call, inside the cast.
func CastWindow[T any](w WindowExpr[T], target TypeInfo) WindowExpr[T] {
	if isNil(w) {
		return windowExpr[T]{expression: invalidExpr[T](fmt.Errorf("missing window expression"))}
	}
	d := w.windowData()
	d.casts = append(slices.Clone(d.casts), target.desc)
	e := dataOf(w)
	e.node, e.typ = ir.Cast{Expr: e.node, TargetType: target.desc}, target.desc
	return windowExpr[T]{expression[T]{e}, d}
}

// Order describes an ORDER BY item.
type Order struct {
	node ir.OrderExpr
	expr AnyExpr
	fill []AnyExpr
	err  error
}

// FillOption configures WITH FILL on an ORDER BY item.
type FillOption func(*Order)

func FillFrom(expr AnyExpr) FillOption {
	return func(o *Order) { o.setFill(&o.node.WithFill.From, expr) }
}
func FillTo(expr AnyExpr) FillOption {
	return func(o *Order) { o.setFill(&o.node.WithFill.To, expr) }
}
func FillStep(expr AnyExpr) FillOption {
	return func(o *Order) { o.setFill(&o.node.WithFill.Step, expr) }
}
func FillStaleness(expr AnyExpr) FillOption {
	return func(o *Order) { o.setFill(&o.node.WithFill.Staleness, expr) }
}

func (o *Order) setFill(dst *ir.ExprNode, expr AnyExpr) {
	d := dataOf(expr)
	o.err = cmp.Or(o.err, d.err)
	*dst = d.node
	o.fill = append(o.fill, expr)
}

func Asc(expr AnyExpr) Order {
	return Order{node: ir.OrderExpr{Expr: node(expr), Direction: ir.OrderAsc}, expr: expr}
}
func Desc(expr AnyExpr) Order {
	return Order{node: ir.OrderExpr{Expr: node(expr), Direction: ir.OrderDesc}, expr: expr}
}
func AscNullsFirst(expr AnyExpr) Order  { return Asc(expr).NullsFirst() }
func AscNullsLast(expr AnyExpr) Order   { return Asc(expr).NullsLast() }
func DescNullsFirst(expr AnyExpr) Order { return Desc(expr).NullsFirst() }
func DescNullsLast(expr AnyExpr) Order  { return Desc(expr).NullsLast() }

func (o Order) NullsFirst() Order { o.node.Nulls = ir.OrderNullsFirst; return o }
func (o Order) NullsLast() Order  { o.node.Nulls = ir.OrderNullsLast; return o }
func (o Order) Collate(locale string) Order {
	if !sqllex.ValidPlainText(locale) {
		o.err = cmp.Or(o.err, fmt.Errorf("invalid COLLATE locale"))
	}
	o.node.Collate = locale
	return o
}
func (o Order) WithFill(opts ...FillOption) Order {
	var clause ir.WithFillClause
	if o.node.WithFill != nil {
		clause = *o.node.WithFill
	}
	o.node.WithFill = &clause
	o.fill = slices.Clone(o.fill)
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return o
}

// WindowSpec describes partitioning, ordering and the optional frame for OVER.
type WindowSpec struct {
	WindowName  string
	PartitionBy []AnyExpr
	OrderBy     []Order
	Frame       *WindowFrame
}

type WindowFrameMode uint8

const (
	WindowRows WindowFrameMode = iota + 1
	WindowRange
	WindowGroups
)

type WindowFrame struct {
	Mode  WindowFrameMode
	Start WindowBound
	End   *WindowBound
}
type WindowBoundKind uint8

const (
	WindowUnboundedPreceding WindowBoundKind = iota + 1
	WindowPreceding
	WindowCurrentRow
	WindowFollowing
	WindowUnboundedFollowing
)

type WindowBound struct {
	Kind   WindowBoundKind
	Offset uint64
}

func UnboundedPreceding() WindowBound { return WindowBound{Kind: WindowUnboundedPreceding} }
func Preceding(n uint64) WindowBound  { return WindowBound{Kind: WindowPreceding, Offset: n} }
func CurrentRow() WindowBound         { return WindowBound{Kind: WindowCurrentRow} }
func Following(n uint64) WindowBound  { return WindowBound{Kind: WindowFollowing, Offset: n} }
func UnboundedFollowing() WindowBound { return WindowBound{Kind: WindowUnboundedFollowing} }

func Rows(start WindowBound) *WindowFrame   { return &WindowFrame{Mode: WindowRows, Start: start} }
func Range(start WindowBound) *WindowFrame  { return &WindowFrame{Mode: WindowRange, Start: start} }
func Groups(start WindowBound) *WindowFrame { return &WindowFrame{Mode: WindowGroups, Start: start} }
func RowsBetween(start, end WindowBound) *WindowFrame {
	return &WindowFrame{Mode: WindowRows, Start: start, End: new(end)}
}
func RangeBetween(start, end WindowBound) *WindowFrame {
	return &WindowFrame{Mode: WindowRange, Start: start, End: new(end)}
}
func GroupsBetween(start, end WindowBound) *WindowFrame {
	return &WindowFrame{Mode: WindowGroups, Start: start, End: new(end)}
}

func (b WindowBound) irBound() ir.WindowBound {
	return ir.WindowBound{Kind: ir.WindowBoundKind(b.Kind), Offset: b.Offset}
}

func wrapWindowCasts(call ir.ExprNode, casts []chtype.TypeDesc) ir.ExprNode {
	n := call
	for _, target := range casts {
		n = ir.Cast{Expr: n, TargetType: target}
	}
	return n
}

func lowerWindowSpec(spec WindowSpec) (ir.WindowSpec, []AnyExpr, error) {
	var err error
	if spec.WindowName != "" {
		err = ValidateIdentifier(spec.WindowName)
	}
	lowered := ir.WindowSpec{WindowName: spec.WindowName, PartitionBy: nodes(spec.PartitionBy)}
	children := slices.Clone(spec.PartitionBy)
	for _, order := range spec.OrderBy {
		lowered.OrderBy = append(lowered.OrderBy, order.node)
		children = append(children, order.expr)
		children = append(children, order.fill...)
		err = cmp.Or(err, order.err)
	}
	if f := spec.Frame; f != nil {
		lowered.Frame = &ir.WindowFrame{Mode: ir.WindowFrameMode(f.Mode), Start: f.Start.irBound()}
		if f.End != nil {
			lowered.Frame.End = new(f.End.irBound())
		}
	}
	return lowered, children, err
}

// WindowOver attaches an OVER clause to a window-capable function.
func WindowOver[T any](w WindowExpr[T], spec WindowSpec) Expr[T] {
	if isNil(w) {
		return invalidExpr[T](fmt.Errorf("missing window expression"))
	}
	lowered, specChildren, err := lowerWindowSpec(spec)
	children := append([]AnyExpr{w}, specChildren...)
	d := w.windowData()
	n := wrapWindowCasts(ir.WindowCall{Call: d.call, Spec: lowered}, d.casts)
	out := makeExpr[T](n, TypeInfo{w.exprType()}, children...)
	out.err = cmp.Or(out.err, err)
	return out
}

// Fragment is a composable SQL expression with structured interpolations.
type Fragment struct {
	expressionData
	parts []ir.FragmentPart
}

func fragment(parts []ir.FragmentPart, d expressionData) Fragment {
	d.node = ir.RawFragment{Parts: parts}
	return Fragment{d, parts}
}

// RawFragment embeds trusted SQL text. Interpolate external values using
// ParamFragment and external names using IdentifierFragment.
func RawFragment(sql string) Fragment {
	return fragment([]ir.FragmentPart{ir.RawText(sql)}, expressionData{})
}

// ExprFragment interpolates a structured expression.
func ExprFragment(e AnyExpr) Fragment {
	d := dataOf(e)
	return Fragment{d, []ir.FragmentPart{ir.RawExpr(d.node)}}
}

// IdentifierFragment validates and quotes one identifier segment.
func IdentifierFragment(name string) Fragment { return QualifiedIdentifierFragment(name) }

// QualifiedIdentifierFragment validates and quotes each segment independently.
func QualifiedIdentifierFragment(parts ...string) Fragment {
	_, err := sqllex.QuoteQualified(parts...)
	return fragment([]ir.FragmentPart{ir.RawIdent(parts...)}, expressionData{err: err})
}

// ParamFragment binds a value using its inferred SQL type.
func ParamFragment(value any) Fragment { return ExprFragment(ParamAny(value)) }

// TypedParamFragment binds a value using the supplied SQL type.
func TypedParamFragment[T any](typ DataType[T], value T) Fragment {
	return ExprFragment(Param(typ, value))
}

// SubqueryFragment embeds a parenthesized SELECT plan.
func SubqueryFragment(q AnyQuery) Fragment {
	plan, err := planOf(q)
	return fragment([]ir.FragmentPart{ir.RawSubquery(plan)}, expressionData{err: err})
}

// JoinFragments joins SQL fragments using a separator made of whitespace,
// commas and parentheses. Use RawFragment for additional trusted SQL tokens.
func JoinFragments(sep string, fragments ...Fragment) Fragment {
	d := expressionData{}
	if sep != "" {
		d.err = sqllex.ValidateJoinSeparator(sep)
	}
	var parts []ir.FragmentPart
	for i, f := range fragments {
		if i > 0 && sep != "" {
			parts = append(parts, ir.RawText(sep))
		}
		parts = append(parts, f.parts...)
		child := dataOf(f)
		d.err = cmp.Or(d.err, child.err)
		d.omits = d.omits || child.omits
		d.refs = append(d.refs, child.refs...)
	}
	return fragment(parts, d)
}

// RawExpr gives a fragment a Go result type and optional SQL result type.
func RawExpr[T any](frag Fragment, typ ...DataType[T]) Expr[T] {
	d := dataOf(frag)
	t, err := optionalType(typ)
	if len(typ) != 0 {
		d.typ = t.desc
	}
	d.err = cmp.Or(d.err, err)
	return expression[T]{d}
}

// RawExprWithTypeInfo gives a fragment explicitly parsed result metadata.
func RawExprWithTypeInfo[T any](frag Fragment, typ TypeInfo) Expr[T] {
	return WithExprType(RawExpr[T](frag), typ)
}

func optionalType[T any](types []DataType[T]) (TypeInfo, error) {
	switch len(types) {
	case 0:
		return TypeInfo{}, nil
	case 1:
		return types[0].TypeInfo(), types[0].typeError()
	default:
		return TypeInfo{}, fmt.Errorf("expected at most one type")
	}
}

func pathExpr[T any](col AnyExpr, path string, mode ir.JSONPathMode, types []DataType[T]) Expr[T] {
	typ, err := optionalType(types)
	if len(types) == 0 {
		colType, _ := ExprTypeInfo(col)
		for _, hint := range colType.UnwrapValue().desc.JSONHints() {
			if hint.Path == path {
				typ = TypeInfo{hint.Type}
				break
			}
		}
	}
	e := makeExpr[T](ir.JSONPath{Column: node(col), Path: path, Mode: mode}, typ, col)
	e.err = cmp.Or(e.err, err)
	return e
}

// JSONPathExpr selects a native JSON path.
func JSONPathExpr[T any](col AnyExpr, path string, typ ...DataType[T]) Expr[T] {
	return pathExpr(col, path, ir.JSONPathPlain, typ)
}

// JSONMergedExpr selects the merged native JSON path.
func JSONMergedExpr[T any](col AnyExpr, path string, typ ...DataType[T]) Expr[T] {
	return pathExpr(col, path, ir.JSONPathMerged, typ)
}

// JSONArrayExpr selects a native JSON path with array traversal.
func JSONArrayExpr[T any](col AnyExpr, path string, elemTyp ...DataType[T]) Expr[[]T] {
	if len(elemTyp) == 1 {
		return pathExpr(col, path, ir.JSONPathArray, []DataType[[]T]{Array(elemTyp[0])})
	}
	if len(elemTyp) > 1 {
		return invalidExpr[[]T](fmt.Errorf("expected at most one array element type"))
	}
	return makeExpr[[]T](ir.JSONPath{Column: node(col), Path: path, Mode: ir.JSONPathArray}, TypeInfo{}, col)
}

// JSONHintCastExpr casts a native JSON path to its expected result type.
func JSONHintCastExpr[T any](col AnyExpr, path string, target DataType[T]) Expr[T] {
	return jsonCast(col, path, target, false)
}

// JSONDynamicCastExpr selects a native JSON path as a Dynamic subtype.
func JSONDynamicCastExpr[T any](col AnyExpr, path string, target DataType[T]) Expr[T] {
	return jsonCast(col, path, target, true)
}

func jsonCast[T any](col AnyExpr, path string, target DataType[T], dynamic bool) Expr[T] {
	hint := ir.JSONHintCast{Column: node(col), Path: path, TargetType: target.desc}
	var n ir.ExprNode = hint
	if dynamic {
		n = ir.JSONDynamicCast(hint)
	}
	e := makeExpr[T](n, target.TypeInfo(), col)
	e.err = cmp.Or(e.err, target.typeError())
	return e
}

// JSONSubobjectExpr selects a native JSON subobject.
func JSONSubobjectExpr(col AnyExpr, path string) Expr[cktype.JSONDoc] {
	return makeExpr[cktype.JSONDoc](ir.JSONSubobject{Column: node(col), Path: path}, JSON().TypeInfo(), col)
}

// Cast emits a ClickHouse CAST using the target type.
func Cast[T any](expr AnyExpr, target DataType[T]) Expr[T] {
	e := dataOf(CastToTypeInfo[T](expr, target.TypeInfo()))
	e.err = cmp.Or(target.typeError(), e.err)
	return expression[T]{e}
}

// CastToTypeInfo emits a CAST using parsed type metadata.
func CastToTypeInfo[T any](expr AnyExpr, target TypeInfo) Expr[T] {
	e := makeExpr[T](ir.Cast{Expr: node(expr), TargetType: target.desc}, target, expr)
	e.null = dataOf(expr).null
	return e
}

// As assigns a projection alias while preserving the Go result type.
func As[T any](expr Expr[T], alias string) Expr[T] {
	return expression[T]{aliasData(expr, alias)}
}

// AsAny assigns a projection alias to a heterogeneous expression.
func AsAny(expr AnyExpr, alias string) AnyExpr { return aliasData(expr, alias) }

func aliasData(expr AnyExpr, alias string) expressionData {
	d := dataOf(expr)
	d.err = cmp.Or(d.err, ValidateIdentifier(alias))
	d.node = ir.Alias{Expr: d.node, Alias: alias}
	return d
}

func Param[T any](typ DataType[T], value T) Expr[T] {
	e := valueExpr[T](typ.TypeInfo(), value, false)
	e.err = cmp.Or(typ.typeError(), e.err)
	return e
}
func ParamAny(value any) AnyExpr { return valueExpr[any](TypeInfo{}, value, false) }
func Literal[T any](typ DataType[T], value T) Expr[T] {
	e := valueExpr[T](typ.TypeInfo(), value, true)
	e.err = cmp.Or(typ.typeError(), e.err)
	return e
}
func LiteralAny(value any) AnyExpr { return valueExpr[any](TypeInfo{}, value, true) }

func NullLiteral[T any]() NullableExpr[T] {
	return expression[cktype.Option[T]]{expressionData{node: ir.Literal{IsNull: true}, typ: chtype.MustParse("Nullable(Nothing)"), null: true}}
}

func valueExpr[T any](typ TypeInfo, value any, literal bool) expression[T] {
	d := expressionData{typ: typ.desc, null: isNullValue(value)}
	value = normalizeIRValue(typ.desc, value)
	if !typ.Valid() {
		d.typ, d.err = ir.InferType(value)
	} else if unit, ok := chtype.UnwrapValueType(typ.desc).Kind().IntervalUnit(); ok {
		if iv, ok := value.(cktype.Interval); ok && iv.Unit() != unit {
			d.err = fmt.Errorf("interval %s requires unit %s, got %s", typ, unit, iv.Unit())
		}
	}
	if literal {
		d.node = ir.Literal{Type: d.typ, Value: value}
	} else {
		d.node = ir.Param{Type: d.typ, Value: value}
	}
	return expression[T]{d}
}

func isNullValue(value any) bool {
	for range chtype.MaxNestingDepth + 1 {
		if isNil(value) {
			return true
		}
		v := reflect.ValueOf(value)
		if v.Kind() == reflect.Pointer {
			value = v.Elem().Interface()
			continue
		}
		if isOption(v) {
			if value.(interface{ State() cktype.OptionState }).State() != cktype.Present {
				return true
			}
			value = v.MethodByName("Get").Call(nil)[0].Interface()
			continue
		}
		return false
	}
	return false
}

func isOption(v reflect.Value) bool {
	t := v.Type()
	return t.PkgPath() == reflect.TypeFor[cktype.Option[any]]().PkgPath() && strings.HasPrefix(t.Name(), "Option[")
}

// normalizeIRValue lowers positional tuples, including tuples inside containers.
// It also snapshots mutable container values at the boundary of an expression.
func normalizeIRValue(typ chtype.TypeDesc, value any) any {
	return normalizeValue(chtype.UnwrapValueType(typ), value, chtype.MaxNestingDepth)
}

func normalizeValue(typ chtype.TypeDesc, value any, depth int) any {
	if depth == 0 || isNil(value) {
		return value
	}
	if integer, ok := value.(big.Int); ok {
		return *new(big.Int).Set(&integer)
	}
	if tuple, ok := value.(interface{ tupleElements() []any }); ok {
		value = tuple.tupleElements()
	}
	v := reflect.ValueOf(value)
	if v.Kind() == reflect.Pointer {
		return normalizeValue(typ, v.Elem().Interface(), depth-1)
	}
	if isOption(v) {
		if value.(interface{ State() cktype.OptionState }).State() == cktype.Present {
			item := v.MethodByName("Get").Call(nil)[0].Interface()
			if !isNil(item) {
				return normalizeValue(typ, item, depth-1)
			}
		}
		return value
	}
	switch v.Kind() {
	case reflect.Slice:
		if bytes, ok := value.([]byte); ok {
			return slices.Clone(bytes)
		}
		if typ.Kind() == chtype.QBit {
			out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
			reflect.Copy(out, v)
			return out.Interface()
		}
	case reflect.Map:
		if typ.Kind() != chtype.Map && typ.Kind() != chtype.Invalid {
			return value
		}
		out := reflect.MakeMapWithSize(reflect.MapOf(v.Type().Key(), reflect.TypeFor[any]()), v.Len())
		for k, item := range v.Seq2() {
			val := normalizeValue(chtype.UnwrapValueType(typ.Value()), item.Interface(), depth-1)
			out.SetMapIndex(k, reflect.ValueOf(&val).Elem())
		}
		return out.Interface()
	}
	if typ.Kind() == chtype.Map && (v.Kind() == reflect.Slice || v.Kind() == reflect.Array) && v.Type().Elem().Kind() == reflect.Struct {
		key, hasKey := v.Type().Elem().FieldByName("Key")
		item, hasValue := v.Type().Elem().FieldByName("Value")
		if hasKey && hasValue && key.IsExported() && item.IsExported() && len(key.Index) == 1 && len(item.Index) == 1 {
			entries := make([]cktype.MapEntry[any, any], v.Len())
			for i := range entries {
				entry := v.Index(i)
				entries[i] = cktype.MapEntry[any, any]{
					Key:   normalizeValue(chtype.UnwrapValueType(typ.Key()), entry.Field(key.Index[0]).Interface(), depth-1),
					Value: normalizeValue(chtype.UnwrapValueType(typ.Value()), entry.Field(item.Index[0]).Interface(), depth-1),
				}
			}
			return entries
		}
	}
	if typ.Kind() == chtype.Array || typ.Kind() == chtype.Tuple || typ.Kind() == chtype.Invalid && v.Kind() == reflect.Slice {
		if v.Kind() != reflect.Array && v.Kind() != reflect.Slice {
			return value
		}
		fields, elem := typ.TupleFields(), typ.Elem()
		out := make([]any, v.Len())
		for i := range out {
			if i < len(fields) {
				elem = fields[i].Type
			}
			out[i] = normalizeValue(chtype.UnwrapValueType(elem), v.Index(i).Interface(), depth-1)
		}
		return out
	}
	return value
}

func UnaryExpr[T any](op string, expr AnyExpr) Expr[T] {
	return makeExpr[T](ir.Unary{Op: ir.UnaryOp(op), Expr: node(expr)}, TypeInfo{dataOf(expr).typ}, expr)
}
func BinaryExpr[T any](op string, left, right AnyExpr) Expr[T] {
	return makeExpr[T](ir.Binary{Op: ir.BinaryOp(op), Left: node(left), Right: node(right)}, TypeInfo{}, left, right)
}
func SubqueryExpr[T any](q AnyQuery, typ ...TypeInfo) Expr[T] {
	if len(typ) > 1 {
		return invalidExpr[T](fmt.Errorf("expected at most one subquery result type"))
	}
	plan, err := planOf(q)
	t := TypeInfo{}
	if len(typ) == 1 {
		t = typ[0]
	} else if plan != nil && len(plan.Projections) == 1 {
		t = TypeInfo{plan.Projections[0].Type}
	}
	return expression[T]{expressionData{node: ir.SubqueryExpr{Query: plan}, typ: t.desc, err: err}}
}
func TupleExpr[T any](typ TypeInfo, elems ...AnyExpr) Expr[T] {
	return makeExpr[T](ir.TupleExpr{Elements: nodes(elems)}, typ, elems...)
}

func compare(op ir.BinaryOp, left, right AnyExpr) BoolExpr {
	return compareData(op, dataOf(left), dataOf(right))
}

func isNullSafeComparison(op ir.BinaryOp) bool {
	return op == ir.BinaryNullSafeEq || op == ir.BinaryIsDistinctFrom || op == ir.BinaryIsNotDistinctFrom
}

func compareData(op ir.BinaryOp, left, right expressionData) BoolExpr {
	d := expressionData{
		node: ir.Binary{Op: op, Left: left.node, Right: right.node},
		typ:  Bool().desc, err: cmp.Or(left.err, right.err), refs: concatRefs(left.refs, right.refs),
		omits: left.omits || right.omits,
	}
	if !isNullSafeComparison(op) && (left.null || right.null) {
		d.err = cmp.Or(d.err, fmt.Errorf("comparison with NULL requires IsNull, IsNotNull, or NullSafeEq"))
	}
	return expression[bool]{d}
}

func compareValue[T any](op ir.BinaryOp, left Expr[T], right T) BoolExpr {
	d := dataOf(left)
	if isNullSafeComparison(op) && isNullValue(right) {
		if isUnsetOption(right) {
			return invalidExpr[bool](fmt.Errorf("comparison requires a value or explicit NULL"))
		}
		return compareData(op, d, dataOf(NullLiteral[T]()))
	}
	typ := TypeInfo{d.typ}.UnwrapStorage()
	return compareData(op, d, valueExpr[T](typ, right, false).expressionData)
}
func isUnsetOption(v any) bool {
	return !isNil(v) && isOption(reflect.ValueOf(v)) && v.(interface{ State() cktype.OptionState }).State() == cktype.Unset
}
func NullSafeEq[T any](left Expr[T], right T) BoolExpr {
	return compareValue(ir.BinaryNullSafeEq, left, right)
}
func NullSafeEqExpr[T any](left, right Expr[T]) BoolExpr {
	return compare(ir.BinaryNullSafeEq, left, right)
}

func Between[T any](x Expr[T], low, high T) BoolExpr {
	t := TypeInfo{dataOf(x).typ}.UnwrapStorage()
	return BetweenExpr(x, valueExpr[T](t, low, false), valueExpr[T](t, high, false))
}
func BetweenExpr[T any](x, low, high Expr[T]) BoolExpr {
	e := makeExpr[bool](ir.Between{Expr: node(x), Low: node(low), High: node(high)}, Bool().TypeInfo(), x, low, high)
	if dataOf(low).null || dataOf(high).null {
		e.err = cmp.Or(e.err, fmt.Errorf("BETWEEN requires non-NULL bounds"))
	}
	return e
}

func In[T any](x Expr[T], values []T) BoolExpr    { return inValues(x, values, false) }
func NotIn[T any](x Expr[T], values []T) BoolExpr { return inValues(x, values, true) }
func InOpt[T any](x Expr[T], values []T) BoolExpr {
	if len(values) == 0 {
		return omitted()
	}
	return In(x, values)
}
func NotInOpt[T any](x Expr[T], values []T) BoolExpr {
	if len(values) == 0 {
		return omitted()
	}
	return NotIn(x, values)
}
func inValues[T any](x Expr[T], values []T, negated bool) BoolExpr {
	elem := dataOf(x).typ
	items := make([]any, len(values))
	for i, value := range values {
		items[i] = normalizeIRValue(elem, value)
	}
	return inList(x, ir.InValues{Left: node(x), ElemType: elem, Values: items}, negated, nil)
}

func InExprs[T any](x Expr[T], values ...Expr[T]) BoolExpr    { return inExprs(x, values, false) }
func NotInExprs[T any](x Expr[T], values ...Expr[T]) BoolExpr { return inExprs(x, values, true) }
func inExprs[T any](x Expr[T], values []Expr[T], negated bool) BoolExpr {
	children := make([]AnyExpr, len(values))
	for i, v := range values {
		children[i] = v
	}
	return inList(x, ir.InValues{Left: node(x), Exprs: nodes(values)}, negated, children)
}
func inList(x AnyExpr, list ir.InValues, negated bool, children []AnyExpr) BoolExpr {
	var n ir.ExprNode = list
	if negated {
		n = ir.NotInValues(list)
	}
	return makeExpr[bool](n, Bool().TypeInfo(), append([]AnyExpr{x}, children...)...)
}

func InSubquery[T any](x Expr[T], q AnyQuery) BoolExpr    { return inSubquery(x, q, false) }
func NotInSubquery[T any](x Expr[T], q AnyQuery) BoolExpr { return inSubquery(x, q, true) }
func inSubquery(x AnyExpr, q AnyQuery, negated bool) BoolExpr {
	p, err := planOf(q)
	list := ir.InSubquery{Left: node(x), Query: p}
	var n ir.ExprNode = list
	if negated {
		n = ir.NotInSubquery(list)
	}
	e := makeExpr[bool](n, Bool().TypeInfo(), x)
	e.err = cmp.Or(e.err, err)
	if p != nil {
		if columns := planProjections(p); len(columns) > 1 {
			e.err = cmp.Or(e.err, fmt.Errorf("IN subquery requires exactly one projection"))
		}
	}
	return e
}
func Exists(q AnyQuery) BoolExpr    { return exists(q, false) }
func NotExists(q AnyQuery) BoolExpr { return exists(q, true) }
func exists(q AnyQuery, negated bool) BoolExpr {
	p, err := planOf(q)
	var n ir.ExprNode = ir.Exists{Query: p}
	if negated {
		n = ir.NotExists{Query: p}
	}
	return expression[bool]{expressionData{node: n, typ: Bool().desc, err: err}}
}

func IsNull(x AnyExpr) BoolExpr {
	return makeExpr[bool](ir.IsNull{Expr: node(x)}, Bool().TypeInfo(), x)
}
func IsNotNull(x AnyExpr) BoolExpr {
	return makeExpr[bool](ir.IsNotNull{Expr: node(x)}, Bool().TypeInfo(), x)
}
func omitted() BoolExpr {
	e := makeExpr[bool](ir.OmittedSentinel{}, Bool().TypeInfo())
	e.omits = true
	return e
}
func isOmitted(x AnyExpr) bool { _, ok := node(x).(ir.OmittedSentinel); return ok }

// omitsPredicate reports whether x is an omitted predicate or lost one while
// it was built. A SELECT may skip optional filters. A statement that changes
// or stops something must not, because a skipped filter widens what it hits.
func omitsPredicate(x AnyExpr) bool { return dataOf(x).omits }

func And(predicates ...BoolExpr) BoolExpr { return booleanGroup(predicates, false) }
func Or(predicates ...BoolExpr) BoolExpr  { return booleanGroup(predicates, true) }
func booleanGroup(predicates []BoolExpr, or bool) BoolExpr {
	active := make([]AnyExpr, 0, len(predicates))
	for _, p := range predicates {
		if !isOmitted(p) {
			active = append(active, p)
		}
	}
	if len(active) == 0 {
		return omitted()
	}
	var n ir.ExprNode = ir.And{Exprs: nodes(active)}
	if or {
		n = ir.Or{Exprs: nodes(active)}
	}
	e := makeExpr[bool](n, Bool().TypeInfo(), active...)
	e.omits = e.omits || len(active) != len(predicates)
	return e
}
func Not(p BoolExpr) BoolExpr {
	if isOmitted(p) {
		return omitted()
	}
	return makeExpr[bool](ir.Not{Expr: node(p)}, Bool().TypeInfo(), p)
}

func nullableType(t chtype.TypeDesc) (chtype.TypeDesc, error) {
	t = chtype.UnwrapStorage(t)
	if t.Kind() == chtype.Invalid || chtype.IsNullable(t) {
		return t, nil
	}
	return chtype.Parse("Nullable(" + t.String() + ")")
}

func nullableExprData(x AnyExpr) expressionData {
	d := dataOf(x)
	t, err := nullableType(d.typ)
	d.typ, d.err = t, cmp.Or(d.err, err)
	switch n := d.node.(type) {
	case ir.ColumnRef:
		d.node = n.LiftNullable()
	case ir.Alias:
		if c, ok := n.Expr.(ir.ColumnRef); ok {
			n.Expr = c.LiftNullable()
			d.node = n
		}
	}
	return d
}

func LiftNullable[T any](x Expr[T]) NullableExpr[T] {
	return expression[cktype.Option[T]]{nullableExprData(x)}
}
func PassNullable[T any](x NullableExpr[T]) NullableExpr[T] { return x }

func optionalPredicate[X, V any](x Expr[X], value *V, predicate func(Expr[X], V) BoolExpr) BoolExpr {
	if value == nil {
		return omitted()
	}
	return predicate(x, *value)
}

func Eq[T any](left Expr[T], right T) BoolExpr   { return compareValue(ir.BinaryEq, left, right) }
func EqExpr[T any](left, right Expr[T]) BoolExpr { return compare(ir.BinaryEq, left, right) }
func EqOpt[T any](left Expr[T], right *T) BoolExpr {
	return optionalPredicate(left, right, Eq)
}

func Neq[T any](left Expr[T], right T) BoolExpr   { return compareValue(ir.BinaryNe, left, right) }
func NeqExpr[T any](left, right Expr[T]) BoolExpr { return compare(ir.BinaryNe, left, right) }
func NeqOpt[T any](left Expr[T], right *T) BoolExpr {
	return optionalPredicate(left, right, Neq)
}

func Gt[T any](left Expr[T], right T) BoolExpr   { return compareValue(ir.BinaryGt, left, right) }
func GtExpr[T any](left, right Expr[T]) BoolExpr { return compare(ir.BinaryGt, left, right) }
func GtOpt[T any](left Expr[T], right *T) BoolExpr {
	return optionalPredicate(left, right, Gt)
}

func Gte[T any](left Expr[T], right T) BoolExpr   { return compareValue(ir.BinaryGe, left, right) }
func GteExpr[T any](left, right Expr[T]) BoolExpr { return compare(ir.BinaryGe, left, right) }
func GteOpt[T any](left Expr[T], right *T) BoolExpr {
	return optionalPredicate(left, right, Gte)
}

func Lt[T any](left Expr[T], right T) BoolExpr   { return compareValue(ir.BinaryLt, left, right) }
func LtExpr[T any](left, right Expr[T]) BoolExpr { return compare(ir.BinaryLt, left, right) }
func LtOpt[T any](left Expr[T], right *T) BoolExpr {
	return optionalPredicate(left, right, Lt)
}

func Lte[T any](left Expr[T], right T) BoolExpr   { return compareValue(ir.BinaryLe, left, right) }
func LteExpr[T any](left, right Expr[T]) BoolExpr { return compare(ir.BinaryLe, left, right) }
func LteOpt[T any](left Expr[T], right *T) BoolExpr {
	return optionalPredicate(left, right, Lte)
}

func Like[S ~string](x Expr[S], pattern string) BoolExpr {
	return makeExpr[bool](ir.Like{Expr: node(x), Pattern: pattern}, Bool().TypeInfo(), x)
}
func LikeExpr[S ~string](x Expr[S], pattern Expr[S]) BoolExpr {
	return makeExpr[bool](ir.Like{Expr: node(x), PatternExpr: node(pattern)}, Bool().TypeInfo(), x, pattern)
}
func LikeOpt[S ~string](x Expr[S], pattern *string) BoolExpr {
	return optionalPredicate(x, pattern, Like)
}

func ILike[S ~string](x Expr[S], pattern string) BoolExpr {
	return makeExpr[bool](ir.ILike(ir.Like{Expr: node(x), Pattern: pattern}), Bool().TypeInfo(), x)
}
func ILikeExpr[S ~string](x Expr[S], pattern Expr[S]) BoolExpr {
	return makeExpr[bool](ir.ILike(ir.Like{Expr: node(x), PatternExpr: node(pattern)}), Bool().TypeInfo(), x, pattern)
}
func ILikeOpt[S ~string](x Expr[S], pattern *string) BoolExpr {
	return optionalPredicate(x, pattern, ILike)
}

func NotLike[S ~string](x Expr[S], pattern string) BoolExpr {
	return makeExpr[bool](ir.NotLike(ir.Like{Expr: node(x), Pattern: pattern}), Bool().TypeInfo(), x)
}
func NotLikeExpr[S ~string](x Expr[S], pattern Expr[S]) BoolExpr {
	return makeExpr[bool](ir.NotLike(ir.Like{Expr: node(x), PatternExpr: node(pattern)}), Bool().TypeInfo(), x, pattern)
}
func NotLikeOpt[S ~string](x Expr[S], pattern *string) BoolExpr {
	return optionalPredicate(x, pattern, NotLike)
}

func NotILike[S ~string](x Expr[S], pattern string) BoolExpr {
	return makeExpr[bool](ir.NotILike(ir.Like{Expr: node(x), Pattern: pattern}), Bool().TypeInfo(), x)
}
func NotILikeExpr[S ~string](x Expr[S], pattern Expr[S]) BoolExpr {
	return makeExpr[bool](ir.NotILike(ir.Like{Expr: node(x), PatternExpr: node(pattern)}), Bool().TypeInfo(), x, pattern)
}
func NotILikeOpt[S ~string](x Expr[S], pattern *string) BoolExpr {
	return optionalPredicate(x, pattern, NotILike)
}

func Contains[S ~string](x Expr[S], text string) BoolExpr {
	return makeExpr[bool](ir.Contains{Expr: node(x), Text: text}, Bool().TypeInfo(), x)
}
func ContainsOpt[S ~string](x Expr[S], text *string) BoolExpr {
	return optionalPredicate(x, text, Contains)
}

func StartsWith[S ~string](x Expr[S], text string) BoolExpr {
	return makeExpr[bool](ir.StartsWith(ir.Contains{Expr: node(x), Text: text}), Bool().TypeInfo(), x)
}
func StartsWithOpt[S ~string](x Expr[S], text *string) BoolExpr {
	return optionalPredicate(x, text, StartsWith)
}

func EndsWith[S ~string](x Expr[S], text string) BoolExpr {
	return makeExpr[bool](ir.EndsWith(ir.Contains{Expr: node(x), Text: text}), Bool().TypeInfo(), x)
}
func EndsWithOpt[S ~string](x Expr[S], text *string) BoolExpr {
	return optionalPredicate(x, text, EndsWith)
}

func ContainsIgnoreCase[S ~string](x Expr[S], text string) BoolExpr {
	return makeExpr[bool](ir.ContainsIgnoreCase(ir.Contains{Expr: node(x), Text: text}), Bool().TypeInfo(), x)
}
func ContainsIgnoreCaseOpt[S ~string](x Expr[S], text *string) BoolExpr {
	return optionalPredicate(x, text, ContainsIgnoreCase)
}

func StartsWithIgnoreCase[S ~string](x Expr[S], text string) BoolExpr {
	return makeExpr[bool](ir.StartsWithIgnoreCase(ir.Contains{Expr: node(x), Text: text}), Bool().TypeInfo(), x)
}
func StartsWithIgnoreCaseOpt[S ~string](x Expr[S], text *string) BoolExpr {
	return optionalPredicate(x, text, StartsWithIgnoreCase)
}

func EndsWithIgnoreCase[S ~string](x Expr[S], text string) BoolExpr {
	return makeExpr[bool](ir.EndsWithIgnoreCase(ir.Contains{Expr: node(x), Text: text}), Bool().TypeInfo(), x)
}
func EndsWithIgnoreCaseOpt[S ~string](x Expr[S], text *string) BoolExpr {
	return optionalPredicate(x, text, EndsWithIgnoreCase)
}

func Has[T any](x Expr[[]T], value T) BoolExpr {
	typ, _ := ExprTypeInfo(x)
	return HasExpr(x, valueExpr[T](typ.Elem(), value, false))
}
func HasExpr[T any](x Expr[[]T], value Expr[T]) BoolExpr {
	return makeExpr[bool](ir.ArrayHas(ir.ArrayHas{Array: node(x), Value: node(value)}), Bool().TypeInfo(), x, value)
}

func HasAll[T any](x Expr[[]T], value []T) BoolExpr {
	typ, _ := ExprTypeInfo(x)
	return HasAllExpr(x, valueExpr[[]T](typ, value, false))
}
func HasAllExpr[T any](x Expr[[]T], value Expr[[]T]) BoolExpr {
	return makeExpr[bool](ir.ArrayHasAll(ir.ArrayHas{Array: node(x), Value: node(value)}), Bool().TypeInfo(), x, value)
}

func HasAny[T any](x Expr[[]T], value []T) BoolExpr {
	typ, _ := ExprTypeInfo(x)
	return HasAnyExpr(x, valueExpr[[]T](typ, value, false))
}
func HasAnyExpr[T any](x Expr[[]T], value Expr[[]T]) BoolExpr {
	return makeExpr[bool](ir.ArrayHasAny(ir.ArrayHas{Array: node(x), Value: node(value)}), Bool().TypeInfo(), x, value)
}

func HasSubstr[T any](x Expr[[]T], value []T) BoolExpr {
	typ, _ := ExprTypeInfo(x)
	return HasSubstrExpr(x, valueExpr[[]T](typ, value, false))
}
func HasSubstrExpr[T any](x Expr[[]T], value Expr[[]T]) BoolExpr {
	return makeExpr[bool](ir.ArrayHasSubstr(ir.ArrayHas{Array: node(x), Value: node(value)}), Bool().TypeInfo(), x, value)
}
