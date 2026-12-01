package ir

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

var stringType = chtype.MustParse("String")

// Quoted identifiers can contain braces and must win over placeholder matching.
var parameterToken = regexp.MustCompile("`(?:[^`\\\\]|``|\\\\.)*`|\"(?:[^\"\\\\]|\"\"|\\\\.)*\"|\\{\\s*(\x00?)([a-zA-Z_][a-zA-Z_0-9]*)\\s*:")

func (r *renderer) rawText(text string) string {
	if strings.ContainsRune(text, 0) {
		return r.fail("SQL contains a NUL byte")
	}
	return text
}

func (r *renderer) validateParameterTokens(statement string) error {
	if r.next == 0 && !r.persisted && !strings.Contains(strings.ToLower(statement), "orm_param") {
		return nil
	}
	seen := 0
	for _, match := range parameterToken.FindAllStringSubmatch(sqllex.RedactSQL(statement, 0), -1) {
		marker, name := match[1], match[2]
		if name == "" {
			continue
		}
		if r.persisted {
			return fmt.Errorf("ir: forbidden raw parameter %q in persisted DDL", name)
		}
		if marker != "" {
			seen++
		} else if strings.HasPrefix(strings.ToLower(name), "orm_param") {
			return fmt.Errorf("ir: reserved or colliding query parameter %q", name)
		}
	}
	if seen != r.next {
		return fmt.Errorf("ir: bound parameter is outside the SQL token stream")
	}
	return nil
}

func (r *renderer) required(n ExprNode) string {
	s := r.expr(n)
	if s == "" {
		return r.fail("missing or omitted expression")
	}
	return s
}

func (r *renderer) list(nodes []ExprNode) string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, r.required(n))
	}
	return strings.Join(out, ", ")
}

func (r *renderer) predicate(nodes []ExprNode, op string) string {
	var out []string
	for _, n := range nodes {
		if s := r.expr(n); s != "" {
			out = append(out, s)
		}
	}
	if len(out) > 1 {
		return "(" + strings.Join(out, op) + ")"
	}
	return strings.Join(out, "")
}

