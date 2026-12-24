package query

import (
	"bytes"
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/schema"
)

var nextCTESourceID atomic.Uint64

type (
	AnyQuery interface {
		ast.QueryNode
		ToSQL(opts ...CompileOption) (CompiledPlan, error)
	}
	CTEDef  interface{ cteNode() cteSpec }
	cteSpec struct {
		Name     string
		Scalar   ast.Expr
		Query    ast.QueryNode
		SourceID uint64
		colSrc   *ast.ColSource
	}
	TableCTE         struct{ spec cteSpec }
	ScalarRef[T any] struct {
		expr.Expr[T]
		spec cteSpec
	}
	SubqueryRef struct {
		sourceID uint64
		colSrc   *ast.ColSource
		alias    string
		q        AnyQuery
	}
	JoinOption func(*joinStep)
	joinStep   struct {
		joinType, strictness string
		rel                  ast.Relation
		on                   ast.Expr
		using                []string
		autoCTE              CTEDef
	}
	namedWindow struct {
		name string
		spec ast.WindowSpecNode
	}
	queryCore struct {
		distinct, withTotals, joinUseDefaults bool
		hasLimit, hasOffset                   bool
		limit, offset                         uint64
		prewheres, wheres, groupBy            []ast.Expr
		havings, qualifies                    []ast.Expr
		orderBy                               []ast.OrderNode
		projections                           []expr.SelectItem
		from                                  ast.Relation
		fromAutoCTE                           CTEDef
		steps                                 []joinStep
		windows                               []namedWindow
		settings                              []SettingKV
		externalTables                        []ExternalTableSpec
		format                                string
		err                                   error
	}
	Query[C schema.Cap] struct{ core queryCore }
	planMeta            struct {
		externalTables []ExternalTableSpec
		extByName      map[string]ExternalTableSpec
		userSettings   []SettingKV
		settingIdx     map[string]int
		requiredCaps   DriverCapabilities
	}
	nullableSource struct {
		id   uint64
		name string
	}
)

func CTE(name string, q AnyQuery) TableCTE {
	id := nextCTESourceID.Add(1) + 1_000_000
	return TableCTE{cteSpec{name, nil, q, id, &ast.ColSource{ID: id, Name: name}}}
}
func (c TableCTE) cteNode() cteSpec { return c.spec }
func (c TableCTE) RelationAST() ast.Relation {
	return ast.Relation{SourceID: c.spec.SourceID, Name: c.spec.Name, IsCTE: true}
}
func (c TableCTE) Col[T any](col expr.TypedExpr[T]) expr.Expr[T] { return relCol(c.spec.colSrc, col) }
func relCol[T any](src *ast.ColSource, col expr.TypedExpr[T]) expr.Expr[T] {
	d := col.TypeDesc()
	return expr.FromAST[T](ast.ColNode(src, exprColName(col), d, 0), d)
}
func ScalarCTE[T any](name string, ex expr.TypedExpr[T]) ScalarRef[T] {
	d, spec := ex.TypeDesc(), cteSpec{Name: name, Scalar: ex.ExprAST()}
	return ScalarRef[T]{expr.FromAST[T](ast.ScalarCTENode(name, d, spec), d), spec}
}
func (s ScalarRef[T]) cteNode() cteSpec { return s.spec }
func (e ExternalTableSpec) RelationAST() ast.Relation {
	return ast.Relation{SourceID: e.sourceID, Name: e.Name}
}
func (e ExternalTableSpec) Col[T any](col expr.TypedExpr[T]) expr.Expr[T] {
	return relCol(&ast.ColSource{ID: e.sourceID, Name: e.Name}, col)
}
func Subquery(alias string, q AnyQuery) SubqueryRef {
	id := nextCTESourceID.Add(1) + 2_000_000
	return SubqueryRef{id, &ast.ColSource{ID: id, Name: alias}, alias, q}
}
func (s SubqueryRef) RelationAST() ast.Relation {
	return ast.Relation{SourceID: s.sourceID, Alias: s.alias, Subquery: s.q}
}
func (s SubqueryRef) Col[T any](col expr.TypedExpr[T]) expr.Expr[T] { return relCol(s.colSrc, col) }

