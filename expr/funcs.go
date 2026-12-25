package expr

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
)

func binExpr[R any](op string, l, r ast.Expr, ret chtype.TypeDesc) Expr[R] {
	return Expr[R]{ast.BinaryNode(l, op, r, true, ret)}
}
func sameBin[T any](op string, a, b TypedExpr[T]) Expr[T] {
	return binExpr[T](op, a.ExprAST(), b.ExprAST(), a.TypeDesc())
}
func fnExpr[R any](name string, ret chtype.TypeDesc, args ...ast.Expr) Expr[R] {
	return Expr[R]{ast.FuncNode(name, args, ret, 0, nil)}
}
func fn1[R any](name string, ret chtype.TypeDesc, ex AnyExpr) Expr[R] {
	return Expr[R]{ast.Func1(name, ex.ExprAST(), ret, 0)}
}
func fn2[R any](name string, ret chtype.TypeDesc, a, b ast.Expr) Expr[R] {
	return Expr[R]{ast.Func2(name, a, b, ret, 0)}
}
func validOr(d, def chtype.TypeDesc) chtype.TypeDesc {
	if d.Valid() {
		return d
	}
	return def
}
func isNilExpr(ex AnyExpr) bool { return ex == nil || ex.ExprAST() == nil }

func Add[T Number](a, b TypedExpr[T]) Expr[T] { return sameBin("+", a, b) }
func Sub[T Number](a, b TypedExpr[T]) Expr[T] { return sameBin("-", a, b) }
func Mul[T Number](a, b TypedExpr[T]) Expr[T] { return sameBin("*", a, b) }
func Div[T Number](a, b TypedExpr[T]) Expr[float64] {
	return binExpr[float64]("/", a.ExprAST(), b.ExprAST(), float64Desc)
}
func Abs[T Number](ex TypedExpr[T]) Expr[T] { return fn1[T]("abs", ex.TypeDesc(), ex) }
func Round[T Summable](ex TypedExpr[T], ndigits ...int) Expr[T] {
	if isNilExpr(ex) || len(ndigits) > 1 {
		return errExpr[T](fmt.Errorf("expr.Round: invalid args"), chtype.TypeDesc{})
	}
	if len(ndigits) == 1 {
		return fn2[T]("round", ex.TypeDesc(), ex.ExprAST(), ast.LitNode(int64Desc, int64(ndigits[0])))
	}
	return fn1[T]("round", ex.TypeDesc(), ex)
}
func emptyCheck(name string, ex AnyExpr) Bool {
	if isNilExpr(ex) {
		return errBool(fmt.Errorf("expr.%s: nil expression", name))
	}
	return Bool{ast.Func1(name, ex.ExprAST(), boolDesc, 0)}
}
func Empty(ex AnyExpr) Bool    { return emptyCheck("empty", ex) }
func NotEmpty(ex AnyExpr) Bool { return emptyCheck("notEmpty", ex) }
func ToString(ex AnyExpr) Expr[string] {
	if isNilExpr(ex) || chtype.IsNullable(ex.TypeDesc()) {
		return errExpr[string](fmt.Errorf("expr.ToString: non-nil non-nullable expression required"), stringDesc)
	}
	return fn1[string]("toString", stringDesc, ex)
}
func If[T any](cond Bool, thenExpr, elseExpr TypedExpr[T]) Expr[T] {
	if !activeBool(cond) || isNilExpr(thenExpr) || isNilExpr(elseExpr) {
		return errExpr[T](fmt.Errorf("expr.If: condition, then, and else required"), chtype.TypeDesc{})
	}
	ret := thenExpr.TypeDesc()
	if (chtype.IsNullable(ret) || chtype.IsNullable(elseExpr.TypeDesc())) && ret.Valid() && !chtype.IsNullable(ret) {
		if ret.Kind() == chtype.LowCardinality {
			if w, err := chtype.Parse("LowCardinality(" + ast.WrapNullableDesc(ret.Elem()).Format() + ")"); err == nil {
				ret = w
			}
		} else {
			ret = ast.WrapNullableDesc(ret)
		}
	}
	return fnExpr[T]("if", ret, cond.ExprAST(), thenExpr.ExprAST(), elseExpr.ExprAST())
}

