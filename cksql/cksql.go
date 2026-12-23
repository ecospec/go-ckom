// Package cksql provides a compile-time safe raw ClickHouse SQL escape hatch.
// Templates must be Go string constants (cksql.SQL) or static //go:embed files
// (cksql.Embed with concrete embed.FS). Table sources including schema.Final(tbl)
// and schema.Sample(tbl, ...) are rendered directly via ast.RelationSource with zero reflection.
package cksql

import (
	"embed"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/query"
)

var (
	boolDesc    = chtype.MustParse("Bool")
	identDesc   = chtype.MustParse("Identifier")
	stringDesc  = chtype.MustParse("String")
	int8Desc    = chtype.MustParse("Int8")
	int16Desc   = chtype.MustParse("Int16")
	int32Desc   = chtype.MustParse("Int32")
	int64Desc   = chtype.MustParse("Int64")
	int128Desc  = chtype.MustParse("Int128")
	int256Desc  = chtype.MustParse("Int256")
	uint8Desc   = chtype.MustParse("UInt8")
	uint16Desc  = chtype.MustParse("UInt16")
	uint32Desc  = chtype.MustParse("UInt32")
	uint64Desc  = chtype.MustParse("UInt64")
	uint128Desc = chtype.MustParse("UInt128")
	uint256Desc = chtype.MustParse("UInt256")
	float32Desc = chtype.MustParse("Float32")
	float64Desc = chtype.MustParse("Float64")
	bf16Desc    = chtype.MustParse("BFloat16")
	uuidDesc    = chtype.MustParse("UUID")
	ipv4Desc    = chtype.MustParse("IPv4")
	ipv6Desc    = chtype.MustParse("IPv6")
	dateDesc    = chtype.MustParse("Date")
	date32Desc  = chtype.MustParse("Date32")
	dtUTCDesc   = chtype.MustParse("DateTime('UTC')")
	jsonDesc    = chtype.MustParse("JSON")
	arrStrDesc  = chtype.MustParse("Array(String)")
	arrBoolDesc = chtype.MustParse("Array(Bool)")
	arrI8Desc   = chtype.MustParse("Array(Int8)")
	arrI16Desc  = chtype.MustParse("Array(Int16)")
	arrI32Desc  = chtype.MustParse("Array(Int32)")
	arrI64Desc  = chtype.MustParse("Array(Int64)")
	arrU8Desc   = chtype.MustParse("Array(UInt8)")
	arrU16Desc  = chtype.MustParse("Array(UInt16)")
	arrU32Desc  = chtype.MustParse("Array(UInt32)")
	arrU64Desc  = chtype.MustParse("Array(UInt64)")
	arrF32Desc  = chtype.MustParse("Array(Float32)")
	arrF64Desc  = chtype.MustParse("Array(Float64)")
)

// Unexported string types enforce Go compile-time string constants at call sites.
type (
	constantSQL  string
	constantPath string
)

type identArg struct {
	name string
}

type identParamArg struct {
	name string
}

type typedParamArg struct {
	desc chtype.TypeDesc
	val  any
	err  error
}

// Ident marks name to be interpolated as a safely backtick-quoted SQL identifier.
func Ident(name string) any { return identArg{name: name} }

// IdentParam binds name as a ClickHouse `{ckp_N:Identifier}` parameter
// (unquoted HTTP param text; single-quoted FieldDump text for ClickHouse Native TCP).
func IdentParam(name string) any { return identParamArg{name: name} }

// Param binds val with an explicit typed ClickHouse descriptor `{ckp_N:Type}`.
func Param[T any](typ cktype.Type[T], val T) any {
	return RawParam(typ, val)
}

// RawParam binds an untyped value val with an explicit ClickHouse type descriptor `{ckp_N:Type}`.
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