func exprColName(ex expr.AnyExpr) string {
	if a := ex.AliasName(); a != "" {
		return a
	}
	n := ex.ExprAST()
	if n != nil && n.Kind == ast.KindLiftedNull {
		n = n.Left
	}
	if n != nil && (n.Kind == ast.KindCol || n.Kind == ast.KindAliasRef || n.Kind == ast.KindScalarCTE || n.Kind == ast.KindAlias) {
		return n.Name
	}
	return ""
}
func exprSourceID(ex expr.AnyExpr) uint64 {
	n := ex.ExprAST()
	for n != nil && (n.Kind == ast.KindAlias || n.Kind == ast.KindLiftedNull) {
		n = n.Left
	}
	return n.ColSourceID()
}

func Semi() JoinOption { return func(j *joinStep) { j.strictness = "SEMI" } }
func Using(cols ...expr.AnyExpr) JoinOption {
	return func(j *joinStep) {
		for _, c := range cols {
			if nm := exprColName(c); nm != "" {
				j.using = append(j.using, nm)
			}
		}
	}
}

func From[C schema.Cap](src schema.TableSource[C]) Query[C] {
	var err error
	if v, ok := src.(interface{ Validate() error }); ok {
		err = v.Validate()
	} else {
		err = src.TableMetaInfo().Err
	}
	return Query[C]{queryCore{from: src.RelationAST(), err: err}}
}
func FromSubquery(sub SubqueryRef) Query[schema.CapPlain] {
	return Query[schema.CapPlain]{queryCore{from: sub.RelationAST()}}
}
func FromExternalTable(ext ExternalTableSpec) Query[schema.CapPlain] {
	return Query[schema.CapPlain]{queryCore{from: ext.RelationAST(), externalTables: []ExternalTableSpec{ext}, err: ext.err}}
}
func FromCTE(cte interface {
	CTEDef
	ast.RelationSource
}) Query[schema.CapPlain] {
	return Query[schema.CapPlain]{queryCore{from: cte.RelationAST(), fromAutoCTE: cte}}
}
func Final[C schema.FinalizableCap](q Query[C], _ ...struct{}) Query[C] {
	q.core.from.Final = true
	return q
}
func Prewhere[C schema.MergeTreeCap](q Query[C], preds ...expr.Bool) Query[C] {
	q.core.prewheres = appendPreds(q.core.prewheres, preds)
	return q
}
func Sample[C schema.MergeTreeCap](q Query[C], ratioAndOffset ...float64) Query[C] {
	bad := func(v float64, strict bool) bool {
		return math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || (strict && v == 0)
	}
	if n := len(ratioAndOffset); n == 0 || n > 2 || bad(ratioAndOffset[0], true) || (n == 2 && bad(ratioAndOffset[1], false)) {
		q.core.err = cmp.Or(q.core.err, fmt.Errorf("query.Sample: invalid ratio/offset"))
		return q
	}
	q.core.from.HasSample, q.core.from.SampleRatio = true, ratioAndOffset[0]
	if len(ratioAndOffset) == 2 {
		q.core.from.HasOffset, q.core.from.SampleOffset = true, ratioAndOffset[1]
	}
	return q
}

