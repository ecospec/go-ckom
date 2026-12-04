package ir

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/pool"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

var stringType = chtype.MustParse("String")

func (r *renderer) rawText(text string) string {
	r.authoredSQL = true
	if strings.ContainsRune(text, 0) {
		return r.fail("SQL contains a NUL byte")
	}
	return text
}

func paramNameByte(b byte) bool { return b == '_' || (b|32)-'a' <= 'z'-'a' }

func (r *renderer) validateParameterTokens(statement string) error {
	// Only authored SQL can place a generated parameter inside a comment or literal.
	if !r.authoredSQL && !r.persisted {
		return nil
	}
	const reserved = "orm_param"
	seen := 0
	// The validated statement has balanced quotes. Redaction collapses comments
	// and skips literal bodies, leaving quoted identifiers and code tokens.
	sql := sqllex.RedactSQL(statement, 0)
	for i := 0; i < len(sql); i++ {
		switch sql[i] {
		case '`', '"':
			quote := sql[i]
			for i++; i < len(sql); i++ {
				if sql[i] == quote && (i+1 == len(sql) || sql[i+1] != quote) {
					break
				}
				if sql[i] == '\\' || sql[i] == quote {
					i++
				}
			}
		case '{':
			tail := strings.TrimLeft(sql[i+1:], " ")
			name, marked := strings.CutPrefix(tail, "\x00")
			if name == "" || !paramNameByte(name[0]) {
				continue
			}
			n := 1
			for n < len(name) && (paramNameByte(name[n]) || name[n]-'0' <= 9) {
				n++
			}
			if !strings.HasPrefix(strings.TrimLeft(name[n:], " "), ":") {
				continue
			}
			name = name[:n]
			switch {
			case r.persisted:
				return fmt.Errorf("ir: forbidden raw parameter %q in persisted DDL", name)
			case marked:
				seen++
			case len(name) >= len(reserved) && strings.EqualFold(name[:len(reserved)], reserved):
				return fmt.Errorf("ir: reserved or colliding query parameter %q", name)
			}
		}
	}
	if seen != r.next {
		return fmt.Errorf("ir: bound parameter is outside the SQL token stream")
	}
	return nil
}

func writeSQL(w *bytes.Buffer, parts ...string) {
	for _, part := range parts {
		w.WriteString(part)
	}
}

func (r *renderer) required(n ExprNode) string {
	w := pool.Buffer()
	defer pool.PutBuffer(w)
	r.writeRequired(w, n)
	return w.String()
}

func (r *renderer) writeRequired(w *bytes.Buffer, n ExprNode) {
	start := w.Len()
	r.writeExpr(w, n)
	if w.Len() == start {
		r.fail("missing or omitted expression")
	}
}

func (r *renderer) list(nodes []ExprNode) string {
	w := pool.Buffer()
	defer pool.PutBuffer(w)
	r.writeList(w, nodes)
	return w.String()
}

func (r *renderer) writeList(w *bytes.Buffer, nodes []ExprNode) {
	for i, n := range nodes {
		if i > 0 {
			w.WriteString(", ")
		}
		r.writeRequired(w, n)
	}
}

func (r *renderer) writePredicate(w *bytes.Buffer, nodes []ExprNode, op string) {
	if len(nodes) <= 1 {
		for _, n := range nodes {
			r.writeExpr(w, n)
		}
		return
	}
	start, count := w.Len(), 0
	w.WriteByte('(')
	for _, n := range nodes {
		before := w.Len()
		if count > 0 {
			w.WriteString(op)
		}
		body := w.Len()
		r.writeExpr(w, n)
		if w.Len() == body {
			w.Truncate(before)
		} else {
			count++
		}
	}
	switch count {
	case 0:
		w.Truncate(start)
	case 1:
		copy(w.Bytes()[start:], w.Bytes()[start+1:])
		w.Truncate(w.Len() - 1)
	default:
		w.WriteByte(')')
	}
}

func (r *renderer) writeInfix(w *bytes.Buffer, left ExprNode, op string, right ExprNode) {
	w.WriteByte('(')
	r.writeRequired(w, left)
	w.WriteString(op)
	r.writeRequired(w, right)
	w.WriteByte(')')
}

