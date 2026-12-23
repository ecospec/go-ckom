package expr

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
)

func binExpr[R any](op string, l, r ast.Expr, ret chtype.TypeDesc) Expr[R]        { return FromAST[R](ast.BinaryExpr{Left: l, Op: op, Right: r, Type: ret, Parens: true}, ret) }
func sameBin[T any](op string, a, b TypedExpr[T]) Expr[T]                         { return binExpr[T](op, a.ExprAST(), b.ExprAST(), a.TypeDesc()) }
func fnExpr[R any](name string, ret chtype.TypeDesc, args ...ast.Expr) Expr[R]    { return FromAST[R](ast.FuncExpr{Name: name, Args: args, Type: ret}, ret) }
func fn1[R any](name string, ret chtype.TypeDesc, ex AnyExpr) Expr[R]             { return fnExpr[R](name, ret, ex.ExprAST()) }
func fnBool(name string, args ...ast.Expr) Bool                                   { return Bool{node: ast.FuncExpr{Name: name, Args: args, Type: boolDesc}} }
func fnBool2(name string, a, b AnyExpr) Bool                                      { return fnBool(name, a.ExprAST(), b.ExprAST()) }
func barrierFn[R any](name string, ret chtype.TypeDesc, args ...ast.Expr) Expr[R] { return FromAST[R](ast.FuncExpr{Name: name, Args: args, Type: ret, NullBarrier: true}, ret) }
func validOr(d, def chtype.TypeDesc) chtype.TypeDesc {
	if d.Valid() {
		return d
	}
	return def
}

// Kind-constrained arithmetic (Number ONLY — rejects Decimal, string, bool at compile time).

func Add[T Number](a, b TypedExpr[T]) Expr[T]                        { return sameBin("+", a, b) }
func Sub[T Number](a, b TypedExpr[T]) Expr[T]                        { return sameBin("-", a, b) }
func Mul[T Number](a, b TypedExpr[T]) Expr[T]                        { return sameBin("*", a, b) }
func Div[T Number](a, b TypedExpr[T]) Expr[float64]                  { return binExpr[float64]("/", a.ExprAST(), b.ExprAST(), float64Desc) }
func Abs[T Number](ex TypedExpr[T]) Expr[T]                          { return fn1[T]("abs", ex.TypeDesc(), ex) }
func Sqrt[T Number](ex TypedExpr[T]) Expr[float64]                   { return fn1[float64]("sqrt", float64Desc, ex) }
func AbsDecimal[T DecimalLike](ex TypedExpr[T]) Expr[cktype.Decimal] { return fn1[cktype.Decimal]("abs", chtype.UnwrapValueType(ex.TypeDesc()), ex) }
func SafeDiv[T Number](a, b TypedExpr[T]) Expr[cktype.Nullable[float64]] {
	nullIf := ast.FuncExpr{Name: "nullIf", Args: []ast.Expr{b.ExprAST(), ast.LiteralExpr{Type: uint8Desc, Value: uint8(0)}}, Type: ast.WrapNullableDesc(b.TypeDesc())}
	return binExpr[cktype.Nullable[float64]]("/", a.ExprAST(), nullIf, ast.WrapNullableDesc(float64Desc))
}

