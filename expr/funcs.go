package expr

import (
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
)

// Kind-constrained arithmetic (Number ONLY — rejects Decimal, string, bool at compile time).

func Add[T Number](a, b TypedExpr[T]) Expr[T] {
	return FromAST[T](ast.BinaryExpr{Left: a.ExprAST(), Op: "+", Right: b.ExprAST(), Type: a.TypeDesc(), Parens: true}, a.TypeDesc())
}

func Sub[T Number](a, b TypedExpr[T]) Expr[T] {
	return FromAST[T](ast.BinaryExpr{Left: a.ExprAST(), Op: "-", Right: b.ExprAST(), Type: a.TypeDesc(), Parens: true}, a.TypeDesc())
}

func Mul[T Number](a, b TypedExpr[T]) Expr[T] {
	return FromAST[T](ast.BinaryExpr{Left: a.ExprAST(), Op: "*", Right: b.ExprAST(), Type: a.TypeDesc(), Parens: true}, a.TypeDesc())
}

func Div[T Number](a, b TypedExpr[T]) Expr[float64] {
	return FromAST[float64](ast.BinaryExpr{Left: a.ExprAST(), Op: "/", Right: b.ExprAST(), Type: float64Desc, Parens: true}, float64Desc)
}

// Abs emits ClickHouse `abs(ex)` for numeric expressions.
func Abs[T Number](ex TypedExpr[T]) Expr[T] {
	return FromAST[T](ast.FuncExpr{Name: "abs", Args: []ast.Expr{ex.ExprAST()}, Type: ex.TypeDesc()}, ex.TypeDesc())
}

// AbsDecimal emits ClickHouse `abs(ex)` for exact Decimal expressions.
func AbsDecimal[T DecimalLike](ex TypedExpr[T]) Expr[cktype.Decimal] {
	d := chtype.UnwrapValueType(ex.TypeDesc())
	return FromAST[cktype.Decimal](ast.FuncExpr{Name: "abs", Args: []ast.Expr{ex.ExprAST()}, Type: d}, d)
}

// Sqrt emits ClickHouse `sqrt(ex)` returning Float64.
func Sqrt[T Number](ex TypedExpr[T]) Expr[float64] {
	return FromAST[float64](ast.FuncExpr{Name: "sqrt", Args: []ast.Expr{ex.ExprAST()}, Type: float64Desc}, float64Desc)
}

// SafeDiv emits `(a / nullIf(b, 0))` returning 2-state Expr[cktype.Nullable[float64]].
func SafeDiv[T Number](a, b TypedExpr[T]) Expr[cktype.Nullable[float64]] {
	nullIfNode := ast.FuncExpr{
		Name: "nullIf",
		Args: []ast.Expr{b.ExprAST(), ast.LiteralExpr{Type: uint8Desc, Value: uint8(0)}},
		Type: ast.WrapNullableDesc(b.TypeDesc()),
	}
	nd := ast.WrapNullableDesc(float64Desc)
	return FromAST[cktype.Nullable[float64]](ast.BinaryExpr{
		Left:   a.ExprAST(),
		Op:     "/",
		Right:  nullIfNode,
		Type:   nd,
		Parens: true,
	}, nd)
}

// Exact ClickHouse Decimal arithmetic (never coerces to Float64).

func decimalDesc(prec, scale uint8) (chtype.TypeDesc, error) {
	if prec == 0 {
		prec = 38
	}
	if scale > prec {
		prec = scale
	}
	if prec > 76 {
		return chtype.TypeDesc{}, fmt.Errorf("expr: invalid Decimal(%d, %d)", prec, scale)
	}
	return chtype.Parse(fmt.Sprintf("Decimal(%d, %d)", prec, scale))
}

func decimalPrecision(d chtype.TypeDesc) uint8 {
	return chtype.UnwrapValueType(d).Precision()
}

func decimalScale(d chtype.TypeDesc) uint8 {
	return chtype.UnwrapValueType(d).Scale()
}

