package stdsql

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

	"github.com/ecospec/go-ckom/ckexec/internal/sqlscan"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/query"
)

var (
	byteSliceType = reflect.TypeFor[[]byte]()
	cktypePkgPath = reflect.TypeFor[cktype.Decimal]().PkgPath()
)

func checkNamedValue(nv *driver.NamedValue) error {
	if nv.Name != "" {
		if err := validateParamName(nv.Name); err != nil {
			return err
		}
	}
	v, err := normalizeParameterValue(nv.Value)
	if err != nil {
		return err
	}
	nv.Value = v
	return nil
}

func normalizeParameterValue(value any) (any, error) {
	var valuer driver.Valuer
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
		case typedParamVal:
			return value, nil
		case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64,
			float32, float64, string, []byte, time.Time, netip.Addr, cktype.Decimal,
			cktype.UUID, cktype.Date, cktype.Date32, cktype.DateTime64, cktype.Ticks64,
			cktype.Time, cktype.Time64, cktype.Int128, cktype.UInt128, cktype.Int256, cktype.UInt256,
			cktype.BFloat16, cktype.JSONDoc, cktype.Dynamic, cktype.Variant:
			return value, nil
		case sql.Out:
			return nil, fmt.Errorf("%w: sql.Out", ErrUnsupportedValue)
		}

		if o, ok := value.(interface {
			State() cktype.OptionState
			AnyValue() (any, bool)
		}); ok {
			switch o.State() {
			case cktype.NullState:
				return nil, nil
			case cktype.Present:
				inner, _ := o.AnyValue()
				value = inner
				valuer = nil
				continue
			default:
				return nil, fmt.Errorf("%w: unset cktype.Option", ErrUnsupportedValue)
			}
		}
		if n, ok := value.(interface {
			IsNull() bool
			AnyValue() (any, bool)
		}); ok {
			if n.IsNull() {
				return nil, nil
			}
			inner, _ := n.AnyValue()
			value = inner
			valuer = nil
			continue
		}

		if valuer == nil {
			valuer, _ = value.(driver.Valuer)
		}
		if valuer == nil {
			if sv, ok := value.(interface{ SQLValue() (any, error) }); ok {
				out, err := sv.SQLValue()
				if err != nil {
					return nil, fmt.Errorf("%w: SQLValue %T: %w", ErrUnsupportedValue, value, suppressBadConn(err))
				}
				return out, nil
			}
		}
		if valuer != nil {
			out, err := valuer.Value()
			if err != nil {
				return nil, fmt.Errorf("%w: Valuer %T: %w", ErrUnsupportedValue, value, suppressBadConn(err))
			}
			return out, nil
		}
		switch v.Kind() {
		case reflect.Bool, reflect.String, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64:
			return value, nil
		case reflect.Slice:
			if v.Type() == byteSliceType {
				return v.Bytes(), nil
			}
			if v.Type().Elem().Kind() == reflect.Uint8 {
				return v.Bytes(), nil
			}
			if _, ok := inferSliceTypeDesc(v); ok {
				return value, nil
			}
			return nil, fmt.Errorf("%w: %T", ErrUnsupportedValue, value)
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

type parsedStatement struct {
	sql           string
	placeholders  []placeholder
	explicit      map[string]chtype.TypeDesc
	hasWithTotals bool
}

func parseStatement(sqlText string) (parsedStatement, error) {
	if strings.ContainsRune(sqlText, 0) || !utf8.ValidString(sqlText) {
		return parsedStatement{}, fmt.Errorf("stdsql: SQL must be valid UTF-8 without NUL bytes")
	}
	clean, err := sqllex.ValidateSingleStatement(sqlText)
	if err != nil {
		return parsedStatement{}, fmt.Errorf("stdsql: %w", err)
	}
	p := parsedStatement{
		sql:           clean,
		hasWithTotals: sqlscan.HasTopLevelWithTotals(clean),
	}
	var named, positional bool
	var questions int

	for i := 0; i < len(clean); {
		s := clean[i:]
		if n := sqlscan.SkipTrivia(s); n != 0 {
			i += n
			continue
		}
		if n := sqlscan.OpaqueToken(s); n != 0 {
			i += n
			continue
		}
		tok := placeholder{start: i}
		switch s[0] {
		case '?':
			questions++
			tok.position = questions
			i++
		case '$':
			end := sqlscan.WordEnd(s, 1)
			pos, err := strconv.Atoi(s[1:end])
			if err != nil || pos < 1 || s[1] == '0' {
				return parsedStatement{}, fmt.Errorf("stdsql: invalid numbered placeholder")
			}
			tok.position = pos
			i += end
		case '@':
			end := sqlscan.WordEnd(s, 1)
			tok.name = s[1:end]
			if err := validateParamName(tok.name); err != nil {
				return parsedStatement{}, err
			}
			i += end
		case '{':
			name, td, end, err := parseNativePlaceholder(s)
			if err != nil {
				return parsedStatement{}, err
			}
			if prev, ok := p.explicit[name]; ok && !prev.Equal(td) {
				return parsedStatement{}, fmt.Errorf("stdsql: conflicting types for parameter %q", name)
			}
			if p.explicit == nil {
				p.explicit = make(map[string]chtype.TypeDesc)
			}
			p.explicit[name] = td
			tok.name = name
			tok.native = true
			i += end
		default:
			if sqlscan.WordByte(s[0]) {
				i += sqlscan.WordEnd(s, 1)
			} else {
				i++
			}
			continue
		}
		named = named || tok.name != ""
		positional = positional || tok.position != 0
		if named && positional {
			return parsedStatement{}, fmt.Errorf("stdsql: cannot mix positional and named placeholders")
		}
		tok.end = i
		p.placeholders = append(p.placeholders, tok)
	}
	return p, nil
}

func (p parsedStatement) buildPlan(args []driver.NamedValue) (query.CompiledPlan, error) {
	named := make(map[string]int)
	args = slices.Clone(args)
	for i := range args {
		if err := checkNamedValue(&args[i]); err != nil {
			return query.CompiledPlan{}, err
		}
		if args[i].Name == "" {
			continue
		}
		if _, dup := named[args[i].Name]; dup {
			return query.CompiledPlan{}, fmt.Errorf("stdsql: duplicate argument %q", args[i].Name)
		}
		named[args[i].Name] = i
	}
	if len(args) == 0 && len(p.placeholders) == 0 {
		var caps query.DriverCapabilities
		if p.hasWithTotals {
			caps |= query.CapTotals
		}
		return query.CompiledPlan{
			Statement:    p.sql,
			RequiredCaps: caps,
			WithTotals:   p.hasWithTotals,
		}, nil
	}

	bound := make(map[string]chtype.TypeDesc)
	used := make([]bool, len(args))
	var ordered []query.BoundParam
	var sqlBuf strings.Builder
	end := 0

	for _, tok := range p.placeholders {
		idx, err := resolveArgIndex(tok, args, named)
		if err != nil {
			return query.CompiledPlan{}, err
		}
		name := tok.name
		if name == "" {
			name = "ckp_" + strconv.Itoa(tok.position)
		}
		td, exists := bound[name]
		if !exists {
			td = p.explicit[name]
			if !td.Valid() {
				var ok bool
				td, ok = inferParamTypeDesc(args[idx].Value)
				if !ok {
					return query.CompiledPlan{}, fmt.Errorf("%w: cannot infer ClickHouse type for parameter %q (%T)", ErrUnsupportedValue, name, args[idx].Value)
				}
			}
			val := args[idx].Value
			if tp, ok := val.(typedParamVal); ok {
				val = tp.val
			}
			rebound, err := chtype.RebindParameterType(td, val)
			if err == nil {
				td = rebound
			}
			httpText, err := chtype.FormatHTTPParam(td, val)
			if err != nil {
				return query.CompiledPlan{}, fmt.Errorf("stdsql: parameter %q: %w", name, err)
			}
			nativeText, err := chtype.FormatNativeParam(td, val)
			if err != nil {
				return query.CompiledPlan{}, fmt.Errorf("stdsql: parameter %q: %w", name, err)
			}
			ordered = append(ordered, query.BoundParam{
				Name:       name,
				Ordinal:    len(ordered) + 1,
				Type:       td,
				TypeSQL:    td.Format(),
				Value:      val,
				HTTPText:   httpText,
				NativeText: nativeText,
			})
			bound[name] = td
		}
		used[idx] = true
		sqlBuf.WriteString(p.sql[end:tok.start])
		if tok.native {
			sqlBuf.WriteString(p.sql[tok.start:tok.end])
		} else {
			sqlBuf.WriteByte('{')
			sqlBuf.WriteString(name)
			sqlBuf.WriteByte(':')
			sqlBuf.WriteString(td.Format())
			sqlBuf.WriteByte('}')
		}
		end = tok.end
	}
	for i, ok := range used {
		if !ok {
			if args[i].Name != "" {
				return query.CompiledPlan{}, fmt.Errorf("stdsql: unused argument %q", args[i].Name)
			}
			return query.CompiledPlan{}, fmt.Errorf("stdsql: unused positional argument %d", i+1)
		}
	}
	sqlBuf.WriteString(p.sql[end:])
	var caps query.DriverCapabilities
	if len(ordered) > 0 {
		caps |= query.CapNativeParams
	}
	if p.hasWithTotals {
		caps |= query.CapTotals
	}
	return query.CompiledPlan{
		Statement:     sqlBuf.String(),
		OrderedParams: ordered,
		RequiredCaps:  caps,
		WithTotals:    p.hasWithTotals,
	}, nil
}

func (p parsedStatement) extractRowValues(args []driver.NamedValue) ([]any, error) {
	named := make(map[string]int)
	args = slices.Clone(args)
	for i := range args {
		if err := checkNamedValue(&args[i]); err != nil {
			return nil, err
		}
		if args[i].Name != "" {
			if _, dup := named[args[i].Name]; dup {
				return nil, fmt.Errorf("stdsql: duplicate argument %q", args[i].Name)
			}
			named[args[i].Name] = i
		}
	}
	used := make([]bool, len(args))
	row := make([]any, len(p.placeholders))
	for i, tok := range p.placeholders {
		idx, err := resolveArgIndex(tok, args, named)
		if err != nil {
			return nil, err
		}
		used[idx] = true
		row[i] = args[idx].Value
	}
	for i, ok := range used {
		if !ok {
			return nil, fmt.Errorf("stdsql: unused argument at index %d", i+1)
		}
	}
	return row, nil
}

func resolveArgIndex(tok placeholder, args []driver.NamedValue, named map[string]int) (int, error) {
	if tok.name != "" {
		if idx, ok := named[tok.name]; ok {
			return idx, nil
		}
		return 0, fmt.Errorf("stdsql: missing argument %q", tok.name)
	}
	idx := tok.position - 1
	if idx < 0 || idx >= len(args) || args[idx].Name != "" {
		return 0, fmt.Errorf("stdsql: missing positional argument %d", tok.position)
	}
	return idx, nil
}

func inferParamTypeDesc(val any) (chtype.TypeDesc, bool) {
	if tp, ok := val.(typedParamVal); ok {
		if tp.desc.Valid() {
			return tp.desc, true
		}
		val = tp.val
	}
	if val == nil {
		return chtype.MustParse("Nullable(String)"), true
	}
	switch v := val.(type) {
	case bool:
		return chtype.MustParse("Bool"), true
	case int8:
		return chtype.MustParse("Int8"), true
	case int16:
		return chtype.MustParse("Int16"), true
	case int32:
		return chtype.MustParse("Int32"), true
	case int, int64:
		return chtype.MustParse("Int64"), true
	case uint8:
		return chtype.MustParse("UInt8"), true
	case uint16:
		return chtype.MustParse("UInt16"), true
	case uint32:
		return chtype.MustParse("UInt32"), true
	case uint, uint64:
		return chtype.MustParse("UInt64"), true
	case float32:
		return chtype.MustParse("Float32"), true
	case float64:
		return chtype.MustParse("Float64"), true
	case string, []byte:
		return chtype.MustParse("String"), true
	case time.Time:
		return chtype.MustParse("DateTime64(9, 'UTC')"), true
	case cktype.Date:
		return chtype.MustParse("Date"), true
	case cktype.Date32:
		return chtype.MustParse("Date32"), true
	case cktype.DateTime64:
		return chtype.MustParse(fmt.Sprintf("DateTime64(%d, 'UTC')", v.Precision())), true
	case cktype.Ticks64:
		return chtype.MustParse(fmt.Sprintf("DateTime64(%d, 'UTC')", v.Precision)), true
	case cktype.Time:
		return chtype.MustParse("Time"), true
	case cktype.Time64:
		return chtype.MustParse(fmt.Sprintf("Time64(%d)", v.Precision())), true
	case cktype.UUID:
		return chtype.MustParse("UUID"), true
	case cktype.Decimal:
		return chtype.MustParse(fmt.Sprintf("Decimal(38, %d)", v.Scale())), true
	case cktype.Int128:
		return chtype.MustParse("Int128"), true
	case cktype.UInt128:
		return chtype.MustParse("UInt128"), true
	case cktype.Int256:
		return chtype.MustParse("Int256"), true
	case cktype.UInt256:
		return chtype.MustParse("UInt256"), true
	case cktype.BFloat16:
		return chtype.MustParse("BFloat16"), true
	case cktype.JSONDoc:
		return chtype.MustParse("JSON"), true
	case cktype.Dynamic:
		return chtype.MustParse("Dynamic"), true
	case netip.Addr:
		if v.Is4() {
			return chtype.MustParse("IPv4"), true
		}
		return chtype.MustParse("IPv6"), true
	default:
		rv := reflect.ValueOf(val)
		if rv.IsValid() && rv.Kind() == reflect.Slice && rv.Type() != byteSliceType {
			return inferSliceTypeDesc(rv)
		}
		return chtype.TypeDesc{}, false
	}
}

func inferSliceTypeDesc(v reflect.Value) (chtype.TypeDesc, bool) {
	if !v.IsValid() || v.Kind() != reflect.Slice {
		return chtype.TypeDesc{}, false
	}
	elemT := v.Type().Elem()
	var elemDesc chtype.TypeDesc
	var ok bool

	switch elemT {
	case reflect.TypeFor[cktype.Decimal]():
		var maxScale int32
		for i := range v.Len() {
			if sc := v.Index(i).Interface().(cktype.Decimal).Scale(); sc > maxScale {
				maxScale = sc
			}
		}
		elemDesc = chtype.MustParse(fmt.Sprintf("Decimal(38, %d)", maxScale))
		ok = true
	case reflect.TypeFor[cktype.DateTime64]():
		prec := uint8(3)
		for i := range v.Len() {
			if p := v.Index(i).Interface().(cktype.DateTime64).Precision(); i == 0 || p > prec {
				prec = p
			}
		}
		elemDesc = chtype.MustParse(fmt.Sprintf("DateTime64(%d, 'UTC')", prec))
		ok = true
	case reflect.TypeFor[cktype.Ticks64]():
		prec := uint8(3)
		for i := range v.Len() {
			if p := v.Index(i).Interface().(cktype.Ticks64).Precision; i == 0 || p > prec {
				prec = p
			}
		}
		elemDesc = chtype.MustParse(fmt.Sprintf("DateTime64(%d, 'UTC')", prec))
		ok = true
	case reflect.TypeFor[cktype.Time64]():
		prec := uint8(3)
		for i := range v.Len() {
			if p := v.Index(i).Interface().(cktype.Time64).Precision(); i == 0 || p > prec {
				prec = p
			}
		}
		elemDesc = chtype.MustParse(fmt.Sprintf("Time64(%d)", prec))
		ok = true
	case reflect.TypeFor[netip.Addr]():
		if v.Len() > 0 {
			allV4 := true
			for i := range v.Len() {
				addr := v.Index(i).Interface().(netip.Addr)
				if !addr.Is4() {
					allV4 = false
					break
				}
			}
			if allV4 {
				elemDesc = chtype.MustParse("IPv4")
			} else {
				elemDesc = chtype.MustParse("IPv6")
			}
		} else {
			elemDesc = chtype.MustParse("IPv6")
		}
		ok = true
	default:
		elemDesc, ok = inferReflectTypeDesc(elemT, v)
	}
	if !ok {
		return chtype.TypeDesc{}, false
	}
	td, err := chtype.Parse("Array(" + elemDesc.Format() + ")")
	if err != nil {
		return chtype.TypeDesc{}, false
	}
	return td, true
}

func inferReflectTypeDesc(t reflect.Type, sliceSample reflect.Value) (chtype.TypeDesc, bool) {
	if t == nil {
		return chtype.TypeDesc{}, false
	}
	if t == byteSliceType {
		return chtype.MustParse("String"), true
	}
	if t.Kind() == reflect.Pointer {
		inner, ok := inferReflectTypeDesc(t.Elem(), reflect.Value{})
		if !ok {
			return chtype.TypeDesc{}, false
		}
		if chtype.IsNullable(inner) {
			return inner, true
		}
		td, err := chtype.Parse("Nullable(" + inner.Format() + ")")
		return td, err == nil
	}
	if t.Kind() == reflect.Struct && t.PkgPath() == cktypePkgPath {
		switch {
		case strings.HasPrefix(t.Name(), "Nullable[") && t.NumField() == 2 && t.Field(0).Name == "Val":
			inner, ok := inferReflectTypeDesc(t.Field(0).Type, reflect.Value{})
			if !ok {
				return chtype.TypeDesc{}, false
			}
			if chtype.IsNullable(inner) {
				return inner, true
			}
			td, err := chtype.Parse("Nullable(" + inner.Format() + ")")
			return td, err == nil
		case strings.HasPrefix(t.Name(), "Option[") && t.NumField() == 2 && t.Field(1).Name == "value":
			inner, ok := inferReflectTypeDesc(t.Field(1).Type, reflect.Value{})
			if !ok {
				return chtype.TypeDesc{}, false
			}
			if chtype.IsNullable(inner) {
				return inner, true
			}
			td, err := chtype.Parse("Nullable(" + inner.Format() + ")")
			return td, err == nil
		}
	}
	if t.Kind() == reflect.Slice {
		if sliceSample.IsValid() && sliceSample.Len() > 0 {
			for i := range sliceSample.Len() {
				elem := sliceSample.Index(i)
				if elem.Kind() == reflect.Slice && elem.Len() > 0 {
					return inferSliceTypeDesc(elem)
				}
			}
		}
		return inferSliceTypeDesc(reflect.MakeSlice(t, 0, 0))
	}
	if zeroDesc, ok := inferParamTypeDesc(reflect.Zero(t).Interface()); ok {
		return zeroDesc, true
	}
	return chtype.TypeDesc{}, false
}

func parseNativePlaceholder(s string) (string, chtype.TypeDesc, int, error) {
	namePart := strings.TrimLeftFunc(s[1:], unicode.IsSpace)
	name := namePart[:sqlscan.WordEnd(namePart, 0)]
	if err := validateParamName(name); err != nil {
		return "", chtype.TypeDesc{}, 0, err
	}
	colon := strings.TrimLeftFunc(namePart[len(name):], unicode.IsSpace)
	if strings.HasPrefix(colon, ":") {
		typePart := colon[1:]
		for i := 0; i < len(typePart); {
			switch typePart[i] {
			case '\'', '"', '`':
				i += sqlscan.QuotedEnd(typePart[i:])
			case '}':
				td, err := chtype.Parse(strings.TrimSpace(typePart[:i]))
				if err != nil {
					return "", chtype.TypeDesc{}, 0, fmt.Errorf("stdsql: parameter %q: %w", name, err)
				}
				return name, td, len(s) - len(typePart) + i + 1, nil
			default:
				i++
			}
		}
	}
	return "", chtype.TypeDesc{}, 0, fmt.Errorf("stdsql: malformed typed placeholder %q", name)
}

func validateParamName(name string) error {
	if name == "" || len(name) > 100 || (name[0] >= '0' && name[0] <= '9') || sqlscan.WordEnd(name, 0) != len(name) {
		return fmt.Errorf("stdsql: invalid parameter name %q", name)
	}
	return nil
}
