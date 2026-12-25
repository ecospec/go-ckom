// Package cksql provides a compile-time safe raw ClickHouse SQL escape hatch.
// Templates must be Go string constants (cksql.SQL) or static //go:embed files
// (cksql.Embed with concrete embed.FS).
package cksql

import (
	"embed"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/query"
)

var (
	boolDesc, identDesc = chtype.MustParse("Bool"), chtype.MustParse("Identifier")
	tmplCache           sync.Map
	tmplCacheCount      atomic.Int32
	plainDescs          = [...]chtype.TypeDesc{
		chtype.MustParse("String"), boolDesc, chtype.MustParse("Int8"), chtype.MustParse("Int16"), chtype.MustParse("Int32"), chtype.MustParse("Int64"),
		chtype.MustParse("UInt8"), chtype.MustParse("UInt16"), chtype.MustParse("UInt32"), chtype.MustParse("UInt64"),
		chtype.MustParse("Float32"), chtype.MustParse("Float64"), chtype.MustParse("BFloat16"),
		chtype.MustParse("Int128"), chtype.MustParse("Int256"), chtype.MustParse("UInt128"), chtype.MustParse("UInt256"),
		chtype.MustParse("UUID"), chtype.MustParse("Date"), chtype.MustParse("Date32"), chtype.MustParse("DateTime('UTC')"), chtype.MustParse("JSON"),
		chtype.MustParse("Array(String)"), chtype.MustParse("Array(Bool)"), chtype.MustParse("Array(Int8)"), chtype.MustParse("Array(Int16)"),
		chtype.MustParse("Array(Int32)"), chtype.MustParse("Array(Int64)"), chtype.MustParse("Array(UInt8)"), chtype.MustParse("Array(UInt16)"),
		chtype.MustParse("Array(UInt32)"), chtype.MustParse("Array(UInt64)"), chtype.MustParse("Array(Float32)"), chtype.MustParse("Array(Float64)"),
		chtype.MustParse("IPv4"), chtype.MustParse("IPv6"), chtype.MustParse("Dynamic"),
	}
)

type (
	constantSQL   string
	constantPath  string
	identArg      struct{ name string }
	identParamArg struct{ name string }
	Fragment      struct {
		chunks        []ast.FragmentChunk
		needsValidate bool
		err           error
	}
	tmplPart struct {
		raw    string
		argPos int
	}
	parsedTemplate struct {
		parts         []tmplPart
		argCount      int
		needsValidate bool
		err           error
	}
)

func Ident(name string) any      { return identArg{name} }
func IdentParam(name string) any { return identParamArg{name} }
func Param[T any](typ cktype.Type[T], v T) any {
	if !typ.Valid() {
		return ast.ErrNode(errors.New("cksql.Param: empty ClickHouse type"), chtype.TypeDesc{})
	}
	desc, err := chtype.Parse(typ.SQL())
	if err != nil {
		return ast.ErrNode(fmt.Errorf("cksql.Param: %w", err), chtype.TypeDesc{})
	}
	return ast.ParamNode(desc, v)
}
func SQL(tmpl constantSQL, args ...any) Fragment { return buildFragment(string(tmpl), args...) }
func Embed(fsys embed.FS, path constantPath, args ...any) Fragment {
	data, err := fsys.ReadFile(string(path))
	if err != nil {
		return Fragment{err: fmt.Errorf("cksql.Embed(%q): %w", string(path), err)}
	}
	return buildFragment(strings.TrimSpace(strings.TrimPrefix(string(data), "\xef\xbb\xbf")), args...)
}
func Join(parts []Fragment, sep constantSQL) Fragment {
	var chunks []ast.FragmentChunk
	needsVal := strings.ContainsAny(string(sep), ";\x00-")
	for i, f := range parts {
		if f.err != nil {
			return Fragment{err: f.err}
		}
		needsVal = needsVal || f.needsValidate
		if i > 0 && sep != "" {
			chunks = append(chunks, ast.FragmentChunk{Raw: string(sep)})
		}
		chunks = append(chunks, f.chunks...)
	}
	return Fragment{chunks: chunks, needsValidate: needsVal}
}
func liftAST(frag Fragment, typ cktype.AnyType) (ast.Expr, chtype.TypeDesc) {
	if typ == nil || !typ.Valid() {
		return ast.ErrNode(errors.New("cksql: empty ClickHouse type"), chtype.TypeDesc{}), chtype.TypeDesc{}
	}
	d, err := chtype.Parse(typ.SQL())
	if err != nil {
		return ast.ErrNode(err, chtype.TypeDesc{}), chtype.TypeDesc{}
	}
	if frag.err != nil {
		return ast.ErrNode(frag.err, d), d
	}
	return ast.FragmentNode(frag.chunks, d), d
}
func Expr[T any](frag Fragment, typ cktype.Type[T]) expr.Expr[T] {
	n, d := liftAST(frag, typ)
	return expr.FromAST[T](n, d)
}
func WindowExpr[T any](frag Fragment, typ cktype.Type[T]) expr.Window[T] {
	n, d := liftAST(frag, typ)
	return expr.WindowFromAST[T](n, d)
}
func Bool(frag Fragment) expr.Bool {
	if frag.err != nil {
		return expr.BoolFromAST(ast.ErrNode(frag.err, boolDesc))
	}
	return expr.BoolFromAST(ast.FragmentNode(frag.chunks, boolDesc))
}