func (r *renderer) expr(n ExprNode) string {
	if !r.enter() {
		return ""
	}
	defer func() { r.depth-- }()
	switch e := nodeValue(n).(type) {
	case ColumnRef:
		return r.column(e)
	case Alias:
		return r.required(e.Expr) + " AS " + r.ident(e.Alias)
	case Param:
		return r.bind(e.Type, e.Value)
	case Literal:
		if e.IsNull {
			return "NULL"
		}
		return r.literal(e.Type, e.Value)
	case Unary:
		switch e.Op {
		case UnaryNegate, UnaryPlus, UnaryBitNot:
			return string(e.Op) + "(" + r.required(e.Expr) + ")"
		}
		return r.fail("invalid unary operator %q", e.Op)
	case Binary:
		switch e.Op {
		case BinaryEq, BinaryNe, BinaryLt, BinaryLe, BinaryGt, BinaryGe, BinaryNullSafeEq,
			BinaryAdd, BinarySub, BinaryMul, BinaryDiv, BinaryMod, BinaryConcat:
			return "(" + r.required(e.Left) + " " + string(e.Op) + " " + r.required(e.Right) + ")"
		}
		return r.fail("invalid binary operator %q", e.Op)
	case FuncCall:
		return r.function(e.Name, e.Args, e.Distinct)
	case ParametricFuncCall:
		return r.function(e.Name, e.Params, false) + "(" + r.list(e.Args) + ")"
	case Cast:
		return r.cast(r.required(e.Expr), e.TargetType)
	case WindowCall:
		return r.window(e.Call, e.Spec)
	case RawFragment:
		var sql strings.Builder
		for _, part := range e.Parts {
			switch part.kind {
			case 1:
				sql.WriteString(r.rawText(part.text))
			case 2:
				sql.WriteString(r.required(part.expr))
			case 3:
				s, err := sqllex.QuoteQualified(part.ident...)
				r.check(err)
				sql.WriteString(s)
			case 4:
				sql.WriteString(r.subquery(part.query))
			default:
				return r.fail("invalid fragment part")
			}
		}
		if strings.TrimSpace(sql.String()) == "" {
			return r.fail("empty SQL fragment")
		}
		return sql.String()
	case SubqueryExpr:
		return r.subquery(e.Query)
	case TupleExpr:
		s := "(" + r.list(e.Elements) + ")"
		if len(e.Elements) < 2 {
			return "tuple" + s
		}
		return s
	case JSONPath:
		switch e.Mode {
		case JSONPathPlain:
			return r.jsonPath(e.Column, e.Path, "")
		case JSONPathMerged:
			return r.jsonPath(e.Column, e.Path, "@")
		case JSONPathArray:
			return r.jsonPath(e.Column, e.Path, "") + "[]"
		}
		return r.fail("invalid JSON path mode")
	case JSONHintCast:
		return r.cast(r.jsonPath(e.Column, e.Path, ""), e.TargetType)
	case JSONDynamicCast:
		return r.jsonPath(e.Column, e.Path, "") + ".:" + r.typ(e.TargetType)
	case JSONSubobject:
		return r.jsonPath(e.Column, e.Path, "^")
	case InValues:
		return r.inValues(e, false)
	case NotInValues:
		return r.inValues(InValues(e), true)
	case InSubquery:
		return "(" + r.required(e.Left) + " IN " + r.subquery(e.Query) + ")"
	case NotInSubquery:
		return "(" + r.required(e.Left) + " NOT IN " + r.subquery(e.Query) + ")"
	case Between:
		return "(" + r.required(e.Expr) + " BETWEEN " + r.required(e.Low) + " AND " + r.required(e.High) + ")"
	case Like:
		return r.like(e, " LIKE ")
	case ILike:
		return r.like(Like(e), " ILIKE ")
	case NotLike:
		return r.like(Like(e), " NOT LIKE ")
	case NotILike:
		return r.like(Like(e), " NOT ILIKE ")
	case Contains:
		return r.like(Like{Expr: e.Expr, Pattern: sqllex.LikeContainsPattern(e.Text)}, " LIKE ")
	case ContainsIgnoreCase:
		return r.like(Like{Expr: e.Expr, Pattern: sqllex.LikeContainsPattern(e.Text)}, " ILIKE ")
	case StartsWith:
		return r.like(Like{Expr: e.Expr, Pattern: sqllex.LikeStartsWithPattern(e.Text)}, " LIKE ")
	case StartsWithIgnoreCase:
		return r.like(Like{Expr: e.Expr, Pattern: sqllex.LikeStartsWithPattern(e.Text)}, " ILIKE ")
	case EndsWith:
		return r.like(Like{Expr: e.Expr, Pattern: sqllex.LikeEndsWithPattern(e.Text)}, " LIKE ")
	case EndsWithIgnoreCase:
		return r.like(Like{Expr: e.Expr, Pattern: sqllex.LikeEndsWithPattern(e.Text)}, " ILIKE ")
	case IsNull:
		return "(" + r.required(e.Expr) + " IS NULL)"
	case IsNotNull:
		return "(" + r.required(e.Expr) + " IS NOT NULL)"
	case And:
		return r.predicate(e.Exprs, " AND ")
	case Or:
		return r.predicate(e.Exprs, " OR ")
	case Not:
		if s := r.expr(e.Expr); s != "" {
			return "NOT (" + s + ")"
		}
		return ""
	case ArrayHas:
		return r.function("has", []ExprNode{e.Array, e.Value}, false)
	case ArrayHasAll:
		return r.function("hasAll", []ExprNode{e.Array, e.Value}, false)
	case ArrayHasAny:
		return r.function("hasAny", []ExprNode{e.Array, e.Value}, false)
	case ArrayHasSubstr:
		return r.function("hasSubstr", []ExprNode{e.Array, e.Value}, false)
	case Exists:
		return "EXISTS " + r.subquery(e.Query)
	case NotExists:
		return "NOT EXISTS " + r.subquery(e.Query)
	case OmittedSentinel:
		return ""
	default:
		return r.fail("invalid expression %T", n)
	}
}

func (r *renderer) column(c ColumnRef) string {
	name := r.physical(c.Name)
	if r.unqualified {
		return name
	}
	if source, ok := r.scope.columnBinding(c); ok && source.name != "" {
		return r.ident(source.name) + "." + name
	}
	if alias := c.SourceAlias; alias != "" {
		return r.ident(alias) + "." + name
	}
	if c.SourceName != "" {
		return r.ident(c.SourceName) + "." + name
	}
	return name
}

func (r *renderer) function(name string, args []ExprNode, distinct bool) string {
	r.check(sqllex.ValidateIdentifierRole(name, "function"))
	prefix := ""
	if distinct {
		if len(args) == 0 {
			return r.fail("DISTINCT requires arguments")
		}
		prefix = "DISTINCT "
	}
	return name + "(" + prefix + r.list(args) + ")"
}

func (r *renderer) cast(expr string, target chtype.TypeDesc) string {
	return "CAST(" + expr + " AS " + r.typ(target) + ")"
}

func (r *renderer) jsonPath(column ExprNode, path, prefix string) string {
	r.check(validatePath(path))
	return r.required(column) + "." + prefix + path
}

func (r *renderer) like(e Like, op string) string {
	left := r.required(e.Expr)
	var pattern string
	if e.PatternExpr != nil {
		pattern = r.required(e.PatternExpr)
	} else {
		pattern = r.bind(stringType, e.Pattern)
	}
	return "(" + left + op + pattern + ")"
}

func (r *renderer) subquery(q *SelectPlan) string { return "(" + r.selectSQL(q, false) + ")" }