// Exact ClickHouse Decimal arithmetic.
func decimalDesc(prec, scale uint8) (chtype.TypeDesc, error) {
	if prec == 0 {
		prec = 38
	}
	prec = max(prec, scale)
	if prec > 76 {
		return chtype.TypeDesc{}, fmt.Errorf("expr: invalid Decimal(%d, %d)", prec, scale)
	}
	return chtype.Parse("Decimal(" + strconv.Itoa(int(prec)) + ", " + strconv.Itoa(int(scale)) + ")")
}
func decPrec(a, b AnyExpr) uint8 { return max(chtype.UnwrapValueType(a.TypeDesc()).Precision(), chtype.UnwrapValueType(b.TypeDesc()).Precision()) }
func decAddSub(op string, a, b AnyExpr, scale []uint8, nullable bool) (ast.Expr, chtype.TypeDesc) {
	if len(scale) > 1 {
		return ast.ErrExpr{Err: fmt.Errorf("expr: decimal %q accepts at most one scale argument, got %d", op, len(scale))}, chtype.TypeDesc{}
	}
	natScale := max(chtype.UnwrapValueType(a.TypeDesc()).Scale(), chtype.UnwrapValueType(b.TypeDesc()).Scale())
	targetScale := natScale
	if len(scale) == 1 {
		targetScale = scale[0]
	}
	d, err := decimalDesc(decPrec(a, b), targetScale)
	if err != nil {
		return ast.ErrExpr{Err: err}, chtype.TypeDesc{}
	}
	d = maybeNullable(d, nullable)
	bin := ast.BinaryExpr{Left: a.ExprAST(), Op: op, Right: b.ExprAST(), Type: d, Parens: true}
	if len(scale) == 1 && targetScale != natScale {
		return ast.CastExpr{Inner: bin, Target: d}, d
	}
	return bin, d
}
func decMulDiv(fnName string, a, b AnyExpr, scale uint8, nullable bool) (ast.Expr, chtype.TypeDesc) {
	d, err := decimalDesc(decPrec(a, b), scale)
	if err != nil {
		return ast.ErrExpr{Err: err}, chtype.TypeDesc{}
	}
	d = maybeNullable(d, nullable)
	return ast.FuncExpr{Name: fnName, Args: []ast.Expr{a.ExprAST(), b.ExprAST(), ast.LiteralExpr{Type: uint8Desc, Value: scale}}, Type: d}, d
}
func AddDecimal(a, b TypedExpr[cktype.Decimal], scale ...uint8) Expr[cktype.Decimal]                                       { return FromAST[cktype.Decimal](decAddSub("+", a, b, scale, false)) }
func SubDecimal(a, b TypedExpr[cktype.Decimal], scale ...uint8) Expr[cktype.Decimal]                                       { return FromAST[cktype.Decimal](decAddSub("-", a, b, scale, false)) }
func AddDecimalOpt[A, B DecimalLike](a TypedExpr[A], b TypedExpr[B], scale ...uint8) Expr[cktype.Nullable[cktype.Decimal]] { return FromAST[cktype.Nullable[cktype.Decimal]](decAddSub("+", a, b, scale, true)) }
func SubDecimalOpt[A, B DecimalLike](a TypedExpr[A], b TypedExpr[B], scale ...uint8) Expr[cktype.Nullable[cktype.Decimal]] { return FromAST[cktype.Nullable[cktype.Decimal]](decAddSub("-", a, b, scale, true)) }
func MultiplyDecimal(a, b TypedExpr[cktype.Decimal], scale uint8) Expr[cktype.Decimal]                                     { return FromAST[cktype.Decimal](decMulDiv("multiplyDecimal", a, b, scale, false)) }
func MultiplyDecimalOpt[A, B DecimalLike](a TypedExpr[A], b TypedExpr[B], scale uint8) Expr[cktype.Nullable[cktype.Decimal]] { return FromAST[cktype.Nullable[cktype.Decimal]](decMulDiv("multiplyDecimal", a, b, scale, true)) }
func DivideDecimal(a, b TypedExpr[cktype.Decimal], scale uint8) Expr[cktype.Decimal]                                       { return FromAST[cktype.Decimal](decMulDiv("divideDecimal", a, b, scale, false)) }
func DivideDecimalOpt[A, B DecimalLike](a TypedExpr[A], b TypedExpr[B], scale uint8) Expr[cktype.Nullable[cktype.Decimal]] { return SafeDivideDecimal(a, b, scale) }
func SafeDivideDecimal[A, B DecimalLike](a TypedExpr[A], b TypedExpr[B], scale uint8) Expr[cktype.Nullable[cktype.Decimal]] {
	base, err := decimalDesc(decPrec(a, b), scale)
	if err != nil {
		return errExpr[cktype.Nullable[cktype.Decimal]](err, chtype.TypeDesc{})
	}
	bNode, bValType := b.ExprAST(), chtype.UnwrapValueType(b.TypeDesc())
	zeroLit, oneLit := ast.LiteralExpr{Type: uint8Desc, Value: uint8(0)}, ast.LiteralExpr{Type: uint8Desc, Value: uint8(1)}
	isZeroOrNull := ast.FuncExpr{Name: "ifNull", Args: []ast.Expr{ast.BinaryExpr{Left: bNode, Op: "=", Right: zeroLit, Type: boolDesc}, oneLit}, Type: uint8Desc, NullBarrier: true}
	safeDenom := ast.FuncExpr{Name: "if", Args: []ast.Expr{isZeroOrNull, oneLit, ast.FuncExpr{Name: "assumeNotNull", Args: []ast.Expr{bNode}, Type: bValType}}, Type: bValType}
	d := ast.WrapNullableDesc(base)
	divNode := ast.FuncExpr{Name: "divideDecimal", Args: []ast.Expr{a.ExprAST(), safeDenom, ast.LiteralExpr{Type: uint8Desc, Value: scale}}, Type: d}
	return fnExpr[cktype.Nullable[cktype.Decimal]]("if", d, isZeroOrNull, ast.RawTokenExpr{Token: "NULL", Type: d}, divNode)
}
func toDec(bits int, ex AnyExpr, scale uint8) Expr[cktype.Decimal] {
	bs := strconv.Itoa(bits)
	d, err := chtype.Parse("Decimal" + bs + "(" + strconv.Itoa(int(scale)) + ")")
	if err != nil {
		return errExpr[cktype.Decimal](err, chtype.TypeDesc{})
	}
	return fnExpr[cktype.Decimal]("toDecimal"+bs, d, ex.ExprAST(), ast.LiteralExpr{Type: uint8Desc, Value: scale})
}
func ToDecimal128(ex AnyExpr, scale uint8) Expr[cktype.Decimal]     { return toDec(128, ex, scale) }
func ToDecimal256(ex AnyExpr, scale uint8) Expr[cktype.Decimal]     { return toDec(256, ex, scale) }
func NullIf[T any](ex TypedExpr[T], val T) Expr[cktype.Nullable[T]] { return fnExpr[cktype.Nullable[T]]("nullIf", ast.WrapNullableDesc(ex.TypeDesc()), ex.ExprAST(), ast.ParamExpr{Type: ex.TypeDesc(), Value: val}) }
func NullIfExpr[T any](a, b TypedExpr[T]) Expr[cktype.Nullable[T]]  { return fnExpr[cktype.Nullable[T]]("nullIf", ast.WrapNullableDesc(a.TypeDesc()), a.ExprAST(), b.ExprAST()) }

