package chtype

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

var (
	kindsByName       = make(map[string]Kind, len(typeSpecs))
	bareTypes         [len(typeSpecs)]typeNode
	decimalPrecisions = map[string]int{"Decimal32": 9, "Decimal64": 18, "Decimal128": 38, "Decimal256": 76}
	escapeBytes       = map[byte]byte{'a': '\a', 'b': '\b', 'e': 27, 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t', 'v': '\v', '0': 0}
	parseCache        struct {
		entries sync.Map
		count   atomic.Uint32
	}
)

func init() {
	for u := cktype.Nanosecond; u <= cktype.Year; u++ {
		typeSpecs[IntervalNanosecond+Kind(u-cktype.Nanosecond)] = typeSpec{name: u.ClickHouseType(), bits: 64, signed: true}
	}
	for k := Nothing; k < Kind(len(typeSpecs)); k++ {
		kindsByName[k.String()] = k
		if !k.has(requiresArgs) {
			bareTypes[k].kind = k
			if !k.has(noNullable) && !k.has(acceptsNull) {
				lbl := "Nullable(" + k.String() + ")"
				bareTypes[k].nullableNode = &typeNode{kind: Nullable, formatted: lbl, canonical: lbl, args: []TypeDesc{{&bareTypes[k]}}}
			}
		}
	}
}

func Parse(typeExpr string) (TypeDesc, error) {
	if k := kindsByName[typeExpr]; bareTypes[k].kind != Invalid {
		return TypeDesc{&bareTypes[k]}, nil
	}
	cacheable := len(typeExpr) <= 128
	if cacheable {
		if cached, ok := parseCache.entries.Load(typeExpr); ok {
			return cached.(TypeDesc), nil
		}
		if cacheable = parseCache.count.Load() < 4096; cacheable {
			typeExpr = strings.Clone(typeExpr)
		}
	}
	p := &parser{input: typeExpr}
	if !utf8.ValidString(typeExpr) || strings.IndexFunc(typeExpr, typeControl) >= 0 {
		return TypeDesc{}, fmt.Errorf("chtype: invalid UTF-8 or control byte in %q", typeExpr)
	}
	p.next()
	d := p.parseType(0)
	if p.err == nil && p.tok != 0 {
		p.fail("expected end of type")
	}
	if p.err != nil {
		return TypeDesc{}, p.err
	}
	if cacheable {
		if d.typeNode != &bareTypes[d.Kind()] {
			d.formatted, d.canonical = d.String(), d.canonicalFormat()
		}
		if parseCache.count.Add(1) <= 4096 {
			actual, _ := parseCache.entries.LoadOrStore(typeExpr, d)
			return actual.(TypeDesc), nil
		}
	}
	return d, nil
}
func MustParse(typeExpr string) TypeDesc {
	d, err := Parse(typeExpr)
	if err != nil {
		panic(err)
	}
	return d
}

const (
	badToken byte = 1 + iota
	atomToken
	quotedToken
	identifierToken
)

type parser struct {
	input   string
	pos     int
	tok     byte
	tokText string
	err     error
}

func typeControl(r rune) bool { return r < 32 || r == 127 }
func atomByte(c byte) bool {
	return c-'0' <= 9 || (c|32)-'a' <= 25 || c == '_' || c == '.' || c == '+' || c == '-'
}
func validQuotedName(s string) bool {
	return s != "" && utf8.ValidString(s) && strings.IndexFunc(s, typeControl) < 0
}
func (p *parser) setErr(err error) { p.err = cmp.Or(p.err, err) }
func (p *parser) fail(msg string)  { p.setErr(fmt.Errorf("chtype: %s", msg)) }

func (p *parser) next() {
	if p.err != nil {
		return
	}
	for p.pos < len(p.input) && p.input[p.pos] == ' ' {
		p.pos++
	}
	start := p.pos
	p.tok, p.tokText = 0, ""
	if start == len(p.input) {
		return
	}
	c := p.input[p.pos]
	p.pos++
	switch c {
	case '(', ')', ',', '=':
		p.tok = c
	case '\'', '`', '"':
		p.tok = identifierToken
		if c == '\'' {
			p.tok = quotedToken
		}
		p.tokText = p.quoted(c)
	default:
		if !atomByte(c) || strings.HasPrefix(p.input[start:], "--") {
			p.tok = badToken
			p.fail("invalid character")
			return
		}
		for p.pos < len(p.input) && atomByte(p.input[p.pos]) {
			p.pos++
		}
		p.tok, p.tokText = atomToken, p.input[start:p.pos]
	}
}
func (p *parser) quoted(quote byte) string {
	var out strings.Builder
	for p.pos < len(p.input) {
		c := p.input[p.pos]
		p.pos++
		if c == quote {
			if p.pos == len(p.input) || p.input[p.pos] != quote {
				return out.String()
			}
			p.pos++
		} else if c == '\\' && p.pos < len(p.input) {
			c = p.input[p.pos]
			p.pos++
			if c == 'x' && len(p.input)-p.pos >= 2 {
				n, err := strconv.ParseUint(p.input[p.pos:p.pos+2], 16, 8)
				if err != nil {
					p.fail("invalid hex escape")
					return ""
				}
				c, p.pos = byte(n), p.pos+2
			} else if dec, ok := escapeBytes[c]; ok {
				c = dec
			} else if !strings.ContainsRune("\\'\"`/=", rune(c)) {
				out.WriteByte('\\')
			}
		}
		out.WriteByte(c)
	}
	p.fail("unterminated quoted token")
	return ""
}
func (p *parser) eat(kind byte) bool {
	if p.err != nil || p.tok != kind {
		return false
	}
	p.next()
	return true
}
func (p *parser) take(kind byte, want string) string {
	s := p.tokText
	if !p.eat(kind) {
		p.fail("expected " + want)
		return ""
	}
	return s
}
func (p *parser) commaList(item func()) {
	for {
		item()
		if p.err != nil || !p.eat(',') {
			return
		}
	}
}
func (p *parser) integer(lo, hi int) int {
	s := p.take(atomToken, "integer")
	if p.err != nil {
		return 0
	}
	n, err := strconv.Atoi(s)
	digits, _ := strings.CutPrefix(s, "-")
	if err != nil || n < lo || n > hi || digits[0] == '+' || (len(digits) > 1 && digits[0] == '0') || (lo >= 0 && s[0] == '-') {
		p.fail("integer out of range")
		return 0
	}
	return n
}
func (p *parser) parseType(depth int) TypeDesc {
	name := p.take(atomToken, "type name")
	if p.err != nil {
		return TypeDesc{}
	}
	return p.namedType(name, depth)
}
func (p *parser) namedType(name string, depth int) TypeDesc {
	if depth > MaxNestingDepth {
		p.fail("type nested too deeply")
		return TypeDesc{}
	}
	k, aliasPrec := kindsByName[name], decimalPrecisions[name]
	if aliasPrec != 0 {
		k = Decimal
	}
	if k == Invalid {
		p.fail("unsupported type " + name)
		return TypeDesc{}
	}
	if !p.eat('(') {
		if bareTypes[k].kind == Invalid {
			p.fail("expected arguments for " + name)
			return TypeDesc{}
		}
		return TypeDesc{&bareTypes[k]}
	}
	n := &typeNode{kind: k}
	if (k == JSON || k == Dynamic) && p.eat(')') {
		return TypeDesc{n}
	}
	p.arguments(n, name, aliasPrec, depth+1)
	p.take(')', ")")
	if p.err != nil {
		return TypeDesc{}
	}
	return TypeDesc{n}
}
func (p *parser) arguments(n *typeNode, name string, aliasPrec, depth int) {
	switch n.kind {
	case FixedString:
		n.number = p.integer(1, 1<<20)
	case Decimal:
		prec := aliasPrec
		if prec == 0 {
			prec = p.integer(1, 76)
			p.take(',', ",")
		} else {
			n.decimalAlias = name
		}
		n.precision, n.scale = uint8(prec), uint8(p.integer(0, prec))
	case DateTime, DateTime64:
		if n.kind == DateTime64 {
			n.precision = uint8(p.integer(0, 9))
			if !p.eat(',') {
				return
			}
		}
		zone := p.take(quotedToken, "timezone")
		if p.err == nil && zone == "" {
			p.fail("empty timezone")
		}
		n.setTimezone(zone)
	case Enum8, Enum16:
		labels, values, limit := map[string]bool{}, map[int]bool{}, 1<<(typeSpecs[n.kind].bits-1)
		p.commaList(func() {
			lbl := p.take(quotedToken, "enum label")
			p.take('=', "=")
			val := p.integer(-limit, limit-1)
			if p.err == nil && (labels[lbl] || values[val]) {
				p.fail("duplicate enum entry")
			}
			labels[lbl], values[val] = true, true
			n.enum = append(n.enum, EnumMember{lbl, int16(val)})
		})
	case Nullable, LowCardinality, Array, Map, QBit:
		elem := p.parseType(depth)
		if p.err != nil {
			return
		}
		n.args = []TypeDesc{elem}
		switch n.kind {
		case Nullable:
			if storageCore(elem).Kind().has(noNullable) {
				p.fail("unsupported Nullable element")
			}
		case LowCardinality:
			if elem.Kind().has(noLowCardinality) {
				p.fail("unsupported LowCardinality element")
			}
		case QBit:
			p.take(',', ",")
			if p.err == nil && !elem.Kind().has(qbitElement) {
				p.fail("unsupported QBit element")
			}
			n.number = p.integer(1, 1<<20)
		case Map:
			p.take(',', ",")
			if p.err == nil && UnwrapStorage(elem).Kind() == Nullable {
				p.fail("Map key cannot be Nullable")
			}
			n.args = append(n.args, p.parseType(depth))
		}
	case Tuple:
		names := map[string]bool{}
		p.commaList(func() {
			var f Field
			if p.tok == identifierToken {
				f.Name = p.take(identifierToken, "field")
				if !validQuotedName(f.Name) || names[f.Name] {
					p.fail("invalid/duplicate field")
				}
				names[f.Name], f.Type = true, p.parseType(depth)
			} else if first := p.take(atomToken, "field or type"); p.err == nil {
				if p.tok == atomToken {
					p.setErr(sqllex.ValidateIdentifier(first))
					if names[first] {
						p.fail("duplicate field")
					}
					names[first], f.Name, f.Type = true, first, p.parseType(depth)
				} else {
					f.Type = p.namedType(first, depth)
				}
			}
			n.fields = append(n.fields, f)
		})
	case Variant:
		seen := map[string]bool{}
		p.commaList(func() {
			if typ := p.parseType(depth); p.err == nil {
				k, cf := typ.Kind(), typ.canonicalFormat()
				if k == Nullable || k == Variant || k == Nothing || k == Null || seen[cf] {
					p.fail("invalid/duplicate Variant member")
				}
				seen[cf] = true
				n.args = append(n.args, typ)
			}
		})
		slices.SortFunc(n.args, func(a, b TypeDesc) int { return cmp.Compare(a.Format(), b.Format()) })
	case Dynamic:
		if p.take(atomToken, "max_types") != "max_types" {
			p.fail("expected max_types")
		}
		p.take('=', "=")
		n.dynamicTypes = p.integer(1, 255)
	case JSON:
		p.json(n, depth)
	case AggregateFunction:
		p.aggregate(n, depth)
	case SimpleAggregateFunction:
		fn := p.take(atomToken, "aggregate")
		if p.err != nil {
			return
		}
		p.setErr(sqllex.ValidateIdentifierRole(fn, "aggregate function"))
		n.agg = fn
		p.take(',', ",")
		if p.err == nil {
			n.args = []TypeDesc{p.parseType(depth)}
		}
	default:
		p.fail(name + " does not take arguments")
	}
}
func (p *parser) json(n *typeNode, depth int) {
	paths, regexps := map[string]bool{}, map[string]bool{}
	takePath := func() (string, bool) {
		if p.tok == identifierToken {
			return p.take(identifierToken, "path"), true
		}
		return p.take(atomToken, "path"), false
	}
	addPath := func(path string, quoted bool) {
		if quoted && !validQuotedName(path) || !quoted && validateUnquotedJSONPath(path) != nil || paths[path] {
			p.fail("invalid/duplicate JSON path")
		}
		paths[path] = true
	}
	p.commaList(func() {
		arg, quoted := takePath()
		if p.err != nil {
			return
		}
		if !quoted && p.eat('=') {
			if arg == "max_dynamic_paths" && !n.hasDynamicPath {
				n.hasDynamicPath, n.dynamicPaths = true, p.integer(0, 1<<20)
			} else if arg == "max_dynamic_types" && n.dynamicTypes == 0 {
				n.dynamicTypes = p.integer(1, 255)
			} else {
				p.fail("invalid JSON setting " + arg)
			}
			return
		}
		if !quoted && arg == "SKIP" {
			path, q := takePath()
			if !q && path == "REGEXP" {
				pat := p.take(quotedToken, "regexp")
				if regexps[pat] {
					p.fail("duplicate regexp")
				}
				regexps[pat] = true
				n.regexps = append(n.regexps, pat)
				return
			}
			addPath(path, q)
			n.skips = append(n.skips, path)
			return
		}
		addPath(arg, quoted)
		n.hints = append(n.hints, JSONHint{arg, p.parseType(depth)})
	})
	slices.SortFunc(n.hints, func(a, b JSONHint) int { return cmp.Compare(a.Path, b.Path) })
	slices.Sort(n.skips)
	slices.Sort(n.regexps)
}
func validateUnquotedJSONPath(path string) error {
	for seg := range strings.SplitSeq(path, ".") {
		if err := sqllex.ValidateIdentifier(seg); err != nil {
			return err
		}
	}
	return nil
}
func (p *parser) aggregate(n *typeNode, depth int) {
	name := p.take(atomToken, "aggregate")
	if p.err != nil {
		return
	}
	p.setErr(sqllex.ValidateIdentifierRole(name, "aggregate function"))
	if p.eat('(') {
		var parts []string
		p.commaList(func() {
			switch p.tok {
			case quotedToken:
				parts = append(parts, QuoteTypeLiteral(p.tokText))
			case atomToken:
				if _, err := strconv.ParseFloat(p.tokText, 64); err != nil {
					p.fail("invalid aggregate param")
					return
				}
				parts = append(parts, p.tokText)
			default:
				p.fail("invalid aggregate param")
				return
			}
			p.next()
		})
		p.take(')', ")")
		name += "(" + strings.Join(parts, ", ") + ")"
	}
	n.agg = name
	if p.err != nil || p.tok == ')' {
		return
	}
	p.take(',', ",")
	p.commaList(func() { n.args = append(n.args, p.parseType(depth)) })
}
