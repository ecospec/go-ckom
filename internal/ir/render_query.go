package ir

import (
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"

	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

func joinComma(parts []string) string { return strings.Join(parts, ", ") }

func (r *renderer) selectSQL(q *SelectPlan, root bool) string {
	if !r.enter() {
		return ""
	}
	oldScope, oldQual := r.scope, r.unqualified
	defer func() {
		r.depth--
		r.scope, r.unqualified = oldScope, oldQual
	}()
	if q == nil {
		return r.fail("missing SELECT plan")
	}
	if q.From == nil && (len(q.Joins) != 0 || len(q.ArrayJoins) != 0) {
		return r.fail("joins require a FROM source")
	}
	r.unqualified = oldQual && q.From == nil
	scope := r.lower(q)
	r.scope = scope
	r.withSettings(q.Settings)
	var sql strings.Builder
	sql.WriteString(r.renderCTEs(scope))
	sql.WriteString("SELECT ")
	if q.Distinct {
		sql.WriteString("DISTINCT ")
	}
	projections := effectiveProjections(q)
	sql.WriteString(r.project(projections, root))
	if root {
		r.metadata.WithTotals = q.WithTotals
		r.metadata.JoinCount = len(q.Joins)
	}
	if q.From != nil {
		sql.WriteString(" FROM " + r.source(*q.From, scope.sources[0], ""))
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
		sql.WriteString(r.join(j, b))
		if root {
			r.metadata.Joins = append(r.metadata.Joins, JoinMetadata{SourceID: b.id, SourceAlias: b.name, MatchMarker: j.MatchMarker})
		}
	}
	for _, j := range q.ArrayJoins {
		if len(j.Items) == 0 {
			return r.fail("ARRAY JOIN requires expressions")
		}
		if j.Left {
			sql.WriteString(" LEFT")
		}
		sql.WriteString(" ARRAY JOIN " + r.list(j.Items))
	}
	if p := r.predicate(q.Prewhere, " AND "); p != "" {
		if q.From == nil || q.From.Table != nil && !tableEngine(*q.From.Table).SupportsPrewhere() {
			return r.fail("PREWHERE requires a compatible table source")
		}
		sql.WriteString(" PREWHERE " + p)
	}
	if p := r.predicate(q.Where, " AND "); p != "" {
		sql.WriteString(" WHERE " + p)
	}
	if len(q.GroupBy) != 0 {
		sql.WriteString(" GROUP BY " + r.list(q.GroupBy))
	}
	if q.WithTotals {
		if len(q.GroupBy) == 0 {
			return r.fail("WITH TOTALS requires GROUP BY")
		}
		sql.WriteString(" WITH TOTALS")
	}
	if p := r.predicate(q.Having, " AND "); p != "" {
		sql.WriteString(" HAVING " + p)
	}
	if len(q.OrderBy) != 0 {
		sql.WriteString(" ORDER BY " + r.order(q.OrderBy))
	}
	if q.LimitBy != nil {
		l := q.LimitBy
		if len(l.By) == 0 {
			return r.fail("LIMIT BY requires expressions")
		}
		limit := r.limit(l.Limit)
		if l.Offset != nil {
			limit += " OFFSET " + r.limit(l.Offset)
		}
		sql.WriteString(" LIMIT " + limit + " BY " + r.list(l.By))
	}
	if q.Limit != nil {
		sql.WriteString(" LIMIT " + r.limit(q.Limit))
	}
	if q.Offset != nil {
		sql.WriteString(" OFFSET " + r.limit(q.Offset))
	}
	if len(q.Settings) != 0 {
		sql.WriteString(" SETTINGS " + r.renderSettings(q.Settings))
	}

	if len(q.Unions) == 0 {
		return sql.String()
	}
	head := "(" + sql.String() + ")"
	sql = strings.Builder{}
	sql.WriteString(head)
	// UNION siblings share the enclosing scope, rather than each other's sources.
	r.scope = oldScope
	for _, u := range q.Unions {
		var op string
		switch u.Kind {
		case UnionAll:
			op = " UNION ALL "
		case UnionDistinct:
			op = " UNION DISTINCT "
		default:
			return r.fail("invalid UNION kind")
		}
		if u.Query == nil {
			return r.fail("missing UNION branch")
		}
		other := effectiveProjections(u.Query)
		if len(projections) != 0 && len(other) != 0 && len(projections) != len(other) {
			return r.fail("UNION projection count mismatch")
		}
		sql.WriteString(op + r.subquery(u.Query))
	}
	return sql.String()
}

func (r *renderer) project(projections []Projection, root bool) string {
	if len(projections) == 0 {
		if r.scope != nil && len(r.scope.sources) != 0 {
			return "*"
		}
		return r.fail("SELECT requires projections or a FROM source")
	}
	out := make([]string, 0, len(projections))
	keys, aliases := make(map[string]bool), make(map[string]bool)
	for _, p := range projections {
		key, alias := projectionName(p)
		if alias != "" {
			if aliases[alias] || keys[key] {
				return r.fail("duplicate projection key or alias %q", alias)
			}
			keys[key], aliases[alias] = true, true
		}
		node := p.Expr
		if a, ok := nodeValue(node).(Alias); ok {
			r.ident(a.Alias)
			node = a.Expr
		}
		sql := r.required(node)
		if c, ok := nodeValue(node).(ColumnRef); alias != "" && (!ok || c.Name != alias || p.Alias != "") {
			sql += " AS " + r.physical(alias)
		}
		out = append(out, sql)
		if root && r.err == nil {
			r.metadata.Projections = append(r.metadata.Projections, r.projectionMetadata(p, key, alias))
		}
	}
	return joinComma(out)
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
	out := make([]string, 0, len(items))
	for _, item := range items {
		var direction string
		switch item.Direction {
		case OrderAsc:
			direction = " ASC"
		case OrderDesc:
			direction = " DESC"
		default:
			return r.fail("invalid order direction")
		}
		out = append(out, r.required(item.Expr)+direction)
	}
	return joinComma(out)
}

func (r *renderer) source(s TableSource, b sourceBinding, marker string) string {
	kinds := 0
	for _, set := range []bool{s.Table != nil, s.TableRef != (TableRef{}), s.CTE != nil, s.Subquery != nil, s.TableFunc != nil} {
		if set {
			kinds++
		}
	}
	if kinds != 1 {
		return r.fail("a source requires exactly one relation")
	}
	if (s.Final || s.Sample != nil) && s.Table == nil && s.TableRef.Name == "" {
		return r.fail("FINAL and SAMPLE require a table")
	}
	var sql, natural, alias string
	switch {
	case s.Table != nil || s.TableRef.Name != "":
		ref := s.TableRef
		if s.Table != nil {
			ref = tableRef(s.Table)
			engine := tableEngine(*s.Table)
			switch {
			case s.Final && !engine.SupportsFinal():
				return r.fail("table engine does not support FINAL")
			case s.Sample != nil && (!engine.SupportsSampling() || s.Table.SampleBy == nil):
				return r.fail("table requires a sampling key for SAMPLE")
			}
		}
		if r.relations != nil {
			r.relations[ref] = true
		}
		sql, natural = r.relation(ref), ref.Name
	case s.CTE != nil:
		cte, _ := r.scope.findCTE(s.CTE)
		sql, natural = r.ident(cte.name), cte.name
	case s.Subquery != nil:
		sql = r.subquery(s.Subquery)
	case s.TableFunc != nil:
		sql = r.required(s.TableFunc)
	default:
		return r.fail("missing table name")
	}
	if b.name != "" && (b.name != natural || s.Alias != "" || s.Table != nil && s.Table.Alias != "") {
		alias = " AS " + r.ident(b.name)
	}
	var modifiers string
	if s.Final {
		modifiers = " FINAL"
	}
	if s.Sample != nil {
		modifiers += " SAMPLE " + r.required(s.Sample.Ratio)
		if s.Sample.Offset != nil {
			modifiers += " OFFSET " + r.required(s.Sample.Offset)
		}
	}
	if marker != "" {
		if b.name == "" {
			return r.fail("join match marker requires an addressable source")
		}
		if s.Table != nil {
			for _, c := range s.Table.Columns {
				if c.Name == marker {
					return r.fail("join match marker %q duplicates a source column", marker)
				}
			}
		}
		query := s.Subquery
		if s.CTE != nil {
			cte, _ := r.scope.findCTE(s.CTE)
			query = cte.cte.Query
		}
		if query != nil {
			for _, p := range effectiveProjections(query) {
				if _, name := projectionName(p); name == marker {
					return r.fail("join match marker %q duplicates a source projection", marker)
				}
			}
		}
		return "(SELECT *, toUInt8(1) AS " + r.ident(marker) + " FROM " + sql + alias + modifiers + ") AS " + r.ident(b.name)
	}
	return sql + alias + modifiers
}

func (r *renderer) join(j JoinClause, b sourceBinding) string {
	if j.Kind > JoinAsofLeft || j.Strictness > StrictnessAll {
		return r.fail("invalid JOIN kind or strictness")
	}
	if j.Strictness != StrictnessDefault && (j.Kind >= JoinCross || j.Kind == JoinFull && j.Strictness == StrictnessAny) {
		return r.fail("JOIN strictness is incompatible with this kind")
	}
	switch j.Kind {
	case JoinLeft, JoinRight, JoinFull, JoinAsofLeft:
		r.force("join_use_nulls", 1)
	}
	sql := " "
	if j.Global {
		sql += "GLOBAL "
	}
	sql += [...]string{"INNER", "LEFT", "RIGHT", "FULL", "CROSS", "ASOF", "LEFT ASOF"}[j.Kind]
	sql += [...]string{"", " ANY", " ALL"}[j.Strictness] + " JOIN " + r.source(j.Source, b, j.MatchMarker)
	if j.Kind == JoinCross {
		if j.On != nil {
			return r.fail("CROSS JOIN forbids ON")
		}
		return sql
	}
	condition := r.expr(j.On)
	if condition == "" {
		return r.fail("JOIN requires a non-omitted ON predicate")
	}
	return sql + " ON " + condition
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