// Native ClickHouse JSON / Dynamic / Variant extraction.
func typedExtract[U any](target ast.Expr, typ cktype.Type[U], isJSON bool, segments []string) Expr[cktype.Nullable[U]] {
	td, err := parseTypeDesc(typ)
	if err != nil {
		return errExpr[cktype.Nullable[U]](err, chtype.TypeDesc{})
	}
	if isJSON {
		return FromAST[cktype.Nullable[U]](ast.JSONSubcolExpr{Target: target, Segments: append([]string(nil), segments...), TargetType: td}, ast.WrapNullableDesc(td))
	}
	return FromAST[cktype.Nullable[U]](ast.DynamicExtractExpr{Target: target, TargetType: td}, ast.WrapNullableDesc(td))
}
func JSONPath[U any](doc TypedExpr[cktype.JSONDoc], typ cktype.Type[U], segments ...string) Expr[cktype.Nullable[U]] { return typedExtract(doc.ExprAST(), typ, true, segments) }
func JSONSubobject(doc TypedExpr[cktype.JSONDoc], segments ...string) Expr[cktype.JSONDoc]                           { return FromAST[cktype.JSONDoc](ast.JSONSubcolExpr{Target: doc.ExprAST(), Segments: append([]string(nil), segments...), Subobject: true}, jsonDesc) }
func ExtractType[D DynamicLike, U any](col TypedExpr[D], typ cktype.Type[U]) Expr[cktype.Nullable[U]]                { return typedExtract(col.ExprAST(), typ, false, nil) }

// Temporal functions.
func ivOp[T Temporal](caller, op string, ts TypedExpr[T], iv cktype.Interval) Expr[T] {
	if !iv.Unit().Valid() {
		return errExpr[T](fmt.Errorf("%s: invalid interval unit %v", caller, iv.Unit()), ts.TypeDesc())
	}
	return binExpr[T](op, ts.ExprAST(), ast.IntervalExpr{Value: iv.Int64(), Unit: iv.Unit()}, ts.TypeDesc())
}
func AddInterval[T Temporal](ts TypedExpr[T], iv cktype.Interval) Expr[T] { return ivOp("expr.AddInterval", "+", ts, iv) }
func SubInterval[T Temporal](ts TypedExpr[T], iv cktype.Interval) Expr[T] { return ivOp("expr.SubInterval", "-", ts, iv) }
func ToDate[T Temporal](ts TypedExpr[T]) Expr[cktype.Date]                { return fn1[cktype.Date]("toDate", dateDesc, ts) }
func ToYYYYMM[T Temporal](ts TypedExpr[T]) Expr[uint32]                   { return fn1[uint32]("toYYYYMM", uint32Desc, ts) }

