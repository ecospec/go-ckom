package stdsql

import (
	"cmp"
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

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
	"github.com/ecospec/go-ckom/query"
)

var (
	cktypePkgPath              = reflect.TypeFor[cktype.Decimal]().PkgPath()
	tdNullableString, tdString = chtype.MustParse("Nullable(String)"), chtype.MustParse("String")
	tdIPv4, tdIPv6             = chtype.MustParse("IPv4"), chtype.MustParse("IPv6")
	tdInt64, tdUInt64          = chtype.MustParse("Int64"), chtype.MustParse("UInt64")
	staticParamDescs           = map[reflect.Type]chtype.TypeDesc{
		reflect.TypeFor[bool](): chtype.MustParse("Bool"), reflect.TypeFor[int8](): chtype.MustParse("Int8"), reflect.TypeFor[int16](): chtype.MustParse("Int16"),
		reflect.TypeFor[int32](): chtype.MustParse("Int32"), reflect.TypeFor[int](): tdInt64, reflect.TypeFor[int64](): tdInt64,
		reflect.TypeFor[uint8](): chtype.MustParse("UInt8"), reflect.TypeFor[uint16](): chtype.MustParse("UInt16"), reflect.TypeFor[uint32](): chtype.MustParse("UInt32"),
		reflect.TypeFor[uint](): tdUInt64, reflect.TypeFor[uint64](): tdUInt64, reflect.TypeFor[float32](): chtype.MustParse("Float32"),
		reflect.TypeFor[float64](): chtype.MustParse("Float64"), reflect.TypeFor[string](): tdString, reflect.TypeFor[[]byte](): tdString,
		reflect.TypeFor[time.Time](): chtype.MustParse("DateTime64(9, 'UTC')"), reflect.TypeFor[cktype.Date](): chtype.MustParse("Date"), reflect.TypeFor[cktype.Date32](): chtype.MustParse("Date32"),
		reflect.TypeFor[cktype.Time](): chtype.MustParse("Time"), reflect.TypeFor[cktype.UUID](): chtype.MustParse("UUID"), reflect.TypeFor[cktype.Int128](): chtype.MustParse("Int128"),
		reflect.TypeFor[cktype.UInt128](): chtype.MustParse("UInt128"), reflect.TypeFor[cktype.Int256](): chtype.MustParse("Int256"), reflect.TypeFor[cktype.UInt256](): chtype.MustParse("UInt256"),
		reflect.TypeFor[cktype.BFloat16](): chtype.MustParse("BFloat16"), reflect.TypeFor[cktype.JSONDoc](): chtype.MustParse("JSON"), reflect.TypeFor[cktype.Dynamic](): chtype.MustParse("Dynamic"),
	}
)

