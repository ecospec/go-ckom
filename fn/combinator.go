package fn

import (
	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func validAggName(name string) bool {
	return name != ""
}

// CombineIf applies the -If aggregate combinator: <aggName>If(args..., pred).
func CombineIf[R any](aggName string, pred ckom.BoolExpr, args ...ckom.AnyExpr) ckom.WindowExpr[R] {
	if !validAggName(aggName) {
		return invalidWindow[R]("CombineIf", "CombineIf requires a nonempty aggregate function name")
	}
	all := make([]ckom.AnyExpr, 0, len(args)+1)
	all = append(all, args...)
	all = append(all, pred)
	return ckom.FuncWindowExpr[R](aggName+"If", all...)
}

// CombineState applies the -State aggregate combinator: <aggName>State(args...).
func CombineState[R any](aggName string, args ...ckom.AnyExpr) ckom.Expr[cktype.AggState[R]] {
	if !validAggName(aggName) {
		return invalidExpr[cktype.AggState[R]]("CombineState requires a nonempty aggregate function name")
	}
	return state[R](aggName, args...)
}

// CombineMerge applies the -Merge aggregate combinator: <aggName>Merge(x).
func CombineMerge[R any](aggName string, x ckom.Expr[cktype.AggState[R]]) ckom.WindowExpr[R] {
	if !validAggName(aggName) {
		return invalidWindow[R]("CombineMerge", "CombineMerge requires a nonempty aggregate function name")
	}
	if _, err := mergeType(x, aggName); err != nil {
		return invalidWindow[R](aggName+"Merge", err.Error())
	}
	return ckom.FuncWindowExpr[R](aggName+"Merge", x)
}

// CombineMergeState applies the -MergeState aggregate combinator: <aggName>MergeState(x).
func CombineMergeState[R any](aggName string, x ckom.Expr[cktype.AggState[R]]) ckom.Expr[cktype.AggState[R]] {
	if !validAggName(aggName) {
		return invalidExpr[cktype.AggState[R]]("CombineMergeState requires a nonempty aggregate function name")
	}
	return mergeState(aggName, x)
}

// CombineForEach applies the -ForEach aggregate combinator: <aggName>ForEach(args...).
func CombineForEach[R any](aggName string, args ...ckom.AnyExpr) ckom.WindowExpr[[]R] {
	if !validAggName(aggName) {
		return invalidWindow[[]R]("CombineForEach", "CombineForEach requires a nonempty aggregate function name")
	}
	if len(args) == 0 {
		return invalidWindow[[]R](aggName+"ForEach", aggName+"ForEach requires at least one argument")
	}
	return ckom.FuncWindowExpr[[]R](aggName+"ForEach", args...)
}

// CombineOrDefault applies the -OrDefault aggregate combinator: <aggName>OrDefault(args...).
func CombineOrDefault[R any](aggName string, args ...ckom.AnyExpr) ckom.WindowExpr[R] {
	if !validAggName(aggName) {
		return invalidWindow[R]("CombineOrDefault", "CombineOrDefault requires a nonempty aggregate function name")
	}
	return ckom.FuncWindowExpr[R](aggName+"OrDefault", args...)
}

// CombineOrNull applies the -OrNull aggregate combinator: <aggName>OrNull(args...).
func CombineOrNull[R any](aggName string, args ...ckom.AnyExpr) ckom.WindowExpr[cktype.Option[R]] {
	if !validAggName(aggName) {
		return invalidWindow[cktype.Option[R]]("CombineOrNull", "CombineOrNull requires a nonempty aggregate function name")
	}
	return ckom.FuncWindowExpr[cktype.Option[R]](aggName+"OrNull", args...)
}

// CombineArgMin applies the -ArgMin aggregate combinator: <aggName>ArgMin(args...).
// Pass the aggregate arguments followed by the minimizing key expression.
func CombineArgMin[R any](aggName string, args ...ckom.AnyExpr) ckom.WindowExpr[R] {
	if !validAggName(aggName) {
		return invalidWindow[R]("CombineArgMin", "CombineArgMin requires a nonempty aggregate function name")
	}
	if len(args) == 0 {
		return invalidWindow[R](aggName+"ArgMin", aggName+"ArgMin requires at least one argument")
	}
	return ckom.FuncWindowExpr[R](aggName+"ArgMin", args...)
}

// CombineArgMax applies the -ArgMax aggregate combinator: <aggName>ArgMax(args...).
// Pass the aggregate arguments followed by the maximizing key expression.
func CombineArgMax[R any](aggName string, args ...ckom.AnyExpr) ckom.WindowExpr[R] {
	if !validAggName(aggName) {
		return invalidWindow[R]("CombineArgMax", "CombineArgMax requires a nonempty aggregate function name")
	}
	if len(args) == 0 {
		return invalidWindow[R](aggName+"ArgMax", aggName+"ArgMax requires at least one argument")
	}
	return ckom.FuncWindowExpr[R](aggName+"ArgMax", args...)
}

// CombineDistinct applies the -Distinct aggregate combinator: <aggName>Distinct(args...).
func CombineDistinct[R any](aggName string, args ...ckom.AnyExpr) ckom.WindowExpr[R] {
	if !validAggName(aggName) {
		return invalidWindow[R]("CombineDistinct", "CombineDistinct requires a nonempty aggregate function name")
	}
	if len(args) == 0 {
		return invalidWindow[R](aggName+"Distinct", aggName+"Distinct requires at least one argument")
	}
	return ckom.FuncWindowExpr[R](aggName+"Distinct", args...)
}

// CombineResample applies the -Resample aggregate combinator: <aggName>Resample(begin, end, step)(args...).
func CombineResample[R any](aggName string, begin, end, step ckom.AnyExpr, args ...ckom.AnyExpr) ckom.WindowExpr[[]R] {
	if !validAggName(aggName) {
		return invalidWindow[[]R]("CombineResample", "CombineResample requires a nonempty aggregate function name")
	}
	if len(args) == 0 {
		return invalidWindow[[]R](aggName+"Resample", aggName+"Resample requires at least one argument")
	}
	return ckom.ParametricWindowExpr[[]R](aggName+"Resample", []ckom.AnyExpr{begin, end, step}, args...)
}

// CombineSimpleState applies the -SimpleState aggregate combinator: <aggName>SimpleState(args...).
func CombineSimpleState[R any](aggName string, args ...ckom.AnyExpr) ckom.Expr[R] {
	if !validAggName(aggName) {
		return invalidExpr[R]("CombineSimpleState requires a nonempty aggregate function name")
	}
	return ckom.FuncExpr[R](aggName+"SimpleState", args...)
}

// CombineArray applies the -Array aggregate combinator: <aggName>Array(args...).
func CombineArray[R any](aggName string, args ...ckom.AnyExpr) ckom.WindowExpr[R] {
	if !validAggName(aggName) {
		return invalidWindow[R]("CombineArray", "CombineArray requires a nonempty aggregate function name")
	}
	if len(args) == 0 {
		return invalidWindow[R](aggName+"Array", aggName+"Array requires at least one argument")
	}
	return ckom.FuncWindowExpr[R](aggName+"Array", args...)
}

// AggFilter attaches a SQL FILTER (WHERE pred) clause to an aggregate or window expression.
func AggFilter[T any](w ckom.WindowExpr[T], pred ckom.BoolExpr) ckom.WindowExpr[T] {
	return ckom.AggFilter(w, pred)
}

// WindowIgnoreNulls attaches IGNORE NULLS to a window function expression.
func WindowIgnoreNulls[T any](w ckom.WindowExpr[T]) ckom.WindowExpr[T] {
	return ckom.IgnoreNulls(w)
}

// WindowRespectNulls attaches RESPECT NULLS to a window function expression.
func WindowRespectNulls[T any](w ckom.WindowExpr[T]) ckom.WindowExpr[T] {
	return ckom.RespectNulls(w)
}