func parseDTDesc(hasPrec bool, prec uint8, tz string) (chtype.TypeDesc, error) {
	if hasPrec && prec > 9 {
		return chtype.TypeDesc{}, fmt.Errorf("expr: invalid DateTime64 precision %d (must be 0..9)", prec)
	}
	if tz != "" {
		tz = chtype.QuoteTypeLiteral(tz)
	}
	if hasPrec {
		if tz != "" {
			return chtype.Parse("DateTime64(" + strconv.Itoa(int(prec)) + ", " + tz + ")")
		}
		return chtype.Parse("DateTime64(" + strconv.Itoa(int(prec)) + ")")
	}
	if tz != "" {
		return chtype.Parse("DateTime(" + tz + ")")
	}
	return chtype.Parse("DateTime")
}
func singleTZ(caller string, tz []string) (string, error) {
	if len(tz) > 1 {
		return "", fmt.Errorf("%s: accepts at most one timezone argument, got %d", caller, len(tz))
	}
	if len(tz) == 1 {
		return tz[0], nil
	}
	return "", nil
}
func appendTZ(args []ast.Expr, tz string) []ast.Expr {
	if tz != "" {
		return append(args, ast.LiteralExpr{Type: stringDesc, Value: tz})
	}
	return args
}
func dtFn(name string, hasPrec bool, prec uint8, ts AnyExpr, tz []string) Expr[time.Time] {
	zone, err := singleTZ("expr.DateTime", tz)
	if err != nil {
		return errExpr[time.Time](err, chtype.TypeDesc{})
	}
	d, err := parseDTDesc(hasPrec, prec, zone)
	if err != nil {
		return errExpr[time.Time](err, chtype.TypeDesc{})
	}
	var args []ast.Expr
	if ts != nil {
		args = append(args, ts.ExprAST())
	}
	if hasPrec {
		args = append(args, ast.LiteralExpr{Type: uint8Desc, Value: prec})
	}
	return fnExpr[time.Time](name, d, appendTZ(args, zone)...)
}
func ToDateTime[T Temporal](ts TypedExpr[T], tz ...string) Expr[time.Time]              { return dtFn("toDateTime", false, 0, ts, tz) }
func ToDateTime64[T Temporal](ts TypedExpr[T], prec uint8, tz ...string) Expr[time.Time] { return dtFn("toDateTime64", true, prec, ts, tz) }
func Now(tz ...string) Expr[time.Time]                                                  { return dtFn("now", false, 0, nil, tz) }
func Now64(prec uint8, tz ...string) Expr[time.Time]                                    { return dtFn("now64", true, prec, nil, tz) }
type IntervalOpt func(*intervalCfg)
type intervalCfg struct {
	origin     ast.Expr
	originTime *time.Time
	tz         string
}
func Origin(ex AnyExpr) IntervalOpt      { return func(c *intervalCfg) { c.origin, c.originTime = ex.ExprAST(), nil } }
func OriginTime(t time.Time) IntervalOpt { return func(c *intervalCfg) { tc := t; c.originTime, c.origin = &tc, nil } }
func IntervalTZ(tz string) IntervalOpt   { return func(c *intervalCfg) { c.tz = tz } }
func ToStartOfInterval[T Temporal](ts TypedExpr[T], iv cktype.Interval, opts ...IntervalOpt) Expr[T] {
	if !iv.Unit().Valid() {
		return errExpr[T](fmt.Errorf("expr.ToStartOfInterval: invalid interval unit %v", iv.Unit()), ts.TypeDesc())
	}
	var cfg intervalCfg
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	args := []ast.Expr{ts.ExprAST(), ast.IntervalExpr{Value: iv.Int64(), Unit: iv.Unit()}}
	if cfg.originTime != nil {
		args = append(args, ast.ParamExpr{Type: validOr(chtype.UnwrapValueType(ts.TypeDesc()), chtype.MustParse("DateTime64(3, 'UTC')")), Value: *cfg.originTime})
	} else if cfg.origin != nil {
		args = append(args, cfg.origin)
	}
	outDesc := ts.TypeDesc()
	if cfg.tz != "" {
		args = append(args, ast.LiteralExpr{Type: stringDesc, Value: cfg.tz})
		updated, err := withTimezoneDesc(outDesc, cfg.tz)
		if err != nil {
			return errExpr[T](err, outDesc)
		}
		outDesc = updated
	}
	return fnExpr[T]("toStartOfInterval", outDesc, args...)
}
func withTimezoneDesc(d chtype.TypeDesc, tz string) (chtype.TypeDesc, error) {
	if tz == "" || !d.Valid() {
		return d, nil
	}
	inner := chtype.UnwrapValueType(d)
	if k := inner.Kind(); k != chtype.DateTime && k != chtype.DateTime32 && k != chtype.DateTime64 {
		return d, nil
	}
	base, err := parseDTDesc(inner.Kind() == chtype.DateTime64, inner.Precision(), tz)
	if err != nil {
		return chtype.TypeDesc{}, err
	}
	return maybeNullable(base, chtype.IsNullable(d)), nil
}
func ToStartOfFiveMinutes[T Temporal](ts TypedExpr[T]) Expr[time.Time] {
	d, err := parseDTDesc(false, 0, chtype.UnwrapValueType(ts.TypeDesc()).Timezone())
	if err != nil {
		return errExpr[time.Time](err, chtype.TypeDesc{})
	}
	return fn1[time.Time]("toStartOfFiveMinutes", d, ts)
}
func DateDiff[A, B Temporal](unit string, start TypedExpr[A], end TypedExpr[B], tz ...string) Expr[int64] {
	canon := strings.ToLower(strings.TrimSpace(unit))
	switch canon {
	case "nanosecond", "microsecond", "millisecond", "second", "minute", "hour", "day", "week", "month", "quarter", "year":
	default:
		return errExpr[int64](fmt.Errorf("expr.DateDiff: unsupported unit %q", unit), int64Desc)
	}
	zone, err := singleTZ("expr.DateDiff", tz)
	if err != nil {
		return errExpr[int64](err, int64Desc)
	}
	return fnExpr[int64]("dateDiff", int64Desc, appendTZ([]ast.Expr{ast.LiteralExpr{Type: stringDesc, Value: canon}, start.ExprAST(), end.ExprAST()}, zone)...)
}

