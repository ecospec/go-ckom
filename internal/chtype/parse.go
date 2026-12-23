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
	kindsByName            = make(map[string]Kind, len(typeSpecs))
	bareTypes              [len(typeSpecs)]typeNode
	caseInsensitiveAliases = make(map[string]aliasSpec, 80)
	aliasPrefixes          = make(map[string]bool, 32)
	decimalPrecisions      = map[string]int{"DECIMAL32": 9, "DECIMAL64": 18, "DECIMAL128": 38, "DECIMAL256": 76}
)

type aliasMode uint8

const (
	aliasNone aliasMode = iota
	aliasOptionalIntArg
	aliasOptionalFloat
	aliasNumeric
	aliasTimestamp
	aliasEnum
)

type aliasSpec struct {
	kind Kind
	mode aliasMode
}

func init() {
	for u := cktype.Nanosecond; u <= cktype.Year; u++ {
		typeSpecs[IntervalNanosecond+Kind(u-cktype.Nanosecond)] = typeSpec{name: u.ClickHouseType(), bits: 64, signed: true}
	}
	for k := Nothing; k < Kind(len(typeSpecs)); k++ {
		kindsByName[k.String()] = k
		if !k.has(requiresArgs) {
			bareTypes[k].kind = k
		}
	}
	add := func(name string, k Kind, m aliasMode) {
		caseInsensitiveAliases[name] = aliasSpec{kind: k, mode: m}
		for i := range len(name) {
			if name[i] == ' ' {
				aliasPrefixes[name[:i]] = true
			}
		}
	}
	for _, k := range [...]Kind{Bool, Date, Date32, DateTime, DateTime32, DateTime64, Decimal, JSON, Time, Time64} {
		add(strings.ToUpper(k.String()), k, aliasNone)
	}
	for _, e := range []struct {
		name string
		k    Kind
		m    aliasMode
	}{
		{"ENUM", Enum8, aliasEnum}, {"BINARY", FixedString, aliasNone}, {"TIMESTAMP", DateTime, aliasTimestamp},
		{"BOOLEAN", Bool, aliasOptionalIntArg}, {"BYTE", Int8, aliasOptionalIntArg}, {"SIGNED", Int64, aliasOptionalIntArg},
		{"UNSIGNED", UInt64, aliasOptionalIntArg}, {"BIT", UInt64, aliasOptionalIntArg}, {"SET", UInt64, aliasOptionalIntArg},
		{"YEAR", UInt16, aliasOptionalIntArg}, {"INET4", IPv4, aliasOptionalIntArg}, {"INET6", IPv6, aliasOptionalIntArg},
		{"FLOAT", Float32, aliasOptionalFloat}, {"REAL", Float32, aliasOptionalFloat}, {"SINGLE", Float32, aliasOptionalFloat},
		{"DOUBLE", Float64, aliasOptionalFloat}, {"DOUBLE PRECISION", Float64, aliasOptionalFloat},
		{"DEC", Decimal, aliasNumeric}, {"NUMERIC", Decimal, aliasNumeric}, {"FIXED", Decimal, aliasNumeric},
	} {
		add(e.name, e.k, e.m)
	}
	for _, f := range []struct {
		name string
		s, u Kind
	}{
		{"INT", Int32, UInt32}, {"INTEGER", Int32, UInt32}, {"MEDIUMINT", Int32, UInt32},
		{"BIGINT", Int64, UInt64}, {"SMALLINT", Int16, UInt16}, {"TINYINT", Int8, UInt8}, {"INT1", Int8, UInt8},
	} {
		add(f.name, f.s, aliasOptionalIntArg)
		add(f.name+" SIGNED", f.s, aliasOptionalIntArg)
		add(f.name+" UNSIGNED", f.u, aliasOptionalIntArg)
	}
	const stringAliases = "BINARY LARGE OBJECT|BINARY VARYING|BLOB|BYTEA|CHAR|CHAR LARGE OBJECT|CHAR VARYING|" +
		"CHARACTER|CHARACTER LARGE OBJECT|CHARACTER VARYING|CLOB|LONGBLOB|LONGTEXT|MEDIUMBLOB|MEDIUMTEXT|" +
		"NATIONAL CHAR|NATIONAL CHAR VARYING|NATIONAL CHARACTER|NATIONAL CHARACTER LARGE OBJECT|" +
		"NATIONAL CHARACTER VARYING|NCHAR|NCHAR LARGE OBJECT|NCHAR VARYING|NVARCHAR|TEXT|TINYBLOB|TINYTEXT|VARBINARY|VARCHAR|VARCHAR2"
	for name := range strings.SplitSeq(stringAliases, "|") {
		add(name, String, aliasOptionalIntArg)
	}
}

