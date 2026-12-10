package chtype

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

var kindsByName = func() map[string]Kind {
	m := make(map[string]Kind, len(typeSpecs)-1)
	for k := Nothing; k < Kind(len(typeSpecs)); k++ {
		m[k.String()] = k
	}
	return m
}()

var decimalPrecisions = map[string]int{
	"DECIMAL32": 9, "DECIMAL64": 18, "DECIMAL128": 38, "DECIMAL256": 76,
}

var decimalAliasCanonical = map[string]string{
	"DECIMAL32": "Decimal32", "DECIMAL64": "Decimal64", "DECIMAL128": "Decimal128", "DECIMAL256": "Decimal256",
}

var bareTypes = func() [len(typeSpecs)]typeNode {
	var types [len(typeSpecs)]typeNode
	for k := Nothing; k < Kind(len(typeSpecs)); k++ {
		if !k.has(requiresArgs) {
			types[k].kind = k
		}
	}
	return types
}()

type aliasMode uint8

const (
	aliasNone aliasMode = iota
	aliasCanonicalCI
	aliasOptionalIntArg  // e.g. INT(10), VARCHAR(255) -> target Kind, ignoring optional integer arg
	aliasOptionalFloat   // e.g. FLOAT(10), DOUBLE(10, 2) -> Float32 / Float64
	aliasNumeric         // DEC / NUMERIC / FIXED -> Decimal(10, 0) / Decimal(p, 0) / Decimal(p, s)
	aliasBinary          // BINARY(n) -> FixedString(n)
	aliasTimestamp       // TIMESTAMP[('tz') | (p[, 'tz'])] -> DateTime / DateTime64
	aliasEnum            // ENUM(...) -> Enum8 or Enum16
)

type aliasSpec struct {
	kind Kind
	mode aliasMode
}

