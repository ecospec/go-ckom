package ir

import (
	"bytes"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"

	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/pool"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

func joinComma(parts []string) string { return strings.Join(parts, ", ") }

func (r *renderer) selectSQL(q *SelectPlan, root bool) string {
	w := pool.Buffer()
	defer pool.PutBuffer(w)
	r.writeSelect(w, q, root)
	return w.String()
}

func (r *renderer) writeSelect(w *bytes.Buffer, q *SelectPlan, root bool) {
	if !r.enter() {
		return
	}
	oldScope, oldQual := r.scope, r.unqualified
	defer func() {
		r.depth--
		r.scope, r.unqualified = oldScope, oldQual
	}()
	if q == nil {
		r.fail("missing SELECT plan")
		return
	}
	if q.From == nil && (len(q.Joins) != 0 || len(q.ArrayJoins) != 0) {
		r.fail("joins require a FROM source")
		return
	}
	r.unqualified = oldQual && q.From == nil
	scope := r.lower(q)
	r.scope = scope
	r.withSettings(q.Settings)
	if len(q.Unions) != 0 {
		w.WriteByte('(')
	}
	r.writeCTEs(w, scope)
	w.WriteString("SELECT ")
	if q.Distinct {
		w.WriteString("DISTINCT ")
	}
	projections := effectiveProjections(q)
	r.writeProjections(w, projections, root)
	if root {
		r.metadata.WithTotals = q.WithTotals
		r.metadata.JoinCount = len(q.Joins)
		if len(q.Joins) != 0 {
			r.metadata.Joins = make([]JoinMetadata, 0, len(q.Joins))
		}
	}
	if q.From != nil {
		w.WriteString(" FROM ")
		r.writeSource(w, *q.From, scope.sources[0], "")
		if root {
			r.metadata.RootSourceName = scope.sources[0].name
			if q.From.Table != nil {
				r.metadata.TableName = tableRef(q.From.Table).Name
			} else {
				r.metadata.TableName = q.From.TableRef.Name
			}
		}
	}
	for i, j := range q.Joins {
		b := scope.sources[i+1]
		r.writeJoin(w, j, b)
		if root {
			r.metadata.Joins = append(r.metadata.Joins, JoinMetadata{SourceID: b.id, SourceAlias: b.name, MatchMarker: j.MatchMarker})
		}
	}
	for _, j := range q.ArrayJoins {
		if len(j.Items) == 0 {
			r.fail("ARRAY JOIN requires expressions")
			return
		}
		if j.Left {
			w.WriteString(" LEFT")
		}
		w.WriteString(" ARRAY JOIN ")
		r.writeList(w, j.Items)
	}
	if r.writePredicateClause(w, " PREWHERE ", q.Prewhere) &&
		(q.From == nil || q.From.Table != nil && !tableEngine(*q.From.Table).SupportsPrewhere()) {
		r.fail("PREWHERE requires a compatible table source")
		return
	}
	r.writePredicateClause(w, " WHERE ", q.Where)
	if len(q.GroupBy) != 0 {
		w.WriteString(" GROUP BY ")
		r.writeList(w, q.GroupBy)
	}
	if q.WithTotals {
		if len(q.GroupBy) == 0 {
			r.fail("WITH TOTALS requires GROUP BY")
			return
		}
		w.WriteString(" WITH TOTALS")
	}
	r.writePredicateClause(w, " HAVING ", q.Having)
	if len(q.OrderBy) != 0 {
		w.WriteString(" ORDER BY ")
		r.writeOrder(w, q.OrderBy)
	}
	if l := q.LimitBy; l != nil {
		if len(l.By) == 0 {
			r.fail("LIMIT BY requires expressions")
			return
		}
		writeSQL(w, " LIMIT ", r.limit(l.Limit))
		if l.Offset != nil {
			writeSQL(w, " OFFSET ", r.limit(l.Offset))
		}
		w.WriteString(" BY ")
		r.writeList(w, l.By)
	}
	if q.Limit != nil {
		writeSQL(w, " LIMIT ", r.limit(q.Limit))
	}
	if q.Offset != nil {
		writeSQL(w, " OFFSET ", r.limit(q.Offset))
	}
	if len(q.Settings) != 0 {
		writeSQL(w, " SETTINGS ", r.renderSettings(q.Settings))
	}

	if len(q.Unions) == 0 {
		return
	}
	w.WriteByte(')')
	// UNION siblings only see the enclosing scope.
	r.scope = oldScope
	for _, u := range q.Unions {
		switch u.Kind {
		case UnionAll:
			w.WriteString(" UNION ALL ")
		case UnionDistinct:
			w.WriteString(" UNION DISTINCT ")
		default:
			r.fail("invalid UNION kind")
			return
		}
		if u.Query == nil {
			r.fail("missing UNION branch")
			return
		}
		other := effectiveProjections(u.Query)
		if len(projections) != 0 && len(other) != 0 && len(projections) != len(other) {
			r.fail("UNION projection count mismatch")
			return
		}
		r.writeSubquery(w, u.Query)
	}
}

func (r *renderer) writePredicateClause(w *bytes.Buffer, prefix string, nodes []ExprNode) bool {
	if len(nodes) == 0 {
		return false
	}
	start := w.Len()
	w.WriteString(prefix)
	r.writePredicate(w, nodes, " AND ")
	if w.Len() == start+len(prefix) {
		w.Truncate(start)
		return false
	}
	return true
}

func (r *renderer) writeProjections(w *bytes.Buffer, projections []Projection, root bool) {
	if len(projections) == 0 {
		if r.scope != nil && len(r.scope.sources) != 0 {
			w.WriteByte('*')
		} else {
			r.fail("SELECT requires projections or a FROM source")
		}
		return
	}
	if root {
		r.metadata.Projections = make([]ProjectionMetadata, 0, len(projections))
	}
	keys, aliases := make(map[string]bool), make(map[string]bool)
	for i, p := range projections {
		if i > 0 {
			w.WriteString(", ")
		}
		key, alias := projectionName(p)
		if alias != "" {
			if aliases[alias] || keys[key] {
				r.fail("duplicate projection key or alias %q", alias)
				return
			}
			keys[key], aliases[alias] = true, true
		}
		node := p.Expr
		if a, ok := nodeValue(node).(Alias); ok {
			r.check(sqllex.ValidateIdentifier(a.Alias))
			node = a.Expr
		}
		r.writeRequired(w, node)
		if c, ok := nodeValue(node).(ColumnRef); alias != "" && (!ok || c.Name != alias || p.Alias != "") {
			r.check(validatePath(alias))
			writeSQL(w, " AS `", alias, "`")
		}
		if root && r.err == nil {
			r.metadata.Projections = append(r.metadata.Projections, r.projectionMetadata(p, key, alias))
		}
	}
}

func (r *renderer) limit(n ExprNode) string {
	if l, ok := nodeValue(n).(Literal); ok {
		if l.IsNull || !nonnegativeInteger(l.Value) {
			return r.fail("limit or offset requires a nonnegative integer")
		}
	}
	return r.required(n)
}

func nonnegativeInteger(v any) bool {
	value, omitted, err := unwrap(v)
	if omitted || err != nil {
		return false
	}
	n := reflect.ValueOf(value)
	switch n.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return n.Int() >= 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	}
	_, err = strconv.ParseUint(fmt.Sprint(value), 10, 64)
	return err == nil
}

