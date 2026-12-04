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

type sqlWriter struct{ *bytes.Buffer }

func borrowSQL() sqlWriter   { return sqlWriter{pool.Buffer()} }
func (w sqlWriter) release() { pool.PutBuffer(w.Buffer) }

func (w sqlWriter) write(parts ...string) {
	for _, part := range parts {
		w.WriteString(part)
	}
}

func (w sqlWriter) separator(i int) {
	if i > 0 {
		w.WriteString(", ")
	}
}

func (r *renderer) writeRequired(w sqlWriter, n ExprNode) {
	start := w.Len()
	r.writeExpr(w, n)
	if w.Len() == start {
		r.fail("missing or omitted expression")
	}
}

func (r *renderer) writeList(w sqlWriter, nodes []ExprNode) {
	for i, n := range nodes {
		w.separator(i)
		r.writeRequired(w, n)
	}
}

func (r *renderer) writePredicate(w sqlWriter, nodes []ExprNode, op string) {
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

func (r *renderer) writeInfix(w sqlWriter, left ExprNode, op string, right ExprNode) {
	w.WriteByte('(')
	r.writeRequired(w, left)
	w.WriteString(op)
	r.writeRequired(w, right)
	w.WriteByte(')')
}

func (r *renderer) writeExpr(w sqlWriter, n ExprNode) {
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
		r.writeParam(w, e.Type, e.Value)
	case Literal:
		if e.IsNull {
			w.WriteString("NULL")
		} else {
			w.WriteString(r.literal(e.Type, e.Value))
		}
	case Unary:
		switch e.Op {
		case UnaryNegate, UnaryPlus, UnaryBitNot:
			w.write(string(e.Op), "(")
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
		w.write(" AS ", r.typ(e.TargetType), ")")
	case WindowCall:
		r.writeWindow(w, e.Call, e.Spec)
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
			r.writeJSONPath(w, e.Column, e.Path, prefix)
			w.WriteString(suffix)
		default:
			r.fail("invalid JSON path mode")
		}
	case JSONHintCast:
		w.WriteString("CAST(")
		r.writeJSONPath(w, e.Column, e.Path, "")
		w.write(" AS ", r.typ(e.TargetType), ")")
	case JSONDynamicCast:
		r.writeJSONPath(w, e.Column, e.Path, "")
		w.write(".:", r.typ(e.TargetType))
	case JSONSubobject:
		r.writeJSONPath(w, e.Column, e.Path, "^")
	case InValues:
		r.writeInValues(w, e, false)
	case NotInValues:
		r.writeInValues(w, InValues(e), true)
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
		r.writeLike(w, e, " LIKE ")
	case ILike:
		r.writeLike(w, Like(e), " ILIKE ")
	case NotLike:
		r.writeLike(w, Like(e), " NOT LIKE ")
	case NotILike:
		r.writeLike(w, Like(e), " NOT ILIKE ")
	case Contains:
		r.writeLike(w, Like{Expr: e.Expr, Pattern: sqllex.LikeContainsPattern(e.Text)}, " LIKE ")
	case ContainsIgnoreCase:
		r.writeLike(w, Like{Expr: e.Expr, Pattern: sqllex.LikeContainsPattern(e.Text)}, " ILIKE ")
	case StartsWith:
		r.writeLike(w, Like{Expr: e.Expr, Pattern: sqllex.LikeStartsWithPattern(e.Text)}, " LIKE ")
	case StartsWithIgnoreCase:
		r.writeLike(w, Like{Expr: e.Expr, Pattern: sqllex.LikeStartsWithPattern(e.Text)}, " ILIKE ")
	case EndsWith:
		r.writeLike(w, Like{Expr: e.Expr, Pattern: sqllex.LikeEndsWithPattern(e.Text)}, " LIKE ")
	case EndsWithIgnoreCase:
		r.writeLike(w, Like{Expr: e.Expr, Pattern: sqllex.LikeEndsWithPattern(e.Text)}, " ILIKE ")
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

func (r *renderer) writeInSubquery(w sqlWriter, left ExprNode, op string, query *SelectPlan) {
	w.WriteByte('(')
	r.writeRequired(w, left)
	w.WriteString(op)
	r.writeSubquery(w, query)
	w.WriteByte(')')
}

func (r *renderer) writeNullTest(w sqlWriter, expr ExprNode, tail string) {
	w.WriteByte('(')
	r.writeRequired(w, expr)
	w.WriteString(tail)
}

func (r *renderer) writeIdent(w sqlWriter, name string) {
	r.check(sqllex.ValidateIdentifier(name))
	w.write("`", name, "`")
}

func (r *renderer) writeColumn(w sqlWriter, c ColumnRef) {
	r.check(sqllex.ValidatePath(c.Name))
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
	w.write("`", c.Name, "`")
}

func (r *renderer) writeArguments(w sqlWriter, args []ExprNode) {
	if len(args) != 0 {
		w.WriteByte('(')
		r.writeList(w, args)
		w.WriteByte(')')
	}
}

func (r *renderer) required(n ExprNode) string {
	w := borrowSQL()
	defer w.release()
	r.writeRequired(w, n)
	return w.String()
}

func (r *renderer) writeFunction(w sqlWriter, name string, args []ExprNode, distinct bool) {
	r.check(sqllex.ValidateIdentifierRole(name, "function"))
	w.write(name, "(")
	if distinct {
		if len(args) == 0 {
			r.fail("DISTINCT requires arguments")
		}
		w.WriteString("DISTINCT ")
	}
	r.writeList(w, args)
	w.WriteByte(')')
}

func (r *renderer) writeJSONPath(w sqlWriter, column ExprNode, path, prefix string) {
	r.check(sqllex.ValidatePath(path))
	r.writeRequired(w, column)
	w.write(".", prefix, path)
}

func (r *renderer) writeLike(w sqlWriter, e Like, op string) {
	w.WriteByte('(')
	r.writeRequired(w, e.Expr)
	w.WriteString(op)
	if e.PatternExpr != nil {
		r.writeRequired(w, e.PatternExpr)
	} else {
		r.writeParam(w, stringType, e.Pattern)
	}
	w.WriteByte(')')
}

func (r *renderer) writeSubquery(w sqlWriter, q *SelectPlan) {
	w.WriteByte('(')
	r.writeSelect(w, q, false)
	w.WriteByte(')')
}

func (r *renderer) writeWindow(w sqlWriter, call ExprNode, spec WindowSpec) {
	switch e := nodeValue(call).(type) {
	case Cast:
		if r.enter() {
			w.WriteString("CAST(")
			r.writeWindow(w, e.Expr, spec)
			w.write(" AS ", r.typ(e.TargetType), ")")
			r.depth--
		}
		return
	case FuncCall, ParametricFuncCall:
	default:
		r.fail("OVER requires a function call")
		return
	}
	r.writeRequired(w, call)
	w.WriteString(" OVER (")
	start := w.Len()
	if len(spec.PartitionBy) != 0 {
		w.WriteString("PARTITION BY ")
		r.writeList(w, spec.PartitionBy)
	}
	if len(spec.OrderBy) != 0 {
		if w.Len() != start {
			w.WriteByte(' ')
		}
		w.WriteString("ORDER BY ")
		r.writeOrder(w, spec.OrderBy)
	}
	if spec.Frame != nil {
		if w.Len() != start {
			w.WriteByte(' ')
		}
		w.WriteString(r.frame(*spec.Frame))
	}
	w.WriteByte(')')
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

func (r *renderer) writeInValues(w sqlWriter, e InValues, negated bool) {
	if len(e.Values) == 0 && len(e.Exprs) == 0 {
		if negated {
			w.WriteString("(1 = 1)")
			return
		}
		w.WriteString("(0 = 1)")
		return
	}
	op := " IN "
	if negated {
		op = " NOT IN "
	}
	w.WriteByte('(')
	r.writeRequired(w, e.Left)
	w.WriteString(op)
	if len(e.Exprs) != 0 {
		if len(e.Values) != 0 {
			r.fail("IN accepts either values or expressions")
			return
		}
		w.WriteByte('(')
		r.writeList(w, e.Exprs)
		w.WriteString("))")
		return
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
			return
		}
		for _, v := range e.Values[1:] {
			typ, err := InferType(v)
			if err != nil {
				r.check(err)
				return
			}
			if !typ.Equal(elem) {
				w.WriteByte('(')
				for j, value := range e.Values {
					w.separator(j)
					r.writeRequired(w, Param{Value: value})
				}
				w.WriteString("))")
				return
			}
		}
	}
	elem = chtype.UnwrapStorage(elem)
	array, err := arrayOf(elem)
	if err == nil {
		array, err = chtype.RebindParameterType(array, e.Values)
	}
	if err != nil {
		r.check(err)
		return
	}
	const budget = 40000
	start, size := 0, 1
	for i, value := range e.Values {
		// A one-element array uses the exact nested HTTP encoding.
		wire, err := chtype.FormatHTTPParam(array, []any{value})
		if err != nil {
			r.check(err)
			return
		}
		cost := utf16Size(wire[1:len(wire)-1]) + 1
		if i > start && size+cost > budget {
			if start == 0 {
				w.WriteString("arrayConcat(")
			}
			r.writeReboundParam(w, array, e.Values[start:i])
			if r.err != nil {
				return
			}
			w.WriteString(", ")
			start, size = i, 1
		}
		size += cost
	}
	r.writeReboundParam(w, array, e.Values[start:])
	if start != 0 {
		w.WriteByte(')')
	}
	w.WriteByte(')')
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