func (r *renderer) writeExpr(w *bytes.Buffer, n ExprNode) {
	if !r.enter() {
		return
	}
	defer func() { r.depth-- }()
	switch e := nodeValue(n).(type) {
	case ColumnRef:
		r.writeColumn(w, e)
	case Alias:
		r.writeRequired(w, e.Expr)
		w.WriteString(" AS ")
		r.writeIdent(w, e.Alias)
	case Param:
		w.WriteString(r.bind(e.Type, e.Value))
	case Literal:
		if e.IsNull {
			w.WriteString("NULL")
		} else {
			w.WriteString(r.literal(e.Type, e.Value))
		}
	case Unary:
		switch e.Op {
		case UnaryNegate, UnaryPlus, UnaryBitNot:
			writeSQL(w, string(e.Op), "(")
			r.writeRequired(w, e.Expr)
			w.WriteByte(')')
		default:
			r.fail("invalid unary operator %q", e.Op)
		}
	case Binary:
		switch e.Op {
		case BinaryEq, BinaryNe, BinaryLt, BinaryLe, BinaryGt, BinaryGe, BinaryNullSafeEq,
			BinaryAdd, BinarySub, BinaryMul, BinaryDiv, BinaryMod, BinaryConcat:
			r.writeInfix(w, e.Left, " "+string(e.Op)+" ", e.Right)
		default:
			r.fail("invalid binary operator %q", e.Op)
		}
	case FuncCall:
		r.writeFunction(w, e.Name, e.Args, e.Distinct)
	case ParametricFuncCall:
		r.writeFunction(w, e.Name, e.Params, false)
		w.WriteByte('(')
		r.writeList(w, e.Args)
		w.WriteByte(')')
	case Cast:
		w.WriteString("CAST(")
		r.writeRequired(w, e.Expr)
		writeSQL(w, " AS ", r.typ(e.TargetType), ")")
	case WindowCall:
		w.WriteString(r.window(e.Call, e.Spec))
	case RawFragment:
		start := w.Len()
		for _, part := range e.Parts {
			switch part.kind {
			case 1:
				w.WriteString(r.rawText(part.text))
			case 2:
				r.writeRequired(w, part.expr)
			case 3:
				s, err := sqllex.QuoteQualified(part.ident...)
				r.check(err)
				w.WriteString(s)
			case 4:
				r.writeSubquery(w, part.query)
			default:
				r.fail("invalid fragment part")
			}
		}
		if len(bytes.TrimSpace(w.Bytes()[start:])) == 0 {
			r.fail("empty SQL fragment")
		}
	case SubqueryExpr:
		r.writeSubquery(w, e.Query)
	case TupleExpr:
		if len(e.Elements) < 2 {
			w.WriteString("tuple")
		}
		w.WriteByte('(')
		r.writeList(w, e.Elements)
		w.WriteByte(')')
	case JSONPath:
		switch e.Mode {
		case JSONPathPlain, JSONPathMerged, JSONPathArray:
			prefix, suffix := "", ""
			if e.Mode == JSONPathMerged {
				prefix = "@"
			} else if e.Mode == JSONPathArray {
				suffix = "[]"
			}
			writeSQL(w, r.jsonPath(e.Column, e.Path, prefix), suffix)
		default:
			r.fail("invalid JSON path mode")
		}
	case JSONHintCast:
		w.WriteString(r.cast(r.jsonPath(e.Column, e.Path, ""), e.TargetType))
	case JSONDynamicCast:
		writeSQL(w, r.jsonPath(e.Column, e.Path, ""), ".:", r.typ(e.TargetType))
	case JSONSubobject:
		w.WriteString(r.jsonPath(e.Column, e.Path, "^"))
	case InValues:
		w.WriteString(r.inValues(e, false))
	case NotInValues:
		w.WriteString(r.inValues(InValues(e), true))
	case InSubquery:
		r.writeInSubquery(w, e.Left, " IN ", e.Query)
	case NotInSubquery:
		r.writeInSubquery(w, e.Left, " NOT IN ", e.Query)
	case Between:
		w.WriteByte('(')
		r.writeRequired(w, e.Expr)
		w.WriteString(" BETWEEN ")
		r.writeRequired(w, e.Low)
		w.WriteString(" AND ")
		r.writeRequired(w, e.High)
		w.WriteByte(')')
	case Like:
		w.WriteString(r.like(e, " LIKE "))
	case ILike:
		w.WriteString(r.like(Like(e), " ILIKE "))
	case NotLike:
		w.WriteString(r.like(Like(e), " NOT LIKE "))
	case NotILike:
		w.WriteString(r.like(Like(e), " NOT ILIKE "))
	case Contains:
		w.WriteString(r.like(Like{Expr: e.Expr, Pattern: sqllex.LikeContainsPattern(e.Text)}, " LIKE "))
	case ContainsIgnoreCase:
		w.WriteString(r.like(Like{Expr: e.Expr, Pattern: sqllex.LikeContainsPattern(e.Text)}, " ILIKE "))
	case StartsWith:
		w.WriteString(r.like(Like{Expr: e.Expr, Pattern: sqllex.LikeStartsWithPattern(e.Text)}, " LIKE "))
	case StartsWithIgnoreCase:
		w.WriteString(r.like(Like{Expr: e.Expr, Pattern: sqllex.LikeStartsWithPattern(e.Text)}, " ILIKE "))
	case EndsWith:
		w.WriteString(r.like(Like{Expr: e.Expr, Pattern: sqllex.LikeEndsWithPattern(e.Text)}, " LIKE "))
	case EndsWithIgnoreCase:
		w.WriteString(r.like(Like{Expr: e.Expr, Pattern: sqllex.LikeEndsWithPattern(e.Text)}, " ILIKE "))
	case IsNull:
		r.writeNullTest(w, e.Expr, " IS NULL)")
	case IsNotNull:
		r.writeNullTest(w, e.Expr, " IS NOT NULL)")
	case And:
		r.writePredicate(w, e.Exprs, " AND ")
	case Or:
		r.writePredicate(w, e.Exprs, " OR ")
	case Not:
		start := w.Len()
		w.WriteString("NOT (")
		body := w.Len()
		r.writeExpr(w, e.Expr)
		if w.Len() == body {
			w.Truncate(start)
		} else {
			w.WriteByte(')')
		}
	case ArrayHas:
		r.writeFunction(w, "has", []ExprNode{e.Array, e.Value}, false)
	case ArrayHasAll:
		r.writeFunction(w, "hasAll", []ExprNode{e.Array, e.Value}, false)
	case ArrayHasAny:
		r.writeFunction(w, "hasAny", []ExprNode{e.Array, e.Value}, false)
	case ArrayHasSubstr:
		r.writeFunction(w, "hasSubstr", []ExprNode{e.Array, e.Value}, false)
	case Exists:
		w.WriteString("EXISTS ")
		r.writeSubquery(w, e.Query)
	case NotExists:
		w.WriteString("NOT EXISTS ")
		r.writeSubquery(w, e.Query)
	case OmittedSentinel:
	default:
		r.fail("invalid expression %T", n)
	}
}