func checkNamedValue(nv *driver.NamedValue) error {
	if nv.Name != "" {
		if err := sqllex.ValidateQueryParamKey(nv.Name); err != nil {
			return fmt.Errorf("stdsql: %w", err)
		}
	}
	v, err := normalizeParameterValue(nv.Value)
	if err == nil {
		nv.Value = v
	}
	return err
}
func unwrapWrapper(val any, rejectUnset bool) (any, bool, error) {
	if o, ok := val.(interface{ State() cktype.OptionState }); ok && rejectUnset && o.State() == cktype.Unset {
		return nil, true, fmt.Errorf("%w: unset cktype.Option", ErrUnsupportedValue)
	}
	if av, ok := val.(interface{ AnyValue() (any, bool) }); ok {
		inner, _ := av.AnyValue()
		return inner, true, nil
	}
	return val, false, nil
}
func evalValuer(val any, cached driver.Valuer) (any, bool, bool, error) {
	if cached == nil {
		cached, _ = val.(driver.Valuer)
	}
	if cached != nil {
		out, err := cached.Value()
		return out, false, true, err
	}
	if sv, ok := val.(interface{ SQLValue() (any, error) }); ok {
		out, err := sv.SQLValue()
		return out, true, true, err
	}
	return nil, false, false, nil
}
func wrapType(prefix string, td chtype.TypeDesc) (chtype.TypeDesc, bool) {
	out, err := chtype.Parse(prefix + "(" + td.Format() + ")")
	return out, err == nil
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
		if _, ok := staticParamDescs[v.Type()]; ok {
			return value, nil
		}
		switch value.(type) {
		case typedParamVal, netip.Addr, cktype.Decimal, cktype.DateTime64, cktype.Ticks64, cktype.Time64, cktype.Variant:
			return value, nil
		}
		if inner, unwrapped, err := unwrapWrapper(value, true); unwrapped {
			if err != nil || inner == nil {
				return nil, err
			}
			value, valuer = inner, nil
			continue
		}
		if out, _, ok, err := evalValuer(value, valuer); ok {
			if err != nil {
				return nil, fmt.Errorf("%w: %T: %w", ErrUnsupportedValue, value, suppressBadConn(err))
			}
			return out, nil
		}
		if k := v.Kind(); k == reflect.Bool || k == reflect.String || (k >= reflect.Int && k <= reflect.Float64 && k != reflect.Uintptr) {
			return value, nil
		} else if k == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8 {
			return v.Bytes(), nil
		} else if k == reflect.Slice {
			if _, ok := inferType(v.Type(), v); ok {
				return value, nil
			}
		}
		return nil, fmt.Errorf("%w: %T", ErrUnsupportedValue, value)
	}
	return nil, fmt.Errorf("%w: excessive value indirection", ErrUnsupportedValue)
}

