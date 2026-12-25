// Package ast defines the immutable SQL IR and context-aware renderer shared
// across expr, schema, query, cksql, and ckadmin with zero transport dependencies.
package ast

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

type (
	ParamDialect uint8
	AliasMode    uint8
	AliasScope   struct {
		mode       AliasMode
		start, end int
	}
	BoundParam struct {
		Name, HTTPText, NativeText string
		Ordinal                    int
		Type                       chtype.TypeDesc
		Value                      any
	}
	BoundRelation struct {
		SourceID       uint64
		Database, Name string
		Ref            string
	}
	RelationScope struct {
		start, end int
	}
	RenderContext struct {
		Dialect                    ParamDialect
		ParamPrefix                string
		Params                     []BoundParam
		ForcedSettings             map[string]any
		AliasMode                  AliasMode
		UnqualifiedCols, HasRawSQL bool
		Extra                      any
		Err                        error
		activeCTEs, aliases        []string
		boundRels                  []BoundRelation
		aliasStart, relStart       int
	}
	RenderBuf struct {
		RC RenderContext
		B  strings.Builder
	}
	RelationSource interface{ RelationAST() Relation }
	QueryNode      interface {
		RenderQuery(rc *RenderContext, b *strings.Builder)
		ProjectionCount() int
	}
	Relation struct {
		SourceID                  uint64
		Database, Name, Alias     string
		Final, HasSample, IsCTE   bool
		HasOffset                 bool
		SampleRatio, SampleOffset float64
		Subquery                  QueryNode
		ColTypes                  []chtype.TypeDesc
	}
)

const (
	ParamClickHouseNative ParamDialect = iota + 1
	ParamClickHouseHTTP
	ParamClickHouseNamedStd
	ParamPositionalQMark
	ParamInlineLiteral
)
const (
	AliasEmitInner AliasMode = iota
	AliasEmitDefinition
	AliasEmitRefIfDeclared
)

var (
	defaultParamNames = [33]string{
		"", "ckp_1", "ckp_2", "ckp_3", "ckp_4", "ckp_5", "ckp_6", "ckp_7", "ckp_8", "ckp_9", "ckp_10",
		"ckp_11", "ckp_12", "ckp_13", "ckp_14", "ckp_15", "ckp_16", "ckp_17", "ckp_18", "ckp_19", "ckp_20",
		"ckp_21", "ckp_22", "ckp_23", "ckp_24", "ckp_25", "ckp_26", "ckp_27", "ckp_28", "ckp_29", "ckp_30", "ckp_31", "ckp_32",
	}
	renderPool = sync.Pool{New: func() any {
		rb := &RenderBuf{RC: RenderContext{Params: make([]BoundParam, 0, 8), aliases: make([]string, 0, 8), activeCTEs: make([]string, 0, 4)}}
		rb.B.Grow(256)
		return rb
	}}
)

