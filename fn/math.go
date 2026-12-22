package fn

import (
	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func roundCall[T any](name string, x ckom.AnyExpr, scale []any) ckom.Expr[T] {
	if len(scale) > 1 {
		return invalidExpr[T](name + " accepts at most one scale")
	}
	args := []ckom.AnyExpr{x}
	if len(scale) == 1 {
		n := integerExpr(scale[0], false)
		if n == nil {
			return invalidExpr[T](name + " scale must be an integer or expression")
		}
		args = append(args, n)
	}
	return ckom.FuncExpr[T](name, args...)
}

// Arithmetic functions.

func Plus[R any](a, b ckom.AnyExpr) ckom.Expr[R] { return ckom.FuncExpr[R]("plus", a, b) }
func Minus[R any](a, b ckom.AnyExpr) ckom.Expr[R] {
	return ckom.FuncExpr[R]("minus", a, b)
}
func Multiply[R any](a, b ckom.AnyExpr) ckom.Expr[R] {
	return ckom.FuncExpr[R]("multiply", a, b)
}

// Divide returns a Float64 quotient. ClickHouse divides Decimal operands into a
// Decimal, so that result is converted on the server.
func Divide(a, b ckom.AnyExpr) ckom.Expr[float64] {
	quotient := ckom.TypedFuncExpr[float64]("divide", ckom.Float64().TypeInfo(), a, b)
	if isDecimal(a) || isDecimal(b) {
		return ckom.TypedFuncExpr[float64]("toFloat64", ckom.Float64().TypeInfo(), quotient)
	}
	return quotient
}

func isDecimal(x ckom.AnyExpr) bool {
	typ, ok := ckom.ExprTypeInfo(x)
	return ok && typ.UnwrapValue().Kind() == "Decimal"
}
func DivideOrNull(a, b ckom.AnyExpr) ckom.NullableExpr[float64] {
	return ckom.TypedFuncExpr[cktype.Option[float64]]("divideOrNull", ckom.Nullable(ckom.Float64()).TypeInfo(), a, b)
}
func IntDiv[R any](a, b ckom.AnyExpr) ckom.Expr[R] {
	return ckom.FuncExpr[R]("intDiv", a, b)
}
func IntDivOrZero[R any](a, b ckom.AnyExpr) ckom.Expr[R] {
	return ckom.FuncExpr[R]("intDivOrZero", a, b)
}
func Modulo[R any](a, b ckom.AnyExpr) ckom.Expr[R] {
	return ckom.FuncExpr[R]("modulo", a, b)
}
func ModuloOrZero[R any](a, b ckom.AnyExpr) ckom.Expr[R] {
	return ckom.FuncExpr[R]("moduloOrZero", a, b)
}
func Negate[R any](x ckom.Expr[R]) ckom.Expr[R] { return ckom.FuncExpr[R]("negate", x) }
func Abs[R any](x ckom.Expr[R]) ckom.Expr[R]    { return ckom.FuncExpr[R]("abs", x) }
func GCD[R any](a, b ckom.AnyExpr) ckom.Expr[R] { return ckom.FuncExpr[R]("gcd", a, b) }
func LCM[R any](a, b ckom.AnyExpr) ckom.Expr[R] { return ckom.FuncExpr[R]("lcm", a, b) }
func Max2[R any](a, b ckom.AnyExpr) ckom.Expr[R] {
	return ckom.FuncExpr[R]("max2", a, b)
}
func Min2[R any](a, b ckom.AnyExpr) ckom.Expr[R] {
	return ckom.FuncExpr[R]("min2", a, b)
}
func ByteSwap[T any](x ckom.Expr[T]) ckom.Expr[T] {
	return ckom.TypedFuncExpr[T]("byteSwap", storageType(x), x)
}

// Rounding functions.

func Round[R any](x ckom.AnyExpr, scale ...any) ckom.Expr[R] {
	return roundCall[R]("round", x, scale)
}
func RoundBankers[R any](x ckom.AnyExpr, scale ...any) ckom.Expr[R] {
	return roundCall[R]("roundBankers", x, scale)
}
func RoundDown[R any](x ckom.AnyExpr, arr ckom.AnyExpr) ckom.Expr[R] {
	return ckom.FuncExpr[R]("roundDown", x, arr)
}
func RoundToExp2[R any](x ckom.AnyExpr) ckom.Expr[R] {
	return ckom.FuncExpr[R]("roundToExp2", x)
}
func RoundDuration(x ckom.AnyExpr) ckom.Expr[uint16] {
	return ckom.TypedFuncExpr[uint16]("roundDuration", ckom.UInt16().TypeInfo(), x)
}
func RoundAge(x ckom.AnyExpr) ckom.Expr[uint8] {
	return ckom.TypedFuncExpr[uint8]("roundAge", ckom.UInt8().TypeInfo(), x)
}
func Floor[R any](x ckom.AnyExpr, scale ...any) ckom.Expr[R] {
	return roundCall[R]("floor", x, scale)
}
func Ceil[R any](x ckom.AnyExpr, scale ...any) ckom.Expr[R] {
	return roundCall[R]("ceil", x, scale)
}
func Trunc[R any](x ckom.AnyExpr, scale ...any) ckom.Expr[R] {
	return roundCall[R]("trunc", x, scale)
}

// Mathematical functions and constants.

func Sqrt(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("sqrt", ckom.Float64().TypeInfo(), x)
}
func Cbrt(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("cbrt", ckom.Float64().TypeInfo(), x)
}
func Exp(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("exp", ckom.Float64().TypeInfo(), x)
}
func Exp2(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("exp2", ckom.Float64().TypeInfo(), x)
}
func Exp10(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("exp10", ckom.Float64().TypeInfo(), x)
}
func Ln(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("ln", ckom.Float64().TypeInfo(), x)
}
func Log(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("log", ckom.Float64().TypeInfo(), x)
}
func Log2(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("log2", ckom.Float64().TypeInfo(), x)
}
func Log10(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("log10", ckom.Float64().TypeInfo(), x)
}
func Log1p(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("log1p", ckom.Float64().TypeInfo(), x)
}
func Pow(x, y ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("pow", ckom.Float64().TypeInfo(), x, y)
}
func Power(x, y ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("power", ckom.Float64().TypeInfo(), x, y)
}
func Sign(x ckom.AnyExpr) ckom.Expr[int8] {
	return ckom.TypedFuncExpr[int8]("sign", ckom.Int8().TypeInfo(), x)
}
func Sin(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("sin", ckom.Float64().TypeInfo(), x)
}
func Cos(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("cos", ckom.Float64().TypeInfo(), x)
}
func Tan(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("tan", ckom.Float64().TypeInfo(), x)
}
func Asin(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("asin", ckom.Float64().TypeInfo(), x)
}
func Acos(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("acos", ckom.Float64().TypeInfo(), x)
}
func Atan(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("atan", ckom.Float64().TypeInfo(), x)
}
func Atan2(y, x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("atan2", ckom.Float64().TypeInfo(), y, x)
}
func Sinh(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("sinh", ckom.Float64().TypeInfo(), x)
}
func Cosh(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("cosh", ckom.Float64().TypeInfo(), x)
}
func Tanh(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("tanh", ckom.Float64().TypeInfo(), x)
}
func Asinh(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("asinh", ckom.Float64().TypeInfo(), x)
}
func Acosh(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("acosh", ckom.Float64().TypeInfo(), x)
}
func Atanh(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("atanh", ckom.Float64().TypeInfo(), x)
}
func Hypot(x, y ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("hypot", ckom.Float64().TypeInfo(), x, y)
}
func Erf(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("erf", ckom.Float64().TypeInfo(), x)
}
func Erfc(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("erfc", ckom.Float64().TypeInfo(), x)
}
func LGamma(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("lgamma", ckom.Float64().TypeInfo(), x)
}
func TGamma(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("tgamma", ckom.Float64().TypeInfo(), x)
}
func Sigmoid(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("sigmoid", ckom.Float64().TypeInfo(), x)
}
func Radians(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("radians", ckom.Float64().TypeInfo(), x)
}
func Degrees(x ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("degrees", ckom.Float64().TypeInfo(), x)
}
func IsFinite(x ckom.AnyExpr) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("isFinite", ckom.Bool().TypeInfo(), x)
}
func IsInfinite(x ckom.AnyExpr) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("isInfinite", ckom.Bool().TypeInfo(), x)
}
func IsNaN(x ckom.AnyExpr) ckom.BoolExpr {
	return ckom.TypedFuncExpr[bool]("isNaN", ckom.Bool().TypeInfo(), x)
}
func Pi() ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("pi", ckom.Float64().TypeInfo())
}
func Euler() ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("e", ckom.Float64().TypeInfo())
}