func (r *renderer) writeInSubquery(w *bytes.Buffer, left ExprNode, op string, query *SelectPlan) {
	w.WriteByte('(')
	r.writeRequired(w, left)
	w.WriteString(op)
	r.writeSubquery(w, query)
	w.WriteByte(')')
}

func (r *renderer) writeNullTest(w *bytes.Buffer, expr ExprNode, tail string) {
	w.WriteByte('(')
	r.writeRequired(w, expr)
	w.WriteString(tail)
}

func (r *renderer) writeIdent(w *bytes.Buffer, name string) {
	r.check(sqllex.ValidateIdentifier(name))
	writeSQL(w, "`", name, "`")
}

func (r *renderer) writeColumn(w *bytes.Buffer, c ColumnRef) {
	r.check(validatePath(c.Name))
	if !r.unqualified {
		name := c.SourceName
		if c.SourceAlias != "" {
			name = c.SourceAlias
		}
		if source, ok := r.scope.columnBinding(c); ok && source.name != "" {
			name = source.name
		}
		if name != "" {
			r.writeIdent(w, name)
			w.WriteByte('.')
		}
	}
	writeSQL(w, "`", c.Name, "`")
}

func (r *renderer) function(name string, args []ExprNode, distinct bool) string {
	w := pool.Buffer()
	defer pool.PutBuffer(w)
	r.writeFunction(w, name, args, distinct)
	return w.String()
}

func (r *renderer) writeFunction(w *bytes.Buffer, name string, args []ExprNode, distinct bool) {
	r.check(sqllex.ValidateIdentifierRole(name, "function"))
	writeSQL(w, name, "(")
	if distinct {
		if len(args) == 0 {
			r.fail("DISTINCT requires arguments")
		}
		w.WriteString("DISTINCT ")
	}
	r.writeList(w, args)
	w.WriteByte(')')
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

func (r *renderer) subquery(q *SelectPlan) string {
	w := pool.Buffer()
	defer pool.PutBuffer(w)
	r.writeSubquery(w, q)
	return w.String()
}

func (r *renderer) writeSubquery(w *bytes.Buffer, q *SelectPlan) {
	w.WriteByte('(')
	r.writeSelect(w, q, false)
	w.WriteByte(')')
}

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