type placeholder struct {
	start, end, position int
	name                 string
	native               bool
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
	p := parsedStatement{sql: clean, hasWithTotals: sqllex.HasTopLevelWithTotals(clean)}
	named, positional, questions := false, false, 0
	for i := 0; i < len(clean); {
		s := clean[i:]
		if n := cmp.Or(sqllex.SkipTrivia(s), sqllex.OpaqueToken(s)); n != 0 {
			i += n
			continue
		}
		tok := placeholder{start: i}
		switch s[0] {
		case '?':
			questions++
			tok.position, i = questions, i+1
		case '$', '@':
			end := sqllex.WordEnd(s, 1)
			if s[0] == '$' {
				pos, err := strconv.Atoi(s[1:end])
				if err != nil || pos < 1 || s[1] == '0' {
					return parsedStatement{}, fmt.Errorf("stdsql: invalid numbered placeholder")
				}
				tok.position = pos
			} else if tok.name = s[1:end]; sqllex.ValidateQueryParamKey(tok.name) != nil {
				return parsedStatement{}, fmt.Errorf("stdsql: invalid parameter name %q", tok.name)
			}
			i += end
		case '{':
			name, td, end, err := parseNativePlaceholder(s)
			if err != nil {
				return parsedStatement{}, err
			}
			if p.explicit == nil {
				p.explicit = map[string]chtype.TypeDesc{}
			} else if prev, ok := p.explicit[name]; ok && !prev.Equal(td) {
				return parsedStatement{}, fmt.Errorf("stdsql: conflicting types for parameter %q", name)
			}
			p.explicit[name], tok.name, tok.native, i = td, name, true, i+end
		default:
			i += max(sqllex.WordEnd(s, 0), 1)
			continue
		}
		if named, positional = named || tok.name != "", positional || tok.position != 0; named && positional {
			return parsedStatement{}, fmt.Errorf("stdsql: cannot mix positional and named placeholders")
		}
		tok.end = i
		p.placeholders = append(p.placeholders, tok)
	}
	return p, nil
}
func (p parsedStatement) resolvePlaceholders(rawArgs []driver.NamedValue) ([]driver.NamedValue, []int, error) {
	named, args := make(map[string]int), slices.Clone(rawArgs)
	for i := range args {
		if err := checkNamedValue(&args[i]); err != nil {
			return nil, nil, err
		}
		if nm := args[i].Name; nm != "" {
			if _, dup := named[nm]; dup {
				return nil, nil, fmt.Errorf("stdsql: duplicate argument %q", nm)
			}
			named[nm] = i
		}
	}
	used, indices := make([]bool, len(args)), make([]int, len(p.placeholders))
	for i, tok := range p.placeholders {
		idx, ok := tok.position-1, tok.position >= 1 && tok.position <= len(args) && args[tok.position-1].Name == ""
		if tok.name != "" {
			idx, ok = named[tok.name]
		}
		if !ok {
			return nil, nil, fmt.Errorf("stdsql: missing argument %q/%d", tok.name, tok.position)
		}
		used[idx], indices[i] = true, idx
	}
	if i := slices.Index(used, false); i >= 0 {
		return nil, nil, fmt.Errorf("stdsql: unused argument %q/%d", args[i].Name, i+1)
	}
	return args, indices, nil
}
func (p parsedStatement) buildPlan(rawArgs []driver.NamedValue) (query.CompiledPlan, error) {
	args, indices, err := p.resolvePlaceholders(rawArgs)
	if err != nil {
		return query.CompiledPlan{}, err
	}
	var caps query.DriverCapabilities
	if p.hasWithTotals {
		caps |= query.CapTotals
	}
	if len(p.placeholders) == 0 {
		return query.CompiledPlan{Statement: p.sql, RequiredCaps: caps, WithTotals: p.hasWithTotals}, nil
	}
	bound, end, ordered := make(map[string]chtype.TypeDesc), 0, []query.BoundParam(nil)
	var sqlBuf strings.Builder
	for i, tok := range p.placeholders {
		idx, name := indices[i], cmp.Or(tok.name, "ckp_"+strconv.Itoa(tok.position))
		td, exists := bound[name]
		if !exists {
			if td = p.explicit[name]; !td.Valid() {
				var ok bool
				if td, ok = inferParamTypeDesc(args[idx].Value); !ok {
					return query.CompiledPlan{}, fmt.Errorf("%w: parameter %q (%T)", ErrUnsupportedValue, name, args[idx].Value)
				}
			}
			val := args[idx].Value
			if tp, ok := val.(typedParamVal); ok {
				val = tp.val
			}
			if rebound, err := chtype.RebindParameterType(td, val); err == nil {
				td = rebound
			}
			httpText, err := chtype.FormatHTTPParam(td, val)
			var nativeText string
			if err == nil {
				nativeText, err = chtype.FormatNativeParam(td, val)
			}
			if err != nil {
				return query.CompiledPlan{}, fmt.Errorf("stdsql: parameter %q: %w", name, err)
			}
			ordered = append(ordered, query.BoundParam{Name: name, Ordinal: len(ordered) + 1, Type: td, TypeSQL: td.Format(), Value: val, HTTPText: httpText, NativeText: nativeText})
			bound[name] = td
		}
		sqlBuf.WriteString(p.sql[end:tok.start])
		if tok.native {
			sqlBuf.WriteString(p.sql[tok.start:tok.end])
		} else {
			sqlBuf.WriteString("{" + name + ":" + td.Format() + "}")
		}
		end = tok.end
	}
	sqlBuf.WriteString(p.sql[end:])
	return query.CompiledPlan{Statement: sqlBuf.String(), OrderedParams: ordered, RequiredCaps: caps | query.CapNativeParams, WithTotals: p.hasWithTotals}, nil
}