func appendSlice[T any](dst []T, more ...T) []T { return append(slices.Clip(dst), more...) }
func appendMapped[T, U any](dst []U, items []T, fn func(T) U) []U {
	out := slices.Grow(slices.Clip(dst), len(items))
	for _, it := range items {
		out = append(out, fn(it))
	}
	return out
}
func appendPreds(dst []ast.Expr, preds []expr.Bool) []ast.Expr {
	out := slices.Clip(dst)
	for _, p := range preds {
		if !p.IsOmitted() && p.ExprAST() != nil {
			out = append(out, p.ExprAST())
		}
	}
	return out
}
func (c queryCore) addJoin(kind string, rel ast.RelationSource, on expr.Bool, opts ...JoinOption) queryCore {
	if ts, ok := rel.(interface{ TableMetaInfo() schema.TableInfo }); ok {
		c.err = cmp.Or(c.err, ts.TableMetaInfo().Err)
	}
	if ext, ok := rel.(ExternalTableSpec); ok {
		c.err = cmp.Or(c.err, ext.err)
		c.externalTables = append(slices.Clip(c.externalTables), ext)
	}
	st := joinStep{joinType: kind, rel: rel.RelationAST()}
	if !on.IsOmitted() && on.ExprAST() != nil {
		st.on = on.ExprAST()
	}
	if cte, ok := rel.(CTEDef); ok {
		st.autoCTE = cte
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&st)
		}
	}
	c.steps = append(slices.Clip(c.steps), st)
	return c
}

func (q Query[C]) Pipe[A any](fn func(Query[C], ...A) Query[C], args ...A) Query[C] {
	if fn == nil {
		return q
	}
	return fn(q, args...)
}
func (q Query[C]) PipeWhen(cond bool, fn func(Query[C]) Query[C]) Query[C] {
	if !cond || fn == nil {
		return q
	}
	return fn(q)
}
func (q Query[C]) Distinct() Query[C] { q.core.distinct = true; return q }
func (q Query[C]) Select(cols ...expr.SelectItem) Query[C] {
	q.core.projections = appendSlice(q.core.projections, cols...)
	return q
}
func (q Query[C]) InnerJoin(rel ast.RelationSource, on expr.Bool, opts ...JoinOption) Query[C] {
	q.core = q.core.addJoin("INNER", rel, on, opts...)
	return q
}
func (q Query[C]) LeftJoin(rel ast.RelationSource, on expr.Bool, opts ...JoinOption) Query[C] {
	q.core = q.core.addJoin("LEFT", rel, on, opts...)
	return q
}
func (q Query[C]) RightJoin(rel ast.RelationSource, on expr.Bool, opts ...JoinOption) Query[C] {
	q.core = q.core.addJoin("RIGHT", rel, on, opts...)
	return q
}
func (q Query[C]) FullJoin(rel ast.RelationSource, on expr.Bool, opts ...JoinOption) Query[C] {
	q.core = q.core.addJoin("FULL OUTER", rel, on, opts...)
	return q
}
func (q Query[C]) JoinUseDefaults() Query[C] { q.core.joinUseDefaults = true; return q }
func (q Query[C]) Where(preds ...expr.Bool) Query[C] {
	q.core.wheres = appendPreds(q.core.wheres, preds)
	return q
}
func (q Query[C]) GroupBy(cols ...expr.AnyExpr) Query[C] {
	q.core.groupBy = appendMapped(q.core.groupBy, cols, expr.AnyExpr.ExprAST)
	return q
}
func (q Query[C]) WithTotals() Query[C] { q.core.withTotals = true; return q }
func (q Query[C]) Having(preds ...expr.Bool) Query[C] {
	q.core.havings = appendPreds(q.core.havings, preds)
	return q
}
func (q Query[C]) Window(name string, spec expr.WindowSpec) Query[C] {
	q.core.windows = append(slices.Clip(q.core.windows), namedWindow{name, spec.SpecAST()})
	return q
}
func (q Query[C]) Qualify(preds ...expr.Bool) Query[C] {
	q.core.qualifies = appendPreds(q.core.qualifies, preds)
	return q
}
func (q Query[C]) OrderBy(orders ...expr.Order) Query[C] {
	q.core.orderBy = appendMapped(q.core.orderBy, orders, expr.Order.OrderAST)
	return q
}
func (q Query[C]) Limit(n uint64) Query[C] {
	q.core.hasLimit, q.core.limit = true, n
	return q
}
func (q Query[C]) Offset(n uint64) Query[C] {
	q.core.hasOffset, q.core.offset = true, n
	return q
}
func (q Query[C]) Settings(kvs ...SettingKV) Query[C] {
	q.core.settings = appendSlice(q.core.settings, kvs...)
	return q
}
func (q Query[C]) Format(fmtName string) Query[C] { q.core.format = fmtName; return q }
func (q Query[C]) ProjectionCount() int {
	if len(q.core.projections) > 0 {
		return len(q.core.projections)
	}
	if len(q.core.externalTables) == 1 && q.core.from.Name == q.core.externalTables[0].Name && len(q.core.steps) == 0 {
		return len(q.core.externalTables[0].Columns)
	}
	return 0
}
func (q Query[C]) selectItems() []expr.SelectItem { return q.core.projections }
func (q Query[C]) RenderQuery(rc *ast.RenderContext, b *strings.Builder) {
	if q.core.err != nil {
		rc.Fail(q.core.err)
		return
	}
	q.core.render(rc, b)
}

