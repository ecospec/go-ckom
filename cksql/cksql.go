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
	boolDesc  = chtype.MustParse("Bool")
	identDesc = chtype.MustParse("Identifier")
	dtUTCDesc = chtype.MustParse("DateTime('UTC')")
)

type (
	constantSQL  string
	constantPath string
)

type identArg struct{ name string }
type identParamArg struct{ name string }
type typedParamArg struct {
	desc chtype.TypeDesc
	val  any
	err  error
}

// Ident marks name to be interpolated as a safely backtick-quoted SQL identifier.
func Ident(name string) any { return identArg{name: name} }

// IdentParam binds name as a ClickHouse {ckp_N:Identifier} parameter.
func IdentParam(name string) any { return identParamArg{name: name} }

// Param binds val with an explicit typed ClickHouse descriptor {ckp_N:Type}.
func Param[T any](typ cktype.Type[T], val T) any { return RawParam(typ, val) }

// RawParam binds an untyped value val with an explicit ClickHouse type descriptor.
func RawParam(typ cktype.AnyType, val any) any {
	if typ == nil || !typ.Valid() {
		return typedParamArg{err: errors.New("cksql.Param: empty ClickHouse type descriptor")}
	}
	desc, err := chtype.Parse(typ.SQL())
	if err != nil {
		return typedParamArg{err: fmt.Errorf("cksql.Param: %w", err)}
	}
	return typedParamArg{desc: desc, val: val}
}

// Keyword validates kw against ClickHouse's system.keywords catalog.
func Keyword(kw string) Fragment {
	canonical, ok := lookupKeyword(kw)
	if !ok {
		return Fragment{err: fmt.Errorf("cksql.Keyword: unknown ClickHouse keyword %q", kw)}
	}
	return Fragment{chunks: []ast.FragmentChunk{{Raw: canonical}}}
}

// Fragment is an immutable, verified raw ClickHouse SQL fragment.
type Fragment struct {
	chunks        []ast.FragmentChunk
	needsValidate bool
	err           error
}

// SQL compiles a compile-time constant SQL template with typed placeholders (`?`).
func SQL(tmpl constantSQL, args ...any) Fragment { return buildFragment(string(tmpl), args...) }

// Embed loads a static SQL file from a compiler-sealed //go:embed embed.FS.
func Embed(fsys embed.FS, path constantPath, args ...any) Fragment {
	data, err := fsys.ReadFile(string(path))
	if err != nil {
		return Fragment{err: fmt.Errorf("cksql.Embed(%q): %w", string(path), err)}
	}
	content := strings.TrimSpace(strings.TrimPrefix(string(data), "\xef\xbb\xbf"))
	return buildFragment(content, args...)
}

// Join concatenates parts using a compile-time constant SQL separator.
func Join(parts []Fragment, sep constantSQL) Fragment {
	var chunks []ast.FragmentChunk
	needsVal := strings.ContainsAny(string(sep), ";\x00-")
	for i, f := range parts {
		if f.err != nil {
			return Fragment{err: f.err}
		}
		if f.needsValidate {
			needsVal = true
		}
		if i > 0 && sep != "" {
			chunks = append(chunks, ast.FragmentChunk{Raw: string(sep)})
		}
		chunks = append(chunks, f.chunks...)
	}
	return Fragment{chunks: chunks, needsValidate: needsVal}
}

func liftAST(frag Fragment, typ cktype.AnyType) (ast.Expr, chtype.TypeDesc) {
	if typ == nil || !typ.Valid() {
		return ast.ErrExpr{Err: errors.New("cksql: empty ClickHouse type descriptor")}, chtype.TypeDesc{}
	}
	d, err := chtype.Parse(typ.SQL())
	if err != nil {
		return ast.ErrExpr{Err: err}, chtype.TypeDesc{}
	}
	if frag.err != nil {
		return ast.ErrExpr{Err: frag.err, Type: d}, d
	}
	return ast.FragmentExpr{Chunks: frag.chunks, Type: d}, d
}

// Expr lifts a safe Fragment into a typed expr.Expr[T].
func Expr[T any](frag Fragment, typ cktype.Type[T]) expr.Expr[T] {
	node, d := liftAST(frag, typ)
	return expr.FromAST[T](node, d)
}

// Bool lifts a safe Fragment into an expr.Bool predicate.
func Bool(frag Fragment) expr.Bool {
	if frag.err != nil {
		return expr.BoolFromAST(ast.ErrExpr{Err: frag.err, Type: boolDesc})
	}
	return expr.BoolFromAST(ast.FragmentExpr{Chunks: frag.chunks, Type: boolDesc})
}

// WindowExpr lifts a safe Fragment into a typed expr.Window[T].
func WindowExpr[T any](frag Fragment, typ cktype.Type[T]) expr.Window[T] {
	node, d := liftAST(frag, typ)
	return expr.WindowFromAST[T](node, d)
}