func decimalDesc(prec, scale uint8) (chtype.TypeDesc, error) {
	if prec == 0 {
		prec = 38
	}
	if prec = max(prec, scale); prec > 76 {
		return chtype.TypeDesc{}, fmt.Errorf("expr: invalid Decimal(%d, %d)", prec, scale)
	}
	if prec == 38 && int(scale) < len(sumDecimal38) {
		return sumDecimal38[scale], nil
	}
	return chtype.Parse("Decimal(" + strconv.Itoa(int(prec)) + ", " + strconv.Itoa(int(scale)) + ")")
}
func decPrec(a, b AnyExpr) uint8 {
	return max(chtype.UnwrapValueType(a.TypeDesc()).Precision(), chtype.UnwrapValueType(b.TypeDesc()).Precision())
}
func decAddSub(op string, a, b AnyExpr, scale []uint8) ast.Expr {
	if len(scale) > 1 {
		return ast.ErrNode(fmt.Errorf("expr: decimal %q accepts at most one scale", op), chtype.TypeDesc{})
	}
	natScale := max(chtype.UnwrapValueType(a.TypeDesc()).Scale(), chtype.UnwrapValueType(b.TypeDesc()).Scale())
	targetScale := natScale
	if len(scale) == 1 {
		targetScale = scale[0]
	}
	d, err := decimalDesc(decPrec(a, b), targetScale)
	if err != nil {
		return ast.ErrNode(err, chtype.TypeDesc{})
	}
	bin := ast.BinaryNode(a.ExprAST(), op, b.ExprAST(), true, d)
	if len(scale) == 1 && targetScale != natScale {
		return ast.CastNode(bin, d)
	}
	return bin
}
func AddDecimal(a, b TypedExpr[cktype.Decimal], scale ...uint8) Expr[cktype.Decimal] {
	return Expr[cktype.Decimal]{decAddSub("+", a, b, scale)}
}
func SubDecimal(a, b TypedExpr[cktype.Decimal], scale ...uint8) Expr[cktype.Decimal] {
	return Expr[cktype.Decimal]{decAddSub("-", a, b, scale)}
}
func MultiplyDecimal(a, b TypedExpr[cktype.Decimal], scale uint8) Expr[cktype.Decimal] {
	d, err := decimalDesc(decPrec(a, b), scale)
	if err != nil {
		return errExpr[cktype.Decimal](err, chtype.TypeDesc{})
	}
	return fnExpr[cktype.Decimal]("multiplyDecimal", d, a.ExprAST(), b.ExprAST(), ast.LitNode(uint8Desc, scale))
}
func SafeDivideDecimal[A, B DecimalLike](a TypedExpr[A], b TypedExpr[B], scale uint8) Expr[cktype.Nullable[cktype.Decimal]] {
	base, err := decimalDesc(decPrec(a, b), scale)
	if err != nil {
		return errExpr[cktype.Nullable[cktype.Decimal]](err, chtype.TypeDesc{})
	}
	bNode, bValType := b.ExprAST(), chtype.UnwrapValueType(b.TypeDesc())
	zero, one := ast.LitNode(uint8Desc, uint8(0)), ast.LitNode(uint8Desc, uint8(1))
	isZero := ast.Func2("ifNull", ast.BinaryNode(bNode, "=", zero, false, boolDesc), one, uint8Desc, ast.FlagFuncNullBar)
	denom := ast.FuncNode("if", []ast.Expr{isZero, one, ast.Func1("assumeNotNull", bNode, bValType, 0)}, bValType, 0, nil)
	d := ast.WrapNullableDesc(base)
	div := ast.FuncNode("divideDecimal", []ast.Expr{a.ExprAST(), denom, ast.LitNode(uint8Desc, scale)}, d, 0, nil)
	return fnExpr[cktype.Nullable[cktype.Decimal]]("if", d, isZero, ast.RawTokenNode("NULL", d), div)
}
func ToDecimal128(ex AnyExpr, scale uint8) Expr[cktype.Decimal] {
	d, err := chtype.Parse("Decimal128(" + strconv.Itoa(int(scale)) + ")")
	if err != nil {
		return errExpr[cktype.Decimal](err, chtype.TypeDesc{})
	}
	return fn2[cktype.Decimal]("toDecimal128", d, ex.ExprAST(), ast.LitNode(uint8Desc, scale))
}