func decimalAddSub(op string, a, b TypedExpr[cktype.Decimal], scale []uint8) Expr[cktype.Decimal] {
	if len(scale) > 1 {
		return FromAST[cktype.Decimal](ast.ErrExpr{
			Err: fmt.Errorf("expr: decimal %q accepts at most one scale argument, got %d", op, len(scale)),
		}, chtype.TypeDesc{})
	}
	prec := max(decimalPrecision(a.TypeDesc()), decimalPrecision(b.TypeDesc()))
	if prec == 0 {
		prec = 38
	}
	natScale := max(decimalScale(a.TypeDesc()), decimalScale(b.TypeDesc()))
	targetScale := natScale
	explicitScale := len(scale) == 1
	if explicitScale {
		targetScale = scale[0]
	}
	d, err := decimalDesc(prec, targetScale)
	if err != nil {
		return FromAST[cktype.Decimal](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	bin := ast.BinaryExpr{Left: a.ExprAST(), Op: op, Right: b.ExprAST(), Type: d, Parens: true}
	if explicitScale && targetScale != natScale {
		return FromAST[cktype.Decimal](ast.CastExpr{Inner: bin, Target: d}, d)
	}
	return FromAST[cktype.Decimal](bin, d)
}

// AddDecimal adds two exact ClickHouse Decimal expressions without coercing to Float64.
// An optional scale argument rescales the result when it differs from max(scale_a, scale_b).
func AddDecimal(a, b TypedExpr[cktype.Decimal], scale ...uint8) Expr[cktype.Decimal] {
	return decimalAddSub("+", a, b, scale)
}

// SubDecimal subtracts two exact ClickHouse Decimal expressions without coercing to Float64.
// An optional scale argument rescales the result when it differs from max(scale_a, scale_b).
func SubDecimal(a, b TypedExpr[cktype.Decimal], scale ...uint8) Expr[cktype.Decimal] {
	return decimalAddSub("-", a, b, scale)
}

// AddDecimalOpt adds Decimal or 2-state Nullable[Decimal] operands returning Nullable[Decimal].
func AddDecimalOpt[A, B DecimalLike](a TypedExpr[A], b TypedExpr[B], scale ...uint8) Expr[cktype.Nullable[cktype.Decimal]] {
	return decimalAddSubOpt("+", a, b, scale)
}

// SubDecimalOpt subtracts Decimal or 2-state Nullable[Decimal] operands returning Nullable[Decimal].
func SubDecimalOpt[A, B DecimalLike](a TypedExpr[A], b TypedExpr[B], scale ...uint8) Expr[cktype.Nullable[cktype.Decimal]] {
	return decimalAddSubOpt("-", a, b, scale)
}

func decimalAddSubOpt[A, B DecimalLike](op string, a TypedExpr[A], b TypedExpr[B], scale []uint8) Expr[cktype.Nullable[cktype.Decimal]] {
	if len(scale) > 1 {
		return FromAST[cktype.Nullable[cktype.Decimal]](ast.ErrExpr{
			Err: fmt.Errorf("expr: decimal %q accepts at most one scale argument, got %d", op, len(scale)),
		}, chtype.TypeDesc{})
	}
	prec := max(decimalPrecision(a.TypeDesc()), decimalPrecision(b.TypeDesc()))
	if prec == 0 {
		prec = 38
	}
	natScale := max(decimalScale(a.TypeDesc()), decimalScale(b.TypeDesc()))
	targetScale := natScale
	explicitScale := len(scale) == 1
	if explicitScale {
		targetScale = scale[0]
	}
	base, err := decimalDesc(prec, targetScale)
	if err != nil {
		return FromAST[cktype.Nullable[cktype.Decimal]](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	d := ast.WrapNullableDesc(base)
	bin := ast.BinaryExpr{Left: a.ExprAST(), Op: op, Right: b.ExprAST(), Type: d, Parens: true}
	if explicitScale && targetScale != natScale {
		return FromAST[cktype.Nullable[cktype.Decimal]](ast.CastExpr{Inner: bin, Target: d}, d)
	}
	return FromAST[cktype.Nullable[cktype.Decimal]](bin, d)
}

func MultiplyDecimal(a, b TypedExpr[cktype.Decimal], scale uint8) Expr[cktype.Decimal] {
	prec := max(decimalPrecision(a.TypeDesc()), decimalPrecision(b.TypeDesc()))
	d, err := decimalDesc(prec, scale)
	if err != nil {
		return FromAST[cktype.Decimal](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	return FromAST[cktype.Decimal](ast.FuncExpr{
		Name: "multiplyDecimal",
		Args: []ast.Expr{a.ExprAST(), b.ExprAST(), ast.LiteralExpr{Type: uint8Desc, Value: scale}},
		Type: d,
	}, d)
}

// MultiplyDecimalOpt multiplies Decimal or Nullable[Decimal] operands returning Nullable[Decimal].
func MultiplyDecimalOpt[A, B DecimalLike](a TypedExpr[A], b TypedExpr[B], scale uint8) Expr[cktype.Nullable[cktype.Decimal]] {
	prec := max(decimalPrecision(a.TypeDesc()), decimalPrecision(b.TypeDesc()))
	base, err := decimalDesc(prec, scale)
	if err != nil {
		return FromAST[cktype.Nullable[cktype.Decimal]](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	d := ast.WrapNullableDesc(base)
	return FromAST[cktype.Nullable[cktype.Decimal]](ast.FuncExpr{
		Name: "multiplyDecimal",
		Args: []ast.Expr{a.ExprAST(), b.ExprAST(), ast.LiteralExpr{Type: uint8Desc, Value: scale}},
		Type: d,
	}, d)
}

func DivideDecimal(a, b TypedExpr[cktype.Decimal], scale uint8) Expr[cktype.Decimal] {
	prec := max(decimalPrecision(a.TypeDesc()), decimalPrecision(b.TypeDesc()))
	d, err := decimalDesc(prec, scale)
	if err != nil {
		return FromAST[cktype.Decimal](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	return FromAST[cktype.Decimal](ast.FuncExpr{
		Name: "divideDecimal",
		Args: []ast.Expr{a.ExprAST(), b.ExprAST(), ast.LiteralExpr{Type: uint8Desc, Value: scale}},
		Type: d,
	}, d)
}

// DivideDecimalOpt accepts Decimal or 2-state Nullable[Decimal] operands (e.g., NullIf(denom, 0))
// and guards against ClickHouse vectorized division-by-zero / NULL denominator crashes (Code 153).
func DivideDecimalOpt[A, B DecimalLike](a TypedExpr[A], b TypedExpr[B], scale uint8) Expr[cktype.Nullable[cktype.Decimal]] {
	return SafeDivideDecimal(a, b, scale)
}

// SafeDivideDecimal guards against ClickHouse vectorized division-by-zero (Code 153)
// by emitting `if(ifNull(b = 0, 1), NULL, divideDecimal(a, if(ifNull(b = 0, 1), 1, assumeNotNull(b)), scale))`.
// Accepts both Decimal and Nullable[Decimal] operands and returns SQL NULL when b is 0 or NULL.
func SafeDivideDecimal[A, B DecimalLike](a TypedExpr[A], b TypedExpr[B], scale uint8) Expr[cktype.Nullable[cktype.Decimal]] {
	prec := max(decimalPrecision(a.TypeDesc()), decimalPrecision(b.TypeDesc()))
	base, err := decimalDesc(prec, scale)
	if err != nil {
		return FromAST[cktype.Nullable[cktype.Decimal]](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	bNode := b.ExprAST()
	isZeroOrNull := ast.FuncExpr{
		Name: "ifNull",
		Args: []ast.Expr{
			ast.BinaryExpr{Left: bNode, Op: "=", Right: ast.LiteralExpr{Type: uint8Desc, Value: uint8(0)}, Type: boolDesc},
			ast.LiteralExpr{Type: uint8Desc, Value: uint8(1)},
		},
		Type:        uint8Desc,
		NullBarrier: true,
	}
	safeDenom := ast.FuncExpr{
		Name: "if",
		Args: []ast.Expr{
			isZeroOrNull,
			ast.LiteralExpr{Type: uint8Desc, Value: uint8(1)},
			ast.FuncExpr{Name: "assumeNotNull", Args: []ast.Expr{bNode}, Type: chtype.UnwrapValueType(b.TypeDesc())},
		},
		Type: chtype.UnwrapValueType(b.TypeDesc()),
	}
	d := ast.WrapNullableDesc(base)
	divNode := ast.FuncExpr{
		Name: "divideDecimal",
		Args: []ast.Expr{a.ExprAST(), safeDenom, ast.LiteralExpr{Type: uint8Desc, Value: scale}},
		Type: d,
	}
	return FromAST[cktype.Nullable[cktype.Decimal]](ast.FuncExpr{
		Name: "if",
		Args: []ast.Expr{
			isZeroOrNull,
			ast.RawTokenExpr{Token: "NULL", Type: d},
			divNode,
		},
		Type: d,
	}, d)
}

func ToDecimal128(ex AnyExpr, scale uint8) Expr[cktype.Decimal] {
	d, err := chtype.Parse(fmt.Sprintf("Decimal128(%d)", scale))
	if err != nil {
		return FromAST[cktype.Decimal](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	return FromAST[cktype.Decimal](ast.FuncExpr{
		Name: "toDecimal128",
		Args: []ast.Expr{ex.ExprAST(), ast.LiteralExpr{Type: uint8Desc, Value: scale}},
		Type: d,
	}, d)
}

func ToDecimal256(ex AnyExpr, scale uint8) Expr[cktype.Decimal] {
	d, err := chtype.Parse(fmt.Sprintf("Decimal256(%d)", scale))
	if err != nil {
		return FromAST[cktype.Decimal](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	return FromAST[cktype.Decimal](ast.FuncExpr{
		Name: "toDecimal256",
		Args: []ast.Expr{ex.ExprAST(), ast.LiteralExpr{Type: uint8Desc, Value: scale}},
		Type: d,
	}, d)
}

// NullIf emits `nullIf(ex, val)` returning 2-state Expr[cktype.Nullable[T]].
func NullIf[T any](ex TypedExpr[T], val T) Expr[cktype.Nullable[T]] {
	d := ast.WrapNullableDesc(ex.TypeDesc())
	return FromAST[cktype.Nullable[T]](ast.FuncExpr{
		Name: "nullIf",
		Args: []ast.Expr{ex.ExprAST(), ast.ParamExpr{Type: ex.TypeDesc(), Value: val}},
		Type: d,
	}, d)
}

// NullIfExpr emits `nullIf(a, b)` returning 2-state Expr[cktype.Nullable[T]].
func NullIfExpr[T any](a, b TypedExpr[T]) Expr[cktype.Nullable[T]] {
	d := ast.WrapNullableDesc(a.TypeDesc())
	return FromAST[cktype.Nullable[T]](ast.FuncExpr{
		Name: "nullIf",
		Args: []ast.Expr{a.ExprAST(), b.ExprAST()},
		Type: d,
	}, d)
}

// Native ClickHouse JSON path extraction (constrained to JSONDoc).

// JSONPath extracts a typed dynamic subcolumn from a JSON column using explicit
// variadic segments, disambiguating nested objects from flat dotted OTel keys:
//
//	expr.JSONPath(payload, schema.Int64(), "attributes", "http.response.status_code")
//	=> `payload`.`attributes`.`http.response.status_code`.:Int64
func JSONPath[U any](doc TypedExpr[cktype.JSONDoc], typ cktype.Type[U], segments ...string) Expr[cktype.Nullable[U]] {
	td, err := parseTypeDesc(typ)
	if err != nil {
		return FromAST[cktype.Nullable[U]](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	nd := ast.WrapNullableDesc(td)
	return FromAST[cktype.Nullable[U]](ast.JSONSubcolExpr{
		Target:     doc.ExprAST(),
		Segments:   append([]string(nil), segments...),
		TargetType: td,
	}, nd)
}

// JSONSubobject extracts a nested subobject (`doc.^`seg1`.`seg2``) as JSONDoc.
func JSONSubobject(doc TypedExpr[cktype.JSONDoc], segments ...string) Expr[cktype.JSONDoc] {
	return FromAST[cktype.JSONDoc](ast.JSONSubcolExpr{
		Target:    doc.ExprAST(),
		Segments:  append([]string(nil), segments...),
		Subobject: true,
	}, jsonDesc)
}

// ExtractType extracts a typed member from Dynamic or Variant (`col.String` / ``col.`Array(Int64)` ``).
func ExtractType[D DynamicLike, U any](col TypedExpr[D], typ cktype.Type[U]) Expr[cktype.Nullable[U]] {
	td, err := parseTypeDesc(typ)
	if err != nil {
		return FromAST[cktype.Nullable[U]](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	nd := ast.WrapNullableDesc(td)
	return FromAST[cktype.Nullable[U]](ast.DynamicExtractExpr{
		Target:     col.ExprAST(),
		TargetType: td,
	}, nd)
}

// Temporal functions (constrained to Temporal).

func AddInterval[T Temporal](ts TypedExpr[T], iv cktype.Interval) Expr[T] {
	if !iv.Unit().Valid() {
		return FromAST[T](ast.ErrExpr{Err: fmt.Errorf("expr.AddInterval: invalid interval unit %v", iv.Unit()), Type: ts.TypeDesc()}, ts.TypeDesc())
	}
	return FromAST[T](ast.BinaryExpr{
		Left:   ts.ExprAST(),
		Op:     "+",
		Right:  ast.IntervalExpr{Value: iv.Int64(), Unit: iv.Unit()},
		Type:   ts.TypeDesc(),
		Parens: true,
	}, ts.TypeDesc())
}

func SubInterval[T Temporal](ts TypedExpr[T], iv cktype.Interval) Expr[T] {
	if !iv.Unit().Valid() {
		return FromAST[T](ast.ErrExpr{Err: fmt.Errorf("expr.SubInterval: invalid interval unit %v", iv.Unit()), Type: ts.TypeDesc()}, ts.TypeDesc())
	}
	return FromAST[T](ast.BinaryExpr{
		Left:   ts.ExprAST(),
		Op:     "-",
		Right:  ast.IntervalExpr{Value: iv.Int64(), Unit: iv.Unit()},
		Type:   ts.TypeDesc(),
		Parens: true,
	}, ts.TypeDesc())
}

func ToDate[T Temporal](ts TypedExpr[T]) Expr[cktype.Date] {
	return FromAST[cktype.Date](ast.FuncExpr{Name: "toDate", Args: []ast.Expr{ts.ExprAST()}, Type: dateDesc}, dateDesc)
}

func parseDateTimeDesc(tz []string) (chtype.TypeDesc, error) {
	if len(tz) > 1 {
		return chtype.TypeDesc{}, fmt.Errorf("expr: DateTime accepts at most one timezone argument, got %d", len(tz))
	}
	if len(tz) == 1 && tz[0] != "" {
		return chtype.Parse("DateTime(" + chtype.QuoteTypeLiteral(tz[0]) + ")")
	}
	return chtype.Parse("DateTime")
}

func parseDateTime64Desc(prec uint8, tz []string) (chtype.TypeDesc, error) {
	if prec > 9 {
		return chtype.TypeDesc{}, fmt.Errorf("expr: invalid DateTime64 precision %d (must be 0..9)", prec)
	}
	if len(tz) > 1 {
		return chtype.TypeDesc{}, fmt.Errorf("expr: DateTime64 accepts at most one timezone argument, got %d", len(tz))
	}
	if len(tz) == 1 && tz[0] != "" {
		return chtype.Parse(fmt.Sprintf("DateTime64(%d, %s)", prec, chtype.QuoteTypeLiteral(tz[0])))
	}
	return chtype.Parse(fmt.Sprintf("DateTime64(%d)", prec))
}

func ToDateTime[T Temporal](ts TypedExpr[T], tz ...string) Expr[time.Time] {
	d, err := parseDateTimeDesc(tz)
	if err != nil {
		return FromAST[time.Time](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	args := []ast.Expr{ts.ExprAST()}
	if len(tz) == 1 && tz[0] != "" {
		args = append(args, ast.LiteralExpr{Type: stringDesc, Value: tz[0]})
	}
	return FromAST[time.Time](ast.FuncExpr{Name: "toDateTime", Args: args, Type: d}, d)
}

// ToDateTime64 emits `toDateTime64(ts, prec[, 'tz'])`, preserving sub-second precision.
func ToDateTime64[T Temporal](ts TypedExpr[T], prec uint8, tz ...string) Expr[time.Time] {
	d, err := parseDateTime64Desc(prec, tz)
	if err != nil {
		return FromAST[time.Time](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	args := []ast.Expr{ts.ExprAST(), ast.LiteralExpr{Type: uint8Desc, Value: prec}}
	if len(tz) == 1 && tz[0] != "" {
		args = append(args, ast.LiteralExpr{Type: stringDesc, Value: tz[0]})
	}
	return FromAST[time.Time](ast.FuncExpr{Name: "toDateTime64", Args: args, Type: d}, d)
}

// ToYYYYMM emits ClickHouse `toYYYYMM(ts)` returning UInt32.
func ToYYYYMM[T Temporal](ts TypedExpr[T]) Expr[uint32] {
	return FromAST[uint32](ast.FuncExpr{Name: "toYYYYMM", Args: []ast.Expr{ts.ExprAST()}, Type: uint32Desc}, uint32Desc)
}

// IntervalOpt configures optional origin and timezone arguments on ToStartOfInterval.
type IntervalOpt func(*intervalCfg)

type intervalCfg struct {
	origin     ast.Expr
	originTime *time.Time
	tz         string
}

// Origin sets an explicit origin expression on toStartOfInterval(ts, INTERVAL ..., origin[, tz]).
func Origin(ex AnyExpr) IntervalOpt {
	return func(c *intervalCfg) {
		c.origin = ex.ExprAST()
		c.originTime = nil
	}
}

// OriginTime sets an explicit time.Time origin parameter bound with ts's temporal TypeDesc.
func OriginTime(t time.Time) IntervalOpt {
	return func(c *intervalCfg) {
		tc := t
		c.originTime = &tc
		c.origin = nil
	}
}

// IntervalTZ sets an explicit timezone string on toStartOfInterval.
func IntervalTZ(tz string) IntervalOpt { return func(c *intervalCfg) { c.tz = tz } }

func ToStartOfInterval[T Temporal](ts TypedExpr[T], iv cktype.Interval, opts ...IntervalOpt) Expr[T] {
	if !iv.Unit().Valid() {
		return FromAST[T](ast.ErrExpr{Err: fmt.Errorf("expr.ToStartOfInterval: invalid interval unit %v", iv.Unit()), Type: ts.TypeDesc()}, ts.TypeDesc())
	}
	cfg := &intervalCfg{}
	for _, opt := range opts {
		if opt != nil {
			opt(cfg)
		}
	}
	args := []ast.Expr{ts.ExprAST(), ast.IntervalExpr{Value: iv.Int64(), Unit: iv.Unit()}}
	if cfg.originTime != nil {
		originDesc := chtype.UnwrapValueType(ts.TypeDesc())
		if !originDesc.Valid() {
			originDesc = chtype.MustParse("DateTime64(3, 'UTC')")
		}
		args = append(args, ast.ParamExpr{Type: originDesc, Value: *cfg.originTime})
	} else if cfg.origin != nil {
		args = append(args, cfg.origin)
	}
	outDesc := ts.TypeDesc()
	if cfg.tz != "" {
		args = append(args, ast.LiteralExpr{Type: stringDesc, Value: cfg.tz})
		updated, err := withTimezoneDesc(outDesc, cfg.tz)
		if err != nil {
			return FromAST[T](ast.ErrExpr{Err: err, Type: outDesc}, outDesc)
		}
		outDesc = updated
	}
	return FromAST[T](ast.FuncExpr{Name: "toStartOfInterval", Args: args, Type: outDesc}, outDesc)
}

func withTimezoneDesc(d chtype.TypeDesc, tz string) (chtype.TypeDesc, error) {
	if tz == "" || !d.Valid() {
		return d, nil
	}
	inner := chtype.UnwrapValueType(d)
	var base chtype.TypeDesc
	var err error
	switch inner.Kind() {
	case chtype.DateTime, chtype.DateTime32:
		base, err = parseDateTimeDesc([]string{tz})
	case chtype.DateTime64:
		base, err = parseDateTime64Desc(inner.Precision(), []string{tz})
	default:
		return d, nil
	}
	if err != nil {
		return chtype.TypeDesc{}, err
	}
	if chtype.IsNullable(d) {
		return chtype.Parse("Nullable(" + base.Format() + ")")
	}
	return base, nil
}

// ToStartOfFiveMinutes emits ClickHouse `toStartOfFiveMinutes(ts)`.
func ToStartOfFiveMinutes[T Temporal](ts TypedExpr[T]) Expr[time.Time] {
	var tz []string
	if t := chtype.UnwrapValueType(ts.TypeDesc()).Timezone(); t != "" {
		tz = []string{t}
	}
	d, err := parseDateTimeDesc(tz)
	if err != nil {
		return FromAST[time.Time](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	return FromAST[time.Time](ast.FuncExpr{
		Name: "toStartOfFiveMinutes",
		Args: []ast.Expr{ts.ExprAST()},
		Type: d,
	}, d)
}

var dateDiffUnits = map[string]string{
	"nanosecond":  "nanosecond",
	"microsecond": "microsecond",
	"millisecond": "millisecond",
	"second":      "second",
	"minute":      "minute",
	"hour":        "hour",
	"day":         "day",
	"week":        "week",
	"month":       "month",
	"quarter":     "quarter",
	"year":        "year",
}

// DateDiff emits ClickHouse `dateDiff('unit', start, end[, 'tz'])` returning Int64.
func DateDiff[A, B Temporal](unit string, start TypedExpr[A], end TypedExpr[B], tz ...string) Expr[int64] {
	canon, ok := dateDiffUnits[strings.ToLower(strings.TrimSpace(unit))]
	if !ok {
		return FromAST[int64](ast.ErrExpr{
			Err:  fmt.Errorf("expr.DateDiff: unsupported unit %q", unit),
			Type: int64Desc,
		}, int64Desc)
	}
	if len(tz) > 1 {
		return FromAST[int64](ast.ErrExpr{
			Err:  fmt.Errorf("expr.DateDiff: accepts at most one timezone argument, got %d", len(tz)),
			Type: int64Desc,
		}, int64Desc)
	}
	args := []ast.Expr{
		ast.LiteralExpr{Type: stringDesc, Value: canon},
		start.ExprAST(),
		end.ExprAST(),
	}
	if len(tz) == 1 && tz[0] != "" {
		args = append(args, ast.LiteralExpr{Type: stringDesc, Value: tz[0]})
	}
	return FromAST[int64](ast.FuncExpr{Name: "dateDiff", Args: args, Type: int64Desc}, int64Desc)
}

func Now(tz ...string) Expr[time.Time] {
	d, err := parseDateTimeDesc(tz)
	if err != nil {
		return FromAST[time.Time](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	var args []ast.Expr
	if len(tz) == 1 && tz[0] != "" {
		args = append(args, ast.LiteralExpr{Type: stringDesc, Value: tz[0]})
	}
	return FromAST[time.Time](ast.FuncExpr{Name: "now", Args: args, Type: d}, d)
}

// Now64 emits `now64(prec[, 'tz'])` returning sub-second DateTime64.
func Now64(prec uint8, tz ...string) Expr[time.Time] {
	d, err := parseDateTime64Desc(prec, tz)
	if err != nil {
		return FromAST[time.Time](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	args := []ast.Expr{ast.LiteralExpr{Type: uint8Desc, Value: prec}}
	if len(tz) == 1 && tz[0] != "" {
		args = append(args, ast.LiteralExpr{Type: stringDesc, Value: tz[0]})
	}
	return FromAST[time.Time](ast.FuncExpr{Name: "now64", Args: args, Type: d}, d)
}

// Outer-join & Nullable null-barrier helpers (uniform bare=value, *Expr=expression polarity).

// IfNull emits `ifNull(col, fallback)` and acts as a 1-call outer-join NullBarrier.
func IfNull[T any](col TypedExpr[T], fallback T) Expr[T] {
	return FromAST[T](ast.FuncExpr{
		Name:        "ifNull",
		Args:        []ast.Expr{col.ExprAST(), ast.ParamExpr{Type: col.TypeDesc(), Value: fallback}},
		Type:        col.TypeDesc(),
		NullBarrier: true,
	}, col.TypeDesc())
}

// IfNullExpr emits `ifNull(col, fbExpr)` and acts as a 1-call outer-join NullBarrier.
func IfNullExpr[T any](col, fbExpr TypedExpr[T]) Expr[T] {
	return FromAST[T](ast.FuncExpr{
		Name:        "ifNull",
		Args:        []ast.Expr{col.ExprAST(), fbExpr.ExprAST()},
		Type:        col.TypeDesc(),
		NullBarrier: true,
	}, col.TypeDesc())
}

// IfNullOpt unwraps a 2-state Nullable[T] expression with a concrete Go fallback value.
func IfNullOpt[T any](opt TypedExpr[cktype.Nullable[T]], fallback T) Expr[T] {
	innerDesc := chtype.UnwrapValueType(opt.TypeDesc())
	return FromAST[T](ast.FuncExpr{
		Name:        "ifNull",
		Args:        []ast.Expr{opt.ExprAST(), ast.ParamExpr{Type: innerDesc, Value: fallback}},
		Type:        innerDesc,
		NullBarrier: true,
	}, innerDesc)
}

// IfNullOptExpr unwraps a 2-state Nullable[T] expression with a concrete fallback expression.
func IfNullOptExpr[T any](opt TypedExpr[cktype.Nullable[T]], fbExpr TypedExpr[T]) Expr[T] {
	return FromAST[T](ast.FuncExpr{
		Name:        "ifNull",
		Args:        []ast.Expr{opt.ExprAST(), fbExpr.ExprAST()},
		Type:        fbExpr.TypeDesc(),
		NullBarrier: true,
	}, fbExpr.TypeDesc())
}

// Nullable lifts a non-nullable outer-join column to 2-state Expr[cktype.Nullable[T]]
// and marks it explicitly handled for full-tree outer-join nullability validation.
func Nullable[T any](col TypedExpr[T]) Expr[cktype.Nullable[T]] {
	nd := ast.WrapNullableDesc(col.TypeDesc())
	return FromAST[cktype.Nullable[T]](ast.LiftedNullExpr{Inner: col.ExprAST(), Type: nd}, nd)
}

// Coalesce emits `coalesce(first, more...)` and acts as an outer-join NullBarrier.
func Coalesce[T any](first TypedExpr[T], more ...TypedExpr[T]) Expr[T] {
	args := make([]ast.Expr, 0, 1+len(more))
	args = append(args, first.ExprAST())
	for _, m := range more {
		args = append(args, m.ExprAST())
	}
	return FromAST[T](ast.FuncExpr{
		Name:        "coalesce",
		Args:        args,
		Type:        first.TypeDesc(),
		NullBarrier: true,
	}, first.TypeDesc())
}

// CoalesceOpt emits `coalesce(first, fallback)` unwrapping Nullable[T] -> T.
func CoalesceOpt[T any](first TypedExpr[cktype.Nullable[T]], fallback TypedExpr[T]) Expr[T] {
	return FromAST[T](ast.FuncExpr{
		Name:        "coalesce",
		Args:        []ast.Expr{first.ExprAST(), fallback.ExprAST()},
		Type:        fallback.TypeDesc(),
		NullBarrier: true,
	}, fallback.TypeDesc())
}

// String & ClickHouse native full-text search functions.

func Like(col TypedExpr[string], pattern string) Bool {
	return binaryBool(col.ExprAST(), "LIKE", ast.ParamExpr{Type: stringDesc, Value: pattern})
}

func ILike(col TypedExpr[string], pattern string) Bool {
	return binaryBool(col.ExprAST(), "ILIKE", ast.ParamExpr{Type: stringDesc, Value: pattern})
}

func LikeOpt(col TypedExpr[cktype.Nullable[string]], pattern string) Bool {
	return binaryBool(col.ExprAST(), "LIKE", ast.ParamExpr{Type: stringDesc, Value: pattern})
}

func ILikeOpt(col TypedExpr[cktype.Nullable[string]], pattern string) Bool {
	return binaryBool(col.ExprAST(), "ILIKE", ast.ParamExpr{Type: stringDesc, Value: pattern})
}

func StartsWith(col TypedExpr[string], prefix string) Bool {
	return Bool{node: ast.FuncExpr{
		Name: "startsWith",
		Args: []ast.Expr{col.ExprAST(), ast.ParamExpr{Type: stringDesc, Value: prefix}},
		Type: boolDesc,
	}}
}

func EndsWith(col TypedExpr[string], suffix string) Bool {
	return Bool{node: ast.FuncExpr{
		Name: "endsWith",
		Args: []ast.Expr{col.ExprAST(), ast.ParamExpr{Type: stringDesc, Value: suffix}},
		Type: boolDesc,
	}}
}

func Contains(col TypedExpr[string], needle string) Bool {
	posNode := ast.FuncExpr{
		Name: "position",
		Args: []ast.Expr{col.ExprAST(), ast.ParamExpr{Type: stringDesc, Value: needle}},
		Type: uint64Desc,
	}
	return binaryBool(posNode, ">", ast.LiteralExpr{Type: uint64Desc, Value: uint64(0)})
}

func Regexp(col TypedExpr[string], pattern string) Bool {
	return Bool{node: ast.FuncExpr{
		Name: "match",
		Args: []ast.Expr{col.ExprAST(), ast.ParamExpr{Type: stringDesc, Value: pattern}},
		Type: boolDesc,
	}}
}

func Upper(col TypedExpr[string]) Expr[string] {
	return FromAST[string](ast.FuncExpr{Name: "upper", Args: []ast.Expr{col.ExprAST()}, Type: stringDesc}, stringDesc)
}

func Lower(col TypedExpr[string]) Expr[string] {
	return FromAST[string](ast.FuncExpr{Name: "lower", Args: []ast.Expr{col.ExprAST()}, Type: stringDesc}, stringDesc)
}

func UpperOpt(col TypedExpr[cktype.Nullable[string]]) Expr[cktype.Nullable[string]] {
	d := ast.WrapNullableDesc(stringDesc)
	return FromAST[cktype.Nullable[string]](ast.FuncExpr{Name: "upper", Args: []ast.Expr{col.ExprAST()}, Type: d}, d)
}

func LowerOpt(col TypedExpr[cktype.Nullable[string]]) Expr[cktype.Nullable[string]] {
	d := ast.WrapNullableDesc(stringDesc)
	return FromAST[cktype.Nullable[string]](ast.FuncExpr{Name: "lower", Args: []ast.Expr{col.ExprAST()}, Type: d}, d)
}

func HasToken(col TypedExpr[string], token string) Bool {
	return Bool{node: ast.FuncExpr{
		Name: "hasToken",
		Args: []ast.Expr{col.ExprAST(), ast.ParamExpr{Type: stringDesc, Value: token}},
		Type: boolDesc,
	}}
}

func HasTokenCaseInsensitive(col TypedExpr[string], token string) Bool {
	return Bool{node: ast.FuncExpr{
		Name: "hasTokenCaseInsensitive",
		Args: []ast.Expr{col.ExprAST(), ast.ParamExpr{Type: stringDesc, Value: token}},
		Type: boolDesc,
	}}
}

func HasAnyTokens(col TypedExpr[string], tokens ...string) Bool {
	return Bool{node: ast.FuncExpr{
		Name: "hasAnyTokens",
		Args: []ast.Expr{col.ExprAST(), ast.ParamExpr{Type: arrStrDesc, Value: tokens}},
		Type: boolDesc,
	}}
}

func HasAllTokens(col TypedExpr[string], tokens ...string) Bool {
	return Bool{node: ast.FuncExpr{
		Name: "hasAllTokens",
		Args: []ast.Expr{col.ExprAST(), ast.ParamExpr{Type: arrStrDesc, Value: tokens}},
		Type: boolDesc,
	}}
}

func MultiSearchAnyCaseInsensitive(col TypedExpr[string], needles ...string) Bool {
	return Bool{node: ast.FuncExpr{
		Name: "multiSearchAnyCaseInsensitive",
		Args: []ast.Expr{col.ExprAST(), ast.ParamExpr{Type: arrStrDesc, Value: needles}},
		Type: boolDesc,
	}}
}

// Map functions.

func MapAt[K comparable, V any](m TypedExpr[map[K]V], key K) Expr[V] {
	keyDesc := stringDesc
	valDesc := stringDesc
	md := chtype.UnwrapValueType(m.TypeDesc())
	if k := md.Key(); k.Valid() {
		keyDesc = k
	}
	if v := md.Value(); v.Valid() {
		valDesc = v
	}
	return FromAST[V](ast.IndexExpr{
		Target: m.ExprAST(),
		Key:    ast.ParamExpr{Type: keyDesc, Value: key},
		Type:   valDesc,
	}, valDesc)
}

func MapContains[K comparable, V any](m TypedExpr[map[K]V], key K) Bool {
	keyDesc := stringDesc
	if k := chtype.UnwrapValueType(m.TypeDesc()).Key(); k.Valid() {
		keyDesc = k
	}
	return Bool{node: ast.FuncExpr{
		Name: "mapContains",
		Args: []ast.Expr{m.ExprAST(), ast.ParamExpr{Type: keyDesc, Value: key}},
		Type: boolDesc,
	}}
}

// Array functions (supporting parallel arrays on ArraySort and ArrayFold).

func Has[T any](arr TypedExpr[[]T], val T) Bool {
	elemDesc := stringDesc
	if el := chtype.UnwrapValueType(arr.TypeDesc()).Elem(); el.Valid() {
		elemDesc = el
	}
	return Bool{node: ast.FuncExpr{
		Name: "has",
		Args: []ast.Expr{arr.ExprAST(), ast.ParamExpr{Type: elemDesc, Value: val}},
		Type: boolDesc,
	}}
}

func HasExpr[T any](arr TypedExpr[[]T], elem TypedExpr[T]) Bool {
	return Bool{node: ast.FuncExpr{
		Name: "has",
		Args: []ast.Expr{arr.ExprAST(), elem.ExprAST()},
		Type: boolDesc,
	}}
}

func HasAny[T any](a, b TypedExpr[[]T]) Bool {
	return Bool{node: ast.FuncExpr{
		Name: "hasAny",
		Args: []ast.Expr{a.ExprAST(), b.ExprAST()},
		Type: boolDesc,
	}}
}

func HasAll[T any](a, b TypedExpr[[]T]) Bool {
	return Bool{node: ast.FuncExpr{
		Name: "hasAll",
		Args: []ast.Expr{a.ExprAST(), b.ExprAST()},
		Type: boolDesc,
	}}
}

func ArraySort[T any](fn Lambda, primary TypedExpr[[]T], parallel ...AnyExpr) Expr[[]T] {
	return arraySortFunc("arraySort", fn, primary, parallel)
}

func ArrayReverseSort[T any](fn Lambda, primary TypedExpr[[]T], parallel ...AnyExpr) Expr[[]T] {
	return arraySortFunc("arrayReverseSort", fn, primary, parallel)
}

func arraySortFunc[T any](name string, fn Lambda, primary TypedExpr[[]T], parallel []AnyExpr) Expr[[]T] {
	if fn.ExprAST() == nil {
		return FromAST[[]T](ast.ErrExpr{Err: fmt.Errorf("expr.%s: lambda is empty", name), Type: primary.TypeDesc()}, primary.TypeDesc())
	}
	args := make([]ast.Expr, 0, 2+len(parallel))
	args = append(args, fn.LambdaAST(), primary.ExprAST())
	for i, p := range parallel {
		if p == nil || p.ExprAST() == nil {
			return FromAST[[]T](ast.ErrExpr{Err: fmt.Errorf("expr.%s: parallel array %d is nil or omitted", name, i), Type: primary.TypeDesc()}, primary.TypeDesc())
		}
		args = append(args, p.ExprAST())
	}
	return FromAST[[]T](ast.FuncExpr{Name: name, Args: args, Type: primary.TypeDesc()}, primary.TypeDesc())
}

func ArrayMap[T any](fn Lambda, elemType cktype.Type[T], arrays ...AnyExpr) Expr[[]T] {
	ed, err := parseTypeDesc(elemType)
	if err != nil {
		return FromAST[[]T](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	arrDesc := arrayOfDesc(ed)
	if !arrDesc.Valid() {
		return FromAST[[]T](ast.ErrExpr{Err: fmt.Errorf("expr.ArrayMap: cannot construct Array(%s)", ed.Format())}, chtype.TypeDesc{})
	}
	if fn.ExprAST() == nil {
		return FromAST[[]T](ast.ErrExpr{Err: fmt.Errorf("expr.ArrayMap: lambda is empty"), Type: arrDesc}, arrDesc)
	}
	if len(arrays) == 0 {
		return FromAST[[]T](ast.ErrExpr{Err: fmt.Errorf("expr.ArrayMap: at least one array is required"), Type: arrDesc}, arrDesc)
	}
	args := make([]ast.Expr, 0, 1+len(arrays))
	args = append(args, fn.LambdaAST())
	for i, a := range arrays {
		if a == nil || a.ExprAST() == nil {
			return FromAST[[]T](ast.ErrExpr{Err: fmt.Errorf("expr.ArrayMap: array %d is nil or omitted", i), Type: arrDesc}, arrDesc)
		}
		args = append(args, a.ExprAST())
	}
	return FromAST[[]T](ast.FuncExpr{Name: "arrayMap", Args: args, Type: arrDesc}, arrDesc)
}

func ArrayFilter[T any](fn Lambda, arr TypedExpr[[]T]) Expr[[]T] {
	if fn.ExprAST() == nil {
		return FromAST[[]T](ast.ErrExpr{Err: fmt.Errorf("expr.ArrayFilter: lambda is empty"), Type: arr.TypeDesc()}, arr.TypeDesc())
	}
	return FromAST[[]T](ast.FuncExpr{
		Name: "arrayFilter",
		Args: []ast.Expr{fn.LambdaAST(), arr.ExprAST()},
		Type: arr.TypeDesc(),
	}, arr.TypeDesc())
}

func ArrayFold[Acc any](fn Lambda, init TypedExpr[Acc], arrs ...AnyExpr) Expr[Acc] {
	if fn.ExprAST() == nil {
		return FromAST[Acc](ast.ErrExpr{Err: fmt.Errorf("expr.ArrayFold: lambda is empty"), Type: init.TypeDesc()}, init.TypeDesc())
	}
	args := make([]ast.Expr, 0, 2+len(arrs))
	args = append(args, fn.LambdaAST())
	for i, a := range arrs {
		if a == nil || a.ExprAST() == nil {
			return FromAST[Acc](ast.ErrExpr{Err: fmt.Errorf("expr.ArrayFold: array %d is nil or omitted", i), Type: init.TypeDesc()}, init.TypeDesc())
		}
		args = append(args, a.ExprAST())
	}
	initNode := init.ExprAST()
	if lit, ok := initNode.(ast.LiteralExpr); ok {
		switch chtype.UnwrapValueType(lit.Type).Kind() {
		case chtype.Int8, chtype.Int16, chtype.Int32, chtype.Int64,
			chtype.UInt8, chtype.UInt16, chtype.UInt32, chtype.UInt64:
			initNode = ast.CastExpr{Inner: lit, Target: lit.Type}
		}
	}
	args = append(args, initNode)
	return FromAST[Acc](ast.FuncExpr{Name: "arrayFold", Args: args, Type: init.TypeDesc()}, init.TypeDesc())
}

func ArrayConcat[T any](arrs ...TypedExpr[[]T]) Expr[[]T] {
	args := make([]ast.Expr, len(arrs))
	var d chtype.TypeDesc
	for i, a := range arrs {
		args[i] = a.ExprAST()
		if i == 0 {
			d = a.TypeDesc()
		}
	}
	return FromAST[[]T](ast.FuncExpr{Name: "arrayConcat", Args: args, Type: d}, d)
}

func ArrayIntersect[T any](arrays ...TypedExpr[[]T]) Expr[[]T] {
	if len(arrays) == 0 {
		return FromAST[[]T](ast.ErrExpr{Err: fmt.Errorf("expr.ArrayIntersect: at least one array is required")}, chtype.TypeDesc{})
	}
	d := arrays[0].TypeDesc()
	args := make([]ast.Expr, len(arrays))
	for i, a := range arrays {
		if a == nil || a.ExprAST() == nil {
			return FromAST[[]T](ast.ErrExpr{Err: fmt.Errorf("expr.ArrayIntersect: array %d is nil or omitted", i), Type: d}, d)
		}
		args[i] = a.ExprAST()
	}
	return FromAST[[]T](ast.FuncExpr{Name: "arrayIntersect", Args: args, Type: d}, d)
}

func ArrayDistinct[T any](arr TypedExpr[[]T]) Expr[[]T] {
	return FromAST[[]T](ast.FuncExpr{Name: "arrayDistinct", Args: []ast.Expr{arr.ExprAST()}, Type: arr.TypeDesc()}, arr.TypeDesc())
}

func ArrayAt[T any, I Integer](arr TypedExpr[[]T], idx TypedExpr[I]) Expr[T] {
	elemDesc := chtype.UnwrapValueType(arr.TypeDesc()).Elem()
	return FromAST[T](ast.FuncExpr{
		Name: "arrayElement",
		Args: []ast.Expr{arr.ExprAST(), idx.ExprAST()},
		Type: elemDesc,
	}, elemDesc)
}

// Tuple helpers.

// TupleElement extracts a 1-based positional element from a ClickHouse Tuple (`tupleElement(tup, idx)`).
func TupleElement[T any](tup AnyExpr, index int, typ cktype.Type[T]) Expr[T] {
	d, err := parseTypeDesc(typ)
	if err != nil {
		return FromAST[T](ast.ErrExpr{Err: err}, d)
	}
	if tup == nil || tup.ExprAST() == nil {
		return FromAST[T](ast.ErrExpr{Err: fmt.Errorf("expr.TupleElement: tuple expression is nil or omitted"), Type: d}, d)
	}
	if index < 1 {
		return FromAST[T](ast.ErrExpr{Err: fmt.Errorf("expr.TupleElement: index %d must be >= 1", index), Type: d}, d)
	}
	return FromAST[T](ast.FuncExpr{
		Name: "tupleElement",
		Args: []ast.Expr{tup.ExprAST(), ast.LiteralExpr{Type: uint64Desc, Value: uint64(index)}},
		Type: d,
	}, d)
}

// TupleField extracts a named element from a ClickHouse Tuple (`tupleElement(tup, 'field')`).
func TupleField[T any](tup AnyExpr, field string, typ cktype.Type[T]) Expr[T] {
	d, err := parseTypeDesc(typ)
	if err != nil {
		return FromAST[T](ast.ErrExpr{Err: err}, d)
	}
	if tup == nil || tup.ExprAST() == nil {
		return FromAST[T](ast.ErrExpr{Err: fmt.Errorf("expr.TupleField: tuple expression is nil or omitted"), Type: d}, d)
	}
	if field == "" {
		return FromAST[T](ast.ErrExpr{Err: fmt.Errorf("expr.TupleField: field name must not be empty"), Type: d}, d)
	}
	return FromAST[T](ast.FuncExpr{
		Name: "tupleElement",
		Args: []ast.Expr{tup.ExprAST(), ast.LiteralExpr{Type: stringDesc, Value: field}},
		Type: d,
	}, d)
}

// Geo functions.

// PointInPolygon emits ClickHouse `pointInPolygon(pt, poly)`.
func PointInPolygon(pt TypedExpr[cktype.Point], poly AnyExpr) Bool {
	if pt == nil || pt.ExprAST() == nil || poly == nil || poly.ExprAST() == nil {
		return Bool{node: ast.ErrExpr{Err: fmt.Errorf("expr.PointInPolygon: point and polygon expressions are required"), Type: boolDesc}}
	}
	return Bool{node: ast.FuncExpr{
		Name: "pointInPolygon",
		Args: []ast.Expr{pt.ExprAST(), poly.ExprAST()},
		Type: boolDesc,
	}}
}

// GeoDistance emits ClickHouse `geoDistance(lon1, lat1, lon2, lat2)` returning distance in meters.
func GeoDistance(lon1, lat1, lon2, lat2 TypedExpr[float64]) Expr[float64] {
	return FromAST[float64](ast.FuncExpr{
		Name: "geoDistance",
		Args: []ast.Expr{lon1.ExprAST(), lat1.ExprAST(), lon2.ExprAST(), lat2.ExprAST()},
		Type: float64Desc,
	}, float64Desc)
}

// GreatCircleDistance emits ClickHouse `greatCircleDistance(lon1, lat1, lon2, lat2)` returning distance in meters.
func GreatCircleDistance(lon1, lat1, lon2, lat2 TypedExpr[float64]) Expr[float64] {
	return FromAST[float64](ast.FuncExpr{
		Name: "greatCircleDistance",
		Args: []ast.Expr{lon1.ExprAST(), lat1.ExprAST(), lon2.ExprAST(), lat2.ExprAST()},
		Type: float64Desc,
	}, float64Desc)
}

// IP address functions.

// IsIPAddressInRange emits ClickHouse `isIPAddressInRange(addr, cidr)`, automatically converting
// IPv4/IPv6 columns via IPv4NumToString/IPv6NumToString because ClickHouse requires a String address.
func IsIPAddressInRange(ip AnyExpr, cidr string) Bool {
	if ip == nil || ip.ExprAST() == nil {
		return Bool{node: ast.ErrExpr{Err: fmt.Errorf("expr.IsIPAddressInRange: ip expression is nil or omitted"), Type: boolDesc}}
	}
	var addrExpr ast.Expr
	switch k := chtype.UnwrapValueType(ip.TypeDesc()).Kind(); k {
	case chtype.IPv4:
		addrExpr = ast.FuncExpr{Name: "IPv4NumToString", Args: []ast.Expr{ip.ExprAST()}, Type: stringDesc}
	case chtype.IPv6:
		addrExpr = ast.FuncExpr{Name: "IPv6NumToString", Args: []ast.Expr{ip.ExprAST()}, Type: stringDesc}
	case chtype.String, chtype.FixedString:
		addrExpr = ip.ExprAST()
	default:
		return Bool{node: ast.ErrExpr{
			Err:  fmt.Errorf("expr.IsIPAddressInRange: expected IPv4, IPv6, or String column, got %s", ip.TypeDesc().Format()),
			Type: boolDesc,
		}}
	}
	return Bool{node: ast.FuncExpr{
		Name: "isIPAddressInRange",
		Args: []ast.Expr{addrExpr, ast.ParamExpr{Type: stringDesc, Value: cidr}},
		Type: boolDesc,
	}}
}

func IPv4NumToString(ip TypedExpr[netip.Addr]) Expr[string] {
	return FromAST[string](ast.FuncExpr{Name: "IPv4NumToString", Args: []ast.Expr{ip.ExprAST()}, Type: stringDesc}, stringDesc)
}

func IPv6NumToString(ip TypedExpr[netip.Addr]) Expr[string] {
	return FromAST[string](ast.FuncExpr{Name: "IPv6NumToString", Args: []ast.Expr{ip.ExprAST()}, Type: stringDesc}, stringDesc)
}

func ToIPv4(s TypedExpr[string]) Expr[netip.Addr] {
	return FromAST[netip.Addr](ast.FuncExpr{Name: "toIPv4", Args: []ast.Expr{s.ExprAST()}, Type: ipv4Desc}, ipv4Desc)
}

func ToIPv6(s TypedExpr[string]) Expr[netip.Addr] {
	return FromAST[netip.Addr](ast.FuncExpr{Name: "toIPv6", Args: []ast.Expr{s.ExprAST()}, Type: ipv6Desc}, ipv6Desc)
}

// Vector search functions (Float32/Float64 arrays and ClickHouse QBit).

func floatDescs[V Float]() (elemDesc, arrDesc chtype.TypeDesc) {
	if chtype.GoScalarKind[V]() == chtype.Float32 {
		return float32Desc, arrF32Desc
	}
	return float64Desc, arrF64Desc
}

func arrayVectorFunc[V Float](name string, col TypedExpr[[]V], target []V) Expr[V] {
	elemDesc, arrDesc := floatDescs[V]()
	return FromAST[V](ast.FuncExpr{
		Name: name,
		Args: []ast.Expr{col.ExprAST(), ast.ParamExpr{Type: arrDesc, Value: target}},
		Type: elemDesc,
	}, elemDesc)
}

func transposedVectorFunc[E cktype.QBitElement, V Float](name string, col TypedExpr[cktype.QBit[E]], target []V, bits uint8) Expr[float64] {
	var zero cktype.QBit[E]
	maxBits := uint8(zero.ElementBits())
	if bits == 0 || bits > maxBits {
		return FromAST[float64](ast.ErrExpr{
			Err:  fmt.Errorf("expr.%s: bits %d out of range 1..%d", name, bits, maxBits),
			Type: float64Desc,
		}, float64Desc)
	}
	_, arrDesc := floatDescs[V]()
	return FromAST[float64](ast.FuncExpr{
		Name: name,
		Args: []ast.Expr{
			col.ExprAST(),
			ast.ParamExpr{Type: arrDesc, Value: target},
			ast.LiteralExpr{Type: uint8Desc, Value: bits},
		},
		Type: float64Desc,
	}, float64Desc)
}

func CosineDistance[V Float](col TypedExpr[[]V], target []V) Expr[V] {
	return arrayVectorFunc("cosineDistance", col, target)
}

func CosineDistanceTransposed[E cktype.QBitElement, V Float](col TypedExpr[cktype.QBit[E]], target []V, bits uint8) Expr[float64] {
	return transposedVectorFunc("cosineDistanceTransposed", col, target, bits)
}

func L2Distance[V Float](col TypedExpr[[]V], target []V) Expr[V] {
	return arrayVectorFunc("L2Distance", col, target)
}

func L2DistanceTransposed[E cktype.QBitElement, V Float](col TypedExpr[cktype.QBit[E]], target []V, bits uint8) Expr[float64] {
	return transposedVectorFunc("L2DistanceTransposed", col, target, bits)
}

func L1Distance[V Float](col TypedExpr[[]V], target []V) Expr[V] {
	return arrayVectorFunc("L1Distance", col, target)
}

func L2SquaredDistance[V Float](col TypedExpr[[]V], target []V) Expr[V] {
	return arrayVectorFunc("L2SquaredDistance", col, target)
}

func DotProduct[V Float](col TypedExpr[[]V], target []V) Expr[V] {
	return arrayVectorFunc("dotProduct", col, target)
}

// Grouping emits ClickHouse `grouping(col1, col2, ...)` for ROLLUP / CUBE / GROUPING SETS,
// referencing declared SELECT aliases so aliased grouping keys match GROUP BY.
func Grouping(cols ...AnyExpr) Expr[uint64] {
	args := make([]ast.Expr, len(cols))
	for i, c := range cols {
		if c == nil || c.ExprAST() == nil {
			return FromAST[uint64](ast.ErrExpr{
				Err:  fmt.Errorf("expr.Grouping: argument %d is nil or omitted", i),
				Type: uint64Desc,
			}, uint64Desc)
		}
		args[i] = c.ExprAST()
	}
	return FromAST[uint64](ast.FuncExpr{
		Name:               "grouping",
		Args:               args,
		Type:               uint64Desc,
		UseDeclaredAliases: true,
	}, uint64Desc)
}