func AcquireRender(dialect ParamDialect, prefix string) *RenderBuf {
	rb := renderPool.Get().(*RenderBuf)
	rb.RC.Dialect, rb.RC.ParamPrefix = cmp.Or(dialect, ParamClickHouseNative), cmp.Or(prefix, "ckp_")
	rb.B.Grow(256)
	return rb
}
func ReleaseRender(rb *RenderBuf) {
	if rb == nil {
		return
	}
	rc := &rb.RC
	clear(rc.Params)
	clear(rc.aliases)
	clear(rc.activeCTEs)
	clear(rc.boundRels)
	rc.Params, rc.aliases, rc.activeCTEs, rc.boundRels = rc.Params[:0], rc.aliases[:0], rc.activeCTEs[:0], rc.boundRels[:0]
	rc.ForcedSettings, rc.AliasMode, rc.aliasStart, rc.relStart = nil, AliasEmitInner, 0, 0
	rc.UnqualifiedCols, rc.HasRawSQL, rc.Extra, rc.Err = false, false, nil, nil
	rb.B.Reset()
	renderPool.Put(rb)
}
func NewRenderContext(dialect ParamDialect, prefix string) *RenderContext {
	return &RenderContext{Dialect: cmp.Or(dialect, ParamClickHouseNative), ParamPrefix: cmp.Or(prefix, "ckp_")}
}
func (rc *RenderContext) Fail(err error) { rc.Err = cmp.Or(rc.Err, err) }
func (rc *RenderContext) ForceSetting(key string, val any) {
	if rc.ForcedSettings == nil {
		rc.ForcedSettings = make(map[string]any, 2)
	} else if prev, ok := rc.ForcedSettings[key]; ok && prev != val && fmt.Sprint(prev) != fmt.Sprint(val) {
		rc.Fail(fmt.Errorf("ast: conflicting forced setting %q (%v vs %v)", key, prev, val))
		return
	}
	rc.ForcedSettings[key] = val
}
func (rc *RenderContext) PushAliasScope() AliasScope {
	sc := AliasScope{rc.AliasMode, rc.aliasStart, len(rc.aliases)}
	rc.AliasMode, rc.aliasStart = AliasEmitInner, len(rc.aliases)
	return sc
}
func (rc *RenderContext) PopAliasScope(sc AliasScope) {
	rc.AliasMode, rc.aliasStart, rc.aliases = sc.mode, sc.start, rc.aliases[:sc.end]
}
func (rc *RenderContext) DeclareAlias(name string) {
	if name != "" {
		rc.aliases = append(rc.aliases, name)
	}
}
func (rc *RenderContext) hasAlias(name string) bool {
	return slices.Contains(rc.aliases[rc.aliasStart:], name)
}
func (rc *RenderContext) HasActiveCTE(n string) bool { return slices.Contains(rc.activeCTEs, n) }
func (rc *RenderContext) PushActiveCTE(n string)     { rc.activeCTEs = append(rc.activeCTEs, n) }
func (rc *RenderContext) PopActiveCTEs(mark int)     { rc.activeCTEs = rc.activeCTEs[:mark] }
func (rc *RenderContext) ActiveCTEMark() int         { return len(rc.activeCTEs) }
func (rc *RenderContext) PushRelationScope() RelationScope {
	sc := RelationScope{rc.relStart, len(rc.boundRels)}
	rc.relStart = len(rc.boundRels)
	return sc
}
func (rc *RenderContext) PopRelationScope(sc RelationScope) {
	rc.relStart, rc.boundRels = sc.start, rc.boundRels[:sc.end]
}
func (rc *RenderContext) BindRelation(r Relation) {
	ref := r.RefName()
	if ref == "" {
		return
	}
	for _, prev := range rc.boundRels[rc.relStart:] {
		if prev.Ref == ref {
			if r.SourceID != 0 && prev.SourceID == r.SourceID {
				rc.Fail(fmt.Errorf("query: self-join on %q reuses the same table handle; call .As(...) to create a distinct alias", ref))
			} else if prev.Database != "" || r.Database != "" {
				rc.Fail(fmt.Errorf("query: duplicate relation reference %q in FROM/JOIN (%s vs %s); disambiguate with .As(...)", ref, formatRelDesc(prev.Database, prev.Name), formatRelDesc(r.Database, r.Name)))
			} else {
				rc.Fail(fmt.Errorf("query: duplicate relation alias or table name %q in FROM/JOIN; disambiguate with .As(...)", ref))
			}
			return
		}
	}
	rc.boundRels = append(rc.boundRels, BoundRelation{SourceID: r.SourceID, Database: r.Database, Name: r.Name, Ref: ref})
}
func (rc *RenderContext) CheckColumnBinding(srcID uint64, srcName, colName string) {
	if srcID == 0 || srcName == "" || rc.UnqualifiedCols {
		return
	}
	// Search innermost relation scope outward; first matching Ref determines what SQL resolves srcName to.
	for i := len(rc.boundRels) - 1; i >= 0; i-- {
		rel := rc.boundRels[i]
		if rel.Ref == srcName {
			if rel.SourceID != 0 && rel.SourceID != srcID {
				rc.Fail(fmt.Errorf("query: column %q.%q belongs to a different table definition than active relation %s; disambiguate with .As(...)", srcName, colName, formatRelDesc(rel.Database, cmp.Or(rel.Name, rel.Ref))))
			}
			return
		}
	}
}
func formatRelDesc(db, name string) string {
	if db != "" {
		return fmt.Sprintf("%q.%q", db, name)
	}
	return fmt.Sprintf("%q", name)
}
func (rc *RenderContext) WriteIdent(b *strings.Builder, name string) {
	if err := sqllex.WriteQuotedIdentifier(b, name); err != nil {
		rc.Fail(err)
		b.WriteString("`invalid`")
	}
}
func WrapNullableDesc(desc chtype.TypeDesc) chtype.TypeDesc { return chtype.WrapNullable(desc) }
func RenderExprList(rc *RenderContext, b *strings.Builder, sep string, exprs []Expr) {
	for i, e := range exprs {
		if i > 0 {
			b.WriteString(sep)
		}
		e.Render(rc, b)
	}
}
func (rc *RenderContext) WriteParam(b *strings.Builder, desc chtype.TypeDesc, val any) {
	if ud := chtype.UnwrapValueType(desc); ud.Kind() == chtype.Dynamic || ud.Kind() == chtype.Variant {
		member, payload, isNull, err := chtype.ResolveTaggedParam(desc, val)
		if err != nil {
			rc.Fail(err)
			b.WriteString("NULL")
			return
		}
		if isNull {
			b.WriteString("CAST(NULL AS " + desc.Format() + ")")
			return
		}
		b.WriteString("CAST(")
		rc.WriteParam(b, member, payload)
		b.WriteString(" AS " + desc.Format() + ")")
		return
	}
	if desc.Kind() != chtype.Identifier {
		var err error
		if desc, err = chtype.RebindParameterType(desc, val); err != nil {
			rc.Fail(err)
			b.WriteString("NULL")
			return
		}
	}
	if rc.Dialect == ParamInlineLiteral || (rc.Dialect == ParamPositionalQMark && desc.Kind() == chtype.Identifier) {
		if desc.Kind() == chtype.Identifier {
			if s, err := chtype.FormatHTTPParam(desc, val); err != nil {
				rc.Fail(err)
				b.WriteString("`invalid`")
			} else {
				rc.WriteIdent(b, s)
			}
		} else if lit, err := chtype.FormatTypedSQLLiteral(desc, val); err != nil {
			rc.Fail(err)
			b.WriteString("NULL")
		} else {
			b.WriteString(lit)
		}
		return
	}
	httpText, nativeText, err := chtype.FormatParamPair(desc, val)
	if err != nil {
		rc.Fail(err)
		b.WriteString("NULL")
		return
	}
	ord, name := len(rc.Params)+1, rc.ParamPrefix
	if name == "ckp_" && ord < len(defaultParamNames) {
		name = defaultParamNames[ord]
	} else {
		name += strconv.Itoa(ord)
	}
	rc.Params = append(rc.Params, BoundParam{Name: name, Ordinal: ord, Type: desc, Value: val, HTTPText: httpText, NativeText: nativeText})
	if rc.Dialect == ParamPositionalQMark {
		b.WriteByte('?')
		return
	}
	b.WriteByte('{')
	b.WriteString(name)
	b.WriteByte(':')
	b.WriteString(desc.Format())
	b.WriteByte('}')
}

func (r Relation) RefName() string { return cmp.Or(r.Alias, r.Name) }
func (r Relation) Render(rc *RenderContext, b *strings.Builder) {
	if r.Subquery != nil {
		b.WriteByte('(')
		r.Subquery.RenderQuery(rc, b)
		b.WriteByte(')')
	} else {
		if r.Database != "" && !r.IsCTE {
			rc.WriteIdent(b, r.Database)
			b.WriteByte('.')
		}
		rc.WriteIdent(b, r.Name)
	}
	if r.Alias != "" && (r.Subquery != nil || r.Alias != r.Name) {
		b.WriteString(" AS ")
		rc.WriteIdent(b, r.Alias)
	}
	if r.Subquery == nil && r.Final {
		b.WriteString(" FINAL")
	}
	if r.Subquery == nil && r.HasSample {
		var num [32]byte
		b.WriteString(" SAMPLE ")
		b.Write(strconv.AppendFloat(num[:0], r.SampleRatio, 'g', -1, 64))
		if r.HasOffset {
			b.WriteString(" OFFSET ")
			b.Write(strconv.AppendFloat(num[:0], r.SampleOffset, 'g', -1, 64))
		}
	}
}