func (q Query[C]) ToSQL(opts ...CompileOption) (CompiledPlan, error) {
	if q.core.err != nil {
		return CompiledPlan{}, q.core.err
	}
	if q.core.format != "" {
		if err := sqllex.ValidateIdentifierRole(q.core.format, "format"); err != nil {
			return CompiledPlan{}, err
		}
	}
	target := ResolveTarget(opts)
	rb := ast.AcquireRender(target.ParamDialect, target.ParamPrefix)
	defer ast.ReleaseRender(rb)
	rc, b := &rb.RC, &rb.B
	var meta planMeta
	rc.Extra = &meta
	q.core.render(rc, b)
	if rc.Err != nil {
		return CompiledPlan{}, rc.Err
	}
	var projs []ProjectionMeta
	if len(q.core.projections) > 0 {
		projs = make([]ProjectionMeta, len(q.core.projections))
		for i, p := range q.core.projections {
			td := p.TypeDesc()
			projs[i] = ProjectionMeta{exprColName(p), p.AliasName(), td.Format(), td, chtype.IsNullable(td), exprSourceID(p)}
		}
	}
	return buildPlan(rc, b, target, CompiledPlan{
		Projections: projs, UserSettings: meta.userSettings, RequiredCaps: meta.requiredCaps,
		WithTotals: q.core.withTotals, ExternalTables: meta.externalTables,
	}, q.core.format)
}

func (m *planMeta) addExternalTables(exts []ExternalTableSpec) error {
	for _, ext := range exts {
		if err := validateExternalTable(ext); err != nil {
			return err
		}
		if m.extByName == nil {
			m.extByName = make(map[string]ExternalTableSpec, len(exts))
		}
		if prev, ok := m.extByName[ext.Name]; ok {
			if prev.Format != ext.Format || !bytes.Equal(prev.Data, ext.Data) || !slices.EqualFunc(prev.Columns, ext.Columns, func(x, y ExternalTableColumn) bool { return x.Name == y.Name && x.TypeSQL == y.TypeSQL }) {
				return fmt.Errorf("query: conflicting external table %q", ext.Name)
			}
			continue
		}
		m.extByName[ext.Name] = ext
		m.externalTables = append(m.externalTables, ext)
	}
	return nil
}
func (m *planMeta) addSettings(kvs []SettingKV) error {
	if err := ValidateSettings(kvs); err != nil {
		return err
	}
	for _, kv := range kvs {
		if m.settingIdx == nil {
			m.settingIdx = make(map[string]int, len(kvs))
		}
		if idx, ok := m.settingIdx[kv.Key]; ok {
			m.userSettings[idx].Value = kv.Value
			continue
		}
		m.settingIdx[kv.Key] = len(m.userSettings)
		m.userSettings = append(m.userSettings, kv)
	}
	return nil
}