func JSONPath[U any](doc TypedExpr[cktype.JSONDoc], typ cktype.Type[U], segments ...string) Expr[cktype.Nullable[U]] {
	td, err := parseTypeDesc(typ)
	if err != nil {
		return errExpr[cktype.Nullable[U]](err, chtype.TypeDesc{})
	}
	staticHint := false
	if doc != nil && len(segments) > 0 {
		path := strings.Join(segments, ".")
		if hintType, ok := chtype.UnwrapValueType(doc.TypeDesc()).JSONHint(path); ok {
			if !chtype.UnwrapValueType(hintType).Equal(chtype.UnwrapValueType(td)) {
				return errExpr[cktype.Nullable[U]](fmt.Errorf("expr.JSONPath: path %q is declared as %s in JSON schema, cannot extract as %s", path, hintType.Format(), td.Format()), chtype.TypeDesc{})
			}
			staticHint = true
		}
	}
	return Expr[cktype.Nullable[U]]{ast.JSONSubcolNode(doc.ExprAST(), append([]string(nil), segments...), td, staticHint)}
}
func ExtractType[D DynamicLike, U any](col TypedExpr[D], typ cktype.Type[U]) Expr[cktype.Nullable[U]] {
	td, err := parseTypeDesc(typ)
	if err != nil {
		return errExpr[cktype.Nullable[U]](err, chtype.TypeDesc{})
	}
	return Expr[cktype.Nullable[U]]{ast.DynamicExtractNode(col.ExprAST(), td)}
}

func AddInterval[T Temporal](ts TypedExpr[T], iv cktype.Interval) Expr[T] {
	if !iv.Unit().Valid() {
		return errExpr[T](fmt.Errorf("expr.AddInterval: invalid interval unit %v", iv.Unit()), ts.TypeDesc())
	}
	return binExpr[T]("+", ts.ExprAST(), ast.IntervalNode(iv.Int64(), iv.Unit()), ts.TypeDesc())
}
func ToDate[T Temporal](ts TypedExpr[T]) Expr[cktype.Date] {
	return fn1[cktype.Date]("toDate", dateDesc, ts)
}

// ToYYYYMM compiles ClickHouse's canonical toYYYYMM(ts) partitioning function.
func ToYYYYMM[T Temporal](ts TypedExpr[T]) Expr[uint32] {
	return fn1[uint32]("toYYYYMM", uint32Desc, ts)
}
func dtFn(name string, hasPrec bool, prec uint8, ts AnyExpr, tz []string) Expr[time.Time] {
	if len(tz) > 1 || (hasPrec && prec > 9) {
		return errExpr[time.Time](fmt.Errorf("expr.%s: invalid precision or timezone", name), chtype.TypeDesc{})
	}
	zone, s := "", "DateTime"
	if len(tz) == 1 {
		zone = tz[0]
	}
	if hasPrec {
		s = "DateTime64(" + strconv.Itoa(int(prec))
		if zone != "" {
			s += ", " + chtype.QuoteTypeLiteral(zone)
		}
		s += ")"
	} else if zone != "" {
		s += "(" + chtype.QuoteTypeLiteral(zone) + ")"
	}
	d, err := chtype.Parse(s)
	if err != nil {
		return errExpr[time.Time](err, chtype.TypeDesc{})
	}
	var args []ast.Expr
	if ts != nil {
		args = append(args, ts.ExprAST())
	}
	if hasPrec {
		args = append(args, ast.LitNode(uint8Desc, prec))
	}
	if zone != "" {
		args = append(args, ast.LitNode(stringDesc, zone))
	}
	return fnExpr[time.Time](name, d, args...)
}
func ToDateTime[T Temporal](ts TypedExpr[T], tz ...string) Expr[time.Time] {
	return dtFn("toDateTime", false, 0, ts, tz)
}
func ToDateTime64[T Temporal](ts TypedExpr[T], prec uint8, tz ...string) Expr[time.Time] {
	return dtFn("toDateTime64", true, prec, ts, tz)
}
func Now(tz ...string) Expr[time.Time] { return dtFn("now", false, 0, nil, tz) }

