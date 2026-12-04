package sqlcompat

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	ckom "github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func checkNamedValue(nv *driver.NamedValue) error {
	if nv.Name != "" {
		if err := validateParamName(nv.Name); err != nil {
			return err
		}
	}
	v, err := parameterValue(nv.Value)
	if err != nil {
		return err
	}
	nv.Value = v
	return nil
}

func parameterValue(value any) (any, error) {
	var valuer driver.Valuer
	// Bound indirection through interfaces, pointers and Options, including cycles.
	for range 100 {
		if value == nil {
			return nil, nil
		}
		v := reflect.ValueOf(value)
		if v.Kind() == reflect.Pointer {
			if v.IsNil() {
				return nil, nil
			}
			if valuer == nil {
				valuer, _ = value.(driver.Valuer)
			}
			value = v.Elem().Interface()
			continue
		}
		switch value := value.(type) {
		case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64,
			float32, float64, string, []byte, time.Time, netip.Addr, cktype.Decimal,
			cktype.UUID, cktype.Date, cktype.Date32, cktype.DateTime64, cktype.Time, cktype.Time64,
			cktype.Int128, cktype.UInt128, cktype.Int256, cktype.UInt256, cktype.BFloat16:
			return value, nil
		case sql.Out:
			return nil, fmt.Errorf("%w: sql.Out", ErrUnsupportedValue)
		}

		if o, ok := value.(interface{ State() cktype.OptionState }); ok &&
			v.Type().PkgPath() == reflect.TypeFor[cktype.Option[any]]().PkgPath() &&
			strings.HasPrefix(v.Type().Name(), "Option[") {
			switch o.State() {
			case cktype.NullState:
				return nil, nil
			case cktype.Present:
				value = v.MethodByName("Get").Call(nil)[0].Interface()
				valuer = nil
				continue
			default:
				return nil, fmt.Errorf("%w: unset cktype.Option", ErrUnsupportedValue)
			}
		}

		switch v.Kind() {
		case reflect.Slice:
			if v.Type().Elem().Kind() != reflect.Uint8 {
				return nil, fmt.Errorf("%w: %T", ErrUnsupportedValue, value)
			}
		case reflect.Map, reflect.Chan, reflect.Func:
			return nil, fmt.Errorf("%w: %T", ErrUnsupportedValue, value)
		}
		if valuer == nil {
			valuer, _ = value.(driver.Valuer)
		}
		if valuer != nil {
			out, err := valuer.Value()
			if err != nil {
				return nil, fmt.Errorf("%w: Valuer %T: %w", ErrUnsupportedValue, value, suppressBadConn(err))
			}
			switch out.(type) {
			case nil, int64, float64, bool, []byte, string, time.Time:
				return out, nil
			default:
				return nil, fmt.Errorf("%w: Valuer returned %T", ErrUnsupportedValue, out)
			}
		}
		switch v.Kind() {
		case reflect.Bool, reflect.String, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64:
			return value, nil
		case reflect.Uintptr:
			return v.Uint(), nil
		case reflect.Slice:
			return v.Bytes(), nil
		default:
			return nil, fmt.Errorf("%w: %T", ErrUnsupportedValue, value)
		}
	}
	return nil, fmt.Errorf("%w: excessive value indirection", ErrUnsupportedValue)
}

type placeholder struct {
	start, end int
	name       string
	position   int
	native     bool
}

type inList struct {
	start, end  int
	first, last int // Placeholder indexes, with last exclusive.
}

type statement struct {
	sql          string
	placeholders []placeholder
	explicit     map[string]ckom.TypeInfo
	inLists      []inList
}