func writeComma(b *strings.Builder, i int) {
	if i > 0 {
		b.WriteString(", ")
	}
}
func writeIf(b *strings.Builder, cond bool, s string) {
	if cond {
		b.WriteString(s)
	}
}
func writeUint(b *strings.Builder, v uint64) {
	var buf [24]byte
	b.Write(strconv.AppendUint(buf[:0], v, 10))
}
func writeQualifiedBacktick(b *strings.Builder, db, name string) error {
	if db != "" {
		if err := sqllex.WriteQuotedBacktick(b, db); err != nil {
			return err
		}
		b.WriteByte('.')
	}
	return sqllex.WriteQuotedBacktick(b, name)
}
func checkNoDDLOnly(rc *ast.RenderContext, ex ast.Expr) {
	ast.Walk(ex, func(n ast.Expr) bool {
		if n.IsDDLOnly() {
			rc.Fail(fmt.Errorf("query: EPHEMERAL column %q cannot be selected or filtered", n.Name))
		}
		return rc.Err == nil
	})
}

func (c *queryCore) render(rc *ast.RenderContext, b *strings.Builder) {
	scope := rc.PushAliasScope()
	defer rc.PopAliasScope(scope)
	var cteBuf [4]cteSpec
	ctes := c.validateAndCollectCTEs(rc, cteBuf[:0])
	if rc.Err != nil {
		return
	}
	if len(ctes) > 0 {
		cteMark := rc.ActiveCTEMark()
		for _, cd := range ctes {
			rc.PushActiveCTE(cd.Name)
		}
		defer rc.PopActiveCTEs(cteMark)
		b.WriteString("WITH ")
		for i, cd := range ctes {
			writeComma(b, i)
			if cd.Scalar != nil {
				cd.Scalar.Render(rc, b)
				b.WriteString(" AS ")
				rc.WriteIdent(b, cd.Name)
				continue
			}
			if cd.Query == nil {
				rc.Fail(fmt.Errorf("query: CTE %q has nil body", cd.Name))
				return
			}
			rc.WriteIdent(b, cd.Name)
			b.WriteString(" AS (")
			cd.Query.RenderQuery(rc, b)
			b.WriteByte(')')
		}
		b.WriteByte(' ')
	}
	for _, p := range c.projections {
		rc.DeclareAlias(p.AliasName())
	}
	b.WriteString("SELECT ")
	writeIf(b, c.distinct, "DISTINCT ")
	if len(c.projections) == 0 {
		b.WriteByte('*')
	} else {
		rc.AliasMode = ast.AliasEmitDefinition
		for i, p := range c.projections {
			writeComma(b, i)
			p.ExprAST().Render(rc, b)
		}
	}

	rc.AliasMode = ast.AliasEmitInner
	b.WriteString(" FROM ")
	c.from.Render(rc, b)
	for _, st := range c.steps {
		b.WriteByte(' ')
		writeIf(b, st.strictness != "", st.strictness+" ")
		b.WriteString(st.joinType + " JOIN ")
		st.rel.Render(rc, b)
		if len(st.using) > 0 {
			b.WriteString(" USING (")
			for i, col := range st.using {
				writeComma(b, i)
				rc.WriteIdent(b, col)
			}
			b.WriteByte(')')
		} else if st.on != nil {
			b.WriteString(" ON ")
			st.on.Render(rc, b)
		}
	}
	renderClausePreds(rc, b, " PREWHERE ", c.prewheres)
	renderClausePreds(rc, b, " WHERE ", c.wheres)

	rc.AliasMode = ast.AliasEmitRefIfDeclared
	if len(c.groupBy) > 0 {
		b.WriteString(" GROUP BY ")
		ast.RenderExprList(rc, b, ", ", c.groupBy)
		writeIf(b, c.withTotals, " WITH TOTALS")
	}
	renderClausePreds(rc, b, " HAVING ", c.havings)
	if len(c.windows) > 0 {
		b.WriteString(" WINDOW ")
		for i, w := range c.windows {
			writeComma(b, i)
			rc.WriteIdent(b, w.name)
			b.WriteString(" AS (")
			w.spec.Render(rc, b)
			b.WriteByte(')')
		}
	}
	renderClausePreds(rc, b, " QUALIFY ", c.qualifies)
	if len(c.orderBy) > 0 {
		b.WriteString(" ORDER BY ")
		for i, o := range c.orderBy {
			writeComma(b, i)
			o.Render(rc, b)
		}
	}
	if c.hasLimit {
		b.WriteString(" LIMIT ")
		writeUint(b, c.limit)
	}
	if c.hasOffset {
		b.WriteString(" OFFSET ")
		writeUint(b, c.offset)
	}
	if meta, ok := rc.Extra.(*planMeta); ok && meta != nil {
		for _, p := range c.projections {
			meta.requiredCaps |= capsFromTypeDesc(p.TypeDesc())
		}
		if c.withTotals {
			meta.requiredCaps |= CapTotals
		}
		rc.Fail(cmp.Or(meta.addExternalTables(c.externalTables), meta.addSettings(c.settings)))
	}
}

