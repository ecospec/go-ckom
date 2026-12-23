package nativeblock

import (
	"cmp"
	"fmt"
	"math/bits"
	"slices"
	"strings"

	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/wire"
)

type (
	ColDecimal32  struct{ decimalColumn[int32] }
	ColDecimal64  struct{ decimalColumn[int64] }
	ColDecimal128 struct{ decimalColumn[cktype.Int128] }
	ColDecimal256 struct{ decimalColumn[cktype.Int256] }
)

type coefficient interface {
	int32 | int64 | cktype.Int128 | cktype.Int256
}
type decimalColumn[T coefficient] struct {
	values[T]
	Precision, Scale uint8
	decl             string
}

var decimalMaxPrec = [33]uint8{4: 9, 8: 18, 16: 38, 32: 76}

func (c *decimalColumn[T]) spec() cktype.DecimalSpec {
	return cktype.DecimalSpec{Precision: cmp.Or(c.Precision, decimalMaxPrec[fixedWidth[T]()]), Scale: c.Scale}
}
func (c *decimalColumn[T]) Type() string {
	if c.decl != "" {
		return c.decl
	}
	spec := c.spec()
	return fmt.Sprintf("Decimal(%d, %d)", spec.Precision, spec.Scale)
}
func (c *decimalColumn[T]) width() (int, error) {
	have, err := c.spec().ByteWidth()
	if err != nil {
		return 0, err
	}
	if want := fixedWidth[T](); have != want {
		return 0, fmt.Errorf("nativeblock: %s requires width %d", c.Type(), want)
	}
	return have, nil
}
func (c *decimalColumn[T]) DecimalAt(row int) (cktype.Decimal, error) {
	if _, err := c.width(); err != nil {
		return cktype.Decimal{}, err
	}
	spec := c.spec()
	if err := checkCoefficient(spec, c.Data[row:row+1]); err != nil {
		return cktype.Decimal{}, err
	}
	switch x := any(c.Data[row]).(type) {
	case int32:
		return spec.FromInt64(int64(x)), nil
	case int64:
		return spec.FromInt64(x), nil
	case cktype.Int128:
		return spec.FromInt128(x), nil
	default:
		var buf [32]byte
		raw, _ := x.(cktype.Int256).AppendBinary(buf[:0])
		d, _, err := spec.ReadBinary(raw)
		return d, err
	}
}

// Decimals materializes the entire decimal column in one validated pass.
func (c *decimalColumn[T]) Decimals() []cktype.Decimal {
	out := make([]cktype.Decimal, len(c.Data))
	if len(out) == 0 {
		return out
	}
	if _, err := c.width(); err != nil {
		return out
	}
	spec := c.spec()
	switch data := any(c.Data).(type) {
	case []int32:
		for i, v := range data {
			out[i] = spec.FromInt64(int64(v))
		}
	case []int64:
		for i, v := range data {
			out[i] = spec.FromInt64(v)
		}
	case []cktype.Int128:
		for i, v := range data {
			out[i] = spec.FromInt128(v)
		}
	case []cktype.Int256:
		var buf [32]byte
		for i, v := range data {
			raw, _ := v.AppendBinary(buf[:0])
			if d, _, err := spec.ReadBinary(raw); err == nil {
				out[i] = d
			}
		}
	}
	return out
}
func (c *decimalColumn[T]) RowAny(row int) any {
	if d, err := c.DecimalAt(row); err == nil {
		return d
	}
	return nil
}
func (c *decimalColumn[T]) AppendDecimal(src cktype.Decimal) error {
	if _, err := c.width(); err != nil {
		return err
	}
	return c.appendDecimal(c.spec(), src)
}
func appendIntDecimals[D int32 | int64](dst *[]D, spec cktype.DecimalSpec, src []cktype.Decimal) error {
	start := len(*dst)
	for _, v := range src {
		n, err := spec.Int64(v)
		if err != nil {
			*dst = (*dst)[:start]
			return err
		}
		*dst = append(*dst, D(n))
	}
	return nil
}
func (c *decimalColumn[T]) AppendDecimals(src []cktype.Decimal) error {
	if _, err := c.width(); err != nil {
		return err
	}
	start, spec := c.Rows(), c.spec()
	c.Data = slices.Grow(c.Data, len(src))
	switch dst := any(&c.Data).(type) {
	case *[]int32:
		return appendIntDecimals(dst, spec, src)
	case *[]int64:
		return appendIntDecimals(dst, spec, src)
	}
	for _, v := range src {
		if err := c.appendDecimal(spec, v); err != nil {
			c.truncate(start)
			return err
		}
	}
	return nil
}
func appendOneIntDecimal[D int32 | int64](dst *[]D, spec cktype.DecimalSpec, v cktype.Decimal) error {
	n, err := spec.Int64(v)
	if err == nil {
		*dst = append(*dst, D(n))
	}
	return err
}
func (c *decimalColumn[T]) appendDecimal(spec cktype.DecimalSpec, v cktype.Decimal) error {
	switch dst := any(&c.Data).(type) {
	case *[]int32:
		return appendOneIntDecimal(dst, spec, v)
	case *[]int64:
		return appendOneIntDecimal(dst, spec, v)
	}
	var buf [32]byte
	b, err := spec.AppendBinary(buf[:0], v)
	if err != nil {
		return err
	}
	switch dst := any(&c.Data).(type) {
	case *[]cktype.Int128:
		x, _, _ := cktype.ReadInt128Binary(b)
		*dst = append(*dst, x)
	case *[]cktype.Int256:
		x, _, _ := cktype.ReadInt256Binary(b)
		*dst = append(*dst, x)
	}
	return nil
}
func (c *decimalColumn[T]) AppendAny(v any) error {
	if _, err := c.width(); err != nil {
		return err
	}
	switch x := v.(type) {
	case cktype.Decimal:
		return c.appendDecimal(c.spec(), x)
	case T:
		if err := checkCoefficient(c.spec(), []T{x}); err != nil {
			return err
		}
		c.Data = append(c.Data, x)
		return nil
	}
	return badValue(c.Type(), v)
}