func (r *renderer) order(items []OrderExpr) string {
	w := pool.Buffer()
	defer pool.PutBuffer(w)
	r.writeOrder(w, items)
	return w.String()
}

func (r *renderer) writeOrder(w *bytes.Buffer, items []OrderExpr) {
	for i, item := range items {
		if i > 0 {
			w.WriteString(", ")
		}
		var direction string
		switch item.Direction {
		case OrderAsc:
			direction = " ASC"
		case OrderDesc:
			direction = " DESC"
		default:
			r.fail("invalid order direction")
			return
		}
		r.writeRequired(w, item.Expr)
		w.WriteString(direction)
	}
}

func (r *renderer) writeSource(w *bytes.Buffer, s TableSource, b sourceBinding, marker string) {
	kinds := 0
	for _, set := range []bool{s.Table != nil, s.TableRef != (TableRef{}), s.CTE != nil, s.Subquery != nil, s.TableFunc != nil} {
		if set {
			kinds++
		}
	}
	if kinds != 1 {
		r.fail("a source requires exactly one relation")
		return
	}
	if (s.Final || s.Sample != nil) && s.Table == nil && s.TableRef.Name == "" {
		r.fail("FINAL and SAMPLE require a table")
		return
	}
	if marker != "" {
		writeSQL(w, "(SELECT *, toUInt8(1) AS `", marker, "` FROM ")
	}
	var natural string
	query := s.Subquery
	switch {
	case s.Table != nil || s.TableRef.Name != "":
		ref := s.TableRef
		if s.Table != nil {
			ref = tableRef(s.Table)
			engine := tableEngine(*s.Table)
			switch {
			case s.Final && !engine.SupportsFinal():
				r.fail("table engine does not support FINAL")
				return
			case s.Sample != nil && (!engine.SupportsSampling() || s.Table.SampleBy == nil):
				r.fail("table requires a sampling key for SAMPLE")
				return
			}
		}
		if r.relations != nil {
			r.relations[ref] = true
		}
		if ref.Database != "" {
			r.writeIdent(w, ref.Database)
			w.WriteByte('.')
		}
		r.writeIdent(w, ref.Name)
		natural = ref.Name
	case s.CTE != nil:
		cte, _ := r.scope.findCTE(s.CTE)
		r.writeIdent(w, cte.name)
		natural, query = cte.name, cte.cte.Query
	case s.Subquery != nil:
		r.writeSubquery(w, s.Subquery)
	case s.TableFunc != nil:
		r.writeRequired(w, s.TableFunc)
	default:
		r.fail("missing table name")
		return
	}
	if b.name != "" && (b.name != natural || s.Alias != "" || s.Table != nil && s.Table.Alias != "") {
		w.WriteString(" AS ")
		r.writeIdent(w, b.name)
	}
	if s.Final {
		w.WriteString(" FINAL")
	}
	if s.Sample != nil {
		w.WriteString(" SAMPLE ")
		r.writeRequired(w, s.Sample.Ratio)
		if s.Sample.Offset != nil {
			w.WriteString(" OFFSET ")
			r.writeRequired(w, s.Sample.Offset)
		}
	}
	if marker != "" {
		if b.name == "" {
			r.fail("join match marker requires an addressable source")
		}
		if s.Table != nil {
			for _, c := range s.Table.Columns {
				if c.Name == marker {
					r.fail("join match marker %q duplicates a source column", marker)
				}
			}
		}
		if query != nil {
			for _, p := range effectiveProjections(query) {
				if _, name := projectionName(p); name == marker {
					r.fail("join match marker %q duplicates a source projection", marker)
				}
			}
		}
		r.check(sqllex.ValidateIdentifier(marker))
		w.WriteString(") AS ")
		r.writeIdent(w, b.name)
	}
}