func (r *renderer) window(call ExprNode, spec WindowSpec) string {
	switch e := nodeValue(call).(type) {
	case Cast:
		if !r.enter() {
			return ""
		}
		defer func() { r.depth-- }()
		return r.cast(r.window(e.Expr, spec), e.TargetType)
	case FuncCall, ParametricFuncCall:
		// Render the call before its clause expressions to preserve bind order.
	default:
		return r.fail("OVER requires a function call")
	}
	fn := r.required(call)
	var parts []string
	if len(spec.PartitionBy) != 0 {
		parts = append(parts, "PARTITION BY "+r.list(spec.PartitionBy))
	}
	if len(spec.OrderBy) != 0 {
		parts = append(parts, "ORDER BY "+r.order(spec.OrderBy))
	}
	if spec.Frame != nil {
		parts = append(parts, r.frame(*spec.Frame))
	}
	return fn + " OVER (" + strings.Join(parts, " ") + ")"
}

func (r *renderer) frame(f WindowFrame) string {
	var mode string
	switch f.Mode {
	case FrameRows:
		mode = "ROWS "
	case FrameRange:
		mode = "RANGE "
	default:
		return r.fail("invalid window frame mode")
	}
	start := r.bound(f.Start)
	end := WindowBound{Kind: BoundCurrentRow}
	if f.End != nil {
		end = *f.End
	}
	if f.Start.Kind == BoundUnboundedFollowing || end.Kind == BoundUnboundedPreceding ||
		f.Start.Kind > end.Kind ||
		f.Start.Kind == end.Kind && (end.Kind == BoundPreceding && f.Start.Offset < end.Offset ||
			end.Kind == BoundFollowing && f.Start.Offset > end.Offset) {
		return r.fail("invalid window frame bounds")
	}
	if f.End == nil {
		return mode + start
	}
	return mode + "BETWEEN " + start + " AND " + r.bound(end)
}

func (r *renderer) bound(b WindowBound) string {
	switch b.Kind {
	case BoundPreceding:
		return strconv.FormatUint(b.Offset, 10) + " PRECEDING"
	case BoundFollowing:
		return strconv.FormatUint(b.Offset, 10) + " FOLLOWING"
	case BoundUnboundedPreceding, BoundCurrentRow, BoundUnboundedFollowing:
		if b.Offset != 0 {
			return r.fail("window bound does not accept an offset")
		}
		return [...]string{BoundUnboundedPreceding: "UNBOUNDED PRECEDING", BoundCurrentRow: "CURRENT ROW", BoundUnboundedFollowing: "UNBOUNDED FOLLOWING"}[b.Kind]
	}
	return r.fail("invalid window bound")
}

func (r *renderer) inValues(e InValues, negated bool) string {
	if len(e.Values) == 0 && len(e.Exprs) == 0 {
		if negated {
			return "(1 = 1)"
		}
		return "(0 = 1)"
	}
	op := " IN "
	if negated {
		op = " NOT IN "
	}
	left := r.required(e.Left)
	if len(e.Exprs) != 0 {
		if len(e.Values) != 0 {
			return r.fail("IN accepts either values or expressions")
		}
		return "(" + left + op + "(" + r.list(e.Exprs) + "))"
	}
	elem := e.ElemType
	if elem.Kind() == chtype.Invalid {
		elem = exprType(e.Left)
	}
	if elem.Kind() == chtype.Invalid {
		var err error
		elem, err = InferType(e.Values[0])
		if err != nil {
			r.check(err)
			return ""
		}
		var params []ExprNode
		for _, v := range e.Values[1:] {
			typ, err := InferType(v)
			if err != nil {
				r.check(err)
				return ""
			}
			if !typ.Equal(elem) {
				for _, value := range e.Values {
					params = append(params, Param{Value: value})
				}
				return "(" + left + op + "(" + r.list(params) + "))"
			}
		}
	}
	elem = chtype.UnwrapStorage(elem)
	array, err := chtype.Parse("Array(" + elem.String() + ")")
	if err == nil {
		array, err = chtype.RebindParameterType(array, e.Values)
	}
	if err != nil {
		r.check(err)
		return ""
	}
	var chunks []string
	const budget = 40000
	start, size := 0, 1
	for i, value := range e.Values {
		// A one-element array uses the exact nested HTTP encoding.
		wire, err := chtype.FormatHTTPParam(array, []any{value})
		if err != nil {
			r.check(err)
			return ""
		}
		cost := utf16Size(wire[1:len(wire)-1]) + 1
		if i > start && size+cost > budget {
			chunks = append(chunks, r.bindRebound(array, e.Values[start:i]))
			if r.err != nil {
				return ""
			}
			start, size = i, 1
		}
		size += cost
	}
	chunks = append(chunks, r.bindRebound(array, e.Values[start:]))
	if len(chunks) == 1 {
		return "(" + left + op + chunks[0] + ")"
	}
	return "(" + left + op + "arrayConcat(" + strings.Join(chunks, ", ") + "))"
}

func utf16Size(s string) int {
	n := utf8.RuneCountInString(s)
	for _, c := range s {
		if c > 0xffff {
			n++
		}
	}
	return n
}