func (f Fragment) ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error) {
	return f.compile(query.ResolveTarget(opts), nil)
}

func (f Fragment) compile(target query.CompileTarget, extra []query.SettingKV) (query.CompiledPlan, error) {
	if f.err != nil {
		return query.CompiledPlan{}, f.err
	}
	if err := query.ValidateSettings(extra); err != nil {
		return query.CompiledPlan{}, err
	}
	rb := ast.AcquireRender(target.ParamDialect, target.ParamPrefix)
	defer ast.ReleaseRender(rb)
	rc, b := &rb.RC, &rb.B
	rc.HasRawSQL = true
	for _, ch := range f.chunks {
		switch {
		case ch.Err != nil:
			rc.Fail(ch.Err)
		case ch.Relation != nil:
			ch.Relation.Render(rc, b)
		case ch.Expr != nil:
			ch.Expr.Render(rc, b)
		case ch.Ident != "":
			rc.WriteIdent(b, ch.Ident)
		default:
			b.WriteString(ch.Raw)
		}
		if rc.Err != nil {
			return query.CompiledPlan{}, rc.Err
		}
	}
	sqlText := b.String()
	hasInline := target.SettingsMode != query.SettingsWireOutOfBand && (len(rc.ForcedSettings) > 0 || (target.SettingsMode == query.SettingsInlineAll && len(extra) > 0))
	if hasInline {
		var err error
		if sqlText, err = query.MergeSettingsSQL(sqlText, target.SettingsMode, rc.ForcedSettings, extra); err != nil {
			return query.CompiledPlan{}, err
		}
	} else if f.needsValidate {
		var err error
		if sqlText, err = sqllex.ValidateSingleStatement(sqlText); err != nil {
			return query.CompiledPlan{}, err
		}
	} else if strings.IndexByte(sqlText, 0) >= 0 {
		return query.CompiledPlan{}, errors.New("sql: statement contains NUL byte")
	}
	var caps query.DriverCapabilities
	if len(rc.Params) > 0 && target.ParamDialect == query.ParamClickHouseNative {
		caps |= query.CapNativeParams
	}
	plan := query.CompiledPlan{
		Statement: sqlText, OrderedParams: query.ConvertParams(rc.Params),
		ForcedSettings: rc.ForcedSettings, UserSettings: append([]query.SettingKV(nil), extra...),
		RequiredCaps: caps,
	}
	return plan.WithCompiler(target, f.compile), nil
}

func parseTemplate(tmpl string) *parsedTemplate {
	if v, ok := tmplCache.Load(tmpl); ok {
		return v.(*parsedTemplate)
	}
	pt := scanTemplate(tmpl)
	if len(tmpl) <= 4096 && tmplCacheCount.Load() < 2048 {
		if actual, loaded := tmplCache.LoadOrStore(tmpl, pt); loaded {
			return actual.(*parsedTemplate)
		}
		tmplCacheCount.Add(1)
	}
	return pt
}

func scanTemplate(tmpl string) *parsedTemplate {
	var parts []tmplPart
	start, argCount, needsVal := 0, 0, false
	for i := 0; i < len(tmpl); {
		s := tmpl[i:]
		switch {
		case s[0] == ';' || s[0] == 0:
			needsVal, i = true, i+1
		case s[0] == '?':
			if start < i {
				parts = append(parts, tmplPart{tmpl[start:i], -1})
			}
			i++
			if len(s) > 1 && s[1] == '?' {
				parts, i = append(parts, tmplPart{"?", -1}), i+1
			} else {
				parts, argCount = append(parts, tmplPart{"", argCount}), argCount+1
			}
			start = i
		case s[0] == '\'' || s[0] == '"' || s[0] == '`':
			end := sqllex.QuotedEnd(s)
			bs := 0
			for j := end - 2; j >= 1 && s[j] == '\\'; j-- {
				bs++
			}
			if end == len(s) && (end < 2 || s[end-1] != s[0] || bs%2 == 1) {
				return &parsedTemplate{err: fmt.Errorf("cksql: unterminated %q quote", s[0])}
			}
			i += end
		case s[0] == '#' || (s[0] == '-' && len(s) > 1 && s[1] == '-') || (s[0] == '/' && len(s) > 1 && s[1] == '*') || (s[0] == '$' && sqllex.WordEnd(s, 1) < len(s) && s[sqllex.WordEnd(s, 1)] == '$'):
			n := sqllex.OpaqueToken(s)
			if n == 0 {
				return &parsedTemplate{err: errors.New("cksql: unterminated comment or heredoc")}
			}
			i += n
		case sqllex.WordByte(s[0]):
			for i = sqllex.WordEnd(tmpl, i+1); i < len(tmpl) && tmpl[i] == '$'; i++ {
			}
		default:
			i++
		}
	}
	if start < len(tmpl) {
		parts = append(parts, tmplPart{tmpl[start:], -1})
	}
	if !needsVal {
		trimmed := strings.TrimSpace(tmpl)
		needsVal = trimmed == "" || trimmed != tmpl
	}
	return &parsedTemplate{parts, argCount, needsVal, nil}
}