func maxMetric[T any, N ~int32 | ~uint8](v reflect.Value, def N, fn func(T) N) N {
	if !v.IsValid() {
		return def
	}
	if s, ok := v.Interface().([]T); ok {
		for i, elem := range s {
			if cur := fn(elem); i == 0 || cur > def {
				def = cur
			}
		}
		return def
	}
	return fn(v.Interface().(T))
}
func inferParamTypeDesc(val any) (chtype.TypeDesc, bool) {
	if tp, ok := val.(typedParamVal); ok {
		if tp.desc.Valid() {
			return tp.desc, true
		}
		val = tp.val
	}
	if val == nil {
		return tdNullableString, true
	}
	rv := reflect.ValueOf(val)
	return inferType(rv.Type(), rv)
}
func inferType(t reflect.Type, sample reflect.Value) (chtype.TypeDesc, bool) {
	if td, ok := staticParamDescs[t]; ok {
		return td, true
	}
	switch t {
	case reflect.TypeFor[cktype.Decimal]():
		return chtype.MustParse(fmt.Sprintf("Decimal(38, %d)", maxMetric(sample, int32(0), cktype.Decimal.Scale))), true
	case reflect.TypeFor[cktype.DateTime64]():
		return chtype.MustParse(fmt.Sprintf("DateTime64(%d, 'UTC')", maxMetric(sample, uint8(3), cktype.DateTime64.Precision))), true
	case reflect.TypeFor[cktype.Ticks64]():
		return chtype.MustParse(fmt.Sprintf("DateTime64(%d, 'UTC')", maxMetric(sample, uint8(3), func(v cktype.Ticks64) uint8 { return v.Precision }))), true
	case reflect.TypeFor[cktype.Time64]():
		return chtype.MustParse(fmt.Sprintf("Time64(%d)", maxMetric(sample, uint8(3), cktype.Time64.Precision))), true
	case reflect.TypeFor[netip.Addr]():
		if sample.IsValid() && ((sample.Kind() != reflect.Slice && sample.Interface().(netip.Addr).Is4()) ||
			(sample.Kind() == reflect.Slice && sample.Len() > 0 && !slices.ContainsFunc(sample.Interface().([]netip.Addr), func(a netip.Addr) bool { return !a.Is4() }))) {
			return tdIPv4, true
		}
		return tdIPv6, true
	}
	if t.Kind() == reflect.Slice {
		elemT, sub := t.Elem(), sample
		if elemT.Kind() == reflect.Slice {
			sub = reflect.Value{}
			for i := 0; sample.IsValid() && i < sample.Len() && !sub.IsValid(); i++ {
				if e := sample.Index(i); e.Len() > 0 {
					sub = e
				}
			}
		}
		if elemDesc, ok := inferType(elemT, sub); ok {
			return wrapType("Array", elemDesc)
		}
		return chtype.TypeDesc{}, false
	}
	var nullElem reflect.Type
	if t.Kind() == reflect.Pointer {
		nullElem = t.Elem()
	} else if t.Kind() == reflect.Struct && t.PkgPath() == cktypePkgPath && t.NumField() == 2 {
		if n := t.Name(); strings.HasPrefix(n, "Nullable[") && t.Field(0).Name == "Val" {
			nullElem = t.Field(0).Type
		} else if strings.HasPrefix(n, "Option[") && t.Field(1).Name == "value" {
			nullElem = t.Field(1).Type
		}
	}
	if nullElem != nil {
		if inner, ok := inferType(nullElem, reflect.Value{}); !ok || chtype.IsNullable(inner) {
			return inner, ok
		} else {
			return wrapType("Nullable", inner)
		}
	}
	return chtype.TypeDesc{}, false
}
func parseNativePlaceholder(s string) (string, chtype.TypeDesc, int, error) {
	namePart := strings.TrimLeftFunc(s[1:], unicode.IsSpace)
	name := namePart[:sqllex.WordEnd(namePart, 0)]
	if err := sqllex.ValidateQueryParamKey(name); err != nil {
		return "", chtype.TypeDesc{}, 0, fmt.Errorf("stdsql: %w", err)
	}
	colon, ok := strings.CutPrefix(strings.TrimLeftFunc(namePart[len(name):], unicode.IsSpace), ":")
	for i := 0; ok && i < len(colon); {
		switch colon[i] {
		case '\'', '"', '`':
			i += sqllex.QuotedEnd(colon[i:])
		case '}':
			td, err := chtype.Parse(strings.TrimSpace(colon[:i]))
			if err != nil {
				return "", chtype.TypeDesc{}, 0, fmt.Errorf("stdsql: parameter %q: %w", name, err)
			}
			return name, td, len(s) - len(colon) + i + 1, nil
		default:
			i++
		}
	}
	return "", chtype.TypeDesc{}, 0, fmt.Errorf("stdsql: malformed typed placeholder %q", name)
}