func (r *renderer) writeJoin(w *bytes.Buffer, j JoinClause, b sourceBinding) {
	if j.Kind > JoinAsofLeft || j.Strictness > StrictnessAll {
		r.fail("invalid JOIN kind or strictness")
		return
	}
	if j.Strictness != StrictnessDefault && (j.Kind >= JoinCross || j.Kind == JoinFull && j.Strictness == StrictnessAny) {
		r.fail("JOIN strictness is incompatible with this kind")
		return
	}
	switch j.Kind {
	case JoinLeft, JoinRight, JoinFull, JoinAsofLeft:
		r.force("join_use_nulls", 1)
	}
	w.WriteByte(' ')
	if j.Global {
		w.WriteString("GLOBAL ")
	}
	writeSQL(w, [...]string{"INNER", "LEFT", "RIGHT", "FULL", "CROSS", "ASOF", "LEFT ASOF"}[j.Kind],
		[...]string{"", " ANY", " ALL"}[j.Strictness], " JOIN ")
	r.writeSource(w, j.Source, b, j.MatchMarker)
	if j.Kind == JoinCross {
		if j.On != nil {
			r.fail("CROSS JOIN forbids ON")
		}
		return
	}
	w.WriteString(" ON ")
	start := w.Len()
	r.writeExpr(w, j.On)
	if w.Len() == start {
		r.fail("JOIN requires a non-omitted ON predicate")
	}
}

func settingValue(value any) (string, error) {
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.String:
		return sqllex.QuoteSQLString(v.String()), nil
	case reflect.Bool:
		if v.Bool() {
			return "1", nil
		}
		return "0", nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(v.Int(), 10), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return strconv.FormatUint(v.Uint(), 10), nil
	case reflect.Float32, reflect.Float64:
		f := v.Float()
		if !math.IsNaN(f) && !math.IsInf(f, 0) {
			return strconv.FormatFloat(f, 'g', -1, v.Type().Bits()), nil
		}
	}
	return "", fmt.Errorf("ir: unsupported setting value %T", value)
}

func (r *renderer) renderSettings(settings []Setting) string {
	parts := make([]string, 0, len(settings))
	seen := make(map[string]bool)
	for _, s := range sortedSettings(settings) {
		if seen[s.Key] {
			return r.fail("duplicate setting %q", s.Key)
		}
		seen[s.Key] = true
		r.check(sqllex.ValidateIdentifierRole(s.Key, "setting"))
		var v string
		if s.Expr != nil {
			v = r.required(s.Expr)
		} else {
			var err error
			v, err = settingValue(s.Value)
			r.check(err)
		}
		parts = append(parts, s.Key+" = "+v)
	}
	return joinComma(parts)
}

func tableEngine(table TableDef) EngineDef {
	e := table.Engine
	if e.IsZero() {
		e.Kind = EngineMergeTree
		if table.Temporary {
			e.Kind = EngineMemory
		}
	}
	return e
}

func (c ColumnDef) generated() bool {
	return c.Role == ColumnMaterialized || c.Role == ColumnAlias ||
		c.DefaultMode == DefaultMaterialized || c.DefaultMode == DefaultAlias
}

func (c ColumnDef) nullable() bool { return chtype.IsNullable(c.Type) }