var caseInsensitiveAliases = map[string]aliasSpec{
	// Case-insensitive canonical ClickHouse types (system.data_type_families case_insensitive=1)
	"BOOL":       {kind: Bool, mode: aliasCanonicalCI},
	"DATE":       {kind: Date, mode: aliasCanonicalCI},
	"DATE32":     {kind: Date32, mode: aliasCanonicalCI},
	"DATETIME":   {kind: DateTime, mode: aliasCanonicalCI},
	"DATETIME32": {kind: DateTime32, mode: aliasCanonicalCI},
	"DATETIME64": {kind: DateTime64, mode: aliasCanonicalCI},
	"DECIMAL":    {kind: Decimal, mode: aliasCanonicalCI},
	"DECIMAL32":  {kind: Decimal, mode: aliasCanonicalCI},
	"DECIMAL64":  {kind: Decimal, mode: aliasCanonicalCI},
	"DECIMAL128": {kind: Decimal, mode: aliasCanonicalCI},
	"DECIMAL256": {kind: Decimal, mode: aliasCanonicalCI},
	"ENUM":       {kind: Enum8, mode: aliasEnum},
	"JSON":       {kind: JSON, mode: aliasCanonicalCI},
	"TIME":       {kind: Time, mode: aliasCanonicalCI},
	"TIME64":     {kind: Time64, mode: aliasCanonicalCI},

	// SQL Boolean / Integer / Float / DateTime / Network aliases
	"BOOLEAN":            {kind: Bool, mode: aliasOptionalIntArg},
	"INT":                {kind: Int32, mode: aliasOptionalIntArg},
	"INT SIGNED":         {kind: Int32, mode: aliasOptionalIntArg},
	"INT UNSIGNED":       {kind: UInt32, mode: aliasOptionalIntArg},
	"INTEGER":            {kind: Int32, mode: aliasOptionalIntArg},
	"INTEGER SIGNED":     {kind: Int32, mode: aliasOptionalIntArg},
	"INTEGER UNSIGNED":   {kind: UInt32, mode: aliasOptionalIntArg},
	"MEDIUMINT":          {kind: Int32, mode: aliasOptionalIntArg},
	"MEDIUMINT SIGNED":   {kind: Int32, mode: aliasOptionalIntArg},
	"MEDIUMINT UNSIGNED": {kind: UInt32, mode: aliasOptionalIntArg},
	"BIGINT":             {kind: Int64, mode: aliasOptionalIntArg},
	"BIGINT SIGNED":      {kind: Int64, mode: aliasOptionalIntArg},
	"BIGINT UNSIGNED":    {kind: UInt64, mode: aliasOptionalIntArg},
	"SMALLINT":           {kind: Int16, mode: aliasOptionalIntArg},
	"SMALLINT SIGNED":    {kind: Int16, mode: aliasOptionalIntArg},
	"SMALLINT UNSIGNED":  {kind: UInt16, mode: aliasOptionalIntArg},
	"TINYINT":            {kind: Int8, mode: aliasOptionalIntArg},
	"TINYINT SIGNED":     {kind: Int8, mode: aliasOptionalIntArg},
	"TINYINT UNSIGNED":   {kind: UInt8, mode: aliasOptionalIntArg},
	"INT1":               {kind: Int8, mode: aliasOptionalIntArg},
	"INT1 SIGNED":        {kind: Int8, mode: aliasOptionalIntArg},
	"INT1 UNSIGNED":      {kind: UInt8, mode: aliasOptionalIntArg},
	"BYTE":               {kind: Int8, mode: aliasOptionalIntArg},
	"SIGNED":             {kind: Int64, mode: aliasOptionalIntArg},
	"UNSIGNED":           {kind: UInt64, mode: aliasOptionalIntArg},
	"BIT":                {kind: UInt64, mode: aliasOptionalIntArg},
	"SET":                {kind: UInt64, mode: aliasOptionalIntArg},
	"YEAR":               {kind: UInt16, mode: aliasOptionalIntArg},
	"FLOAT":              {kind: Float32, mode: aliasOptionalFloat},
	"REAL":               {kind: Float32, mode: aliasOptionalFloat},
	"SINGLE":             {kind: Float32, mode: aliasOptionalFloat},
	"DOUBLE":             {kind: Float64, mode: aliasOptionalFloat},
	"DOUBLE PRECISION":   {kind: Float64, mode: aliasOptionalFloat},
	"DEC":                {kind: Decimal, mode: aliasNumeric},
	"NUMERIC":            {kind: Decimal, mode: aliasNumeric},
	"FIXED":              {kind: Decimal, mode: aliasNumeric},
	"TIMESTAMP":          {kind: DateTime, mode: aliasTimestamp},
	"INET4":              {kind: IPv4, mode: aliasOptionalIntArg},
	"INET6":              {kind: IPv6, mode: aliasOptionalIntArg},

	// SQL String / Binary aliases
	"BINARY":                         {kind: FixedString, mode: aliasBinary},
	"BINARY LARGE OBJECT":            {kind: String, mode: aliasOptionalIntArg},
	"BINARY VARYING":                 {kind: String, mode: aliasOptionalIntArg},
	"BLOB":                           {kind: String, mode: aliasOptionalIntArg},
	"BYTEA":                          {kind: String, mode: aliasOptionalIntArg},
	"CHAR":                           {kind: String, mode: aliasOptionalIntArg},
	"CHAR LARGE OBJECT":              {kind: String, mode: aliasOptionalIntArg},
	"CHAR VARYING":                   {kind: String, mode: aliasOptionalIntArg},
	"CHARACTER":                      {kind: String, mode: aliasOptionalIntArg},
	"CHARACTER LARGE OBJECT":         {kind: String, mode: aliasOptionalIntArg},
	"CHARACTER VARYING":              {kind: String, mode: aliasOptionalIntArg},
	"CLOB":                           {kind: String, mode: aliasOptionalIntArg},
	"LONGBLOB":                       {kind: String, mode: aliasOptionalIntArg},
	"LONGTEXT":                       {kind: String, mode: aliasOptionalIntArg},
	"MEDIUMBLOB":                     {kind: String, mode: aliasOptionalIntArg},
	"MEDIUMTEXT":                     {kind: String, mode: aliasOptionalIntArg},
	"NATIONAL CHAR":                  {kind: String, mode: aliasOptionalIntArg},
	"NATIONAL CHAR VARYING":          {kind: String, mode: aliasOptionalIntArg},
	"NATIONAL CHARACTER":             {kind: String, mode: aliasOptionalIntArg},
	"NATIONAL CHARACTER LARGE OBJECT": {kind: String, mode: aliasOptionalIntArg},
	"NATIONAL CHARACTER VARYING":     {kind: String, mode: aliasOptionalIntArg},
	"NCHAR":                          {kind: String, mode: aliasOptionalIntArg},
	"NCHAR LARGE OBJECT":             {kind: String, mode: aliasOptionalIntArg},
	"NCHAR VARYING":                  {kind: String, mode: aliasOptionalIntArg},
	"NVARCHAR":                       {kind: String, mode: aliasOptionalIntArg},
	"TEXT":                           {kind: String, mode: aliasOptionalIntArg},
	"TINYBLOB":                       {kind: String, mode: aliasOptionalIntArg},
	"TINYTEXT":                       {kind: String, mode: aliasOptionalIntArg},
	"VARBINARY":                      {kind: String, mode: aliasOptionalIntArg},
	"VARCHAR":                        {kind: String, mode: aliasOptionalIntArg},
	"VARCHAR2":                       {kind: String, mode: aliasOptionalIntArg},
}