// Outer-join & Nullable null-barrier helpers.
func ifNullVal[T any](col AnyExpr, d chtype.TypeDesc, fb T) Expr[T]                         { return barrierFn[T]("ifNull", d, col.ExprAST(), ast.ParamExpr{Type: d, Value: fb}) }
func IfNull[T any](col TypedExpr[T], fallback T) Expr[T]                                    { return ifNullVal(col, col.TypeDesc(), fallback) }
func IfNullExpr[T any](col, fbExpr TypedExpr[T]) Expr[T]                                    { return barrierFn[T]("ifNull", col.TypeDesc(), col.ExprAST(), fbExpr.ExprAST()) }
func IfNullOpt[T any](opt TypedExpr[cktype.Nullable[T]], fallback T) Expr[T]                { return ifNullVal(opt, chtype.UnwrapValueType(opt.TypeDesc()), fallback) }
func IfNullOptExpr[T any](opt TypedExpr[cktype.Nullable[T]], fbExpr TypedExpr[T]) Expr[T]   { return barrierFn[T]("ifNull", fbExpr.TypeDesc(), opt.ExprAST(), fbExpr.ExprAST()) }
func Nullable[T any](col TypedExpr[T]) Expr[cktype.Nullable[T]]                             { nd := ast.WrapNullableDesc(col.TypeDesc()); return FromAST[cktype.Nullable[T]](ast.LiftedNullExpr{Inner: col.ExprAST(), Type: nd}, nd) }
func CoalesceOpt[T any](first TypedExpr[cktype.Nullable[T]], fallback TypedExpr[T]) Expr[T] { return barrierFn[T]("coalesce", fallback.TypeDesc(), first.ExprAST(), fallback.ExprAST()) }
func Coalesce[T any](first TypedExpr[T], more ...TypedExpr[T]) Expr[T] {
	args := make([]ast.Expr, 1+len(more))
	args[0] = first.ExprAST()
	for i, m := range more {
		args[i+1] = m.ExprAST()
	}
	return barrierFn[T]("coalesce", first.TypeDesc(), args...)
}

// String & full-text search functions.
func sBin(op string, col AnyExpr, p string) Bool                { return binaryBool(col.ExprAST(), op, ast.ParamExpr{Type: stringDesc, Value: p}) }
func sFn(fn string, col AnyExpr, p string) Bool                 { return fnBool(fn, col.ExprAST(), ast.ParamExpr{Type: stringDesc, Value: p}) }
func sArr(fn string, col AnyExpr, p []string) Bool              { return fnBool(fn, col.ExprAST(), ast.ParamExpr{Type: arrStrDesc, Value: p}) }
func sOpt(fn string, col AnyExpr) Expr[cktype.Nullable[string]] { return fn1[cktype.Nullable[string]](fn, ast.WrapNullableDesc(stringDesc), col) }
func Like(col TypedExpr[string], pattern string) Bool                               { return sBin("LIKE", col, pattern) }
func ILike(col TypedExpr[string], pattern string) Bool                              { return sBin("ILIKE", col, pattern) }
func LikeOpt(col TypedExpr[cktype.Nullable[string]], pat string) Bool               { return sBin("LIKE", col, pat) }
func ILikeOpt(col TypedExpr[cktype.Nullable[string]], pat string) Bool              { return sBin("ILIKE", col, pat) }
func StartsWith(col TypedExpr[string], prefix string) Bool                          { return sFn("startsWith", col, prefix) }
func EndsWith(col TypedExpr[string], suffix string) Bool                            { return sFn("endsWith", col, suffix) }
func Regexp(col TypedExpr[string], pattern string) Bool                             { return sFn("match", col, pattern) }
func HasToken(col TypedExpr[string], token string) Bool                             { return sFn("hasToken", col, token) }
func HasTokenCaseInsensitive(col TypedExpr[string], token string) Bool              { return sFn("hasTokenCaseInsensitive", col, token) }
func HasAnyTokens(col TypedExpr[string], tokens ...string) Bool                     { return sArr("hasAnyTokens", col, tokens) }
func HasAllTokens(col TypedExpr[string], tokens ...string) Bool                     { return sArr("hasAllTokens", col, tokens) }
func MultiSearchAnyCaseInsensitive(col TypedExpr[string], n ...string) Bool         { return sArr("multiSearchAnyCaseInsensitive", col, n) }
func Upper(col TypedExpr[string]) Expr[string]                                      { return fn1[string]("upper", stringDesc, col) }
func Lower(col TypedExpr[string]) Expr[string]                                      { return fn1[string]("lower", stringDesc, col) }
func UpperOpt(col TypedExpr[cktype.Nullable[string]]) Expr[cktype.Nullable[string]] { return sOpt("upper", col) }
func LowerOpt(col TypedExpr[cktype.Nullable[string]]) Expr[cktype.Nullable[string]] { return sOpt("lower", col) }
func Contains(col TypedExpr[string], needle string) Bool                            { return binaryBool(ast.FuncExpr{Name: "position", Args: []ast.Expr{col.ExprAST(), ast.ParamExpr{Type: stringDesc, Value: needle}}, Type: uint64Desc}, ">", ast.LiteralExpr{Type: uint64Desc, Value: uint64(0)}) }

