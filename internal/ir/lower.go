package ir

import (
	"cmp"
	"slices"
	"strconv"
	"sync"

	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

type sourceBinding struct {
	name     string
	id       uint64
	nullable bool
}

type cteBinding struct {
	name string
	cte  CTE
}

type sourceScope struct {
	parent  *sourceScope
	byName  map[string]sourceBinding
	byID    map[uint64][]sourceBinding
	ctes    []cteBinding
	sources []sourceBinding
}

var sourceScopes = sync.Pool{New: func() any { return new(sourceScope) }}

func releaseScope(s *sourceScope) {
	s.parent, s.byName, s.byID = nil, nil, nil
	if cap(s.ctes) > 32 || cap(s.sources) > 32 {
		return
	}
	clear(s.ctes)
	clear(s.sources)
	s.ctes, s.sources = s.ctes[:0], s.sources[:0]
	sourceScopes.Put(s)
}

func (r *renderer) lower(q *SelectPlan) *sourceScope {
	s := sourceScopes.Get().(*sourceScope)
	s.parent = r.scope
	s.ctes = slices.Grow(s.ctes, len(q.With))
	s.sources = slices.Grow(s.sources, len(q.Joins)+1)
	if len(q.Joins) > 8 {
		s.byName, s.byID = make(map[string]sourceBinding), make(map[uint64][]sourceBinding)
	}
	reserved := make(map[string]bool)
	cteIDs := make(map[uint64]bool)
	for _, c := range q.With {
		if !c.Anonymous && c.Name != "" {
			if reserved[c.Name] {
				r.fail("duplicate CTE %q", c.Name)
			}
			reserved[c.Name] = true
		}
		if c.SourceID != 0 {
			if cteIDs[c.SourceID] {
				r.fail("duplicate CTE source ID %d", c.SourceID)
			}
			cteIDs[c.SourceID] = true
		}
	}

	for _, src := range q.sources() {
		if name := sourceName(src); name != "" {
			reserved[name] = true
		}
	}
	for _, c := range q.With {
		name := c.Name
		if c.Anonymous || name == "" {
			name = generatedName("__cte_", &r.nextCTE, reserved)
		}
		r.check(sqllex.ValidateIdentifier(name))
		s.ctes = append(s.ctes, cteBinding{name: name, cte: c})
	}

	seenCTE := make(map[string]bool)
	seenSub := make(map[*SelectPlan]bool)
	seenSubID := make(map[uint64]bool)
	lastRight := -1
	for i, j := range q.Joins {
		if (j.Kind == JoinRight || j.Kind == JoinFull) &&
			j.Strictness != StrictnessSemi && j.Strictness != StrictnessAnti {
			lastRight = i + 1
		}
	}
	for i, src := range q.sources() {
		name, id := sourceName(src), src.SourceID
		switch {
		case src.CTE != nil:
			cte, ok := s.findCTE(src.CTE)
			if !ok {
				r.fail("undefined CTE %q", src.CTE.Name)
			}
			if cte.cte.Scalar || (cte.cte.Query == nil && cte.cte.Expr != nil) {
				r.fail("FROM CTE %q requires a query CTE", cte.name)
			}
			if src.Alias == "" {
				name = cte.name
				if cte.cte.Anonymous || cte.cte.Name == "" {
					if seenCTE[name] {
						r.fail("anonymous CTE %q is reused in one SELECT", name)
					}
					seenCTE[name] = true
				}
			}
			if id == 0 {
				id = cte.cte.SourceID
			}
		case src.Subquery != nil && src.Alias == "":
			if seenSub[src.Subquery] || id != 0 && seenSubID[id] {
				r.fail("anonymous subquery is reused in one SELECT")
			}
			seenSub[src.Subquery], seenSubID[id] = true, true
			name = generatedName("__sub_", &r.nextSub, reserved)
		case src.Table != nil && id == 0:
			id = src.Table.SourceID
		}

		nullable := i < lastRight
		if i > 0 && q.From != nil {
			j := q.Joins[i-1]
			if j.Strictness != StrictnessSemi && j.Strictness != StrictnessAnti {
				switch j.Kind {
				case JoinLeft, JoinFull, JoinAsofLeft:
					nullable = true
				}
			}
		}
		b := sourceBinding{name: name, id: id, nullable: nullable}
		if name != "" {
			r.check(sqllex.ValidateIdentifier(name))
			if _, exists := s.named(name); exists {
				r.fail("duplicate source name %q", name)
			}
			if s.byName != nil {
				s.byName[name] = b
			}
		}
		if s.byID != nil && id != 0 {
			s.byID[id] = append(s.byID[id], b)
		}
		s.sources = append(s.sources, b)
	}
	return s
}

func generatedName(prefix string, next *int, reserved map[string]bool) string {
	for {
		*next = *next + 1
		name := prefix + strconv.Itoa(*next)
		if !reserved[name] {
			reserved[name] = true
			return name
		}
	}
}

func (s *sourceScope) findCTE(ref *CTE) (cteBinding, bool) {
	for scope := s; scope != nil; scope = scope.parent {
		for _, c := range scope.ctes {
			switch {
			case ref.SourceID != 0:
				if c.cte.SourceID == ref.SourceID {
					return c, true
				}
			case ref.Name != "" && !ref.Anonymous:
				if !c.cte.Anonymous && c.cte.Name == ref.Name {
					return c, true
				}
			default:
				if c.cte.Query == ref.Query && (c.cte.Anonymous || c.cte.Name == "") {
					return c, true
				}
			}
		}
	}
	return cteBinding{}, false
}

func sourceName(s *TableSource) string {
	switch {
	case s.Alias != "":
		return s.Alias
	case s.Table != nil && s.Table.Alias != "":
		return s.Table.Alias
	case s.Table != nil:
		return tableRef(s.Table).Name
	case s.TableRef.Name != "":
		return s.TableRef.Name
	case s.CTE != nil && !s.CTE.Anonymous:
		return s.CTE.Name
	}
	return ""
}

func tableRef(t *TableDef) TableRef {
	name := t.Name
	if t.OriginalName != "" {
		name = t.OriginalName
	}
	return TableRef{Database: t.Database, Name: name}
}

func (q *SelectPlan) sources() func(func(int, *TableSource) bool) {
	return func(yield func(int, *TableSource) bool) {
		if q.From != nil && !yield(0, q.From) {
			return
		}
		for i := range q.Joins {
			if !yield(i+1, &q.Joins[i].Source) {
				return
			}
		}
	}
}

func (s *sourceScope) named(name string) (sourceBinding, bool) {
	if s.byName != nil {
		b, ok := s.byName[name]
		return b, ok
	}
	if name != "" {
		for _, b := range s.sources {
			if b.name == name {
				return b, true
			}
		}
	}
	return sourceBinding{}, false
}

func (s *sourceScope) columnBinding(c ColumnRef) (sourceBinding, bool) {
	for scope := s; scope != nil; scope = scope.parent {
		if c.SourceID == 0 {
			if b, ok := scope.named(cmp.Or(c.SourceAlias, c.SourceName)); ok {
				return b, true
			}
			continue
		}
		bindings := scope.sources
		if scope.byID != nil {
			bindings = scope.byID[c.SourceID]
		}
		var only sourceBinding
		count := 0
		for _, b := range bindings {
			if b.id != c.SourceID {
				continue
			}
			if c.SourceAlias != "" && b.name == c.SourceAlias {
				return b, true
			}
			only = b
			count++
		}
		if count == 1 {
			return only, true
		}
	}
	return sourceBinding{}, false
}

func projectionName(p Projection) (key, alias string) {
	key, alias = p.Key, p.Alias
	switch n := nodeValue(p.Expr).(type) {
	case Alias:
		if alias == "" {
			alias = n.Alias
		}
	case ColumnRef:
		if key == "" {
			key = n.Key
		}
		if key == "" && alias == "" {
			key = n.Name
		}
	}
	if alias == "" {
		alias = key
	}
	if key == "" {
		key = alias
	}
	return key, alias
}

func directColumn(node ExprNode) (ColumnRef, bool) {
	if a, ok := nodeValue(node).(Alias); ok {
		node = a.Expr
	}
	c, ok := nodeValue(node).(ColumnRef)
	return c, ok
}

func (r *renderer) projectionMetadata(p Projection, key, alias string) ProjectionMetadata {
	m := ProjectionMetadata{Key: key, Alias: alias, Type: p.Type}
	if m.Type.Kind() == chtype.Invalid {
		m.Type = exprType(p.Expr)
	}
	if c, ok := directColumn(p.Expr); ok {
		if source, ok := r.scope.columnBinding(c); ok {
			if source.nullable {
				c = c.LiftNullable()
			}
			c.SourceAlias = source.name
			if c.SourceID == 0 {
				c.SourceID = source.id
			}
		}
		c.Nullable = c.Nullable || chtype.IsNullable(c.Type)
		m.Column = &c
	}
	return m
}

func (r *renderer) writeCTEs(w sqlWriter, s *sourceScope) {
	if len(s.ctes) == 0 {
		return
	}
	recursive := false
	for _, c := range s.ctes {
		if c.cte.Recursive {
			recursive = true
			break
		}
	}
	if recursive {
		w.WriteString("WITH RECURSIVE ")
	} else {
		w.WriteString("WITH ")
	}
	// ClickHouse exposes earlier CTE declarations (plus self for RECURSIVE CTEs).
	for i, c := range s.ctes {
		w.separator(i)
		limit := i
		if c.cte.Recursive {
			limit = i + 1
		}
		r.scope = &sourceScope{parent: s.parent, ctes: s.ctes[:limit]}
		isScalar := c.cte.Scalar || (c.cte.Query == nil && c.cte.Expr != nil)
		if isScalar {
			if c.cte.Query != nil {
				r.fail("scalar CTE %q cannot also specify a Query", c.name)
				return
			}
			if c.cte.Expr == nil {
				r.fail("scalar CTE %q requires an expression", c.name)
				return
			}
			r.writeRequired(w, c.cte.Expr)
			w.WriteString(" AS ")
			r.writeIdent(w, c.name)
		} else {
			if c.cte.Query == nil {
				r.fail("CTE %q requires a Query", c.name)
				return
			}
			r.writeIdent(w, c.name)
			w.WriteString(" AS ")
			r.writeSubquery(w, c.cte.Query)
		}
	}
	r.scope = s
	w.WriteByte(' ')
}

func effectiveProjections(q *SelectPlan) []Projection {
	if len(q.Projections) != 0 || q.From == nil || q.From.Table == nil {
		return q.Projections
	}
	t := q.From.Table
	id := q.From.SourceID
	if id == 0 {
		id = t.SourceID
	}
	out := make([]Projection, 0, len(t.Columns))
	for _, c := range t.Columns {
		if c.Role == ColumnEphemeral || c.DefaultMode == DefaultEphemeral {
			continue
		}
		out = append(out, Projection{Expr: ColumnRef{
			SourceID: id, SourceName: tableRef(t).Name, SourceAlias: sourceName(q.From),
			Name: c.Name, Key: c.Key, Type: c.Type, Computed: c.generated(),
		}})
	}
	return out
}

func sortedSettings(settings []Setting) []Setting {
	if len(settings) < 2 {
		return settings
	}
	out := slices.Clone(settings)
	slices.SortStableFunc(out, func(a, b Setting) int { return cmp.Compare(a.Key, b.Key) })
	return out
}