// ToSQL compiles the Fragment into a single-statement-verified query.CompiledPlan.
func (f Fragment) ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error) {
	if f.err != nil {
		return query.CompiledPlan{}, f.err
	}
	target := query.ResolveTarget(opts)
	rc := ast.NewRenderContext(target.ParamDialect, target.ParamPrefix)
	var b strings.Builder
	b.Grow(max(64, len(f.chunks)*16))
	ast.FragmentExpr{Chunks: f.chunks}.Render(rc, &b)
	if rc.Err != nil {
		return query.CompiledPlan{}, rc.Err
	}
	query.AppendInlineSettings(&b, target.SettingsMode, rc.ForcedSettings, nil)
	sqlText := b.String()
	hadInline := target.SettingsMode != query.SettingsWireOutOfBand && len(rc.ForcedSettings) > 0
	if f.needsValidate || hadInline {
		var err error
		sqlText, err = sqllex.ValidateSingleStatement(sqlText)
		if err != nil {
			return query.CompiledPlan{}, err
		}
	} else if strings.IndexByte(sqlText, 0) >= 0 {
		return query.CompiledPlan{}, errors.New("sql: statement contains NUL byte")
	}
	var caps query.DriverCapabilities
	if len(rc.Params) > 0 && target.ParamDialect == query.ParamClickHouseNative {
		caps |= query.CapNativeParams
	}
	return query.CompiledPlan{
		Statement:      sqlText,
		OrderedParams:  query.ConvertParams(rc.Params),
		ForcedSettings: rc.ForcedSettings,
		RequiredCaps:   caps,
	}, nil
}

type tmplPart struct {
	raw     string
	argPos  int // >= 0 means placeholder index at byte offset
	byteOff int
}

type parsedTemplate struct {
	parts         []tmplPart
	argCount      int
	needsValidate bool
	err           error
}

var (
	tmplCache      sync.Map
	tmplCacheCount atomic.Int32
)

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
	start, argCount := 0, 0
	needsVal := false
	for i := 0; i < len(tmpl); {
		s := tmpl[i:]
		switch {
		case s[0] == ';' || s[0] == 0:
			needsVal = true
			i++
		case s[0] == '?':
			if start < i {
				parts = append(parts, tmplPart{raw: tmpl[start:i], argPos: -1})
			}
			i++
			if len(s) > 1 && s[1] == '?' {
				parts = append(parts, tmplPart{raw: "?", argPos: -1})
				i++
			} else {
				parts = append(parts, tmplPart{argPos: argCount, byteOff: i - 1})
				argCount++
			}
			start = i
		case s[0] == '#' || (s[0] == '-' && len(s) > 1 && s[1] == '-'):
			if end := strings.IndexByte(s, '\n'); end >= 0 {
				i += end
			} else {
				i = len(tmpl)
			}
		case s[0] == '/' && len(s) > 1 && s[1] == '*':
			end := sqllex.OpaqueToken(s)
			if end == 0 {
				return &parsedTemplate{err: errors.New("cksql: template has an unterminated block comment")}
			}
			i += end
		case s[0] == '\'' || s[0] == '"' || s[0] == '`':
			end := sqllex.QuotedEnd(s)
			if end == len(s) && (end < 2 || s[end-1] != s[0] || isEscapedEnd(s)) {
				return &parsedTemplate{err: fmt.Errorf("cksql: template has an unterminated %q quote", s[0])}
			}
			i += end
		case s[0] == '$':
			if end := sqllex.WordEnd(s, 1); end < len(s) && s[end] == '$' {
				n := sqllex.OpaqueToken(s)
				if n == 0 {
					return &parsedTemplate{err: errors.New("cksql: template has an unterminated heredoc")}
				}
				i += n
			} else {
				i++
			}
		case sqllex.WordByte(s[0]):
			i = sqllex.WordEnd(tmpl, i+1)
			for i < len(tmpl) && tmpl[i] == '$' {
				i++
			}
		default:
			i++
		}
	}
	if start < len(tmpl) {
		parts = append(parts, tmplPart{raw: tmpl[start:], argPos: -1})
	}
	if !needsVal {
		// Validate static template once (catches empty/comment-only templates or leading/trailing whitespace trimming).
		trimmed := strings.TrimSpace(tmpl)
		if trimmed == "" || trimmed != tmpl {
			needsVal = true
		}
	}
	return &parsedTemplate{parts: parts, argCount: argCount, needsValidate: needsVal}
}

func isEscapedEnd(s string) bool {
	bs := 0
	for i := len(s) - 2; i >= 1 && s[i] == '\\'; i-- {
		bs++
	}
	return bs%2 == 1
}

func buildFragment(tmpl string, args ...any) Fragment {
	pt := parseTemplate(tmpl)
	if pt.err != nil {
		return Fragment{err: pt.err}
	}
	if pt.argCount != len(args) {
		if len(args) < pt.argCount {
			for _, p := range pt.parts {
				if p.argPos == len(args) {
					return Fragment{err: fmt.Errorf("cksql: template placeholder at byte %d has no matching argument", p.byteOff)}
				}
			}
		}
		return Fragment{err: fmt.Errorf("cksql: template has %d '?' placeholders, got %d arguments", pt.argCount, len(args))}
	}
	chunks := make([]ast.FragmentChunk, len(pt.parts))
	needsVal := pt.needsValidate
	for i, p := range pt.parts {
		if p.argPos < 0 {
			chunks[i] = ast.FragmentChunk{Raw: p.raw}
			continue
		}
		ch, argNeedsVal, err := argToChunk(args[p.argPos])
		if err != nil {
			return Fragment{err: err}
		}
		if argNeedsVal {
			needsVal = true
		}
		chunks[i] = ch
	}
	return Fragment{chunks: chunks, needsValidate: needsVal}
}