// Keyword validates kw against ClickHouse's system.keywords catalog and embeds its canonical spelling.
func Keyword(kw string) Fragment {
	canonical, ok := lookupKeyword(kw)
	if !ok {
		return Fragment{err: fmt.Errorf("cksql.Keyword: unknown ClickHouse keyword %q", kw)}
	}
	return Fragment{chunks: []ast.FragmentChunk{{Raw: canonical}}}
}

// Fragment is an immutable, verified raw ClickHouse SQL fragment.
type Fragment struct {
	chunks []ast.FragmentChunk
	err    error
}

// SQL compiles a compile-time constant SQL template with typed placeholders (`?`).
// Use `??` for a literal question mark. Passing a runtime `var s string` fails at compile time.
func SQL(tmpl constantSQL, args ...any) Fragment {
	return buildFragment(string(tmpl), args...)
}

// Embed loads a static SQL file from a compiler-sealed //go:embed embed.FS.
// Passing an arbitrary fs.FS (e.g., os.DirFS) or runtime path fails at compile time.
func Embed(fsys embed.FS, path constantPath, args ...any) Fragment {
	data, err := fsys.ReadFile(string(path))
	if err != nil {
		return Fragment{err: fmt.Errorf("cksql.Embed(%q): %w", string(path), err)}
	}
	content := strings.TrimPrefix(string(data), "\xef\xbb\xbf") // strip optional UTF-8 BOM
	content = strings.TrimSpace(content)
	return buildFragment(content, args...)
}

// Join concatenates parts using a compile-time constant SQL separator (e.g., ", ", " AND ").
func Join(parts []Fragment, sep constantSQL) Fragment {
	var chunks []ast.FragmentChunk
	for i, f := range parts {
		if f.err != nil {
			return Fragment{err: f.err}
		}
		if i > 0 && sep != "" {
			chunks = append(chunks, ast.FragmentChunk{Raw: string(sep)})
		}
		chunks = append(chunks, f.chunks...)
	}
	return Fragment{chunks: chunks}
}