// Map & Array functions.

func MapAt[K comparable, V any](m TypedExpr[map[K]V], key K) Expr[V] {
	md := chtype.UnwrapValueType(m.TypeDesc())
	kd, vd := validOr(md.Key(), stringDesc), validOr(md.Value(), stringDesc)
	return FromAST[V](ast.IndexExpr{Target: m.ExprAST(), Key: ast.ParamExpr{Type: kd, Value: key}, Type: vd}, vd)
}
func MapContains[K comparable, V any](m TypedExpr[map[K]V], key K) Bool                        { return fnBool("mapContains", m.ExprAST(), ast.ParamExpr{Type: validOr(chtype.UnwrapValueType(m.TypeDesc()).Key(), stringDesc), Value: key}) }
func Has[T any](arr TypedExpr[[]T], val T) Bool                                                { return fnBool("has", arr.ExprAST(), ast.ParamExpr{Type: validOr(chtype.UnwrapValueType(arr.TypeDesc()).Elem(), stringDesc), Value: val}) }
func HasExpr[T any](arr TypedExpr[[]T], elem TypedExpr[T]) Bool                                { return fnBool2("has", arr, elem) }
func HasAny[T any](a, b TypedExpr[[]T]) Bool                                                   { return fnBool2("hasAny", a, b) }
func HasAll[T any](a, b TypedExpr[[]T]) Bool                                                   { return fnBool2("hasAll", a, b) }
func ArrayDistinct[T any](arr TypedExpr[[]T]) Expr[[]T]                                        { return fn1[[]T]("arrayDistinct", arr.TypeDesc(), arr) }
func ArrayAt[T any, I Integer](arr TypedExpr[[]T], idx TypedExpr[I]) Expr[T]                   { return fnExpr[T]("arrayElement", chtype.UnwrapValueType(arr.TypeDesc()).Elem(), arr.ExprAST(), idx.ExprAST()) }
func arrayLambda[T any](caller, fnName, role string, fn Lambda, ret chtype.TypeDesc, pre ast.Expr, rest []AnyExpr, suf ast.Expr) Expr[T] {
	if fn.ExprAST() == nil {
		return errExpr[T](fmt.Errorf("%s: lambda is empty", caller), ret)
	}
	nodes, _, err := collectASTArgs(caller, role, rest)
	if err != nil {
		return errExpr[T](err, ret)
	}
	args := append(make([]ast.Expr, 0, 3+len(nodes)), fn.LambdaAST())
	if pre != nil {
		args = append(args, pre)
	}
	args = append(args, nodes...)
	if suf != nil {
		args = append(args, suf)
	}
	return fnExpr[T](fnName, ret, args...)
}
func ArraySort[T any](fn Lambda, primary TypedExpr[[]T], parallel ...AnyExpr) Expr[[]T]        { return arrayLambda[[]T]("expr.arraySort", "arraySort", "parallel", fn, primary.TypeDesc(), primary.ExprAST(), parallel, nil) }
func ArrayReverseSort[T any](fn Lambda, primary TypedExpr[[]T], parallel ...AnyExpr) Expr[[]T] { return arrayLambda[[]T]("expr.arrayReverseSort", "arrayReverseSort", "parallel", fn, primary.TypeDesc(), primary.ExprAST(), parallel, nil) }
func ArrayFilter[T any](fn Lambda, arr TypedExpr[[]T]) Expr[[]T]                               { return arrayLambda[[]T]("expr.ArrayFilter", "arrayFilter", "", fn, arr.TypeDesc(), arr.ExprAST(), nil, nil) }
func ArrayMap[T any](fn Lambda, elemType cktype.Type[T], arrays ...AnyExpr) Expr[[]T] {
	ed, err := parseTypeDesc(elemType)
	if err != nil {
		return errExpr[[]T](err, chtype.TypeDesc{})
	}
	arrDesc := arrayOfDesc(ed)
	if !arrDesc.Valid() {
		return errExpr[[]T](fmt.Errorf("expr.ArrayMap: cannot construct Array(%s)", ed.Format()), chtype.TypeDesc{})
	}
	if len(arrays) == 0 {
		return errExpr[[]T](fmt.Errorf("expr.ArrayMap: lambda and at least one array are required"), arrDesc)
	}
	return arrayLambda[[]T]("expr.ArrayMap", "arrayMap", "array", fn, arrDesc, nil, arrays, nil)
}
func ArrayFold[Acc any](fn Lambda, init TypedExpr[Acc], arrs ...AnyExpr) Expr[Acc] {
	initNode := init.ExprAST()
	if lit, ok := initNode.(ast.LiteralExpr); ok {
		switch chtype.UnwrapValueType(lit.Type).Kind() {
		case chtype.Int8, chtype.Int16, chtype.Int32, chtype.Int64, chtype.UInt8, chtype.UInt16, chtype.UInt32, chtype.UInt64:
			initNode = ast.CastExpr{Inner: lit, Target: lit.Type}
		}
	}
	return arrayLambda[Acc]("expr.ArrayFold", "arrayFold", "array", fn, init.TypeDesc(), nil, arrs, initNode)
}
func arrayMulti[T any](name, caller string, requireNonEmpty bool, arrays []TypedExpr[[]T]) Expr[[]T] {
	if requireNonEmpty && len(arrays) == 0 {
		return errExpr[[]T](fmt.Errorf("%s: at least one array is required", caller), chtype.TypeDesc{})
	}
	var d chtype.TypeDesc
	args := make([]ast.Expr, len(arrays))
	for i, a := range arrays {
		if a == nil || a.ExprAST() == nil {
			return errExpr[[]T](fmt.Errorf("%s: array %d is nil or omitted", caller, i), d)
		}
		if i == 0 {
			d = a.TypeDesc()
		}
		args[i] = a.ExprAST()
	}
	return fnExpr[[]T](name, d, args...)
}
func ArrayConcat[T any](arrs ...TypedExpr[[]T]) Expr[[]T]      { return arrayMulti("arrayConcat", "expr.ArrayConcat", false, arrs) }
func ArrayIntersect[T any](arrays ...TypedExpr[[]T]) Expr[[]T] { return arrayMulti("arrayIntersect", "expr.ArrayIntersect", true, arrays) }

