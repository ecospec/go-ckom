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
		Name      string
		Scalar    ast.Expr
		Query     ast.QueryNode
		SourceID  uint64
		colSrc    *ast.ColSource
		Recursive bool
		Err       error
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
		global               bool
		rel                  ast.Relation
		on                   ast.Expr
		using                []string
		autoCTE              CTEDef
		err                  error
	}
	ArrayJoinItem interface {
		arrayJoinAST() (src ast.Expr, alias string, err error)
	}
	ArrayJoinCol[T any] struct {
		expr.Expr[T]
		src   ast.Expr
		alias string
		err   error
	}
	arrayJoinElem struct {
		src   ast.Expr
		alias string
	}
	arrayJoinStep struct {
		left  bool
		items []arrayJoinElem
	}
	namedWindow struct {
		name string
		spec ast.WindowSpecNode
	}
	setOpStep struct {
		op  string
		rhs AnyQuery
	}
	queryCore struct {
		distinct, withTotals, joinUseDefaults bool
		withRollup, withCube, groupByAll      bool
		orderByAll                            uint8
		distinctOn                            []ast.Expr
		hasLimit, hasOffset                   bool
		hasLimitBy, hasLimitByOffset          bool
		limit, offset                         uint64
		limitBy, limitByOffset                uint64
		limitByCols                           []ast.Expr
		arrayJoins                            []arrayJoinStep
		prewheres, wheres, groupBy            []ast.Expr
		havings, qualifies                    []ast.Expr
		orderBy                               []ast.OrderNode
		interpolates                          []ast.Expr
		projections                           []expr.SelectItem
		from                                  ast.Relation
		fromAutoCTE                           CTEDef
		steps                                 []joinStep
		windows                               []namedWindow
		setRoot                               AnyQuery
		setOps                                []setOpStep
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
	return TableCTE{cteSpec{Name: name, Query: q, SourceID: id, colSrc: &ast.ColSource{ID: id, Name: name}}}
}