func buildFragment(tmpl string, args ...any) Fragment {
	pt := parseTemplate(tmpl)
	if pt.err != nil {
		return Fragment{err: pt.err}
	}
	if pt.argCount != len(args) {
		return Fragment{err: fmt.Errorf("cksql: template has %d '?' placeholders, got %d arguments", pt.argCount, len(args))}
	}
	chunks, needsVal := make([]ast.FragmentChunk, len(pt.parts)), pt.needsValidate
	for i, p := range pt.parts {
		if p.argPos < 0 {
			chunks[i] = ast.FragmentChunk{Raw: p.raw}
			continue
		}
		ch, argNeedsVal, err := argToChunk(args[p.argPos])
		if err != nil {
			return Fragment{err: err}
		}
		needsVal, chunks[i] = needsVal || argNeedsVal, ch
	}
	return Fragment{chunks: chunks, needsValidate: needsVal}
}

func argToChunk(arg any) (ast.FragmentChunk, bool, error) {
	switch v := arg.(type) {
	case Fragment:
		if v.err != nil {
			return ast.FragmentChunk{}, false, v.err
		}
		return ast.FragmentChunk{Expr: ast.FragmentNode(v.chunks, chtype.TypeDesc{})}, true, nil
	case identArg:
		return ast.FragmentChunk{Ident: v.name}, false, sqllex.ValidateIdentifier(v.name)
	case identParamArg:
		return ast.FragmentChunk{Expr: ast.ParamNode(identDesc, v.name)}, false, sqllex.ValidateIdentifier(v.name)
	case *ast.Node:
		if v == nil || v.Kind == ast.KindErr {
			return ast.FragmentChunk{}, false, errors.New("cksql: nil or invalid expression")
		}
		return ast.FragmentChunk{Expr: v}, false, nil
	case ast.RelationSource:
		if val, ok := v.(interface{ Validate() error }); ok {
			if err := val.Validate(); err != nil {
				return ast.FragmentChunk{}, false, err
			}
		}
		r := v.RelationAST()
		return ast.FragmentChunk{Relation: &r}, false, nil
	case expr.AnyExpr:
		if node := v.ExprAST(); node != nil {
			return ast.FragmentChunk{Expr: node}, false, nil
		}
		return ast.FragmentChunk{}, false, errors.New("cksql: nil or omitted expression")
	case ast.QueryNode:
		return ast.FragmentChunk{Relation: &ast.Relation{Subquery: v}}, true, nil
	case nil:
		return ast.FragmentChunk{}, false, errors.New("cksql: nil requires explicit cksql.Param")
	default:
		desc, err := inferPlainParamType(arg)
		return ast.FragmentChunk{Expr: ast.ParamNode(desc, arg)}, false, err
	}
}

func inferPlainParamType(arg any) (chtype.TypeDesc, error) {
	idx := -1
	switch v := arg.(type) {
	case string:
		idx = 0
	case bool:
		idx = 1
	case int8:
		idx = 2
	case int16:
		idx = 3
	case int32:
		idx = 4
	case int, int64:
		idx = 5
	case uint8:
		idx = 6
	case uint16:
		idx = 7
	case uint32:
		idx = 8
	case uint, uint64:
		idx = 9
	case float32:
		idx = 10
	case float64:
		idx = 11
	case cktype.BFloat16:
		idx = 12
	case cktype.Int128:
		idx = 13
	case cktype.Int256:
		idx = 14
	case cktype.UInt128:
		idx = 15
	case cktype.UInt256:
		idx = 16
	case cktype.UUID:
		idx = 17
	case cktype.Date:
		idx = 18
	case cktype.Date32:
		idx = 19
	case time.Time:
		idx = 20
	case cktype.JSONDoc:
		idx = 21
	case []string:
		idx = 22
	case []bool:
		idx = 23
	case []int8:
		idx = 24
	case []int16:
		idx = 25
	case []int32:
		idx = 26
	case []int64:
		idx = 27
	case []uint8:
		idx = 28
	case []uint16:
		idx = 29
	case []uint32:
		idx = 30
	case []uint64:
		idx = 31
	case []float32:
		idx = 32
	case []float64:
		idx = 33
	case netip.Addr:
		if v.Is4() {
			idx = 34
		} else if v.Is6() && v.Zone() == "" {
			idx = 35
		}
	case cktype.Dynamic:
		idx = 36
	}
	if idx >= 0 {
		return plainDescs[idx], nil
	}
	return chtype.TypeDesc{}, fmt.Errorf("cksql: unsupported arg %T (wrap with cksql.Param)", arg)
}