// Tuple, Geo, IP, Vector, and Grouping helpers.
func tupleElem[T any](tup AnyExpr, key ast.Expr, invalid bool, errMsg string, typ cktype.Type[T]) Expr[T] {
	d, err := parseTypeDesc(typ)
	if err != nil {
		return errExpr[T](err, d)
	}
	if tup == nil || tup.ExprAST() == nil || invalid {
		return errExpr[T](fmt.Errorf("%s", errMsg), d)
	}
	return fnExpr[T]("tupleElement", d, tup.ExprAST(), key)
}
func TupleElement[T any](tup AnyExpr, index int, typ cktype.Type[T]) Expr[T]  { return tupleElem(tup, ast.LiteralExpr{Type: uint64Desc, Value: uint64(index)}, index < 1, "expr.TupleElement: non-nil tuple and index >= 1 required", typ) }
func TupleField[T any](tup AnyExpr, field string, typ cktype.Type[T]) Expr[T] { return tupleElem(tup, ast.LiteralExpr{Type: stringDesc, Value: field}, field == "", "expr.TupleField: non-nil tuple and non-empty field name required", typ) }
func PointInPolygon(pt TypedExpr[cktype.Point], poly AnyExpr) Bool {
	if pt == nil || pt.ExprAST() == nil || poly == nil || poly.ExprAST() == nil {
		return errBool(fmt.Errorf("expr.PointInPolygon: point and polygon expressions are required"))
	}
	return fnBool2("pointInPolygon", pt, poly)
}
func geoFn(name string, lon1, lat1, lon2, lat2 AnyExpr) Expr[float64]             { return fnExpr[float64](name, float64Desc, lon1.ExprAST(), lat1.ExprAST(), lon2.ExprAST(), lat2.ExprAST()) }
func GeoDistance(lon1, lat1, lon2, lat2 TypedExpr[float64]) Expr[float64]         { return geoFn("geoDistance", lon1, lat1, lon2, lat2) }
func GreatCircleDistance(lon1, lat1, lon2, lat2 TypedExpr[float64]) Expr[float64] { return geoFn("greatCircleDistance", lon1, lat1, lon2, lat2) }
func IsIPAddressInRange(ip AnyExpr, cidr string) Bool {
	if ip == nil || ip.ExprAST() == nil {
		return errBool(fmt.Errorf("expr.IsIPAddressInRange: ip expression is nil or omitted"))
	}
	addr := ip.ExprAST()
	switch chtype.UnwrapValueType(ip.TypeDesc()).Kind() {
	case chtype.IPv4:
		addr = ast.FuncExpr{Name: "IPv4NumToString", Args: []ast.Expr{addr}, Type: stringDesc}
	case chtype.IPv6:
		addr = ast.FuncExpr{Name: "IPv6NumToString", Args: []ast.Expr{addr}, Type: stringDesc}
	case chtype.String, chtype.FixedString:
	default:
		return errBool(fmt.Errorf("expr.IsIPAddressInRange: expected IPv4, IPv6, or String column, got %s", ip.TypeDesc().Format()))
	}
	return fnBool("isIPAddressInRange", addr, ast.ParamExpr{Type: stringDesc, Value: cidr})
}
func IPv4NumToString(ip TypedExpr[netip.Addr]) Expr[string] { return fn1[string]("IPv4NumToString", stringDesc, ip) }
func IPv6NumToString(ip TypedExpr[netip.Addr]) Expr[string] { return fn1[string]("IPv6NumToString", stringDesc, ip) }
func ToIPv4(s TypedExpr[string]) Expr[netip.Addr]           { return fn1[netip.Addr]("toIPv4", ipv4Desc, s) }
func ToIPv6(s TypedExpr[string]) Expr[netip.Addr]           { return fn1[netip.Addr]("toIPv6", ipv6Desc, s) }