// Random number and distribution functions.

func Rand(args ...ckom.AnyExpr) ckom.Expr[uint32] {
	return ckom.TypedFuncExpr[uint32]("rand", ckom.UInt32().TypeInfo(), args...)
}
func Rand64(args ...ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("rand64", ckom.UInt64().TypeInfo(), args...)
}
func RandCanonical(args ...ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("randCanonical", ckom.Float64().TypeInfo(), args...)
}
func RandConstant[T any](x ckom.Expr[T]) ckom.Expr[T] {
	return ckom.TypedFuncExpr[T]("randConstant", storageType(x), x)
}
func RandUniform(minVal, maxVal ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("randUniform", ckom.Float64().TypeInfo(), minVal, maxVal)
}
func RandNormal(mean, stddev ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("randNormal", ckom.Float64().TypeInfo(), mean, stddev)
}
func RandLogNormal(mean, stddev ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("randLogNormal", ckom.Float64().TypeInfo(), mean, stddev)
}
func RandExponential(lambda ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("randExponential", ckom.Float64().TypeInfo(), lambda)
}
func RandChiSquared(dof ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("randChiSquared", ckom.Float64().TypeInfo(), dof)
}
func RandStudentT(dof ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("randStudentT", ckom.Float64().TypeInfo(), dof)
}
func RandFisherF(d1, d2 ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("randFisherF", ckom.Float64().TypeInfo(), d1, d2)
}
func RandBernoulli(p ckom.AnyExpr) ckom.Expr[uint8] {
	return ckom.TypedFuncExpr[uint8]("randBernoulli", ckom.UInt8().TypeInfo(), p)
}
func RandBinomial(experiments, probability ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("randBinomial", ckom.UInt64().TypeInfo(), experiments, probability)
}
func RandNegativeBinomial(experiments, probability ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("randNegativeBinomial", ckom.UInt64().TypeInfo(), experiments, probability)
}
func RandPoisson(lambda ckom.AnyExpr) ckom.Expr[uint64] {
	return ckom.TypedFuncExpr[uint64]("randPoisson", ckom.UInt64().TypeInfo(), lambda)
}

// Vector norm and distance functions.

func L1Norm(v ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("L1Norm", ckom.Float64().TypeInfo(), v)
}
func L2Norm(v ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("L2Norm", ckom.Float64().TypeInfo(), v)
}
func LInfNorm(v ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("LinfNorm", ckom.Float64().TypeInfo(), v)
}
func LpNorm(v, p ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("LpNorm", ckom.Float64().TypeInfo(), v, p)
}
func L1Distance(a, b ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("L1Distance", ckom.Float64().TypeInfo(), a, b)
}
func L2Distance(a, b ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("L2Distance", ckom.Float64().TypeInfo(), a, b)
}
func LInfDistance(a, b ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("LinfDistance", ckom.Float64().TypeInfo(), a, b)
}
func LpDistance(a, b, p ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("LpDistance", ckom.Float64().TypeInfo(), a, b, p)
}
func CosineDistance(a, b ckom.AnyExpr) ckom.Expr[float64] {
	return ckom.TypedFuncExpr[float64]("cosineDistance", ckom.Float64().TypeInfo(), a, b)
}
func DotProduct[R any](a, b ckom.AnyExpr) ckom.Expr[R] {
	return ckom.FuncExpr[R]("dotProduct", a, b)
}