func argToChunk(arg any) (ast.FragmentChunk, bool, error) {
	switch v := arg.(type) {
	case Fragment:
		if v.err != nil {
			return ast.FragmentChunk{}, false, v.err
		}
		return ast.FragmentChunk{Expr: ast.FragmentExpr{Chunks: v.chunks}}, true, nil
	case identArg:
		if err := sqllex.ValidateIdentifier(v.name); err != nil {
			return ast.FragmentChunk{}, false, fmt.Errorf("cksql.Ident: %w", err)
		}
		return ast.FragmentChunk{Ident: v.name}, false, nil
	case identParamArg:
		if err := sqllex.ValidateIdentifier(v.name); err != nil {
			return ast.FragmentChunk{}, false, fmt.Errorf("cksql.IdentParam: %w", err)
		}
		return ast.FragmentChunk{Expr: ast.ParamExpr{Type: identDesc, Value: v.name}}, false, nil
	case typedParamArg:
		if v.err != nil {
			return ast.FragmentChunk{}, false, v.err
		}
		return ast.FragmentChunk{Expr: ast.ParamExpr{Type: v.desc, Value: v.val}}, false, nil
	case ast.RelationSource:
		if validatable, ok := v.(interface{ Validate() error }); ok {
			if err := validatable.Validate(); err != nil {
				return ast.FragmentChunk{}, false, err
			}
		}
		r := v.RelationAST()
		return ast.FragmentChunk{Relation: &r}, false, nil
	case expr.AnyExpr:
		node := v.ExprAST()
		if node == nil {
			return ast.FragmentChunk{}, false, errors.New("cksql: nil or omitted expression argument")
		}
		return ast.FragmentChunk{Expr: node}, false, nil
	case ast.QueryNode:
		r := ast.Relation{Subquery: v}
		return ast.FragmentChunk{Relation: &r}, true, nil
	case nil:
		return ast.FragmentChunk{}, false, errors.New("cksql: nil argument requires explicit cksql.Param(schema.Nullable(...), ...)")
	default:
		desc, err := inferPlainParamType(arg)
		if err != nil {
			return ast.FragmentChunk{}, false, err
		}
		return ast.FragmentChunk{Expr: ast.ParamExpr{Type: desc, Value: arg}}, false, nil
	}
}

func inferPlainParamType(arg any) (chtype.TypeDesc, error) {
	var typeName string
	switch v := arg.(type) {
	case string:
		typeName = "String"
	case bool:
		typeName = "Bool"
	case int, int64:
		typeName = "Int64"
	case int8:
		typeName = "Int8"
	case int16:
		typeName = "Int16"
	case int32:
		typeName = "Int32"
	case uint, uint64:
		typeName = "UInt64"
	case uint8:
		typeName = "UInt8"
	case uint16:
		typeName = "UInt16"
	case uint32:
		typeName = "UInt32"
	case float32:
		typeName = "Float32"
	case float64:
		typeName = "Float64"
	case cktype.BFloat16:
		typeName = "BFloat16"
	case cktype.Int128:
		typeName = "Int128"
	case cktype.Int256:
		typeName = "Int256"
	case cktype.UInt128:
		typeName = "UInt128"
	case cktype.UInt256:
		typeName = "UInt256"
	case cktype.UUID:
		typeName = "UUID"
	case netip.Addr:
		if v.Is4() {
			typeName = "IPv4"
		} else if v.Is6() && v.Zone() == "" {
			typeName = "IPv6"
		} else {
			return chtype.TypeDesc{}, fmt.Errorf("cksql: invalid IP address %q", v)
		}
	case cktype.Date:
		typeName = "Date"
	case cktype.Date32:
		typeName = "Date32"
	case time.Time:
		return dtUTCDesc, nil
	case cktype.JSONDoc:
		typeName = "JSON"
	case []string:
		typeName = "Array(String)"
	case []bool:
		typeName = "Array(Bool)"
	case []int8:
		typeName = "Array(Int8)"
	case []int16:
		typeName = "Array(Int16)"
	case []int32:
		typeName = "Array(Int32)"
	case []int64:
		typeName = "Array(Int64)"
	case []uint8:
		typeName = "Array(UInt8)"
	case []uint16:
		typeName = "Array(UInt16)"
	case []uint32:
		typeName = "Array(UInt32)"
	case []uint64:
		typeName = "Array(UInt64)"
	case []float32:
		typeName = "Array(Float32)"
	case []float64:
		typeName = "Array(Float64)"
	default:
		return chtype.TypeDesc{}, fmt.Errorf("cksql: unsupported placeholder arg %T (wrap with cksql.Param)", arg)
	}
	return chtype.MustParse(typeName), nil
}