func floatDescs[V Float]() (chtype.TypeDesc, chtype.TypeDesc) {
	if chtype.GoScalarKind[V]() == chtype.Float32 {
		return float32Desc, arrF32Desc
	}
	return float64Desc, arrF64Desc
}
func vecFn[V Float](name string, col TypedExpr[[]V], target []V) Expr[V] {
	elemDesc, arrDesc := floatDescs[V]()
	return fnExpr[V](name, elemDesc, col.ExprAST(), ast.ParamExpr{Type: arrDesc, Value: target})
}
func vecTrans[E cktype.QBitElement, V Float](name string, col TypedExpr[cktype.QBit[E]], target []V, bits uint8) Expr[float64] {
	var zero cktype.QBit[E]
	if maxBits := uint8(zero.ElementBits()); bits == 0 || bits > maxBits {
		return errExpr[float64](fmt.Errorf("expr.%s: bits %d out of range 1..%d", name, bits, maxBits), float64Desc)
	}
	_, arrDesc := floatDescs[V]()
	return fnExpr[float64](name, float64Desc, col.ExprAST(), ast.ParamExpr{Type: arrDesc, Value: target}, ast.LiteralExpr{Type: uint8Desc, Value: bits})
}
func CosineDistance[V Float](col TypedExpr[[]V], target []V) Expr[V]                                                            { return vecFn("cosineDistance", col, target) }
func L2Distance[V Float](col TypedExpr[[]V], target []V) Expr[V]                                                                { return vecFn("L2Distance", col, target) }
func L1Distance[V Float](col TypedExpr[[]V], target []V) Expr[V]                                                                { return vecFn("L1Distance", col, target) }
func L2SquaredDistance[V Float](col TypedExpr[[]V], target []V) Expr[V]                                                         { return vecFn("L2SquaredDistance", col, target) }
func DotProduct[V Float](col TypedExpr[[]V], target []V) Expr[V]                                                                { return vecFn("dotProduct", col, target) }
func CosineDistanceTransposed[E cktype.QBitElement, V Float](col TypedExpr[cktype.QBit[E]], target []V, bits uint8) Expr[float64] { return vecTrans("cosineDistanceTransposed", col, target, bits) }
func L2DistanceTransposed[E cktype.QBitElement, V Float](col TypedExpr[cktype.QBit[E]], target []V, bits uint8) Expr[float64]     { return vecTrans("L2DistanceTransposed", col, target, bits) }
func Grouping(cols ...AnyExpr) Expr[uint64] {
	nodes, _, err := collectASTArgs("expr.Grouping", "grouping", cols)
	if err != nil {
		return errExpr[uint64](err, uint64Desc)
	}
	return FromAST[uint64](ast.FuncExpr{Name: "grouping", Args: nodes, Type: uint64Desc, UseDeclaredAliases: true}, uint64Desc)
}