func renderClausePreds(rc *ast.RenderContext, b *strings.Builder, kw string, preds []ast.Expr) {
	if len(preds) == 0 {
		return
	}
	b.WriteString(kw)
	if len(preds) == 1 {
		preds[0].Render(rc, b)
		return
	}
	for i, p := range preds {
		writeIf(b, i > 0, " AND ")
		b.WriteByte('(')
		p.Render(rc, b)
		b.WriteByte(')')
	}
}

func addNullSrc(l *[]nullableSource, id uint64, name string) {
	if id == 0 {
		return
	}
	if i := slices.IndexFunc(*l, func(s nullableSource) bool { return s.id == id }); i >= 0 {
		(*l)[i].name = name
		return
	}
	*l = append(*l, nullableSource{id, name})
}
func isOuterJoinNullSensitive(d chtype.TypeDesc) bool {
	if chtype.IsNullable(d) {
		return false
	}
	switch chtype.UnwrapStorage(d).Kind() {
	case chtype.Array, chtype.Map, chtype.Tuple, chtype.Dynamic, chtype.Variant, chtype.JSON:
		return false
	}
	return true
}

func (c *queryCore) analyzeJoins(rc *ast.RenderContext, nullBuf []nullableSource) []nullableSource {
	var leftBuf [4]nullableSource
	leftSources, leftInit := leftBuf[:0], false
	ensureLeft := func() {
		if !leftInit {
			leftInit = true
			addNullSrc(&leftSources, c.from.SourceID, c.from.RefName())
		}
	}
	ns, hasOuter := nullBuf, false
	for i, st := range c.steps {
		isSemi := st.strictness == "SEMI"
		if (st.on != nil && len(st.using) > 0) || (isSemi && st.joinType != "LEFT" && st.joinType != "RIGHT") {
			rc.Fail(fmt.Errorf("query: invalid JOIN combination on %q", st.rel.RefName()))
			return nil
		}
		isOuter := !isSemi && (st.joinType == "LEFT" || st.joinType == "RIGHT" || st.joinType == "FULL OUTER")
		hasOuter = hasOuter || isOuter
		if !c.joinUseDefaults && isOuter {
			if st.joinType == "LEFT" || st.joinType == "FULL OUTER" {
				addNullSrc(&ns, st.rel.SourceID, st.rel.RefName())
			}
			if st.joinType == "RIGHT" || st.joinType == "FULL OUTER" {
				ensureLeft()
				for _, ls := range leftSources {
					addNullSrc(&ns, ls.id, ls.name)
				}
			}
		}
		if !c.joinUseDefaults && i < len(c.steps)-1 && st.rel.SourceID != 0 {
			ensureLeft()
			addNullSrc(&leftSources, st.rel.SourceID, st.rel.RefName())
		}
	}
	if hasOuter {
		v := 1
		if c.joinUseDefaults {
			v = 0
		}
		rc.ForceSetting("join_use_nulls", v)
	}
	return ns
}