// RecursiveCTE defines a ClickHouse WITH RECURSIVE CTE from an anchor query
// (seed) and a recursive step callback receiving the self-referencing TableCTE
// handle, combined via UNION ALL.
func RecursiveCTE(name string, seed AnyQuery, step func(self TableCTE) AnyQuery) TableCTE {
	id := nextCTESourceID.Add(1) + 1_000_000
	src := &ast.ColSource{ID: id, Name: name}
	if err := sqllex.ValidateIdentifierRole(name, "CTE"); err != nil {
		return TableCTE{cteSpec{Name: name, SourceID: id, colSrc: src, Recursive: true, Err: err}}
	}
	if seed == nil || step == nil {
		return TableCTE{cteSpec{Name: name, SourceID: id, colSrc: src, Recursive: true, Err: fmt.Errorf("query.RecursiveCTE(%q): seed query and step callback required", name)}}
	}
	self := TableCTE{cteSpec{Name: name, SourceID: id, colSrc: src, Recursive: true}}
	recStep := step(self)
	if recStep == nil {
		return TableCTE{cteSpec{Name: name, SourceID: id, colSrc: src, Recursive: true, Err: fmt.Errorf("query.RecursiveCTE(%q): step callback returned nil query", name)}}
	}
	if sp, rp := seed.ProjectionCount(), recStep.ProjectionCount(); sp > 0 && rp > 0 && sp != rp {
		return TableCTE{cteSpec{Name: name, SourceID: id, colSrc: src, Recursive: true, Err: fmt.Errorf("query.RecursiveCTE(%q): anchor and recursive step projection count mismatch (%d vs %d)", name, sp, rp)}}
	}
	body := Query[schema.CapPlain]{queryCore{
		setRoot: seed,
		setOps:  []setOpStep{{op: "UNION ALL", rhs: recStep}},
	}}
	return TableCTE{cteSpec{Name: name, Query: body, SourceID: id, colSrc: src, Recursive: true}}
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
	d, spec := ex.TypeDesc(), cteSpec{Name: name, Scalar: ex.ExprAST(), SourceID: nextCTESourceID.Add(1) + 4_000_000}
	return ScalarRef[T]{expr.FromAST[T](ast.ScalarCTENode(name, d, spec), d), spec}
}
func (s ScalarRef[T]) cteNode() cteSpec { return s.spec }
func (e ExternalTableSpec) RelationAST() ast.Relation {
	return ast.Relation{SourceID: e.sourceID, Name: e.Name}
}
func (e ExternalTableSpec) Col[T any](col ExternalColRef[T]) expr.Expr[T] {
	if err := cmp.Or(e.err, col.col.err); err != nil {
		return expr.FromAST[T](ast.ErrNode(err, col.col.Type), col.col.Type)
	}
	idx := slices.IndexFunc(e.Columns, func(c ExternalTableColumn) bool {
		return c.Name == col.col.Name && c.TypeSQL == col.col.TypeSQL
	})
	if idx < 0 {
		err := fmt.Errorf("query.ExternalTable(%q): column %q (%s) is not declared on this external table", e.Name, col.col.Name, col.col.TypeSQL)
		return expr.FromAST[T](ast.ErrNode(err, col.col.Type), col.col.Type)
	}
	src := e.colSrc
	if src == nil {
		src = &ast.ColSource{ID: e.sourceID, Name: e.Name}
	}
	return expr.FromAST[T](ast.ColNode(src, col.col.Name, col.col.Type, 0), col.col.Type)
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

func setStrictness(s string) JoinOption {
	return func(j *joinStep) {
		if j.strictness != "" && j.strictness != s {
			j.err = cmp.Or(j.err, fmt.Errorf("query: conflicting JOIN strictness %q vs %q", j.strictness, s))
			return
		}
		j.strictness = s
	}
}
func Semi() JoinOption   { return setStrictness("SEMI") }
func Anti() JoinOption   { return setStrictness("ANTI") }
func Any() JoinOption    { return setStrictness("ANY") }
func Asof() JoinOption   { return setStrictness("ASOF") }
func Global() JoinOption { return func(j *joinStep) { j.global = true } }
func Using(cols ...expr.AnyExpr) JoinOption {
	return func(j *joinStep) {
		for _, c := range cols {
			if nm := exprColName(c); nm != "" {
				j.using = append(j.using, nm)
			}
		}
	}
}

// Unnest binds an Array(T) expression to a typed scalar alias for ARRAY JOIN
// or LEFT ARRAY JOIN. The returned ArrayJoinCol[T] embeds expr.Expr[T] and
// refers to the unnested element in SELECT, WHERE, GROUP BY, HAVING, and ORDER BY.
func Unnest[T any](arr expr.TypedExpr[[]T], alias string) ArrayJoinCol[T] {
	if arr == nil || arr.ExprAST() == nil {
		e := fmt.Errorf("query.Unnest(%q): nil array expression", alias)
		return ArrayJoinCol[T]{Expr: expr.FromAST[T](ast.ErrNode(e, chtype.TypeDesc{}), chtype.TypeDesc{}), err: e}
	}
	if err := sqllex.ValidateIdentifierRole(alias, "ARRAY JOIN alias"); err != nil {
		return ArrayJoinCol[T]{Expr: expr.FromAST[T](ast.ErrNode(err, chtype.TypeDesc{}), chtype.TypeDesc{}), err: err}
	}
	elemDesc := chtype.UnwrapValueType(arr.TypeDesc()).Elem()
	return ArrayJoinCol[T]{
		Expr:  expr.FromAST[T](ast.AliasRefNode(alias, elemDesc), elemDesc),
		src:   arr.ExprAST(),
		alias: alias,
	}
}
func (a ArrayJoinCol[T]) arrayJoinAST() (ast.Expr, string, error) {
	return a.src, a.alias, a.err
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

// Select starts a tableless SELECT query (such as SELECT 1 AS n or SELECT version()).
func Select(cols ...expr.SelectItem) Query[schema.CapPlain] {
	return Query[schema.CapPlain]{queryCore{projections: appendSlice(nil, cols...)}}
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
	c.err = cmp.Or(c.err, st.err)
	c.steps = append(slices.Clip(c.steps), st)
	return c
}
func (c queryCore) addArrayJoin(left bool, items []ArrayJoinItem) queryCore {
	if len(items) == 0 {
		c.err = cmp.Or(c.err, fmt.Errorf("query.ArrayJoin: at least one Unnest item required"))
		return c
	}
	elems := make([]arrayJoinElem, 0, len(items))
	for _, it := range items {
		if it == nil {
			c.err = cmp.Or(c.err, fmt.Errorf("query.ArrayJoin: nil item"))
			return c
		}
		src, alias, err := it.arrayJoinAST()
		if err != nil {
			c.err = cmp.Or(c.err, err)
			return c
		}
		elems = append(elems, arrayJoinElem{src: src, alias: alias})
	}
	c.arrayJoins = append(slices.Clip(c.arrayJoins), arrayJoinStep{left: left, items: elems})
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

// DistinctOn emits ClickHouse's SELECT DISTINCT ON (cols...) modifier.
func (q Query[C]) DistinctOn(cols ...expr.AnyExpr) Query[C] {
	if len(cols) == 0 {
		q.core.err = cmp.Or(q.core.err, fmt.Errorf("query.DistinctOn: at least one expression required"))
		return q
	}
	q.core.distinctOn = appendMapped(q.core.distinctOn, cols, expr.AnyExpr.ExprAST)
	return q
}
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
func (q Query[C]) CrossJoin(rel ast.RelationSource, opts ...JoinOption) Query[C] {
	q.core = q.core.addJoin("CROSS", rel, expr.Omitted(), opts...)
	return q
}
func (q Query[C]) ArrayJoin(items ...ArrayJoinItem) Query[C] {
	q.core = q.core.addArrayJoin(false, items)
	return q
}
func (q Query[C]) LeftArrayJoin(items ...ArrayJoinItem) Query[C] {
	q.core = q.core.addArrayJoin(true, items)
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

// GroupByAll emits ClickHouse's GROUP BY ALL modifier.
func (q Query[C]) GroupByAll() Query[C] { q.core.groupByAll = true; return q }
func (q Query[C]) WithRollup() Query[C] { q.core.withRollup = true; return q }
func (q Query[C]) WithCube() Query[C]   { q.core.withCube = true; return q }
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

// OrderByAll emits ClickHouse's ORDER BY ALL modifier (ascending).
func (q Query[C]) OrderByAll() Query[C] { q.core.orderByAll = 1; return q }

// OrderByAllDesc emits ClickHouse's ORDER BY ALL DESC modifier.
func (q Query[C]) OrderByAllDesc() Query[C] { q.core.orderByAll = 2; return q }
func (q Query[C]) Interpolate(items ...expr.AnyExpr) Query[C] {
	q.core.interpolates = appendMapped(q.core.interpolates, items, expr.AnyExpr.ExprAST)
	return q
}
func (q Query[C]) LimitBy(n uint64, cols ...expr.AnyExpr) Query[C] {
	if len(cols) == 0 {
		q.core.err = cmp.Or(q.core.err, fmt.Errorf("query.LimitBy: at least one BY expression required"))
		return q
	}
	q.core.hasLimitBy, q.core.hasLimitByOffset, q.core.limitBy, q.core.limitByOffset = true, false, n, 0
	q.core.limitByCols = appendMapped(nil, cols, expr.AnyExpr.ExprAST)
	return q
}
func (q Query[C]) LimitByOffset(n, offset uint64, cols ...expr.AnyExpr) Query[C] {
	if len(cols) == 0 {
		q.core.err = cmp.Or(q.core.err, fmt.Errorf("query.LimitByOffset: at least one BY expression required"))
		return q
	}
	q.core.hasLimitBy, q.core.hasLimitByOffset, q.core.limitBy, q.core.limitByOffset = true, true, n, offset
	q.core.limitByCols = appendMapped(nil, cols, expr.AnyExpr.ExprAST)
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

func (q Query[C]) combineSet(op string, other AnyQuery) Query[schema.CapPlain] {
	if other == nil {
		return Query[schema.CapPlain]{queryCore{err: fmt.Errorf("query.%s: nil right-hand query", op)}}
	}
	if q.core.err != nil {
		return Query[schema.CapPlain]{queryCore{err: q.core.err}}
	}
	if q.core.setRoot != nil {
		core := q.core
		core.setOps = append(slices.Clip(core.setOps), setOpStep{op: op, rhs: other})
		return Query[schema.CapPlain]{core}
	}
	return Query[schema.CapPlain]{queryCore{
		setRoot: q,
		setOps:  []setOpStep{{op: op, rhs: other}},
	}}
}

// UnionAll combines q and other with ClickHouse UNION ALL.
func (q Query[C]) UnionAll(other AnyQuery) Query[schema.CapPlain] {
	return q.combineSet("UNION ALL", other)
}

// UnionDistinct combines q and other with ClickHouse UNION DISTINCT.
func (q Query[C]) UnionDistinct(other AnyQuery) Query[schema.CapPlain] {
	return q.combineSet("UNION DISTINCT", other)
}

// Intersect returns rows present in both q and other (ClickHouse INTERSECT).
func (q Query[C]) Intersect(other AnyQuery) Query[schema.CapPlain] {
	return q.combineSet("INTERSECT", other)
}

// Except returns rows present in q and absent from other (ClickHouse EXCEPT).
func (q Query[C]) Except(other AnyQuery) Query[schema.CapPlain] {
	return q.combineSet("EXCEPT", other)
}

func (q Query[C]) ProjectionCount() int {
	if q.core.setRoot != nil {
		return q.core.setRoot.ProjectionCount()
	}
	if len(q.core.projections) > 0 {
		for _, p := range q.core.projections {
			if n := p.ExprAST(); n != nil && n.Kind == ast.KindStarExcept {
				return 0
			}
		}
		return len(q.core.projections)
	}
	if len(q.core.externalTables) == 1 && q.core.from.Name == q.core.externalTables[0].Name && len(q.core.steps) == 0 {
		return len(q.core.externalTables[0].Columns)
	}
	return 0
}
func (q Query[C]) selectItems() []expr.SelectItem {
	if q.core.setRoot != nil {
		if p, ok := q.core.setRoot.(interface{ selectItems() []expr.SelectItem }); ok {
			return p.selectItems()
		}
		return nil
	}
	return q.core.projections
}
func (q Query[C]) RenderQuery(rc *ast.RenderContext, b *strings.Builder) {
	if q.core.err != nil {
		rc.Fail(q.core.err)
		return
	}
	q.core.render(rc, b)
}

func (q Query[C]) ToSQL(opts ...CompileOption) (CompiledPlan, error) {
	return q.compile(ResolveTarget(opts), nil)
}

func (q Query[C]) compile(target CompileTarget, extra []SettingKV) (CompiledPlan, error) {
	if q.core.err != nil {
		return CompiledPlan{}, q.core.err
	}
	if q.core.format != "" {
		if err := sqllex.ValidateIdentifierRole(q.core.format, "format"); err != nil {
			return CompiledPlan{}, err
		}
	}
	rb := ast.AcquireRender(target.ParamDialect, target.ParamPrefix)
	defer ast.ReleaseRender(rb)
	rc, b := &rb.RC, &rb.B
	var meta planMeta
	rc.Extra = &meta
	q.core.render(rc, b)
	if rc.Err != nil {
		return CompiledPlan{}, rc.Err
	}
	if err := meta.addSettings(extra); err != nil {
		return CompiledPlan{}, err
	}
	var projs []ProjectionMeta
	if items := q.selectItems(); len(items) > 0 {
		projs = make([]ProjectionMeta, len(items))
		for i, p := range items {
			td := p.TypeDesc()
			projs[i] = ProjectionMeta{exprColName(p), p.AliasName(), td.Format(), td, chtype.IsNullable(td), exprSourceID(p)}
		}
	}
	plan, err := buildPlan(rc, b, target, CompiledPlan{
		Projections: projs, UserSettings: meta.userSettings, RequiredCaps: meta.requiredCaps,
		WithTotals: q.core.withTotals, ExternalTables: meta.externalTables,
	}, q.core.format)
	if err != nil {
		return CompiledPlan{}, err
	}
	return plan.WithCompiler(target, q.compile), nil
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

func (c *queryCore) renderSetQuery(rc *ast.RenderContext, b *strings.Builder) {
	if c.distinct || len(c.distinctOn) > 0 || c.withTotals || c.withRollup || c.withCube || c.groupByAll || c.orderByAll != 0 || c.hasLimit || c.hasOffset || c.hasLimitBy ||
		len(c.projections) > 0 || len(c.prewheres) > 0 || len(c.wheres) > 0 || len(c.groupBy) > 0 || len(c.havings) > 0 ||
		len(c.qualifies) > 0 || len(c.orderBy) > 0 || len(c.interpolates) > 0 || len(c.steps) > 0 || len(c.arrayJoins) > 0 {
		rc.Fail(fmt.Errorf("query: cannot attach SELECT/WHERE/GROUP BY/ORDER BY/LIMIT directly to a set operation; wrap with query.FromSubquery or query.FromCTE"))
		return
	}
	wantProjs := c.setRoot.ProjectionCount()
	renderBranch := func(branch AnyQuery, isFirst bool) {
		var tmp strings.Builder
		branch.RenderQuery(rc, &tmp)
		if rc.Err != nil {
			return
		}
		sqlStr := tmp.String()
		wrap := (!isFirst && strings.HasPrefix(sqlStr, "WITH ")) || strings.Contains(sqlStr, " UNION ") || strings.Contains(sqlStr, " INTERSECT ") || strings.Contains(sqlStr, " EXCEPT ")
		if wrap {
			b.WriteByte('(')
			b.WriteString(sqlStr)
			b.WriteByte(')')
		} else {
			b.WriteString(sqlStr)
		}
	}
	renderBranch(c.setRoot, true)
	for _, st := range c.setOps {
		if rc.Err != nil {
			return
		}
		if got := st.rhs.ProjectionCount(); wantProjs > 0 && got > 0 && got != wantProjs {
			rc.Fail(fmt.Errorf("query.%s: projection count mismatch (%d vs %d)", st.op, wantProjs, got))
			return
		}
		b.WriteByte(' ')
		b.WriteString(st.op)
		b.WriteByte(' ')
		renderBranch(st.rhs, false)
	}
	if meta, ok := rc.Extra.(*planMeta); ok && meta != nil {
		rc.Fail(meta.addSettings(c.settings))
	}
}

func (c *queryCore) render(rc *ast.RenderContext, b *strings.Builder) {
	if c.setRoot != nil {
		c.renderSetQuery(rc, b)
		return
	}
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
		if slices.ContainsFunc(ctes, func(cd cteSpec) bool { return cd.Recursive }) {
			b.WriteString("WITH RECURSIVE ")
		} else {
			b.WriteString("WITH ")
		}
		for i, cd := range ctes {
			writeComma(b, i)
			if cd.Err != nil {
				rc.Fail(cd.Err)
				return
			}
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
	relScope := rc.PushRelationScope()
	defer rc.PopRelationScope(relScope)
	rc.BindRelation(c.from)
	for _, st := range c.steps {
		rc.BindRelation(st.rel)
	}
	if rc.Err != nil {
		return
	}
	for _, p := range c.projections {
		rc.DeclareAlias(p.AliasName())
	}
	if c.distinct && len(c.distinctOn) > 0 {
		rc.Fail(fmt.Errorf("query: cannot combine Distinct and DistinctOn"))
		return
	}
	b.WriteString("SELECT ")
	if len(c.distinctOn) > 0 {
		rc.AliasMode = ast.AliasEmitInner
		b.WriteString("DISTINCT ON (")
		ast.RenderExprList(rc, b, ", ", c.distinctOn)
		b.WriteString(") ")
	} else {
		writeIf(b, c.distinct, "DISTINCT ")
	}
	if len(c.projections) == 0 {
		if c.from.Name == "" && c.from.Subquery == nil {
			rc.Fail(fmt.Errorf("query: SELECT without FROM requires at least one projection"))
			return
		}
		b.WriteByte('*')
	} else {
		rc.AliasMode = ast.AliasEmitDefinition
		for i, p := range c.projections {
			writeComma(b, i)
			p.ExprAST().Render(rc, b)
		}
	}

	rc.AliasMode = ast.AliasEmitInner
	if c.from.Name != "" || c.from.Subquery != nil {
		b.WriteString(" FROM ")
		c.from.Render(rc, b)
	}
	for _, aj := range c.arrayJoins {
		if aj.left {
			b.WriteString(" LEFT ARRAY JOIN ")
		} else {
			b.WriteString(" ARRAY JOIN ")
		}
		for i, item := range aj.items {
			writeComma(b, i)
			item.src.Render(rc, b)
			b.WriteString(" AS ")
			rc.WriteIdent(b, item.alias)
		}
	}
	for _, st := range c.steps {
		b.WriteByte(' ')
		writeIf(b, st.global, "GLOBAL ")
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
	if c.withRollup && c.withCube {
		rc.Fail(fmt.Errorf("query: cannot combine WithRollup and WithCube"))
		return
	}
	if c.groupByAll && len(c.groupBy) > 0 {
		rc.Fail(fmt.Errorf("query: cannot combine GroupBy and GroupByAll"))
		return
	}
	if (c.withRollup || c.withCube) && len(c.groupBy) == 0 && !c.groupByAll {
		rc.Fail(fmt.Errorf("query: WithRollup/WithCube requires GroupBy"))
		return
	}
	if c.groupByAll {
		b.WriteString(" GROUP BY ALL")
		writeIf(b, c.withRollup, " WITH ROLLUP")
		writeIf(b, c.withCube, " WITH CUBE")
		writeIf(b, c.withTotals, " WITH TOTALS")
	} else if len(c.groupBy) > 0 {
		b.WriteString(" GROUP BY ")
		ast.RenderExprList(rc, b, ", ", c.groupBy)
		writeIf(b, c.withRollup, " WITH ROLLUP")
		writeIf(b, c.withCube, " WITH CUBE")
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
	if c.orderByAll != 0 && len(c.orderBy) > 0 {
		rc.Fail(fmt.Errorf("query: cannot combine OrderBy and OrderByAll"))
		return
	}
	if c.orderByAll == 1 {
		b.WriteString(" ORDER BY ALL")
	} else if c.orderByAll == 2 {
		b.WriteString(" ORDER BY ALL DESC")
	} else if len(c.orderBy) > 0 {
		b.WriteString(" ORDER BY ")
		for i, o := range c.orderBy {
			writeComma(b, i)
			o.Render(rc, b)
		}
	}
	if len(c.interpolates) > 0 {
		if len(c.orderBy) == 0 {
			rc.Fail(fmt.Errorf("query.Interpolate: requires OrderBy(...WithFill(...))"))
			return
		}
		prevUnqual := rc.UnqualifiedCols
		rc.UnqualifiedCols = true
		b.WriteString(" INTERPOLATE (")
		ast.RenderExprList(rc, b, ", ", c.interpolates)
		b.WriteByte(')')
		rc.UnqualifiedCols = prevUnqual
	}
	if c.hasLimitBy {
		b.WriteString(" LIMIT ")
		writeUint(b, c.limitBy)
		if c.hasLimitByOffset {
			b.WriteString(" OFFSET ")
			writeUint(b, c.limitByOffset)
		}
		b.WriteString(" BY ")
		ast.RenderExprList(rc, b, ", ", c.limitByCols)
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
		if len(c.projections) == 0 {
			for _, td := range c.from.ColTypes {
				meta.requiredCaps |= capsFromTypeDesc(td)
			}
			for _, st := range c.steps {
				for _, td := range st.rel.ColTypes {
					meta.requiredCaps |= capsFromTypeDesc(td)
				}
			}
		} else {
			for _, p := range c.projections {
				meta.requiredCaps |= capsFromTypeDesc(p.TypeDesc())
			}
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
		isSemiOrAnti := st.strictness == "SEMI" || st.strictness == "ANTI"
		invalid := (st.on != nil && len(st.using) > 0) ||
			(isSemiOrAnti && st.joinType != "LEFT" && st.joinType != "RIGHT") ||
			(st.strictness == "ASOF" && st.joinType != "INNER" && st.joinType != "LEFT") ||
			(st.strictness == "ANY" && st.joinType != "INNER" && st.joinType != "LEFT" && st.joinType != "RIGHT") ||
			(st.joinType == "CROSS" && (st.on != nil || len(st.using) > 0 || st.strictness != ""))
		if invalid {
			rc.Fail(fmt.Errorf("query: invalid JOIN combination on %q", st.rel.RefName()))
			return nil
		}
		isOuter := st.joinType != "CROSS" && !isSemiOrAnti && (st.joinType == "LEFT" || st.joinType == "RIGHT" || st.joinType == "FULL OUTER")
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

type cteCollector interface {
	collectCTEs(add func(cteSpec))
}

func (q Query[C]) collectCTEs(add func(cteSpec)) {
	q.core.collectCTEs(add)
}

func (c *queryCore) collectCTEs(add func(cteSpec)) {
	if c.setRoot != nil {
		if col, ok := c.setRoot.(cteCollector); ok {
			col.collectCTEs(add)
		}
		for _, st := range c.setOps {
			if col, ok := st.rhs.(cteCollector); ok {
				col.collectCTEs(add)
			}
		}
		return
	}
	if c.fromAutoCTE != nil {
		add(c.fromAutoCTE.cteNode())
	}
	if c.from.Subquery != nil {
		if col, ok := c.from.Subquery.(cteCollector); ok {
			col.collectCTEs(add)
		}
	}
	for _, st := range c.steps {
		if st.autoCTE != nil {
			add(st.autoCTE.cteNode())
		}
		if st.rel.Subquery != nil {
			if col, ok := st.rel.Subquery.(cteCollector); ok {
				col.collectCTEs(add)
			}
		}
		collectExprCTEs(st.on, add)
	}
	for _, aj := range c.arrayJoins {
		for _, item := range aj.items {
			collectExprCTEs(item.src, add)
		}
	}
	for _, p := range c.projections {
		collectExprCTEs(p.ExprAST(), add)
	}
	for _, list := range [7][]ast.Expr{c.distinctOn, c.prewheres, c.wheres, c.groupBy, c.havings, c.qualifies, c.limitByCols} {
		for _, e := range list {
			collectExprCTEs(e, add)
		}
	}
	for _, w := range c.windows {
		w.spec.Walk(func(e ast.Expr) bool { collectExprCTEs(e, add); return false })
	}
	for _, o := range c.orderBy {
		collectExprCTEs(o.Expr, add)
		if o.Fill != nil {
			collectExprCTEs(o.Fill.From, add)
			collectExprCTEs(o.Fill.To, add)
			collectExprCTEs(o.Fill.Step, add)
		}
	}
	for _, it := range c.interpolates {
		collectExprCTEs(it, add)
	}
}

func collectExprCTEs(ex ast.Expr, add func(cteSpec)) {
	ast.Walk(ex, func(n ast.Expr) bool {
		switch n.Kind {
		case ast.KindScalarCTE:
			if sp, ok := n.Val.(cteSpec); ok {
				add(sp)
			}
		case ast.KindInSubquery:
			if inEx, ok := n.Val.(*ast.InSubqueryExtra); ok && inEx != nil {
				if col, ok := inEx.Subquery.(cteCollector); ok {
					col.collectCTEs(add)
				}
			}
		case ast.KindExists, ast.KindScalarSubquery:
			if col, ok := n.Val.(cteCollector); ok {
				col.collectCTEs(add)
			}
		}
		return true
	})
}

func (c *queryCore) validateAndCollectCTEs(rc *ast.RenderContext, out []cteSpec) []cteSpec {
	var nullBuf [4]nullableSource
	ns := c.analyzeJoins(rc, nullBuf[:0])
	if rc.Err != nil {
		return nil
	}
	type visitEntry struct {
		name      string
		sourceID  uint64
		recursive bool
	}
	var visitBuf [4]visitEntry
	visiting := visitBuf[:0]
	var scan func(ast.Expr, bool)
	var addCTE func(cteSpec)
	addCTE = func(sp cteSpec) {
		if sp.Name == "" || rc.Err != nil || rc.HasActiveCTE(sp.Name) {
			return
		}
		if sp.Err != nil {
			rc.Fail(sp.Err)
			return
		}
		if idx := slices.IndexFunc(out, func(x cteSpec) bool { return x.Name == sp.Name }); idx >= 0 {
			if out[idx].SourceID != 0 && sp.SourceID != 0 && out[idx].SourceID != sp.SourceID {
				rc.Fail(fmt.Errorf("query: duplicate CTE name %q with different definitions", sp.Name))
			}
			return
		}
		if idx := slices.IndexFunc(visiting, func(v visitEntry) bool { return v.name == sp.Name }); idx >= 0 {
			if visiting[idx].recursive && sp.Recursive && visiting[idx].sourceID == sp.SourceID {
				return
			}
			rc.Fail(fmt.Errorf("query: cyclic CTE %q", sp.Name))
			return
		}
		mark := len(visiting)
		visiting = append(visiting, visitEntry{name: sp.Name, sourceID: sp.SourceID, recursive: sp.Recursive})
		if sp.Scalar != nil {
			scan(sp.Scalar, false)
		} else if col, ok := sp.Query.(cteCollector); ok {
			col.collectCTEs(addCTE)
		}
		visiting = visiting[:mark]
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
			case ast.KindInSubquery:
				if inEx, ok := n.Val.(*ast.InSubqueryExtra); ok && inEx != nil {
					if col, ok := inEx.Subquery.(cteCollector); ok {
						col.collectCTEs(addCTE)
					}
				}
			case ast.KindExists, ast.KindScalarSubquery:
				if col, ok := n.Val.(cteCollector); ok {
					col.collectCTEs(addCTE)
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
	if c.from.Subquery != nil {
		if col, ok := c.from.Subquery.(cteCollector); ok {
			col.collectCTEs(addCTE)
		}
	}
	for _, aj := range c.arrayJoins {
		for _, item := range aj.items {
			scan(item.src, false)
		}
	}
	for _, st := range c.steps {
		if st.autoCTE != nil {
			addCTE(st.autoCTE.cteNode())
		}
		if st.rel.Subquery != nil {
			if col, ok := st.rel.Subquery.(cteCollector); ok {
				col.collectCTEs(addCTE)
			}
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
	for _, list := range [6][]ast.Expr{c.distinctOn, c.wheres, c.groupBy, c.havings, c.qualifies, c.limitByCols} {
		for _, e := range list {
			scan(e, checkNull)
		}
	}
	for _, w := range c.windows {
		w.spec.Walk(func(e ast.Expr) bool { scan(e, checkNull); return false })
	}
	for _, o := range c.orderBy {
		scan(o.Expr, checkNull)
		if o.Fill != nil {
			scan(o.Fill.From, false)
			scan(o.Fill.To, false)
			scan(o.Fill.Step, false)
		}
	}
	for _, it := range c.interpolates {
		scan(it, false)
	}
	return out
}