func IfNull[T any](col TypedExpr[T], fallback T) Expr[T] {
	return Expr[T]{ast.Func2("ifNull", col.ExprAST(), ast.ParamNode(col.TypeDesc(), fallback), col.TypeDesc(), ast.FlagFuncNullBar)}
}
func IfNullOpt[T any](opt TypedExpr[cktype.Nullable[T]], fallback T) Expr[T] {
	if isNilExpr(opt) {
		return errExpr[T](fmt.Errorf("expr.IfNullOpt: nil expression"), chtype.TypeDesc{})
	}
	d := chtype.UnwrapValueType(opt.TypeDesc())
	return Expr[T]{ast.Func2("ifNull", opt.ExprAST(), ast.ParamNode(d, fallback), d, ast.FlagFuncNullBar)}
}
func IfNullOptExpr[T any](opt TypedExpr[cktype.Nullable[T]], fallback TypedExpr[T]) Expr[T] {
	if isNilExpr(opt) || isNilExpr(fallback) {
		return errExpr[T](fmt.Errorf("expr.IfNullOptExpr: nil expression"), chtype.TypeDesc{})
	}
	return Expr[T]{ast.Func2("ifNull", opt.ExprAST(), fallback.ExprAST(), fallback.TypeDesc(), ast.FlagFuncNullBar)}
}
func Nullable[T any](col TypedExpr[T]) Expr[cktype.Nullable[T]] {
	return Expr[cktype.Nullable[T]]{ast.LiftedNullNode(col.ExprAST(), ast.WrapNullableDesc(col.TypeDesc()))}
}
func CoalesceOpt[T any](first TypedExpr[cktype.Nullable[T]], fallback TypedExpr[T]) Expr[T] {
	if isNilExpr(first) || isNilExpr(fallback) {
		return errExpr[T](fmt.Errorf("expr.CoalesceOpt: nil expression"), chtype.TypeDesc{})
	}
	return Expr[T]{ast.Func2("coalesce", first.ExprAST(), fallback.ExprAST(), fallback.TypeDesc(), ast.FlagFuncNullBar)}
}
func Coalesce[T any](first TypedExpr[T], more ...TypedExpr[T]) Expr[T] {
	args := make([]ast.Expr, 1+len(more))
	args[0] = first.ExprAST()
	for i, m := range more {
		args[i+1] = m.ExprAST()
	}
	return Expr[T]{ast.FuncNode("coalesce", args, first.TypeDesc(), ast.FlagFuncNullBar, nil)}
}

