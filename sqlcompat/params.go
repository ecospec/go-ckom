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

type statement struct {
	sql          string
	placeholders []placeholder
	explicit     map[string]ckom.TypeInfo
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
	var questions int
	for i := 0; i < len(query); {
		s := query[i:]
		if n := opaqueToken(s); n != 0 {
			i += n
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
				i += wordEnd(s, 1)
				for i < len(query) && query[i] == '$' {
					i += wordEnd(query[i:], 1)
				}
			} else {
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
	}
	return p, nil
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
		if i := strings.IndexAny(s, "\r\n"); i >= 0 {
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
	values := make([]any, len(args))
	for i, arg := range args {
		if err := checkNamedValue(&arg); err != nil {
			return "", nil, err
		}
		values[i] = arg.Value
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
	end := 0
	for _, token := range p.placeholders {
		name := token.name
		index := token.position - 1
		if name != "" {
			var ok bool
			index, ok = named[name]
			if !ok {
				return "", nil, fmt.Errorf("sqlcompat: missing argument %q", name)
			}
		} else {
			if index >= len(args) || args[index].Name != "" {
				return "", nil, fmt.Errorf("sqlcompat: missing positional argument %d", token.position)
			}
			name = "cksql_p" + strconv.Itoa(token.position)
		}
		typ, ok := bound[name]
		if !ok {
			typ = p.explicit[name]
			if !typ.Valid() {
				if values[index] == nil {
					typ = ckom.Nullable(ckom.String()).TypeInfo()
				} else {
					typ, ok = ckom.ExprTypeInfo(ckom.ParamAny(values[index]))
					if !ok {
						return "", nil, fmt.Errorf("%w: cannot infer type for parameter %q", ErrUnsupportedValue, name)
					}
				}
			}
			opts = append(opts, ckom.WithTypedExecParam(name, typ, values[index]))
			bound[name] = typ
		}
		used[index] = true
		sql.WriteString(p.sql[end:token.start])
		if token.native {
			sql.WriteString(p.sql[token.start:token.end])
		} else {
			sql.WriteByte('{')
			sql.WriteString(name)
			sql.WriteByte(':')
			sql.WriteString(typ.String())
			sql.WriteByte('}')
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