var decimalBounds = func() [77][2]cktype.Int256 {
	var bounds [77][2]cktype.Int256
	bounds[0] = [2]cktype.Int256{cktype.Int256FromInt64(-1), {1}}
	for p := 1; p < len(bounds); p++ {
		for side, prev := range bounds[p-1] {
			var carry uint64
			for i, limb := range prev {
				hi, lo := bits.Mul64(limb, 10)
				var ov uint64
				bounds[p][side][i], ov = bits.Add64(lo, carry, 0)
				carry = hi + ov
			}
		}
	}
	return bounds
}()

func checkCoefficient[T coefficient](spec cktype.DecimalSpec, data []T) error {
	bound := decimalBounds[spec.Precision]
	for _, v := range data {
		var ok bool
		switch n := any(v).(type) {
		case int32:
			ok = int64(n) > int64(bound[0][0]) && int64(n) < int64(bound[1][0])
		case int64:
			ok = n > int64(bound[0][0]) && n < int64(bound[1][0])
		case cktype.Int128:
			ok = n.Cmp(cktype.Int128{bound[0][0], bound[0][1]}) > 0 && n.Cmp(cktype.Int128{bound[1][0], bound[1][1]}) < 0
		case cktype.Int256:
			ok = n.Cmp(bound[0]) > 0 && n.Cmp(bound[1]) < 0
		}
		if !ok {
			return fmt.Errorf("cktype: coefficient exceeds Decimal(%d,%d)", spec.Precision, spec.Scale)
		}
	}
	return nil
}
func (c *decimalColumn[T]) validateEncode() error {
	if _, err := c.width(); err != nil {
		return err
	}
	return checkCoefficient(c.spec(), c.Data)
}
func (c *decimalColumn[T]) encode(w output) error {
	if err := c.validateEncode(); err != nil {
		return err
	}
	return writeFixed(w, c.Data)
}
func (c *decimalColumn[T]) DecodeColumn(r *wire.Reader, rows int) error {
	return c.decodeColumnMasked(r, rows, nil)
}
func (c *decimalColumn[T]) decodeColumnMasked(r *wire.Reader, rows int, nulls []byte) error {
	n, err := c.width()
	if err != nil {
		return err
	}
	if rows > 0 && !r.AllowsAllocation(n) {
		return wire.ErrSizeLimitExceeded
	}
	return readFixedMasked(&c.values, r, rows, nulls)
}

type ColEnum8 struct{ enumColumn[int8] }
type ColEnum16 struct{ enumColumn[int16] }

type enumColumn[T int8 | int16] struct {
	values[T]
	members []chtype.EnumMember
	labels  map[T]string
	codes   map[string]T
	decl    string
}

func (c *enumColumn[T]) Type() string {
	if c.decl != "" {
		return c.decl
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Enum%d(", fixedWidth[T]()*8)
	for i, m := range c.members {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%s = %d", chtype.QuoteTypeLiteral(m.Name), m.Value)
	}
	b.WriteByte(')')
	return b.String()
}
func (c *enumColumn[T]) setMembers(m []chtype.EnumMember) {
	c.members, c.codes, c.labels, c.decl = m, make(map[string]T, len(m)), make(map[T]string, len(m)), ""
	for _, e := range m {
		c.codes[e.Name], c.labels[T(e.Value)] = T(e.Value), e.Name
	}
	c.decl = c.Type()
}
func (c *enumColumn[T]) RowAny(row int) any    { return c.labels[c.Data[row]] }
func (c *enumColumn[T]) validateEncode() error { return c.check(c.Data) }
func (c *enumColumn[T]) DecodeColumn(r *wire.Reader, rows int) error {
	return c.decodeColumnMasked(r, rows, nil)
}
func (c *enumColumn[T]) appendDefault() error {
	if len(c.members) == 0 {
		return fmt.Errorf("nativeblock: enum has no members")
	}
	return c.AppendAny(T(c.members[0].Value))
}
func (c *enumColumn[T]) AppendAny(v any) error {
	var code T
	var ok bool
	switch x := v.(type) {
	case string:
		code, ok = c.codes[x]
	case T:
		code = x
		_, ok = c.labels[code]
	}
	if !ok {
		return badValue(c.Type(), v)
	}
	c.Data = append(c.Data, code)
	return nil
}
func (c *enumColumn[T]) check(data []T) error {
	for _, v := range data {
		if _, ok := c.labels[v]; !ok {
			return fmt.Errorf("nativeblock: unknown enum code %d", v)
		}
	}
	return nil
}
func (c *enumColumn[T]) encode(w output) error {
	if err := c.check(c.Data); err != nil {
		return err
	}
	return writeFixed(w, c.Data)
}
func (c *enumColumn[T]) decodeColumnMasked(r *wire.Reader, rows int, nulls []byte) error {
	idx := 0
	return readFixed(&c.values, r, rows, func(part []T) error {
		for i, v := range part {
			if nulls != nil && nulls[idx+i] != 0 {
				if len(c.members) > 0 {
					part[i] = T(c.members[0].Value)
				}
			} else if _, ok := c.labels[v]; !ok {
				return fmt.Errorf("nativeblock: unknown enum code %d", v)
			}
		}
		idx += len(part)
		return nil
	})
}