func sFn(fn string, col AnyExpr, p string) Bool {
	return Bool{ast.Func2(fn, col.ExprAST(), ast.ParamNode(stringDesc, p), boolDesc, 0)}
}
func Like[S StringLike](col TypedExpr[S], pattern string) Bool {
	return binaryBool(col.ExprAST(), "LIKE", ast.ParamNode(stringDesc, pattern))
}
func ILike[S StringLike](col TypedExpr[S], pattern string) Bool {
	return binaryBool(col.ExprAST(), "ILIKE", ast.ParamNode(stringDesc, pattern))
}
func Upper[S StringLike](col TypedExpr[S]) Expr[S] {
	return fn1[S]("upper", maybeNullable(stringDesc, chtype.IsNullable(col.TypeDesc())), col)
}
func Lower[S StringLike](col TypedExpr[S]) Expr[S] {
	return fn1[S]("lower", maybeNullable(stringDesc, chtype.IsNullable(col.TypeDesc())), col)
}
func StartsWith(col TypedExpr[string], prefix string) Bool { return sFn("startsWith", col, prefix) }
func EndsWith(col TypedExpr[string], suffix string) Bool   { return sFn("endsWith", col, suffix) }
func Regexp(col TypedExpr[string], pattern string) Bool    { return sFn("match", col, pattern) }
func Contains(col TypedExpr[string], needle string) Bool {
	return binaryBool(ast.Func2("position", col.ExprAST(), ast.ParamNode(stringDesc, needle), uint64Desc, 0), ">", ast.LitNode(uint64Desc, uint64(0)))
}
func MapAt[K comparable, V any](m TypedExpr[map[K]V], key K) Expr[V] {
	md := chtype.UnwrapValueType(m.TypeDesc())
	return Expr[V]{ast.IndexNode(m.ExprAST(), ast.ParamNode(validOr(md.Key(), stringDesc), key), validOr(md.Value(), stringDesc))}
}
func Has[T any](arr TypedExpr[[]T], val T) Bool {
	return Bool{ast.Func2("has", arr.ExprAST(), ast.ParamNode(validOr(chtype.UnwrapValueType(arr.TypeDesc()).Elem(), stringDesc), val), boolDesc, 0)}
}
func HasAny[T any](a, b TypedExpr[[]T]) Bool {
	if isNilExpr(a) || isNilExpr(b) {
		return errBool(fmt.Errorf("expr.HasAny: nil expression"))
	}
	return Bool{ast.Func2("hasAny", a.ExprAST(), b.ExprAST(), boolDesc, 0)}
}
func ArrayAt[T any, I Integer](arr TypedExpr[[]T], idx TypedExpr[I]) Expr[T] {
	if isNilExpr(arr) || isNilExpr(idx) {
		return errExpr[T](fmt.Errorf("expr.ArrayAt: nil expression"), chtype.TypeDesc{})
	}
	return fn2[T]("arrayElement", chtype.UnwrapValueType(arr.TypeDesc()).Elem(), arr.ExprAST(), idx.ExprAST())
}
func ArrayExists(fn Lambda, arrs ...AnyExpr) Bool {
	if fn.n == nil {
		return errBool(fmt.Errorf("expr.ArrayExists: nil lambda"))
	}
	if fn.n.Kind == ast.KindErr {
		return Bool(fn)
	}
	if fn.n.Kind != ast.KindLambda {
		return errBool(fmt.Errorf("expr.ArrayExists: invalid lambda"))
	}
	params, _ := fn.n.Val.([]string)
	if len(arrs) == 0 || len(arrs) != len(params) {
		return errBool(fmt.Errorf("expr.ArrayExists: lambda takes %d array args, got %d", len(params), len(arrs)))
	}
	args := make([]ast.Expr, 1+len(arrs))
	args[0] = fn.n
	for i, a := range arrs {
		if isNilExpr(a) {
			return errBool(fmt.Errorf("expr.ArrayExists: array arg %d nil", i))
		}
		args[i+1] = a.ExprAST()
	}
	return Bool{ast.FuncNode("arrayExists", args, boolDesc, 0, nil)}
}
func CosineDistance[V Float](col TypedExpr[[]V], target []V) Expr[V] {
	ed, ad := float64Desc, arrF64Desc
	if chtype.GoScalarKind[V]() == chtype.Float32 {
		ed, ad = float32Desc, arrF32Desc
	}
	return fn2[V]("cosineDistance", ed, col.ExprAST(), ast.ParamNode(ad, target))
}

// CosineDistanceQBit compiles ClickHouse 26.1+ cosineDistanceTransposed(qbit_col, target, precision)
// over a bit-sliced QBit vector column. The reference vector target may use any floating-point element
// type (float32, float64, or cktype.BFloat16) independently of the QBit storage element E.
func CosineDistanceQBit[E, R cktype.QBitElement](col TypedExpr[cktype.QBit[E]], target []R, precision uint8) Expr[float64] {
	if isNilExpr(col) || len(target) == 0 || precision == 0 || precision > 64 {
		return errExpr[float64](fmt.Errorf("expr.CosineDistanceQBit: non-empty target and precision in [1..64] required"), float64Desc)
	}
	elemSQL := "Float64"
	switch any(target[0]).(type) {
	case float32:
		elemSQL = "Float32"
	case cktype.BFloat16:
		elemSQL = "BFloat16"
	}
	arrDesc, err := chtype.Parse("Array(" + elemSQL + ")")
	if err != nil {
		return errExpr[float64](err, float64Desc)
	}
	return fnExpr[float64]("cosineDistanceTransposed", float64Desc, col.ExprAST(), ast.ParamNode(arrDesc, target), ast.LitNode(uint8Desc, precision))
}