func (c *queryCore) validateAndCollectCTEs(rc *ast.RenderContext, out []cteSpec) []cteSpec {
	var nullBuf [4]nullableSource
	ns := c.analyzeJoins(rc, nullBuf[:0])
	if rc.Err != nil {
		return nil
	}
	var visitBuf [4]string
	visiting := visitBuf[:0]
	var scan func(ast.Expr, bool)
	addCTE := func(sp cteSpec) {
		if sp.Name == "" || rc.Err != nil || rc.HasActiveCTE(sp.Name) || slices.ContainsFunc(out, func(x cteSpec) bool { return x.Name == sp.Name }) {
			return
		}
		if slices.Contains(visiting, sp.Name) {
			rc.Fail(fmt.Errorf("query: cyclic ScalarCTE %q", sp.Name))
			return
		}
		if sp.Scalar != nil {
			mark := len(visiting)
			visiting = append(visiting, sp.Name)
			scan(sp.Scalar, false)
			visiting = visiting[:mark]
		}
		if rc.Err == nil {
			out = append(out, sp)
		}
	}
	scan = func(ex ast.Expr, checkNull bool) {
		ast.Walk(ex, func(n ast.Expr) bool {
			if rc.Err != nil {
				return false
			}
			switch n.Kind {
			case ast.KindScalarCTE:
				if sp, ok := n.Val.(cteSpec); ok {
					addCTE(sp)
				}
			case ast.KindCol:
				if n.IsDDLOnly() {
					rc.Fail(fmt.Errorf("query: EPHEMERAL column %q cannot be selected or filtered", n.Name))
				} else if checkNull {
					if i := slices.IndexFunc(ns, func(s nullableSource) bool { return s.id == n.ColSourceID() }); i >= 0 && isOuterJoinNullSensitive(n.Type) {
						rc.Fail(fmt.Errorf("query: outer-join column %s.%s can be NULL under join_use_nulls=1; wrap with expr.IfNull/Nullable/Coalesce or call .JoinUseDefaults()", ns[i].name, n.Name))
					}
				}
			case ast.KindLiftedNull:
				scan(n.Left, false)
				return false
			case ast.KindUnary:
				if checkNull && (n.Name == "IS NULL" || n.Name == "IS NOT NULL") {
					scan(n.Left, false)
					return false
				}
			case ast.KindFunc:
				var argBuf [2]ast.Expr
				if args := n.FuncArgs(&argBuf); checkNull && (n.Name == "isNull" || n.Name == "isNotNull" || n.Flags&ast.FlagFuncNullBar != 0) {
					for _, a := range args {
						scan(a, false)
					}
					if n.Flags&ast.FlagFuncArgMask == ast.FlagFuncArgMask {
						ex := n.Val.(*ast.FuncExtra)
						scan(ex.Filter, true)
						ex.WindowSpec.Walk(func(w ast.Expr) bool { scan(w, true); return false })
					}
					return false
				}
			}
			return rc.Err == nil
		})
	}
	if c.fromAutoCTE != nil {
		addCTE(c.fromAutoCTE.cteNode())
	}
	for _, st := range c.steps {
		if st.autoCTE != nil {
			addCTE(st.autoCTE.cteNode())
		}
		scan(st.on, false)
	}
	checkNull := len(ns) > 0
	for _, p := range c.projections {
		scan(p.ExprAST(), checkNull)
	}
	for _, e := range c.prewheres {
		scan(e, false)
	}
	for _, list := range [4][]ast.Expr{c.wheres, c.groupBy, c.havings, c.qualifies} {
		for _, e := range list {
			scan(e, checkNull)
		}
	}
	for _, w := range c.windows {
		w.spec.Walk(func(e ast.Expr) bool { scan(e, checkNull); return false })
	}
	for _, o := range c.orderBy {
		scan(o.Expr, checkNull)
	}
	return out
}