// Expr lifts a safe Fragment into a typed expr.Expr[T] usable inside query builders.
func Expr[T any](frag Fragment, typ cktype.Type[T]) expr.Expr[T] {
	d, err := parseType(typ)
	if err != nil {
		return expr.FromAST[T](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	if frag.err != nil {
		return expr.FromAST[T](ast.ErrExpr{Err: frag.err, Type: d}, d)
	}
	return expr.FromAST[T](ast.FragmentExpr{Chunks: frag.chunks, Type: d}, d)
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
	d, err := parseType(typ)
	if err != nil {
		return expr.WindowFromAST[T](ast.ErrExpr{Err: err}, chtype.TypeDesc{})
	}
	if frag.err != nil {
		return expr.WindowFromAST[T](ast.ErrExpr{Err: frag.err, Type: d}, d)
	}
	return expr.WindowFromAST[T](ast.FragmentExpr{Chunks: frag.chunks, Type: d}, d)
}

func parseType(typ cktype.AnyType) (chtype.TypeDesc, error) {
	if typ == nil || !typ.Valid() {
		return chtype.TypeDesc{}, errors.New("cksql: empty ClickHouse type descriptor")
	}
	return chtype.Parse(typ.SQL())
}

// ToSQL compiles the Fragment into a single-statement-verified query.CompiledPlan.
func (f Fragment) ToSQL(opts ...query.CompileOption) (query.CompiledPlan, error) {
	if f.err != nil {
		return query.CompiledPlan{}, f.err
	}
	target := query.ResolveTarget(opts)
	rc := ast.NewRenderContext(target.ParamDialect, target.ParamPrefix)
	var b strings.Builder
	ast.FragmentExpr{Chunks: f.chunks}.Render(rc, &b)
	if rc.Err != nil {
		return query.CompiledPlan{}, rc.Err
	}
	query.AppendInlineSettings(&b, target.SettingsMode, rc.ForcedSettings, nil)
	sqlText, err := sqllex.ValidateSingleStatement(b.String())
	if err != nil {
		return query.CompiledPlan{}, err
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

func buildFragment(tmpl string, args ...any) Fragment {
	var chunks []ast.FragmentChunk
	start, argIdx := 0, 0
	for i := 0; i < len(tmpl); {
		s := tmpl[i:]
		switch {
		case s[0] == '?':
			if start < i {
				chunks = append(chunks, ast.FragmentChunk{Raw: tmpl[start:i]})
			}
			i++
			if strings.HasPrefix(s, "??") {
				chunks = append(chunks, ast.FragmentChunk{Raw: "?"})
				i++
			} else {
				if argIdx >= len(args) {
					return Fragment{err: fmt.Errorf("cksql: template placeholder at byte %d has no matching argument", i-1)}
				}
				ch, err := argToChunk(args[argIdx])
				if err != nil {
					return Fragment{err: err}
				}
				chunks = append(chunks, ch)
				argIdx++
			}
			start = i
		case s[0] == '#' || strings.HasPrefix(s, "--"):
			end := strings.IndexByte(s, '\n')
			if end < 0 {
				end = len(s)
			}
			i += end
		case strings.HasPrefix(s, "/*"):
			end := blockCommentEnd(s)
			if end < 0 {
				return Fragment{err: errors.New("cksql: template has an unterminated block comment")}
			}
			i += end
		case s[0] == '\'' || s[0] == '"' || s[0] == '`':
			end := quotedEnd(s)
			if end < 0 {
				return Fragment{err: fmt.Errorf("cksql: template has an unterminated %q quote", s[0])}
			}
			i += end
		case s[0] == '$':
			end := 1
			for end < len(s) && isWordByte(s[end]) {
				end++
			}
			if end < len(s) && s[end] == '$' {
				delim := s[:end+1]
				closing := strings.Index(s[len(delim):], delim)
				if closing < 0 {
					return Fragment{err: errors.New("cksql: template has an unterminated heredoc")}
				}
				i += 2*len(delim) + closing
			} else {
				i++
			}
		case isIdentStart(s[0]):
			i++
			for i < len(tmpl) && (isWordByte(tmpl[i]) || tmpl[i] == '$') {
				i++
			}
		case s[0] >= '0' && s[0] <= '9':
			i++
			for i < len(tmpl) && isWordByte(tmpl[i]) {
				i++
			}
		default:
			i++
		}
	}
	if argIdx != len(args) {
		return Fragment{err: fmt.Errorf("cksql: template has %d '?' placeholders, got %d arguments", argIdx, len(args))}
	}
	if start < len(tmpl) {
		chunks = append(chunks, ast.FragmentChunk{Raw: tmpl[start:]})
	}
	return Fragment{chunks: chunks}
}

func argToChunk(arg any) (ast.FragmentChunk, error) {
	switch v := arg.(type) {
	case Fragment:
		if v.err != nil {
			return ast.FragmentChunk{}, v.err
		}
		return ast.FragmentChunk{Expr: ast.FragmentExpr{Chunks: v.chunks}}, nil
	case identArg:
		if err := sqllex.ValidateIdentifier(v.name); err != nil {
			return ast.FragmentChunk{}, fmt.Errorf("cksql.Ident: %w", err)
		}
		return ast.FragmentChunk{Ident: v.name}, nil
	case identParamArg:
		if err := sqllex.ValidateIdentifier(v.name); err != nil {
			return ast.FragmentChunk{}, fmt.Errorf("cksql.IdentParam: %w", err)
		}
		return ast.FragmentChunk{Expr: ast.ParamExpr{Type: identDesc, Value: v.name}}, nil
	case typedParamArg:
		if v.err != nil {
			return ast.FragmentChunk{}, v.err
		}
		return ast.FragmentChunk{Expr: ast.ParamExpr{Type: v.desc, Value: v.val}}, nil
	case ast.RelationSource:
		// Preserves schema.Final(tbl) and schema.Sample(tbl, ...) with ZERO reflection.
		if validatable, ok := v.(interface{ Validate() error }); ok {
			if err := validatable.Validate(); err != nil {
				return ast.FragmentChunk{}, err
			}
		}
		r := v.RelationAST()
		return ast.FragmentChunk{Relation: &r}, nil
	case expr.AnyExpr:
		node := v.ExprAST()
		if node == nil {
			return ast.FragmentChunk{}, errors.New("cksql: nil or omitted expression argument")
		}
		return ast.FragmentChunk{Expr: node}, nil
	case ast.QueryNode:
		r := ast.Relation{Subquery: v}
		return ast.FragmentChunk{Relation: &r}, nil
	case nil:
		return ast.FragmentChunk{}, errors.New("cksql: nil argument requires explicit cksql.Param(schema.Nullable(...), ...)")
	default:
		desc, err := inferPlainParamType(arg)
		if err != nil {
			return ast.FragmentChunk{}, err
		}
		return ast.FragmentChunk{Expr: ast.ParamExpr{Type: desc, Value: arg}}, nil
	}
}

func inferPlainParamType(arg any) (chtype.TypeDesc, error) {
	switch v := arg.(type) {
	case string:
		return stringDesc, nil
	case bool:
		return boolDesc, nil
	case int:
		return int64Desc, nil
	case int8:
		return int8Desc, nil
	case int16:
		return int16Desc, nil
	case int32:
		return int32Desc, nil
	case int64:
		return int64Desc, nil
	case uint:
		return uint64Desc, nil
	case uint8:
		return uint8Desc, nil
	case uint16:
		return uint16Desc, nil
	case uint32:
		return uint32Desc, nil
	case uint64:
		return uint64Desc, nil
	case float32:
		return float32Desc, nil
	case float64:
		return float64Desc, nil
	case cktype.BFloat16:
		return bf16Desc, nil
	case cktype.Int128:
		return int128Desc, nil
	case cktype.Int256:
		return int256Desc, nil
	case cktype.UInt128:
		return uint128Desc, nil
	case cktype.UInt256:
		return uint256Desc, nil
	case cktype.UUID:
		return uuidDesc, nil
	case netip.Addr:
		if v.Is4() {
			return ipv4Desc, nil
		}
		if v.Is6() && v.Zone() == "" {
			return ipv6Desc, nil
		}
		return chtype.TypeDesc{}, fmt.Errorf("cksql: invalid IP address %q", v)
	case cktype.Date:
		return dateDesc, nil
	case cktype.Date32:
		return date32Desc, nil
	case time.Time:
		return dtUTCDesc, nil
	case cktype.JSONDoc:
		return jsonDesc, nil
	case []string:
		return arrStrDesc, nil
	case []bool:
		return arrBoolDesc, nil
	case []int8:
		return arrI8Desc, nil
	case []int16:
		return arrI16Desc, nil
	case []int32:
		return arrI32Desc, nil
	case []int64:
		return arrI64Desc, nil
	case []uint8:
		return arrU8Desc, nil
	case []uint16:
		return arrU16Desc, nil
	case []uint32:
		return arrU32Desc, nil
	case []uint64:
		return arrU64Desc, nil
	case []float32:
		return arrF32Desc, nil
	case []float64:
		return arrF64Desc, nil
	default:
		return chtype.TypeDesc{}, fmt.Errorf("cksql: unsupported placeholder arg %T (wrap with cksql.Param)", arg)
	}
}

func isIdentStart(c byte) bool {
	return c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}

func isWordByte(c byte) bool {
	return isIdentStart(c) || c >= '0' && c <= '9'
}

func blockCommentEnd(s string) int {
	depth := 1
	for i := 2; i+1 < len(s); {
		switch s[i : i+2] {
		case "/*":
			depth++
			i += 2
		case "*/":
			i += 2
			depth--
			if depth == 0 {
				return i
			}
		default:
			i++
		}
	}
	return -1
}

func quotedEnd(s string) int {
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case s[0]:
			if i+1 == len(s) || s[i+1] != s[0] {
				return i + 1
			}
			i++
		}
	}
	return -1
}