const (
	parseCacheEntries  = 4096
	parseCacheKeyBytes = 128
)

var parseCache struct {
	entries sync.Map
	count   atomic.Uint32
}

func storeCached(key string, d TypeDesc) TypeDesc {
	for {
		n := parseCache.count.Load()
		if n >= parseCacheEntries {
			return d
		}
		if parseCache.count.CompareAndSwap(n, n+1) {
			break
		}
	}
	actual, loaded := parseCache.entries.LoadOrStore(key, d)
	if loaded {
		parseCache.count.Add(^uint32(0))
	}
	return actual.(TypeDesc)
}

// Parse validates a type declaration and builds its canonical descriptor.
func Parse(typeExpr string) (TypeDesc, error) {
	if k := kindsByName[typeExpr]; bareTypes[k].kind != Invalid {
		return TypeDesc{&bareTypes[k]}, nil
	}
	cacheable := len(typeExpr) <= parseCacheKeyBytes
	if cacheable {
		if cached, ok := parseCache.entries.Load(typeExpr); ok {
			return cached.(TypeDesc), nil
		}
		if cacheable = parseCache.count.Load() < parseCacheEntries; cacheable {
			typeExpr = strings.Clone(typeExpr)
		}
	}
	p := newParser(typeExpr)
	d := p.parseType(0)
	if p.err == nil && p.token.kind != endToken {
		p.fail("expected end of type")
	}
	if p.err != nil {
		return TypeDesc{}, p.err
	}
	if cacheable {
		if d.typeNode != &bareTypes[d.Kind()] {
			d.formatted, d.canonical = d.String(), d.canonicalFormat()
		}
		d = storeCached(typeExpr, d)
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
	endToken byte = iota
	badToken
	atomToken
	quotedToken
	identifierToken
)

type token struct {
	kind byte
	text string
	pos  int
}
type parser struct {
	input string
	pos   int
	token token
	err   error
}

func newParser(s string) *parser {
	p := &parser{input: s}
	if !utf8.ValidString(s) {
		p.token.kind, p.err = badToken, fmt.Errorf("chtype: type expression must be valid UTF-8")
		return p
	}
	if i := strings.IndexFunc(s, typeControl); i >= 0 {
		p.token = token{kind: badToken, pos: i}
		p.fail("control character in type expression")
	} else {
		p.next()
	}
	return p
}
func (p *parser) setErr(err error) {
	if err != nil && p.err == nil {
		p.err = err
	}
}
func (p *parser) fail(msg string) {
	if p.err == nil {
		p.err = fmt.Errorf("chtype: %s at byte %d", msg, p.token.pos)
	}
}
func (p *parser) next() {
	if p.err != nil {
		return
	}
	for p.pos < len(p.input) && p.input[p.pos] == ' ' {
		p.pos++
	}
	start := p.pos
	p.token = token{pos: start}
	if start == len(p.input) {
		return
	}
	c := p.input[p.pos]
	p.pos++
	switch c {
	case '(', ')', ',', '=':
		p.token.kind = c
	case '\'', '`', '"':
		p.token.kind = identifierToken
		if c == '\'' {
			p.token.kind = quotedToken
		}
		p.token.text = p.quoted(c)
		if p.err != nil {
			p.token.kind = badToken
		}
	default:
		if !atomByte(c) || strings.HasPrefix(p.input[start:], "--") {
			p.token.kind = badToken
			p.fail("invalid character in type expression")
			return
		}
		for p.pos < len(p.input) && atomByte(p.input[p.pos]) {
			p.pos++
		}
		p.token.kind, p.token.text = atomToken, p.input[start:p.pos]
	}
}

func atomByte(c byte) bool {
	return digit(c) || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c == '.' || c == '+' || c == '-'
}
func typeControl(r rune) bool { return r < 32 || r == 127 }
func digit(c byte) bool       { return c >= '0' && c <= '9' }
func hexByte(c byte) bool     { return digit(c) || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' }
func validQuotedName(s string) bool {
	return s != "" && utf8.ValidString(s) && strings.IndexFunc(s, typeControl) < 0
}

var escapeBytes = map[byte]byte{
	'a': '\a', 'b': '\b', 'e': 27, 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t', 'v': '\v', '0': 0,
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
		} else if c == '\\' {
			if p.pos == len(p.input) {
				break
			}
			c = p.input[p.pos]
			p.pos++
			if c == 'x' {
				if len(p.input)-p.pos < 2 || !hexByte(p.input[p.pos]) || !hexByte(p.input[p.pos+1]) {
					p.fail("invalid hexadecimal escape in quoted literal")
					return ""
				}
				n, _ := strconv.ParseUint(p.input[p.pos:p.pos+2], 16, 8)
				c, p.pos = byte(n), p.pos+2
			} else if decoded, ok := escapeBytes[c]; ok {
				c = decoded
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
	if p.err != nil || p.token.kind != kind {
		return false
	}
	p.next()
	return true
}
func (p *parser) take(kind byte, want string) string {
	s := p.token.text
	if !p.eat(kind) {
		p.fail("expected " + want)
		return ""
	}
	return s
}
func (p *parser) require(kind byte) { p.take(kind, strconv.QuoteRune(rune(kind))) }
func (p *parser) commaList(item func()) {
	for {
		item()
		if p.err != nil || !p.eat(',') {
			return
		}
	}
}
func (p *parser) integer(minimum, maximum int) int {
	s := p.take(atomToken, "integer")
	if p.err != nil {
		return 0
	}
	n, err := strconv.Atoi(s)
	digits, _ := strings.CutPrefix(s, "-")
	if err != nil || n < minimum || n > maximum || digits[0] == '+' || len(digits) > 1 && digits[0] == '0' || minimum >= 0 && s[0] == '-' {
		p.fail(fmt.Sprintf("expected integer in [%d, %d]", minimum, maximum))
		return 0
	}
	return n
}
func (p *parser) parseType(depth int) TypeDesc {
	name := p.take(atomToken, "type name")
	if p.err != nil {
		return TypeDesc{}
	}
	return p.namedType(p.consumeMultiWordAlias(name), depth)
}
func isMultiWordPair(a, b string) bool {
	pair := a + " " + b
	return aliasPrefixes[pair] || caseInsensitiveAliases[pair].kind != Invalid
}
func (p *parser) consumeMultiWordAlias(first string) string {
	upper := strings.ToUpper(first)
	if p.token.kind != atomToken || !aliasPrefixes[upper] {
		return first
	}
	cur, extended := upper, false
	for p.token.kind == atomToken && isMultiWordPair(cur, strings.ToUpper(p.token.text)) {
		cur, extended = cur+" "+strings.ToUpper(p.token.text), true
		p.next()
	}
	if !extended {
		return first
	}
	return cur
}
func (p *parser) namedType(name string, depth int) TypeDesc {
	if depth > MaxNestingDepth {
		p.fail("type expression nested deeper than 100 levels")
		return TypeDesc{}
	}
	upper := strings.ToUpper(name)
	var spec aliasSpec
	k := kindsByName[name]
	if k == Invalid {
		if name == "GEOMETRY" {
			k = Geometry
		} else if s, ok := caseInsensitiveAliases[upper]; ok {
			spec, k = s, s.kind
		}
	}
	aliasPrecision := decimalPrecisions[upper]
	if aliasPrecision != 0 {
		k = Decimal
	}
	if k == Invalid {
		p.fail(fmt.Sprintf("unsupported type %q", name))
		return TypeDesc{}
	}
	if !p.eat('(') {
		if spec.mode == aliasNumeric {
			return TypeDesc{&typeNode{kind: Decimal, precision: 10}}
		}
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
	bare := p.arguments(n, name, spec.mode, aliasPrecision, depth+1)
	p.require(')')
	if p.err != nil {
		return TypeDesc{}
	}
	if bare {
		return TypeDesc{&bareTypes[k]}
	}
	return TypeDesc{n}
}

func (p *parser) arguments(n *typeNode, name string, mode aliasMode, aliasPrecision, depth int) bool {
	switch mode {
	case aliasOptionalIntArg, aliasOptionalFloat:
		p.integer(0, 1<<20)
		if mode == aliasOptionalFloat && p.eat(',') {
			p.integer(0, 1<<20)
		}
		return true
	case aliasNumeric:
		prec, scale := p.integer(1, 76), 0
		if p.eat(',') {
			scale = p.integer(0, prec)
		}
		n.precision, n.scale = uint8(prec), uint8(scale)
		return false
	case aliasEnum:
		p.enumMembers(n, true)
		return false
	case aliasTimestamp:
		if p.token.kind == atomToken {
			n.kind = DateTime64
		}
	}
	switch n.kind {
	case FixedString:
		n.number = p.integer(1, 1<<20)
	case Decimal:
		prec := aliasPrecision
		if prec == 0 {
			prec = p.integer(1, 76)
			p.require(',')
		} else {
			n.decimalAlias = "Decimal" + strings.ToUpper(name)[7:]
		}
		n.precision, n.scale = uint8(prec), uint8(p.integer(0, prec))
	case DateTime, DateTime32, DateTime64, Time64:
		if n.kind != DateTime && n.kind != DateTime32 {
			n.precision = uint8(p.integer(0, 9))
			if n.kind == Time64 || !p.eat(',') {
				return false
			}
		}
		zone := p.take(quotedToken, "single-quoted timezone")
		if p.err == nil && zone == "" {
			p.fail("timezone must be non-empty")
		}
		n.setTimezone(zone)
	case Object:
		if p.take(quotedToken, "'json'") != "json" {
			p.fail("Object requires 'json'")
		}
	case Enum8, Enum16:
		p.enumMembers(n, false)
	case Nullable, LowCardinality, Array, Map, QBit:
		elem := p.parseType(depth)
		if p.err != nil {
			return false
		}
		n.args = []TypeDesc{elem}
		switch n.kind {
		case Nullable:
			if storageCore(elem).Kind().has(noNullable) {
				p.fail("unsupported Nullable element " + elem.Kind().String())
			}
		case LowCardinality:
			if elem.Kind().has(noLowCardinality) {
				p.fail("unsupported LowCardinality element " + elem.Kind().String())
			}
		case QBit:
			p.require(',')
			if p.err == nil && !elem.Kind().has(qbitElement) {
				p.fail("unsupported QBit element " + elem.Kind().String())
			}
			n.number = p.integer(1, 1<<20)
		case Map:
			p.require(',')
			if p.err == nil && UnwrapStorage(elem).Kind() == Nullable {
				p.fail("Map key cannot be Nullable")
			}
			n.args = append(n.args, p.parseType(depth))
		}
	case Tuple, Nested:
		p.fields(n, depth)
	case Variant:
		p.variants(n, depth)
	case Dynamic:
		if p.take(atomToken, "max_types") != "max_types" {
			p.fail("expected max_types")
		}
		p.require('=')
		n.dynamicTypes = p.integer(1, 255)
	case JSON:
		p.json(n, depth)
	case SimpleAggregateFunction, AggregateFunction:
		p.aggregate(n, depth)
	default:
		p.fail(name + " does not take arguments")
	}
	return false
}

func (p *parser) enumMembers(n *typeNode, autoWidth bool) {
	labels, values, limit := make(map[string]bool), make(map[int]bool), 1<<(typeSpecs[n.kind].bits-1)
	if autoWidth {
		limit, n.kind = 32768, Enum8
	}
	p.commaList(func() {
		name := p.take(quotedToken, "single-quoted enum label")
		p.require('=')
		value := p.integer(-limit, limit-1)
		if p.err != nil {
			return
		}
		if autoWidth && (value < -128 || value > 127) {
			n.kind = Enum16
		}
		if labels[name] || values[value] {
			p.fail("duplicate enum label or value")
			return
		}
		labels[name], values[value] = true, true
		n.enum = append(n.enum, EnumMember{Name: name, Value: int16(value)})
	})
}

func (p *parser) fields(n *typeNode, depth int) {
	names := make(map[string]bool)
	addName := func(name string, quoted bool) {
		if quoted && !validQuotedName(name) {
			p.fail("invalid quoted field name")
		} else if !quoted {
			p.setErr(sqllex.ValidateIdentifier(name))
		}
		if p.err == nil && names[name] {
			p.fail("duplicate field name " + name)
		}
		names[name] = true
	}
	p.commaList(func() {
		var f Field
		if p.token.kind == identifierToken {
			f.Name = p.take(identifierToken, "field name")
			addName(f.Name, true)
			f.Type = p.parseType(depth)
		} else {
			first := p.take(atomToken, "field or type name")
			if p.err != nil {
				return
			}
			if p.token.kind == atomToken {
				if n.kind == Tuple && isMultiWordPair(strings.ToUpper(first), strings.ToUpper(p.token.text)) {
					f.Type = p.namedType(p.consumeMultiWordAlias(first), depth)
				} else {
					addName(first, false)
					f.Name, f.Type = first, p.parseType(depth)
				}
			} else if n.kind == Tuple {
				f.Type = p.namedType(first, depth)
			} else {
				p.fail("Nested field requires a name and type")
			}
		}
		n.fields = append(n.fields, f)
	})
}

func (p *parser) variants(n *typeNode, depth int) {
	seen := make(map[string]bool)
	p.commaList(func() {
		typ := p.parseType(depth)
		if p.err != nil {
			return
		}
		if k := typ.Kind(); k == Nullable || k == Variant || k == Nothing || k == Null {
			p.fail("unsupported Variant member " + k.String())
			return
		}
		if key := typ.canonicalFormat(); seen[key] {
			p.fail("duplicate Variant member " + key)
		} else {
			seen[key] = true
			n.args = append(n.args, typ)
		}
	})
	slices.SortFunc(n.args, func(a, b TypeDesc) int { return cmp.Compare(a.Format(), b.Format()) })
}

func (p *parser) json(n *typeNode, depth int) {
	paths, regexps := make(map[string]bool), make(map[string]bool)
	takePath := func(want string) (string, bool) {
		if p.token.kind == identifierToken {
			return p.take(identifierToken, want), true
		}
		return p.take(atomToken, want), false
	}
	addPath := func(path string, quoted bool) {
		if quoted && !validQuotedName(path) {
			p.fail("invalid quoted JSON path")
		} else if !quoted {
			p.setErr(validateUnquotedJSONPath(path))
		}
		if p.err == nil && paths[path] {
			p.fail("duplicate JSON path " + path)
		}
		paths[path] = true
	}
	p.commaList(func() {
		arg, quoted := takePath("JSON setting or path")
		if p.err != nil {
			return
		}
		if !quoted && p.eat('=') {
			switch arg {
			case "max_dynamic_paths":
				if n.hasDynamicPath {
					p.fail("duplicate JSON max_dynamic_paths")
				}
				n.hasDynamicPath, n.dynamicPaths = true, p.integer(0, 1<<20)
			case "max_dynamic_types":
				if n.dynamicTypes != 0 {
					p.fail("duplicate JSON max_dynamic_types")
				}
				n.dynamicTypes = p.integer(1, 255)
			default:
				p.fail("unknown JSON setting " + arg)
			}
			return
		}
		if !quoted && arg == "SKIP" {
			path, quoted := takePath("JSON skip path")
			if p.err != nil {
				return
			}
			if !quoted && path == "REGEXP" {
				pattern := p.take(quotedToken, "single-quoted regexp")
				if p.err == nil && regexps[pattern] {
					p.fail("duplicate JSON skip regexp")
				}
				regexps[pattern] = true
				n.regexps = append(n.regexps, pattern)
				return
			}
			addPath(path, quoted)
			n.skips = append(n.skips, path)
			return
		}
		addPath(arg, quoted)
		n.hints = append(n.hints, JSONHint{Path: arg, Type: p.parseType(depth)})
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

func scanDigits(s string, i int) int {
	for i < len(s) && digit(s[i]) {
		i++
	}
	return i
}

// isDecimalNumber validates decimal float syntax. In strict mode (aggregate args)
// leading '+' and leading zeros are forbidden and '.' must have digits on both sides.
func isDecimalNumber(s string, strict bool) bool {
	i, n := 0, len(s)
	if i < n && (s[i] == '-' || !strict && s[i] == '+') {
		i++
	}
	if i >= n {
		return false
	}
	intStart := i
	if strict && s[i] == '0' {
		i++
	} else if !strict || (s[i] >= '1' && s[i] <= '9') {
		i = scanDigits(s, i)
	} else {
		return false
	}
	digits := i - intStart
	if i < n && s[i] == '.' {
		fracStart := i + 1
		if i = scanDigits(s, fracStart); strict && i == fracStart {
			return false
		}
		digits += i - fracStart
	}
	if digits == 0 {
		return false
	}
	if i < n && (s[i] == 'e' || s[i] == 'E') {
		if i++; i < n && (s[i] == '+' || s[i] == '-') {
			i++
		}
		if expStart := i; scanDigits(s, i) == expStart {
			return false
		}
		i = scanDigits(s, i)
	}
	return i == n
}

func (p *parser) aggregateSignature() string {
	name := p.take(atomToken, "aggregate function name")
	if p.err != nil {
		return ""
	}
	p.setErr(sqllex.ValidateIdentifierRole(name, "aggregate function"))
	if !p.eat('(') {
		return name
	}
	var parts []string
	p.commaList(func() {
		switch {
		case p.token.kind == quotedToken:
			parts = append(parts, QuoteTypeLiteral(p.token.text))
		case p.token.kind == atomToken && isDecimalNumber(p.token.text, true):
			parts = append(parts, p.token.text)
		default:
			p.fail("expected numeric or single-quoted aggregate parameter")
			return
		}
		p.next()
	})
	p.require(')')
	return name + "(" + strings.Join(parts, ", ") + ")"
}

func (p *parser) aggregate(n *typeNode, depth int) {
	if n.kind == SimpleAggregateFunction {
		if n.agg = p.take(atomToken, "simple aggregate function name"); p.err == nil {
			p.setErr(sqllex.ValidateIdentifierRole(n.agg, "simple aggregate function"))
		}
	} else {
		n.agg = p.aggregateSignature()
	}
	if p.err != nil || n.kind == AggregateFunction && p.token.kind == ')' {
		return
	}
	p.require(',')
	p.commaList(func() { n.args = append(n.args, p.parseType(depth)) })
}