func parseStatement(query string) (statement, error) {
	if strings.ContainsRune(query, 0) || !utf8.ValidString(query) {
		return statement{}, fmt.Errorf("sqlcompat: SQL must be valid UTF-8 without NUL bytes")
	}
	query, err := ckom.ValidateSingleStatement(query)
	if err != nil {
		return statement{}, fmt.Errorf("sqlcompat: %w", err)
	}
	p := statement{sql: query}
	var named, positional bool
	var exprEnd, afterIn bool
	var previousWord string
	var questions, depth int
	var selectModifierParens []struct {
		depth    int
		nextWord string
	}
	for i := 0; i < len(query); {
		s := query[i:]
		if n := skipTrivia(s); n != 0 {
			i += n
			continue
		}
		if afterIn && s[0] == '(' {
			p.inLists = append(p.inLists, inList{start: i, first: len(p.placeholders)})
		}
		afterIn = false
		previous := previousWord
		previousWord = ""
		if n := opaqueToken(s); n != 0 {
			i += n
			exprEnd = true
			continue
		}
		token := placeholder{start: i}
		switch s[0] {
		case '?':
			questions++
			token.position = questions
			i++
		case '$':
			end := wordEnd(s, 1)
			position, err := strconv.Atoi(s[1:end])
			if err != nil || position < 1 || s[1] == '0' {
				return statement{}, fmt.Errorf("sqlcompat: invalid numbered placeholder")
			}
			token.position = position
			i += end
		case '@':
			end := wordEnd(s, 1)
			token.name = s[1:end]
			if err := validateParamName(token.name); err != nil {
				return statement{}, err
			}
			i += end
		case '{':
			name, typ, end, err := nativePlaceholder(s)
			if err != nil {
				return statement{}, err
			}
			if previous, ok := p.explicit[name]; ok && !previous.Equal(typ) {
				return statement{}, fmt.Errorf("sqlcompat: conflicting types for parameter %q", name)
			}
			if p.explicit == nil {
				p.explicit = make(map[string]ckom.TypeInfo)
			}
			p.explicit[name] = typ
			token.name, token.native = name, true
			i += end
		default:
			if wordByte(s[0]) {
				end := wordEnd(s, 1)
				if s[0] < '0' || s[0] > '9' {
					for end < len(s) && s[end] == '$' {
						end += wordEnd(s[end:], 1)
					}
				}
				previousWord = strings.ToUpper(s[:end])
				afterIn = exprEnd && previousWord == "IN"
				exprEnd = wordEndsExpression(previousWord, exprEnd)
				switch {
				case previousWord == "ON" && previous == "DISTINCT":
					previousWord = "DISTINCT ON"
				case previousWord == "TOP" && (previous == "SELECT" || previous == "ALL" || previous == "DISTINCT" || previous == "SELECT modifiers"):
					previousWord, exprEnd = "SELECT TOP", false
				case previous == "SELECT TOP" && s[0] >= '0' && s[0] <= '9':
					previousWord, exprEnd = "SELECT TOP count", false
				case previousWord == "WITH" && previous == "SELECT TOP count":
					previousWord = "SELECT TOP count WITH"
				case previousWord == "TIES" && previous == "SELECT TOP count WITH":
					exprEnd = false
				}
				i += end
			} else {
				exprEnd = s[0] == ')' || s[0] == ']'
				switch s[0] {
				case '(':
					depth++
					switch previous {
					case "DISTINCT ON", "SELECT TOP":
						nextWord := "SELECT modifiers"
						if previous == "SELECT TOP" {
							nextWord = "SELECT TOP count"
						}
						selectModifierParens = append(selectModifierParens, struct {
							depth    int
							nextWord string
						}{depth, nextWord})
					}
				case ')':
					if n := len(selectModifierParens); n != 0 && selectModifierParens[n-1].depth == depth {
						previousWord = selectModifierParens[n-1].nextWord
						selectModifierParens = selectModifierParens[:n-1]
						exprEnd = false
					}
					depth--
				}
				i++
			}
			continue
		}
		named = named || token.name != ""
		positional = positional || token.position != 0
		if named && positional {
			return statement{}, fmt.Errorf("sqlcompat: cannot mix positional and named placeholders")
		}
		token.end = i
		p.placeholders = append(p.placeholders, token)
		exprEnd = true
	}
	lists := p.inLists[:0]
	for _, list := range p.inLists {
		if list, ok := p.plainInList(list); ok {
			lists = append(lists, list)
		}
	}
	p.inLists = lists
	return p, nil
}

func wordEndsExpression(word string, previous bool) bool {
	switch word {
	case "GLOBAL", "NOT":
		return previous
	case "SELECT", "DISTINCT", "ALL", "WITH", "AS", "FROM", "JOIN", "ON", "USING",
		"PREWHERE", "WHERE", "HAVING", "QUALIFY", "BY", "LIMIT", "OFFSET", "SETTINGS", "FORMAT",
		"AND", "OR", "XOR", "BETWEEN", "IN", "IS", "LIKE", "ILIKE", "REGEXP", "RLIKE",
		"CASE", "WHEN", "THEN", "ELSE", "INTERVAL", "OVER", "VALUES", "TABLE", "ARRAY":
		return false
	default:
		return true
	}
}