const (
	parseCacheEntries  = 4096
	parseCacheKeyBytes = 128
)

type typeCache struct {
	entries sync.Map
	count   atomic.Uint32
}

var parseCache typeCache

func (c *typeCache) store(key string, d TypeDesc) TypeDesc {
	for {
		n := c.count.Load()
		if n >= parseCacheEntries {
			return d
		}
		if c.count.CompareAndSwap(n, n+1) {
			break
		}
	}
	actual, loaded := c.entries.LoadOrStore(key, d)
	if loaded {
		c.count.Add(^uint32(0))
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
		cacheable = parseCache.count.Load() < parseCacheEntries
		if cacheable {
			// Descriptor substrings must not retain a larger caller buffer.
			typeExpr = strings.Clone(typeExpr)
		}
	}
	p := newParser(typeExpr)
	d, err := p.parseType(0)
	if err == nil && p.token.kind != endToken {
		err = p.fail("expected end of type")
	}
	if err != nil {
		return TypeDesc{}, err
	}
	if cacheable {
		formatted := d.String()
		if d.typeNode != &bareTypes[d.Kind()] {
			d.formatted = formatted
		}
		if formatted == typeExpr {
			d = parseCache.store(typeExpr, d)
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

// NormalizeAggregateFunctionSignature canonicalizes a function name and its
// optional literal parameters. The result is safe to embed in a declaration.
func NormalizeAggregateFunctionSignature(signature string) (string, error) {
	p := newParser(signature)
	s, err := p.aggregateSignature()
	if err == nil && p.token.kind != endToken {
		err = p.fail("expected end of aggregate function signature")
	}
	if err != nil {
		return "", err
	}
	return s, nil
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
		p.token.kind = badToken
		p.err = fmt.Errorf("chtype: type expression must be valid UTF-8")
		return p
	}
	if i := strings.IndexFunc(s, typeControl); i >= 0 {
		p.token = token{kind: badToken, pos: i}
		p.err = p.fail("control character in type expression")
	} else {
		p.next()
	}
	return p
}

func (p *parser) fail(msg string) error {
	if p.err != nil {
		return p.err
	}
	return fmt.Errorf("chtype: %s at byte %d", msg, p.token.pos)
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
		p.token.kind = quotedToken
		if c != '\'' {
			p.token.kind = identifierToken
		}
		p.token.text, p.err = p.quoted(c)
		if p.err != nil {
			p.token.kind = badToken
		}
	default:
		if !atomByte(c) || strings.HasPrefix(p.input[start:], "--") {
			p.token.kind = badToken
			p.err = p.fail("invalid character in type expression")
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

func digit(c byte) bool { return c >= '0' && c <= '9' }

var escapeBytes = map[byte]byte{
	'a': '\a', 'b': '\b', 'e': 27, 'f': '\f', 'n': '\n',
	'r': '\r', 't': '\t', 'v': '\v', '0': 0,
}

func (p *parser) quoted(quote byte) (string, error) {
	var out strings.Builder
	for p.pos < len(p.input) {
		c := p.input[p.pos]
		p.pos++
		if c == quote {
			if p.pos == len(p.input) || p.input[p.pos] != quote {
				return out.String(), nil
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
					return "", p.fail("invalid hexadecimal escape in quoted literal")
				}
				n, _ := strconv.ParseUint(p.input[p.pos:p.pos+2], 16, 8)
				c = byte(n)
				p.pos += 2
			} else if decoded, ok := escapeBytes[c]; ok {
				c = decoded
			} else if !strings.ContainsRune("\\'\"`/=", rune(c)) {
				// ClickHouse preserves unknown escapes used in LIKE and regex patterns.
				out.WriteByte('\\')
			}
		}
		out.WriteByte(c)
	}
	return "", p.fail("unterminated quoted token")
}

func hexByte(c byte) bool { return digit(c) || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' }

func (p *parser) eat(kind byte) bool {
	if p.token.kind != kind {
		return false
	}
	p.next()
	return true
}

func (p *parser) take(kind byte, want string) (string, error) {
	s := p.token.text
	if !p.eat(kind) {
		return "", p.fail("expected " + want)
	}
	return s, nil
}

func (p *parser) require(kind byte) error {
	_, err := p.take(kind, strconv.QuoteRune(rune(kind)))
	return err
}

func (p *parser) integer(minimum, maximum int) (int, error) {
	s, err := p.take(atomToken, "integer")
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(s)
	digits, _ := strings.CutPrefix(s, "-")
	if err != nil || n < minimum || n > maximum || digits[0] == '+' || len(digits) > 1 && digits[0] == '0' ||
		(minimum >= 0 && s[0] == '-') {
		return 0, p.fail(fmt.Sprintf("expected integer in [%d, %d]", minimum, maximum))
	}
	return n, nil
}

func (p *parser) parseType(depth int) (TypeDesc, error) {
	name, err := p.take(atomToken, "type name")
	if err != nil {
		return TypeDesc{}, err
	}
	name, err = p.consumeMultiWordAlias(name)
	if err != nil {
		return TypeDesc{}, err
	}
	return p.namedType(name, depth)
}

func (p *parser) consumeMultiWordAlias(first string) (string, error) {
	if p.token.kind != atomToken {
		return first, nil
	}
	upper := strings.ToUpper(first)
	nextUpper := strings.ToUpper(p.token.text)
	switch upper {
	case "INT", "INTEGER", "MEDIUMINT", "BIGINT", "SMALLINT", "TINYINT", "INT1":
		if nextUpper == "SIGNED" || nextUpper == "UNSIGNED" {
			p.next()
			return upper + " " + nextUpper, nil
		}
	case "DOUBLE":
		if nextUpper == "PRECISION" {
			p.next()
			return "DOUBLE PRECISION", nil
		}
	case "BINARY", "CHAR", "CHARACTER", "NCHAR":
		switch nextUpper {
		case "VARYING":
			p.next()
			return upper + " VARYING", nil
		case "LARGE":
			p.next()
			obj, err := p.take(atomToken, "OBJECT")
			if err != nil || !strings.EqualFold(obj, "OBJECT") {
				return "", p.fail("expected OBJECT after " + upper + " LARGE")
			}
			return upper + " LARGE OBJECT", nil
		}
	case "NATIONAL":
		if nextUpper != "CHAR" && nextUpper != "CHARACTER" {
			return "", p.fail("expected CHAR or CHARACTER after NATIONAL")
		}
		p.next()
		name := "NATIONAL " + nextUpper
		if p.token.kind == atomToken {
			third := strings.ToUpper(p.token.text)
			switch third {
			case "VARYING":
				p.next()
				return name + " VARYING", nil
			case "LARGE":
				if nextUpper == "CHARACTER" {
					p.next()
					obj, err := p.take(atomToken, "OBJECT")
					if err != nil || !strings.EqualFold(obj, "OBJECT") {
						return "", p.fail("expected OBJECT after NATIONAL CHARACTER LARGE")
					}
					return "NATIONAL CHARACTER LARGE OBJECT", nil
				}
			}
		}
		return name, nil
	}
	return first, nil
}

func (p *parser) namedType(name string, depth int) (TypeDesc, error) {
	if depth > MaxNestingDepth {
		return TypeDesc{}, p.fail("type expression nested deeper than 100 levels")
	}
	var spec aliasSpec
	k := kindsByName[name]
	if k == Invalid {
		if name == "GEOMETRY" {
			k = Geometry
		} else if s, ok := caseInsensitiveAliases[strings.ToUpper(name)]; ok {
			spec = s
			k = s.kind
		}
	}
	upper := strings.ToUpper(name)
	aliasPrecision := decimalPrecisions[upper]
	if aliasPrecision != 0 {
		k = Decimal
	}
	if k == Invalid {
		return TypeDesc{}, p.fail(fmt.Sprintf("unsupported type %q", name))
	}
	if !p.eat('(') {
		if spec.mode == aliasNumeric {
			return TypeDesc{&typeNode{kind: Decimal, precision: 10, scale: 0}}, nil
		}
		if bareTypes[k].kind == Invalid {
			return TypeDesc{}, p.fail("expected arguments for " + name)
		}
		return TypeDesc{&bareTypes[k]}, nil
	}
	n := &typeNode{kind: k}
	if (k == JSON || k == Dynamic) && p.eat(')') {
		return TypeDesc{n}, nil
	}
	switch spec.mode {
	case aliasOptionalIntArg:
		if _, err := p.integer(0, 1<<20); err != nil {
			return TypeDesc{}, err
		}
		if err := p.require(')'); err != nil {
			return TypeDesc{}, err
		}
		return TypeDesc{&bareTypes[k]}, nil
	case aliasOptionalFloat:
		if _, err := p.integer(0, 1<<20); err != nil {
			return TypeDesc{}, err
		}
		if p.eat(',') {
			if _, err := p.integer(0, 1<<20); err != nil {
				return TypeDesc{}, err
			}
		}
		if err := p.require(')'); err != nil {
			return TypeDesc{}, err
		}
		return TypeDesc{&bareTypes[k]}, nil
	case aliasNumeric:
		precision, err := p.integer(1, 76)
		if err != nil {
			return TypeDesc{}, err
		}
		scale := 0
		if p.eat(',') {
			scale, err = p.integer(0, precision)
			if err != nil {
				return TypeDesc{}, err
			}
		}
		if err := p.require(')'); err != nil {
			return TypeDesc{}, err
		}
		n.precision, n.scale = uint8(precision), uint8(scale)
		return TypeDesc{n}, nil
	case aliasTimestamp:
		if p.token.kind == atomToken {
			n.kind = DateTime64
		}
	case aliasEnum:
		if err := p.enumAnyMembers(n); err != nil {
			return TypeDesc{}, err
		}
		if err := p.require(')'); err != nil {
			return TypeDesc{}, err
		}
		return TypeDesc{n}, nil
	}
	if err := p.arguments(n, name, aliasPrecision, depth+1); err != nil {
		return TypeDesc{}, err
	}
	if err := p.require(')'); err != nil {
		return TypeDesc{}, err
	}
	return TypeDesc{n}, nil
}

func (p *parser) arguments(n *typeNode, name string, aliasPrecision, depth int) error {
	var err error
	switch n.kind {
	case FixedString:
		n.number, err = p.integer(1, 1<<20)
	case Decimal:
		precision := aliasPrecision
		if precision == 0 {
			precision, err = p.integer(1, 76)
			if err != nil {
				return err
			}
			if err = p.require(','); err != nil {
				return err
			}
		} else {
			n.decimalAlias = decimalAliasCanonical[strings.ToUpper(name)]
		}
		scale, e := p.integer(0, precision)
		n.precision, n.scale, err = uint8(precision), uint8(scale), e
	case DateTime, DateTime32, DateTime64, Time64:
		if n.kind != DateTime && n.kind != DateTime32 {
			precision, e := p.integer(0, 9)
			if e != nil {
				return e
			}
			n.precision = uint8(precision)
			if n.kind == Time64 || !p.eat(',') {
				return nil
			}
		}
		zone, err := p.take(quotedToken, "single-quoted timezone")
		if err != nil {
			return err
		}
		if zone == "" {
			return p.fail("timezone must be non-empty")
		}
		n.setTimezone(zone)
	case Object:
		format, e := p.take(quotedToken, "'json'")
		if e != nil {
			return e
		}
		if format != "json" {
			return p.fail("Object requires 'json'")
		}
	case Enum8, Enum16:
		return p.enumMembers(n)
	case Nullable, LowCardinality, Array, Map, QBit:
		return p.container(n, depth)
	case Tuple, Nested:
		return p.fields(n, depth)
	case Variant:
		return p.variants(n, depth)
	case Dynamic:
		if setting, e := p.take(atomToken, "max_types"); e != nil || setting != "max_types" {
			return p.fail("expected max_types")
		}
		if err = p.require('='); err != nil {
			return err
		}
		n.dynamicTypes, err = p.integer(1, 255)
	case JSON:
		return p.json(n, depth)
	case SimpleAggregateFunction, AggregateFunction:
		return p.aggregate(n, depth)
	default:
		return p.fail(name + " does not take arguments")
	}
	return err
}

func (p *parser) enumAnyMembers(n *typeNode) error {
	labels, values := make(map[string]bool), make(map[int]bool)
	kind := Enum8
	for {
		name, err := p.take(quotedToken, "single-quoted enum label")
		if err != nil {
			return err
		}
		if err := p.require('='); err != nil {
			return err
		}
		value, err := p.integer(-32768, 32767)
		if err != nil {
			return err
		}
		if value < -128 || value > 127 {
			kind = Enum16
		}
		if labels[name] || values[value] {
			return p.fail("duplicate enum label or value")
		}
		labels[name], values[value] = true, true
		n.enum = append(n.enum, EnumMember{Name: name, Value: int16(value)})
		if !p.eat(',') {
			n.kind = kind
			return nil
		}
	}
}

func (p *parser) enumMembers(n *typeNode) error {
	labels, values := make(map[string]bool), make(map[int]bool)
	limit := 1 << (typeSpecs[n.kind].bits - 1)
	for {
		name, err := p.take(quotedToken, "single-quoted enum label")
		if err != nil {
			return err
		}
		if err := p.require('='); err != nil {
			return err
		}
		value, err := p.integer(-limit, limit-1)
		if err != nil {
			return err
		}
		if labels[name] || values[value] {
			return p.fail("duplicate enum label or value")
		}
		labels[name], values[value] = true, true
		n.enum = append(n.enum, EnumMember{Name: name, Value: int16(value)})
		if !p.eat(',') {
			return nil
		}
	}
}

func (p *parser) container(n *typeNode, depth int) error {
	elem, err := p.parseType(depth)
	if err != nil {
		return err
	}
	n.args = []TypeDesc{elem}
	switch n.kind {
	case Nullable:
		if storageCore(elem).Kind().has(noNullable) {
			return p.fail("unsupported Nullable element " + elem.Kind().String())
		}
	case LowCardinality:
		if elem.Kind().has(noLowCardinality) {
			return p.fail("unsupported LowCardinality element " + elem.Kind().String())
		}
	case Map, QBit:
		if err := p.require(','); err != nil {
			return err
		}
		if n.kind == QBit {
			if !elem.Kind().has(qbitElement) {
				return p.fail("unsupported QBit element " + elem.Kind().String())
			}
			n.number, err = p.integer(1, 1<<20)
			return err
		}
		if UnwrapStorage(elem).Kind() == Nullable {
			return p.fail("Map key cannot be Nullable")
		}
		value, err := p.parseType(depth)
		if err != nil {
			return err
		}
		n.args = append(n.args, value)
	}
	return nil
}

func isUnnamedMultiWordStart(first, second string) bool {
	u1, u2 := strings.ToUpper(first), strings.ToUpper(second)
	if u1 == "NATIONAL" && (u2 == "CHAR" || u2 == "CHARACTER") {
		return true
	}
	if u1 == "DOUBLE" && u2 == "PRECISION" {
		return true
	}
	switch u1 {
	case "INT", "INTEGER", "MEDIUMINT", "BIGINT", "SMALLINT", "TINYINT", "INT1":
		return u2 == "SIGNED" || u2 == "UNSIGNED"
	case "BINARY", "CHAR", "CHARACTER", "NCHAR":
		return u2 == "VARYING" || u2 == "LARGE"
	}
	return false
}

func (p *parser) fields(n *typeNode, depth int) error {
	names := make(map[string]bool)
	for {
		var f Field
		if p.token.kind == identifierToken {
			name, err := p.take(identifierToken, "field name")
			if err != nil {
				return err
			}
			if name == "" || !utf8.ValidString(name) || strings.IndexFunc(name, typeControl) >= 0 {
				return p.fail("invalid quoted field name")
			}
			if names[name] {
				return p.fail("duplicate field name " + name)
			}
			names[name] = true
			f.Name = name
			f.Type, err = p.parseType(depth)
			if err != nil {
				return err
			}
			n.fields = append(n.fields, f)
			if !p.eat(',') {
				return nil
			}
			continue
		}
		first, err := p.take(atomToken, "field or type name")
		if err != nil {
			return err
		}
		if p.token.kind == atomToken {
			if n.kind == Tuple && isUnnamedMultiWordStart(first, p.token.text) {
				full, err := p.consumeMultiWordAlias(first)
				if err != nil {
					return err
				}
				f.Type, err = p.namedType(full, depth)
				if err != nil {
					return err
				}
				n.fields = append(n.fields, f)
				if !p.eat(',') {
					return nil
				}
				continue
			}
			if err := sqllex.ValidateIdentifier(first); err != nil {
				return err
			}
			if names[first] {
				return p.fail("duplicate field name " + first)
			}
			names[first] = true
			f.Name = first
			f.Type, err = p.parseType(depth)
		} else if n.kind == Tuple {
			f.Type, err = p.namedType(first, depth)
		} else {
			return p.fail("Nested field requires a name and type")
		}
		if err != nil {
			return err
		}
		n.fields = append(n.fields, f)
		if !p.eat(',') {
			return nil
		}
	}
}

func (p *parser) variants(n *typeNode, depth int) error {
	type member struct {
		typ TypeDesc
		sql string
	}
	var members []member
	seen := make(map[string]bool)
	for {
		typ, err := p.parseType(depth)
		if err != nil {
			return err
		}
		switch typ.Kind() {
		case Nullable, Variant, Nothing, Null:
			return p.fail("unsupported Variant member " + typ.Kind().String())
		}
		key := typ.canonicalFormat()
		if seen[key] {
			return p.fail("duplicate Variant member " + key)
		}
		seen[key] = true
		members = append(members, member{typ, typ.Format()})
		if !p.eat(',') {
			break
		}
	}
	slices.SortFunc(members, func(a, b member) int { return cmp.Compare(a.sql, b.sql) })
	for _, member := range members {
		n.args = append(n.args, member.typ)
	}
	return nil
}

func (p *parser) json(n *typeNode, depth int) error {
	paths, regexps := make(map[string]bool), make(map[string]bool)
	for {
		arg, quoted, err := p.jsonPath("JSON setting or path")
		if err != nil {
			return err
		}
		if !quoted && p.eat('=') {
			switch arg {
			case "max_dynamic_paths":
				if n.hasDynamicPath {
					return p.fail("duplicate JSON max_dynamic_paths")
				}
				n.hasDynamicPath = true
				n.dynamicPaths, err = p.integer(0, 1<<20)
			case "max_dynamic_types":
				if n.dynamicTypes != 0 {
					return p.fail("duplicate JSON max_dynamic_types")
				}
				n.dynamicTypes, err = p.integer(1, 255)
			default:
				return p.fail("unknown JSON setting " + arg)
			}
		} else if !quoted && arg == "SKIP" {
			path, quoted, e := p.jsonPath("JSON skip path")
			if e != nil {
				return e
			}
			if !quoted && path == "REGEXP" {
				pattern, err := p.take(quotedToken, "single-quoted regexp")
				if err != nil {
					return err
				}
				if regexps[pattern] {
					return p.fail("duplicate JSON skip regexp")
				}
				regexps[pattern] = true
				n.regexps = append(n.regexps, pattern)
			} else {
				if e := addJSONPath(p, paths, path, quoted); e != nil {
					return e
				}
				n.skips = append(n.skips, path)
			}
		} else {
			if e := addJSONPath(p, paths, arg, quoted); e != nil {
				return e
			}
			var typ TypeDesc
			typ, err = p.parseType(depth)
			n.hints = append(n.hints, JSONHint{Path: arg, Type: typ})
		}
		if err != nil {
			return err
		}
		if !p.eat(',') {
			break
		}
	}
	slices.SortFunc(n.hints, func(a, b JSONHint) int { return cmp.Compare(a.Path, b.Path) })
	slices.Sort(n.skips)
	slices.Sort(n.regexps)
	return nil
}

func (p *parser) jsonPath(want string) (string, bool, error) {
	if p.token.kind == identifierToken {
		path, err := p.take(identifierToken, want)
		return path, true, err
	}
	path, err := p.take(atomToken, want)
	return path, false, err
}

func validateUnquotedJSONPath(path string) error {
	for segment := range strings.SplitSeq(path, ".") {
		if err := sqllex.ValidateIdentifier(segment); err != nil {
			return err
		}
	}
	return nil
}

func addJSONPath(p *parser, paths map[string]bool, path string, quoted bool) error {
	if quoted {
		if path == "" || !utf8.ValidString(path) || strings.IndexFunc(path, typeControl) >= 0 {
			return p.fail("invalid quoted JSON path")
		}
	} else if err := validateUnquotedJSONPath(path); err != nil {
		return err
	}
	if paths[path] {
		return p.fail("duplicate JSON path " + path)
	}
	paths[path] = true
	return nil
}

var aggregateNumber = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)

func (p *parser) aggregateSignature() (string, error) {
	name, err := p.take(atomToken, "aggregate function name")
	if err != nil {
		return "", err
	}
	if err := sqllex.ValidateIdentifierRole(name, "aggregate function"); err != nil {
		return "", err
	}
	if !p.eat('(') {
		return name, nil
	}
	var parts []string
	for {
		switch {
		case p.token.kind == quotedToken:
			parts = append(parts, QuoteTypeLiteral(p.token.text))
		case p.token.kind == atomToken && aggregateNumber.MatchString(p.token.text):
			parts = append(parts, p.token.text)
		default:
			return "", p.fail("expected numeric or single-quoted aggregate parameter")
		}
		p.next()
		if !p.eat(',') {
			break
		}
	}
	if err := p.require(')'); err != nil {
		return "", err
	}
	return name + "(" + strings.Join(parts, ", ") + ")", nil
}

func (p *parser) aggregate(n *typeNode, depth int) error {
	var err error
	if n.kind == SimpleAggregateFunction {
		n.agg, err = p.take(atomToken, "simple aggregate function name")
		if err == nil {
			err = sqllex.ValidateIdentifierRole(n.agg, "simple aggregate function")
		}
	} else {
		n.agg, err = p.aggregateSignature()
	}
	if err != nil {
		return err
	}
	if n.kind == AggregateFunction && p.token.kind == ')' {
		return nil
	}
	if err := p.require(','); err != nil {
		return err
	}
	for {
		arg, err := p.parseType(depth)
		if err != nil {
			return err
		}
		n.args = append(n.args, arg)
		if !p.eat(',') {
			return nil
		}
	}
}
