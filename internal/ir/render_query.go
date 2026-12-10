package ir

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

func joinComma(parts []string) string { return strings.Join(parts, ", ") }

func (r *renderer) selectSQL(q *SelectPlan, root bool) string {
	w := borrowSQL()
	defer w.release()
	r.writeSelect(w, q, root)
	return w.String()
}

func (r *renderer) writeSelect(w sqlWriter, q *SelectPlan, root bool) {
	if !r.enter() {
		return
	}
	oldScope, oldQual := r.scope, r.unqualified
	var scope *sourceScope
	defer func() {
		r.depth--
		r.scope, r.unqualified = oldScope, oldQual
		if scope != nil {
			releaseScope(scope)
		}
	}()
	if q == nil {
		r.fail("missing SELECT plan")
		return
	}
	if q.Format != "" {
		if !root {
			r.fail("FORMAT is only allowed on top-level SELECT")
			return
		}
		r.check(sqllex.ValidateIdentifierRole(q.Format, "format"))
	}
	if q.Distinct && len(q.DistinctOn) != 0 {
		r.fail("SELECT cannot combine DISTINCT and DISTINCT ON")
		return
	}
	if q.From == nil && (len(q.Joins) != 0 || len(q.ArrayJoins) != 0) {
		r.fail("joins require a FROM source")
		return
	}
	r.unqualified = oldQual && q.From == nil
	scope = r.lower(q)
	r.scope = scope
	r.settings = append(r.settings, q.Settings...)
	if len(q.Unions) != 0 {
		w.WriteByte('(')
	}
	r.writeCTEs(w, scope)
	w.WriteString("SELECT ")
	if q.Distinct {
		w.WriteString("DISTINCT ")
	} else if len(q.DistinctOn) != 0 {
		w.WriteString("DISTINCT ON (")
		r.writeList(w, q.DistinctOn)
		w.WriteString(") ")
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
	r.writeGroupBy(w, q)
	r.writePredicateClause(w, " HAVING ", q.Having)
	r.writeNamedWindows(w, q.Windows)
	r.writePredicateClause(w, " QUALIFY ", q.Qualify)
	if q.OrderByAll {
		if len(q.OrderBy) != 0 {
			r.fail("ORDER BY ALL cannot combine with ORDER BY expressions")
			return
		}
		w.WriteString(" ORDER BY ALL")
		if q.OrderByAllDir != nil {
			switch *q.OrderByAllDir {
			case OrderAsc:
				w.WriteString(" ASC")
			case OrderDesc:
				w.WriteString(" DESC")
			default:
				r.fail("invalid order direction")
				return
			}
		}
		if q.OrderByAllNulls != OrderNullsDefault {
			r.writeOrderNulls(w, q.OrderByAllNulls)
		}
	} else if len(q.OrderBy) != 0 {
		w.WriteString(" ORDER BY ")
		r.writeOrder(w, q.OrderBy)
	}
	if q.Interpolate != nil {
		if len(q.OrderBy) == 0 && !q.OrderByAll {
			r.fail("INTERPOLATE requires ORDER BY")
			return
		}
		w.WriteString(" INTERPOLATE")
		if len(q.Interpolate.Items) != 0 {
			w.WriteString(" (")
			for i, item := range q.Interpolate.Items {
				w.separator(i)
				r.writeIdent(w, item.Column)
				w.WriteString(" AS ")
				r.writeRequired(w, item.Expr)
			}
			w.WriteByte(')')
		}
	}
	if l := q.LimitBy; l != nil {
		if len(l.By) == 0 {
			r.fail("LIMIT BY requires expressions")
			return
		}
		r.writeLimit(w, " LIMIT ", l.Limit)
		if l.Offset != nil {
			r.writeLimit(w, " OFFSET ", l.Offset)
		}
		w.WriteString(" BY ")
		r.writeList(w, l.By)
	}
	if q.Limit != nil && q.Fetch != nil {
		r.fail("cannot combine LIMIT and FETCH")
		return
	}
	if q.LimitWithTies && q.Limit == nil {
		r.fail("WITH TIES requires LIMIT")
		return
	}
	if q.Limit != nil {
		r.writeLimit(w, " LIMIT ", q.Limit)
		if q.Offset != nil {
			r.writeLimit(w, " OFFSET ", q.Offset)
		}
		if q.LimitWithTies {
			w.WriteString(" WITH TIES")
		}
	} else if q.Fetch != nil {
		if q.Offset != nil {
			r.writeLimit(w, " OFFSET ", q.Offset)
			w.WriteString(" ROWS")
		}
		w.WriteString(" FETCH ")
		if q.Fetch.Next {
			w.WriteString("NEXT ")
		} else {
			w.WriteString("FIRST ")
		}
		if q.Fetch.Count == nil {
			r.fail("FETCH requires a row count")
			return
		}
		r.writeLimit(w, "", q.Fetch.Count)
		if q.Fetch.WithTies {
			w.WriteString(" ROWS WITH TIES")
		} else {
			w.WriteString(" ROWS ONLY")
		}
	} else if q.Offset != nil {
		r.writeLimit(w, " OFFSET ", q.Offset)
	}
	if len(q.Settings) != 0 {
		r.writeSettings(w, " SETTINGS ", q.Settings)
	}

	if len(q.Unions) == 0 {
		if root && q.Format != "" {
			w.write(" FORMAT ", q.Format)
		}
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
		case UnionBare:
			w.WriteString(" UNION ")
		case UnionExceptAll:
			w.WriteString(" EXCEPT ALL ")
		case UnionExceptDistinct:
			w.WriteString(" EXCEPT DISTINCT ")
		case UnionExceptBare:
			w.WriteString(" EXCEPT ")
		case UnionIntersectAll:
			w.WriteString(" INTERSECT ALL ")
		case UnionIntersectDistinct:
			w.WriteString(" INTERSECT DISTINCT ")
		case UnionIntersectBare:
			w.WriteString(" INTERSECT ")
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
	if root && q.Format != "" {
		w.write(" FORMAT ", q.Format)
	}
}

func (r *renderer) writeGroupBy(w sqlWriter, q *SelectPlan) {
	if q.WithRollup && q.WithCube {
		r.fail("GROUP BY cannot combine WITH ROLLUP and WITH CUBE")
		return
	}
	switch q.GroupByMode {
	case GroupByOrdinary:
		if len(q.GroupingSets) != 0 {
			r.fail("GroupingSets requires GroupByGroupingSets mode")
			return
		}
		if len(q.GroupBy) != 0 {
			w.WriteString(" GROUP BY ")
			r.writeList(w, q.GroupBy)
		}
	case GroupByAll:
		if len(q.GroupBy) != 0 || len(q.GroupingSets) != 0 || q.WithRollup || q.WithCube {
			r.fail("GROUP BY ALL cannot combine with expressions or modifiers")
			return
		}
		w.WriteString(" GROUP BY ALL")
	case GroupByRollup:
		if len(q.GroupBy) == 0 || len(q.GroupingSets) != 0 || q.WithRollup || q.WithCube {
			r.fail("GROUP BY ROLLUP requires expressions")
			return
		}
		w.WriteString(" GROUP BY ROLLUP(")
		r.writeList(w, q.GroupBy)
		w.WriteByte(')')
	case GroupByCube:
		if len(q.GroupBy) == 0 || len(q.GroupingSets) != 0 || q.WithRollup || q.WithCube {
			r.fail("GROUP BY CUBE requires expressions")
			return
		}
		w.WriteString(" GROUP BY CUBE(")
		r.writeList(w, q.GroupBy)
		w.WriteByte(')')
	case GroupByGroupingSets:
		if len(q.GroupingSets) == 0 || len(q.GroupBy) != 0 || q.WithRollup || q.WithCube {
			r.fail("GROUP BY GROUPING SETS requires sets")
			return
		}
		w.WriteString(" GROUP BY GROUPING SETS (")
		for i, set := range q.GroupingSets {
			w.separator(i)
			w.WriteByte('(')
			r.writeList(w, set)
			w.WriteByte(')')
		}
		w.WriteByte(')')
	default:
		r.fail("invalid GROUP BY mode")
		return
	}
	if q.WithRollup {
		if len(q.GroupBy) == 0 || q.GroupByMode != GroupByOrdinary {
			r.fail("WITH ROLLUP requires GROUP BY expressions")
			return
		}
		w.WriteString(" WITH ROLLUP")
	}
	if q.WithCube {
		if len(q.GroupBy) == 0 || q.GroupByMode != GroupByOrdinary {
			r.fail("WITH CUBE requires GROUP BY expressions")
			return
		}
		w.WriteString(" WITH CUBE")
	}
	if q.WithTotals {
		if len(q.GroupBy) == 0 && q.GroupByMode == GroupByOrdinary && len(q.GroupingSets) == 0 {
			r.fail("WITH TOTALS requires GROUP BY")
			return
		}
		w.WriteString(" WITH TOTALS")
	}
}

func (r *renderer) writeNamedWindows(w sqlWriter, windows []NamedWindow) {
	if len(windows) == 0 {
		return
	}
	seen := make(map[string]bool, len(windows))
	w.WriteString(" WINDOW ")
	for i, win := range windows {
		w.separator(i)
		if seen[win.Name] {
			r.fail("duplicate WINDOW %q", win.Name)
			return
		}
		seen[win.Name] = true
		r.writeIdent(w, win.Name)
		w.WriteString(" AS (")
		r.writeWindowSpecContent(w, win.Spec)
		w.WriteByte(')')
	}
}

func (r *renderer) writePredicateClause(w sqlWriter, prefix string, nodes []ExprNode) bool {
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

func (r *renderer) writeProjections(w sqlWriter, projections []Projection, root bool) {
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
		w.separator(i)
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
		switch nodeValue(node).(type) {
		case StarExpr, ColumnsExpr:
			alias = ""
		default:
			if c, ok := nodeValue(node).(ColumnRef); alias != "" && (!ok || c.Name != alias || p.Alias != "") {
				r.check(sqllex.ValidatePath(alias))
				w.write(" AS `", alias, "`")
			}
		}
		if root && r.err == nil {
			r.metadata.Projections = append(r.metadata.Projections, r.projectionMetadata(p, key, alias))
		}
	}
}

func (r *renderer) writeLimit(w sqlWriter, prefix string, n ExprNode) {
	if l, ok := nodeValue(n).(Literal); ok {
		if l.IsNull || !nonnegativeInteger(l.Value) {
			r.fail("limit or offset requires a nonnegative integer")
			return
		}
	}
	w.WriteString(prefix)
	r.writeRequired(w, n)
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

func (r *renderer) writeOrder(w sqlWriter, items []OrderExpr) {
	for i, item := range items {
		w.separator(i)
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
		if item.Nulls != OrderNullsDefault {
			r.writeOrderNulls(w, item.Nulls)
		}
		if item.Collate != "" {
			if !sqllex.ValidPlainText(item.Collate) {
				r.fail("invalid COLLATE locale")
				return
			}
			w.write(" COLLATE ", sqllex.QuoteSQLString(item.Collate))
		}
		if f := item.WithFill; f != nil {
			w.WriteString(" WITH FILL")
			if f.From != nil {
				w.WriteString(" FROM ")
				r.writeRequired(w, f.From)
			}
			if f.To != nil {
				w.WriteString(" TO ")
				r.writeRequired(w, f.To)
			}
			if f.Step != nil {
				w.WriteString(" STEP ")
				r.writeRequired(w, f.Step)
			}
			if f.Staleness != nil {
				w.WriteString(" STALENESS ")
				r.writeRequired(w, f.Staleness)
			}
		}
	}
}

func (r *renderer) writeOrderNulls(w sqlWriter, nulls OrderNulls) {
	switch nulls {
	case OrderNullsFirst:
		w.WriteString(" NULLS FIRST")
	case OrderNullsLast:
		w.WriteString(" NULLS LAST")
	default:
		r.fail("invalid ORDER BY NULLS option")
	}
}

func (r *renderer) writeSource(w sqlWriter, s TableSource, b sourceBinding, marker string) {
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
		w.write("(SELECT *, toUInt8(1) AS `", marker, "` FROM ")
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

func (r *renderer) writeJoin(w sqlWriter, j JoinClause, b sourceBinding) {
	if j.Kind > JoinPaste || j.Strictness > StrictnessAnti {
		r.fail("invalid JOIN kind or strictness")
		return
	}
	if j.Kind == JoinPaste {
		if j.Global || j.Natural || j.Strictness != StrictnessDefault || j.On != nil || len(j.Using) != 0 {
			r.fail("PASTE JOIN forbids GLOBAL, NATURAL, strictness, ON, and USING")
			return
		}
		w.WriteString(" PASTE JOIN ")
		r.writeSource(w, j.Source, b, j.MatchMarker)
		return
	}
	if j.Strictness != StrictnessDefault {
		switch j.Strictness {
		case StrictnessAny, StrictnessAll:
			if j.Kind >= JoinCross || j.Kind == JoinFull && j.Strictness == StrictnessAny {
				r.fail("JOIN strictness is incompatible with this kind")
				return
			}
		case StrictnessSemi, StrictnessAnti:
			if j.Kind != JoinInner && j.Kind != JoinLeft && j.Kind != JoinRight {
				r.fail("SEMI and ANTI strictness require INNER, LEFT, or RIGHT JOIN")
				return
			}
		}
	}
	if j.Natural {
		if j.Kind == JoinCross || j.Kind == JoinAsof || j.Kind == JoinAsofLeft {
			r.fail("NATURAL JOIN is incompatible with CROSS or ASOF JOIN")
			return
		}
		if j.On != nil || len(j.Using) != 0 {
			r.fail("NATURAL JOIN forbids ON and USING")
			return
		}
	}
	if len(j.Using) != 0 && j.On != nil {
		r.fail("JOIN cannot combine ON and USING")
		return
	}
	if j.Strictness != StrictnessSemi && j.Strictness != StrictnessAnti {
		switch j.Kind {
		case JoinLeft, JoinRight, JoinFull, JoinAsofLeft:
			r.force("join_use_nulls", 1)
		}
	}
	w.WriteByte(' ')
	if j.Global {
		w.WriteString("GLOBAL ")
	}
	if j.Natural {
		w.WriteString("NATURAL ")
	}
	w.write([...]string{"INNER", "LEFT", "RIGHT", "FULL", "CROSS", "ASOF", "LEFT ASOF"}[j.Kind],
		[...]string{"", " ANY", " ALL", " SEMI", " ANTI"}[j.Strictness], " JOIN ")
	r.writeSource(w, j.Source, b, j.MatchMarker)
	if j.Kind == JoinCross {
		if j.On != nil || len(j.Using) != 0 {
			r.fail("CROSS JOIN forbids ON and USING")
		}
		return
	}
	if j.Natural {
		return
	}
	if len(j.Using) != 0 {
		w.WriteString(" USING (")
		for i, col := range j.Using {
			w.separator(i)
			r.writeIdent(w, col)
		}
		w.WriteByte(')')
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
	text, ok := sqllex.SettingText(value, true)
	if !ok {
		return "", fmt.Errorf("ir: unsupported setting value %T", value)
	}
	if reflect.ValueOf(value).Kind() == reflect.String {
		return sqllex.QuoteSQLString(text), nil
	}
	return text, nil
}

func (r *renderer) writeSettings(w sqlWriter, prefix string, settings []Setting) {
	w.WriteString(prefix)
	sorted := sortedSettings(settings)
	for i, s := range sorted {
		if i > 0 && sorted[i-1].Key == s.Key {
			r.fail("duplicate setting %q", s.Key)
			return
		}
		r.check(sqllex.ValidateIdentifierRole(s.Key, "setting"))
		w.separator(i)
		w.write(s.Key, " = ")
		if s.Expr != nil {
			r.writeRequired(w, s.Expr)
		} else {
			v, err := settingValue(s.Value)
			r.check(err)
			w.WriteString(v)
		}
	}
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