func (p statement) plainInList(list inList) (inList, bool) {
	pos := list.start + 1
	for i := list.first; i < len(p.placeholders); i++ {
		token := p.placeholders[i]
		pos += skipTrivia(p.sql[pos:])
		if token.native || token.start != pos {
			break
		}
		pos = token.end + skipTrivia(p.sql[token.end:])
		if pos == len(p.sql) {
			break
		}
		switch p.sql[pos] {
		case ')':
			list.last, list.end = i+1, pos+1
			return list, list.last-list.first >= 2
		case ',':
			pos++
		default:
			return inList{}, false
		}
	}
	return inList{}, false
}

func skipTrivia(s string) int {
	i := 0
	for i < len(s) {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == '\uFEFF' || r != '\u0085' && unicode.IsSpace(r):
			i += size
		case r == '#' || strings.HasPrefix(s[i:], "--") || strings.HasPrefix(s[i:], "/*"):
			i += opaqueToken(s[i:])
		default:
			return i
		}
	}
	return i
}

func wordByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b == '_' || b >= '0' && b <= '9'
}

func wordEnd(s string, start int) int {
	end := start
	for end < len(s) && wordByte(s[end]) {
		end++
	}
	return end
}

func validateParamName(name string) error {
	if name == "" || len(name) > 100 || name[0] >= '0' && name[0] <= '9' || wordEnd(name, 0) != len(name) {
		return fmt.Errorf("sqlcompat: invalid parameter name %q", name)
	}
	if strings.HasPrefix(strings.ToLower(name), "orm_param") {
		return fmt.Errorf("sqlcompat: reserved parameter name %q", name)
	}
	return nil
}

// ValidateSingleStatement has already checked that opaque tokens terminate.
func opaqueToken(s string) int {
	switch {
	case s[0] == '#', strings.HasPrefix(s, "--"):
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			return i
		}
		return len(s)
	case strings.HasPrefix(s, "/*"):
		depth := 1
		for i := 2; i+1 < len(s); {
			switch s[i : i+2] {
			case "/*":
				depth++
				i += 2
			case "*/":
				depth--
				i += 2
				if depth == 0 {
					return i
				}
			default:
				i++
			}
		}
	case s[0] == '\'', s[0] == '"', s[0] == '`':
		return quotedEnd(s)
	case s[0] == '$':
		if i := wordEnd(s, 1); i < len(s) && s[i] == '$' {
			tag := s[:i+1]
			return 2*len(tag) + strings.Index(s[i+1:], tag)
		}
	}
	return 0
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
	return len(s)
}

func nativePlaceholder(s string) (string, ckom.TypeInfo, int, error) {
	namePart := strings.TrimLeftFunc(s[1:], unicode.IsSpace)
	name := namePart[:wordEnd(namePart, 0)]
	if err := validateParamName(name); err != nil {
		return "", ckom.TypeInfo{}, 0, err
	}
	colon := strings.TrimLeftFunc(namePart[len(name):], unicode.IsSpace)
	if strings.HasPrefix(colon, ":") {
		typePart := colon[1:]
		for i := 0; i < len(typePart); {
			switch typePart[i] {
			case '\'', '"', '`':
				i += quotedEnd(typePart[i:])
			case '}':
				typ, err := ckom.ParseTypeInfo(strings.TrimSpace(typePart[:i]))
				if err != nil {
					return "", ckom.TypeInfo{}, 0, fmt.Errorf("sqlcompat: parameter %q: %w", name, err)
				}
				return name, typ, len(s) - len(typePart) + i + 1, nil
			default:
				i++
			}
		}
	}
	return "", ckom.TypeInfo{}, 0, fmt.Errorf("sqlcompat: malformed typed placeholder %q", name)
}

func (p statement) bind(args []driver.NamedValue, defaults []ckom.ExecOption) (string, []ckom.ExecOption, error) {
	named := make(map[string]int)
	args = slices.Clone(args)
	for i := range args {
		arg := &args[i]
		if err := checkNamedValue(arg); err != nil {
			return "", nil, err
		}
		if arg.Name == "" {
			continue
		}
		if _, duplicate := named[arg.Name]; duplicate {
			return "", nil, fmt.Errorf("sqlcompat: duplicate argument %q", arg.Name)
		}
		named[arg.Name] = i
	}
	if len(args) == 0 && len(p.placeholders) == 0 {
		return p.sql, defaults, nil
	}

	opts := slices.Clone(defaults)
	bound := make(map[string]ckom.TypeInfo)
	used := make([]bool, len(args))
	var sql strings.Builder
	end, listIndex, arrayIndex := 0, 0, 0
	for i := 0; i < len(p.placeholders); {
		if listIndex < len(p.inLists) && p.inLists[listIndex].first == i {
			list := p.inLists[listIndex]
			listIndex++
			if values, typ := p.arrayBinding(list, args, named, used); typ.Valid() {
				var name string
				for {
					name = "cksql_in" + strconv.Itoa(arrayIndex)
					arrayIndex++
					if _, exists := named[name]; !exists && !p.explicit[name].Valid() {
						break
					}
				}
				opts = append(opts, ckom.WithTypedExecParam(name, typ, values))
				sql.WriteString(p.sql[end:list.start])
				if wordByte(p.sql[list.start-1]) {
					sql.WriteByte(' ')
				}
				writePlaceholder(&sql, name, typ)
				end, i = list.end, list.last
				continue
			}
		}
		token := p.placeholders[i]
		i++
		index, err := argumentIndex(token, args, named)
		if err != nil {
			return "", nil, err
		}
		name := token.name
		if name == "" {
			name = "cksql_p" + strconv.Itoa(token.position)
		}
		typ, ok := bound[name]
		if !ok {
			typ = p.explicit[name]
			if !typ.Valid() {
				if args[index].Value == nil {
					typ = ckom.Nullable(ckom.String()).TypeInfo()
				} else {
					typ, ok = ckom.ExprTypeInfo(ckom.ParamAny(args[index].Value))
					if !ok {
						return "", nil, fmt.Errorf("%w: cannot infer type for parameter %q", ErrUnsupportedValue, name)
					}
				}
			}
			opts = append(opts, ckom.WithTypedExecParam(name, typ, args[index].Value))
			bound[name] = typ
		}
		used[index] = true
		sql.WriteString(p.sql[end:token.start])
		if token.native {
			sql.WriteString(p.sql[token.start:token.end])
		} else {
			writePlaceholder(&sql, name, typ)
		}
		end = token.end
	}
	for i, ok := range used {
		if !ok {
			if args[i].Name != "" {
				return "", nil, fmt.Errorf("sqlcompat: unused argument %q", args[i].Name)
			}
			return "", nil, fmt.Errorf("sqlcompat: unused positional argument %d", i+1)
		}
	}
	sql.WriteString(p.sql[end:])
	return sql.String(), opts, nil
}

func argumentIndex(token placeholder, args []driver.NamedValue, named map[string]int) (int, error) {
	if token.name != "" {
		if index, ok := named[token.name]; ok {
			return index, nil
		}
		return 0, fmt.Errorf("sqlcompat: missing argument %q", token.name)
	}
	index := token.position - 1
	if index >= len(args) || args[index].Name != "" {
		return 0, fmt.Errorf("sqlcompat: missing positional argument %d", token.position)
	}
	return index, nil
}

func (p statement) arrayBinding(list inList, args []driver.NamedValue, named map[string]int, used []bool) ([]any, ckom.TypeInfo) {
	count := list.last - list.first
	if count > 1<<20 { // Match the parameter encoder's collection limit.
		return nil, ckom.TypeInfo{}
	}
	values := make([]any, count)
	indices := make([]int, count)
	var elem ckom.TypeInfo
	for i, token := range p.placeholders[list.first:list.last] {
		index, err := argumentIndex(token, args, named)
		if err != nil || p.explicit[token.name].Valid() {
			return nil, ckom.TypeInfo{}
		}
		value := args[index].Value
		if b, ok := value.([]byte); value == nil || ok && b == nil {
			return nil, ckom.TypeInfo{}
		}
		typ, ok := ckom.ExprTypeInfo(ckom.ParamAny(value))
		if !ok || !scalarInType(typ) || i != 0 && !typ.Equal(elem) {
			return nil, ckom.TypeInfo{}
		}
		elem, values[i], indices[i] = typ, value, index
	}
	typ, err := ckom.ParseTypeInfo("Array(" + elem.String() + ")")
	if err != nil {
		return nil, ckom.TypeInfo{}
	}
	for _, index := range indices {
		used[index] = true
	}
	return values, typ
}

func scalarInType(typ ckom.TypeInfo) bool {
	if typ.IsNullable() {
		return false
	}
	switch typ.Kind() {
	case "Bool", "String", "UUID", "IPv4", "IPv6", "Date", "Date32", "DateTime", "DateTime64", "Time", "Time64":
		return true
	default:
		return typ.IsNumeric()
	}
}

func writePlaceholder(sql *strings.Builder, name string, typ ckom.TypeInfo) {
	sql.WriteByte('{')
	sql.WriteString(name)
	sql.WriteByte(':')
	sql.WriteString(typ.String())
	sql.WriteByte('}')
}
